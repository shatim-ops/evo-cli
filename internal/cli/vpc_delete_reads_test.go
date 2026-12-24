// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

const deleteVPCID = "00000000-0000-4000-8000-00000000da11"
const deleteVPCOp = "00000000-0000-4000-8000-00000000da12"
const secondVPCProject = "00000000-0000-4000-8000-00000000da13"

type vpcDeleteWorld struct {
	mu       sync.Mutex
	replies  []string
	requests []string
}

func (w *vpcDeleteWorld) reset(replies ...string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.replies = replies
	w.requests = nil
}

func (w *vpcDeleteWorld) trace() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return strings.Join(w.requests, " ")
}

func setupVPCDelete(t *testing.T) *vpcDeleteWorld {
	t.Helper()
	setupCLI(t)
	saveProfile(t, "default", allowedProject)
	w := &vpcDeleteWorld{}
	old := httpretry.DefaultBase
	t.Cleanup(func() { httpretry.DefaultBase = old })
	httpretry.DefaultBase = cfgRTFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Hostname() != "vpc.api.cloud.ru" {
			return old.RoundTrip(r)
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch req := r.Method + " " + r.URL.Path; req {
		case "GET /v1/vpcs/" + deleteVPCID:
			w.requests = append(w.requests, "GET")
			reply := w.replies[0]
			if len(w.replies) > 1 {
				w.replies = w.replies[1:]
			}
			switch reply {
			case "conflict":
				fmt.Fprintf(rec, `{"id":%q,"status":"ACTIVE","project_id":%q,"projectId":%q}`, deleteVPCID, allowedProject, otherProject)
			case "other-id":
				fmt.Fprintf(rec, `{"id":%q,"status":"ACTIVE","projectId":%q}`, parityVM, allowedProject)
			case "second":
				fmt.Fprintf(rec, `{"id":%q,"status":"ACTIVE","project_id":%q}`, deleteVPCID, secondVPCProject)
			case "lost":
				return nil, io.ErrUnexpectedEOF
			case "403":
				rec.WriteHeader(403)
				fmt.Fprint(rec, `{"code":7,"message":"forbidden"}`)
			case "404":
				rec.WriteHeader(404)
				fmt.Fprint(rec, `{"code":5,"message":"not found"}`)
			default:
				project := allowedProject
				if reply == "foreign" {
					project = otherProject
					reply = "ACTIVE"
				}
				if reply == "unknown" {
					project = ""
					reply = "ACTIVE"
				}
				fmt.Fprintf(rec, `{"id":%q,"name":"test-vpc","status":%q,"projectId":%q}`, deleteVPCID, reply, project)
			}
		case "DELETE /v1/vpcs/" + deleteVPCID:
			w.requests = append(w.requests, "DELETE")
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, deleteVPCOp)
		case "GET /v1/vpcs/operations/" + deleteVPCOp:
			w.requests = append(w.requests, "poll")
			fmt.Fprintf(rec, `{"id":%q,"done":true}`, deleteVPCOp)
		default:
			w.requests = append(w.requests, req)
			rec.WriteHeader(400)
		}
		return rec.Result(), nil
	})
	return w
}

