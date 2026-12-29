// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	neturl "net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/journal"
	clog "github.com/shatim-ops/evo-cli/internal/log"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/shatim-ops/evo-cli/internal/updatecheck"
)

// envBearerToken holds the token clients must present in HTTP mode. It is
// read from the environment only: a flag would show up in ps and in the
// container spec.
const envBearerToken = "MCP_BEARER_TOKEN"

// Authentication modes of the HTTP transport.
const (
	authBearer = "bearer"
	authNone   = "none"
)

func newMCPCmd() *cobra.Command {
	var (
		httpAddr          string
		authMode          string
		allowSecretExport bool
		readOnly          bool
		allowProjects     []string
		toolsets          []string
	)
	cmd := &cobra.Command{
		Use: "mcp",
		Short: i18n.T("Run as an MCP server (stdio, or Streamable HTTP with --http) for AI agents",
			"MCP-сервер для ИИ-агентов (stdio или Streamable HTTP с --http)"),
		Long: i18n.T(mcpHelpEN, mcpHelpRU),
		Args: noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if isHelpValue(httpAddr) {
				return cmd.Help()
			}
			if flagDryRun {
				return clerrors.New(clerrors.CodeUsage,
					i18n.T("evo mcp does not support --dry-run.", "Команда evo mcp не поддерживает --dry-run."),
					i18n.T("Use --read-only to prevent changes on either MCP transport.", "Чтобы запретить изменения через оба транспорта MCP, укажите --read-only."))
			}
			projects, err := parseAllowedProjects(allowProjects)
			if err != nil {
				return err
			}
			return runMCP(cmd, httpAddr, authMode, allowSecretExport, readOnly, projects, toolsets)
		},
	}
	cmd.Flags().StringVar(&httpAddr, "http", "", i18n.T("Serve MCP over Streamable HTTP on this address (e.g. :8080) instead of stdio",
		"Обслуживать MCP по Streamable HTTP на этом адресе (например, :8080), а не по stdio"))
	cmd.Flags().StringVar(&authMode, "auth", authBearer, i18n.T("HTTP authentication: bearer (token from $MCP_BEARER_TOKEN) or none (loopback address only)",
		"Аутентификация HTTP: bearer (токен из $MCP_BEARER_TOKEN) или none (только адрес loopback)"))
	cmd.Flags().StringArrayVar(&allowProjects, "allow-project", nil, i18n.T("Allow tool calls only in these Cloud.ru projects (UUIDs; repeat or comma-separate). Default: any project the key sees",
		"Разрешить вызовы инструментов только в этих проектах Cloud.ru (UUID; флаг повторяется или через запятую). По умолчанию — любой проект, который видит ключ"))
	cmd.Flags().BoolVar(&allowSecretExport, "allow-secret-export", false, i18n.T("HTTP mode: allow k8s_kubeconfig with an embedded token, cert_private_key, secret_value and unmasked credentials in results",
		"Режим HTTP: разрешить k8s_kubeconfig со встроенным токеном, cert_private_key, secret_value и немаскированные учётные данные в ответах"))
	cmd.Flags().BoolVar(&readOnly, "read-only", false, i18n.T("Make no call that needs the user's consent (changes in the cloud, secrets) and hand out no secret, on either transport: a permission boundary for an agent nobody watches",
		"Не выполнять вызовы, которым нужно согласие человека (изменения в облаке, секреты), и не отдавать секреты — в любом транспорте: граница прав для агента без присмотра"))
	cmd.Flags().StringSliceVar(&toolsets, "toolsets", nil, i18n.T("Advertise only these tool groups (comma-separated, e.g. deploy,vm,vpc; see 'evo tools list'). Default: all. Saves the agent's context; not a permission boundary",
		"Показывать агенту только эти группы инструментов (через запятую, например deploy,vm,vpc; группы — в 'evo tools list'). По умолчанию все. Экономит контекст агента; это не ограничение прав"))
	noEmptyValue(cmd.Flags(), "http", "allow-project", "toolsets")
	cmd.AddCommand(newMCPHealthcheckCmd())
	return cmd
}

