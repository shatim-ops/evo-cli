// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

func TestDNSRecordNameInNotices(t *testing.T) {
	r := &Registry{}
	in := intent.Intent{Tool: "dns_record_create", Name: "www\x00a"}
	mine := []intent.Intent{in}
	cut, _ := r.cutCallWarning(t.Context(), in.Tool, mine)
	var going struct{ Message string }
	if err := json.Unmarshal([]byte(r.goingOnAnswer(t.Context(), in.Tool, mine)), &going); err != nil {
		t.Fatal(err)
	}
	pendingNote, _ := r.pendingNote(in, nil)
	for surface, text := range map[string]string{
		"pending and doctor": pendingNote,
		"cut call":           cut,
		"in flight":          going.Message,
		"history":            r.historyLineOf(history.Line{Tool: in.Tool, Name: in.Name}).Name,
	} {
		if !strings.Contains(text, "www a") || strings.Contains(text, "\x00") || strings.Contains(text, `\x00`) {
			t.Errorf("%s displayed the stored DNS key: %q", surface, text)
		}
	}
}

func TestDNSRecordCreateChecksTheWholeZoneAndCanonicalOwner(t *testing.T) {
	const zoneID = "00000000-0000-4000-8000-0000000000a1"
	const opUUID = "00000000-0000-4000-8000-0000000000b1"
	for _, visibility := range []string{"public", "private"} {
		for _, tc := range []struct {
			name, recordType, second, wantID string
			post, usage                      bool
		}{
			{"WWW.eAsT.ExAmPlE.", "A", "listed", "existing", false, true},
			{"www", "A", "unavailable", "", false, false},
			{"www", "A", "ambiguous", "", false, false},
			{"www.west.example.", "A", "empty", "", false, true},
			{"www.west.example", "A", "empty", "", false, true},
			{"ab c", "A", "empty", "", false, true},
			{"a\x00b", "A", "empty", "", false, true},
			{"WWW.EAST.EXAMPLE", "AAAA", "listed", "", true, false},
			{"east.example.", "A", "apex", "existing", false, true},
		} {
			t.Run(visibility+"/"+tc.name+"/"+tc.recordType+"/"+tc.second, func(t *testing.T) {
				posts, second := 0, 0
				f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
					switch r.URL.Path {
					case "/v1/" + visibility + "Zones":
						fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, zoneID)
					case "/v1/" + visibility + "RecordsSole":
						if r.Method == http.MethodPost {
							posts++
							var body map[string]any
							if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["name"] != "www" || body["type"] != "aaaa" || body[visibility+"_zone_id"] != zoneID {
								t.Errorf("wrong create body: %v, %v", body, err)
							}
							fmt.Fprintf(w, `{"id":%q}`, opUUID)
							return true
						}
						if r.URL.Query().Get(visibility+"_zone_id") != zoneID {
							t.Errorf("wrong parent: %v", r.URL)
						}
						if r.URL.Query().Get("pageToken") == "" {
							cursor := "nextPageToken"
							if visibility == "private" {
								cursor = "next_page_token"
							}
							fmt.Fprintf(w, `{"records":[{"id":"first","name":"unrelated","type":"txt"}],%q:"rest"}`, cursor)
							return true
						}
						second++
						switch tc.second {
						case "unavailable":
							w.Header().Set("Retry-After", "0")
							http.Error(w, "unavailable", http.StatusServiceUnavailable)
						case "listed":
							io.WriteString(w, `{"records":[{"id":"existing","name":"wWw","type":"a"}]}`)
						case "ambiguous":
							io.WriteString(w, `{"records":[{"id":"x","name":"www","type":"A"},{"id":"y","name":"WWW.east.example.","type":"A"}]}`)
						case "apex":
							io.WriteString(w, `{"records":[{"id":"existing","name":"@","type":"a"}]}`)
						default:
							io.WriteString(w, `{"records":[]}`)
						}
					default:
						return false
					}
					return true
				}}
				r := apiFakeRegistry(t, f)
				out, text, failed := callNamed(t, r, "dns_record_create", map[string]any{"zone_id": zoneID, "type": visibility, "name": tc.name, "record_type": tc.recordType, "value": "::1", "confirmed": true})
				if tc.post {
					nextArgs, _ := out["next_args"].(map[string]any)
					if failed || posts != 1 || out["operation_id"] != opUUID || out["next_tool"] != "dns_operation" || nextArgs["operation_id"] != opUUID {
						t.Fatalf("posts=%d: %s", posts, text)
					}
				} else if !failed || posts != 0 || (tc.usage && out["reason"] != "USAGE") || stringArg(out, "existing_id") != tc.wantID {
					t.Fatalf("posts=%d: %s", posts, text)
				}
				if tc.second != "empty" && second == 0 {
					t.Errorf("second page unread: %s", text)
				}
			})
		}
		t.Run(visibility+"/non_uuid_operation_falls_back_to_dns_records", func(t *testing.T) {
			posts := 0
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/v1/" + visibility + "Zones":
					fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, zoneID)
				case "/v1/publicZones", "/v1/privateZones":
					io.WriteString(w, `{"zones":[]}`)
				case "/v1/" + visibility + "RecordsSole":
					if r.Method == http.MethodPost {
						posts++
						fmt.Fprint(w, `{"id":"op-1"}`)
						return true
					}
					io.WriteString(w, `{"records":[]}`)
				default:
					return false
				}
				return true
			}}
			r := apiFakeRegistry(t, f)
			for typ, phrase := range map[string]string{"a": "adds an A record", "cname": "adds a CNAME record", "mx": "adds an MX record"} {
				preview, text, _ := callNamed(t, r, "dns_record_create", map[string]any{"zone_id": zoneID, "type": visibility, "name": "www", "record_type": typ, "value": "192.0.2.1"})
				if preview["status"] != "confirmation_required" || !strings.Contains(stringArg(preview, "message"), phrase) || posts != 0 {
					t.Fatalf("want %q before any POST: %s", phrase, text)
				}
			}
			out, text, failed := callNamed(t, r, "dns_record_create", map[string]any{"zone_id": zoneID, "type": visibility, "name": "WWW.EAST.EXAMPLE", "record_type": "AAAA", "value": "::1", "confirmed": true})
			nextArgs, _ := out["next_args"].(map[string]any)
			if failed || posts != 1 || out["operation_id"] != "op-1" || out["next_tool"] != "dns_records" || nextArgs["zone_id"] != zoneID {
				t.Fatalf("posts=%d: %s", posts, text)
			}
			if untrusted, _ := out["_untrusted"].([]any); !slices.Contains(untrusted, any("operation_id")) {
				t.Fatalf("operation_id missing from _untrusted: %s", text)
			}
			tl, ok := r.Lookup("dns_records")
			if !ok {
				t.Fatal("missing dns_records tool")
			}
			if err := CheckArgs(tl, maps.Clone(nextArgs)); err != nil {
				t.Fatalf("CheckArgs(dns_records, %v) failed: %v", nextArgs, err)
			}
			if _, readText, readErr := callNamed(t, r, "dns_records", maps.Clone(nextArgs)); readErr {
				t.Fatalf("dns_records(%v) failed: %s", nextArgs, readText)
			}
		})
	}
}

