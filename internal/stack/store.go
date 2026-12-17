// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package stack is a crank-driven, disk-persisted orchestrator for multi-resource
// Cloud.ru "stacks" (PG + VM + NLB + secrets + S3 in one declarative manifest).
//
// WHY: an agent that creates 8 services by calling ~20 tools in ONE reasoning
// turn accumulates the whole tool-call history in its context and blows the
// per-turn trajectory/context limit ("couldn't generate a response") — worse on
// small-context LLMs. This module moves the execution loop OUT of the agent: the
// agent submits a manifest (stack_apply) and then polls a COMPACT status
// (stack_status). The agent's context stays O(1) regardless of stack size.
//
// The MCP server is spawned per stdio call (no daemon), so the orchestrator is a
// RESUMABLE STATE MACHINE persisted to disk: each stack_status call is one "crank"
// that loads state, advances as far as it can (poll in-flight async ops, start
// ready steps), saves, and returns. State lives on disk, so it survives agent
// context loss (/new, compaction, a different LLM) — just re-poll the job_id.
package stack

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// --- Manifest (desired state) ---

type Manifest struct {
	Name     string        `json:"name"`
	VPC      *VPCSpec      `json:"vpc,omitempty"`
	Postgres *PGSpec       `json:"postgres,omitempty"`
	Kafka    *KafkaSpec    `json:"kafka,omitempty"`
	Redis    *RedisSpec    `json:"redis,omitempty"`
	K8s      *K8sSpec      `json:"k8s,omitempty"`
	Registry *RegistrySpec `json:"registry,omitempty"`
	SNAT     *SNATSpec     `json:"snat,omitempty"`
	VM       *VMSpec       `json:"vm,omitempty"`
	NLB      *NLBSpec      `json:"nlb,omitempty"`
	DNS      *DNSSpec      `json:"dns,omitempty"`
	Secrets  []SecretSpec  `json:"secrets,omitempty"`
	S3       []S3Spec      `json:"s3,omitempty"`
}

// VPCSpec creates a Virtual Private Cloud (free). Async.
type VPCSpec struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
}

// K8sSpec creates a Managed Kubernetes cluster (billable, about 10 min). Async;
// readiness = k8s_get status RUNNING. cluster_sa_id/subnet auto-resolve.
type K8sSpec struct {
	Name            string `json:"name"`
	Version         string `json:"version,omitempty"`
	Flavor          string `json:"flavor,omitempty"` // control-plane flavor
	CPU             int    `json:"cpu,omitempty"`
	RAM             int    `json:"ram_gb,omitempty"`
	MasterCount     int    `json:"master_count,omitempty"` // 1|3|5
	KubeAPIInternet bool   `json:"kube_api_internet,omitempty"`
}

// KafkaSpec creates a Managed Kafka cluster (billable, async; ready = READY).
type KafkaSpec struct {
	Name       string `json:"name"`
	VersionID  string `json:"version_id,omitempty"`
	SpecID     string `json:"specification_id,omitempty"`
	CPU        int    `json:"cpu,omitempty"`
	RAM        int    `json:"ram,omitempty"`
	StorageGiB int    `json:"storage_gib,omitempty"`
	Brokers    int    `json:"brokers,omitempty"`
	UIEnabled  bool   `json:"ui_enabled,omitempty"`
}

// RedisSpec creates a Managed Redis cluster (billable, async; ready = READY).
type RedisSpec struct {
	Name      string `json:"name"`
	VersionID string `json:"version_id,omitempty"`
	SpecID    string `json:"specification_id,omitempty"`
	CPU       int    `json:"cpu,omitempty"`
	RAM       int    `json:"ram,omitempty"`
	StorageGB int    `json:"storage_gb,omitempty"`
	Shards    int    `json:"shards,omitempty"`
	Replicas  int    `json:"replicas,omitempty"`
	Type      string `json:"type,omitempty"` // STANDALONE | MASTER_REPLICA
}

// RegistrySpec creates an Artifact Registry (billable). Async.
type RegistrySpec struct {
	Name   string `json:"name"`
	Type   string `json:"registry_type,omitempty"` // DOCKER default
	Public bool   `json:"public,omitempty"`
	Tariff string `json:"tariff,omitempty"`
}

// SNATSpec creates a SNAT gateway (billable) so private-subnet nodes get
// outbound internet. Synchronous.
type SNATSpec struct {
	Name string `json:"name"`
	Zone string `json:"zone,omitempty"` // default = configured region
}

// DNSSpec points a domain record at the stack's load balancer (or an explicit
// value). If Target=="lb" (default), the record value is the LB's external IP,
// resolved at run time — giving partners a URL instead of a raw IP.
type DNSSpec struct {
	ZoneID     string `json:"zone_id"`               // public zone id (from dns_zones)
	Name       string `json:"name"`                  // record name / subdomain
	RecordType string `json:"record_type,omitempty"` // default "a"
	Target     string `json:"target,omitempty"`      // "lb" (default) → LB external IP, else literal value
	TTL        int    `json:"ttl,omitempty"`
}

type PGSpec struct {
	Name          string `json:"name"`
	SpecID        string `json:"specification_id,omitempty"`
	CPU           int    `json:"cpu,omitempty"`
	RAM           int    `json:"ram,omitempty"`
	StorageGB     int    `json:"storage_gb,omitempty"`
	NoBackup      bool   `json:"no_backup,omitempty"`
	InitialDBName string `json:"initial_database,omitempty"`
}

