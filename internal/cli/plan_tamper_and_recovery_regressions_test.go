// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

func isCreateVMRequest(r *http.Request) bool {
	return r.Method == http.MethodPost && (r.URL.Path == "/api/v1/vms" || r.URL.Path == "/api/v1.1/vms")
}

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
						case isCreateVMRequest(r):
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
					srv := newParityServer()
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
					srv1 := newParityServer()
					rawPrev := stdioRaw(t, srv1, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
					prevReply, _ := roDecode(t, rawPrev)
					prevObj := parseObject(prevReply.text)
					if !prevReply.isErr || prevObj["status"] != "confirmation_required" {
						t.Fatalf("MCP server 1 preview want confirmation_required, got isErr=%v %s", prevReply.isErr, prevReply.text)
					}
					tamperPlan()
					srv2 := newParityServer()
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

	t.Run("create_vm_counter_positive_control", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)

		var postVMs atomic.Int32
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" && isCreateVMRequest(r) {
				postVMs.Add(1)
				return consentJSON(http.StatusOK, `[{"id":"00000000-0000-4000-8000-00000000d900","name":"web-control","state":"running"}]`), nil
			}
			return world(r)
		}

		eng, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatalf("toolEngine: %v", err)
		}
		eng.Cloud.SetToken("test-token")
		vm, err := eng.Cloud.CreateVM(context.Background(), provision.CreateVMRequest{
			ProjectID: pvProject,
			Name:      "web-control",
		})
		if err != nil || vm == nil || vm.ID != "00000000-0000-4000-8000-00000000d900" {
			t.Fatalf("CreateVM positive control = (%+v, %v), want created VM", vm, err)
		}
		if postVMs.Load() != 1 {
			t.Fatalf("CreateVM counter = %d, want 1", postVMs.Load())
		}
	})
}

// A successful Dial can return before the server has run Accept.
func verifyLoopback(t *testing.T) (port int, check func(wantProbe bool)) {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	accepted, serveDone := make(chan struct{}), make(chan struct{})
	dialed := 0
	go func() {
		defer close(serveDone)
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			dialed++
			if dialed == 1 {
				close(accepted)
			}
			_ = c.Close()
		}
	}()
	stop := sync.OnceFunc(func() {
		_ = ln.Close()
		<-serveDone
	})
	t.Cleanup(stop)
	return ln.Addr().(*net.TCPAddr).Port, func(wantProbe bool) {
		t.Helper()
		if wantProbe {
			select {
			case <-accepted:
			case <-time.After(2 * time.Second):
				t.Error("timed out waiting for the loopback probe")
			}
		}
		stop()
		if (dialed > 0) != wantProbe {
			t.Errorf("loopback connections = %d, want probe = %t", dialed, wantProbe)
		}
	}
}