func TestDNSRecordNestedOwnerReadback(t *testing.T) {
	const zoneID = "00000000-0000-4000-8000-0000000000a1"
	posts, listed := 0, ""
	f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch req.URL.Path {
		case "/v1/publicZones":
			fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, zoneID)
		case "/v1/publicRecordsSole":
			if req.Method == http.MethodPost {
				posts++
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body["name"] != "a.b" {
					t.Fatalf("nested owner sent as %v: %v", body, err)
				}
				http.Error(w, "unknown", http.StatusGatewayTimeout)
			} else if listed == "" {
				fmt.Fprint(w, `{"records":[]}`)
			} else {
				fmt.Fprintf(w, `{"records":[{"id":"nested","name":%q,"type":"a"}]}`, listed)
			}
		default:
			return false
		}
		return true
	}}
	r := apiFakeRegistry(t, f)
	root := t.TempDir()
	r.SetStateDir(root)
	args := map[string]any{"zone_id": zoneID, "name": "A.B.East.example.", "type": "public", "record_type": "A", "value": "192.0.2.7", "confirmed": true}
	step := &stack.Step{Tool: "dns_record_create", Args: args}
	if _, text, failed := callNamed(t, r, step.Tool, args); !failed || posts != 1 {
		t.Fatalf("posts=%d: %s", posts, text)
	}
	for _, bad := range []string{"a.b.west.example.", "a..b", "a. b"} {
		listed = bad
		got, text, _ := callNamed(t, r, step.Tool, args)
		if got["interrupted"] == nil || got["existing_id"] != nil || posts != 1 || len(intent.Pending(intent.Dir(root))) != 1 {
			t.Fatalf("invalid owner %q: posts=%d: %s", bad, posts, text)
		}
		if id, err := r.takenByName(t.Context(), step); id != "" || err == nil {
			t.Fatalf("stack accepted %q: id=%q err=%v", bad, id, err)
		}
	}
	listed = "a.b"
	got, text, _ := callNamed(t, r, step.Tool, args)
	if got["existing_id"] != "nested" || got["interrupted"] != nil || posts != 1 || len(intent.Pending(intent.Dir(root))) != 0 {
		t.Fatalf("nested owner readback: posts=%d: %s", posts, text)
	}
	if id, err := r.takenByName(t.Context(), step); id != "nested" || err != nil {
		t.Fatalf("stack nested owner readback: id=%q err=%v", id, err)
	}
}

