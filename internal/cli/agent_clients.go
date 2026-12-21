// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/agentconf"
)

// The MCP clients 'evo agent setup' knows, as data: where each keeps its
// servers, under which key, and how it spells an entry. A client is a row
// of agentClients; the code reads the table and has no case per client.
// The owner's decisions on the defaults (docs/internal/agent-setup/spec.md,
// В-1…В-4) are the constants and the readOnly column below.

// agentScope is where a configuration lives: the project (the working
// directory) or the user's home.
type agentScope string

const (
	scopeProject agentScope = "project"
	scopeUser    agentScope = "user"
)

// defaultScope is the scope without --scope (В-1, D22): the project, so
// what is connected is in sight and nothing lives globally. A client may
// name another (agentClient.scope), and one without a file of its scope
// uses the one it has.
const defaultScope = scopeProject

// defaultToolsets are the groups the agent sees without --toolsets (В-2):
// deploy and the VM with its network, disks and images, not all ~150 tools;
// and auth (whoami, doctor): the tools an agent is told to call first when
// a call fails on the key or lands in an unexpected project (D2-W).
var defaultToolsets = []string{"deploy", "vm", "vpc", "disk", "image", "auth"}

// releasedDefaultToolsets is the default of the released evo (1.7.2), before
// auth joined it: an entry evo wrote with it is evo's own, and a setup
// without --toolsets replaces it after the diff and the consent, without
// --force («Риск», conclusion 87).
var releasedDefaultToolsets = []string{"deploy", "vm", "vpc", "disk", "image"}

// configFormat is the language of a client's configuration file.
type configFormat string

const (
	formatJSON configFormat = "json"
	formatTOML configFormat = "toml"
)

// baseDir is the directory a client's file is under.
type baseDir int

const (
	inWorkDir    baseDir = iota // the working directory: the project
	inHome                      // os.UserHomeDir
	inUserConfig                // os.UserConfigDir: %APPDATA% on Windows, ~/Library/Application Support on macOS
	inXDGConfig                 // $XDG_CONFIG_HOME, or ~/.config on every OS (OpenCode)
)

func (b baseDir) dir() (string, error) {
	switch b {
	case inHome:
		return os.UserHomeDir()
	case inUserConfig:
		return os.UserConfigDir()
	case inXDGConfig:
		if d := os.Getenv("XDG_CONFIG_HOME"); d != "" {
			return d, nil
		}
		h, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		return filepath.Join(h, ".config"), nil
	}
	return os.Getwd()
}

// clientFile is a file of a client: rel (slash-separated) under base. When alt
// is set and already on disk (e.g. opencode.jsonc, which OpenCode reads after
// opencode.json so its settings win when both exist), alt is chosen; when alt
// is absent, rel is used.
type clientFile struct {
	base baseDir
	rel  string
	alt  string
}

func (f clientFile) path() (string, error) {
	var root *os.Root
	if f.alt != "" {
		var err error
		root, err = f.base.openAgentRoot()
		if err != nil {
			return "", err
		}
		defer root.Close()
	}
	path, _, _, err := f.paths(root)
	return path, err
}

// paths returns the file to write (alt when it is on disk, else rel), the
// paired base file rel whenever alt is chosen (whether rel already exists or
// may appear while waiting for confirmation), and altGuard when rel is chosen
// so write can detect if alt appeared while waiting.
func (f clientFile) paths(root *os.Root) (path, shadowed, altGuard string, err error) {
	dir, err := f.base.dir()
	if err != nil {
		return "", "", "", err
	}
	rel := filepath.Join(dir, filepath.FromSlash(f.rel))
	if f.alt != "" {
		alt := filepath.Join(dir, filepath.FromSlash(f.alt))
		parent, err := openAgentDir(root, alt, false)
		if err != nil {
			return "", "", "", agentFileError(alt, err)
		}
		if parent != nil {
			defer parent.Close()
			if _, err := parent.Lstat(filepath.Base(alt)); err == nil {
				return alt, rel, "", nil
			} else if !errors.Is(err, os.ErrNotExist) {
				return "", "", "", agentFileError(alt, err)
			}
		}
		return rel, "", alt, nil
	}
	return rel, "", "", nil
}

// skillFile is where --skill puts the rules: a file all evo's (SKILL.md,
// with its front matter) or a section of a file the user keeps (AGENTS.md).
type skillFile struct {
	clientFile
	whole bool
}

