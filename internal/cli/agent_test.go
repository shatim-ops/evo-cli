// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/agentconf"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// -update-golden rewrites the .want files of testdata/agent from what
// 'evo agent setup' writes; review the diff before committing it.
var updateGolden = flag.Bool("update-golden", false, "rewrite internal/cli/testdata/agent/*/*.want")

// agentGoldenDir is absolute: the tests run in a temporary working
// directory (setupAgent).
var agentGoldenDir = func() string {
	dir, err := filepath.Abs(filepath.Join("testdata", "agent"))
	if err != nil {
		panic(err)
	}
	return dir
}()

// fakeBearerToken is an MCP_BEARER_TOKEN no file may contain.
const fakeBearerToken = "fake-bearer-token-0123456789abcdef0123456789"

// setupAgent isolates 'evo agent setup': temporary project (the working
// directory) and home (HOME, USERPROFILE and the user configuration
// directory of every OS), a fake key in the environment, no terminal. It
// returns the home directory.
func setupAgent(t *testing.T) string {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "CLOUDRU_") || strings.HasPrefix(k, "EVOLUTION_") {
			t.Setenv(k, "")
		}
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	work := filepath.Join(root, "work")
	for _, d := range []string{home, work} {
		if err := os.Mkdir(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
	t.Setenv("APPDATA", filepath.Join(home, "AppData", "Roaming"))
	t.Setenv(config.EnvConfigDir, filepath.Join(home, "evo-config"))
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	t.Setenv(envBearerToken, fakeBearerToken)
	t.Chdir(work)
	oldTTY := confirm.StdinIsTTY
	confirm.StdinIsTTY = func() bool { return false }
	t.Cleanup(func() { confirm.StdinIsTTY = oldTTY })
	// One system and one evo for the golden files on every runner: a
	// client of some systems writes its file, and a full path is this one.
	oldOS, oldExe := hostOS, executable
	hostOS, executable = "darwin", func() (string, error) { return fakeEvoPath, nil }
	t.Cleanup(func() { hostOS, executable = oldOS, oldExe })
	newProcess()
	return home
}

// fakeEvoPath is the full path of evo a client of fullPath gets in tests.
const fakeEvoPath = "/opt/evo/bin/evo"

// clientPath is the client's file of the scope, after setupAgent.
func clientPath(t *testing.T, c agentClient, s agentScope) string {
	t.Helper()
	p, err := c.config[s].path()
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// readFixture reads a fixture with "\n" line endings, whatever git made of
// them.
func readFixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(agentGoldenDir, name))
	if err != nil {
		t.Fatal(err)
	}
	return bytes.ReplaceAll(b, []byte("\r\n"), []byte("\n"))
}

// golden compares got with the fixture name (or rewrites it).
func golden(t *testing.T, name string, got []byte) {
	t.Helper()
	path := filepath.Join(agentGoldenDir, name)
	if *updateGolden {
		if err := os.WriteFile(path, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if want := readFixture(t, name); !bytes.Equal(got, want) {
		t.Errorf("%s differs (regenerate: go test ./internal/cli -run TestAgentSetup_Golden -update-golden)\ngot:\n%s\nwant:\n%s", path, got, want)
	}
}

func putFile(t *testing.T, path string, data []byte, perm os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, perm); err != nil {
		t.Fatal(err)
	}
}

func fileBytes(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// Every client with a file, every case of acceptance criterion 1 of the
// spec: an empty project, a file with other servers (kept), the same evo
// (nothing changes, exit 0), another evo (refused without --force, replaced
// with it), a broken file (refused with the line, left as it is), and the
// entry of an HTTP server. A client without a file prints its entry.
func TestAgentSetup_Golden(t *testing.T) {
	for _, c := range agentClients {
		t.Run(c.name, func(t *testing.T) {
			if len(c.config) == 0 {
				setupAgent(t)
				for name, args := range map[string][]string{"print": nil, "http": {"--http", "https://agent.example.com/mcp"}} {
					code, stdout, stderr := runCLI(t, "", append([]string{"agent", "setup", "--client", c.name}, args...)...)
					if code != 0 {
						t.Fatalf("%s: exit %d: %s", name, code, stderr)
					}
					golden(t, c.name+"/"+name+".want", []byte(stdout))
				}
				return
			}
			setup := func(t *testing.T, in []byte) string {
				setupAgent(t)
				path := clientPath(t, c, c.defaultScope())
				if in != nil {
					putFile(t, path, in, 0o600)
				}
				return path
			}
			run := func(t *testing.T, args ...string) (int, string, string) {
				return runCLI(t, "", append([]string{"agent", "setup", "--client", c.name}, args...)...)
			}

			t.Run("empty", func(t *testing.T) {
				path := setup(t, nil)
				if code, _, stderr := run(t, "--yes"); code != 0 {
					t.Fatalf("exit %d: %s", code, stderr)
				}
				golden(t, c.name+"/empty.want", fileBytes(t, path))
			})
			t.Run("foreign", func(t *testing.T) {
				path := setup(t, readFixture(t, c.name+"/foreign.in"))
				if code, _, stderr := run(t, "--yes"); code != 0 {
					t.Fatalf("exit %d: %s", code, stderr)
				}
				golden(t, c.name+"/foreign.want", fileBytes(t, path))
			})
			t.Run("same", func(t *testing.T) {
				in := readFixture(t, c.name+"/foreign.want")
				path := setup(t, in)
				code, stdout, stderr := run(t) // no --yes: nothing to ask
				if code != 0 || !strings.Contains(stdout, "nothing changed") {
					t.Fatalf("exit %d: %s%s", code, stdout, stderr)
				}
				if !bytes.Equal(fileBytes(t, path), in) {
					t.Error("the file changed")
				}
			})
			t.Run("other", func(t *testing.T) {
				in := readFixture(t, c.name+"/other.in")
				path := setup(t, in)
				code, _, stderr := run(t, "--yes")
				if code != clerrors.ExitGeneral || !strings.Contains(stderr, "different evo entry") || !strings.Contains(stderr, "--force") {
					t.Fatalf("exit %d: %s", code, stderr)
				}
				if !bytes.Equal(fileBytes(t, path), in) {
					t.Fatal("the file changed without --force")
				}
				if code, _, stderr := run(t, "--yes", "--force"); code != 0 {
					t.Fatalf("--force: exit %d: %s", code, stderr)
				}
				golden(t, c.name+"/other.want", fileBytes(t, path))
			})
			t.Run("broken", func(t *testing.T) {
				in := readFixture(t, c.name+"/broken.in")
				path := setup(t, in)
				code, _, stderr := run(t, "--yes", "--force")
				if code != clerrors.ExitAuth || !strings.Contains(stderr, "line ") || !strings.Contains(stderr, "left as it is") {
					t.Fatalf("exit %d: %s", code, stderr)
				}
				if !bytes.Equal(fileBytes(t, path), in) {
					t.Error("the broken file changed")
				}
			})
			t.Run("http", func(t *testing.T) {
				path := setup(t, nil)
				if c.stdioOnly {
					// The file holds no remote server: refused, nothing written.
					code, _, stderr := run(t, "--yes", "--http", "http://127.0.0.1:8080/mcp")
					if code != 1 || !strings.Contains(stderr, "--http") {
						t.Errorf("--http for %s: exit %d, want 1 (USAGE) naming --http: %s", c.name, code, stderr)
					}
					if _, err := os.Stat(path); err == nil {
						t.Errorf("--http for %s wrote %s", c.name, path)
					}
					return
				}
				if code, _, stderr := run(t, "--yes", "--http", "http://127.0.0.1:8080/mcp"); code != 0 {
					t.Fatalf("exit %d: %s", code, stderr)
				}
				golden(t, c.name+"/http.want", fileBytes(t, path))
			})
		})
	}
}

// What the files hold is what the client reads: the golden files parse as
// the client's format, with the entry under the client's servers key.
func TestAgentSetup_GoldenParse(t *testing.T) {
	for _, c := range agentClients {
		if c.format != formatJSON || len(c.config) == 0 {
			continue
		}
		for _, name := range []string{"empty", "foreign", "other", "http"} {
			if name == "http" && c.stdioOnly {
				continue
			}
			data := readFixture(t, c.name+"/"+name+".want")
			if c.comments {
				// JSONC: what the file has beside the entry is checked by
				// agentconf; here the entry is read the same way.
				r, err := agentconf.JSON(data, c.servers, mcpServerName, nil, nil, true)
				if err != nil || r.State == agentconf.Added {
					t.Errorf("%s/%s: no entry (%v)", c.name, name, err)
				}
				continue
			}
			var doc map[string]any
			if err := json.Unmarshal(data, &doc); err != nil {
				t.Errorf("%s/%s: %v", c.name, name, err)
				continue
			}
			cur := doc
			for _, k := range strings.Split(c.servers, ".") {
				cur, _ = cur[k].(map[string]any)
			}
			if cur[mcpServerName] == nil {
				t.Errorf("%s/%s: no %s.%s", c.name, name, c.servers, mcpServerName)
			}
		}
	}
}

// Acceptance criterion 3: neither the Cloud.ru key nor the bearer token of
// the MCP server goes into a file or the printed entry, on any client and
// transport.
func TestAgentSetup_NoSecretInTheFile(t *testing.T) {
	for _, c := range agentClients {
		for _, http := range []bool{false, true} {
			if http && c.stdioOnly {
				continue // --http is refused before anything (TestAgentSetup_Golden)
			}
			setupAgent(t)
			args := []string{"agent", "setup", "--client", c.name, "--yes"}
			if http {
				args = append(args, "--http", "http://127.0.0.1:8080/mcp")
			}
			code, stdout, stderr := runCLI(t, "", args...)
			if code != 0 {
				t.Fatalf("%s: exit %d: %s", c.name, code, stderr)
			}
			texts := []string{stdout, stderr}
			for _, s := range c.scopes() {
				if b, err := os.ReadFile(clientPath(t, c, s)); err == nil {
					texts = append(texts, string(b))
				}
			}
			for _, text := range texts {
				for _, secret := range []string{fakeKeyID, fakeSecret, fakeBearerToken} {
					if strings.Contains(text, secret) {
						t.Errorf("%s (http %v): %q is in the output or the file:\n%s", c.name, http, secret, text)
					}
				}
			}
		}
	}
}

// Acceptance criterion 2: without a terminal and without --yes nothing is
// written (exit 3); --dry-run only shows the diff (exit 0).
func TestAgentSetup_ConsentAndDryRun(t *testing.T) {
	c, _ := lookupClient("claude-code")
	setupAgent(t)
	path := clientPath(t, c, scopeProject)

	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code")
	if code != clerrors.ExitConfirmationRequired || !strings.Contains(stderr, "+++ "+path) {
		t.Fatalf("no --yes: exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("written without consent: %v", err)
	}

	code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--dry-run")
	if code != 0 || !strings.Contains(stdout, `+      "command": "evo",`) {
		t.Fatalf("--dry-run: exit %d: %s%s", code, stdout, stderr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("written on --dry-run: %v", err)
	}

	code, stdout, _ = runCLI(t, "", "agent", "setup", "--client", "claude-code", "--dry-run", "--json")
	var dry struct {
		Status  string
		Preview struct {
			Details struct {
				Files []struct{ Path, Status, Diff string }
			}
		}
	}
	if err := json.Unmarshal([]byte(stdout), &dry); err != nil || code != 0 || dry.Status != "dry_run" ||
		len(dry.Preview.Details.Files) != 1 || dry.Preview.Details.Files[0].Status != "created" {
		t.Fatalf("--dry-run --json: exit %d, %v: %s", code, err, stdout)
	}
}

// At a terminal the person answers; a file the client rewrote while the
// person read the diff is not overwritten.
func TestAgentSetup_Prompt(t *testing.T) {
	c, _ := lookupClient("cursor")
	setupAgent(t)
	path := clientPath(t, c, scopeProject)
	confirm.StdinIsTTY = func() bool { return true }
	oldIn := confirm.Stdin
	t.Cleanup(func() { confirm.Stdin = oldIn })

	confirm.Stdin = strings.NewReader("n\n")
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "cursor"); code != clerrors.ExitConfirmationRequired {
		t.Fatalf("answer n: exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("written after n")
	}

	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	confirm.Stdin = &rewriteOnRead{path: path, answer: "y\n"}
	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "cursor")
	if code != clerrors.ExitGeneral || !strings.Contains(stderr, "changed while evo waited") {
		t.Fatalf("file rewritten meanwhile: exit %d: %s", code, stderr)
	}
	if got := string(fileBytes(t, path)); got != "{}" {
		t.Fatalf("the client's file was overwritten: %s", got)
	}

	confirm.Stdin = strings.NewReader("д\n")
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "cursor"); code != 0 {
		t.Fatalf("answer д: exit %d: %s", code, stderr)
	}
	if !strings.Contains(string(fileBytes(t, path)), `"evo"`) {
		t.Fatal("not written after д")
	}
}

// rewriteOnRead is a person who answers while the client rewrites its file.
type rewriteOnRead struct {
	path, answer string
	data         []byte
	done         bool
}

func (r *rewriteOnRead) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		content := r.data
		if content == nil {
			content = []byte("{}")
		}
		if err := os.WriteFile(r.path, content, 0o600); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.answer)
	r.answer = r.answer[n:]
	return n, nil
}

