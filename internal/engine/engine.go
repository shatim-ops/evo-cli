// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/sgrules"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
	"github.com/shatim-ops/evo-cli/internal/vmstage"
)

// Engine orchestrates all CLI operations.
type Engine struct {
	Config    config.Config
	Auth      auth.TokenProvider
	Cloud     provision.CloudAPI
	Deployer  deploy.Deployer
	Printer   *output.Printer
	SSHKeyPEM []byte // Ed25519 private key for SSH
	SSHPubKey string // Ed25519 public key for image metadata
	StateDir  string // project root (for state file)

	// DeploymentView pins the admitted records for a restricted MCP read or preview.
	// Deploy always rereads the full state under its lock before making changes.
	DeploymentView *state.File

	// SSHKeyLoader loads or creates the key pair on first use (EnsureSSHKey),
	// so commands that never reach a VM leave no key behind.
	SSHKeyLoader func() (privPEM []byte, pubKey string, err error)

	// Timings overrides poll/retry waits; zero fields keep production defaults.
	Timings Timings
	// QuotaProbe reads the project's quotas for the preview of a VM (D60):
	// nil — the preview says nothing of them; ErrQuotasForbidden — the key
	// reads none.
	QuotaProbe func(ctx context.Context, tp auth.TokenProvider, projectID string) error
	// Probe runs post-deploy health checks; nil means verify.Check.
	Probe func(ctx context.Context, ip string, ports []int, timeout time.Duration) []verify.ProbeResult
	// SSHDial probes port 22 of a VM before the question of an update
	// (ReachSSH, M2): DialSSH in the CLI and the server; nil, no probe.
	SSHDial func(ctx context.Context, addr string) error
	// sshReached remembers ReachSSH per address within one call.
	sshReached map[string]error
	// zones is the zone list of the call, once read (zoneList).
	zones []*provision.AvailabilityZone
	// Stages runs the long stages of deploy on the VM (vmstage); nil: the
	// Deployer, when it runs stages itself, else vmstage.Over(Deployer).
	Stages vmstage.Runner

	// until is DeployOptions.Until of the deploy that runs.
	until time.Time
	// boundFrom is when that deploy began: the bound's length is
	// until - boundFrom.
	boundFrom time.Time
	// phase is the step of the deploy that runs, as InProgress names it:
	// a step cut by the bound is going on from there (atBound).
	phase string
	// portsOnlyFromGroups are the ports the last openPorts found let in
	// only from other security groups: the answer of deploy names them.
	portsOnlyFromGroups []sgrules.GroupOnlyPort
	// now is the clock of the bound (past); nil: time.Now. A test brings
	// the bound at a point of the deploy with it, not by the wall clock.
	now func() time.Time
	// decided: the error deploy returns was decided by atBound, and the
	// record was written by that decision; the deferred atBound keeps it
	// (FB171-4: two readings of the clock gave the record one answer and
	// the caller another).
	decided bool
	// mcp records whether the running Deploy was invoked over MCP rather than
	// the CLI so post-VM failure hints name the caller's own commands.
	mcp bool
}

// DeployTarget pins the approved deploy action, project, target identity,
// compose hash, and side-effect parameters shown in the preview so Deploy can
// re-verify them under state.Lock before any cloud write, SSH connect, or upload.
type DeployTarget struct {
	ProjectID           string
	Action              string // "create" or "update"
	VMID                string // approved VM UUID when Action == "update"
	VMName              string // approved planned VM name when Action == "create"
	Attempt             string // pending deployAttempt description when Action == "update" from a receipt
	AttemptFloatingIPID string // held floating_ip_id from pending deployAttempt receipt (when Attempt != "")
	AttemptFloatingIP   string // held floating_ip address from pending deployAttempt receipt (when Attempt != "")
	ComposeHash         string // SHA-256 hash of the compose file shown at preview
	Cidr                string // canonical port-rule source CIDR approved at preview (sgrules.Source)
	Flavor              string // approved flavor for create
	Region              string // approved region/zone for create
	Image               string // approved image name for create
	ImageID             string // approved image UUID for create
	DiskSize            int    // approved boot disk size (GB) for create
	SecurityGroup       string // approved configured security_group for create
	SubnetID            string // approved effective subnet UUID resolved at preview for create
	SecurityGroupID     string // approved effective security group UUID resolved at preview for create
	Force               bool   // approved force-redeploy flag
	FIPSig              string // approved floating IP state/choice signature from preview
	LostFIPAsk          string // approved unanswered lost_floating_ips prompt signature from preview
}