type VMSpec struct {
	Name    string `json:"name"`
	Private bool   `json:"private,omitempty"` // no public IP → regular interface (NLB target)
	Flavor  string `json:"flavor,omitempty"`
	// Image and Zone: a name or UUID each; stack_plan resolves them to
	// UUIDs (default: the server's CLOUDRU_IMAGE_ID and CLOUDRU_REGION).
	// Without them every stack with a VM failed on its vm step, after the
	// earlier steps were created (release audit, L-36).
	Image string `json:"image,omitempty"`
	Zone  string `json:"zone,omitempty"`
}

type NLBSpec struct {
	Name       string `json:"name"`
	Port       int    `json:"port"`
	TargetPort int    `json:"target_port,omitempty"`
	External   bool   `json:"external,omitempty"`
	// Target is a logical ref to a step in this manifest, e.g. "vm".
	Target string `json:"target,omitempty"`
}

type SecretSpec struct {
	Path  string `json:"path"`
	Value string `json:"value"`
}

type S3Spec struct {
	Bucket  string `json:"bucket"`
	Key     string `json:"key"`
	Content string `json:"content"`
}

// --- Job (runtime state, persisted) ---

// Step is one unit of work. Args may contain "$stepkey" string placeholders that
// the runner substitutes from Outputs at execution time (e.g. tg's vm_id="$vm").
type Step struct {
	Key       string         `json:"key"`  // unique: postgres, vm, tg, lb, secret:0, s3:0
	Tool      string         `json:"tool"` // handler name to invoke
	Args      map[string]any `json:"args"`
	DependsOn []string       `json:"depends_on,omitempty"`
	// async handling
	PollTool  string `json:"poll_tool,omitempty"`  // operation-poll tool for ReadyKind "op" (lb_operation/vpc_operation/…)
	ReadyKind string `json:"ready_kind,omitempty"` // "" (sync) | "op" (poll operation) | "status" (poll a get tool for a ready status)
	// ReadyKind "status": poll StatusTool({StatusArg: id}) until StatusField matches ReadyValue
	StatusTool  string `json:"status_tool,omitempty"`  // pg_get / k8s_get
	StatusArg   string `json:"status_arg,omitempty"`   // id arg name: cluster_id
	StatusField string `json:"status_field,omitempty"` // "status"
	ReadyValue  string `json:"ready_value,omitempty"`  // "READY" / "RUNNING" (exact service status)
	// runtime
	Status     string `json:"status"` // pending|running|waiting|done|error
	OpID       string `json:"op_id,omitempty"`
	ResourceID string `json:"resource_id,omitempty"`
	// VMRequest identifies the VM create whose reply may have been lost.
	VMRequest string `json:"vm_request,omitempty"`
	Attempts  int    `json:"attempts,omitempty"` // create retries used (transient-error tolerance)
	// ReadAttempts counts retries of pre-write read failures before any write
	// left the client, kept separate from Attempts so MayHaveCreated stays false.
	ReadAttempts int `json:"read_attempts,omitempty"`
	// RefusedAttempts counts writes the API definitely refused (e.g. 403/429/4xx
	// other than 408) without creating a resource, kept separate from Attempts so
	// MayHaveCreated stays false.
	RefusedAttempts int `json:"refused_attempts,omitempty"`
	// WriteSent marks that at least one write request left the client for this step.
	WriteSent bool `json:"write_sent,omitempty"`
	// UnknownOutcome marks a sent write whose outcome is unknown (e.g. 408, 5xx,
	// dropped connection); subsequent polls only read/reconcile without re-POSTing.
	UnknownOutcome bool `json:"unknown_outcome,omitempty"`
	// AmbiguousOutcome marks that reconciliation saw multiple live candidates
	// for this step's target name. Once observed, name-only lookup may never
	// auto-assign a ResourceID or auto-delete a candidate on later cranks or
	// stack_destroy; only an authoritative binding (known ResourceID or
	// VMRequest) can identify the step's own resource.
	AmbiguousOutcome bool `json:"ambiguous_outcome,omitempty"`
	// IntentID binds a network create step to the local intent receipt opened
	// when its write was sent, so stack_destroy can reliably match doctor or
	// direct delete outcomes back to this step across restarts.
	IntentID string `json:"intent_id,omitempty"`
	// Missing counts the cranks that did not find the step's resource by
	// its id while the step waits, since MissingSince, the first of them; a
	// read that finds it resets both. A read right after a create may lag,
	// so a miss is not the resource gone (Астра, #1829, #1830).
	Missing      int       `json:"missing,omitempty"`
	MissingSince time.Time `json:"missing_since,omitzero"`
	Detail       string    `json:"detail,omitempty"`
	// Reason is the class of what ended the step in error, a code of
	// internal/errors (the reason its tool answered, or the cloud's
	// failure): stack_status names it in error_reasons (G140-5).
	Reason string `json:"reason,omitempty"`
	// Interrupted marks a create cut off by a cancelled call: it may have
	// reached the cloud, so the next crank looks for the resource before
	// creating it again.
	Interrupted bool `json:"interrupted,omitempty"`
	// StartedAt is when the step first called its create tool. A VM found by
	// name counts as the step's own only if it was created after it, so a
	// user's VM with the same name is never adopted (and never destroyed).
	StartedAt time.Time `json:"started_at,omitempty"`
}

// VMAccess binds the opaque ID of a step’s access file to the creating principal.
type VMAccess struct {
	ID    string `json:"id"`
	Owner string `json:"owner"`
}

