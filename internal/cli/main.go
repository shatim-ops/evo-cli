// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/journal"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/product"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/shatim-ops/evo-cli/internal/updatecheck"
)

// sshDial is the check of port 22 the engines of the CLI make (SSHDial):
// a TCP connect. Tests of the CLI answer with documentation addresses
// (203.0.113.0/24): TestMain replaces it with «no answer» and no connect,
// so a network that answers those addresses (a proxy, a VPN) does not
// decide a test (release plan 1.9, «Тест … ходит в настоящую сеть»; the
// guard of «Процесс · 1.9 (3)» found this connect).
var sshDial = engine.DialSSH

// isStderrTTY is overridden in tests to exercise the interactive CLI update notice.
var isStderrTTY = func() bool { return output.IsTTY(int(os.Stderr.Fd())) }

func isUpdateNoticeExcluded(cmd *cobra.Command) bool {
	if cmd == nil || cmd.Hidden {
		return true
	}
	// Strip the root binary name ("evo" or "cloudru-vm") and compare full path.
	path := strings.TrimSpace(cmd.CommandPath())
	_, sub, ok := strings.Cut(path, " ")
	if !ok {
		return true
	}
	sub = strings.TrimSpace(sub)
	switch sub {
	case "", "mcp", "doctor", "completion", "__complete", "__completeNoDesc",
		"version", "help", "login", "agent setup", "tools call":
		return true
	}
	for _, prefix := range []string{"mcp ", "completion ", "help "} {
		if strings.HasPrefix(sub, prefix) {
			return true
		}
	}
	return false
}

// maybePrintUpdateNotice reads only the local update cache (zero network) and
// prints a single stderr line for interactive non-JSON commands at most once
// per 24 hours per latest version.
func maybePrintUpdateNotice(cmd *cobra.Command) {
	if flagJSON || !isStderrTTY() || isUpdateNoticeExcluded(cmd) {
		return
	}
	n := updatecheck.ReadCached(version)
	if !n.Available || !updatecheck.ShouldNotifyCLI(n) {
		return
	}
	fmt.Fprintln(cmd.ErrOrStderr(), updatecheck.FormatCLI(n))
	updatecheck.MarkNotifiedCLI(n.Latest)
}

// Build identity, passed to Main by cmd/evo (and the legacy cmd/cloudru-vm),
// whose own variables a release build sets through goreleaser:
//
//	-ldflags "-X main.version=1.2.3 -X main.commit=<sha> -X main.date=<RFC 3339>"
//
// A plain "go build" / "go install" leaves the defaults, and resolveVersion
// fills them from the module and VCS data the Go toolchain embeds.
var (
	version = "dev"
	commit  = "none"
	date    = "unknown"
)

// Global flags.
var (
	flagJSON           bool
	flagVerbose        bool
	flagNoColor        bool
	flagProfile        string
	flagYes            bool
	flagDryRun         bool
	flagConfirmPreview string
)

// httpClient is shared by the IAM and compute clients: one connection pool
// and a timeout, so a stalled Cloud.ru endpoint cannot hang the CLI forever.
var httpClient = &http.Client{Timeout: 60 * time.Second, Transport: httpretry.UserAgent(nil)}

var newComputeAdapter = provision.NewCloudRuAdapter

// commandStarted is set once cobra has parsed flags and arguments and is
// about to run a command. An error before that is a usage error.
var commandStarted bool

// Main runs the CLI with the build identity of the calling command and
// exits. The code lives here, not in cmd/evo, so that the legacy build path
// cmd/cloudru-vm ("go build ./cmd/cloudru-vm" in existing scripts) builds
// the same program until v2.0.
func Main(buildVersion, buildCommit, buildDate string) {
	setBuildIdentity(buildVersion, buildCommit, buildDate)
	legacyAliasRun = isLegacyAlias(os.Args[0])
	os.Exit(run(os.Args[1:]))
}

// legacyAliasRun is set when the binary runs under its legacy name: run
// prints the rename notice once it knows the language of the surface.
var legacyAliasRun bool

// aliasNotice is printed when the binary runs under its legacy name: the
// release archives ship a copy named after the legacy alias until
// v2.0, so scripts and MCP configs written for the old name keep working.
func aliasNotice() string {
	return i18n.Tf("%s is renamed %s; the alias works until v2.0", "%s переименован в %s, alias работает до v2.0",
		config.LegacyAppName, config.AppName)
}

// isLegacyAlias reports whether argv0 is the legacy alias binary:
// cloudru-vm (legacy name), or cloudru-vm.exe on Windows.
func isLegacyAlias(argv0 string) bool {
	name := filepath.Base(argv0)
	if ext := filepath.Ext(name); strings.EqualFold(ext, ".exe") {
		name = strings.TrimSuffix(name, ext)
	}
	return name == config.LegacyAppName
}

// printAliasNotice writes the one-line rename notice of the legacy alias to
// stderr; with --json as {"warning": ...}, so stderr stays parseable.
func printAliasNotice(w io.Writer, args []string) {
	if jsonRequested(args) {
		_ = json.NewEncoder(w).Encode(map[string]string{"warning": aliasNotice()})
		return
	}
	fmt.Fprintln(w, aliasNotice())
}

// run executes the CLI and returns the process exit code.
func run(args []string) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	go func() {
		// After the first signal restore the default behaviour, so a second
		// Ctrl-C kills a command that does not watch the context.
		<-ctx.Done()
		stop()
	}()
	return runContext(ctx, args)
}

