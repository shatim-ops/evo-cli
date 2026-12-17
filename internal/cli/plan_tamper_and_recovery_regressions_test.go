// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

type tamperOnPromptReader struct {
	once   sync.Once
	tamper func()
	reply  *strings.Reader
}

func (r *tamperOnPromptReader) Read(p []byte) (int, error) {
	r.once.Do(r.tamper)
	return r.reply.Read(p)
}

func TestDeployApply_TamperedPlanAfterPreviewRejectedAcrossSurfaces(t *testing.T) {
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

	mutations := []struct {
		name   string
		mutate func(p *deployplan.Plan)
	}{
		{
			name: "disk_size_gb",
			mutate: func(p *deployplan.Plan) {
				p.VM.Disk.SizeGB = 500
			},
		},
		{
			name: "project_id",
			mutate: func(p *deployplan.Plan) {
				p.ProjectID = "00000000-0000-4000-8000-000000009999"
			},
		},
		{
			name: "vm_name",
			mutate: func(p *deployplan.Plan) {
				p.VM.Name = "web-tampered"
			},
		},
		{
			name: "subnet_id",
			mutate: func(p *deployplan.Plan) {
				p.Network.SubnetID = "00000000-0000-4000-8000-00000000c999"
			},
		},
	}

	surfaces := []string{"cli_interactive", "cli_two_processes", "mcp_same_session", "mcp_after_restart"}

	for _, mut := range mutations {
		for _, surf := range surfaces {
			t.Run(mut.name+"/"+surf, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)

				const planID = "plan-1234567890ab"
				orig := saveTestDeployPlan(t, w.dir, planID, time.Now().Add(time.Hour))

				var postVMs, postFIPs atomic.Int32
				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms":
							postVMs.Add(1)
							return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000d901","name":"web-tampered","state":"running"}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							postFIPs.Add(1)
							return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000f901","ip_address":"203.0.113.90","state":"available"}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						}
					}
					return world(r)
				}

				tamperPlan := func() {
					mutated := *orig
					mut.mutate(&mutated)
					if err := deployplan.Save(w.dir, &mutated); err != nil {
						t.Errorf("save tampered plan: %v", err)
					}
				}

				switch surf {
				case "cli_interactive":
					oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
					t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
					confirm.StdinIsTTY = func() bool { return true }
					confirm.Stdin = &tamperOnPromptReader{
						tamper: tamperPlan,
						reply:  strings.NewReader("y\n"),
					}
					newProcess()
					code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID)
					if code != clerrors.ExitConfirmationRequired {
						t.Fatalf("interactive CLI deploy apply want exit %d, got exit=%d stdout=%q stderr=%q", clerrors.ExitConfirmationRequired, code, stdout, stderr)
					}

				case "cli_two_processes":
					newProcess()
					code1, stdout1, stderr1 := runCLI(t, "", "deploy", "apply", planID, "--dry-run", "--json")
					if code1 != 0 {
						t.Fatalf("process 1 preview failed: exit=%d stdout=%q stderr=%q", code1, stdout1, stderr1)
					}
					tamperPlan()
					newProcess()
					code2, stdout2, stderr2 := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
					if code2 != clerrors.ExitConfirmationRequired || stdout2 != "" {
						t.Fatalf("process 2 CLI deploy apply --yes want exit %d with empty stdout, got exit=%d stdout=%q stderr=%q", clerrors.ExitConfirmationRequired, code2, stdout2, stderr2)
					}
					env, ok := errorEnvelope(stderr2)
					if !ok || env.Reason != clerrors.CodeConfirmationRequired || env.Details["status"] != "confirmation_required" || env.Details["plan_changed_since_preview"] != true {
						t.Fatalf("process 2 envelope = %+v (ok=%v), want CONFIRMATION_REQUIRED with updated preview (stderr=%q)", env, ok, stderr2)
					}

				case "mcp_same_session":
					srv := parityServers(t).stdio
					rawPrev := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
					prevReply, _ := roDecode(t, rawPrev)
					prevObj := parseObject(prevReply.text)
					if !prevReply.isErr || prevObj["status"] != "confirmation_required" {
						t.Fatalf("MCP preview want confirmation_required, got isErr=%v %s", prevReply.isErr, prevReply.text)
					}
					tamperPlan()
					rawConf := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
					confReply, _ := roDecode(t, rawConf)
					confObj := parseObject(confReply.text)
					if !confReply.isErr || confObj["status"] != "confirmation_required" || confObj["plan_changed_since_preview"] != true {
						t.Fatalf("MCP confirm after tamper want confirmation_required with plan_changed_since_preview=true, got isErr=%v %s", confReply.isErr, confReply.text)
					}

				case "mcp_after_restart":
					srv1 := parityServers(t).stdio
					rawPrev := stdioRaw(t, srv1, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
					prevReply, _ := roDecode(t, rawPrev)
					prevObj := parseObject(prevReply.text)
					if !prevReply.isErr || prevObj["status"] != "confirmation_required" {
						t.Fatalf("MCP server 1 preview want confirmation_required, got isErr=%v %s", prevReply.isErr, prevReply.text)
					}
					tamperPlan()
					srv2 := parityServers(t).stdio
					rawConf := stdioRaw(t, srv2, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
					confReply, _ := roDecode(t, rawConf)
					confObj := parseObject(confReply.text)
					if !confReply.isErr || confObj["status"] != "confirmation_required" || confObj["plan_changed_since_preview"] != true {
						t.Fatalf("MCP server 2 confirm after restart+tamper want confirmation_required with plan_changed_since_preview=true, got isErr=%v %s", confReply.isErr, confReply.text)
					}
				}

				if postVMs.Load() != 0 || postFIPs.Load() != 0 {
					t.Fatalf("%s/%s: expected 0 POST VM and 0 POST FIP, got vm=%d fip=%d", mut.name, surf, postVMs.Load(), postFIPs.Load())
				}
			})
		}
	}
}

