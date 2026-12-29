// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	stderrors "errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/agentconf"
	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// evo agent connects evo to an AI agent (docs/internal/agent-setup/spec.md):
// setup writes the evo MCP server into the configuration of the agent's
// MCP client, skill prints the rules of evo for the agent. Both are local
// commands: they write or print files of the user's machine, which an MCP
// server has no business doing.

func newAgentCmd() *cobra.Command {
	cmd := asGroup(&cobra.Command{
		Use:   "agent",
		Short: i18n.T("Connect evo to an AI agent: its MCP client and the rules for the agent", "Подключить evo к ИИ-агенту: MCP-клиент и правила для агента"),
	})
	cmd.AddCommand(newAgentSetupCmd(), newAgentSkillCmd())
	return cmd
}

func newAgentSkillCmd() *cobra.Command {
	var readOnly bool
	var group string
	cmd := &cobra.Command{
		Use:   "skill",
		Short: i18n.T("Print the rules of evo for an AI agent (SKILL.md)", "Правила работы с evo для ИИ-агента (SKILL.md)"),
		Long: i18n.T(`Print the rules of evo for an AI agent, as SKILL.md: always --json, what exit
code 3 and the field approval mean, --dry-run before a change, which answers
are text or untrusted, the tool groups. The rules are built from the tool
registry of this binary; docs/agent-skill.md is the same text. With --json:
{"skill": "<the text>"}. --read-only gives the same rules as 'evo agent setup
--read-only --skill'. They forbid changes even when running evo in a terminal.
With --group, --read-only limits built-in gateway cards to reads.
Other group cards remain complete.

'evo agent setup --skill' puts them where the client reads them.`,
			`Печатает правила работы с evo для ИИ-агента в виде SKILL.md: всегда --json,
что значат код выхода 3 и поле approval, --dry-run перед изменением, какие
ответы — текст или недоверенные данные, группы инструментов. Правила
собираются из реестра инструментов этого бинаря; docs/agent-skill.md — тот же
текст. Текст английский: его читает агент. С --json: {"skill": "<текст>"}.
--read-only даёт те же правила, что и 'evo agent setup --read-only --skill'.
Они запрещают изменения и через консольную утилиту. Вместе с --group
флаг --read-only оставляет в карточках встроенного шлюза только чтения.
Остальные карточки выводятся целиком.

'evo agent setup --skill' кладёт их туда, где их читает клиент.`),
		Example: `  evo agent skill
  evo agent skill --read-only > AGENTS.md
  evo agent skill --group pg`,
		Args: noArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			text := agentSkill(cmd.Root(), readOnly)
			if cmd.Flags().Changed("group") {
				if readOnly && gateway.IsEmbedded(group) {
					// Built-in gateway cards share the MCP read-only view.
					restrictModuleCards(registryOf(cmd), false)
				} else if readOnly {
					// Older groups keep the complete terminal card and its
					// warning for compatibility (release audit rc.1, A19-25).
					printWarnings(cmdPrinter(cmd), []string{i18n.T(
						"--read-only does not apply to --group: the card lists every tool of the group; a read-only agent calls only the ones that change nothing",
						"--read-only не действует вместе с --group: в карточке все инструменты группы; агент только для чтения вызывает лишь те, что ничего не меняют")})
				}
				// The card is the answer of the tool agent_skill, as the
				// MCP server gives it — with the commands, for a terminal.
				answer, err := callEngineTool(cmd, "agent_skill", map[string]any{"group": group}, &tools.Caller{})
				if err != nil {
					var ce *clerrors.CLIError
					if stderrors.As(err, &ce) && ce.Code == clerrors.CodeUsage {
						return moduleLookupError(cmd, ce.Message, ce.Hint)
					}
					return err
				}
				if cmdPrinter(cmd).IsJSON() {
					_, err := fmt.Fprintln(cmd.OutOrStdout(), answer)
					return err
				}
				text, _ = parseObject(answer)["skill"].(string)
			} else if p := cmdPrinter(cmd); p.IsJSON() {
				return p.JSON(map[string]string{"skill": text})
			}
			_, err := io.WriteString(cmd.OutOrStdout(), text)
			return err
		},
	}
	cmd.Flags().StringVar(&group, "group", "", i18n.T("Print the card of a tool group instead: its tools, commands, where ids come from, what deletes what a create makes",
		"Напечатать карточку группы инструментов: инструменты, команды, откуда id, чем удаляется созданное"))
	cmd.Flags().BoolVar(&readOnly, "read-only", false, i18n.T("Forbid the agent to change the cloud even when running evo in a terminal",
		"Правила агента, который ничего не меняет в облаке, в том числе через консольную утилиту"))
	_ = cmd.RegisterFlagCompletionFunc("group", func(cmd *cobra.Command, _ []string, _ string) ([]cobra.Completion, cobra.ShellCompDirective) {
		return registryOf(cmd).Groups(), cobra.ShellCompDirectiveNoFileComp
	})
	return engineCmd(cmd, "agent_skill")
}

type agentSetupOptions struct {
	client   string
	scope    string
	toolsets []string
	readOnly bool
	httpURL  string
	print    string
	skill    bool
	// skillOnly: write the rules alone, never the client's entry (agent
	// run M2, Ц-1: a server already set up with other toolsets).
	skillOnly bool
	force     bool
	// readOnlySet: --read-only was given, so the client's default does
	// not count.
	readOnlySet bool
}

