// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package repolayout

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

// fakeEvo answers what install.sh asks of the binary it installed.
const fakeEvo = `#!/bin/sh
case "$1" in
completion) echo "# evo completion for $2" ;;
version) echo "evo 9.9.9" ;;
esac
`

// fakeRelease writes a release v9.9.9 of this host's platform under dir:
// the archive with evo and cloudru-vm and its checksums.txt.
func fakeRelease(t *testing.T, dir string) {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, name := range []string{"evo", "cloudru-vm"} {
		if err := tw.WriteHeader(&tar.Header{Name: name, Mode: 0o755, Size: int64(len(fakeEvo))}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(fakeEvo)); err != nil {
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
			if err != nil || string(got) != "# evo completion for "+sh+"\n" {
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
	for _, tool := range []string{"sh", "tar", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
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
	writeFile(t, filepath.Join(shims, "zsh"), "#!/bin/sh\nsleep 0.05 2>/dev/null || true\necho \"$HOME/.zfunc\"\n", 0o755)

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
	for _, tool := range []string{"sh", "tar", "curl", "bash"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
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
	for _, tool := range []string{"sh", "tar", "curl"} {
		if _, err := exec.LookPath(tool); err != nil {
			t.Skipf("no %s here", tool)
		}
	}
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
			content: "# nix store config\n# >>> evo: автодополнение (install.sh; убрать: install.sh --uninstall; не трогать: EVO_ZSHRC=0) >>>\nfpath=(\"$HOME/.local/share/zsh/site-functions\" $fpath)\n# <<< evo <<<\n",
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
			if !strings.Contains(out, `fpath=("$HOME/.local/share/zsh/site-functions" $fpath)`) || !strings.Contains(out, "compdef _evo evo") {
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