func runContext(ctx context.Context, args []string) int {
	commandStarted = false
	// Select the language before help, alias notices, migration warnings
	// and even Cobra's parse errors. The server keeps English for its lifetime.
	lang, server := startupLanguage(args)
	if !server {
		defer i18n.SetLang(i18n.Lang())
	}
	i18n.SetLang(lang)
	rootCmd := newRootCmd(args...)
	rootCmd.SetArgs(args)
	if legacyAliasRun {
		printAliasNotice(os.Stderr, args)
	}
	// The global flags live for this run: a later engine built without a
	// run (tests, the parity worlds) must not read its --profile,
	// --project-id or --region.
	defer func() {
		flagJSON, flagVerbose, flagNoColor, flagYes, flagDryRun = false, false, false, false, false
		flagProfile, flagProjectID, flagRegion, flagConfirmPreview = "", "", "", ""
	}()
	// Migrate before commands read their profiles. Skip migration for
	// `evo intent close` so unsupported platforms, flag/non-interactive
	// refusals, and cancellations before consent never modify legacy files.
	var migration string
	var migrationErr error
	if !isIntentCloseCommand(rootCmd, args) {
		migration, migrationErr = config.MigrateLegacyDir()
	}
	reportMigration := func(cmd *cobra.Command, parseFailed bool) {
		if migration == "" && migrationErr == nil {
			return
		}
		scoped := inMCPCommandTree(cmd) && cmd.Flags().Changed("allow-project")
		if parseFailed {
			// Cobra can reject a flag before it finds the command or its scope.
			scoped = scoped || placeOf(args, func(arg string) bool {
				name, _, _ := strings.Cut(arg, "=")
				return name == "--allow-project"
			}) != 0
		}
		msg := migration
		switch {
		case scoped:
			if migrationErr != nil {
				msg = i18n.T("Could not copy the legacy profiles. Ask the operator to check the configuration.", "Не удалось скопировать старые профили. Попросите оператора проверить настройки.")
			} else {
				msg = i18n.T("Copied the legacy profiles.", "Старые профили скопированы.")
			}
		case migrationErr != nil:
			msg = i18n.Tf(
				"could not copy the profiles of %s to %s: %v; run '%s configure' again or copy them by hand",
				"не удалось скопировать профили %s в %s: %v; выполните '%s configure' заново или скопируйте их вручную",
				config.LegacyAppName, config.Dir(), migrationErr, config.AppName)
		}
		output.New(jsonRequested(args), true).Warning(msg)
	}
	preRun := rootCmd.PersistentPreRunE
	rootCmd.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		reportMigration(cmd, false)
		return preRun(cmd, args)
	}
	journal.Begin(journal.SurfaceCLI, currentVersion().Version)
	cmd, err := rootCmd.ExecuteContextC(ctx)
	if !commandStarted { // Help and flag errors skip the pre-run hook.
		reportMigration(cmd, err != nil)
	}
	if err == nil {
		maybePrintUpdateNotice(cmd)
		return clerrors.ExitOK
	}
	if ctx.Err() != nil && !stderrors.Is(err, context.Canceled) {
		// The command was interrupted but reported it as something else.
		err = fmt.Errorf(i18n.T("%w: %w", "%w: %w"), context.Canceled, err)
	}
	if cmd == nil {
		cmd = rootCmd
	}
	if !commandStarted && cmd == rootCmd {
		// "evo --bogus vm list": cobra strips a flag it does not know as
		// if it took a value, loses "vm" and answers "unknown command
		// "list"" (QA-17). The unknown flag is the error.
		if ferr := leadingUnknownFlag(rootCmd, args); ferr != nil {
			err = ferr
		}
	}
	if _, typed := err.(*clerrors.CLIError); !commandStarted && !typed {
		err = usageError(cmd, flagError(err, args))
	}
	// cobra stops at the first bad flag or command, and k8s kubectl passes
	// what follows the cluster id to kubectl, refusing a --json there
	// (break r3b, R3B-3): a --json it never parsed still makes the error JSON.
	flagJSON = flagJSON || jsonRequested(args)
	handleError(output.New(flagJSON, flagNoColor), err)
	return clerrors.ExitCode(err)
}

func inMCPCommandTree(cmd *cobra.Command) bool {
	for ; cmd != nil && cmd.Parent() != nil; cmd = cmd.Parent() {
		if cmd.Parent() == cmd.Root() {
			return cmd.Name() == "mcp"
		}
	}
	return false
}

func isIntentCloseCommand(root *cobra.Command, args []string) bool {
	c, _, err := root.Find(args)
	return err == nil && c != nil && c.Name() == "close" && c.Parent() != nil && c.Parent().Name() == "intent" && c.Parent().Parent() == root
}

// mcpCommand reports whether args run the server, "evo mcp …", and not
// its help: the help of evo mcp stays in the CLI's language, as every
// command's help.
func mcpCommand(root *cobra.Command, args []string) bool {
	c, _, err := root.Find(args)
	if err != nil || c.Name() != "mcp" || c.Parent() != root {
		return false
	}
	for _, a := range args {
		if a == "--" {
			break
		}
		if isHelpValue(a) {
			return false
		}
	}
	return true
}

// leadingUnknownFlag returns the refusal (flagError's wording) of the first flag
// before the command name that the root does not know, or nil. Cobra finds
// the command with the root's flags stripped, and a flag it does not know is
// taken to have a value: the next argument, the command name, went with it.
func leadingUnknownFlag(root *cobra.Command, args []string) error {
	root.InitDefaultHelpFlag()
	root.InitDefaultVersionFlag()
	local, persistent := root.Flags(), root.PersistentFlags()
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "--" || a == "-" || !strings.HasPrefix(a, "-") {
			return nil
		}
		if strings.HasPrefix(a, "--") {
			name, _, inline := strings.Cut(a[2:], "=")
			f := local.Lookup(name)
			if f == nil {
				f = persistent.Lookup(name)
			}
			if f == nil {
				return unknownFlagError(i + 1)
			}
			if !inline && f.NoOptDefVal == "" {
				i++ // its value
			}
			continue
		}
		// -yv: shorthands; one with a value takes the rest or the next.
		for j := 1; j < len(a); j++ {
			f := local.ShorthandLookup(a[j : j+1])
			if f == nil {
				f = persistent.ShorthandLookup(a[j : j+1])
			}
			if f == nil {
				return unknownShorthandError(a[j:j+1], i+1)
			}
			if f.NoOptDefVal == "" {
				if j == len(a)-1 {
					i++
				}
				break
			}
		}
	}
	return nil
}

// jsonRequested reports whether the command line asks for --json, looking
// at the raw arguments up to "--".
func jsonRequested(args []string) bool {
	on := false
	for _, a := range args {
		switch {
		case a == "--":
			return on
		case a == "--json":
			on = true
		case strings.HasPrefix(a, "--json="):
			if b, err := strconv.ParseBool(strings.TrimPrefix(a, "--json=")); err == nil {
				on = b
			}
		}
	}
	return on
}

// usageError turns a cobra parsing error (unknown command or flag, bad
// argument) into a CLIError pointing at --help.
func usageError(cmd *cobra.Command, err error) error {
	return clerrors.Wrap(clerrors.CodeUsage, usageMessage(err.Error()),
		i18n.Tf("Run '%s --help' for usage.", "Справка: '%s --help'.", cmd.CommandPath()), err)
}

// asGroup makes cmd a command group that shows its help when called alone
// and rejects anything else: by default cobra answers "vm lst" with the
// group's help and exit 0, and a script takes the typo for success.
func asGroup(cmd *cobra.Command) *cobra.Command {
	cmd.SuggestionsMinimumDistance = 2 // cobra's default, set only for the root
	cmd.Args = unknownSubcommand
	cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
	return cmd
}