func TestVerify_LocalRecordFloatingIP(t *testing.T) {
	const (
		vmID = "00000000-0000-4000-8000-00000000e701"
		fip  = `"floating_ip_id":"00000000-0000-4000-8000-00000000f701"`
	)
	for _, mode := range []string{"credentials", "no_credentials"} {
		for _, tc := range []struct {
			name, fields string
			local        bool
		}{
			{"missing_vm_id", fip, false},
			{"empty_vm_id", fip + `,"vm_id":""`, false},
			{"blank_vm_id", fip + `,"vm_id":"  "`, false},
			{"invalid_vm_id", fip + `,"vm_id":"invalid"`, false},
			{"padded_vm_id", fip + `,"vm_id":" ` + vmID + ` "`, false},
			{"blank_fip_id", `"floating_ip_id":"  ","vm_id":"` + vmID + `"`, false},
			{"unconfirmed_only", `"floating_ip_unconfirmed":true`, false},
			{"local", `"floating_ip_unconfirmed":false`, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				port, checkTCP := verifyLoopback(t)
				w, _ := withJSONWorld(t)
				if mode == "no_credentials" {
					t.Setenv("CLOUDRU_KEY_ID", "")
					t.Setenv("CLOUDRU_SECRET", "")
				}
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host != net.JoinHostPort("127.0.0.1", strconv.Itoa(port)) {
						t.Errorf("unexpected cloud request: %s %s", r.Method, r.URL.Path)
					}
					return consentJSON(http.StatusOK, `{}`), nil
				}
				path := state.DefaultPath(w.dir)
				before := []byte(`{"version":1,"deployments":[{"id":"` + vmID + `","status":"running","vm_ip":"127.0.0.1","exposed_ports":[` + strconv.Itoa(port) + `],` + tc.fields + `}]}`)
				if err := config.WriteFilePrivate(path, before); err != nil {
					t.Fatal(err)
				}
				newProcess()
				code, stdout, stderr := runCLI(t, "", "verify", "--json")
				checkTCP(tc.local)
				if tc.local {
					if code != 0 || stderr != "" {
						t.Errorf("local verify: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
					}
				} else if env, ok := errorEnvelope(stderr); !ok || env.Reason != clerrors.CodeAPIError || code != clerrors.ExitAPI || stdout != "" {
					t.Errorf("verify: exit=%d stdout=%q stderr=%q, want API_ERROR", code, stdout, stderr)
				}
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
					t.Errorf("state.json changed or unreadable: %v", err)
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

	tokenCases := []struct {
		name               string
		tokenMode          string // "missing", "invalid", "valid"
		expectStateCleared bool
	}{
		{"missing_preview_token", "missing", false},
		{"invalid_preview_token", "invalid", false},
		{"valid_preview_token", "valid", true},
	}

	verifyFaults := []string{
		"ip_mismatch",
		"compute_503",
		"compute_timeout",
		"compute_404",
		"vm_card_empty_object",
		"vm_card_null",
		"vm_card_missing_id",
		"vm_card_missing_interfaces",
		"vm_card_empty_interfaces",
		"fip_503",
		"fip_timeout",
		"fip_404",
		"token_503",
		"no_credentials",
	}

	for _, tc := range tokenCases {
		for _, fault := range verifyFaults {
			t.Run(tc.name+"/"+fault, func(t *testing.T) {
				port, checkTCP := verifyLoopback(t)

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
				activeFault := ""
				var iamPosts, vmReads, fipReads atomic.Int32

				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					ip := currentCloudIP
					vf := activeFault
					mu.Unlock()

					if r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token" {
						if vf == "token_503" {
							iamPosts.Add(1)
							return consentJSON(http.StatusServiceUnavailable, `{"message":"iam unavailable"}`), nil
						}
						return consentJSON(http.StatusOK, `{"access_token":"test-token","expires_in":3600}`), nil
					}
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
							vmReads.Add(1)
							switch vf {
							case "compute_503":
								return consentJSON(http.StatusServiceUnavailable, `{"message":"compute unavailable"}`), nil
							case "compute_timeout":
								return nil, context.DeadlineExceeded
							case "compute_404":
								return consentJSON(http.StatusNotFound, `{"message":"vm not found"}`), nil
							case "vm_card_empty_object":
								return consentJSON(http.StatusOK, `{}`), nil
							case "vm_card_null":
								return consentJSON(http.StatusOK, `null`), nil
							case "vm_card_missing_id":
								return consentJSON(http.StatusOK, `{"name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceUUID+`","name":"eth0","primary":true,"state":"created","ip_address":"10.0.0.11","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+staleIP+`","state":"in_use"}}]}`), nil
							case "vm_card_missing_interfaces":
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"}}`), nil
							case "vm_card_empty_interfaces":
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[]}`), nil
							case "fip_503", "fip_timeout", "fip_404":
								// Return matching IP on VM card so the FIP read itself is exercised.
								return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceUUID+`","name":"eth0","primary":true,"state":"created","ip_address":"10.0.0.11","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+staleIP+`","state":"in_use"}}]}`), nil
							}
							return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceUUID+`","name":"eth0","primary":true,"state":"created","ip_address":"10.0.0.11","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+ip+`","state":"in_use"}}]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
							fipReads.Add(1)
							switch vf {
							case "vm_card_empty_object", "vm_card_null", "vm_card_missing_id", "vm_card_missing_interfaces", "vm_card_empty_interfaces":
								// Return matching IP on FIP so only the VM card validation can reject verify.
								return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","name":"fip-web","ip_address":"`+staleIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceUUID+`"}}`), nil
							case "fip_503":
								return consentJSON(http.StatusServiceUnavailable, `{"message":"fip unavailable"}`), nil
							case "fip_timeout":
								return nil, context.DeadlineExceeded
							case "fip_404":
								return consentJSON(http.StatusNotFound, `{"message":"floating ip not found"}`), nil
							}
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
				statePath := state.DefaultPath(w.dir)
				if err := state.Write(statePath, sf); err != nil {
					t.Fatal(err)
				}

				srv := newParityServer()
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

				sfAfterDeploy, err := state.Read(statePath)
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

				stateBeforeVerify, err := os.ReadFile(statePath)
				if err != nil {
					t.Fatalf("read state before verify: %v", err)
				}

				// Activate the verify-time fault mode.
				mu.Lock()
				activeFault = fault
				mu.Unlock()
				if fault == "token_503" {
					// Rotate key ID so any cached token from deploy cannot be reused.
					t.Setenv("CLOUDRU_KEY_ID", "11111111111111111111111111111111")
				} else if fault == "no_credentials" {
					t.Setenv("CLOUDRU_KEY_ID", "")
					t.Setenv("CLOUDRU_SECRET", "")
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
					t.Fatalf("eng.Verify(%s/%s) err = %v, want API_ERROR", tc.name, fault, verr)
				}
				if probeCalls.Load() != 0 {
					t.Fatalf("eng.Verify(%s/%s) called Probe %d times, want 0", tc.name, fault, probeCalls.Load())
				}

				// End-to-end CLI `evo verify --json` check against live loopback listener.
				newProcess()
				vmReads.Store(0)
				fipReads.Store(0)
				execute := run
				if fault == "token_503" {
					// IAM has its own retry timers. Keep the process signal
					// handler outside the virtual clock.
					execute = func(args []string) (exit int) {
						synctest.Test(t, func(t *testing.T) { exit = runContext(t.Context(), args) })
						return exit
					}
				}
				code, stdout, stderr := runCLIWith(t, execute, "", "verify", "--json")
				if code != clerrors.ExitAPI || stdout != "" {
					t.Fatalf("CLI verify --json (%s/%s) want API_ERROR (exit %d), got exit=%d stdout=%q stderr=%q", tc.name, fault, clerrors.ExitAPI, code, stdout, stderr)
				}
				env, ok := errorEnvelope(stderr)
				if !ok || env.Reason != clerrors.CodeAPIError {
					t.Fatalf("CLI verify envelope (%s/%s) = %+v (ok=%v), want API_ERROR", tc.name, fault, env, ok)
				}
				checkTCP(false)
				// The power-state and binding checks each read the VM.
				const attempts = 1 + httpretry.MaxRetries
				wantVM, wantFIP, wantIAM := int32(2), int32(0), int32(0)
				switch fault {
				case "vm_card_empty_object", "vm_card_null", "vm_card_missing_id":
					// The power-state read must stop verification before the binding check.
					wantVM = 1
				case "compute_503", "compute_timeout":
					wantVM = 2 * attempts
				case "fip_503", "fip_timeout":
					wantFIP = attempts
				case "fip_404":
					wantFIP = 1
				case "token_503":
					wantVM, wantIAM = 0, 2*3
				case "no_credentials":
					wantVM = 0
				}
				if vmReads.Load() != wantVM || fipReads.Load() != wantFIP || iamPosts.Load() != wantIAM {
					t.Errorf("VM/FIP reads and failed token requests = %d/%d/%d, want %d/%d/%d", vmReads.Load(), fipReads.Load(), iamPosts.Load(), wantVM, wantFIP, wantIAM)
				}

				// Verify must never mutate state.json (byte-for-byte identical).
				stateAfterVerify, err := os.ReadFile(statePath)
				if err != nil {
					t.Fatalf("read state after verify: %v", err)
				}
				if !bytes.Equal(stateBeforeVerify, stateAfterVerify) {
					t.Fatalf("state.json mutated during verify (%s/%s):\nbefore=%s\nafter=%s", tc.name, fault, stateBeforeVerify, stateAfterVerify)
				}
			})
		}
	}

	t.Run("positive_complete_vm_card_probes_once", func(t *testing.T) {
		port, checkTCP := verifyLoopback(t)

		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		t.Setenv("EVO_LANG", i18n.EN)
		i18n.SetLang(i18n.EN)

		composeFile := w.dir + "/docker-compose.yml"
		writeFile(t, composeFile, "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \""+strconv.Itoa(port)+":80\"\n")

		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == net.JoinHostPort(staleIP, strconv.Itoa(port)) {
				return consentJSON(http.StatusOK, `{"status":"ok"}`), nil
			}
			if r.URL.Host == "iam.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/auth/token" {
				return consentJSON(http.StatusOK, `{"access_token":"test-token","expires_in":3600}`), nil
			}
			if r.URL.Host == "compute.api.cloud.ru" {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
					return consentJSON(http.StatusOK, `{"id":"`+strings.ToUpper(vmUUID)+`","name":"evo-app","state":"running","availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceUUID+`","name":"eth0","primary":true,"state":"created","ip_address":"10.0.0.11","floating_ip_id":"`+fipUUID+`","floating_ip":{"id":"`+fipUUID+`","ip_address":"`+staleIP+`","state":"in_use"}}]}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipUUID:
					return consentJSON(http.StatusOK, `{"id":"`+fipUUID+`","name":"fip-web","ip_address":"`+staleIP+`","state":"in_use","vm":{"id":"`+vmUUID+`"},"interface":{"id":"`+ifaceUUID+`"}}`), nil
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
		statePath := state.DefaultPath(w.dir)
		if err := state.Write(statePath, sf); err != nil {
			t.Fatal(err)
		}
		stateBeforeVerify, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatalf("read state before verify: %v", err)
		}

		eng, err := toolEngine(map[string]any{})
		if err != nil {
			t.Fatalf("toolEngine: %v", err)
		}
		var probeCalls atomic.Int32
		eng.Probe = func(_ context.Context, _ string, ports []int, _ time.Duration) []verify.ProbeResult {
			probeCalls.Add(1)
			res := make([]verify.ProbeResult, len(ports))
			for i, p := range ports {
				res[i] = verify.ProbeResult{Port: p, Healthy: true, Protocol: "tcp"}
			}
			return res
		}
		if verr := eng.Verify(context.Background()); verr != nil {
			t.Fatalf("eng.Verify positive control err = %v, want nil", verr)
		}
		if probeCalls.Load() != 1 {
			t.Fatalf("eng.Verify positive control Probe calls = %d, want 1", probeCalls.Load())
		}

		newProcess()
		code, stdout, stderr := runCLI(t, "", "verify", "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("CLI verify --json positive control want exit 0, got exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		checkTCP(true)

		stateAfterVerify, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatalf("read state after verify: %v", err)
		}
		if !bytes.Equal(stateBeforeVerify, stateAfterVerify) {
			t.Fatalf("state.json mutated during positive verify:\nbefore=%s\nafter=%s", stateBeforeVerify, stateAfterVerify)
		}
	})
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
			// Give the VM poll time to observe the mismatched IP even if
			// the runner pauses between ticks. Keep the fast poll interval.
			base := toolEngine
			toolEngine = func(opts map[string]any) (*engine.Engine, error) {
				e, err := base(opts)
				if err == nil {
					e.Timings.VMPollTimeout = 5 * time.Second
				}
				return e, err
			}
			t.Cleanup(func() { toolEngine = base })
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
					case isCreateVMRequest(r):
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

			srv := newParityServer()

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

func TestDeployApply_DurablePerPlanPreviewPin_MissingCorruptAndConcurrent(t *testing.T) {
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

	faults := []string{"deleted_pin_file", "corrupt_pin_file", "inaccessible_pin_dir"}
	surfaces := []string{"cli_two_processes", "mcp_same_session", "mcp_after_restart"}

	for _, fault := range faults {
		for _, surf := range surfaces {
			t.Run(fault+"/"+surf, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				unwrapJSONWorldCloud(t)
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)

				const planID = "plan-234567890abc"
				saveTestDeployPlan(t, w.dir, planID, time.Now().Add(time.Hour))

				var postVMs, postFIPs atomic.Int32
				world := w.rt.extra
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case isCreateVMRequest(r):
							postVMs.Add(1)
							return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000d911","name":"web-pin","state":"running"}`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							postFIPs.Add(1)
							return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000f911","ip_address":"203.0.113.91","state":"available"}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, `{"items":[]}`), nil
						}
					}
					return world(r)
				}

				pinDir := filepath.Join(config.DataDir(w.dir), "plan-previews")
				pinPath := filepath.Join(pinDir, planID+".json")
				breakPin := func() {
					info, err := os.Stat(pinPath)
					if err != nil {
						t.Fatalf("expected durable per-plan preview pin at %s: %v", pinPath, err)
					}
					if config.PermissionsEnforced() && info.Mode().Perm() != 0o600 {
						t.Fatalf("preview pin mode = %04o, want 0600", info.Mode().Perm())
					}
					switch fault {
					case "deleted_pin_file":
						if err := os.Remove(pinPath); err != nil {
							t.Fatalf("remove pin file: %v", err)
						}
					case "corrupt_pin_file":
						if err := os.WriteFile(pinPath, []byte("{corrupt-json"), 0o600); err != nil {
							t.Fatalf("corrupt pin file: %v", err)
						}
					case "inaccessible_pin_dir":
						if err := os.RemoveAll(pinDir); err != nil {
							t.Fatalf("remove pin dir: %v", err)
						}
						if err := os.WriteFile(pinDir, []byte("not-a-dir"), 0o600); err != nil {
							t.Fatalf("replace pin dir with file: %v", err)
						}
					}
				}

				switch surf {
				case "cli_two_processes":
					newProcess()
					code1, stdout1, stderr1 := runCLI(t, "", "deploy", "apply", planID, "--dry-run", "--json")
					if code1 != 0 {
						t.Fatalf("CLI process 1 preview failed: exit=%d stdout=%q stderr=%q", code1, stdout1, stderr1)
					}
					breakPin()
					newProcess()
					code2, stdout2, stderr2 := runCLI(t, "", "deploy", "apply", planID, "--yes", "--json")
					if code2 != clerrors.ExitConfirmationRequired || stdout2 != "" {
						t.Fatalf("CLI process 2 deploy apply --yes want exit %d with empty stdout, got exit=%d stdout=%q stderr=%q", clerrors.ExitConfirmationRequired, code2, stdout2, stderr2)
					}
					env, ok := errorEnvelope(stderr2)
					if !ok || env.Reason != clerrors.CodeConfirmationRequired || env.Details["status"] != "confirmation_required" {
						t.Fatalf("CLI process 2 envelope = %+v (ok=%v), want CONFIRMATION_REQUIRED (stderr=%q)", env, ok, stderr2)
					}

				case "mcp_same_session":
					srv := newParityServer()
					rawPrev := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
					prevReply, _ := roDecode(t, rawPrev)
					if !prevReply.isErr || parseObject(prevReply.text)["status"] != "confirmation_required" {
						t.Fatalf("MCP preview want confirmation_required, got isErr=%v %s", prevReply.isErr, prevReply.text)
					}
					breakPin()
					rawConf := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
					confReply, _ := roDecode(t, rawConf)
					confObj := parseObject(confReply.text)
					if !confReply.isErr || confObj["status"] != "confirmation_required" || confObj["reason"] != clerrors.CodeConfirmationRequired {
						t.Fatalf("MCP same-session confirm with broken pin want confirmation_required, got isErr=%v %s", confReply.isErr, confReply.text)
					}

				case "mcp_after_restart":
					srv1 := newParityServer()
					rawPrev := stdioRaw(t, srv1, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
					prevReply, _ := roDecode(t, rawPrev)
					if !prevReply.isErr || parseObject(prevReply.text)["status"] != "confirmation_required" {
						t.Fatalf("MCP server 1 preview want confirmation_required, got isErr=%v %s", prevReply.isErr, prevReply.text)
					}
					breakPin()
					srv2 := newParityServer()
					rawConf := stdioRaw(t, srv2, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true})
					confReply, _ := roDecode(t, rawConf)
					confObj := parseObject(confReply.text)
					if !confReply.isErr || confObj["status"] != "confirmation_required" || confObj["reason"] != clerrors.CodeConfirmationRequired {
						t.Fatalf("MCP server 2 confirm after restart with broken pin want confirmation_required, got isErr=%v %s", confReply.isErr, confReply.text)
					}
				}

				if postVMs.Load() != 0 || postFIPs.Load() != 0 {
					t.Fatalf("%s/%s: expected 0 POST VM and 0 POST FIP, got vm=%d fip=%d", fault, surf, postVMs.Load(), postFIPs.Load())
				}
			})
		}
	}

	t.Run("deploy_preview_token_lost_after_restart_requires_reconfirm", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		t.Setenv("CLOUDRU_REGION", "ru.AZ-1")
		t.Setenv("EVO_LANG", i18n.EN)
		i18n.SetLang(i18n.EN)
		writeFile(t, filepath.Join(w.dir, "docker-compose.yml"), "services:\n  web:\n    image: nginx:1.27\n")

		var postVMs, postFIPs atomic.Int32
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				switch {
				case isCreateVMRequest(r):
					postVMs.Add(1)
					return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000d922","name":"evo-app","state":"running"}`), nil
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
					postFIPs.Add(1)
					return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000f922","ip_address":"203.0.113.92","state":"available"}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[]}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return consentJSON(http.StatusOK, `{"items":[]}`), nil
				}
			}
			return world(r)
		}

		srv1 := newParityServer()
		rawPrev := stdioRaw(t, srv1, "deploy", map[string]any{"confirmed": false})
		prevReply, _ := roDecode(t, rawPrev)
		prevObj := parseObject(prevReply.text)
		tok, _ := prevObj["preview_token"].(string)
		if !prevReply.isErr || prevObj["status"] != "confirmation_required" || tok == "" {
			t.Fatalf("deploy preview want preview_token, got isErr=%v %s", prevReply.isErr, prevReply.text)
		}

		// After MCP server restart, passing the prior preview_token must require fresh consent.
		srv2 := newParityServer()
		rawConf := stdioRaw(t, srv2, "deploy", map[string]any{"confirmed": true, "preview_token": tok})
		confReply, _ := roDecode(t, rawConf)
		confObj := parseObject(confReply.text)
		if !confReply.isErr || confObj["status"] != "confirmation_required" {
			t.Fatalf("deploy confirm with stale preview_token after restart want confirmation_required, got isErr=%v %s", confReply.isErr, confReply.text)
		}
		if postVMs.Load() != 0 || postFIPs.Load() != 0 {
			t.Fatalf("expected 0 POST VM and 0 POST FIP after restart, got vm=%d fip=%d", postVMs.Load(), postFIPs.Load())
		}
	})

	t.Run("parallel_per_plan_preview_pins_no_clobber", func(t *testing.T) {
		w, _ := withJSONWorld(t)
		unwrapJSONWorldCloud(t)
		t.Setenv("EVO_LANG", i18n.EN)
		i18n.SetLang(i18n.EN)

		// Serialize only the test fixture's shared toolEngine setup so concurrent
		// HTTP preview handlers exercise per-plan disk pin writes without racing on
		// withJSONWorld's shared adapter field.
		var engMu sync.Mutex
		baseEngine := toolEngine
		toolEngine = func(opts map[string]any) (*engine.Engine, error) {
			engMu.Lock()
			defer engMu.Unlock()
			return baseEngine(opts)
		}
		t.Cleanup(func() { toolEngine = baseEngine })

		const planCount = 6
		planIDs := make([]string, planCount)
		plans := make([]*deployplan.Plan, planCount)
		for i := 0; i < planCount; i++ {
			id := "plan-00000000000" + strconv.Itoa(i+1)
			planIDs[i] = id
			p := saveTestDeployPlan(t, w.dir, id, time.Now().Add(time.Hour))
			p.VM.Name = "web-par-" + strconv.Itoa(i+1)
			p.VM.Disk.SizeGB = 20 + i*10
			if err := deployplan.Save(w.dir, p); err != nil {
				t.Fatalf("save plan %s: %v", id, err)
			}
			plans[i] = p
		}

		var postVMs, postFIPs atomic.Int32
		world := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "compute.api.cloud.ru" {
				switch {
				case isCreateVMRequest(r):
					postVMs.Add(1)
					return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000d933","name":"web-par","state":"running"}`), nil
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
					postFIPs.Add(1)
					return consentJSON(http.StatusOK, `{"id":"00000000-0000-4000-8000-00000000f933","ip_address":"203.0.113.93","state":"available"}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
					return consentJSON(http.StatusOK, `{"items":[]}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					return consentJSON(http.StatusOK, `{"items":[]}`), nil
				}
			}
			return world(r)
		}

		flagJSON, flagDryRun, flagYes = false, false, false
		servers := make([]*httptest.Server, planCount)
		for i := 0; i < planCount; i++ {
			servers[i] = parityServers(t).http
		}

		var wg sync.WaitGroup
		errs := make(chan error, planCount)
		for i := 0; i < planCount; i++ {
			wg.Add(1)
			go func(idx int) {
				defer wg.Done()
				body, _ := json.Marshal(map[string]any{
					"jsonrpc": "2.0",
					"id":      idx + 1,
					"method":  "tools/call",
					"params": map[string]any{
						"name": "deploy_apply",
						"arguments": map[string]any{
							"plan_id":   planIDs[idx],
							"confirmed": false,
						},
					},
				})
				req, err := http.NewRequest(http.MethodPost, servers[idx].URL+"/mcp", bytes.NewReader(body))
				if err != nil {
					errs <- err
					return
				}
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Accept", "application/json")
				req.Header.Set("Authorization", "Bearer parity-token")
				resp, err := servers[idx].Client().Do(req)
				if err != nil {
					errs <- err
					return
				}
				raw, rerr := io.ReadAll(resp.Body)
				_ = resp.Body.Close()
				if rerr != nil {
					errs <- rerr
					return
				}
				var rpc struct {
					Result struct {
						Content []struct {
							Text string `json:"text"`
						} `json:"content"`
						IsError bool `json:"isError"`
					} `json:"result"`
				}
				if err := json.Unmarshal(raw, &rpc); err != nil || !rpc.Result.IsError || len(rpc.Result.Content) == 0 || parseObject(rpc.Result.Content[0].Text)["status"] != "confirmation_required" {
					errs <- clerrors.New(clerrors.ReasonGeneral, "preview "+planIDs[idx]+" failed: status="+strconv.Itoa(resp.StatusCode)+" body="+string(raw), "")
				}
			}(i)
		}
		wg.Wait()
		close(errs)
		for err := range errs {
			t.Fatal(err)
		}

		// Verify every plan has its own intact per-plan preview file.
		pinDir := filepath.Join(config.DataDir(w.dir), "plan-previews")
		for _, id := range planIDs {
			pinPath := filepath.Join(pinDir, id+".json")
			if _, err := os.Stat(pinPath); err != nil {
				t.Fatalf("missing per-plan preview pin %s after concurrent writes: %v", pinPath, err)
			}
		}

		// Mutate one plan and verify confirming it on a fresh server is rejected with 0 POSTs.
		mutated := *plans[2]
		mutated.VM.Disk.SizeGB = 999
		if err := deployplan.Save(w.dir, &mutated); err != nil {
			t.Fatalf("save mutated plan: %v", err)
		}
		srvFresh := newParityServer()
		rawConf := stdioRaw(t, srvFresh, "deploy_apply", map[string]any{"plan_id": planIDs[2], "confirmed": true})
		confReply, _ := roDecode(t, rawConf)
		confObj := parseObject(confReply.text)
		if !confReply.isErr || confObj["status"] != "confirmation_required" || confObj["plan_changed_since_preview"] != true {
			t.Fatalf("confirm of mutated concurrent plan want confirmation_required, got isErr=%v %s", confReply.isErr, confReply.text)
		}
		if postVMs.Load() != 0 || postFIPs.Load() != 0 {
			t.Fatalf("expected 0 POST VM and 0 POST FIP, got vm=%d fip=%d", postVMs.Load(), postFIPs.Load())
		}
	})
}
