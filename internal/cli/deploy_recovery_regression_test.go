// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type failingAuthProvider struct {
	err error
}

func (f failingAuthProvider) Token(context.Context) (auth.Token, error) {
	return auth.Token{}, f.err
}

func untrustedContains(got map[string]any, field string) bool {
	u, _ := got["_untrusted"].([]any)
	for _, item := range u {
		if s, ok := item.(string); ok && s == field {
			return true
		}
	}
	return false
}

// End-to-end CLI and MCP regression test for floating IP verification when
// interfaces omit primary=true (foreign FIP, missing FIP ID, single or dual
// non-primary interfaces even when one reports the recorded FIP, ambiguous
// primary), when an explicit primary=true interface succeeds, and when
// Auth.Token fails for a deployment with a recorded FloatingIPID.
func TestDeploy_NoExplicitPrimaryAndAuthFailure_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID   = "00000000-0000-4000-8000-00000000c101"
		fipA     = "00000000-0000-4000-8000-00000000c10a"
		fipB     = "00000000-0000-4000-8000-00000000c10b"
		ifaceID  = "00000000-0000-4000-8000-00000000c103"
		iface2ID = "00000000-0000-4000-8000-00000000c104"
		vmIP     = "203.0.113.81"
	)

	cases := []struct {
		name         string
		vmCardJSON   string
		authErr      error
		expectFail   bool
		expectStatus string
	}{
		{
			name:         "no_primary_foreign_fip_on_first_interface",
			vmCardJSON:   `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + ifaceID + `","primary":false,"state":"created","floating_ip_id":"` + fipB + `","floating_ip":{"id":"` + fipB + `","ip_address":"` + vmIP + `","state":"in_use"}}]}`,
			expectFail:   true,
			expectStatus: "partial",
		},
		{
			name:         "no_primary_missing_fip_id_incomplete_card",
			vmCardJSON:   `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + ifaceID + `","primary":false,"state":"created","floating_ip":{"id":"","ip_address":"` + vmIP + `","state":"in_use"}}]}`,
			expectFail:   true,
			expectStatus: "partial",
		},
		{
			name:         "single_no_primary_matching_fip_refused_before_ssh",
			vmCardJSON:   `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + ifaceID + `","primary":false,"state":"created","floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}}]}`,
			expectFail:   true,
			expectStatus: "partial",
		},
		{
			name:         "two_interfaces_omitting_primary_with_saved_fip_on_first_refused_before_ssh",
			vmCardJSON:   `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + ifaceID + `","state":"created","floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}},{"id":"` + iface2ID + `","state":"created"}]}`,
			expectFail:   true,
			expectStatus: "partial",
		},
		{
			name:         "two_interfaces_primary_false_with_saved_fip_on_second_refused_before_ssh",
			vmCardJSON:   `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + iface2ID + `","primary":false,"state":"created"},{"id":"` + ifaceID + `","primary":false,"state":"created","floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}}]}`,
			expectFail:   true,
			expectStatus: "partial",
		},
		{
			name:         "two_interfaces_ambiguous_double_primary_refused_before_ssh",
			vmCardJSON:   `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}},{"id":"` + iface2ID + `","primary":true,"state":"created"}]}`,
			expectFail:   true,
			expectStatus: "partial",
		},
		{
			name:       "explicit_primary_consistent_card_succeeds",
			vmCardJSON: `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + iface2ID + `","primary":false,"state":"created"},{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}}]}`,
			expectFail: false,
		},
		{
			name:         "recorded_fip_auth_token_error_stops_before_reach_ssh",
			vmCardJSON:   `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[{"id":"` + ifaceID + `","primary":true,"state":"created","floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}}]}`,
			authErr:      clerrors.New(clerrors.CodeAuthFailed, "iam denied", ""),
			expectFail:   true,
			expectStatus: "partial",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			dir := w.dir
			writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")

			resetState := func() {
				sf := &state.File{
					Version: 1,
					Deployments: []state.DeploymentRecord{{
						ID:           "dep-check",
						VMID:         vmUUID,
						VMIP:         vmIP,
						FloatingIPID: fipA,
						VMName:       "evo-web",
						ProjectID:    pvProject,
						Region:       pvZone,
						SSHUser:      "user1",
						Status:       "provisioned",
						ComposeHash:  "old-hash",
					}},
				}
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}
			}

			var mu sync.Mutex
			tcpProbes, sshConnects, fipCreates, vmCreates := 0, 0, 0, 0
			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				if tc.authErr != nil {
					e.Auth = failingAuthProvider{err: tc.authErr}
				}
				e.SSHDial = func(_ context.Context, _ string) error {
					mu.Lock()
					tcpProbes++
					mu.Unlock()
					return nil
				}
				e.Deployer = countingParityDeployer{onConnect: func() {
					mu.Lock()
					sshConnects++
					mu.Unlock()
				}}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						return consentJSON(http.StatusOK, tc.vmCardJSON), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
						return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
						return consentJSON(http.StatusOK, `{"items":[]}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						mu.Lock()
						fipCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"`+fipB+`","ip_address":"203.0.113.99","state":"in_use"}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						mu.Lock()
						vmCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000c199","name":"evo-web","state":"running"}]`), nil
					}
				}
				return world(r)
			}

			// CLI --yes --json
			resetState()
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			newProcess()
			code, stdout, stderr := runCLI(t, "", "deploy", "--yes", "--json")
			if tc.expectFail {
				if code != clerrors.ExitAPI || stdout != "" {
					t.Fatalf("CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != tc.expectStatus || env.Details["vm_id"] != vmUUID {
					t.Fatalf("CLI envelope=%+v ok=%v, want API_ERROR + status=%s + vm_id=%s", env, ok, tc.expectStatus, vmUUID)
				}
				// Confirmed CLI deploy (--yes) must mark FIP unconfirmed and clear VMIP.
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec := sf.ActiveComposeDeployment()
				if rec == nil || rec.FloatingIPID != fipA || rec.VMIP != "" || !rec.FloatingIPUnconfirmed || rec.Status != "provisioned" {
					t.Fatalf("CLI confirmed failure state = %+v, want FloatingIPID=%s VMIP=\"\" FloatingIPUnconfirmed=true Status=provisioned", rec, fipA)
				}
				// Read-only CLI preview (--dry-run) must leave state untouched.
				resetState()
				newProcess()
				dcode, dout, derr := runCLI(t, "", "deploy", "--dry-run", "--json")
				if dcode != clerrors.ExitAPI || dout != "" {
					t.Fatalf("CLI dry-run exit=%d want=%d stdout=%q stderr=%q", dcode, clerrors.ExitAPI, dout, derr)
				}
				sfDry, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				recDry := sfDry.ActiveComposeDeployment()
				if recDry == nil || recDry.FloatingIPID != fipA || recDry.VMIP != vmIP || recDry.FloatingIPUnconfirmed || recDry.Status != "provisioned" {
					t.Fatalf("CLI dry-run altered state: %+v", recDry)
				}
			} else if code != 0 {
				t.Fatalf("CLI consistent card exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}

			// MCP deploy (preview and confirmed)
			srv := newParityServer()
			var previewToken string
			for _, confirmed := range []bool{false, true} {
				resetState()
				callArgs := map[string]any{"confirmed": confirmed}
				if confirmed && previewToken != "" {
					callArgs["preview_token"] = previewToken
				}
				raw := stdioRaw(t, srv, "deploy", callArgs)
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if tc.expectFail {
					if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != tc.expectStatus {
						t.Fatalf("MCP confirmed=%v got isErr=%v %s, want API_ERROR + status=%s", confirmed, reply.isErr, reply.text, tc.expectStatus)
					}
					if got["vm_id"] != vmUUID || !untrustedContains(got, "vm_id") {
						t.Fatalf("MCP confirmed=%v missing top-level vm_id or _untrusted mark: %s", confirmed, reply.text)
					}
					sf, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					rec := sf.ActiveComposeDeployment()
					// Preview (confirmed=false) and unpinned confirmed=true without preview_token
					// both stop in read-only preview and must leave state untouched.
					if rec == nil || rec.FloatingIPID != fipA || rec.VMIP != vmIP || rec.FloatingIPUnconfirmed || rec.Status != "provisioned" {
						t.Fatalf("MCP confirmed=%v (read-only preview refusal) altered state: %+v", confirmed, rec)
					}
				} else {
					if !confirmed {
						if got["status"] != "confirmation_required" {
							t.Fatalf("MCP preview consistent card unexpected: %s", reply.text)
						}
						previewToken, _ = got["preview_token"].(string)
					} else if reply.isErr || got["status"] != "ok" {
						t.Fatalf("MCP confirmed consistent card failed: isErr=%v %s", reply.isErr, reply.text)
					}
				}
			}

			mu.Lock()
			gotProbes, gotSSH, gotFIPs, gotVMs := tcpProbes, sshConnects, fipCreates, vmCreates
			mu.Unlock()
			if tc.expectFail {
				if gotProbes != 0 || gotSSH != 0 || gotFIPs != 0 || gotVMs != 0 {
					t.Fatalf("failure side effects tcpProbes=%d ssh=%d createFIP=%d createVM=%d, want all 0",
						gotProbes, gotSSH, gotFIPs, gotVMs)
				}
			} else if gotSSH == 0 || gotFIPs != 0 || gotVMs != 0 {
				t.Fatalf("consistent card side effects ssh=%d createFIP=%d createVM=%d, want >0 / 0 / 0",
					gotSSH, gotFIPs, gotVMs)
			}
		})
	}
}

// Regression test verifying that after deploy_apply creates a VM (wait=false or
// partial) and .evo/state.json is deleted, repeated previews still promise
// continue_existing_vm=true AND confirmed apply (MCP, CLI EN, CLI RU) actually
// continues that exact VM with 0 extra POST /vms and restores state.json, while
// a foreign VM without plan creation confirmation is still refused with USAGE.
func TestDeployApply_ContinueOwnVMAfterStateDeleted_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return nil }
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID  = "plan-0123456789e1"
		vmUUID  = "00000000-0000-4000-8000-00000000e101"
		fipUUID = "00000000-0000-4000-8000-00000000e102"
		ifaceID = "00000000-0000-4000-8000-00000000e103"
		vmIP    = "203.0.113.84"
	)

	for _, applyMode := range []string{"mcp-plan-id", "mcp-next-args", "cli-en", "cli-ru"} {
		t.Run("wait_false_then_delete_state/"+applyMode, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			dir := w.dir
			saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))

			var mu sync.Mutex
			vmCreates, fipCreates := 0, 0
			created := false
			vmState := "creating"
			vmDesc := ""

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						body, _ := io.ReadAll(r.Body)
						var req struct {
							Description string `json:"description"`
						}
						_ = json.Unmarshal(body, &req)
						mu.Lock()
						vmCreates++
						created = true
						vmDesc = req.Description
						mu.Unlock()
						return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-recovery","state":"creating"}]`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						mu.Lock()
						has := created
						st := vmState
						desc := vmDesc
						mu.Unlock()
						if !has {
							return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
						}
						// Intentionally omit created_time to prove plan confirmation
						// (UUID + name + evo description) authorizes continuation
						// without relying on CreatedAt clock heuristics.
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"`+st+`","description":`+strconv.Quote(desc)+`,"availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						mu.Lock()
						has := created
						st := vmState
						desc := vmDesc
						mu.Unlock()
						if !has {
							return consentJSON(http.StatusNotFound, `{"error":"not found"}`), nil
						}
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"`+st+`","description":`+strconv.Quote(desc)+`,"availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"in_use"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
						return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						mu.Lock()
						fipCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					}
				}
				return world(r)
			}

			// Step 1: create VM with wait=false -> returns status=creating, saves plan.Continuation.
			i18n.SetLang(i18n.EN)
			srv := newParityServer()
			raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true, "wait": false})
			reply, _ := roDecode(t, raw)
			first := parseObject(reply.text)
			if reply.isErr || first["status"] != "creating" || first["vm_id"] != vmUUID {
				t.Fatalf("step 1 deploy_apply(wait=false): isErr=%v %s", reply.isErr, reply.text)
			}
			nextArgs, _ := first["next_args"].(map[string]any)
			if nextArgs == nil || nextArgs["vm_id"] != vmUUID {
				t.Fatalf("step 1 missing next_args.vm_id: %s", reply.text)
			}
			mu.Lock()
			vmState = "running"
			createsAfterStep1 := vmCreates
			mu.Unlock()
			if createsAfterStep1 != 1 {
				t.Fatalf("step 1 POST /vms = %d, want 1", createsAfterStep1)
			}

			// Step 2: delete only .evo/state.json while keeping the plan file on disk.
			if err := os.Remove(state.DefaultPath(dir)); err != nil {
				t.Fatal(err)
			}

			// Step 3: call preview twice -> both must report continue_existing_vm=true with plan_id and vm_id.
			for attempt := 1; attempt <= 2; attempt++ {
				pRaw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
				pReply, _ := roDecode(t, pRaw)
				prev := parseObject(pReply.text)
				if prev["status"] != "confirmation_required" || prev["continue_existing_vm"] != true || prev["vm_id"] != vmUUID || prev["plan_id"] != planID {
					t.Fatalf("preview #%d unexpected: %s", attempt, pReply.text)
				}
			}

			// Step 4: confirmed apply must succeed on the same VM with 0 extra POST /vms and restore state.json.
			switch applyMode {
			case "mcp-plan-id":
				cRaw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
				cReply, _ := roDecode(t, cRaw)
				got := parseObject(cReply.text)
				if cReply.isErr || got["status"] != "running" || got["vm_id"] != vmUUID || got["public_ip"] != vmIP {
					t.Fatalf("mcp-plan-id apply failed: isErr=%v %s", cReply.isErr, cReply.text)
				}
			case "mcp-next-args":
				cRaw := stdioRaw(t, srv, "deploy_apply", nextArgs)
				cReply, _ := roDecode(t, cRaw)
				got := parseObject(cReply.text)
				if cReply.isErr || got["status"] != "running" || got["vm_id"] != vmUUID || got["public_ip"] != vmIP {
					t.Fatalf("mcp-next-args apply failed: isErr=%v %s", cReply.isErr, cReply.text)
				}
			case "cli-en":
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				newProcess()
				code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
				if code != 0 {
					t.Fatalf("cli-en exit=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
				got := parseObject(stdout)
				if got["status"] != "running" || got["vm_id"] != vmUUID || got["public_ip"] != vmIP {
					t.Fatalf("cli-en output unexpected: %s", stdout)
				}
			case "cli-ru":
				t.Setenv("EVO_LANG", i18n.RU)
				i18n.SetLang(i18n.RU)
				newProcess()
				code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
				if code != 0 {
					t.Fatalf("cli-ru exit=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
				got := parseObject(stdout)
				if got["status"] != "running" || got["vm_id"] != vmUUID || got["public_ip"] != vmIP {
					t.Fatalf("cli-ru output unexpected: %s", stdout)
				}
			}

			mu.Lock()
			finalVMCreates, finalFIPCreates := vmCreates, fipCreates
			mu.Unlock()
			if finalVMCreates != 1 {
				t.Fatalf("POST /vms = %d, want 1 (0 extra VM creates on continuation)", finalVMCreates)
			}
			if finalFIPCreates != 0 {
				t.Fatalf("POST /floating-ips = %d, want 0 (existing FIP confirmed)", finalFIPCreates)
			}
			sf, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatalf("state.json was not restored: %v", err)
			}
			rec := sf.FindDeployment(vmUUID)
			if rec == nil || rec.Status != "running" || rec.VMIP != vmIP || rec.FloatingIPID != fipUUID {
				t.Fatalf("restored state record = %+v, want running VM %s with IP %s and FIP %s", rec, vmUUID, vmIP, fipUUID)
			}
		})
	}

	t.Run("partial_then_delete_state_continues_without_recreating", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))

		var mu sync.Mutex
		vmCreates, fipCreates := 0, 0
		created := false
		fipConfirmed := false
		vmDesc := ""

		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				switch {
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
					body, _ := io.ReadAll(r.Body)
					var req struct {
						Description string `json:"description"`
					}
					_ = json.Unmarshal(body, &req)
					mu.Lock()
					vmCreates++
					created = true
					vmDesc = req.Description
					mu.Unlock()
					return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-recovery","state":"running"}]`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					mu.Lock()
					has, desc := created, vmDesc
					mu.Unlock()
					if !has {
						return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
					}
					return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","description":`+strconv.Quote(desc)+`,"availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
					mu.Lock()
					ok := fipConfirmed
					desc := vmDesc
					mu.Unlock()
					if !ok {
						// Initial run: interface reports FIP but GET /floating-ips returns error -> partial.
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","description":`+strconv.Quote(desc)+`,"availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"error"}}]}`), nil
					}
					return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running","description":`+strconv.Quote(desc)+`,"availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"in_use"}}]}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
					mu.Lock()
					ok := fipConfirmed
					mu.Unlock()
					if !ok {
						return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"error","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
					}
					return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
					mu.Lock()
					fipCreates++
					mu.Unlock()
					return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000e199","ip_address":"203.0.113.99","state":"in_use"}`), nil
				}
			}
			return world(r)
		}

		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
		reply, _ := roDecode(t, raw)
		got := parseObject(reply.text)
		if !reply.isErr || got["status"] != "partial" || got["vm_id"] != vmUUID {
			t.Fatalf("step 1 partial expected, got isErr=%v %s", reply.isErr, reply.text)
		}

		// Delete state.json and flip FIP to confirmed.
		if err := os.Remove(state.DefaultPath(dir)); err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		fipConfirmed = true
		mu.Unlock()

		// Preview reports continuation with recorded FIP (creates=[]).
		pRaw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
		pReply, _ := roDecode(t, pRaw)
		prev := parseObject(pReply.text)
		creates, _ := prev["creates"].([]any)
		if prev["continue_existing_vm"] != true || prev["vm_id"] != vmUUID || prev["floating_ip_id"] != fipUUID || len(creates) != 0 {
			t.Fatalf("partial continuation preview unexpected: %s", pReply.text)
		}

		// Confirmed apply continues the same VM and FIP without recreating either.
		cRaw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
		cReply, _ := roDecode(t, cRaw)
		done := parseObject(cReply.text)
		if cReply.isErr || done["status"] != "running" || done["vm_id"] != vmUUID || done["floating_ip_id"] != fipUUID {
			t.Fatalf("partial continuation apply failed: isErr=%v %s", cReply.isErr, cReply.text)
		}
		mu.Lock()
		gotVMs, gotFIPs := vmCreates, fipCreates
		mu.Unlock()
		if gotVMs != 1 || gotFIPs != 0 {
			t.Fatalf("partial continuation mutations POST /vms=%d POST /floating-ips=%d, want 1/0", gotVMs, gotFIPs)
		}
	})

	t.Run("foreign_vm_without_plan_confirmation_is_still_refused", func(t *testing.T) {
		const foreignVM = "00000000-0000-4000-8000-00000000e1ff"
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))

		var mu sync.Mutex
		vmCreates, fipCreates := 0, 0
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[{"id":"`+foreignVM+`","name":"web-recovery","state":"running","description":"created-by-someone-else","availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+foreignVM:
					return consentJSON(http.StatusOK, `{"id":"`+foreignVM+`","name":"web-recovery","state":"running","description":"created-by-someone-else","availability_zone":{"id":"`+pvZone+`"}}`), nil
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
					mu.Lock()
					vmCreates++
					mu.Unlock()
					return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000e198","name":"web-recovery","state":"running"}]`), nil
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
					mu.Lock()
					fipCreates++
					mu.Unlock()
					return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000e197","ip_address":"203.0.113.97","state":"in_use"}`), nil
				}
			}
			return world(r)
		}

		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		// Even if a caller first calls preview with the foreign vm_id, preview must
		// NOT grant CreatedByPlan; confirmed apply must still refuse with USAGE.
		_ = stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "vm_id": foreignVM, "confirmed": false})
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "vm_id": foreignVM, "confirmed": true})
		reply, _ := roDecode(t, raw)
		got := parseObject(reply.text)
		if !reply.isErr || got["reason"] != clerrors.CodeUsage {
			t.Fatalf("foreign VM must be refused with USAGE, got isErr=%v %s", reply.isErr, reply.text)
		}
		if !strings.Contains(reply.text, "did not create it") {
			t.Fatalf("foreign VM refusal missing ownership message: %s", reply.text)
		}
		mu.Lock()
		gotVMs, gotFIPs := vmCreates, fipCreates
		mu.Unlock()
		if gotVMs != 0 || gotFIPs != 0 {
			t.Fatalf("foreign VM refusal mutated cloud: POST /vms=%d POST /floating-ips=%d, want 0/0", gotVMs, gotFIPs)
		}
	})
}

// Regression test verifying that ordinary deploy (CLI and MCP) checks saved
// unfinished plans via GetVMDetail before planning or creating a new VM when
// state.json was removed and GET /vms returns an empty list: 0 POST /vms and
// 0 POST /floating-ips.
func TestDeploy_SavedPlanEmptyListBlocksDuplicate_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		planID = "plan-0123456789f1"
		vmUUID = "00000000-0000-4000-8000-00000000f101"
	)

	for _, tc := range []struct {
		name       string
		detailCode int
		detailBody string
	}{
		{
			name:       "empty_list_but_vm_detail_available",
			detailCode: http.StatusOK,
			detailBody: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","availability_zone":{"id":"` + pvZone + `"}}`,
		},
		{
			name:       "empty_list_and_vm_detail_500",
			detailCode: http.StatusInternalServerError,
			detailBody: `{"error":"internal error"}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			dir := w.dir
			writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")

			plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			plan.Continuation = &deployplan.ContinuationBinding{
				VMID:          vmUUID,
				CreatedByPlan: true,
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			_ = os.Remove(state.DefaultPath(dir))

			var mu sync.Mutex
			vmCreates, fipCreates, detailReads := 0, 0, 0
			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+pvImage:
						return consentJSON(http.StatusOK, `{"id":"`+pvImage+`","name":"Ubuntu-24.04","project_id":"`+pvProject+`","os":"ubuntu","visibility":"public","min_disk":10,"metadata_fields":[]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						return consentJSON(http.StatusOK, `{"items":[]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						mu.Lock()
						detailReads++
						mu.Unlock()
						return consentJSON(tc.detailCode, tc.detailBody), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						mu.Lock()
						vmCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000f199","name":"evo-web","state":"running"}]`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						mu.Lock()
						fipCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000f198","ip_address":"203.0.113.98","state":"available"}`), nil
					}
				}
				return world(r)
			}

			// CLI dry-run and CLI --yes must both refuse without creating a VM or FIP.
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			for _, cliArgs := range [][]string{
				{"deploy", "--dry-run", "--json"},
				{"deploy", "--yes", "--json"},
			} {
				newProcess()
				code, stdout, stderr := runCLI(t, "", cliArgs...)
				if code == 0 || stdout != "" {
					t.Fatalf("CLI %v must refuse: exit=%d stdout=%q stderr=%q", cliArgs, code, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Details["vm_id"] != vmUUID {
					t.Fatalf("CLI %v envelope=%+v ok=%v, want vm_id=%s", cliArgs, env, ok, vmUUID)
				}
			}

			// MCP deploy (preview and confirmed) must both refuse with top-level vm_id in _untrusted.
			srv := newParityServer()
			for _, confirmed := range []bool{false, true} {
				raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": confirmed})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["status"] == "confirmation_required" || got["status"] == "ok" {
					t.Fatalf("MCP deploy(confirmed=%v) must refuse, got isErr=%v %s", confirmed, reply.isErr, reply.text)
				}
				if got["vm_id"] != vmUUID || !untrustedContains(got, "vm_id") {
					t.Fatalf("MCP deploy(confirmed=%v) missing top-level vm_id or _untrusted: %s", confirmed, reply.text)
				}
			}

			mu.Lock()
			gotVMs, gotFIPs, gotReads := vmCreates, fipCreates, detailReads
			mu.Unlock()
			if gotReads < 4 || gotVMs != 0 || gotFIPs != 0 {
				t.Fatalf("GetVMDetail=%d POST /vms=%d POST /floating-ips=%d, want >=4 / 0 / 0", gotReads, gotVMs, gotFIPs)
			}
		})
	}
}