// StepCleanupState persists residual cleanup information (such as retained or
// unverified floating IPs, or versioned S3 delete markers) across stack_destroy
// restarts so retries and status checks preserve warnings and pending cleanup.
type StepCleanupState struct {
	RetainedFIPIDs     []string `json:"retained_fip_ids,omitempty"`
	RetainedFIPUnknown bool     `json:"retained_fip_unknown,omitempty"`
	DeleteMarker       bool     `json:"delete_marker,omitempty"`
	Warning            string   `json:"warning,omitempty"`
}

// DeleteMarkerSteps returns the step keys and billing warnings for S3 steps
// where s3_rm placed a delete marker in a versioned bucket, ordered by the
// job's steps (then lexicographically for any unlisted keys).
func (j *Job) DeleteMarkerSteps() (steps, warnings []string) {
	if j == nil || len(j.CleanupState) == 0 {
		return nil, nil
	}
	seen := make(map[string]bool, len(j.CleanupState))
	add := func(key string, st StepCleanupState) {
		if !st.DeleteMarker || seen[key] {
			return
		}
		seen[key] = true
		steps = append(steps, key)
		w := strings.TrimSpace(st.Warning)
		if w == "" {
			w = i18n.Tf(
				"object removal placed a delete marker for %s in a versioned bucket; earlier object versions remain stored and billed.",
				"удаление объекта установило delete marker для %s в версионируемом бакете; прежние версии объекта сохранены и продолжают тарифицироваться.",
				key,
			)
		}
		warnings = append(warnings, w)
	}
	for _, s := range j.Steps {
		if st, ok := j.CleanupState[s.Key]; ok {
			add(s.Key, st)
		}
	}
	var extra []string
	for k, st := range j.CleanupState {
		if st.DeleteMarker && !seen[k] {
			extra = append(extra, k)
		}
	}
	for i := 0; i < len(extra); i++ {
		for k := i + 1; k < len(extra); k++ {
			if extra[k] < extra[i] {
				extra[i], extra[k] = extra[k], extra[i]
			}
		}
	}
	for _, k := range extra {
		add(k, j.CleanupState[k])
	}
	return steps, warnings
}

type Job struct {
	ID       string   `json:"id"`
	Manifest Manifest `json:"manifest"`
	Status   string   `json:"status"` // running|done|error|destroying|destroyed
	// passwords are the VM passwords evo made in this crank, by step: the
	// answer of the crank shows them once (Compact), the job file never
	// holds them (FB121-7).
	passwords map[string]string
	// VMAccess maps VM steps to the receipts recovered by later polls.
	VMAccess map[string]VMAccess `json:"vm_access,omitempty"`
	// ProjectID is the Cloud.ru project the stack was planned in: its step
	// tools run in the server's project, so apply, status and destroy refuse
	// a server on another one. Empty in jobs from older versions.
	ProjectID string            `json:"project_id,omitempty"`
	Steps     []*Step           `json:"steps"`
	Outputs   map[string]string `json:"outputs"` // stepkey -> resource id; plus extras like lb_external_ip
	Error     string            `json:"error,omitempty"`
	// Deleting are the steps whose deletion the last stack_destroy saw
	// accepted but not finished (Postgres, NLB, …): the job is not done
	// with until a destroy finds them gone.
	Deleting []string `json:"deleting,omitempty"`
	// CleanupPending are the steps whose nested destroy finished deleting the
	// primary resource (such as a VM) but left residual or unverified cleanup
	// pending (such as a retained floating IP or a failed floating IP list).
	CleanupPending []string `json:"cleanup_pending,omitempty"`
	// CleanupState holds per-step continuation state (such as retained floating
	// IP IDs or unknown FIP inventory) for steps in CleanupPending.
	CleanupState map[string]StepCleanupState `json:"cleanup_state,omitempty"`
}

// Teardown states of a job. StatusDeleting: a stack_destroy deleted what
// it could and the cloud is still deleting the steps in Deleting; the job
// holds resources until a destroy finds them gone. StatusCleanupPending: the
// primary resources were deleted, but residual cleanup (such as retained or
// unverified floating IPs) remains pending. StatusDestroyed: all of them are
// gone. Jobs saved by 1.8.0-rc.1 and earlier say destroyed with Deleting not
// empty: that is StatusDeleting (D96).
const (
	StatusDeleting       = "deleting"
	StatusCleanupPending = "cleanup_pending"
	StatusDestroyed      = "destroyed"
)

// TeardownStatus is the status a stack_destroy leaves: destroyed only when
// nothing is still being deleted and no cleanup remains pending (axis 3 of CLAUDE.md §6).
func TeardownStatus(deleting, cleanupPending []string) string {
	if len(deleting) > 0 {
		return StatusDeleting
	}
	if len(cleanupPending) > 0 {
		return StatusCleanupPending
	}
	return StatusDestroyed
}

// CleanupStillPending reports a teardown with pending residual cleanup.
func (j *Job) CleanupStillPending() bool {
	return j.Status == StatusCleanupPending || len(j.CleanupPending) > 0
}

// DeletionsPending reports a teardown the cloud has not finished.
func (j *Job) DeletionsPending() bool {
	return j.Status == StatusDeleting || j.Status == StatusCleanupPending ||
		(j.Status == StatusDestroyed && (len(j.Deleting) > 0 || len(j.CleanupPending) > 0))
}

// Destroyed reports a teardown that is finished: nothing of the job is left.
func (j *Job) Destroyed() bool {
	return j.Status == StatusDestroyed && len(j.Deleting) == 0 && len(j.CleanupPending) == 0
}

// Planned reports a job stack_plan made and stack_apply has not started.
func (j *Job) Planned() bool { return j.Status == "planned" }

// Done reports a job whose steps are all done: stack_apply has nothing
// left to create.
func (j *Job) Done() bool { return j.Status == "done" }

