// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

// vm_stop makes a state evo did not have: the record of a deployment is
// there, its VM is stopped. logs, verify and deploy of such a record used
// to fail on SSH or on the probe with no cause, and the next thing an
// agent tries then is delete and deploy again — the VM's data is gone
// («Риск», conclusion 132, У2). They read the VM before SSH and say the
// cause and vm_start, with the reason and the exit code each had.

func vmIn(status string) *mockCloudAPI {
	return &mockCloudAPI{getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
		return &provision.VM{ID: id, Status: status}, nil
	}}
}

// stoppedRefusal checks err is the refusal of cmd for a VM in status: the
// cause, vm_start as the step, the reason the command had, and no advice
// to delete.
func stoppedRefusal(t *testing.T, cmd, status, reason string, err error) {
	t.Helper()
	var se *VMStoppedError
	if !stderrors.As(err, &se) {
		t.Fatalf("%s of a deployment whose VM is %s: %v, want VMStoppedError", cmd, status, err)
	}
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) {
		t.Fatalf("%s: %v is not a CLIError", cmd, err)
	}
	if ce.Code != reason {
		t.Errorf("%s: reason %s, want %s (the one the command had on a VM that does not answer)", cmd, ce.Code, reason)
	}
	if se.State != status || ce.Details["vm_state"] != status || ce.Details["cause"] != "vm_stopped" {
		t.Errorf("%s: state %q, details %v, want cause vm_stopped and vm_state %s", cmd, se.State, ce.Details, status)
	}
	args, _ := ce.Details["next_args"].(map[string]any)
	if ce.Details["next_tool"] != "vm_start" || args["vm_id"] != "vm-1" || len(args) != 1 {
		t.Errorf("%s: next step %v %v, want vm_start of vm-1 and no consent in it", cmd, ce.Details["next_tool"], args)
	}
	text := ce.Message + " " + ce.Hint
	if !strings.Contains(text, status) || !strings.Contains(text, "vm start") {
		t.Errorf("%s: %q does not say the VM is %s and how to start it", cmd, text, status)
	}
	for _, bad := range []string{"destroy", "evo vm delete", "deploy again"} {
		if strings.Contains(ce.Hint, bad) {
			t.Errorf("%s: the hint advises %q: %s", cmd, bad, ce.Hint)
		}
	}
}

func stoppedEngine(t *testing.T, cloud *mockCloudAPI) (*Engine, *mockDeployer, string) {
	t.Helper()
	dep := newMockDeployer()
	dep.connectErr = clerrors.New(clerrors.CodeSSHAuthFailed, "ssh: unable to authenticate", "")
	eng, dir := newTestEngine(t, cloud, dep)
	rec := verifyRecord
	rec.ProjectID = eng.Config.ProjectID
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(rec)
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	return eng, dep, dir
}

func TestDestroy_RecordedVMRebuilding(t *testing.T) {
	cloud := vmIn("rebuilding")
	cloud.deleteVMFn = func(context.Context, string) error {
		t.Fatal("DELETE sent during a VM rebuild")
		return nil
	}
	eng, _, _ := stoppedEngine(t, cloud)
	_, _, previewErr := eng.DestroyPreview(context.Background())
	destroyErr := eng.Destroy(context.Background(), DestroyOptions{Force: true})
	for _, err := range []error{previewErr, destroyErr} {
		if err == nil || clerrors.Reason(err) != clerrors.CodeUsage || !strings.Contains(err.Error(), "rebuilding") {
			t.Errorf("destroy during rebuild: got %v, want USAGE naming rebuilding", err)
		}
	}
}

