// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package repolayout

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"
)

// fakeEvo answers what install.sh asks of the binary it installed, emitting
// realistic multi-line completion scripts matching evo's Cobra generator.
const fakeEvo = `#!/bin/sh
case "$1" in
completion)
	case "$2" in
	fish)
		printf '# fish completion for evo                                  -*- shell-script -*-\n\nfunction __evo_debug\nend\n'
		;;
	bash)
		printf '# bash completion V2 for evo                                  -*- shell-script -*-\n\n__evo_debug()\n{\n    :\n}\n'
		;;
	zsh)
		printf '#compdef evo\ncompdef _evo evo\n\n# zsh completion for evo                                  -*- shell-script -*-\n\n__evo_debug()\n{\n    :\n}\n'
		;;
	esac
	;;
version) echo "evo 9.9.9" ;;
esac
`

func fakeEvoCompletion(sh string) string {
	switch sh {
	case "fish":
		return "# fish completion for evo                                  -*- shell-script -*-\n\nfunction __evo_debug\nend\n"
	case "bash":
		return "# bash completion V2 for evo                                  -*- shell-script -*-\n\n__evo_debug()\n{\n    :\n}\n"
	case "zsh":
		return "#compdef evo\ncompdef _evo evo\n\n# zsh completion for evo                                  -*- shell-script -*-\n\n__evo_debug()\n{\n    :\n}\n"
	default:
		return ""
	}
}

// fakeRelease writes a release v9.9.9 of this host's platform under dir:
// the archive with evo and cloudru-vm and its checksums.txt.
func fakeRelease(t *testing.T, dir string) {
	t.Helper()
	fakeReleaseWithScript(t, dir, fakeEvo)
}

func fakeReleaseWithScript(t *testing.T, dir, script string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"evo", "cloudru-vm"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(script))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(script)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	archive := "evo_9.9.9_" + runtime.GOOS + "_" + runtime.GOARCH + ".tar.gz"
	rel := filepath.Join(dir, "v9.9.9")
	if err := os.MkdirAll(rel, 0o755); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(buf.Bytes())
	writeFile(t, filepath.Join(rel, archive), buf.String(), 0o644)
	writeFile(t, filepath.Join(rel, "checksums.txt"), hex.EncodeToString(sum[:])+"  "+archive+"\n", 0o644)
}

func requireUnixTools(t *testing.T, tools ...string) {
	t.Helper()
	for _, tool := range tools {
		if _, err := exec.LookPath(tool); err != nil {
			t.Fatalf("required tool %s missing on PATH: %v", tool, err)
		}
	}
}

func writeFile(t *testing.T, path, content string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), mode); err != nil {
		t.Fatal(err)
	}
}

// cleanToolPath returns an empty shims directory and a PATH string starting
// with shims followed by the host PATH with shells and optional tools (fish,
// bash, zsh, pwsh, cosign) filtered out, keeping all system utilities such as
// tar and gzip intact on both Linux and macOS.
func cleanToolPath(t *testing.T) (string, string) {
	t.Helper()
	root := t.TempDir()
	shims := filepath.Join(root, "shims")
	if err := os.MkdirAll(shims, 0o755); err != nil {
		t.Fatal(err)
	}
	excluded := map[string]bool{
		"fish":   true,
		"bash":   true,
		"zsh":    true,
		"pwsh":   true,
		"cosign": true,
	}
	parts := []string{shims}
	for i, dir := range filepath.SplitList(os.Getenv("PATH")) {
		if dir == "" {
			continue
		}
		hasExcluded := false
		for name := range excluded {
			if _, err := os.Lstat(filepath.Join(dir, name)); err == nil {
				hasExcluded = true
				break
			}
		}
		if !hasExcluded {
			parts = append(parts, dir)
			continue
		}
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		mirror := filepath.Join(root, "path-"+strconv.Itoa(i))
		if err := os.MkdirAll(mirror, 0o755); err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if excluded[e.Name()] {
				continue
			}
			if err := os.Symlink(filepath.Join(dir, e.Name()), filepath.Join(mirror, e.Name())); err != nil {
				t.Fatal(err)
			}
		}
		parts = append(parts, mirror)
	}
	return shims, strings.Join(parts, string(os.PathListSeparator))
}

// installShFunctions writes install.sh without its trailing main invocation so
// shell tests can source its functions directly.
func installShFunctions(t *testing.T, dir string) string {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimRight(string(src), "\n"), "\n")
	p := filepath.Join(dir, "functions.sh")
	writeFile(t, p, strings.Join(lines[:len(lines)-1], "\n")+"\n", 0o644)
	return p
}

// reportedCompletions parses "Автодополнение <sh>: <path>" lines printed by
// install.sh so tests can compare reported files with files on disk.
func reportedCompletions(out string) map[string]string {
	got := make(map[string]string)
	const prefix = "Автодополнение "
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimRight(line, "\r")
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		rest := strings.TrimPrefix(line, prefix)
		sh, path, ok := strings.Cut(rest, ": ")
		if !ok || strings.Contains(sh, " ") || !filepath.IsAbs(path) {
			continue
		}
		got[path] = sh
	}
	return got
}

// install.sh puts the completion where each installed shell finds it without a
// change to its configuration — fish, bash (with bash-completion), zsh into a
// user zsh directory of $fpath in the home — writes no shell's rc file,
// overwrites only its own files on a second run, and --uninstall removes the
// binaries and those files, nothing else.
func TestInstallSh_CompletionFilesAndUninstall(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	for _, tool := range []string{"sh", "tar", "curl", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	if err := os.MkdirAll(filepath.Join(home, ".config", "fish"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(home, ".zfunc"), 0o755); err != nil {
		t.Fatal(err)
	}
	share := filepath.Join(tmp, "share")
	writeFile(t, filepath.Join(share, "bash-completion", "bash_completion"), "# bash-completion\n", 0o644)

	shims, testPath := cleanToolPath(t)
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bashBin, filepath.Join(shims, "bash")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(shims, "fish"), "#!/bin/sh\nexit 0\n", 0o755)
	writeFile(t, filepath.Join(shims, "zsh"), "#!/bin/sh\necho \"$HOME/.zfunc\"\n", 0o755)
	foreign := filepath.Join(home, ".config", "fish", "completions", "other.fish")
	writeFile(t, foreign, "# not evo's\n", 0o644)

	run := func(args ...string) string {
		t.Helper()
		// umask 0: the modes of the files are install.sh's, not the umask's.
		cmd := exec.Command("sh", "-c", `umask 0; exec sh "$0" "$@"`, filepath.Join("..", "..", "install.sh"))
		cmd.Args = append(cmd.Args, args...)
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=/bin/sh",
			"XDG_DATA_HOME=",
			"XDG_CONFIG_HOME=",
			"XDG_DATA_DIRS=" + share,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin"),
			"CLOUDRU_VM_VERSION=v9.9.9",
			"CLOUDRU_VM_BASE_URL=file://" + rel,
			"PATH=" + testPath,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh %v: %v\n%s", args, err, out)
		}
		return string(out)
	}
	files := map[string]string{
		filepath.Join(home, ".config", "fish", "completions", "evo.fish"):               "fish",
		filepath.Join(home, ".local", "share", "bash-completion", "completions", "evo"): "bash",
		filepath.Join(home, ".zfunc", "_evo"):                                           "zsh",
	}
	for i := 0; i < 2; i++ { // a second run overwrites its own files
		out := run()
		for path, sh := range files {
			got, err := os.ReadFile(path)
			if err != nil || string(got) != fakeEvoCompletion(sh) {
				t.Errorf("run %d: %s: %q, %v — want evo's %s completion\n%s", i+1, path, got, err, sh, out)
			}
			// 0644 whatever the umask: nobody else writes what the shell runs.
			if fi, err := os.Stat(path); err == nil && fi.Mode().Perm() != 0o644 {
				t.Errorf("run %d: %s: mode %v, want 0644", i+1, path, fi.Mode().Perm())
			}
		}
	}
	for _, rc := range []string{".zshrc", ".bashrc", ".bash_profile", ".profile", filepath.Join(".config", "fish", "config.fish")} {
		if _, err := os.Stat(filepath.Join(home, rc)); err == nil {
			t.Errorf("install.sh wrote %s: a shell's configuration is not changed unasked", rc)
		}
	}

	out := run("--uninstall")
	for _, path := range append([]string{filepath.Join(tmp, "bin", "evo"), filepath.Join(tmp, "bin", "cloudru-vm")}, keys(files)...) {
		if _, err := os.Stat(path); err == nil {
			t.Errorf("--uninstall left %s\n%s", path, out)
		}
	}
	if _, err := os.Stat(foreign); err != nil {
		t.Errorf("--uninstall removed a file that is not evo's: %v", err)
	}
	if !strings.Contains(out, "evo.fish") {
		t.Errorf("--uninstall does not say what it removed:\n%s", out)
	}
}