// Regression test verifying that early errors in MCP deploy and deploy_apply
// include top-level vm_id (marked in _untrusted) whenever vm_id is known within
// the allowed project, and strictly withhold vm_id on --allow-project refusals.
func TestDeployAndDeployApply_EarlyErrorsTopLevelVMID_MCPAndAllowProject(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		planID         = "plan-0123456789d1"
		otherPlanID    = "plan-0123456789d2"
		vmUUID         = "00000000-0000-4000-8000-00000000d101"
		foreignVMUUID  = "00000000-0000-4000-8000-00000000d102"
		otherProjectID = "00000000-0000-4000-8000-000000009991"
		otherProjVM    = "00000000-0000-4000-8000-00000000d199"
		continuedVM    = `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[{"id":"` + parityNIC + `","primary":true,"state":"created"}]}`
	)

	assertEarlyVMID := func(t *testing.T, label string, raw []byte, wantReason, wantVMID string) {
		t.Helper()
		reply, _ := roDecode(t, raw)
		got := parseObject(reply.text)
		if !reply.isErr || got["reason"] != wantReason {
			t.Fatalf("%s: got isErr=%v reason=%v, want true / %s\nbody: %s", label, reply.isErr, got["reason"], wantReason, reply.text)
		}
		if got["vm_id"] != wantVMID {
			t.Fatalf("%s: top-level vm_id=%v, want %s\nbody: %s", label, got["vm_id"], wantVMID, reply.text)
		}
		if !untrustedContains(got, "vm_id") {
			t.Fatalf("%s: _untrusted=%v must include vm_id\nbody: %s", label, got["_untrusted"], reply.text)
		}
	}

	// Case 1: deploy with missing compose (COMPOSE_NOT_FOUND) and known VM in deployment state.
	t.Run("deploy_compose_not_found_with_known_deployment", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		sf := &state.File{
			Version: 1,
			Deployments: []state.DeploymentRecord{{
				ID:        "dep-1",
				VMID:      vmUUID,
				VMIP:      "203.0.113.11",
				VMName:    "evo-web",
				ProjectID: pvProject,
				Region:    pvZone,
				SSHUser:   "user1",
				Status:    "running",
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		raw := stdioRaw(t, srv, "deploy", map[string]any{"compose_file": "missing-compose.yml", "confirmed": true})
		assertEarlyVMID(t, "deploy compose_not_found", raw, clerrors.CodeComposeNotFound, vmUUID)
	})

	// Case 2: deploy_apply with GET /vms -> 403 (AUTH_FAILED) and known vm_id from plan continuation.
	t.Run("deploy_apply_list_403_from_plan_continuation", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
		plan.Continuation = &deployplan.ContinuationBinding{VMID: vmUUID, CreatedByPlan: true}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID {
				return consentJSON(http.StatusOK, continuedVM), nil
			}
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms" {
				return consentJSON(http.StatusForbidden, `{"error":"forbidden"}`), nil
			}
			return world(r)
		}
		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
		assertEarlyVMID(t, "deploy_apply list 403", raw, clerrors.CodeAuthFailed, vmUUID)
	})

	// Case 3: deploy_apply with empty VM list (VM_NOT_FOUND) and known vm_id from plan continuation.
	t.Run("deploy_apply_empty_list_vm_not_found", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
		plan.Continuation = &deployplan.ContinuationBinding{VMID: vmUUID, CreatedByPlan: true}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID {
				return consentJSON(http.StatusOK, continuedVM), nil
			}
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms" {
				return consentJSON(http.StatusOK, `{"items":[]}`), nil
			}
			return world(r)
		}
		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
		assertEarlyVMID(t, "deploy_apply empty list", raw, clerrors.CodeVMNotFound, vmUUID)
	})

	// Case 4: deploy_apply with explicit vm_id and VM card GET /vms/<id> -> 403 (AUTH_FAILED).
	t.Run("deploy_apply_explicit_vm_id_card_403", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID {
				return consentJSON(http.StatusForbidden, `{"error":"forbidden"}`), nil
			}
			return world(r)
		}
		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		for _, confirmed := range []bool{false, true} {
			raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "vm_id": vmUUID, "confirmed": confirmed})
			assertEarlyVMID(t, "deploy_apply explicit vm_id card 403", raw, clerrors.CodeAuthFailed, vmUUID)
		}
	})

	// Case 5: deploy_apply with explicit vm_id and VM list GET /vms -> 403 (AUTH_FAILED).
	t.Run("deploy_apply_explicit_vm_id_list_403", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
				switch r.URL.Path {
				case "/api/v1/vms/" + vmUUID:
					return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"running"}`), nil
				case "/api/v1/vms":
					return consentJSON(http.StatusForbidden, `{"error":"forbidden"}`), nil
				}
			}
			return world(r)
		}
		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "vm_id": vmUUID, "confirmed": true})
		assertEarlyVMID(t, "deploy_apply explicit vm_id list 403", raw, clerrors.CodeAuthFailed, vmUUID)
	})

	// Case 6: deploy_apply existing VM conflict (USAGE: foreign VM conflict and name mismatch).
	t.Run("deploy_apply_existing_vm_conflict_usage", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet {
				switch r.URL.Path {
				case "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[{"id":"`+foreignVMUUID+`","name":"web-recovery","state":"running","description":"foreign"}],"total":1}`), nil
				case "/api/v1/vms/" + vmUUID:
					return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"different-name","state":"running"}`), nil
				}
			}
			return world(r)
		}
		i18n.SetLang(i18n.EN)
		srv := newParityServer()

		// 6a: foreign VM with same name (no explicit vm_id).
		rawForeign := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
		assertEarlyVMID(t, "deploy_apply foreign VM conflict", rawForeign, clerrors.CodeUsage, foreignVMUUID)

		// 6b: explicit vm_id pointing to a VM with a different name.
		rawMismatch := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "vm_id": vmUUID, "confirmed": true})
		assertEarlyVMID(t, "deploy_apply name mismatch", rawMismatch, clerrors.CodeUsage, vmUUID)
	})

	// Negative control: --allow-project refusal (NOT_FOUND / CONFIG_INVALID) must
	// NEVER disclose a foreign project's vm_id at top level or in body text.
	t.Run("allow_project_negative_control_never_leaks_foreign_vm_id", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n")

		// Save a deployment belonging to otherProjectID (disallowed).
		sf := &state.File{
			Version: 1,
			Deployments: []state.DeploymentRecord{{
				ID:        "dep-other",
				VMID:      otherProjVM,
				VMIP:      "203.0.113.99",
				VMName:    "evo-other",
				ProjectID: otherProjectID,
				Region:    pvZone,
				SSHUser:   "user1",
				Status:    "running",
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Save a plan belonging to otherProjectID with Continuation.VMID = otherProjVM.
		otherPlan := saveTestDeployPlan(t, dir, otherPlanID, time.Now().Add(time.Hour))
		otherPlan.ProjectID = otherProjectID
		otherPlan.Continuation = &deployplan.ContinuationBinding{VMID: otherProjVM, CreatedByPlan: true}
		if err := deployplan.Save(dir, otherPlan); err != nil {
			t.Fatal(err)
		}

		i18n.SetLang(i18n.EN)
		allowed := projectscope.New([]string{pvProject})
		srv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
			if p, _ := o["ProjectID"].(string); p != "" {
				if err := checkAllowedProject(allowed, p, ""); err != nil {
					return nil, err
				}
			}
			if o == nil {
				o = map[string]any{}
			}
			return toolEngine(o)
		}, "fixture")
		srv.SetProjectBound()
		declareStateDir(srv)

		// 1. deploy against a directory whose state belongs to another project -> NOT_FOUND, no vm_id.
		for _, confirmed := range []bool{false, true} {
			raw := stdioRaw(t, srv, "deploy", map[string]any{"compose_file": "missing.yml", "confirmed": confirmed})
			reply, _ := roDecode(t, raw)
			got := parseObject(reply.text)
			if !reply.isErr || (got["reason"] != clerrors.CodeNotFound && got["reason"] != clerrors.CodeConfigInvalid) {
				t.Fatalf("allow-project deploy(confirmed=%v) got isErr=%v %s, want NOT_FOUND/CONFIG_INVALID", confirmed, reply.isErr, reply.text)
			}
			if _, has := got["vm_id"]; has || strings.Contains(reply.text, otherProjVM) {
				t.Fatalf("allow-project deploy(confirmed=%v) leaked foreign vm_id: %s", confirmed, reply.text)
			}
		}

		// 2. deploy_apply against a plan belonging to another project -> NOT_FOUND/CONFIG_INVALID, no vm_id.
		for _, args := range []map[string]any{
			{"plan_id": otherPlanID, "confirmed": true},
			{"plan_id": otherPlanID, "vm_id": otherProjVM, "confirmed": true},
		} {
			raw := stdioRaw(t, srv, "deploy_apply", args)
			reply, _ := roDecode(t, raw)
			got := parseObject(reply.text)
			if !reply.isErr || !slices.Contains([]string{clerrors.CodeNotFound, clerrors.CodeConfigInvalid}, got["reason"].(string)) {
				t.Fatalf("allow-project deploy_apply(%v) got isErr=%v %s, want NOT_FOUND/CONFIG_INVALID", args, reply.isErr, reply.text)
			}
			if _, has := got["vm_id"]; has || strings.Contains(reply.text, otherProjVM) {
				t.Fatalf("allow-project deploy_apply(%v) leaked foreign vm_id: %s", args, reply.text)
			}
		}

		// 3. deploy without state.json + IAM 401 when only a foreign project's saved plan exists:
		// must NEVER leak otherProjVM (both for admitted default project and disallowed explicit project_id).
		_ = os.Remove(state.DefaultPath(dir))
		prevEngine := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prevEngine(o)
			if err != nil {
				return nil, err
			}
			e.Auth = failingAuthProvider{err: clerrors.New(clerrors.CodeAuthFailed, "IAM 401 unauthorized", "")}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prevEngine })

		for _, args := range []map[string]any{
			{"confirmed": false},
			{"confirmed": true},
			{"project_id": otherProjectID, "confirmed": false},
			{"project_id": otherProjectID, "confirmed": true},
		} {
			raw := stdioRaw(t, srv, "deploy", args)
			reply, _ := roDecode(t, raw)
			got := parseObject(reply.text)
			if !reply.isErr {
				t.Fatalf("allow-project deploy(%v) expected error, got: %s", args, reply.text)
			}
			if _, has := got["vm_id"]; has || strings.Contains(reply.text, otherProjVM) {
				t.Fatalf("allow-project deploy(%v) leaked foreign plan vm_id: %s", args, reply.text)
			}
		}
	})

	// Case 7: ordinary MCP deploy without state.json + unique valid saved continuation plan A + IAM 401 ->
	// AUTH_FAILED with top-level vm_id=A and "vm_id" in _untrusted (both unrestricted and --allow-project).
	t.Run("deploy_iam_401_without_state_from_unique_saved_plan", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n")
		_ = os.Remove(state.DefaultPath(dir))

		plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
		plan.CreatedVM = &deployplan.CreatedVMBinding{VMID: vmUUID, Description: "evo-vm-test"}
		plan.Continuation = &deployplan.ContinuationBinding{VMID: vmUUID, CreatedByPlan: true, Description: "evo-vm-test"}
		if err := deployplan.Save(dir, plan); err != nil {
			t.Fatal(err)
		}

		prevEngine := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prevEngine(o)
			if err != nil {
				return nil, err
			}
			e.Auth = failingAuthProvider{err: clerrors.New(clerrors.CodeAuthFailed, "IAM 401 unauthorized", "")}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prevEngine })

		i18n.SetLang(i18n.EN)
		srv := newParityServer()
		for _, confirmed := range []bool{false, true} {
			raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": confirmed})
			assertEarlyVMID(t, "deploy without state + IAM 401", raw, clerrors.CodeAuthFailed, vmUUID)
		}

		// Under --allow-project admitting pvProject, the same plan A is still reported.
		allowed := projectscope.New([]string{pvProject})
		boundSrv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
			if p, _ := o["ProjectID"].(string); p != "" {
				if err := checkAllowedProject(allowed, p, ""); err != nil {
					return nil, err
				}
			}
			if o == nil {
				o = map[string]any{}
			}
			return toolEngine(o)
		}, "fixture")
		boundSrv.SetProjectBound()
		declareStateDir(boundSrv)
		for _, confirmed := range []bool{false, true} {
			raw := stdioRaw(t, boundSrv, "deploy", map[string]any{"confirmed": confirmed})
			assertEarlyVMID(t, "allow-project deploy without state + IAM 401", raw, clerrors.CodeAuthFailed, vmUUID)
		}

		// Ambiguity guard: with two valid continuation plans in the same project, vm_id must not be guessed.
		plan2 := saveTestDeployPlan(t, dir, otherPlanID, time.Now().Add(time.Hour))
		plan2.CreatedVM = &deployplan.CreatedVMBinding{VMID: foreignVMUUID, Description: "evo-vm-test-2"}
		plan2.Continuation = &deployplan.ContinuationBinding{VMID: foreignVMUUID, CreatedByPlan: true, Description: "evo-vm-test-2"}
		if err := deployplan.Save(dir, plan2); err != nil {
			t.Fatal(err)
		}
		rawAmbig := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true})
		replyAmbig, _ := roDecode(t, rawAmbig)
		gotAmbig := parseObject(replyAmbig.text)
		if !replyAmbig.isErr || gotAmbig["reason"] != clerrors.CodeAuthFailed {
			t.Fatalf("ambiguous plans deploy got isErr=%v %s, want AUTH_FAILED", replyAmbig.isErr, replyAmbig.text)
		}
		if _, has := gotAmbig["vm_id"]; has {
			t.Fatalf("ambiguous plans deploy must not guess vm_id: %s", replyAmbig.text)
		}
	})
}

// Regression test verifying that once a plan has created its own VM A
// (CreatedByPlan=true) and local state.json is deleted, attempting a preview
// (CLI or MCP) with a different VM UUID B is refused before any write, leaves
// VMID/CreatedByPlan/FloatingIPID/Description/AllowCreateFIP intact on disk,
// and allows subsequent confirmed apply of own VM A to succeed with 0 POST /vms.
func TestDeployApply_ConfirmedOwnVMCannotBeOverwrittenByPreview(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		planID = "plan-0123456789b1"
		vmA    = "00000000-0000-4000-8000-00000000b10a"
		vmB    = "00000000-0000-4000-8000-00000000b10b"
		fipA   = "00000000-0000-4000-8000-00000000b1f1"
		ifaceA = "00000000-0000-4000-8000-00000000b111"
		vmIP   = "203.0.113.81"
		descA  = "evo-vm-plan-confirmed-a"
	)

	allowFIP := false
	w, _ := withJSONWorld(t)
	unwrapJSONWorldCloud(t)
	dir := w.dir

	plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
	plan.Continuation = &deployplan.ContinuationBinding{
		VMID:           vmA,
		FloatingIPID:   fipA,
		AllowCreateFIP: &allowFIP,
		CreatedByPlan:  true,
		Description:    descA,
	}
	if err := deployplan.Save(dir, plan); err != nil {
		t.Fatal(err)
	}
	_ = os.Remove(state.DefaultPath(dir))

	var mu sync.Mutex
	vmCreates, fipCreates, vmBReads := 0, 0, 0
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return nil }
	world := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
				return consentJSON(http.StatusOK, `{"items":[`+
					`{"id":"`+vmA+`","name":"web-recovery","state":"running","description":"`+descA+`","availability_zone":{"id":"`+pvZone+`"}},`+
					`{"id":"`+vmB+`","name":"web-recovery","state":"running","description":"other-vm","availability_zone":{"id":"`+pvZone+`"}}`+
					`]}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmA:
				return consentJSON(http.StatusOK, `{"id":"`+vmA+`","name":"web-recovery","state":"running","description":"`+descA+`","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceA+`","primary":true,"state":"created","floating_ip_id":"`+fipA+`","floating_ip":{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use"}}]}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmB:
				mu.Lock()
				vmBReads++
				mu.Unlock()
				return consentJSON(http.StatusOK, `{"id":"`+vmB+`","name":"web-recovery","state":"running","description":"other-vm","availability_zone":{"id":"`+pvZone+`"}}`), nil
			case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
				return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmA+`"},"interface":{"id":"`+ifaceA+`"}}`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
				mu.Lock()
				vmCreates++
				mu.Unlock()
				return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000b199","name":"web-recovery","state":"running"}]`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
				mu.Lock()
				fipCreates++
				mu.Unlock()
				return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000b198","ip_address":"203.0.113.98","state":"in_use"}`), nil
			}
		}
		return world(r)
	}

	assertDiskIntact := func(label string) {
		t.Helper()
		loaded, err := deployplan.Load(dir, planID, false)
		if err != nil {
			t.Fatalf("%s: reload plan failed: %v", label, err)
		}
		if loaded.Continuation == nil ||
			loaded.Continuation.VMID != vmA ||
			!loaded.Continuation.CreatedByPlan ||
			loaded.Continuation.FloatingIPID != fipA ||
			loaded.Continuation.Description != descA ||
			loaded.Continuation.AllowCreateFIP == nil ||
			*loaded.Continuation.AllowCreateFIP {
			t.Fatalf("%s: plan.Continuation altered on disk: %+v", label, loaded.Continuation)
		}
	}

	// 1. MCP preview with a different UUID B must be rejected with USAGE and leave disk intact.
	i18n.SetLang(i18n.EN)
	srv := newParityServer()
	raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "vm_id": vmB, "confirmed": false})
	reply, _ := roDecode(t, raw)
	got := parseObject(reply.text)
	if !reply.isErr || got["reason"] != clerrors.CodeUsage || got["status"] == "confirmation_required" {
		t.Fatalf("MCP preview with different vm_id must fail with USAGE, got isErr=%v %s", reply.isErr, reply.text)
	}
	if got["vm_id"] != vmA || !untrustedContains(got, "vm_id") {
		t.Fatalf("MCP preview refusal should identify bound vm_id=%s in _untrusted: %s", vmA, reply.text)
	}
	assertDiskIntact("after MCP preview with vmB")

	// 2. CLI --dry-run with a different UUID B must also be rejected and leave disk intact.
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)
	newProcess()
	code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--vm-id", vmB, "--dry-run", "--json")
	if code == 0 || stdout != "" {
		t.Fatalf("CLI preview with different --vm-id must fail: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	env, ok := errorEnvelope(stderr)
	if !ok || env.Reason != clerrors.CodeUsage {
		t.Fatalf("CLI preview refusal envelope=%+v ok=%v, want USAGE", env, ok)
	}
	assertDiskIntact("after CLI preview with vmB")

	// 3. Confirmed apply of own VM A (without vm_id) completes using A with 0 POST /vms and 0 POST /floating-ips.
	cRaw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
	cReply, _ := roDecode(t, cRaw)
	done := parseObject(cReply.text)
	if cReply.isErr || done["status"] != "running" || done["vm_id"] != vmA || done["floating_ip_id"] != fipA || done["public_ip"] != vmIP {
		t.Fatalf("confirmed apply of own VM A failed: isErr=%v %s", cReply.isErr, cReply.text)
	}
	mu.Lock()
	gotVMs, gotFIPs, gotVMBR := vmCreates, fipCreates, vmBReads
	mu.Unlock()
	if gotVMs != 0 || gotFIPs != 0 || gotVMBR != 0 {
		t.Fatalf("unexpected side effects: POST /vms=%d POST /floating-ips=%d GET /vms/%s=%d, want 0/0/0", gotVMs, gotFIPs, vmB, gotVMBR)
	}
}

// Regression test verifying that unreadable (directory at plan path) or corrupt
// JSON files in .evo/plans/ stop ordinary deploy (CLI and MCP, preview and live)
// before creating a duplicate VM or floating IP when GET /vms returns an empty
// list, and that --allow-project never discloses unverified file contents or
// foreign project identifiers.
func TestDeploy_UnreadableOrCorruptPlanFileBlocksDuplicate_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		otherProjectID = "00000000-0000-4000-8000-000000009988"
		otherProjVM    = "00000000-0000-4000-8000-000000009977"
		secretMarker   = "foreign-plan-secret-marker"
	)

	cases := []struct {
		name      string
		planID    string
		setupFile func(t *testing.T, path string)
	}{
		{
			name:   "unreadable_directory_entry",
			planID: "plan-0123456789c1",
			setupFile: func(t *testing.T, path string) {
				t.Helper()
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
				payload := `{"plan_id":"plan-0123456789c1","project_id":"` + otherProjectID + `","continuation":{"vm_id":"` + otherProjVM + `","description":"` + secretMarker + `"}}`
				if err := os.WriteFile(filepath.Join(path, "nested.json"), []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:   "corrupt_json_file",
			planID: "plan-0123456789c2",
			setupFile: func(t *testing.T, path string) {
				t.Helper()
				payload := `{"plan_id":"plan-0123456789c2","project_id":"` + otherProjectID + `","note":"` + secretMarker + `","vm_id":"` + otherProjVM + `"`
				if err := os.WriteFile(path, []byte(payload), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			dir := w.dir
			writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")
			_ = os.Remove(state.DefaultPath(dir))

			plansDir := filepath.Join(config.DataDir(dir), "plans")
			if err := os.MkdirAll(plansDir, 0o700); err != nil {
				t.Fatal(err)
			}
			planPath := filepath.Join(plansDir, tc.planID+".json")
			tc.setupFile(t, planPath)

			var mu sync.Mutex
			vmCreates, fipCreates := 0, 0
			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+pvImage:
						return consentJSON(http.StatusOK, `{"id":"`+pvImage+`","name":"Ubuntu-24.04","project_id":"`+pvProject+`","os":"ubuntu","visibility":"public","min_disk":10,"metadata_fields":[]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						return consentJSON(http.StatusOK, `{"items":[]}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						mu.Lock()
						vmCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000c199","name":"evo-web","state":"running"}]`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						mu.Lock()
						fipCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"00000000-0000-4000-8000-00000000c198","ip_address":"203.0.113.98","state":"available"}`), nil
					}
				}
				return world(r)
			}

			// 1. CLI --dry-run and --yes must both refuse with STATE_CORRUPTED before creation.
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			for _, cliArgs := range [][]string{
				{"deploy", "--dry-run", "--json"},
				{"deploy", "--yes", "--json"},
			} {
				newProcess()
				code, stdout, stderr := runCLI(t, "", cliArgs...)
				if code == 0 || stdout != "" {
					t.Fatalf("CLI %v must refuse: exit=%d stdout=%q stderr=%q", cliArgs, code, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeStateCorrupted {
					t.Fatalf("CLI %v envelope=%+v ok=%v, want STATE_CORRUPTED\nstderr=%s", cliArgs, env, ok, stderr)
				}
			}

			// 2. Standard MCP deploy (preview and confirmed) must refuse with STATE_CORRUPTED.
			srv := newParityServer()
			for _, confirmed := range []bool{false, true} {
				raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": confirmed})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeStateCorrupted || got["status"] == "confirmation_required" || got["status"] == "ok" {
					t.Fatalf("MCP deploy(confirmed=%v) got isErr=%v %s, want STATE_CORRUPTED", confirmed, reply.isErr, reply.text)
				}
			}

			// 3. --allow-project bound MCP deploy must refuse with STATE_CORRUPTED and 0 disclosure.
			allowed := projectscope.New([]string{pvProject})
			boundSrv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
				if p, _ := o["ProjectID"].(string); p != "" {
					if err := checkAllowedProject(allowed, p, ""); err != nil {
						return nil, err
					}
				}
				if o == nil {
					o = map[string]any{}
				}
				return toolEngine(o)
			}, "fixture")
			boundSrv.SetProjectBound()
			declareStateDir(boundSrv)

			for _, confirmed := range []bool{false, true} {
				raw := stdioRaw(t, boundSrv, "deploy", map[string]any{"confirmed": confirmed})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeStateCorrupted || got["status"] == "confirmation_required" || got["status"] == "ok" {
					t.Fatalf("allow-project deploy(confirmed=%v) got isErr=%v %s, want STATE_CORRUPTED", confirmed, reply.isErr, reply.text)
				}
				for _, forbidden := range []string{otherProjectID, otherProjVM, secretMarker, tc.planID, dir} {
					if strings.Contains(reply.text, forbidden) {
						t.Fatalf("allow-project deploy(confirmed=%v) disclosed %q in: %s", confirmed, forbidden, reply.text)
					}
				}
			}

			mu.Lock()
			gotVMs, gotFIPs := vmCreates, fipCreates
			mu.Unlock()
			if gotVMs != 0 || gotFIPs != 0 {
				t.Fatalf("mutated cloud despite %s: POST /vms=%d POST /floating-ips=%d, want 0/0", tc.name, gotVMs, gotFIPs)
			}
		})
	}
}

// Cross-platform regression test for deploy_apply plan-file error classification
// across CLI, standard MCP, and --allow-project bound MCP:
//   - corrupt JSON or unreadable plan file (directory at file path) => STATE_CORRUPTED
//     on every combination of state.json present/absent × vm_id present/absent,
//     without misleading "not found / run deploy_plan again" hints, with 0 HTTP and 0 SSH;
//   - absent plan file => NOT_FOUND (0 HTTP, 0 SSH);
//   - empty or malformed plan_id => USAGE (0 HTTP, 0 SSH).
func TestDeployApply_PlanFileErrors_ClassificationAndParity(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID         = "plan-9090909090ab"
		vmUUID         = "00000000-0000-4000-8000-00000000c910"
		otherProjectID = "00000000-0000-4000-8000-00000000c999"
		secretMarker   = "secret-plan-payload-marker"
	)

	type fileCase struct {
		name      string
		setupFile func(t *testing.T, planPath string)
	}
	fileCases := []fileCase{
		{
			name: "corrupt_json",
			setupFile: func(t *testing.T, planPath string) {
				t.Helper()
				if err := os.WriteFile(planPath, []byte(`{"plan_id":"`+planID+`","project_id":"`+otherProjectID+`","note":"`+secretMarker+`"`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unreadable_directory_at_plan_path",
			setupFile: func(t *testing.T, planPath string) {
				t.Helper()
				if err := os.Mkdir(planPath, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, fc := range fileCases {
		for _, withState := range []bool{false, true} {
			for _, withVMID := range []bool{false, true} {
				sub := fc.name
				if withState {
					sub += "/with_state"
				} else {
					sub += "/no_state"
				}
				if withVMID {
					sub += "/with_vm_id"
				} else {
					sub += "/no_vm_id"
				}
				t.Run(sub, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					unwrapJSONWorldCloud(t)
					dir := w.dir
					_ = os.Remove(state.DefaultPath(dir))
					if withState {
						sf := &state.File{
							Version: 1,
							Deployments: []state.DeploymentRecord{{
								ID:        vmUUID,
								VMID:      vmUUID,
								VMName:    "evo-web",
								ProjectID: pvProject,
								Region:    pvZone,
								SSHUser:   "user1",
								Status:    "creating",
								Source:    state.SourceDeployApply,
								PlanID:    planID,
							}},
						}
						if err := state.Write(state.DefaultPath(dir), sf); err != nil {
							t.Fatal(err)
						}
					}

					plansDir := filepath.Join(config.DataDir(dir), "plans")
					if err := os.MkdirAll(plansDir, 0o700); err != nil {
						t.Fatal(err)
					}
					fc.setupFile(t, filepath.Join(plansDir, planID+".json"))

					var mu sync.Mutex
					httpCalls, sshCalls := 0, 0
					prevDial := deployplan.DialSSH
					deployplan.DialSSH = func(context.Context, string, time.Duration) error {
						mu.Lock()
						sshCalls++
						mu.Unlock()
						return nil
					}
					t.Cleanup(func() { deployplan.DialSSH = prevDial })

					world := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						mu.Lock()
						httpCalls++
						mu.Unlock()
						return world(r)
					}

					checkNoFalseNotFound := func(label, text string) {
						t.Helper()
						lower := strings.ToLower(text)
						for _, bad := range []string{"not found", "may have expired", "run deploy_plan again", "run evo deploy plan again"} {
							if strings.Contains(lower, bad) {
								t.Fatalf("%s returned misleading substring %q: %s", label, bad, text)
							}
						}
					}

					// 1. CLI evo deploy apply (--dry-run --json and --yes --json)
					for _, flag := range []string{"--dry-run", "--yes"} {
						cliArgs := []string{"deploy", "apply", planID, flag, "--json"}
						if withVMID {
							cliArgs = append(cliArgs, "--vm-id", vmUUID)
						}
						newProcess()
						code, stdout, stderr := runCLI(t, "", cliArgs...)
						if code == 0 || stdout != "" {
							t.Fatalf("CLI %v must fail: exit=%d stdout=%q stderr=%q", cliArgs, code, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeStateCorrupted {
							t.Fatalf("CLI %v envelope=%+v ok=%v, want STATE_CORRUPTED\nstderr=%s", cliArgs, env, ok, stderr)
						}
						checkNoFalseNotFound("CLI "+flag, stderr)
					}

					// 2. Standard MCP deploy_apply (confirmed=false and confirmed=true)
					srv := newParityServer()
					for _, confirmed := range []bool{false, true} {
						args := map[string]any{"plan_id": planID, "confirmed": confirmed}
						if withVMID {
							args["vm_id"] = vmUUID
						}
						raw := stdioRaw(t, srv, "deploy_apply", args)
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeStateCorrupted || got["status"] != "error" {
							t.Fatalf("MCP deploy_apply(confirmed=%v) got isErr=%v %s, want STATE_CORRUPTED", confirmed, reply.isErr, reply.text)
						}
						checkNoFalseNotFound("MCP", reply.text)
					}

					// 3. --allow-project bound MCP deploy_apply (STATE_CORRUPTED + 0 disclosure)
					allowed := projectscope.New([]string{pvProject})
					boundSrv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
						if p, _ := o["ProjectID"].(string); p != "" {
							if err := checkAllowedProject(allowed, p, ""); err != nil {
								return nil, err
							}
						}
						if o == nil {
							o = map[string]any{}
						}
						return toolEngine(o)
					}, "fixture")
					boundSrv.SetProjectBound()
					declareStateDir(boundSrv)

					for _, confirmed := range []bool{false, true} {
						args := map[string]any{"plan_id": planID, "confirmed": confirmed}
						if withVMID {
							args["vm_id"] = vmUUID
						}
						raw := stdioRaw(t, boundSrv, "deploy_apply", args)
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeStateCorrupted || got["status"] != "error" {
							t.Fatalf("bound MCP deploy_apply(confirmed=%v) got isErr=%v %s, want STATE_CORRUPTED", confirmed, reply.isErr, reply.text)
						}
						checkNoFalseNotFound("bound MCP", reply.text)
						for _, forbidden := range []string{otherProjectID, secretMarker, dir} {
							if strings.Contains(reply.text, forbidden) {
								t.Fatalf("bound MCP deploy_apply(confirmed=%v) disclosed %q in: %s", confirmed, forbidden, reply.text)
							}
						}
					}

					mu.Lock()
					gotHTTP, gotSSH := httpCalls, sshCalls
					mu.Unlock()
					if gotHTTP != 0 || gotSSH != 0 {
						t.Fatalf("side effects on unreadable/corrupt plan: http=%d ssh=%d, want 0/0", gotHTTP, gotSSH)
					}
				})
			}
		}
	}

	// Control cases: absent plan -> NOT_FOUND, invalid/empty plan_id -> USAGE (0 HTTP, 0 SSH).
	t.Run("control_missing_and_invalid_plan_id", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		_ = os.Remove(state.DefaultPath(w.dir))

		var mu sync.Mutex
		httpCalls, sshCalls := 0, 0
		prevDial := deployplan.DialSSH
		deployplan.DialSSH = func(context.Context, string, time.Duration) error {
			mu.Lock()
			sshCalls++
			mu.Unlock()
			return nil
		}
		t.Cleanup(func() { deployplan.DialSSH = prevDial })
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			mu.Lock()
			httpCalls++
			mu.Unlock()
			return world(r)
		}

		srv := newParityServer()
		// Missing plan file -> NOT_FOUND on CLI and MCP
		newProcess()
		code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
		if code != clerrors.ExitNotFound || stdout != "" {
			t.Fatalf("CLI missing plan exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitNotFound, stdout, stderr)
		}
		if env, ok := errorEnvelope(stderr); !ok || env.Reason != clerrors.CodeNotFound {
			t.Fatalf("CLI missing plan envelope=%+v ok=%v, want NOT_FOUND", env, ok)
		}
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
		reply, _ := roDecode(t, raw)
		got := parseObject(reply.text)
		if !reply.isErr || got["reason"] != clerrors.CodeNotFound {
			t.Fatalf("MCP missing plan got isErr=%v %s, want NOT_FOUND", reply.isErr, reply.text)
		}

		// Malformed / empty plan_id -> USAGE on CLI and MCP
		for _, badID := range []string{"", "not-a-plan"} {
			rawBad := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": badID, "confirmed": true})
			replyBad, _ := roDecode(t, rawBad)
			gotBad := parseObject(replyBad.text)
			if !replyBad.isErr || gotBad["reason"] != clerrors.CodeUsage {
				t.Fatalf("MCP bad plan_id=%q got isErr=%v %s, want USAGE", badID, replyBad.isErr, replyBad.text)
			}
		}
		newProcess()
		code, stdout, stderr = runCLI(t, "", "deploy", "apply", "not-a-plan", "--yes", "--json")
		if code != clerrors.ExitGeneral || stdout != "" {
			t.Fatalf("CLI malformed plan_id exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitGeneral, stdout, stderr)
		}
		if env, ok := errorEnvelope(stderr); !ok || env.Reason != clerrors.CodeUsage {
			t.Fatalf("CLI malformed plan_id envelope=%+v ok=%v, want USAGE", env, ok)
		}

		mu.Lock()
		gotHTTP, gotSSH := httpCalls, sshCalls
		mu.Unlock()
		if gotHTTP != 0 || gotSSH != 0 {
			t.Fatalf("control side effects http=%d ssh=%d, want 0/0", gotHTTP, gotSSH)
		}
	})
}

// End-to-end CLI and MCP matrix for the unambiguous primary interface invariant:
// 4 deployment state combinations (only VMIP, only FloatingIPID, neither, both)
// × 3 primary configurations ([false, false], [true, true], [false, true]).
// Every ambiguous configuration must fail with API_ERROR + status=partial and
// 0 TCP probes, 0 SSH connects, 0 floating IP creates, and 0 VM creates;
// a single explicit primary=true interface must succeed across CLI and MCP.
func TestDeploy_PrimaryInterfaceInvariantMatrix_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID   = "00000000-0000-4000-8000-00000000c921"
		fipA     = "00000000-0000-4000-8000-00000000c92a"
		fipNew   = "00000000-0000-4000-8000-00000000c92b"
		iface1ID = "00000000-0000-4000-8000-00000000c923"
		iface2ID = "00000000-0000-4000-8000-00000000c924"
		vmIP     = "203.0.113.93"
	)

	states := []struct {
		name  string
		vmIP  string
		fipID string
	}{
		{name: "only_vm_ip", vmIP: vmIP, fipID: ""},
		{name: "only_fip_id", vmIP: "", fipID: fipA},
		{name: "neither_ip_nor_fip", vmIP: "", fipID: ""},
		{name: "both_vm_ip_and_fip_id", vmIP: vmIP, fipID: fipA},
	}

	configs := []struct {
		name   string
		p1, p2 bool
		wantOK bool
	}{
		{name: "none_primary", p1: false, p2: false, wantOK: false},
		{name: "double_primary", p1: true, p2: true, wantOK: false},
		{name: "single_explicit_primary", p1: false, p2: true, wantOK: true},
	}

	for _, st := range states {
		for _, cfg := range configs {
			t.Run(st.name+"/"+cfg.name, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				dir := w.dir
				writeFile(t, dir+"/docker-compose.yml", "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n")

				resetState := func() {
					sf := &state.File{
						Version: 1,
						Deployments: []state.DeploymentRecord{{
							ID:           "dep-matrix",
							VMID:         vmUUID,
							VMIP:         st.vmIP,
							FloatingIPID: st.fipID,
							VMName:       "evo-web",
							ProjectID:    pvProject,
							Region:       pvZone,
							SSHUser:      "user1",
							Status:       "provisioned",
							ComposeHash:  "old-hash",
						}},
					}
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}
				}

				iface2Extra := ""
				if st.vmIP != "" && st.fipID != "" {
					iface2Extra = `,"floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}`
				} else if st.vmIP != "" {
					iface2Extra = `,"floating_ip":{"ip_address":"` + vmIP + `","state":"in_use"}`
				}
				vmCardJSON := `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[` +
					`{"id":"` + iface1ID + `","primary":` + strconv.FormatBool(cfg.p1) + `,"state":"created"},` +
					`{"id":"` + iface2ID + `","primary":` + strconv.FormatBool(cfg.p2) + `,"state":"created"` + iface2Extra + `}` +
					`]}`

				fipCardJSON := `{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + iface2ID + `"}}`
				if st.name == "only_fip_id" {
					fipCardJSON = `{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"}}`
				}

				var mu sync.Mutex
				tcpProbes, sshConnects, fipCreates, vmCreates := 0, 0, 0, 0
				var createdForIfaces []string

				prevEngine := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					e.Timings = engine.Timings{
						SettleDelay:       time.Millisecond,
						IfacePollInterval: time.Millisecond,
						FIPRetryInterval:  time.Millisecond,
						FIPPollInterval:   time.Millisecond,
						FIPLookupInterval: time.Millisecond,
						FIPSettleTimeout:  5 * time.Millisecond,
					}
					e.SSHDial = func(_ context.Context, _ string) error {
						mu.Lock()
						tcpProbes++
						mu.Unlock()
						return nil
					}
					e.Deployer = countingParityDeployer{onConnect: func() {
						mu.Lock()
						sshConnects++
						mu.Unlock()
					}}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							return consentJSON(http.StatusOK, vmCardJSON), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
							return consentJSON(http.StatusOK, fipCardJSON), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipNew:
							return consentJSON(http.StatusOK, `{"id":"`+fipNew+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+iface2ID+`"}}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							body, _ := io.ReadAll(r.Body)
							var req struct {
								InterfaceID string `json:"interface_id"`
							}
							_ = json.Unmarshal(body, &req)
							mu.Lock()
							fipCreates++
							createdForIfaces = append(createdForIfaces, req.InterfaceID)
							mu.Unlock()
							return consentJSON(http.StatusCreated, `{"id":"`+fipNew+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+req.InterfaceID+`"}}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
							mu.Lock()
							vmCreates++
							mu.Unlock()
							return consentJSON(http.StatusCreated, `[{"id":"00000000-0000-4000-8000-00000000c999","name":"evo-web","state":"running"}]`), nil
						}
					}
					return world(r)
				}

				// 1. CLI deploy --yes --json
				resetState()
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				newProcess()
				code, stdout, stderr := runCLI(t, "", "deploy", "--yes", "--json")
				if !cfg.wantOK {
					if code != clerrors.ExitAPI || stdout != "" {
						t.Fatalf("CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
					}
					env, ok := errorEnvelope(stderr)
					if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" || env.Details["vm_id"] != vmUUID {
						t.Fatalf("CLI envelope=%+v ok=%v, want API_ERROR + status=partial + vm_id=%s", env, ok, vmUUID)
					}
				} else if code != 0 {
					t.Fatalf("CLI explicit primary exit=%d stdout=%q stderr=%q", code, stdout, stderr)
				}

				// 2. MCP deploy (preview when VMIP is set + confirmed always)
				srv := newParityServer()
				mcpCalls := []bool{true}
				if st.vmIP != "" {
					mcpCalls = []bool{false, true}
				}
				var previewToken string
				for _, confirmed := range mcpCalls {
					resetState()
					callArgs := map[string]any{"confirmed": confirmed}
					if confirmed {
						if previewToken == "" {
							pRaw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": false})
							pReply, _ := roDecode(t, pRaw)
							pGot := parseObject(pReply.text)
							previewToken, _ = pGot["preview_token"].(string)
						}
						if previewToken != "" {
							callArgs["preview_token"] = previewToken
						}
					}
					raw := stdioRaw(t, srv, "deploy", callArgs)
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if !cfg.wantOK {
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
							t.Fatalf("MCP confirmed=%v got isErr=%v %s, want API_ERROR + status=partial", confirmed, reply.isErr, reply.text)
						}
						if got["vm_id"] != vmUUID || !untrustedContains(got, "vm_id") {
							t.Fatalf("MCP confirmed=%v missing vm_id or _untrusted: %s", confirmed, reply.text)
						}
					} else {
						if confirmed && (reply.isErr || got["status"] != "ok") {
							t.Fatalf("MCP confirmed explicit primary failed: isErr=%v %s", reply.isErr, reply.text)
						}
						if !confirmed {
							if got["status"] != "confirmation_required" {
								t.Fatalf("MCP preview explicit primary unexpected: %s", reply.text)
							}
							previewToken, _ = got["preview_token"].(string)
						}
					}
				}

				mu.Lock()
				gotProbes, gotSSH, gotFIPs, gotVMs := tcpProbes, sshConnects, fipCreates, vmCreates
				gotIfaces := append([]string(nil), createdForIfaces...)
				mu.Unlock()
				if !cfg.wantOK {
					if gotProbes != 0 || gotSSH != 0 || gotFIPs != 0 || gotVMs != 0 {
						t.Fatalf("ambiguous side effects tcpProbes=%d ssh=%d createFIP=%d createVM=%d, want all 0",
							gotProbes, gotSSH, gotFIPs, gotVMs)
					}
				} else {
					if gotSSH == 0 || gotVMs != 0 {
						t.Fatalf("explicit primary side effects ssh=%d createVM=%d, want >0 / 0", gotSSH, gotVMs)
					}
					if st.name == "neither_ip_nor_fip" {
						if gotFIPs == 0 {
							t.Fatalf("neither_ip_nor_fip explicit primary expected FIP creation, got 0")
						}
						for _, id := range gotIfaces {
							if id != iface2ID {
								t.Fatalf("CreateFloatingIP interface_id=%q, want explicit primary %q", id, iface2ID)
							}
						}
					} else if gotFIPs != 0 {
						t.Fatalf("unexpected createFIP=%d, want 0", gotFIPs)
					}
				}
			})
		}
	}
}