func TestLogsVerifyDeploy_RejectVMIdentityErrorBeforeConnecting(t *testing.T) {
	cloud := &mockCloudAPI{getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
		return nil, provision.ValidateVMID("other-vm", id)
	}}
	eng, dep, dir := stoppedEngine(t, cloud)
	eng.Probe = func(context.Context, string, []int, time.Duration) []verify.ProbeResult {
		t.Fatal("unexpected service probe")
		return nil
	}
	eng.SSHDial = func(context.Context, string) error {
		t.Fatal("unexpected SSH connection")
		return nil
	}
	for cmd, err := range map[string]error{
		"logs":   eng.Logs(t.Context(), LogsOptions{Tail: 10}),
		"verify": eng.Verify(t.Context()),
		"deploy": eng.Deploy(t.Context(), DeployOptions{ComposeFile: writeComposeFile(t, dir), Flavor: "small", NonInteractive: true, Yes: true}),
	} {
		if clerrors.Reason(err) != clerrors.CodeAPIError {
			t.Errorf("%s: got %v, want API_ERROR", cmd, err)
		}
	}
	if dep.connectCalls != 0 {
		t.Errorf("unexpected connections: %d", dep.connectCalls)
	}
}

func TestLogsVerifyDeploy_AStoppedVMSaysSoAndNamesVMStart(t *testing.T) {
	for _, status := range []string{"stopped", "stopping"} {
		eng, dep, _ := stoppedEngine(t, vmIn(status))
		err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
		stoppedRefusal(t, "logs", status, clerrors.CodeSSHTimeout, err)
		if dep.connectCalls != 0 {
			t.Errorf("logs went to SSH of a %s VM", status)
		}

		eng, _, _ = stoppedEngine(t, vmIn(status))
		probed := false
		eng.Probe = func(ctx context.Context, ip string, ports []int, d time.Duration) []verify.ProbeResult {
			probed = true
			return probeReturning(nil)(ctx, ip, ports, d)
		}
		err = eng.Verify(context.Background())
		stoppedRefusal(t, "verify", status, clerrors.CodeUnhealthy, err)
		if probed {
			t.Errorf("verify probed the ports of a %s VM", status)
		}

		// deploy: refused before the question (axis 1) — the gate is not
		// asked, nothing is dialed.
		eng, dep, dir := stoppedEngine(t, vmIn(status))
		asked, dialed := false, false
		eng.SSHDial = func(context.Context, string) error { dialed = true; return nil }
		opts := DeployOptions{ComposeFile: writeComposeFile(t, dir), Flavor: "small", NonInteractive: true, Yes: true}
		opts.Gate = func(context.Context, *confirm.Preview) (bool, error) { asked = true; return true, nil }
		err = eng.Deploy(context.Background(), opts)
		stoppedRefusal(t, "deploy", status, clerrors.CodeSSHTimeout, err)
		if asked || dialed || dep.connectCalls != 0 {
			t.Errorf("deploy to a %s VM: asked %v, dialed %v, SSH connects %d — want a refusal before all three", status, asked, dialed, dep.connectCalls)
		}
	}
}