// Running reports a job stack_apply started whose steps are not all done.
func (j *Job) Running() bool { return j.Status == "running" }

// Failed reports a job a step ended in error.
func (j *Job) Failed() bool { return j.Status == "error" }

// SecretsDeleted reports a teardown that deleted the job's secrets: they
// are deleted at once, so a job being deleted holds them no more; a failed
// deletion (destroy_failed) may still hold them.
func (j *Job) SecretsDeleted() bool {
	return j.Status == StatusDestroyed || j.Status == StatusDeleting || j.Status == StatusCleanupPending
}

// TornDown reports a job stack_destroy has run on, finished or not.
func (j *Job) TornDown() bool {
	return j.Status == StatusDestroyed || j.Status == StatusDeleting || j.Status == StatusCleanupPending || j.Status == "destroy_failed"
}

// --- Persistence ---

// jobsDir is ~/.evo/stack-jobs. Without a home directory it is an error, not
// a path relative to the working directory: job files hold the manifest's
// secret values, and the working directory may be a repository.
func jobsDir() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return "", errors.New(i18n.T("no home directory (HOME is not set) for the stack jobs (~/.evo/stack-jobs)",
			"нет домашнего каталога (HOME не задан) для заданий стека (~/.evo/stack-jobs)"))
	}
	data := config.DataDir(home)
	jobs := filepath.Join(data, "stack-jobs")
	// Reject links before taking a lock or opening a job, including on reads.
	for _, dir := range []string{data, jobs} {
		st, err := os.Lstat(dir)
		if os.IsNotExist(err) {
			break
		}
		if err != nil {
			return "", err
		}
		if !st.IsDir() {
			return "", fmt.Errorf(i18n.T("%s must be a directory, not a link or file", "%s должен быть каталогом, а не ссылкой или файлом"), dir)
		}
	}
	return jobs, nil
}

func newID() string {
	b := make([]byte, 5)
	_, _ = rand.Read(b)
	return "stk-" + hex.EncodeToString(b)
}

// OrphanRef summarizes a prior stack job of the same name that still holds
// created resources (used to warn about duplicate-billing risk at plan time).
type OrphanRef struct {
	JobID     string   `json:"job_id"`
	Status    string   `json:"status"`
	Resources []string `json:"resources"`
}

// FindResourcefulJobs scans persisted jobs for OTHER jobs of the same stack name
// that still hold created resources (status != destroyed). Re-planning while one
// exists risks duplicate billable resources (a failed job leaves e.g. a Postgres
// cluster; a fresh apply creates a second) — the caller surfaces these so the
// the user can stack_destroy the old job first.
func FindResourcefulJobs(name, excludeID string, admit ...func(string) bool) []OrphanRef {
	dir, err := jobsDir()
	if err != nil {
		return nil
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []OrphanRef
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if id == excludeID {
			continue
		}
		j, err := LoadJob(id)
		if err != nil || (len(admit) > 0 && !admit[0](j.ProjectID)) || j.Manifest.Name != name || j.Destroyed() {
			continue
		}
		var res []string
		for _, st := range j.Steps {
			if st.ResourceID != "" {
				res = append(res, orphanResource(st.Key, st.ResourceID))
			} else if st.AmbiguousOutcome {
				res = append(res, st.Key+"=ambiguous")
			} else if st.UnknownOutcome {
				res = append(res, st.Key+"=unknown")
			}
		}
		if len(res) > 0 {
			out = append(out, OrphanRef{JobID: id, Status: j.Status, Resources: res})
		}
	}
	return out
}

// orphanResource formats a machine-readable "step=resource_id" entry for
// OrphanRef.Resources, preserving the raw cloud resource ID for JSON
// compatibility (marked in stack_plan's _untrusted; CLI tables sanitize cells).
func orphanResource(stepKey, resourceID string) string {
	var b strings.Builder
	b.Grow(len(stepKey) + 1 + len(resourceID))
	b.WriteString(stepKey)
	b.WriteByte('=')
	b.WriteString(resourceID)
	return b.String()
}

// MayHaveCreated reports whether the step may have made its resource: it
// holds an id or op, was interrupted mid-create, left an unknown write outcome,
// or used a non-refused write attempt. A write the cloud definitely refused
// (403/429/4xx other than 408) records WriteSent/RefusedAttempts without
// making MayHaveCreated true.
func (st *Step) MayHaveCreated() bool {
	if st.ResourceID != "" || st.Interrupted || st.UnknownOutcome || st.AmbiguousOutcome || st.Attempts > 0 || st.OpID != "" {
		return true
	}
	switch st.Status {
	case "running", "waiting", "done":
		return true
	}
	return false
}

// SecretHolders are the jobs, other than excludeID, not destroyed, whose
// secret step for path may have made it: a second stack with the path would
// take that secret over, and its destroy would delete it (Grok live run on
// 1.3.0, G130-24; D41).
func SecretHolders(path, excludeID string) []string {
	dir, err := jobsDir()
	if err != nil {
		return nil
	}
	return secretHolders(dir, path, excludeID, nil)
}

// SecretHoldersFor restricts the search to jobs of accessible projects.
func SecretHoldersFor(path, excludeID string, admit func(string) bool) []string {
	dir, err := jobsDir()
	if err != nil {
		return nil
	}
	return secretHolders(dir, path, excludeID, admit)
}

