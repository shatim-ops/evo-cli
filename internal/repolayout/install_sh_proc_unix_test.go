// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package repolayout

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func configureBoundedCommand(cmd *exec.Cmd) {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return nil
		}
		return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	}
	cmd.WaitDelay = time.Second
}

func processOrGroupAlive(pgid, childPid int) bool {
	if pgid > 0 && syscall.Kill(-pgid, 0) == nil {
		return true
	}
	if childPid > 0 && syscall.Kill(childPid, 0) == nil {
		return true
	}
	return false
}

func waitForProcessGroupDead(pgid, childPid int, timeout time.Duration) bool {
	if !processOrGroupAlive(pgid, childPid) {
		return true
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		if !processOrGroupAlive(pgid, childPid) {
			return true
		}
		select {
		case <-ctx.Done():
			return !processOrGroupAlive(pgid, childPid)
		case <-ticker.C:
		}
	}
}

func forceKillPID(pid int) {
	if pid > 0 {
		_ = syscall.Kill(pid, syscall.SIGKILL)
	}
}

// A legacy v1.6.0 _evo in ~/.docker/completions/_evo into which a user inserted
// or appended custom lines is preserved byte-for-byte on both install and
// --uninstall, whereas an unmodified v1.6.0 or v1.7+ _evo at that path is
// cleaned up.
func TestInstallSh_LegacyDockerV160UserModifiedPreserved(t *testing.T) {
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	rel := filepath.Join(tmp, "release")
	fakeRelease(t, rel)
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}

	v160Base := legacyV160ZshCompletion(t)
	const tailMark = "# don't run the completion function when being source-ed or eval-ed"
	idx := strings.Index(v160Base, tailMark)
	if idx < 0 {
		t.Fatalf("tail marker %q not found in v1.6.0 script", tailMark)
	}

	for _, tc := range []struct {
		name string
		body string
	}{
		{
			name: "user-line-inserted-before-tail",
			body: v160Base[:idx] + "# user custom completion tweak\n" + v160Base[idx:],
		},
		{
			name: "user-line-appended-at-end",
			body: v160Base + "# user custom completion tweak\n",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home := filepath.Join(tmp, "home-"+tc.name)
			shims, testPath := cleanToolPath(t)
			zshShim := filepath.Join(shims, "zsh")
			writeFile(t, zshShim, "#!/bin/sh\nprintf '%s\\n' \"$HOME/.docker/completions\"\n", 0o755)

			dockerEvo := filepath.Join(home, ".docker", "completions", "_evo")
			writeFile(t, dockerEvo, tc.body, 0o644)
			wantSum := sha256.Sum256([]byte(tc.body))

			run := func(args ...string) string {
				t.Helper()
				cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"))
				cmd.Args = append(cmd.Args, args...)
				cmd.Env = []string{
					"HOME=" + home,
					"SHELL=" + zshShim,
					"XDG_DATA_DIRS=" + emptyShare,
					"INSTALL_DIR=" + filepath.Join(tmp, "bin-"+tc.name),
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

			// Standalone --uninstall without installed binary preserves user-modified v1.6.0 _evo.
			unStandalone := run("--uninstall")
			got, err := os.ReadFile(dockerEvo)
			if err != nil {
				t.Fatalf("standalone --uninstall deleted user-modified %s:\n%s", dockerEvo, unStandalone)
			}
			if sha256.Sum256(got) != wantSum || string(got) != tc.body {
				t.Fatalf("standalone --uninstall modified %s", dockerEvo)
			}

			// Full install -> --uninstall also preserves user-modified v1.6.0 _evo byte-for-byte.
			run()
			unAfterInstall := run("--uninstall")
			got, err = os.ReadFile(dockerEvo)
			if err != nil {
				t.Fatalf("install -> --uninstall deleted user-modified %s:\n%s", dockerEvo, unAfterInstall)
			}
			if sha256.Sum256(got) != wantSum || string(got) != tc.body {
				t.Fatalf("install -> --uninstall modified %s", dockerEvo)
			}
			if strings.Contains(unAfterInstall, "Удалено: "+dockerEvo) {
				t.Errorf("--uninstall falsely reported deleting %s:\n%s", dockerEvo, unAfterInstall)
			}
		})
	}
}

