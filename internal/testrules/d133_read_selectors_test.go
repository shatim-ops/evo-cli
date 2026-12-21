// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/cli"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

const (
	d133HTTPLogFile    = "http-log.txt"
	d133HTTPLogErrFile = "http-log-err.txt"
)

type d133Transport struct {
	mu       sync.Mutex
	log      io.Writer
	errPath  string
	writeErr error
}

func (f *d133Transport) WriteErr() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.writeErr
}

func (f *d133Transport) RoundTrip(req *http.Request) (*http.Response, error) {
	f.mu.Lock()
	if f.log != nil {
		if _, err := io.WriteString(f.log, req.Method+" "+req.URL.Host+req.URL.Path+"\n"); err != nil {
			if f.writeErr == nil {
				f.writeErr = err
			}
			if f.errPath != "" {
				_ = os.WriteFile(f.errPath, []byte(f.writeErr.Error()+"\n"), 0o600)
			}
			f.mu.Unlock()
			return nil, fmt.Errorf("d133 http log write: %w", err)
		}
	}
	f.mu.Unlock()

	p := req.URL.Path
	status := http.StatusOK
	body := ""
	switch {
	case req.Method == http.MethodPost && p == "/api/v1/auth/token":
		body = `{"access_token":"fixture","expires_in":3600}`
	case req.Method == http.MethodGet && p == "/api/v1/vms":
		body = `{"items":[{"id":"` + readCardID + `","name":"card-probe-name","state":"running"}],"total":1}`
	case req.Method == http.MethodGet && p == "/api/v1/vms/"+readCardID:
		body = `{"id":"` + readCardID + `","name":"card-probe-name","state":"running",` +
			`"interfaces":[{"id":"00000000-0000-4000-8000-000000000085","name":"nic-1","type":"regular","primary":true,"ip_address":"192.0.2.41"}],` +
			`"flavor":{"name":"card-probe-flavor","id":"` + readFlavorID + `","cpu":2,"ram":4}}`
	case req.Method == http.MethodGet && p == "/api/v1/interfaces":
		body = `[]`
	case req.Method == http.MethodGet && p == "/api/v1/images":
		body = `[{"id":"` + readCardID + `","name":"card-probe-name","display_name":"card-probe-display","description":"card-probe-description","type":"public","os":"linux","status":"created","created_time":"2026-01-21T11:23:52Z"}]`
	case req.Method == http.MethodGet && p == "/api/v1/images/"+readCardID:
		body = `{"id":"` + readCardID + `","name":"card-probe-name","display_name":"card-probe-display","description":"card-probe-description","type":"public","os":"linux","status":"created","created_time":"2026-01-21T11:23:52Z"}`
	case req.Method == http.MethodGet && p == "/api/v1/availability-zones":
		body = `[]`
	default:
		status = http.StatusNotFound
		body = `{"error":"not found"}`
	}
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    req,
	}, nil
}

func TestD133CLIHelper(t *testing.T) {
	if len(os.Args) >= 4 && os.Args[2] == "--" && os.Getenv("EVO_TEST_D133") == "1" {
		logFile, err := os.Create(d133HTTPLogFile)
		if err != nil {
			t.Fatal(err)
		}
		defer logFile.Close()
		var logWriter io.Writer = logFile
		if failPath := os.Getenv("EVO_TEST_D133_FAIL_LOG_PATH"); failPath != "" {
			logWriter = &failOnSubstringWriter{
				w:      logFile,
				substr: failPath,
				err:    errors.New("simulated http-log write failure"),
			}
		}
		httpretry.DefaultBase = &d133Transport{
			log:     logWriter,
			errPath: d133HTTPLogErrFile,
		}
		os.Args = append([]string{"evo"}, os.Args[3:]...)
		cli.Main("test", "", "")
	}
}