// #2039: neither completion_files piped to an early-closing reader nor a full
// install run with SIGPIPE ignored may print "Broken pipe" or "write error" to
// stderr.
func TestInstallSh_NoBrokenPipeOnEarlyReaderClose(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(filepath.Join(home, ".zfunc"), 0o755); err != nil {
		t.Fatal(err)
	}
	share := filepath.Join(tmp, "share")
	writeFile(t, filepath.Join(share, "bash-completion", "bash_completion"), "# bash-completion\n", 0o644)

	shims, testPath := cleanToolPath(t)
	writeFile(t, filepath.Join(shims, "fish"), "#!/bin/sh\nexit 0\n", 0o755)
	writeFile(t, filepath.Join(shims, "bash"), "#!/bin/sh\nexit 0\n", 0o755)
	// A brief pause in zsh guarantees an early reader (grep -q '^bash ') has
	// already closed the read end of the pipe before zsh finishes.
	writeFile(t, filepath.Join(shims, "zsh"), "#!/bin/sh\nif sleep 0.05 2>/dev/null; then :; fi\necho \"$HOME/.zfunc\"\n", 0o755)

	funcs := installShFunctions(t, tmp)
	for _, reader := range []string{
		`completion_files | grep -q '^bash '`,
		`completion_files | head -n 1 >/dev/null`,
		`completion_files | :`,
	} {
		cmd := exec.Command("sh", "-c", `trap "" PIPE; . "$1"; `+reader, "probe", funcs)
		cmd.Env = []string{
			"HOME=" + home,
			"XDG_DATA_DIRS=" + share,
			"PATH=" + testPath,
		}
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Errorf("%s failed: %v\nstderr: %s", reader, err, stderr.String())
		}
		if s := stderr.String(); strings.Contains(s, "Broken pipe") || strings.Contains(s, "write error") || s != "" {
			t.Errorf("%s wrote to stderr: %q", reader, s)
		}
	}

	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	cmd := exec.Command("sh", "-c", `trap "" PIPE; exec sh "$0"`, filepath.Join("..", "..", "install.sh"))
	cmd.Env = []string{
		"HOME=" + home,
		"SHELL=" + filepath.Join(shims, "zsh"),
		"XDG_DATA_DIRS=" + share,
		"INSTALL_DIR=" + filepath.Join(tmp, "bin"),
		"CLOUDRU_VM_VERSION=v9.9.9",
		"CLOUDRU_VM_BASE_URL=file://" + rel,
		"PATH=" + testPath,
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		t.Fatalf("install.sh: %v\nstdout: %s\nstderr: %s", err, stdout.String(), stderr.String())
	}
	if s := stderr.String(); strings.Contains(s, "Broken pipe") || strings.Contains(s, "write error") {
		t.Errorf("install.sh stderr contains pipe write error:\n%s", s)
	}
}

// #2046: a shell missing from PATH gets no completion file even if its config
// directory exists; bash gets a completion file only when bash-completion is
// installed; foreign app dirs in zsh $fpath (such as ~/.docker/completions) are
// skipped; and reported completion files match the files written on disk.
func TestInstallSh_OnlyInstalledShellsAndBashCompletion(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl", "bash")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)

	shims, testPath := cleanToolPath(t)
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bashBin, filepath.Join(shims, "bash")); err != nil {
		t.Fatal(err)
	}
	// zsh reports a writable third-party app directory in $fpath (~/.docker/completions)
	// and no user zsh directory: install.sh must ignore ~/.docker/completions and use
	// ~/.local/share/zsh/site-functions instead.
	zshShim := filepath.Join(shims, "zsh")
	writeFile(t, zshShim, "#!/bin/sh\necho \"$HOME/.docker/completions\"\n", 0o755)

	runCase := func(name string, withBashComp bool) {
		t.Helper()
		home := filepath.Join(tmp, name)
		// Empty ~/.config/fish without fish in PATH, plus writable ~/.docker/completions.
		if err := os.MkdirAll(filepath.Join(home, ".config", "fish"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(home, ".docker", "completions"), 0o755); err != nil {
			t.Fatal(err)
		}
		share := filepath.Join(tmp, name+"-share")
		if err := os.MkdirAll(share, 0o755); err != nil {
			t.Fatal(err)
		}
		if withBashComp {
			writeFile(t, filepath.Join(share, "bash-completion", "bash_completion"), "# bash-completion\n", 0o644)
		}

		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=" + zshShim,
			"XDG_DATA_HOME=",
			"XDG_CONFIG_HOME=",
			"XDG_DATA_DIRS=" + share,
			"INSTALL_DIR=" + filepath.Join(tmp, name+"-bin"),
			"CLOUDRU_VM_VERSION=v9.9.9",
			"CLOUDRU_VM_BASE_URL=file://" + rel,
			"PATH=" + testPath,
		}
		outBytes, err := cmd.CombinedOutput()
		out := string(outBytes)
		if err != nil {
			t.Fatalf("%s: install.sh failed: %v\n%s", name, err, out)
		}

		fishFile := filepath.Join(home, ".config", "fish", "completions", "evo.fish")
		bashFile := filepath.Join(home, ".local", "share", "bash-completion", "completions", "evo")
		dockerZshFile := filepath.Join(home, ".docker", "completions", "_evo")
		zshFile := filepath.Join(home, ".local", "share", "zsh", "site-functions", "_evo")

		if _, err := os.Stat(fishFile); err == nil {
			t.Errorf("%s: fish completion written without fish in PATH: %s", name, fishFile)
		}
		if _, err := os.Stat(dockerZshFile); err == nil {
			t.Errorf("%s: zsh completion written into foreign app dir: %s", name, dockerZshFile)
		}
		if _, err := os.Stat(zshFile); err != nil {
			t.Errorf("%s: zsh completion missing at %s: %v\n%s", name, zshFile, err, out)
		}

		wantReported := map[string]string{zshFile: "zsh"}
		if withBashComp {
			if _, err := os.Stat(bashFile); err != nil {
				t.Errorf("%s: bash completion missing when bash-completion is installed: %v\n%s", name, err, out)
			}
			wantReported[bashFile] = "bash"
		} else {
			if _, err := os.Stat(bashFile); err == nil {
				t.Errorf("%s: bash completion written without bash-completion package: %s\n%s", name, bashFile, out)
			}
		}

		gotReported := reportedCompletions(out)
		if len(gotReported) != len(wantReported) {
			t.Errorf("%s: reported completions %v != disk completions %v\n%s", name, gotReported, wantReported, out)
		}
		for p, sh := range wantReported {
			if gotReported[p] != sh {
				t.Errorf("%s: reported[%s] = %q, want %q\n%s", name, p, gotReported[p], sh, out)
			}
		}
	}

	runCase("without-bash-completion", false)
	runCase("with-bash-completion", true)
}

// #2047: when ~/.zshrc is a symbolic link (e.g. dotfiles or Home Manager),
// install.sh neither modifies the target file nor replaces the symlink, and
// prints manual setup lines instead.
func TestInstallSh_ZshrcSymlinkUntouched(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)

	shims, testPath := cleanToolPath(t)
	zshShim := filepath.Join(shims, "zsh")
	writeFile(t, zshShim, "#!/bin/sh\nexit 0\n", 0o755)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name    string
		content string
		mode    os.FileMode
	}{
		{
			name:    "writable-dotfiles",
			content: "# managed by dotfiles\nautoload -Uz compinit && compinit\n",
			mode:    0o644,
		},
		{
			name:    "readonly-store-with-old-block",
			content: "# nix store config\n# >>> evo: автодополнение (install.sh; убрать: install.sh --uninstall; не трогать: EVO_ZSHRC=0) >>>\nfpath=(\"$HOME\"'/.local/share/zsh/site-functions' $fpath)\n# <<< evo <<<\n",
			mode:    0o444,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(tmp, tc.name+"-home")
			dotfiles := filepath.Join(tmp, tc.name+"-dotfiles")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatal(err)
			}
			target := filepath.Join(dotfiles, "zshrc")
			writeFile(t, target, tc.content, tc.mode)
			if err := os.Chmod(target, tc.mode); err != nil {
				t.Fatal(err)
			}
			rc := filepath.Join(home, ".zshrc")
			if err := os.Symlink(target, rc); err != nil {
				t.Fatal(err)
			}

			beforeBytes, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			beforeLink, err := os.Readlink(rc)
			if err != nil {
				t.Fatal(err)
			}

			run := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
				cmd.Args = append(cmd.Args, args...)
				cmd.Env = []string{
					"HOME=" + home,
					"SHELL=" + zshShim,
					"XDG_DATA_DIRS=" + emptyShare,
					"INSTALL_DIR=" + filepath.Join(tmp, tc.name+"-bin"),
					"CLOUDRU_VM_VERSION=v9.9.9",
					"CLOUDRU_VM_BASE_URL=file://" + rel,
					"PATH=" + testPath,
				}
				out, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("install.sh %v: %v\n%s", args, err, out)
				}
				return string(out)
			}

			out := run()
			assertSymlinkAndTargetUnchanged := func(step string) {
				t.Helper()
				fi, err := os.Lstat(rc)
				if err != nil {
					t.Fatalf("%s: lstat %s: %v", step, rc, err)
				}
				if fi.Mode()&os.ModeSymlink == 0 {
					t.Fatalf("%s: %s was replaced with a non-symlink (%v)", step, rc, fi.Mode())
				}
				gotLink, err := os.Readlink(rc)
				if err != nil || gotLink != beforeLink {
					t.Errorf("%s: symlink target = %q (%v), want %q", step, gotLink, err, beforeLink)
				}
				afterBytes, err := os.ReadFile(target)
				if err != nil {
					t.Fatalf("%s: read target: %v", step, err)
				}
				if !bytes.Equal(afterBytes, beforeBytes) {
					t.Errorf("%s: target content changed:\ngot:  %q\nwant: %q", step, afterBytes, beforeBytes)
				}
				backups, _ := filepath.Glob(rc + ".evo-backup*")
				if len(backups) != 0 {
					t.Errorf("%s: unexpected backup files: %v", step, backups)
				}
			}

			assertSymlinkAndTargetUnchanged("install")
			zshComp := filepath.Join(home, ".local", "share", "zsh", "site-functions", "_evo")
			if _, err := os.Stat(zshComp); err != nil {
				t.Errorf("install: missing zsh completion %s: %v", zshComp, err)
			}
			if !strings.Contains(out, `fpath=("$HOME"'/.local/share/zsh/site-functions' $fpath)`) || !strings.Contains(out, "compdef _evo evo") {
				t.Errorf("install: missing manual zshrc lines in output:\n%s", out)
			}

			run("--uninstall")
			assertSymlinkAndTargetUnchanged("uninstall")
			if _, err := os.Stat(zshComp); err == nil {
				t.Errorf("uninstall: left %s", zshComp)
			}
		})
	}
}