func newAgentSetupCmd() *cobra.Command {
	var o agentSetupOptions
	cmd := &cobra.Command{
		Use:   "setup --client <client>",
		Short: i18n.T("Add the evo MCP server to the configuration of an MCP client", "Добавить MCP-сервер evo в настройки MCP-клиента"),
		Long:  agentSetupHelp(),
		Example: `  evo agent setup --client claude-code --dry-run
  evo agent setup --client cursor --scope user --yes
  evo agent setup --client opencode --skill
  evo agent setup --client codex --toolsets deploy,vm,vpc,k8s
  evo agent setup --client gigaagent
  evo agent setup --client vscode --http http://127.0.0.1:8080/mcp
  evo agent setup --print json`,
		Args: func(cmd *cobra.Command, args []string) error {
			if cmd.Flags().Changed("modules") || cmd.Flags().Changed("module-token-source") {
				return clerrors.New(clerrors.CodeUsage,
					i18n.T("In 1.11 'evo agent setup' does not add --modules or --module-token-source automatically",
						"В версии 1.11 'evo agent setup' не добавляет --modules и --module-token-source автоматически"),
					i18n.T("See the .mcp.json example in docs/mcp.md.", "Пример .mcp.json приведён в docs/mcp.md."))
			}
			return noArgs(cmd, args)
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			o.readOnlySet = cmd.Flags().Changed("read-only")
			return runAgentSetup(cmd, o)
		},
	}
	f := cmd.Flags()
	f.StringVar(&o.client, "client", "", i18n.T("MCP client: "+strings.Join(clientNames(), ", "), "MCP-клиент: "+strings.Join(clientNames(), ", ")))
	f.StringVar(&o.scope, "scope", "", i18n.T("Whose configuration: project (the working directory; the default) or user (the home directory; the default for codex)",
		"Чьи настройки: project (текущий каталог; по умолчанию) или user (домашний каталог; по умолчанию у codex)"))
	f.StringSliceVar(&o.toolsets, "toolsets", defaultToolsets, i18n.T("Tool groups the agent sees (comma-separated; all: every group; see 'evo tools list')",
		"Группы инструментов, которые видит агент (через запятую; all — все; группы — в 'evo tools list')"))
	noEmptyValue(f, "toolsets")
	f.BoolVar(&o.readOnly, "read-only", false, i18n.T("Run the server with --read-only: no change in the cloud, no secret (default for gigaagent)",
		"Запускать сервер с --read-only: без изменений в облаке и без секретов (у gigaagent — по умолчанию)"))
	f.StringVar(&o.httpURL, "http", "", i18n.T("Reach a running 'evo mcp --http' server at this URL instead of starting evo (e.g. http://127.0.0.1:8080/mcp)",
		"Подключаться к запущенному серверу 'evo mcp --http' по этому адресу, а не запускать evo (например, http://127.0.0.1:8080/mcp)"))
	f.StringVar(&o.print, "print", "", i18n.T("Print the entry as json or toml and write nothing (for a client not listed)",
		"Напечатать запись в формате json или toml и ничего не записывать (для клиента не из списка)"))
	f.BoolVar(&o.skill, "skill", false, i18n.T("Also write the rules of evo for the agent (SKILL.md or a section of AGENTS.md)",
		"Записать и правила работы с evo для агента (SKILL.md или раздел AGENTS.md)"))
	f.BoolVar(&o.skillOnly, "skill-only", false, i18n.T("Write only the rules of evo for the agent; leave the client's evo entry as it is",
		"Записать только правила работы с evo для агента; запись evo в настройках клиента не трогать"))
	f.BoolVar(&o.force, "force", false, i18n.T("Replace an evo entry that differs from this one",
		"Заменить запись evo, которая отличается от этой"))
	_ = cmd.RegisterFlagCompletionFunc("client", func(*cobra.Command, []string, string) ([]string, cobra.ShellCompDirective) {
		return clientNames(), cobra.ShellCompDirectiveNoFileComp
	})
	_ = cmd.RegisterFlagCompletionFunc("scope", cobra.FixedCompletions([]string{string(scopeProject), string(scopeUser)}, cobra.ShellCompDirectiveNoFileComp))
	_ = cmd.RegisterFlagCompletionFunc("print", cobra.FixedCompletions([]string{string(formatJSON), string(formatTOML)}, cobra.ShellCompDirectiveNoFileComp))
	return cmd
}

// agentSetupHelp is the long help, with the table of the clients.
func agentSetupHelp() string {
	width := 0
	for _, c := range agentClients {
		if f, ok := c.config[scopeProject]; ok {
			width = max(width, len(f.shown()))
		}
	}
	var rows strings.Builder
	for _, c := range agentClients {
		project, user := c.config[scopeProject], c.config[scopeUser]
		switch {
		case len(c.config) == 0:
			fmt.Fprintf(&rows, "  %-12s %s\n", c.name, i18n.T("printed: the agent's mcp.json is on its own machine", "печатается: mcp.json агента — на его машине"))
		case user.rel == "":
			fmt.Fprintf(&rows, "  %-12s %s\n", c.name, project.shown())
		case len(c.systems) > 0:
			fmt.Fprintf(&rows, "  %-12s %-*s  %s (%s)\n", c.name, width, project.shown(), user.shown(), c.systemNames())
		default:
			fmt.Fprintf(&rows, "  %-12s %-*s  %s\n", c.name, width, project.shown(), user.shown())
		}
	}
	return i18n.Tf(`Add the evo MCP server to the configuration file of an MCP client.

The file is merged, not overwritten: other servers and keys stay as they are.
The command shows the diff and asks before it writes; without a terminal it
needs --yes (else exit code 3), --dry-run only shows the diff. An evo entry
that differs from this one is replaced only with --force (else exit code 1);
a broken file is left alone (exit code 2, with the line). The write is atomic
and keeps the file's mode; a new file gets 0600. The Cloud.ru key is not
written: the server takes it from the profile of 'evo configure'. Without a
key, --dry-run shows a warning and writing a local server entry exits with code 2.

Clients and their files (--scope project, the default; --scope user, the
default for codex):
%s

Another client: --print json or --print toml prints a valid document on stdout
and writes nothing. Without --client, --print json uses the common
mcpServers.<name> schema ({"command": "evo", "args": [...]}), and --print toml
uses [mcp_servers.<name>]. With --client <client>, --print in that client's
format (json, or toml for codex) prints its own schema; in the other format it
places that client's entry fields (including a full path or transport type)
under mcpServers.<name> or [mcp_servers.<name>]:
  mcpServers.<name>    "command" + "args"                      (--print json)
  servers.<name>       "type": "stdio", "command" + "args"     (--client vscode --print json)
  mcp.servers.<name>   "type": "local", "command": [cmd, ...]  (--client opencode --print json)
  [mcp_servers.<name>] command + args in TOML                  (--print toml)
If your client uses another schema, keep the same command and arguments
(--profile, mcp, --read-only, --toolsets) and place them under the root key,
transport type and command form (string command + args array, or one command
array) that your client expects.

The agent sees the groups %s
unless --toolsets says otherwise (all: every group). --read-only, the default
for gigaagent, makes the server refuse every change and secret, and the rules
of --skill forbid changes even when running evo in a terminal. The flag limits
only the server. An agent nobody watches also needs a key with a viewer role
only. --http URL connects the client to a running 'evo mcp --http'
server; the file names $%s instead of holding the token.

--skill also writes the rules of evo for the agent ('evo agent skill'):
.claude/skills/evo/SKILL.md for claude-code, a section of AGENTS.md (GEMINI.md
for gemini) for the others. The rules are evo's: the next run puts the rules
of this evo there, without --force. --skill-only writes the rules alone and
leaves the client's evo entry as it is (a server set up with other toolsets).`,
		`Добавить MCP-сервер evo в файл настроек MCP-клиента.

Файл дополняется, а не перезаписывается: другие серверы и ключи остаются как
были. Перед записью команда показывает diff и спрашивает; без терминала нужен
--yes (иначе код выхода 3), --dry-run только показывает diff. Запись evo,
которая отличается от этой, заменяется только с --force (иначе код 1); битый
файл не трогается (код 2, с номером строки). Запись атомарная и сохраняет права
файла; новый файл — с правами 0600. Ключ Cloud.ru в файл не пишется: сервер
берёт его из профиля 'evo configure'. Без ключа --dry-run выводит предупреждение,
а запись настроек локального сервера завершается с кодом 2.

Клиенты и их файлы (--scope project — по умолчанию; --scope user — по
умолчанию у codex):
%s

Другой клиент: --print json или --print toml печатает готовый документ в stdout
и ничего не пишет на диск. Без --client флаг --print json выводит общую схему
mcpServers.<имя> ({"command": "evo", "args": [...]}), а --print toml —
[mcp_servers.<имя>]. С --client <клиент> флаг --print в родном формате клиента
(json, а у codex — toml) печатает его собственную схему; в другом формате
помещает поля записи этого клиента (включая полный путь или тип транспорта) в
общую секцию mcpServers.<имя> или [mcp_servers.<имя>]:
  mcpServers.<имя>     "command" + "args"                      (--print json)
  servers.<имя>        "type": "stdio", "command" + "args"     (--client vscode --print json)
  mcp.servers.<имя>    "type": "local", "command": [cmd, ...]  (--client opencode --print json)
  [mcp_servers.<имя>]  command + args в TOML                   (--print toml)
Если у клиента своя схема, сохраните команду и все аргументы (--profile, mcp,
--read-only, --toolsets) и перенесите их в обёртку, поле типа транспорта и
форму команды (строка command + массив args либо единый массив command),
которые ждёт ваш клиент.

Агент видит группы %s,
если --toolsets не задаёт другие (all — все группы).
--read-only (у gigaagent — по умолчанию): сервер отклоняет любые изменения и
секреты, а правила --skill запрещают изменения и через консольную утилиту.
Флаг ограничивает только сервер. Агенту без присмотра нужен ключ только с ролью
наблюдателя. --http URL подключает клиент к запущенному
серверу 'evo mcp --http'; в файле — ссылка на $%s, а не сам токен.

--skill дополнительно записывает правила работы с evo для агента ('evo agent
skill'): .claude/skills/evo/SKILL.md для claude-code, раздел AGENTS.md
(GEMINI.md для gemini) для остальных. Правила принадлежат evo: следующий
запуск кладёт туда правила этой версии evo, без --force. --skill-only пишет только
правила и оставляет запись evo в настройках клиента как есть (сервер, уже
подключённый с другими группами инструментов).`,
		strings.TrimRight(rows.String(), "\n"), strings.Join(defaultToolsets, ","), envBearerToken)
}