// Cross-platform regression test verifying that deploy_apply (MCP with
// wait=true/wait=false, --allow-project bound MCP, and CLI evo deploy apply)
// validates local state.json BEFORE requesting an IAM token or querying
// Compute: corrupt JSON or an unreadable directory at state.json fails with
// STATE_CORRUPTED and 0 HTTP / 0 POST / 0 TCP22 / 0 SSH, while absent or
// valid state.json continues normally.
func TestDeployApply_CorruptOrUnreadableState_RefusesBeforeIAMAndCompute(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID      = "plan-8181818181ab"
		vmUUID      = "00000000-0000-4000-8000-00000000c810"
		createdVMID = "00000000-0000-4000-8000-00000000c811"
	)

	type counters struct {
		mu       sync.Mutex
		httpAll  int
		iamCalls int
		listVMs  int
		posts    int
		tcp22    int
		ssh      int
	}

	setupWorld := func(t *testing.T) (parityWorld, *counters) {
		t.Helper()
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)

		c := &counters{}
		prevDial := deployplan.DialSSH
		deployplan.DialSSH = func(context.Context, string, time.Duration) error {
			c.mu.Lock()
			c.tcp22++
			c.mu.Unlock()
			return nil
		}
		t.Cleanup(func() { deployplan.DialSSH = prevDial })

		prevEngine := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := prevEngine(o)
			if err != nil {
				return nil, err
			}
			// Always use an uncached IAM provider routed through w.rt so any
			// premature authorize() immediately triggers POST /api/v1/auth/token.
			e.Auth = auth.NewIAMProvider(
				auth.Credentials{KeyID: e.Config.KeyID, Secret: e.Config.Secret},
				&http.Client{Transport: w.rt},
				nil,
			)
			e.SSHDial = func(context.Context, string) error {
				c.mu.Lock()
				c.tcp22++
				c.mu.Unlock()
				return nil
			}
			e.Deployer = countingParityDeployer{onConnect: func() {
				c.mu.Lock()
				c.ssh++
				c.mu.Unlock()
			}}
			return e, nil
		}
		t.Cleanup(func() { toolEngine = prevEngine })

		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			c.mu.Lock()
			c.httpAll++
			if r.Method == http.MethodPost {
				c.posts++
			}
			if r.URL.Host == "iam.api.cloud.ru" && r.URL.Path == "/api/v1/auth/token" {
				c.iamCalls++
			}
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms" {
				c.listVMs++
			}
			c.mu.Unlock()

			if r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token" {
				return consentJSON(http.StatusOK, `{"access_token":"fresh-test-token","expires_in":3600}`), nil
			}
			if r.URL.Host == "compute.api.cloud.ru" {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
					return consentJSON(http.StatusCreated, `[{"id":"`+createdVMID+`","name":"web-recovery","state":"creating"}]`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+createdVMID:
					return consentJSON(http.StatusOK, `{"id":"`+createdVMID+`","name":"web-recovery","state":"creating"}`), nil
				}
			}
			return world(r)
		}
		return w, c
	}

	brokenCases := []struct {
		name       string
		breakState func(t *testing.T, statePath string)
	}{
		{
			name: "corrupt_json",
			breakState: func(t *testing.T, statePath string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(statePath, []byte("{"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "unreadable_directory_at_state_path",
			breakState: func(t *testing.T, statePath string) {
				t.Helper()
				if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
					t.Fatal(err)
				}
				_ = os.RemoveAll(statePath)
				if err := os.Mkdir(statePath, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	}

	for _, bc := range brokenCases {
		t.Run("refuses/"+bc.name, func(t *testing.T) {
			w, c := setupWorld(t)
			dir := w.dir
			saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			bc.breakState(t, state.DefaultPath(dir))

			// 1. Standard MCP deploy_apply: preview, wait=true, wait=false, and explicit vm_id.
			srv := newParityServer()
			mcpCases := []map[string]any{
				{"plan_id": planID, "confirmed": false},
				{"plan_id": planID, "confirmed": true, "wait": true},
				{"plan_id": planID, "confirmed": true, "wait": false},
				{"plan_id": planID, "confirmed": true, "wait": true, "vm_id": vmUUID},
				{"plan_id": planID, "confirmed": true, "wait": false, "vm_id": vmUUID},
			}
			for _, args := range mcpCases {
				raw := stdioRaw(t, srv, "deploy_apply", args)
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeStateCorrupted || got["status"] != "error" {
					t.Fatalf("MCP deploy_apply(%v) got isErr=%v %s, want STATE_CORRUPTED", args, reply.isErr, reply.text)
				}
			}

			// 2. --allow-project bound MCP deploy_apply (wait=true and wait=false, 0 path disclosure).
			allowed := projectscope.New([]string{pvProject})
			boundSrv := mcp.New(func(o map[string]any) (*engine.Engine, error) {
				if p, _ := o["ProjectID"].(string); p != "" {
					if err := checkAllowedProject(allowed, p, ""); err != nil {
						return nil, err
					}
				}
				if o == nil {
					o = map[string]any{}
				}
				return toolEngine(o)
			}, "fixture")
			boundSrv.SetProjectBound()
			declareStateDir(boundSrv)

			for _, wait := range []bool{true, false} {
				raw := stdioRaw(t, boundSrv, "deploy_apply", map[string]any{
					"plan_id":   planID,
					"confirmed": true,
					"wait":      wait,
				})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeStateCorrupted || got["status"] != "error" {
					t.Fatalf("bound MCP deploy_apply(wait=%v) got isErr=%v %s, want STATE_CORRUPTED", wait, reply.isErr, reply.text)
				}
				if strings.Contains(reply.text, dir) {
					t.Fatalf("bound MCP deploy_apply(wait=%v) disclosed host dir %q: %s", wait, dir, reply.text)
				}
			}

			// 3. CLI evo deploy apply (--dry-run, --yes, --yes --wait=false).
			for _, cliArgs := range [][]string{
				{"deploy", "apply", planID, "--dry-run", "--json"},
				{"deploy", "apply", planID, "--yes", "--json"},
				{"deploy", "apply", planID, "--yes", "--wait=false", "--json"},
			} {
				newProcess()
				code, stdout, stderr := runCLI(t, "", cliArgs...)
				if code == 0 || stdout != "" {
					t.Fatalf("CLI %v must fail: exit=%d stdout=%q stderr=%q", cliArgs, code, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeStateCorrupted {
					t.Fatalf("CLI %v envelope=%+v ok=%v, want STATE_CORRUPTED\nstderr=%s", cliArgs, env, ok, stderr)
				}
			}

			c.mu.Lock()
			gotHTTP, gotIAM, gotList, gotPosts, gotTCP, gotSSH := c.httpAll, c.iamCalls, c.listVMs, c.posts, c.tcp22, c.ssh
			c.mu.Unlock()
			if gotHTTP != 0 || gotIAM != 0 || gotList != 0 || gotPosts != 0 || gotTCP != 0 || gotSSH != 0 {
				t.Fatalf("%s side effects: http=%d iam=%d list_vms=%d post=%d tcp22=%d ssh=%d, want all 0",
					bc.name, gotHTTP, gotIAM, gotList, gotPosts, gotTCP, gotSSH)
			}
		})
	}

	// Positive controls: absent state.json and valid state.json must still succeed.
	for _, tc := range []struct {
		name       string
		writeState bool
	}{
		{name: "absent_state_json", writeState: false},
		{name: "valid_state_json", writeState: true},
	} {
		t.Run("positive/"+tc.name, func(t *testing.T) {
			resetState := func(dir string) {
				statePath := state.DefaultPath(dir)
				_ = os.RemoveAll(statePath)
				if tc.writeState {
					if err := state.Write(statePath, &state.File{Version: state.CurrentVersion, Deployments: []state.DeploymentRecord{}}); err != nil {
						t.Fatal(err)
					}
				}
			}

			// 1. MCP deploy_apply (wait=false)
			w, c := setupWorld(t)
			saveTestDeployPlan(t, w.dir, planID, time.Now().Add(time.Hour))
			resetState(w.dir)
			srv := newParityServer()
			raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true, "wait": false})
			reply, _ := roDecode(t, raw)
			got := parseObject(reply.text)
			if reply.isErr || got["status"] != "creating" || got["vm_id"] != createdVMID {
				t.Fatalf("MCP positive %s failed: isErr=%v %s", tc.name, reply.isErr, reply.text)
			}
			c.mu.Lock()
			gotIAM, gotHTTP := c.iamCalls, c.httpAll
			c.mu.Unlock()
			if gotIAM == 0 || gotHTTP == 0 {
				t.Fatalf("MCP positive %s expected IAM+HTTP calls, got iam=%d http=%d", tc.name, gotIAM, gotHTTP)
			}

			// 2. CLI evo deploy apply --yes --wait=false --json
			w2, c2 := setupWorld(t)
			saveTestDeployPlan(t, w2.dir, planID, time.Now().Add(time.Hour))
			resetState(w2.dir)
			newProcess()
			code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes", "--wait=false", "--json")
			if code != 0 {
				t.Fatalf("CLI positive %s exit=%d stdout=%q stderr=%q", tc.name, code, stdout, stderr)
			}
			cliGot := parseObject(stdout)
			if cliGot["status"] != "creating" || cliGot["vm_id"] != createdVMID {
				t.Fatalf("CLI positive %s unexpected stdout=%s", tc.name, stdout)
			}
			c2.mu.Lock()
			gotIAM2, gotHTTP2 := c2.iamCalls, c2.httpAll
			c2.mu.Unlock()
			if gotIAM2 == 0 || gotHTTP2 == 0 {
				t.Fatalf("CLI positive %s expected IAM+HTTP calls, got iam=%d http=%d", tc.name, gotIAM2, gotHTTP2)
			}
		})
	}
}

type vmDetailOverrideCloud struct {
	provision.CloudAPI
	onGetVMDetail func(ctx context.Context, vmID string) (*provision.VMDetail, error)
}

func (c *vmDetailOverrideCloud) GetVMDetail(ctx context.Context, vmID string) (*provision.VMDetail, error) {
	return c.onGetVMDetail(ctx, vmID)
}

// End-to-end regression matrix for the unambiguous primary interface invariant
// in deploy_apply across MCP (wait=true, wait=false) and CLI (deploy apply --yes):
//   - primary configurations: [false, false], [true, true], empty primary ID,
//     unavailable-primary cases (GetVMDetail API error, nil detail, nil
//     interfaces, empty interfaces), and positive control [false, true]
//   - network modes: public plan (FloatingIP=true) with existing FIP on an
//     interface, public plan without FIP attached, and private plan
//     (FloatingIP=false) with configured ports
//   - lifecycle flows: initial VM creation (mock returns running) and
//     continuation of an existing VM after deploy_apply(wait=false)
//
// Ambiguous or unconfirmed configurations must fail immediately with API_ERROR
// (status=partial, primaryUnconfirmedHint, saved plan retained, no public_ip,
// no floating_ip_id, no ssh, no status=running) with 0 TCP 22 probes, 0 SSH
// connects, 0 POST /api/v1/floating-ips, and 0 security group rule opens; a
// single explicit primary=true interface must succeed across all callers, open
// configured ports, invoke stubbed DialSSH when a wait budget is available,
// remove the completed plan, and reserve any new FIP strictly on the explicit
// primary interface (or 0 FIPs for a private plan).
func TestDeployApply_PrimaryInterfaceInvariantMatrix_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	prevLookup := deployplan.FIPLookupInterval
	deployplan.FIPLookupInterval = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.FIPLookupInterval = prevLookup
	})
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID   = "plan-9292929292ab"
		vmUUID   = "00000000-0000-4000-8000-00000000d921"
		fipA     = "00000000-0000-4000-8000-00000000d92a"
		fipNew   = "00000000-0000-4000-8000-00000000d92b"
		iface1ID = "00000000-0000-4000-8000-00000000d923"
		iface2ID = "00000000-0000-4000-8000-00000000d924"
		vmIP     = "203.0.113.94"
	)

	primaryCases := []struct {
		name      string
		buildCard func(hasFIP bool) string
		detailErr bool
		nilDetail bool
		wantOK    bool
	}{
		{
			name: "none_primary",
			buildCard: func(hasFIP bool) string {
				fipExtra := ""
				if hasFIP {
					fipExtra = `,"floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}`
				}
				return `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
					`{"id":"` + iface1ID + `","primary":false,"state":"created"},` +
					`{"id":"` + iface2ID + `","primary":false,"state":"created"` + fipExtra + `}` +
					`]}`
			},
			wantOK: false,
		},
		{
			name: "double_primary",
			buildCard: func(hasFIP bool) string {
				fipExtra := ""
				if hasFIP {
					fipExtra = `,"floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}`
				}
				return `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
					`{"id":"` + iface1ID + `","primary":true,"state":"created"},` +
					`{"id":"` + iface2ID + `","primary":true,"state":"created"` + fipExtra + `}` +
					`]}`
			},
			wantOK: false,
		},
		{
			name: "empty_primary_id",
			buildCard: func(hasFIP bool) string {
				fipExtra := ""
				if hasFIP {
					fipExtra = `,"floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}`
				}
				return `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
					`{"id":"","primary":true,"state":"created"` + fipExtra + `}` +
					`]}`
			},
			wantOK: false,
		},
		{
			name: "single_explicit_primary",
			buildCard: func(hasFIP bool) string {
				fipExtra := ""
				if hasFIP {
					fipExtra = `,"floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipA + `","ip_address":"` + vmIP + `","state":"in_use"}`
				}
				return `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
					`{"id":"` + iface1ID + `","primary":false,"state":"created"},` +
					`{"id":"` + iface2ID + `","primary":true,"state":"created"` + fipExtra + `}` +
					`]}`
			},
			wantOK: true,
		},
		{
			name:      "get_vm_detail_error",
			detailErr: true,
			wantOK:    false,
		},
		{
			name:      "detail_nil",
			nilDetail: true,
			wantOK:    false,
		},
		{
			name: "interfaces_nil",
			buildCard: func(bool) string {
				return `{"id":"` + vmUUID + `","name":"web-recovery","state":"running"}`
			},
			wantOK: false,
		},
		{
			name: "interfaces_empty",
			buildCard: func(bool) string {
				return `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[]}`
			},
			wantOK: false,
		},
	}

	networkModes := []struct {
		name       string
		floatingIP bool
		hasFIP     bool
	}{
		{name: "with_fip", floatingIP: true, hasFIP: true},
		{name: "without_fip", floatingIP: true, hasFIP: false},
		{name: "private_no_fip", floatingIP: false, hasFIP: false},
	}

	callers := []string{"mcp_wait_true", "mcp_wait_false", "cli_yes"}
	flows := []string{"create", "continue"}

	for _, flow := range flows {
		for _, nm := range networkModes {
			for _, pc := range primaryCases {
				for _, caller := range callers {
					t.Run(flow+"/"+nm.name+"/"+pc.name+"/"+caller, func(t *testing.T) {
						w, _ := withJSONWorld(t)
						unwrapJSONWorldCloud(t)
						// Set SSHPortWait AFTER withJSONWorld (which zeros it) so
						// waitForSSHPort exercises the stubbed DialSSH whenever a
						// positive call has a non-zero wait budget.
						prevSSHWait := deployplan.SSHPortWait
						deployplan.SSHPortWait = 100 * time.Millisecond
						t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
						dir := w.dir
						plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
						plan.Network.FloatingIP = nm.floatingIP
						plan.Ports = []int{8080}
						if err := deployplan.Save(dir, plan); err != nil {
							t.Fatal(err)
						}

						var mu sync.Mutex
						vmExists := false
						vmState := "running"
						seedReads := 0
						inVMDetail := false
						tcp22, sshConnects, fipCreates, sgRuleLists, sgRuleCreates, detailCalls := 0, 0, 0, 0, 0, 0
						var createdForIfaces []string
						vmCard := `{"id":"` + vmUUID + `","name":"web-recovery","state":"running"}`
						if pc.buildCard != nil {
							vmCard = pc.buildCard(nm.hasFIP)
						}

						prevDial := deployplan.DialSSH
						deployplan.DialSSH = func(context.Context, string, time.Duration) error {
							mu.Lock()
							tcp22++
							mu.Unlock()
							return nil
						}
						t.Cleanup(func() { deployplan.DialSSH = prevDial })

						prevEngine := toolEngine
						toolEngine = func(o map[string]any) (*engine.Engine, error) {
							e, err := prevEngine(o)
							if err != nil {
								return nil, err
							}
							// The matrix verifies interface selection, not the time taken
							// by a scheduled read on a loaded runner.
							e.Timings.VMPollTimeout = 5 * time.Second
							if pc.nilDetail || pc.detailErr {
								baseCloud := e.Cloud
								e.Cloud = &vmDetailOverrideCloud{
									CloudAPI: baseCloud,
									onGetVMDetail: func(ctx context.Context, id string) (*provision.VMDetail, error) {
										mu.Lock()
										st := vmState
										if st == "running" {
											detailCalls++
										}
										mu.Unlock()
										if st != "running" {
											return baseCloud.GetVMDetail(ctx, id)
										}
										if pc.nilDetail {
											return nil, nil
										}
										mu.Lock()
										inVMDetail = true
										mu.Unlock()
										defer func() {
											mu.Lock()
											inVMDetail = false
											mu.Unlock()
										}()
										return baseCloud.GetVMDetail(ctx, id)
									},
								}
							}
							e.SSHDial = func(context.Context, string) error {
								mu.Lock()
								tcp22++
								mu.Unlock()
								return nil
							}
							e.Deployer = countingParityDeployer{onConnect: func() {
								mu.Lock()
								sshConnects++
								mu.Unlock()
							}}
							return e, nil
						}
						t.Cleanup(func() { toolEngine = prevEngine })

						world := w.rt.extra
						w.rt.extra = func(r *http.Request) (*http.Response, error) {
							if r.URL.Host == "compute.api.cloud.ru" {
								switch {
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
									mu.Lock()
									exists, st := vmExists, vmState
									mu.Unlock()
									if !exists {
										return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
									}
									return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"`+st+`","availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
								case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
									mu.Lock()
									vmExists = true
									st := vmState
									mu.Unlock()
									return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-recovery","state":"`+st+`"}]`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
									mu.Lock()
									st := vmState
									if st == "creating" {
										seedReads++
									}
									failDetail := pc.detailErr && inVMDetail
									if st == "running" && !pc.detailErr && !pc.nilDetail {
										detailCalls++
									}
									mu.Unlock()
									if st != "running" {
										return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"`+st+`"}`), nil
									}
									if failDetail {
										return consentJSON(http.StatusBadRequest, `{"message":"compute API unavailable"}`), nil
									}
									return consentJSON(http.StatusOK, vmCard), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
									return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
									return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+iface2ID+`"}}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipNew:
									return consentJSON(http.StatusOK, `{"id":"`+fipNew+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+iface2ID+`"}}`), nil
								case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
									body, _ := io.ReadAll(r.Body)
									var req struct {
										InterfaceID string `json:"interface_id"`
									}
									_ = json.Unmarshal(body, &req)
									mu.Lock()
									fipCreates++
									createdForIfaces = append(createdForIfaces, req.InterfaceID)
									mu.Unlock()
									return consentJSON(http.StatusCreated, `{"id":"`+fipNew+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+req.InterfaceID+`"}}`), nil
								case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
									mu.Lock()
									sgRuleLists++
									mu.Unlock()
									return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0,"limit":100}`), nil
								case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
									mu.Lock()
									sgRuleCreates++
									mu.Unlock()
									return consentJSON(http.StatusCreated, `{"id":"rule-8080","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"8080:8080","state":"created"}`), nil
								}
							}
							return world(r)
						}

						srv := newParityServer()
						if flow == "continue" {
							// First call creates the VM with wait=false while still creating,
							// recording state.json and plan continuation; then VM becomes running.
							mu.Lock()
							vmState = "creating"
							mu.Unlock()
							raw0 := stdioRaw(t, srv, "deploy_apply", map[string]any{
								"plan_id":   planID,
								"confirmed": true,
								"wait":      false,
							})
							rep0, _ := roDecode(t, raw0)
							got0 := parseObject(rep0.text)
							if rep0.isErr || got0["status"] != "creating" || got0["vm_id"] != vmUUID {
								t.Fatalf("seed wait=false failed: isErr=%v %s", rep0.isErr, rep0.text)
							}
							mu.Lock()
							vmState = "running"
							reads := seedReads
							mu.Unlock()
							if reads != 0 {
								t.Fatalf("wait=false read the creating VM %d times", reads)
							}
						}

						switch caller {
						case "mcp_wait_true", "mcp_wait_false":
							waitVal := caller == "mcp_wait_true"
							args := map[string]any{
								"plan_id":   planID,
								"confirmed": true,
								"wait":      waitVal,
							}
							if flow == "continue" {
								args["vm_id"] = vmUUID
							}
							raw := stdioRaw(t, srv, "deploy_apply", args)
							reply, _ := roDecode(t, raw)
							got := parseObject(reply.text)
							if !pc.wantOK {
								if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
									t.Fatalf("MCP %s got isErr=%v %s, want API_ERROR + status=partial", caller, reply.isErr, reply.text)
								}
								if got["public_ip"] != nil || got["ssh"] != nil || got["floating_ip_id"] != nil || got["status"] == "running" {
									t.Fatalf("MCP %s leaked public_ip/floating_ip_id/ssh/running on ambiguous primary: %s", caller, reply.text)
								}
								if hint, _ := got["hint"].(string); !strings.Contains(hint, "Check vm_get") {
									t.Fatalf("MCP %s hint=%q, want primaryUnconfirmedHint containing %q", caller, hint, "Check vm_get")
								}
							} else if nm.floatingIP {
								if reply.isErr || got["status"] != "running" || got["public_ip"] != vmIP {
									t.Fatalf("MCP %s positive control failed: isErr=%v %s", caller, reply.isErr, reply.text)
								}
								if sshCmd, _ := got["ssh"].(string); sshCmd == "" {
									t.Fatalf("MCP %s positive control missing ssh command: %s", caller, reply.text)
								}
							} else {
								if reply.isErr || got["status"] != "running" {
									t.Fatalf("MCP %s private positive control failed: isErr=%v %s", caller, reply.isErr, reply.text)
								}
								if pub, _ := got["public_ip"].(string); pub != "" {
									t.Fatalf("MCP %s private positive control leaked public_ip: %s", caller, reply.text)
								}
								if sshCmd, _ := got["ssh"].(string); sshCmd != "" {
									t.Fatalf("MCP %s private positive control leaked ssh: %s", caller, reply.text)
								}
							}
						case "cli_yes":
							cliArgs := []string{"deploy", "apply", planID, "--yes", "--json"}
							if flow == "continue" {
								cliArgs = append(cliArgs, "--vm-id", vmUUID)
							}
							newProcess()
							code, stdout, stderr := runCLI(t, "", cliArgs...)
							if !pc.wantOK {
								if code != clerrors.ExitAPI || stdout != "" {
									t.Fatalf("CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
								}
								env, ok := errorEnvelope(stderr)
								if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
									t.Fatalf("CLI envelope=%+v ok=%v, want API_ERROR + status=partial\nstderr=%s", env, ok, stderr)
								}
								if env.Details["public_ip"] != nil || env.Details["ssh"] != nil || env.Details["floating_ip_id"] != nil {
									t.Fatalf("CLI leaked public_ip/floating_ip_id/ssh on ambiguous primary: %+v", env.Details)
								}
								if !strings.Contains(env.Hint, "Check the VM interfaces") {
									t.Fatalf("CLI hint=%q, want primaryUnconfirmedHint containing %q", env.Hint, "Check the VM interfaces")
								}
							} else if nm.floatingIP {
								if code != 0 {
									t.Fatalf("CLI positive control exit=%d stdout=%q stderr=%q", code, stdout, stderr)
								}
								got := parseObject(stdout)
								if got["status"] != "running" || got["public_ip"] != vmIP {
									t.Fatalf("CLI positive control unexpected stdout=%s", stdout)
								}
								if sshCmd, _ := got["ssh"].(string); sshCmd == "" {
									t.Fatalf("CLI positive control missing ssh command: %s", stdout)
								}
							} else {
								if code != 0 {
									t.Fatalf("CLI private positive control exit=%d stdout=%q stderr=%q", code, stdout, stderr)
								}
								got := parseObject(stdout)
								if got["status"] != "running" {
									t.Fatalf("CLI private positive control unexpected stdout=%s", stdout)
								}
								if pub, _ := got["public_ip"].(string); pub != "" {
									t.Fatalf("CLI private positive control leaked public_ip: %s", stdout)
								}
								if sshCmd, _ := got["ssh"].(string); sshCmd != "" {
									t.Fatalf("CLI private positive control leaked ssh: %s", stdout)
								}
							}
						}

						mu.Lock()
						gotTCP, gotSSH, gotFIPs := tcp22, sshConnects, fipCreates
						gotSGLists, gotSGCreates, gotDetailCalls := sgRuleLists, sgRuleCreates, detailCalls
						gotIfaces := append([]string(nil), createdForIfaces...)
						mu.Unlock()
						if gotDetailCalls == 0 {
							t.Fatalf("expected GetVMDetail to be called at least once")
						}
						if !pc.wantOK {
							if gotTCP != 0 || gotSSH != 0 || gotFIPs != 0 || gotSGLists != 0 || gotSGCreates != 0 {
								t.Fatalf("ambiguous primary side effects tcp22=%d ssh=%d createFIP=%d sgList=%d sgAdd=%d, want all 0",
									gotTCP, gotSSH, gotFIPs, gotSGLists, gotSGCreates)
							}
							savedPlan, lerr := deployplan.Load(dir, planID)
							if lerr != nil || savedPlan == nil {
								t.Fatalf("saved plan must remain on disk after ambiguous primary partial error: err=%v", lerr)
							}
							sf, serr := state.Read(state.DefaultPath(dir))
							if serr != nil || sf == nil || sf.FindDeployment(vmUUID) == nil {
								t.Fatalf("VM %s must remain recorded in state.json after ambiguous primary partial error: err=%v", vmUUID, serr)
							}
						} else {
							if nm.floatingIP {
								if caller == "mcp_wait_false" {
									if gotTCP != 0 {
										t.Fatalf("positive control with wait=false unexpectedly dialed TCP 22 %d time(s)", gotTCP)
									}
								} else if gotTCP == 0 {
									t.Fatalf("positive control with %s expected stubbed DialSSH TCP 22 probe to run (got 0)", caller)
								}
								if nm.hasFIP {
									if gotFIPs != 0 {
										t.Fatalf("positive control with existing FIP unexpectedly created %d FIP(s)", gotFIPs)
									}
								} else {
									if gotFIPs != 1 || len(gotIfaces) != 1 || gotIfaces[0] != iface2ID {
										t.Fatalf("positive control without FIP createFIP=%d ifaces=%v, want 1 and [%s]",
											gotFIPs, gotIfaces, iface2ID)
									}
								}
							} else {
								if gotFIPs != 0 || gotTCP != 0 || gotSSH != 0 {
									t.Fatalf("private positive control unexpected side effects createFIP=%d tcp22=%d ssh=%d, want all 0",
										gotFIPs, gotTCP, gotSSH)
								}
							}
							if gotSGCreates != 1 {
								t.Fatalf("positive control expected 1 SG rule created for port 8080, got %d", gotSGCreates)
							}
							if _, lerr := deployplan.Load(dir, planID); lerr == nil {
								t.Fatalf("completed positive control should delete plan %s from disk", planID)
							}
						}
					})
				}
			}
		}
	}
}