func TestVerify_AfterMCPDeployIPMismatch_ZeroProbeAcrossPreviewTokens(t *testing.T) {
	const (
		vmUUID    = "00000000-0000-4000-8000-00000000e701"
		fipUUID   = "00000000-0000-4000-8000-00000000f701"
		ifaceUUID = "00000000-0000-4000-8000-00000000a701"
		staleIP   = "127.0.0.1"
		cloudIP   = "203.0.113.177"
	)

	for _, tc := range []struct {
		name               string
		tokenMode          string // "missing", "invalid", "valid"
		expectStateCleared bool
	}{
		{"missing_preview_token", "missing", false},
		{"invalid_preview_token", "invalid", false},
		{"valid_preview_token", "valid", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ln, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("listen loopback: %v", err)
			}
			defer ln.Close()
			var dialed atomic.Int32
			go func() {
				for {
					c, aerr := ln.Accept()
					if aerr != nil {
						return
					}
					dialed.Add(1)
					_ = c.Close()
				}
			}()
			port := ln.Addr().(*net.TCPAddr).Port

			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)

			composeFile := w.dir + "/docker-compose.yml"
			writeFile(t, composeFile, "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \""+strconv.Itoa(port)+":80\"\n")

			var mu sync.Mutex
			currentCloudIP := cloudIP
			if tc.tokenMode == "valid" {
				currentCloudIP = staleIP
			}

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token" {
					return consentJSON(http.StatusOK, `{"access_token":"test-token","expires_in":3600}`), nil
				}
				if r.URL.Host == "compute.api.cloud.ru" {
					mu.Lock()
					ip := currentCloudIP
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceUUID+`","name":"eth0","primary":true,"state":"created","ip_address":"10.0.0.11","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+ip+`","state":"in_use"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
						return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","name":"fip-web","ip_address":"`+ip+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceUUID+`"}}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups/sg-1/rules":
						return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0}`), nil
					}
				}
				return world(r)
			}

			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmUUID,
				VMID:                  vmUUID,
				VMName:                "evo-app",
				VMIP:                  staleIP,
				FloatingIPID:          fipUUID,
				ProjectID:             pvProject,
				SecurityGroupID:       "sg-1",
				SSHUser:               "user1",
				SSHHostKeyFingerprint: "SHA256:known",
				Status:                "running",
				ComposePath:           composeFile,
				ExposedPorts:          []int{port},
				CreatedAt:             now,
				UpdatedAt:             now,
			})
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			srv := parityServers(t).stdio
			deployArgs := map[string]any{"force": true, "confirmed": true}
			switch tc.tokenMode {
			case "invalid":
				deployArgs["preview_token"] = "deadbeefdeadbeefdeadbeefdeadbeef"
			case "valid":
				prevRaw := stdioRaw(t, srv, "deploy", map[string]any{"force": true, "confirmed": false})
				prevReply, _ := roDecode(t, prevRaw)
				prevObj := parseObject(prevReply.text)
				tok, _ := prevObj["preview_token"].(string)
				if prevObj["status"] != "confirmation_required" || tok == "" {
					t.Fatalf("deploy preview want preview_token, got isErr=%v %s", prevReply.isErr, prevReply.text)
				}
				deployArgs["preview_token"] = tok
				mu.Lock()
				currentCloudIP = cloudIP
				mu.Unlock()
			}

			depRaw := stdioRaw(t, srv, "deploy", deployArgs)
			depReply, _ := roDecode(t, depRaw)
			depObj := parseObject(depReply.text)
			if !depReply.isErr || depObj["reason"] != clerrors.CodeAPIError {
				t.Fatalf("MCP deploy(force=true, token=%s) want API_ERROR, got isErr=%v %s", tc.tokenMode, depReply.isErr, depReply.text)
			}

			sfAfterDeploy, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			recAfterDeploy := sfAfterDeploy.FindDeployment(vmUUID)
			if recAfterDeploy == nil {
				t.Fatal("deployment record missing after deploy")
			}
			if tc.expectStateCleared {
				if recAfterDeploy.VMIP != "" || recAfterDeploy.ExpectedVMIP != staleIP || !recAfterDeploy.FloatingIPUnconfirmed {
					t.Fatalf("state after confirmed mismatch = %+v, want VMIP=\"\" ExpectedVMIP=%q FloatingIPUnconfirmed=true", recAfterDeploy, staleIP)
				}
			} else {
				if recAfterDeploy.VMIP != staleIP || recAfterDeploy.FloatingIPUnconfirmed {
					t.Fatalf("unconfirmed MCP deploy mutated state: %+v", recAfterDeploy)
				}
			}

			// Direct engine.Verify check with a Probe counter.
			eng, err := toolEngine(map[string]any{})
			if err != nil {
				t.Fatalf("toolEngine: %v", err)
			}
			var probeCalls atomic.Int32
			eng.Probe = func(context.Context, string, []int, time.Duration) []verify.ProbeResult {
				probeCalls.Add(1)
				return nil
			}
			verr := eng.Verify(context.Background())
			if verr == nil || clerrors.Reason(verr) != clerrors.CodeAPIError {
				t.Fatalf("eng.Verify err = %v, want API_ERROR", verr)
			}
			if probeCalls.Load() != 0 {
				t.Fatalf("eng.Verify called Probe %d times, want 0", probeCalls.Load())
			}

			// End-to-end CLI `evo verify --json` check against live loopback listener.
			newProcess()
			code, stdout, stderr := runCLI(t, "", "verify", "--json")
			if code != clerrors.ExitAPI || stdout != "" {
				t.Fatalf("CLI verify --json want API_ERROR (exit %d), got exit=%d stdout=%q stderr=%q", clerrors.ExitAPI, code, stdout, stderr)
			}
			env, ok := errorEnvelope(stderr)
			if !ok || env.Reason != clerrors.CodeAPIError {
				t.Fatalf("CLI verify envelope = %+v (ok=%v), want API_ERROR", env, ok)
			}
			if dialed.Load() != 0 {
				t.Fatalf("CLI verify dialed stale IP %d times, want 0", dialed.Load())
			}
		})
	}
}

func TestProvision_WaitFalseRetriesPreserveExpectedVMIPAndRejectMismatch(t *testing.T) {
	const (
		vmUUID    = "00000000-0000-4000-8000-00000000e801"
		fipUUID   = "00000000-0000-4000-8000-00000000f801"
		ifaceUUID = "00000000-0000-4000-8000-00000000a801"
		vmName    = "web-prov"
		wantIP    = "203.0.113.177"
		wrongIP   = "203.0.113.176"
	)

	for _, surface := range []string{"mcp", "cli"} {
		t.Run(surface, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			unwrapJSONWorldCloud(t)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)

			var mu sync.Mutex
			vmState := "creating"
			var postVMs atomic.Int32

			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token" {
					return consentJSON(http.StatusOK, `{"access_token":"test-token","expires_in":3600}`), nil
				}
				if r.URL.Host == "compute.api.cloud.ru" {
					mu.Lock()
					st := vmState
					mu.Unlock()
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1/vms":
						postVMs.Add(1)
						return consentJSON(http.StatusInternalServerError, `{"error":"must not create duplicate VM"}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"`+vmName+`","state":"`+st+`","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceUUID+`","name":"eth0","primary":true,"state":"created","ip_address":"10.0.0.12","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+wrongIP+`","state":"in_use"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
						return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","name":"fip-`+vmName+`","ip_address":"`+wrongIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceUUID+`"}}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
						return consentJSON(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}],"total":1,"offset":0}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/flavors":
						return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000f0","name":"low-1-1","cpu":1,"ram":1,"availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
						return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images/00000000-0000-0000-0000-0000000000c3":
						return consentJSON(http.StatusOK, `{"id":"00000000-0000-0000-0000-0000000000c3","name":"ubuntu-24.04","display_name":"Ubuntu 24.04","state":"active","availability_zones":[{"id":"`+pvZone+`"}],"image_metadata":[{"name":"name","required":true},{"name":"public_key","required":true}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/subnets":
						return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000c2","name":"default","availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups":
						return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000c1","name":"default","is_default":true,"availability_zone":{"id":"`+pvZone+`"}}],"total":1,"offset":0}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups/00000000-0000-0000-0000-0000000000c1/rules":
						return consentJSON(http.StatusOK, `{"items":[],"total":0,"offset":0}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
						return consentJSON(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000d1","name":"SSD","availability_zones":[{"id":"`+pvZone+`"}]}],"total":1,"offset":0}`), nil
					case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/price-calculation"):
						return consentJSON(http.StatusOK, `{"price_per_month":100,"currency":"RUB"}`), nil
					}
				}
				return world(r)
			}

			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmUUID,
				VMID:                  vmUUID,
				VMName:                vmName,
				VMIP:                  "",
				ExpectedVMIP:          wantIP,
				FloatingIPID:          fipUUID,
				FloatingIPUnconfirmed: true,
				ProjectID:             pvProject,
				Region:                pvZone,
				Source:                state.SourceProvision,
				SSHUser:               "user1",
				Status:                "creating",
				CreatedAt:             now,
				UpdatedAt:             now,
			})
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			srv := parityServers(t).stdio

			// 3 consecutive confirmed wait=false retries must preserve ExpectedVMIP and FloatingIPUnconfirmed.
			for attempt := 1; attempt <= 3; attempt++ {
				if surface == "mcp" {
					raw := stdioRaw(t, srv, "provision", map[string]any{
						"name":      vmName,
						"vm_id":     vmUUID,
						"region":    pvZone,
						"wait":      false,
						"confirmed": true,
					})
					reply, _ := roDecode(t, raw)
					got := parseObject(reply.text)
					if reply.isErr || got["status"] != "creating" {
						t.Fatalf("MCP retry #%d want status=creating, got isErr=%v %s", attempt, reply.isErr, reply.text)
					}
				} else {
					newProcess()
					code, stdout, stderr := runCLI(t, "", "vm", "create", vmName, "--vm-id", vmUUID, "--region", pvZone, "--wait=false", "--yes", "--json")
					if code != 0 {
						t.Fatalf("CLI retry #%d failed: exit=%d stdout=%q stderr=%q", attempt, code, stdout, stderr)
					}
					got := parseObject(stdout)
					if got["status"] != "creating" {
						t.Fatalf("CLI retry #%d want status=creating, got %s", attempt, stdout)
					}
				}

				sfMid, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				rec := sfMid.FindDeployment(vmUUID)
				if rec == nil || rec.VMIP != "" || rec.ExpectedVMIP != wantIP || !rec.FloatingIPUnconfirmed {
					t.Fatalf("%s retry #%d lost ExpectedVMIP: rec=%+v, want VMIP=\"\" ExpectedVMIP=%q FloatingIPUnconfirmed=true", surface, attempt, rec, wantIP)
				}
			}

			// Transition VM to active with mismatched FIP IP; final completion must fail with API_ERROR.
			mu.Lock()
			vmState = "running"
			mu.Unlock()

			if surface == "mcp" {
				raw := stdioRaw(t, srv, "provision", map[string]any{
					"name":      vmName,
					"vm_id":     vmUUID,
					"region":    pvZone,
					"confirmed": true,
				})
				reply, _ := roDecode(t, raw)
				got := parseObject(reply.text)
				if !reply.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] == "ok" {
					t.Fatalf("MCP completion with mismatched IP want API_ERROR (not ok), got isErr=%v %s", reply.isErr, reply.text)
				}
			} else {
				newProcess()
				code, stdout, stderr := runCLI(t, "", "vm", "create", vmName, "--vm-id", vmUUID, "--region", pvZone, "--yes", "--json")
				if code != clerrors.ExitAPI || stdout != "" {
					t.Fatalf("CLI completion with mismatched IP want exit %d, got exit=%d stdout=%q stderr=%q", clerrors.ExitAPI, code, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeAPIError {
					t.Fatalf("CLI completion envelope = %+v (ok=%v), want API_ERROR", env, ok)
				}
			}

			sfFinal, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			recFinal := sfFinal.FindDeployment(vmUUID)
			if recFinal == nil || recFinal.VMIP != "" || recFinal.ExpectedVMIP != wantIP || !recFinal.FloatingIPUnconfirmed {
				t.Fatalf("%s final state = %+v, want VMIP=\"\" ExpectedVMIP=%q FloatingIPUnconfirmed=true", surface, recFinal, wantIP)
			}
			if postVMs.Load() != 0 {
				t.Fatalf("expected 0 POST /vms during continuation, got %d", postVMs.Load())
			}
		})
	}
}