// helpTopicsUnechoed makes "evo help <topic>" answer a topic that is no
// command without repeating it: cobra's help printed «Unknown help topic
// [`<topic>`]», and the word may be a secret typed in the wrong place
// (#2353). As cobra's, it prints the usage and exits 0.
func helpTopicsUnechoed(root *cobra.Command) {
	root.InitDefaultHelpCmd()
	for _, c := range root.Commands() {
		if c.Name() != "help" {
			continue
		}
		c.Run = nil
		c.RunE = func(c *cobra.Command, args []string) error {
			target, rest, err := c.Root().Find(args)
			if target == nil || err != nil || len(rest) > 0 {
				// The place of the first word that is no command.
				place := len(args) - len(rest) + 1
				if target == nil || err != nil {
					place = 1
				}
				c.Println(i18n.Tf("Unknown help topic (argument %d).", "Неизвестная тема справки (аргумент %d).", place))
				return c.Root().Usage()
			}
			target.InitDefaultHelpFlag()
			target.InitDefaultVersionFlag()
			return target.Help()
		}
	}
}

// unknownSubcommand is the Args of a command with subcommands: an argument
// that is none of them is "unknown command", with the subcommands it may
// have meant. The argument is not repeated: it may be a secret given in
// the wrong place (#2334); the suggestions are names of evo.
func unknownSubcommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	msg := i18n.Tf("unknown command (argument 1) for %q", "неизвестная команда (аргумент 1) для %q", cmd.CommandPath())
	if s := cmd.SuggestionsFor(args[0]); len(s) > 0 {
		msg += i18n.T("; did you mean ", "; может быть, ") + strings.Join(s, ", ") + "?"
	}
	return stderrors.New(msg)
}

// noArgs is the Args of a command that takes no positional arguments. It
// counts them and does not repeat them, as cobra.NoArgs does: one may be a
// secret given in the wrong place (#2334).
func noArgs(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	return fmt.Errorf(i18n.T("%s takes no arguments, got %d", "%s не принимает аргументов, передано: %d"), cmd.CommandPath(), len(args))
}

// stateDir is the directory evo works in — the working directory. The one
// place it is decided: the engines are built with it (engine.StateDir) and
// the registries are told it (tools.Registry.SetStateDir), so the state of
// a deployment and the records of the calls are of the same directory.
var stateDir = os.Getwd

// langValue validates the flag during Cobra parsing, even with --help.
// The language itself has already been selected before the tree is built.
type langValue string

func (v *langValue) Type() string   { return "string" }
func (v *langValue) String() string { return string(*v) }
func (v *langValue) Set(s string) error {
	if s != i18n.EN && s != i18n.RU {
		return &flagParseError{i18n.T("--lang takes en or ru", "--lang принимает en или ru")}
	}
	*v = langValue(s)
	return nil
}

func rootFlags(cmd *cobra.Command) {
	cmd.Flags().Bool("version", false, i18n.T("Print the version (as 'evo version')", "Версия (как 'evo version')"))
	cmd.PersistentFlags().BoolVar(&flagJSON, "json", false, i18n.T("Output in JSON format", "Вывод в формате JSON"))
	cmd.PersistentFlags().BoolVar(&flagVerbose, "verbose", false, i18n.T("Enable verbose logging", "Подробный журнал"))
	cmd.PersistentFlags().BoolVar(&flagNoColor, "no-color", false, i18n.T("Disable colored output", "Без цвета"))
	cmd.PersistentFlags().StringVar(&flagProfile, "profile", "", i18n.T("Credentials profile (default: $CLOUDRU_PROFILE or \"default\")",
		"Профиль с ключом доступа (по умолчанию $CLOUDRU_PROFILE или \"default\")"))
	noEmptyValue(cmd.PersistentFlags(), "profile")
	cmd.PersistentFlags().BoolVarP(&flagYes, "yes", "y", false, i18n.T("The person's consent, given in advance, to operations that create paid resources or delete data: no prompt. An agent does not add it on its own",
		"Согласие человека, данное заранее, на операции, которые создают платные ресурсы или удаляют данные: без вопроса. Агент сам его не ставит"))
	cmd.PersistentFlags().BoolVar(&flagDryRun, "dry-run", false, i18n.T("Show what would be created or deleted (with a cost estimate) and exit",
		"Показать, что будет создано или удалено (с оценкой цены), и выйти"))
	addScopeFlags(cmd)
	moduleFlags(cmd)

	cmd.PersistentFlags().Var(new(langValue), "lang", i18n.T("Language (en or ru)", "Язык (en или ru)"))
	_ = cmd.PersistentFlags().MarkHidden("lang")
}

func addBaseCommands(cmd *cobra.Command) {
	cmd.AddCommand(
		newDeployCmd(),
		newStatusCmd(),
		newLogsCmd(),
		newDestroyCmd(),
		newCleanupCmd(),
		newVerifyCmd(),
		newInitCmd(),
		newVersionCmd(),
		newCrewCmd(),
		newListZonesCmd(),
		newListImagesCmd(),
		newAgentCmd(),
		newConfigureCmd(),
		newLoginCmd(),
		newLogoutCmd(),
		newProjectCmd(),
		newWhoamiCmd(),
		newDoctorCmd(),
		newIntentCmd(),
		newHistoryCmd(),
		newDiagCmd(),
	)
}

// Only flag definitions are needed to distinguish options from values.
// Let Cobra choose among candidate paths, including engine subcommands,
// without building an offline registry or registering any completions.
func addStartupFlags(root *cobra.Command, args []string) func() {
	var temporary []*cobra.Command
	add := func(parent, child *cobra.Command) {
		parent.AddCommand(child)
		temporary = append(temporary, child)
	}
	if slices.Contains(args, "tools") {
		add(root, newToolsCmd(&tools.Registry{}))
	}
	groups := map[string]*cobra.Command{}
	for _, c := range root.Commands() {
		groups[c.Name()] = c
	}
	words := map[string]bool{}
	for _, a := range args {
		words[a] = true
	}
	for _, t := range tools.BuiltinCommands(func(group, verb string) bool {
		return (group == "" || words[group]) && words[verb]
	}) {
		if _, ok := engineCommandOf(t.Name); ok {
			continue
		}
		parent := root
		if g := t.CLI.Group; g != "" {
			if groups[g] == nil {
				groups[g] = asGroup(&cobra.Command{Use: g})
				add(root, groups[g])
			}
			parent = groups[g]
		}
		leaf := &cobra.Command{Use: t.CLI.Verb, Args: noArgs, Annotations: map[string]string{toolAnnotation: t.Name}}
		meta := getTreeLeafStatic(treeCmd{CLISpec: t.CLI, Tool: t.Name}, t)
		for _, f := range meta.flags {
			f.register(leaf.Flags())
		}
		leaf.Flags().SetInterspersed(meta.maxArgs >= 0)
		add(parent, leaf)
	}
	return func() {
		for _, c := range temporary {
			c.Parent().RemoveCommand(c)
		}
	}
}

