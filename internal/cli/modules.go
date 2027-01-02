// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

var mountModules = gateway.Mount

type moduleOptions struct{ dir, source string }
type moduleChecksKey struct{}
type moduleErrorKey struct{}

func moduleFlags(root *cobra.Command) {
	fs := root.PersistentFlags()
	fs.String("modules", "", i18n.T("Experimental signed module directory (command-line utility and MCP stdio)", "Экспериментальный каталог подписанных модулей (консольная утилита и MCP stdio)"))
	fs.String("module-token-source", "profile", i18n.T("Module token source: profile (evo login), file or env (CI)", "Источник токена модуля: profile (evo login), file или env (CI)"))
	noEmptyValue(fs, "modules", "module-token-source")
}

func hasModuleFlag(args []string) bool {
	return slices.ContainsFunc(args, func(a string) bool { return a == "--modules" || strings.HasPrefix(a, "--modules=") })
}

func sourceUsage() error {
	return clerrors.New(clerrors.CodeUsage, i18n.T("--module-token-source takes profile, file or env", "--module-token-source принимает profile, file или env"), "")
}

func checkModuleFlags(cmd *cobra.Command, args []string) error {
	if cmd.CommandPath() == "evo mcp" {
		if err := checkHTTPModules(cmd); err != nil {
			return err
		}
	}
	source := "profile"
	if cmd.Flags().Changed("module-token-source") {
		source, _ = cmd.Flags().GetString("module-token-source")
		if source != "profile" && source != "file" && source != "env" {
			return sourceUsage()
		}
	}
	// A directory selection must never silently resolve an embedded tool
	// against the potentially more powerful login of the current profile.
	directory := cmd.Flags().Changed("modules")
	if source == "profile" && !directory {
		return nil
	}
	if cmd.CommandPath() == "evo mcp" {
		if directory && source == "file" {
			dir, _ := cmd.Flags().GetString("modules")
			if _, err := moduleFileSource(dir); err != nil {
				return err
			}
		}
		groups, _ := cmd.Flags().GetStringSlice("toolsets")
		if (source == "profile" || !includesAll(groups)) && !selectsEmbedded(groups) {
			return nil
		}
	} else if !gateway.IsEmbeddedTool(commandTool(cmd, args)) && !(cmd.Parent() == cmd.Root() && gateway.IsEmbedded(cmd.Name())) {
		return nil
	}
	return clerrors.New(clerrors.CodeUsage,
		i18n.T("Embedded tools use the login profile. Remove --modules and --module-token-source to use them.",
			"Встроенные инструменты используют профиль входа. Уберите --modules и --module-token-source для их вызова."),
		i18n.T("For directory modules, select their groups explicitly with --toolsets, without all.",
			"Для модулей из каталога явно выберите их группы через --toolsets без all."))
}

func commandTool(cmd *cobra.Command, args []string) string {
	if cmd.CommandPath() == "evo tools call" && len(args) > 0 {
		return args[0]
	}
	return cmd.Annotations[toolAnnotation]
}

func includesAll(groups []string) bool {
	return len(groups) == 0 || slices.ContainsFunc(groups, func(g string) bool {
		return strings.EqualFold(strings.TrimSpace(g), "all")
	})
}

func selectsEmbedded(groups []string) bool {
	return slices.ContainsFunc(groups, gateway.IsEmbedded)
}

// Resolve the last occurrence without running flag callbacks or consuming
// arguments passed through to another program. Only Cobra's final flags
// can select modules for MCP stdio.
func earlyModules(root *cobra.Command, args []string) moduleOptions {
	opts := moduleOptions{source: "profile"}
	if cmd, rest := probeLocal(args); cmd != nil && cmd.Name() == cobra.ShellCompRequestCmd {
		args = rest
	}
	// Find runs before help localization. Both the root and its groups
	// must recognize -h and --help before the next command word.
	if slices.ContainsFunc(args, isHelpValue) {
		root.InitDefaultHelpFlag()
		for _, group := range root.Commands() {
			group.InitDefaultHelpFlag()
		}
	}
	target, _, _ := root.Find(args)
	if target == nil {
		target = root
	}
	if localReadOnlyCommand(target) || inMCPCommandTree(target) || target.CommandPath() == "evo agent setup" || gateway.IsEmbeddedTool(target.Annotations[toolAnnotation]) {
		return moduleOptions{}
	}
	target.InitDefaultHelpFlag()
	local, inherited := target.Flags(), target.InheritedFlags()
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			if a == "kubectl" && target.CommandPath() == "evo k8s kubectl" {
				break
			}
			continue
		}
		if !strings.HasPrefix(a, "--") {
			// As in leadingUnknownFlag, a value-taking shorthand consumes
			// the remainder of a cluster or the next argument.
			for j := 1; j < len(a); j++ {
				f := local.ShorthandLookup(a[j : j+1])
				if f == nil {
					f = inherited.ShorthandLookup(a[j : j+1])
				}
				if f == nil || f.NoOptDefVal == "" {
					if j == len(a)-1 {
						i++
					}
					break
				}
				if j+1 < len(a) && a[j+1] == '=' {
					break
				}
			}
			continue
		}
		name, v, inline := strings.Cut(a[2:], "=")
		f := local.Lookup(name)
		if f == nil {
			f = inherited.Lookup(name)
		}
		if f == nil {
			f = root.PersistentFlags().Lookup(name)
		}
		// As in Cobra.Find, an unknown flag may take the following word.
		// Never interpret that word as a module option on an invalid path.
		if !inline && (f == nil || f.NoOptDefVal == "") {
			i++
			if i == len(args) {
				return moduleOptions{}
			}
			v = args[i]
		}
		switch name {
		case "modules":
			opts.dir = v
		case "module-token-source":
			opts.source = v
		}
	}
	return opts
}