// shown is the file as the help names it: relative to the project, under ~,
// ~/.config or the user configuration directory.
func (f clientFile) shown() string {
	rel := f.rel
	if strings.HasSuffix(rel, ".json") && f.alt == rel+"c" {
		rel += "(c)"
	}
	switch f.base {
	case inHome:
		return "~/" + rel
	case inXDGConfig:
		return "~/.config/" + rel
	case inUserConfig:
		return i18n.T("<user config dir>/", "<каталог настроек>/") + rel
	}
	return rel
}

// agentServer is the server the entry starts or reaches, and how.
type agentServer struct {
	spec     serverSpec
	toolsets []string // nil: every group
	readOnly bool
}

// server checks the server options against the client.
func (o agentSetupOptions) server(c agentClient) (agentServer, error) {
	if o.httpURL != "" {
		if err := checkHTTPGroups(o.toolsets); err != nil {
			return agentServer{}, err
		}
	}
	groups, err := tools.ParseToolsets(o.toolsets)
	if err != nil {
		return agentServer{}, clerrors.Wrap(clerrors.CodeUsage, i18n.Tf("--toolsets: %v", "--toolsets: %v", err),
			i18n.T("Groups are listed by 'evo tools list'.", "Группы — в выводе 'evo tools list'."), err)
	}
	if c.fullPath {
		// The entry names this evo by its path: without it there is
		// nothing true to write.
		if _, err := executable(); err != nil {
			return agentServer{}, clerrors.Wrap(clerrors.CodeUsage,
				i18n.Tf("the path of this evo is unknown (%v); %s needs it", "путь к этому evo неизвестен (%v); он нужен %s", err, c.title),
				i18n.T("Print the entry with --print json and put the full path of evo in \"command\".",
					"Напечатайте запись (--print json) и укажите полный путь к evo в \"command\"."), err)
		}
	}
	s := agentServer{toolsets: groups, readOnly: c.readOnly}
	if o.readOnlySet {
		s.readOnly = o.readOnly
	}
	if o.httpURL == "" {
		s.spec.args = s.mcpArgs()
		return s, nil
	}
	if c.stdioOnly {
		return agentServer{}, clerrors.New(clerrors.CodeUsage,
			i18n.Tf("%s starts only the servers of its file; --http is not one of them", "%s запускает только серверы из своего файла; --http к ним не относится", c.title),
			i18n.Tf("Leave out --http: %s will start evo itself. A running 'evo mcp --http' server is connected in the settings of %s.",
				"Уберите --http: %s запустит evo сам. Запущенный сервер 'evo mcp --http' подключается в настройках %s.", c.title, c.title))
	}
	if u, err := url.Parse(o.httpURL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return agentServer{}, clerrors.New(clerrors.CodeUsage,
			i18n.T("--http is not an http(s) URL", "--http — не адрес http(s)"),
			i18n.T("Give the MCP endpoint of the server, e.g. --http http://127.0.0.1:8080/mcp",
				"Укажите адрес MCP сервера, например --http http://127.0.0.1:8080/mcp"))
	}
	s.spec.url = o.httpURL
	return s, nil
}

// releasedEntry tells the client's file whose evo entry is the one the
// released evo wrote with the same options and its default groups; nil
// when the client had no entry in that release or the entry does not name
// the groups (--http).
func (c agentClient) releasedEntry(s agentServer) func(old []byte) bool {
	if !c.legacyDefault || s.spec.url != "" || !slices.Equal(s.toolsets, defaultToolsets) {
		return nil
	}
	s.toolsets = releasedDefaultToolsets
	s.spec.args = s.mcpArgs()
	prev, _ := c.entry(s.spec)
	return func(old []byte) bool {
		r, err := c.merge(old, prev)
		return err == nil && r.State == agentconf.Same
	}
}

// mcpArgs are the arguments the client starts evo with: the profile,
// 'mcp' and the server's flags.
func (s agentServer) mcpArgs() []string {
	return append(append(profileArgs(), "mcp"), s.serverFlags()...)
}

// profileArgs name the profile, unless it is the default one: the client
// may not pass CLOUDRU_PROFILE on to evo.
func profileArgs() []string {
	if name, _ := config.ProfileName(flagProfile); name != config.DefaultProfile {
		return []string{"--profile", name}
	}
	return nil
}

// serverFlags are the flags of 'evo mcp' that limit what the agent gets.
func (s agentServer) serverFlags() []string {
	var flags []string
	if s.readOnly {
		flags = append(flags, "--read-only")
	}
	if s.toolsets != nil {
		flags = append(flags, "--toolsets", strings.Join(s.toolsets, ","))
	}
	return flags
}

// scopeFor is the scope to write: --scope when given and the client has
// it, else the client's default or, without a file there, its only one.
func (c agentClient) scopeFor(scope string) (agentScope, error) {
	have := c.scopes()
	given := scope != ""
	want := agentScope(scope)
	if !given {
		want = c.defaultScope()
	}
	if want != scopeProject && want != scopeUser {
		return "", clerrors.New(clerrors.CodeUsage, i18n.T("--scope: project or user", "--scope: project или user"), "")
	}
	switch {
	case slices.Contains(have, want):
		return want, nil
	case !given && len(have) > 0:
		return have[0], nil
	}
	return "", clerrors.New(clerrors.CodeUsage,
		i18n.Tf("%s has no %s configuration", "у %s нет настроек уровня %s", c.title, want),
		i18n.Tf("Leave out --scope, or print the entry: --print %s", "Уберите --scope или напечатайте запись: --print %s", c.format))
}

