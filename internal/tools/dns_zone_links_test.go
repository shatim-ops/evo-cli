// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

const (
	dnsLinkedVPC = "00000000-0000-4000-8000-0000000000d1"
	dnsDeleteOp  = "00000000-0000-4000-8000-0000000000e1"
)

// dnsLinksFake is one private zone linked to the VPCs of linked, and the
// operation of its delete as op answers it.
func dnsLinksFake(linked, op string) *apiFake {
	return dnsLinksFakeOnOp(linked, op, nil)
}

// dnsLinksFakeOnOp is dnsLinksFake that calls onOp when the operation is
// read.
func dnsLinksFakeOnOp(linked, op string, onOp func()) *apiFake {
	return &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		p := r.URL.Path
		switch {
		case r.URL.Host == "vpc.api.cloud.ru" && p == "/v1/vpcs":
			_, _ = io.WriteString(w, `{"vpcs":[{"id":"`+dnsLinkedVPC+`","name":"Default","default":true}]}`)
		case r.URL.Host != "dns.api.cloud.ru":
			return false
		case r.Method == http.MethodGet && p == "/v1/publicZones":
			_, _ = io.WriteString(w, `{"zones":[]}`)
		case r.Method == http.MethodGet && p == "/v1/privateZones":
			_, _ = io.WriteString(w, `{"zones":[{"id":"`+dnsPrivZone+`","name":"z.test.","domain":"z.test."}]}`)
		case r.Method == http.MethodGet && p == "/v1/privateZones/"+dnsPrivZone:
			_, _ = io.WriteString(w, `{"id":"`+dnsPrivZone+`","domain":"z.test.","state":"ok","linkedVpcIds":[`+linked+`]}`)
		case r.Method == http.MethodDelete && p == "/v1/privateZones/"+dnsPrivZone:
			_, _ = io.WriteString(w, `{"id":"`+dnsDeleteOp+`","done":false}`)
		case r.Method == http.MethodGet && p == "/v1/operations/"+dnsDeleteOp:
			if onOp != nil {
				onOp()
			}
			_, _ = io.WriteString(w, op)
		default:
			http.Error(w, `{"message":"no such path"}`, http.StatusNotFound)
		}
		return true
	}}
}

// D66 (#597, п. 26; cloud-e2e run 151): Cloud.ru does not delete a private
// zone linked to a VPC — the console says to remove the zone's links first —
// yet the API takes the DELETE and the zone stays. dns_zone_delete refuses
// a zone with linkedVpcIds before the question and without a write, naming
// the VPCs and the way; the delete of a zone without links reads its
// operation: done is deleted, an error is a refusal with the platform's
// text, an operation not done in the wait is deleting with its id.
func TestDNSZoneDelete_LinksAndTheOperation(t *testing.T) {
	first := opWaitFirstDelay
	opWaitFirstDelay = time.Millisecond
	t.Cleanup(func() { opWaitFirstDelay = first })

	for _, args := range []map[string]any{{"id": dnsPrivZone}, {"id": dnsPrivZone, "confirmed": true}} {
		f := dnsLinksFake(`"`+dnsLinkedVPC+`"`, `{"id":"`+dnsDeleteOp+`","done":true}`)
		r := apiFakeRegistry(t, f)
		m, text, isErr := callNamed(t, r, "dns_zone_delete", args)
		if !isErr || m["reason"] != "USAGE" || !strings.Contains(text, dnsLinkedVPC) || !strings.Contains(text, "Default") {
			t.Errorf("a linked zone (%v): want USAGE naming the VPC before the question: %s", args, text)
		}
		if slices.Contains(f.calls, "DELETE dns.api.cloud.ru/v1/privateZones/"+dnsPrivZone) {
			t.Errorf("a linked zone (%v): the DELETE was sent", args)
		}
	}

	for _, c := range []struct {
		name, op, status, reason, text string
		wait                           int
	}{
		{"done", `{"id":"` + dnsDeleteOp + `","done":true}`, "deleted", "", "", 30},
		{"failed", `{"id":"` + dnsDeleteOp + `","done":true,"error":{"code":9,"message":"zone has links"}}`, "", "API_ERROR", "zone has links", 30},
		{"not done in the wait", `{"id":"` + dnsDeleteOp + `","done":false}`, "deleting", "", dnsDeleteOp, 0},
	} {
		wait := deleteOutcomeWait
		deleteOutcomeWait = c.wait
		f := dnsLinksFake("", c.op)
		r := apiFakeRegistry(t, f)
		m, text, isErr := callNamed(t, r, "dns_zone_delete", map[string]any{"id": dnsPrivZone, "confirmed": true})
		deleteOutcomeWait = wait
		switch {
		case c.reason != "" && (!isErr || m["reason"] != c.reason || !strings.Contains(text, c.text)):
			t.Errorf("%s: want %s with %q: %s", c.name, c.reason, c.text, text)
		case c.status != "" && (isErr || m["status"] != c.status || !strings.Contains(text, c.text)):
			t.Errorf("%s: want status %s: %s", c.name, c.status, text)
		}
	}
}

