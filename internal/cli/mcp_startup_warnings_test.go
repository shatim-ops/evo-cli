// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestMCPStartupWarnings(t *testing.T) {
	bin := filepath.Join(t.TempDir(), fakeEvoName())
	if out, err := exec.CommandContext(t.Context(), "go", "build", "-o", bin, "../../cmd/evo").CombinedOutput(); err != nil {
		t.Fatalf("build evo: %v\n%s", err, out)
	}
	setupAgent(t)
	t.Setenv("EVO_NO_UPDATE_CHECK", "1")
	t.Setenv("EVO_LANG", "en")
	const pathMarker = "legacy-project-path-marker"
	if err := os.Mkdir(pathMarker, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(pathMarker)
	if err := os.WriteFile(config.LegacyProjectFileName, []byte("project_id: "+allowedProject+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const foreignName = "startup-foreign-resource"
	const allowedName = "startup-allowed-resource"
	for name, project := range map[string]string{foreignName: otherProject, allowedName: allowedProject} {
		_, err := intent.Open(intent.Dir("."), intent.Intent{
			Tool: "disk_create", Name: name, ProjectID: project, StartedAt: time.Unix(1, 0), Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	abandonedFile := func(t *testing.T) string {
		t.Helper()
		in, err := intent.Open(intent.Dir("."), intent.Intent{Tool: "disk_create", ProjectID: otherProject, Counts: true})
		if err != nil {
			t.Fatal(err)
		}
		return filepath.Join(in.Dir, in.ID+".json")
	}

	run := func(t *testing.T, input string, args ...string) ([]byte, string) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, bin, args...)
		var stdout, stderr bytes.Buffer
		cmd.Stdin, cmd.Stdout, cmd.Stderr = strings.NewReader(input), &stdout, &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%v: %v\n%s", args, err, stderr.Bytes())
		}
		return stdout.Bytes(), stderr.String()
	}
	pending := []string{otherProject, foreignName, allowedName, "outcome is unknown"}
	markers := slices.Concat(pending, []string{pathMarker, config.LegacyProjectFileName})
	t.Run("cli", func(t *testing.T) {
		file := abandonedFile(t)
		_, stderr := run(t, "", "version")
		for _, marker := range markers {
			if !strings.Contains(stderr, marker) {
				t.Errorf("version stderr omitted %q: %s", marker, stderr)
			}
		}
		if _, err := os.Stat(file); !os.IsNotExist(err) {
			t.Errorf("version did not clean up the abandoned unsent record: %v", err)
		}
	})
	checkQuiet := func(t *testing.T, source, stderr string, markers []string) {
		t.Helper()
		var leaked []string
		for _, marker := range append(markers, "pending operation", "pending_operations") {
			if strings.Contains(stderr, marker) {
				leaked = append(leaked, marker)
			}
		}
		if len(leaked) > 0 {
			t.Errorf("%s stderr contains %q:\n%s", source, leaked, stderr)
		}
	}

	// Even a silent unrestricted scan would remove this abandoned unsent file.
	protectRecord := func(t *testing.T) {
		t.Helper()
		file := abandonedFile(t)
		before := fileBytes(t, file)
		t.Cleanup(func() {
			if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
				t.Errorf("startup changed a foreign unsent record: %v", err)
			}
		})
	}
	args := []string{"mcp", "--allow-project", allowedProject, "--toolsets", "vm"}
	for _, stdio := range []struct {
		name          string
		args, markers []string
	}{
		{"stdio", args, markers},
		{"stdio-unrestricted", []string{"mcp", "--toolsets", "vm"}, pending},
	} {
		t.Run(stdio.name, func(t *testing.T) {
			protectRecord(t)
			out, stderr := run(t, stdioInit, stdio.args...)
			var reply struct {
				ID     string
				Result struct{ ProtocolVersion string }
			}
			if err := json.Unmarshal(out, &reply); err != nil || reply.ID != "init" || reply.Result.ProtocolVersion == "" {
				t.Fatalf("initialize: %s, %v", out, err)
			}
			checkQuiet(t, "server startup", stderr, stdio.markers)
		})
	}
	t.Run("http", func(t *testing.T) {
		protectRecord(t)
		log, err := os.CreateTemp(t.TempDir(), "stderr")
		if err != nil {
			t.Fatal(err)
		}
		defer log.Close()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		cmd := exec.CommandContext(ctx, bin, append(args, "--http", "127.0.0.1:0", "--auth", "none")...)
		cmd.Stderr = log
		if err := cmd.Start(); err != nil {
			cancel()
			t.Fatal(err)
		}
		defer func() {
			cancel()
			_ = cmd.Wait()
		}()
		addr := startupHTTPAddr(t, ctx, log.Name())
		_, probe := run(t, "", "mcp", "healthcheck", "--url", "http://"+addr+"/healthz")
		checkQuiet(t, "mcp healthcheck", probe, markers)
		checkQuiet(t, "server startup", string(fileBytes(t, log.Name())), markers)
	})
}

// The server chooses a free loopback port and logs it once the listener opens.
func startupHTTPAddr(t *testing.T, ctx context.Context, log string) string {
	t.Helper()
	tick := time.NewTicker(10 * time.Millisecond)
	defer tick.Stop()
	for {
		stderr := string(fileBytes(t, log))
		if _, rest, ok := strings.Cut(stderr, `msg="MCP HTTP server listening" addr=`); ok {
			if addr, _, complete := strings.Cut(rest, " "); complete {
				return addr
			}
		}
		select {
		case <-ctx.Done():
			t.Fatalf("no HTTP listener: %v\n%s", ctx.Err(), stderr)
		case <-tick.C:
		}
	}
}