// chmodOnRead changes a file's permissions while waiting for confirmation.
type chmodOnRead struct {
	path, answer string
	mode         fs.FileMode
	done         bool
}

func (r *chmodOnRead) Read(p []byte) (int, error) {
	if !r.done {
		r.done = true
		if err := os.Chmod(r.path, r.mode); err != nil {
			return 0, err
		}
	}
	n := copy(p, r.answer)
	r.answer = r.answer[n:]
	return n, nil
}

// The mode of a file that is there is kept; a new file is 0600. A symbolic
// link is not written through.
func TestAgentSetup_ModeAndSymlink(t *testing.T) {
	c, _ := lookupClient("claude-code")
	setupAgent(t)
	path := clientPath(t, c, scopeProject)
	putFile(t, path, []byte("{}\n"), 0o600)
	if runtime.GOOS != "windows" {
		// Set the existing file's mode after creation so the caller's umask cannot narrow it.
		if err := os.Chmod(path, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if runtime.GOOS != "windows" {
		if st, _ := os.Stat(path); st.Mode().Perm() != 0o644 {
			t.Errorf("mode of an existing file: %04o, want 0644", st.Mode().Perm())
		}
		user := clientPath(t, c, scopeUser)
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--scope", "user", "--yes"); code != 0 {
			t.Fatalf("--scope user: exit %d: %s", code, stderr)
		}
		if st, _ := os.Stat(user); st.Mode().Perm() != 0o600 {
			t.Errorf("mode of a new file: %04o, want 0600", st.Mode().Perm())
		}
	}

	target := filepath.Join(t.TempDir(), "elsewhere.json")
	putFile(t, target, []byte("{}\n"), 0o600)
	cur := clientPath(t, mustClient(t, "cursor"), scopeProject)
	if err := os.MkdirAll(filepath.Dir(cur), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, cur); err != nil {
		t.Skipf("no symbolic links here: %v", err)
	}
	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "cursor", "--yes")
	if code != clerrors.ExitAuth || !strings.Contains(stderr, "symbolic link") {
		t.Fatalf("symlink: exit %d: %s", code, stderr)
	}
	if got := string(fileBytes(t, target)); got != "{}\n" {
		t.Errorf("written through the link: %s", got)
	}
}

func mustClient(t *testing.T, name string) agentClient {
	t.Helper()
	c, ok := lookupClient(name)
	if !ok {
		t.Fatalf("no client %s", name)
	}
	return c
}

// Writing a local server entry needs a key. Printing it or previewing the
// change does not, even when the file already matches.
func TestAgentSetup_NeedsKey(t *testing.T) {
	setupAgent(t)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
	c := mustClient(t, "cursor")
	path := clientPath(t, c, scopeProject)
	runSetup := func(flags ...string) (int, string, string) {
		t.Helper()
		return runCLI(t, "", append([]string{"agent", "setup", "--client", c.name}, flags...)...)
	}
	code, _, stderr := runSetup("--yes")
	if code != clerrors.ExitAuth || !strings.Contains(stderr, "evo configure") {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	code, stdout, stderr := runSetup("--dry-run")
	if code != 0 || !strings.Contains(stdout, "+++ "+path) || !strings.Contains(stderr, "Cloud.ru key") {
		t.Fatalf("--dry-run: exit %d: %s%s", code, stdout, stderr)
	}
	code, stdout, stderr = runSetup("--dry-run", "--json")
	var preview struct{ Status string }
	var warning struct{ Warning string }
	if code != 0 || json.Unmarshal([]byte(stdout), &preview) != nil || preview.Status != "dry_run" ||
		json.Unmarshal([]byte(stderr), &warning) != nil || !strings.Contains(warning.Warning, "Cloud.ru key") {
		t.Fatalf("--dry-run --json: exit %d: %s%s", code, stdout, stderr)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("file written without a key: %v", err)
	}
	code, stdout, stderr = runSetup("--print", "json")
	if code != 0 || !strings.Contains(stdout, `"mcpServers"`) {
		t.Fatalf("--print: exit %d: %s%s", code, stdout, stderr)
	}
	saveProfile(t, "default", manualProject)
	if code, _, stderr := runSetup("--yes"); code != 0 {
		t.Fatalf("with a profile: exit %d: %s", code, stderr)
	}

	// Keep the entry but make the profile unavailable for the next preview.
	t.Setenv(config.EnvConfigDir, t.TempDir())
	before := fileBytes(t, path)
	code, out, stderr := runSetup("--dry-run", "--json")
	var result struct{ Files []struct{ Status string } }
	if code != 0 || json.Unmarshal([]byte(out), &result) != nil || len(result.Files) != 1 ||
		result.Files[0].Status != "unchanged" || !bytes.Equal(fileBytes(t, path), before) ||
		!strings.Contains(stderr, "Cloud.ru key") {
		t.Fatalf("unchanged entry: exit %d: %s%s", code, out, stderr)
	}
}

// The options reach the entry: the defaults of the owner's decisions,
// --toolsets all, --read-only either way, a profile other than the default,
// and the refusals of bad values.
func TestAgentSetup_Options(t *testing.T) {
	setupAgent(t)
	for _, tc := range []struct {
		args []string
		want string // in the printed entry
		code int
	}{
		{args: []string{"--client", "cursor", "--print", "json"}, want: `"args": [
        "mcp",
        "--toolsets",
        "deploy,vm,vpc,disk,image,auth"
      ]`},
		{args: []string{"--client", "cursor", "--print", "toml", "--toolsets", "all"}, want: `args = ["mcp"]`},
		{args: []string{"--client", "cursor", "--print", "toml", "--read-only", "--toolsets", "VM,k8s,vm"}, want: `args = ["mcp", "--read-only", "--toolsets", "vm,k8s"]`},
		{args: []string{"--client", "gigaagent", "--read-only=false", "--toolsets", "all"}, want: `"args": [
        "mcp"
      ]`},
		{args: []string{"--profile", "staging", "--client", "codex", "--print", "toml"}, want: `args = ["--profile", "staging", "mcp", "--toolsets"`},
		{args: []string{"--client", "codex", "--print", "json"}, want: `"mcpServers": {`},
		{args: []string{"--client", "codex", "--print", "toml", "--json"}, want: `"config": "[mcp_servers.evo]\ncommand = \"evo\"`},
		{args: []string{"--client", "nope"}, want: "unknown client", code: clerrors.ExitGeneral},
		{args: nil, want: "--client is required", code: clerrors.ExitGeneral},
		{args: []string{"--client", "cursor", "--print", "yaml"}, want: "json or toml", code: clerrors.ExitGeneral},
		{args: []string{"--client", "cursor", "--toolsets", "bogus"}, want: "unknown toolset", code: clerrors.ExitGeneral},
		{args: []string{"--client", "cursor", "--http", "127.0.0.1:8080"}, want: "not an http(s) URL", code: clerrors.ExitGeneral},
		{args: []string{"--client", "cursor", "--scope", "global"}, want: "project or user", code: clerrors.ExitGeneral},
		{args: []string{"--client", "cursor", "--print", "json", "--skill"}, want: "evo agent skill", code: clerrors.ExitGeneral},
		{args: []string{"--client", "cursor", "--scope", "user", "--skill", "--yes"}, want: "no rules file", code: clerrors.ExitGeneral},
	} {
		code, stdout, stderr := runCLI(t, "", append([]string{"agent", "setup"}, tc.args...)...)
		if code != tc.code || !strings.Contains(stdout+stderr, tc.want) {
			t.Errorf("%v: exit %d, want %d and %q:\n%s%s", tc.args, code, tc.code, tc.want, stdout, stderr)
		}
	}
}

// --skill puts the rules where the client reads them, with the same
// safety: SKILL.md is all evo's; in AGENTS.md only the evo section is, and
// the person's text around it stays.
func TestAgentSetup_Skill(t *testing.T) {
	setupAgent(t)
	root := newRootCmd()
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--skill", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if got := string(fileBytes(t, filepath.Join(".claude", "skills", "evo", "SKILL.md"))); got != agentSkill(root, false) {
		t.Errorf("SKILL.md is not 'evo agent skill':\n%s", got)
	}

	mine := "# Our project\n\nUse tabs.\n"
	putFile(t, "AGENTS.md", []byte(mine), 0o644)
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "cursor", "--skill", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	got := string(fileBytes(t, "AGENTS.md"))
	if !strings.HasPrefix(got, mine+"\n"+agentconf.SectionBeginPrefix) || !strings.Contains(got, agentSkillBody(root, false)) {
		t.Errorf("AGENTS.md:\n%s", got)
	}
	if code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "cursor", "--skill"); code != 0 || strings.Count(stdout, "nothing changed") != 2 {
		t.Errorf("again: exit %d: %s%s", code, stdout, stderr)
	}
}

const (
	agentSkillDocPath = repoRoot + "/docs/agent-skill.md"
	agentSkillHint    = "go test ./internal/cli -run TestAgentSkillDoc -update-docs"
)

// docs/agent-skill.md is what 'evo agent skill' prints (spec §2.3), as
// docs/tools.md is the registry.
func TestAgentSkillDoc(t *testing.T) {
	got := []byte(agentSkill(newRootCmd(), false))
	if *updateDocs {
		if err := os.WriteFile(agentSkillDocPath, got, 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(agentSkillDocPath)
	if err != nil {
		t.Fatalf("%v; generate it: %s", err, agentSkillHint)
	}
	want = bytes.ReplaceAll(want, []byte("\r\n"), []byte("\n"))
	if !bytes.Equal(got, want) {
		t.Fatalf("docs/agent-skill.md differs from 'evo agent skill' (first difference at line %d); regenerate: %s",
			firstDiffLine(got, want), agentSkillHint)
	}
	code, stdout, _ := runCLI(t, "", "agent", "skill")
	if code != 0 || stdout != string(got) {
		t.Errorf("evo agent skill: exit %d, not the document", code)
	}
	var doc struct{ Skill string }
	code, stdout, _ = runCLI(t, "", "agent", "skill", "--json")
	if err := json.Unmarshal([]byte(stdout), &doc); err != nil || code != 0 || doc.Skill != string(got) {
		t.Errorf("evo agent skill --json: exit %d, %v", code, err)
	}
}

// The rules name commands there are: the local ones are local commands,
// the examples parse with their flags.
func TestAgentSkill_CommandsExist(t *testing.T) {
	local := map[string]bool{}
	for _, lc := range localCommands {
		local[lc.Path] = true
	}
	for _, p := range skillLocalCommands {
		if !local[p] {
			t.Errorf("skillLocalCommands: %s is not in localCommands", p)
		}
	}
	root := newRootCmd()
	for _, ex := range skillExamples {
		checkExampleLine(t, root, strings.SplitN(ex, "#", 2)[0])
	}
	body := agentSkillBody(root, false)
	for _, want := range []string{"`logs`", "`s3_get`", "`evo k8s kubectl`", "`evo vm …`", "`evo deploy plan`", "| `vm` |"} {
		if !strings.Contains(body, want) {
			t.Errorf("the rules lack %s", want)
		}
	}
	if strings.Contains(body, "list-images") {
		t.Error("the rules name a hidden command")
	}
}

// clientFormatDocs holds the upstream format URL for clients whose link lives
// in user documentation rather than a production literal (so linkOnly in
// internal/testrules stays untouched).
var clientFormatDocs = map[string]string{
	"opencode": "https://opencode.ai/docs/mcp-servers/",
}

// Each client of the table is complete: a format, a servers key, a file or
// --print, an entry for both transports, the documentation of the format.
func TestAgentClients_Table(t *testing.T) {
	seen := map[string]bool{}
	for _, c := range agentClients {
		if seen[c.name] || c.name == "" || c.title == "" || c.servers == "" || c.urlKey == "" {
			t.Errorf("%+v: incomplete or twice", c)
		}
		seen[c.name] = true
		if c.format != formatJSON && c.format != formatTOML {
			t.Errorf("%s: format %q", c.name, c.format)
		}
		if len(c.config) > 0 && !strings.HasPrefix(c.docs, "https://") {
			u := clientFormatDocs[c.name]
			if !strings.HasPrefix(u, "https://") || !strings.HasPrefix(c.docs, "docs/") {
				t.Errorf("%s writes a file without a link to its format", c.name)
			} else if b, err := os.ReadFile("../../" + c.docs); err != nil || !strings.Contains(string(b), u) {
				t.Errorf("%s: %s does not contain %s (%v)", c.name, c.docs, u, err)
			}
		}
		for s := range c.skill {
			if _, ok := c.config[s]; !ok {
				t.Errorf("%s: rules of scope %s without a configuration there", c.name, s)
			}
		}
		if !slices.Contains(c.scopes(), c.defaultScope()) && len(c.scopes()) > 0 {
			t.Logf("%s: no %s file, uses %s", c.name, c.defaultScope(), c.scopes()[0])
		}
	}
}

// A file saved with a UTF-8 byte order mark (Notepad, PowerShell's
// Out-File) is read past the mark and keeps it, as a secret file does
// (B12-7); the next run finds evo there.
func TestAgentSetup_ByteOrderMark(t *testing.T) {
	setupAgent(t)
	const bom = "\uFEFF"
	for client, old := range map[string]string{
		"cursor": bom + "{\r\n  \"mcpServers\": {}\r\n}\r\n",
		"codex":  bom + "model = \"o3\"\r\n",
	} {
		path := clientPath(t, mustClient(t, client), scopeProject)
		putFile(t, path, []byte(old), 0o600)
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", client, "--scope", "project", "--yes"); code != 0 {
			t.Fatalf("%s: exit %d: %s", client, code, stderr)
		}
		got := string(fileBytes(t, path))
		if !strings.HasPrefix(got, bom) || strings.Count(got, bom) != 1 || !strings.Contains(got, "evo") || strings.Count(got, "\n") != strings.Count(got, "\r\n") {
			t.Errorf("%s:\n%q", client, got)
		}
		if code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", client, "--scope", "project", "--yes"); code != 0 || !strings.Contains(stdout, "nothing changed") {
			t.Errorf("%s again: exit %d: %s%s", client, code, stdout, stderr)
		}
	}
}