// A wait for the delete the caller cancelled (Ctrl-C, the MCP client's
// cancel) is an error, as the wait of *_operation is (errResult of the
// cancel), not deleting with exit code 0 (FB160-11, Fable audit 1.6).
func TestDNSZoneDelete_CancelledWaitIsAnError(t *testing.T) {
	first := opWaitFirstDelay
	opWaitFirstDelay = time.Hour
	t.Cleanup(func() { opWaitFirstDelay = first })
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f := dnsLinksFakeOnOp("", `{"id":"`+dnsDeleteOp+`","done":false}`, cancel)
	r := apiFakeRegistry(t, f)
	tl, _ := r.Lookup("dns_zone_delete")
	text, isErr := tl.Handler(ctx, map[string]any{"id": dnsPrivZone, "confirmed": true})
	var m map[string]any
	_ = json.Unmarshal([]byte(text), &m)
	if !isErr || m["status"] != "error" || m["error"] != context.Canceled.Error() {
		t.Errorf("a cancelled wait: want the error of the cancel, got %s", text)
	}
	// D69: a cancel is INTERRUPTED, and the answer names the delete already
	// started (FB160-14).
	if m["reason"] != "INTERRUPTED" || m["id"] != dnsPrivZone || m["visibility"] == nil || m["operation_id"] != dnsDeleteOp {
		t.Errorf("a cancelled wait: want INTERRUPTED with id, visibility and operation_id, got %s", text)
	}
}

func dnsUnlinkFake(zone, op map[string]any) *apiFake {
	api := dnsLinksFake("", "")
	base := api.own
	api.own = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == "/v1/privateZones/"+dnsPrivZone {
			switch r.Method {
			case http.MethodGet:
				_ = json.NewEncoder(w).Encode(zone)
				return true
			case http.MethodPatch:
				_ = json.NewEncoder(w).Encode(op)
				return true
			}
		}
		return base(w, r)
	}
	return api
}

func TestDNSZoneUnlink_RefusesUnsafeReplacement(t *testing.T) {
	for _, tc := range []struct {
		field  string
		value  any
		reason string
	}{
		{"id", dnsMissing, "API_ERROR"},
		{"readOnly", true, "USAGE"},
		{"readOnly", "false", "API_ERROR"},
		{"state", "updating", "USAGE"},
		{"state", 1, "API_ERROR"},
		{"linkedVpcIds", dnsLinkedVPC, "API_ERROR"},
		{"linkedVpcIds", []any{dnsLinkedVPC, 1}, "API_ERROR"},
		{"linkedVpcIds", []any{dnsLinkedVPC, "invalid"}, "API_ERROR"},
	} {
		t.Run(tc.field, func(t *testing.T) {
			zone := map[string]any{"id": dnsPrivZone, "projectId": dbaasProject, "state": "ok", "linkedVpcIds": []string{dnsLinkedVPC}}
			zone[tc.field] = tc.value
			api := dnsUnlinkFake(zone, nil)
			reg := apiFakeRegistry(t, api)
			for _, confirmed := range []bool{false, true} {
				m, body, isErr := callNamed(t, reg, "dns_zone_unlink", map[string]any{"zone_id": dnsPrivZone, "vpc_id": dnsLinkedVPC, "confirmed": confirmed})
				if !isErr || m["reason"] != tc.reason {
					t.Fatalf("confirmed=%v: got %s, want %s", confirmed, body, tc.reason)
				}
			}
			for _, call := range api.calls {
				if !strings.HasPrefix(call, "GET ") {
					t.Errorf("unsafe replacement sent %s", call)
				}
			}
		})
	}
}