// Pre-existing user completion files not created by evo — including hand-written
// scripts starting with "# fish completion for evo" or "# bash completion for evo" —
// survive a full install -> --uninstall cycle with identical SHA-256 digests,
// both when the corresponding shell is skipped and when it is present on PATH.
func TestInstallSh_PreservesUserCustomCompletions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl", "bash")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)

	headerStyles := []struct {
		label string
		fish  string
		bash  string
		zsh   string
	}{
		{
			label: "plain-comments",
			fish:  "# user hand-written fish completion\ncomplete -c evo -l help\n",
			bash:  "# user hand-written bash completion\ncomplete -W 'version' evo\n",
			zsh:   "#compdef evo\n# user hand-written zsh completion\n",
		},
		{
			label: "generic-completion-for-evo-comments",
			fish:  "# fish completion for evo\n# custom user rules\ncomplete -c evo -l help\n",
			bash:  "# bash completion for evo\n# custom user rules\ncomplete -W 'version' evo\n",
			zsh:   "#compdef evo\n# zsh completion for evo\n_evo() { :; }\n",
		},
		{
			label: "cobra-header-and-debug-with-custom-lines",
			fish:  fakeEvoCompletion("fish") + "\n# user custom fish rule\ncomplete -c evo -l custom-flag\n",
			bash:  fakeEvoCompletion("bash") + "\n# user custom bash rule\ncomplete -W 'custom' evo\n",
			zsh:   fakeEvoCompletion("zsh") + "\n# user custom zsh rule\n",
		},
	}

	for _, style := range headerStyles {
		for _, withShells := range []bool{false, true} {
			shellMode := "skipped-shells"
			if withShells {
				shellMode = "present-shells"
			}
			name := style.label + "-" + shellMode
			t.Run(name, func(t *testing.T) {
				home := filepath.Join(tmp, name+"-home")
				shims, testPath := cleanToolPath(t)
				zshShim := filepath.Join(shims, "zsh")
				writeFile(t, zshShim, "#!/bin/sh\necho \"$HOME/.zfunc\"\n", 0o755)
				share := filepath.Join(tmp, name+"-share")
				if err := os.MkdirAll(share, 0o755); err != nil {
					t.Fatal(err)
				}
				if withShells {
					bashBin, err := exec.LookPath("bash")
					if err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(bashBin, filepath.Join(shims, "bash")); err != nil {
						t.Fatal(err)
					}
					writeFile(t, filepath.Join(shims, "fish"), "#!/bin/sh\nexit 0\n", 0o755)
					writeFile(t, filepath.Join(share, "bash-completion", "bash_completion"), "# bash-completion\n", 0o644)
				}

				custom := map[string]string{
					filepath.Join(home, ".config", "fish", "completions", "evo.fish"):               style.fish,
					filepath.Join(home, ".local", "share", "bash-completion", "completions", "evo"): style.bash,
					filepath.Join(home, ".zfunc", "_evo"):                                           style.zsh,
				}
				beforeSums := make(map[string][32]byte, len(custom))
				for p, body := range custom {
					writeFile(t, p, body, 0o644)
					raw, err := os.ReadFile(p)
					if err != nil {
						t.Fatal(err)
					}
					beforeSums[p] = sha256.Sum256(raw)
				}

				run := func(args ...string) string {
					t.Helper()
					cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
					cmd.Args = append(cmd.Args, args...)
					cmd.Env = []string{
						"HOME=" + home,
						"SHELL=" + zshShim,
						"XDG_DATA_DIRS=" + share,
						"INSTALL_DIR=" + filepath.Join(tmp, name+"-bin"),
						"CLOUDRU_VM_VERSION=v9.9.9",
						"CLOUDRU_VM_BASE_URL=file://" + rel,
						"PATH=" + testPath,
					}
					out, err := cmd.CombinedOutput()
					if err != nil {
						t.Fatalf("install.sh %v: %v\n%s", args, err, out)
					}
					return string(out)
				}

				run()
				for p := range custom {
					mid, err := os.ReadFile(p)
					if err != nil {
						t.Fatalf("%s missing after install: %v", p, err)
					}
					if gotSum := sha256.Sum256(mid); gotSum != beforeSums[p] {
						t.Errorf("%s sha256 changed during install: got %x, want %x", p, gotSum, beforeSums[p])
					}
				}

				unOut := run("--uninstall")
				for p, want := range custom {
					got, err := os.ReadFile(p)
					if err != nil {
						t.Fatalf("%s missing after install -> --uninstall: %v\n%s", p, err, unOut)
					}
					if gotSum := sha256.Sum256(got); gotSum != beforeSums[p] {
						t.Errorf("%s sha256 changed after install -> --uninstall: got %x, want %x", p, gotSum, beforeSums[p])
					}
					if string(got) != want {
						t.Errorf("%s modified: got %q, want %q", p, got, want)
					}
					if strings.Contains(unOut, "Удалено: "+p) {
						t.Errorf("--uninstall falsely claimed removal of custom file %s:\n%s", p, unOut)
					}
				}
			})
		}
	}

	t.Run("positive-control-exact-bytes-and-post-install-user-edit", func(t *testing.T) {
		home := filepath.Join(tmp, "post-edit-home")
		if err := os.MkdirAll(filepath.Join(home, ".zfunc"), 0o755); err != nil {
			t.Fatal(err)
		}
		shims, testPath := cleanToolPath(t)
		bashBin, err := exec.LookPath("bash")
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(bashBin, filepath.Join(shims, "bash")); err != nil {
			t.Fatal(err)
		}
		writeFile(t, filepath.Join(shims, "fish"), "#!/bin/sh\nexit 0\n", 0o755)
		zshShim := filepath.Join(shims, "zsh")
		writeFile(t, zshShim, "#!/bin/sh\necho \"$HOME/.zfunc\"\n", 0o755)
		share := filepath.Join(tmp, "post-edit-share")
		writeFile(t, filepath.Join(share, "bash-completion", "bash_completion"), "# bash-completion\n", 0o644)

		run := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=" + zshShim,
				"XDG_DATA_DIRS=" + share,
				"INSTALL_DIR=" + filepath.Join(tmp, "post-edit-bin"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh %v: %v\n%s", args, err, out)
			}
			return string(out)
		}

		// Step 1: clean install -> exact byte-for-byte match with evo completion, clean --uninstall removes all three.
		run()
		fishPath := filepath.Join(home, ".config", "fish", "completions", "evo.fish")
		bashPath := filepath.Join(home, ".local", "share", "bash-completion", "completions", "evo")
		zshPath := filepath.Join(home, ".zfunc", "_evo")
		allThree := map[string]string{fishPath: "fish", bashPath: "bash", zshPath: "zsh"}
		for p, sh := range allThree {
			got, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("missing %s: %v", p, err)
			}
			if string(got) != fakeEvoCompletion(sh) {
				t.Fatalf("%s is not byte-for-byte identical to evo completion %s:\ngot:  %q\nwant: %q", p, sh, got, fakeEvoCompletion(sh))
			}
		}
		run("--uninstall")
		for p := range allThree {
			if _, err := os.Stat(p); err == nil {
				t.Fatalf("clean --uninstall left %s", p)
			}
		}

		// Step 2: install again, then user edits fish and bash files (keeping Cobra header + __evo_debug);
		// subsequent install and --uninstall preserve edited fish/bash SHA-256 while removing unmodified _evo.
		run()
		editedFish := fakeEvoCompletion("fish") + "\n# user local tweak\n"
		editedBash := fakeEvoCompletion("bash") + "\n# user local tweak\n"
		writeFile(t, fishPath, editedFish, 0o644)
		writeFile(t, bashPath, editedBash, 0o644)
		wantFishSum := sha256.Sum256([]byte(editedFish))
		wantBashSum := sha256.Sum256([]byte(editedBash))

		run()
		if b, err := os.ReadFile(fishPath); err != nil || sha256.Sum256(b) != wantFishSum {
			t.Errorf("re-install overwrote user-edited fish completion: %v", err)
		}
		if b, err := os.ReadFile(bashPath); err != nil || sha256.Sum256(b) != wantBashSum {
			t.Errorf("re-install overwrote user-edited bash completion: %v", err)
		}

		run("--uninstall")
		if b, err := os.ReadFile(fishPath); err != nil || sha256.Sum256(b) != wantFishSum {
			t.Errorf("--uninstall altered or deleted user-edited fish completion: %v", err)
		}
		if b, err := os.ReadFile(bashPath); err != nil || sha256.Sum256(b) != wantBashSum {
			t.Errorf("--uninstall altered or deleted user-edited bash completion: %v", err)
		}
		if _, err := os.Stat(zshPath); err == nil {
			t.Errorf("--uninstall left unmodified %s", zshPath)
		}
	})
}

