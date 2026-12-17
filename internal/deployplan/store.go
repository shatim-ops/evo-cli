// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package deployplan implements the two-phase deploy used by the MCP wizard:
// Resolve() turns a request (auto or manual) into a fully-resolved, costed Plan
// without creating anything, and ApplyWithOptions() executes a previously-saved Plan.
//
// Plans are persisted to disk so deploy_plan and deploy_apply survive across
// separate MCP tool calls (and even an MCP server restart). Plans never contain
// secrets: passwords are generated at Apply time and returned once.
package deployplan

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// planTTL bounds how long a plan_id stays valid between plan and apply.
// 30 min gives the user room to deliberate / re-confirm without the plan
// expiring mid-conversation.
const planTTL = 30 * time.Minute

// FlavorSpec is the chosen VM size.
type FlavorSpec struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	VCPUs int    `json:"vcpus"`
	RAMGB int    `json:"ram_gb"`
	// FreeTier: the flavor of the free tier — the API's zero price for it
	// is the price, not a failure (QuoteVM).
	FreeTier bool `json:"free_tier,omitempty"`
	// Share, GPU and Spot are what the catalogue says beyond the size
	// (release plan 1.5, С5): the guaranteed share of a vCPU ("1:10"), the
	// GPUs, an interruptible type; zero when it does not say them.
	Share string `json:"cpu_share,omitempty"`
	GPU   int    `json:"gpu,omitempty"`
	Spot  bool   `json:"spot,omitempty"`
}

// RefSpec is an id+name reference (image, zone).
type RefSpec struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// DiskSpec is the chosen boot disk.
type DiskSpec struct {
	SizeGB int    `json:"size_gb"`
	Type   string `json:"type"`
	TypeID string `json:"type_id,omitempty"`
}

// VMSpec is the resolved VM configuration shown to the user.
type VMSpec struct {
	Name   string     `json:"name"`
	Flavor FlavorSpec `json:"flavor"`
	Image  RefSpec    `json:"image"`
	Zone   RefSpec    `json:"zone"`
	Disk   DiskSpec   `json:"disk"`
}

// NetworkSpec is the resolved network configuration.
type NetworkSpec struct {
	SubnetID string `json:"subnet_id"`
	// SubnetName is the subnet's name as deploy_plan read it, for the
	// preview of deploy_apply (Линия CLI); empty in plans saved before 1.6.
	SubnetName      string `json:"subnet_name,omitempty"`
	SecurityGroupID string `json:"security_group_id"`
	// SecurityGroupName is the group's name as deploy_plan read it, for
	// the preview of deploy_apply (P5); empty in plans saved before 1.7.
	SecurityGroupName string `json:"security_group_name,omitempty"`
	FloatingIP        bool   `json:"floating_ip"`
	AttachFIPID       string `json:"attach_fip_id,omitempty"`
}

// SSHSpec describes how the user will log in.
type SSHSpec struct {
	Login   string `json:"login"`
	KeyName string `json:"key_name"` // "user-key" | "generated-password" | "image-default"
}