// Use Cobra's own root and MCP flags: e.g. "mcp" in "--profile mcp vm
// list" is a value. A healthcheck and help stay in the CLI language.
func startupLanguage(args []string) (lang string, server bool) {
	if jsonRequested(args) {
		return i18n.EN, false
	}
	lang = os.Getenv("CLOUDRU_LANG")
	if lang == "" {
		lang = os.Getenv("EVO_LANG")
	}
	if lang == "" {
		lang = i18n.Lang()
	}
	explicit := placeOf(args, func(a string) bool { return a == "--lang" || strings.HasPrefix(a, "--lang=") }) != 0
	if !explicit && !slices.Contains(args, "mcp") {
		return lang, false
	}
	root := asGroup(&cobra.Command{Use: "evo"})
	rootFlags(root)
	root.InitDefaultHelpFlag()
	root.AddCommand(newMCPCmd())
	if mcpCommand(root, args) {
		return i18n.EN, true
	}
	if !explicit {
		return lang, false
	}
	// ParseAll consumes values and respects "--" without setting flags.
	// Only a command-specific flag requires looking up local definitions.
	fallback := lang
	read := func(f *pflag.Flag, v string) error {
		if f.Name == "lang" && (v == i18n.EN || v == i18n.RU) {
			lang = v
		}
		return nil
	}
	if err := root.Flags().ParseAll(args, read); err != nil || slices.Contains(args, "kubectl") {
		lang = fallback
		addBaseCommands(root)
		addStartupFlags(root, args)
		target, rest, _ := root.Find(args)
		target.InitDefaultHelpFlag()
		_ = target.Flags().ParseAll(rest, read)
	}
	return lang, false
}

// The executable tree, completions and handlers share one registry.
func newRootCmd(argv ...string) *cobra.Command {
	var reg *tools.Registry
	var checks []tools.DoctorCheck
	var loadErr error
	cmd := &cobra.Command{
		Use: "evo",
		Short: product.Name + i18n.T(": command-line utility and MCP server for VMs, networks, k8s, PostgreSQL and deploy of compose projects",
			": консольная утилита и MCP-сервер для ВМ, сетей, k8s, PostgreSQL и deploy compose-проектов"),
		Long: i18n.T(product.TitleEN, product.TitleRU) + "\n\n" + i18n.T("Management of Cloud.ru Evolution resources: VMs, networks, disks, Kubernetes,\n"+
			"databases, Object Storage, secrets; deploy of compose projects.",
			"Управление ресурсами Cloud.ru Evolution: ВМ, сети, диски, Kubernetes, базы данных,\n"+
				"Object Storage, секреты; развёртывание compose-проектов.\n\n"+
				"Сообщения по-английски: EVO_LANG=en.") +
			"\n\n" + i18n.Tf("The sign-in pages of evo login are named %s: it is evo.", "Страницы входа evo login называются %s — это evo.", product.PageName) +
			"\n\n" + i18n.T("Welcome to Cloud.ru", "Добро пожаловать в Cloud.ru"),
		// evo --version prints what 'evo version' prints (benchmark: every
		// CLI there has the flag).
		Version: currentVersion().Version,
		// Errors are printed once, by run(): as text or, with --json, as
		// {"error": {...}} on stderr.
		SilenceUsage:  true,
		SilenceErrors: true,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			commandStarted = true
			ctx := cmd.Context()
			if ctx == nil {
				ctx = context.Background()
			}
			if reg != nil {
				cmd.SetContext(withModuleChecks(withRegistry(ctx, reg), checks, loadErr))
				cmd.Root().SetContext(withRegistry(ctx, reg))
			}
			if err := checkModuleFlags(cmd, args); err != nil {
				return err
			}
			if err := emptyFlagGiven(cmd); err != nil {
				return err
			}
			switch cmd.CommandPath() {
			case "evo whoami", "evo doctor", "evo login":
				// whoami and doctor report whatever --project-id is configured;
				// login refuses --project-id with its own message naming --project.
			default:
				if err := checkGlobalProjectID(commandHints(cmd, func(arg string) string {
					return strings.ReplaceAll(arg, "_", "-")
				})); err != nil {
					return err
				}
			}
			mcp := inMCPCommandTree(cmd)
			bounded := mcp && cmd.Flags().Changed("allow-project")
			config.SetWarnFunc(func(msg string) {
				if bounded {
					msg = i18n.T("Ask the operator to check the local configuration.", "Попросите оператора проверить локальные настройки.")
				}
				printWarnings(output.New(flagJSON, flagNoColor), []string{msg})
			})
			if v := os.Getenv("EVO_LANG"); i18n.Unsupported(v) {
				printWarnings(output.New(flagJSON, flagNoColor), []string{
					i18n.T("the value of EVO_LANG is not supported (en or ru): the output for a person is in Russian",
						"значение EVO_LANG не поддерживается (en или ru): вывод на русском")})
			}
			// The MCP registry reports pending operations in a tool response
			// using its own project policy. The CLI scan can also clean up files.
			if mcp {
				return nil
			}
			// Manual close must not reconcile unrelated receipts during preflight.
			if cmd.CommandPath() != "evo intent close" {
				cwd := reg.StateDir()
				if cwd == "" {
					cwd, _ = stateDir()
				}
				if cwd != "" {
					var notes []string
					if flagDryRun || isExternalCommand(reg, cmd, args) {
						notes = reg.PendingNotesReadOnlyCLI(cwd)
					} else {
						notes = reg.PendingNotesCLI(cwd)
					}
					if len(notes) > 0 {
						printWarnings(output.New(flagJSON, flagNoColor), notes)
					}
				}
			}
			return nil
		},
	}

	var versionText strings.Builder
	_ = printVersion(&versionText, false, currentVersion())
	cmd.SetVersionTemplate(versionText.String())
	rootFlags(cmd)
	cmd.AddCommand(newMCPCmd())
	addBaseCommands(cmd)
	// The MCP server creates its own registry after transport and project
	// validation. No CLI command or completion runs on that path.
	if !slices.Contains(argv, "mcp") || !mcpCommand(cmd, argv) {
		var opts moduleOptions
		if hasModuleFlag(argv) {
			remove := addStartupFlags(cmd, argv)
			opts = earlyModules(cmd, argv)
			remove()
		}
		if opts.dir == "" {
			reg = tools.New(cliEngineFactory)
			declareStateDir(reg)
		} else {
			reg, checks, loadErr = mountCLI(cmd, opts)
		}
		cmd.AddCommand(newToolsCmd(reg))
		cmd.AddCommand(newTreeCmds(cmd, reg)...)
		registerEngineCompletions(cmd, reg)
	}
	applyExamples(cmd)
	groupCommands(cmd)
	localizeHelp(cmd)
	helpTopicsUnechoed(cmd)
	// cobra adds completion on Execute, as a command without a run: it
	// answered "completion tcsh" with its help and exit 0. As a group it
	// refuses an unknown shell (USAGE, exit 1) (release audit, L-13).
	cmd.InitDefaultCompletionCmd()
	for _, c := range cmd.Commands() {
		if c.Name() == "completion" {
			asGroup(c)
			zshMenuOfEvo(c)
			// cobra builds the shells with cobra.NoArgs, which names
			// the argument (#2334).
			for _, shell := range c.Commands() {
				shell.Args = noArgs
			}
		}
	}
	tabNoFiles(cmd)
	// The root is a group too: left to cobra, an argument that is no
	// command was named in its refusal, and it may be a secret (#2334).
	asGroup(cmd)
	// External groups live only at the root. Cobra checks Args before
	// PersistentPreRunE can put the catalog failure in the context.
	if hint := moduleRejectionHint(checks); loadErr != nil || hint != "" {
		cmd.Args = func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return nil
			}
			if loadErr != nil {
				return loadErr
			}
			return clerrors.New(clerrors.CodeUsage, unknownSubcommand(cmd, args).Error(), hint)
		}
	}

	return cmd
}

