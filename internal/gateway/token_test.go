// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
)

func TestTokenSources(t *testing.T) {
	const ref = "EVO_MODULE_SAMPLE_TOKEN"
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(dir, ref)
	file := FileTokenSource{Dir: dir}
	env := EnvTokenSource{}
	put := func(s string) {
		t.Helper()
		if err := config.WriteFileAtomic(path, []byte(s), 0600); err != nil {
			t.Fatal(err)
		}
	}
	refused := func(src TokenSource, ref string) {
		t.Helper()
		v, err := src.Token(t.Context(), ref)
		if v != "" || err == nil || strings.Contains(err.Error(), "canary") {
			t.Fatal("unsafe credential refusal")
		}
	}
	for _, token := range []string{"canary-before", "canary-after"} {
		put(token + "\n")
		t.Setenv(ref, token)
		for _, src := range []TokenSource{file, env} {
			if v, err := src.Token(t.Context(), ref); err != nil || v != token {
				t.Fatal("missing or stale token")
			}
			for _, bad := range []string{"CLOUDRU_API_KEY", "EVOLUTION_KEY", "MCP_BEARER_TOKEN", "../" + ref, "EVO_MODULE__TOKEN", "none"} {
				t.Setenv(bad, "canary")
				refused(src, bad)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if v, err := src.Token(ctx, ref); err == nil || v != "" {
				t.Fatal("ignored cancellation")
			}
		}
	}
	if runtime.GOOS != "windows" {
		if err := os.Chmod(path, 0400); err != nil {
			t.Fatal(err)
		}
		if v, err := file.Token(t.Context(), ref); err != nil || v != "canary-after" {
			t.Fatal("read-only token refused")
		}
		for _, mode := range []os.FileMode{0440, 0604, 0644, 0700} {
			if err := os.Chmod(path, mode); err != nil {
				t.Fatal(err)
			}
			refused(file, ref)
		}
	}
	for _, s := range []string{"", "  ", "canary\r\nheader", "canary\n\r\n", "canary\x1b", "canary token", strings.Repeat("x", maxTokenBytes+1)} {
		put(s)
		refused(file, ref)
		t.Setenv(ref, s)
		refused(env, ref)
	}
	for _, delta := range []int{-1, 0, 1} {
		s := strings.Repeat("x", maxTokenBytes+delta)
		put(s)
		t.Setenv(ref, s)
		for _, src := range []TokenSource{file, env} {
			if v, err := src.Token(t.Context(), ref); (err == nil) != (delta <= 0) || delta <= 0 && v != s {
				t.Errorf("token size delta %d", delta)
			}
		}
	}
	put("canary")
	linkDir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, filepath.Join(linkDir, ref)); err != nil {
		var errno syscall.Errno
		if runtime.GOOS == "windows" && (errors.Is(err, os.ErrPermission) || (errors.As(err, &errno) && errno == 1314)) {
			t.Skipf("symlink privilege unavailable on Windows: %v", err)
		}
		t.Fatal(err)
	}
	refused(FileTokenSource{Dir: linkDir}, ref)
}