// Plan is a fully-resolved, costed deploy plan.
type Plan struct {
	PlanID    string    `json:"plan_id"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
	Product   string    `json:"product"`
	Mode      string    `json:"mode"`
	ProjectID string    `json:"project_id"`

	VM      VMSpec      `json:"vm"`
	Network NetworkSpec `json:"network"`
	Ports   []int       `json:"ports,omitempty"` // product ports to open in the SG
	// PortsSource is the source the rules of Ports let in (P5); empty in
	// plans saved before 1.7: 0.0.0.0/0, as they were made.
	PortsSource     string           `json:"ports_source,omitempty"`
	SSH             SSHSpec          `json:"ssh"`
	Cost            pricing.Estimate `json:"cost"`
	Warnings        []string         `json:"warnings"`
	ComposeRequired bool             `json:"compose_required"`

	// Owned are the VMs the folder's state records (D73): Apply adopts a VM
	// with the plan's name only if it is one of them or was made after the
	// plan (a lost answer of its create). Filled by the caller, not saved.
	Owned []string `json:"-"`
	// FloatingIPName, when set, is the name Apply gives the VM's floating
	// IP instead of the plan's own: a mark of the folder already holds that
	// one — a person said yes to one more while the first may still come
	// (floatingip.NameFor). Not saved: the folder's state tells it.
	FloatingIPName string `json:"-"`
	// RecordedFIPID, when set, is the evo-owned floating IP resource ID already
	// recorded in local state for this plan's VM from an earlier apply whose
	// address or attachment was still pending: Apply checks and finishes this
	// resource instead of sending a second POST /floating-ips. RecordedFIPVMID
	// binds that ID to the VM recorded under this plan so another VM cannot
	// inherit it. RecordedFIPOwned records whether local state carries explicit
	// evo provenance proof for RecordedFIPID.
	RecordedFIPID              string `json:"-"`
	RecordedFIPVMID            string `json:"-"`
	RecordedFIPOwned           bool   `json:"-"`
	RecordedFIPExplicitForeign bool   `json:"-"`
	RecordedFIPConflict        bool   `json:"-"`
	// ExplicitForeignFIPs carries explicit floating_ip_owned=false prohibitions
	// recorded for VMs in this project regardless of plan_id so a new plan
	// adopting a VM never promotes an explicitly non-owned address to evo-owned.
	ExplicitForeignFIPs []ExplicitForeignFIP `json:"-"`
	// ProvenOwnedFIPs carries floating IP UUIDs previously created and recorded
	// with floating_ip_owned=true for this VM in the same project, so ownership
	// survives a plan_id change only for exact proven UUIDs (never by name).
	ProvenOwnedFIPs []string `json:"-"`
	// RequireFIPCreationProof requires positive creation proof (recorded owned
	// UUID, ProvenOwnedFIPs, or a matching create receipt) before marking an
	// already-attached floating IP as evo-owned. Always set by deploy_apply.
	RequireFIPCreationProof bool `json:"-"`
	// PendingFIPID tracks a floating IP ID for resuming an unfinished apply
	// without granting automatic evo release provenance (e.g. an older plan's
	// attach_fip_id or an attaching external address).
	PendingFIPID   string `json:"-"`
	PendingFIPVMID string `json:"-"`
	// ExpectedFIPAction ("attached", "reuse", or "create") and ExpectedFIPID
	// carry the floating IP action confirmed at preview/preflight all the way
	// to the attach/reserve point so attached/reuse never silently escalates.
	ExpectedFIPAction string `json:"-"`
	ExpectedFIPID     string `json:"-"`
	// LostFIPs are the unresolved create receipts of this VM in the folder.
	LostFIPs []state.LostFloatingIP `json:"-"`
	// AllLostFIPs holds all unresolved floating IP receipts in the folder's
	// state snapshot for free-name collision checks before reserving a FIP.
	AllLostFIPs []state.LostFloatingIP `json:"-"`

	// Internal fields needed by Apply (persisted, no secrets).
	ComposeFile string            `json:"compose_file,omitempty"`
	MetaFields  []string          `json:"meta_fields,omitempty"` // image_metadata password fields generated at apply (older plans: also name/hostname/public_key)
	MetaStatic  map[string]string `json:"meta_static,omitempty"` // image_metadata fields sent verbatim (no generated password; the caller's image_metadata values as given)
	PublicKey   string            `json:"public_key,omitempty"`  // user public key (safe to persist)
	// Access provenance persisted at plan time (no secrets).
	CallerSSHKey         bool     `json:"caller_ssh_key,omitempty"`
	SSHKeyFingerprint    string   `json:"ssh_key_fingerprint,omitempty"`
	SSHKeyFields         []string `json:"ssh_key_fields,omitempty"`
	SSHKeyFieldsComplete bool     `json:"ssh_key_fields_complete,omitempty"`
	MetaSchemaVerified   bool     `json:"meta_schema_verified,omitempty"`
	CallerMetaKey        bool     `json:"caller_meta_key,omitempty"`
	CallerMetaPassword   bool     `json:"caller_meta_password,omitempty"`
	SensitiveFields      []string `json:"sensitive_fields,omitempty"`
	// UserKeysHash is the hash of the keys of .evo/user_authorized_keys the
	// plan showed (user_ssh_keys): deploy_apply appends the keys it reads
	// then only when they are these (R-68, as compose_hash for deploy).
	UserKeysHash string      `json:"user_keys_hash,omitempty"`
	SourceParams Params      `json:"source_params,omitempty"` // the request that produced this plan (for patch/re-plan)
	FIPPreview   *FIPPreview `json:"fip_preview,omitempty"`   // last observed floating IP preview for CLI re-confirmation
}

// newPlanID returns a short random plan identifier.
func newPlanID() string {
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	return "plan-" + hex.EncodeToString(b)
}

// plansPath is the directory plans are stored in.
func plansPath(stateDir string) string {
	return filepath.Join(config.DataDir(stateDir), "plans")
}

// plansDir returns the directory plans are stored in, creating it.
func plansDir(stateDir string) (string, error) {
	dir := plansPath(stateDir)
	if err := config.MkdirPrivate(dir); err != nil {
		return "", err
	}
	return dir, nil
}

// LockApply takes the lock of applying a plan's VM (project and VM name),
// across processes: two deploy_apply calls at once each saw the VM
// without a floating IP and reserved one, leaving a second billed address
// (break r3a R3A-3). The second call is refused at once instead of
// waiting minutes; called again after the first ends, it adopts the VM.
func LockApply(stateDir string, p *Plan) (unlock func(), err error) {
	dir, err := plansDir(stateDir)
	if err != nil {
		return nil, err
	}
	sum := sha256.Sum256([]byte(p.ProjectID + "/" + p.VM.Name))
	unlock, err = state.FileLock(filepath.Join(dir, "apply-"+hex.EncodeToString(sum[:8])+".lock"), 0)
	if errors.Is(err, state.ErrFileLocked) {
		return nil, fmt.Errorf("another deploy_apply for VM %q is running; wait for it to finish, then call deploy_apply again (the VM is adopted, not recreated)", p.VM.Name)
	}
	return unlock, err
}

// Save writes a plan to disk and returns its path.
func Save(stateDir string, p *Plan) error {
	dir, err := plansDir(stateDir)
	if err != nil {
		return err
	}
	data, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	// The rename replaces a link in a cloned .evo/, not its target (R-67).
	return config.WriteFileAtomic(filepath.Join(dir, p.PlanID+".json"), data, 0o600)
}

// validPlanID reports whether id is what newPlanID makes. The id comes from
// the MCP client and becomes a file name: nothing else may reach the path.
func validPlanID(id string) bool {
	const prefix = "plan-"
	if !strings.HasPrefix(id, prefix) || len(id) != len(prefix)+12 {
		return false
	}
	_, err := hex.DecodeString(id[len(prefix):])
	return err == nil
}

// Load reads a plan by id, enforcing the TTL; a plan without one is
// expired. It only reads: deploy_apply
// loads the plan for its preview before consent (B12-8), and a read-only
// server reads a base_plan_id, so no directory is made here.
func Load(stateDir, planID string) (*Plan, error) {
	return LoadFor(stateDir, planID, nil)
}

// LoadFor admits the identity in the saved document before decoding any of
// its parameters or reporting its expiry. A nil predicate is unrestricted.
func LoadFor(stateDir, planID string, admits func(string) bool) (*Plan, error) {
	if !validPlanID(planID) {
		return nil, fmt.Errorf(i18n.T("plan %q not found: a plan_id looks like plan-0123456789ab (run deploy_plan to get one)", "план %q не найден: plan_id выглядит как plan-0123456789ab (его выдаёт deploy_plan)"), planID)
	}
	read := os.ReadFile
	if admits != nil {
		read = config.ReadFileNoFollow
	}
	data, err := read(filepath.Join(plansPath(stateDir), planID+".json"))
	if err != nil {
		return nil, planNotFound(planID)
	}
	if admits != nil {
		var owner struct {
			PlanID    string `json:"plan_id"`
			ProjectID string `json:"project_id"`
		}
		if json.Unmarshal(data, &owner) != nil || owner.PlanID != planID || !admits(owner.ProjectID) {
			return nil, planNotFound(planID)
		}
	}
	var p Plan
	if err := json.Unmarshal(data, &p); err != nil {
		if admits != nil {
			return nil, planNotFound(planID)
		}
		return nil, fmt.Errorf(i18n.T("plan %q is corrupt: %w", "план %q повреждён: %w"), planID, err)
	}
	if admits != nil {
		p.ProjectID = projectscope.Canonical(p.ProjectID)
	}
	// deploy_plan sets expires_at on every plan it saves: a plan without it
	// came from elsewhere (a repository with .evo/ in it) and is refused as
	// expired (audit Fable 1.8, FB180-7).
	if p.ExpiresAt.IsZero() {
		return nil, fmt.Errorf(i18n.T("plan %q has no expires_at: deploy_plan did not make it; run deploy_plan again",
			"у плана %q нет expires_at: его составил не deploy_plan; снова выполните deploy_plan"), planID)
	}
	if time.Now().After(p.ExpiresAt) {
		return nil, fmt.Errorf(i18n.T("plan %q expired at %s; run deploy_plan again",
			"срок действия плана %q истёк %s. Снова выполните deploy_plan"), planID, p.ExpiresAt.Format(time.RFC3339))
	}
	return &p, nil
}

func planNotFound(planID string) error {
	return fmt.Errorf(i18n.T("plan %q not found (it may have expired; run deploy_plan again)", "план %q не найден (возможно, истёк срок; снова выполните deploy_plan)"), planID)
}

// Gone reports whether planID has the form of a plan's id and no plan file:
// the plan was applied and deleted, or never was. A plan that is there —
// expired, corrupt, without its term — is not gone: Load says what is
// wrong with it.
func Gone(stateDir, planID string) bool {
	if !validPlanID(planID) {
		return false
	}
	_, err := os.Stat(filepath.Join(plansPath(stateDir), planID+".json"))
	return os.IsNotExist(err)
}

// Delete removes a plan file (best-effort; called after a successful apply).
func Delete(stateDir, planID string) {
	if !validPlanID(planID) {
		return
	}
	dir, err := plansDir(stateDir)
	if err != nil {
		return
	}
	_ = os.Remove(filepath.Join(dir, planID+".json"))
}

// MaterialDigest returns a deterministic SHA-256 hex digest of the plan's
// material execution parameters (canonical project, plan ID, VM, flavor,
// image, zone, disk, network, ports, SSH/metadata, compose, and cost),
// excluding ephemeral runtime state and embedded FIPPreview.
func (p *Plan) MaterialDigest() string {
	if p == nil {
		return ""
	}
	sortedInts := func(in []int) []int {
		if len(in) == 0 {
			return nil
		}
		out := slices.Clone(in)
		slices.Sort(out)
		return out
	}
	sortedStrings := func(in []string) []string {
		if len(in) == 0 {
			return nil
		}
		out := slices.Clone(in)
		slices.Sort(out)
		return out
	}
	payload := struct {
		PlanID             string            `json:"plan_id"`
		ProjectID          string            `json:"project_id"`
		Product            string            `json:"product"`
		Mode               string            `json:"mode"`
		VM                 VMSpec            `json:"vm"`
		Network            NetworkSpec       `json:"network"`
		Ports              []int             `json:"ports,omitempty"`
		PortsSource        string            `json:"ports_source,omitempty"`
		SSH                SSHSpec           `json:"ssh"`
		Cost               pricing.Estimate  `json:"cost"`
		ComposeRequired    bool              `json:"compose_required"`
		ComposeFile        string            `json:"compose_file,omitempty"`
		MetaFields         []string          `json:"meta_fields,omitempty"`
		MetaStatic         map[string]string `json:"meta_static,omitempty"`
		PublicKey          string            `json:"public_key,omitempty"`
		CallerSSHKey       bool              `json:"caller_ssh_key,omitempty"`
		SSHKeyFingerprint  string            `json:"ssh_key_fingerprint,omitempty"`
		SSHKeyFields       []string          `json:"ssh_key_fields,omitempty"`
		MetaSchemaVerified bool              `json:"meta_schema_verified,omitempty"`
		CallerMetaKey      bool              `json:"caller_meta_key,omitempty"`
		CallerMetaPassword bool              `json:"caller_meta_password,omitempty"`
		SensitiveFields    []string          `json:"sensitive_fields,omitempty"`
		UserKeysHash       string            `json:"user_keys_hash,omitempty"`
	}{
		PlanID:             p.PlanID,
		ProjectID:          projectscope.Canonical(p.ProjectID),
		Product:            p.Product,
		Mode:               p.Mode,
		VM:                 p.VM,
		Network:            p.Network,
		Ports:              sortedInts(p.Ports),
		PortsSource:        p.PortsSource,
		SSH:                p.SSH,
		Cost:               p.Cost,
		ComposeRequired:    p.ComposeRequired,
		ComposeFile:        p.ComposeFile,
		MetaFields:         sortedStrings(p.MetaFields),
		MetaStatic:         p.MetaStatic,
		PublicKey:          p.PublicKey,
		CallerSSHKey:       p.CallerSSHKey,
		SSHKeyFingerprint:  p.SSHKeyFingerprint,
		SSHKeyFields:       sortedStrings(p.SSHKeyFields),
		MetaSchemaVerified: p.MetaSchemaVerified,
		CallerMetaKey:      p.CallerMetaKey,
		CallerMetaPassword: p.CallerMetaPassword,
		SensitiveFields:    sortedStrings(p.SensitiveFields),
		UserKeysHash:       p.UserKeysHash,
	}
	b, _ := json.Marshal(payload)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:16])
}

// ExplicitForeignFIP records a (VMID, FIPID) pair explicitly marked
// floating_ip_owned=false in local state for the same project.
type ExplicitForeignFIP struct {
	VMID  string
	FIPID string
}

// FIPPreview persists the last observed floating IP / VM preview choice for a
// plan so a subsequent CLI process can explicitly confirm the updated selection
// (bound to project, plan, material plan digest, VM action, and chosen FIP)
// and re-check cloud state right before any write.
type FIPPreview struct {
	PlanID         string    `json:"plan_id"`
	ProjectID      string    `json:"project_id"`
	PlanDigest     string    `json:"plan_digest,omitempty"`
	Sig            string    `json:"sig"`
	Name           string    `json:"name,omitempty"`
	ID             string    `json:"id,omitempty"`
	TargetVMID     string    `json:"target_vm_id,omitempty"`
	VMAction       string    `json:"vm_action,omitempty"`
	FIPAction      string    `json:"fip_action,omitempty"`
	Reused         bool      `json:"reused,omitempty"`
	Attached       bool      `json:"attached,omitempty"`
	Foreign        bool      `json:"foreign,omitempty"`
	RequireToken   bool      `json:"require_token,omitempty"`
	OmitPreviewKey bool      `json:"omit_preview_key,omitempty"`
	Token          string    `json:"token"`
	Nonce          string    `json:"nonce,omitempty"`
	ExpiresAt      time.Time `json:"expires_at"`
}

// SaveFIPPreview records the scoped floating IP preview inside the saved plan
// file (refusing symlinks on read and replacing atomically on write) so Delete
// removes the preview along with the plan file.
func SaveFIPPreview(stateDir string, p FIPPreview) error {
	if !validPlanID(p.PlanID) || p.Sig == "" || p.Token == "" || p.ExpiresAt.IsZero() {
		return fmt.Errorf(i18n.T("invalid floating IP preview for plan %q", "некорректное превью floating IP для плана %q"), p.PlanID)
	}
	data, err := config.ReadFileNoFollow(filepath.Join(plansPath(stateDir), p.PlanID+".json"))
	if err != nil {
		return err
	}
	var plan Plan
	if err := json.Unmarshal(data, &plan); err != nil {
		return err
	}
	p.ProjectID = projectscope.Canonical(p.ProjectID)
	if plan.PlanID != p.PlanID || projectscope.Canonical(plan.ProjectID) != p.ProjectID {
		return fmt.Errorf(i18n.T("floating IP preview does not match plan %q", "превью floating IP не соответствует плану %q"), p.PlanID)
	}
	digest := plan.MaterialDigest()
	if p.PlanDigest != "" && p.PlanDigest != digest {
		return fmt.Errorf(i18n.T("plan %q changed before saving floating IP preview", "план %q изменился до сохранения превью floating IP"), p.PlanID)
	}
	p.PlanDigest = digest
	cp := p
	plan.FIPPreview = &cp
	return Save(stateDir, &plan)
}

// ClearFIPPreview removes any persisted FIPPreview from the saved plan file
// once that preview has been consumed by a confirmed execution (for example,
// when a plan creates a VM and stays on disk for a wait=false continuation).
func ClearFIPPreview(stateDir, planID string) {
	if !validPlanID(planID) {
		return
	}
	data, err := config.ReadFileNoFollow(filepath.Join(plansPath(stateDir), planID+".json"))
	if err != nil {
		return
	}
	var plan Plan
	if json.Unmarshal(data, &plan) != nil || plan.FIPPreview == nil {
		return
	}
	plan.FIPPreview = nil
	_ = Save(stateDir, &plan)
}

// LoadFIPPreview loads the scoped floating IP preview record embedded in
// planID for projectID when it exists, matches the plan's material parameters,
// and has not expired.
func LoadFIPPreview(stateDir, planID, projectID string) (FIPPreview, bool) {
	if !validPlanID(planID) {
		return FIPPreview{}, false
	}
	data, err := config.ReadFileNoFollow(filepath.Join(plansPath(stateDir), planID+".json"))
	if err != nil {
		return FIPPreview{}, false
	}
	var plan Plan
	if json.Unmarshal(data, &plan) != nil || plan.FIPPreview == nil {
		return FIPPreview{}, false
	}
	wantProject := projectscope.Canonical(projectID)
	if plan.PlanID != planID || projectscope.Canonical(plan.ProjectID) != wantProject {
		return FIPPreview{}, false
	}
	p := *plan.FIPPreview
	if p.PlanID != planID || projectscope.Canonical(p.ProjectID) != wantProject {
		return FIPPreview{}, false
	}
	if p.PlanDigest == "" || p.PlanDigest != plan.MaterialDigest() {
		return FIPPreview{}, false
	}
	if p.Sig == "" || p.Token == "" || p.ExpiresAt.IsZero() || !clock.Now().Before(p.ExpiresAt) {
		return FIPPreview{}, false
	}
	return p, true
}
