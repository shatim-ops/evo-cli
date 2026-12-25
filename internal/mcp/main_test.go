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

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// TestMain runs the tests in English, as 'evo mcp' runs the server: tool
// results, the engine's log in them and errors are English for agents.
func TestMain(m *testing.M) {
	// ChildEnv strips test-only variables. A fake binary must never run m.Run,
	// even when the caller's budget would eventually kill the nested suite.
	if isFakeMCPKubeArg0(os.Args[0]) {
		runFakeKubeHelper()
		return
	}
	i18n.SetLang("en")
	code := m.Run()
	removeMCPFakeKubeBins()
	os.Exit(code)
}

func runFakeKubeHelper() {
	switch {
	case len(os.Args) == 2 && os.Args[1] == "-test.run=^$":
		fmt.Println("ready")
	case len(os.Args) >= 3 && os.Args[1] == "repo" && os.Args[2] == "add":
		fmt.Printf("repo progress: %s\n", strings.Join(os.Args[1:], " "))
		time.Sleep(60 * time.Second)
	default:
		os.Exit(2)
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
		// If dispatch regresses, the test runner selects no tests and cannot
		// accidentally satisfy the budget assertion by running the suite.
		warm := exec.Command(filepath.Join(dir, "helm"+ext), "-test.run=^$")
		warm.Env = config.KubeChildEnv()
		if out, err := warm.Output(); err != nil || strings.TrimSpace(string(out)) != "ready" {
			_ = os.RemoveAll(dir)
			mcpFakeKubeBins.err = fmt.Errorf("fake helm warmup failed: %v, output %q", err, out)
			return
		}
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

func isFakeMCPKubeArg0(arg0 string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(arg0)), ".exe")
	return name == "helm" || name == "kubectl"
}

func TestTestMain_IgnoresFakeKubeEnvWhenInvokedAsTestBinary(t *testing.T) {
	if os.Getenv("EVO_TEST_D10_CHILD") == "1" {
		fmt.Println("D10_MCP_CHILD_EXECUTED")
		return
	}
	for _, tc := range []struct {
		arg0 string
		want bool
	}{
		{"helm", true},
		{"kubectl", true},
		{filepath.Join("bin", "HELM.EXE"), true},
		{filepath.Join("bin", "kubectl.exe"), true},
		{filepath.Join("bin", "mcp.test"), false},
		{filepath.Join("bin", "mcp.test.exe"), false},
		{"cli.test", false},
		{"", false},
	} {
		if got := isFakeMCPKubeArg0(tc.arg0); got != tc.want {
			t.Errorf("isFakeMCPKubeArg0(%q) = %v, want %v", tc.arg0, got, tc.want)
		}
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestTestMain_IgnoresFakeKubeEnvWhenInvokedAsTestBinary$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"EVO_TEST_D10_CHILD=1",
		"EVO_TEST_FAKE_KUBE=1",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child mcp test binary failed when fake kube env was set: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "D10_MCP_CHILD_EXECUTED") || !strings.Contains(string(out), "--- PASS: TestTestMain_IgnoresFakeKubeEnvWhenInvokedAsTestBinary") {
		t.Fatalf("child mcp test binary did not execute requested -run test:\n%s", out)
	}
}