func readD133HTTPLog(dir string, tr *d133Transport) ([]string, error) {
	if tr != nil {
		if err := tr.WriteErr(); err != nil {
			return nil, fmt.Errorf("d133 http log write: %w", err)
		}
	}
	if rawErr, err := os.ReadFile(filepath.Join(dir, d133HTTPLogErrFile)); err == nil {
		msg := strings.TrimSpace(string(rawErr))
		if msg == "" {
			msg = "unknown log write error"
		}
		return nil, fmt.Errorf("d133 http log write: %s", msg)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("read %s: %w", d133HTTPLogErrFile, err)
	}
	rawLog, err := os.ReadFile(filepath.Join(dir, d133HTTPLogFile))
	if err != nil {
		return nil, fmt.Errorf("read %s: %w", d133HTTPLogFile, err)
	}
	var httpCalls []string
	for line := range strings.SplitSeq(strings.TrimSpace(string(rawLog)), "\n") {
		if line != "" {
			httpCalls = append(httpCalls, line)
		}
	}
	return httpCalls, nil
}

func execD133(t *testing.T, dir string, extraEnv []string, stdin string, args ...string) (exitCode int, stdout, stderr string, httpCalls []string, logErr error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestD133CLIHelper$", "--"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append([]string{
		"EVO_TEST_D133=1",
		"EVO_LANG=en",
		"EVO_NO_UPDATE_CHECK=1",
		"GORACE=atexit_sleep_ms=0",
		"HOME=" + dir,
		"CLOUDRU_CONFIG_DIR=" + filepath.Join(dir, "config"),
		"CLOUDRU_PROJECT_ID=" + readCardProjectID,
		"CLOUDRU_KEY_ID=test",
		"CLOUDRU_SECRET=fixture-secret-read-selectors",
	}, extraEnv...)
	cmd.Stdin = strings.NewReader(stdin)
	var outBuf, errBuf bytes.Buffer
	cmd.Stdout = &outBuf
	cmd.Stderr = &errBuf
	err := cmd.Run()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			exitCode = exitErr.ExitCode()
		} else {
			t.Fatalf("D133: exec %v failed: %v", args, err)
		}
	}
	httpCalls, logErr = readD133HTTPLog(dir, nil)
	return exitCode, outBuf.String(), errBuf.String(), httpCalls, logErr
}

func runD133(t *testing.T, stdin string, args ...string) (exitCode int, stdout, stderr string, httpCalls []string) {
	t.Helper()
	exitCode, stdout, stderr, httpCalls, logErr := execD133(t, t.TempDir(), nil, stdin, args...)
	if logErr != nil {
		t.Fatalf("D133: %v", logErr)
	}
	return exitCode, stdout, stderr, httpCalls
}

func runD133MCP(t *testing.T, toolName string, toolArgs map[string]any, mcpFlags ...string) (result map[string]any, isError bool, httpCalls []string) {
	t.Helper()
	call, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      1,
		"method":  "tools/call",
		"params":  map[string]any{"name": toolName, "arguments": toolArgs},
	})
	if err != nil {
		t.Fatal(err)
	}
	stdin := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}` + "\n" + string(call) + "\n"
	code, stdout, stderr, calls := runD133(t, stdin, append([]string{"mcp"}, mcpFlags...)...)
	if code != 0 {
		t.Fatalf("D133: mcp %v exited %d: stderr=%s stdout=%s", mcpFlags, code, stderr, stdout)
	}
	for line := range strings.SplitSeq(strings.TrimSpace(stdout), "\n") {
		var reply struct {
			ID     int
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			t.Fatalf("D133: invalid MCP JSON-RPC line %q: %v", line, err)
		}
		if reply.ID != 1 {
			continue
		}
		if len(reply.Result.Content) != 1 || json.Unmarshal([]byte(reply.Result.Content[0].Text), &result) != nil {
			t.Fatalf("D133: malformed MCP tool reply for %s: %s", toolName, line)
		}
		return result, reply.Result.IsError, calls
	}
	t.Fatalf("D133: missing tools/call reply for %s; stdout=%s stderr=%s", toolName, stdout, stderr)
	return nil, false, calls
}

func cliErrorReason(t *testing.T, stderr string) string {
	t.Helper()
	var env struct {
		Error struct {
			Reason string `json:"reason"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(stderr), &env); err != nil {
		t.Fatalf("D133: expected JSON error envelope on stderr, got %q: %v", stderr, err)
	}
	return env.Error.Reason
}

