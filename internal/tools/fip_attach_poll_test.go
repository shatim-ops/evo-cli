// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type slowAttachReadCloud struct {
	attachCloud
	reads int
}

func (c *slowAttachReadCloud) GetFloatingIP(ctx context.Context, _ string) (*provision.FloatingIP, error) {
	c.reads++
	// The HTTP client's own timeout outlasts the MCP call.
	readCtx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	<-readCtx.Done()
	return nil, readCtx.Err()
}

func TestFipAttach_CallBudgetStopsControlRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &slowAttachReadCloud{}
		cloud.fips = []*provision.FloatingIP{{ID: faultID(0x42), IPAddress: "203.0.113.10", State: "available"}}
		r, _ := fastRegistry(t, cloud, provisionCfg)
		r.SetCallBudget(MCPCallBudget)
		end := time.Now().Add(beforeReply(MCPCallBudget))
		got, text, failed := callNamed(t, r, "fip_attach", map[string]any{"fip": "203.0.113.10", "vm": "web", "confirmed": true})
		if !failed || got["reason"] != clierrors.CodeAPIError || cloud.attaches != 1 || cloud.reads != 1 || !time.Now().Equal(end) {
			t.Fatalf("at %v, want %v, PUTs=%d, control GETs=%d: %s", time.Now(), end, cloud.attaches, cloud.reads, text)
		}
	})
}

func TestFipAttach_PollsAfterUpdating(t *testing.T) {
	vm, fip, iface := faultID(0x41), faultID(0x42), faultID(0x43)
	type read struct {
		status int
		body   string
	}
	state := func(s string) read { return read{200, fmt.Sprintf(`{"id":%q,"state":%q}`, fip, s)} }
	wait := state("updating")
	done := read{200, fmt.Sprintf(`{"id":%q,"state":"in_use","vm":{"id":%q},"interface":{"id":%q}}`, fip, vm, iface)}
	foreign := read{200, fmt.Sprintf(`{"id":%q,"state":"updating","vm":{"id":%q}}`, fip, faultID(0x44))}
	otherIface := read{200, fmt.Sprintf(`{"id":%q,"state":"updating","interface":{"id":%q}}`, fip, faultID(0x45))}
	otherFIP := read{200, fmt.Sprintf(`{"id":%q,"state":"updating"}`, faultID(0x46))}
	nat := read{200, fmt.Sprintf(`{"id":%q,"state":"updating","nat_gateway":{"id":"gw"}}`, fip)}
	for _, tc := range []struct {
		name     string
		reads    []read // repeat the last response
		wantGets int
		wantErr  string
		cancel   bool
	}{
		{"confirmed", []read{wait, done}, 2, "", false},
		{"transitions", []read{state("Pending"), state("CREATING"), state("attaching"), state("IN_PROGRESS"), done}, 5, "", false},
		{"incomplete", []read{state(""), state("active"), state("in_use"), done}, 4, "", false},
		{"still updating", []read{wait}, 5, `was not confirmed (state "updating")`, false},
		{"other VM", []read{foreign}, 1, "bound to another resource", false},
		{"other interface", []read{otherIface}, 1, "bound to another resource", false},
		{"other FIP", []read{otherFIP}, 1, "control read", false},
		{"NAT gateway", []read{nat}, 1, "bound to another resource", false},
		{"failed", []read{state("failed")}, 1, `was not confirmed (state "failed")`, false},
		{"available", []read{state("available")}, 1, `was not confirmed (state "available")`, false},
		{"created", []read{state("created")}, 1, `was not confirmed (state "created")`, false},
		{"free", []read{state("free")}, 1, `was not confirmed (state "free")`, false},
		{"transient", []read{{503, "{}"}, done}, 2, "", false},
		{"timeout and rate limit", []read{{408, "{}"}, {429, "{}"}, done}, 3, "", false},
		{"unavailable", []read{{503, "{}"}}, 5, "control read", false},
		{"forbidden", []read{{403, "{}"}}, 1, "control read", false},
		{"missing", []read{{404, `{"detail":"floating IP not found"}`}}, 1, "control read", false},
		{"cancel during wait", []read{wait, done}, 1, context.Canceled.Error(), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var puts, gets int
				r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					switch req.Method + " " + req.URL.Path {
					case "GET /api/v1/floating-ips":
						fmt.Fprintf(w, `{"items":[{"id":%q,"name":"web-ip","state":"available"}],"total":1}`, fip)
					case "GET /api/v1/vms":
						fmt.Fprintf(w, `{"items":[{"id":%q,"name":"web","state":"running"}],"total":1}`, vm)
					case "GET /api/v1/vms/" + vm:
						fmt.Fprintf(w, `{"id":%q,"name":"web","state":"running","interfaces":[{"id":%q,"primary":true}]}`, vm, iface)
					case "PUT /api/v1/floating-ips/" + fip:
						puts++
						io.WriteString(w, wait.body)
					case "GET /api/v1/floating-ips/" + fip:
						resp := tc.reads[min(gets, len(tc.reads)-1)]
						gets++
						w.WriteHeader(resp.status)
						io.WriteString(w, resp.body)
					default:
						t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
					}
					return true
				}})
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				var end time.Time
				if tc.cancel {
					// Cancel halfway through the first wait in virtual time.
					end = time.Now().Add(httpretry.DefaultBackoff / 2)
					time.AfterFunc(httpretry.DefaultBackoff/2, cancel)
				}
				got, text, failed := callNamedWithCtx(t, ctx, r, "fip_attach", map[string]any{"fip": fip, "vm": vm, "confirmed": true})
				if puts != 1 || gets != tc.wantGets {
					t.Fatalf("PUTs=%d, control GETs=%d, want 1 and %d: %s", puts, gets, tc.wantGets, text)
				}
				if tc.cancel && (!time.Now().Equal(end) || got["reason"] != clierrors.ReasonInterrupted) {
					t.Fatalf("expected interruption at %v, got %v: %s", end, time.Now(), text)
				}
				if tc.wantErr != "" {
					if msg, _ := got["error"].(string); !failed || !strings.Contains(msg, tc.wantErr) {
						t.Fatalf("want error containing %q, got %s", tc.wantErr, text)
					}
				} else if card, _ := got["floating_ip"].(map[string]any); failed || got["status"] != "attached" || card["id"] != fip || card["state"] != "in_use" {
					t.Fatalf("want confirmed attachment, got %s", text)
				}
			})
		})
	}
}