func secretHolders(dir, path, excludeID string, admit func(string) bool) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		id := strings.TrimSuffix(e.Name(), ".json")
		if id == excludeID {
			continue
		}
		j, err := LoadJob(id)
		if err != nil || (admit != nil && !admit(j.ProjectID)) || j.SecretsDeleted() {
			continue
		}
		for i, sc := range j.Manifest.Secrets {
			if sc.Path != path {
				continue
			}
			for _, st := range j.Steps {
				if st.Key == fmt.Sprintf("secret:%d", i) && st.MayHaveCreated() {
					out = append(out, id)
				}
			}
		}
	}
	return out
}

// DurableSyncFile and DurableSyncDir flush stack job checkpoints to durable
// storage in SaveDurable. Tests may replace them to inject sync faults.
var (
	DurableSyncFile = func(f *os.File) error { return f.Sync() }
	DurableSyncDir  = config.SyncDir
)

// Save persists a job to disk: the directory 0700, the file 0600 via a
// temporary file and rename. Secret values and S3 object bodies that are
// already in the cloud are dropped first (see redactSpent).
func (j *Job) Save() error {
	return j.save(false)
}

// SaveDurable persists a job to disk like Save and fsyncs both the temporary
// file before rename and the jobs directory after rename so critical cleanup
// checkpoints survive crashes before destructive operations run.
func (j *Job) SaveDurable() error {
	return j.save(true)
}