// TestD133_ReadSelectorsRefusedBeforeHTTP enforces decision D133 across all
// entry surfaces (CLI commands, evo tools call, MCP stdio, and MCP stdio with
// --allow-project) on a cold profile with zero cached tokens: invalid selectors
// must fail locally with USAGE (exit 1 in CLI; isError=true in MCP) and zero
// HTTP requests to both IAM and service APIs, while valid UUIDs, valid VM
// names, and image_get.image name/display_name/UUID lookups continue to work.
func TestD133_ReadSelectorsRefusedBeforeHTTP(t *testing.T) {
	const nonHexUUID = "00000000-0000-0000-0000-00000000000Z"

	t.Run("vm_get invalid selectors refused before IAM and Compute", func(t *testing.T) {
		badSelectors := []struct {
			label string
			value string
		}{
			{"non-hex-uuid", nonHexUUID},
			{"punctuation", "bad!"},
			{"spaces", "   "},
			{"empty", ""},
			{"digit-prefix", "12345"},
		}
		for _, tc := range badSelectors {
			t.Run("cli_vm_get/"+tc.label, func(t *testing.T) {
				code, _, stderr, calls := runD133(t, "", "--json", "vm", "get", tc.value)
				reason := cliErrorReason(t, stderr)
				if code != 1 || reason != "USAGE" || len(calls) != 0 {
					t.Errorf("D133: evo --json vm get %q: exit=%d reason=%q httpCalls=%v (want exit=1 reason=USAGE 0 HTTP)", tc.value, code, reason, calls)
				}
			})
			for _, argName := range []string{"vm_id", "name"} {
				t.Run("cli_tools_call/"+argName+"/"+tc.label, func(t *testing.T) {
					code, _, stderr, calls := runD133(t, "", "--json", "tools", "call", "vm_get", "--arg", argName+"="+tc.value)
					reason := cliErrorReason(t, stderr)
					if code != 1 || reason != "USAGE" || len(calls) != 0 {
						t.Errorf("D133: evo --json tools call vm_get --arg %s=%q: exit=%d reason=%q httpCalls=%v (want exit=1 reason=USAGE 0 HTTP)", argName, tc.value, code, reason, calls)
					}
				})
				for _, mode := range []struct {
					name  string
					flags []string
				}{
					{"mcp_unbound", []string{"--toolsets", "vm"}},
					{"mcp_allow_project", []string{"--toolsets", "vm", "--allow-project", readCardProjectID}},
				} {
					t.Run(mode.name+"/"+argName+"/"+tc.label, func(t *testing.T) {
						res, isErr, calls := runD133MCP(t, "vm_get", map[string]any{argName: tc.value}, mode.flags...)
						if !isErr || res["reason"] != "USAGE" || len(calls) != 0 {
							t.Errorf("D133: %s vm_get{%s:%q}: isError=%v reason=%v httpCalls=%v (want isError=true reason=USAGE 0 HTTP)", mode.name, argName, tc.value, isErr, res["reason"], calls)
						}
					})
				}
			}
		}
	})

	t.Run("vm_get valid UUID and VM name succeed across CLI and MCP", func(t *testing.T) {
		for _, tc := range []struct {
			label   string
			cliArgs []string
			mcpArgs map[string]any
		}{
			{"uuid_positional", []string{"--json", "vm", "get", readCardID}, map[string]any{"vm_id": readCardID}},
			{"name_positional", []string{"--json", "vm", "get", "card-probe-name"}, map[string]any{"name": "card-probe-name"}},
			{"name_in_vm_id", []string{"--json", "tools", "call", "vm_get", "--arg", "vm_id=card-probe-name"}, map[string]any{"vm_id": "card-probe-name"}},
		} {
			t.Run(tc.label, func(t *testing.T) {
				code, stdout, stderr, calls := runD133(t, "", tc.cliArgs...)
				if code != 0 || !strings.Contains(stdout, readCardID) || len(calls) == 0 {
					t.Errorf("D133: CLI %v failed: exit=%d stdout=%s stderr=%s calls=%v", tc.cliArgs, code, stdout, stderr, calls)
				}
				for _, flags := range [][]string{
					{"--toolsets", "vm"},
					{"--toolsets", "vm", "--allow-project", readCardProjectID},
				} {
					res, isErr, mCalls := runD133MCP(t, "vm_get", tc.mcpArgs, flags...)
					if isErr || res["id"] != readCardID || len(mCalls) == 0 {
						t.Errorf("D133: MCP %v vm_get(%v) failed: isError=%v res=%v calls=%v", flags, tc.mcpArgs, isErr, res, mCalls)
					}
				}
			})
		}
	})

	t.Run("image_get preserves image name-or-UUID while image_id requires strict UUID", func(t *testing.T) {
		for _, ref := range []string{"card-probe-name", "card-probe-display", readCardID} {
			code, stdout, stderr, _ := runD133(t, "", "--json", "image", "get", ref)
			if code != 0 || !strings.Contains(stdout, readCardID) {
				t.Errorf("D133: evo --json image get %q failed: exit=%d stdout=%s stderr=%s", ref, code, stdout, stderr)
			}
			res, isErr, _ := runD133MCP(t, "image_get", map[string]any{"image": ref}, "--toolsets", "image", "--allow-project", readCardProjectID)
			if isErr || !strings.Contains(toFlatString(res), readCardID) {
				t.Errorf("D133: MCP image_get{image:%q} failed: isError=%v res=%v", ref, isErr, res)
			}
		}
		for _, badID := range []string{"card-probe-name", nonHexUUID, "   "} {
			code, _, stderr, calls := runD133(t, "", "--json", "tools", "call", "image_get", "--arg", "image_id="+badID)
			reason := cliErrorReason(t, stderr)
			if code != 1 || reason != "USAGE" || len(calls) != 0 {
				t.Errorf("D133: tools call image_get image_id=%q: exit=%d reason=%q calls=%v (want exit=1 USAGE 0 HTTP)", badID, code, reason, calls)
			}
			res, isErr, mCalls := runD133MCP(t, "image_get", map[string]any{"image_id": badID}, "--toolsets", "image", "--allow-project", readCardProjectID)
			if !isErr || res["reason"] != "USAGE" || len(mCalls) != 0 {
				t.Errorf("D133: MCP --allow-project image_get{image_id:%q}: isError=%v reason=%v calls=%v (want isError=true USAGE 0 HTTP)", badID, isErr, res["reason"], mCalls)
			}
		}
		res, isErr, _ := runD133MCP(t, "image_get", map[string]any{"image_id": readCardID}, "--toolsets", "image", "--allow-project", readCardProjectID)
		if isErr || !strings.Contains(toFlatString(res), readCardID) {
			t.Errorf("D133: MCP image_get{image_id:%q} failed: isError=%v res=%v", readCardID, isErr, res)
		}
	})

	t.Run("UUID and blank read cards refuse before IAM on CLI and MCP --allow-project", func(t *testing.T) {
		for _, tc := range []struct {
			tool, group, arg, val string
			cliArgs               []string
		}{
			{"ar_get", "ar", "id", "   ", []string{"--json", "ar", "get", "   "}},
			{"ar_get", "ar", "id", nonHexUUID, []string{"--json", "ar", "get", nonHexUUID}},
			{"cert_get", "cert", "id", nonHexUUID, []string{"--json", "cert", "get", nonHexUUID}},
			{"ca_get", "ca", "name", "   ", []string{"--json", "ca", "get", "   "}},
		} {
			code, _, stderr, calls := runD133(t, "", tc.cliArgs...)
			reason := cliErrorReason(t, stderr)
			if code != 1 || reason != "USAGE" || len(calls) != 0 {
				t.Errorf("D133: CLI %v: exit=%d reason=%q calls=%v (want exit=1 USAGE 0 HTTP)", tc.cliArgs, code, reason, calls)
			}
			res, isErr, mCalls := runD133MCP(t, tc.tool, map[string]any{tc.arg: tc.val}, "--toolsets", tc.group, "--allow-project", readCardProjectID)
			if !isErr || res["reason"] != "USAGE" || len(mCalls) != 0 {
				t.Errorf("D133: MCP --allow-project %s{%s:%q}: isError=%v reason=%v calls=%v (want isError=true USAGE 0 HTTP)", tc.tool, tc.arg, tc.val, isErr, res["reason"], mCalls)
			}
		}
	})
}