// buildEngine constructs the Engine from config and global flags.
func buildEngine(flagOverrides map[string]any) (*engine.Engine, error) {
	// doctor shows the configuration's warnings as its checks.
	shown, _ := flagOverrides[tools.WarningsShown].(bool)
	delete(flagOverrides, tools.WarningsShown)
	flagOverrides["JSON"] = flagJSON
	flagOverrides["Verbose"] = flagVerbose
	flagOverrides["NoColor"] = flagNoColor
	applyScopeFlags(flagOverrides)

	printer := output.New(flagJSON, flagNoColor)
	targetOnly, _ := flagOverrides[tools.ExternalTarget].(bool)
	delete(flagOverrides, tools.ExternalTarget)
	cfg, err := resolveProfile(flagOverrides, targetOnly)
	if err != nil {
		if targetOnly && !stderrors.Is(err, config.ErrProfileSettings) {
			return nil, clerrors.New(clerrors.CodeConfigInvalid, i18n.T("cannot load module project settings", "не удалось прочитать настройки проекта для модуля"), "")
		}
		return nil, err
	}
	if !shown {
		printWarnings(printer, cfg.Warnings)
	}
	if targetOnly {
		return &engine.Engine{Config: cfg}, nil
	}

	cwd, err := stateDir()
	if err != nil {
		return nil, fmt.Errorf(i18n.T("get working directory: %w", "текущий каталог: %w"), err)
	}

	auth := tokenProvider(cfg)
	cloud := newComputeAdapter(httpClient, "")
	// Every compute request asks the provider for the token instead of
	// using the one taken at the start: a long deploy outlived it (Fable
	// on r3a). The provider renews it before it expires.
	cloud.SetTokenSource(func(ctx context.Context) (string, error) {
		tok, err := auth.Token(ctx)
		return tok.Value, err
	})
	return &engine.Engine{
		Config:   cfg,
		Auth:     auth,
		Cloud:    cloud,
		Deployer: deploy.NewSSHDeployer(),
		Printer:  printer,
		StateDir: cwd,
		// CLOUDRU_TIMEOUT / timeout: how long deploy and provision wait
		// for the VM to become active (default config.DefaultTimeout, the
		// engine's own default).
		Timings: engine.Timings{VMPollTimeout: time.Duration(cfg.Timeout) * time.Second},
		// The preview of a VM says whether the project's quotas were
		// checked (D60).
		QuotaProbe: tools.QuotaProbe,
		// Port 22 of the VM from here before the question of an update
		// (M2).
		SSHDial: sshDial,
		// Created on first use: list-zones and friends leave no key behind.
		SSHKeyLoader: func() ([]byte, string, error) {
			priv, pub, err := loadOrGenerateSSHKey(cwd)
			if err == nil {
				printWarnings(printer, sshKeyWarnings(cwd))
			}
			return priv, pub, err
		},
	}, nil
}

// loadOrGenerateSSHKey loads an existing SSH key pair from .evo/ or
// generates a new one and persists it for future use.
//
// .evo/ may come with someone else's repository. A symlink there
// (the directory itself, or a key file pointing at ~/.ssh/authorized_keys or
// a file another user owns) is refused instead of followed: writing through
// it would overwrite that file with our key, or hand the private key to the
// owner of the target. So is a key file with more than one hard link.
func loadOrGenerateSSHKey(projectDir string) (privPEM []byte, pubKey string, err error) {
	keyDir := config.DataDir(projectDir)
	privPath := filepath.Join(keyDir, "id_ed25519")
	pubPath := filepath.Join(keyDir, "id_ed25519.pub")

	if err := ensureKeyDir(keyDir); err != nil {
		return nil, "", err
	}
	ignoreInGit(keyDir)

	// Try loading existing key pair.
	privPEM, privMode, errPriv := readKeyFile(privPath)
	pubBytes, _, errPub := readKeyFile(pubPath)
	for _, e := range []error{errPriv, errPub} {
		if e != nil && !os.IsNotExist(e) {
			return nil, "", e
		}
	}
	if errPriv == nil && errPub == nil && len(privPEM) > 0 && len(pubBytes) > 0 {
		if err := checkPrivateKeyMode(privPath, privMode); err != nil {
			return nil, "", err
		}
		// The file name alone does not establish the public key algorithm.
		pub := string(pubBytes)
		if err := images.ValidateUserAuthorizedKeysContent(".evo/id_ed25519.pub", pub); err != nil {
			return nil, "", err
		}
		return privPEM, pub, nil
	}

	// Generate new key pair.
	privPEM, pubKey, err = auth.GenerateSSHKeyPair()
	if err != nil {
		return nil, "", err
	}

	// Persist to disk: temporary file 0600 + rename, so the key is never
	// readable by others and an existing file or symlink lends nothing.
	if err := config.WriteFilePrivate(privPath, privPEM); err != nil {
		return nil, "", fmt.Errorf(i18n.T("write private key: %w", "запись закрытого ключа: %w"), err)
	}
	if err := config.WriteFileAtomic(pubPath, []byte(pubKey), 0o644); err != nil {
		return nil, "", fmt.Errorf(i18n.T("write public key: %w", "запись открытого ключа: %w"), err)
	}

	return privPEM, pubKey, nil
}