// agentTarget is a file the setup writes, and how evo's part goes in.
type agentTarget struct {
	root *os.Root
	path string
	// shadowed is a paired base file in the same directory (e.g. opencode.json
	// beside opencode.jsonc) whose active evo entry is consulted when path has
	// no evo entry yet, and rechecked before writing.
	shadowed    string
	altGuard    string
	mergePaired func(target, base []byte, baseExists bool) (agentconf.PairedResult, bool, error)
	// mode is the mode of a new file: 0600 for a client's configuration
	// (the user may add a token to it), 0644 for the rules, a file of the
	// project like any other. A file that is there keeps its own.
	mode   fs.FileMode
	merge  func(old []byte) (agentconf.Result, error)
	redact func(data []byte) []byte
	// generated: evo's part is generated by evo (the rules), so a newer
	// one replaces it without --force, after the diff and consent; an evo
	// entry of a client's file may be the user's choice.
	generated bool
	// released tells an entry a released evo wrote with its own defaults:
	// it is evo's, as generated is; nil for a target with none.
	released func(old []byte) bool
}

// agentChange is a target as read, with evo's part put in.
type agentChange struct {
	agentTarget
	old          []byte
	exists       bool
	perm         fs.FileMode
	result       agentconf.Result
	shadowOld    []byte
	shadowExists bool
	shadowCopied bool
	shadowPath   string
	shadowPlain  []byte
}

func runAgentSetup(cmd *cobra.Command, o agentSetupOptions) error {
	var c agentClient
	var ok bool
	if o.client == "" && o.print != "" {
		if o.print != string(formatJSON) && o.print != string(formatTOML) {
			return clerrors.New(clerrors.CodeUsage, i18n.T("--print: json or toml", "--print: json или toml"), "")
		}
		c, ok = genericClient(configFormat(o.print)), true
	} else {
		c, ok = lookupClient(o.client)
	}
	if !ok {
		msg := i18n.T("--client is required", "нужен --client")
		if o.client != "" {
			msg = i18n.T("unknown client", "неизвестный клиент")
		}
		return clerrors.New(clerrors.CodeUsage, msg,
			i18n.Tf("Clients: %s. Another one: --print json gives the common mcpServers form, --print toml gives [mcp_servers] (see --help for other schemas).",
				"Клиенты: %s. Для другого клиента: --print json даёт общую схему mcpServers, --print toml — [mcp_servers] (другие схемы — в --help).", strings.Join(clientNames(), ", ")))
	}
	if o.skillOnly && o.force {
		return clerrors.New(clerrors.CodeUsage, i18n.T("--skill-only leaves the client's entry, --force replaces it", "--skill-only оставляет запись клиента, а --force её заменяет"),
			i18n.T("Pass one of them.", "Передайте один из них."))
	}
	o.skill = o.skill || o.skillOnly
	srv, err := o.server(c)
	if err != nil {
		return err
	}
	printer := cmdPrinter(cmd)
	if !o.skillOnly {
		// Before the diff and its question: the person sees which key the
		// agent gets while it can still be changed (R-72).
		if w := agentProfileWarning(); w != "" {
			printer.Warning(w)
		}
	}
	format := o.print
	if format == "" && len(c.config) > 0 && len(c.files()) == 0 {
		// A client with a file, but no build for this system: no file
		// to write and no client to read the entry.
		return clerrors.New(clerrors.CodeUsage,
			i18n.Tf("%s has no build for %s", "у %s нет сборки для %s", c.title, hostOS),
			i18n.Tf("%s runs on %s. To see the entry anyway: --print json.", "%s работает на %s. Посмотреть запись всё равно: --print json.", c.title, c.systemNames()))
	}
	if format == "" && len(c.files()) == 0 {
		format = string(c.format) // the client's file is not on this machine
	}
	if format != "" {
		if o.skill {
			return clerrors.New(clerrors.CodeUsage, i18n.T("--skill writes a file, --print writes none", "--skill пишет файл, а --print не пишет ничего"),
				i18n.T("Print the rules with 'evo agent skill'.", "Правила печатает 'evo agent skill'."))
		}
		if o.scope != "" {
			if o.scope != string(scopeProject) && o.scope != string(scopeUser) {
				return clerrors.New(clerrors.CodeUsage, i18n.T("--scope: project or user", "--scope: project или user"), "")
			}
			if c.name != "" && len(c.config) > 0 {
				if _, hasScope := c.config[agentScope(o.scope)]; !hasScope {
					return clerrors.New(clerrors.CodeUsage,
						i18n.Tf("%s has no %s configuration", "у %s нет настроек уровня %s", c.title, o.scope),
						i18n.Tf("Leave out --scope, or print the entry without --scope: --print %s", "Уберите --scope или напечатайте запись без --scope: --print %s", format))
				}
			}
		}
		return printAgentEntry(cmd, printer, c, srv, format, o.scope)
	}

	scope, err := c.scopeFor(o.scope)
	if err != nil {
		return err
	}
	if srv.spec.url == "" && !o.skillOnly {
		// A preview needs no key. The local server that the client starts
		// does, so require one before writing the entry.
		cfg, err := resolveConfig(printer, map[string]any{})
		if err != nil {
			return err
		}
		if cfg.KeyID == "" || cfg.Secret == "" {
			if !flagDryRun {
				return auth.ErrNoCredentials()
			}
			printer.Warning(i18n.T("No Cloud.ru key is configured. Run 'evo configure' before writing the settings or starting the client.",
				"Ключ Cloud.ru ещё не настроен. Выполните 'evo configure' перед записью настроек или запуском клиента."))
		}
	}
	entry, placeholder := c.entry(srv.spec)
	var rules *cobra.Command // the tree the rules are built from, with --skill
	if o.skill {
		rules = cmd.Root()
	}
	root, err := c.files()[scope].base.openAgentRoot()
	if err != nil {
		return err
	}
	defer root.Close()
	targets, err := c.targets(root, scope, entry, rules, srv)
	if err != nil {
		return err
	}
	targets[0].released = c.releasedEntry(srv)
	changes := make([]agentChange, 0, len(targets))
	for _, t := range targets {
		if o.skillOnly && !t.generated {
			continue // the client's entry: --skill-only leaves it
		}
		ch, err := readChange(t)
		if err != nil {
			return err
		}
		changes = append(changes, ch)
	}
	changed, err := applyAgentChanges(cmd, printer, c, scope, changes, o.force)
	if err != nil || flagDryRun && changed {
		return err // --dry-run: the diff is all there is
	}

	if printer.IsJSON() {
		files := make([]map[string]string, len(changes))
		for i, ch := range changes {
			files[i] = map[string]string{"path": ch.path, "status": ch.status()}
		}
		return printer.JSON(map[string]any{"client": c.name, "scope": scope, "files": files})
	}
	for _, ch := range changes {
		printer.Success(ch.done())
	}
	if srv.spec.url == "" && !c.fullPath {
		if w := pathEvoWarning(); w != "" {
			printer.Warning(w)
		}
	}
	if changed {
		if reload := i18n.T(c.reloadEN, c.reloadRU); reload != "" {
			printer.Hint(reload)
		} else {
			printer.Hint(i18n.Tf("Restart %s or reload its MCP servers to pick up the change.",
				"Перезапустите %s или перечитайте его MCP-серверы, чтобы изменение вступило в силу.", c.title))
		}
	}
	agentHints(printer, c, srv, placeholder, c.format)
	return nil
}