func TestStackDNSRecordMatchesType(t *testing.T) {
	r := newTestServer(t)
	r.handlers["dns_records"] = fakeOK(map[string]any{"records": []any{map[string]any{"id": "ipv6", "name": "www", "type": "AAAA"}, map[string]any{"id": "ipv4", "name": "www", "type": "A"}}})
	st := &stack.Step{Tool: "dns_record_create", Args: map[string]any{"name": "www", "zone_id": "z", "record_type": "a"}}
	if id, err := r.takenByName(context.Background(), st); err != nil || id != "ipv4" {
		t.Errorf("taken=%q err=%v", id, err)
	}
	if id := r.findStepID(context.Background(), st); id != "ipv4" {
		t.Errorf("found=%q", id)
	}
}

func TestStackDNSRecordSingleLabelZoneApex(t *testing.T) {
	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		if req.URL.Path != "/v1/privateZones" {
			t.Fatalf("unexpected request: %s", req.URL)
		}
		fmt.Fprint(w, `{"zones":[{"id":"z","domain":"internal"}]}`)
		return true
	}})
	for _, tc := range []struct{ name, listed string }{{"@", "internal"}, {"internal", "@"}} {
		args := map[string]any{"zone_id": "z", "type": "private", "name": tc.name, "record_type": "A"}
		records := []any{map[string]any{"id": "apex", "name": tc.listed, "type": "a"}}
		if id, err := r.stackDNSRecord(t.Context(), args, records); err != nil || id != "apex" {
			t.Errorf("name=%q listed=%q: id=%q err=%v", tc.name, tc.listed, id, err)
		}
	}
}