// Upgrading from an earlier installer that wrote an evo-generated completion
// into ~/.docker/completions/_evo (or another $HOME/* $fpath directory) cleans
// up that evo-generated file on --uninstall — both via $fpath and via the
// explicit ~/.docker/completions/_evo entry when zsh/$fpath is absent — while
// preserving foreign files.
func TestInstallSh_UninstallRemovesLegacyEvoCompletions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}
	evoZshScript := fakeEvoCompletion("zsh")

	t.Run("fpath-legacy-dir-and-docker-outside-fpath", func(t *testing.T) {
		home := filepath.Join(tmp, "home-fpath")
		shims, testPath := cleanToolPath(t)
		zshShim := filepath.Join(shims, "zsh")
		// $fpath contains a non-plugin legacy $HOME/* dir and a third-party plugin dir
		// (NOT ~/.docker/completions).
		legacyDir := filepath.Join(home, ".zsh", "legacy-fpath")
		pluginDir := filepath.Join(home, ".zsh", "plugins", "custom-plugin")
		writeFile(t, zshShim, "#!/bin/sh\nprintf '%s\\n%s\\n' \""+legacyDir+"\" \""+pluginDir+"\"\n", 0o755)

		legacyDocker := filepath.Join(home, ".docker", "completions", "_evo")
		legacyFpath := filepath.Join(legacyDir, "_evo")
		pluginEvo := filepath.Join(pluginDir, "_evo")
		foreignDocker := filepath.Join(home, ".docker", "completions", "_docker")
		customFish := filepath.Join(home, ".config", "fish", "completions", "evo.fish")

		writeFile(t, legacyDocker, evoZshScript, 0o644)
		writeFile(t, legacyFpath, evoZshScript, 0o644)
		writeFile(t, pluginEvo, evoZshScript, 0o644)
		writeFile(t, foreignDocker, "#compdef docker\n", 0o644)
		writeFile(t, customFish, "# fish completion for evo\n# custom fish file\n", 0o644)

		run := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=" + zshShim,
				"XDG_DATA_DIRS=" + emptyShare,
				"INSTALL_DIR=" + filepath.Join(tmp, "bin-fpath"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh %v: %v\n%s", args, err, out)
			}
			return string(out)
		}

		run()
		newZsh := filepath.Join(home, ".local", "share", "zsh", "site-functions", "_evo")
		if _, err := os.Stat(newZsh); err != nil {
			t.Fatalf("new zsh completion missing: %v", err)
		}

		unOut := run("--uninstall")
		for _, gone := range []string{newZsh, legacyDocker, legacyFpath} {
			if _, err := os.Stat(gone); err == nil {
				t.Errorf("--uninstall left evo completion %s\n%s", gone, unOut)
			}
		}
		if got, err := os.ReadFile(pluginEvo); err != nil || string(got) != evoZshScript {
			t.Errorf("third-party plugin _evo touched on --uninstall: %q, %v", got, err)
		}
		if got, err := os.ReadFile(foreignDocker); err != nil || string(got) != "#compdef docker\n" {
			t.Errorf("foreign _docker touched: %q, %v", got, err)
		}
		if got, err := os.ReadFile(customFish); err != nil || string(got) != "# fish completion for evo\n# custom fish file\n" {
			t.Errorf("custom evo.fish touched: %q, %v", got, err)
		}
	})

	t.Run("without-zsh-and-empty-fpath", func(t *testing.T) {
		home := filepath.Join(tmp, "home-nozsh")
		_, noZshPath := cleanToolPath(t)

		legacyDocker := filepath.Join(home, ".docker", "completions", "_evo")
		foreignDocker := filepath.Join(home, ".docker", "completions", "_docker")
		writeFile(t, legacyDocker, evoZshScript, 0o644)
		writeFile(t, foreignDocker, "#compdef docker\n", 0o644)

		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"), "--uninstall")
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=/bin/sh",
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin-nozsh"),
			"PATH=" + noZshPath,
		}
		unOut, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh --uninstall: %v\n%s", err, unOut)
		}
		if _, err := os.Stat(legacyDocker); err == nil {
			t.Errorf("--uninstall without zsh left legacy %s\n%s", legacyDocker, unOut)
		}
		if !strings.Contains(string(unOut), "Удалено: "+legacyDocker) {
			t.Errorf("--uninstall did not report removing %s:\n%s", legacyDocker, unOut)
		}
		if got, err := os.ReadFile(foreignDocker); err != nil || string(got) != "#compdef docker\n" {
			t.Errorf("foreign _docker touched: %q, %v", got, err)
		}

		// Negative control: removing the explicit ~/.docker/completions/_$BINARY
		// entry from install.sh leaves legacyDocker behind in this exact setup.
		realBytes, err := os.ReadFile(filepath.Join("..", "..", "install.sh"))
		if err != nil {
			t.Fatal(err)
		}
		mutantSrc := strings.Replace(string(realBytes), "\t\t\"$HOME/.docker/completions/_$BINARY\"; do", "\t\t\"$HOME/.zsh/functions/_$BINARY\"; do", 1)
		if mutantSrc == string(realBytes) {
			t.Fatal("failed to build negative-control mutant for docker legacy path")
		}
		mutantScript := filepath.Join(tmp, "mutant_install.sh")
		writeFile(t, mutantScript, mutantSrc, 0o755)
		mutantHome := filepath.Join(tmp, "home-mutant")
		mutantLegacy := filepath.Join(mutantHome, ".docker", "completions", "_evo")
		writeFile(t, mutantLegacy, evoZshScript, 0o644)
		mCmd := exec.Command("sh", mutantScript, "--uninstall")
		mCmd.Env = []string{
			"HOME=" + mutantHome,
			"SHELL=/bin/sh",
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin-mutant"),
			"PATH=" + noZshPath,
		}
		if out, err := mCmd.CombinedOutput(); err != nil {
			t.Fatalf("mutant --uninstall: %v\n%s", err, out)
		}
		if _, err := os.Stat(mutantLegacy); err != nil {
			t.Errorf("negative control failed: mutant unexpectedly removed %s", mutantLegacy)
		}
	})

	t.Run("upgrade-from-v1.6.0-different-cobra-size", func(t *testing.T) {
		home := filepath.Join(tmp, "home-v160")
		shims, testPath := cleanToolPath(t)
		zshShim := filepath.Join(shims, "zsh")
		writeFile(t, zshShim, "#!/bin/sh\nprintf '%s\\n' \"$HOME/.docker/completions\"\n", 0o755)

		// Pre-v1.7 Cobra zsh completion script (without zstyle menu block, different byte length).
		v160Script := "#compdef evo\ncompdef _evo evo\n\n# zsh completion for evo                                  -*- shell-script -*-\n\n__evo_debug()\n{\n    local file=\"$BASH_COMP_DEBUG_FILE\"\n    if [[ -n ${file} ]]; then\n        echo \"$*\" >> \"${file}\"\n    fi\n}\n\n_evo()\n{\n    return 0\n}\n\nif [ \"$funcstack[1]\" = \"_evo\" ]; then\n    _evo\nfi\n"
		if v160Script == evoZshScript || len(v160Script) == len(evoZshScript) {
			t.Fatal("v1.6.0 fixture must differ in content and size from current evo completion zsh")
		}

		legacyDocker := filepath.Join(home, ".docker", "completions", "_evo")
		foreignDocker := filepath.Join(home, ".docker", "completions", "_docker")
		customFish := filepath.Join(home, ".config", "fish", "completions", "evo.fish")
		customFishBody := fakeEvoCompletion("fish") + "\n# user custom fish rule\n"
		writeFile(t, legacyDocker, v160Script, 0o644)
		writeFile(t, foreignDocker, "#compdef docker\n", 0o644)
		writeFile(t, customFish, customFishBody, 0o644)

		run := func(args ...string) string {
			t.Helper()
			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=" + zshShim,
				"XDG_DATA_DIRS=" + emptyShare,
				"INSTALL_DIR=" + filepath.Join(tmp, "bin-v160"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh %v: %v\n%s", args, err, out)
			}
			return string(out)
		}

		run()
		newZsh := filepath.Join(home, ".local", "share", "zsh", "site-functions", "_evo")
		if got, err := os.ReadFile(newZsh); err != nil || string(got) != evoZshScript {
			t.Fatalf("new site-functions/_evo: %q, %v", got, err)
		}

		unOut := run("--uninstall")
		for _, gone := range []string{newZsh, legacyDocker} {
			if _, err := os.Stat(gone); err == nil {
				t.Errorf("--uninstall left %s\n%s", gone, unOut)
			}
		}
		if got, err := os.ReadFile(foreignDocker); err != nil || string(got) != "#compdef docker\n" {
			t.Errorf("foreign _docker touched: %q, %v", got, err)
		}
		if got, err := os.ReadFile(customFish); err != nil || string(got) != customFishBody {
			t.Errorf("custom evo.fish touched: %q, %v", got, err)
		}
	})
}