// agentClient describes one MCP client.
type agentClient struct {
	name  string // --client
	title string // as the client calls itself
	docs  string // the client's documentation of the format

	format  configFormat
	servers string // the object (JSON) or table (TOML) of the servers
	// comments: the client reads its JSON with comments and trailing
	// commas (JSONC), so a file may have them.
	comments bool
	// config are the client's files by scope; none: the client's file is
	// not on this machine, and the entry is printed (--print).
	config map[agentScope]clientFile
	skill  map[agentScope]skillFile
	// scope is the scope without --scope, when not defaultScope: the file
	// the client reads whatever the project.
	scope agentScope

	// How the client spells an entry.
	stdioType string // "type" of a stdio entry; "" for none
	// commandArgv: "command" is one array of the executable and its
	// arguments, with no "args" key (OpenCode).
	commandArgv bool
	httpType    string // "type" of an HTTP entry; "" for none
	urlKey      string // the key of the server's URL
	// httpNoOAuth: "oauth": false on an HTTP entry so the client uses
	// the Bearer header instead of starting OAuth discovery (OpenCode).
	httpNoOAuth bool
	// tokenRef is how the client reads an environment variable in a
	// header, a format of the variable's name; "" when it cannot, and
	// the header gets a placeholder to replace.
	tokenRef string
	// tokenEnvKey: the client takes the name of the token's variable in
	// this key instead of a header (Codex: bearer_token_env_var).
	tokenEnvKey string
	// dropKeys, dropOnHTTP, dropOnStdio: keys forbidden by the client's
	// entry schema (always, on an HTTP entry, or on a stdio entry) so a
	// replacement strips them instead of keeping them as user keys.
	dropKeys    []string
	dropOnHTTP  []string
	dropOnStdio []string

	// fullPath: the client starts evo by the full path of this evo, not
	// from a PATH — a desktop app does not read the shell's PATH. evo
	// doctor checks such an entry (agentEntryChecks), and reads it as JSON:
	// a client of fullPath has a JSON file (TestDoctor_ClientsOfFullPathAreRead).
	fullPath bool
	// stdioOnly: the file holds only servers the client starts itself;
	// a remote server is connected in the client's settings (--http is
	// refused before anything is written).
	stdioOnly bool
	// systems are the operating systems (GOOS) the client has a build
	// for; none: every one. Elsewhere setup is refused before anything is
	// written, and --print still prints the entry.
	systems []string

	// readOnly: --read-only by default (В-4) — the client is an agent
	// nobody watches, which sets confirmed=true itself.
	readOnly bool
	// legacyDefault: an earlier release of evo wrote releasedDefaultToolsets
	// (before auth joined defaultToolsets) for this client, so that exact
	// entry is upgraded without --force. False for clients added in 1.10+.
	legacyDefault bool
	// reloadEN, reloadRU: how the client picks up a file change, when not
	// the generic restart/reload hint.
	reloadEN, reloadRU string
	// noteEN, noteRU: what to know about the client after setup.
	noteEN, noteRU string
}