// End-to-end regression matrix for a public plan with a previously recorded
// FloatingIPID when the cloud's FIP card confirms only VMID (no interface
// field) and the VM's primary interface is unavailable (GetVMDetail API error,
// nil detail, nil interfaces, empty interfaces) across CLI (deploy apply --yes)
// and MCP (wait=true, wait=false), plus a positive control with a single
// explicit primary=true interface.
func TestDeployApply_PublicRecordedFIP_UnavailablePrimary_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	prevLookup := deployplan.FIPLookupInterval
	deployplan.FIPLookupInterval = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.FIPLookupInterval = prevLookup
	})
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID   = "plan-9393939393ab"
		vmUUID   = "00000000-0000-4000-8000-00000000d931"
		fipA     = "00000000-0000-4000-8000-00000000d93a"
		iface1ID = "00000000-0000-4000-8000-00000000d933"
		iface2ID = "00000000-0000-4000-8000-00000000d934"
		vmIP     = "203.0.113.95"
	)

	cases := []struct {
		name      string
		vmCard    string
		detailErr bool
		nilDetail bool
		wantOK    bool
	}{
		{
			name:      "get_vm_detail_error",
			detailErr: true,
			wantOK:    false,
		},
		{
			name:      "detail_nil",
			nilDetail: true,
			wantOK:    false,
		},
		{
			name:   "interfaces_nil",
			vmCard: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running"}`,
			wantOK: false,
		},
		{
			name:   "interfaces_empty",
			vmCard: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[]}`,
			wantOK: false,
		},
		{
			name: "single_explicit_primary",
			vmCard: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
				`{"id":"` + iface1ID + `","primary":false,"state":"created"},` +
				`{"id":"` + iface2ID + `","primary":true,"state":"created"}` +
				`]}`,
			wantOK: true,
		},
	}

	callers := []string{"cli_yes", "mcp_wait_true", "mcp_wait_false"}

	for _, tc := range cases {
		for _, caller := range callers {
			t.Run(tc.name+"/"+caller, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				// Set SSHPortWait AFTER withJSONWorld (which zeros it) so the
				// TCP 22 probe counter is genuinely sensitive.
				prevSSHWait := deployplan.SSHPortWait
				deployplan.SSHPortWait = 100 * time.Millisecond
				t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
				dir := w.dir

				plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
				plan.Network.FloatingIP = true
				plan.Ports = []int{8080}
				plan.Continuation = &deployplan.ContinuationBinding{
					VMID:          vmUUID,
					FloatingIPID:  fipA,
					CreatedByPlan: true,
				}
				if err := deployplan.Save(dir, plan); err != nil {
					t.Fatal(err)
				}
				if err := state.Write(state.DefaultPath(dir), &state.File{
					Version: state.CurrentVersion,
					Deployments: []state.DeploymentRecord{{
						ID:           vmUUID,
						VMID:         vmUUID,
						VMName:       "web-recovery",
						FloatingIPID: fipA,
						ProjectID:    pvProject,
						Region:       pvZone,
						Status:       "provisioned",
						Source:       state.SourceDeployApply,
						PlanID:       planID,
					}},
				}); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				inVMDetail := false
				tcp22, sshConnects, fipCreates, getFIPCalls, sgRuleLists, sgRuleCreates, detailCalls := 0, 0, 0, 0, 0, 0, 0
				vmCard := tc.vmCard
				if vmCard == "" {
					vmCard = `{"id":"` + vmUUID + `","name":"web-recovery","state":"running"}`
				}

				prevDial := deployplan.DialSSH
				deployplan.DialSSH = func(context.Context, string, time.Duration) error {
					mu.Lock()
					tcp22++
					mu.Unlock()
					return nil
				}
				t.Cleanup(func() { deployplan.DialSSH = prevDial })

				prevEngine := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(o)
					if err != nil {
						return nil, err
					}
					if tc.nilDetail || tc.detailErr {
						baseCloud := e.Cloud
						e.Cloud = &vmDetailOverrideCloud{
							CloudAPI: baseCloud,
							onGetVMDetail: func(ctx context.Context, id string) (*provision.VMDetail, error) {
								mu.Lock()
								detailCalls++
								mu.Unlock()
								if tc.nilDetail {
									return nil, nil
								}
								mu.Lock()
								inVMDetail = true
								mu.Unlock()
								defer func() {
									mu.Lock()
									inVMDetail = false
									mu.Unlock()
								}()
								return baseCloud.GetVMDetail(ctx, id)
							},
						}
					}
					e.SSHDial = func(context.Context, string) error {
						mu.Lock()
						tcp22++
						mu.Unlock()
						return nil
					}
					e.Deployer = countingParityDeployer{onConnect: func() {
						mu.Lock()
						sshConnects++
						mu.Unlock()
					}}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							mu.Lock()
							failDetail := tc.detailErr && inVMDetail
							if !tc.detailErr && !tc.nilDetail {
								detailCalls++
							}
							mu.Unlock()
							if failDetail {
								return consentJSON(http.StatusBadRequest, `{"message":"compute API unavailable"}`), nil
							}
							return consentJSON(http.StatusOK, vmCard), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
							mu.Lock()
							getFIPCalls++
							mu.Unlock()
							// Card confirms only VMID with no interface field.
							return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"}}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							mu.Lock()
							fipCreates++
							mu.Unlock()
							return consentJSON(http.StatusInternalServerError, `{"message":"unexpected FIP create"}`), nil
						case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
							mu.Lock()
							sgRuleLists++
							mu.Unlock()
							return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0,"limit":100}`), nil
						case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
							mu.Lock()
							sgRuleCreates++
							mu.Unlock()
							return consentJSON(http.StatusCreated, `{"id":"rule-8080","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"8080:8080","state":"created"}`), nil
						}
					}
					return world(r)
				}

				srv := newParityServer()
				switch caller {
				case "mcp_wait_true", "mcp_wait_false":
					raw := stdioRaw(t, srv, "deploy_apply", map[string]any{
						"plan_id":   planID,
						"vm_id":     vmUUID,
						"confirmed": true,
						"wait":      caller == "mcp_wait_true",
					})
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if !tc.wantOK {
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
							t.Fatalf("MCP %s got isErr=%v %s, want API_ERROR + status=partial", caller, reply.isErr, reply.text)
						}
						if got["floating_ip_id"] != fipA {
							t.Fatalf("MCP %s floating_ip_id=%v, want preserved %s (%s)", caller, got["floating_ip_id"], fipA, reply.text)
						}
						if got["public_ip"] != nil || got["ssh"] != nil || got["status"] == "running" {
							t.Fatalf("MCP %s leaked public_ip/ssh/running on unavailable primary: %s", caller, reply.text)
						}
						if hint, _ := got["hint"].(string); !strings.Contains(hint, "Check vm_get") {
							t.Fatalf("MCP %s hint=%q, want primaryUnconfirmedHint containing %q", caller, hint, "Check vm_get")
						}
					} else {
						if reply.isErr || got["status"] != "running" || got["public_ip"] != vmIP || got["floating_ip_id"] != fipA {
							t.Fatalf("MCP %s positive control failed: isErr=%v %s", caller, reply.isErr, reply.text)
						}
						if sshCmd, _ := got["ssh"].(string); sshCmd == "" {
							t.Fatalf("MCP %s positive control missing ssh command: %s", caller, reply.text)
						}
					}
				case "cli_yes":
					newProcess()
					code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--vm-id", vmUUID, "--yes", "--json")
					if !tc.wantOK {
						if code != clerrors.ExitAPI || stdout != "" {
							t.Fatalf("CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
							t.Fatalf("CLI envelope=%+v ok=%v, want API_ERROR + status=partial\nstderr=%s", env, ok, stderr)
						}
						if env.Details["floating_ip_id"] != fipA {
							t.Fatalf("CLI floating_ip_id=%v, want preserved %s (details=%+v)", env.Details["floating_ip_id"], fipA, env.Details)
						}
						if env.Details["public_ip"] != nil || env.Details["ssh"] != nil {
							t.Fatalf("CLI leaked public_ip/ssh on unavailable primary: %+v", env.Details)
						}
						if !strings.Contains(env.Hint, "Check the VM interfaces") {
							t.Fatalf("CLI hint=%q, want primaryUnconfirmedHint containing %q", env.Hint, "Check the VM interfaces")
						}
					} else {
						if code != 0 {
							t.Fatalf("CLI positive control exit=%d stdout=%q stderr=%q", code, stdout, stderr)
						}
						got := parseObject(stdout)
						if got["status"] != "running" || got["public_ip"] != vmIP || got["floating_ip_id"] != fipA {
							t.Fatalf("CLI positive control unexpected stdout=%s", stdout)
						}
						if sshCmd, _ := got["ssh"].(string); sshCmd == "" {
							t.Fatalf("CLI positive control missing ssh command: %s", stdout)
						}
					}
				}

				mu.Lock()
				gotTCP, gotSSH, gotFIPs, gotGetFIP := tcp22, sshConnects, fipCreates, getFIPCalls
				gotSGLists, gotSGCreates, gotDetailCalls := sgRuleLists, sgRuleCreates, detailCalls
				mu.Unlock()
				if gotDetailCalls == 0 {
					t.Fatalf("expected GetVMDetail to be called at least once")
				}
				if !tc.wantOK {
					if gotTCP != 0 || gotSSH != 0 || gotFIPs != 0 || gotGetFIP != 0 || gotSGLists != 0 || gotSGCreates != 0 {
						t.Fatalf("unavailable primary side effects tcp22=%d ssh=%d createFIP=%d getFIP=%d sgList=%d sgAdd=%d, want all 0",
							gotTCP, gotSSH, gotFIPs, gotGetFIP, gotSGLists, gotSGCreates)
					}
					savedPlan, lerr := deployplan.Load(dir, planID)
					if lerr != nil || savedPlan == nil {
						t.Fatalf("saved plan must remain on disk after unavailable primary partial error: err=%v", lerr)
					}
					if savedPlan.Continuation == nil || savedPlan.Continuation.FloatingIPID != fipA {
						t.Fatalf("saved plan continuation=%+v, want preserved FloatingIPID=%s", savedPlan.Continuation, fipA)
					}
					sf, serr := state.Read(state.DefaultPath(dir))
					if serr != nil || sf == nil {
						t.Fatalf("state.Read failed: %v", serr)
					}
					rec := sf.FindDeployment(vmUUID)
					if rec == nil || rec.FloatingIPID != fipA || rec.VMIP != "" {
						t.Fatalf("state record=%+v, want preserved FloatingIPID=%s and empty VMIP", rec, fipA)
					}
				} else {
					if caller == "mcp_wait_false" {
						if gotTCP != 0 {
							t.Fatalf("positive control with wait=false unexpectedly dialed TCP 22 %d time(s)", gotTCP)
						}
					} else if gotTCP == 0 {
						t.Fatalf("positive control with %s expected stubbed DialSSH TCP 22 probe to run (got 0)", caller)
					}
					if gotFIPs != 0 || gotGetFIP != 1 || gotSGCreates != 1 {
						t.Fatalf("positive control side effects createFIP=%d getFIP=%d sgAdd=%d, want 0/1/1",
							gotFIPs, gotGetFIP, gotSGCreates)
					}
					if _, lerr := deployplan.Load(dir, planID); lerr == nil {
						t.Fatalf("completed positive control should delete plan %s from disk", planID)
					}
				}
			})
		}
	}
}

