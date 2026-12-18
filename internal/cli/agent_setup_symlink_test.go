// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// A directory link must stop setup before the diff, even when the file
// does not exist and writing it would first create directories through it.
func TestAgentSetup_DirectorySymlink(t *testing.T) {
	for _, scope := range []agentScope{scopeProject, scopeUser} {
		check := func(client, dir, file, flag string) {
			t.Run(string(scope)+"/"+client+"/"+dir+flag, func(t *testing.T) {
				checkAgentDirectorySymlink(t, scope, client, dir, file, flag)
			})
		}
		check("gemini", ".gemini", "settings.json", "")
		check("cursor", ".cursor", "mcp.json", "")
		check("codex", ".codex", "config.toml", "")
		check("claude-code", ".claude", "", "--skill")
		check("claude-code", ".claude", "skills/evo/SKILL.md", "--skill-only")
		check("claude-code", ".claude/skills", "evo/SKILL.md", "--skill-only")
		check("claude-code", ".claude/skills/evo", "", "--skill-only")
		check("claude-code", ".claude/skills/evo/cards", "", "--skill-only")
		if scope == scopeProject {
			check("vscode", ".vscode", "mcp.json", "")
		} else {
			check("vscode", "Code", "User/mcp.json", "")
			check("vscode", ".", "Code/User/mcp.json", "")
			check("claude-desktop", "Claude", "claude_desktop_config.json", "")
			check("opencode", "opencode", "opencode.jsonc", "")
			check("opencode", ".", "opencode/opencode.json", "")
			check("gemini", ".gemini", "GEMINI.md", "--skill-only")
			check("codex", ".codex", "AGENTS.md", "--skill-only")
		}
	}
}

func TestAgentSetup_SeparateUserConfig(t *testing.T) {
	setupAgent(t)
	base := filepath.Join(t.TempDir(), "xdg")
	t.Setenv("XDG_CONFIG_HOME", base)
	args := []string{"agent", "setup", "--scope", "user", "--client", "opencode"}
	if code, _, stderr := runCLI(t, "", append(args, "--dry-run")...); code != 0 {
		t.Fatalf("preview: exit %d: %s", code, stderr)
	}
	if _, err := os.Lstat(base); !os.IsNotExist(err) {
		t.Fatalf("preview created the configuration directory: %v", err)
	}
	if code, _, stderr := runCLI(t, "", append(args, "--yes")...); code != 0 {
		t.Fatalf("write: exit %d: %s", code, stderr)
	}
	path := filepath.Join(base, "opencode", "opencode.json")
	if !holdsEvoEntry(mustClient(t, "opencode"), fileBytes(t, path)) {
		t.Errorf("missing entry in %s", path)
	}
}

func checkAgentDirectorySymlink(t *testing.T, scope agentScope, client, dir, file, flag string) {
	t.Helper()
	const marker = "outside-setup-marker"
	home := setupAgent(t)
	base := "."
	if scope == scopeUser {
		base = home
		switch client {
		case "vscode", "claude-desktop":
			base = userConfigDir(home)
		case "opencode":
			base = os.Getenv("XDG_CONFIG_HOME")
		}
	}
	link := filepath.Join(base, dir)
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	symlinkOrSkip(t, outside, link)
	target := filepath.Join(outside, file)
	original := `{"note":"` + marker + `"}`
	if client == "codex" {
		original = `note = "` + marker + `"`
	}
	if file != "" {
		putFile(t, target, []byte(original), 0o600)
	}
	args := []string{"agent", "setup", "--client", client, "--scope", string(scope)}
	if flag != "" {
		args = append(args, flag)
	}
	for _, mode := range [][]string{{"--dry-run", "--json"}, {}, {"--yes"}} {
		code, stdout, stderr := runCLI(t, "", append(args, mode...)...)
		out := stdout + stderr
		if code != clerrors.ExitAuth || (slices.Contains(mode, "--json") && !strings.Contains(out, `"reason":"CONFIG_INVALID"`)) {
			t.Errorf("%v: exit %d, want CONFIG_INVALID (2)", mode, code)
		}
		if strings.Contains(out, marker) {
			t.Errorf("%v: printed data from outside the scope", mode)
		}
		if file == "" {
			if entries, err := os.ReadDir(outside); err != nil || len(entries) != 0 {
				t.Fatalf("%v: expected empty directory, got %v, %v", mode, entries, err)
			}
		} else if string(fileBytes(t, target)) != original {
			t.Fatalf("%v: changed the file through the link", mode)
		}
	}
	if client == "claude-code" {
		path := clientReads[client][scope](home, ".", userConfigDir(home))
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("wrote %s despite unsafe skill path: %v", path, err)
		}
	}
}

// The file is absent both times. Comparing only the file after the prompt
// cannot detect the new link, even when it points within the scope.
func TestAgentSetup_DirectorySymlinkAtPrompt(t *testing.T) {
	setupAgent(t)
	if err := os.Mkdir("other", 0o700); err != nil {
		t.Fatal(err)
	}
	symlinkOrSkip(t, "other", "link")
	oldIn := confirm.Stdin
	t.Cleanup(func() { confirm.Stdin = oldIn })
	confirm.StdinIsTTY = func() bool { return true }
	var renameErr error
	confirm.Stdin = &mutateOnReadReader{
		onRead: func() { renameErr = os.Rename("link", ".gemini") },
		r:      strings.NewReader("y\n"),
	}
	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "gemini")
	if renameErr != nil || code != clerrors.ExitAuth {
		t.Fatalf("rename: %v, exit %d: %s", renameErr, code, stderr)
	}
	if entries, err := os.ReadDir("other"); err != nil || len(entries) != 0 {
		t.Errorf("wrote through the new link: %v, %v", entries, err)
	}
}

func TestAgentSetup_SymlinkAboveScope(t *testing.T) {
	home := setupAgent(t)
	alias := filepath.Join(t.TempDir(), "alias")
	symlinkOrSkip(t, filepath.Dir(home), alias)
	t.Chdir(filepath.Join(alias, "work"))
	t.Setenv("HOME", filepath.Join(alias, "home"))
	t.Setenv("USERPROFILE", filepath.Join(alias, "home"))
	for _, scope := range []agentScope{scopeProject, scopeUser} {
		args := []string{"agent", "setup", "--client", "gemini", "--scope", string(scope)}
		for _, mode := range []string{"--dry-run", "--yes"} {
			if code, _, stderr := runCLI(t, "", append(args, mode)...); code != 0 {
				t.Fatalf("%s %s: exit %d: %s", scope, mode, code, stderr)
			}
		}
		path := clientReads["gemini"][scope](home, ".", userConfigDir(home))
		if !holdsEvoEntry(mustClient(t, "gemini"), fileBytes(t, path)) {
			t.Errorf("missing entry in %s", path)
		}
	}
}