// SyncDurable re-confirms that the persisted job file and its parent directory
// are durably flushed to storage before callers treat a saved teardown state
// (such as "destroyed") as final or settle related receipts.
func (j *Job) SyncDurable() error {
	dir, err := jobsDir()
	if err != nil {
		return err
	}
	target := filepath.Join(dir, j.ID+".json")
	f, err := config.OpenNoFollow(target, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	syncFile := DurableSyncFile
	if syncFile == nil {
		syncFile = func(f *os.File) error { return f.Sync() }
	}
	err = syncFile(f)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	syncDir := DurableSyncDir
	if syncDir == nil {
		syncDir = config.SyncDir
	}
	return syncDir(dir)
}

func (j *Job) save(durable bool) error {
	dir, err := jobsDir()
	if err != nil {
		return err
	}
	if err := config.MkdirPrivate(dir); err != nil { // job files hold secret values of the manifest
		return err
	}
	// Directories made by older versions were 0755: job names and
	// manifests readable by every local user.
	if st, err := os.Stat(dir); err == nil && config.PermissionsEnforced() && config.LooseMode(st.Mode()) {
		_ = os.Chmod(dir, 0o700)
	}
	j.redactSpent()
	data, err := json.MarshalIndent(j, "", "  ")
	if err != nil {
		return err
	}
	target := filepath.Join(dir, j.ID+".json")
	if durable {
		return config.WriteFileAtomic(target, data, 0o600,
			config.WithDurableSync(),
			config.WithSyncHooks(DurableSyncFile, DurableSyncDir),
		)
	}
	return config.WriteFilePrivate(target, data)
}

// redactedValue replaces a secret value or object body on disk.
const redactedValue = "<redacted: not kept on disk after the step>"

// HiddenArgs are, by the tool of a step, the argument whose value evo
// does not keep on disk once the step is done and does not show in the
// question of stack_apply: a secret's value, and an object's body, which
// may be a .env with a key («Риск», conclusion 213). One declaration for
// both.
var HiddenArgs = map[string]string{"secret_create": "value", "s3_put": "content"}

// redactSpent drops the value of every secret and the body of every S3
// object whose step is done, or all of them once the job is destroyed: the
// job file would otherwise keep them in plain text forever. Paths, buckets
// and keys stay: stack_destroy deletes by them. Values of steps still to run
// are kept, stack_apply needs them.
func (j *Job) redactSpent() {
	gone := j.TornDown()
	spent := func(key string) bool {
		if gone {
			return true
		}
		for _, st := range j.Steps {
			if st.Key == key {
				return st.Status == "done"
			}
		}
		return false
	}
	for _, st := range j.Steps {
		if !spent(st.Key) {
			continue
		}
		if arg, ok := HiddenArgs[st.Tool]; ok {
			if _, has := st.Args[arg]; has {
				st.Args[arg] = redactedValue
			}
		}
	}
	for i := range j.Manifest.Secrets {
		if spent(fmt.Sprintf("secret:%d", i)) && j.Manifest.Secrets[i].Value != "" {
			j.Manifest.Secrets[i].Value = redactedValue
		}
	}
	for i := range j.Manifest.S3 {
		if spent(fmt.Sprintf("s3:%d", i)) && j.Manifest.S3[i].Content != "" {
			j.Manifest.S3[i].Content = redactedValue
		}
	}
}

// jobIDRe matches the ids newID makes. The id comes from the caller (MCP
// job_id) and becomes a file name: "../x" must not leave jobsDir.
var jobIDRe = regexp.MustCompile(`^stk-[0-9a-f]{10}$`)

// uuidRe matches a UUID (vm.image by id goes to provision as image_id).
var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// LockJob takes the job's file lock, across processes: two MCP servers
// (stdio and HTTP) on one stack-jobs directory would otherwise both see a
// step pending and create it twice. It waits up to maxWait.
func LockJob(id string, maxWait time.Duration) (unlock func(), err error) {
	if !jobIDRe.MatchString(id) {
		return nil, errors.New(i18n.T("invalid job_id (want stk-<10 hex digits>, as stack_plan returns)",
			"неверный job_id (нужен stk-<10 шестнадцатеричных цифр>, как его возвращает stack_plan)"))
	}
	dir, err := jobsDir()
	if err != nil {
		return nil, err
	}
	unlock, err = state.FileLock(filepath.Join(dir, id+".lock"), maxWait)
	if errors.Is(err, state.ErrFileLocked) {
		return nil, fmt.Errorf(i18n.T("job %s is being changed by another evo process (another MCP server?); try again when it finishes",
			"задание %s меняет другой процесс evo (другой MCP-сервер?); повторите, когда он закончит"), id)
	}
	if err != nil {
		return nil, fmt.Errorf(i18n.T("lock job %s: %w", "блокировка задания %s: %w"), id, err)
	}
	return unlock, nil
}

// LoadJob reads a job from disk.
func LoadJob(id string) (*Job, error) {
	if !jobIDRe.MatchString(id) {
		return nil, errors.New(i18n.T("invalid job_id (want stk-<10 hex digits>, as stack_plan returns)",
			"неверный job_id (нужен stk-<10 шестнадцатеричных цифр>, как его возвращает stack_plan)"))
	}
	dir, err := jobsDir()
	if err != nil {
		return nil, err
	}
	data, err := config.ReadFileNoFollow(filepath.Join(dir, id+".json"))
	if os.IsNotExist(err) {
		// Without the text of the system: on Windows it is English in a
		// Russian message ("The system cannot find the file specified").
		return nil, &jobNotFoundError{id: id, err: err}
	}
	if err != nil {
		return nil, fmt.Errorf(i18n.T("job %s not found: %w", "задание %s не найдено: %w"), id, err)
	}
	var j Job
	if err := json.Unmarshal(data, &j); err != nil {
		return nil, fmt.Errorf(i18n.T("parse job %s: %w", "разбор задания %s: %w"), id, err)
	}
	return &j, nil
}

// --- Planning: manifest → ordered steps ---

// Plan builds a Job (steps + deps) from a manifest. Nothing is created yet.
func Plan(m Manifest) *Job {
	j := &Job{ID: newID(), Manifest: m, Status: "planned", Outputs: map[string]string{}}

	if pg := m.Postgres; pg != nil {
		args := map[string]any{"name": pg.Name, "confirmed": true}
		if pg.SpecID != "" {
			args["specification_id"] = pg.SpecID
		}
		if pg.CPU > 0 {
			args["cpu"] = pg.CPU
		}
		if pg.RAM > 0 {
			args["ram"] = pg.RAM
		}
		if pg.StorageGB > 0 {
			args["storage_gb"] = pg.StorageGB
		}
		if pg.NoBackup {
			args["no_backup"] = true
		}
		if pg.InitialDBName != "" {
			args["initial_database"] = pg.InitialDBName
		}
		j.Steps = append(j.Steps, &Step{
			Key: "postgres", Tool: "pg_create", Args: args,
			ReadyKind: "status", Status: "pending",
			StatusTool: "pg_get", StatusArg: "cluster_id", StatusField: "status", ReadyValue: "READY",
		})
	}

	if k := m.Kafka; k != nil {
		args := map[string]any{"name": k.Name, "confirmed": true}
		if k.VersionID != "" {
			args["version_id"] = k.VersionID
		}
		if k.SpecID != "" {
			args["specification_id"] = k.SpecID
		}
		if k.CPU > 0 {
			args["cpu"] = k.CPU
		}
		if k.RAM > 0 {
			args["ram"] = k.RAM
		}
		if k.StorageGiB > 0 {
			args["storage_gib"] = k.StorageGiB
		}
		if k.Brokers > 0 {
			args["brokers"] = k.Brokers
		}
		if k.UIEnabled {
			args["ui_enabled"] = true
		}
		j.Steps = append(j.Steps, &Step{
			Key: "kafka", Tool: "kafka_create", Args: args,
			ReadyKind: "status", Status: "pending",
			StatusTool: "kafka_get", StatusArg: "cluster_id", StatusField: "status", ReadyValue: "READY",
		})
	}

	if r := m.Redis; r != nil {
		args := map[string]any{"name": r.Name, "confirmed": true}
		if r.VersionID != "" {
			args["version_id"] = r.VersionID
		}
		if r.SpecID != "" {
			args["specification_id"] = r.SpecID
		}
		if r.CPU > 0 {
			args["cpu"] = r.CPU
		}
		if r.RAM > 0 {
			args["ram"] = r.RAM
		}
		if r.StorageGB > 0 {
			args["storage_gb"] = r.StorageGB
		}
		if r.Shards > 0 {
			args["shards"] = r.Shards
		}
		if r.Replicas > 0 {
			args["replicas"] = r.Replicas
		}
		if r.Type != "" {
			args["type"] = r.Type
		}
		j.Steps = append(j.Steps, &Step{
			Key: "redis", Tool: "redis_create", Args: args,
			ReadyKind: "status", Status: "pending",
			StatusTool: "redis_get", StatusArg: "cluster_id", StatusField: "status", ReadyValue: "READY",
		})
	}

	if v := m.VPC; v != nil {
		args := map[string]any{"name": v.Name, "confirmed": true}
		if v.Description != "" {
			args["description"] = v.Description
		}
		j.Steps = append(j.Steps, &Step{
			Key: "vpc", Tool: "vpc_create", Args: args,
			ReadyKind: "op", PollTool: "vpc_operation",
			Status: "pending",
		})
	}

	if k := m.K8s; k != nil {
		args := map[string]any{"name": k.Name, "confirmed": true}
		if k.Version != "" {
			args["version"] = k.Version
		}
		if k.Flavor != "" {
			args["flavor"] = k.Flavor
		}
		if k.CPU > 0 {
			args["cpu"] = k.CPU
		}
		if k.RAM > 0 {
			args["ram_gb"] = k.RAM
		}
		if k.MasterCount > 0 {
			args["master_count"] = k.MasterCount
		}
		if k.KubeAPIInternet {
			args["kube_api_internet"] = true
		}
		// k8s_create returns cluster_id directly; readiness = k8s_get status RUNNING.
		j.Steps = append(j.Steps, &Step{
			Key: "k8s", Tool: "k8s_create", Args: args,
			ReadyKind: "status", Status: "pending",
			StatusTool: "k8s_get", StatusArg: "cluster_id", StatusField: "status", ReadyValue: "RUNNING",
		})
	}

	if r := m.Registry; r != nil {
		args := map[string]any{"name": r.Name, "confirmed": true}
		if r.Type != "" {
			args["registry_type"] = r.Type
		}
		if r.Public {
			args["public"] = true
		}
		if r.Tariff != "" {
			args["tariff"] = r.Tariff
		}
		j.Steps = append(j.Steps, &Step{
			Key: "registry", Tool: "ar_create", Args: args,
			ReadyKind: "op", PollTool: "ar_operation",
			Status: "pending",
		})
	}

	if sn := m.SNAT; sn != nil {
		args := map[string]any{"name": sn.Name, "confirmed": true}
		if sn.Zone != "" {
			args["zone"] = sn.Zone
		}
		// snat_create is synchronous (returns id immediately).
		j.Steps = append(j.Steps, &Step{
			Key: "snat", Tool: "snat_create", Args: args,
			ReadyKind: "", Status: "pending",
		})
	}

	for i, sc := range m.Secrets {
		j.Steps = append(j.Steps, &Step{
			Key:       fmt.Sprintf("secret:%d", i),
			Tool:      "secret_create",
			Args:      map[string]any{"path": sc.Path, "value": sc.Value, "confirmed": true},
			ReadyKind: "", Status: "pending",
		})
	}

	for i, s3 := range m.S3 {
		j.Steps = append(j.Steps, &Step{
			Key:       fmt.Sprintf("s3:%d", i),
			Tool:      "s3_put",
			Args:      map[string]any{"bucket": s3.Bucket, "key": s3.Key, "content": s3.Content, "confirmed": true},
			ReadyKind: "", Status: "pending",
		})
	}

	if vm := m.VM; vm != nil {
		// A fixed name: provision names an unnamed VM "evo-<time>" on each
		// call, and a retry after a lost answer could not find it by name.
		name := vm.Name
		if name == "" {
			name = m.Name + "-vm"
		}
		args := map[string]any{"name": name, "confirmed": true}
		if vm.Private {
			args["no_public_ip"] = true
		}
		if vm.Flavor != "" {
			args["flavor"] = vm.Flavor
		}
		// image_id wins over the server's CLOUDRU_IMAGE_ID, image (a name)
		// would not; region is the zone UUID provision takes.
		if vm.Image != "" {
			if uuidRe.MatchString(vm.Image) {
				args["image_id"] = vm.Image
			} else {
				args["image"] = vm.Image
			}
		}
		if vm.Zone != "" {
			args["region"] = vm.Zone
		}
		// provision is synchronous (waits for active), returns vm_id. A
		// failed answer may still have created the VM: it is looked up by
		// name before any retry, as for the other steps.
		j.Steps = append(j.Steps, &Step{
			Key: "vm", Tool: "provision", Args: args, ReadyKind: "", Status: "pending",
		})
	}

	if nlb := m.NLB; nlb != nil {
		target := nlb.Target
		if target == "" {
			target = "vm"
		}
		// tg_create auto-resolves interface_id from vm_id.
		j.Steps = append(j.Steps, &Step{
			Key: "tg", Tool: "tg_create",
			Args:      map[string]any{"name": nlb.Name + "-tg", "vm_id": "$" + target, "confirmed": true},
			DependsOn: []string{target},
			PollTool:  "lb_operation", ReadyKind: "op",
			Status: "pending",
		})
		lbArgs := map[string]any{
			"name": nlb.Name, "target_group_id": "$tg", "port": nlb.Port,
			"external": nlb.External, "confirmed": true,
		}
		if nlb.TargetPort > 0 {
			lbArgs["target_port"] = nlb.TargetPort
		}
		j.Steps = append(j.Steps, &Step{
			Key: "lb", Tool: "lb_create", Args: lbArgs,
			DependsOn: []string{"tg"},
			PollTool:  "lb_operation", ReadyKind: "op",
			Status: "pending",
		})
	}

	if d := m.DNS; d != nil {
		rtype := d.RecordType
		if rtype == "" {
			rtype = "a"
		}
		ttl := d.TTL
		if ttl == 0 {
			ttl = 300
		}
		// value = the LB's external IP (resolved from outputs at run time) unless
		// an explicit literal target is given.
		value := d.Target
		deps := []string(nil)
		if value == "" || value == "lb" {
			value = "$lb_external_ip"
			deps = []string{"lb"}
		}
		j.Steps = append(j.Steps, &Step{
			Key: "dns", Tool: "dns_record_create",
			Args: map[string]any{
				"zone_id": d.ZoneID, "name": d.Name, "record_type": rtype,
				"value": value, "ttl": ttl, "confirmed": true,
			},
			DependsOn: deps,
			PollTool:  "dns_operation", ReadyKind: "op",
			Status: "pending",
		})
	}

	return j
}

// CheckDeps reports a step that depends on a step the job does not have, or
// a dependency cycle. Such a step never starts: the job would create the
// other resources and then stay "running" forever.
func (j *Job) CheckDeps() error {
	byKey := make(map[string]*Step, len(j.Steps))
	for _, st := range j.Steps {
		byKey[st.Key] = st
	}
	for _, st := range j.Steps {
		for _, d := range st.DependsOn {
			if byKey[d] == nil {
				return fmt.Errorf(i18n.T("step %q depends on %q, which this stack does not have (nlb.target must name a step such as \"vm\"; dns without an explicit target needs nlb)",
					"шаг %q зависит от %q, которого в этом стеке нет (nlb.target должен называть шаг, например \"vm\"; dns без явной цели требует nlb)"), st.Key, d)
			}
		}
	}
	const (
		unseen = iota
		inPath
		finished
	)
	state := map[string]int{}
	var visit func(key string, path []string) error
	visit = func(key string, path []string) error {
		switch state[key] {
		case inPath:
			return fmt.Errorf(i18n.T("dependency cycle: %s", "цикл зависимостей: %s"), strings.Join(append(path, key), " → "))
		case finished:
			return nil
		}
		state[key] = inPath
		for _, d := range byKey[key].DependsOn {
			if err := visit(d, append(path, key)); err != nil {
				return err
			}
		}
		state[key] = finished
		return nil
	}
	for _, st := range j.Steps {
		if err := visit(st.Key, nil); err != nil {
			return err
		}
	}
	return nil
}

// Compact returns a small status view for the agent (no per-step payloads).
// ShowPassword puts the password evo made for the VM of step into the
// answer of this crank (Compact) and nowhere else.
func (j *Job) ShowPassword(step, password string) {
	if j.passwords == nil {
		j.passwords = map[string]string{}
	}
	j.passwords[step] = password
}

// Passwords are the passwords ShowPassword gave this crank, by step.
func (j *Job) Passwords() map[string]string { return j.passwords }

func (j *Job) Compact(personal bool, owner string) map[string]any {
	var done, pending, running []string
	for _, s := range j.Steps {
		switch s.Status {
		case "done":
			done = append(done, s.Key)
		case "running", "waiting":
			running = append(running, s.Key)
		default:
			pending = append(pending, s.Key)
		}
	}
	// The status through the teardown state, as stack_destroy reads it: a
	// job saved by rc.1 as destroyed with deletions in progress is deleting
	// (D96; delta audit Fable 1.8.0, FB180-15).
	status := j.Status
	if j.DeletionsPending() {
		if j.CleanupStillPending() && len(j.Deleting) == 0 {
			status = StatusCleanupPending
		} else {
			status = StatusDeleting
		}
	}
	out := map[string]any{
		"job_id":  j.ID,
		"status":  status,
		"done":    done,
		"running": running,
		"pending": pending,
		"outputs": j.Outputs,
	}
	if j.ProjectID != "" {
		out["project_id"] = j.ProjectID
	}
	if owner != "" && len(j.VMAccess) > 0 {
		files := map[string]string{}
		for step, ref := range j.VMAccess {
			if path := config.VMAccessPath(ref.ID); ref.Owner == owner && path != "" {
				files[step] = path
			}
		}
		if len(files) != 0 {
			out["access_files"] = files
			out["access_files_note"] = i18n.T(
				"The VM password files by step (relative to the evo configuration directory): give these paths to the person and do not read the files.",
				"Файлы с паролями ВМ по шагам (относительно каталога настроек evo): передайте эти пути человеку и не читайте файлы.")
		}
	}
	if personal && len(j.passwords) > 0 {
		out["passwords"] = j.passwords
		out["passwords_note"] = "The passwords evo generated for the VMs of these steps, in this answer only: give them to the user now, evo keeps them nowhere."
	}
	if j.Error != "" {
		out["error"] = j.Error
	}
	if len(j.Deleting) > 0 || (j.DeletionsPending() && !j.CleanupStillPending()) {
		out["deleting"] = j.Deleting
	}
	if j.CleanupStillPending() {
		out["cleanup_pending"] = true
		if len(j.CleanupPending) > 0 {
			out["cleanup_pending_steps"] = j.CleanupPending
		}
	}
	if dmSteps, dmWarnings := j.DeleteMarkerSteps(); len(dmSteps) > 0 {
		out["delete_marker"] = true
		out["delete_marker_steps"] = dmSteps
		out["warnings"] = dmWarnings
	}
	// What a step met and how many creates it used: a step that stays
	// pending or ends in error says why (G130-04, D41) in details, as text;
	// one in error also says the class of what ended it in error_reasons,
	// so an agent tells what it can fix without reading the text (G140-5). Not "reason": that key is the
	// error answer's (TestParity_ErrorReasonEqualsTool), and this answer is
	// a status.
	details, attempts, reasons := map[string]string{}, map[string]int{}, map[string]string{}
	for _, s := range j.Steps {
		if s.Detail != "" && s.Status != "done" {
			details[s.Key] = s.Detail
		}
		if s.Attempts > 0 {
			attempts[s.Key] = s.Attempts
		}
		if s.Reason != "" && s.Status == "error" {
			reasons[s.Key] = s.Reason
		}
	}
	if len(details) > 0 {
		out["details"] = details
	}
	if len(reasons) > 0 {
		out["error_reasons"] = reasons
	}
	if len(attempts) > 0 {
		out["attempts"] = attempts
	}
	return out
}

// jobNotFoundError is a job file that does not exist. The file error stays
// reachable through Unwrap.
type jobNotFoundError struct {
	id  string
	err error
}

func (e *jobNotFoundError) Error() string {
	return fmt.Sprintf(i18n.T("job %s not found in ~/.evo/stack-jobs (stack_plan returns the job_id)",
		"задание %s не найдено в ~/.evo/stack-jobs (job_id возвращает stack_plan)"), e.id)
}

func (e *jobNotFoundError) Unwrap() error { return e.err }