// End-to-end regression test verifying that logs (CLI + MCP) and verify (CLI)
// refuse BEFORE opening TCP 22 / SSH or probing service ports when state.json
// has a valid deployment record with VMIP and the cloud VM card reports
// ambiguous primary interfaces ([false, false] or [true, true]), while a single
// explicit primary=true interface continues normally.
func TestLogsAndVerify_AmbiguousPrimaryInterface_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		vmUUID   = "00000000-0000-4000-8000-00000000e201"
		iface1ID = "00000000-0000-4000-8000-00000000e202"
		iface2ID = "00000000-0000-4000-8000-00000000e203"
	)

	cases := []struct {
		name   string
		p1, p2 bool
		wantOK bool
	}{
		{name: "none_primary", p1: false, p2: false, wantOK: false},
		{name: "double_primary", p1: true, p2: true, wantOK: false},
		{name: "single_explicit_primary", p1: false, p2: true, wantOK: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			dir := w.dir

			var mu sync.Mutex
			tcp22, sshConnects, verifyTCP, verifyHTTP := 0, 0, 0, 0

			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			tcpAccepted := make(chan struct{}, 1)
			var acceptWG sync.WaitGroup
			acceptWG.Add(1)
			go func() {
				defer acceptWG.Done()
				for {
					conn, aerr := ln.Accept()
					if aerr != nil {
						return
					}
					mu.Lock()
					verifyTCP++
					mu.Unlock()
					select {
					case tcpAccepted <- struct{}{}:
					default:
					}
					_ = conn.Close()
				}
			}()
			t.Cleanup(func() {
				_ = ln.Close()
				acceptWG.Wait()
			})
			probeAddr := ln.Addr().(*net.TCPAddr)
			probeHostPort := ln.Addr().String()

			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:           "dep-logs-verify",
					VMID:         vmUUID,
					VMIP:         "127.0.0.1",
					VMName:       "evo-web",
					ProjectID:    pvProject,
					Region:       pvZone,
					SSHUser:      "user1",
					Status:       "running",
					ExposedPorts: []int{probeAddr.Port},
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			vmCard := `{"id":"` + vmUUID + `","name":"evo-web","state":"running","interfaces":[` +
				`{"id":"` + iface1ID + `","primary":` + strconv.FormatBool(tc.p1) + `,"state":"created"},` +
				`{"id":"` + iface2ID + `","primary":` + strconv.FormatBool(tc.p2) + `,"state":"created","floating_ip":{"ip_address":"127.0.0.1","state":"in_use"}}` +
				`]}`

			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				e.SSHDial = func(context.Context, string) error {
					mu.Lock()
					tcp22++
					mu.Unlock()
					return nil
				}
				e.Deployer = countingParityDeployer{onConnect: func() {
					mu.Lock()
					sshConnects++
					mu.Unlock()
				}}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				switch {
				case r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token":
					return consentJSON(http.StatusOK, `{"access_token":"fresh-test-token","expires_in":3600}`), nil
				case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
					return consentJSON(http.StatusOK, vmCard), nil
				case r.URL.Host == probeHostPort:
					mu.Lock()
					verifyHTTP++
					mu.Unlock()
					return consentJSON(http.StatusOK, `{"ok":true}`), nil
				}
				return world(r)
			}

			// 1. MCP logs
			srv := newParityServer()
			raw := stdioRaw(t, srv, "logs", map[string]any{"tail": 10})
			reply, _ := roDecode(t, raw)
			if !tc.wantOK {
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeAPIError {
					t.Fatalf("MCP logs got isErr=%v %s, want API_ERROR", reply.isErr, reply.text)
				}
			} else if reply.isErr {
				t.Fatalf("MCP logs positive control failed: %s", reply.text)
			}

			// 2. CLI evo logs --json
			newProcess()
			code, stdout, stderr := runCLI(t, "", "logs", "--tail", "10", "--json")
			if !tc.wantOK {
				if code != clerrors.ExitAPI || stdout != "" {
					t.Fatalf("CLI logs exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeAPIError {
					t.Fatalf("CLI logs envelope=%+v ok=%v, want API_ERROR\nstderr=%s", env, ok, stderr)
				}
			} else if code != 0 {
				t.Fatalf("CLI logs positive control exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}

			// 3. CLI evo verify --json
			newProcess()
			code, stdout, stderr = runCLI(t, "", "verify", "--json")
			if !tc.wantOK {
				if code != clerrors.ExitAPI || stdout != "" {
					t.Fatalf("CLI verify exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeAPIError {
					t.Fatalf("CLI verify envelope=%+v ok=%v, want API_ERROR\nstderr=%s", env, ok, stderr)
				}
			} else if code != 0 {
				t.Fatalf("CLI verify positive control exit=%d stdout=%q stderr=%q", code, stdout, stderr)
			}

			if tc.wantOK {
				select {
				case <-tcpAccepted:
				case <-time.After(2 * time.Second):
				}
			}
			_ = ln.Close()
			acceptWG.Wait()

			mu.Lock()
			gotTCP22, gotSSH, gotVerifyTCP, gotVerifyHTTP := tcp22, sshConnects, verifyTCP, verifyHTTP
			mu.Unlock()
			if !tc.wantOK {
				if gotTCP22 != 0 || gotSSH != 0 || gotVerifyTCP != 0 || gotVerifyHTTP != 0 {
					t.Fatalf("ambiguous primary side effects tcp22=%d ssh=%d verifyTCP=%d verifyHTTP=%d, want all 0",
						gotTCP22, gotSSH, gotVerifyTCP, gotVerifyHTTP)
				}
			} else {
				if gotSSH < 2 || gotVerifyTCP == 0 || gotVerifyHTTP == 0 {
					t.Fatalf("positive control expected ssh>=2 and verifyTCP/HTTP>0, got ssh=%d verifyTCP=%d verifyHTTP=%d",
						gotSSH, gotVerifyTCP, gotVerifyHTTP)
				}
			}
		})
	}
}

// End-to-end regression matrix verifying primary-interface validation precedes
// ConflictingFloatingIPInterface in deploy_apply across CLI (--yes --json) and
// MCP (wait=true, wait=false), both with and without a recorded floating IP:
//   - missing primary + conflicting floating_ip_id/floating_ip.id -> primaryUnconfirmedHint
//   - two primary interfaces + conflicting FIP IDs -> primaryUnconfirmedHint
//   - empty primary interface ID + conflicting FIP IDs -> primaryUnconfirmedHint
//   - single explicit non-empty primary + conflicting FIP IDs -> fipUnconfirmedHint
//
// Every case must fail with API_ERROR, status=partial, retained saved plan,
// 0 SG calls, 0 FIP creates/reads, and 0 TCP 22 / SSH connects.
func TestDeployApply_PrimaryVsFIPConflictOrdering_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	prevLookup := deployplan.FIPLookupInterval
	deployplan.FIPLookupInterval = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.FIPLookupInterval = prevLookup
	})
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID      = "plan-9494949494ab"
		vmUUID      = "00000000-0000-4000-8000-00000000d941"
		fipA        = "00000000-0000-4000-8000-00000000d94a"
		fipConflict = "00000000-0000-4000-8000-00000000d94b"
		iface1ID    = "00000000-0000-4000-8000-00000000d943"
		iface2ID    = "00000000-0000-4000-8000-00000000d944"
		vmIP        = "203.0.113.96"
	)

	conflictFields := `,"floating_ip_id":"` + fipA + `","floating_ip":{"id":"` + fipConflict + `","ip_address":"` + vmIP + `","state":"in_use"}`

	cases := []struct {
		name            string
		vmCard          string
		wantPrimaryHint bool
	}{
		{
			name: "no_primary_with_fip_conflict",
			vmCard: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
				`{"id":"` + iface1ID + `","primary":false,"state":"created"},` +
				`{"id":"` + iface2ID + `","primary":false,"state":"created"` + conflictFields + `}` +
				`]}`,
			wantPrimaryHint: true,
		},
		{
			name: "double_primary_with_fip_conflict",
			vmCard: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
				`{"id":"` + iface1ID + `","primary":true,"state":"created"},` +
				`{"id":"` + iface2ID + `","primary":true,"state":"created"` + conflictFields + `}` +
				`]}`,
			wantPrimaryHint: true,
		},
		{
			name: "empty_primary_id_with_fip_conflict",
			vmCard: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
				`{"id":"","primary":true,"state":"created"` + conflictFields + `}` +
				`]}`,
			wantPrimaryHint: true,
		},
		{
			name: "single_explicit_primary_with_fip_conflict",
			vmCard: `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
				`{"id":"` + iface1ID + `","primary":false,"state":"created"},` +
				`{"id":"` + iface2ID + `","primary":true,"state":"created"` + conflictFields + `}` +
				`]}`,
			wantPrimaryHint: false,
		},
	}

	fipModes := []struct {
		name        string
		recordedFIP string
	}{
		{name: "with_recorded_fip", recordedFIP: fipA},
		{name: "without_recorded_fip", recordedFIP: ""},
	}

	callers := []string{"cli_yes", "mcp_wait_true", "mcp_wait_false"}

	for _, fm := range fipModes {
		for _, tc := range cases {
			for _, caller := range callers {
				t.Run(fm.name+"/"+tc.name+"/"+caller, func(t *testing.T) {
					w, _ := withJSONWorld(t)
					unwrapJSONWorldCloud(t)
					prevSSHWait := deployplan.SSHPortWait
					deployplan.SSHPortWait = 100 * time.Millisecond
					t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
					dir := w.dir

					plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
					plan.Network.FloatingIP = true
					plan.Ports = []int{8080}
					plan.Continuation = &deployplan.ContinuationBinding{
						VMID:          vmUUID,
						FloatingIPID:  fm.recordedFIP,
						CreatedByPlan: true,
					}
					if err := deployplan.Save(dir, plan); err != nil {
						t.Fatal(err)
					}
					if err := state.Write(state.DefaultPath(dir), &state.File{
						Version: state.CurrentVersion,
						Deployments: []state.DeploymentRecord{{
							ID:           vmUUID,
							VMID:         vmUUID,
							VMName:       "web-recovery",
							FloatingIPID: fm.recordedFIP,
							ProjectID:    pvProject,
							Region:       pvZone,
							Status:       "provisioned",
							Source:       state.SourceDeployApply,
							PlanID:       planID,
						}},
					}); err != nil {
						t.Fatal(err)
					}

					var mu sync.Mutex
					tcp22, sshConnects, fipCreates, getFIPCalls, listFIPCalls, sgRuleLists, sgRuleCreates, detailCalls := 0, 0, 0, 0, 0, 0, 0, 0

					prevDial := deployplan.DialSSH
					deployplan.DialSSH = func(context.Context, string, time.Duration) error {
						mu.Lock()
						tcp22++
						mu.Unlock()
						return nil
					}
					t.Cleanup(func() { deployplan.DialSSH = prevDial })

					prevEngine := toolEngine
					toolEngine = func(o map[string]any) (*engine.Engine, error) {
						e, err := prevEngine(o)
						if err != nil {
							return nil, err
						}
						e.SSHDial = func(context.Context, string) error {
							mu.Lock()
							tcp22++
							mu.Unlock()
							return nil
						}
						e.Deployer = countingParityDeployer{onConnect: func() {
							mu.Lock()
							sshConnects++
							mu.Unlock()
						}}
						return e, nil
					}
					t.Cleanup(func() { toolEngine = prevEngine })

					world := w.rt.extra
					w.rt.extra = func(r *http.Request) (*http.Response, error) {
						if r.URL.Host == "compute.api.cloud.ru" {
							switch {
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
								return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
								mu.Lock()
								detailCalls++
								mu.Unlock()
								return consentJSON(http.StatusOK, tc.vmCard), nil
							case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
								mu.Lock()
								listFIPCalls++
								mu.Unlock()
								return consentJSON(http.StatusOK, `{"items":[]}`), nil
							case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/floating-ips/"):
								mu.Lock()
								getFIPCalls++
								mu.Unlock()
								return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"}}`), nil
							case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
								mu.Lock()
								fipCreates++
								mu.Unlock()
								return consentJSON(http.StatusInternalServerError, `{"message":"unexpected FIP create"}`), nil
							case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
								mu.Lock()
								sgRuleLists++
								mu.Unlock()
								return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0,"limit":100}`), nil
							case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
								mu.Lock()
								sgRuleCreates++
								mu.Unlock()
								return consentJSON(http.StatusCreated, `{"id":"rule-8080","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"8080:8080","state":"created"}`), nil
							}
						}
						return world(r)
					}

					srv := newParityServer()
					switch caller {
					case "mcp_wait_true", "mcp_wait_false":
						raw := stdioRaw(t, srv, "deploy_apply", map[string]any{
							"plan_id":   planID,
							"vm_id":     vmUUID,
							"confirmed": true,
							"wait":      caller == "mcp_wait_true",
						})
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
							t.Fatalf("MCP %s got isErr=%v %s, want API_ERROR + status=partial", caller, reply.isErr, reply.text)
						}
						if got["plan_id"] != planID || got["vm_id"] != vmUUID {
							t.Fatalf("MCP %s missing plan_id/vm_id: %s", caller, reply.text)
						}
						if fm.recordedFIP != "" {
							if got["floating_ip_id"] != fm.recordedFIP {
								t.Fatalf("MCP %s floating_ip_id=%v, want preserved %s (%s)", caller, got["floating_ip_id"], fm.recordedFIP, reply.text)
							}
						} else if got["floating_ip_id"] != nil {
							t.Fatalf("MCP %s unexpected floating_ip_id=%v without recorded FIP (%s)", caller, got["floating_ip_id"], reply.text)
						}
						if got["public_ip"] != nil || got["ssh"] != nil || got["status"] == "running" {
							t.Fatalf("MCP %s leaked public_ip/ssh/running: %s", caller, reply.text)
						}
						hint, _ := got["hint"].(string)
						if tc.wantPrimaryHint {
							if !strings.Contains(hint, "Check vm_get") || strings.Contains(hint, "Check list_floating_ips") {
								t.Fatalf("MCP %s hint=%q, want primaryUnconfirmedHint (Check vm_get), not fipUnconfirmedHint", caller, hint)
							}
						} else {
							if !strings.Contains(hint, "Check list_floating_ips") || strings.Contains(hint, "Check vm_get") {
								t.Fatalf("MCP %s hint=%q, want fipUnconfirmedHint (Check list_floating_ips), not primaryUnconfirmedHint", caller, hint)
							}
						}
					case "cli_yes":
						newProcess()
						code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--vm-id", vmUUID, "--yes", "--json")
						if code != clerrors.ExitAPI || stdout != "" {
							t.Fatalf("CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
							t.Fatalf("CLI envelope=%+v ok=%v, want API_ERROR + status=partial\nstderr=%s", env, ok, stderr)
						}
						if env.Details["plan_id"] != planID || env.Details["vm_id"] != vmUUID {
							t.Fatalf("CLI missing plan_id/vm_id in details: %+v", env.Details)
						}
						if fm.recordedFIP != "" {
							if env.Details["floating_ip_id"] != fm.recordedFIP {
								t.Fatalf("CLI floating_ip_id=%v, want preserved %s (details=%+v)", env.Details["floating_ip_id"], fm.recordedFIP, env.Details)
							}
						} else if env.Details["floating_ip_id"] != nil {
							t.Fatalf("CLI unexpected floating_ip_id=%v without recorded FIP (details=%+v)", env.Details["floating_ip_id"], env.Details)
						}
						if env.Details["public_ip"] != nil || env.Details["ssh"] != nil {
							t.Fatalf("CLI leaked public_ip/ssh: %+v", env.Details)
						}
						if tc.wantPrimaryHint {
							if !strings.Contains(env.Hint, "Check the VM interfaces") || strings.Contains(env.Hint, "Check evo vpc fips") {
								t.Fatalf("CLI hint=%q, want primaryUnconfirmedHint (Check the VM interfaces), not fipUnconfirmedHint", env.Hint)
							}
						} else {
							if !strings.Contains(env.Hint, "Check evo vpc fips") || strings.Contains(env.Hint, "Check the VM interfaces") {
								t.Fatalf("CLI hint=%q, want fipUnconfirmedHint (Check evo vpc fips), not primaryUnconfirmedHint", env.Hint)
							}
						}
					}

					mu.Lock()
					gotTCP, gotSSH := tcp22, sshConnects
					gotFIPCreates, gotGetFIP, gotListFIP := fipCreates, getFIPCalls, listFIPCalls
					gotSGLists, gotSGCreates, gotDetailCalls := sgRuleLists, sgRuleCreates, detailCalls
					mu.Unlock()
					if gotDetailCalls == 0 {
						t.Fatalf("expected GetVMDetail to be called at least once")
					}
					if gotTCP != 0 || gotSSH != 0 || gotFIPCreates != 0 || gotGetFIP != 0 || gotListFIP != 0 || gotSGLists != 0 || gotSGCreates != 0 {
						t.Fatalf("side effects tcp22=%d ssh=%d createFIP=%d getFIP=%d listFIP=%d sgList=%d sgAdd=%d, want all 0",
							gotTCP, gotSSH, gotFIPCreates, gotGetFIP, gotListFIP, gotSGLists, gotSGCreates)
					}
					savedPlan, lerr := deployplan.Load(dir, planID)
					if lerr != nil || savedPlan == nil {
						t.Fatalf("saved plan must remain on disk after partial error: err=%v", lerr)
					}
					if fm.recordedFIP != "" && (savedPlan.Continuation == nil || savedPlan.Continuation.FloatingIPID != fm.recordedFIP) {
						t.Fatalf("saved plan continuation=%+v, want preserved FloatingIPID=%s", savedPlan.Continuation, fm.recordedFIP)
					}
					sf, serr := state.Read(state.DefaultPath(dir))
					if serr != nil || sf == nil {
						t.Fatalf("state.Read failed: %v", serr)
					}
					rec := sf.FindDeployment(vmUUID)
					if rec == nil || rec.FloatingIPID != fm.recordedFIP || rec.VMIP != "" {
						t.Fatalf("state record=%+v, want FloatingIPID=%q and empty VMIP", rec, fm.recordedFIP)
					}
				})
			}
		}
	}
}