// printAgentEntry prints the client's entry in format and writes nothing.
func printAgentEntry(cmd *cobra.Command, printer *output.Printer, c agentClient, srv agentServer, format, scope string) error {
	if format != string(formatJSON) && format != string(formatTOML) {
		return clerrors.New(clerrors.CodeUsage, i18n.T("--print: json or toml", "--print: json или toml"), "")
	}
	entry, placeholder := c.entry(srv.spec)
	doc := c.render(configFormat(format), entry)
	if printer.IsJSON() {
		// One JSON document on stdout, whatever the format printed.
		out := map[string]string{"format": format, "config": string(doc)}
		if c.name != "" {
			out["client"] = c.name
		}
		return printer.JSON(out)
	}
	if _, err := cmd.OutOrStdout().Write(doc); err != nil {
		return err
	}
	if len(c.config) > 0 {
		printClientFilesHint(printer, c, scope, configFormat(format))
	} else if c.name != "" && configFormat(format) != c.format {
		printer.Hint(i18n.Tf(
			"%s reads mcp.json in %s (pass --print %s for a ready block, or translate the %s entry above into JSON).",
			"%s читает mcp.json в формате %s (готовый блок даёт --print %s; запись %s выше нужно перевести в JSON).",
			c.title, c.format, c.format, format))
	}
	printSchemaTranslationHint(printer, c, srv, format)
	agentHints(printer, c, srv, placeholder, configFormat(format))
	return nil
}

// printSchemaTranslationHint explains how to adapt the printed generic entry
// (stdio or remote HTTP) for clients that use another configuration schema.
func printSchemaTranslationHint(printer *output.Printer, c agentClient, srv agentServer, format string) {
	isGenericJSON := format == string(formatJSON) && (c.name == "" || (c.servers == sharedServers[formatJSON] && c.name != "gigaagent"))
	isGenericTOML := format == string(formatTOML) && c.name == ""
	if !isGenericJSON && !isGenericTOML {
		return
	}
	if srv.spec.url != "" {
		if isGenericJSON {
			printer.Hint(i18n.Tf(
				"For a client with another remote schema, keep the same URL and token variable: servers.<name> with \"type\": \"http\" and \"${env:%s}\" (--client vscode --print json), mcp.servers.<name> with \"type\": \"remote\", \"oauth\": false and \"{env:%s}\" (--client opencode --print json), or [mcp_servers.<name>] with url and bearer_token_env_var (--print toml).",
				"Для клиента с другой схемой сервера по HTTP сохраните URL и переменную токена: servers.<имя> с \"type\": \"http\" и \"${env:%s}\" (--client vscode --print json), mcp.servers.<имя> с \"type\": \"remote\", \"oauth\": false и \"{env:%s}\" (--client opencode --print json) или [mcp_servers.<имя>] с полями адреса и переменной токена (--print toml).",
				envBearerToken, envBearerToken))
			return
		}
		printer.Hint(i18n.Tf(
			"For a client with another remote schema, keep the same URL and token variable: mcpServers.<name> with \"type\": \"http\" and Authorization header (--print json), servers.<name> with \"${env:%s}\" (--client vscode --print json), or mcp.servers.<name> with \"type\": \"remote\", \"oauth\": false and \"{env:%s}\" (--client opencode --print json).",
			"Для клиента с другой схемой сервера по HTTP сохраните URL и переменную токена: mcpServers.<имя> с \"type\": \"http\" и заголовком авторизации (--print json), servers.<имя> с \"${env:%s}\" (--client vscode --print json) или mcp.servers.<имя> с \"type\": \"remote\", \"oauth\": false и \"{env:%s}\" (--client opencode --print json).",
			envBearerToken, envBearerToken))
		return
	}
	if isGenericJSON {
		printer.Hint(i18n.T(
			"For a client with another schema, keep the same command and arguments: servers.<name> with \"type\": \"stdio\" (--client vscode --print json), mcp.servers.<name> with \"type\": \"local\" and \"command\": [cmd, ...] (--client opencode --print json), or [mcp_servers.<name>] (--print toml).",
			"Для клиента с другой схемой сохраните команду и аргументы: servers.<имя> с \"type\": \"stdio\" (--client vscode --print json), mcp.servers.<имя> с \"type\": \"local\" и \"command\": [команда, ...] (--client opencode --print json) или [mcp_servers.<имя>] (--print toml)."))
		return
	}
	printer.Hint(i18n.T(
		"For a client with another schema, keep the same command and arguments: mcpServers.<name> (--print json), servers.<name> with \"type\": \"stdio\" (--client vscode --print json), or mcp.servers.<name> with \"type\": \"local\" and \"command\": [cmd, ...] (--client opencode --print json).",
		"Для клиента с другой схемой сохраните команду и аргументы: mcpServers.<имя> (--print json), servers.<имя> с \"type\": \"stdio\" (--client vscode --print json) или mcp.servers.<имя> с \"type\": \"local\" и \"command\": [команда, ...] (--client opencode --print json)."))
}

// printClientFilesHint names the actual configuration file(s) of a known client
// when its entry is printed instead of written, or explains when the client has
// no build and no local configuration file on this operating system.
func printClientFilesHint(p *output.Printer, c agentClient, scope string, printed configFormat) {
	if len(c.files()) == 0 {
		if printed == c.format {
			p.Hint(i18n.Tf("%s has no build or local configuration file on %s (it runs on %s).",
				"У %s нет сборки и локального файла настроек для %s (работает на %s).", c.title, hostOS, c.systemNames()))
		} else {
			p.Hint(i18n.Tf("%s has no build or local configuration file on %s (it runs on %s, in %s); the entry above uses the %s form.",
				"У %s нет сборки и локального файла настроек для %s (работает на %s, формат %s); выше напечатана форма %s.", c.title, hostOS, c.systemNames(), c.format, printed))
		}
		return
	}
	resolve := func(f clientFile) string {
		if path, err := f.path(); err == nil {
			return path
		}
		return f.shown()
	}
	if scope != "" {
		target := resolve(c.config[agentScope(scope)])
		if printed == c.format {
			p.Hint(i18n.Tf("%s reads %s.", "%s читает %s.", c.title, target))
		} else {
			p.Hint(i18n.Tf("%s reads %s (%s); the entry above uses the %s form.",
				"%s читает %s (%s); выше напечатана форма %s.", c.title, target, c.format, printed))
		}
		return
	}
	project, hasProject := c.config[scopeProject]
	user, hasUser := c.config[scopeUser]
	switch {
	case hasProject && hasUser && printed == c.format:
		p.Hint(i18n.Tf("%s reads %s (project) or %s (user).",
			"%s читает %s (проект) или %s (пользователь).", c.title, resolve(project), resolve(user)))
	case hasProject && hasUser:
		p.Hint(i18n.Tf("%s reads %s (project) or %s (user) in %s; the entry above uses the %s form.",
			"%s читает %s (проект) или %s (пользователь) в формате %s; выше напечатана форма %s.", c.title, resolve(project), resolve(user), c.format, printed))
	case hasUser && printed == c.format:
		p.Hint(i18n.Tf("%s reads %s.", "%s читает %s.", c.title, resolve(user)))
	case hasUser:
		p.Hint(i18n.Tf("%s reads %s (%s); the entry above uses the %s form.",
			"%s читает %s (%s); выше напечатана форма %s.", c.title, resolve(user), c.format, printed))
	case hasProject && printed == c.format:
		p.Hint(i18n.Tf("%s reads %s.", "%s читает %s.", c.title, resolve(project)))
	case hasProject:
		p.Hint(i18n.Tf("%s reads %s (%s); the entry above uses the %s form.",
			"%s читает %s (%s); выше напечатана форма %s.", c.title, resolve(project), c.format, printed))
	}
}

