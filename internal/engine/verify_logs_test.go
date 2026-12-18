// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

func engineWithDeployment(t *testing.T, rec state.DeploymentRecord) (*Engine, *mockDeployer, *bytes.Buffer) {
	t.Helper()
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, &mockCloudAPI{}, dep)
	var out bytes.Buffer
	eng.Printer = output.NewWithWriter(&out, output.ModePlain, false)
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(rec)
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	return eng, dep, &out
}

func probeReturning(healthy map[int]bool) func(context.Context, string, []int, time.Duration) []verify.ProbeResult {
	return func(_ context.Context, _ string, ports []int, _ time.Duration) []verify.ProbeResult {
		res := make([]verify.ProbeResult, len(ports))
		for i, p := range ports {
			res[i] = verify.ProbeResult{Port: p, Healthy: healthy[p], StatusCode: 200}
			if !healthy[p] {
				res[i] = verify.ProbeResult{Port: p, Error: "connection refused"}
			}
		}
		return res
	}
}

var verifyRecord = state.DeploymentRecord{ID: "vm-1", VMID: "vm-1", VMIP: "198.51.100.10", SSHUser: "user1",
	SSHHostKeyFingerprint: "SHA256:known", Status: "running", ExposedPorts: []int{80, 8080}}

// verify used to exit 0 with "no" in the table; scripts could not tell.
func TestVerify_UnhealthyIsError(t *testing.T) {
	eng, _, out := engineWithDeployment(t, verifyRecord)
	eng.Probe = probeReturning(map[int]bool{80: true, 8080: false})

	err := eng.Verify(context.Background())
	var cliErr *clerrors.CLIError
	if !stderrors.As(err, &cliErr) || cliErr.Code != clerrors.CodeUnhealthy {
		t.Fatalf("err = %v, want UNHEALTHY", err)
	}
	if got := clerrors.ExitCode(err); got != clerrors.ExitGeneral {
		t.Errorf("exit code = %d, want %d", got, clerrors.ExitGeneral)
	}
	if !strings.Contains(cliErr.Message, "1 of 2") {
		t.Errorf("message = %q", cliErr.Message)
	}
	if !strings.Contains(out.String(), "connection refused") {
		t.Errorf("table missing:\n%s", out.String())
	}
}

func TestVerify_AllHealthyIsSuccess(t *testing.T) {
	eng, _, _ := engineWithDeployment(t, verifyRecord)
	eng.Probe = probeReturning(map[int]bool{80: true, 8080: true})
	if err := eng.Verify(context.Background()); err != nil {
		t.Fatalf("Verify: %v", err)
	}
}

func TestVerify_FloatingIPRequiresCloudAndVMID(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-00000000ab11"
		fipID = "00000000-0000-4000-8000-00000000ab12"
	)
	for _, mode := range []string{"cloud", "offline"} {
		for _, tc := range []struct {
			name, fields string
			wantProbe    bool
		}{
			{"missing_vm_id", `"floating_ip_id":"` + fipID + `"`, false},
			{"empty_vm_id", `"floating_ip_id":"` + fipID + `","vm_id":""`, false},
			{"blank_vm_id", `"floating_ip_id":"` + fipID + `","vm_id":"  "`, false},
			{"padded_vm_id", `"floating_ip_id":"` + fipID + `","vm_id":" ` + vmID + ` "`, false},
			{"invalid_vm_id", `"floating_ip_id":"` + fipID + `","vm_id":"invalid"`, false},
			{"blank_fip_id", `"floating_ip_id":"  ","vm_id":"` + vmID + `"`, false},
			{"unconfirmed_only", `"floating_ip_unconfirmed":true`, false},
			{"complete", `"floating_ip_id":"` + fipID + `","vm_id":"` + vmID + `"`, mode == "cloud"},
			{"local", `"floating_ip_unconfirmed":false`, true},
		} {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				cloud := &mockCloudAPI{lastVMID: vmID, lastFIPID: fipID}
				eng, dir := newTestEngine(t, cloud, newMockDeployer())
				if mode == "offline" {
					eng.Cloud = nil
				}
				path := state.DefaultPath(dir)
				before := []byte(`{"version":1,"deployments":[{"id":"` + vmID + `","status":"running","vm_ip":"127.0.0.1","exposed_ports":[80],` + tc.fields + `}]}`)
				if err := config.WriteFilePrivate(path, before); err != nil {
					t.Fatal(err)
				}
				var probe stubProbe
				eng.Probe = probe.Check
				err := eng.Verify(context.Background())
				if tc.wantProbe {
					if err != nil || probe.calls != 1 {
						t.Errorf("Verify = %v, probes = %d, want success and one probe", err, probe.calls)
					}
				} else if clerrors.Reason(err) != clerrors.CodeAPIError || clerrors.ExitCode(err) != clerrors.ExitAPI || probe.calls != 0 || cloud.getCalls != 0 {
					t.Errorf("Verify = %v, probes = %d, VM reads = %d, want API_ERROR before any call", err, probe.calls, cloud.getCalls)
				}
				if after, err := os.ReadFile(path); err != nil || !bytes.Equal(before, after) {
					t.Errorf("state.json changed or unreadable: %v", err)
				}
			})
		}
	}
}

