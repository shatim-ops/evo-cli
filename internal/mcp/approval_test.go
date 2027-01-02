// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// Every confirmation_required answer tells the agent that the approval is
// the user's; nothing else in the answer changes, numbers included.
func TestWithApprovalNote(t *testing.T) {
	in := `{"status":"confirmation_required","message":"call again with confirmed=true","will_create":{"disk_gb":12345678901234567}}`
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(withApprovalNoteFor("", nil, in)), &got); err != nil {
		t.Fatal(err)
	}
	if string(got["approval"]) != mustJSON(t, approvalNote) {
		t.Errorf("approval = %s", got["approval"])
	}
	var wc bytes.Buffer
	if err := json.Compact(&wc, got["will_create"]); err != nil || wc.String() != `{"disk_gb":12345678901234567}` {
		t.Errorf("will_create changed: %s", got["will_create"])
	}

	for _, keep := range []string{
		`{"status":"ok","note":"confirmation_required is not this"}`,
		`not json "confirmation_required"`,
		`{"status":"confirmation_required","approval":"own"}`,
	} {
		if out := withApprovalNoteFor("", nil, keep); out != keep {
			t.Errorf("withApprovalNoteFor(%s) = %s, want it unchanged", keep, out)
		}
	}
}

func TestWithApprovalNoteForDeployPreviewToken(t *testing.T) {
	withToken := `{"status":"confirmation_required","preview_token":"tok-123","will_deploy":{"project_id":"p"}}`
	var got map[string]any
	if err := json.Unmarshal([]byte(withApprovalNoteFor("deploy", nil, withToken)), &got); err != nil {
		t.Fatal(err)
	}
	approval, _ := got["approval"].(string)
	if approval != approvalNoteDeployPreview {
		t.Fatalf("deploy preview approval = %q, want %q", approval, approvalNoteDeployPreview)
	}
	if !strings.Contains(approval, "confirmed=true") || !strings.Contains(approval, "preview_token") {
		t.Errorf("deploy preview approval %q must mention both confirmed=true and preview_token", approval)
	}

	withoutToken := `{"status":"confirmation_required","will_deploy":{"project_id":"p"}}`
	var gotNoTok map[string]any
	if err := json.Unmarshal([]byte(withApprovalNoteFor("deploy", nil, withoutToken)), &gotNoTok); err != nil {
		t.Fatal(err)
	}
	if gotNoTok["approval"] != approvalNote {
		t.Errorf("deploy without preview_token approval = %q, want standard approvalNote", gotNoTok["approval"])
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestD119_MCPStdioWaitApprovalNote(t *testing.T) {
	waitResp := `{"status":"confirmation_required","reason":"CONFIRMATION_REQUIRED","message":"wait 60 s","interrupted":{"read_tool":"snat_list","wait_seconds":60}}`
	recheckResp := `{"status":"confirmation_required","reason":"CONFIRMATION_REQUIRED","message":"The list check started before the cloud visibility window elapsed: check snat_list again before requesting a new confirmation.","interrupted":{"read_tool":"snat_list"}}`
	unverifiedResp := `{"status":"confirmation_required","reason":"CONFIRMATION_REQUIRED","message":"list unavailable","interrupted":{"read_tool":"dns_records"}}`
	goingOnResp := `{"status":"confirmation_required","reason":"CONFIRMATION_REQUIRED","message":"running","going_on":{"calls":1,"read":"snat_list"}}`
	actionableRetryResp := `{"status":"confirmation_required","reason":"CONFIRMATION_REQUIRED","message":"ask user","preview":{"resource":"SNAT"},"interrupted":{"read_tool":"snat_list","retry_confirmation":"tok-1"}}`

	for _, tc := range []struct {
		name           string
		payload        string
		wantApproval   string
		forbidPreviewQ bool
	}{
		{"visibility window wait", waitResp, waitApprovalNote, true},
		{"visibility window boundary recheck", recheckResp, waitApprovalNote, true},
		{"unverified list stop", unverifiedResp, waitApprovalNote, true},
		{"going on stop", goingOnResp, waitApprovalNote, true},
		{"actionable retry with preview and token", actionableRetryResp, approvalNote, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := newTestServer(t)
			// Use the registered source and parent of each recovery read.
			const id = "00000000-0000-4000-8000-000000000001"
			source := "snat_delete"
			args := map[string]any{"id": id}
			if strings.Contains(tc.payload, "dns_records") {
				source = "dns_record_create"
				args = map[string]any{"zone_id": id}
			}
			s.handlers[source] = func(context.Context, map[string]any) (string, bool) {
				return tc.payload, true
			}
			rpc := roundTrip(t, s, mustJSON(t, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call", "params": map[string]any{"name": source, "arguments": args}}))
			res, _ := rpc["result"].(map[string]any)
			if isErr, _ := res["isError"].(bool); !isErr {
				t.Fatalf("D119: expected isError=true on stdio transport, got %v", rpc)
			}
			content, _ := res["content"].([]any)
			if len(content) == 0 {
				t.Fatalf("D119: empty content in stdio response: %v", rpc)
			}
			item, _ := content[0].(map[string]any)
			text, _ := item["text"].(string)
			var body map[string]any
			if err := json.Unmarshal([]byte(text), &body); err != nil {
				t.Fatalf("D119: decode tool text %q: %v", text, err)
			}
			gotApproval, _ := body["approval"].(string)
			if gotApproval != tc.wantApproval {
				t.Fatalf("D119: approval=%q, want %q", gotApproval, tc.wantApproval)
			}
			if tc.forbidPreviewQ && (strings.Contains(gotApproval, "Show this preview") || strings.Contains(gotApproval, "ask for explicit approval")) {
				t.Fatalf("D119: wait/unverified stop asked to show preview and request approval: %q", gotApproval)
			}
		})
	}
}

func TestD119_MCPDocsWaitExampleMatchesStdioApproval(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "mcp.md"))
	if err != nil {
		t.Fatalf("read docs/mcp.md: %v", err)
	}
	mcpText := strings.ReplaceAll(string(raw), "\r\n", "\n")
	_, after, ok := strings.Cut(mcpText, "\n## Подтверждения\n")
	if !ok {
		t.Fatalf("docs/mcp.md missing section \"## Подтверждения\"")
	}
	section, _, _ := strings.Cut(after, "\n## ")

	var docApproval string
	for _, block := range strings.Split(section, "```json\n")[1:] {
		body, _, ok := strings.Cut(block, "\n```")
		if !ok {
			continue
		}
		var obj map[string]any
		if json.Unmarshal([]byte(body), &obj) != nil {
			continue
		}
		if interrupted, _ := obj["interrupted"].(map[string]any); interrupted != nil && interrupted["wait_seconds"] != nil {
			docApproval, _ = obj["approval"].(string)
			break
		}
	}
	if docApproval == "" {
		t.Fatalf("docs/mcp.md \"## Подтверждения\" missing wait_seconds JSON example with approval")
	}
	if docApproval != waitApprovalNote {
		t.Fatalf("docs/mcp.md wait approval example drifted from stdio waitApprovalNote:\ngot:  %q\nwant: %q", docApproval, waitApprovalNote)
	}
}

func TestApprovalForPendingCreateAndSubnet(t *testing.T) {
	for _, tc := range []struct{ tool, payload, want string }{
		{"pg_create", `{"status":"confirmation_required","repeat_of":{"id":"a"},"next_tool":"pg_list"}`, "Do not retry"},
		{"subnet_delete", `{"status":"confirmation_required","target":{"id":"a"}}`, "subnet_id=target.id"},
	} {
		s := newTestServer(t)
		s.handlers[tc.tool] = func(context.Context, map[string]any) (string, bool) { return tc.payload, true }
		params := `{"name":"` + tc.tool + `","arguments":{}}`
		rpc := roundTrip(t, s, `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":`+params+`}`)
		m, failed := decodeToolResult(t, rpc)
		check := func(m map[string]any, failed bool) {
			t.Helper()
			note, _ := m["approval"].(string)
			if !failed || !strings.Contains(note, tc.want) || tc.tool == "pg_create" && strings.Contains(note, "confirmed=true") {
				t.Errorf("%s: %q", tc.tool, note)
			}
		}
		check(m, failed)
		handler := s.handlers[tc.tool]
		h := NewHTTPHandler(s, HTTPOptions{})
		s.handlers[tc.tool] = handler
		resp, _ := h.dispatch(t.Context(), h.newSession(), &rpcRequest{JSONRPC: "2.0", Method: "tools/call", ID: json.RawMessage("1"), Params: json.RawMessage(params)})
		h.Close()
		data, err := json.Marshal(resp)
		if err != nil {
			t.Fatal(err)
		}
		var result map[string]any
		if err := json.Unmarshal(data, &result); err != nil {
			t.Fatal(err)
		}
		check(decodeToolResult(t, result))
	}
}