// DeployResult identifies the VM this call created, updated or found unchanged.
type DeployResult struct {
	NetworkWarnings []string
	Record          state.DeploymentRecord
	Action          string
	// ComposeHash identifies the checked snapshot for this call. Before SSH
	// connects, Record.ComposeHash may still describe a previous deployment.
	ComposeHash string `json:"-"`
}

// DeployOptions holds parameters for the deploy command.
type DeployOptions struct {
	// Result receives the outcome selected under the state lock.
	Result *DeployResult
	// ExpectedTarget, when non-nil, is verified under state.Lock against the
	// effective project, action (create/update), planned VM name, compose hash
	// and target VM/attempt identity before any cloud write, SSH connect or upload.
	ExpectedTarget *DeployTarget
	// ExpectedComposeHash, when non-empty, is compared directly against the
	// single Compose snapshot parsed for upload (R-38) before any cloud write,
	// SSH connect or upload.
	ExpectedComposeHash string
	ComposeFile         string
	Flavor              string // "auto" or explicit flavor name
	Region              string
	Force               bool // force redeploy even if hash unchanged
	NonInteractive      bool // never prompt; creating a VM then needs Yes
	Yes                 bool // consent to create the VM given in advance (--yes)
	DryRun              bool // show what would be created and its cost, then stop
	// Cidr is the source the rules of the ports deploy opens let in
	// (sgrules.Source: 0.0.0.0/0 when empty, P5); rules already there
	// stay as they are.
	Cidr string
	// Gate, when set, asks for consent where Deploy would call confirm.Ask
	// with its own preview: the deploy tool sets it for 'evo deploy', which
	// shows the preview of the tool's answer (spec REQ-4, REQ-6). redeploy
	// is the engine's words for an update of the existing VM, nil for a new
	// VM, whose preview the tool makes itself.
	Gate func(ctx context.Context, redeploy *confirm.Preview) (bool, error)
	// GateExpectedFIP, when non-nil, carries the floating IP choice displayed
	// by Gate so createBootFIP / recoverFloatingIP verify it right before POST.
	GateExpectedFIP *FIPChoice
	// GateExpectedTarget, when non-nil, carries the DeployTarget displayed by
	// Gate so Deploy re-verifies pending receipts and held floating IPs under
	// state.Lock right after interactive confirmation before committing state.
	GateExpectedTarget *DeployTarget
	// Until bounds the waits of deploy for the cloud and the VM (D69: the
	// budget of an MCP call); zero, the CLI: none. Past it, Deploy returns
	// *InProgress with what goes on, and the stages on the VM go on.
	Until time.Time
	// OnVMAccepted, when set, is called as soon as the VM ID of this deploy is
	// known (before persisting deployment state on create, and after consent on
	// update) so an intent receipt keeps the VM link even on SIGKILL.
	OnVMAccepted func(ctx context.Context, vmID string) error
	// MCP marks a call invoked via MCP (stdio/HTTP) so recovery hints name MCP
	// tools instead of CLI commands.
	MCP bool
}

// EnsureSSHKey fills SSHKeyPEM/SSHPubKey from SSHKeyLoader unless they are
// already set. Commands that connect to the VM call it before they need the key.
func (e *Engine) EnsureSSHKey() error {
	if len(e.SSHKeyPEM) > 0 || e.SSHKeyLoader == nil {
		return nil
	}
	priv, pub, err := e.SSHKeyLoader()
	if err != nil {
		return fmt.Errorf(i18n.T("SSH key: %w", "SSH-ключ: %w"), err)
	}
	e.SSHKeyPEM, e.SSHPubKey = priv, pub
	return nil
}