// agentClients are the clients of 'evo agent setup', by --client.
var agentClients = []agentClient{
	{
		name: "claude-code", title: "Claude Code", docs: "https://code.claude.com/docs/en/mcp",
		format: formatJSON, servers: "mcpServers", legacyDefault: true,
		config: map[agentScope]clientFile{scopeProject: {base: inWorkDir, rel: ".mcp.json"}, scopeUser: {base: inHome, rel: ".claude.json"}},
		skill: map[agentScope]skillFile{
			scopeProject: {clientFile{base: inWorkDir, rel: ".claude/skills/evo/SKILL.md"}, true},
			scopeUser:    {clientFile{base: inHome, rel: ".claude/skills/evo/SKILL.md"}, true},
		},
		httpType: "http", urlKey: "url", tokenRef: "${%s}",
	},
	{
		name: "cursor", title: "Cursor", docs: "https://cursor.com/docs/context/mcp",
		format: formatJSON, servers: "mcpServers", legacyDefault: true,
		config: map[agentScope]clientFile{scopeProject: {base: inWorkDir, rel: ".cursor/mcp.json"}, scopeUser: {base: inHome, rel: ".cursor/mcp.json"}},
		skill:  map[agentScope]skillFile{scopeProject: {clientFile{base: inWorkDir, rel: "AGENTS.md"}, false}},
		urlKey: "url", tokenRef: "${env:%s}",
	},
	{
		name: "vscode", title: "VS Code", docs: "https://code.visualstudio.com/docs/copilot/reference/mcp-configuration",
		format: formatJSON, servers: "servers", comments: true, legacyDefault: true,
		config:    map[agentScope]clientFile{scopeProject: {base: inWorkDir, rel: ".vscode/mcp.json"}, scopeUser: {base: inUserConfig, rel: "Code/User/mcp.json"}},
		skill:     map[agentScope]skillFile{scopeProject: {clientFile{base: inWorkDir, rel: "AGENTS.md"}, false}},
		stdioType: "stdio", httpType: "http", urlKey: "url", tokenRef: "${env:%s}",
	},
	{
		name: "gemini", title: "Gemini CLI", docs: "https://geminicli.com/docs/tools/mcp-server/",
		format: formatJSON, servers: "mcpServers", legacyDefault: true,
		config: map[agentScope]clientFile{scopeProject: {base: inWorkDir, rel: ".gemini/settings.json"}, scopeUser: {base: inHome, rel: ".gemini/settings.json"}},
		skill: map[agentScope]skillFile{
			scopeProject: {clientFile{base: inWorkDir, rel: "GEMINI.md"}, false},
			scopeUser:    {clientFile{base: inHome, rel: ".gemini/GEMINI.md"}, false},
		},
		urlKey: "httpUrl", tokenRef: "${%s}",
	},
	{
		name: "codex", title: "Codex", docs: "https://developers.openai.com/codex/mcp",
		format: formatTOML, servers: "mcp_servers", legacyDefault: true,
		config: map[agentScope]clientFile{scopeProject: {base: inWorkDir, rel: ".codex/config.toml"}, scopeUser: {base: inHome, rel: ".codex/config.toml"}},
		skill: map[agentScope]skillFile{
			scopeProject: {clientFile{base: inWorkDir, rel: "AGENTS.md"}, false},
			scopeUser:    {clientFile{base: inHome, rel: ".codex/AGENTS.md"}, false},
		},
		// Codex reads .codex/config.toml of a trusted project only (D22).
		scope:  scopeUser,
		urlKey: "url", tokenEnvKey: "bearer_token_env_var",
		noteEN: "Codex reads .codex/config.toml of a project only when the project is trusted; --scope project writes that file.",
		noteRU: "Codex читает .codex/config.toml проекта, только если проект доверенный; --scope project пишет этот файл.",
	},
	{
		// Format documentation: https://opencode.ai/docs/mcp-servers/ (linked in docs/agent-setup.md).
		name: "opencode", title: "OpenCode", docs: "docs/agent-setup.md",
		format: formatJSON, servers: "mcp.servers", comments: true,
		config: map[agentScope]clientFile{
			scopeProject: {base: inWorkDir, rel: "opencode.json", alt: "opencode.jsonc"},
			scopeUser:    {base: inXDGConfig, rel: "opencode/opencode.json", alt: "opencode/opencode.jsonc"},
		},
		skill: map[agentScope]skillFile{
			scopeProject: {clientFile{base: inWorkDir, rel: "AGENTS.md"}, false},
			scopeUser:    {clientFile{base: inXDGConfig, rel: "opencode/AGENTS.md"}, false},
		},
		stdioType: "local", commandArgv: true,
		httpType: "remote", urlKey: "url", httpNoOAuth: true, tokenRef: "{env:%s}",
		dropKeys:    []string{"args"},
		dropOnHTTP:  []string{"command", "environment", "cwd"},
		dropOnStdio: []string{"url", "headers", "oauth"},
		reloadEN:    "OpenCode reloads its configuration automatically; if the evo tools do not appear in the session, check /mcps or reload MCP servers.",
		reloadRU:    "OpenCode перечитывает настройки сам; если инструменты evo не появились в сессии, проверьте /mcps или перечитайте MCP-серверы.",
	},
	{
		// A desktop app: it reads only the file of the user, and starts evo
		// without the shell's PATH. No build for Linux.
		name: "claude-desktop", title: "Claude Desktop", docs: "https://modelcontextprotocol.io/docs/develop/connect-local-servers",
		format: formatJSON, servers: "mcpServers", legacyDefault: true,
		config:    map[agentScope]clientFile{scopeUser: {base: inUserConfig, rel: "Claude/claude_desktop_config.json"}},
		scope:     scopeUser,
		urlKey:    "url",
		fullPath:  true,
		stdioOnly: true,
		systems:   []string{"darwin", "windows"},
		noteEN:    "Claude Desktop starts evo by the full path written here: after moving evo elsewhere, run this again. Quit Claude Desktop fully and start it again to load the change.",
		noteRU:    "Claude Desktop запускает evo по записанному здесь полному пути: после переноса evo в другое место выполните команду снова. Полностью закройте Claude Desktop и откройте снова, чтобы он прочитал изменение.",
	},
	{
		// The path of the agent's mcp.json depends on where it runs (a VM,
		// Container Apps, AI Agents) and is not confirmed by public
		// documentation (В-3): the entry is printed.
		name: "gigaagent", title: "ГигаАгент",
		format: formatJSON, servers: "mcpServers",
		httpType: "http", urlKey: "url",
		readOnly: true,
		noteEN:   "Put this into the agent's mcp.json, and run 'evo configure' as the user the agent runs evo as (docs/mcp.md: the autonomous read-only agent).",
		noteRU:   "Вставьте это в mcp.json агента и выполните 'evo configure' под тем пользователем, от имени которого агент запускает evo (docs/mcp.md, «Автономный агент только на чтение»).",
	},
}

