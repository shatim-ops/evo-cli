// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

type pgDeleteResponse struct {
	name              string
	status            int
	contentType, body string
	refused           bool
}

// A FAILED read alone says nothing about whether the DELETE took effect.
// Exercise both a first send (beginIntent) and a continuation of an earlier
// delete (cutSendOf and settleHeld) through the public tool handler.
func TestPGDeleteFailedIntent(t *testing.T) {
	msg := deleteRefusals["pg_delete"].states[0].message
	message := func(s string) string { return fmt.Sprintf(`{"code":9,"message":%q}`, s) }
	for _, tc := range []pgDeleteResponse{
		{"exact message", 500, "application/json", message(msg), true},
		{"exact raw", 500, "text/plain", "\t" + msg + "\r\n", true},
		{"message suffix", 500, "application/json", message(msg + " (retry)"), false},
		{"raw prefix", 500, "text/plain", "proxy: " + msg, false},
		{"wrong status", 503, "application/json", message(msg), false},
		{"HTML", 500, "text/html", "<html>" + msg + "</html>", false},
		{"empty", 500, "text/plain", "", false},
		{"lost response", 0, "", "", false},
	} {
		for _, surface := range []string{"cli", "mcp"} {
			for _, prior := range []string{"fresh", "held"} {
				t.Run(tc.name+"/"+surface+"/"+prior, func(t *testing.T) {
					checkPGDeleteIntent(t, tc, msg, surface, prior == "held")
				})
			}
		}
	}
}

func checkPGDeleteIntent(t *testing.T, tc pgDeleteResponse, msg, surface string, held bool) {
	var deletes atomic.Int32
	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != "/v1/clusters/"+liveID || req.URL.RawQuery != "" {
			t.Errorf("unexpected target %s", req.URL)
		}
		switch req.Method {
		case http.MethodGet:
			return jsonResponse(200, map[string]any{"id": liveID, "name": liveName, "project_id": dbaasProject, "status": "FAILED"}), nil
		case http.MethodDelete:
			deletes.Add(1)
			if tc.status == 0 {
				return nil, io.EOF
			}
			resp := jsonResponse(tc.status, tc.body)
			resp.Header.Set("Content-Type", tc.contentType)
			return resp, nil
		default:
			t.Errorf("unexpected method %s", req.Method)
			return nil, io.EOF
		}
	})
	root := t.TempDir()
	r := newDeleteRegressionRegistry(t, rt, root)
	dir := intent.Dir(root)
	ctx := t.Context()
	if surface == "cli" {
		ctx = WithCaller(ctx, &Caller{JSON: true})
	} else {
		ctx = WithConsentSession(ctx, "mcp:pg-delete")
	}

	confirmed := map[string]any{"id": liveID, "confirmed": true}
	// Seed only the earlier operation. All DELETEs below use the real gate.
	var original intent.Intent
	if held {
		end, err := r.beginIntent(ctx, "pg_delete", confirmed)
		if err != nil {
			t.Fatal(err)
		}
		end(`{"status":"deleting","next_tool":"pg_delete","next_args":{"id":"` + liveID + `"}}`)
		left := intent.Pending(dir)
		if len(left) != 1 || !left[0].Held || !left[0].CutSend.IsZero() {
			t.Fatalf("expected one uncut held delete before continuation, got %d records", len(left))
		}
		original = left[0]
	}

	checkIntent := func() {
		t.Helper()
		left := intent.Pending(dir)
		if !held && tc.refused {
			if len(left) != 0 {
				t.Fatalf("definite refusal left %d intents", len(left))
			}
			return
		}
		if len(left) != 1 || left[0].Tool != "pg_delete" || left[0].Target != "id="+liveID {
			t.Fatalf("want one pending delete of this cluster, got %d records", len(left))
		}
		in := left[0]
		if held {
			if !in.Held || in.ID != original.ID || !in.StartedAt.Equal(original.StartedAt) || in.CutSend.IsZero() != tc.refused {
				t.Fatalf("want original held intent with CutSend set=%v, got held=%v, cut=%v", !tc.refused, in.Held, !in.CutSend.IsZero())
			}
		} else if !in.Sent || in.InFlight() || in.Held || in.Surface != surface {
			t.Fatalf("want a sent, ended %s intent, got surface=%s sent=%v inFlight=%v held=%v", surface, in.Surface, in.Sent, in.InFlight(), in.Held)
		}
	}

	send := func(wantDeletes int32) {
		t.Helper()
		m, text, bad := callNamedWithCtx(t, ctx, r, "pg_delete", confirmed)
		reason := clierrors.CodeAPIError
		if tc.status == 0 {
			reason = clierrors.CodeAPIUnreachable
		}
		if !bad || m["reason"] != reason || m["resource_status"] != "FAILED" || deletes.Load() != wantDeletes {
			t.Fatalf("want %s after %d DELETE(s), got %d: %s", reason, wantDeletes, deletes.Load(), text)
		}
		if m[apiRefusedField] != nil || m[apiStatusField] != nil {
			t.Fatalf("internal classification leaked: %s", text)
		}
		if got := strings.Contains(stringArg(m, "error"), "refused to delete the FAILED PostgreSQL cluster"); got != tc.refused {
			t.Fatalf("want explicit refusal=%v: %s", tc.refused, text)
		}
		if tc.refused {
			if strings.Contains(text, msg) || strings.Contains(text, "force flag") {
				t.Fatal("platform refusal leaked into the tool response")
			}
			if hint := stringArg(m, "hint"); !strings.Contains(hint, "console") || !strings.Contains(hint, "support") {
				t.Fatalf("refusal must point to the console and support: %q", hint)
			}
		} else if tc.body != "" && !slices.Contains(marked(m), "error") {
			t.Fatal("expected _untrusted to include error for a cloud response with a body")
		}
		checkIntent()
	}
	send(1)
	again, text, _ := callNamedWithCtx(t, ctx, r, "pg_delete", map[string]any{"id": liveID})
	if again["status"] != "confirmation_required" || deletes.Load() != 1 {
		t.Fatalf("repeat without consent: %d DELETEs, %s", deletes.Load(), text)
	}
	checkIntent()
	if tc.refused {
		send(2)
	}
}