func TestDNSZoneUnlink_ProjectFromZone(t *testing.T) {
	const read = "GET dns.api.cloud.ru/v1/privateZones/" + dnsPrivZone
	for _, selected := range []string{dbaasProject, ""} {
		for _, tc := range []struct {
			name   string
			fields map[string]any
			reason string
		}{
			{"missing", nil, "API_ERROR"},
			{"missing canonical field", map[string]any{"project_id": dbaasProject}, "API_ERROR"},
			{"empty", map[string]any{"projectId": ""}, "API_ERROR"},
			{"not a UUID", map[string]any{"projectId": "invalid"}, "API_ERROR"},
			{"invalid canonical field", map[string]any{"projectId": 42, "project_id": dbaasProject}, "API_ERROR"},
			{"invalid alias", map[string]any{"projectId": dbaasProject, "project_id": 42}, "API_ERROR"},
			{"conflicting fields", map[string]any{"projectId": ownForeign, "project_id": dbaasProject}, "API_ERROR"},
			{"selected project", map[string]any{"projectId": dbaasProject}, ""},
			{"different project", map[string]any{"projectId": ownForeign}, ""},
		} {
			t.Run(selected+"/"+tc.name, func(t *testing.T) {
				zone := map[string]any{"id": dnsPrivZone, "linkedVpcIds": []string{dnsLinkedVPC}}
				maps.Copy(zone, tc.fields)
				api := dnsUnlinkFake(zone, map[string]any{"id": dnsDeleteOp, "done": true})
				reg := apiFakeRegistry(t, api)
				eng, err := reg.newEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				eng.Config.ProjectID = selected
				reg.newEngine = func(map[string]any) (*engine.Engine, error) { return eng, nil }
				args := map[string]any{"zone_id": dnsPrivZone, "vpc_id": dnsLinkedVPC}
				reason := tc.reason
				if reason == "" && selected != "" && selected != tc.fields["projectId"] {
					reason = "NOT_FOUND"
				}
				for _, confirmed := range []bool{false, true} {
					args["confirmed"] = confirmed
					api.calls = nil
					m, body, isErr := callNamed(t, reg, "dns_zone_unlink", args)
					wantCalls := []string{read}
					switch {
					case reason != "":
						if !isErr || m["reason"] != reason {
							t.Fatalf("confirmed=%v: want %s, got %s", confirmed, reason, body)
						}
					case !confirmed:
						if m["status"] != "confirmation_required" || m["project_id"] != tc.fields["projectId"] || m["project_from"] != "resource" || m["project_note"] != nil {
							t.Fatalf("expected the owner from the private zone card: %s", body)
						}
					default:
						wantCalls = append(wantCalls, "PATCH dns.api.cloud.ru/v1/privateZones/"+dnsPrivZone)
						if isErr || m["status"] != "unlinked" {
							t.Fatalf("confirmed unlink: %s", body)
						}
					}
					if !slices.Equal(api.calls, wantCalls) {
						t.Fatalf("confirmed=%v: calls %v, want %v", confirmed, api.calls, wantCalls)
					}
				}
			})
		}
	}
}