func moduleNamespace(root *cobra.Command) gateway.Namespace {
	names, commands := tools.BuiltinNames()
	for _, c := range root.Commands() {
		commands = append(commands, c.Name())
		commands = append(commands, c.Aliases...)
	}
	return gateway.NewNamespace(names, commands)
}

func moduleFileSource(directory string) (gateway.FileTokenSource, error) {
	var path string
	if base := config.DefaultDir(); base != "" {
		path = filepath.Join(base, "module-tokens")
	}
	if dir, err := filepath.Abs(directory); err == nil && path == dir {
		return gateway.FileTokenSource{}, clerrors.New(clerrors.CodeUsage, i18n.T("separate token and module directories required", "для токенов и модулей нужны разные каталоги"), "")
	}
	return gateway.FileTokenSource{Dir: path}, nil
}

func (o moduleOptions) load(root *cobra.Command) (gateway.Result, []tools.ExternalRead, error) {
	dir, err := filepath.Abs(o.dir)
	if err != nil || o.dir == "" {
		return gateway.Result{}, nil, clerrors.New(clerrors.CodeUsage, i18n.T("invalid module directory", "некорректный каталог модулей"), "")
	}
	var tokens gateway.TokenSource
	switch o.source {
	case "profile":
		tokens = gateway.ProfileResolver(func() (gateway.ProfileTokenSource, string, error) {
			// Cobra has parsed --profile by now. Project selection (including
			// the MCP session pin) belongs exclusively to call admission.
			cfg, err := configOf(scopeOverrides())
			if err != nil {
				return nil, "", err
			}
			if cfg.KeyID == "" || cfg.Secret == "" {
				return nil, "", auth.ErrNoCredentials()
			}
			return func(ctx context.Context) (auth.Token, error) {
				return tokenProvider(cfg).Token(ctx)
			}, gateway.ProfileFingerprint(cfg.ServiceAccountID, cfg.KeyID, cfg.Secret), nil
		})
	case "file":
		tokens, err = moduleFileSource(dir)
		if err != nil {
			return gateway.Result{}, nil, err
		}
	case "env":
		tokens = gateway.EnvTokenSource{}
	default:
		return gateway.Result{}, nil, sourceUsage()
	}
	return mountModules(dir, currentVersion().Version, moduleNamespace(root), tokens)
}

func moduleDetail(m gateway.Module) string {
	u, _ := url.Parse(m.Endpoint)
	return fmt.Sprintf("module=%s group=%s host=%s owner=%s on_call=%s", m.Module, m.Group, u.Host, m.Owner, m.OnCall)
}

func moduleLoadError(err error) *clerrors.CLIError {
	var ce *clerrors.CLIError
	if errors.As(err, &ce) {
		return ce
	}
	return clerrors.New(clerrors.CodeConfigInvalid, err.Error(), "")
}

func mountCLI(root *cobra.Command, opts moduleOptions) (*tools.Registry, []tools.DoctorCheck, error) {
	if opts.dir == "" {
		return newRegistry(), nil, nil
	}
	snapshot, reads, err := opts.load(root)
	var reg *tools.Registry
	if err == nil {
		reg, err = tools.NewWithExternal(cliEngineFactory, reads)
	}
	if err != nil {
		return newRegistry(), []tools.DoctorCheck{{Name: "modules", Status: tools.CheckWarn, Detail: err.Error()}}, moduleLoadError(err)
	}
	declareStateDir(reg)
	var checks []tools.DoctorCheck
	for _, m := range snapshot.Modules {
		checks = append(checks, tools.DoctorCheck{Name: "modules", Status: tools.CheckOK, Detail: moduleDetail(m)})
	}
	for _, r := range snapshot.Rejected {
		checks = append(checks, tools.DoctorCheck{Name: "modules", Status: tools.CheckWarn, Detail: strings.TrimSpace(r.Module + " " + r.Cause.Error())})
	}
	return reg, checks, nil
}

func isExternalCommand(reg *tools.Registry, cmd *cobra.Command, args []string) bool {
	name := commandTool(cmd, args)
	external := func(name string) bool {
		if name == "" {
			return false
		}
		t, ok := reg.Lookup(name)
		return ok && t.Decl.External
	}
	return external(name) || slices.ContainsFunc(cmd.Commands(), func(child *cobra.Command) bool {
		return external(child.Annotations[toolAnnotation])
	})
}

func withModuleChecks(ctx context.Context, checks []tools.DoctorCheck, loadErr error) context.Context {
	if loadErr != nil {
		ctx = context.WithValue(ctx, moduleErrorKey{}, loadErr)
	}
	return context.WithValue(ctx, moduleChecksKey{}, checks)
}

func moduleRejectionHint(checks []tools.DoctorCheck) string {
	for _, check := range checks {
		if check.Status == tools.CheckWarn {
			return i18n.T("some modules were rejected; see 'evo doctor --modules'", "часть модулей отклонена; проверьте 'evo doctor --modules'")
		}
	}
	return ""
}

func moduleLookupError(cmd *cobra.Command, message, hint string) error {
	if ctx := cmd.Context(); ctx != nil {
		if err, _ := ctx.Value(moduleErrorKey{}).(error); err != nil {
			return err
		}
		checks, _ := ctx.Value(moduleChecksKey{}).([]tools.DoctorCheck)
		if rejected := moduleRejectionHint(checks); rejected != "" {
			hint += " " + rejected
		}
	}
	return clerrors.New(clerrors.CodeUsage, message, hint)
}
