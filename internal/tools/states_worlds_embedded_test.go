// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"io"
	"net/http"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
)

// The application itself is ready. Its current run can still block a
// deployment. Stop has the opposite rule and an idempotent canceled state.
var embeddedStateRows = map[string]map[string]string{
	"wf_app_update": {
		"pending": "USAGE", "running": "USAGE",
		"done": "updated", "canceled": "updated", "failed": "updated", "internal_error": "updated",
	},
	"wf_run_stop": {
		"pending": "accepted", "running": "accepted",
		"done": "USAGE", "canceled": "already_stopped", "failed": "USAGE", "internal_error": "USAGE",
	},
}

func init() { addStateRows(stateRowsOf, embeddedStateRows) }

func TestStates_EmbeddedRunStatus(t *testing.T) {
	for name, rows := range embeddedStateRows {
		for state, want := range rows {
			t.Run(name+"/"+state, func(t *testing.T) {
				rt := &stateWorldRT{handle: func(req *http.Request) (int, string) {
					resp, ok := gatewayworld.EmbeddedResponse(req, contractID)
					if !ok {
						t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
					}
					defer resp.Body.Close()
					raw, err := io.ReadAll(resp.Body)
					if err != nil {
						t.Fatal(err)
					}
					if req.Method != http.MethodGet {
						return resp.StatusCode, string(raw)
					}
					var card map[string]any
					if err := json.Unmarshal(raw, &card); err != nil {
						t.Fatal(err)
					}
					if name == "wf_app_update" {
						card["run"] = map[string]any{"status": state}
					} else if card["pipeline_id"] != nil {
						card["status"] = state
					}
					return resp.StatusCode, toJSON(card)
				}}
				tl, ok := stateWorldReg(t, rt).Lookup(name)
				if !ok {
					t.Fatal("operation missing from registry")
				}
				ctx := WithConsentSession(t.Context(), "mcp:stdio")
				args := contractArgs(tl)
				changes := want == "accepted" || want == "updated"
				for _, confirmed := range []bool{false, true} {
					if confirmed {
						args["confirmed"] = true
					}
					text, failed := tl.Handler(ctx, args)
					var out map[string]any
					if json.Unmarshal([]byte(text), &out) != nil {
						t.Fatal(text)
					}
					switch {
					case want == "USAGE":
						if !failed || out["reason"] != want || out["preview_id"] != nil {
							t.Fatalf("expected refusal before consent: %s", text)
						}
					case changes && !confirmed:
						if !failed || out["status"] != "confirmation_required" || stringArg(out, "preview_id") == "" {
							t.Fatalf("missing consent: %s", text)
						}
						args["preview_id"] = out["preview_id"]
					case failed || out["status"] != want:
						t.Fatalf("expected %s: %s", want, text)
					}
					writes := 0
					if confirmed && changes {
						writes = 1
					}
					if len(rt.snapshot()) == 0 || rt.writes() != writes {
						t.Fatalf("want a preflight and %d writes: %v", writes, rt.snapshot())
					}
				}
			})
		}
	}
}
