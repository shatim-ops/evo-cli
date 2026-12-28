// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/constant"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"regexp"
	"runtime/debug"
	"slices"
	"strings"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// secretKey reports whether a string under key k is masked in any tool's
// result: the key holds a root and no exception for every tool applies (as
// redactValue decides for a tool without exceptions of its own).
func secretKey(k string) bool {
	return hasRoot(k) && !nonSecret("", k, nil)
}

// restrictionsFor expands HTTPRestrictions into "ID tool" for one setup:
// over HTTP or stdio, with or without --allow-secret-export and
// --read-only. A server setting (StdioToo) wraps handlers only with
// --read-only (H11); --read-only applies its entries (ReadOnlyToo) on
// either transport and leaves H5 to H11.
func restrictionsFor(s *Server, http, allowSecretExport, readOnly bool) []string {
	var out []string
	for _, r := range HTTPRestrictions {
		on := false
		switch {
		case r.StdioToo:
			on = readOnly
		case readOnly && r.ReadOnlyToo:
			on = true
		case http:
			on = !r.UnlessSecretExport || !allowSecretExport && !readOnly
		}
		if !on {
			continue
		}
		names := r.Tools
		if r.AllTools || r.GatewayTools {
			names = nil
			for _, t := range s.reg.Tools() {
				if r.AllTools || t.Decl.External || t.Decl.Embedded {
					names = append(names, t.Name)
				}
			}
		}
		for _, n := range names {
			out = append(out, r.ID+" "+n)
		}
	}
	slices.Sort(out)
	return out
}

type packageExportInfo struct {
	mcpFiles   []string
	toolsDir   string
	toolsFiles []string
	exports    map[string]string
}

// loadPackageExports runs "go list -export -json -deps ." using the Go
// toolchain from GOROOT (when set) or PATH and the current test binary's build
// flags (-race, -tags), returning the build-selected non-test Go files of
// internal/mcp and internal/tools plus a map from import path to compiled
// export data (.a).
func loadPackageExports(t *testing.T) packageExportInfo {
	t.Helper()
	goBin := "go"
	if goroot := os.Getenv("GOROOT"); goroot != "" {
		if candidate, err := exec.LookPath(filepath.Join(goroot, "bin", "go")); err == nil {
			goBin = candidate
		}
	}
	args := []string{"list", "-export", "-json", "-deps"}
	if bi, ok := debug.ReadBuildInfo(); ok {
		for _, s := range bi.Settings {
			switch s.Key {
			case "-race":
				if s.Value == "true" {
					args = append(args, "-race")
				}
			case "-tags":
				if s.Value != "" {
					args = append(args, "-tags="+s.Value)
				}
			}
		}
	}
	args = append(args, ".")
	cmd := exec.Command(goBin, args...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("go %s: %v\n%s", strings.Join(args, " "), err, out)
	}
	res := packageExportInfo{exports: map[string]string{}}
	importMaps := map[string]string{}
	dec := json.NewDecoder(bytes.NewReader(out))
	for dec.More() {
		var pkg struct {
			Dir        string            `json:"Dir"`
			ImportPath string            `json:"ImportPath"`
			Export     string            `json:"Export"`
			GoFiles    []string          `json:"GoFiles"`
			ImportMap  map[string]string `json:"ImportMap"`
		}
		if err := dec.Decode(&pkg); err != nil {
			t.Fatalf("decode go list output: %v", err)
		}
		if pkg.Export != "" {
			res.exports[pkg.ImportPath] = pkg.Export
		}
		for orig, canon := range pkg.ImportMap {
			importMaps[orig] = canon
		}
		switch pkg.ImportPath {
		case "github.com/shatim-ops/evo-cli/internal/mcp":
			res.mcpFiles = slices.Clone(pkg.GoFiles)
		case "github.com/shatim-ops/evo-cli/internal/tools":
			res.toolsDir = pkg.Dir
			res.toolsFiles = slices.Clone(pkg.GoFiles)
		}
	}
	for orig, canon := range importMaps {
		if _, ok := res.exports[orig]; !ok && res.exports[canon] != "" {
			res.exports[orig] = res.exports[canon]
		}
	}
	if len(res.mcpFiles) == 0 {
		t.Fatal("go list returned no GoFiles for internal/mcp")
	}
	if res.toolsDir == "" || len(res.toolsFiles) == 0 {
		t.Fatal("go list returned no GoFiles for internal/tools")
	}
	slices.Sort(res.mcpFiles)
	slices.Sort(res.toolsFiles)
	return res
}

func matchesPattern(s, pattern string) bool {
	return regexp.MustCompile(pattern).MatchString(s)
}

func sortedKeys(m map[string]any) []string {
	if len(m) == 0 {
		return nil
	}
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	return keys
}

