// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// TestMain runs the tests in English, as 'evo mcp' runs the server: tool
// results, the engine's log in them and errors are English for agents.
func TestMain(m *testing.M) {
	if mode := os.Getenv("EVO_TEST_FAKE_KUBE"); mode != "" {
		runFakeKubeHelper(mode)
		return
	}
	i18n.SetLang("en")
	code := m.Run()
	removeMCPFakeKubeBins()
	os.Exit(code)
}

func runFakeKubeHelper(mode string) {
	if os.Getenv("KUBE_WARMUP") == "1" {
		os.Exit(0)
	}
	switch mode {
	case "repo-sleep":
		fmt.Printf("repo progress: %s\n", strings.Join(os.Args[1:], " "))
		time.Sleep(60 * time.Second)
	}
	os.Exit(0)
}

var mcpFakeKubeBins struct {
	once sync.Once
	dir  string
	err  error
}

func ensureMCPFakeKubeBinDir(t *testing.T) string {
	t.Helper()
	mcpFakeKubeBins.once.Do(func() {
		exe, err := os.Executable()
		if err != nil {
			mcpFakeKubeBins.err = err
			return
		}
		dir, err := os.MkdirTemp("", "evo-mcp-fake-kube-*")
		if err != nil {
			mcpFakeKubeBins.err = err
			return
		}
		ext := ""
		if runtime.GOOS == "windows" {
			ext = ".exe"
		}
		for _, name := range []string{"helm", "kubectl"} {
			dst := filepath.Join(dir, name+ext)
			if runtime.GOOS != "windows" {
				if err := os.Symlink(exe, dst); err != nil {
					_ = os.RemoveAll(dir)
					mcpFakeKubeBins.err = err
					return
				}
			} else if err := copyMCPExeFile(exe, dst); err != nil {
				_ = os.RemoveAll(dir)
				mcpFakeKubeBins.err = err
				return
			}
		}
		warm := exec.Command(filepath.Join(dir, "helm"+ext))
		warm.Env = append(os.Environ(), "EVO_TEST_FAKE_KUBE=warmup", "KUBE_WARMUP=1")
		_ = warm.Run()
		mcpFakeKubeBins.dir = dir
	})
	if mcpFakeKubeBins.err != nil {
		t.Fatal(mcpFakeKubeBins.err)
	}
	return mcpFakeKubeBins.dir
}

func removeMCPFakeKubeBins() {
	if mcpFakeKubeBins.dir != "" {
		_ = os.RemoveAll(mcpFakeKubeBins.dir)
	}
}

func copyMCPExeFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}