// Without --scope a client gets the file it reads by default: the
// project's (D22), except Codex, which reads .codex/config.toml of a
// trusted project only, so its default is the user's file.
func TestAgentSetup_DefaultScope(t *testing.T) {
	for client, want := range map[string]agentScope{"claude-code": scopeProject, "cursor": scopeProject, "vscode": scopeProject, "gemini": scopeProject, "opencode": scopeProject, "codex": scopeUser} {
		setupAgent(t)
		c := mustClient(t, client)
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", client, "--yes"); code != 0 {
			t.Fatalf("%s: exit %d: %s", client, code, stderr)
		}
		for _, s := range c.scopes() {
			_, err := os.Stat(clientPath(t, c, s))
			if written := err == nil; written != (s == want) {
				t.Errorf("%s: %s file written=%v, want the %s file", client, s, written, want)
			}
		}
	}
}

// The keys the user adds to evo's entry (env, a timeout) are theirs: the
// next run finds evo unchanged, and --force replaces evo's keys only.
func TestAgentSetup_KeepsUsersKeys(t *testing.T) {
	for client, users := range map[string][2]string{
		"claude-code": {`{"mcpServers": {"evo": {"command": "evo", "args": ["mcp", "--toolsets", "deploy,vm,vpc,disk,image,auth"], "env": {"CLOUDRU_PROFILE": "x"}, "timeout": 60000}}}`, `"timeout":60000`},
		"opencode":    {`{"mcp": {"servers": {"evo": {"type": "local", "command": ["evo", "mcp", "--toolsets", "deploy,vm,vpc,disk,image,auth"], "environment": {"CLOUDRU_PROFILE": "x"}, "disabled": false}}}}`, `"disabled":false`},
		"codex":       {"[mcp_servers.evo]\ncommand = \"evo\"\nargs = [\"mcp\", \"--toolsets\", \"deploy,vm,vpc,disk,image,auth\"]\ntool_timeout_sec = 600\n\n[mcp_servers.evo.env]\nCLOUDRU_PROFILE = \"x\"\n", "tool_timeout_sec = 600"},
	} {
		setupAgent(t)
		c := mustClient(t, client)
		path := clientPath(t, c, c.defaultScope())
		putFile(t, path, []byte(users[0]), 0o600)
		if code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", client); code != 0 || !strings.Contains(stdout, "nothing changed") {
			t.Fatalf("%s: exit %d: %s%s", client, code, stdout, stderr)
		}
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", client, "--toolsets", "k8s", "--force", "--yes"); code != 0 {
			t.Fatalf("%s --force: exit %d: %s", client, code, stderr)
		}
		got := string(fileBytes(t, path))
		if !strings.Contains(got, "CLOUDRU_PROFILE") || !strings.Contains(got, users[1]) || !strings.Contains(got, `"k8s"`) || strings.Contains(got, "deploy,vm") {
			t.Errorf("%s after --force:\n%s", client, got)
		}
	}
}

// The rules are evo's: after an upgrade the next run refreshes them without
// --force (with the diff and consent all the same), and the rules name the
// version that wrote them. Another evo entry of the client's file still
// needs --force, and then nothing is written.
func TestAgentSetup_SkillRefresh(t *testing.T) {
	setupAgent(t)
	oldVersion := version
	t.Cleanup(func() { version = oldVersion })
	version = "1.3.0"
	if !strings.Contains(agentSkill(newRootCmd(), false), "evo 1.3.0") {
		t.Errorf("the rules do not name the version:\n%s", agentSkill(newRootCmd(), false))
	}
	skill := filepath.Join(".claude", "skills", "evo", "SKILL.md")
	putFile(t, skill, []byte("---\nname: evo\n---\n# rules of evo 1.2.0\n"), 0o600)
	putFile(t, "AGENTS.md", []byte("# Mine\n\n"+agentconf.SectionBeginPrefix+" -->\nold rules\n<!-- END evo -->\n"), 0o600)
	for _, client := range []string{"claude-code", "cursor"} {
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", client, "--skill", "--yes"); code != 0 {
			t.Fatalf("%s: exit %d: %s", client, code, stderr)
		}
	}
	if got := string(fileBytes(t, skill)); got != agentSkill(newRootCmd(), false) {
		t.Errorf("SKILL.md not refreshed:\n%s", got)
	}
	if got := string(fileBytes(t, "AGENTS.md")); strings.Contains(got, "old rules") || !strings.HasPrefix(got, "# Mine\n") {
		t.Errorf("AGENTS.md not refreshed:\n%s", got)
	}

	version = "1.3.1"
	before := fileBytes(t, skill)
	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--skill", "--toolsets", "k8s", "--yes")
	if code != clerrors.ExitGeneral || !strings.Contains(stderr, "--force") || !bytes.Equal(fileBytes(t, skill), before) {
		t.Errorf("another evo entry: exit %d, rules written=%v: %s", code, !bytes.Equal(fileBytes(t, skill), before), stderr)
	}
}

// --read-only bounds the server only: an agent with a terminal changed the
// cloud with the CLI instead (live check of #217, 23.10). The rules of a
// read-only agent forbid every change, through the CLI too, and drop the
// example with --yes; the setup says the boundary is a read-only key.
// Without --read-only the rules and the hints stay as they were.
func TestAgentSetup_ReadOnlyRules(t *testing.T) {
	setupAgent(t)
	root := newRootCmd()
	ro, rw := agentSkill(root, true), agentSkill(root, false)
	for _, want := range []string{"## This agent is read-only", "running `evo` in a terminal", "viewer"} {
		if !strings.Contains(ro, want) {
			t.Errorf("read-only rules lack %q:\n%s", want, ro)
		}
	}
	for _, rules := range []string{ro, rw} {
		if !strings.Contains(rules, "evo command-line utility") || strings.Contains(rules, "CLI") || strings.Contains(rules, "console utility") {
			t.Error("the rules must distinguish the evo command-line utility from the web console")
		}
	}
	if strings.Contains(ro, "--yes --json") {
		t.Errorf("read-only rules show a change with --yes:\n%s", ro)
	}
	if strings.Contains(rw, "## This agent is read-only") || !strings.Contains(rw, "--yes --json") {
		t.Errorf("rules without --read-only changed:\n%s", rw)
	}
	if code, stdout, _ := runCLI(t, "", "agent", "skill", "--read-only"); code != 0 || stdout != ro {
		t.Errorf("evo agent skill --read-only: exit %d, not the read-only rules", code)
	}

	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--read-only", "--skill", "--yes")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if got := string(fileBytes(t, filepath.Join(".claude", "skills", "evo", "SKILL.md"))); got != ro {
		t.Errorf("SKILL.md of a read-only setup is not the read-only rules:\n%s", got)
	}
	if !strings.Contains(stderr, "only the MCP server") || !strings.Contains(stderr, "viewer") {
		t.Errorf("no warning that --read-only bounds the server only: %s", stderr)
	}
	if code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "cursor", "--yes"); code != 0 || strings.Contains(stderr, "only the MCP server") {
		t.Errorf("without --read-only: exit %d: %s", code, stderr)
	}
}

// fakeEvo puts an executable named evo in a directory of its own and makes
// that directory the PATH; target, when set, is linked instead of a script.
func fakeEvo(t *testing.T, target string) string {
	t.Helper()
	dir := t.TempDir()
	name := "evo"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	path := filepath.Join(dir, name)
	if target != "" {
		if err := os.Symlink(target, path); err != nil {
			t.Skipf("no symbolic links here: %v", err)
		}
	} else {
		putFile(t, path, []byte("#!/bin/sh\necho evo 1.2.1\n"), 0o755)
	}
	t.Setenv("PATH", dir)
	return path
}

// The client starts evo from its PATH. Another evo there (an older one from
// install.sh before the one that ran the setup) would serve the agent
// silently (live check of #217, 23.10): the setup names both. The evo that
// runs is not warned about.
func TestAgentSetup_AnotherEvoInPath(t *testing.T) {
	setupAgent(t)
	other := fakeEvo(t, "")
	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--yes")
	if code != 0 || !strings.Contains(stderr, other) || !strings.Contains(stderr, "not this evo") {
		t.Errorf("another evo in PATH: exit %d: %s", code, stderr)
	}

	self, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	fakeEvo(t, self)
	code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "cursor", "--yes")
	if code != 0 || strings.Contains(stderr, "not this evo") || strings.Contains(stderr, "not in PATH") {
		t.Errorf("this evo in PATH: exit %d: %s", code, stderr)
	}
}

// The rules are a file of the project like any other: a new one is 0644.
// The client's file stays 0600 when new: the user may add a token to it.
func TestAgentSetup_RulesMode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("no Unix modes")
	}
	setupAgent(t)
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-code", "--skill", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "cursor", "--skill", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for path, want := range map[string]os.FileMode{
		filepath.Join(".claude", "skills", "evo", "SKILL.md"): 0o644,
		"AGENTS.md":                          0o644,
		".mcp.json":                          0o600,
		filepath.Join(".cursor", "mcp.json"): 0o600,
	} {
		if st, err := os.Stat(path); err != nil || st.Mode().Perm() != want {
			t.Errorf("%s: mode %v, want %04o (%v)", path, st.Mode().Perm(), want, err)
		}
	}
}

// A repeated delete answers already_deleted, exit 0, whatever the id
// (D26): a mistyped one reads the same. The rules tell the agent to check
// the id with a list when it matters that the resource was there.
func TestAgentSkill_AlreadyDeleted(t *testing.T) {
	root := newRootCmd()
	for _, readOnly := range []bool{false, true} {
		skill := agentSkill(root, readOnly)
		for _, want := range []string{`"status": "already_deleted"`, `"existed": false`, "list command"} {
			if !strings.Contains(skill, want) {
				t.Errorf("read-only=%v: the rules lack %q", readOnly, want)
			}
		}
	}
}

// The rules tell the agent to narrow the two answers that weigh the most:
// image_list without query is the whole catalogue (10 of 10 calls of the
// Gemini run), metrics_scrape without match the whole snapshot (2.9 MB,
// 84 % of the bytes of the Grok run of 1.4.0). The arguments the rule
// names are the tools' own, so a renamed one fails here.
func TestAgentSkill_NarrowsBigAnswers(t *testing.T) {
	root := newRootCmd()
	reg := newRegistry()
	for _, readOnly := range []bool{false, true} {
		skill := agentSkill(root, readOnly)
		for tool, arg := range map[string]string{"image_list": "query", "metrics_scrape": "match"} {
			if !strings.Contains(skill, "`"+tool+"` only with `"+arg+"`") {
				t.Errorf("read-only=%v: the rules do not say to call %s only with %s", readOnly, tool, arg)
			}
			tl, ok := reg.Lookup(tool)
			if !ok {
				t.Fatalf("no tool %s", tool)
			}
			props, _ := tl.InputSchema["properties"].(map[string]any)
			if _, ok := props[arg]; !ok {
				t.Errorf("%s has no argument %s, which the rules name", tool, arg)
			}
		}
	}
}