// callViaJSONRPC invokes a tool through the real JSON-RPC dispatcher
// (Server.handle -> Server.call -> Server.handleToolCall) and unwraps the MCP
// content/isError result.
func callViaJSONRPC(s *Server, ctx context.Context, toolName string, args map[string]any) (string, bool, error) {
	params, err := json.Marshal(map[string]any{
		"name":      toolName,
		"arguments": args,
	})
	if err != nil {
		return "", false, fmt.Errorf("marshal tools/call params: %w", err)
	}
	resp := s.handle(ctx, "", &rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/call",
		Params:  params,
	})
	if resp == nil {
		return "", false, fmt.Errorf("nil JSON-RPC response")
	}
	if resp.Error != nil {
		return "", false, fmt.Errorf("JSON-RPC error %d: %s", resp.Error.Code, resp.Error.Message)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		return "", false, fmt.Errorf("marshal tools/call result: %w", err)
	}
	var payload struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		IsError bool `json:"isError"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", false, fmt.Errorf("decode tools/call result: %w (%s)", err, raw)
	}
	if len(payload.Content) != 1 || payload.Content[0].Type != "text" {
		return "", false, fmt.Errorf("unexpected tools/call content: %+v", payload.Content)
	}
	return payload.Content[0].Text, payload.IsError, nil
}

type policyProbe struct {
	name     string
	args     map[string]any
	binaryOK bool
	// wantRefusal computes the expected refusal (reason, detail substrings) for
	// one mode; empty detail means the probe must reach the tool's own handler.
	wantRefusal func(tool tools.Tool, http, allow, readOnly bool) (reason string, details []string)
}

func checkSinglePolicyCall(t *testing.T, s *Server, tool tools.Tool, probe policyProbe, http, allow, readOnly bool, reached map[string]int) {
	t.Helper()
	binaryAvailable = func(string) bool { return probe.binaryOK }

	reason, details := "", []string(nil)
	if probe.wantRefusal != nil {
		reason, details = probe.wantRefusal(tool, http, allow, readOnly)
	}

	wantArgKeys := sortedKeys(probe.args)
	for _, route := range []struct {
		name string
		call func(context.Context, map[string]any) (string, bool, error)
	}{
		{"registry", func(ctx context.Context, args map[string]any) (string, bool, error) {
			if tool.Handler == nil {
				return "", false, fmt.Errorf("nil registry handler")
			}
			text, isErr := tool.Handler(ctx, args)
			return text, isErr, nil
		}},
		{"tools/call", func(ctx context.Context, args map[string]any) (string, bool, error) {
			return callViaJSONRPC(s, ctx, tool.Name, args)
		}},
	} {
		// HTTP rejects modules even when the client bypasses tools/list.
		// On a nested registry call the outer read-only gate still runs first.
		reason, details := reason, details
		if http && (tool.Decl.External || tool.Decl.Embedded) &&
			(route.name == "tools/call" || !readOnly || !tools.NeedsConsent(tool, probe.args)) {
			reason, details = clierrors.CodeUsage, []string{"H18"}
		}
		before := reached[tool.Name]
		text, isErr, callErr := route.call(t.Context(), probe.args)
		if callErr != nil {
			t.Errorf("%s/%s (%s): %v", route.name, tool.Name, probe.name, callErr)
			continue
		}
		var result struct {
			Probe    string   `json:"probe"`
			Password string   `json:"password"`
			ArgKeys  []string `json:"arg_keys"`
			Redacted []string `json:"redacted"`
			Status   string   `json:"status"`
			Reason   string   `json:"reason"`
			Error    string   `json:"error"`
		}
		if err := json.Unmarshal([]byte(text), &result); err != nil {
			t.Errorf("%s/%s (%s): %v (%s)", route.name, tool.Name, probe.name, err, text)
			continue
		}
		if len(details) > 0 {
			missing := ""
			for _, d := range details {
				if !strings.Contains(result.Error, d) {
					missing = d
					break
				}
			}
			if !isErr || reached[tool.Name] != before || result.Status != "error" || result.Reason != reason || missing != "" {
				t.Errorf("%s/%s (%s): want refusal %s (%v) before tool, got isErr=%v reached=%d->%d body=%s",
					route.name, tool.Name, probe.name, reason, details, isErr, before, reached[tool.Name], text)
			}
			continue
		}

		wantPassword := "policy-probe-value"
		var wantRedacted []string
		if readOnly {
			wantPassword = readOnlyWording.mask
			wantRedacted = []string{"password"}
		} else if http && !allow {
			wantPassword = httpWording.mask
			wantRedacted = []string{"password"}
		}
		if isErr || reached[tool.Name] != before+1 || result.Probe != tool.Name || result.Password != wantPassword || !slices.Equal(result.Redacted, wantRedacted) || !slices.Equal(result.ArgKeys, wantArgKeys) {
			t.Errorf("%s/%s (%s): expected tool response probe=%q password=%q redacted=%v arg_keys=%v, got isErr=%v reached=%d->%d body=%s",
				route.name, tool.Name, probe.name, tool.Name, wantPassword, wantRedacted, wantArgKeys, isErr, before, reached[tool.Name], text)
		}
	}
}

// policyProbesFor returns behavioral probes (both refused and allowed calls)
// for a tool across all policy wrappers (H1-H7, H10, H11).
func policyProbesFor(tool tools.Tool) []policyProbe {
	readOnlyRefuse := func() (string, []string) {
		return clierrors.CodeUsage, []string{"this server runs with --read-only"}
	}
	modeWhere := func(readOnly bool) string {
		if readOnly {
			return readOnlyWording.where
		}
		return httpWording.where
	}
	h5Tools := restriction("H5").Tools

	switch tool.Name {
	case "k8s_apply":
		return []policyProbe{
			{
				name: "missing-kubectl", args: map[string]any{}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeConfigInvalid, []string{"kubectl is not installed"}
					}
					return "", nil
				},
			},
			{
				name: "binary-present", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					return "", nil
				},
			},
		}
	case "deploy":
		return []policyProbe{
			{
				name: "outside-workdir", args: map[string]any{"compose_file": "../outside.yml"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{"compose_file": "../outside.yml"}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeUsage, []string{"outside the server's working directory"}
					}
					return "", nil
				},
			},
			{
				name: "default-workdir", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					return "", nil
				},
			},
		}
	case "k8s_kubectl":
		return []policyProbe{
			{
				name: "flag-before-command", args: map[string]any{"args": "-n example get pods"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{"args": "-n example get pods"}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeUsage, []string{"put the kubectl command first", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "verbosity-flag", args: map[string]any{"args": "get pods -v=6"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || http {
						return clierrors.CodeUsage, []string{"flag -v is not allowed", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "secret-yaml", args: map[string]any{"args": "get secret demo -o yaml"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || (http && !allow) {
						return clierrors.CodeUsage, []string{"it prints the secret data", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "config-token", args: map[string]any{"args": "config view"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || (http && !allow) {
						return clierrors.CodeUsage, []string{"k8s_kubectl config is disabled", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "read-missing-kubectl", args: map[string]any{"args": "get pods"}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeConfigInvalid, []string{"kubectl is not installed"}
					}
					return "", nil
				},
			},
			{
				name: "read-allowed", args: map[string]any{"args": "get pods"}, binaryOK: true,
			},
		}
	case "k8s_helm":
		return []policyProbe{
			{
				name: "local-chart-read", args: map[string]any{"action": "list", "chart": "./local-chart"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeUsage, []string{"chart is a path on the MCP server"}
					}
					return "", nil
				},
			},
			{
				name: "local-chart-install", args: map[string]any{"action": "install", "chart": "./local-chart"}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{"action": "install", "chart": "./local-chart"}) {
						return readOnlyRefuse()
					}
					if http {
						return clierrors.CodeUsage, []string{"chart is a path on the MCP server"}
					}
					return "", nil
				},
			},
			{
				name: "read-missing-helm", args: map[string]any{"action": "list"}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeConfigInvalid, []string{"helm is not installed"}
					}
					return "", nil
				},
			},
			{
				name: "read-allowed", args: map[string]any{"action": "list"}, binaryOK: true,
			},
		}
	case "k8s_kubeconfig":
		return []policyProbe{
			{
				name: "embed-token-default", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly || (http && !allow) {
						return clierrors.CodeUsage, []string{"with an embedded token is disabled", modeWhere(readOnly)}
					}
					return "", nil
				},
			},
			{
				name: "no-embed-token", args: map[string]any{"embed_token": false}, binaryOK: true,
			},
		}
	case "doctor":
		return []policyProbe{
			{
				name: "default", args: map[string]any{}, binaryOK: true,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if http {
						return clierrors.CodeUsage, []string{"doctor is disabled over HTTP"}
					}
					return "", nil
				},
			},
		}
	case "vm_list":
		return []policyProbe{
			{name: "default", args: map[string]any{}, binaryOK: false},
			{name: "filter-images", args: map[string]any{"images": []any{"ubuntu-22.04"}}, binaryOK: false},
			{name: "filter-state", args: map[string]any{"state": "running"}, binaryOK: false},
			{name: "filter-images-and-state", args: map[string]any{"images": []any{"ubuntu-22.04"}, "state": "stopped"}, binaryOK: false},
			{name: "filter-images-and-name", args: map[string]any{"images": []any{"ubuntu-22.04"}, "name": "web"}, binaryOK: false},
			{name: "filter-ids", args: map[string]any{"ids": []any{"00000000-0000-0000-0000-000000000001"}}, binaryOK: false},
		}
	default:
		return []policyProbe{
			{
				name: "default", args: map[string]any{}, binaryOK: false,
				wantRefusal: func(tl tools.Tool, http, allow, readOnly bool) (string, []string) {
					if readOnly && tools.NeedsConsent(tl, map[string]any{}) {
						return readOnlyRefuse()
					}
					if http && !allow && slices.Contains(h5Tools, tl.Name) {
						return clierrors.CodeUsage, []string{"is disabled over HTTP"}
					}
					return "", nil
				},
			},
		}
	}
}

type policyHandlerPointers struct {
	registry, dispatch uintptr
}

func handlerPointers(s *Server) map[string]policyHandlerPointers {
	out := make(map[string]policyHandlerPointers)
	for _, tool := range s.reg.Tools() {
		out[tool.Name] = policyHandlerPointers{
			registry: reflect.ValueOf(tool.Handler).Pointer(),
			dispatch: reflect.ValueOf(s.handlers[tool.Name]).Pointer(),
		}
	}
	return out
}

// checkPolicyCalls probes both entry points (registry and tools/call dispatch)
// with a tool-specific response. Refused calls must stop before the tool;
// allowed calls must return the tool's own response, with credentials masked
// exactly in the modes specified by H7.
func checkPolicyCalls(t *testing.T, s *Server, http, allow, readOnly bool, reached map[string]int) {
	t.Helper()
	for _, tool := range s.reg.Tools() {
		for _, probe := range policyProbesFor(tool) {
			checkSinglePolicyCall(t, s, tool, probe, http, allow, readOnly, reached)
		}
	}
}

// checkReadOnlyList verifies H11's tools/list filtering through the real
// JSON-RPC dispatcher: --read-only omits every tool that always needs consent
// and keeps every other tool.
func checkReadOnlyList(t *testing.T, s *Server, http, readOnly bool) {
	t.Helper()
	var want []string
	for _, tool := range s.reg.Tools() {
		if (!http || !tool.Decl.External && !tool.Decl.Embedded) && (!readOnly || !tools.AlwaysNeedsConsent(tool)) {
			want = append(want, tool.Name)
		}
	}
	resp := s.handle(t.Context(), "", &rpcRequest{
		JSONRPC: "2.0",
		ID:      json.RawMessage("1"),
		Method:  "tools/list",
	})
	if resp == nil || resp.Error != nil {
		t.Fatalf("tools/list (readOnly=%v): unexpected JSON-RPC response %+v", readOnly, resp)
	}
	raw, err := json.Marshal(resp.Result)
	if err != nil {
		t.Fatalf("tools/list marshal: %v", err)
	}
	var listed struct {
		Tools []struct {
			Name string `json:"name"`
		} `json:"tools"`
	}
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatalf("tools/list decode: %v (%s)", err, raw)
	}
	var got []string
	for _, tool := range listed.Tools {
		got = append(got, tool.Name)
	}
	slices.Sort(want)
	slices.Sort(got)
	if !slices.Equal(got, want) {
		t.Errorf("tools/list mismatch (readOnly=%v): got %d tools, want %d", readOnly, len(got), len(want))
	}
}

// checkHTTPBodyLimit verifies H12 behaviorally at the exact httpMaxBody
// boundary without opening a network listener.
func checkHTTPBodyLimit(t *testing.T, h *HTTPHandler) {
	t.Helper()
	send := func(size int) int {
		payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		buf := make([]byte, size)
		copy(buf, payload)
		copy(buf[len(payload):], bytes.Repeat([]byte(" "), size-len(payload)))
		req := httptest.NewRequest(http.MethodPost, "http://127.0.0.1/mcp", bytes.NewReader(buf))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code
	}
	if code := send(httpMaxBody); code != http.StatusOK {
		t.Errorf("H12: HTTP body of %d bytes got status %d, want %d", httpMaxBody, code, http.StatusOK)
	}
	if code := send(httpMaxBody + 1); code != http.StatusRequestEntityTooLarge {
		t.Errorf("H12: HTTP body of %d bytes got status %d, want %d", httpMaxBody+1, code, http.StatusRequestEntityTooLarge)
	}
}

// checkStdioLineLimit verifies H12's stdio line limit (maxMessageSize)
// behaviorally through Server.RunContext: a line of maxMessageSize bytes is
// accepted with a non-null JSON-RPC result and matching id, and
// maxMessageSize+1 bytes is refused with JSON-RPC -32600.
func checkStdioLineLimit(t *testing.T) {
	t.Helper()
	type stdioResp struct {
		JSONRPC string          `json:"jsonrpc"`
		ID      json.RawMessage `json:"id"`
		Result  json.RawMessage `json:"result"`
		Error   *rpcError       `json:"error"`
	}
	runLine := func(size int) (stdioResp, map[string]json.RawMessage) {
		payload := []byte(`{"jsonrpc":"2.0","id":1,"method":"ping"}`)
		buf := make([]byte, size+1)
		copy(buf, payload)
		copy(buf[len(payload):size], bytes.Repeat([]byte(" "), size-len(payload)))
		buf[size] = '\n'
		s := newTestServer(t)
		var out bytes.Buffer
		if err := s.RunContext(t.Context(), bytes.NewReader(buf), &out); err != nil {
			t.Fatalf("H12 stdio RunContext(%d bytes): %v", size, err)
		}
		trimmed := bytes.TrimSpace(out.Bytes())
		var resp stdioResp
		if err := json.Unmarshal(trimmed, &resp); err != nil {
			t.Fatalf("H12 stdio decode(%d bytes): %v (%s)", size, err, out.String())
		}
		var raw map[string]json.RawMessage
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			t.Fatalf("H12 stdio raw decode(%d bytes): %v (%s)", size, err, out.String())
		}
		return resp, raw
	}
	okResp, okRaw := runLine(maxMessageSize)
	if rawErr, hasErr := okRaw["error"]; hasErr {
		t.Errorf("H12: stdio line of %d bytes response must not carry an error member (got error=%s)", maxMessageSize, rawErr)
	}
	var okResult map[string]any
	resultValid := len(bytes.TrimSpace(okResp.Result)) > 0 &&
		string(bytes.TrimSpace(okResp.Result)) != "null" &&
		json.Unmarshal(okResp.Result, &okResult) == nil &&
		okResult != nil
	if okResp.Error != nil || okResp.JSONRPC != "2.0" || string(bytes.TrimSpace(okResp.ID)) != "1" || !resultValid {
		t.Errorf("H12: stdio line of %d bytes got jsonrpc=%q id=%s result=%s error=%+v, want JSON-RPC 2.0 id=1 object result",
			maxMessageSize, okResp.JSONRPC, okResp.ID, okResp.Result, okResp.Error)
	}
	errResp, errRaw := runLine(maxMessageSize + 1)
	if rawRes, hasRes := errRaw["result"]; hasRes {
		t.Errorf("H12: stdio line of %d bytes error response must not carry a result member (got result=%s)", maxMessageSize+1, rawRes)
	}
	if errResp.Error == nil || errResp.Error.Code != codeInvalidReq || !strings.Contains(errResp.Error.Message, fmt.Sprintf("message larger than %d bytes", maxMessageSize)) {
		t.Errorf("H12: stdio line of %d bytes got %+v, want error %d naming %d bytes", maxMessageSize+1, errResp, codeInvalidReq, maxMessageSize)
	}
}

func isWriteContext(expr ast.Expr, parent ast.Node) bool {
	switch p := parent.(type) {
	case *ast.RangeStmt:
		return p.Tok == token.ASSIGN && (p.Key == expr || p.Value == expr)
	case *ast.AssignStmt:
		for _, lhs := range p.Lhs {
			if lhs == expr {
				return true
			}
		}
	case *ast.IncDecStmt:
		return p.X == expr
	case *ast.UnaryExpr:
		return p.Op == token.AND && p.X == expr
	}
	return false
}

func writtenThroughParens(expr ast.Expr, stack []ast.Node) bool {
	for _, ancestor := range slices.Backward(stack) {
		paren, ok := ancestor.(*ast.ParenExpr)
		if !ok {
			return isWriteContext(expr, ancestor)
		}
		expr = paren
	}
	return false
}

func stringConstValue(expr ast.Expr, info *types.Info) (string, bool) {
	tv, ok := info.Types[expr]
	if !ok || tv.Value == nil || tv.Value.Kind() != constant.String {
		return "", false
	}
	return constant.StringVal(tv.Value), true
}

func paramObjectAt(fn *ast.FuncDecl, index int, info *types.Info) types.Object {
	if fn == nil || index < 0 {
		return nil
	}
	obj, ok := info.Defs[fn.Name].(*types.Func)
	if !ok || obj == nil {
		return nil
	}
	sig, ok := obj.Type().(*types.Signature)
	if !ok || sig.Params() == nil || index >= sig.Params().Len() {
		return nil
	}
	return sig.Params().At(index)
}

// isRangeOverRegTools reports whether the innermost enclosing range statement
// iterates over <server>.reg.Tools() and binds valObj as its value variable.
func isRangeOverRegTools(stack []ast.Node, valObj types.Object, regField types.Object, info *types.Info) bool {
	if valObj == nil {
		return false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		rs, ok := stack[i].(*ast.RangeStmt)
		if !ok {
			continue
		}
		valIdent, ok := rs.Value.(*ast.Ident)
		if !ok {
			continue
		}
		if info.Defs[valIdent] != valObj && info.Uses[valIdent] != valObj {
			continue
		}
		call, ok := rs.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		toolsSel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || toolsSel.Sel.Name != "Tools" {
			return false
		}
		regSel, ok := toolsSel.X.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		sel := info.Selections[regSel]
		return sel != nil && sel.Obj() == regField
	}
	return false
}

// isRangeOverRestrictionTools reports whether an enclosing range statement
// iterates over restriction(id).Tools and binds valObj as its value variable.
func isRangeOverRestrictionTools(stack []ast.Node, valObj types.Object, wantID string, restrictionFunc types.Object, info *types.Info) bool {
	if valObj == nil {
		return false
	}
	for i := len(stack) - 1; i >= 0; i-- {
		rs, ok := stack[i].(*ast.RangeStmt)
		if !ok {
			continue
		}
		valIdent, ok := rs.Value.(*ast.Ident)
		if !ok {
			continue
		}
		if info.Defs[valIdent] != valObj && info.Uses[valIdent] != valObj {
			continue
		}
		toolsSel, ok := rs.X.(*ast.SelectorExpr)
		if !ok || toolsSel.Sel.Name != "Tools" {
			return false
		}
		call, ok := toolsSel.X.(*ast.CallExpr)
		if !ok || len(call.Args) != 1 {
			return false
		}
		fnIdent, ok := call.Fun.(*ast.Ident)
		if !ok || info.Uses[fnIdent] != restrictionFunc {
			return false
		}
		gotID, ok := stringConstValue(call.Args[0], info)
		return ok && gotID == wantID
	}
	return false
}

// isDirectToolHandlerWrap checks that expr is toolHandler(<var>.Handler) where
// <var> is an identifier (e.g. t.Handler from s.reg.Tools() or s.reg.Lookup).
func isDirectToolHandlerWrap(expr ast.Expr, toolHandlerType types.Object, info *types.Info) bool {
	call, ok := expr.(*ast.CallExpr)
	if !ok || len(call.Args) != 1 {
		return false
	}
	fnIdent, ok := call.Fun.(*ast.Ident)
	if !ok || info.Uses[fnIdent] != toolHandlerType {
		return false
	}
	argSel, ok := call.Args[0].(*ast.SelectorExpr)
	if !ok || argSel.Sel.Name != "Handler" {
		return false
	}
	_, isIdent := argSel.X.(*ast.Ident)
	return isIdent
}

// isStrictlyMapContainer admits an index write only if the container's
// entire nonempty type set consists of maps.
func isStrictlyMapContainer(t types.Type) bool {
	if t == nil {
		return false
	}
	if _, ok := t.Underlying().(*types.Map); ok {
		return true
	}
	constraint, ok := t.Underlying().(*types.Interface)
	if !ok {
		return false
	}

	// Collect the underlying maps that can actually satisfy the intersection
	// of the embedded constraints. For ~map, a named map may supply methods.
	var maps []*types.Term
	var collect func(types.Type, bool)
	collect = func(term types.Type, tilde bool) {
		switch u := term.Underlying().(type) {
		case *types.Interface:
			for embedded := range u.EmbeddedTypes() {
				collect(embedded, false)
			}
		case *types.Union:
			for alt := range u.Terms() {
				collect(alt.Type(), alt.Tilde())
			}
		case *types.Map:
			family := types.NewTerm(true, u)
			witness := term
			if tilde {
				witness = types.NewInterfaceType(slices.Collect(constraint.Methods()), []types.Type{types.NewUnion([]*types.Term{family})})
			}
			if types.Implements(witness, constraint) && !slices.ContainsFunc(maps, func(m *types.Term) bool { return types.Identical(m.Type(), u) }) {
				maps = append(maps, family)
			}
		}
	}
	collect(constraint, false)
	return len(maps) > 0 && types.Implements(t, types.NewInterfaceType(nil, []types.Type{types.NewUnion(maps)}))
}

// checkRegistryWrapIsolation behaviorally verifies on a live tools.Registry
// that calling reg.Wrap(target, wrapper) intercepts only target and leaves
// every sibling tool's handler untouched.
func checkRegistryWrapIsolation(t *testing.T) {
	t.Helper()
	s := newTestServer(t)
	reached := map[string]int{}
	for _, tool := range s.reg.Tools() {
		toolName := tool.Name
		if !s.reg.Wrap(toolName, func(tools.Handler) tools.Handler {
			return func(_ context.Context, args map[string]any) (string, bool) {
				reached[toolName]++
				b, _ := json.Marshal(map[string]any{
					"probe":    toolName,
					"arg_keys": sortedKeys(args),
				})
				return string(b), false
			}
		}) {
			t.Fatalf("reg.Wrap(%q) returned false", toolName)
		}
	}

	wrappedCalls := 0
	for _, target := range []string{"doctor", "deploy", "k8s_kubectl"} {
		if !s.reg.Wrap(target, func(next tools.Handler) tools.Handler {
			return func(ctx context.Context, args map[string]any) (string, bool) {
				wrappedCalls++
				text, isErr := next(ctx, args)
				return withField(text, "wrap_marker", target), isErr
			}
		}) {
			t.Fatalf("reg.Wrap(%q) returned false", target)
		}
	}

	wrappedTargets := map[string]bool{"doctor": true, "deploy": true, "k8s_kubectl": true}
	for _, tool := range s.reg.Tools() {
		argCases := []map[string]any{{}}
		if tool.Name == "vm_list" {
			argCases = append(argCases,
				map[string]any{"images": []any{"ubuntu-22.04"}, "name": "web"},
				map[string]any{"images": []any{"ubuntu-22.04"}, "state": "stopped"},
				map[string]any{"ids": []any{"00000000-0000-0000-0000-000000000001"}},
			)
		}
		for _, args := range argCases {
			beforeReached := reached[tool.Name]
			beforeWrapped := wrappedCalls
			text, isErr := tool.Handler(t.Context(), args)
			var res struct {
				Probe      string   `json:"probe"`
				ArgKeys    []string `json:"arg_keys"`
				WrapMarker string   `json:"wrap_marker"`
			}
			if err := json.Unmarshal([]byte(text), &res); err != nil {
				t.Errorf("Registry.Wrap isolation/%s: decode %v (%s)", tool.Name, err, text)
				continue
			}
			wantMarker := ""
			wantWrappedDelta := 0
			if wrappedTargets[tool.Name] {
				wantMarker = tool.Name
				wantWrappedDelta = 1
			}
			if isErr || reached[tool.Name] != beforeReached+1 || wrappedCalls != beforeWrapped+wantWrappedDelta ||
				res.Probe != tool.Name || res.WrapMarker != wantMarker || !slices.Equal(res.ArgKeys, sortedKeys(args)) {
				t.Errorf("Registry.Wrap isolation/%s (args=%v): got isErr=%v reached=%d->%d wrapped=%d->%d body=%s",
					tool.Name, args, isErr, beforeReached, reached[tool.Name], beforeWrapped, wrappedCalls, text)
			}
		}
	}
}

// objectOfIdent requires a reference to the binding itself.
func objectOfIdent(expr ast.Expr, info *types.Info) types.Object {
	if id, ok := ast.Unparen(expr).(*ast.Ident); ok {
		return info.ObjectOf(id)
	}
	return nil
}

// wrapToolLoop finds the index declared by the traversal of the registry.
// Only a counted loop may explicitly advance it.
func wrapToolLoop(t *testing.T, body *ast.BlockStmt, toolsField types.Object, info *types.Info) (index *ast.Ident, source ast.Expr, advance *ast.IncDecStmt) {
	t.Helper()
	for _, stmt := range body.List {
		switch loop := stmt.(type) {
		case *ast.RangeStmt:
			if index != nil || loop.Tok != token.DEFINE || loop.Value != nil {
				t.Fatal("Registry.Wrap must traverse tools with a single index")
			}
			index, _ = loop.Key.(*ast.Ident)
			source = loop.X
		case *ast.ForStmt:
			init, ok := loop.Init.(*ast.AssignStmt)
			cond, condOK := loop.Cond.(*ast.BinaryExpr)
			post, postOK := loop.Post.(*ast.IncDecStmt)
			if index != nil || !ok || init.Tok != token.DEFINE || len(init.Lhs) != 1 || len(init.Rhs) != 1 || !condOK || cond.Op != token.LSS || !postOK || post.Tok != token.INC {
				t.Fatal("Registry.Wrap must traverse tools with a single increasing index")
			}
			start := info.Types[init.Rhs[0]].Value
			if start == nil || start.Kind() != constant.Int || constant.Sign(start) != 0 {
				t.Fatal("Registry.Wrap must traverse tools from index zero")
			}
			index, _ = init.Lhs[0].(*ast.Ident)
			size, ok := cond.Y.(*ast.CallExpr)
			if index == nil || objectOfIdent(cond.X, info) != info.ObjectOf(index) || objectOfIdent(post.X, info) != info.ObjectOf(index) ||
				!ok || objectOfIdent(size.Fun, info) != types.Universe.Lookup("len") || len(size.Args) != 1 {
				t.Fatal("Registry.Wrap must bound its index by the number of tools")
			}
			source, advance = size.Args[0], post
		}
	}
	sel, ok := source.(*ast.SelectorExpr)
	if index == nil || info.Defs[index] == nil || !ok || info.ObjectOf(sel.Sel) != toolsField {
		t.Fatal("Registry.Wrap must traverse Registry.tools with its own index")
	}
	return index, source, advance
}

// checkRegistryWrapInvariants uses fail-closed go/types on internal/tools to
// verify that (*tools.Registry).Wrap only mutates the single named tool (its
// parameter 0) in r.unchecked, r.handlers, and r.tools, never calls itself or
// arbitrary helper mutators, and never touches sibling tools.
func checkRegistryWrapInvariants(t *testing.T, pkgInfo packageExportInfo) {
	t.Helper()
	fset := token.NewFileSet()
	var files []*ast.File
	for _, p := range pkgInfo.toolsFiles {
		file, err := parser.ParseFile(fset, filepath.Join(pkgInfo.toolsDir, p), nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}
	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		exportPath, ok := pkgInfo.exports[path]
		if !ok {
			return nil, fmt.Errorf("no compiled export for %s", path)
		}
		return os.Open(exportPath)
	})
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: imp}
	pkg, err := conf.Check("github.com/shatim-ops/evo-cli/internal/tools", fset, files, info)
	if err != nil {
		t.Fatalf("fail-closed go/types check of internal/tools failed: %v", err)
	}

	regObj := pkg.Scope().Lookup("Registry")
	toolObj := pkg.Scope().Lookup("Tool")
	if regObj == nil || toolObj == nil {
		t.Fatal("go/types: Registry or Tool not found in internal/tools")
	}
	regNamed := regObj.Type().(*types.Named)
	regStruct := regNamed.Underlying().(*types.Struct)
	toolStruct := toolObj.Type().(*types.Named).Underlying().(*types.Struct)

	structField := func(st *types.Struct, owner, name string) types.Object {
		for i := range st.NumFields() {
			if f := st.Field(i); f.Name() == name {
				return f
			}
		}
		t.Fatalf("go/types: %s.%s not found", owner, name)
		return nil
	}
	regMethod := func(name string) types.Object {
		for i := range regNamed.NumMethods() {
			if m := regNamed.Method(i); m.Name() == name {
				return m
			}
		}
		t.Fatalf("go/types: (*Registry).%s not found", name)
		return nil
	}

	uncheckedField := structField(regStruct, "Registry", "unchecked")
	handlersField := structField(regStruct, "Registry", "handlers")
	toolsField := structField(regStruct, "Registry", "tools")
	toolNameField := structField(toolStruct, "Tool", "Name")
	toolHandlerField := structField(toolStruct, "Tool", "Handler")
	wrapMethod := regMethod("Wrap")
	lookupMethod := regMethod("Lookup")
	budgetedMethod := regMethod("budgeted")
	outerFunc := pkg.Scope().Lookup("outer")
	markAlwaysFunc := pkg.Scope().Lookup("markAlways")
	if outerFunc == nil || markAlwaysFunc == nil {
		t.Fatal("go/types: outer or markAlways not found in internal/tools")
	}

	var wrapDecl *ast.FuncDecl
	for _, file := range files {
		for _, d := range file.Decls {
			fn, ok := d.(*ast.FuncDecl)
			if ok && fn.Body != nil && info.Defs[fn.Name] == wrapMethod {
				if wrapDecl != nil {
					t.Fatal("go/types: duplicate (*Registry).Wrap declaration")
				}
				wrapDecl = fn
			}
		}
	}
	if wrapDecl == nil {
		t.Fatal("go/types: (*Registry).Wrap declaration not found")
	}

	nameParam := paramObjectAt(wrapDecl, 0, info)
	wrapParam := paramObjectAt(wrapDecl, 1, info)
	if nameParam == nil || wrapParam == nil {
		t.Fatal("go/types: (*Registry).Wrap parameters not resolved")
	}

	receiver := wrapMethod.Type().(*types.Signature).Recv()
	index, loopSource, advance := wrapToolLoop(t, wrapDecl.Body, toolsField, info)
	indexObj := info.ObjectOf(index)
	isToolField := func(expr ast.Expr, field types.Object) bool {
		sel, ok := expr.(*ast.SelectorExpr)
		if !ok || info.ObjectOf(sel.Sel) != field {
			return false
		}
		idx, ok := sel.X.(*ast.IndexExpr)
		if !ok || objectOfIdent(idx.Index, info) != indexObj {
			return false
		}
		table, ok := idx.X.(*ast.SelectorExpr)
		return ok && info.ObjectOf(table.Sel) == toolsField && objectOfIdent(table.X, info) == receiver
	}
	isNameGuard := func(expr ast.Expr) bool {
		cmp, ok := expr.(*ast.BinaryExpr)
		return ok && cmp.Op == token.EQL &&
			(isToolField(cmp.X, toolNameField) && objectOfIdent(cmp.Y, info) == nameParam ||
				isToolField(cmp.Y, toolNameField) && objectOfIdent(cmp.X, info) == nameParam)
	}

	uncheckedWrites, handlersWrites, toolsHandlerWrites := 0, 0, 0
	ast.PreorderStack(wrapDecl.Body, nil, func(n ast.Node, stack []ast.Node) bool {
		if len(stack) == 0 {
			return true
		}
		parent := stack[len(stack)-1]
		var grandparent ast.Node
		if len(stack) >= 2 {
			grandparent = stack[len(stack)-2]
		}
		switch node := n.(type) {
		case *ast.Ident:
			obj := info.ObjectOf(node)
			if info.Defs[node] != nil && node != index && (node.Name == nameParam.Name() || node.Name == index.Name) {
				t.Errorf("%s: Registry.Wrap shadows %s", fset.Position(node.Pos()), node.Name)
			}
			if (obj == nameParam || obj == indexObj) && node != index && writtenThroughParens(node, stack) &&
				(advance == nil || ast.Unparen(advance.X) != node) {
				t.Errorf("%s: Registry.Wrap modifies or takes the address of %s", fset.Position(node.Pos()), node.Name)
			}
			if obj == receiver {
				if sel, ok := parent.(*ast.SelectorExpr); !ok || sel.X != node {
					t.Errorf("%s: Registry.Wrap aliases or replaces its receiver", fset.Position(node.Pos()))
				}
			}
		case *ast.CallExpr:
			callee := objectOfIdent(node.Fun, info)
			if callee == wrapParam || callee == outerFunc || callee == markAlwaysFunc {
				break
			}
			if callee == types.Universe.Lookup("len") && advance != nil && len(node.Args) == 1 && node.Args[0] == loopSource {
				break
			}
			sel, ok := node.Fun.(*ast.SelectorExpr)
			if !ok || (info.ObjectOf(sel.Sel) != lookupMethod && info.ObjectOf(sel.Sel) != budgetedMethod) {
				t.Errorf("%s: Registry.Wrap calls an unexpected function", fset.Position(node.Pos()))
			}
		case *ast.SelectorExpr:
			switch info.ObjectOf(node.Sel) {
			case wrapMethod:
				t.Errorf("%s: Registry.Wrap must not call Wrap recursively", fset.Position(node.Pos()))
			case handlersField, uncheckedField:
				idx, ok := parent.(*ast.IndexExpr)
				if !ok || idx.X != node || objectOfIdent(idx.Index, info) != nameParam || objectOfIdent(node.X, info) != receiver {
					t.Errorf("%s: Registry.Wrap accesses %s outside its name parameter", fset.Position(node.Pos()), node.Sel.Name)
					break
				}
				assign, ok := grandparent.(*ast.AssignStmt)
				if ok && assign.Tok == token.ASSIGN && len(assign.Lhs) == 1 && assign.Lhs[0] == idx &&
					len(stack) == 3 && stack[0] == wrapDecl.Body {
					if info.ObjectOf(node.Sel) == handlersField {
						handlersWrites++
					} else {
						uncheckedWrites++
					}
					break
				}
				if info.ObjectOf(node.Sel) == uncheckedField {
					switch use := grandparent.(type) {
					case *ast.AssignStmt:
						if slices.Contains(use.Rhs, ast.Expr(idx)) {
							return true
						}
					case *ast.CallExpr:
						if slices.Contains(use.Args, ast.Expr(idx)) {
							return true
						}
					}
				}
				t.Errorf("%s: Registry.Wrap uses %s outside its table update", fset.Position(node.Pos()), node.Sel.Name)
			case toolsField:
				if node == loopSource && objectOfIdent(node.X, info) == receiver {
					break
				}
				idx, ok := parent.(*ast.IndexExpr)
				field, fieldOK := grandparent.(*ast.SelectorExpr)
				if !ok || idx.X != node || !fieldOK || field.X != idx || len(stack) < 3 {
					t.Errorf("%s: Registry.Wrap aliases or changes Registry.tools", fset.Position(node.Pos()))
					break
				}
				use := stack[len(stack)-3]
				if cmp, ok := use.(*ast.BinaryExpr); ok && isToolField(field, toolNameField) && isNameGuard(cmp) {
					break
				}
				assign, ok := use.(*ast.AssignStmt)
				if ok && assign.Tok == token.ASSIGN && len(assign.Lhs) == 1 && assign.Lhs[0] == field && isToolField(field, toolHandlerField) &&
					len(stack) >= 5 {
					block := stack[len(stack)-4]
					if guard, ok := stack[len(stack)-5].(*ast.IfStmt); ok && guard.Body == block && isNameGuard(guard.Cond) {
						toolsHandlerWrites++
						break
					}
				}
				t.Errorf("%s: Registry.Wrap uses Registry.tools outside the named tool guard or its Handler assignment", fset.Position(node.Pos()))
			}
		}
		return true
	})

	if uncheckedWrites != 1 || handlersWrites != 1 || toolsHandlerWrites != 1 {
		t.Fatalf("go/types (*tools.Registry).Wrap invariant self-check: want exactly 1 write each to unchecked/handlers/tools.Handler, got %d/%d/%d",
			uncheckedWrites, handlersWrites, toolsHandlerWrites)
	}
}

// Build constraints can hide policy changes from the type-checked package.
// Inspect the remaining sources (including package initializers) for access to
// the policy tables and handler installation paths.
func checkInactivePolicyFiles(t *testing.T, active []string, fset *token.FileSet, imp types.Importer) {
	t.Helper()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || slices.Contains(active, name) {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		// Resolve import qualifiers where possible. References to declarations
		// from another build may be unresolved; all syntax is still checked.
		info := &types.Info{Uses: map[*ast.Ident]types.Object{}}
		config := types.Config{Importer: imp, Error: func(error) {}}
		_, _ = config.Check("github.com/shatim-ops/evo-cli/internal/mcp", fset, []*ast.File{file}, info)
		ast.PreorderStack(file, nil, func(n ast.Node, stack []ast.Node) bool {
			switch node := n.(type) {
			case *ast.SelectorExpr:
				switch node.Sel.Name {
				case "Wrap":
					if pkg, ok := objectOfIdent(node.X, info).(*types.PkgName); ok && pkg.Imported().Path() == "github.com/shatim-ops/evo-cli/internal/errors" {
						return false
					}
				case "handlers", "unchecked", "gated", "httpApplied", "reg", "Tools":
					t.Errorf("%s: build-excluded file accesses %s", fset.Position(node.Pos()), node.Sel.Name)
				case "Handler":
					if writtenThroughParens(node, stack) {
						t.Errorf("%s: build-excluded file changes Handler", fset.Position(node.Pos()))
					}
				}
			case *ast.Ident:
				switch node.Name {
				case "redactSecrets", "wrapHandler", "Wrap", "restrict", "HTTPRestrictions", "HTTPSecretFields", "HTTPNonSecretFields":
					t.Errorf("%s: build-excluded file references %s", fset.Position(node.Pos()), node.Name)
				}
			case *ast.CompositeLit:
				switch typ := ast.Unparen(node.Type).(type) {
				case *ast.Ident:
					if typ.Name == "Server" || (typ.Name == "Tool" && info.Uses[typ] != nil && info.Uses[typ].Pkg().Path() == "github.com/shatim-ops/evo-cli/internal/tools") {
						t.Errorf("%s: build-excluded file constructs %s", fset.Position(node.Pos()), typ.Name)
					}
				case *ast.SelectorExpr:
					if typ.Sel.Name == "Tool" {
						t.Errorf("%s: build-excluded file constructs a Tool", fset.Position(node.Pos()))
					}
				}
			case *ast.KeyValueExpr:
				if key, ok := node.Key.(*ast.Ident); ok {
					switch key.Name {
					case "Handler":
						if field := info.Uses[key]; field != nil && field.Pkg() != nil && field.Pkg().Path() != "github.com/shatim-ops/evo-cli/internal/tools" {
							break
						}
						fallthrough
					case "handlers", "unchecked", "gated", "httpApplied", "reg":
						t.Errorf("%s: build-excluded file initializes %s", fset.Position(node.Pos()), key.Name)
					}
				}
			}
			return true
		})
	}
}

// checkPolicyTypeInvariants uses fail-closed go/types with real compiled
// imports to verify that:
//   - only NewWithRegistry/wrapHandler/handleToolCall touch mcp.Server.handlers,
//     SetReadOnly/wrapHandler touch mcp.Server.gated, restrict touches
//     mcp.Server.httpApplied, and restrictSecrets touches redactSecrets;
//   - (*Server).wrapHandler is called exactly once (in restrict, with its tool
//     parameter) and (*tools.Registry).Wrap is called exactly once (in
//     wrapHandler, with its name parameter) and only mutates its named tool;
//   - every (*Server).restrict call names a closed HTTPRestrictions ID and an
//     explicitly declared tool (or AllTools range over s.reg.Tools());
//   - unrelated structs sharing field names (e.g. sample.handlers) and local
//     map[string]tools.Tool tables do not trip the check, while any unresolved
//     sensitive selector fails closed.
func checkPolicyTypeInvariants(t *testing.T) {
	t.Helper()
	pkgInfo := loadPackageExports(t)
	checkRegistryWrapInvariants(t, pkgInfo)
	fset := token.NewFileSet()
	var files []*ast.File
	for _, p := range pkgInfo.mcpFiles {
		file, err := parser.ParseFile(fset, p, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		files = append(files, file)
	}

	imp := importer.ForCompiler(fset, "gc", func(path string) (io.ReadCloser, error) {
		exportPath, ok := pkgInfo.exports[path]
		if !ok {
			return nil, fmt.Errorf("no compiled export for %s", path)
		}
		return os.Open(exportPath)
	})
	checkInactivePolicyFiles(t, pkgInfo.mcpFiles, fset, imp)
	info := &types.Info{
		Types:      map[ast.Expr]types.TypeAndValue{},
		Defs:       map[*ast.Ident]types.Object{},
		Uses:       map[*ast.Ident]types.Object{},
		Selections: map[*ast.SelectorExpr]*types.Selection{},
	}
	conf := types.Config{Importer: imp}
	pkg, err := conf.Check("github.com/shatim-ops/evo-cli/internal/mcp", fset, files, info)
	if err != nil {
		t.Fatalf("fail-closed go/types check of internal/mcp failed: %v", err)
	}

	serverObj := pkg.Scope().Lookup("Server")
	if serverObj == nil {
		t.Fatal("go/types: Server type not found in package mcp")
	}
	serverNamed, ok := serverObj.Type().(*types.Named)
	if !ok {
		t.Fatalf("go/types: Server is %T, want *types.Named", serverObj.Type())
	}
	serverStruct, ok := serverNamed.Underlying().(*types.Struct)
	if !ok {
		t.Fatalf("go/types: Server underlying is %T, want *types.Struct", serverNamed.Underlying())
	}
	fieldObj := func(name string) types.Object {
		for i := range serverStruct.NumFields() {
			if f := serverStruct.Field(i); f.Name() == name {
				return f
			}
		}
		t.Fatalf("go/types: Server.%s field not found", name)
		return nil
	}
	methodObj := func(named *types.Named, name string) types.Object {
		for i := range named.NumMethods() {
			if m := named.Method(i); m.Name() == name {
				return m
			}
		}
		t.Fatalf("go/types: %s.%s method not found", named.Obj().Name(), name)
		return nil
	}

	var toolsWrapMethod types.Object
	var toolsToolObj types.Object
	var toolsToolHandlerField types.Object
	for _, imported := range pkg.Imports() {
		if imported.Path() == "github.com/shatim-ops/evo-cli/internal/tools" {
			regObj := imported.Scope().Lookup("Registry")
			if regObj == nil {
				t.Fatal("go/types: tools.Registry not found")
			}
			regNamed, ok := regObj.Type().(*types.Named)
			if !ok {
				t.Fatalf("go/types: tools.Registry is %T", regObj.Type())
			}
			toolsWrapMethod = methodObj(regNamed, "Wrap")

			toolsToolObj = imported.Scope().Lookup("Tool")
			if toolsToolObj == nil {
				t.Fatal("go/types: tools.Tool not found")
			}
			toolNamed, ok := toolsToolObj.Type().(*types.Named)
			if !ok {
				t.Fatalf("go/types: tools.Tool is %T", toolsToolObj.Type())
			}
			toolStruct, ok := toolNamed.Underlying().(*types.Struct)
			if !ok {
				t.Fatalf("go/types: tools.Tool underlying is %T", toolNamed.Underlying())
			}
			for i := range toolStruct.NumFields() {
				if f := toolStruct.Field(i); f.Name() == "Handler" {
					toolsToolHandlerField = f
					break
				}
			}
		}
	}
	if toolsWrapMethod == nil || toolsToolHandlerField == nil {
		t.Fatal("go/types: (*tools.Registry).Wrap or tools.Tool.Handler not found in imports")
	}

	handlersField := fieldObj("handlers")
	gatedField := fieldObj("gated")
	httpAppliedField := fieldObj("httpApplied")
	regField := fieldObj("reg")
	wrapHandlerMethod := methodObj(serverNamed, "wrapHandler")
	restrictMethod := methodObj(serverNamed, "restrict")
	redactSecretsFunc := pkg.Scope().Lookup("redactSecrets")
	restrictionFunc := pkg.Scope().Lookup("restriction")
	toolHandlerType := pkg.Scope().Lookup("toolHandler")
	if redactSecretsFunc == nil || restrictionFunc == nil || toolHandlerType == nil {
		t.Fatal("go/types: required mcp symbols (redactSecrets, restriction, toolHandler) not found")
	}

	restrictionsByID := map[string]Restriction{}
	for _, r := range HTTPRestrictions {
		restrictionsByID[r.ID] = r
	}

	isServerType := func(typ types.Type) bool {
		if typ == nil {
			return false
		}
		typ = types.Unalias(typ)
		if ptr, ok := typ.(*types.Pointer); ok {
			typ = types.Unalias(ptr.Elem())
		}
		named, ok := typ.(*types.Named)
		return ok && named.Obj() == serverObj
	}

	isToolsToolType := func(typ types.Type) bool {
		if typ == nil {
			return false
		}
		typ = types.Unalias(typ)
		if ptr, ok := typ.(*types.Pointer); ok {
			typ = types.Unalias(ptr.Elem())
		}
		named, ok := typ.(*types.Named)
		return ok && named.Obj() == toolsToolObj
	}

	sensitiveSelectorNames := map[string]bool{
		"handlers":    true,
		"gated":       true,
		"httpApplied": true,
		"reg":         true,
		"wrapHandler": true,
		"restrict":    true,
		"Wrap":        true,
		"Handler":     true,
	}

	seen := map[string]bool{}
	wrapHandlerCallsInRestrict := 0
	regWrapCallsInWrapHandler := 0
	handlersWritesInWrapHandler := 0
	restrictCalls := 0

	for _, file := range files {
		var stack []ast.Node
		ast.Inspect(file, func(n ast.Node) bool {
			if n == nil {
				stack = stack[:len(stack)-1]
				return false
			}
			var parent, grandparent ast.Node
			if len(stack) > 0 {
				parent = stack[len(stack)-1]
			}
			if len(stack) > 1 {
				grandparent = stack[len(stack)-2]
			}
			var enclosingDecl *ast.FuncDecl
			enclosingFn := ""
			for i := len(stack) - 1; i >= 0; i-- {
				if fd, ok := stack[i].(*ast.FuncDecl); ok {
					enclosingDecl = fd
					enclosingFn = fd.Name.Name
					break
				}
			}

			switch node := n.(type) {
			case *ast.CompositeLit:
				if isToolsToolType(info.Types[node].Type) {
					t.Errorf("%s: %s constructs a tools.Tool literal directly", fset.Position(node.Pos()), enclosingFn)
				}
				if isServerType(info.Types[node].Type) {
					for _, elt := range node.Elts {
						kv, ok := elt.(*ast.KeyValueExpr)
						if !ok {
							if enclosingFn != "NewWithRegistry" {
								t.Errorf("%s: unkeyed Server literal in %s", fset.Position(elt.Pos()), enclosingFn)
							}
							continue
						}
						keyIdent, ok := kv.Key.(*ast.Ident)
						if !ok {
							continue
						}
						switch info.Uses[keyIdent] {
						case handlersField:
							seen["handlers:"+enclosingFn] = true
							if enclosingFn != "NewWithRegistry" {
								t.Errorf("%s: %s initializes Server.handlers outside NewWithRegistry", fset.Position(kv.Pos()), enclosingFn)
							}
						case gatedField:
							seen["gated:"+enclosingFn] = true
							if enclosingFn != "SetReadOnly" {
								t.Errorf("%s: %s initializes Server.gated outside SetReadOnly", fset.Position(kv.Pos()), enclosingFn)
							}
						case httpAppliedField:
							t.Errorf("%s: %s initializes Server.httpApplied in composite literal", fset.Position(kv.Pos()), enclosingFn)
						case regField:
							if enclosingFn != "NewWithRegistry" {
								t.Errorf("%s: %s initializes Server.reg outside NewWithRegistry", fset.Position(kv.Pos()), enclosingFn)
							}
						}
					}
				}
			case *ast.IndexExpr:
				if isToolsToolType(info.Types[node].Type) && writtenThroughParens(node, stack) && !isStrictlyMapContainer(info.TypeOf(node.X)) {
					t.Errorf("%s: %s mutates or takes address of a tools.Tool element outside a map", fset.Position(node.Pos()), enclosingFn)
				}
			case *ast.SelectorExpr:
				sel := info.Selections[node]
				if sel == nil {
					// Fail closed on any unresolved sensitive selector that is
					// not a package-qualified reference (e.g. clierrors.Wrap).
					if sensitiveSelectorNames[node.Sel.Name] {
						pkgQualified := false
						if xIdent, ok := node.X.(*ast.Ident); ok {
							_, pkgQualified = info.Uses[xIdent].(*types.PkgName)
						}
						if !pkgQualified {
							t.Errorf("%s: unresolved selector .%s in %s (fail-closed)", fset.Position(node.Pos()), node.Sel.Name, enclosingFn)
						}
					}
					break
				}
				switch sel.Obj() {
				case handlersField:
					seen["handlers:"+enclosingFn] = true
					switch enclosingFn {
					case "NewWithRegistry":
						idx, ok := parent.(*ast.IndexExpr)
						assign, assignOK := grandparent.(*ast.AssignStmt)
						if !ok || idx.X != node || !assignOK || len(assign.Lhs) != 1 || assign.Lhs[0] != idx || len(assign.Rhs) != 1 {
							t.Errorf("%s: NewWithRegistry uses Server.handlers outside direct table population", fset.Position(node.Pos()))
							break
						}
						keySel, keyOK := idx.Index.(*ast.SelectorExpr)
						keyIdent, identOK := func() (*ast.Ident, bool) {
							if !keyOK || keySel.Sel.Name != "Name" {
								return nil, false
							}
							id, ok := keySel.X.(*ast.Ident)
							return id, ok
						}()
						if !identOK || !isRangeOverRegTools(stack, info.Uses[keyIdent], regField, info) || !isDirectToolHandlerWrap(assign.Rhs[0], toolHandlerType, info) {
							t.Errorf("%s: NewWithRegistry writes Server.handlers with non-standard key or wrapped handler", fset.Position(assign.Pos()))
						}
					case "wrapHandler":
						idx, ok := parent.(*ast.IndexExpr)
						assign, assignOK := grandparent.(*ast.AssignStmt)
						nameParam := paramObjectAt(enclosingDecl, 0, info)
						keyIdent, keyOK := func() (*ast.Ident, bool) {
							if !ok {
								return nil, false
							}
							id, ok := idx.Index.(*ast.Ident)
							return id, ok
						}()
						if !ok || idx.X != node || !assignOK || len(assign.Lhs) != 1 || assign.Lhs[0] != idx || len(assign.Rhs) != 1 ||
							!keyOK || info.Uses[keyIdent] != nameParam || !isDirectToolHandlerWrap(assign.Rhs[0], toolHandlerType, info) {
							t.Errorf("%s: wrapHandler writes Server.handlers outside its name parameter mirror", fset.Position(node.Pos()))
							break
						}
						handlersWritesInWrapHandler++
					case "handleToolCall":
						idx, ok := parent.(*ast.IndexExpr)
						if !ok || idx.X != node || isWriteContext(idx, grandparent) {
							t.Errorf("%s: handleToolCall uses Server.handlers outside read-only lookup", fset.Position(node.Pos()))
						}
					default:
						t.Errorf("%s: %s references Server.handlers outside NewWithRegistry/wrapHandler/handleToolCall (no aliasing or direct mutation allowed)", fset.Position(node.Pos()), enclosingFn)
					}
				case gatedField:
					seen["gated:"+enclosingFn] = true
					switch enclosingFn {
					case "SetReadOnly":
						// Allowed: map init (s.gated = map[...]{}) or H11 loop entry (s.gated[t.Name] = inner).
						if assign, ok := parent.(*ast.AssignStmt); ok && len(assign.Lhs) == 1 && assign.Lhs[0] == node {
							break
						}
						idx, ok := parent.(*ast.IndexExpr)
						keySel, keyOK := func() (*ast.SelectorExpr, bool) {
							if !ok {
								return nil, false
							}
							s, ok := idx.Index.(*ast.SelectorExpr)
							return s, ok
						}()
						keyIdent, identOK := func() (*ast.Ident, bool) {
							if !keyOK || keySel.Sel.Name != "Name" {
								return nil, false
							}
							id, ok := keySel.X.(*ast.Ident)
							return id, ok
						}()
						if !ok || idx.X != node || !identOK || !isRangeOverRegTools(stack, info.Uses[keyIdent], regField, info) {
							t.Errorf("%s: SetReadOnly uses Server.gated outside H11 loop", fset.Position(node.Pos()))
						}
					case "wrapHandler":
						idx, ok := parent.(*ast.IndexExpr)
						nameParam := paramObjectAt(enclosingDecl, 0, info)
						keyIdent, keyOK := func() (*ast.Ident, bool) {
							if !ok {
								return nil, false
							}
							id, ok := idx.Index.(*ast.Ident)
							return id, ok
						}()
						if !ok || idx.X != node || isWriteContext(idx, grandparent) || !keyOK || info.Uses[keyIdent] != nameParam {
							t.Errorf("%s: wrapHandler uses Server.gated outside lookup of its name parameter", fset.Position(node.Pos()))
						}
					default:
						t.Errorf("%s: %s references Server.gated outside SetReadOnly/wrapHandler", fset.Position(node.Pos()), enclosingFn)
					}
				case httpAppliedField:
					seen["httpApplied:"+enclosingFn] = true
					if enclosingFn != "restrict" {
						t.Errorf("%s: %s references Server.httpApplied outside restrict", fset.Position(node.Pos()), enclosingFn)
					}
				case wrapHandlerMethod:
					seen["wrapHandler:"+enclosingFn] = true
					if enclosingFn != "restrict" {
						t.Errorf("%s: %s references Server.wrapHandler; only restrict may (HTTPRestrictions)", fset.Position(node.Pos()), enclosingFn)
						break
					}
					call, ok := parent.(*ast.CallExpr)
					toolParam := paramObjectAt(enclosingDecl, 1, info)
					arg0, arg0OK := func() (*ast.Ident, bool) {
						if !ok || call.Fun != node || len(call.Args) != 2 {
							return nil, false
						}
						id, ok := call.Args[0].(*ast.Ident)
						return id, ok
					}()
					if !arg0OK || info.Uses[arg0] != toolParam {
						t.Errorf("%s: restrict calls Server.wrapHandler with tool argument other than its tool parameter", fset.Position(node.Pos()))
						break
					}
					wrapHandlerCallsInRestrict++
				case toolsWrapMethod:
					seen["reg.Wrap:"+enclosingFn] = true
					if enclosingFn != "wrapHandler" {
						t.Errorf("%s: %s references (*tools.Registry).Wrap; only wrapHandler may (HTTPRestrictions)", fset.Position(node.Pos()), enclosingFn)
						break
					}
					call, ok := parent.(*ast.CallExpr)
					nameParam := paramObjectAt(enclosingDecl, 0, info)
					arg0, arg0OK := func() (*ast.Ident, bool) {
						if !ok || call.Fun != node || len(call.Args) != 2 {
							return nil, false
						}
						id, ok := call.Args[0].(*ast.Ident)
						return id, ok
					}()
					if !arg0OK || info.Uses[arg0] != nameParam {
						t.Errorf("%s: wrapHandler calls (*tools.Registry).Wrap with tool argument other than its name parameter", fset.Position(node.Pos()))
						break
					}
					regWrapCallsInWrapHandler++
				case restrictMethod:
					restrictCalls++
					call, ok := parent.(*ast.CallExpr)
					if !ok || call.Fun != node || len(call.Args) != 3 {
						t.Errorf("%s: %s uses Server.restrict outside a direct 3-argument call", fset.Position(node.Pos()), enclosingFn)
						break
					}
					id, idOK := stringConstValue(call.Args[0], info)
					if !idOK {
						t.Errorf("%s: %s calls Server.restrict with non-constant restriction ID", fset.Position(call.Pos()), enclosingFn)
						break
					}
					r, exists := restrictionsByID[id]
					if !exists {
						t.Errorf("%s: %s calls Server.restrict with unknown ID %q", fset.Position(call.Pos()), enclosingFn, id)
						break
					}
					toolArg := call.Args[1]
					validTool := false
					if litTool, ok := stringConstValue(toolArg, info); ok {
						validTool = r.AllTools || slices.Contains(r.Tools, litTool)
					} else if toolIdent, ok := toolArg.(*ast.Ident); ok {
						validTool = isRangeOverRestrictionTools(stack, info.Uses[toolIdent], id, restrictionFunc, info)
					} else if toolSel, ok := toolArg.(*ast.SelectorExpr); ok && toolSel.Sel.Name == "Name" && r.AllTools {
						if loopIdent, ok := toolSel.X.(*ast.Ident); ok {
							validTool = isRangeOverRegTools(stack, info.Uses[loopIdent], regField, info)
						}
					}
					if r.GatewayTools && id == "H18" && enclosingFn == "DisableHTTPModules" {
						// Require the registry iteration and a direct positive guard
						// on precisely the iteration variable used for the name.
						validTool = false
						if sel, ok := toolArg.(*ast.SelectorExpr); ok && sel.Sel.Name == "Name" {
							obj := objectOfIdent(sel.X, info)
							for i, ancestor := range stack {
								guard, ok := ancestor.(*ast.IfStmt)
								if !ok || i+1 >= len(stack) || stack[i+1] != guard.Body {
									continue
								}
								pred, ok := guard.Cond.(*ast.CallExpr)
								if ok && len(pred.Args) == 1 && objectOfIdent(pred.Fun, info) == pkg.Scope().Lookup("gatewayTool") &&
									objectOfIdent(pred.Args[0], info) == obj && isRangeOverRegTools(stack, obj, regField, info) {
									validTool = true
								}
							}
						}
					}
					if !validTool {
						t.Errorf("%s: %s calls Server.restrict(%q, ...) with undeclared or dynamic tool outside closed list", fset.Position(call.Pos()), enclosingFn, id)
					}
				case toolsToolHandlerField:
					seen["tool.Handler:"+enclosingFn] = true
					if writtenThroughParens(node, stack) {
						t.Errorf("%s: %s mutates or takes address of tools.Tool.Handler", fset.Position(node.Pos()), enclosingFn)
					}
				case regField:
					outerSel, ok := parent.(*ast.SelectorExpr)
					call, callOK := grandparent.(*ast.CallExpr)
					if !ok || outerSel.X != node || !callOK || call.Fun != outerSel {
						t.Errorf("%s: %s references Server.reg outside a direct method call (no aliasing allowed)", fset.Position(node.Pos()), enclosingFn)
					}
				}
			case *ast.Ident:
				if info.Uses[node] == redactSecretsFunc {
					seen["redactSecrets:"+enclosingFn] = true
					if enclosingFn != "restrictSecrets" {
						t.Errorf("%s: %s references redactSecrets; only restrictSecrets may (HTTPRestrictions)", fset.Position(node.Pos()), enclosingFn)
					}
				}
			}

			stack = append(stack, n)
			return true
		})
	}

	if wrapHandlerCallsInRestrict != 1 {
		t.Errorf("restrict must call Server.wrapHandler exactly once (got %d)", wrapHandlerCallsInRestrict)
	}
	if regWrapCallsInWrapHandler != 1 {
		t.Errorf("wrapHandler must call (*tools.Registry).Wrap exactly once (got %d)", regWrapCallsInWrapHandler)
	}
	if handlersWritesInWrapHandler != 1 {
		t.Errorf("wrapHandler must write Server.handlers exactly once (got %d)", handlersWritesInWrapHandler)
	}
	if restrictCalls < 9 {
		t.Errorf("go/types invariant self-check: expected at least 9 Server.restrict calls, observed %d", restrictCalls)
	}
	for _, want := range []string{
		"handlers:NewWithRegistry",
		"handlers:wrapHandler",
		"handlers:handleToolCall",
		"gated:SetReadOnly",
		"gated:wrapHandler",
		"httpApplied:restrict",
		"wrapHandler:restrict",
		"reg.Wrap:wrapHandler",
		"redactSecrets:restrictSecrets",
		"tool.Handler:NewWithRegistry",
		"tool.Handler:wrapHandler",
	} {
		if !seen[want] {
			t.Fatalf("go/types invariant self-check: expected access %q was not observed", want)
		}
	}
}

// REQ-9 (spec.md): HTTP mode differs from stdio only as HTTPRestrictions
// lists, and docs/mcp.md lists the same. A new wrap, a new disabled tool or
// masking outside the list fails here.
func TestHTTPPolicy_ClosedList(t *testing.T) {
	ids := map[string]bool{}
	reg := newTestServer(t).reg
	for i, r := range HTTPRestrictions {
		if want := fmt.Sprintf("H%d", i+1); r.ID != want {
			t.Errorf("entry %d: ID %s, want %s (in order, no gaps)", i, r.ID, want)
		}
		ids[r.ID] = true
		if r.Summary == "" || r.Where == "" || r.Symbol == "" {
			t.Errorf("%s: Summary, Where and Symbol are required", r.ID)
		}
		if r.GatewayTools != (r.ID == "H18") || r.GatewayTools && (r.AllTools || len(r.Tools) > 0) {
			t.Errorf("%s: only H18 must wrap exactly the gateway tools", r.ID)
		}
		if r.AllTools && len(r.Tools) > 0 {
			t.Errorf("%s: AllTools and Tools", r.ID)
		}
		for _, n := range r.Tools {
			if _, ok := reg.Lookup(n); !ok {
				t.Errorf("%s: no tool %s", r.ID, n)
			}
		}
		// The code the entry names exists and still holds the symbol.
		src, err := os.ReadFile(filepath.Join("..", "..", r.Where))
		if err != nil {
			t.Errorf("%s: %v", r.ID, err)
		} else if !strings.Contains(string(src), r.Symbol) {
			t.Errorf("%s: %s has no %q", r.ID, r.Where, r.Symbol)
		}
	}
	if !matchesPattern(restriction("H8").Summary, fmt.Sprintf(`at most %d tool calls at once`, httpMaxToolCalls)) {
		t.Errorf("H8 does not name the limit %d: %s", httpMaxToolCalls, restriction("H8").Summary)
	}
	if httpMaxBody%(1<<20) != 0 {
		t.Errorf("httpMaxBody %d is not a whole number of MiB", httpMaxBody)
	}
	if maxMessageSize%(1<<20) != 0 {
		t.Errorf("maxMessageSize %d is not a whole number of MiB", maxMessageSize)
	}
	if httpMaxBody >= maxMessageSize {
		t.Errorf("httpMaxBody %d must stay below stdio maxMessageSize %d (H12)", httpMaxBody, maxMessageSize)
	}
	if !matchesPattern(restriction("H12").Summary, fmt.Sprintf(`request body over %d MiB gets 413`, httpMaxBody>>20)) {
		t.Errorf("H12 does not bind the HTTP limit %d MiB to request body: %s", httpMaxBody>>20, restriction("H12").Summary)
	}
	if !matchesPattern(restriction("H12").Summary, fmt.Sprintf(`over stdio a line may hold %d MiB([^0-9]|$)`, maxMessageSize>>20)) {
		t.Errorf("H12 does not bind the stdio limit %d MiB to stdio lines: %s", maxMessageSize>>20, restriction("H12").Summary)
	}
	if tools.MCPCallBudget%time.Second != 0 {
		t.Errorf("MCPCallBudget %v is not a whole number of seconds", tools.MCPCallBudget)
	}
	budgetSec := int(tools.MCPCallBudget / time.Second)
	if !matchesPattern(restriction("H14").Summary, fmt.Sprintf(`wait budget is ~%d s \(MCPCallBudget\)`, budgetSec)) {
		t.Errorf("H14 does not bind the default budget %d s: %s", budgetSec, restriction("H14").Summary)
	}
	if !matchesPattern(restriction("H14").Summary, fmt.Sprintf(`wait_seconds takes at most %d([^0-9]|$)`, budgetSec)) {
		t.Errorf("H14 does not bind wait_seconds limit %d: %s", budgetSec, restriction("H14").Summary)
	}
	if !matchesPattern(restriction("H14").Summary, fmt.Sprintf(`wait=true waits at most %d s([^a-zA-Z0-9]|$)`, budgetSec)) {
		t.Errorf("H14 does not bind async delete wait limit %d s: %s", budgetSec, restriction("H14").Summary)
	}
	checkStdioLineLimit(t)
	checkRegistryWrapIsolation(t)

	// The handlers: exactly the listed wraps are applied, and every tool
	// behaves as listed across both entry points (registry and real JSON-RPC
	// tools/call) in all combinations of transport, --allow-secret-export, and
	// --read-only.
	originalBinaryAvailable := binaryAvailable
	t.Cleanup(func() { binaryAvailable = originalBinaryAvailable })
	for _, setup := range []struct{ http, allow, readOnly bool }{
		{false, false, false},
		{true, false, false},
		{true, true, false},
		{false, false, true},
		{true, false, true},
		{true, true, true},
	} {
		name := fmt.Sprintf("http=%v allow-secret-export=%v read-only=%v", setup.http, setup.allow, setup.readOnly)
		t.Run(name, func(t *testing.T) {
			s := newTestServer(t)
			if got := s.reg.CallBudget(); got != tools.MCPCallBudget {
				t.Errorf("call budget %v, want %v (H14)", got, tools.MCPCallBudget)
			}
			reached := map[string]int{}
			registered := s.reg.Tools()
			for i, tool := range registered {
				toolName := tool.Name
				s.wrapHandler(toolName, func(tools.Handler) tools.Handler {
					return func(_ context.Context, args map[string]any) (string, bool) {
						reached[toolName]++
						b, _ := json.Marshal(map[string]any{
							"probe":    toolName,
							"password": "policy-probe-value",
							"arg_keys": sortedKeys(args),
						})
						return string(b), false
					}
				})
				// Wrap rebuilds the same outer closure each time. Give the
				// two public entry points a distinct forwarding function so
				// even a transparent replacement changes their code pointer.
				next := registered[i].Handler
				forward := func(ctx context.Context, args map[string]any) (string, bool) { return next(ctx, args) }
				registered[i].Handler = forward
				s.handlers[toolName] = forward
			}
			before := handlerPointers(s)
			if setup.readOnly {
				s.SetReadOnly()
			}
			if setup.http {
				h := NewHTTPHandler(s, HTTPOptions{AllowSecretExport: setup.allow})
				if got := cap(h.calls); got != httpMaxToolCalls {
					t.Errorf("HTTP concurrency semaphore cap %d, want %d (H8)", got, httpMaxToolCalls)
				}
				if !setup.allow && !setup.readOnly {
					checkHTTPBodyLimit(t, h)
				}
				h.Close()
			}
			got := slices.Clone(s.httpApplied)
			slices.Sort(got)
			want := restrictionsFor(s, setup.http, setup.allow, setup.readOnly)
			if !slices.Equal(got, want) {
				t.Errorf("applied\n%v\nwant\n%v", got, want)
			}
			wrapped := map[string]bool{}
			for _, entry := range want {
				_, tool, _ := strings.Cut(entry, " ")
				wrapped[tool] = true
			}
			after := handlerPointers(s)
			for name, old := range before {
				current, ok := after[name]
				if !ok || (current.registry != old.registry) != wrapped[name] || (current.dispatch != old.dispatch) != wrapped[name] {
					t.Errorf("%s handler changed: registry=%v dispatch=%v, listed=%v", name, current.registry != old.registry, current.dispatch != old.dispatch, wrapped[name])
				}
			}
			checkReadOnlyList(t, s, setup.http, setup.readOnly)
			checkPolicyCalls(t, s, setup.http, setup.allow, setup.readOnly, reached)
		})
	}

	// In the code, handlers are wrapped only through restrict, mcp.Server's
	// dispatch/gate/restriction tables cannot be mutated or aliased outside
	// registration, and results are masked only through H7.
	checkPolicyTypeInvariants(t)

	// docs/mcp.md: one row per entry, nothing more, naming the entry's tools,
	// numeric limits, and the masked fields.
	doc, err := os.ReadFile(filepath.Join("..", "..", "docs", "mcp.md"))
	if err != nil {
		t.Fatal(err)
	}
	rows := map[string]string{}
	for _, m := range regexp.MustCompile(`(?m)^\| (H\d+) \|(.*)$`).FindAllStringSubmatch(string(doc), -1) {
		if _, dup := rows[m[1]]; dup {
			t.Errorf("docs/mcp.md: two rows %s", m[1])
		}
		rows[m[1]] = m[2]
	}
	for id := range rows {
		if !ids[id] {
			t.Errorf("docs/mcp.md has %s, HTTPRestrictions does not", id)
		}
	}
	for _, r := range HTTPRestrictions {
		row, ok := rows[r.ID]
		if !ok {
			t.Errorf("docs/mcp.md: no row %s", r.ID)
			continue
		}
		for _, n := range r.Tools {
			if !strings.Contains(row, "`"+n+"`") {
				t.Errorf("docs/mcp.md row %s does not name `%s`", r.ID, n)
			}
		}
	}
	if !matchesPattern(rows["H8"], fmt.Sprintf(`не больше %d вызовов инструментов одновременно`, httpMaxToolCalls)) {
		t.Errorf("docs/mcp.md row H8 does not bind the limit %d: %s", httpMaxToolCalls, rows["H8"])
	}
	if !matchesPattern(rows["H12"], fmt.Sprintf(`тело запроса\s*[—-]\s*до %d МБ(?:[^а-яА-ЯёЁa-zA-Z0-9]|$)`, httpMaxBody>>20)) {
		t.Errorf("docs/mcp.md row H12 does not bind the HTTP limit %d МБ to request body: %s", httpMaxBody>>20, rows["H12"])
	}
	if !matchesPattern(rows["H12"], fmt.Sprintf(`по stdio строка\s*[—-]\s*до %d МБ(?:[^а-яА-ЯёЁa-zA-Z0-9]|$)`, maxMessageSize>>20)) {
		t.Errorf("docs/mcp.md row H12 does not bind the stdio limit %d МБ to stdio line: %s", maxMessageSize>>20, rows["H12"])
	}
	if !matchesPattern(rows["H14"], fmt.Sprintf(`бюджет ожидания облака по умолчанию\s*[—-]\s*около %d с(?:[^а-яА-ЯёЁa-zA-Z0-9]|$)`, budgetSec)) {
		t.Errorf("docs/mcp.md row H14 does not bind the default budget %d с: %s", budgetSec, rows["H14"])
	}
	if !matchesPattern(rows["H14"], fmt.Sprintf("`wait_seconds`\\s+ограничен %d с(?:[^а-яА-ЯёЁa-zA-Z0-9]|$)", budgetSec)) {
		t.Errorf("docs/mcp.md row H14 does not bind wait_seconds limit %d с: %s", budgetSec, rows["H14"])
	}
	for _, w := range []string{"HTTPRestrictions", "HTTPSecretFields", "HTTPNonSecretFields", "`redacted`"} {
		if !strings.Contains(string(doc), w) {
			t.Errorf("docs/mcp.md does not mention %s", w)
		}
	}
	for _, f := range HTTPSecretFields {
		if !strings.Contains(string(doc), "`"+f.Name+"`") {
			t.Errorf("docs/mcp.md does not list the root `%s`", f.Name)
		}
	}
	// The exceptions: each is a row of the docs table of HTTPNonSecretFields,
	// and the table has no others.
	const excHeader = "| Исключение | Инструменты | Почему не секрет |"
	exc := map[string]bool{}
	_, table, ok := strings.Cut(string(doc), excHeader+"\n")
	if !ok {
		t.Errorf("docs/mcp.md: no table %q", excHeader)
	}
	row := regexp.MustCompile("^\\| `([A-Za-z_]+)` \\|")
	for _, line := range strings.Split(table, "\n") {
		line = strings.TrimLeft(line, " ") // the table may sit in a list item
		if !strings.HasPrefix(line, "|") {
			break
		}
		if m := row.FindStringSubmatch(line); m != nil {
			exc[m[1]] = true
		}
	}
	for _, f := range HTTPNonSecretFields {
		if !exc[f.Name] {
			t.Errorf("docs/mcp.md: no row `%s` in the table of HTTPNonSecretFields", f.Name)
		}
		delete(exc, f.Name)
		if f.Why == "" {
			t.Errorf("%s: no reason", f.Name)
		}
		if strings.HasPrefix(f.Name, "_") != f.Suffix {
			t.Errorf("%s: a suffix is written with a leading _, a whole key without", f.Name)
		}
	}
	for n := range exc {
		t.Errorf("docs/mcp.md lists the exception `%s`, HTTPNonSecretFields does not", n)
	}
}

// redactedOf returns the "redacted" field of a JSON result (nil if absent).
func redactedOf(t *testing.T, text string) []string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("not a JSON object: %s", text)
	}
	raw, ok := m["redacted"]
	if !ok {
		return nil
	}
	list, ok := raw.([]any)
	if !ok {
		t.Fatalf("redacted is not a list: %s", text)
	}
	out := []string{}
	for _, x := range list {
		s, ok := x.(string)
		if !ok {
			t.Fatalf("redacted holds a non-string: %s", text)
		}
		out = append(out, s)
	}
	return out
}

// Q5 (spec.md §8): a masked result names the masked fields in redacted —
// paths, not values; a result with nothing masked is left as the tool wrote
// it, and stdio or --allow-secret-export never adds the field.
func TestSec_RedactedListsMaskedFields(t *testing.T) {
	results := map[string]string{
		"pg_users":     `{"users":[{"name":"a","password":"pw-a"},{"name":"b","password":"pw-b"}],"cluster":{"admin":{"rootPassword":"pw-r"}}}`,
		"kafka_get":    `{"id":"k","name":"n","status":"RUNNING"}`,
		"cert_get":     `{"id":"c","privateKeyPem":"-----BEGIN PRIVATE KEY-----x","private_key_id":"kid"}`,
		"stack_status": `{"vm":{"password":"pw-vm"},"redacted":["earlier.token"]}`,
		"redis_list":   `[{"id":"r","password":"pw-list"}]`,
		"logs":         `password=plain text, not JSON`,
	}
	newServer := func() *Server {
		s := newTestServer(t)
		for name, text := range results {
			fakeResult(s, name, text)
		}
		return s
	}
	s := newServer()
	s.restrictForHTTP(false)

	want := map[string][]string{
		"pg_users":     {"cluster.admin.rootPassword", "users[].password"},
		"cert_get":     {"privateKeyPem"},
		"stack_status": {"vm.password"}, // the tool's own redacted is replaced, not merged (RP-2)
	}
	for name, paths := range want {
		text, _ := call(s, name, nil)
		if got := redactedOf(t, text); !slices.Equal(got, paths) {
			t.Errorf("%s: redacted %v, want %v: %s", name, got, paths, text)
		}
		for _, v := range []string{"pw-a", "pw-b", "pw-r", "BEGIN PRIVATE KEY", "pw-vm"} {
			if strings.Contains(text, v) {
				t.Errorf("%s leaks %s: %s", name, v, text)
			}
		}
	}
	if text, _ := call(s, "cert_get", nil); !strings.Contains(text, `"kid"`) {
		t.Errorf("cert_get: private_key_id is an id, not a key: %s", text)
	}
	// Nothing to mask: byte for byte the tool's answer, no redacted.
	if text, _ := call(s, "kafka_get", nil); text != results["kafka_get"] {
		t.Errorf("kafka_get changed: %s", text)
	}
	// A list result is masked; it has no object to carry redacted.
	if text, _ := call(s, "redis_list", nil); strings.Contains(text, "pw-list") || !json.Valid([]byte(text)) {
		t.Errorf("redis_list: %s", text)
	}
	// Text that is not JSON is not touched (as before).
	if text, _ := call(s, "logs", nil); text != results["logs"] {
		t.Errorf("logs changed: %s", text)
	}

	for _, srv := range []*Server{func() *Server { s := newServer(); s.restrictForHTTP(true); return s }(), newServer()} {
		if text, _ := call(srv, "pg_users", nil); text != results["pg_users"] {
			t.Errorf("stdio / --allow-secret-export changed the result: %s", text)
		}
	}
}

// Every root of HTTPSecretFields, in the spellings an API uses and anywhere
// in the key, is masked over HTTP, in every tool's result; so are the
// fields the tools are known to return. Unknown fields of the cloud are
// masked by default: a leak costs more than a mask too many.
func TestSec_KnownSecretFieldsMasked(t *testing.T) {
	camel := func(s string) string {
		parts := strings.Split(s, "_")
		for i := 1; i < len(parts); i++ {
			parts[i] = strings.ToUpper(parts[i][:1]) + parts[i][1:]
		}
		return strings.Join(parts, "")
	}
	for _, f := range HTTPSecretFields {
		keys := []string{f.Name, camel(f.Name), strings.ToUpper(f.Name), strings.ReplaceAll(f.Name, "_", "-")}
		if !f.Exact {
			keys = append(keys, "admin_"+f.Name, "db"+camel("_"+f.Name), f.Name+"_pem", camel(f.Name)+"Base64",
				f.Name+"_hash", "new_"+f.Name+"_confirm", f.Name+"s", f.Name+"_2", f.Name+"_old", camel(f.Name)+"Temp",
				f.Name+"_expires_at_raw", f.Name+"expiresat")
		}
		for _, k := range keys {
			if !secretKey(k) {
				t.Errorf("%s (%s) is not masked", k, f.Name)
			}
		}
	}
	for _, k := range []string{
		"password_new", "new_password_confirm", "root_password_1", "passwordTemp", "passwords",
		"private_key_2", "secret_old", "password_expires_at_raw", "passwordreset", "secret_path",
		"accessToken", "idToken", "admin_api_key", "client_secret", "secretKey", "secret_key", "TOKEN", "Token",
	} {
		if !secretKey(k) {
			t.Errorf("%s is not masked", k)
		}
	}

	// Lists and objects under a credential key: every string and number
	// inside (Cursor review 21.10, RP-3).
	unknown := `{"passwords":["S3cret-a","S3cret-b"],"secret_old":{"v":"S3cret-c","n":[1000000004,"S3cret-d"],"updated_at":"S3cret-e"},"private_key_2":"S3cret-f","count":2}`
	got := redactSecrets("kafka_get", unknown, httpWording)
	if strings.Contains(got, "S3cret") {
		t.Errorf("unknown credential fields leak: %s", got)
	}
	if want := []string{"passwords[]", "private_key_2", "secret_old.n[]", "secret_old.updated_at", "secret_old.v"}; !slices.Equal(redactedOf(t, got), want) {
		t.Errorf("redacted %v, want %v", redactedOf(t, got), want)
	}
	if strings.Contains(got, "1000000004") || !strings.Contains(got, `"count": 2`) {
		t.Errorf("a number under a credential key is masked, one under another key is not: %s", got)
	}

	// Results as the tools build them (internal/tools), and cloud objects
	// with credentials the API might send.
	known := map[string]string{
		"deploy_apply": `{"vm_id":"v","public_ip":"1.2.3.4","ssh":"ssh user1@1.2.3.4","password":"S3cret-VM"}`,
		"pg_get":       `{"id":"p","users":[{"name":"u","password":"S3cret-PG"}]}`,
		"redis_get":    `{"id":"r","password":"S3cret-RD"}`,
		"kafka_get":    `{"id":"k","users":[{"user_name":"u","userPassword":"S3cret-KF"}]}`,
		"k8s_get":      `{"id":"c","auth":{"client_secret":"S3cret-OIDC","id_token":"S3cret-ID","accessToken":"S3cret-AT"}}`,
		"s3_buckets":   `{"credentials":{"access_key":"AK","secret_access_key":"S3cret-S3","secretKey":"S3cret-S3b"}}`,
		"vm_get":       `{"id":"v","metadata":{"admin_password":"S3cret-MD","linux_password":"S3cret-LX"}}`,
		"ar_get":       `{"id":"a","token":"S3cret-TK","api_key":"S3cret-AK"}`,
	}
	s := newTestServer(t)
	for name, text := range known {
		fakeResult(s, name, text)
	}
	s.restrictForHTTP(false)
	for name := range known {
		text, _ := call(s, name, nil)
		if strings.Contains(text, "S3cret") {
			t.Errorf("%s over HTTP leaks a credential: %s", name, text)
		}
		if len(redactedOf(t, text)) == 0 {
			t.Errorf("%s: no redacted field: %s", name, text)
		}
	}
	if text, _ := call(s, "s3_buckets", nil); !strings.Contains(text, `"AK"`) {
		t.Errorf("access_key is an id, not a secret: %s", text)
	}
}

// camelWords writes "_expires_at" as "ExpiresAt".
func camelWords(s string) string {
	out := ""
	for _, w := range strings.Split(strings.Trim(s, "_"), "_") {
		out += strings.ToUpper(w[:1]) + w[1:]
	}
	return out
}

// The exceptions of HTTPNonSecretFields stay: a key with a root whose value
// is not a credential (an id, a timestamp, a policy, a flag, a page cursor).
func TestSec_NonSecretFieldsKept(t *testing.T) {
	for _, f := range HTTPNonSecretFields {
		if f.Container || !f.Suffix {
			continue
		}
		for _, k := range []string{"password" + f.Name, "secret" + strings.ToUpper(f.Name), "privateKey" + camelWords(f.Name), "api-key" + strings.ReplaceAll(f.Name, "_", "-")} {
			if secretKey(k) {
				t.Errorf("%s (%s) is masked", k, f.Name)
			}
		}
	}
	for _, k := range []string{
		"password_expires_at", "passwordExpiresAt", "PASSWORD_EXPIRES_AT", "passwordPolicy", "password_updated_at", "password_created_at",
		"private_key_id", "privateKeyAlgorithm", "private_key_alg", "secret_key_id", "secretKeyID", "client_secret_expires_at",
		"secret_id", "secret_ids", "secret_name", "secret_ref", "secret_version", "access_token_type", "token_kind",
		"password_length", "password_status", "password_enabled", "password_required", "password_set",
		"next_page_token", "nextPageToken", "page_token", "pageToken", "verification_token", "token_expires_at", "token_source",
		"kubeconfig", "access_key", "key_id", "name", "id",
	} {
		if secretKey(k) {
			t.Errorf("%s is masked", k)
		}
	}

	// Secret Manager answers metadata under secret / secrets: kept for its
	// tools, masked for any other tool (whose object might hold a value).
	list := `{"secrets":[{"id":"1","name":"db","path":"app/db","description":"d"}]}`
	if got := redactSecrets("secret_list", list, httpWording); got != list {
		t.Errorf("secret_list metadata masked: %s", got)
	}
	created := `{"secret":{"id":"1","path":"app/db"},"status":"created"}`
	if got := redactSecrets("secret_create", created, httpWording); got != created {
		t.Errorf("secret_create metadata masked: %s", got)
	}
	if got := redactSecrets("secret_create", `{"secret":"S3cret-x"}`, httpWording); strings.Contains(got, "S3cret") {
		t.Errorf("a string under secret is a credential even for secret_create: %s", got)
	}
	if got := redactSecrets("secret_list", `{"secrets":["S3cret-y"]}`, httpWording); strings.Contains(got, "S3cret") {
		t.Errorf("strings under secrets are credentials: %s", got)
	}
	if got := redactSecrets("kafka_get", `{"secret":{"value":"S3cret-z"}}`, httpWording); strings.Contains(got, "S3cret") {
		t.Errorf("the Secret Manager exception holds outside its tools: %s", got)
	}
	const kubeconfig = `{"auth":"cloudlogin exec-plugin (must be installed)","kubeconfig":"apiVersion: v1\nusers:\n- name: u\n  user:\n    exec:\n      command: cloudlogin\n"}`
	s := newTestServer(t)
	fakeResult(s, "k8s_kubeconfig", kubeconfig)
	s.restrictForHTTP(false)
	if text, _ := call(s, "k8s_kubeconfig", map[string]any{"cluster_id": "00000000-0000-4000-8000-000000000001", "embed_token": false}); text != kubeconfig {
		t.Errorf("k8s_kubeconfig embed_token=false (the HTTP alternative, no credentials inside) changed: %s", text)
	}
}