// Count physical VPC requests below httpretry. GET is the target card,
// poll is the operation (done on first read). The last reply repeats.
func TestVpcDeleteReads(t *testing.T) {
	for _, surface := range []string{"cli", "tools", "stdio", "http", "stdio-bound", "http-bound"} {
		t.Run(surface, func(t *testing.T) {
			w := setupVPCDelete(t)
			transport, bound := strings.CutSuffix(surface, "-bound")
			var allow []string
			reads := "GET"
			gone := "already_deleted"
			if bound {
				allow = []string{allowedProject, secondVPCProject}
				reads = "GET GET"
				gone = "NOT_FOUND"
			}
			var mcpCall toolCall
			if transport == "stdio" || transport == "http" {
				mcpCall = mcpTransports(t, allow)[transport]
			}

			// CLI --yes first calls the preview handler, then the confirmed one.
			// MCP sends only the requested call, on the same server as its preview.
			check := func(yes bool, want, requests string, replies ...string) map[string]any {
				t.Helper()
				w.reset(replies...)
				var m map[string]any
				var raw string
				wantCode := map[string]int{"confirmation_required": 3, "USAGE": 1, "API_ERROR": 5, "API_UNREACHABLE": 1, "NOT_FOUND": 4, "CONFIG_INVALID": 2}[want]
				if mcpCall != nil {
					args := map[string]any{"id": deleteVPCID}
					if yes {
						args["confirmed"] = true
					}
					a := mcpCall("vpc_delete", args)
					if a.rpcErr != "" || a.isErr != (wantCode != 0) {
						t.Errorf("%v confirmed=%t: %+v", replies, yes, a)
					}
					raw = a.text
					m = parseObject(raw)
				} else {
					newProcess()
					args := []string{"vpc", "delete", deleteVPCID, "--json"}
					if transport == "tools" {
						args = []string{"tools", "call", "vpc_delete", "--arg", "id=" + deleteVPCID, "--json"}
					}
					if yes {
						args = append(args, "--yes")
					}
					code, out, errOut := runCLI(t, "", args...)
					raw = out + errOut
					if code != wantCode {
						t.Errorf("%v --yes=%t: exit %d, want %d: %s", replies, yes, code, wantCode, raw)
					}
					m = parseObject(out)
					if code == 3 {
						preview, _ := m["preview"].(map[string]any)
						m, _ = preview["details"].(map[string]any)
					} else if code != 0 {
						m = map[string]any{"reason": lastJSONError(t, errOut).Reason}
					}
				}
				result := m["status"]
				if m["reason"] != nil {
					result = m["reason"]
				}
				trace := w.trace()
				t.Logf("%v confirmed=%t: [%s] %v", replies, yes, trace, result)
				if trace != requests || result != want ||
					want == "deleting" && m["already_deleting"] != true ||
					want == "already_deleted" && m["existed"] != false {
					t.Errorf("%v confirmed=%t: [%s] %s, want [%s] %s", replies, yes, trace, raw, requests, want)
				}
				if want == "NOT_FOUND" && (strings.Contains(raw, otherProject) || strings.Contains(raw, secondVPCProject) || strings.Contains(raw, "test-vpc")) {
					t.Errorf("foreign card exposed: %s", raw)
				}
				return m
			}

			const preview = "confirmation_required"
			m := check(false, preview, reads, "ACTIVE")
			target, _ := m["target"].(map[string]any)
			if m["project_id"] != allowedProject || m["project_from"] != "resource" || m["project_note"] != nil ||
				target["id"] != deleteVPCID || target["status"] != "ACTIVE" || target["name"] != "test-vpc" {
				t.Errorf("preview: %v", m)
			}
			execute := reads
			if mcpCall == nil {
				execute = "GET GET"
			}
			check(true, "deleted", execute+" DELETE poll", "ACTIVE")

			// The first GET can fail before the planner on a bound server.
			// A network drop costs the initial attempt and three retries.
			type refusal struct{ reply, want, trace string }
			stops := []refusal{
				{"403", "API_ERROR", "GET"},
				{"404", gone, "GET"},
				{"lost", "API_UNREACHABLE", "GET GET GET GET"},
				{"CREATING", "USAGE", reads},
				{"DELETING", "deleting", reads},
			}
			if bound {
				stops = append(stops, refusal{"foreign", "NOT_FOUND", "GET"}, refusal{"unknown", "CONFIG_INVALID", "GET"})
				for _, yes := range []bool{false, true} {
					// Even a second allowed project is not the admitted one.
					for _, reply := range []string{"foreign", "second", "unknown", "conflict", "other-id", "404"} {
						check(yes, "NOT_FOUND", reads, "ACTIVE", reply)
					}
					check(yes, "API_ERROR", reads, "ACTIVE", "403")
					check(yes, "API_UNREACHABLE", "GET GET GET GET GET", "ACTIVE", "lost")
				}
				second := check(false, preview, reads, "second")
				if second["project_id"] != secondVPCProject || second["project_note"] == nil {
					t.Errorf("other allowed project: %v", second)
				}
			} else {
				foreign := check(false, preview, reads, "foreign")
				if foreign["project_id"] != otherProject || foreign["project_note"] == nil {
					t.Errorf("missing project warning: %v", foreign)
				}
				unknown := check(false, preview, "GET GET", "unknown")
				if unknown["project_id"] != nil || unknown["project_note"] == nil {
					t.Errorf("unknown owner: %v", unknown)
				}
			}
			for _, stop := range stops {
				check(false, stop.want, stop.trace, stop.reply)
				check(true, stop.want, stop.trace, stop.reply)
				// Change only after a successful preview. For --yes the
				// two handlers run in the same CLI invocation.
				if mcpCall == nil {
					check(true, stop.want, "GET "+stop.trace, "ACTIVE", stop.reply)
				} else {
					check(false, preview, reads, "ACTIVE")
					check(true, stop.want, stop.trace, stop.reply)
				}
			}
		})
	}
}

func TestVpcDeleteCLIModes(t *testing.T) {
	w := setupVPCDelete(t)
	oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
	t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
	for _, tc := range []struct {
		flags, answer string
		code          int
		trace         string
	}{
		{"", "", 3, "GET"}, {"", "n\n", 3, "GET"}, {"", "y\n", 0, "GET GET DELETE poll"},
		{"--dry-run", "", 0, "GET"}, {"--dry-run --json", "", 0, "GET"},
		{"--yes", "", 0, "GET GET DELETE poll"}, {"--yes --wait=false", "", 0, "GET GET DELETE"},
	} {
		newProcess()
		w.reset("ACTIVE")
		confirm.StdinIsTTY = func() bool { return tc.answer != "" }
		confirm.Stdin = strings.NewReader(tc.answer)
		code, out, errOut := runCLI(t, "", append([]string{"vpc", "delete", deleteVPCID}, strings.Fields(tc.flags)...)...)
		if code != tc.code || w.trace() != tc.trace {
			t.Errorf("%+v: exit %d [%s] %s%s", tc, code, w.trace(), out, errOut)
		}
	}
	// The named command takes a positional ID. --id fails before any read.
	for _, flags := range []string{"", "--yes", "--dry-run", "--json"} {
		w.reset("ACTIVE")
		code, out, errOut := runCLI(t, "", append([]string{"vpc", "delete", "--id", deleteVPCID}, strings.Fields(flags)...)...)
		if code != 1 || w.trace() != "" {
			t.Errorf("--id %s: exit %d [%s] %s%s", flags, code, w.trace(), out, errOut)
		}
	}
}