// End-to-end regression test verifying that when continuing an already-created
// deployment plan and the VERY FIRST VM card read (GET /api/v1/vms/{id})
// persistently returns HTTP 500 across all 6 callers/modes:
//  1. CLI `evo deploy apply <plan-id> --yes --json` (with recorded FIP)
//  2. CLI `evo deploy apply <plan-id> --yes --json` (public plan, no recorded FIP)
//  3. CLI `evo deploy apply <plan-id> --yes --json` (private plan, FloatingIP=false)
//  4. CLI `evo deploy apply <plan-id> --vm-id <vm-id> --yes --json`
//  5. MCP `deploy_apply` with explicit `vm_id`, `wait=true`
//  6. MCP `deploy_apply` with explicit `vm_id`, `wait=false`
//
// every scenario returns API_ERROR (CLI exit 5) with status="partial", plan_id,
// vm_id, known floating_ip_id (when recorded), primaryUnconfirmedHint, 0 SG and
// 0 POST FIP side effects, and retains the saved continuation plan — and then
// recovers cleanly to status="running" once GET /api/v1/vms/{id} returns 200.
func TestDeployApply_ContinuationFirstCardRead500_PartialAndRecovery_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	prevLookup := deployplan.FIPLookupInterval
	deployplan.FIPLookupInterval = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.FIPLookupInterval = prevLookup
	})
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID   = "plan-9595959595ab"
		vmUUID   = "00000000-0000-4000-8000-00000000d951"
		fipA     = "00000000-0000-4000-8000-00000000d95a"
		fipNew   = "00000000-0000-4000-8000-00000000d95b"
		iface1ID = "00000000-0000-4000-8000-00000000d953"
		iface2ID = "00000000-0000-4000-8000-00000000d954"
		vmIP     = "203.0.113.97"
	)

	scenarios := []struct {
		name        string
		caller      string // "cli", "mcp_wait_true", "mcp_wait_false"
		passVMID    bool
		floatingIP  bool
		recordedFIP string
	}{
		{name: "cli_yes_recorded_fip", caller: "cli", passVMID: false, floatingIP: true, recordedFIP: fipA},
		{name: "cli_yes_without_fip", caller: "cli", passVMID: false, floatingIP: true, recordedFIP: ""},
		{name: "cli_yes_private", caller: "cli", passVMID: false, floatingIP: false, recordedFIP: ""},
		{name: "cli_yes_explicit_vm_id", caller: "cli", passVMID: true, floatingIP: true, recordedFIP: fipA},
		{name: "mcp_explicit_vm_id_wait_true", caller: "mcp_wait_true", passVMID: true, floatingIP: true, recordedFIP: fipA},
		{name: "mcp_explicit_vm_id_wait_false", caller: "mcp_wait_false", passVMID: true, floatingIP: true, recordedFIP: fipA},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			prevSSHWait := deployplan.SSHPortWait
			deployplan.SSHPortWait = 100 * time.Millisecond
			t.Cleanup(func() { deployplan.SSHPortWait = prevSSHWait })
			dir := w.dir

			plan := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
			plan.Network.FloatingIP = sc.floatingIP
			plan.Ports = []int{8080}
			plan.Continuation = &deployplan.ContinuationBinding{
				VMID:          vmUUID,
				FloatingIPID:  sc.recordedFIP,
				CreatedByPlan: true,
			}
			plan.CreatedVM = &deployplan.CreatedVMBinding{
				VMID: vmUUID,
			}
			if err := deployplan.Save(dir, plan); err != nil {
				t.Fatal(err)
			}
			if err := state.Write(state.DefaultPath(dir), &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "web-recovery",
					FloatingIPID: sc.recordedFIP,
					ProjectID:    pvProject,
					Region:       pvZone,
					Status:       "provisioned",
					Source:       state.SourceDeployApply,
					PlanID:       planID,
				}},
			}); err != nil {
				t.Fatal(err)
			}

			var mu sync.Mutex
			failVMCard := true
			vmCard500s, tcp22, sshConnects, fipCreates, getFIPCalls, sgRuleLists, sgRuleCreates := 0, 0, 0, 0, 0, 0, 0

			fipExtra := ""
			if sc.recordedFIP != "" {
				fipExtra = `,"floating_ip_id":"` + sc.recordedFIP + `","floating_ip":{"id":"` + sc.recordedFIP + `","ip_address":"` + vmIP + `","state":"in_use"}`
			}
			healthyVMCard := `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","interfaces":[` +
				`{"id":"` + iface1ID + `","primary":false,"state":"created"},` +
				`{"id":"` + iface2ID + `","primary":true,"state":"created"` + fipExtra + `}` +
				`]}`

			prevDial := deployplan.DialSSH
			deployplan.DialSSH = func(context.Context, string, time.Duration) error {
				mu.Lock()
				tcp22++
				mu.Unlock()
				return nil
			}
			t.Cleanup(func() { deployplan.DialSSH = prevDial })

			prevEngine := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(o)
				if err != nil {
					return nil, err
				}
				e.SSHDial = func(context.Context, string) error {
					mu.Lock()
					tcp22++
					mu.Unlock()
					return nil
				}
				e.Deployer = countingParityDeployer{onConnect: func() {
					mu.Lock()
					sshConnects++
					mu.Unlock()
				}}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						mu.Lock()
						shouldFail := failVMCard
						if shouldFail {
							vmCard500s++
						}
						mu.Unlock()
						if shouldFail {
							return consentJSON(http.StatusInternalServerError, `{"message":"compute backend unavailable"}`), nil
						}
						return consentJSON(http.StatusOK, healthyVMCard), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
						return consentJSON(http.StatusOK, `{"items":[]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
						mu.Lock()
						getFIPCalls++
						mu.Unlock()
						return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+iface2ID+`"}}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipNew:
						mu.Lock()
						getFIPCalls++
						mu.Unlock()
						return consentJSON(http.StatusOK, `{"id":"`+fipNew+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+iface2ID+`"}}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						mu.Lock()
						fipCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"`+fipNew+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+iface2ID+`"}}`), nil
					case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
						mu.Lock()
						sgRuleLists++
						mu.Unlock()
						return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0,"limit":100}`), nil
					case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/v1/security-groups/") && strings.HasSuffix(r.URL.Path, "/rules"):
						mu.Lock()
						sgRuleCreates++
						mu.Unlock()
						return consentJSON(http.StatusCreated, `{"id":"rule-8080","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"8080:8080","state":"created"}`), nil
					}
				}
				return world(r)
			}

			srv := newParityServer()
			runOnce := func() (cliCode int, cliOut, cliErr string, mcpReply roAnswer, mcpObj map[string]any) {
				if sc.caller == "cli" {
					args := []string{"deploy", "apply", planID}
					if sc.passVMID {
						args = append(args, "--vm-id", vmUUID)
					}
					args = append(args, "--yes", "--json")
					newProcess()
					cliCode, cliOut, cliErr = runCLI(t, "", args...)
					return
				}
				args := map[string]any{
					"plan_id":   planID,
					"confirmed": true,
					"wait":      sc.caller == "mcp_wait_true",
				}
				if sc.passVMID {
					args["vm_id"] = vmUUID
				}
				raw := stdioRaw(t, srv, "deploy_apply", args)
				mcpReply, _ = roDecode(t, raw)
				mcpObj = parseObject(mcpReply.text)
				return
			}

			// Phase 1: persistent HTTP 500 on every GET /api/v1/vms/{id}.
			code, stdout, stderr, reply, got := runOnce()
			if sc.caller == "cli" {
				if code != clerrors.ExitAPI || stdout != "" {
					t.Fatalf("phase 1 CLI exit=%d want=%d stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
					t.Fatalf("phase 1 CLI envelope=%+v ok=%v, want API_ERROR + status=partial\nstderr=%s", env, ok, stderr)
				}
				if env.Details["plan_id"] != planID || env.Details["vm_id"] != vmUUID {
					t.Fatalf("phase 1 CLI details missing plan_id/vm_id: %+v", env.Details)
				}
				if sc.recordedFIP != "" {
					if env.Details["floating_ip_id"] != sc.recordedFIP {
						t.Fatalf("phase 1 CLI floating_ip_id=%v, want %s (details=%+v)", env.Details["floating_ip_id"], sc.recordedFIP, env.Details)
					}
				} else if env.Details["floating_ip_id"] != nil {
					t.Fatalf("phase 1 CLI unexpected floating_ip_id=%v (details=%+v)", env.Details["floating_ip_id"], env.Details)
				}
				if env.Details["public_ip"] != nil || env.Details["ssh"] != nil {
					t.Fatalf("phase 1 CLI leaked public_ip/ssh: %+v", env.Details)
				}
				if !strings.Contains(env.Hint, "Check the VM interfaces") {
					t.Fatalf("phase 1 CLI hint=%q, want primaryUnconfirmedHint", env.Hint)
				}
			} else {
				if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
					t.Fatalf("phase 1 MCP %s got isErr=%v %s, want API_ERROR + status=partial", sc.caller, reply.isErr, reply.text)
				}
				if got["plan_id"] != planID || got["vm_id"] != vmUUID {
					t.Fatalf("phase 1 MCP %s missing plan_id/vm_id: %s", sc.caller, reply.text)
				}
				if sc.recordedFIP != "" {
					if got["floating_ip_id"] != sc.recordedFIP {
						t.Fatalf("phase 1 MCP %s floating_ip_id=%v, want %s (%s)", sc.caller, got["floating_ip_id"], sc.recordedFIP, reply.text)
					}
				} else if got["floating_ip_id"] != nil {
					t.Fatalf("phase 1 MCP %s unexpected floating_ip_id=%v (%s)", sc.caller, got["floating_ip_id"], reply.text)
				}
				if got["public_ip"] != nil || got["ssh"] != nil || got["status"] == "running" {
					t.Fatalf("phase 1 MCP %s leaked public_ip/ssh/running: %s", sc.caller, reply.text)
				}
				if hint, _ := got["hint"].(string); !strings.Contains(hint, "Check vm_get") {
					t.Fatalf("phase 1 MCP %s hint=%q, want primaryUnconfirmedHint", sc.caller, hint)
				}
			}

			mu.Lock()
			p1Card500s, p1TCP, p1SSH, p1FIPCreates, p1GetFIP := vmCard500s, tcp22, sshConnects, fipCreates, getFIPCalls
			p1SGLists, p1SGCreates := sgRuleLists, sgRuleCreates
			mu.Unlock()
			if p1Card500s == 0 {
				t.Fatalf("phase 1 expected at least one HTTP 500 on GET /api/v1/vms/%s", vmUUID)
			}
			if p1TCP != 0 || p1SSH != 0 || p1FIPCreates != 0 || p1GetFIP != 0 || p1SGLists != 0 || p1SGCreates != 0 {
				t.Fatalf("phase 1 side effects tcp22=%d ssh=%d createFIP=%d getFIP=%d sgList=%d sgAdd=%d, want all 0",
					p1TCP, p1SSH, p1FIPCreates, p1GetFIP, p1SGLists, p1SGCreates)
			}
			savedPlan, lerr := deployplan.Load(dir, planID)
			if lerr != nil || savedPlan == nil {
				t.Fatalf("phase 1 saved plan must remain on disk: err=%v", lerr)
			}
			if sc.recordedFIP != "" && (savedPlan.Continuation == nil || savedPlan.Continuation.FloatingIPID != sc.recordedFIP) {
				t.Fatalf("phase 1 saved plan continuation=%+v, want FloatingIPID=%s", savedPlan.Continuation, sc.recordedFIP)
			}

			// Phase 2: VM card read returns 200 OK -> continuation recovers cleanly to running.
			mu.Lock()
			failVMCard = false
			mu.Unlock()

			code, stdout, stderr, reply, got = runOnce()
			wantFIPID := sc.recordedFIP
			if sc.floatingIP && wantFIPID == "" {
				wantFIPID = fipNew
			}
			if sc.caller == "cli" {
				if code != 0 {
					t.Fatalf("phase 2 CLI recovery exit=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
				got = parseObject(stdout)
			} else if reply.isErr {
				t.Fatalf("phase 2 MCP %s recovery failed: %s", sc.caller, reply.text)
			}
			if got["status"] != "running" || got["vm_id"] != vmUUID {
				t.Fatalf("phase 2 recovery got=%v, want status=running vm_id=%s", got, vmUUID)
			}
			if sc.floatingIP {
				if got["public_ip"] != vmIP || got["floating_ip_id"] != wantFIPID {
					t.Fatalf("phase 2 recovery public_ip=%v floating_ip_id=%v, want %s / %s", got["public_ip"], got["floating_ip_id"], vmIP, wantFIPID)
				}
			} else {
				if pub, _ := got["public_ip"].(string); pub != "" {
					t.Fatalf("phase 2 private recovery leaked public_ip=%q", pub)
				}
				if fid, _ := got["floating_ip_id"].(string); fid != "" {
					t.Fatalf("phase 2 private recovery leaked floating_ip_id=%q", fid)
				}
			}
			if _, lerr := deployplan.Load(dir, planID); lerr == nil {
				t.Fatalf("phase 2 completed recovery should delete plan %s from disk", planID)
			}
			mu.Lock()
			p2FIPCreates, p2SGCreates := fipCreates, sgRuleCreates
			mu.Unlock()
			wantFIPCreates := 0
			if sc.floatingIP && sc.recordedFIP == "" {
				wantFIPCreates = 1
			}
			if p2FIPCreates != wantFIPCreates || p2SGCreates != 1 {
				t.Fatalf("phase 2 recovery side effects createFIP=%d (want %d) sgAdd=%d (want 1)", p2FIPCreates, wantFIPCreates, p2SGCreates)
			}
		})
	}

	// Negative control: an unaccepted fresh plan with an arbitrary explicit vm_id
	// and HTTP 500 on GET /api/v1/vms/{id} must still return a normal API_ERROR
	// (status="error", not "partial"), without fabricating continuation state.
	t.Run("negative_control_unaccepted_plan_explicit_vm_id_500_stays_error", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		dir := w.dir
		saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))

		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID {
				return consentJSON(http.StatusInternalServerError, `{"message":"compute backend unavailable"}`), nil
			}
			return world(r)
		}

		srv := newParityServer()
		raw := stdioRaw(t, srv, "deploy_apply", map[string]any{
			"plan_id":   planID,
			"vm_id":     vmUUID,
			"confirmed": true,
		})
		reply, _ := roDecode(t, raw)
		got := parseObject(reply.text)
		if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "error" {
			t.Fatalf("negative control got isErr=%v %s, want API_ERROR + status=error", reply.isErr, reply.text)
		}
		if got["vm_id"] != vmUUID {
			t.Fatalf("negative control vm_id=%v, want %s", got["vm_id"], vmUUID)
		}
	})
}

// End-to-end deploy_apply -> partial -> retry -> destroy across both CLI
// (--yes --json) and MCP for mismatched interface ID, detaching, and
// conflicting-then-available FIPs: every surface must perform 0 DELETE FIP
// calls and keep the unconfirmed FIP receipt for independent resolution.
func TestDeployApplyThenDestroy_UnconfirmedFIPBlocksDelete_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	prevLookup := deployplan.FIPLookupInterval
	prevDial := deployplan.DialSSH
	prevWait := deployplan.SSHPortWait
	deployplan.FIPLookupInterval = time.Millisecond
	deployplan.SSHPortWait = 20 * time.Millisecond
	var dialMu sync.Mutex
	var dialCalls int
	deployplan.DialSSH = func(context.Context, string, time.Duration) error {
		dialMu.Lock()
		dialCalls++
		dialMu.Unlock()
		return nil
	}
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.FIPLookupInterval = prevLookup
		deployplan.DialSSH = prevDial
		deployplan.SSHPortWait = prevWait
	})
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID       = "plan-9595959595ab"
		vmUUID       = "00000000-0000-4000-8000-00000000d961"
		fipID        = "00000000-0000-4000-8000-00000000d96a"
		primaryIface = "00000000-0000-4000-8000-00000000d963"
		otherIface   = "00000000-0000-4000-8000-00000000d964"
		vmIP         = "203.0.113.196"
	)

	cases := []struct {
		name           string
		embedState     string
		applyFIPJSON   string
		destroyFIPJSON string
	}{
		{
			name:           "mismatched_interface_id",
			embedState:     "in_use",
			applyFIPJSON:   `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + otherIface + `"}}`,
			destroyFIPJSON: `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + otherIface + `"}}`,
		},
		{
			name:           "numeric_interface_id",
			embedState:     "in_use",
			applyFIPJSON:   `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":12345}}`,
			destroyFIPJSON: `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":12345}}`,
		},
		{
			name:           "detaching",
			embedState:     "detaching",
			applyFIPJSON:   `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"detaching","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + primaryIface + `"}}`,
			destroyFIPJSON: `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"detaching","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + primaryIface + `"}}`,
		},
		{
			name:           "available_after_conflict",
			embedState:     "in_use",
			applyFIPJSON:   `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + otherIface + `"}}`,
			destroyFIPJSON: `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"available"}`,
		},
	}

	for _, surface := range []string{"cli", "mcp"} {
		for _, tc := range cases {
			t.Run(surface+"/"+tc.name, func(t *testing.T) {
				dialMu.Lock()
				dialCalls = 0
				dialMu.Unlock()
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				dir := w.dir

				p := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
				p.Network.FloatingIP = true
				p.Network.AttachFIPID = fipID
				p.Continuation = &deployplan.ContinuationBinding{
					VMID:          vmUUID,
					FloatingIPID:  fipID,
					CreatedByPlan: true,
				}
				p.CreatedVM = &deployplan.CreatedVMBinding{
					VMID: vmUUID,
				}
				if err := deployplan.Save(dir, p); err != nil {
					t.Fatal(err)
				}

				vmCard := `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","availability_zone":{"id":"` + pvZone + `"},"interfaces":[` +
					`{"id":"` + primaryIface + `","primary":true,"state":"created","floating_ip_id":"` + fipID + `","floating_ip":{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"` + tc.embedState + `"}}` +
					`]}`

				var mu sync.Mutex
				vmDeleted := false
				inDestroy := false
				fipDeleteCalls := 0
				destroyFIPGets := 0

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						mu.Lock()
						deleted := vmDeleted
						destroying := inDestroy
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							if deleted {
								return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
							}
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							if deleted {
								return consentJSON(http.StatusNotFound, `{"message":"not found"}`), nil
							}
							return consentJSON(http.StatusOK, vmCard), nil
						case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmUUID:
							mu.Lock()
							vmDeleted = true
							mu.Unlock()
							return consentJSON(http.StatusNoContent, ""), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
							if destroying {
								mu.Lock()
								destroyFIPGets++
								mu.Unlock()
								return consentJSON(http.StatusOK, tc.destroyFIPJSON), nil
							}
							return consentJSON(http.StatusOK, tc.applyFIPJSON), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/floating-ips/"):
							mu.Lock()
							fipDeleteCalls++
							mu.Unlock()
							return consentJSON(http.StatusNoContent, ""), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/interfaces":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
							return consentJSON(http.StatusOK, `{"items":[{"id":"f-1","name":"low-1-1"}]}`), nil
						}
					}
					return world(r)
				}

				srv := newParityServer()
				runApply := func(step string) {
					if surface == "cli" {
						newProcess()
						code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--vm-id", vmUUID, "--yes", "--json")
						if code != clerrors.ExitAPI || stdout != "" {
							t.Fatalf("%s CLI exit=%d stdout=%q stderr=%q", step, code, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
							t.Fatalf("%s CLI envelope=%+v ok=%v, want API_ERROR + status=partial\nstderr=%s", step, env, ok, stderr)
						}
						return
					}
					raw := stdioRaw(t, srv, "deploy_apply", map[string]any{
						"plan_id":   planID,
						"vm_id":     vmUUID,
						"confirmed": true,
					})
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
						t.Fatalf("%s MCP got isErr=%v %s, want API_ERROR + status=partial", step, reply.isErr, reply.text)
					}
				}

				// 1. Initial deploy_apply -> partial.
				runApply("initial")
				sf1, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec1 := sf1.FindDeployment(vmUUID)
				if rec1 == nil || !rec1.FloatingIPUnconfirmed || rec1.VMIP != "" || rec1.FloatingIPID != fipID {
					t.Fatalf("state after initial apply = %+v, want FloatingIPUnconfirmed=true VMIP=\"\" FloatingIPID=%s", rec1, fipID)
				}

				// 2. Retry deploy_apply -> still partial and unconfirmed.
				runApply("retry")
				sf2, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec2 := sf2.FindDeployment(vmUUID)
				if rec2 == nil || !rec2.FloatingIPUnconfirmed || rec2.VMIP != "" || rec2.FloatingIPID != fipID {
					t.Fatalf("state after retry apply = %+v, want FloatingIPUnconfirmed=true VMIP=\"\" FloatingIPID=%s", rec2, fipID)
				}

				// 3. First destroy -> 0 DELETE FIP, control GET >= 1, receipt kept.
				mu.Lock()
				inDestroy = true
				mu.Unlock()
				if surface == "cli" {
					newProcess()
					_, _, _ = runCLI(t, "", "destroy", "--yes", "--json")
				} else {
					raw := stdioRaw(t, srv, "destroy", map[string]any{
						"vm_id":     vmUUID,
						"confirmed": true,
					})
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if got["cleanup_pending"] != true {
						t.Fatalf("MCP destroy answer = %s, want cleanup_pending=true", reply.text)
					}
				}

				mu.Lock()
				gotDel, gotGets := fipDeleteCalls, destroyFIPGets
				mu.Unlock()
				if gotDel != 0 {
					t.Fatalf("%s destroy sent %d DELETE FIP calls, want 0", surface, gotDel)
				}
				dialMu.Lock()
				gotDial := dialCalls
				dialMu.Unlock()
				if gotDial != 0 {
					t.Fatalf("%s apply dialed TCP/SSH %d times, want 0", surface, gotDial)
				}
				if gotGets < 1 {
					t.Fatalf("%s destroy expected control GET >= 1, got %d", surface, gotGets)
				}
				sf3, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec3 := sf3.FindDeployment(vmUUID)
				if rec3 == nil || rec3.FloatingIPID != fipID || !rec3.FloatingIPUnconfirmed {
					t.Fatalf("state after %s destroy = %+v, want preserved receipt with FloatingIPID=%s FloatingIPUnconfirmed=true", surface, rec3, fipID)
				}
			})
		}
	}
}

// End-to-end targeted destroy (CLI `evo vm delete` + MCP `destroy(vm_id=...)`)
// after `deploy` or `provision` stops with API_ERROR/partial
// (floating_ip_unconfirmed=true, vm_ip="", FIP still listed on VM interface):
// when the FIP transitions to `available` after DELETE VM, the first targeted
// destroy must issue 1 control GET, 0 DELETE FIP, and preserve the receipt.
func TestTargetedDestroy_UnconfirmedFIPAfterDeployAndProvisionBlocksDelete_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		vmUUID       = "00000000-0000-4000-8000-00000000d971"
		foreignVM    = "00000000-0000-4000-8000-00000000d979"
		fipID        = "00000000-0000-4000-8000-00000000d97a"
		primaryIface = "00000000-0000-4000-8000-00000000d973"
		subnetID     = "00000000-0000-4000-8000-00000000d975"
		sgID         = "00000000-0000-4000-8000-00000000d976"
		imageID      = "00000000-0000-4000-8000-00000000d977"
		vmIP         = "203.0.113.201"
	)

	for _, origin := range []string{"deploy", "provision"} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(origin+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				dir := w.dir

				if origin == "deploy" {
					if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  app:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				prevEngine := toolEngine
				toolEngine = func(opts map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(opts)
					if err != nil {
						return nil, err
					}
					e.Config.ImageID = imageID
					e.Timings = engine.Timings{
						VMPollInterval:      time.Millisecond,
						VMPollTimeout:       time.Second,
						FIPPollInterval:     time.Millisecond,
						FIPRetryInterval:    time.Millisecond,
						DestroyPollInterval: time.Millisecond,
						DestroyPollTimeout:  time.Second,
					}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				var mu sync.Mutex
				vmCreated := false
				vmDeleted := false
				inDestroy := false
				destroyFIPGets := 0
				fipDeleteCalls := 0

				vmCard := `{"id":"` + vmUUID + `","name":"web-recovery","state":"running","floating_ip":"` + vmIP + `","public_ip":"` + vmIP + `","availability_zone":{"id":"` + pvZone + `"},"interfaces":[` +
					`{"id":"` + primaryIface + `","primary":true,"state":"created","floating_ip_id":"` + fipID + `","floating_ip":{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use"}}` +
					`]}`

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						mu.Lock()
						created := vmCreated
						deleted := vmDeleted
						destroying := inDestroy
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							if !created || deleted {
								return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
							}
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"running","floating_ip":"`+vmIP+`","public_ip":"`+vmIP+`","availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
							mu.Lock()
							vmCreated = true
							mu.Unlock()
							return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-recovery","state":"running"}]`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							if deleted {
								return consentJSON(http.StatusNotFound, `{"message":"not found"}`), nil
							}
							return consentJSON(http.StatusOK, vmCard), nil
						case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmUUID:
							mu.Lock()
							vmDeleted = true
							mu.Unlock()
							return consentJSON(http.StatusNoContent, ""), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusCreated, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							if deleted {
								return consentJSON(http.StatusOK, `{"items":[{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}],"total":1}`), nil
							}
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+foreignVM+`"}}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
							if destroying {
								// Count only the control read after DELETE VM, not preview reads.
								if deleted {
									mu.Lock()
									destroyFIPGets++
									mu.Unlock()
								}
								return consentJSON(http.StatusOK, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}`), nil
							}
							// During deploy/provision, FIP reports a foreign owner -> partial.
							return consentJSON(http.StatusOK, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+foreignVM+`"}}`), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/floating-ips/"):
							mu.Lock()
							fipDeleteCalls++
							mu.Unlock()
							return consentJSON(http.StatusNoContent, ""), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
							return consentJSON(http.StatusOK, `{"items":[{"id":"f-1","name":"low-1-1","cpu":1,"ram":1024}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+imageID+`","name":"ubuntu-22.04"}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+imageID:
							return consentJSON(http.StatusOK, `{"id":"`+imageID+`","name":"ubuntu-22.04","image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
							return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"SSD"}]}`), nil
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
							return consentJSON(http.StatusOK, `{"total":0}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+subnetID+`","name":"subnet_ru.AZ-1","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"},"default_gateway":"10.0.0.1"}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+sgID+`","name":"default","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"}}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups/"+sgID:
							return consentJSON(http.StatusOK, `{"id":"`+sgID+`","name":"default","rules":[]}`), nil
						}
					}
					return world(r)
				}

				srv := newParityServer()
				// 1. Trigger API_ERROR/partial leaving FloatingIPUnconfirmed=true and VMIP="".
				if origin == "deploy" {
					if surface == "cli" {
						newProcess()
						code, stdout, stderr := runCLI(t, "", "deploy", "--yes", "--json")
						if code != clerrors.ExitAPI || stdout != "" {
							t.Fatalf("CLI deploy exit=%d stdout=%q stderr=%q", code, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
							t.Fatalf("CLI deploy envelope=%+v ok=%v, want API_ERROR/partial\nstderr=%s", env, ok, stderr)
						}
					} else {
						prevRaw := stdioRaw(t, srv, "deploy", map[string]any{})
						prevReply, _ := roDecode(t, prevRaw)
						prevObj := parseObject(prevReply.text)
						raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": prevObj["preview_token"]})
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
							t.Fatalf("MCP deploy got isErr=%v %s, want API_ERROR/partial", reply.isErr, reply.text)
						}
					}
				} else {
					if surface == "cli" {
						newProcess()
						code, stdout, stderr := runCLI(t, "", "vm", "create", "web-recovery", "--image", imageID, "--yes", "--json")
						if code != clerrors.ExitAPI || stdout != "" {
							t.Fatalf("CLI vm create exit=%d stdout=%q stderr=%q", code, stdout, stderr)
						}
						env, ok := errorEnvelope(stderr)
						if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
							t.Fatalf("CLI vm create envelope=%+v ok=%v, want API_ERROR/partial\nstderr=%s", env, ok, stderr)
						}
					} else {
						raw := approvedStdioRaw(t, srv, "provision", map[string]any{"name": "web-recovery", "image": imageID, "confirmed": true})
						reply, _ := roDecode(t, raw)
						got := parseObject(reply.text)
						if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
							t.Fatalf("MCP provision got isErr=%v %s, want API_ERROR/partial", reply.isErr, reply.text)
						}
					}
				}

				sf1, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec1 := sf1.FindDeployment(vmUUID)
				if rec1 == nil || !rec1.FloatingIPUnconfirmed || rec1.VMIP != "" || rec1.FloatingIPID != fipID {
					t.Fatalf("state after %s/%s partial = %+v, want FloatingIPUnconfirmed=true VMIP=\"\" FloatingIPID=%s", origin, surface, rec1, fipID)
				}

				// 2. First targeted destroy: FIP transitions to available after DELETE VM.
				// Must execute 1 control GET, 0 DELETE FIP, and preserve the receipt.
				mu.Lock()
				inDestroy = true
				mu.Unlock()
				if surface == "cli" {
					newProcess()
					_, stdout, stderr := runCLI(t, "", "vm", "delete", vmUUID, "--yes", "--json")
					if !strings.Contains(stdout+stderr, `"cleanup_pending":true`) && !strings.Contains(stdout+stderr, `"cleanup_pending": true`) {
						t.Fatalf("CLI vm delete expected cleanup_pending=true, stdout=%s stderr=%s", stdout, stderr)
					}
				} else {
					raw := stdioRaw(t, srv, "destroy", map[string]any{"vm_id": vmUUID, "confirmed": true})
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if got["cleanup_pending"] != true {
						t.Fatalf("MCP targeted destroy = %s, want cleanup_pending=true", reply.text)
					}
				}

				mu.Lock()
				gotGets, gotDel := destroyFIPGets, fipDeleteCalls
				mu.Unlock()
				if gotGets != 1 {
					t.Fatalf("%s/%s targeted destroy control GETs = %d, want 1", origin, surface, gotGets)
				}
				if gotDel != 0 {
					t.Fatalf("%s/%s targeted destroy sent %d DELETE FIP calls, want 0", origin, surface, gotDel)
				}
				sf2, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec2 := sf2.FindDeployment(vmUUID)
				if rec2 == nil || rec2.FloatingIPID != fipID || !rec2.FloatingIPUnconfirmed || rec2.VMIP != "" {
					t.Fatalf("state after %s/%s targeted destroy = %+v, want preserved receipt FloatingIPID=%s FloatingIPUnconfirmed=true VMIP=\"\"", origin, surface, rec2, fipID)
				}
			})
		}
	}
}

