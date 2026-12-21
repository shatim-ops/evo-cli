// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
)

func savedRecoveryStep(t *testing.T, key, output, id string) string {
	t.Helper()
	step := &stack.Step{
		Key: key, Tool: key + "_create", Args: map[string]any{"name": "edge"},
		Status: "done", ResourceID: id,
	}
	if key == "snat" {
		step.Args["zone"] = "ru.AZ-1"
	}
	job := &stack.Job{
		ID: "stk-0123457808", ProjectID: pvProject, Status: "done",
		Steps: []*stack.Step{step}, Outputs: map[string]string{},
	}
	if output != "" {
		job.Outputs[key] = output
	} else {
		job.Status, step.Status = "error", "error"
		step.WriteSent, step.UnknownOutcome = true, true
	}
	if err := job.Save(); err != nil {
		t.Fatal(err)
	}
	return job.ID
}

func TestStackDestroy_SNATInvalidZoneAndType_CLIAndMCP(t *testing.T) {
	const (
		own   = "00000019-b700-4700-8700-0000000000ab"
		other = "00000019-b700-4700-8700-0000000000cd"
		zone  = `,"availability_zone_id":"` + pvZone + `"`
		kind  = `,"nat_type":"` + provision.NATTypePublicSNAT + `"`
	)
	for _, tc := range []struct{ name, fields string }{
		{"missing_zone", kind}, {"empty_zone", kind + `,"availability_zone_id":""`},
		{"bad_zone", kind + `,"availability_zone_id":"bad id"`},
		{"padded_zone", kind + `,"availability_zone_id":" ` + pvZone + `"`},
		{"zero_zone", kind + `,"availability_zone_id":"00000000-0000-0000-0000-000000000000"`},
		{"missing_type", zone}, {"empty_type", zone + `,"nat_type":""`},
		{"padded_type", zone + `,"nat_type":"Public sNAT "`},
		{"unknown_type", zone + `,"nat_type":"Other"`},
		{"namesake", zone + kind},
		{"namesake_legacy_output", zone + kind},
	} {
		for _, id := range []string{"", own} {
			namesake := strings.HasPrefix(tc.name, "namesake")
			if namesake && id == "" {
				continue
			}
			output := "ok"
			if id != "" && tc.name != "namesake_legacy_output" {
				output = id
			}
			for _, surface := range []string{"cli", "mcp"} {
				t.Run(tc.name+"/"+output+"/"+surface, func(t *testing.T) {
					w := withParityWorld(t)
					rowID := own
					if namesake {
						rowID = other
					}
					body := fmt.Sprintf(`{"items":[{"id":%q,"name":"edge","status":"ACTIVE"%s}],"total":1}`, rowID, tc.fields)
					var reads atomic.Int32
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.Method == http.MethodGet && r.URL.Path == "/api/v1/nat-gateways" {
							reads.Add(1)
							return contractRT{status: 200, body: body}.RoundTrip(r)
						}
						return nil, nil
					}
					jobID := savedRecoveryStep(t, "snat", output, id)
					for range 2 {
						before := reads.Load()
						out, text, failed := destroyStackOver(t, surface, jobID)
						if writes := w.rt.takeWrites(); len(writes) != 0 || reads.Load() == before {
							t.Fatalf("reads=%d writes=%v: %s", reads.Load(), writes, text)
						}
						if namesake {
							if failed || out["status"] != "destroyed" {
								t.Fatalf("foreign gateway: %s", text)
							}
							break
						}
						saved, err := stack.LoadJob(jobID)
						if err != nil {
							t.Fatal(err)
						}
						if !failed || out["status"] != "destroy_failed" || out["unresolved"] == nil ||
							saved.Status != "destroy_failed" || saved.Steps[0].ResourceID != id || saved.Outputs["snat"] != output {
							t.Fatalf("unexpected teardown result: %s; saved=%+v", text, saved.Steps[0])
						}
					}
				})
			}
		}
	}
}

