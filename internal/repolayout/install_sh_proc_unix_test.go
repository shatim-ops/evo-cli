// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package repolayout

import (
	"crypto/sha256"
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

func processGroupAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	return syscall.Kill(-pid, 0) == nil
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