// With --json the results still go to stdout, and the exit code still says
// unhealthy.
func TestVerify_JSONUnhealthy(t *testing.T) {
	eng, _, _ := engineWithDeployment(t, verifyRecord)
	var stdout, stderr bytes.Buffer
	eng.Printer = output.NewWithWriters(&stdout, &stderr, output.ModeJSON, false)
	eng.Probe = probeReturning(map[int]bool{})

	err := eng.Verify(context.Background())
	if clerrors.ExitCode(err) != clerrors.ExitGeneral {
		t.Fatalf("err = %v", err)
	}
	var results []verify.ProbeResult
	if jerr := json.Unmarshal(stdout.Bytes(), &results); jerr != nil || len(results) != 2 {
		t.Errorf("stdout is not the results JSON: %v %q", jerr, stdout.String())
	}
}

// logs -f streams through ExecStream (no 120 s Exec limit) and the service
// name reaches the remote shell quoted.
func TestLogs_FollowStreamsWithQuotedService(t *testing.T) {
	eng, dep, out := engineWithDeployment(t, verifyRecord)
	want := "cd /opt/app && docker compose logs --tail 10 -f 'web; rm -rf /'"
	dep.execResults[want] = "web-1 | hello\n"

	err := eng.Logs(context.Background(), LogsOptions{Service: "web; rm -rf /", Tail: 10, Follow: true})
	if err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if len(dep.execCalls) != 1 || dep.execCalls[0] != want {
		t.Errorf("calls = %q, want [%q]", dep.execCalls, want)
	}
	if out.String() != "web-1 | hello\n" {
		t.Errorf("output = %q", out.String())
	}
}

// Ctrl-C ends a follow stream with the cancellation (exit 130), not with
// "failed to retrieve logs".
func TestLogs_FollowCancelled(t *testing.T) {
	eng, dep, _ := engineWithDeployment(t, verifyRecord)
	ctx, cancel := context.WithCancel(context.Background())
	dep.streamHook = func(ctx context.Context, _ string) error {
		cancel()
		<-ctx.Done()
		return clerrors.Wrap(clerrors.CodeSSHTimeout, "command execution cancelled", "", ctx.Err())
	}

	err := eng.Logs(ctx, LogsOptions{Follow: true})
	if got := clerrors.ExitCode(err); got != clerrors.ExitInterrupted {
		t.Fatalf("exit code = %d (err %v), want %d", got, err, clerrors.ExitInterrupted)
	}
}

// logs loads the SSH key lazily: it is the first thing that needs it.
func TestLogs_LoadsSSHKeyLazily(t *testing.T) {
	eng, _, _ := engineWithDeployment(t, verifyRecord)
	eng.SSHKeyPEM, eng.SSHPubKey = nil, ""
	loaded := false
	eng.SSHKeyLoader = func() ([]byte, string, error) { loaded = true; return []byte("pem"), "pub", nil }

	if err := eng.Logs(context.Background(), LogsOptions{}); err != nil {
		t.Fatalf("Logs: %v", err)
	}
	if !loaded {
		t.Error("SSH key not loaded before connecting")
	}
}