// Each call starts a separate registry process sharing only the disk state.
// The fake logs requests at its endpoint, even the one answered with 504.
func TestDNSRecordRetryAcrossProcesses(t *testing.T) {
	const east = "00000000-0000-4000-8000-0000000000ea"
	const west = "00000000-0000-4000-8000-0000000000eb"
	const env = "EVO_TEST_DNS_RETRY_STATE"
	if root := os.Getenv(env); root != "" {
		visibility := os.Getenv("EVO_TEST_DNS_VISIBILITY")
		zoneField := visibility + "_zone_id"
		f := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
			switch req.URL.Path {
			case "/v1/" + visibility + "Zones":
				if os.Getenv("EVO_TEST_DNS_VISIBLE_TYPE") == "unavailable" {
					w.Header().Set("Retry-After", "0")
					http.Error(w, "unavailable", http.StatusServiceUnavailable)
					return true
				}
				fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."},{"id":%q,"domain":"west.example."}]}`, east, west)
			case "/v1/privateZones", "/v1/publicZones":
				t.Fatalf("explicit %s zone probed %s", visibility, req.URL.Path)
			case "/v1/" + visibility + "RecordsSole":
				if req.Method == http.MethodGet {
					if typ := os.Getenv("EVO_TEST_DNS_VISIBLE_TYPE"); typ != "" {
						fmt.Fprintf(w, `{"records":[{"id":"listed","name":"WWW.east.example.","type":%q}]}`, typ)
						return true
					}
					fmt.Fprint(w, `{"records":[]}`)
					return true
				}
				var body map[string]any
				if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
					t.Fatal(err)
				}
				log, err := os.OpenFile(filepath.Join(root, "posts"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
				if err != nil {
					t.Fatal(err)
				}
				fmt.Fprintf(log, "%s %s %s\n", body[zoneField], body["name"], body["type"])
				if err = log.Close(); err != nil {
					t.Fatal(err)
				}
				if body[zoneField] == east && body["type"] == "a" {
					http.Error(w, "unknown", http.StatusGatewayTimeout)
				} else {
					fmt.Fprint(w, `{"id":"op-1"}`)
				}
			default:
				return false
			}
			return true
		}}
		r := apiFakeRegistry(t, f)
		r.SetStateDir(root)
		var args map[string]any
		if err := json.Unmarshal([]byte(os.Getenv("EVO_TEST_DNS_RETRY_ARGS")), &args); err != nil {
			t.Fatal(err)
		}
		_, answer, _ := callNamed(t, r, "dns_record_create", args)
		if err := os.WriteFile(filepath.Join(root, "answer"), []byte(answer), 0600); err != nil {
			t.Fatal(err)
		}
		return
	}
	for _, visibility := range []string{"public", "private"} {
		t.Run(visibility, func(t *testing.T) {
			root := t.TempDir()
			run := func(zone, name, typ string, ttl int, visible string) map[string]any {
				t.Helper()
				args, err := json.Marshal(map[string]any{"zone_id": zone, "name": name, "record_type": typ, "ttl": ttl, "type": visibility, "value": "192.0.2.1", "confirmed": true})
				if err != nil {
					t.Fatal(err)
				}
				cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestDNSRecordRetryAcrossProcesses$")
				cmd.Env = append(os.Environ(), env+"="+root, "EVO_TEST_DNS_VISIBILITY="+visibility, "EVO_TEST_DNS_RETRY_ARGS="+string(args), "EVO_TEST_DNS_VISIBLE_TYPE="+visible)
				if out, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("registry process: %v\n%s", err, out)
				}
				b, err := os.ReadFile(filepath.Join(root, "answer"))
				if err != nil {
					t.Fatal(err)
				}
				var answer map[string]any
				if err := json.Unmarshal(b, &answer); err != nil {
					t.Fatal(err)
				}
				return answer
			}
			if got := run(strings.ToUpper(east), "www", "A", 300, ""); got["reason"] != "API_ERROR" {
				t.Fatalf("lost response: %v", got)
			}
			// Before the visibility window elapses, no retry_confirmation is issued.
			early := run(east, "WWW.east.example.", "a", 60, "AAAA")
			earlyCut, _ := early["interrupted"].(map[string]any)
			if early["status"] != "confirmation_required" || early["reason"] != "CONFIRMATION_REQUIRED" || stringArg(earlyCut, "retry_confirmation") != "" || earlyCut["wait_seconds"] == nil {
				t.Fatalf("within visibility window: %v", early)
			}
			// Age the pending intent past the visibility window across processes.
			for _, in := range intent.Pending(intent.Dir(root)) {
				path := filepath.Join(in.Dir, in.ID+".json")
				b, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var rec intent.Intent
				if err := json.Unmarshal(b, &rec); err != nil {
					t.Fatal(err)
				}
				shift := -networkVisibilityWindow - time.Second
				rec.StartedAt = rec.StartedAt.Add(shift)
				if !rec.SentAt.IsZero() {
					rec.SentAt = rec.SentAt.Add(shift)
				}
				if !rec.EndedAt.IsZero() {
					rec.EndedAt = rec.EndedAt.Add(shift)
				}
				updated, err := json.MarshalIndent(rec, "", "  ")
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, updated, 0600); err != nil {
					t.Fatal(err)
				}
			}
			for _, name := range []string{"WWW.east.example.", "WwW"} {
				got := run(east, name, "a", 60, "AAAA")
				cut, _ := got["interrupted"].(map[string]any)
				if got["status"] != "confirmation_required" || stringArg(cut, "retry_confirmation") == "" {
					t.Fatalf("replayed delivery: %v", got)
				}
				if left := intent.Pending(intent.Dir(root)); len(left) != 1 || left[0].Name != "www\x00a" || !left[0].Sent {
					t.Fatalf("open records after prompt: %+v", left)
				}
			}
			unavailable := run(east, "WWW.EAST.EXAMPLE.", "A", 60, "unavailable")
			cut, _ := unavailable["interrupted"].(map[string]any)
			if unavailable["status"] != "confirmation_required" || unavailable["reason"] != "CONFIRMATION_REQUIRED" || unavailable["cause_reason"] != "API_ERROR" || !strings.Contains(stringArg(unavailable, "message"), "may have been accepted") || cut == nil || stringArg(cut, "retry_confirmation") != "" {
				t.Fatalf("unavailable zone catalogue: %v", unavailable)
			}
			if got := run(west, "www", "A", 300, "unavailable"); got["interrupted"] != nil || got["reason"] != "API_ERROR" {
				t.Fatalf("unrelated interrupted DNS record leaked: %v", got)
			}
			for _, other := range []struct{ zone, typ string }{{west, "A"}, {east, "AAAA"}} {
				if got := run(other.zone, "www", other.typ, 300, ""); got["operation_id"] != "op-1" {
					t.Fatalf("independent record (%v): %v", other, got)
				}
			}
			if got := run(east, "www", "A", 300, "A"); got["existing_id"] != "listed" || got["interrupted"] != nil {
				t.Fatalf("observed exact record: %v", got)
			}
			if left := intent.Pending(intent.Dir(root)); len(left) != 0 {
				t.Fatalf("records after exact observation: %+v", left)
			}
			b, err := os.ReadFile(filepath.Join(root, "posts"))
			if err != nil || string(b) != east+" www a\n"+west+" www a\n"+east+" www aaaa\n" {
				t.Fatalf("POST log: %q, %v", b, err)
			}
		})
	}
}