// The deployment finished with this very compose file and its VM is
// stopped — the usual world after vm_stop. deploy used to say «nothing to
// deploy»: the check «unchanged» stood before the read of the VM, and the
// person was told the service runs (the interim delta audit of 1.9,
// FB19I-1). Refused as the changed file is.
func TestDeploy_AStoppedVMIsRefusedBeforeNothingToDeploy(t *testing.T) {
	for _, status := range []string{"stopped", "stopping"} {
		eng, dep, dir := stoppedEngine(t, vmIn(status))
		composeFile := writeComposeFile(t, dir)
		project, err := compose.Parse(composeFile)
		if err != nil {
			t.Fatal(err)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil {
			t.Fatal(err)
		}
		sf.Deployments[0].ComposeHash, sf.Deployments[0].DeployedHash = project.Hash, project.Hash
		if !sf.Deployments[0].UpToDate(project.Hash) {
			t.Fatal("the record of the world is not up to date with the file: the test would not reach the unchanged path")
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		err = eng.Deploy(context.Background(), DeployOptions{ComposeFile: composeFile, Flavor: "small", NonInteractive: true, Yes: true})
		stoppedRefusal(t, "deploy of the same file", status, clerrors.CodeSSHTimeout, err)
		if dep.connectCalls != 0 {
			t.Errorf("deploy went to SSH of a %s VM", status)
		}
	}
}

// A VM that runs, and a state evo could not read, are the path as it was:
// the failure of SSH is SSH's, the probe is the probe's.
func TestLogsVerify_ARunningVMOrAFailedReadIsAsBefore(t *testing.T) {
	unread := &mockCloudAPI{getVMFn: func(context.Context, string) (*provision.VM, error) {
		return nil, clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "")
	}}
	gone := &mockCloudAPI{getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "VM "+id+" not found", "")
	}}
	// starting: the VM is on its way up — the command's own wait for SSH
	// is the way, as it was.
	for name, cloud := range map[string]*mockCloudAPI{"running": vmIn("running"), "starting": vmIn("starting"),
		"error": vmIn("error"), "unread": unread, "gone": gone} {
		eng, dep, _ := stoppedEngine(t, cloud)
		err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
		var se *VMStoppedError
		if stderrors.As(err, &se) || clerrors.Reason(err) != clerrors.CodeSSHAuthFailed || dep.connectCalls != 1 {
			t.Errorf("%s: logs = %v (SSH connects %d), want the SSH failure as before", name, err, dep.connectCalls)
		}

		eng, _, _ = stoppedEngine(t, cloud)
		eng.Probe = probeReturning(map[int]bool{80: true, 8080: true})
		if err := eng.Verify(context.Background()); err != nil {
			t.Errorf("%s: verify = %v, want the probe's answer as before", name, err)
		}
	}
	// No token: the read is not made, the path is as before.
	eng, dep, _ := stoppedEngine(t, vmIn("stopped"))
	eng.Auth = &mockTokenProvider{err: clerrors.New(clerrors.CodeAuthRequired, "no key", "")}
	eng.Probe = probeReturning(map[int]bool{80: true, 8080: true})
	if err := eng.Verify(context.Background()); err != nil {
		t.Errorf("verify without a token = %v, want the probe's answer as before", err)
	}
	if dep.connectCalls != 0 {
		t.Errorf("verify connected over SSH %d time(s)", dep.connectCalls)
	}
}

// A VM that is starting, rebooting or rebuilding is
// waited for as before — the command goes to SSH and to the probe — but a
// failure then names the state as its cause and vm_get as the step, with
// the reason and the exit code the command had: logs and verify used to
// say «SSH timeout» or «health check failed» with no cause, and the next
// thing an agent tries is a delete (the interim delta audit of 1.9,
// FB19I-5; D104 left these states out when vm_reboot came after it).
func TestLogsVerify_AFailureOnAVMOnItsWayUpNamesTheState(t *testing.T) {
	for _, status := range []string{"starting", "rebooting", "rebuilding"} {
		eng, dep, _ := stoppedEngine(t, vmIn(status))
		err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
		transitCause(t, "logs", status, clerrors.CodeSSHAuthFailed, err)
		if dep.connectCalls != 1 {
			t.Errorf("logs of a %s VM: SSH connects %d, want 1 — the command's own way, as before", status, dep.connectCalls)
		}

		eng, _, _ = stoppedEngine(t, vmIn(status))
		eng.Probe = probeReturning(nil)
		err = eng.Verify(context.Background())
		transitCause(t, "verify", status, clerrors.CodeUnhealthy, err)
	}
	// running: a failure is the command's own, with no cause added.
	eng, _, _ := stoppedEngine(t, vmIn("running"))
	err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
	var ce *clerrors.CLIError
	if stderrors.As(err, &ce) && ce.Details["cause"] != nil {
		t.Errorf("logs of a running VM: cause %v added to %v", ce.Details["cause"], err)
	}
}

func transitCause(t *testing.T, cmd, status, reason string, err error) {
	t.Helper()
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) {
		t.Fatalf("%s of a deployment whose VM is %s: %v, want a CLIError", cmd, status, err)
	}
	if clerrors.Reason(err) != reason {
		t.Errorf("%s: reason %s, want %s (the one the command had)", cmd, clerrors.Reason(err), reason)
	}
	args, _ := ce.Details["next_args"].(map[string]any)
	if ce.Details["cause"] != "vm_in_transition" || ce.Details["vm_state"] != status ||
		ce.Details["next_tool"] != "vm_get" || args["vm_id"] != "vm-1" {
		t.Errorf("%s: details %v, want cause vm_in_transition, vm_state %s and vm_get of vm-1", cmd, ce.Details, status)
	}
	text := ce.Message + " " + ce.Hint
	if !strings.Contains(text, status) || !strings.Contains(text, "evo vm get") {
		t.Errorf("%s: %q does not name the state %s and the read of the VM", cmd, text, status)
	}
	for _, bad := range []string{"destroy", "evo vm delete", "deploy again"} {
		if strings.Contains(ce.Hint, bad) {
			t.Errorf("%s: the hint advises %q: %s", cmd, bad, ce.Hint)
		}
	}
}