// A failed deploy --force on a previously running VM clears VMIP and marks
// FloatingIPUnconfirmed=true while leaving Status="running". A subsequent
// Verify with exposed ports must fail before Probe (0 Probe calls), and
// verify.Check itself must refuse empty/invalid IPs without dialing localhost.
func TestVerify_FailedForceDeployRefusesProbeAndNeverDialsLocalhost(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000ab11"
		fipID   = "00000000-0000-4000-8000-00000000ab12"
		ifaceID = "00000000-0000-4000-8000-00000000ab13"
	)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen loopback: %v", err)
	}
	defer ln.Close()
	var dialedLocalhost atomic.Int32
	go func() {
		for {
			c, aerr := ln.Accept()
			if aerr != nil {
				return
			}
			dialedLocalhost.Add(1)
			_ = c.Close()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port

	// Direct verify.Check guard: empty and invalid IPs must never dial :port.
	for _, badIP := range []string{"", "   ", "not-an-ip"} {
		res := verify.Check(context.Background(), badIP, []int{port}, 50*time.Millisecond)
		if len(res) != 1 || res[0].Healthy || res[0].Error == "" {
			t.Fatalf("verify.Check(%q) = %+v, want single unhealthy result with error", badIP, res)
		}
	}
	if dialedLocalhost.Load() != 0 {
		t.Fatalf("verify.Check dialed localhost %d times on empty/invalid IP", dialedLocalhost.Load())
	}

	cloud := &mockCloudAPI{
		getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
			return &provision.VMDetail{
				ID: vmID, Name: "evo-app", State: "running",
				Interfaces: []provision.VMInterface{{
					ID: ifaceID, Primary: true, State: "created", IPAddress: "10.0.0.11",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "127.0.0.2", State: "in_use"},
				}},
			}, nil
		},
		getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
			return &provision.FloatingIP{
				ID: fipID, IPAddress: "127.0.0.2", State: "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			}, nil
		},
	}
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	opts := newDeployOpts(t, dir)
	opts.Force = true
	opts.Yes = true

	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:                    vmID,
		VMID:                  vmID,
		VMName:                "evo-app",
		VMIP:                  "127.0.0.1",
		FloatingIPID:          fipID,
		ProjectID:             eng.Config.ProjectID,
		SSHUser:               "ubuntu",
		SSHHostKeyFingerprint: "SHA256:known",
		Status:                "running",
		ComposePath:           composePath(opts.ComposeFile),
		ExposedPorts:          []int{port},
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	if err := eng.Deploy(context.Background(), opts); err == nil || clerrors.Reason(err) != clerrors.CodeAPIError {
		t.Fatalf("deploy --force err = %v, want API_ERROR", err)
	}

	var probeCalls atomic.Int32
	eng.Probe = func(context.Context, string, []int, time.Duration) []verify.ProbeResult {
		probeCalls.Add(1)
		return nil
	}
	verr := eng.Verify(context.Background())
	if verr == nil || clerrors.Reason(verr) != clerrors.CodeAPIError {
		t.Fatalf("Verify after failed deploy --force err = %v, want API_ERROR", verr)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("Verify called Probe %d times on unconfirmed/empty VMIP, want 0", probeCalls.Load())
	}
	if dialedLocalhost.Load() != 0 {
		t.Fatalf("Verify dialed localhost %d times, want 0", dialedLocalhost.Load())
	}
}

func TestLogs_ConflictingVMDetailStopsBeforeSSH(t *testing.T) {
	for _, wrapped := range []bool{false, true} {
		eng, dep, _ := engineWithDeployment(t, verifyRecord)
		eng.Cloud = &mockCloudAPI{getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
			if wrapped {
				return nil, clerrors.Wrap(clerrors.CodeVMProvisionFailed, "VM lookup", "", provision.ValidateVMID("other", id))
			}
			return &provision.VMDetail{ID: "other"}, nil
		}}
		err := eng.Logs(context.Background(), LogsOptions{})
		if clerrors.Reason(err) != clerrors.CodeAPIError || clerrors.ExitCode(err) != 5 || dep.connectCalled || len(dep.execCalls) != 0 {
			t.Fatalf("wrapped=%v: reason %s err %v, connect=%v commands=%v", wrapped, clerrors.Reason(err), err, dep.connectCalled, dep.execCalls)
		}
	}
}