// Claude Desktop (release plan 1.8, «Подключение агента одной вставкой»):
// the desktop app does not read the shell's PATH, so the entry names evo by
// its full path, and the file is the user's on macOS and Windows; on Linux,
// where there is no build, setup is refused before any write (--print still
// prints). A repeat writes nothing new.
func TestAgentSetup_ClaudeDesktop(t *testing.T) {
	c := mustClient(t, "claude-desktop")
	setupAgent(t)
	path := clientPath(t, c, scopeUser)
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--yes"); code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	var doc struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(fileBytes(t, path), &doc); err != nil {
		t.Fatal(err)
	}
	if got := doc.MCPServers[mcpServerName].Command; got != fakeEvoPath {
		t.Errorf("command %q, want the full path %q: the app does not read the shell's PATH", got, fakeEvoPath)
	}
	before := fileBytes(t, path)
	code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--yes")
	if code != 0 || !bytes.Equal(before, fileBytes(t, path)) {
		t.Errorf("repeat: exit %d, the file changed: %s", code, stderr)
	}
	if strings.Contains(stderr, "PATH") {
		t.Errorf("a warning about PATH for a client that starts evo by its full path: %s", stderr)
	}

	home := setupAgent(t)
	hostOS = "linux"
	code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--yes")
	if code != 1 || !strings.Contains(stderr, "--print json") {
		t.Errorf("linux: exit %d, want USAGE before any write, naming --print json: %s", code, stderr)
	}
	if code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--print", "json"); code != 0 || !strings.Contains(stdout, `"mcpServers"`) {
		t.Errorf("linux --print json: exit %d: %s %s", code, stdout, stderr)
	}
	_ = filepath.WalkDir(home, func(p string, d fs.DirEntry, err error) error {
		if err == nil && d.Name() == "claude_desktop_config.json" {
			t.Errorf("linux: %s written; Claude Desktop has no Linux build", p)
		}
		return nil
	})
}

// R-53 («Риск», conclusion 31): the entry names evo by the path it was
// started by, a link unresolved — Homebrew keeps /opt/homebrew/bin/evo and
// replaces the Cellar directory it points to on an update. A path that
// cannot be known refuses before anything is written.
func TestAgentSetup_FullPathKeepsTheLink(t *testing.T) {
	setupAgent(t)
	dir := t.TempDir()
	target := filepath.Join(dir, "Cellar", "evo", "1.8.0", "bin", "evo")
	if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
		t.Fatal(err)
	}
	putFile(t, target, []byte("evo"), 0o755)
	link := filepath.Join(dir, "bin", "evo")
	if err := os.MkdirAll(filepath.Dir(link), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, link); err != nil {
		t.Skipf("no symlinks here: %v", err)
	}
	executable = func() (string, error) { return link, nil }
	c := mustClient(t, "claude-desktop")
	if got := c.command(); got != link {
		t.Errorf("command %q, want the link %q: the resolved path dies on an update", got, link)
	}

	executable = func() (string, error) { return "", errors.New("no /proc") }
	path := clientPath(t, c, scopeUser)
	if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--yes"); code != 1 || !strings.Contains(stderr, "--print json") {
		t.Errorf("unknown path: exit %d, want USAGE: %s", code, stderr)
	}
	if _, err := os.Stat(path); err == nil {
		t.Errorf("unknown path: %s written with a bare evo", path)
	}
}

