// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// An unchecked preview is informational. Confirmation requires a readable
// list, and a verified change of name must still request fresh consent.
func TestDeployNewVMFloatingIPList(t *testing.T) {
	for _, surface := range []string{"cli", "cli_token", "stdio"} {
		run := func(clean bool, cause string, row int) {
			t.Run(fmt.Sprintf("%s/clean_preview=%t/%s", surface, clean, cause), func(t *testing.T) {
				checkDeployNewVMFloatingIPList(t, surface, clean, cause, row)
			})
		}
		for _, clean := range []bool{false, true} {
			for row := range 3 {
				run(clean, fmt.Sprintf("conflict_%d", row+1), row)
			}
			run(clean, "http_500", -1)
		}
		run(true, "name_taken", -1)
	}
}

// The first cleanReads requests return an empty list. The real Compute
// adapter handles the response, including retries, on the fake transport.
func stubFloatingIPList(t *testing.T, w parityWorld, name, cause string, row int, cleanReads int32) *httpBindingRoundTripper {
	t.Helper()
	available := map[string]any{"id": parityRecordedFIP, "name": name, "ip_address": "203.0.113.12", "state": "available"}
	inUse := map[string]any{"id": parityRecordedFIP, "name": name, "ip_address": "203.0.113.12", "state": "in_use", "vm": map[string]any{"id": parityVM}}
	rt := &httpBindingRoundTripper{}
	rt.fipListResp = func(n int32) (int, any) {
		if n <= cleanReads {
			return http.StatusOK, map[string]any{"items": []any{}, "total": 0}
		}
		switch cause {
		case "http_500":
			return http.StatusInternalServerError, map[string]any{"message": "list failed"}
		case "name_taken":
			return http.StatusOK, map[string]any{"items": []any{inUse}, "total": 1}
		}
		rows := []any{available, available, available}
		rows[row] = inUse
		return http.StatusOK, map[string]any{"items": rows, "total": len(rows)}
	}
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips" {
			return rt.RoundTrip(r)
		}
		return nil, nil
	}
	compute := newComputeAdapter(&http.Client{Transport: w.rt}, "")
	base := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := base(o)
		if err == nil {
			e.Cloud = destroyAddressList{e.Cloud, compute}
		}
		return e, err
	}
	t.Cleanup(func() {
		toolEngine = base
		if writes := w.rt.takeWrites(); len(writes) != 0 {
			t.Errorf("unexpected cloud writes: %v", writes)
		}
	})
	return rt
}

func checkDeployNewVMFloatingIPList(t *testing.T, surface string, clean bool, cause string, row int) {
	w := withParityWorld(t)
	writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n    ports: ['8080:80']\n")
	name := provision.DefaultBootFIPName("evo-" + filepathBase(w.dir))
	var cleanReads int32
	if clean {
		cleanReads = 1
	}
	rt := stubFloatingIPList(t, w, name, cause, row, cleanReads)

	checkName := func(preview any, want string, checked bool) {
		t.Helper()
		fields := make(map[string]string)
		params(preview, func(k, v string) { fields[k] = v })
		gotChecked := fields["floating_ip_name_checked"] != "false"
		if fields["floating_ip_name"] != want || gotChecked != checked {
			t.Errorf("expected floating IP %q (checked=%t), got %v", want, checked, fields)
		}
	}
	if surface != "stdio" {
		args := []string{"deploy", "--yes", "--json"}
		if surface == "cli_token" {
			newProcess()
			code, out, stderr := runCLI(t, "", "tools", "call", "deploy", "--json")
			wrapper, _ := parseObject(out)["preview"].(map[string]any)
			prev, _ := wrapper["details"].(map[string]any)
			token, _ := prev["preview_token"].(string)
			if code != clerrors.ExitConfirmationRequired || prev["update"] != false || !isValidDeployPreviewToken(token) {
				t.Fatalf("expected a new VM preview, exit %d: %s", code, stderr)
			}
			checkName(prev["preview"], name, clean)
			args = append(args, "--confirm-preview", token)
		}
		newProcess()
		code, _, stderr := runCLI(t, "", args...)
		env, ok := errorEnvelope(stderr)
		wantExit, wantReason := clerrors.ExitAPI, clerrors.CodeAPIError
		if cause == "name_taken" {
			wantExit, wantReason = clerrors.ExitConfirmationRequired, clerrors.CodeConfirmationRequired
			checkName(env.Details["preview"], provision.NextFIPName(name, 1), true)
		}
		if !ok || code != wantExit || env.Code != wantExit || env.Reason != wantReason {
			t.Errorf("exit %d, code %d, reason %q, want %d/%s: %s", code, env.Code, env.Reason, wantExit, wantReason, env.Message)
		}
	} else {
		srv := mcp.New(toolEngine, "test")
		declareStateDir(srv)
		prev, raw, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{})
		token := prev["preview_token"]
		if !failed || prev["status"] != "confirmation_required" || prev["update"] != false || !isValidDeployPreviewToken(token) {
			t.Fatalf("expected a new VM preview: %s", raw)
		}
		checkName(prev["preview"], name, clean)
		answer, raw, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": token})
		if cause == "name_taken" {
			if !failed || answer["status"] != "confirmation_required" || !isValidDeployPreviewToken(answer["preview_token"]) || answer["preview_token"] == token {
				t.Errorf("expected a fresh preview: %s", raw)
			}
			checkName(answer["preview"], provision.NextFIPName(name, 1), true)
		} else if !failed || answer["reason"] != clerrors.CodeAPIError || answer["status"] == "confirmation_required" || answer["preview_token"] != nil || answer["warning"] != nil {
			t.Errorf("expected API_ERROR without a new prompt, got isError=%t, reason=%v, status=%v, warning=%v", failed, answer["reason"], answer["status"], answer["warning"])
		}
	}
	if reads := rt.fipListCalls.Load(); reads < 2 {
		t.Errorf("expected preview and confirmation to read the list, got %d calls", reads)
	}
}