// ensureKeyDir creates the key directory 0700, or checks that the existing
// one is a real directory and tightens it to 0700.
func ensureKeyDir(dir string) error {
	st, err := os.Lstat(dir)
	switch {
	case os.IsNotExist(err):
		if err := config.MkdirPrivate(dir); err != nil {
			return fmt.Errorf(i18n.T("create key directory: %w", "создание каталога ключа: %w"), err)
		}
		return nil
	case err != nil:
		return fmt.Errorf(i18n.T("key directory: %w", "каталог ключа: %w"), err)
	case !st.IsDir():
		return clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("%s is not a directory (a symlink?); refusing to keep the SSH key there",
				"%s — не каталог (символическая ссылка?); хранить в нём SSH-ключ нельзя", dir),
			i18n.T("Remove it (it may have come with the repository) and run the command again",
				"Удалите его (он мог прийти вместе с репозиторием) и повторите команду"))
	}
	if config.PermissionsEnforced() && config.LooseMode(st.Mode()) {
		if err := os.Chmod(dir, 0o700); err != nil {
			return fmt.Errorf(i18n.T("restrict key directory: %w", "ограничение прав каталога ключа: %w"), err)
		}
	}
	// Windows: a directory made by an older version inherited the ACL of
	// the project folder. Best effort (FAT has no ACL to set): what stays
	// open is reported by sshKeyWarnings.
	if !config.PermissionsEnforced() && len(config.ForeignAccess(dir, true)) > 0 {
		_ = config.RestrictToOwner(dir, true)
	}
	return nil
}

// sshKeyWarnings reports a key directory or private key other users can
// reach. Only Windows ACLs are checked: on Unix ensureKeyDir makes the
// directory 0700, the key is written 0600 and a looser existing key is
// refused (checkPrivateKeyMode).
func sshKeyWarnings(projectDir string) []string {
	keyDir := config.DataDir(projectDir)
	var out []string
	for _, w := range []string{
		config.PrivateDirWarning(keyDir),
		config.PrivateFileWarning(filepath.Join(keyDir, "id_ed25519")),
	} {
		if w != "" {
			out = append(out, w)
		}
	}
	return out
}

// ignoreInGit puts a .gitignore with "*" into dir, so "git add ." in the
// project never picks up the private key, whatever the project's own
// .gitignore says. Best effort; an existing file (or symlink) is left alone.
func ignoreInGit(dir string) {
	f, err := os.OpenFile(filepath.Join(dir, ".gitignore"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	_, _ = f.WriteString("*\n")
	_ = f.Close()
}

// readKeyFile reads a key file that must be a regular file with one link,
// not a symlink or a hard link, and returns its mode for checkPrivateKeyMode.
func readKeyFile(path string) ([]byte, os.FileMode, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, 0, err
	}
	if !st.Mode().IsRegular() {
		return nil, 0, clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("%s is not a regular file (a symlink?); refusing to use it as the SSH key",
				"%s — не обычный файл (символическая ссылка?); как SSH-ключ он не используется", path),
			i18n.T("Remove it (it may have come with the repository) and run the command again: a new key is created",
				"Удалите его (он мог прийти вместе с репозиторием) и повторите команду: будет создан новый ключ"))
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = f.Close() }()
	fst, err := f.Stat()
	if err != nil {
		return nil, 0, err
	}
	if !os.SameFile(st, fst) {
		// Replaced between Lstat and Open: the file opened is not the one
		// checked above.
		return nil, 0, clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("%s changed while it was being read; refusing to use it as the SSH key",
				"%s изменился во время чтения; как SSH-ключ он не используется", path),
			i18n.T("Run the command again", "Повторите команду"))
	}
	// A hard link is a regular file for Lstat, yet the same data is reachable
	// by another path, which may be another user's file or someone else's key
	// planted next to the project (break r4, R4-9). evo writes the key with
	// rename, one link only.
	if n := linkCount(f, fst); n > 1 {
		return nil, 0, clerrors.New(clerrors.CodeConfigInvalid,
			i18n.Tf("%s has %d hard links: the same file is reachable by another path; refusing to use it as the SSH key",
				"у %s несколько жёстких ссылок (%d): тот же файл доступен по другому пути; как SSH-ключ он не используется", path, n),
			i18n.T("Remove it (it may have come from someone else) and run the command again: a new key is created. To reuse your own key, copy it (cp) instead of linking it",
				"Удалите его (он мог появиться не от вас) и повторите команду: будет создан новый ключ. Чтобы взять свой ключ, скопируйте его (cp), а не ссылайтесь на него"))
	}
	data, err := io.ReadAll(f)
	return data, fst.Mode(), err
}

// checkPrivateKeyMode refuses, as OpenSSH does ("UNPROTECTED PRIVATE KEY
// FILE"), a private key that group or others can access. evo writes the key
// 0600, so a looser one did not come from evo: most likely it was committed
// to a template repository and arrived with the clone (0644), and using it
// would put the template author's public key into the new VM's
// authorized_keys. Windows has no such mode bits: there the ACL is reported
// by sshKeyWarnings. Every path to the deploy key, CLI and MCP alike
// (deploy, deploy_plan, deploy_apply, logs), loads it through the engine's
// SSHKeyLoader, that is through loadOrGenerateSSHKey.
func checkPrivateKeyMode(path string, mode os.FileMode) error {
	if !config.PermissionsEnforced() || !config.LooseMode(mode) {
		return nil
	}
	return clerrors.New(clerrors.CodeConfigInvalid,
		i18n.Tf("UNPROTECTED PRIVATE KEY FILE: %s has permissions %04o and is accessible by group or others; refusing to use it",
			"НЕЗАЩИЩЁННЫЙ ЗАКРЫТЫЙ КЛЮЧ: у %s права %04o, он доступен группе или другим пользователям; использовать его нельзя",
			path, mode.Perm()),
		i18n.Tf("evo creates the key with mode 0600, so this one may have come with the repository: remove the key pair %s and %s.pub and run the command again (a new pair is created). If the key is your own, run: chmod 600 %s",
			"evo создаёт ключ с правами 0600, поэтому этот мог прийти вместе с репозиторием: удалите пару ключей %s и %s.pub и повторите команду (будет создана новая пара). Если ключ ваш, выполните: chmod 600 %s",
			path, path, path))
}