// Logs and Verify must refuse before opening SSH or probing ports when the
// cloud VM card reports interfaces with an ambiguous primary flag
// ([false, false], [true, true], or empty primary ID), while continuing as
// before for a single explicit primary=true interface, empty interface list,
// or unreadable VM detail.
func TestLogsVerify_AmbiguousPrimaryInterface_RefusesBeforeSSHAndProbe(t *testing.T) {
	const (
		iface1 = "00000000-0000-4000-8000-00000000d101"
		iface2 = "00000000-0000-4000-8000-00000000d102"
	)

	cases := []struct {
		name       string
		ifaces     []provision.VMInterface
		detailErr  error
		wantRefuse bool
	}{
		{
			name: "none_primary",
			ifaces: []provision.VMInterface{
				{ID: iface1, Primary: false, State: "created"},
				{ID: iface2, Primary: false, State: "created"},
			},
			wantRefuse: true,
		},
		{
			name: "double_primary",
			ifaces: []provision.VMInterface{
				{ID: iface1, Primary: true, State: "created"},
				{ID: iface2, Primary: true, State: "created"},
			},
			wantRefuse: true,
		},
		{
			name: "empty_primary_id",
			ifaces: []provision.VMInterface{
				{ID: "  ", Primary: true, State: "created"},
			},
			wantRefuse: true,
		},
		{
			name: "single_explicit_primary",
			ifaces: []provision.VMInterface{
				{ID: iface1, Primary: false, State: "created"},
				{ID: iface2, Primary: true, State: "created"},
			},
			wantRefuse: false,
		},
		{
			name:       "empty_interfaces_allowed",
			ifaces:     nil,
			wantRefuse: false,
		},
		{
			name:       "detail_read_error_allowed",
			detailErr:  clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", ""),
			wantRefuse: false,
		},
		{
			name:       "different_vm",
			detailErr:  provision.ValidateVMID("other-vm", verifyRecord.VMID),
			wantRefuse: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Status: "running"}, nil
				},
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					if tc.detailErr != nil {
						return nil, tc.detailErr
					}
					return &provision.VMDetail{
						ID:         id,
						State:      "running",
						Interfaces: append([]provision.VMInterface(nil), tc.ifaces...),
					}, nil
				},
			}

			eng, dep, _ := stoppedEngine(t, cloud)
			err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
			if tc.wantRefuse {
				if clerrors.Reason(err) != clerrors.CodeAPIError {
					t.Fatalf("Logs err=%v (reason=%s), want API_ERROR", err, clerrors.Reason(err))
				}
				if dep.connectCalls != 0 {
					t.Fatalf("Logs opened SSH %d times on ambiguous primary", dep.connectCalls)
				}
			} else {
				if clerrors.Reason(err) != clerrors.CodeSSHAuthFailed || dep.connectCalls != 1 {
					t.Fatalf("Logs err=%v connects=%d, want SSH_AUTH_FAILED and 1 connect", err, dep.connectCalls)
				}
			}

			eng, _, _ = stoppedEngine(t, cloud)
			probed := false
			eng.Probe = func(ctx context.Context, ip string, ports []int, d time.Duration) []verify.ProbeResult {
				probed = true
				return probeReturning(map[int]bool{80: true, 8080: true})(ctx, ip, ports, d)
			}
			err = eng.Verify(context.Background())
			if tc.wantRefuse {
				if clerrors.Reason(err) != clerrors.CodeAPIError {
					t.Fatalf("Verify err=%v (reason=%s), want API_ERROR", err, clerrors.Reason(err))
				}
				if probed {
					t.Fatalf("Verify probed ports on ambiguous primary")
				}
			} else {
				if err != nil || !probed {
					t.Fatalf("Verify err=%v probed=%v, want nil and probed=true", err, probed)
				}
			}
		})
	}
}