func TestDNSZoneUnlink_PublicZone(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	for _, scope := range []string{"unrestricted", "allow-project"} {
		t.Run(scope, func(t *testing.T) {
			publicReadable := true
			api := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch r.URL.Path {
				case "/v1/publicZones":
					_, _ = io.WriteString(w, `{"zones":[{"id":"`+dnsPrivZone+`"}]}`)
				case "/v1/privateZones":
					_, _ = io.WriteString(w, `{"zones":[]}`)
				case "/v1/publicZones/" + dnsPrivZone:
					if publicReadable {
						_, _ = io.WriteString(w, `{"id":"`+dnsPrivZone+`","projectId":"`+dbaasProject+`"}`)
						break
					}
					fallthrough
				case "/v1/privateZones/" + dnsPrivZone:
					http.Error(w, `{"message":"forbidden"}`, http.StatusForbidden)
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
				}
				return true
			}}
			reg := apiFakeRegistry(t, api)
			if scope == "allow-project" {
				reg.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
			}
			args := map[string]any{"zone_id": dnsPrivZone, "vpc_id": dnsLinkedVPC}
			for _, lang := range []string{i18n.EN, i18n.RU} {
				i18n.SetLang(lang)
				for _, confirmed := range []bool{false, true} {
					args["confirmed"] = confirmed
					m, body, isErr := callNamed(t, reg, "dns_zone_unlink", args)
					want := i18n.T("Only private DNS zones have VPC links", "Связи с VPC есть только у приватных зон DNS")
					if !isErr || m["reason"] != "USAGE" || !strings.Contains(body, want) {
						t.Fatalf("lang=%s confirmed=%v: expected the public-zone refusal, got %s", lang, confirmed, body)
					}
				}
			}
			publicReadable = false
			if m, body, isErr := callNamed(t, reg, "dns_zone_unlink", args); !isErr || m["reason"] != "API_ERROR" || m["access_denied"] != true {
				t.Fatalf("a private-API refusal without a public card must keep its access error: %s", body)
			}
			for _, call := range api.calls {
				if !strings.HasPrefix(call, "GET ") {
					t.Errorf("refusal sent %s", call)
				}
			}
		})
	}
}

func TestDNSZoneUnlink_RereadsLinksAndReportsOperation(t *testing.T) {
	zone := map[string]any{"id": dnsPrivZone, "projectId": dbaasProject, "state": "ok", "name": hostileName, "linkedVpcIds": []string{dnsLinkedVPC}}
	op := map[string]any{"id": dnsDeleteOp, "done": false}
	api := dnsUnlinkFake(zone, op)
	reg := apiFakeRegistry(t, api)
	args := map[string]any{"zone_id": dnsPrivZone, "vpc_id": dnsLinkedVPC}
	preview, body, _ := callNamed(t, reg, "dns_zone_unlink", args)
	markers, _ := preview["_untrusted"].([]any)
	if preview["status"] != "confirmation_required" || !slices.Contains(markers, any("target")) {
		t.Fatalf("unmarked preview: %s", body)
	}
	// Someone links a second VPC while the person reads the preview.
	zone["linkedVpcIds"] = []string{dnsLinkedVPC, subnetOtherVP}
	args["confirmed"] = true
	out, body, isErr := callNamed(t, reg, "dns_zone_unlink", args)
	markers, _ = out["_untrusted"].([]any)
	next, _ := out["next_args"].(map[string]any)
	if isErr || out["status"] != "unlinking" || out["next_tool"] != "dns_operation" || next["operation_id"] != dnsDeleteOp ||
		!slices.Contains(markers, any("operation_id")) || !slices.Contains(markers, any("next_args")) {
		t.Fatalf("pending operation: %s", body)
	}
	patch := "PATCH dns.api.cloud.ru/v1/privateZones/" + dnsPrivZone
	if got := api.bodies[patch]; got != `{"linkedVpcIds":["`+subnetOtherVP+`"]}` {
		t.Fatalf("PATCH sent %q", got)
	}
	zone["state"] = "updating"
	previous := len(api.calls)
	if m, body, isErr := callNamed(t, reg, "dns_zone_unlink", args); !isErr || m["reason"] != "USAGE" || slices.Contains(api.calls[previous:], patch) {
		t.Fatalf("repeated pending unlink: %s, calls %v", body, api.calls[previous:])
	}
	zone["state"] = "ok"
	op["done"], op["error"] = true, map[string]any{"code": 7, "message": hostileName}
	out, body, isErr = callNamed(t, reg, "dns_zone_unlink", args)
	markers, _ = out["_untrusted"].([]any)
	if !isErr || out["reason"] != "API_ERROR" || out["operation_id"] != dnsDeleteOp || !slices.Contains(markers, any("error")) {
		t.Fatalf("failed operation: %s", body)
	}
	if msg, _ := out["error"].(string); strings.ContainsAny(msg, "\r\n") || !strings.Contains(msg, quoteCloud(hostileName)) {
		t.Errorf("operation error must keep the cloud message quoted on one line: %q", msg)
	}
}
