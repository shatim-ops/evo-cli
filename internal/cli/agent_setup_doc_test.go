// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"os"
	"slices"
	"strings"
	"testing"
)

// docs/agent-setup.md is the prompt an agent follows to get access. The
// rule on the link evo login prints is one an agent can keep: it does not
// retell, send or open it, and the person opens it from the terminal on the
// same machine (decision of the owner 17.11, #2057). «Не вставляй в чат» alone
// left the agent free to open the link with its own browser tool.
func TestAgentSetup_LoginLinkRuleIsExecutable(t *testing.T) {
	b, err := os.ReadFile("../../docs/agent-setup.md")
	if err != nil {
		t.Fatal(err)
	}
	// The text is wrapped: a phrase may break at any space.
	doc := strings.Join(strings.Fields(string(b)), " ")
	for _, want := range []string{
		"не пересказывай, не отправляй и не открывай",
		"человек открывает её сам из терминала на этой же машине",
		// The failure step shows evo's error, not its output with the link
		// («Риск», conclusion 282, У1).
		"ошибку и подсказку, которые напечатал evo, — без ссылки входа",
		// A person who cannot see the agent's terminal runs evo login
		// themselves (282, У2).
		"попроси человека самому выполнить `evo login --for agent`",
		// Step 4 closes access by where the key came from: evo logout
		// deletes only a key of evo login; a key of evo configure or of the
		// console is deleted by the person in the console (Astra #2097).
		"Ключ из `evo login --for agent`: `evo logout --profile agent`",
		"Ключ из `evo configure` или личного кабинета: `evo logout` его не удаляет",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/agent-setup.md does not say %q", want)
		}
	}
}

// #2055, #2056: every client of agentClients that writes a local configuration
// file is listed in step 3 of docs/agent-setup.md, step 4 accounts for clients
// that reload configuration automatically (OpenCode), and every --print command
// in the schema mapping table runs and yields valid JSON/TOML matching the
// wrapper and fields the document describes.
func TestAgentSetup_DocClientsAndPrintSchemas(t *testing.T) {
	b, err := os.ReadFile("../../docs/agent-setup.md")
	if err != nil {
		t.Fatal(err)
	}
	raw := string(b)
	doc := strings.Join(strings.Fields(raw), " ")

	for _, c := range agentClients {
		if len(c.config) == 0 {
			continue
		}
		cell := "| `" + c.name + "` |"
		if !strings.Contains(raw, cell) {
			t.Errorf("docs/agent-setup.md step 3 table lacks client %s (%s)", c.name, cell)
		}
	}
	for _, want := range []string{
		"перечитывает настройки сам (например, OpenCode)",
		"перечитать MCP-серверы клиента",
		"`mcpServers.evo`",
		"`servers.evo`",
		"`mcp.servers.evo`",
		"`[mcp_servers.evo]`",
	} {
		if !strings.Contains(doc, want) {
			t.Errorf("docs/agent-setup.md lacks %q", want)
		}
	}

	setupAgent(t)
	fullArgs := []string{"--profile", "agent", "mcp"}
	defaultArgs := []string{"--profile", "agent", "mcp", "--toolsets", strings.Join(defaultToolsets, ",")}

	for _, cmdLine := range []struct {
		cmd        string
		kind       string
		wantArgs   []string
		mustInDocs bool
	}{
		{"evo agent setup --profile agent --toolsets all --print json", "mcpServers", fullArgs, true},
		{"evo agent setup --client vscode --profile agent --toolsets all --print json", "servers", fullArgs, true},
		{"evo agent setup --client opencode --profile agent --toolsets all --print json", "mcp.servers", fullArgs, true},
		{"evo agent setup --profile agent --toolsets all --print toml", "toml", fullArgs, true},
		{"evo agent setup --profile agent --print json", "mcpServers", defaultArgs, false},
		{"evo agent setup --client vscode --profile agent --print json", "servers", defaultArgs, false},
		{"evo agent setup --client opencode --profile agent --print json", "mcp.servers", defaultArgs, false},
		{"evo agent setup --profile agent --print toml", "toml", defaultArgs, false},
	} {
		if cmdLine.mustInDocs && !strings.Contains(raw, "`"+cmdLine.cmd+"`") {
			t.Errorf("docs/agent-setup.md does not show command %q", cmdLine.cmd)
		}
		code, stdout, stderr := runCLI(t, "", strings.Fields(cmdLine.cmd)[1:]...)
		if code != 0 {
			t.Fatalf("%s: exit %d: %s", cmdLine.cmd, code, stderr)
		}
		if cmdLine.kind == "toml" {
			if !strings.Contains(stdout, "[mcp_servers.evo]") || !strings.Contains(stdout, `"--profile", "agent", "mcp"`) {
				t.Errorf("toml output:\n%s", stdout)
			}
			continue
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(stdout), &parsed); err != nil {
			t.Fatalf("%s: invalid JSON: %v\n%s", cmdLine.cmd, err, stdout)
		}
		cur := parsed
		for _, k := range strings.Split(cmdLine.kind, ".") {
			cur, _ = cur[k].(map[string]any)
		}
		evoEntry, ok := cur["evo"].(map[string]any)
		if !ok {
			t.Fatalf("%s: no %s.evo in:\n%s", cmdLine.cmd, cmdLine.kind, stdout)
		}
		if cmdLine.kind == "mcp.servers" {
			if evoEntry["type"] != "local" {
				t.Errorf("opencode type = %v, want local", evoEntry["type"])
			}
			var got []string
			for _, v := range evoEntry["command"].([]any) {
				got = append(got, v.(string))
			}
			if !slices.Equal(got, append([]string{"evo"}, cmdLine.wantArgs...)) {
				t.Errorf("opencode command = %v, want %v", got, append([]string{"evo"}, cmdLine.wantArgs...))
			}
		} else {
			if cmdLine.kind == "servers" && evoEntry["type"] != "stdio" {
				t.Errorf("vscode type = %v, want stdio", evoEntry["type"])
			}
			var got []string
			for _, v := range evoEntry["args"].([]any) {
				got = append(got, v.(string))
			}
			if evoEntry["command"] != "evo" || !slices.Equal(got, cmdLine.wantArgs) {
				t.Errorf("%s entry = %+v", cmdLine.kind, evoEntry)
			}
		}
	}
}