// Third-party plugin directories in $fpath — both direct paths such as
// ~/.zsh/plugins/... and symlinks such as ~/.zfunc -> ~/.zsh/plugins/... — are
// never selected as evo's zsh completion target.
func TestInstallSh_SkipsZshPluginDirectories(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("direct-plugin-paths", func(t *testing.T) {
		home := filepath.Join(tmp, "home-direct")
		pluginSrc := filepath.Join(home, ".zsh", "plugins", "zsh-completions", "src")
		cfgPlugin := filepath.Join(home, ".config", "zsh", "plugins", "other")
		dataPlugin := filepath.Join(home, ".local", "share", "zsh", "plugins", "other")
		for _, d := range []string{pluginSrc, cfgPlugin, dataPlugin} {
			if err := os.MkdirAll(d, 0o755); err != nil {
				t.Fatal(err)
			}
		}

		shims, testPath := cleanToolPath(t)
		zshShim := filepath.Join(shims, "zsh")
		writeFile(t, zshShim, "#!/bin/sh\nprintf '%s\\n%s\\n%s\\n' \""+pluginSrc+"\" \""+cfgPlugin+"\" \""+dataPlugin+"\"\n", 0o755)

		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=" + zshShim,
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin-direct"),
			"CLOUDRU_VM_VERSION=v9.9.9",
			"CLOUDRU_VM_BASE_URL=file://" + rel,
			"PATH=" + testPath,
		}
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh: %v\n%s", err, out)
		}

		for _, d := range []string{pluginSrc, cfgPlugin, dataPlugin} {
			if _, err := os.Stat(filepath.Join(d, "_evo")); err == nil {
				t.Errorf("_evo written into plugin directory %s", d)
			}
		}
		wantSite := filepath.Join(home, ".local", "share", "zsh", "site-functions", "_evo")
		if _, err := os.Stat(wantSite); err != nil {
			t.Errorf("expected _evo in %s: %v\n%s", wantSite, err, out)
		}
	})

	for _, relLink := range []bool{false, true} {
		mode := "abs-symlink"
		if relLink {
			mode = "rel-symlink"
		}
		t.Run("zfunc-"+mode+"-to-plugin", func(t *testing.T) {
			home := filepath.Join(tmp, "home-"+mode)
			pluginSrc := filepath.Join(home, ".zsh", "plugins", "zsh-completions", "src")
			if err := os.MkdirAll(pluginSrc, 0o755); err != nil {
				t.Fatal(err)
			}
			sentinel := filepath.Join(pluginSrc, "_rg")
			writeFile(t, sentinel, "#compdef rg\n", 0o644)

			zfuncLink := filepath.Join(home, ".zfunc")
			linkTarget := pluginSrc
			if relLink {
				linkTarget = filepath.Join(".zsh", "plugins", "zsh-completions", "src")
			}
			if err := os.Symlink(linkTarget, zfuncLink); err != nil {
				t.Fatal(err)
			}

			shims, testPath := cleanToolPath(t)
			zshShim := filepath.Join(shims, "zsh")
			writeFile(t, zshShim, "#!/bin/sh\nprintf '%s\\n' \"$HOME/.zfunc\"\n", 0o755)

			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=" + zshShim,
				"XDG_DATA_DIRS=" + emptyShare,
				"INSTALL_DIR=" + filepath.Join(tmp, "bin-"+mode),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			outBytes, err := cmd.CombinedOutput()
			out := string(outBytes)
			if err != nil {
				t.Fatalf("install.sh: %v\n%s", err, out)
			}

			if _, err := os.Stat(filepath.Join(pluginSrc, "_evo")); err == nil {
				t.Errorf("_evo written into symlinked plugin directory %s\n%s", pluginSrc, out)
			}
			entries, err := os.ReadDir(pluginSrc)
			if err != nil || len(entries) != 1 || entries[0].Name() != "_rg" {
				t.Errorf("plugin directory modified: entries=%v, err=%v", entries, err)
			}
			wantSite := filepath.Join(home, ".local", "share", "zsh", "site-functions", "_evo")
			if _, err := os.Stat(wantSite); err != nil {
				t.Errorf("expected _evo in %s: %v\n%s", wantSite, err, out)
			}
			gotRep := reportedCompletions(out)
			if len(gotRep) != 1 || gotRep[wantSite] != "zsh" {
				t.Errorf("reported completions = %v, want only %s=zsh\n%s", gotRep, wantSite, out)
			}
		})
	}

	for _, tc := range []struct {
		name         string
		customXDG    bool
		withPluginEv bool
		setupLink    func(t *testing.T, home, xdgData, pluginSrc string) string
	}{
		{
			name:         "fallback-site-functions-abs-symlink-to-plugin",
			withPluginEv: true,
			setupLink: func(t *testing.T, home, _, pluginSrc string) string {
				parent := filepath.Join(home, ".local", "share", "zsh")
				if err := os.MkdirAll(parent, 0o755); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(parent, "site-functions")
				if err := os.Symlink(pluginSrc, link); err != nil {
					t.Fatal(err)
				}
				return link
			},
		},
		{
			name:         "fallback-xdg-data-home-site-functions-symlink-to-plugin",
			customXDG:    true,
			withPluginEv: true,
			setupLink: func(t *testing.T, _, xdgData, pluginSrc string) string {
				parent := filepath.Join(xdgData, "zsh")
				if err := os.MkdirAll(parent, 0o755); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(parent, "site-functions")
				if err := os.Symlink(pluginSrc, link); err != nil {
					t.Fatal(err)
				}
				return link
			},
		},
		{
			name:         "fallback-site-functions-rel-symlink-to-plugin",
			withPluginEv: true,
			setupLink: func(t *testing.T, home, _, _ string) string {
				parent := filepath.Join(home, ".local", "share", "zsh")
				if err := os.MkdirAll(parent, 0o755); err != nil {
					t.Fatal(err)
				}
				link := filepath.Join(parent, "site-functions")
				relTarget := filepath.Join("..", "..", "..", ".zsh", "plugins", "zsh-completions", "src")
				if err := os.Symlink(relTarget, link); err != nil {
					t.Fatal(err)
				}
				return link
			},
		},
		{
			name: "fallback-parent-zsh-dir-symlink-to-plugin",
			setupLink: func(t *testing.T, home, _, _ string) string {
				shareDir := filepath.Join(home, ".local", "share")
				if err := os.MkdirAll(shareDir, 0o755); err != nil {
					t.Fatal(err)
				}
				pluginRoot := filepath.Join(home, ".zsh", "plugins", "zsh-completions")
				if err := os.Symlink(pluginRoot, filepath.Join(shareDir, "zsh")); err != nil {
					t.Fatal(err)
				}
				return filepath.Join(shareDir, "zsh", "site-functions")
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(tmp, "home-"+tc.name)
			var xdgData string
			if tc.customXDG {
				xdgData = filepath.Join(tmp, "xdg-data-"+tc.name)
			}
			pluginSrc := filepath.Join(home, ".zsh", "plugins", "zsh-completions", "src")
			if err := os.MkdirAll(pluginSrc, 0o755); err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(pluginSrc, "_rg"), "#compdef rg\n", 0o644)
			pluginEvoPath := filepath.Join(pluginSrc, "_evo")
			var wantPluginEvoSum [32]byte
			if tc.withPluginEv {
				// Even if the plugin ships an _evo identical to evo completion zsh,
				// neither install nor --uninstall may overwrite or delete it.
				pluginEvoContent := fakeEvoCompletion("zsh")
				writeFile(t, pluginEvoPath, pluginEvoContent, 0o644)
				wantPluginEvoSum = sha256.Sum256([]byte(pluginEvoContent))
			}
			rc := filepath.Join(home, ".zshrc")
			writeFile(t, rc, "# untouched\n", 0o644)
			siteCandidate := tc.setupLink(t, home, xdgData, pluginSrc)

			shims, testPath := cleanToolPath(t)
			zshShim := filepath.Join(shims, "zsh")
			writeFile(t, zshShim, "#!/bin/sh\nprintf '%s\\n' \""+siteCandidate+"\"\n", 0o755)

			run := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
				cmd.Args = append(cmd.Args, args...)
				cmd.Env = []string{
					"HOME=" + home,
					"SHELL=" + zshShim,
					"XDG_DATA_HOME=" + xdgData,
					"XDG_DATA_DIRS=" + emptyShare,
					"INSTALL_DIR=" + filepath.Join(tmp, "bin-"+tc.name),
					"CLOUDRU_VM_VERSION=v9.9.9",
					"CLOUDRU_VM_BASE_URL=file://" + rel,
					"PATH=" + testPath,
				}
				outBytes, err := cmd.CombinedOutput()
				if err != nil {
					t.Fatalf("install.sh %v: %v\n%s", args, err, outBytes)
				}
				return string(outBytes)
			}

			out := run()
			if tc.withPluginEv {
				gotBytes, err := os.ReadFile(pluginEvoPath)
				if err != nil {
					t.Fatalf("plugin _evo missing after install: %v", err)
				}
				if sha256.Sum256(gotBytes) != wantPluginEvoSum {
					t.Errorf("plugin _evo sha256 changed after install")
				}
			} else if _, err := os.Stat(pluginEvoPath); err == nil {
				t.Errorf("_evo written into plugin directory %s\n%s", pluginSrc, out)
			}
			if _, err := os.Stat(filepath.Join(home, ".zsh", "plugins", "zsh-completions", "site-functions")); err == nil {
				t.Errorf("created site-functions inside plugin directory\n%s", out)
			}
			if len(reportedCompletions(out)) != 0 {
				t.Errorf("falsely reported installed completion: %v\n%s", reportedCompletions(out), out)
			}
			if !strings.Contains(out, "автодополнение zsh не установлено") {
				t.Errorf("missing honest failure notice in output:\n%s", out)
			}
			if gotRC, err := os.ReadFile(rc); err != nil || string(gotRC) != "# untouched\n" {
				t.Errorf(".zshrc modified when fallback points into plugin: %q, %v", gotRC, err)
			}

			unOut := run("--uninstall")
			if tc.withPluginEv {
				gotBytes, err := os.ReadFile(pluginEvoPath)
				if err != nil {
					t.Fatalf("plugin _evo deleted on --uninstall: %v\n%s", err, unOut)
				}
				if sha256.Sum256(gotBytes) != wantPluginEvoSum {
					t.Errorf("plugin _evo sha256 changed after --uninstall")
				}
			}
			if strings.Contains(unOut, pluginEvoPath) || strings.Contains(unOut, siteCandidate) {
				t.Errorf("--uninstall mentioned plugin/symlink completion path:\n%s", unOut)
			}
		})
	}
}