// Literal backslashes in $HOME neither prevent standalone --uninstall from
// removing an unmodified v1.6.0 ~/.docker/completions/_evo (GNU sha256sum and
// Perl shasum prepend '\' when hashing a filename argument containing '\') nor
// cause user-modified v1.6.0 files to be deleted; sha256_of still rejects
// empty, missing, directory, and unreadable targets.
func TestInstallSh_BackslashInHomeAndSha256OfErrors(t *testing.T) {
	requireUnixTools(t, "sh", "tar", "curl")
	tmp := t.TempDir()
	emptyShare := filepath.Join(tmp, "empty-share")
	if err := os.MkdirAll(emptyShare, 0o755); err != nil {
		t.Fatal(err)
	}
	v160Base := legacyV160ZshCompletion(t)

	t.Run("backslash-home-clean-v160-removed-and-custom-kept", func(t *testing.T) {
		_, noShellsPath := cleanToolPath(t)

		cleanHome := filepath.Join(tmp, `user\home\n\tclean`)
		cleanDockerEvo := filepath.Join(cleanHome, ".docker", "completions", "_evo")
		cleanForeign := filepath.Join(cleanHome, ".docker", "completions", "_docker")
		writeFile(t, cleanDockerEvo, v160Base, 0o644)
		writeFile(t, cleanForeign, "#compdef docker\n", 0o644)

		cmd := exec.Command("sh", filepath.Join("..", "..", "install.sh"), "--uninstall")
		cmd.Env = []string{
			"HOME=" + cleanHome,
			"SHELL=/bin/sh",
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin-bs-clean"),
			"PATH=" + noShellsPath,
		}
		outBytes, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh --uninstall: %v\n%s", err, outBytes)
		}
		if _, err := os.Stat(cleanDockerEvo); err == nil {
			t.Errorf("--uninstall left unmodified v1.6.0 _evo under backslash HOME %s\n%s", cleanDockerEvo, outBytes)
		}
		if !strings.Contains(string(outBytes), "Удалено: "+cleanDockerEvo) {
			t.Errorf("--uninstall did not report removing %s:\n%s", cleanDockerEvo, outBytes)
		}
		if got, err := os.ReadFile(cleanForeign); err != nil || string(got) != "#compdef docker\n" {
			t.Errorf("foreign _docker touched: %q, %v", got, err)
		}

		// User-modified v1.6.0 _evo under backslash HOME survives byte-for-byte.
		customHome := filepath.Join(tmp, `user\home\n\tcustom`)
		customDockerEvo := filepath.Join(customHome, ".docker", "completions", "_evo")
		customBody := v160Base + "# user custom line\n"
		wantCustomSum := sha256.Sum256([]byte(customBody))
		writeFile(t, customDockerEvo, customBody, 0o644)

		cmdCustom := exec.Command("sh", filepath.Join("..", "..", "install.sh"), "--uninstall")
		cmdCustom.Env = []string{
			"HOME=" + customHome,
			"SHELL=/bin/sh",
			"XDG_DATA_DIRS=" + emptyShare,
			"INSTALL_DIR=" + filepath.Join(tmp, "bin-bs-custom"),
			"PATH=" + noShellsPath,
		}
		outCustom, err := cmdCustom.CombinedOutput()
		if err != nil {
			t.Fatalf("install.sh --uninstall (custom): %v\n%s", err, outCustom)
		}
		gotCustom, err := os.ReadFile(customDockerEvo)
		if err != nil || sha256.Sum256(gotCustom) != wantCustomSum || string(gotCustom) != customBody {
			t.Fatalf("user-modified v1.6.0 _evo altered under backslash HOME: err=%v\n%s", err, outCustom)
		}
	})

	t.Run("sha256-of-handles-backslash-path-and-rejects-empty-or-unreadable", func(t *testing.T) {
		funcs := installShFunctions(t, tmp)
		bsDir := filepath.Join(tmp, `dir\with\backslash and spaces`)
		validFile := filepath.Join(bsDir, "payload.txt")
		payload := "evo sha256 check\n"
		writeFile(t, validFile, payload, 0o644)
		sumBytes := sha256.Sum256([]byte(payload))
		wantHex := hex.EncodeToString(sumBytes[:])

		emptyFile := filepath.Join(bsDir, "empty.txt")
		writeFile(t, emptyFile, "", 0o644)
		missingFile := filepath.Join(bsDir, "missing.txt")

		probe := exec.Command("sh", "-c", `
. "$1"
got=$(sha256_of "$2")
[ "$got" = "$3" ] || { echo "got=$got want=$3" >&2; exit 1; }
if sha256_of "$4" >/dev/null 2>&1; then echo "empty file succeeded" >&2; exit 1; fi
if sha256_of "$5" >/dev/null 2>&1; then echo "missing file succeeded" >&2; exit 1; fi
if sha256_of "$6" >/dev/null 2>&1; then echo "directory succeeded" >&2; exit 1; fi
`, "probe", funcs, validFile, wantHex, emptyFile, missingFile, bsDir)
		if out, err := probe.CombinedOutput(); err != nil {
			t.Fatalf("sha256_of probe failed: %v\n%s", err, out)
		}

		if os.Geteuid() != 0 {
			unreadable := filepath.Join(bsDir, "unreadable.txt")
			writeFile(t, unreadable, "secret\n", 0o600)
			if err := os.Chmod(unreadable, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(unreadable, 0o600) })
			uProbe := exec.Command("sh", "-c", `. "$1"; if sha256_of "$2" >/dev/null 2>&1; then exit 1; fi`, "uprobe", funcs, unreadable)
			if out, err := uProbe.CombinedOutput(); err != nil {
				t.Fatalf("sha256_of accepted unreadable file: %v\n%s", err, out)
			}
		}
	})
}