// applyAgentChanges writes the changes that change something, after the
// consent (confirm.Ask: the diff, a prompt, --yes, --dry-run). Another evo
// entry of a client's file is refused without force, with its diff, before
// anything is asked or written; the rules are evo's, a newer text of them
// is no conflict. It reports whether there was anything to
// change (with --dry-run, nothing is written all the same).
func applyAgentChanges(cmd *cobra.Command, printer *output.Printer, c agentClient, scope agentScope, changes []agentChange, force bool) (bool, error) {
	var pending []agentChange
	var lines []string
	var details []map[string]string
	var conflict, conflictTarget string
	for i := range changes {
		ch := &changes[i]
		diff := ch.diff()
		switch {
		case ch.result.State == agentconf.Same:
			continue
		case ch.shadowPath != "" && !force && !ch.generated:
			if conflict == "" {
				conflict = ch.shadowPath
				conflictTarget = ch.path
			}
			if !printer.IsJSON() {
				refusalDiff := ch.diffTo(ch.shadowPlain)
				fmt.Fprintln(cmd.ErrOrStderr(), strings.Join(refusalDiff, "\n"))
			}
			continue
		case ch.result.State == agentconf.Replaced && !force && !ch.generated:
			if conflict == "" {
				conflict = ch.path
			}
			if !printer.IsJSON() {
				fmt.Fprintln(cmd.ErrOrStderr(), strings.Join(diff, "\n"))
			}
			continue
		}
		pending = append(pending, *ch)
		lines = append(lines, diff...)
		details = append(details, map[string]string{"path": ch.path, "status": ch.status(), "diff": strings.Join(diff, "\n")})
	}
	if conflict != "" {
		msg := i18n.Tf("%s already holds a different evo entry", "в %s уже есть другая запись evo", conflict)
		if conflictTarget != "" {
			msg = i18n.Tf("%s already holds a different evo entry (target file: %s)", "в %s уже есть другая запись evo (целевой файл: %s)", conflict, conflictTarget)
		}
		return false, clerrors.New(clerrors.CodeUsage,
			msg,
			i18n.T("The client's entry is left as it is. To write only the rules of evo for the agent: --skill-only. To replace the entry with the one the diff shows: --force (--dry-run --force to see it again).",
				"Запись клиента не тронута. Поставить только правила работы с evo для агента — --skill-only. Заменить запись на ту, что в diff, — --force (--dry-run --force — посмотреть ещё раз)."))
	}
	if len(pending) == 0 {
		return false, nil
	}
	paths := make([]string, len(pending))
	for i, ch := range pending {
		paths[i] = ch.path
	}
	ok, err := confirm.Ask(cmd.Context(), confirm.Preview{
		Action:  "agent setup",
		Summary: i18n.Tf("write the evo MCP server for %s into %s", "записать MCP-сервер evo для %s в %s", c.title, strings.Join(paths, ", ")),
		Lines:   lines,
		Details: map[string]any{"client": c.name, "scope": scope, "files": details},
	}, confirm.Options{Yes: flagYes, DryRun: flagDryRun, JSON: flagJSON, Out: cmd.OutOrStdout(), Err: cmd.ErrOrStderr()})
	if !ok {
		return true, err
	}
	for _, ch := range pending {
		if err := ch.write(); err != nil {
			return true, agentFileError(ch.path, err)
		}
	}
	return true, nil
}

// restrictModuleCards applies the server's gateway policy to local cards.
// Over HTTP no modules are served, over read-only stdio only reads are.
func restrictModuleCards(reg *tools.Registry, http bool) {
	reg.SetServed(func(name string) bool {
		tool, ok := reg.Lookup(name)
		return ok && (!tool.Decl.External || !http && !tools.AlwaysNeedsConsent(tool))
	})
}

// targets are the files to write: the client's configuration and, given
// the command tree to build them from, its rules — those of a read-only
// agent for a read-only server — and, where the rules are a skill of their
// own, the cards of the groups the agent sees (toolsets; nil: every group)
// in cards/ next to it (#515, layer B).
func (c agentClient) targets(root *os.Root, scope agentScope, e agentconf.Entry, rules *cobra.Command, srv agentServer) ([]agentTarget, error) {
	path, shadowed, altGuard, err := c.files()[scope].paths(root)
	if err != nil {
		return nil, err
	}
	first := agentTarget{
		root:     root,
		path:     path,
		shadowed: shadowed,
		altGuard: altGuard,
		mode:     0o600,
		merge:    func(old []byte) (agentconf.Result, error) { return c.merge(old, e) },
	}
	if shadowed != "" {
		first.mergePaired = func(target, base []byte, baseExists bool) (agentconf.PairedResult, bool, error) {
			return c.mergePaired(target, base, baseExists, e)
		}
	}
	if c.format == formatJSON {
		first.redact = func(data []byte) []byte {
			return agentconf.RedactJSONSecrets(data, c.servers, mcpServerName, c.comments)
		}
	}
	out := []agentTarget{first}
	if rules == nil {
		return out, nil
	}
	sf, ok := c.skill[scope]
	if !ok {
		return nil, clerrors.New(clerrors.CodeUsage,
			i18n.Tf("%s keeps no rules file of scope %s", "у %s нет файла правил уровня %s", c.title, scope),
			i18n.T("Print the rules with 'evo agent skill' and put them where the client reads them.",
				"Напечатайте правила 'evo agent skill' и положите туда, где их читает клиент."))
	}
	if path, err = sf.path(); err != nil {
		return nil, err
	}
	// Match the server's module view in both the rules and the cards.
	readOnly, toolsets := srv.readOnly, srv.toolsets
	reg, cardFor := registryOf(rules), tools.GroupCard
	if readOnly || srv.spec.url != "" {
		restrictModuleCards(reg, srv.spec.url != "")
		cardFor = reg.GroupCard
	}
	merge := func(old []byte) (agentconf.Result, error) {
		return agentconf.Section(old, agentSkillBody(rules, readOnly))
	}
	if sf.whole {
		merge = func(old []byte) (agentconf.Result, error) {
			return agentconf.Whole(old, []byte(agentSkill(rules, readOnly))), nil
		}
	}
	out = append(out, agentTarget{root: root, path: path, mode: 0o644, merge: merge, generated: true})
	if !sf.whole {
		return out, nil
	}
	if toolsets == nil {
		toolsets = reg.Groups()
	}
	for _, g := range toolsets {
		// Setup writes only built-in groups. It never persists module settings.
		card, ok := cardFor(g)
		if !ok {
			continue
		}
		out = append(out, agentTarget{root: root, path: filepath.Join(filepath.Dir(path), "cards", g+".md"), mode: 0o644, generated: true,
			merge: func(old []byte) (agentconf.Result, error) { return agentconf.Whole(old, []byte(card)), nil }})
	}
	return out, nil
}