// XDG_STATE_HOME cleanup neither follows symlinks at $XDG_STATE_HOME or
// $XDG_STATE_HOME/evo nor removes a pre-existing root $XDG_STATE_HOME directory.
func TestInstallSh_XDGStateHomeSafety(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}

	shims, testPath := cleanToolPath(t)
	writeFile(t, filepath.Join(shims, "fish"), "#!/bin/sh\nexit 0\n", 0o755)

	t.Run("symlink-state-subdir-preserves-foreign-manifest", func(t *testing.T) {
		home := filepath.Join(tmp, "home-sym-sub")
		xdgState := filepath.Join(tmp, "xdg-state-sym-sub")
		if err := os.MkdirAll(xdgState, 0o755); err != nil {
			t.Fatal(err)
		}
		foreignDir := filepath.Join(tmp, "foreign-evo-state")
		foreignManifest := filepath.Join(foreignDir, "completions.sha256")
		foreignBody := "0123456789abcdef /foreign/completion\n"
		writeFile(t, foreignManifest, foreignBody, 0o600)
		wantSum := sha256.Sum256([]byte(foreignBody))

		stateLink := filepath.Join(xdgState, "evo")
		if err := os.Symlink(foreignDir, stateLink); err != nil {
			t.Fatal(err)
		}

		run := func(args ...string) {
			t.Helper()
			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=/bin/sh",
				"XDG_STATE_HOME=" + xdgState,
				"XDG_DATA_DIRS=" + emptyShare,
				"INSTALL_DIR=" + filepath.Join(tmp, "bin-sym-sub"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install.sh %v: %v\n%s", args, err, out)
			}
		}

		run()
		if got, err := os.ReadFile(foreignManifest); err != nil || sha256.Sum256(got) != wantSum {
			t.Fatalf("install modified foreign manifest via symlink: %q, %v", got, err)
		}
		run("--uninstall")
		if got, err := os.ReadFile(foreignManifest); err != nil || sha256.Sum256(got) != wantSum {
			t.Fatalf("--uninstall removed or modified foreign manifest via symlink: %q, %v", got, err)
		}
		if fi, err := os.Lstat(stateLink); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("$XDG_STATE_HOME/evo symlink altered: fi=%v, err=%v", fi, err)
		}
	})

	t.Run("symlink-xdg-state-home-root-preserves-foreign-manifest", func(t *testing.T) {
		home := filepath.Join(tmp, "home-sym-root")
		realRoot := filepath.Join(tmp, "real-state-root")
		foreignManifest := filepath.Join(realRoot, "evo", "completions.sha256")
		foreignBody := "fedcba9876543210 /foreign/root/completion\n"
		writeFile(t, foreignManifest, foreignBody, 0o600)
		wantSum := sha256.Sum256([]byte(foreignBody))

		xdgStateLink := filepath.Join(tmp, "xdg-state-root-link")
		if err := os.Symlink(realRoot, xdgStateLink); err != nil {
			t.Fatal(err)
		}

		run := func(args ...string) {
			t.Helper()
			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=/bin/sh",
				"XDG_STATE_HOME=" + xdgStateLink,
				"XDG_DATA_DIRS=" + emptyShare,
				"INSTALL_DIR=" + filepath.Join(tmp, "bin-sym-root"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install.sh %v: %v\n%s", args, err, out)
			}
		}

		run()
		run("--uninstall")
		if got, err := os.ReadFile(foreignManifest); err != nil || sha256.Sum256(got) != wantSum {
			t.Fatalf("foreign manifest under symlinked XDG_STATE_HOME altered: %q, %v", got, err)
		}
	})

	t.Run("pre-existing-empty-xdg-state-home-preserved", func(t *testing.T) {
		home := filepath.Join(tmp, "home-empty-state")
		xdgState := filepath.Join(tmp, "xdg-state-preexisting-empty")
		if err := os.MkdirAll(xdgState, 0o755); err != nil {
			t.Fatal(err)
		}

		run := func(args ...string) {
			t.Helper()
			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Args = append(cmd.Args, args...)
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=/bin/sh",
				"XDG_STATE_HOME=" + xdgState,
				"XDG_DATA_DIRS=" + emptyShare,
				"INSTALL_DIR=" + filepath.Join(tmp, "bin-empty-state"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("install.sh %v: %v\n%s", args, err, out)
			}
		}

		// Standalone --uninstall on already-empty XDG_STATE_HOME keeps XDG_STATE_HOME.
		run("--uninstall")
		if fi, err := os.Stat(xdgState); err != nil || !fi.IsDir() {
			t.Fatalf("standalone --uninstall removed pre-existing empty XDG_STATE_HOME: %v", err)
		}

		// Full install -> --uninstall removes $XDG_STATE_HOME/evo but keeps $XDG_STATE_HOME.
		run()
		if _, err := os.Stat(filepath.Join(xdgState, "evo", "completions.sha256")); err != nil {
			t.Fatalf("expected manifest during install: %v", err)
		}
		run("--uninstall")
		if _, err := os.Stat(filepath.Join(xdgState, "evo")); err == nil {
			t.Errorf("--uninstall left empty $XDG_STATE_HOME/evo directory")
		}
		if fi, err := os.Stat(xdgState); err != nil || !fi.IsDir() {
			t.Fatalf("install -> --uninstall removed pre-existing XDG_STATE_HOME: %v", err)
		}
	})
}

// Named pipes (FIFOs) at legacy temporary paths such as _evo.new or at the
// completion target _evo itself never block install.sh or --uninstall waiting
// for a reader.
func TestInstallSh_NamedPipeDoesNotBlock(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl", "mkfifo")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}

	shims, testPath := cleanToolPath(t)
	zshShim := filepath.Join(shims, "zsh")
	writeFile(t, zshShim, "#!/bin/sh\nexit 0\n", 0o755)

	makeFIFO := func(t *testing.T, p string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if out, err := exec.Command("mkfifo", p).CombinedOutput(); err != nil {
			t.Fatalf("mkfifo %s: %v\n%s", p, err, out)
		}
		fi, err := os.Lstat(p)
		if err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			t.Fatalf("%s is not a named pipe: mode=%v, err=%v", p, fi, err)
		}
	}

	runBounded := func(t *testing.T, home, binDir string, args ...string) string {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "sh", filepath.Join("..", "..", "install.sh"))
		cmd.Args = append(cmd.Args, args...)
		configureBoundedCommand(cmd)
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=" + zshShim,
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + binDir,
			"CLOUDRU_VM_VERSION=v9.9.9",
			"CLOUDRU_VM_BASE_URL=file://" + rel,
			"PATH=" + testPath,
		}
		out, err := cmd.CombinedOutput()
		if ctx.Err() == context.DeadlineExceeded {
			t.Fatalf("install.sh %v timed out (blocked on FIFO)\n%s", args, out)
		}
		if err != nil {
			t.Fatalf("install.sh %v: %v\n%s", args, err, out)
		}
		return string(out)
	}

	t.Run("bounded-runner-kills-blocked-fifo-process-group", func(t *testing.T) {
		fifoBlock := filepath.Join(tmp, "blocked-group.fifo")
		makeFIFO(t, fifoBlock)

		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		defer cancel()
		// Nested child sh opens the FIFO for writing while holding stdout/stderr open;
		// without Setpgid + group SIGKILL + WaitDelay, CombinedOutput blocks forever.
		cmd := exec.CommandContext(ctx, "sh", "-c", `sh -c 'exec >"$1"' _ "$1"`, "outer", fifoBlock)
		configureBoundedCommand(cmd)
		_, _ = cmd.CombinedOutput()
		if ctx.Err() != context.DeadlineExceeded {
			t.Fatalf("expected DeadlineExceeded on blocked FIFO writer, got %v", ctx.Err())
		}
		if cmd.Process != nil && processGroupAlive(cmd.Process.Pid) {
			t.Fatalf("process group %d still has live children after cancellation", cmd.Process.Pid)
		}
	})

	t.Run("fifo-at-dot-new", func(t *testing.T) {
		home := filepath.Join(tmp, "home-fifo-new")
		siteDir := filepath.Join(home, ".local", "share", "zsh", "site-functions")
		fifoNew := filepath.Join(siteDir, "_evo.new")
		makeFIFO(t, fifoNew)

		out := runBounded(t, home, filepath.Join(tmp, "bin-fifo-new"))
		target := filepath.Join(siteDir, "_evo")
		got, err := os.ReadFile(target)
		if err != nil || string(got) != fakeEvoCompletion("zsh") {
			t.Errorf("_evo after install with _evo.new FIFO: %q, %v\n%s", got, err, out)
		}
		if fi, err := os.Lstat(fifoNew); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			t.Errorf("_evo.new FIFO altered: fi=%v, err=%v", fi, err)
		}
		entries, err := os.ReadDir(siteDir)
		if err != nil {
			t.Fatal(err)
		}
		for _, e := range entries {
			if strings.HasPrefix(e.Name(), ".evo.comp.") {
				t.Errorf("leftover mktemp file in %s: %s", siteDir, e.Name())
			}
		}
	})

	t.Run("fifo-at-target", func(t *testing.T) {
		home := filepath.Join(tmp, "home-fifo-target")
		siteDir := filepath.Join(home, ".local", "share", "zsh", "site-functions")
		fifoTarget := filepath.Join(siteDir, "_evo")
		makeFIFO(t, fifoTarget)
		rc := filepath.Join(home, ".zshrc")
		writeFile(t, rc, "# untouched\n", 0o644)

		binDir := filepath.Join(tmp, "bin-fifo-target")
		out := runBounded(t, home, binDir)
		if len(reportedCompletions(out)) != 0 {
			t.Errorf("falsely reported installed completion when _evo is a FIFO:\n%s", out)
		}
		if fi, err := os.Lstat(fifoTarget); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			t.Errorf("_evo FIFO replaced or removed on install: fi=%v, err=%v", fi, err)
		}
		if gotRC, err := os.ReadFile(rc); err != nil || string(gotRC) != "# untouched\n" {
			t.Errorf(".zshrc modified when _evo is a FIFO: %q, %v", gotRC, err)
		}

		runBounded(t, home, binDir, "--uninstall")
		if fi, err := os.Lstat(fifoTarget); err != nil || fi.Mode()&os.ModeNamedPipe == 0 {
			t.Errorf("_evo FIFO removed on --uninstall: fi=%v, err=%v", fi, err)
		}
	})
}