func toFlatString(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

type failingWriter struct{ err error }

func (w failingWriter) Write([]byte) (int, error) { return 0, w.err }

type failAfterWriter struct {
	w         io.Writer
	failAfter int
	writes    int
	err       error
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.writes > w.failAfter {
		return 0, w.err
	}
	return w.w.Write(p)
}

type failOnSubstringWriter struct {
	w      io.Writer
	substr string
	err    error
}

func (w *failOnSubstringWriter) Write(p []byte) (int, error) {
	if strings.Contains(string(p), w.substr) {
		return 0, w.err
	}
	return w.w.Write(p)
}

func TestD133Transport_LogWriteErrorFails(t *testing.T) {
	tr := &d133Transport{log: failingWriter{err: errors.New("disk full")}}
	req, err := http.NewRequest(http.MethodGet, "https://compute.api.cloud.ru/api/v1/vms", nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tr.RoundTrip(req); err == nil || !strings.Contains(err.Error(), "disk full") {
		t.Fatalf("d133Transport.RoundTrip ignored log write error: got %v", err)
	}
}

func TestD133HTTPLog_MissingFileFails(t *testing.T) {
	dir := t.TempDir()
	calls, err := readD133HTTPLog(dir, nil)
	if err == nil || !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("readD133HTTPLog on missing http-log.txt: calls=%v err=%v, want os.ErrNotExist", calls, err)
	}
	if err := os.WriteFile(filepath.Join(dir, d133HTTPLogFile), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	calls, err = readD133HTTPLog(dir, nil)
	if err != nil || len(calls) != 0 {
		t.Fatalf("readD133HTTPLog on empty http-log.txt: calls=%v err=%v, want empty nil", calls, err)
	}
}

func TestD133HTTPLog_WriteErrorAfterFirstRequestFails(t *testing.T) {
	t.Run("in_process_second_request", func(t *testing.T) {
		dir := t.TempDir()
		logFile, err := os.Create(filepath.Join(dir, d133HTTPLogFile))
		if err != nil {
			t.Fatal(err)
		}
		defer logFile.Close()

		tr := &d133Transport{
			log:     &failAfterWriter{w: logFile, failAfter: 1, err: errors.New("disk full")},
			errPath: filepath.Join(dir, d133HTTPLogErrFile),
		}
		req1, err := http.NewRequest(http.MethodGet, "https://compute.api.cloud.ru/api/v1/vms/"+readCardID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.RoundTrip(req1); err != nil {
			t.Fatalf("first RoundTrip failed unexpectedly: %v", err)
		}
		req2, err := http.NewRequest(http.MethodGet, "https://compute.api.cloud.ru/api/v1/interfaces", nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := tr.RoundTrip(req2); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("second RoundTrip did not fail with write error: %v", err)
		}

		// Confirm the first request is already in http-log.txt so a naive
		// len(httpCalls)>0 check would have missed the second write failure.
		rawLog, err := os.ReadFile(filepath.Join(dir, d133HTTPLogFile))
		if err != nil || !strings.Contains(string(rawLog), "/api/v1/vms/"+readCardID) {
			t.Fatalf("expected first request in http-log.txt, got %q (err=%v)", string(rawLog), err)
		}
		if _, err := readD133HTTPLog(dir, tr); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("readD133HTTPLog(dir, tr) ignored write error: %v", err)
		}
		if _, err := readD133HTTPLog(dir, nil); err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("readD133HTTPLog(dir, nil) ignored persisted write error: %v", err)
		}
	})

	t.Run("subprocess_auxiliary_request_partial_success", func(t *testing.T) {
		dir := t.TempDir()
		code, stdout, stderr, _, logErr := execD133(
			t,
			dir,
			[]string{"EVO_TEST_D133_FAIL_LOG_PATH=/api/v1/interfaces"},
			"",
			"--json", "vm", "get", readCardID,
		)
		if code != 0 || !strings.Contains(stdout, readCardID) {
			t.Fatalf("expected vm_get partial success on auxiliary /api/v1/interfaces error: exit=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		rawLog, err := os.ReadFile(filepath.Join(dir, d133HTTPLogFile))
		if err != nil || !strings.Contains(string(rawLog), "/api/v1/vms/"+readCardID) {
			t.Fatalf("expected earlier requests logged before failure, got %q (err=%v)", string(rawLog), err)
		}
		if logErr == nil || !strings.Contains(logErr.Error(), "simulated http-log write failure") {
			t.Fatalf("expected D133 harness to report log write error despite exit 0, got %v", logErr)
		}
	})
}