// readChange reads the target and puts evo's part in. A UTF-8 byte order
// mark (Notepad, PowerShell's Out-File) is not part of the format: the
// merge reads past it, and it stays in front of the file.
func readChange(t agentTarget) (agentChange, error) {
	dir, err := openAgentDir(t.root, t.path, false)
	if err != nil {
		return agentChange{}, agentFileError(t.path, err)
	}
	if dir != nil {
		defer dir.Close()
	}
	old, perm, exists, err := readUserFile(dir, t.path)
	if err != nil {
		return agentChange{}, agentFileError(t.path, err)
	}
	if !exists {
		perm = t.mode
	}
	body, bom := bytes.CutPrefix(old, []byte(utf8BOM))
	if t.released != nil && t.released(body) {
		t.generated = true
	}
	wrapFileErr := func(path string, err error) error {
		var fe *agentconf.FileError
		if stderrors.As(err, &fe) {
			return clerrors.Wrap(clerrors.CodeConfigInvalid, path+": "+fe.Error(),
				i18n.T("The file is left as it is: fix it, or print the entry with --print and add it by hand.",
					"Файл не изменён: исправьте его или напечатайте запись с --print и добавьте вручную."), err)
		}
		return err
	}
	if t.shadowed != "" && t.mergePaired != nil {
		sOld, sPerm, sExists, err := readUserFile(dir, t.shadowed)
		if err != nil {
			return agentChange{}, agentFileError(t.shadowed, err)
		}
		sBody, _ := bytes.CutPrefix(sOld, []byte(utf8BOM))
		pr, fromBase, err := t.mergePaired(body, sBody, sExists)
		if err != nil {
			errPath := t.path
			if fromBase {
				errPath = t.shadowed
			}
			return agentChange{}, wrapFileErr(errPath, err)
		}
		if pr.BaseSame {
			sameTarget := t
			sameTarget.path = t.shadowed
			return agentChange{
				agentTarget: sameTarget,
				old:         sOld,
				exists:      true,
				result:      agentconf.Result{Data: sOld, State: agentconf.Same},
			}, nil
		}
		r := pr.Result
		if bom {
			r.Data = append([]byte(utf8BOM), r.Data...)
		}
		if pr.BaseConflict && pr.BaseCopiedKeys {
			perm = tightenPerm(perm, sPerm)
			if pr.BaseCopiedEnv {
				perm &= 0o600
			}
		}
		ch := agentChange{
			agentTarget:  t,
			old:          old,
			exists:       exists,
			perm:         perm,
			result:       r,
			shadowOld:    sOld,
			shadowExists: sExists,
			shadowCopied: pr.BaseConflict && pr.BaseCopiedKeys,
		}
		if pr.BaseConflict {
			ch.shadowPath = t.shadowed
			plain := pr.PlainData
			if bom {
				plain = append([]byte(utf8BOM), plain...)
			}
			ch.shadowPlain = plain
		}
		return ch, nil
	}
	r, err := t.merge(body)
	if err != nil {
		return agentChange{}, wrapFileErr(t.path, err)
	}
	if bom {
		r.Data = append([]byte(utf8BOM), r.Data...)
	}
	return agentChange{agentTarget: t, old: old, exists: exists, perm: perm, result: r}, nil
}

func (ch agentChange) diff() []string {
	return ch.diffTo(ch.result.Data)
}

func (ch agentChange) diffTo(next []byte) []string {
	old := ch.old
	if ch.redact != nil {
		old = ch.redact(old)
		next = ch.redact(next)
	}
	return agentconf.Diff(ch.path, old, next)
}

// tightenPerm restricts target's group/other permission bits so copying user
// fields from source never widens file access beyond source.
func tightenPerm(target, source fs.FileMode) fs.FileMode {
	return (target & 0o700) | (target & source & 0o077)
}

// status is what happens to the file: created, added (the entry, to a file
// that was there), replaced, unchanged.
func (ch agentChange) status() string {
	switch {
	case ch.result.State == agentconf.Same:
		return "unchanged"
	case ch.result.State == agentconf.Replaced:
		return "replaced"
	case !ch.exists:
		return "created"
	}
	return "added"
}

// done is the line of the result.
func (ch agentChange) done() string {
	switch ch.status() {
	case "unchanged":
		return i18n.Tf("%s: evo is already there, nothing changed", "%s: evo уже есть, ничего не изменилось", ch.path)
	case "replaced":
		return i18n.Tf("%s: evo replaced", "%s: запись evo заменена", ch.path)
	case "created":
		return i18n.Tf("%s: created", "%s: создан", ch.path)
	}
	return i18n.Tf("%s: evo added", "%s: evo добавлен", ch.path)
}

// write replaces the file atomically with its mode, unless it changed
// since it was read: a client may rewrite its file (Claude Code keeps
// ~/.claude.json up to date) while the person reads the diff.
func (ch agentChange) write() error {
	dir, err := openAgentDir(ch.root, ch.path, true)
	if err != nil {
		return err
	}
	defer dir.Close()
	now, _, exists, err := readUserFile(dir, ch.path)
	if err != nil {
		return err
	}
	if exists != ch.exists || !bytes.Equal(now, ch.old) {
		return fmt.Errorf(i18n.T("%s changed while evo waited for the answer, nothing was written to it: run the command again",
			"%s изменился, пока evo ждал ответа, в него ничего не записано: повторите команду"), ch.path)
	}
	writePerm := ch.perm
	if ch.shadowed != "" {
		sNow, sPerm, sExists, err := readUserFile(dir, ch.shadowed)
		if err != nil {
			return agentFileError(ch.shadowed, err)
		}
		if sExists != ch.shadowExists || !bytes.Equal(sNow, ch.shadowOld) {
			return fmt.Errorf(i18n.T("%s changed while evo waited for the answer, nothing was written to %s: run the command again",
				"%s изменился, пока evo ждал ответа, в %s ничего не записано: повторите команду"), ch.shadowed, ch.path)
		}
		if ch.shadowCopied {
			writePerm = tightenPerm(writePerm, sPerm)
		}
	}
	if ch.altGuard != "" {
		if _, err := agentFileInfo(dir, ch.altGuard); err != nil && !stderrors.Is(err, fs.ErrNotExist) {
			return agentFileError(ch.altGuard, err)
		} else if err == nil {
			return fmt.Errorf(i18n.T("%s changed while evo waited for the answer, nothing was written to %s: run the command again",
				"%s изменился, пока evo ждал ответа, в %s ничего не записано: повторите команду"), ch.altGuard, ch.path)
		}
	}
	return writeAgentFile(dir, ch.path, ch.result.Data, writePerm)
}