// lookupClient finds the client named name.
func lookupClient(name string) (agentClient, bool) {
	for _, c := range agentClients {
		if c.name == name {
			return c, true
		}
	}
	return agentClient{}, false
}

// clientNames are the names of agentClients, sorted.
func clientNames() []string {
	names := make([]string, len(agentClients))
	for i, c := range agentClients {
		names[i] = c.name
	}
	sort.Strings(names)
	return names
}

// defaultScope is the scope the client gets without --scope.
func (c agentClient) defaultScope() agentScope {
	if c.scope != "" {
		return c.scope
	}
	return defaultScope
}

// hostOS is the operating system the files are looked for on (a variable:
// the tests set it).
var hostOS = runtime.GOOS

// files are the client's files on this operating system: none where the
// client has no build (systems).
func (c agentClient) files() map[agentScope]clientFile {
	if len(c.systems) > 0 && !slices.Contains(c.systems, hostOS) {
		return nil
	}
	return c.config
}

// systemNames name the client's operating systems for the help.
func (c agentClient) systemNames() string {
	names := map[string]string{"darwin": "macOS", "windows": "Windows", "linux": "Linux"}
	out := make([]string, len(c.systems))
	for i, s := range c.systems {
		out[i] = names[s]
	}
	return strings.Join(out, ", ")
}

// scopes are the scopes the client has files of, project first.
func (c agentClient) scopes() []agentScope {
	var out []agentScope
	files := c.files()
	for _, s := range []agentScope{scopeProject, scopeUser} {
		if _, ok := files[s]; ok {
			out = append(out, s)
		}
	}
	return out
}

// serverSpec is the evo server the entry starts or reaches.
type serverSpec struct {
	args []string // stdio: the arguments of evo
	url  string   // HTTP: the server's MCP endpoint
}

// evoCommand is the command a client starts: evo from its PATH, as in the
// recipes of docs/mcp.md.
const evoCommand = "evo"

// executable is the path of this evo (a variable: the tests set it).
var executable = os.Executable

// command is what the client starts: this evo by the path it was started
// by (fullPath), else evo from the client's PATH. A link is not resolved:
// a package manager keeps the link and replaces what it points to on an
// update (Homebrew: /opt/homebrew/bin/evo → Cellar/evo/<version>; «Риск»,
// R-53). server refuses a client of fullPath when the path is unknown.
func (c agentClient) command() string {
	if !c.fullPath {
		return evoCommand
	}
	if p, err := executable(); err == nil {
		return p
	}
	return evoCommand
}