func TestStackDestroy_VPCStatusAndConflicts_CLIAndMCP(t *testing.T) {
	const (
		id    = "00000019-b700-4700-8700-0000000000ab"
		op    = "00000019-b700-4700-8700-0000000000cd"
		base  = `{"id":"` + id + `","name":"edge"`
		valid = base + `,"state":"ACTIVE"}`
	)
	for _, tc := range []struct {
		name, rows, detail string
		conflict           bool
	}{
		{"absent", base + `}`, base + `}`, false},
		{"null_state", base + `,"state":null}`, valid, false},
		{"null_status", base + `,"status":null}`, valid, false},
		{"empty_state", base + `,"state":""}`, valid, false},
		{"empty_status", base + `,"status":""}`, valid, false},
		{"unknown", base + `,"state":"???"}`, valid, false},
		{"invalid_get", valid, base + `,"status":"bad status"}`, false},
		{"missing_get_status", valid, base + `}`, false},
		{"missing_get_status_legacy_output", valid, base + `}`, false},
		{"duplicate_id", valid + `,{"id":"` + strings.ToUpper(id) + `","name":"other","status":"ACTIVE"}`, valid, true},
		{"duplicate_id_invalid_status", base + `,"state":"???"},{"id":"` + strings.ToUpper(id) + `","name":"other","status":"ACTIVE"}`, valid, true},
		{"two_live", valid + `,{"id":"00000019-b700-4700-8700-0000000000ef","name":"edge","state":"ACTIVE"}`, valid, true},
	} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(tc.name+"/"+surface, func(t *testing.T) {
				w := withParityWorld(t)
				var reads atomic.Int32
				var repaired atomic.Bool
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					rows, detail := tc.rows, tc.detail
					if repaired.Load() {
						rows, detail = valid, valid
					}
					var body string
					switch r.Method + " " + r.URL.Path {
					case "GET /v1/vpcs":
						reads.Add(1)
						body = `{"vpcs":[` + rows + `]}`
					case "GET /v1/vpcs/" + id:
						body = detail
					case "DELETE /v1/vpcs/" + id, "GET /v1/vpcs/operations/" + op:
						body = `{"id":"` + op + `","resourceId":"` + id + `","done":true}`
					default:
						return nil, nil
					}
					return contractRT{status: 200, body: body}.RoundTrip(r)
				}
				output := ""
				if tc.name == "missing_get_status_legacy_output" {
					output = "ok"
				}
				jobID := savedRecoveryStep(t, "vpc", output, "")
				for attempt := range 2 {
					before := reads.Load()
					out, text, failed := destroyStackOver(t, surface, jobID)
					saved, err := stack.LoadJob(jobID)
					if err != nil {
						t.Fatal(err)
					}
					st := saved.Steps[0]
					if writes := w.rt.takeWrites(); !failed || out["status"] != "destroy_failed" || out["unresolved"] == nil || len(writes) > 0 ||
						saved.Status != "destroy_failed" || st.ResourceID != "" || saved.Outputs["vpc"] != output || !st.UnknownOutcome ||
						st.AmbiguousOutcome != tc.conflict || (reads.Load() == before && (!tc.conflict || attempt == 0)) {
						t.Fatalf("attempt %d: writes=%v, step=%+v: %s", attempt, writes, st, text)
					}
					msg := fmt.Sprint(out["failed"])
					if strings.Contains(msg, "multiple live") != tc.conflict || (!tc.conflict && !strings.Contains(msg, "status")) {
						t.Fatalf("unexpected diagnostic: %s", text)
					}
				}
				repaired.Store(true)
				out, text, failed := destroyStackOver(t, surface, jobID)
				writes := w.rt.takeWrites()
				if tc.conflict {
					if !failed || len(writes) != 0 {
						t.Fatalf("lost conflict: writes=%v, %s", writes, text)
					}
				} else if failed || out["status"] != "destroyed" || len(writes) != 1 || writes[0] != "DELETE vpc.api.cloud.ru/v1/vpcs/"+id {
					t.Fatalf("retry: writes=%v, %s", writes, text)
				}
			})
		}
	}
}

func TestStackDestroy_InterruptedGateway_CLIAndMCP(t *testing.T) {
	for _, surface := range []string{"cli", "mcp"} {
		t.Run(surface, func(t *testing.T) {
			w := withParityWorld(t)
			jobID := savedRecoveryStep(t, "snat", "", "")
			job, err := stack.LoadJob(jobID)
			if err != nil {
				t.Fatal(err)
			}
			st := job.Steps[0]
			st.Status, st.Interrupted, st.UnknownOutcome, st.WriteSent = "pending", true, false, false
			if err := job.Save(); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				out, text, failed := destroyStackOver(t, surface, jobID)
				if writes := w.rt.takeWrites(); !failed || out["status"] != "destroy_failed" || out["unresolved"] == nil || len(writes) != 0 {
					t.Fatalf("unverified gateway: writes=%v, %s", writes, text)
				}
			}
		})
	}
}