// End-to-end targeted destroy (CLI `evo vm delete` + MCP `destroy(vm_id=...)`)
// after deploy_plan(external_ip=false) -> deploy_apply(wait=false) (both
// directly and after retrying on a stopped VM): an external FIP attached to
// that VM in the cloud must neither be promised for release in preview nor
// deleted (0 POST FIP, 0 DELETE FIP), even when its structured owner matches.
func TestTargetedDestroy_DeployApplyExternalIPFalseKeepsExternalFIP_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	prevLookup := deployplan.FIPLookupInterval
	deployplan.FIPLookupInterval = time.Millisecond
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.FIPLookupInterval = prevLookup
	})
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	const (
		planID       = "plan-9696969696cd"
		vmUUID       = "00000000-0000-4000-8000-00000000d981"
		extFipID     = "00000000-0000-4000-8000-00000000d98a"
		primaryIface = "00000000-0000-4000-8000-00000000d983"
		extIP        = "203.0.113.209"
	)

	for _, scenario := range []string{"direct_wait_false", "after_stopped_retry"} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(scenario+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				dir := w.dir

				p := saveTestDeployPlan(t, dir, planID, time.Now().Add(time.Hour))
				p.Network.FloatingIP = false
				p.Network.AttachFIPID = ""
				if err := deployplan.Save(dir, p); err != nil {
					t.Fatal(err)
				}

				var mu sync.Mutex
				vmState := "creating"
				vmCreated := false
				vmDeleted := false
				postFIPCalls := 0
				deleteFIPCalls := 0
				createdDesc := ""

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						mu.Lock()
						st := vmState
						created := vmCreated
						deleted := vmDeleted
						desc := createdDesc
						mu.Unlock()
						switch {
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
							body, _ := io.ReadAll(r.Body)
							var reqs []struct {
								Description string `json:"description"`
							}
							_ = json.Unmarshal(body, &reqs)
							mu.Lock()
							vmCreated = true
							if len(reqs) > 0 {
								createdDesc = reqs[0].Description
							}
							mu.Unlock()
							return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-recovery","state":"creating"}]`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							if !created || deleted {
								return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
							}
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-recovery","state":"`+st+`","description":`+strconv.Quote(desc)+`,"floating_ip":"`+extIP+`","public_ip":"`+extIP+`","availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							if deleted {
								return consentJSON(http.StatusNotFound, `{"message":"not found"}`), nil
							}
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-recovery","state":"`+st+`","description":`+strconv.Quote(desc)+`,"floating_ip":"`+extIP+`","public_ip":"`+extIP+`","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+primaryIface+`","primary":true,"state":"created","floating_ip_id":"`+extFipID+`","floating_ip":{"id":"`+extFipID+`","ip_address":"`+extIP+`","state":"in_use"}}]}`), nil
						case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmUUID:
							mu.Lock()
							vmDeleted = true
							mu.Unlock()
							return consentJSON(http.StatusNoContent, ""), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							mu.Lock()
							postFIPCalls++
							mu.Unlock()
							return consentJSON(http.StatusInternalServerError, `{"message":"unexpected POST FIP"}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+extFipID+`","name":"external-user-fip","ip_address":"`+extIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+primaryIface+`"}}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+extFipID:
							return consentJSON(http.StatusOK, `{"id":"`+extFipID+`","name":"external-user-fip","ip_address":"`+extIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+primaryIface+`"}}`), nil
						case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/floating-ips/"):
							mu.Lock()
							deleteFIPCalls++
							mu.Unlock()
							return consentJSON(http.StatusNoContent, ""), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
							return consentJSON(http.StatusOK, `{"items":[{"id":"f-1","name":"low-1-1"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						}
					}
					return world(r)
				}

				srv := newParityServer()

				// 1. deploy_apply(wait=false) with external_ip=false -> 0 POST FIP.
				if surface == "cli" {
					newProcess()
					code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--wait=false", "--yes", "--json")
					if code != 0 {
						t.Fatalf("CLI deploy apply --wait=false exit=%d stdout=%q stderr=%q", code, stdout, stderr)
					}
				} else {
					raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "wait": false, "confirmed": true})
					reply, _ := roDecode(t, raw)
					if reply.isErr {
						t.Fatalf("MCP deploy_apply wait=false failed: %s", reply.text)
					}
				}

				if scenario == "after_stopped_retry" {
					mu.Lock()
					vmState = "stopped"
					mu.Unlock()
					if surface == "cli" {
						newProcess()
						_, _, _ = runCLI(t, "", "deploy", "apply", planID, "--vm-id", vmUUID, "--yes", "--json")
					} else {
						_ = stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "vm_id": vmUUID, "confirmed": true})
					}
				}

				sf1, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec1 := sf1.FindDeployment(vmUUID)
				if rec1 == nil || rec1.Source != state.SourceDeployApply || rec1.FloatingIPID != "" || rec1.VMIP != "" {
					t.Fatalf("state before destroy = %+v, want Source=deploy_apply FloatingIPID=\"\" VMIP=\"\"", rec1)
				}

				// 2. Targeted destroy preview must NOT promise releasing the external FIP.
				if surface == "cli" {
					newProcess()
					code, stdout, stderr := runCLI(t, "", "vm", "delete", vmUUID, "--dry-run", "--json")
					if code != 0 {
						t.Fatalf("CLI vm delete --dry-run exit=%d stdout=%q stderr=%q", code, stdout, stderr)
					}
					previewObj := parseObject(stdout)
					fipText, _ := previewObj["floating_ip"].(string)
					if strings.Contains(fipText, "will be released") || strings.Contains(fipText, "будет освобождён") {
						t.Fatalf("CLI vm delete preview promised releasing external FIP: %s", stdout)
					}
				} else {
					raw := stdioRaw(t, srv, "destroy", map[string]any{"vm_id": vmUUID})
					reply, _ := roDecode(t, raw)
					previewObj := parseObject(reply.text)
					fipText, _ := previewObj["floating_ip"].(string)
					if strings.Contains(fipText, "will be released") || strings.Contains(fipText, "будет освобождён") {
						t.Fatalf("MCP targeted destroy preview promised releasing external FIP: %s", reply.text)
					}
				}

				// 3. Targeted destroy execute -> 0 POST FIP, 0 DELETE FIP.
				if surface == "cli" {
					newProcess()
					code, stdout, stderr := runCLI(t, "", "vm", "delete", vmUUID, "--yes", "--json")
					if code != 0 {
						t.Fatalf("CLI vm delete --yes exit=%d stdout=%q stderr=%q", code, stdout, stderr)
					}
				} else {
					raw := stdioRaw(t, srv, "destroy", map[string]any{"vm_id": vmUUID, "confirmed": true})
					reply, _ := roDecode(t, raw)
					if reply.isErr {
						t.Fatalf("MCP targeted destroy failed: %s", reply.text)
					}
				}

				mu.Lock()
				gotPost, gotDel := postFIPCalls, deleteFIPCalls
				mu.Unlock()
				if gotPost != 0 {
					t.Fatalf("%s/%s sent %d POST FIP calls, want 0", scenario, surface, gotPost)
				}
				if gotDel != 0 {
					t.Fatalf("%s/%s targeted destroy sent %d DELETE FIP calls on external FIP, want 0", scenario, surface, gotDel)
				}
			})
		}
	}
}

// Provision FIP confirmation failures (empty IP without unambiguous primary
// confirmation, including when a secondary interface holds another FIP B, and
// PUT attach 404 without control-GET confirmation) must all return unified
// API_ERROR (exit 5), status=partial, preserved vm_id & floating_ip_id, empty
// vm_ip, and floating_ip_unconfirmed=true across CLI RU, CLI EN, CLI --json,
// and MCP, with honest FIP hints and no MCP tool-name leaks in CLI.
func TestProvision_FIPConfirmationErrorsUnifiedAPIError_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID         = "00000000-0000-4000-8000-00000000d981"
		fipA           = "00000000-0000-4000-8000-00000000d98a"
		fipB           = "00000000-0000-4000-8000-00000000d98b"
		primaryIface   = "00000000-0000-4000-8000-00000000d983"
		secondaryIface = "00000000-0000-4000-8000-00000000d984"
		subnetID       = "00000000-0000-4000-8000-00000000d985"
		sgID           = "00000000-0000-4000-8000-00000000d986"
		imageID        = "00000000-0000-4000-8000-00000000d987"
		wrongIP        = "198.51.100.211"
	)

	scenarios := []string{"empty_ip_unconfirmed", "put_404_unconfirmed"}
	surfaces := []struct {
		name string
		lang string
	}{
		{"cli_ru", i18n.RU},
		{"cli_en", i18n.EN},
		{"cli_json", i18n.EN},
		{"mcp", i18n.EN},
	}

	for _, scenario := range scenarios {
		for _, surf := range surfaces {
			t.Run(scenario+"/"+surf.name, func(t *testing.T) {
				t.Setenv("EVO_LANG", surf.lang)
				i18n.SetLang(surf.lang)

				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				dir := w.dir

				prevEngine := toolEngine
				toolEngine = func(opts map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(opts)
					if err != nil {
						return nil, err
					}
					e.Config.ImageID = imageID
					e.Timings = engine.Timings{
						VMPollInterval:      time.Millisecond,
						VMPollTimeout:       time.Second,
						FIPPollInterval:     time.Millisecond,
						FIPRetryInterval:    time.Millisecond,
						DestroyPollInterval: time.Millisecond,
						DestroyPollTimeout:  time.Second,
					}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				var mu sync.Mutex
				vmCreated := false
				putCalls := 0

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						mu.Lock()
						created := vmCreated
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							if !created {
								return consentJSON(http.StatusOK, `{"items":[]}`), nil
							}
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-fip-check","state":"running","availability_zone":{"id":"`+pvZone+`"}}]}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
							mu.Lock()
							vmCreated = true
							mu.Unlock()
							return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-fip-check","state":"running"}]`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							if scenario == "empty_ip_unconfirmed" {
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-fip-check","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[`+
									`{"id":"`+primaryIface+`","primary":true,"state":"created","floating_ip_id":"`+fipA+`","floating_ip":{"id":"`+fipA+`","ip_address":"","state":"in_use"}},`+
									`{"id":"`+secondaryIface+`","primary":false,"state":"created","floating_ip_id":"`+fipB+`","floating_ip":{"id":"","ip_address":"`+wrongIP+`","state":"in_use"}}`+
									`]}`), nil
							}
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-fip-check","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[`+
								`{"id":"`+primaryIface+`","primary":true,"state":"created"}`+
								`]}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							if scenario == "empty_ip_unconfirmed" {
								return consentJSON(http.StatusCreated, `{"id":"`+fipA+`","ip_address":"","state":"available"}`), nil
							}
							return consentJSON(http.StatusCreated, `{"id":"`+fipA+`","ip_address":"203.0.113.212","state":"available"}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipA:
							if scenario == "empty_ip_unconfirmed" {
								return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+primaryIface+`"}}`), nil
							}
							return consentJSON(http.StatusOK, `{"id":"`+fipA+`","ip_address":"203.0.113.212","state":"available"}`), nil
						case r.Method == http.MethodPut && r.URL.Path == "/api/v1/floating-ips/"+fipA:
							mu.Lock()
							putCalls++
							mu.Unlock()
							return consentJSON(http.StatusNotFound, `{"message":"floating IP not found"}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
							return consentJSON(http.StatusOK, `{"items":[{"id":"f-1","name":"low-1-1","cpu":1,"ram":1024}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+imageID+`","name":"ubuntu-22.04"}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+imageID:
							return consentJSON(http.StatusOK, `{"id":"`+imageID+`","name":"ubuntu-22.04","image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
							return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"SSD"}]}`), nil
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
							return consentJSON(http.StatusOK, `{"total":0}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+subnetID+`","name":"subnet_ru.AZ-1","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"},"default_gateway":"10.0.0.1"}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+sgID+`","name":"default","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"}}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups/"+sgID:
							return consentJSON(http.StatusOK, `{"id":"`+sgID+`","name":"default","rules":[]}`), nil
						}
					}
					return world(r)
				}

				switch surf.name {
				case "cli_ru", "cli_en":
					newProcess()
					code, stdout, stderr := runCLI(t, "", "vm", "create", "web-fip-check", "--image", imageID, "--yes")
					if code != clerrors.ExitAPI {
						t.Fatalf("%s/%s exit=%d, want %d (API_ERROR); stdout=%q stderr=%q", scenario, surf.name, code, clerrors.ExitAPI, stdout, stderr)
					}
					combined := stdout + "\n" + stderr
					if strings.Contains(combined, "vm_list") {
						t.Fatalf("%s/%s leaked MCP tool name vm_list: %q", scenario, surf.name, combined)
					}
					if strings.Contains(combined, wrongIP) {
						t.Fatalf("%s/%s borrowed secondary IP %s: %q", scenario, surf.name, wrongIP, combined)
					}
				case "cli_json":
					newProcess()
					code, stdout, stderr := runCLI(t, "", "vm", "create", "web-fip-check", "--image", imageID, "--yes", "--json")
					env, ok := errorEnvelope(stderr)
					if code != clerrors.ExitAPI || !ok || env.Reason != clerrors.CodeAPIError {
						t.Fatalf("%s/cli_json exit=%d env=%+v ok=%v stdout=%q stderr=%q", scenario, code, env, ok, stdout, stderr)
					}
					if env.Details["status"] != "partial" || env.Details["vm_id"] != vmUUID || env.Details["floating_ip_id"] != fipA || env.Details["vm_ip"] != "" {
						t.Fatalf("%s/cli_json details=%v, want status=partial vm_id=%s floating_ip_id=%s vm_ip=\"\"", scenario, env.Details, vmUUID, fipA)
					}
					if strings.Contains(stderr, "vm_list") {
						t.Fatalf("%s/cli_json leaked vm_list: %s", scenario, stderr)
					}
				case "mcp":
					srv := newParityServer()
					raw := approvedStdioRaw(t, srv, "provision", map[string]any{"name": "web-fip-check", "image": imageID, "confirmed": true})
					reply, _ := roDecode(t, raw)
					obj := parseObject(reply.text)
					if !reply.isErr || obj["reason"] != clerrors.CodeAPIError || obj["status"] != "partial" || obj["vm_id"] != vmUUID || obj["floating_ip_id"] != fipA || obj["vm_ip"] != "" {
						t.Fatalf("%s/mcp reply isErr=%v obj=%v (raw=%s)", scenario, reply.isErr, obj, reply.text)
					}
				}

				if scenario == "put_404_unconfirmed" {
					mu.Lock()
					gotPut := putCalls
					mu.Unlock()
					if gotPut < 1 {
						t.Fatalf("%s/%s expected PUT attach attempt, got %d", scenario, surf.name, gotPut)
					}
				}

				rawState, err := os.ReadFile(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(rawState), `"floating_ip_unconfirmed": true`) && !strings.Contains(string(rawState), `"floating_ip_unconfirmed":true`) {
					t.Fatalf("%s/%s state.json missing floating_ip_unconfirmed=true: %s", scenario, surf.name, string(rawState))
				}
				sf, err := state.Read(state.DefaultPath(dir))
				if err != nil {
					t.Fatal(err)
				}
				rec := sf.FindDeployment(vmUUID)
				if rec == nil || rec.VMID != vmUUID || rec.FloatingIPID != fipA || rec.VMIP != "" || !rec.FloatingIPUnconfirmed {
					t.Fatalf("%s/%s state record = %+v, want VMID=%s FloatingIPID=%s VMIP=\"\" FloatingIPUnconfirmed=true", scenario, surf.name, rec, vmUUID, fipA)
				}
			})
		}
	}
}