// entry is the client's entry of the server. It holds no secret: the
// Cloud.ru key stays in the profile of 'evo configure', and the bearer
// token of HTTP is named, never written (placeholder reports whether the
// header has a placeholder to replace instead).
func (c agentClient) entry(s serverSpec) (e agentconf.Entry, placeholder bool) {
	if s.url == "" {
		if c.stdioType != "" {
			e = append(e, agentconf.Field{Key: "type", Value: c.stdioType})
		}
		if c.commandArgv {
			cmd := append([]string{c.command()}, s.args...)
			return append(e, agentconf.Field{Key: "command", Value: cmd}), false
		}
		return append(e, agentconf.Field{Key: "command", Value: c.command()}, agentconf.Field{Key: "args", Value: s.args}), false
	}
	if c.httpType != "" {
		e = append(e, agentconf.Field{Key: "type", Value: c.httpType})
	}
	e = append(e, agentconf.Field{Key: c.urlKey, Value: s.url})
	if c.httpNoOAuth {
		e = append(e, agentconf.Field{Key: "oauth", Value: false})
	}
	if c.tokenEnvKey != "" {
		return append(e, agentconf.Field{Key: c.tokenEnvKey, Value: envBearerToken}), false
	}
	token, placeholder := "<"+envBearerToken+">", true
	if c.tokenRef != "" {
		token, placeholder = fmt.Sprintf(c.tokenRef, envBearerToken), false
	}
	return append(e, agentconf.Field{Key: "headers", Value: agentconf.Entry{{Key: "Authorization", Value: "Bearer " + token}}}), placeholder
}

// genericClient is the common entry schema printed when --print is used
// without --client, or in a format other than the client's own: mcpServers in
// JSON, [mcp_servers] in TOML.
func genericClient(format configFormat) agentClient {
	if format == formatTOML {
		return agentClient{format: formatTOML, servers: sharedServers[formatTOML], urlKey: "url", tokenEnvKey: "bearer_token_env_var"}
	}
	return agentClient{format: formatJSON, servers: sharedServers[formatJSON], httpType: "http", urlKey: "url", tokenRef: "${%s}"}
}

// render is a configuration file holding only the entry, in format: under
// the client's servers key in its own format, else under the key most
// clients of that format share.
func (c agentClient) render(format configFormat, e agentconf.Entry) []byte {
	servers := c.servers
	if format != c.format {
		servers = sharedServers[format]
	}
	if format == formatTOML {
		return agentconf.TOMLDocument(append(strings.Split(servers, "."), mcpServerName), e)
	}
	return agentconf.JSONDocument(servers, mcpServerName, e)
}

// merge puts the entry into the client's configuration file old. Only the
// keys evo writes (and any keys forbidden by the client's schema for this
// transport) are replaced: valid user keys stay.
func (c agentClient) merge(old []byte, e agentconf.Entry) (agentconf.Result, error) {
	own := c.ownedKeysFor(e)
	if c.format == formatTOML {
		return agentconf.TOML(old, []string{c.servers, mcpServerName}, e, own)
	}
	return agentconf.JSON(old, c.servers, mcpServerName, e, own, c.comments)
}

// mergePaired merges e into target while consulting and validating a paired
// lower-precedence file base (e.g. opencode.json beside opencode.jsonc).
func (c agentClient) mergePaired(target, base []byte, baseExists bool, e agentconf.Entry) (agentconf.PairedResult, bool, error) {
	own := c.ownedKeysFor(e)
	return agentconf.JSONPaired(target, base, baseExists, c.servers, mcpServerName, e, own, c.comments)
}

// ownedKeysFor are the keys evo owns or strips when merging entry e: the keys
// evo writes on either transport, plus any keys forbidden by the client's
// schema on every entry or on e's transport.
func (c agentClient) ownedKeysFor(e agentconf.Entry) []string {
	keys := c.ownedKeys()
	add := func(more []string) {
		for _, k := range more {
			if !slices.Contains(keys, k) {
				keys = append(keys, k)
			}
		}
	}
	add(c.dropKeys)
	isHTTP := false
	for _, f := range e {
		if f.Key == c.urlKey {
			isHTTP = true
			break
		}
	}
	if isHTTP {
		add(c.dropOnHTTP)
	} else {
		add(c.dropOnStdio)
	}
	return keys
}

// ownedKeys are the keys of the client's entry evo writes, of either
// transport: the stdio entry and the HTTP one, as entry spells them.
func (c agentClient) ownedKeys() []string {
	var keys []string
	for _, s := range []serverSpec{{}, {url: "http://evo"}} {
		e, _ := c.entry(s)
		for _, f := range e {
			if !slices.Contains(keys, f.Key) {
				keys = append(keys, f.Key)
			}
		}
	}
	return keys
}

// mcpServerName is the name of evo's entry in a client's servers.
const mcpServerName = "evo"

// sharedServers is the servers key most clients of a format use.
var sharedServers = map[configFormat]string{formatJSON: "mcpServers", formatTOML: "mcp_servers"}