// Completion installation reports success and edits ~/.zshrc only when a
// regular file is confirmed written at the target path; an existing directory
// at _evo or a failed completion write leaves ~/.zshrc untouched.
func TestInstallSh_HonestCompletionFailureWithoutZshrcEdit(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()

	shims, testPath := cleanToolPath(t)
	zshShim := filepath.Join(shims, "zsh")
	writeFile(t, zshShim, "#!/bin/sh\nexit 0\n", 0o755)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}

	t.Run("target-is-directory", func(t *testing.T) {
		rel := filepath.Join(tmp, "rel-dir")
		fakeRelease(t, rel)
		home := filepath.Join(tmp, "home-dir")
		evoDir := filepath.Join(home, ".local", "share", "zsh", "site-functions", "_evo")
		if err := os.MkdirAll(evoDir, 0o755); err != nil {
			t.Fatal(err)
		}
		rc := filepath.Join(home, ".zshrc")
		rcBefore := "# user zshrc\n"
		writeFile(t, rc, rcBefore, 0o644)

		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=" + zshShim,
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin-dir"),
			"CLOUDRU_VM_VERSION=v9.9.9",
			"CLOUDRU_VM_BASE_URL=file://" + rel,
			"PATH=" + testPath,
		}
		outBytes, err := cmd.CombinedOutput()
		out := string(outBytes)
		if err != nil {
			t.Fatalf("install.sh: %v\n%s", err, out)
		}
		if len(reportedCompletions(out)) != 0 {
			t.Errorf("falsely reported installed completion when _evo is a directory:\n%s", out)
		}
		if !strings.Contains(out, "автодополнение zsh не установлено") {
			t.Errorf("missing failure notice in output:\n%s", out)
		}
		if entries, err := os.ReadDir(evoDir); err != nil || len(entries) != 0 {
			t.Errorf("unexpected entries left inside directory %s: %v (%v)", evoDir, entries, err)
		}
		if got, err := os.ReadFile(rc); err != nil || string(got) != rcBefore {
			t.Errorf(".zshrc modified despite failed _evo write: got %q, want %q", got, rcBefore)
		}
	})

	t.Run("completion-command-fails", func(t *testing.T) {
		rel := filepath.Join(tmp, "rel-fail")
		failingEvo := "#!/bin/sh\ncase \"$1\" in\ncompletion) echo 'boom' >&2; exit 1 ;;\nversion) echo 'evo 9.9.9' ;;\nesac\n"
		fakeReleaseWithScript(t, rel, failingEvo)
		home := filepath.Join(tmp, "home-fail")
		rc := filepath.Join(home, ".zshrc")
		rcBefore := "# user zshrc\n"
		writeFile(t, rc, rcBefore, 0o644)

		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=" + zshShim,
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin-fail"),
			"CLOUDRU_VM_VERSION=v9.9.9",
			"CLOUDRU_VM_BASE_URL=file://" + rel,
			"PATH=" + testPath,
		}
		outBytes, err := cmd.CombinedOutput()
		out := string(outBytes)
		if err != nil {
			t.Fatalf("install.sh: %v\n%s", err, out)
		}
		if len(reportedCompletions(out)) != 0 {
			t.Errorf("falsely reported installed completion on command failure:\n%s", out)
		}
		if !strings.Contains(out, "автодополнение zsh не установлено") {
			t.Errorf("missing failure notice in output:\n%s", out)
		}
		if got, err := os.ReadFile(rc); err != nil || string(got) != rcBefore {
			t.Errorf(".zshrc modified despite failed _evo write: got %q, want %q", got, rcBefore)
		}
		siteDir := filepath.Join(home, ".local", "share", "zsh", "site-functions")
		if entries, err := os.ReadDir(siteDir); err == nil && len(entries) != 0 {
			t.Errorf("leftover files in %s after failed completion command: %v", siteDir, entries)
		}
	})
}

// ~/.nix-profile/share/bash-completion/bash_completion is detected both when
// XDG_DATA_DIRS is empty and when XDG_DATA_DIRS points to a custom directory
// without /usr/share.
func TestInstallSh_BashCompletionInNixProfile(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl", "bash")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)

	shims, testPath := cleanToolPath(t)
	bashBin, err := exec.LookPath("bash")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(bashBin, filepath.Join(shims, "bash")); err != nil {
		t.Fatal(err)
	}

	customXDG := filepath.Join(tmp, "custom-xdg-share")
	if err := os.MkdirAll(customXDG, 0o755); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		name string
		xdg  string
	}{
		{name: "empty-xdg-data-dirs", xdg: ""},
		{name: "custom-xdg-data-dirs-without-usr-share", xdg: customXDG},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(tmp, tc.name+"-home")
			writeFile(t, filepath.Join(home, ".nix-profile", "share", "bash-completion", "bash_completion"), "# nix bash-completion\n", 0o644)

			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=/bin/sh",
				"XDG_DATA_DIRS=" + tc.xdg,
				"INSTALL_DIR=" + filepath.Join(tmp, tc.name+"-bin"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Fatalf("install.sh: %v\n%s", err, out)
			}
			bashComp := filepath.Join(home, ".local", "share", "bash-completion", "completions", "evo")
			if _, err := os.Stat(bashComp); err != nil {
				t.Errorf("bash completion missing at %s with XDG_DATA_DIRS=%q: %v\n%s", bashComp, tc.xdg, err, out)
			}
		})
	}
}