// pathEvoWarning is the warning about the evo the client starts from its
// PATH, on this machine ("" when it is this evo): none there, or another
// binary — an older evo from install.sh ahead of this one would serve the
// agent silently (live check of #217, 23.10). The client's PATH may differ
// from this shell's; this one is what can be checked.
func pathEvoWarning() string {
	found, err := exec.LookPath(evoCommand)
	if err != nil {
		return i18n.T(`evo is not in PATH: the client will not find it; put evo in PATH or give its full path in "command"`,
			`evo нет в PATH: клиент его не найдёт; добавьте evo в PATH или укажите полный путь в "command"`)
	}
	self, err := os.Executable()
	if err != nil {
		return ""
	}
	a, errA := os.Stat(found)
	b, errB := os.Stat(self)
	if errA != nil || errB != nil || os.SameFile(a, b) {
		return ""
	}
	return i18n.Tf(`evo in PATH is %s, not this evo (%s, version %s): the client will start that one; put this one first in PATH or give its full path in "command"`,
		`evo в PATH — %s, а не этот evo (%s, версия %s): клиент запустит тот; поставьте этот первым в PATH или укажите полный путь в "command"`,
		found, self, version)
}

// agentHints tell what the entry needs beyond the file: the server of an
// HTTP entry and its token, the groups the agent sees, the boundary of a
// read-only server, the client's note.
func agentHints(p *output.Printer, c agentClient, s agentServer, placeholder bool, printed configFormat) {
	name, _ := config.ProfileName(flagProfile)
	if _, creds, _, err := config.LoadProfile(name); err == nil {
		if w := loginKeyWarning(name, creds); w != "" {
			p.Warning(w)
		}
	}
	if s.readOnly {
		p.Warning(strings.ReplaceAll(i18n.T(readOnlyWarningEN, readOnlyWarningRU), "\n", " "))
	}
	if s.spec.url != "" {
		server := append(append(append([]string{"evo"}, profileArgs()...), "mcp", "--http", listenAddress(s.spec.url)), s.serverFlags()...)
		p.Hint(i18n.Tf("The entry reaches a running server: %s", "Запись подключает запущенный сервер: %s", strings.Join(server, " ")))
		if placeholder {
			p.Hint(i18n.Tf("Replace <%s> with the server's token: the client does not read it from the environment.",
				"Замените <%s> токеном сервера: из окружения клиент его не читает.", envBearerToken))
		} else {
			p.Hint(i18n.Tf("The client reads the token from $%s: set it where the client runs.",
				"Клиент берёт токен из $%s: задайте её там, где он запущен.", envBearerToken))
		}
	} else {
		p.Hint(toolsetsHint(s))
	}
	if c.name == "gigaagent" && printed != c.format {
		p.Hint(i18n.T(
			"Run 'evo configure' as the user the agent runs evo as (docs/mcp.md: the autonomous read-only agent).",
			"Выполните 'evo configure' под тем пользователем, от имени которого агент запускает evo (docs/mcp.md, «Автономный агент только на чтение»)."))
		return
	}
	if len(c.config) > 0 && len(c.files()) == 0 {
		return
	}
	if note := i18n.T(c.noteEN, c.noteRU); note != "" {
		p.Hint(note)
	}
}

// toolsetsHint says what the agent sees and how to change it.
func toolsetsHint(s agentServer) string {
	n := 0
	in := map[string]bool{}
	for _, g := range s.toolsets {
		in[g] = true
	}
	for _, t := range tools.New(nil).Tools() {
		if (s.toolsets == nil || in[t.Group]) && !(s.readOnly && tools.AlwaysNeedsConsent(t)) {
			n++
		}
	}
	if s.toolsets == nil {
		return i18n.Tf("The agent sees every tool group (%d tools); fewer save its context: --toolsets %s.",
			"Агент видит все группы инструментов (%d); меньше — экономия его контекста: --toolsets %s.", n, strings.Join(defaultToolsets, ","))
	}
	more := strings.Join(s.toolsets, ",")
	if !in[exampleGroup] {
		more += "," + exampleGroup
	}
	return i18n.Tf("The agent sees the groups %s (%d tools). More: --toolsets %s; every group: --toolsets all; the groups: 'evo tools list'.",
		"Агент видит группы %s (инструментов: %d). Больше: --toolsets %s; все группы: --toolsets all; список групп — 'evo tools list'.",
		strings.Join(s.toolsets, ","), n, more)
}

// exampleGroup is the group the hint adds to show how to add one.
const exampleGroup = "k8s"

// listenAddress is the --http address of the server behind the URL: its
// host and port when the URL names the server itself (http with a port),
// else a placeholder (https ends at a TLS proxy in front of the server).
func listenAddress(endpoint string) string {
	if u, err := url.Parse(endpoint); err == nil && u.Scheme == "http" && u.Port() != "" {
		return u.Host
	}
	return "<host:port>"
}

// loginKeyWarning warns that the key evo login made for the profile may
// delete: its role is the project administrator (release plan 1.8, B-3);
// "" for any other key.
func loginKeyWarning(profile string, creds config.Credentials) string {
	if creds.Login == nil {
		return ""
	}
	return login.TAgentKeyWarning(profile)
}

// agentProfileWarning says which profile a setup without --profile (and
// without CLOUDRU_PROFILE) connects, when the profile agent holds a key
// evo login made for an agent; "" otherwise. The default stays the
// default profile (R-72, «Риск», conclusion 79: a hidden choice of the
// profile was refused).
func agentProfileWarning() string {
	name, explicit := config.ProfileName(flagProfile)
	if explicit || name == agentProfile {
		return ""
	}
	if _, creds, found, err := config.LoadProfile(agentProfile); err != nil || !found || creds.Login == nil {
		return ""
	}
	return login.TAgentProfileNotChosen(name, agentProfile)
}

// agentFileError is a file of the client the system did not let evo read
// or write: CONFIG_INVALID naming the file, not a raw error with exit 1
// (D88, № 87; «Риск», conclusion 37). Any other error — one with a code of
// its own, the file the client rewrote while the person read the diff —
// keeps what it is.
func agentFileError(path string, err error) error {
	var pe *fs.PathError
	var le *os.LinkError
	var se *os.SyscallError
	if !stderrors.As(err, &pe) && !stderrors.As(err, &le) && !stderrors.As(err, &se) {
		return err
	}
	return clerrors.Wrap(clerrors.CodeConfigInvalid,
		i18n.Tf("%s: evo could not read or write it (%v)", "%s: evo не смог прочитать или записать файл (%v)", path, err),
		i18n.T("Nothing was written to it. Check the path and its directory, or print the entry with --print and add it by hand.",
			"В файл ничего не записано. Проверьте путь и его каталог или напечатайте запись с --print и добавьте вручную."), err)
}