func TestStackPollingNeverResendsAnInterruptedDNSCreate(t *testing.T) {
	const eastZone = "00000000-0000-4000-8000-0000000000ea"
	stackHome(t)
	posts := 0
	r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
		switch req.URL.Path {
		case "/v1/publicZones":
			fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, eastZone)
		case "/v1/publicRecordsSole":
			if req.Method == http.MethodPost {
				posts++
				http.Error(w, "unknown", http.StatusGatewayTimeout)
			} else {
				fmt.Fprint(w, `{"records":[]}`)
			}
		default:
			return false
		}
		return true
	}})
	j := planJob(t, `{"name":"web","dns":{"zone_id":"`+eastZone+`","name":"www","target":"192.0.2.1"}}`)
	stackCall(t, r, "stack_apply", map[string]any{"job_id": j.ID, "confirmed": true})
	for i := 0; i < 2; i++ {
		got, _ := stackCall(t, r, "stack_status", map[string]any{"job_id": j.ID, "wait_seconds": 1})
		message := stringArg(got, "error")
		if posts != 1 || got["status"] != "error" || !strings.Contains(message, "dns_records") || !strings.Contains(message, "dns_record_create") || strings.Contains(fmt.Sprint(got), "retry_confirmation") {
			t.Fatalf("POST=%d result=%v", posts, got)
		}
	}
	got, _, failed := callNamed(t, r, "dns_record_create", map[string]any{"zone_id": eastZone, "name": "WWW", "record_type": "A", "value": "192.0.2.2", "confirmed": true})
	if !failed || posts != 1 || got["interrupted"] == nil {
		t.Fatalf("direct repeat: posts=%d result=%v", posts, got)
	}
}