// Targeted and untargeted destroy previews after a
// partial deploy or provision (FloatingIPUnconfirmed=true) must honestly explain
// conditional cloud ownership re-verification (without contradicting
// floating_ip_rule and without claiming unconditional release or unconditional
// block), and execution must match: 1 DELETE FIP when ownership + non-empty IP
// are confirmed on our VM, 0 DELETE FIP on available/foreign/empty-IP cards.
func TestTargetedDestroyPreview_UnconfirmedFIPHonestPreview_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID       = "00000000-0000-4000-8000-00000000d991"
		foreignVM    = "00000000-0000-4000-8000-00000000d999"
		fipID        = "00000000-0000-4000-8000-00000000d99a"
		primaryIface = "00000000-0000-4000-8000-00000000d993"
		subnetID     = "00000000-0000-4000-8000-00000000d995"
		sgID         = "00000000-0000-4000-8000-00000000d996"
		imageID      = "00000000-0000-4000-8000-00000000d997"
		vmIP         = "203.0.113.222"
	)

	outcomes := []struct {
		name        string
		fipResp     string
		wantDeletes int
	}{
		{
			name:        "kept_available_without_local_ip",
			fipResp:     `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"available"}`,
			wantDeletes: 0,
		},
		{
			name:        "kept_foreign_owner",
			fipResp:     `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + foreignVM + `"}}`,
			wantDeletes: 0,
		},
		{
			name:        "kept_in_use_our_vm_empty_ip",
			fipResp:     `{"id":"` + fipID + `","ip_address":"","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + primaryIface + `"}}`,
			wantDeletes: 0,
		},
		{
			name:        "released_confirmed_our_vm",
			fipResp:     `{"id":"` + fipID + `","ip_address":"` + vmIP + `","state":"in_use","vm":{"id":"` + vmUUID + `"},"interface":{"id":"` + primaryIface + `"}}`,
			wantDeletes: 1,
		},
	}

	for _, origin := range []string{"deploy", "provision"} {
		for _, surf := range []struct {
			name string
			lang string
		}{
			{"cli_ru", i18n.RU},
			{"cli_en", i18n.EN},
			{"cli_json", i18n.EN},
			{"mcp", i18n.EN},
		} {
			for _, oc := range outcomes {
				// Run untargeted deploy destroy path as well for deploy origin on
				// cli_ru/cli_en/mcp, and targeted path across the full matrix.
				modes := []string{"targeted"}
				if origin == "deploy" && (surf.name == "cli_ru" || surf.name == "cli_en" || surf.name == "mcp") &&
					(oc.name == "kept_available_without_local_ip" || oc.name == "released_confirmed_our_vm") {
					modes = append(modes, "untargeted")
				}
				for _, mode := range modes {
					t.Run(origin+"/"+surf.name+"/"+mode+"/"+oc.name, func(t *testing.T) {
						t.Setenv("EVO_LANG", surf.lang)
						i18n.SetLang(surf.lang)

						w, _ := withJSONWorld(t)
						unwrapJSONWorldCloud(t)
						dir := w.dir

						if origin == "deploy" {
							if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte("services:\n  app:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
								t.Fatal(err)
							}
						}

						prevEngine := toolEngine
						toolEngine = func(opts map[string]any) (*engine.Engine, error) {
							e, err := prevEngine(opts)
							if err != nil {
								return nil, err
							}
							e.Config.ImageID = imageID
							e.Timings = engine.Timings{
								VMPollInterval:      time.Millisecond,
								VMPollTimeout:       time.Second,
								FIPPollInterval:     time.Millisecond,
								FIPRetryInterval:    time.Millisecond,
								DestroyPollInterval: time.Millisecond,
								DestroyPollTimeout:  time.Second,
							}
							return e, nil
						}
						t.Cleanup(func() { toolEngine = prevEngine })

						var mu sync.Mutex
						vmCreated := false
						vmDeleted := false
						fipDeleted := false
						inDestroy := false
						fipDeleteCalls := 0

						world := w.rt.extra
						w.rt.extra = func(r *http.Request) (*http.Response, error) {
							if r.URL.Host == "compute.api.cloud.ru" {
								mu.Lock()
								created := vmCreated
								deleted := vmDeleted
								fipGone := fipDeleted
								destroying := inDestroy
								mu.Unlock()
								switch {
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
									if !created || deleted {
										return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
									}
									return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-prev","state":"running","floating_ip":"`+vmIP+`","public_ip":"`+vmIP+`","availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
								case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
									mu.Lock()
									vmCreated = true
									mu.Unlock()
									return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-prev","state":"running"}]`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
									if deleted {
										return consentJSON(http.StatusNotFound, `{"message":"not found"}`), nil
									}
									return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-prev","state":"running","floating_ip":"`+vmIP+`","public_ip":"`+vmIP+`","availability_zone":{"id":"`+pvZone+`"},"interfaces":[`+
										`{"id":"`+primaryIface+`","primary":true,"state":"created","floating_ip_id":"`+fipID+`","floating_ip":{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"in_use"}}`+
										`]}`), nil
								case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmUUID:
									mu.Lock()
									vmDeleted = true
									mu.Unlock()
									return consentJSON(http.StatusNoContent, ""), nil
								case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
									return consentJSON(http.StatusCreated, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
									if fipGone {
										return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
									}
									return consentJSON(http.StatusOK, `{"items":[{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}],"total":1}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
									if fipGone {
										return consentJSON(http.StatusNotFound, `{"message":"not found"}`), nil
									}
									if destroying {
										return consentJSON(http.StatusOK, oc.fipResp), nil
									}
									return consentJSON(http.StatusOK, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+foreignVM+`"}}`), nil
								case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/floating-ips/"):
									mu.Lock()
									fipDeleteCalls++
									fipDeleted = true
									mu.Unlock()
									return consentJSON(http.StatusNoContent, ""), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
									return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
									return consentJSON(http.StatusOK, `{"items":[{"id":"f-1","name":"low-1-1","cpu":1,"ram":1024}]}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
									return consentJSON(http.StatusOK, `{"items":[{"id":"`+imageID+`","name":"ubuntu-22.04"}],"total":1}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+imageID:
									return consentJSON(http.StatusOK, `{"id":"`+imageID+`","name":"ubuntu-22.04","image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
									return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"SSD"}]}`), nil
								case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
									return consentJSON(http.StatusOK, `{"total":0}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets":
									return consentJSON(http.StatusOK, `{"items":[{"id":"`+subnetID+`","name":"subnet_ru.AZ-1","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"},"default_gateway":"10.0.0.1"}],"total":1}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
									return consentJSON(http.StatusOK, `{"items":[{"id":"`+sgID+`","name":"default","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"}}],"total":1}`), nil
								case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups/"+sgID:
									return consentJSON(http.StatusOK, `{"id":"`+sgID+`","name":"default","rules":[]}`), nil
								}
							}
							return world(r)
						}

						srv := newParityServer()
						// 1. Produce partial record with FloatingIPUnconfirmed=true and VMIP="".
						if origin == "deploy" {
							newProcess()
							code, _, _ := runCLI(t, "", "deploy", "--yes", "--json")
							if code != clerrors.ExitAPI {
								t.Fatalf("setup deploy exit=%d, want %d", code, clerrors.ExitAPI)
							}
						} else {
							newProcess()
							code, stdout, stderr := runCLI(t, "", "vm", "create", "web-prev", "--image", imageID, "--yes", "--json")
							if code != clerrors.ExitAPI {
								t.Fatalf("setup provision exit=%d, want %d; stdout=%q stderr=%q", code, clerrors.ExitAPI, stdout, stderr)
							}
						}

						checkHonestPreview := func(label, text string) {
							t.Helper()
							for _, forbidden := range []string{
								"will be released:",
								"будет освобождён:",
								"release floating IP",
								"освободить floating IP",
								"automatic release is blocked",
								"автоматическое освобождение заблокировано",
								"evo releases a floating IP it made for this VM",
								"evo освобождает floating IP, который сам создал для этой ВМ",
							} {
								if strings.Contains(text, forbidden) {
									t.Fatalf("%s used contradictory/unconditional wording (%q):\n%s", label, forbidden, text)
								}
							}
							if surf.lang == i18n.RU {
								if !strings.Contains(text, "привязка не подтверждена") ||
									!strings.Contains(text, "перепроверит принадлежность") ||
									!strings.Contains(text, "ручной проверки") {
									t.Fatalf("%s missing RU conditional re-verification preview:\n%s", label, text)
								}
							} else {
								if !strings.Contains(text, "binding unconfirmed") ||
									!strings.Contains(text, "re-verify ownership") ||
									!strings.Contains(text, "manual review") {
									t.Fatalf("%s missing EN conditional re-verification preview:\n%s", label, text)
								}
							}
						}

						// 2. Preview must honestly describe conditional cloud verification
						// without contradiction between floating_ip and floating_ip_rule.
						switch surf.name {
						case "cli_ru", "cli_en":
							newProcess()
							var code int
							var stdout, stderr string
							if mode == "targeted" {
								code, stdout, stderr = runCLI(t, "", "vm", "delete", vmUUID, "--dry-run")
							} else {
								code, stdout, stderr = runCLI(t, "", "destroy", "--dry-run")
							}
							if code != 0 {
								t.Fatalf("%s/%s/%s preview exit=%d stdout=%q stderr=%q", origin, surf.name, mode, code, stdout, stderr)
							}
							checkHonestPreview(origin+"/"+surf.name+"/"+mode, stdout+"\n"+stderr)
						case "cli_json":
							newProcess()
							code, stdout, stderr := runCLI(t, "", "vm", "delete", vmUUID, "--dry-run", "--json")
							if code != 0 {
								t.Fatalf("%s/cli_json preview exit=%d stdout=%q stderr=%q", origin, code, stdout, stderr)
							}
							prev := parseObject(stdout)
							fipText, _ := prev["floating_ip"].(string)
							ruleText, _ := prev["floating_ip_rule"].(string)
							if fipText == "" {
								if p, _ := prev["preview"].(map[string]any); p != nil {
									if details, _ := p["details"].(map[string]any); details != nil {
										fipText, _ = details["floating_ip"].(string)
										ruleText, _ = details["floating_ip_rule"].(string)
									}
								}
							}
							if fipText == "" || ruleText == "" {
								t.Fatalf("%s/cli_json preview missing floating_ip or floating_ip_rule: stdout=%s", origin, stdout)
							}
							checkHonestPreview(origin+"/cli_json floating_ip", fipText)
							checkHonestPreview(origin+"/cli_json combined", fipText+"\n"+ruleText)
						case "mcp":
							args := map[string]any{}
							if mode == "targeted" {
								args["vm_id"] = vmUUID
							}
							raw := stdioRaw(t, srv, "destroy", args)
							reply, _ := roDecode(t, raw)
							prev := parseObject(reply.text)
							if mode == "targeted" {
								fipText, _ := prev["floating_ip"].(string)
								ruleText, _ := prev["floating_ip_rule"].(string)
								checkHonestPreview(origin+"/mcp targeted floating_ip", fipText)
								checkHonestPreview(origin+"/mcp targeted combined", fipText+"\n"+ruleText)
							} else {
								checkHonestPreview(origin+"/mcp untargeted", reply.text)
							}
						}

						// 3. Confirmed execution matches the preview contract.
						mu.Lock()
						inDestroy = true
						mu.Unlock()
						var execOut string
						if surf.name == "mcp" {
							// MCP requires vm_id on non-terminal confirmation (taken from the preview).
							raw := stdioRaw(t, srv, "destroy", map[string]any{"vm_id": vmUUID, "confirmed": true})
							reply, _ := roDecode(t, raw)
							execOut = reply.text
						} else if mode == "targeted" {
							newProcess()
							_, out, errOut := runCLI(t, "", "vm", "delete", vmUUID, "--yes", "--json")
							execOut = out + "\n" + errOut
						} else {
							newProcess()
							_, out, errOut := runCLI(t, "", "destroy", "--yes", "--json")
							execOut = out + "\n" + errOut
						}
						if strings.Contains(execOut, "..") {
							t.Fatalf("%s/%s/%s/%s destroy output contains double period '..':\n%s", origin, surf.name, mode, oc.name, execOut)
						}
						mu.Lock()
						gotDel := fipDeleteCalls
						mu.Unlock()
						if gotDel != oc.wantDeletes {
							t.Fatalf("%s/%s/%s/%s destroy sent %d DELETE FIP calls, want %d (out=%s)", origin, surf.name, mode, oc.name, gotDel, oc.wantDeletes, execOut)
						}
					})
				}
			}
		}
	}
}

// When a newly created VM enters "error" or "error_creating" with a
// reserved boot FIP, CLI RU, CLI EN, CLI --json, and MCP must keep
// reason=VM_PROVISION_FAILED and never promise unconditional FIP release or
// claim confirmed FIP attachment.
func TestProvision_VMFailedWithBootFIP_HonestWording_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID   = "00000000-0000-4000-8000-00000000e504"
		fipID    = "00000000-0000-4000-8000-00000000f504"
		subnetID = "00000000-0000-4000-8000-00000000a504"
		sgID     = "00000000-0000-4000-8000-00000000b504"
		imageID  = "00000000-0000-4000-8000-00000000c504"
		vmIP     = "203.0.113.154"
	)

	for _, failState := range []string{"error", "error_creating"} {
		for _, surf := range []struct {
			name string
			lang string
		}{
			{"cli_ru", i18n.RU},
			{"cli_en", i18n.EN},
			{"cli_json", i18n.EN},
			{"mcp", i18n.EN},
		} {
			t.Run(failState+"/"+surf.name, func(t *testing.T) {
				t.Setenv("EVO_LANG", surf.lang)
				i18n.SetLang(surf.lang)

				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)

				prevEngine := toolEngine
				toolEngine = func(opts map[string]any) (*engine.Engine, error) {
					e, err := prevEngine(opts)
					if err != nil {
						return nil, err
					}
					e.Config.ImageID = imageID
					e.Timings = engine.Timings{
						VMPollInterval:   time.Millisecond,
						VMPollTimeout:    time.Second,
						FIPPollInterval:  time.Millisecond,
						FIPRetryInterval: time.Millisecond,
					}
					return e, nil
				}
				t.Cleanup(func() { toolEngine = prevEngine })

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
							return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-fail","state":"creating"}]`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-fail","state":"`+failState+`","availability_zone":{"id":"`+pvZone+`"}}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusCreated, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
							return consentJSON(http.StatusOK, `{"items":[{"id":"f-1","name":"low-1-1","cpu":1,"ram":1024}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+imageID+`","name":"ubuntu-22.04"}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+imageID:
							return consentJSON(http.StatusOK, `{"id":"`+imageID+`","name":"ubuntu-22.04","image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
							return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"SSD"}]}`), nil
						case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
							return consentJSON(http.StatusOK, `{"total":0}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+subnetID+`","name":"subnet_ru.AZ-1","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"},"default_gateway":"10.0.0.1"}],"total":1}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
							return consentJSON(http.StatusOK, `{"items":[{"id":"`+sgID+`","name":"default","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"}}],"total":1}`), nil
						}
					}
					return world(r)
				}

				var fullText string
				switch surf.name {
				case "cli_ru", "cli_en":
					newProcess()
					code, stdout, stderr := runCLI(t, "", "vm", "create", "web-fail", "--image", imageID, "--yes")
					if code != clerrors.ExitGeneral {
						t.Fatalf("CLI %s exit=%d, want %d; stdout=%q stderr=%q", surf.name, code, clerrors.ExitGeneral, stdout, stderr)
					}
					fullText = stdout + "\n" + stderr
				case "cli_json":
					newProcess()
					code, stdout, stderr := runCLI(t, "", "vm", "create", "web-fail", "--image", imageID, "--yes", "--json")
					if code != clerrors.ExitGeneral {
						t.Fatalf("CLI json exit=%d, want %d; stdout=%q stderr=%q", code, clerrors.ExitGeneral, stdout, stderr)
					}
					env, ok := errorEnvelope(stderr)
					if !ok || env.Reason != clerrors.CodeVMProvisionFailed {
						t.Fatalf("CLI json envelope=%+v ok=%v, want reason=%s", env, ok, clerrors.CodeVMProvisionFailed)
					}
					fullText = stdout + "\n" + stderr
				case "mcp":
					srv := newParityServer()
					raw := approvedStdioRaw(t, srv, "provision", map[string]any{"name": "web-fail", "image": imageID, "confirmed": true})
					reply, _ := roDecode(t, raw)
					obj := parseObject(reply.text)
					if !reply.isErr || obj["reason"] != clerrors.CodeVMProvisionFailed {
						t.Fatalf("MCP reply isErr=%v reason=%v, want true/%s: %s", reply.isErr, obj["reason"], clerrors.CodeVMProvisionFailed, reply.text)
					}
					fullText = reply.text
				}

				for _, forbidden := range []string{
					"При удалении ВМ адрес освобождается",
					"тоже привязан и оплачивается",
					"is attached and billed too",
					"deleting the VM releases it",
					"destroy of the VM releases it",
				} {
					if strings.Contains(fullText, forbidden) {
						t.Fatalf("%s/%s used forbidden unconditional/attached wording (%q):\n%s", failState, surf.name, forbidden, fullText)
					}
				}
				if surf.lang == i18n.RU {
					if !strings.Contains(fullText, "привязка к ВМ не подтверждена") || !strings.Contains(fullText, "перепроверит принадлежность") {
						t.Fatalf("%s/%s missing honest RU unconfirmed FIP wording:\n%s", failState, surf.name, fullText)
					}
				} else {
					if !strings.Contains(fullText, "binding to the VM is unconfirmed") || !strings.Contains(fullText, "re-verify ownership") {
						t.Fatalf("%s/%s missing honest EN unconfirmed FIP wording:\n%s", failState, surf.name, fullText)
					}
				}
			})
		}
	}
}

// Pending operation notices emitted by CLI commands after
// an interrupted VM creation or partial provision must use CLI commands
// ("evo vm list", "evo vm create") instead of MCP tool names ("vm_list",
// "provision"), while MCP preserves its tool names; destroy cleanup_pending
// output must never contain double periods ("..").
func TestCLI_PendingOperationNoticeUsesCLICommandsAndNoDoubleDot(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID   = "00000000-0000-4000-8000-00000000e530"
		fipID    = "00000000-0000-4000-8000-00000000f530"
		subnetID = "00000000-0000-4000-8000-00000000a530"
		sgID     = "00000000-0000-4000-8000-00000000b530"
		imageID  = "00000000-0000-4000-8000-00000000c530"
		vmIP     = "203.0.113.230"
	)

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)

			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			dir := w.dir

			prevEngine := toolEngine
			toolEngine = func(opts map[string]any) (*engine.Engine, error) {
				e, err := prevEngine(opts)
				if err != nil {
					return nil, err
				}
				e.Config.ImageID = imageID
				e.Timings = engine.Timings{
					VMPollInterval:      time.Millisecond,
					VMPollTimeout:       time.Second,
					FIPPollInterval:     time.Millisecond,
					FIPRetryInterval:    time.Millisecond,
					DestroyPollInterval: time.Millisecond,
					DestroyPollTimeout:  time.Second,
				}
				return e, nil
			}
			t.Cleanup(func() { toolEngine = prevEngine })

			var mu sync.Mutex
			vmDeleted := false
			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					mu.Lock()
					deleted := vmDeleted
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						if deleted {
							return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
						}
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+vmUUID+`","name":"web-pending","state":"running","availability_zone":{"id":"`+pvZone+`"}}],"total":1}`), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-pending","state":"running"}]`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						if deleted {
							return consentJSON(http.StatusNotFound, `{"message":"not found"}`), nil
						}
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-pending","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[]}`), nil
					case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+vmUUID:
						mu.Lock()
						vmDeleted = true
						mu.Unlock()
						return consentJSON(http.StatusNoContent, ""), nil
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
						return consentJSON(http.StatusCreated, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}],"total":1}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
						return consentJSON(http.StatusOK, `{"id":"`+fipID+`","ip_address":"`+vmIP+`","state":"available"}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
						return consentJSON(http.StatusOK, `{"items":[{"id":"f-1","name":"low-1-1","cpu":1,"ram":1024}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+imageID+`","name":"ubuntu-22.04"}],"total":1}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/"+imageID:
						return consentJSON(http.StatusOK, `{"id":"`+imageID+`","name":"ubuntu-22.04","image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
						return consentJSON(http.StatusOK, `{"items":[{"id":"dt-1","name":"SSD"}]}`), nil
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
						return consentJSON(http.StatusOK, `{"total":0}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+subnetID+`","name":"subnet_ru.AZ-1","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"},"default_gateway":"10.0.0.1"}],"total":1}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+sgID+`","name":"default","availability_zone":{"id":"`+pvZone+`","name":"ru.AZ-1"}}],"total":1}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups/"+sgID:
						return consentJSON(http.StatusOK, `{"id":"`+sgID+`","name":"default","rules":[]}`), nil
					}
				}
				return world(r)
			}

			// 1. Seed an interrupted VM creation intent (as left when a create call
			// gets no cloud answer or returns partial with unknown outcome).
			if _, err := intent.Begin(intent.Dir(dir), intent.Intent{
				Tool:      "provision",
				Name:      "web-pending",
				ProjectID: pvProject,
				Surface:   "cli",
				PID:       42,
				Sent:      true,
				Ended:     true,
			}); err != nil {
				t.Fatal(err)
			}

			// 2. Also produce a partial provision record (FloatingIPUnconfirmed=true).
			newProcess()
			code, _, _ := runCLI(t, "", "vm", "create", "web-partial", "--image", imageID, "--yes", "--json")
			if code != clerrors.ExitAPI {
				t.Fatalf("partial vm create exit=%d, want %d", code, clerrors.ExitAPI)
			}

			// 3. Subsequent CLI commands must show CLI commands ("evo vm list",
			// "evo vm create"), 0 occurrences of MCP names ("vm_list", "provision"),
			// and 0 occurrences of double period "..".
			for _, args := range [][]string{
				{"vm", "list"},
				{"vm", "delete", vmUUID, "--dry-run"},
			} {
				newProcess()
				c, out, errOut := runCLI(t, "", args...)
				if c != 0 {
					t.Fatalf("CLI %v exit=%d stdout=%q stderr=%q", args, c, out, errOut)
				}
				combined := out + "\n" + errOut
				for _, leaked := range []string{`"vm_list"`, `"provision"`} {
					if strings.Contains(combined, leaked) {
						t.Fatalf("CLI %v (%s) leaked MCP tool name %s:\n%s", args, lang, leaked, combined)
					}
				}
				if !strings.Contains(errOut, "evo vm list") || !strings.Contains(errOut, "evo vm create") {
					t.Fatalf("CLI %v (%s) pending warning missing CLI commands (evo vm list / evo vm create):\n%s", args, lang, errOut)
				}
				if strings.Contains(combined, "..") {
					t.Fatalf("CLI %v (%s) contains double period '..':\n%s", args, lang, combined)
				}
			}

			// 4. MCP surface preserves MCP tool names ("vm_list", "provision").
			srv := newParityServer()
			rawMCP := stdioRaw(t, srv, "vm_list", map[string]any{})
			replyMCP, _ := roDecode(t, rawMCP)
			if !strings.Contains(replyMCP.text, "pending_operations") ||
				!strings.Contains(replyMCP.text, "vm_list") ||
				!strings.Contains(replyMCP.text, "provision") {
				t.Fatalf("MCP vm_list (%s) must preserve MCP tool names in pending_operations:\n%s", lang, replyMCP.text)
			}

			// 5. Confirmed CLI vm delete with retained unconfirmed FIP triggers
			// cleanup_pending message must not contain duplicate punctuation ("..").
			newProcess()
			c, out, errOut := runCLI(t, "", "vm", "delete", vmUUID, "--yes")
			if c != 0 {
				t.Fatalf("CLI vm delete --yes (%s) exit=%d stdout=%q stderr=%q", lang, c, out, errOut)
			}
			combined := out + "\n" + errOut
			if strings.Contains(combined, "..") {
				t.Fatalf("CLI vm delete --yes (%s) contains double period '..':\n%s", lang, combined)
			}
		})
	}
}

// When deploy cannot confirm a floating IP binding due to a cause
// (GET error on a running VM with VMIP and FloatingIPID, HTTP 500 on control
// read, or floating IP ID contradiction), CLI RU, CLI EN, CLI --json, and MCP
// must use neutral wording ("could not be confirmed" / "не удалось подтвердить
// привязку", never asserting "was not attached" / "не привязан") while keeping
// API_ERROR (exit 5) and status="partial".
func TestDeploy_NeutralNoPublicIPWordingOnVerificationCause_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID       = "00000000-0000-4000-8000-00000000f604"
		fipUUID      = "00000000-0000-4000-8000-00000000f614"
		otherFIPUUID = "00000000-0000-4000-8000-00000000f624"
		ifaceID      = "00000000-0000-4000-8000-00000000f634"
		vmIP         = "203.0.113.144"
	)

	scenarios := []struct {
		name     string
		getFIP   func() (*http.Response, error)
		putFIP   func() (*http.Response, error)
		recordIP string
		vmHasFIP bool
	}{
		{
			name:     "get_error_running_vm_with_ip_and_fip_id",
			recordIP: vmIP,
			vmHasFIP: true,
			getFIP: func() (*http.Response, error) {
				return consentJSON(http.StatusBadGateway, `{"error":"upstream timeout"}`), nil
			},
		},
		{
			name:     "control_read_http_500",
			recordIP: "",
			vmHasFIP: false,
			getFIP: func() (*http.Response, error) {
				return consentJSON(http.StatusInternalServerError, `{"error":"internal server error"}`), nil
			},
			putFIP: func() (*http.Response, error) {
				return consentJSON(http.StatusInternalServerError, `{"error":"internal server error"}`), nil
			},
		},
		{
			name:     "fip_id_contradiction",
			recordIP: vmIP,
			vmHasFIP: true,
			getFIP: func() (*http.Response, error) {
				return consentJSON(http.StatusOK, `{"id":"`+otherFIPUUID+`","ip_address":"`+vmIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceID+`"}}`), nil
			},
		},
	}

	for _, sc := range scenarios {
		t.Run(sc.name, func(t *testing.T) {
			setupWorld := func(t *testing.T) {
				t.Helper()
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				composePath := filepath.Join(w.dir, "docker-compose.yml")
				if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:           vmUUID,
					VMID:         vmUUID,
					VMName:       "evo-no-public-ip",
					VMIP:         sc.recordIP,
					FloatingIPID: fipUUID,
					ProjectID:    pvProject,
					SSHUser:      "ubuntu",
					Status:       "running",
					ComposeHash:  "old-hash-forcing-redeploy",
					ComposePath:  composePath,
					CreatedAt:    time.Now().Add(-time.Minute),
					UpdatedAt:    time.Now().Add(-time.Minute),
				})
				if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
					t.Fatal(err)
				}

				var getCalls int
				var mu sync.Mutex
				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							ifaceJSON := `{"id":"` + ifaceID + `","primary":true,"state":"created","ip_address":"10.0.0.8"`
							if sc.vmHasFIP {
								ifaceJSON += `,"floating_ip_id":"` + fipUUID + `","floating_ip":{"id":"` + fipUUID + `","ip_address":"` + vmIP + `","state":"in_use"}`
							}
							ifaceJSON += `}`
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-no-public-ip","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[`+ifaceJSON+`]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
							if sc.name == "control_read_http_500" {
								mu.Lock()
								getCalls++
								n := getCalls
								mu.Unlock()
								if n == 1 {
									return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","ip_address":"`+vmIP+`","state":"available"}`), nil
								}
							}
							return sc.getFIP()
						case r.Method == http.MethodPut && r.URL.Path == "/api/v1/floating-ips/"+fipUUID && sc.putFIP != nil:
							return sc.putFIP()
						}
					}
					return world(r)
				}
			}

			forbiddenAll := []string{
				"its public IP was not attached",
				"внешний IP не привязан",
				"has no public IP address",
				"у неё нет внешнего IP-адреса",
			}

			// 1. CLI RU
			t.Run("cli_ru", func(t *testing.T) {
				setupWorld(t)
				t.Setenv("EVO_LANG", i18n.RU)
				i18n.SetLang(i18n.RU)
				newProcess()
				code, out, errOut := runCLI(t, "", "deploy", "--yes")
				if code != clerrors.ExitAPI {
					t.Fatalf("CLI RU exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAPI, out, errOut)
				}
				combined := out + "\n" + errOut
				for _, bad := range forbiddenAll {
					if strings.Contains(combined, bad) {
						t.Fatalf("CLI RU asserted unattached IP (%q):\n%s", bad, combined)
					}
				}
				for _, want := range []string{"не удалось подтвердить привязку внешнего IP", "evo vm get " + vmUUID, "evo vpc fips", fipUUID, "только если подходящего внешнего адреса действительно нет"} {
					if !strings.Contains(combined, want) {
						t.Errorf("CLI RU missing %q:\n%s", want, combined)
					}
				}
			})

			// 2. CLI EN
			t.Run("cli_en", func(t *testing.T) {
				setupWorld(t)
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				newProcess()
				code, out, errOut := runCLI(t, "", "deploy", "--yes")
				if code != clerrors.ExitAPI {
					t.Fatalf("CLI EN exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAPI, out, errOut)
				}
				combined := out + "\n" + errOut
				for _, bad := range forbiddenAll {
					if strings.Contains(combined, bad) {
						t.Fatalf("CLI EN asserted unattached IP (%q):\n%s", bad, combined)
					}
				}
				for _, want := range []string{"public IP attachment could not be confirmed", "evo vm get " + vmUUID, "evo vpc fips", fipUUID, "only if no suitable public IP is actually attached"} {
					if !strings.Contains(combined, want) {
						t.Errorf("CLI EN missing %q:\n%s", want, combined)
					}
				}
			})

			// 3. CLI --json
			t.Run("cli_json", func(t *testing.T) {
				setupWorld(t)
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				newProcess()
				code, out, errOut := runCLI(t, "", "deploy", "--yes", "--json")
				if code != clerrors.ExitAPI || out != "" {
					t.Fatalf("CLI --json exit=%d, want %d with empty stdout\nstdout=%q\nstderr=%q", code, clerrors.ExitAPI, out, errOut)
				}
				for _, bad := range forbiddenAll {
					if strings.Contains(errOut, bad) {
						t.Fatalf("CLI --json asserted unattached IP (%q):\n%s", bad, errOut)
					}
				}
				env, ok := errorEnvelope(errOut)
				if !ok || env.Reason != clerrors.CodeAPIError || env.Details["status"] != "partial" {
					t.Fatalf("CLI --json envelope = %+v ok=%v, want API_ERROR + status=partial\nstderr=%s", env, ok, errOut)
				}
				if !strings.Contains(env.Message, "public IP attachment could not be confirmed") {
					t.Errorf("CLI --json message not neutral: %q", env.Message)
				}
				if !strings.Contains(env.Hint, "only if no suitable public IP is actually attached") {
					t.Errorf("CLI --json hint not neutral: %q", env.Hint)
				}
			})

			// 4. MCP
			t.Run("mcp", func(t *testing.T) {
				setupWorld(t)
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				srv := newParityServer()
				raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if tok, _ := got["preview_token"].(string); got["status"] == "confirmation_required" && tok != "" {
					raw = stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": tok})
					reply, _ = roDecode(t, raw)
					got = parseObject(reply.text)
				}
				if !reply.isErr {
					t.Fatalf("MCP deploy expected isErr=true, got: %s", reply.text)
				}
				for _, bad := range forbiddenAll {
					if strings.Contains(reply.text, bad) {
						t.Fatalf("MCP asserted unattached IP (%q):\n%s", bad, reply.text)
					}
				}
				if got["reason"] != clerrors.CodeAPIError || got["status"] != "partial" {
					t.Fatalf("MCP deploy = %v, want API_ERROR + status=partial", got)
				}
				errText, _ := got["error"].(string)
				hintText, _ := got["hint"].(string)
				if !strings.Contains(errText, "public IP attachment could not be confirmed") {
					t.Errorf("MCP error not neutral: %q", errText)
				}
				for _, want := range []string{"vm_get", "list_floating_ips", fipUUID, "only if no suitable public IP is actually attached"} {
					if !strings.Contains(hintText, want) {
						t.Errorf("MCP hint missing %q: %q", want, hintText)
					}
				}
			})
		})
	}
}