// projectConfigPath is the project file with per-project overrides. User
// settings and secrets live in the profile (see 'evo configure').
func projectConfigPath() string {
	return config.ProjectFile(".")
}

// handleError prints err to the printer's error writer: as text with the
// hint of the CLIError found anywhere in the wrap chain, or, in JSON mode,
// as {"error": {"code": N, "reason": "CODE", "message": "...", "hint": "...",
// "details": {...}}}. The details of a tool's error answer are all in the
// JSON; the text adds the one a person cannot get otherwise, the password
// evo generated for a VM the call left coming up (FB121-1).
func handleError(p *output.Printer, err error) {
	code := clerrors.ExitCode(err)
	var message, hint string
	var details map[string]any
	var cliErr *clerrors.CLIError
	var interrupted *interruptedVMError
	switch {
	case stderrors.As(err, &cliErr):
		details = cliErr.Details
	case stderrors.As(err, &interrupted):
		details = interrupted.details
	}
	switch {
	case code == clerrors.ExitInterrupted:
		message = i18n.T("interrupted", "прервано")
		// A request the interruption cut off fails as API_UNREACHABLE
		// ("IAM unreachable", a hint about the proxy and "interrupt signal
		// received"): that is Ctrl-C, not the network (QA-16).
		if cliErr != nil && cliErr.Code != clerrors.CodeAPIUnreachable {
			// e.g. deploy: which VM was left running and how to delete it.
			message += ": " + cliErr.Message
			hint = cliErr.Hint
		}
	case cliErr != nil:
		hint = cliErr.Hint
		if err == error(cliErr) {
			message = cliErr.Message
		} else {
			// Keep the context added by fmt.Errorf("...: %w").
			message = err.Error()
		}
	default:
		message = err.Error()
	}

	if p.IsJSON() {
		if st := provision.HTTPStatus(err); st != 0 && code != clerrors.ExitInterrupted {
			enriched := make(map[string]any, len(details)+3)
			for k, v := range details {
				enriched[k] = v
			}
			if st == http.StatusForbidden {
				if _, ok := enriched["access_denied"]; !ok {
					enriched["access_denied"] = true
				}
				if _, ok := enriched["http_status"]; !ok {
					enriched["http_status"] = st
				}
			}
			if _, ok := enriched["_untrusted"]; !ok {
				enriched["_untrusted"] = []string{"error"}
			}
			details = enriched
		}
		_ = p.JSONError(code, clerrors.Reason(err), message, hint, details)
		return
	}
	p.Errorf("%s", message)
	// The other refusals of the call, found with the first (a tool's
	// refusals): each on a line of its own; the hint below covers them.
	if refusals, _ := details["refusals"].([]any); len(refusals) > 1 {
		for _, r := range refusals[1:] {
			if m, _ := r.(map[string]any); m != nil {
				if e, _ := m["error"].(string); e != "" {
					p.Errorf("%s", e)
				}
			}
		}
	}
	if pw, _ := details["password"].(string); pw != "" {
		p.Errorf("%s", vmPasswordLine(pw))
	}
	if path, _ := details["access_file"].(string); path != "" {
		p.Errorf("%s", vmAccessFileLine(path))
	}
	for _, line := range vmAccessFilesLines(details["access_files"]) {
		p.Errorf("%s", line)
	}
	if line := portRulePartialLine(details); line != "" {
		p.Errorf("%s", line)
		if warn, _ := details["warning"].(string); warn != "" {
			p.Errorf("%s", warn)
		}
	} else if cliErr != nil && cliErr.Code == clerrors.CodeAPIError {
		// A lost create may have succeeded. Keep the read-before-retry
		// warning carried by the structured answer in human output too.
		if warn, _ := details["warning"].(string); warn != "" && warn != message && warn != hint {
			p.Warning(warn)
		}
	}
	// --verbose: the underlying cause too (SSH exit status, HTTP error),
	// which the message and hint summarise (QA r4 Q14).
	if flagVerbose && cliErr != nil && cliErr.Err != nil {
		p.Errorf(i18n.T("cause: %s", "причина: %s"), cliErr.Err)
	}
	if hint != "" {
		p.Hint(hint)
	}
}

// portRulePartialLine summarizes confirmed created or deleted rule IDs and the
// target security group ID when open_ports or close_ports ends partially.
func portRulePartialLine(details map[string]any) string {
	if details == nil || details["status"] != "partial" {
		return ""
	}
	sgID, _ := details["security_group_id"].(string)
	if sgID == "" {
		return ""
	}
	for _, spec := range []struct {
		key, en, ru string
	}{
		{"created_rules", "confirmed created rule IDs", "подтверждённые ID созданных правил"},
		{"deleted_rules", "confirmed deleted rule IDs", "подтверждённые ID удалённых правил"},
	} {
		raw, ok := details[spec.key].([]any)
		if !ok {
			continue
		}
		var parts []string
		for _, item := range raw {
			m, _ := item.(map[string]any)
			id, _ := m["id"].(string)
			if id == "" {
				continue
			}
			if port, ok := m["port"].(float64); ok && port > 0 {
				parts = append(parts, fmt.Sprintf("%s (%s %d)", output.SanitizeCell(id), i18n.T("port", "порт"), int(port)))
			} else {
				parts = append(parts, output.SanitizeCell(id))
			}
		}
		summary := i18n.T("none", "нет")
		if len(parts) > 0 {
			summary = strings.Join(parts, ", ")
		}
		return i18n.Tf("security group %s: %s: %s", "группа безопасности %s: %s: %s",
			output.SanitizeCell(sgID), i18n.T(spec.en, spec.ru), summary)
	}
	return ""
}

// --- verify ---