// Manual zsh instructions are printed both when ~/.zshrc is a symlink and
// ~/.zfunc is already in $fpath, and when XDG_DATA_HOME contains literal '$'
// and single quotes; evaluating the printed fpath expression resolves the
// exact directory holding _evo without variable re-expansion.
func TestInstallSh_ManualZshLinesZfuncAndDollarPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}

	evalPrintedFpathFirst := func(t *testing.T, out, home string) string {
		t.Helper()
		var fpathLine string
		for _, line := range strings.Split(out, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "fpath=(") && strings.HasSuffix(trimmed, " $fpath)") {
				fpathLine = trimmed
				break
			}
		}
		if fpathLine == "" {
			t.Fatalf("no manual fpath=(... $fpath) line printed:\n%s", out)
		}
		if !strings.Contains(out, "compdef _evo evo") {
			t.Fatalf("no manual compdef line printed:\n%s", out)
		}
		expr := strings.TrimSuffix(strings.TrimPrefix(fpathLine, "fpath=("), " $fpath)")
		probe := exec.Command("sh", "-c", "printf '%s' "+expr)
		probe.Env = []string{
			"HOME=" + home,
			"DOLLAR=WRONG_EXPANDED",
		}
		got, err := probe.Output()
		if err != nil {
			t.Fatalf("evaluating fpath expr %s failed: %v", expr, err)
		}
		return string(got)
	}

	t.Run("symlink-zshrc-with-zfunc", func(t *testing.T) {
		home := filepath.Join(tmp, "zfunc-home")
		zfunc := filepath.Join(home, ".zfunc")
		if err := os.MkdirAll(zfunc, 0o755); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(tmp, "zfunc-dotfiles", "zshrc")
		writeFile(t, target, "# dotfiles\n", 0o644)
		rc := filepath.Join(home, ".zshrc")
		if err := os.Symlink(target, rc); err != nil {
			t.Fatal(err)
		}

		shims, testPath := cleanToolPath(t)
		zshShim := filepath.Join(shims, "zsh")
		writeFile(t, zshShim, "#!/bin/sh\necho \"$HOME/.zfunc\"\n", 0o755)

		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
		cmd.Env = []string{
			"HOME=" + home,
			"SHELL=" + zshShim,
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "zfunc-bin"),
			"CLOUDRU_VM_VERSION=v9.9.9",
			"CLOUDRU_VM_BASE_URL=file://" + rel,
			"PATH=" + testPath,
		}
		outBytes, err := cmd.CombinedOutput()
		out := string(outBytes)
		if err != nil {
			t.Fatalf("install.sh: %v\n%s", err, out)
		}

		gotDir := evalPrintedFpathFirst(t, out, home)
		if gotDir != zfunc {
			t.Errorf("manual fpath dir = %q, want %q", gotDir, zfunc)
		}
		if _, err := os.Stat(filepath.Join(gotDir, "_evo")); err != nil {
			t.Errorf("_evo missing at resolved manual fpath dir %s: %v", gotDir, err)
		}
		if gotTarget, _ := os.ReadFile(target); string(gotTarget) != "# dotfiles\n" {
			t.Errorf("symlink target modified: %q", gotTarget)
		}
	})

	for _, sub := range []struct {
		name   string
		inHome bool
	}{
		{name: "dollar-under-home", inHome: true},
		{name: "dollar-outside-home", inHome: false},
	} {
		t.Run(sub.name, func(t *testing.T) {
			home := filepath.Join(tmp, sub.name+"-home")
			if err := os.MkdirAll(home, 0o755); err != nil {
				t.Fatal(err)
			}
			var xdgData string
			if sub.inHome {
				xdgData = filepath.Join(home, "dir$DOLLAR's", "share")
			} else {
				xdgData = filepath.Join(tmp, sub.name+"-ext$DOLLAR's", "share")
			}
			target := filepath.Join(tmp, sub.name+"-dotfiles", "zshrc")
			writeFile(t, target, "# dotfiles\n", 0o644)
			rc := filepath.Join(home, ".zshrc")
			if err := os.Symlink(target, rc); err != nil {
				t.Fatal(err)
			}

			shims, testPath := cleanToolPath(t)
			zshShim := filepath.Join(shims, "zsh")
			writeFile(t, zshShim, "#!/bin/sh\nexit 0\n", 0o755)

			cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
			cmd.Env = []string{
				"HOME=" + home,
				"SHELL=" + zshShim,
				"XDG_DATA_HOME=" + xdgData,
				"XDG_DATA_DIRS=" + emptyShare,
				"DOLLAR=WRONG_AT_INSTALL",
				"INSTALL_DIR=" + filepath.Join(tmp, sub.name+"-bin"),
				"CLOUDRU_VM_VERSION=v9.9.9",
				"CLOUDRU_VM_BASE_URL=file://" + rel,
				"PATH=" + testPath,
			}
			outBytes, err := cmd.CombinedOutput()
			out := string(outBytes)
			if err != nil {
				t.Fatalf("install.sh: %v\n%s", err, out)
			}

			wantSite := filepath.Join(xdgData, "zsh", "site-functions")
			gotDir := evalPrintedFpathFirst(t, out, home)
			if gotDir != wantSite {
				t.Errorf("manual fpath dir = %q, want %q\noutput:\n%s", gotDir, wantSite, out)
			}
			if _, err := os.Stat(filepath.Join(gotDir, "_evo")); err != nil {
				t.Errorf("_evo missing at resolved manual fpath dir %s: %v", gotDir, err)
			}
		})
	}
}

// completion_files is evaluated at most once per installation; a regression
// that re-introduces a second call (such as piping completion_files to grep in
// zshrc_block) fails this test.
func TestInstallSh_CompletionFilesCalledOnce(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)

	home := filepath.Join(tmp, "home")
	if err := os.MkdirAll(home, 0o755); err != nil {
		t.Fatal(err)
	}
	share := filepath.Join(tmp, "share")
	writeFile(t, filepath.Join(share, "bash-completion", "bash_completion"), "# bash-completion\n", 0o644)

	zshCalls := filepath.Join(tmp, "zsh.calls")
	shims, testPath := cleanToolPath(t)
	writeFile(t, filepath.Join(shims, "fish"), "#!/bin/sh\nexit 0\n", 0o755)
	writeFile(t, filepath.Join(shims, "bash"), "#!/bin/sh\nexit 0\n", 0o755)
	zshShim := filepath.Join(shims, "zsh")
	writeFile(t, zshShim, "#!/bin/sh\nprintf '1\\n' >>\""+zshCalls+"\"\nexit 0\n", 0o755)

	cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
	cmd.Env = []string{
		"HOME=" + home,
		"SHELL=" + zshShim,
		"XDG_DATA_DIRS=" + share,
		"INSTALL_DIR=" + filepath.Join(tmp, "bin"),
		"CLOUDRU_VM_VERSION=v9.9.9",
		"CLOUDRU_VM_BASE_URL=file://" + rel,
		"PATH=" + testPath,
	}
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("install.sh: %v\n%s", err, out)
	}
	callsBytes, err := os.ReadFile(zshCalls)
	if err != nil {
		t.Fatalf("read zsh call log: %v", err)
	}
	if n := len(strings.Split(strings.TrimSpace(string(callsBytes)), "\n")); n != 1 {
		t.Errorf("completion_files invoked zsh %d times during install, want 1", n)
	}

	// Direct function-level check with negative control: wrapping completion_files
	// counts 1 call on real install.sh and >1 if zshrc_block calls completion_files again.
	countCalls := func(src string) int {
		t.Helper()
		dir := t.TempDir()
		h := filepath.Join(dir, "h")
		if err := os.MkdirAll(h, 0o755); err != nil {
			t.Fatal(err)
		}
		lines := strings.Split(strings.TrimRight(src, "\n"), "\n")
		funcsPath := filepath.Join(dir, "funcs.sh")
		writeFile(t, funcsPath, strings.Join(lines[:len(lines)-1], "\n")+"\n", 0o644)
		fakeBin := filepath.Join(dir, "evo")
		writeFile(t, fakeBin, fakeEvo, 0o755)
		counter := filepath.Join(dir, "cf.calls")

		probe := exec.Command("sh", "-c", `
counter=$2
fake_bin=$3
. "$1"
orig_cf=$(cat <<'ENDCF'
`+extractShellFunc(t, src, "completion_files")+`
ENDCF
)
eval "$(printf '%s\n' "$orig_cf" | sed 's/^completion_files()/orig_completion_files()/')"
completion_files() {
	printf '1\n' >>"$counter"
	orig_completion_files
}
install_completions "$fake_bin"
`, "probe", funcsPath, counter, fakeBin)
		probe.Env = []string{
			"HOME=" + h,
			"SHELL=" + zshShim,
			"XDG_DATA_DIRS=" + share,
			"PATH=" + testPath,
		}
		if out, err := probe.CombinedOutput(); err != nil {
			t.Fatalf("install_completions probe: %v\n%s", err, out)
		}
		b, err := os.ReadFile(counter)
		if err != nil {
			t.Fatalf("read counter: %v", err)
		}
		return len(strings.Split(strings.TrimSpace(string(b)), "\n"))
	}

	realBytes, err := os.ReadFile(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	if n := countCalls(string(realBytes)); n != 1 {
		t.Errorf("completion_files called %d times in install_completions, want 1", n)
	}
	mutant := strings.Replace(string(realBytes), "zb_files=${1:-}", "if completion_files | grep -q .; then :; fi\n\tzb_files=${1:-}", 1)
	if mutant == string(realBytes) {
		t.Fatal("failed to construct mutant for negative control")
	}
	if n := countCalls(mutant); n <= 1 {
		t.Errorf("negative control did not catch second completion_files call (got %d)", n)
	}
}

func extractShellFunc(t *testing.T, src, name string) string {
	t.Helper()
	var out []string
	inFunc := false
	prefix := name + "() {"
	for _, line := range strings.Split(src, "\n") {
		if !inFunc && line == prefix {
			inFunc = true
		}
		if inFunc {
			out = append(out, line)
			if line == "}" {
				return strings.Join(out, "\n")
			}
		}
	}
	t.Fatalf("function %s not found in install.sh", name)
	return ""
}

func keys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}

// zshrc_unblock keeps a <rc>.evo-backup that is already there: the copy it
// makes before it rewrites rc goes to a name of its own, and only that copy
// is removed after a good write. An existing copy may be the only saved
// version of the person's settings, left by a failed run of install.sh or
// made by hand (Astra #2103: a second install and --uninstall overwrote it
// and then deleted it).
func TestInstallSh_ZshrcUnblockKeepsAnExistingBackup(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("install.sh is for Linux and macOS")
	}
	if _, err := exec.LookPath("sh"); err != nil {
		t.Skip("no sh here")
	}
	src, err := os.ReadFile(filepath.Join("..", "..", "install.sh"))
	if err != nil {
		t.Fatal(err)
	}
	// The functions of install.sh without its last line, the call of main.
	lines := strings.Split(strings.TrimRight(string(src), "\n"), "\n")
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "functions.sh"), strings.Join(lines[:len(lines)-1], "\n")+"\n", 0o644)
	rc := filepath.Join(dir, "sample.zshrc")
	saved := "# unique saved settings\n"
	writeFile(t, rc+".evo-backup", saved, 0o600)
	cmd := exec.Command("sh", "-c", `. "$1/functions.sh"
printf '# current\n%s\nold evo block\n%s\n' "$ZSHRC_BEGIN" "$ZSHRC_END" >"$2"
zshrc_unblock "$2"`, "probe", dir, rc)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("zshrc_unblock: %v\n%s", err, out)
	}
	if got, err := os.ReadFile(rc + ".evo-backup"); err != nil || string(got) != saved {
		t.Errorf("the existing backup is %q, %v; want it kept as it was", got, err)
	}
	if got, _ := os.ReadFile(rc); string(got) != "# current\n" {
		t.Errorf("rc after unblock: %q, want the block removed", got)
	}
	left, _ := filepath.Glob(rc + ".evo-backup?*")
	if len(left) != 0 {
		t.Errorf("unblock left its own copy after a good write: %v", left)
	}
}