// Keep each flag occurrence until its comma-separated elements have been checked.
func parseAllowedProjects(values []string) ([]string, error) {
	var ids []string
	for _, occurrence := range values {
		for item := range strings.SplitSeq(occurrence, ",") {
			id := strings.TrimSpace(item)
			if strings.ContainsFunc(item, unicode.IsControl) || !projectscope.IsUUID(id) {
				return nil, clerrors.New(clerrors.CodeUsage,
					i18n.T("--allow-project requires a project UUID in every position", "--allow-project требует UUID проекта в каждой позиции"),
					i18n.T("Supply one or more UUIDs, separated by commas or repeated flags.", "Укажите UUID через запятую или повторите флаг для каждого проекта."))
			}
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// The same boundary applies when starting the server and setting up a client.
const readOnlyWarningEN = `--read-only limits only the MCP server. An agent running evo in a terminal
with the same key can still make changes. For an unattended agent, use a key
whose service account has only a viewer role.`

const readOnlyWarningRU = `--read-only ограничивает только MCP-сервер. Агент может изменить ресурсы
через консольную утилиту evo с тем же ключом. Для агента без присмотра
используйте ключ сервисного аккаунта только с ролью наблюдателя.`

const mcpHelpEN = `Run evo as a Model Context Protocol server.

The server exposes the evo tools (VMs, disks, networks, Kubernetes,
databases, ...) so an AI agent (e.g. Claude Code) can manage Cloud.ru
resources directly.

By default it speaks newline-delimited JSON-RPC 2.0 on stdin/stdout; all
human-readable output is suppressed (stdout is reserved for the protocol).
SIGINT/SIGTERM and notifications/cancelled cancel running tool calls;
closing stdin does not (calls already sent finish and are answered). Add it to Claude Code with:
  claude mcp add --transport stdio --scope project evo -- evo mcp

Experimental --modules DIR requires an explicit --toolsets <group> over stdio.
H18 forbids --modules and --module-token-source with --http.
HTTP excludes embedded gateway groups even with --toolsets all and --read-only.
Over stdio, file and env tokens require an explicit selection without all
or embedded groups.

With --http ADDR it serves the MCP Streamable HTTP transport on
http://ADDR/mcp (and an unauthenticated liveness probe on /healthz):
  MCP_BEARER_TOKEN=... evo mcp --http :8080
  claude mcp add --transport http evo http://localhost:8080/mcp \
    --header "Authorization: Bearer $MCP_BEARER_TOKEN"

HTTP authentication (--auth):
  bearer  clients send "Authorization: Bearer <token>"; the token is taken
          from $MCP_BEARER_TOKEN, and the server refuses to start without it
  none    no authentication; only allowed on a loopback address
          (--http 127.0.0.1:8080)

Over HTTP, k8s_kubeconfig with an embedded token, cert_private_key and
secret_value are disabled, and credential fields (passwords, keys, tokens) in
other results are masked, unless --allow-secret-export is set. Arguments that
reach the server's host are confined: deploy's compose_file to the working
directory, k8s_kubectl to built-in commands without host flags (--kubeconfig,
-f, ...), k8s_helm to remote charts on public https/oci hosts.
k8s_kubectl/k8s_apply/k8s_helm answer with an error when kubectl/helm is not
installed (the Docker image has neither). At most 32 tool calls run at once
and a batch holds at most 100 messages. A tool call is cancelled when its
client closes the connection, deletes the session (DELETE /mcp) or sends
notifications/cancelled, and when the server stops; there is no timeout. One log line per tool call (name,
status, duration; never the arguments) goes to stderr.

Cloud.ru credentials and project parameters are the server's own, resolved
exactly as for other evo commands (environment, profile from
'evo configure', .evo.yaml); clients never send them.

Projects: deploy and provision accept a project_id argument, so with a key
that sees several projects (an organization-level key) any client of the
server can work in any of them. --allow-project limits the tools to the
listed projects (repeat the flag or separate with commas): a call in any other
project, the server's own included, fails, and so does a call on a resource
the tool names by id (a cluster, a VM, a DNS zone) outside those projects.
The read-only org_quotas and iam_service_accounts still read other
projects. Without the flag the server
warns at start in HTTP mode. Prefer a project-level key for a shared server.

Read-only: --read-only makes no call that needs the user's consent
(confirmed=true: a change in the cloud, secret_value, cert_private_key) and
hands out no secret (no cluster token, no Secret data from kubectl,
credential fields masked), over stdio and HTTP alike. Tools every call of
which needs consent are left out of tools/list; k8s_kubectl and k8s_helm
keep their reads. Use it for an agent nobody watches: such an agent sets
confirmed=true itself, so the gate of a tool does not stop it, and
--toolsets limits only what it is shown.

` + readOnlyWarningEN

const mcpHelpRU = `Запустить evo как сервер Model Context Protocol.

Сервер открывает инструменты evo (ВМ, диски, сети, Kubernetes, базы данных
и другие), и ИИ-агент (например, Claude Code) управляет ресурсами Cloud.ru
напрямую. Описания инструментов и их ответы — на английском: их читает агент.

По умолчанию — JSON-RPC 2.0 построчно через stdin/stdout; текст для человека
не печатается (stdout занят протоколом). SIGINT/SIGTERM и
notifications/cancelled отменяют выполняемые вызовы; закрытие stdin — нет
(уже отправленные вызовы доработают и получат ответ). Подключение к Claude Code:
  claude mcp add --transport stdio --scope project evo -- evo mcp

Экспериментальный --modules DIR работает по stdio с явным --toolsets <группа>.
По правилу H18 флаги --modules и --module-token-source запрещены с --http.
По HTTP встроенные группы шлюза недоступны даже с --toolsets all и --read-only.
По stdio с токенами file и env укажите группы явно, без all и встроенных
групп шлюза.

С --http ADDR сервер работает по MCP Streamable HTTP на http://ADDR/mcp
(и отвечает на проверку живости без аутентификации на /healthz):
  MCP_BEARER_TOKEN=... evo mcp --http :8080
  claude mcp add --transport http evo http://localhost:8080/mcp \
    --header "Authorization: Bearer $MCP_BEARER_TOKEN"

Аутентификация HTTP (--auth):
  bearer  клиент передаёт "Authorization: Bearer <токен>"; токен берётся из
          $MCP_BEARER_TOKEN, без него сервер не запускается
  none    без аутентификации; только на адресе loopback
          (--http 127.0.0.1:8080)

По HTTP отключены k8s_kubeconfig со встроенным токеном, cert_private_key и
secret_value, а учётные данные (пароли, ключи, токены) в остальных ответах
маскируются, если не задан --allow-secret-export. Аргументы, которые
затрагивают хост сервера, ограничены: compose_file у deploy — рабочим
каталогом, k8s_kubectl — встроенными командами без флагов хоста (--kubeconfig,
-f и т. п.), k8s_helm — удалёнными чартами на публичных хостах https/oci.
k8s_kubectl/k8s_apply/k8s_helm отвечают ошибкой, если kubectl/helm не
установлен (в Docker-образе нет ни того, ни другого). Одновременно выполняется
не больше 32 вызовов, в пакете — не больше 100 сообщений. Вызов отменяется,
когда клиент закрывает соединение, удаляет сессию (DELETE /mcp) или
присылает notifications/cancelled, и при остановке сервера; тайм-аута нет. На
каждый вызов в stderr пишется одна строка журнала (имя, статус,
длительность; аргументы — никогда).

Ключ доступа Cloud.ru и параметры проекта — собственные у сервера и
определяются так же, как у обычных команд (переменные окружения, профиль из
'evo configure', .evo.yaml); клиенты их не передают.

Проекты: deploy и provision принимают аргумент project_id, поэтому с ключом,
который видит несколько проектов (ключ уровня организации), любой клиент
сервера может работать в любом из них. --allow-project ограничивает
инструменты перечисленными проектами (флаг повторяется или через запятую):
вызов в любом другом проекте, в том числе в проекте самого сервера,
отклоняется, как и вызов с ресурсом, который инструмент называет по id
(кластер, ВМ, зона DNS), не из этих проектов. org_quotas и
iam_service_accounts только читают и по-прежнему
видят другие проекты. Без флага сервер в режиме HTTP предупреждает при
запуске. Для общего сервера лучше ключ уровня проекта.

Только чтение: с --read-only сервер не выполняет ни одного вызова, которому
нужно согласие (confirmed=true: изменение в облаке, secret_value,
cert_private_key), и не отдаёт секреты (ни токена кластера, ни данных Secret
из kubectl, учётные данные в ответах маскируются) — и по stdio, и по HTTP.
Инструментов, которым согласие нужно всегда, нет в tools/list; у k8s_kubectl
и k8s_helm остаются чтения. Это режим для агента без присмотра: такой агент
сам ставит confirmed=true, и гейт инструмента его не остановит, а --toolsets
ограничивает только то, что ему показано.

` + readOnlyWarningRU

// A string flag consumes the next argument even when it is a help flag.
func isHelpValue(v string) bool {
	return v == "--help" || v == "-h" || strings.HasPrefix(v, "--help=")
}

// Reject module flags before any HTTP authentication, listener or catalog I/O.
func checkHTTPModules(cmd *cobra.Command) error {
	flags := cmd.Flags()
	httpAddr, _ := flags.GetString("http")
	if httpAddr == "" || isHelpValue(httpAddr) {
		return nil
	}
	if flags.Changed("modules") || flags.Changed("module-token-source") {
		return clerrors.New(clerrors.CodeUsage, i18n.T("H18: --http does not allow --modules or --module-token-source", "H18: с --http нельзя использовать --modules и --module-token-source"), "")
	}
	groups, _ := flags.GetStringSlice("toolsets")
	return checkHTTPGroups(groups)
}

// Check the raw selection before parsing can fold "all,group" into "all".
func checkHTTPGroups(groups []string) error {
	if selectsEmbedded(groups) {
		return clerrors.New(clerrors.CodeUsage, i18n.T("H18: embedded gateway groups are disabled over HTTP, including --read-only.",
			"H18: встроенные группы шлюза отключены по HTTP, в том числе с --read-only."),
			i18n.T("Use MCP stdio or select other groups.", "Используйте MCP по stdio или выберите другие группы."))
	}
	return nil
}

func embeddedGroups() []string {
	return slices.DeleteFunc(tools.Groups(), func(g string) bool { return !gateway.IsEmbedded(g) })
}

// Keep only explicitly requested built-ins. An empty selection would
// enable all built-ins, so callers must reject it.
func builtinToolsets(groups []string) []string {
	known := tools.Groups()
	var selected []string
	for _, group := range groups {
		g := strings.ToLower(strings.TrimSpace(group))
		if g == "all" || slices.Contains(known, g) {
			selected = append(selected, g)
		}
	}
	return selected
}

// runMCP validates the transport flags and serves. The process speaks
// English from its first check: the engine's progress captured into tool
// results (deploy's "log") and the server's log are read by agents and
// operators, not by the person at the terminal, and a refusal to start is
// read in the same log (docs/auth.md: evo mcp always answers in English;
// break r4, R4-12).
func runMCP(cmd *cobra.Command, httpAddr, authMode string, allowSecretExport, readOnly bool, allowProjects, toolsets []string) error {
	i18n.SetLang(i18n.EN)
	if readOnly && allowSecretExport {
		return clerrors.New(clerrors.CodeUsage,
			i18n.T("--read-only hands out no secret: it does not go with --allow-secret-export",
				"--read-only не отдаёт секреты: с --allow-secret-export он несовместим"),
			i18n.T("Drop one of the two flags.", "Уберите один из двух флагов."))
	}
	var snapshot gateway.Result
	var reads []tools.ExternalRead
	// Defer all module I/O until Cobra has selected stdio. A built-in-only
	// selection (including all) needs no catalog.
	if httpAddr == "" && cmd.Flags().Changed("modules") {
		if _, err := tools.ParseToolsets(toolsets); err != nil {
			// An empty item is a syntax error, never an external group.
			if slices.ContainsFunc(toolsets, func(g string) bool { return strings.TrimSpace(g) == "" }) {
				return clerrors.New(clerrors.CodeUsage, i18n.T("--toolsets contains an empty group", "в --toolsets указана пустая группа"), "")
			}
			dir, _ := cmd.Flags().GetString("modules")
			source, _ := cmd.Flags().GetString("module-token-source")
			snapshot, reads, err = (moduleOptions{dir, source}).load(cmd.Root())
			if err != nil {
				failure := moduleLoadError(err)
				if failure.Code == clerrors.CodeUsage {
					return failure
				}
				toolsets = builtinToolsets(toolsets)
				if len(toolsets) == 0 {
					return failure
				}
				fmt.Fprintln(cmd.ErrOrStderr(), "modules disabled:", failure.Message)
				snapshot, reads = gateway.Result{}, nil
			}
			for _, r := range snapshot.Rejected {
				name := r.Module
				if name == "" {
					name = "<unknown>"
				}
				fmt.Fprintf(cmd.ErrOrStderr(), "module rejected: %s (%s); run evo doctor --modules\n", name, r.Cause)
			}
		}
	}
	srv, err := moduleServer(allowProjects, reads)
	if err != nil {
		return err
	}
	if httpAddr != "" {
		srv.DisableHTTPModules()
		if includesAll(toolsets) {
			groups := embeddedGroups()
			clog.New(cmd.ErrOrStderr(), flagVerbose).Warn(i18n.Tf(
				"H18: HTTP excludes embedded gateway groups (%s), including in read-only mode.",
				"H18: по HTTP недоступны встроенные группы шлюза (%s), даже в режиме чтения.", strings.Join(groups, ", ")))
		}
	}
	if err := configureMCPToolsets(srv, readOnly, toolsets); err != nil {
		return err
	}
	if len(toolsets) == 0 {
		// The stderr of both transports: over stdio it is no protocol
		// channel, and the HTTP server logs there too.
		clog.New(cmd.ErrOrStderr(), flagVerbose).Warn(toolsetsWarning(srv.ListTools()))
	}

	if httpAddr == "" {
		if cmd.Flags().Changed("auth") || allowSecretExport {
			return clerrors.New(clerrors.CodeUsage,
				i18n.T("--auth and --allow-secret-export apply to the HTTP transport only",
					"--auth и --allow-secret-export действуют только для транспорта HTTP"),
				i18n.T("Add --http ADDR, e.g. --http 127.0.0.1:8080", "Добавьте --http ADDR, например --http 127.0.0.1:8080"))
		}
		for _, mod := range snapshot.Modules {
			for _, g := range toolsets {
				if mod.Group == strings.ToLower(strings.TrimSpace(g)) {
					fmt.Fprintln(cmd.ErrOrStderr(), moduleDetail(mod))
					break
				}
			}
		}
		attachMCPUpdateCheck(cmd.Context(), srv)
		journal.Begin(journal.SurfaceMCPStdio, currentVersion().Version)
		return runMCPStdio(cmd.Context(), srv)
	}

	token, err := httpAuthToken(httpAddr, authMode, os.Getenv(envBearerToken))
	if err != nil {
		return err
	}
	logger := clog.New(cmd.ErrOrStderr(), flagVerbose)
	if w := bearerTokenWarning(token); w != "" {
		logger.Warn(w)
	}
	if len(allowProjects) == 0 {
		logger.Warn("no --allow-project: a client can pass project_id to deploy/provision and work in any project the key sees; " +
			"limit it with --allow-project <UUID> or use a project-level key")
	}
	attachMCPUpdateCheck(cmd.Context(), srv)
	journal.Begin(journal.SurfaceMCPHTTP, currentVersion().Version)
	return srv.ListenAndServe(cmd.Context(), httpAddr, mcp.HTTPOptions{
		BearerToken:       token,
		AllowSecretExport: allowSecretExport,
		Logger:            logger.Logger,
	}, nil)
}

// toolsetsWarning is the warning of evo mcp without --toolsets: every tool
// goes to the client in every session, and its schemas cost the model's
// context on each request (~30 thousand tokens a request in the LLM run of
// Grok on 1.6.0).
func toolsetsWarning(listed []mcp.Tool) string {
	b, _ := json.Marshal(listed)
	return fmt.Sprintf("no --toolsets: all %d tools (~%d KB of descriptions and schemas) go to the client in every session; "+
		"show only the groups of the task with --toolsets <groups> (evo agent setup uses %s)",
		len(listed), (len(b)+512)/1024, strings.Join(defaultToolsets, ","))
}

// newMCPServer is the server of evo mcp on the projects of --allow-project
// (none: any project the key sees). With the flag the tools are bound to
// the server's project (H9): a read that names no project reads that
// project, not the whole billing agreement or organization. The project
// and the zone are the server's from its start (sessionTargets).
func newMCPServer(allowProjects []string) *mcp.Server {
	policy := projectscope.New(allowProjects)
	targets := startTargets(policy)
	srv := mcp.New(mcpEngineFactory(policy, targets), version)
	configureServer(srv, targets)
	return srv
}

// Measure the external tool budget after hiding writes in read-only mode.
func configureMCPToolsets(srv *mcp.Server, readOnly bool, toolsets []string) error {
	if readOnly {
		srv.SetReadOnly()
	}
	if err := srv.SetToolsets(toolsets); err != nil {
		return clerrors.Wrap(clerrors.CodeUsage, i18n.Tf("--toolsets: %v", "--toolsets: %v", err),
			i18n.T("Groups are listed by 'evo tools list'.", "Группы — в выводе 'evo tools list'."), err)
	}
	return nil
}

func moduleServer(allowProjects []string, reads []tools.ExternalRead) (*mcp.Server, error) {
	if len(reads) == 0 {
		return newMCPServer(allowProjects), nil
	}
	policy := projectscope.New(allowProjects)
	targets := &sessionTargets{policy: policy, modules: true}
	targets.targets()
	reg, err := tools.NewWithExternal(mcpEngineFactory(policy, targets), reads)
	if err != nil {
		return nil, err
	}
	srv := mcp.NewWithRegistry(reg, version)
	configureServer(srv, targets)
	return srv, nil
}

func configureServer(srv *mcp.Server, targets *sessionTargets) {
	declareStateDir(srv)
	srv.SetConfigNote(targets.note)
	if targets.policy.Bound() {
		srv.SetProjectPolicy(targets.policy)
	}
}

// attachMCPUpdateCheck reads the local update cache synchronously before the
// MCP server accepts initialize, then starts one background refresh (at most
// once per 24h) for subsequent sessions. Repeated HTTP initialize calls read
// in-memory state and deliver the notice at most once per 24h per version.
func attachMCPUpdateCheck(ctx context.Context, srv *mcp.Server) {
	if updatecheck.Disabled(version) {
		return
	}
	var current atomic.Pointer[updatecheck.Notice]
	cached := updatecheck.ReadCached(version)
	current.Store(&cached)

	go func() {
		refreshed := updatecheck.RefreshIfStale(ctx, version, 5*time.Second)
		current.Store(&refreshed)
	}()

	var mu sync.Mutex
	var memNotifiedFor string
	var memNotifiedAt time.Time
	srv.SetUpdateNotice(func() string {
		n := current.Load()
		if n == nil || !n.Available {
			return ""
		}
		mu.Lock()
		defer mu.Unlock()
		now := time.Now().UTC()
		if memNotifiedFor == n.Latest && !memNotifiedAt.IsZero() && now.Sub(memNotifiedAt) < updatecheck.RefreshInterval {
			return ""
		}
		if !updatecheck.ShouldNotifyMCP(*n) {
			memNotifiedFor = n.Latest
			memNotifiedAt = now
			return ""
		}
		updatecheck.MarkNotifiedMCP(n.Latest)
		memNotifiedFor = n.Latest
		memNotifiedAt = now
		return updatecheck.FormatMCPInstruction(*n)
	})
}

// sessionTargets are the project and the zone of an evo mcp session
// (findings ledger 1.8, № 3 and № 66; «Риск», conclusions 36 п. 4(а) and
// 62): the configuration is read on every call — a rotated key needs no
// restart — but a person editing the profile for their own CLI work does
// not move a live agent session to another project or zone. They are
// taken at the start, or at the first call that resolves the
// configuration when there was none yet (a client started after evo agent
// setup, before evo login). A call that names its own project_id or zone
// keeps it.
type sessionTargets struct {
	policy          projectscope.Policy
	mu              sync.Mutex
	set             bool
	modules         bool
	project, region string
}

func startTargets(policy projectscope.Policy) *sessionTargets {
	t := &sessionTargets{policy: policy}
	t.targets()
	return t
}

// targets are the session's project and zone; ok is false while the
// configuration has not resolved (a key is optional for module sessions).
func (t *sessionTargets) targets() (project, region string, ok bool) {
	if t == nil {
		return "", "", false
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	if !t.set {
		// Module calls work without a cloud key. Pin their project at startup.
		cfg, err := resolveProfile(scopeOverrides(), t.modules)
		if err != nil || !t.modules && cfg.KeyID == "" {
			return "", "", false
		}
		t.project, t.region, t.set = cfg.ProjectID, cfg.Region, true
	}
	return t.project, t.region, true
}

// keep sets on cfg the targets of the session the call does not name itself.
func (t *sessionTargets) keep(cfg *config.Config, overrides map[string]any) {
	project, region, ok := t.targets()
	if !ok {
		return
	}
	if _, named := overrides["ProjectID"]; !named {
		cfg.ProjectID = project
	}
	if _, named := overrides["Region"]; !named {
		cfg.Region = region
	}
}

// note names what the configuration changed since the start, "" when
// nothing did; every answer of the server carries it (mcp.SetConfigNote).
func (t *sessionTargets) note() string {
	project, region, ok := t.targets()
	if !ok {
		return ""
	}
	cfg, err := resolveProfile(scopeOverrides(), t.modules)
	if err != nil {
		return ""
	}
	if t.policy.Bound() {
		if projectscope.Canonical(project) == projectscope.Canonical(cfg.ProjectID) && region == cfg.Region {
			return ""
		}
		return "The server configuration changed. Calls still use the project and zone selected at startup. Ask the operator to restart evo mcp to load the new settings."
	}
	var changed []string
	if cfg.ProjectID != project {
		changed = append(changed, fmt.Sprintf("project_id %s -> %s", orUnset(project), orUnset(cfg.ProjectID)))
	}
	if cfg.Region != region {
		changed = append(changed, fmt.Sprintf("zone %s -> %s", orUnset(region), orUnset(cfg.Region)))
	}
	if len(changed) == 0 {
		return ""
	}
	return fmt.Sprintf("The configuration changed after this server started (%s). The server keeps working with the values it started with "+
		"(project_id %s, zone %s); a call that passes project_id or zone itself uses that. Restart evo mcp to take the new values.",
		strings.Join(changed, ", "), orUnset(project), orUnset(region))
}

func orUnset(v string) string {
	if v == "" {
		return "(not set)"
	}
	return v
}

// mcpEngineFactory builds the engine of every tool call. Tools that take a
// project_id argument (deploy, provision) pass it as the ProjectID override,
// so the check sees the project the call resolves to, not only the
// server's own. The key is read anew on each call; the project and the
// zone are the server's from its start (sessionTargets).
func mcpEngineFactory(policy projectscope.Policy, targets *sessionTargets) func(map[string]any) (*engine.Engine, error) {
	return func(overrides map[string]any) (*engine.Engine, error) {
		if overrides == nil {
			overrides = map[string]any{}
		}
		// The bounded doctor reports configuration warnings without exposing
		// other projects. buildEngine's CLI printer would log the raw values.
		if policy.Bound() {
			overrides[tools.WarningsShown] = true
		}
		named := map[string]any{}
		for _, k := range []string{"ProjectID", "Region"} {
			if v, ok := overrides[k]; ok {
				named[k] = v
			}
		}
		// The SSH key stays lazy here too: only the tools that
		// reach a VM call EnsureSSHKey.
		eng, err := buildEngine(overrides)
		if err != nil && policy.Bound() && !errors.Is(err, config.ErrProfileSettings) {
			return nil, clerrors.Wrap(clerrors.Reason(err),
				i18n.T("The server could not load its configuration.", "Серверу не удалось прочитать настройки."),
				i18n.T("Ask the operator to check the profile, project settings and file permissions.", "Попросите оператора проверить профиль, настройки проекта и права файлов."), err)
		}
		if err != nil {
			return nil, err
		}
		targets.keep(&eng.Config, named)
		// stdout is the JSON-RPC channel in stdio mode: the engine's
		// progress lines (a released floating IP, a FIP attached after
		// boot) go to stderr, the server log, unless a tool captures them
		// in its own buffer (deploy, logs, destroy). They went to stdout
		// from destroy vm_id= and provision (final audit, stage 1).
		eng.Printer = output.NewWithWriter(os.Stderr, output.ModeText, false)
		explicit, _ := named["ProjectID"].(string)
		if policy.Bound() {
			eng.SSHKeyLoader = func() ([]byte, string, error) {
				priv, pub, err := loadOrGenerateSSHKey(eng.StateDir)
				if err != nil {
					return nil, "", clerrors.New(clerrors.Reason(err),
						i18n.T("The server could not use its deployment SSH key.", "Серверу не удалось использовать SSH-ключ развёртывания."),
						i18n.T("Ask the operator to check the key files and their permissions.", "Попросите оператора проверить файлы ключа и права доступа к ним."))
				}
				return priv, pub, nil
			}
			eng.Config.ProjectID = projectscope.Canonical(eng.Config.ProjectID)
		}
		if err := checkAllowedProject(policy, eng.Config.ProjectID, explicit); err != nil {
			return nil, err
		}
		return eng, nil
	}
}

// checkAllowedProject refuses an engine for a project outside --allow-project
// (QA P4). Every tool that reaches the cloud builds its engine through the
// factory, so this covers project_id arguments and the server's own project.
func checkAllowedProject(policy projectscope.Policy, project, explicit string) error {
	if policy.Allows(project) {
		return nil
	}
	message := i18n.T("The configured project is not allowed on this server.", "Настроенный проект не разрешён на этом сервере.")
	if id := projectscope.Canonical(explicit); projectscope.IsUUID(id) && id == projectscope.Canonical(project) {
		message = i18n.Tf("project %s is not allowed on this server", "проект %s не разрешён на этом сервере", id)
	}
	return clerrors.Wrap(clerrors.CodeConfigInvalid, message,
		i18n.T("Pass an allowed project_id where supported, or ask the operator to check the server configuration.", "Передайте разрешённый project_id, если инструмент его принимает, или попросите оператора проверить настройки сервера."), tools.ErrProjectNotAllowed)
}

// runMCPStdio serves the stdio transport.
func runMCPStdio(ctx context.Context, srv *mcp.Server) error {
	// SIGINT/SIGTERM (ctx) cancel the running tool call; RunContext
	// returns once it has wound down (the call records what it created),
	// at most a few seconds later. The end of stdin cancels nothing.
	return srv.RunContext(ctx, os.Stdin, os.Stdout)
}

// minBearerTokenLen is the shortest bearer token the HTTP server takes on
// an address open to the network; on loopback a shorter one starts with a
// warning (bearerTokenWarning). 32 random characters, as "openssl rand
// -hex 32" gives 64 (security audit 19.10, SEC-9; D45: refused off
// loopback since 1.3.1).
const minBearerTokenLen = 32

// bearerTokenWarning is the startup warning about a short bearer token, ""
// when there is none (no token with --auth none, or a long enough one).
func bearerTokenWarning(token string) string {
	if token == "" || len(token) >= minBearerTokenLen {
		return ""
	}
	return fmt.Sprintf("%s is shorter than %d characters: a process or a page that reaches this port can guess it and call the tools with the server's key; use a long random token, e.g. openssl rand -hex 32",
		envBearerToken, minBearerTokenLen)
}

// httpAuthToken validates the --http/--auth combination and returns the
// bearer token to require ("" for --auth none). The server never listens
// without authentication on a non-loopback address.
func httpAuthToken(addr, mode, envToken string) (string, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		// Neither the address nor the parser's error (which quotes it) is
		// repeated: the value may be anything typed, a secret included
		// (#2353).
		return "", clerrors.New(clerrors.CodeUsage, i18n.T("invalid --http address", "недопустимый адрес --http"),
			i18n.T("Use HOST:PORT or :PORT, e.g. --http :8080 or --http 127.0.0.1:8080",
				"Укажите ХОСТ:ПОРТ или :ПОРТ, например --http :8080 или --http 127.0.0.1:8080"))
	}
	switch mode {
	case authBearer:
		if envToken == "" {
			return "", clerrors.New(clerrors.CodeConfigInvalid,
				envBearerToken+i18n.T(" is not set: the HTTP server does not start without authentication",
					" не задан: без аутентификации HTTP-сервер не запускается"),
				i18n.Tf("Set %s to a long random string (e.g. openssl rand -hex 32), "+
					"or use --auth none with a loopback address (--http 127.0.0.1:8080)",
					"Задайте в %s длинную случайную строку (например, openssl rand -hex 32) "+
						"или используйте --auth none с адресом loopback (--http 127.0.0.1:8080)", envBearerToken))
		}
		// A short token guards a server every host of the network can
		// reach: it does not start (D45). On loopback only this machine
		// reaches it, and the warning says it.
		if len(envToken) < minBearerTokenLen && !mcp.LoopbackHost(host) {
			return "", clerrors.New(clerrors.CodeConfigInvalid,
				// The address is not repeated: its host is any text typed
				// (Астра, #2370).
				i18n.Tf("%s is shorter than %d characters: the HTTP server on a non-loopback address does not start with it",
					"%s короче %d символов: HTTP-сервер на адресе не loopback с ним не запускается", envBearerToken, minBearerTokenLen),
				i18n.Tf("Set %s to a long random string (e.g. openssl rand -hex 32), or listen on a loopback address (--http 127.0.0.1:8080)",
					"Задайте в %s длинную случайную строку (например, openssl rand -hex 32) или слушайте адрес loopback (--http 127.0.0.1:8080)", envBearerToken))
		}
		return envToken, nil
	case authNone:
		if !mcp.LoopbackHost(host) { // an empty host (":8080") is every interface
			return "", clerrors.New(clerrors.CodeUsage,
				// The address is not repeated: its host is any text typed
				// (Астра, #2370).
				i18n.T("--auth none is only allowed on a loopback address",
					"--auth none допускается только на адресе loopback"),
				i18n.T("Use --http 127.0.0.1:PORT for a local server, or --auth bearer with ",
					"Для локального сервера — --http 127.0.0.1:ПОРТ, иначе --auth bearer с ")+envBearerToken)
		}
		return "", nil
	default:
		return "", clerrors.New(clerrors.CodeUsage,
			// The value is not repeated: a token typed into --auth by
			// mistake would be printed (Астра, #2370).
			i18n.T("unknown --auth value", "неизвестное значение --auth"),
			i18n.T("Use --auth bearer or --auth none", "Допустимо --auth bearer или --auth none"))
	}
}

// newMCPHealthcheckCmd is the Docker HEALTHCHECK of the image: the
// distroless base has no shell or curl, so the binary probes itself.
// healthTarget is the address a healthcheck probed as its answer and errors
// name it: scheme, host and path, without the userinfo, the query and the
// fragment, where a password or a token rides (Астра #2381).
func healthTarget(u *neturl.URL) string {
	return (&neturl.URL{Scheme: u.Scheme, Host: u.Host, Path: u.Path}).String()
}

// healthFailure is the error of a healthcheck's request: the class of the
// failure and the address probed (healthTarget), never the text of the
// error of net/http. That text may carry an address of its own — a
// Location of a redirect that did not parse — into which the server may
// copy the user, the password and the query of the request, encoded or
// reordered; no list of replacements holds every form of them (Астра
// #2381, #2511; «Риск», the condition of #2511). The error it wraps stays
// in the chain: what reads the kind of a failure of the network reads it.
type healthFailure struct {
	err    error
	target string
}

func (h healthFailure) Error() string {
	return i18n.Tf("%s: %s", "%s: %s", h.target, clerrors.NetworkFailureClass(h.err))
}

func (h healthFailure) Unwrap() error { return h.err }

func newMCPHealthcheckCmd() *cobra.Command {
	var url string
	cmd := &cobra.Command{
		Use:    "healthcheck",
		Short:  i18n.T("Probe /healthz of a running HTTP MCP server (exit 0 when healthy)", "Проверить /healthz работающего HTTP MCP-сервера (код 0 — работает)"),
		Hidden: true,
		Args:   noArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if url == "" {
				url = os.Getenv("MCP_HEALTHCHECK_URL")
			}
			if url == "" {
				url = "http://127.0.0.1:8080/healthz"
			}
			ctx, cancel := context.WithTimeout(cmd.Context(), 5*time.Second)
			defer cancel()
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
			// The parse error repeats the address, its password too; an
			// address with no scheme of HTTP or no host turns the value
			// into the scheme or the path of the request, which its error
			// repeats as well: refused before the request («Риск», 368).
			if err != nil || (req.URL.Scheme != "http" && req.URL.Scheme != "https") || req.URL.Host == "" {
				return errors.New(i18n.T("healthcheck: the address is not a URL of http or https with a host",
					"проверка состояния: адрес — не URL http или https с хостом"))
			}
			target := healthTarget(req.URL)
			resp, err := (&http.Client{Transport: httpretry.DefaultBase}).Do(req)
			if err != nil {
				return fmt.Errorf(i18n.T("healthcheck: %w", "проверка состояния: %w"), healthFailure{err, target})
			}
			defer resp.Body.Close()
			_, _ = io.Copy(io.Discard, resp.Body)
			// The code alone: the reason phrase is the server's text, which
			// may repeat the user, the password or the query of the
			// request (Астра, #2381 reopened).
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf(i18n.T("healthcheck: %s answered HTTP %d", "проверка состояния: %s ответил HTTP %d"), target, resp.StatusCode)
			}
			if flagJSON {
				return output.NewWithWriter(cmd.OutOrStdout(), output.ModeJSON, false).JSON(map[string]string{"status": "ok", "url": target})
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&url, "url", "", i18n.T("Health endpoint (default $MCP_HEALTHCHECK_URL or http://127.0.0.1:8080/healthz)",
		"Адрес проверки (по умолчанию $MCP_HEALTHCHECK_URL или http://127.0.0.1:8080/healthz)"))
	return cmd
}