func newVerifyCmd() *cobra.Command {
	return &cobra.Command{
		Use:  "verify",
		Args: noArgs,
		Short: i18n.T("Run health checks against the deployed application (exit 1 if unhealthy, 4 if nothing is deployed)",
			"Проверить, отвечает ли приложение (код 1 — не отвечает, 4 — ничего не развёрнуто)"),
		Long: i18n.T(`Run health checks against the deployed application: a TCP connect to each
port the compose file publishes, then HTTP (or HTTPS). An HTTP answer 2xx or
3xx is healthy, and so is a port that accepts connections but does not speak
HTTP (a database, a cache).

With --json: an array with one object per port, keys port, status_code (0
without an HTTP answer), healthy, latency_ms, error (only when the check
failed) and protocol ("http", "https", "tcp", or "" when nothing answered).`,
			`Проверить развёрнутое приложение: TCP-соединение с каждым портом, который
публикует compose-файл, затем HTTP (или HTTPS). Ответ HTTP 2xx или 3xx —
работает; порт, который принимает соединения, но не говорит по HTTP (база
данных, кэш), — тоже.

С --json — массив, по объекту на порт, с ключами port, status_code (0 без
ответа HTTP), healthy, latency_ms, error (только если проверка не прошла) и
protocol ("http", "https", "tcp" или "", если ничего не ответило).`),
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, err := buildEngine(map[string]any{})
			if err != nil {
				return err
			}
			return eng.Verify(cmd.Context())
		},
	}
}

// --- init ---

func newInitCmd() *cobra.Command {
	var (
		nonInteractive bool
		image          string
	)

	cmd := &cobra.Command{
		Use:  "init",
		Args: noArgs,
		Short: i18n.T("Create .evo.yaml with a zone and image chosen from the Cloud.ru API",
			"Создать .evo.yaml с зоной и образом из API Cloud.ru"),
		Long: i18n.T(`Create .evo.yaml for this project.

The availability zone and the boot image are listed from the Cloud.ru API
(credentials required). On a terminal you choose from a numbered list.
Zones where the project has a subnet come first (deploy cannot plug a VM in
elsewhere): among them the zone the zone list marks default (evo vm zones),
else the zone of the project's main subnet. Zones may differ in
availability: if VMs are not created in one, choose another. With
--non-interactive or without a terminal the first zone and
the newest plain Ubuntu (else Debian) image are taken, and the choice is
printed. --image takes the image by name (any case) or UUID
instead: a name is written to .evo.yaml as the catalogue spells it (image:),
a UUID as image_id:. deploy needs Ubuntu or Debian: Astra Linux, Alt and
RED OS images are refused (create a plain VM from them: evo vm create).`, `Создать .evo.yaml для этого проекта.

Зона доступности и загрузочный образ берутся из API Cloud.ru (нужен ключ
доступа). На терминале их выбирают из нумерованного списка. Первыми идут
зоны, где у проекта есть подсеть (в другую deploy ВМ не подключит): из них
зона, которую список зон отмечает основной (evo vm zones), иначе зона
основной подсети проекта. Зоны могут отличаться по доступности: если ВМ в
одной не создаются, выберите другую. С --non-interactive или без терминала берутся первая зона и самый
новый обычный образ Ubuntu (если его нет — Debian), выбор печатается. --image задаёт образ по имени (регистр не важен) или UUID: имя
пишется в .evo.yaml так, как в каталоге (image:), UUID — как image_id:.
deploy нужен Ubuntu или Debian: образы Astra Linux, Альт и РЕД ОС
отклоняются (ВМ из них создаёт evo vm create).`),
		RunE: func(cmd *cobra.Command, args []string) error {
			eng, err := toolEngine(map[string]any{})
			if err != nil {
				return err
			}
			return eng.Init(cmd.Context(), engine.InitOptions{
				Path:           ".evo.yaml",
				NonInteractive: nonInteractive,
				Image:          image,
				DryRun:         flagDryRun,
			})
		},
	}

	cmd.Flags().BoolVar(&nonInteractive, "non-interactive", false, i18n.T("Take the first zone (the default zone of the zone list, if the project has a subnet there) and the preferred image without asking",
		"Без вопросов взять первую зону (основную зону списка зон, если в ней есть подсеть проекта) и предпочтительный образ"))
	cmd.Flags().StringVar(&image, "image", "", i18n.T("Boot image by name or UUID (evo image list) instead of the newest Ubuntu",
		"Загрузочный образ по имени или UUID (evo image list) вместо самого нового Ubuntu"))

	return cmd
}

// --- version ---

func newVersionCmd() *cobra.Command {
	return &cobra.Command{
		Use:  "version",
		Args: noArgs,
		Short: i18n.T("Print the version, commit, build date, Go version and platform",
			"Версия, коммит, дата сборки, версия Go и платформа"),
		RunE: func(cmd *cobra.Command, args []string) error {
			return printVersion(cmd.OutOrStdout(), flagJSON, currentVersion())
		},
	}
}

// noEmptyValueAnnotation marks a flag whose empty value would be read as
// «no flag»: another profile, no limit of projects, every group (D89;
// «Риск», conclusion 38). Given empty — --flag= or a template's empty
// variable — it is USAGE before the command starts.
const noEmptyValueAnnotation = "evo_no_empty_value"

// noEmptyValue marks the flags of fs named.
func noEmptyValue(fs *pflag.FlagSet, names ...string) {
	for _, n := range names {
		if err := fs.SetAnnotation(n, noEmptyValueAnnotation, []string{"true"}); err != nil {
			panic(err) // a flag not declared: a mistake of the code
		}
	}
}

// scopeFlags name where a write goes: an empty one moved it to the
// project or the zone of the profile (D89, the owner's decision 10.11 on
// conclusion 53 of «Риск»). Wherever they are declared — the global
// scope, a command's own, a tool's argument — they are marked.
var scopeFlags = []string{"project-id", "region", "zone"}

// noEmptyScope marks the scope flags fs declares.
func noEmptyScope(fs *pflag.FlagSet) {
	for _, n := range scopeFlags {
		if fs.Lookup(n) != nil {
			noEmptyValue(fs, n)
		}
	}
}

// emptyFlagGiven is USAGE for a marked flag given with an empty value: a
// string of spaces, or a list with no item but spaces.
func emptyFlagGiven(cmd *cobra.Command) error {
	var err error
	cmd.Flags().Visit(func(f *pflag.Flag) {
		if err != nil || f.Annotations[noEmptyValueAnnotation] == nil {
			return
		}
		values := []string{f.Value.String()}
		if sv, ok := f.Value.(pflag.SliceValue); ok {
			values = sv.GetSlice()
		}
		for _, v := range values {
			if strings.TrimSpace(v) != "" {
				return
			}
		}
		err = clerrors.New(clerrors.CodeUsage,
			i18n.Tf("--%s is given with an empty value", "--%s задан с пустым значением", f.Name),
			i18n.Tf("Give a value or drop the flag: an empty --%s is not read as no flag (a template may have put an empty variable there).",
				"Задайте значение или уберите флаг: пустой --%s не читается как его отсутствие (шаблон мог подставить пустую переменную).", f.Name))
	})
	return err
}
