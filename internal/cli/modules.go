// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"fmt"
	"net/url"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

var mountModules = gateway.Mount

type moduleOptions struct{ dir, source string }
type moduleChecksKey struct{}

func moduleFlags(root *cobra.Command) {
	fs := root.PersistentFlags()
	fs.String("modules", "", i18n.T("Experimental signed module directory (CLI and MCP stdio)", "Экспериментальный каталог подписанных модулей (CLI и MCP stdio)"))
	fs.String("module-token-source", "file", i18n.T("Module token source: file or env (CI)", "Источник токена модуля: file или env (CI)"))
	noEmptyValue(fs, "modules", "module-token-source")
}

// Resolve the last occurrence before generating the dynamic command tree.
// MCP reads only Cobra's final flags, after choosing the transport.
func earlyModules(root *cobra.Command, args []string) moduleOptions {
	var opts moduleOptions
	opts.source = "file"
	if !slices.ContainsFunc(args, func(a string) bool { return a == "--modules" || strings.HasPrefix(a, "--modules=") }) {
		return opts
	}
	target, _, _ := root.Find(args)
	if inMCPCommandTree(target) {
		return moduleOptions{}
	}
	first := ""
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" {
			break
		}
		if !strings.HasPrefix(a, "-") {
			if a == "__complete" || a == "__completeNoDesc" {
				continue
			}
			if first == "" {
				first = a
			}
			if first == "mcp" || first == "agent" && a == "setup" {
				return moduleOptions{}
			}
			if first == "k8s" && a == "kubectl" {
				break
			}
			continue
		}
		name, v, equals := strings.Cut(strings.TrimPrefix(a, "--"), "=")
		flag := root.PersistentFlags().Lookup(name)
		if flag == nil && target != nil {
			flag = target.Flags().Lookup(name)
		}
		if !equals && (flag != nil && flag.NoOptDefVal == "" || name == "arg" || name == "args-json" || name == "args-file" || name == "group") {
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

func (o moduleOptions) load(root *cobra.Command) (gateway.Result, []tools.ExternalRead, error) {
	dir, err := filepath.Abs(o.dir)
	if err != nil || o.dir == "" {
		return gateway.Result{}, nil, clerrors.New(clerrors.CodeUsage, i18n.T("invalid module directory", "некорректный каталог модулей"), "")
	}
	var tokens gateway.TokenSource
	switch o.source {
	case "file":
		var path string
		if base := config.DefaultDir(); base != "" {
			path = filepath.Join(base, "module-tokens")
		}
		if path == dir {
			return gateway.Result{}, nil, clerrors.New(clerrors.CodeUsage, i18n.T("separate token and module directories required", "для токенов и модулей нужны разные каталоги"), "")
		}
		tokens = gateway.FileTokenSource{Dir: path}
	case "env":
		tokens = gateway.EnvTokenSource{}
	default:
		return gateway.Result{}, nil, clerrors.New(clerrors.CodeUsage, i18n.T("--module-token-source takes file or env", "--module-token-source принимает file или env"), "")
	}
	return mountModules(dir, currentVersion().Version, moduleNamespace(root), tokens)
}

func moduleDetail(m gateway.Module) string {
	u, _ := url.Parse(m.Endpoint)
	return fmt.Sprintf("module=%s group=%s host=%s owner=%s on_call=%s", m.Module, m.Group, u.Host, m.Owner, m.OnCall)
}

func mountCLI(root *cobra.Command, opts moduleOptions) (*tools.Registry, []tools.DoctorCheck) {
	if opts.dir == "" {
		return newRegistry(), nil
	}
	snapshot, reads, err := opts.load(root)
	var reg *tools.Registry
	if err == nil {
		reg, err = tools.NewWithExternal(cliEngineFactory, reads)
	}
	if err != nil {
		return newRegistry(), []tools.DoctorCheck{{Name: "modules", Status: tools.CheckWarn, Detail: err.Error()}}
	}
	declareStateDir(reg)
	var checks []tools.DoctorCheck
	for _, m := range snapshot.Modules {
		checks = append(checks, tools.DoctorCheck{Name: "modules", Status: tools.CheckOK, Detail: moduleDetail(m)})
	}
	for _, r := range snapshot.Rejected {
		checks = append(checks, tools.DoctorCheck{Name: "modules", Status: tools.CheckWarn, Detail: strings.TrimSpace(r.Module + " " + r.Cause.Error())})
	}
	return reg, checks
}

func isExternalCommand(reg *tools.Registry, cmd *cobra.Command, args []string) bool {
	name := cmd.Annotations[toolAnnotation]
	if cmd.CommandPath() == "evo tools call" && len(args) > 0 {
		name = args[0]
	}
	t, ok := reg.Lookup(name)
	return ok && t.Decl.External
}

func withModuleChecks(ctx context.Context, checks []tools.DoctorCheck) context.Context {
	return context.WithValue(ctx, moduleChecksKey{}, checks)
}