// D88 (№ 87; «Риск», conclusion 37): a file of the client evo cannot read
// or write — here its directory is a regular file — is CONFIG_INVALID
// (exit 2) naming the file, not a raw «lstat …: not a directory» (ERROR).
func TestAgentSetup_UnwritableFileIsConfigInvalid(t *testing.T) {
	setupCLI(t)
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("CLOUDRU_KEY_ID", "k")
	t.Setenv("CLOUDRU_SECRET", "fixture-agent-env-secret")
	if err := os.WriteFile(filepath.Join(dir, ".cursor"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runCLI(t, "", "--json", "agent", "setup", "--client", "cursor", "--yes")
	if code != 2 || !strings.Contains(stderr+stdout, `"reason":"CONFIG_INVALID"`) || !strings.Contains(stderr+stdout, ".cursor") {
		t.Errorf("exit %d\n%s%s", code, stdout, stderr)
	}
}

// `evo agent skill --group ”` printed nothing with exit code 0: an empty
// value is refused, as an empty scope argument is (D100; FB19I-26 (б)).
func TestAgentSkill_EmptyGroupIsUsage(t *testing.T) {
	for _, g := range []string{"", " "} {
		newProcess()
		code, stdout, stderr := runCLI(t, "", "agent", "skill", "--group", g)
		if code != clerrors.ExitCode(clerrors.New(clerrors.CodeUsage, "", "")) || !strings.Contains(stdout+stderr, "group is empty") {
			t.Errorf("--group %q: exit %d, want USAGE naming group:\n%s%s", g, code, stdout, stderr)
		}
	}
}

// #2055: OpenCode keeps MCP servers at mcp.servers.<name> with "type": "local"
// and a single "command" array (no "args" key), in opencode.json or an
// existing opencode.jsonc; --skill writes the evo section into AGENTS.md
// (project) or ~/.config/opencode/AGENTS.md (user), and the hint reflects
// OpenCode's automatic config reload in both languages.
func TestAgentSetup_OpenCode(t *testing.T) {
	setupAgent(t)
	saveProfile(t, "agent", manualProject)

	code, stdout, stderr := runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--dry-run")
	if code != 0 || !strings.Contains(stdout, `"servers": {`) || !strings.Contains(stdout, `"type": "local"`) {
		t.Fatalf("--dry-run: exit %d:\n%s%s", code, stdout, stderr)
	}
	if _, err := os.Stat("opencode.json"); !os.IsNotExist(err) {
		t.Fatalf("--dry-run wrote opencode.json: %v", err)
	}

	code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--yes")
	if code != 0 || !strings.Contains(stdout, "opencode.json: created") {
		t.Fatalf("write: exit %d: %s%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "OpenCode reloads its configuration automatically") || strings.Contains(stderr, "Restart OpenCode") {
		t.Errorf("EN reload hint: %s", stderr)
	}
	if runtime.GOOS != "windows" {
		if st, err := os.Stat("opencode.json"); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("opencode.json mode: %v (%v), want 0600", st.Mode().Perm(), err)
		}
	}

	var parsed map[string]any
	raw := fileBytes(t, "opencode.json")
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatalf("opencode.json invalid JSON: %v\n%s", err, raw)
	}
	if _, bad := parsed["mcpServers"]; bad {
		t.Errorf("opencode.json wrote mcpServers instead of mcp.servers:\n%s", raw)
	}
	mcpObj, _ := parsed["mcp"].(map[string]any)
	serversObj, _ := mcpObj["servers"].(map[string]any)
	evoObj, ok := serversObj["evo"].(map[string]any)
	if !ok {
		t.Fatalf("missing mcp.servers.evo:\n%s", raw)
	}
	if evoObj["type"] != "local" {
		t.Errorf("type = %v, want local", evoObj["type"])
	}
	if _, hasArgs := evoObj["args"]; hasArgs {
		t.Errorf("unexpected args key in OpenCode entry:\n%s", raw)
	}
	wantCmd := append([]string{"evo", "--profile", "agent", "mcp", "--toolsets"}, strings.Join(defaultToolsets, ","))
	var gotCmd []string
	for _, v := range evoObj["command"].([]any) {
		gotCmd = append(gotCmd, v.(string))
	}
	if !slices.Equal(gotCmd, wantCmd) {
		t.Errorf("command = %v, want %v", gotCmd, wantCmd)
	}

	// Idempotent repeat changes nothing.
	code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--yes")
	if code != 0 || !strings.Contains(stdout, "nothing changed") || !bytes.Equal(fileBytes(t, "opencode.json"), raw) {
		t.Errorf("repeat: exit %d: %s%s", code, stdout, stderr)
	}

	// Existing opencode.jsonc (user scope, with XDG_CONFIG_HOME unset so ~/.config/opencode is used)
	// is edited in place keeping comments, without creating opencode.json; --skill writes AGENTS.md;
	// Russian CLI speaks Russian.
	t.Run("user_jsonc_and_skill_ru", func(t *testing.T) {
		home := setupAgent(t)
		t.Setenv("XDG_CONFIG_HOME", "")
		russianCLI(t)
		saveProfile(t, "agent", manualProject)
		userJSONC := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
		userAgents := filepath.Join(home, ".config", "opencode", "AGENTS.md")
		putFile(t, userJSONC, []byte("{\n  // Global OpenCode settings\n  \"theme\": \"dark\",\n}\n"), 0o600)
		putFile(t, userAgents, []byte("# Global rules\n"), 0o644)

		code, stdout, stderr := runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--scope", "user", "--skill", "--yes")
		if code != 0 {
			t.Fatalf("user jsonc + skill (ru): exit %d: %s%s", code, stdout, stderr)
		}
		if !strings.Contains(stderr, "OpenCode перечитывает настройки сам") {
			t.Errorf("RU reload hint: %s", stderr)
		}
		if _, err := os.Stat(filepath.Join(home, ".config", "opencode", "opencode.json")); !os.IsNotExist(err) {
			t.Errorf("created opencode.json beside existing opencode.jsonc: %v", err)
		}
		editedJSONC := string(fileBytes(t, userJSONC))
		if !strings.Contains(editedJSONC, "// Global OpenCode settings") || !strings.Contains(editedJSONC, `"servers": {`) {
			t.Errorf("opencode.jsonc lost comments or servers:\n%s", editedJSONC)
		}
		agentsText := string(fileBytes(t, userAgents))
		if !strings.HasPrefix(agentsText, "# Global rules\n") || !strings.Contains(agentsText, agentSkillBody(newRootCmd(), false)) {
			t.Errorf("user AGENTS.md:\n%s", agentsText)
		}
		code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--scope", "user", "--skill")
		if code != 0 || strings.Count(stdout, "ничего не изменилось") != 2 {
			t.Errorf("user jsonc repeat (ru): exit %d: %s%s", code, stdout, stderr)
		}
	})

	// Hand-written OpenCode entry with 1.7.2's pre-auth toolsets is NOT treated as
	// evo's legacy default (OpenCode did not exist in 1.7.2): without --force it
	// conflicts and leaves the file byte-for-byte unchanged.
	t.Run("manual_pre_auth_groups_conflict", func(t *testing.T) {
		setupAgent(t)
		manual := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--toolsets\", \"deploy,vm,vpc,disk,image\"]\n      }\n    }\n  }\n}\n")
		putFile(t, "opencode.json", manual, 0o600)
		code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--yes")
		if code != clerrors.ExitGeneral || !strings.Contains(stderr, "different evo entry") || !strings.Contains(stderr, "--force") {
			t.Fatalf("expected conflict without --force, got exit %d: %s", code, stderr)
		}
		if !bytes.Equal(fileBytes(t, "opencode.json"), manual) {
			t.Fatalf("opencode.json modified without --force:\n%s", fileBytes(t, "opencode.json"))
		}
	})

	// Replacing an OpenCode JSONC entry with --force keeps user comments attached
	// to kept user keys (including multi-line /* ... */ and consecutive // right
	// after a comma, as well as comments inside a kept user object), and both
	// an idempotent repeat and a second --force keep the file valid and intact.
	t.Run("force_keeps_jsonc_user_comment", func(t *testing.T) {
		for _, tc := range []struct {
			name    string
			in      string
			markers []string
		}{
			{
				name:    "inline_block_comment",
				in:      "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\"type\": \"local\", \"command\": [\"evo\", \"mcp\", \"--read-only\"], /* mine */ \"disabled\": /* до */ false /* после */}\n    }\n  }\n}\n",
				markers: []string{"/* mine */", `"disabled": /* до */ false /* после */`},
			},
			{
				name:    "multiline_block_after_comma_and_inner_object_comments",
				in:      "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--read-only\"], /* first line\n        second line */\n        \"disabled\": false,\n        \"environment\": {\n          // inner line note\n          \"LOG\": \"1\" /* inner block note */\n        }\n      }\n    }\n  }\n}\n",
				markers: []string{"/* first line", "second line */", "// inner line note", "/* inner block note */", `"disabled": false`},
			},
			{
				name:    "consecutive_line_comments_after_comma",
				in:      "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--read-only\"], // first note\n        // second note\n        \"disabled\": false\n      }\n    }\n  }\n}\n",
				markers: []string{"// first note", "// second note", `"disabled": false`},
			},
			{
				name:    "key_colon_and_post_comma_comments",
				in:      "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--read-only\"],\n        \"disabled\" /* keep-disabled */ : false, // keep-disabled\n      }\n    }\n  }\n}\n",
				markers: []string{`"disabled" /* keep-disabled */ : false, // keep-disabled`},
			},
			{
				name:    "multiple_trailing_comment_lines_before_close",
				in:      "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--read-only\"],\n        \"disabled\": false, // keep-disabled-1\n        // keep-disabled-2\n      }\n    }\n  }\n}\n",
				markers: []string{"// keep-disabled-1", "// keep-disabled-2", `"disabled": false`},
			},
			{
				name:    "trailing_comment_lines_after_last_owned_command",
				in:      "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"disabled\": false,\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--read-only\"]\n        // tail-after-cmd-1\n        // tail-after-cmd-2\n      }\n    }\n  }\n}\n",
				markers: []string{"// tail-after-cmd-1", "// tail-after-cmd-2", `"disabled": false`},
			},
			{
				name:    "trailing_comment_lines_after_owned_command_without_user_keys",
				in:      "{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--read-only\"],\n        // tail-only-1\n        // tail-only-2\n      }\n    }\n  }\n}\n",
				markers: []string{"// tail-only-1", "// tail-only-2"},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupAgent(t)
				putFile(t, "opencode.jsonc", []byte(tc.in), 0o600)
				if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--force", "--yes"); code != 0 {
					t.Fatalf("--force: exit %d: %s", code, stderr)
				}
				replaced := fileBytes(t, "opencode.jsonc")
				for _, m := range tc.markers {
					if !strings.Contains(string(replaced), m) {
						t.Fatalf("--force lost %q:\n%s", m, replaced)
					}
				}
				code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--yes")
				if code != 0 || !strings.Contains(stdout, "nothing changed") || !bytes.Equal(fileBytes(t, "opencode.jsonc"), replaced) {
					t.Fatalf("repeat after --force: exit %d:\n%s%s\nfile:\n%s", code, stdout, stderr, fileBytes(t, "opencode.jsonc"))
				}
				if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--toolsets", "k8s", "--force", "--yes"); code != 0 {
					t.Fatalf("second --force: exit %d: %s", code, stderr)
				}
				second := string(fileBytes(t, "opencode.jsonc"))
				for _, m := range tc.markers {
					if !strings.Contains(second, m) {
						t.Fatalf("second --force lost %q:\n%s", m, second)
					}
				}
			})
		}
	})

	// Symlink at opencode.jsonc is refused without touching the target.
	t.Run("symlink_jsonc_refused", func(t *testing.T) {
		setupAgent(t)
		target := filepath.Join(t.TempDir(), "real-opencode.jsonc")
		putFile(t, target, []byte("{}\n"), 0o600)
		if err := os.Symlink(target, "opencode.jsonc"); err != nil {
			if runtime.GOOS == "windows" {
				t.Skipf("no symbolic links here: %v", err)
			}
			t.Fatalf("symlink: %v", err)
		}
		code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--yes")
		if code != clerrors.ExitAuth || !strings.Contains(stderr, "symbolic link") {
			t.Errorf("symlink opencode.jsonc: exit %d: %s", code, stderr)
		}
		if got := string(fileBytes(t, target)); got != "{}\n" {
			t.Errorf("wrote through symlink opencode.jsonc: %s", got)
		}
	})

	// When both opencode.json and opencode.jsonc exist, OpenCode merges .jsonc
	// after .json (so .jsonc wins): --print, conflict detection and --force
	// target opencode.jsonc rather than opencode.json.
	t.Run("both_json_and_jsonc_prefers_jsonc", func(t *testing.T) {
		setupAgent(t)
		putFile(t, "opencode.json", []byte("{}\n"), 0o600)
		oldJSONC := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\"type\": \"local\", \"command\": [\"other\"]}\n    }\n  }\n}\n")
		putFile(t, "opencode.jsonc", oldJSONC, 0o600)

		code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--print", "json")
		if code != 0 || !strings.Contains(stdout, `"servers"`) || !strings.Contains(stderr, "opencode.jsonc") {
			t.Fatalf("--print json with both files: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}

		code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--yes")
		if code != clerrors.ExitGeneral || !strings.Contains(stderr, "opencode.jsonc") || !strings.Contains(stderr, "different evo entry") {
			t.Fatalf("conflict check with both files: exit %d:\n%s", code, stderr)
		}
		if got := string(fileBytes(t, "opencode.json")); got != "{}\n" {
			t.Fatalf("opencode.json touched on conflict: %s", got)
		}
		if !bytes.Equal(fileBytes(t, "opencode.jsonc"), oldJSONC) {
			t.Fatalf("opencode.jsonc touched without --force: %s", fileBytes(t, "opencode.jsonc"))
		}

		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--force", "--yes"); code != 0 {
			t.Fatalf("--force with both files: exit %d: %s", code, stderr)
		}
		if got := string(fileBytes(t, "opencode.json")); got != "{}\n" {
			t.Errorf("opencode.json changed instead of opencode.jsonc: %s", got)
		}
		if !holdsEvoEntry(mustClient(t, "opencode"), fileBytes(t, "opencode.jsonc")) {
			t.Errorf("opencode.jsonc lacks valid evo entry:\n%s", fileBytes(t, "opencode.jsonc"))
		}
		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--yes")
		if code != 0 || !strings.Contains(stdout, "nothing changed") {
			t.Errorf("repeat with both files: exit %d: %s%s", code, stdout, stderr)
		}
	})

	// When opencode.jsonc exists without an evo entry (e.g. {}) and paired
	// opencode.json already defines a different evo entry, running without
	// --force refuses with conflict (exit 1), names both conflict source
	// (opencode.json) and write target (opencode.jsonc), shows the target diff
	// without leaking user values from opencode.json, and leaves both files
	// byte-for-byte unchanged; with --force it writes the override into
	// opencode.jsonc while preserving valid user keys from opencode.json.
	t.Run("json_entry_conflicts_when_jsonc_lacks_evo", func(t *testing.T) {
		setupAgent(t)
		manualJSON := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"],\n        \"disabled\": true,\n        \"environment\": {\n          \"LOG_LEVEL\": \"debug\"\n        }\n      }\n    }\n  }\n}\n")
		emptyJSONC := []byte("{}\n")
		putFile(t, "opencode.json", manualJSON, 0o600)
		putFile(t, "opencode.jsonc", emptyJSONC, 0o600)

		code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--yes")
		if code != clerrors.ExitGeneral || !strings.Contains(stderr, "different evo entry") {
			t.Fatalf("expected conflict when opencode.json has manual disabled entry: exit %d:\n%s", code, stderr)
		}
		if !strings.Contains(stderr, "opencode.json already holds") || !strings.Contains(stderr, "opencode.jsonc") {
			t.Fatalf("conflict output must name source opencode.json and target opencode.jsonc:\n%s", stderr)
		}
		targetPath := clientPath(t, mustClient(t, "opencode"), scopeProject)
		if !strings.Contains(stderr, "+++ "+targetPath) || strings.Contains(stderr, "opencode.json\n") {
			t.Fatalf("conflict diff must target opencode.jsonc rather than opencode.json:\n%s", stderr)
		}
		if strings.Contains(stdout+stderr, "LOG_LEVEL") {
			t.Fatalf("conflict refusal leaked LOG_LEVEL from opencode.json:\nstdout:\n%sstderr:\n%s", stdout, stderr)
		}
		if !bytes.Equal(fileBytes(t, "opencode.json"), manualJSON) {
			t.Fatalf("opencode.json modified without --force:\n%s", fileBytes(t, "opencode.json"))
		}
		if !bytes.Equal(fileBytes(t, "opencode.jsonc"), emptyJSONC) {
			t.Fatalf("opencode.jsonc modified without --force:\n%s", fileBytes(t, "opencode.jsonc"))
		}

		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes"); code != 0 {
			t.Fatalf("--force with paired opencode.json entry: exit %d: %s", code, stderr)
		}
		if !bytes.Equal(fileBytes(t, "opencode.json"), manualJSON) {
			t.Errorf("opencode.json modified instead of target opencode.jsonc:\n%s", fileBytes(t, "opencode.json"))
		}
		writtenJSONC := fileBytes(t, "opencode.jsonc")
		if !holdsEvoEntry(mustClient(t, "opencode"), writtenJSONC) {
			t.Errorf("opencode.jsonc lacks valid evo entry after --force:\n%s", writtenJSONC)
		}
		var parsed struct {
			MCP struct {
				Servers map[string]map[string]any `json:"servers"`
			} `json:"mcp"`
		}
		if err := json.Unmarshal(writtenJSONC, &parsed); err != nil {
			t.Fatalf("invalid opencode.jsonc after --force: %v\n%s", err, writtenJSONC)
		}
		evoEntry := parsed.MCP.Servers["evo"]
		if evoEntry["disabled"] != true {
			t.Errorf("--force lost disabled: true from paired opencode.json:\n%s", writtenJSONC)
		}
		envMap, _ := evoEntry["environment"].(map[string]any)
		if envMap["LOG_LEVEL"] != "debug" {
			t.Errorf("--force lost environment from paired opencode.json:\n%s", writtenJSONC)
		}

		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--yes")
		if code != 0 || !strings.Contains(stdout, "nothing changed") || !bytes.Equal(fileBytes(t, "opencode.jsonc"), writtenJSONC) {
			t.Errorf("repeat after --force: exit %d: %s%s", code, stdout, stderr)
		}

		// User scope pair (~/.config/opencode/opencode.json + opencode.jsonc) behaves the same.
		home := setupAgent(t)
		userJSON := filepath.Join(home, ".config", "opencode", "opencode.json")
		userJSONC := filepath.Join(home, ".config", "opencode", "opencode.jsonc")
		putFile(t, userJSON, manualJSON, 0o600)
		putFile(t, userJSONC, emptyJSONC, 0o600)
		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "user", "--yes")
		if code != clerrors.ExitGeneral || !strings.Contains(stderr, "different evo entry") || strings.Contains(stdout+stderr, "LOG_LEVEL") {
			t.Fatalf("expected user-scope conflict without leaking LOG_LEVEL: exit %d:\n%s%s", code, stdout, stderr)
		}
		if !bytes.Equal(fileBytes(t, userJSON), manualJSON) || !bytes.Equal(fileBytes(t, userJSONC), emptyJSONC) {
			t.Fatalf("user-scope files modified without --force")
		}
	})

	// When paired opencode.json already holds the exact unmodified evo entry
	// and opencode.jsonc is {}, both normal runs and --force --yes report
	// opencode.json and leave both files byte-for-byte unchanged without
	// duplicating the entry into opencode.jsonc. When opencode.json has the
	// same evo command plus extra user keys (e.g. disabled: true), running
	// without --force must refuse with conflict (exit 1) and keep both files
	// untouched.
	t.Run("paired_json_matching_entry_not_duplicated", func(t *testing.T) {
		emptyJSONC := []byte("{}\n")

		t.Run("exact_entry", func(t *testing.T) {
			setupAgent(t)
			exactJSON := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--toolsets\", \"deploy,vm,vpc,disk,image,auth\"]\n      }\n    }\n  }\n}\n")
			putFile(t, "opencode.json", exactJSON, 0o600)
			putFile(t, "opencode.jsonc", emptyJSONC, 0o600)

			for _, args := range [][]string{
				{"agent", "setup", "--client", "opencode", "--scope", "project", "--yes"},
				{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes"},
			} {
				code, stdout, stderr := runCLI(t, "", args...)
				if code != 0 || !strings.Contains(stdout, "opencode.json: evo is already there") || strings.Contains(stdout, "opencode.jsonc:") {
					t.Fatalf("%v: exit %d:\nstdout:\n%sstderr:\n%s", args, code, stdout, stderr)
				}
				if !bytes.Equal(fileBytes(t, "opencode.json"), exactJSON) || !bytes.Equal(fileBytes(t, "opencode.jsonc"), emptyJSONC) {
					t.Fatalf("%v modified paired files:\nopencode.json:\n%s\nopencode.jsonc:\n%s", args, fileBytes(t, "opencode.json"), fileBytes(t, "opencode.jsonc"))
				}
			}
			code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--json")
			if code != 0 || !strings.Contains(stdout, "opencode.json\"") || strings.Contains(stdout, "opencode.jsonc") {
				t.Fatalf("--json on exact paired entry: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
			}
		})

		t.Run("same_command_with_disabled_conflicts_without_force", func(t *testing.T) {
			setupAgent(t)
			disabledSameCmd := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"evo\", \"mcp\", \"--toolsets\", \"deploy,vm,vpc,disk,image,auth\"],\n        \"disabled\": true\n      }\n    }\n  }\n}\n")
			putFile(t, "opencode.json", disabledSameCmd, 0o600)
			putFile(t, "opencode.jsonc", emptyJSONC, 0o600)

			code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--yes")
			if code != clerrors.ExitGeneral || !strings.Contains(stderr, "different evo entry") || !strings.Contains(stderr, "opencode.json already holds") || !strings.Contains(stderr, "opencode.jsonc") {
				t.Fatalf("expected conflict when opencode.json has disabled: true: exit %d:\n%s", code, stderr)
			}
			if !bytes.Equal(fileBytes(t, "opencode.json"), disabledSameCmd) || !bytes.Equal(fileBytes(t, "opencode.jsonc"), emptyJSONC) {
				t.Fatalf("files modified without --force on disabled entry")
			}

			if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes"); code != 0 {
				t.Fatalf("--force on disabled entry: exit %d:\n%s", code, stderr)
			}
			if !bytes.Equal(fileBytes(t, "opencode.json"), disabledSameCmd) {
				t.Errorf("opencode.json modified on --force")
			}
			written := string(fileBytes(t, "opencode.jsonc"))
			if !holdsEvoEntry(mustClient(t, "opencode"), []byte(written)) || !strings.Contains(written, `"disabled": true`) {
				t.Errorf("opencode.jsonc did not preserve disabled: true:\n%s", written)
			}
		})
	})

	// Copying environment from private opencode.json (0600) into looser
	// opencode.jsonc (0644) tightens opencode.jsonc's mode to 0600 and never
	// prints environment values in --force --dry-run (text or JSON) or
	// confirmation previews.
	t.Run("paired_json_env_confidentiality_and_mode", func(t *testing.T) {
		setupAgent(t)
		const canary = "canary-app-token-9f3e7a"
		privJSON := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"],\n        \"disabled\": true,\n        \"environment\": {\n          \"APP_TOKEN\": \"" + canary + "\"\n        }\n      }\n    }\n  }\n}\n")
		emptyJSONC := []byte("{}\n")
		putFile(t, "opencode.json", privJSON, 0o600)
		putFile(t, "opencode.jsonc", emptyJSONC, 0o600)
		if runtime.GOOS != "windows" {
			if err := os.Chmod("opencode.json", 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod("opencode.jsonc", 0o644); err != nil {
				t.Fatal(err)
			}
		}

		// Refusal without --force leaks neither key nor value.
		code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--yes")
		if code != clerrors.ExitGeneral || strings.Contains(stdout+stderr, canary) || strings.Contains(stdout+stderr, "APP_TOKEN") {
			t.Fatalf("conflict refusal leaked secret: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}

		// --force --dry-run (text and JSON) and non-TTY --force previews redact
		// environment values and leave files untouched.
		for _, tc := range []struct {
			args     []string
			wantCode int
		}{
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--dry-run"}, 0},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--dry-run", "--json"}, 0},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force"}, clerrors.ExitConfirmationRequired},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--json"}, clerrors.ExitConfirmationRequired},
		} {
			code, stdout, stderr = runCLI(t, "", tc.args...)
			if code != tc.wantCode {
				t.Fatalf("%v: exit %d, want %d:\nstdout:\n%sstderr:\n%s", tc.args, code, tc.wantCode, stdout, stderr)
			}
			if strings.Contains(stdout+stderr, canary) {
				t.Fatalf("%v leaked secret value:\nstdout:\n%sstderr:\n%s", tc.args, stdout, stderr)
			}
			if !strings.Contains(stdout+stderr, "[redacted]") {
				t.Fatalf("%v expected [redacted] placeholder in preview:\nstdout:\n%sstderr:\n%s", tc.args, stdout, stderr)
			}
			if !bytes.Equal(fileBytes(t, "opencode.json"), privJSON) || !bytes.Equal(fileBytes(t, "opencode.jsonc"), emptyJSONC) {
				t.Fatalf("%v modified files", tc.args)
			}
		}

		// --force --yes preserves the real value in opencode.jsonc and tightens
		// opencode.jsonc's permissions so access is never widened past 0600.
		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes", "--json")
		if code != 0 {
			t.Fatalf("--force --yes --json: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}
		if strings.Contains(stdout+stderr, canary) {
			t.Fatalf("--force --yes --json leaked secret value:\nstdout:\n%sstderr:\n%s", stdout, stderr)
		}
		if !bytes.Equal(fileBytes(t, "opencode.json"), privJSON) {
			t.Errorf("opencode.json modified on --force --yes")
		}
		written := fileBytes(t, "opencode.jsonc")
		if !strings.Contains(string(written), canary) || !strings.Contains(string(written), `"disabled": true`) {
			t.Errorf("opencode.jsonc lost environment or disabled on --force --yes:\n%s", written)
		}
		if runtime.GOOS != "windows" {
			st, err := os.Stat("opencode.jsonc")
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Errorf("opencode.jsonc mode = %04o, want 0600 (must not widen 0600 source to 0644)", st.Mode().Perm())
			}
		}

		// Plain --force --yes (text mode) also tightens 0644 opencode.jsonc to 0600.
		setupAgent(t)
		putFile(t, "opencode.json", privJSON, 0o600)
		putFile(t, "opencode.jsonc", emptyJSONC, 0o600)
		if runtime.GOOS != "windows" {
			if err := os.Chmod("opencode.json", 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod("opencode.jsonc", 0o644); err != nil {
				t.Fatal(err)
			}
		}
		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes")
		if code != 0 || strings.Contains(stdout+stderr, canary) {
			t.Fatalf("--force --yes text: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}
		if runtime.GOOS != "windows" {
			st, err := os.Stat("opencode.jsonc")
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Errorf("opencode.jsonc mode after text --force --yes = %04o, want 0600", st.Mode().Perm())
			}
		}

		// Source 0644 (not 0600) + target 0755 + BaseCopiedEnv must strip group,
		// other, and owner execute bits so opencode.jsonc ends up strictly 0600.
		setupAgent(t)
		putFile(t, "opencode.json", privJSON, 0o600)
		putFile(t, "opencode.jsonc", emptyJSONC, 0o600)
		if runtime.GOOS != "windows" {
			if err := os.Chmod("opencode.json", 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod("opencode.jsonc", 0o755); err != nil {
				t.Fatal(err)
			}
		}
		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes")
		if code != 0 || strings.Contains(stdout+stderr, canary) {
			t.Fatalf("0644 source + 0755 target --force --yes: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}
		if runtime.GOOS != "windows" {
			st, err := os.Stat("opencode.jsonc")
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Errorf("opencode.jsonc mode with 0644 source and 0755 target = %04o, want strictly 0600", st.Mode().Perm())
			}
		}

		// Re-tightening permissions in write(): if opencode.json is narrowed from
		// 0644 to 0600 between preview read and confirmation write while copying
		// non-env user keys, opencode.jsonc must still be written as 0600.
		if runtime.GOOS != "windows" {
			setupAgent(t)
			disabledJSON := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"],\n        \"disabled\": true\n      }\n    }\n  }\n}\n")
			putFile(t, "opencode.json", disabledJSON, 0o600)
			putFile(t, "opencode.jsonc", emptyJSONC, 0o600)
			if err := os.Chmod("opencode.json", 0o644); err != nil {
				t.Fatal(err)
			}
			if err := os.Chmod("opencode.jsonc", 0o644); err != nil {
				t.Fatal(err)
			}
			confirm.StdinIsTTY = func() bool { return true }
			oldIn := confirm.Stdin
			t.Cleanup(func() { confirm.Stdin = oldIn })
			confirm.Stdin = &chmodOnRead{path: "opencode.json", mode: 0o600, answer: "y\n"}
			code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--force")
			if code != 0 {
				t.Fatalf("interactive --force with source chmod 0644->0600: exit %d:\n%s", code, stderr)
			}
			st, err := os.Stat("opencode.jsonc")
			if err != nil {
				t.Fatal(err)
			}
			if st.Mode().Perm() != 0o600 {
				t.Errorf("opencode.jsonc mode after source narrowed during prompt = %04o, want 0600", st.Mode().Perm())
			}
		}
	})

	// Neighboring MCP servers whose env/environment fields appear in diff
	// context must have their values redacted in all previews (--dry-run,
	// --json, --force, conflict refusal) while staying untouched on disk.
	t.Run("neighbor_server_env_redacted_in_diff_context", func(t *testing.T) {
		const envSecret = "canary-neighbor-env-secret"
		const environmentSecret = "canary-neighbor-environment-secret"

		// 1. Adding evo next to a neighboring server with env and environment.
		setupAgent(t)
		withNeighbor := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"other\": {\n        \"env\": {\"OTHER_ENV\": \"" + envSecret + "\"},\n        \"environment\": {\"OTHER_KEY\": \"" + environmentSecret + "\"}\n      }\n    }\n  }\n}\n")
		putFile(t, "opencode.json", withNeighbor, 0o600)
		for _, tc := range []struct {
			args     []string
			wantCode int
		}{
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--dry-run"}, 0},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--dry-run", "--json"}, 0},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project"}, clerrors.ExitConfirmationRequired},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--json"}, clerrors.ExitConfirmationRequired},
		} {
			code, stdout, stderr := runCLI(t, "", tc.args...)
			if code != tc.wantCode {
				t.Fatalf("add %v: exit %d, want %d:\nstdout:\n%sstderr:\n%s", tc.args, code, tc.wantCode, stdout, stderr)
			}
			combined := stdout + stderr
			if strings.Contains(combined, envSecret) || strings.Contains(combined, environmentSecret) {
				t.Fatalf("add %v leaked neighboring server secret:\nstdout:\n%sstderr:\n%s", tc.args, stdout, stderr)
			}
			if !strings.Contains(combined, "OTHER_ENV") || !strings.Contains(combined, "OTHER_KEY") || !strings.Contains(combined, "[redacted]") {
				t.Fatalf("add %v expected redacted neighbor env/environment in diff context:\nstdout:\n%sstderr:\n%s", tc.args, stdout, stderr)
			}
		}
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--yes"); code != 0 {
			t.Fatalf("add --yes with neighbor: exit %d: %s", code, stderr)
		}
		onDisk := string(fileBytes(t, "opencode.json"))
		if !strings.Contains(onDisk, envSecret) || !strings.Contains(onDisk, environmentSecret) {
			t.Fatalf("add --yes corrupted neighboring server secrets on disk:\n%s", onDisk)
		}

		// 2. Replacing evo with --force next to a neighboring server whose env
		// and environment lines fall directly inside the diff context.
		setupAgent(t)
		withNeighborAndEvo := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"other\": {\n        \"env\": {\"OTHER_ENV\": \"" + envSecret + "\"},\n        \"environment\": {\"OTHER_KEY\": \"" + environmentSecret + "\"}\n      },\n      \"evo\": {\"type\": \"local\", \"command\": [\"manual\"]}\n    }\n  }\n}\n")
		putFile(t, "opencode.json", withNeighborAndEvo, 0o600)
		for _, tc := range []struct {
			args     []string
			wantCode int
		}{
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--yes"}, clerrors.ExitGeneral},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--dry-run"}, 0},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--dry-run", "--json"}, 0},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force"}, clerrors.ExitConfirmationRequired},
			{[]string{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--json"}, clerrors.ExitConfirmationRequired},
		} {
			code, stdout, stderr := runCLI(t, "", tc.args...)
			if code != tc.wantCode {
				t.Fatalf("replace %v: exit %d, want %d:\nstdout:\n%sstderr:\n%s", tc.args, code, tc.wantCode, stdout, stderr)
			}
			combined := stdout + stderr
			if strings.Contains(combined, envSecret) || strings.Contains(combined, environmentSecret) {
				t.Fatalf("replace %v leaked neighboring server secret:\nstdout:\n%sstderr:\n%s", tc.args, stdout, stderr)
			}
			if !strings.Contains(combined, "OTHER_ENV") || !strings.Contains(combined, "OTHER_KEY") || !strings.Contains(combined, "[redacted]") {
				t.Fatalf("replace %v expected redacted neighbor env/environment in diff context:\nstdout:\n%sstderr:\n%s", tc.args, stdout, stderr)
			}
		}
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes"); code != 0 {
			t.Fatalf("replace --force --yes with neighbor: exit %d: %s", code, stderr)
		}
		onDisk = string(fileBytes(t, "opencode.json"))
		if !strings.Contains(onDisk, envSecret) || !strings.Contains(onDisk, environmentSecret) {
			t.Fatalf("replace --force --yes corrupted neighboring server secrets on disk:\n%s", onDisk)
		}

		// 3. Paired conflict refusal when opencode.jsonc has a neighboring server
		// and opencode.json holds a conflicting evo entry.
		setupAgent(t)
		manualBase := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"]\n      }\n    }\n  }\n}\n")
		putFile(t, "opencode.json", manualBase, 0o600)
		putFile(t, "opencode.jsonc", withNeighbor, 0o600)
		code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project", "--yes")
		combined := stdout + stderr
		if code != clerrors.ExitGeneral || strings.Contains(combined, envSecret) || strings.Contains(combined, environmentSecret) || !strings.Contains(combined, "OTHER_ENV") || !strings.Contains(combined, "OTHER_KEY") || !strings.Contains(combined, "[redacted]") {
			t.Fatalf("paired refusal diff leaked or failed to redact neighbor secret: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}
	})

	// Duplicate keys inside paired opencode.json's evo entry (both direct and
	// nested inside environment) fail with exit 2 and keep both files untouched
	// even when opencode.jsonc is {}.
	t.Run("paired_json_duplicate_key_refused", func(t *testing.T) {
		emptyJSONC := []byte("{}\n")
		for _, tc := range []struct {
			name    string
			dupJSON []byte
			wantKey string
		}{
			{
				name:    "direct_command",
				dupJSON: []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"a\"],\n        \"command\": [\"b\"]\n      }\n    }\n  }\n}\n"),
				wantKey: `key "command" appears twice`,
			},
			{
				name:    "nested_environment",
				dupJSON: []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"],\n        \"environment\": {\n          \"LOG_LEVEL\": \"info\",\n          \"LOG_LEVEL\": \"debug\"\n        }\n      }\n    }\n  }\n}\n"),
				wantKey: `key "LOG_LEVEL" appears twice`,
			},
			{
				name:    "array_entry_with_duplicate_object_key",
				dupJSON: []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": [\n        {\n          \"a\": 1,\n          \"a\": 2\n        }\n      ]\n    }\n  }\n}\n"),
				wantKey: `key "a" appears twice`,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				setupAgent(t)
				putFile(t, "opencode.json", tc.dupJSON, 0o600)
				putFile(t, "opencode.jsonc", emptyJSONC, 0o600)

				for _, args := range [][]string{
					{"agent", "setup", "--client", "opencode", "--scope", "project", "--yes"},
					{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes"},
				} {
					code, _, stderr := runCLI(t, "", args...)
					if code != clerrors.ExitAuth || !strings.Contains(stderr, "opencode.json") || !strings.Contains(stderr, tc.wantKey) {
						t.Fatalf("%v: exit %d, want exit 2 naming opencode.json %s:\n%s", args, code, tc.wantKey, stderr)
					}
					if !bytes.Equal(fileBytes(t, "opencode.json"), tc.dupJSON) || !bytes.Equal(fileBytes(t, "opencode.jsonc"), emptyJSONC) {
						t.Fatalf("%v modified files on duplicate key error", args)
					}
				}

				// Paired opencode.jsonc itself holding the duplicate key beside valid
				// opencode.json also refuses with exit 2 and leaves both files untouched.
				setupAgent(t)
				putFile(t, "opencode.json", emptyJSONC, 0o600)
				putFile(t, "opencode.jsonc", tc.dupJSON, 0o600)
				for _, args := range [][]string{
					{"agent", "setup", "--client", "opencode", "--scope", "project", "--yes"},
					{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes"},
				} {
					code, _, stderr := runCLI(t, "", args...)
					if code != clerrors.ExitAuth || !strings.Contains(stderr, "opencode.jsonc") || !strings.Contains(stderr, tc.wantKey) {
						t.Fatalf("paired-jsonc %v: exit %d, want exit 2 naming opencode.jsonc %s:\n%s", args, code, tc.wantKey, stderr)
					}
					if !bytes.Equal(fileBytes(t, "opencode.json"), emptyJSONC) || !bytes.Equal(fileBytes(t, "opencode.jsonc"), tc.dupJSON) {
						t.Fatalf("paired-jsonc %v modified files on duplicate key error", args)
					}
				}

				// Single opencode.json without opencode.jsonc refuses identically.
				setupAgent(t)
				putFile(t, "opencode.json", tc.dupJSON, 0o600)
				for _, args := range [][]string{
					{"agent", "setup", "--client", "opencode", "--scope", "project", "--yes"},
					{"agent", "setup", "--client", "opencode", "--scope", "project", "--force", "--yes"},
				} {
					code, _, stderr := runCLI(t, "", args...)
					if code != clerrors.ExitAuth || !strings.Contains(stderr, "opencode.json") || !strings.Contains(stderr, tc.wantKey) {
						t.Fatalf("single-file %v: exit %d, want exit 2 naming opencode.json %s:\n%s", args, code, tc.wantKey, stderr)
					}
					if !bytes.Equal(fileBytes(t, "opencode.json"), tc.dupJSON) {
						t.Fatalf("single-file %v modified opencode.json on duplicate key error", args)
					}
				}
			})
		}
	})

	// Modifying paired opencode.json between preview and interactive 'y'
	// confirmation refuses the write and leaves opencode.jsonc untouched.
	t.Run("paired_json_toctou_during_prompt_refused", func(t *testing.T) {
		setupAgent(t)
		emptyJSON := []byte("{}\n")
		emptyJSONC := []byte("{}\n")
		manualDisabled := []byte("{\n  \"mcp\": {\n    \"servers\": {\n      \"evo\": {\n        \"type\": \"local\",\n        \"command\": [\"manual\"],\n        \"disabled\": true\n      }\n    }\n  }\n}\n")
		putFile(t, "opencode.json", emptyJSON, 0o600)
		putFile(t, "opencode.jsonc", emptyJSONC, 0o600)

		confirm.StdinIsTTY = func() bool { return true }
		oldIn := confirm.Stdin
		t.Cleanup(func() { confirm.Stdin = oldIn })
		confirm.Stdin = &rewriteOnRead{path: "opencode.json", data: manualDisabled, answer: "y\n"}

		code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project")
		if code != clerrors.ExitGeneral || !strings.Contains(stderr, "opencode.json") || !strings.Contains(stderr, "changed while evo waited") {
			t.Fatalf("paired opencode.json modified during prompt: exit %d:\n%s", code, stderr)
		}
		if !bytes.Equal(fileBytes(t, "opencode.jsonc"), emptyJSONC) {
			t.Fatalf("opencode.jsonc modified despite paired opencode.json changing:\n%s", fileBytes(t, "opencode.jsonc"))
		}
		if !bytes.Equal(fileBytes(t, "opencode.json"), manualDisabled) {
			t.Fatalf("opencode.json lost concurrent manual write:\n%s", fileBytes(t, "opencode.json"))
		}

		// Same protection when opencode.json did not exist at preview time and
		// appeared while waiting for confirmation.
		setupAgent(t)
		putFile(t, "opencode.jsonc", emptyJSONC, 0o600)
		confirm.StdinIsTTY = func() bool { return true }
		confirm.Stdin = &rewriteOnRead{path: "opencode.json", data: manualDisabled, answer: "y\n"}
		code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project")
		if code != clerrors.ExitGeneral || !strings.Contains(stderr, "opencode.json") || !strings.Contains(stderr, "changed while evo waited") {
			t.Fatalf("paired opencode.json created during prompt: exit %d:\n%s", code, stderr)
		}
		if !bytes.Equal(fileBytes(t, "opencode.jsonc"), emptyJSONC) {
			t.Fatalf("opencode.jsonc modified despite opencode.json appearing:\n%s", fileBytes(t, "opencode.jsonc"))
		}

		// And when opencode.json was the target (no .jsonc at preview) and
		// opencode.jsonc appeared while waiting for confirmation.
		setupAgent(t)
		putFile(t, "opencode.json", emptyJSON, 0o600)
		confirm.StdinIsTTY = func() bool { return true }
		confirm.Stdin = &rewriteOnRead{path: "opencode.jsonc", data: manualDisabled, answer: "y\n"}
		code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--scope", "project")
		if code != clerrors.ExitGeneral || !strings.Contains(stderr, "opencode.jsonc") || !strings.Contains(stderr, "changed while evo waited") {
			t.Fatalf("opencode.jsonc created during prompt: exit %d:\n%s", code, stderr)
		}
		if !bytes.Equal(fileBytes(t, "opencode.json"), emptyJSON) {
			t.Fatalf("opencode.json modified despite opencode.jsonc appearing:\n%s", fileBytes(t, "opencode.json"))
		}
	})

	// Replacing an OpenCode entry with --force strips fields forbidden by the
	// target transport's strict schema (args always; command/environment/cwd on
	// remote; url/headers/oauth on local) while keeping valid user keys.
	t.Run("force_strips_incompatible_schema_keys", func(t *testing.T) {
		ocClient := mustClient(t, "opencode")
		evoFields := func(t *testing.T, raw []byte) map[string]any {
			t.Helper()
			var doc struct {
				MCP struct {
					Servers map[string]map[string]any `json:"servers"`
				} `json:"mcp"`
			}
			if err := json.Unmarshal(raw, &doc); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, raw)
			}
			e, ok := doc.MCP.Servers["evo"]
			if !ok {
				t.Fatalf("missing mcp.servers.evo:\n%s", raw)
			}
			return e
		}

		setupAgent(t)
		withNullArgs := []byte(`{"mcp": {"servers": {"evo": {"type": "local", "command": ["evo", "mcp", "--toolsets", "deploy,vm,vpc,disk,image,auth"], "args": null, "disabled": false}}}}`)
		putFile(t, "opencode.json", withNullArgs, 0o600)
		if code, _, _ := runCLI(t, "", "agent", "setup", "--client", "opencode", "--yes"); code != clerrors.ExitGeneral {
			t.Fatalf("entry with args: null did not conflict without --force: exit %d", code)
		}
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--force", "--yes"); code != 0 {
			t.Fatalf("--force on args: null: exit %d: %s", code, stderr)
		}
		cleaned := fileBytes(t, "opencode.json")
		cleanedEvo := evoFields(t, cleaned)
		if _, hasArgs := cleanedEvo["args"]; hasArgs || !holdsEvoEntry(ocClient, cleaned) || cleanedEvo["disabled"] != false {
			t.Fatalf("--force did not strip args: null cleanly:\n%s", cleaned)
		}

		setupAgent(t)
		localWithEnv := []byte(`{"mcp": {"servers": {"evo": {"type": "local", "command": ["evo", "mcp"], "environment": {"A": "1"}, "cwd": ".", "disabled": false}}}}`)
		putFile(t, "opencode.json", localWithEnv, 0o600)
		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--http", "http://127.0.0.1:8080/mcp", "--force", "--yes"); code != 0 {
			t.Fatalf("local -> remote --force: exit %d: %s", code, stderr)
		}
		remoteBytes := fileBytes(t, "opencode.json")
		remoteEvo := evoFields(t, remoteBytes)
		for _, forbidden := range []string{"command", "args", "environment", "cwd"} {
			if _, has := remoteEvo[forbidden]; has {
				t.Errorf("remote entry kept local-only field %q:\n%s", forbidden, remoteBytes)
			}
		}
		if remoteEvo["type"] != "remote" || remoteEvo["url"] != "http://127.0.0.1:8080/mcp" || remoteEvo["oauth"] != false || remoteEvo["disabled"] != false {
			t.Errorf("remote entry missing expected fields: %+v\n%s", remoteEvo, remoteBytes)
		}

		if code, _, stderr := runCLI(t, "", "agent", "setup", "--client", "opencode", "--force", "--yes"); code != 0 {
			t.Fatalf("remote -> local --force: exit %d: %s", code, stderr)
		}
		backToLocal := fileBytes(t, "opencode.json")
		localEvo := evoFields(t, backToLocal)
		for _, forbidden := range []string{"url", "headers", "oauth", "args"} {
			if _, has := localEvo[forbidden]; has {
				t.Errorf("local entry kept remote-only field %q:\n%s", forbidden, backToLocal)
			}
		}
		if !holdsEvoEntry(ocClient, backToLocal) || localEvo["disabled"] != false {
			t.Errorf("back-to-local entry invalid:\n%s", backToLocal)
		}
	})

	// Remote (--http) entry uses "type": "remote", "oauth": false and "{env:MCP_BEARER_TOKEN}".
	setupAgent(t)
	code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "opencode", "--http", "http://127.0.0.1:8080/mcp", "--yes")
	if code != 0 {
		t.Fatalf("opencode --http: exit %d: %s", code, stderr)
	}
	var remoteDoc struct {
		MCP struct {
			Servers map[string]struct {
				Type    string            `json:"type"`
				URL     string            `json:"url"`
				OAuth   *bool             `json:"oauth"`
				Headers map[string]string `json:"headers"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal(fileBytes(t, "opencode.json"), &remoteDoc); err != nil {
		t.Fatal(err)
	}
	re := remoteDoc.MCP.Servers["evo"]
	if re.Type != "remote" || re.URL != "http://127.0.0.1:8080/mcp" || re.OAuth == nil || *re.OAuth || re.Headers["Authorization"] != "Bearer {env:MCP_BEARER_TOKEN}" {
		t.Errorf("opencode --http entry: %+v", re)
	}
}

// #2056: --print json (with or without --client) outputs valid JSON on stdout
// and gives schema translation guidance on stderr and in --help (both EN and RU).
func TestAgentSetup_PrintSchemas(t *testing.T) {
	setupAgent(t)
	wantArgs := []string{"--profile", "agent", "mcp", "--toolsets", strings.Join(defaultToolsets, ",")}

	// 1. Without --client: common mcpServers schema, valid JSON on stdout, translation hint on stderr.
	code, stdout, stderr := runCLI(t, "", "--profile", "agent", "agent", "setup", "--print", "json")
	if code != 0 {
		t.Fatalf("--print json without --client: exit %d: %s", code, stderr)
	}
	var common struct {
		MCPServers map[string]struct {
			Command string   `json:"command"`
			Args    []string `json:"args"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal([]byte(stdout), &common); err != nil {
		t.Fatalf("stdout is not valid JSON: %v\n%s", err, stdout)
	}
	if common.MCPServers["evo"].Command != "evo" || !slices.Equal(common.MCPServers["evo"].Args, wantArgs) {
		t.Errorf("common mcpServers entry: %+v", common)
	}
	for _, want := range []string{"servers.<name>", "mcp.servers.<name>", "--client opencode --print json", "--print toml"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("EN --print json stderr lacks %q:\n%s", want, stderr)
		}
	}

	// --print json --json wraps the document in valid JSON without a bogus empty client field.
	code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--print", "json", "--json")
	if code != 0 {
		t.Fatalf("--print json --json: exit %d: %s", code, stderr)
	}
	var env map[string]string
	if err := json.Unmarshal([]byte(stdout), &env); err != nil || env["format"] != "json" {
		t.Fatalf("--print json --json envelope: %v: %s", err, stdout)
	}
	if _, hasClient := env["client"]; hasClient {
		t.Errorf("unexpected client key in generic --print --json: %v", env)
	}
	if err := json.Unmarshal([]byte(env["config"]), &common); err != nil {
		t.Errorf("config inside --json is not valid JSON: %v", err)
	}

	// 2. Without --client, --print toml writes pure valid TOML on stdout and the
	// schema translation hint on stderr.
	code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--print", "toml")
	if code != 0 {
		t.Fatalf("--print toml without --client: exit %d: %s", code, stderr)
	}
	wantTOML := "[mcp_servers.evo]\ncommand = \"evo\"\nargs = [\"--profile\", \"agent\", \"mcp\", \"--toolsets\", \"" + strings.Join(defaultToolsets, ",") + "\"]\n"
	if stdout != wantTOML {
		t.Errorf("--print toml stdout = %q, want exact %q", stdout, wantTOML)
	}
	for _, want := range []string{"mcpServers.<name>", "servers.<name>", "mcp.servers.<name>", "--client opencode --print json"} {
		if !strings.Contains(stderr, want) {
			t.Errorf("EN --print toml stderr lacks %q:\n%s", want, stderr)
		}
	}

	// 3. --client opencode --print json: native mcp.servers.evo schema + actual resolved paths.
	home := setupAgent(t)
	work, _ := os.Getwd()
	code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--print", "json")
	if code != 0 {
		t.Fatalf("opencode --print json: exit %d: %s", code, stderr)
	}
	var oc struct {
		MCP struct {
			Servers map[string]struct {
				Type    string   `json:"type"`
				Command []string `json:"command"`
			} `json:"servers"`
		} `json:"mcp"`
	}
	if err := json.Unmarshal([]byte(stdout), &oc); err != nil {
		t.Fatalf("opencode --print json invalid JSON: %v\n%s", err, stdout)
	}
	if oc.MCP.Servers["evo"].Type != "local" || !slices.Equal(oc.MCP.Servers["evo"].Command, append([]string{"evo"}, wantArgs...)) {
		t.Errorf("opencode --print json entry: %+v", oc)
	}
	wantProj := filepath.Join(work, "opencode.json")
	wantUser := filepath.Join(home, ".config", "opencode", "opencode.json")
	if !strings.Contains(stderr, wantProj) || !strings.Contains(stderr, wantUser) {
		t.Errorf("opencode --print json file path hint missing (%s, %s):\n%s", wantProj, wantUser, stderr)
	}

	// 4. Custom XDG_CONFIG_HOME with an existing opencode.jsonc and --scope user:
	// --print json names the exact file that write would target, not ~/.config/opencode/.
	customXDG := filepath.Join(t.TempDir(), "custom-xdg")
	customJSONC := filepath.Join(customXDG, "opencode", "opencode.jsonc")
	putFile(t, customJSONC, []byte("{}\n"), 0o600)
	t.Setenv("XDG_CONFIG_HOME", customXDG)
	code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--scope", "user", "--print", "json")
	if code != 0 {
		t.Fatalf("opencode --scope user --print json: exit %d: %s", code, stderr)
	}
	if err := json.Unmarshal([]byte(stdout), &oc); err != nil {
		t.Fatalf("opencode --scope user --print json invalid JSON: %v\n%s", err, stdout)
	}
	if !strings.Contains(stderr, customJSONC) || strings.Contains(stderr, "~/.config/opencode/") {
		t.Errorf("expected exact resolved XDG jsonc path %s in stderr:\n%s", customJSONC, stderr)
	}

	// 5. Cross-format --client <client> --print <format> keeps the client's mandatory
	// entry fields (OpenCode's type/command array; Claude Desktop's full evo path) and
	// names the client's configuration file on stderr.
	setupAgent(t)
	code, stdout, stderr = runCLI(t, "", "--profile", "agent", "agent", "setup", "--client", "opencode", "--scope", "project", "--print", "toml")
	if code != 0 || !strings.Contains(stdout, "[mcp_servers.evo]\ntype = \"local\"\ncommand = [\"evo\", \"--profile\", \"agent\", \"mcp\"") {
		t.Errorf("opencode --print toml stdout: exit %d:\n%s%s", code, stdout, stderr)
	}
	if !strings.Contains(stderr, "opencode.json") || !strings.Contains(stderr, "json") {
		t.Errorf("opencode --print toml stderr missing file/format hint:\n%s", stderr)
	}

	code, stdout, stderr = runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--print", "toml")
	if code != 0 || !strings.Contains(stdout, "command = \""+fakeEvoPath+"\"") {
		t.Errorf("claude-desktop --print toml lost full evo path (%s): exit %d:\n%s%s", fakeEvoPath, code, stdout, stderr)
	}
	if !strings.Contains(stderr, "claude_desktop_config.json") || !strings.Contains(stderr, "Quit Claude Desktop") {
		t.Errorf("claude-desktop --print toml stderr missing file/restart hint on darwin:\n%s", stderr)
	}

	// On Linux, Claude Desktop has no build or local file: --print toml/json says
	// so instead of claiming the app reads a local file; GigaAgent --print toml
	// tells the user to translate into JSON rather than paste TOML into mcp.json.
	t.Run("linux_claude_desktop_and_gigaagent_toml", func(t *testing.T) {
		setupAgent(t)
		hostOS = "linux"
		for _, fmtName := range []string{"toml", "json"} {
			code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--print", fmtName)
			if code != 0 || !strings.Contains(stdout, fakeEvoPath) {
				t.Fatalf("linux claude-desktop --print %s: exit %d:\n%s%s", fmtName, code, stdout, stderr)
			}
			if !strings.Contains(stderr, "no build or local configuration file on linux") ||
				strings.Contains(stderr, "Claude Desktop reads") ||
				strings.Contains(stderr, "claude_desktop_config.json") ||
				strings.Contains(stderr, "Quit Claude Desktop") ||
				strings.Contains(stderr, "start it again") {
				t.Errorf("linux claude-desktop --print %s misleading hint:\n%s", fmtName, stderr)
			}
		}

		code, stdout, stderr := runCLI(t, "", "agent", "setup", "--client", "gigaagent", "--print", "toml")
		if code != 0 || !strings.HasPrefix(stdout, "[mcp_servers.evo]\n") {
			t.Fatalf("gigaagent --print toml: exit %d:\n%s%s", code, stdout, stderr)
		}
		if !strings.Contains(stderr, "reads mcp.json in json") || strings.Contains(stderr, "Put this into the agent's mcp.json") {
			t.Errorf("gigaagent --print toml misleading hint:\n%s", stderr)
		}
	})

	// Generic remote (--http) --print json and --print toml describe remote URL/token
	// schema translation, not stdio command/args.
	t.Run("remote_http_translation_hints", func(t *testing.T) {
		setupAgent(t)
		code, stdout, stderr := runCLI(t, "", "agent", "setup", "--http", "http://127.0.0.1:8080/mcp", "--print", "toml")
		if code != 0 || !strings.Contains(stdout, `url = "http://127.0.0.1:8080/mcp"`) || !strings.Contains(stdout, `bearer_token_env_var = "MCP_BEARER_TOKEN"`) {
			t.Fatalf("--http --print toml stdout: exit %d:\n%s%s", code, stdout, stderr)
		}
		for _, want := range []string{"remote schema", `"type": "remote"`, `"oauth": false`, `{env:MCP_BEARER_TOKEN}`} {
			if !strings.Contains(stderr, want) {
				t.Errorf("EN --http --print toml stderr lacks %q:\n%s", want, stderr)
			}
		}
		for _, bad := range []string{"command and arguments", `"stdio"`, `"local"`} {
			if strings.Contains(stderr, bad) {
				t.Errorf("EN --http --print toml stderr mentions stdio term %q:\n%s", bad, stderr)
			}
		}

		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--http", "http://127.0.0.1:8080/mcp", "--print", "json")
		if code != 0 || !strings.Contains(stdout, `"url": "http://127.0.0.1:8080/mcp"`) {
			t.Fatalf("--http --print json stdout: exit %d:\n%s%s", code, stdout, stderr)
		}
		for _, want := range []string{"remote schema", `"type": "remote"`, `bearer_token_env_var`} {
			if !strings.Contains(stderr, want) {
				t.Errorf("EN --http --print json stderr lacks %q:\n%s", want, stderr)
			}
		}
		for _, bad := range []string{"command and arguments", `"stdio"`, `"local"`} {
			if strings.Contains(stderr, bad) {
				t.Errorf("EN --http --print json stderr mentions stdio term %q:\n%s", bad, stderr)
			}
		}
	})

	// 6. Russian localization of --help, stdio/remote --print hints, Linux and GigaAgent.
	t.Run("ru", func(t *testing.T) {
		setupAgent(t)
		russianCLI(t)
		code, stdout, stderr := runCLI(t, "", "agent", "setup", "--print", "json")
		if code != 0 || !strings.Contains(stdout, `"mcpServers"`) || !strings.Contains(stderr, "mcp.servers.<имя>") || !strings.Contains(stderr, "--client opencode --print json") {
			t.Errorf("RU --print json: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}
		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--print", "toml")
		if code != 0 || !strings.HasPrefix(stdout, "[mcp_servers.evo]\n") || !strings.Contains(stderr, "mcpServers.<имя>") || !strings.Contains(stderr, "mcp.servers.<имя>") {
			t.Errorf("RU --print toml: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}
		code, stdout, stderr = runCLI(t, "", "agent", "setup", "--http", "http://127.0.0.1:8080/mcp", "--print", "toml")
		if code != 0 || !strings.Contains(stdout, `bearer_token_env_var = "MCP_BEARER_TOKEN"`) || !strings.Contains(stderr, "сервера по HTTP") || !strings.Contains(stderr, `"type": "remote"`) || strings.Contains(stderr, `"local"`) || strings.Contains(stderr, "команду и аргументы") {
			t.Errorf("RU --http --print toml: exit %d:\nstdout:\n%sstderr:\n%s", code, stdout, stderr)
		}
		code, _, stderr = runCLI(t, "", "agent", "setup", "--http", "http://127.0.0.1:8080/mcp", "--print", "json")
		if code != 0 || !strings.Contains(stderr, "сервера по HTTP") || !strings.Contains(stderr, `"type": "remote"`) || strings.Contains(stderr, `"local"`) {
			t.Errorf("RU --http --print json: exit %d:\nstderr:\n%s", code, stderr)
		}
		code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "gigaagent", "--print", "toml")
		if code != 0 || !strings.Contains(stderr, "перевести в JSON") || strings.Contains(stderr, "Вставьте это в mcp.json") {
			t.Errorf("RU gigaagent --print toml: exit %d:\nstderr:\n%s", code, stderr)
		}
		hostOS = "linux"
		for _, fmtName := range []string{"toml", "json"} {
			code, _, stderr = runCLI(t, "", "agent", "setup", "--client", "claude-desktop", "--print", fmtName)
			if code != 0 ||
				!strings.Contains(stderr, "нет сборки и локального файла настроек для linux") ||
				strings.Contains(stderr, "claude_desktop_config.json") ||
				strings.Contains(stderr, "закройте Claude Desktop") ||
				strings.Contains(stderr, "откройте снова") {
				t.Errorf("RU linux claude-desktop --print %s: exit %d:\nstderr:\n%s", fmtName, code, stderr)
			}
		}
		code, stdout, _ = runCLI(t, "", "agent", "setup", "--help")
		for _, want := range []string{"opencode", "opencode.json(c)", "~/.config/opencode/opencode.json(c)", "mcp.servers.<имя>", "servers.<имя>", "[mcp_servers.<имя>]"} {
			if code != 0 || !strings.Contains(stdout, want) {
				t.Errorf("RU --help lacks %q:\n%s", want, stdout)
			}
		}
	})
}
