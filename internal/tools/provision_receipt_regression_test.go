// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

const testProvisionReceiptPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAqpH6CquGwydHHTrIDK/mcZXCUnNqEnugLa3ugpoznp"

type provisionReceiptCloud struct {
	*cancelCloud
	mu                   sync.Mutex
	vmsByProject         map[string][]*provision.VM
	fipsByProject        map[string][]*provision.FloatingIP
	ifacesByProject      map[string][]*provision.Interface
	deletedFIPs          []string
	listFIPsErr          error
	listIfacesErr        error
	listFIPCalls         int
	deleteVMCalls        int
	keepDeletingOnDelete bool
	hideInList           map[string]bool
	createErr            error
	getVMErr             error
	getVMCalls           int
	failGetAfter         int
	createCount          int
	createdIDs           []string
	nextSeq              int
	createReturns        func(req provision.CreateVMRequest, seq int) (*provision.VM, error)
}

func newProvisionReceiptCloud() *provisionReceiptCloud {
	return &provisionReceiptCloud{
		cancelCloud:     &cancelCloud{},
		vmsByProject:    map[string][]*provision.VM{},
		fipsByProject:   map[string][]*provision.FloatingIP{},
		ifacesByProject: map[string][]*provision.Interface{},
		hideInList:      map[string]bool{},
	}
}

func (c *provisionReceiptCloud) ListFloatingIPs(_ context.Context, projectID string) ([]*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.listFIPCalls++
	if c.listFIPsErr != nil {
		return nil, c.listFIPsErr
	}
	var out []*provision.FloatingIP
	for _, f := range c.fipsByProject[projectID] {
		cp := *f
		out = append(out, &cp)
	}
	return out, nil
}

func (c *provisionReceiptCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, list := range c.fipsByProject {
		for _, f := range list {
			if f.ID == id {
				cp := *f
				return &cp, nil
			}
		}
	}
	return nil, clierrors.New(clierrors.CodeNotFound, "floating IP not found", "")
}

func (c *provisionReceiptCloud) DeleteFloatingIP(ctx context.Context, id, projectID string) error {
	if err := httpretry.NoteWrite(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	list := c.fipsByProject[projectID]
	for i, f := range list {
		if f.ID == id {
			c.fipsByProject[projectID] = append(list[:i], list[i+1:]...)
			c.deletedFIPs = append(c.deletedFIPs, id)
			return nil
		}
	}
	return clierrors.New(clierrors.CodeNotFound, "floating IP not found", "")
}

func (c *provisionReceiptCloud) ListInterfaces(_ context.Context, projectID string) ([]*provision.Interface, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.listIfacesErr != nil {
		return nil, c.listIfacesErr
	}
	var out []*provision.Interface
	for _, in := range c.ifacesByProject[projectID] {
		cp := *in
		out = append(out, &cp)
	}
	return out, nil
}

func (c *provisionReceiptCloud) ListVMsInProject(_ context.Context, projectID string) ([]*provision.VM, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []*provision.VM
	for _, vm := range c.vmsByProject[projectID] {
		if c.hideInList[vm.ID] {
			continue
		}
		cp := *vm
		out = append(out, &cp)
	}
	return out, nil
}

func (c *provisionReceiptCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	if err := httpretry.NoteWrite(ctx); err != nil {
		return nil, err
	}
	c.mu.Lock()
	c.createCount++
	c.nextSeq++
	seq := c.nextSeq
	custom := c.createReturns
	createErr := c.createErr
	c.mu.Unlock()
	if custom != nil {
		return custom(req, seq)
	}
	id := fmt.Sprintf("00000000-0000-4000-8000-%012d", seq)
	vm := &provision.VM{
		ID:               id,
		Name:             req.Name,
		Status:           "creating",
		AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
	}
	c.mu.Lock()
	c.vmsByProject[req.ProjectID] = append(c.vmsByProject[req.ProjectID], vm)
	c.createdIDs = append(c.createdIDs, id)
	if createErr != nil {
		c.hideInList[id] = true
		c.mu.Unlock()
		return nil, createErr
	}
	c.mu.Unlock()
	return vm, nil
}

func (c *provisionReceiptCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	c.getVMCalls++
	callNum := c.getVMCalls
	getErr := c.getVMErr
	failAfter := c.failGetAfter
	var found *provision.VM
	for _, list := range c.vmsByProject {
		for _, vm := range list {
			if vm.ID == id {
				cp := *vm
				found = &cp
				break
			}
		}
	}
	c.mu.Unlock()
	if getErr != nil && callNum > failAfter {
		return nil, getErr
	}
	if found == nil {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
	}
	return found, nil
}

func (c *provisionReceiptCloud) DeleteVMInProject(ctx context.Context, id, projectID string) error {
	if err := httpretry.NoteWrite(ctx); err != nil {
		return err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deleteVMCalls++
	list := c.vmsByProject[projectID]
	for i, vm := range list {
		if vm.ID == id {
			if c.keepDeletingOnDelete {
				vm.Status = "deleting"
				return nil
			}
			c.vmsByProject[projectID] = append(list[:i], list[i+1:]...)
			delete(c.hideInList, id)
			return nil
		}
	}
	return clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
}

func (c *provisionReceiptCloud) posts() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.createCount
}

func provisionReceiptRegistry(t *testing.T, cloud *provisionReceiptCloud, defaultProj string, timings engine.Timings) (*Registry, string) {
	t.Helper()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	r := New(func(overrides map[string]any) (*engine.Engine, error) {
		proj := defaultProj
		if p, ok := overrides["ProjectID"].(string); ok && p != "" {
			proj = p
		}
		return &engine.Engine{
			Config: config.Config{
				ProjectID: proj,
				Region:    "z",
				ImageID:   "img-1",
				Flavor:    "lowcost10-1-1",
				KeyID:     "key-provision-1111",
				Secret:    "secret-provision-1111",
			},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
			Timings:  timings,
		}, nil
	})
	r.SetStateDir(root)
	return r, root
}

// Regression test: after a lost response on POST /api/v1.1/vms leaves an open
// sent provision receipt while GET /api/v1/vms is temporarily empty, repeating
// provision with the prior confirmed=true must stop on the open receipt (POST
// count remains 1) and require an explicit one-use retry_confirmation decision.
func TestProvisionRetry_BlocksDuplicateCreateWhileListEmpty(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		projB = "22222222-2222-4222-8222-222222222222"
	)
	cloud := newProvisionReceiptCloud()
	cloud.createErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
	r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
		VMPollTimeout:  200 * time.Millisecond,
		VMPollInterval: 10 * time.Millisecond,
	})
	dir := intent.Dir(root)
	baseArgs := func(proj, name string) map[string]any {
		return map[string]any{
			"name":         name,
			"project_id":   proj,
			"no_public_ip": true,
			"wait":         false,
			"image_metadata": map[string]any{
				"public_key": testProvisionReceiptPubKey,
			},
			"confirmed": true,
		}
	}

	// Step 1: initial create loses the POST response; VM is accepted but hidden in vm_list.
	text1, isErr1 := r.handlers["provision"](context.Background(), baseArgs(projA, "vm-lost"))
	if !isErr1 || answerReason(text1) != clierrors.CodeAPIUnreachable {
		t.Fatalf("initial lost create: err=%v %s", isErr1, text1)
	}
	if got := cloud.posts(); got != 1 {
		t.Fatalf("after lost create: posts = %d, want 1", got)
	}
	pending := intent.Pending(dir)
	if len(pending) != 1 || pending[0].Tool != "provision" || !pending[0].Sent || pending[0].AcceptedID != "" {
		t.Fatalf("expected 1 open sent provision receipt without accepted_id, got %+v", pending)
	}
	origReceiptID := pending[0].ID

	// Disarm transport failure so any second POST would succeed if not blocked.
	cloud.mu.Lock()
	cloud.createErr = nil
	cloud.mu.Unlock()

	// Step 2: repeat with original confirmed=true while vm_list is still empty -> MUST stop, POST stays 1.
	text2, isErr2 := r.handlers["provision"](context.Background(), baseArgs(projA, "vm-lost"))
	var m2 map[string]any
	_ = json.Unmarshal([]byte(text2), &m2)
	interrupted, _ := m2["interrupted"].(map[string]any)
	token := stringArg(interrupted, "retry_confirmation")
	if !isErr2 || m2["status"] != "confirmation_required" || m2["reason"] != clierrors.CodeConfirmationRequired ||
		stringArg(interrupted, "read_tool") != "vm_list" || token == "" {
		t.Fatalf("first blind retry must require fresh retry_confirmation, got err=%v %s", isErr2, text2)
	}
	if got := cloud.posts(); got != 1 {
		t.Fatalf("first blind retry sent a second create: posts = %d, want 1", got)
	}

	// Step 3: a second blind replay with confirmed=true (still no retry_confirmation) must ALSO stop, POST stays 1.
	text3, isErr3 := r.handlers["provision"](context.Background(), baseArgs(projA, "vm-lost"))
	if !isErr3 || answerStatus(text3) != "confirmation_required" || cloud.posts() != 1 {
		t.Fatalf("second blind retry must still stop with posts=1, got err=%v posts=%d %s", isErr3, cloud.posts(), text3)
	}
	if left := intent.Pending(dir); len(left) != 1 || left[0].ID != origReceiptID {
		t.Fatalf("open receipt must stay intact until explicit decision or reconciliation: %+v", left)
	}

	// Step 4: same VM name in another project is NOT blocked by project A's receipt.
	textOtherProj, isErrOtherProj := r.handlers["provision"](context.Background(), baseArgs(projB, "vm-lost"))
	if isErrOtherProj || answerStatus(textOtherProj) != "creating" {
		t.Fatalf("same VM name in project B should not be blocked by project A receipt: err=%v %s", isErrOtherProj, textOtherProj)
	}
	if got := cloud.posts(); got != 2 {
		t.Fatalf("after project B create: posts = %d, want 2", got)
	}

	// Step 5: explicit one-use retry_confirmation authorizes one new create in project A and retires the old receipt.
	retryArgs := baseArgs(projA, "vm-lost")
	retryArgs["retry_confirmation"] = token
	textApproved, isErrApproved := r.handlers["provision"](context.Background(), retryArgs)
	if isErrApproved || answerStatus(textApproved) != "creating" {
		t.Fatalf("explicitly approved retry failed: err=%v %s", isErrApproved, textApproved)
	}
	if got := cloud.posts(); got != 3 {
		t.Fatalf("after approved retry: posts = %d, want 3", got)
	}
	if slices.ContainsFunc(intent.Pending(dir), func(in intent.Intent) bool { return in.ID == origReceiptID }) {
		t.Errorf("superseded receipt %s should be retired after approved retry send", origReceiptID)
	}

	// Step 6: replaying the already-spent retry_confirmation token is rejected.
	replayed, isErrReplayed := r.handlers["provision"](context.Background(), retryArgs)
	if !isErrReplayed || answerStatus(replayed) != "confirmation_required" || cloud.posts() != 3 {
		t.Fatalf("replayed spent token must be refused without sending POST: err=%v posts=%d %s", isErrReplayed, cloud.posts(), replayed)
	}
}

// Regression test: once vm_list shows the accepted VM from an open receipt,
// provision settles the open receipt and refuses the duplicate name without
// sending a second POST.
func TestProvisionRetry_SettlesWhenVMAppearsInList(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"
	cloud := newProvisionReceiptCloud()
	cloud.createErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
	r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
		VMPollTimeout:  200 * time.Millisecond,
		VMPollInterval: 10 * time.Millisecond,
	})
	dir := intent.Dir(root)
	args := map[string]any{
		"name":         "vm-visible",
		"project_id":   projA,
		"no_public_ip": true,
		"wait":         false,
		"image_metadata": map[string]any{
			"public_key": testProvisionReceiptPubKey,
		},
		"confirmed": true,
	}

	_, isErr := r.handlers["provision"](context.Background(), args)
	if !isErr || cloud.posts() != 1 || len(intent.Pending(dir)) != 1 {
		t.Fatalf("expected 1 open receipt and 1 POST, got err=%v posts=%d pending=%+v", isErr, cloud.posts(), intent.Pending(dir))
	}

	// VM becomes visible and active in vm_list.
	cloud.mu.Lock()
	cloud.createErr = nil
	for _, vm := range cloud.vmsByProject[projA] {
		vm.Status = "active"
		delete(cloud.hideInList, vm.ID)
	}
	cloud.mu.Unlock()

	text, isErr := r.handlers["provision"](context.Background(), args)
	if !isErr || answerReason(text) != clierrors.CodeUsage || cloud.posts() != 1 {
		t.Fatalf("expected USAGE refusal once VM is listed with posts=1, got err=%v posts=%d %s", isErr, cloud.posts(), text)
	}
	if left := intent.Pending(dir); len(left) != 0 {
		t.Errorf("expected settled receipt once VM appeared in vm_list, got %+v", left)
	}
}

// Regression test: confirmed destroy with release_ip=false on a private VM
// closes the VM's own open provision receipt (both with known accepted_id and
// with a unique ID-less cut receipt by name) while preserving receipts of
// same-named VMs in other projects and ambiguous ID-less receipts.
func TestSettleCreatedByDelete_ReleaseIPFalsePrivateVMAndProjectIsolation(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		projB = "22222222-2222-4222-8222-222222222222"
		vmA   = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa001"
		vmB   = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb002"
	)

	for _, withAcceptedID := range []bool{false, true} {
		name := "unique_name_without_accepted_id"
		if withAcceptedID {
			name = "with_accepted_id"
		}
		t.Run(name, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{ID: vmA, Name: "priv-same", Status: "active"}}
			cloud.vmsByProject[projB] = []*provision.VM{{ID: vmB, Name: "priv-same", Status: "active"}}
			r, root := provisionReceiptRegistry(t, cloud, projB, engine.Timings{
				VMPollTimeout:  200 * time.Millisecond,
				VMPollInterval: 10 * time.Millisecond,
			})
			dir := intent.Dir(root)
			engA, _ := r.newEngine(map[string]any{"ProjectID": projA})
			engB, _ := r.newEngine(map[string]any{"ProjectID": projB})
			t0 := time.Now().Add(-2 * time.Minute)
			dead := exitedPID(t)

			recAIn := intent.Intent{
				Tool: "provision", Name: "priv-same", ProjectID: projA,
				Key: engA.Maker(), KeyFingerprint: makerFingerprint(engA),
				PID: dead, StartedAt: t0, Sent: true, Ended: true,
			}
			recBIn := intent.Intent{
				Tool: "provision", Name: "priv-same", ProjectID: projB,
				Key: engB.Maker(), KeyFingerprint: makerFingerprint(engB),
				PID: dead, StartedAt: t0, Sent: true, Ended: true,
			}
			if withAcceptedID {
				recAIn.AcceptedID = vmA
				recBIn.AcceptedID = vmB
			}
			recA, err := intent.Open(dir, recAIn)
			if err != nil {
				t.Fatal(err)
			}
			recB, err := intent.Open(dir, recBIn)
			if err != nil {
				t.Fatal(err)
			}

			text, failed := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":      vmB,
				"release_ip": false,
				"confirmed":  true,
			})
			if failed || answerStatus(text) != "ok" {
				t.Fatalf("destroy(release_ip=false) failed: err=%v %s", failed, text)
			}
			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != recA.ID {
				t.Fatalf("expected only project A receipt %s to remain (and project B %s closed), got %+v", recA.ID, recB.ID, left)
			}
			if withAcceptedID && left[0].AcceptedID != vmA {
				t.Errorf("project A receipt lost accepted_id: %+v", left[0])
			}
		})
	}
}

// Regression test: after POST /api/v1.1/vms returns a VM UUID (accepted_id
// recorded, sent=true), if subsequent GET polling fails until poll timeout and
// returns VM_PROVISION_FAILED, the open receipt must stay on disk with the
// same accepted_id (matching SIGKILL in the same polling phase) until explicit
// reconciliation or VM deletion.
func TestProvisionPollTimeout_PreservesAcceptedIDReceipt(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"
	cloud := newProvisionReceiptCloud()
	cloud.getVMErr = stderrors.New("connection reset by peer")
	r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
		VMPollTimeout:  60 * time.Millisecond,
		VMPollInterval: 10 * time.Millisecond,
	})
	dir := intent.Dir(root)
	args := map[string]any{
		"name":         "vm-poll-drop",
		"project_id":   projA,
		"no_public_ip": true,
		"wait":         true,
		"image_metadata": map[string]any{
			"public_key": testProvisionReceiptPubKey,
		},
		"confirmed": true,
	}

	text, isErr := r.handlers["provision"](context.Background(), args)
	var m map[string]any
	_ = json.Unmarshal([]byte(text), &m)
	vmID := stringArg(m, "vm_id")
	if !isErr || m["reason"] != clierrors.CodeVMProvisionFailed || m["status"] != "timeout" || vmID == "" {
		t.Fatalf("expected VM_PROVISION_FAILED timeout with vm_id, got err=%v %s", isErr, text)
	}

	// Receipt must stay open with accepted_id == vmID and sent == true.
	pending := intent.Pending(dir)
	if len(pending) != 1 || pending[0].AcceptedID != vmID || !pending[0].Sent || !pending[0].Ended {
		t.Fatalf("expected 1 ended sent receipt with accepted_id=%s, got %+v", vmID, pending)
	}
	notes := r.PendingNotes(root)
	if len(notes) == 0 || !strings.Contains(notes[0], vmID) {
		t.Errorf("expected pending warning to name %s, got %v", vmID, notes)
	}
	lines, _ := historyOf(t, root)
	if !slices.ContainsFunc(lines, func(l history.Line) bool {
		return l.Tool == "provision" && l.Outcome == history.Unknown && l.ResourceID == vmID
	}) {
		t.Errorf("expected history unknown line for %s, got %+v", vmID, lines)
	}

	// While vm_list is temporarily empty and GetVM is unreachable, repeating
	// provision with confirmed=true must not send a second POST and must keep
	// the preserved receipt intact.
	cloud.mu.Lock()
	cloud.hideInList[vmID] = true
	cloud.mu.Unlock()
	retryText, retryErr := r.handlers["provision"](context.Background(), args)
	if !retryErr || cloud.posts() != 1 {
		t.Fatalf("retry after poll timeout while hidden must stop with posts=1: err=%v posts=%d %s", retryErr, cloud.posts(), retryText)
	}
	if left := intent.Pending(dir); len(left) != 1 || left[0].AcceptedID != vmID {
		t.Fatalf("retry after poll timeout must keep receipt with accepted_id=%s, got %+v", vmID, left)
	}

	// Confirmed deletion (even with release_ip=false) closes the preserved receipt.
	cloud.mu.Lock()
	cloud.getVMErr = nil
	delete(cloud.hideInList, vmID)
	cloud.mu.Unlock()
	delText, delErr := r.handlers["destroy"](context.Background(), map[string]any{
		"vm_id":      vmID,
		"release_ip": false,
		"confirmed":  true,
	})
	if delErr || answerStatus(delText) != "ok" {
		t.Fatalf("destroy failed: err=%v %s", delErr, delText)
	}
	if left := intent.Pending(dir); len(left) != 0 {
		t.Fatalf("expected receipt closed after confirmed destroy, got %+v", left)
	}
}

// Regression test: a held provision continuation (provision --wait=false
// followed by next_args with vm_id) that hits poll timeout keeps its held
// receipt intact instead of settling it.
func TestProvisionHeldContinuationPollTimeout_PreservesReceipt(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"
	cloud := newProvisionReceiptCloud()
	r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
		VMPollTimeout:  60 * time.Millisecond,
		VMPollInterval: 10 * time.Millisecond,
	})
	dir := intent.Dir(root)

	firstText, firstErr := r.handlers["provision"](context.Background(), map[string]any{
		"name":         "vm-held-timeout",
		"project_id":   projA,
		"no_public_ip": true,
		"wait":         false,
		"image_metadata": map[string]any{
			"public_key": testProvisionReceiptPubKey,
		},
		"confirmed": true,
	})
	if firstErr {
		t.Fatalf("initial wait=false provision failed: %s", firstText)
	}
	var first map[string]any
	_ = json.Unmarshal([]byte(firstText), &first)
	vmID := stringArg(first, "vm_id")
	nextArgs, _ := first["next_args"].(map[string]any)
	if vmID == "" || nextArgs == nil {
		t.Fatalf("expected creating response with vm_id and next_args: %s", firstText)
	}
	held := intent.Pending(dir)
	if len(held) != 1 || !held[0].Held || held[0].AcceptedID != vmID {
		t.Fatalf("expected 1 held receipt with accepted_id=%s, got %+v", vmID, held)
	}
	recID := held[0].ID

	// Now fail polling GETs during the continuation call (after continuedVM + creatingVM preflight reads).
	cloud.mu.Lock()
	cloud.getVMCalls = 0
	cloud.failGetAfter = 3
	cloud.getVMErr = stderrors.New("connection reset by peer")
	cloud.mu.Unlock()

	nextArgs["wait"] = true
	nextArgs["confirmed"] = true
	text, isErr := r.handlers["provision"](context.Background(), nextArgs)
	if !isErr || answerReason(text) != clierrors.CodeVMProvisionFailed {
		t.Fatalf("expected VM_PROVISION_FAILED timeout, got err=%v %s", isErr, text)
	}
	left := intent.Pending(dir)
	if len(left) != 1 || left[0].ID != recID || left[0].AcceptedID != vmID {
		t.Fatalf("held provision receipt must stay open on continuation poll timeout, got %+v", left)
	}
}

// Regression test: deleting a public VM with release_ip=false
// leaves its floating IP in the project, so open interrupted provision/deploy
// receipts must stay open and emit no closing create->deleted journal line;
// deleting a private VM (even with release_ip=false) or deleting a public VM
// with release_ip=true and confirmed FIP release closes the open receipt.
func TestSettleCreatedByDelete_ReleaseIPFalsePublicVMRetainsOpenReceipt(t *testing.T) {
	const (
		projA     = "11111111-1111-4111-8111-111111111111"
		vmID      = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa261"
		otherVMID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa269"
		fipID     = "00000020-1111-4111-8111-000000000020"
		ifaceID   = "00000030-1111-4111-8111-000000000030"
		otherIfID = "00000030-1111-4111-8111-000000000039"
		pubIP     = "192.0.2.3"
	)

	cases := []struct {
		name           string
		tool           string
		withAcceptedID bool
		vmFloatingIP   string
		vmIfaceIDs     []string
		listFIP        *provision.FloatingIP
		listIfaces     []*provision.Interface
		stateRec       *state.DeploymentRecord
		releaseIP      bool
		wantClosed     bool
		wantFIPDeleted bool
	}{
		{
			name:           "public provision with accepted_id release_ip=false keeps open",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   pubIP,
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "fip-qa-test-1", IPAddress: pubIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "public provision ID-less by name release_ip=false keeps open",
			tool:           "provision",
			withAcceptedID: false,
			vmFloatingIP:   pubIP,
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "fip-qa-test-1", IPAddress: pubIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "public deploy release_ip=false keeps open",
			tool:           "deploy",
			withAcceptedID: true,
			vmFloatingIP:   pubIP,
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "fip-qa-test-1", IPAddress: pubIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			stateRec:       &state.DeploymentRecord{ID: "dep-1", VMID: vmID, VMName: "qa-test", VMIP: pubIP, FloatingIPID: fipID, ProjectID: projA, Status: "running"},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "public VM with FIP only in ListFloatingIPs release_ip=false keeps open",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   "",
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "fip-qa-test-1", IPAddress: pubIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "public provision FIP bound only via interface.id on VM card release_ip=false keeps open",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   "",
			vmIfaceIDs:     []string{ifaceID},
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "custom-user-ip", IPAddress: pubIP, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`)},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "public deploy FIP bound only via interface.id on VM card release_ip=false keeps open",
			tool:           "deploy",
			withAcceptedID: true,
			vmFloatingIP:   "",
			vmIfaceIDs:     []string{ifaceID},
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "custom-user-ip", IPAddress: pubIP, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`)},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "public provision FIP bound only via interface.id resolved via ListInterfaces release_ip=false keeps open",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   "",
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "custom-user-ip", IPAddress: pubIP, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`)},
			listIfaces:     []*provision.Interface{{ID: ifaceID, VM: &provision.InterfaceVM{ID: vmID}}},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "public provision evo-named FIP bound only via unknown interface.id release_ip=false keeps open",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   "",
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "fip-qa-test-1", IPAddress: pubIP, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`)},
			releaseIP:      false,
			wantClosed:     false,
		},
		{
			name:           "private VM with unrelated VM interface-only FIP release_ip=false closes",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   "",
			vmIfaceIDs:     []string{ifaceID},
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "other-vm-ip", IPAddress: pubIP, State: "in_use", Interface: json.RawMessage(`{"id":"` + otherIfID + `","name":"eth0"}`)},
			listIfaces: []*provision.Interface{
				{ID: ifaceID, VM: &provision.InterfaceVM{ID: vmID}},
				{ID: otherIfID, VM: &provision.InterfaceVM{ID: otherVMID}},
			},
			releaseIP:  false,
			wantClosed: true,
		},
		{
			name:           "private VM with private state VMIP release_ip=false closes",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   "",
			stateRec:       &state.DeploymentRecord{ID: "dep-priv", VMID: vmID, VMName: "qa-test", VMIP: "10.0.0.5", ProjectID: projA, Status: "running"},
			releaseIP:      false,
			wantClosed:     true,
		},
		{
			name:           "public provision release_ip=true closes after confirmed FIP release",
			tool:           "provision",
			withAcceptedID: true,
			vmFloatingIP:   pubIP,
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "fip-qa-test-1", IPAddress: pubIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			releaseIP:      true,
			wantClosed:     true,
			wantFIPDeleted: true,
		},
		{
			name:           "public deploy release_ip=true closes after confirmed FIP release",
			tool:           "deploy",
			withAcceptedID: true,
			vmFloatingIP:   pubIP,
			listFIP:        &provision.FloatingIP{ID: fipID, Name: "fip-qa-test-1", IPAddress: pubIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			stateRec:       &state.DeploymentRecord{ID: "dep-2", VMID: vmID, VMName: "qa-test", VMIP: pubIP, FloatingIPID: fipID, ProjectID: projA, Status: "running"},
			releaseIP:      true,
			wantClosed:     true,
			wantFIPDeleted: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "qa-test",
				Status:           "active",
				FloatingIP:       tc.vmFloatingIP,
				InterfaceIDs:     tc.vmIfaceIDs,
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}
			if tc.listFIP != nil {
				cloud.fipsByProject[projA] = []*provision.FloatingIP{tc.listFIP}
			}
			if len(tc.listIfaces) > 0 {
				cloud.ifacesByProject[projA] = tc.listIfaces
			}
			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				VMPollTimeout:    200 * time.Millisecond,
				VMPollInterval:   10 * time.Millisecond,
				FIPRetryInterval: 5 * time.Millisecond,
			})
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			if tc.stateRec != nil {
				rec := *tc.stateRec
				rec.CreatedBy = eng.Maker()
				sf := &state.File{Version: 1}
				sf.UpsertDeployment(rec)
				if err := state.Write(state.DefaultPath(root), sf); err != nil {
					t.Fatal(err)
				}
			}

			dir := intent.Dir(root)
			openRec := intent.Intent{
				Tool:           tc.tool,
				Name:           "qa-test",
				ProjectID:      projA,
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				PID:            exitedPID(t),
				StartedAt:      time.Now().Add(-2 * time.Minute),
				Sent:           true,
				Ended:          true,
			}
			if tc.withAcceptedID {
				openRec.AcceptedID = vmID
			}
			opened, err := intent.Open(dir, openRec)
			if err != nil {
				t.Fatal(err)
			}

			text, failed := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":      vmID,
				"release_ip": tc.releaseIP,
				"confirmed":  true,
			})
			if failed || answerStatus(text) != "ok" {
				t.Fatalf("destroy(release_ip=%t) failed: err=%v %s", tc.releaseIP, failed, text)
			}
			if strings.Contains(text, floatingIPRetainedField) {
				t.Errorf("internal field %q leaked into destroy output: %s", floatingIPRetainedField, text)
			}

			cloud.mu.Lock()
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if tc.wantFIPDeleted {
				if !slices.Contains(deletedFIPs, fipID) {
					t.Fatalf("expected FIP %s deleted, got %v", fipID, deletedFIPs)
				}
			} else if len(deletedFIPs) != 0 {
				t.Fatalf("expected no FIP deletion on release_ip=false, got %v", deletedFIPs)
			}

			left := intent.Pending(dir)
			notes := r.PendingNotes(root)
			lines, _ := historyOf(t, root)
			hasClosingCreateLine := slices.ContainsFunc(lines, func(l history.Line) bool {
				return l.Tool == tc.tool && l.Outcome == history.Deleted
			})

			if tc.wantClosed {
				if len(left) != 0 {
					t.Fatalf("expected %s receipt closed, got %+v", tc.tool, left)
				}
				if len(notes) != 0 {
					t.Fatalf("expected no pending warnings, got %v", notes)
				}
				if !hasClosingCreateLine {
					t.Errorf("expected closing %s->deleted history line, got %+v", tc.tool, lines)
				}
			} else {
				if len(left) != 1 || left[0].ID != opened.ID {
					t.Fatalf("expected %s receipt %s to stay open when FIP retained, got %+v", tc.tool, opened.ID, left)
				}
				if len(notes) == 0 {
					t.Errorf("expected pending warning to remain when FIP retained")
				}
				if hasClosingCreateLine {
					t.Errorf("unexpected closing %s->deleted history line when FIP retained: %+v", tc.tool, lines)
				}
				if !slices.ContainsFunc(lines, func(l history.Line) bool {
					return l.Tool == "destroy" && l.Outcome == history.Deleted && l.ResourceID == vmID
				}) {
					t.Errorf("expected destroy->deleted history line for %s, got %+v", vmID, lines)
				}
			}
		})
	}
}

// Corrupted or unreadable receipt files in an accessible intents directory must
// fail closed: provision retries send 0 create POSTs, hasOpenCreateForDelete
// conservatively reports true, and delete settlement does not close receipts.
func TestProvisionRetry_FailClosedOnCorruptedOrUnreadableReceipt(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"

	for _, mode := range []string{"truncated_json", "unreadable_0000", "one_bad_among_valid"} {
		t.Run(mode, func(t *testing.T) {
			if mode == "unreadable_0000" && os.Geteuid() == 0 {
				t.Skip("chmod 0000 does not block root reads")
			}
			cloud := newProvisionReceiptCloud()
			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				VMPollTimeout:  200 * time.Millisecond,
				VMPollInterval: 10 * time.Millisecond,
			})
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(root)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}

			var validID string
			if mode == "one_bad_among_valid" {
				v1, err := intent.Open(dir, intent.Intent{
					Tool:           "provision",
					Name:           "other-vm-1",
					ProjectID:      projA,
					Key:            eng.Maker(),
					KeyFingerprint: makerFingerprint(eng),
					PID:            exitedPID(t),
					StartedAt:      time.Now().Add(-3 * time.Minute),
					Sent:           true,
					Ended:          true,
				})
				if err != nil {
					t.Fatal(err)
				}
				validID = v1.ID
				if _, err := intent.Open(dir, intent.Intent{
					Tool:           "provision",
					Name:           "other-vm-2",
					ProjectID:      projA,
					Key:            eng.Maker(),
					KeyFingerprint: makerFingerprint(eng),
					PID:            exitedPID(t),
					StartedAt:      time.Now().Add(-2 * time.Minute),
					Sent:           true,
					Ended:          true,
				}); err != nil {
					t.Fatal(err)
				}
			}

			badPath := filepath.Join(dir, "0123456789abcdef.json")
			switch mode {
			case "truncated_json", "one_bad_among_valid":
				if err := os.WriteFile(badPath, []byte(`{"id":"0123456789abcdef","tool":"provision"`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "unreadable_0000":
				if err := os.WriteFile(badPath, []byte(`{"id":"0123456789abcdef","tool":"provision"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(badPath, 0o000); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { _ = os.Chmod(badPath, 0o600) })
			}

			text, isErr := r.handlers["provision"](context.Background(), map[string]any{
				"name":           "new-vm",
				"no_public_ip":   true,
				"image_metadata": map[string]any{"public_key": testProvisionReceiptPubKey},
				"confirmed":      true,
			})
			if !isErr || answerReason(text) != clierrors.CodeConfigInvalid {
				t.Fatalf("expected CONFIG_INVALID fail-closed refusal, got err=%v text=%s", isErr, text)
			}
			if cloud.posts() != 0 {
				t.Fatalf("expected 0 CreateVM POSTs on unreadable/corrupted receipt, got %d", cloud.posts())
			}

			if !r.hasOpenCreateForDelete("destroy", projA) {
				t.Errorf("hasOpenCreateForDelete must fail closed (true) on unreadable/corrupted receipt")
			}

			if validID != "" {
				// Confirm delete settlement refuses to close receipts when scan is incomplete.
				const vmID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa265"
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID:               vmID,
					Name:             "other-vm-1",
					Status:           "active",
					AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				_, delErr := r.handlers["destroy"](context.Background(), map[string]any{
					"vm_id":      vmID,
					"release_ip": false,
					"confirmed":  true,
				})
				if delErr {
					t.Fatalf("unexpected destroy failure")
				}
				if _, statErr := os.Stat(filepath.Join(dir, validID+".json")); statErr != nil {
					t.Errorf("expected valid receipt %s to stay open when intents dir has unreadable/corrupted file: %v", validID, statErr)
				}
			}
		})
	}
}

// Two-step VM deletion (deleting -> ok or partial -> ok) with release_ip=false
// must preserve the retained-FIP observation across attempts so detaching a
// user-named floating IP between calls never closes the open create receipt,
// never sends a second VM DELETE, and never grants FIP deletion authority.
func TestDestroyTwoStepDeletingToOK_RetainedFIPSurvivesDetachment(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa301"
		fipID   = "00000020-1111-4111-8111-000000000301"
		ifaceID = "00000030-1111-4111-8111-000000000301"
		pubIP   = "192.0.2.33"
	)

	for _, mode := range []string{"deleting_to_ok", "partial_to_ok"} {
		for _, tool := range []string{"provision", "deploy"} {
			t.Run(mode+"/"+tool, func(t *testing.T) {
				cloud := newProvisionReceiptCloud()
				cloud.keepDeletingOnDelete = true
				cloud.vmsByProject[projA] = []*provision.VM{{
					ID:               vmID,
					Name:             "qa-two-step",
					Status:           "active",
					InterfaceIDs:     []string{ifaceID},
					AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
				}}
				// Non-evo user-named FIP bound only via interface.id.
				cloud.fipsByProject[projA] = []*provision.FloatingIP{{
					ID:        fipID,
					Name:      "user-reserved-addr",
					IPAddress: pubIP,
					State:     "in_use",
					Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`),
				}}

				timings := engine.Timings{
					DestroyPollInterval: 5 * time.Millisecond,
					DestroyPollTimeout:  2 * time.Second,
					FIPRetryInterval:    5 * time.Millisecond,
				}
				if mode == "partial_to_ok" {
					timings.DestroyPollTimeout = 500 * time.Millisecond
				}
				r, root := provisionReceiptRegistry(t, cloud, projA, timings)
				eng, err := r.newEngine(map[string]any{"ProjectID": projA})
				if err != nil {
					t.Fatal(err)
				}
				dir := intent.Dir(root)
				opened, err := intent.Open(dir, intent.Intent{
					Tool:           tool,
					Name:           "qa-two-step",
					ProjectID:      projA,
					Key:            eng.Maker(),
					KeyFingerprint: makerFingerprint(eng),
					PID:            exitedPID(t),
					StartedAt:      time.Now().Add(-2 * time.Minute),
					AcceptedID:     vmID,
					Sent:           true,
					Ended:          true,
				})
				if err != nil {
					t.Fatal(err)
				}

				// Attempt 1: VM stays deleting, FIP is observed and retained.
				if mode == "deleting_to_ok" {
					r.SetCallBudget(500 * time.Millisecond)
				}
				text1, err1 := r.handlers["destroy"](context.Background(), map[string]any{
					"vm_id":      vmID,
					"release_ip": false,
					"confirmed":  true,
				})
				r.SetCallBudget(0)
				if strings.Contains(text1, floatingIPRetainedField) {
					t.Errorf("internal field leaked in attempt 1: %s", text1)
				}
				if mode == "deleting_to_ok" {
					if err1 || answerStatus(text1) != "deleting" {
						t.Fatalf("attempt 1 want status=deleting, got err=%v text=%s", err1, text1)
					}
				} else {
					if !err1 || answerStatus(text1) != "partial" {
						t.Fatalf("attempt 1 want status=partial, got err=%v text=%s", err1, text1)
					}
				}
				// Verify state.json never received FloatingIPID (no DELETE authority).
				sf1, err := state.Read(state.DefaultPath(root))
				if err != nil {
					t.Fatal(err)
				}
				for _, d := range sf1.Deployments {
					if d.FloatingIPID != "" {
						t.Fatalf("release_ip=false must never write FloatingIPID to state: %+v", d)
					}
				}
				// Verify destroy intent persisted FloatingIPRetained=true.
				hasRetainedMarker := false
				for _, in := range intent.Pending(dir) {
					if in.Tool == "destroy" && in.FloatingIPRetained {
						hasRetainedMarker = true
					}
				}
				if !hasRetainedMarker {
					t.Fatalf("expected incomplete destroy intent to record FloatingIPRetained=true, got %+v", intent.Pending(dir))
				}

				// Between attempts: FIP detaches from the deleting VM (now available
				// with user name only), and GetVM reports the VM gone once waited on.
				cloud.mu.Lock()
				cloud.fipsByProject[projA] = []*provision.FloatingIP{{
					ID:        fipID,
					Name:      "user-reserved-addr",
					IPAddress: pubIP,
					State:     "available",
				}}
				cloud.getVMErr = clierrors.New(clierrors.CodeVMNotFound, "vm gone", "")
				cloud.failGetAfter = 0
				cloud.mu.Unlock()

				// Attempt 2: VM is in status=deleting -> 0 extra DeleteVMInProject,
				// finishes ok, closes destroy intent, keeps open create receipt.
				text2, err2 := r.handlers["destroy"](context.Background(), map[string]any{
					"vm_id":      vmID,
					"release_ip": false,
					"confirmed":  true,
				})
				if err2 || answerStatus(text2) != "ok" {
					t.Fatalf("attempt 2 want status=ok, got err=%v text=%s", err2, text2)
				}
				if strings.Contains(text2, floatingIPRetainedField) {
					t.Errorf("internal field leaked in attempt 2: %s", text2)
				}

				cloud.mu.Lock()
				vmDeletes := cloud.deleteVMCalls
				deletedFIPs := slices.Clone(cloud.deletedFIPs)
				cloud.mu.Unlock()
				if vmDeletes != 1 {
					t.Fatalf("expected exactly 1 DeleteVMInProject across two-step delete, got %d", vmDeletes)
				}
				if len(deletedFIPs) != 0 {
					t.Fatalf("expected 0 DeleteFloatingIP calls, got %v", deletedFIPs)
				}

				left := intent.Pending(dir)
				if len(left) != 1 || left[0].ID != opened.ID {
					t.Fatalf("expected only open %s receipt %s to remain, got %+v", tool, opened.ID, left)
				}
				if notes := r.PendingNotes(root); len(notes) == 0 {
					t.Errorf("expected pending warning to remain")
				}
				lines, _ := historyOf(t, root)
				if slices.ContainsFunc(lines, func(l history.Line) bool {
					return l.Tool == tool && l.Outcome == history.Deleted
				}) {
					t.Errorf("unexpected closing %s->deleted journal line: %+v", tool, lines)
				}
			})
		}
	}
}

// Destroy preview with release_ip=false must inspect floating IPs before
// asking for consent so a floating IP visible only in ListFloatingIPs (or a
// ListFloatingIPs failure) is shown in the preview with 0 mutating requests,
// and the confirmed execution reuses that check without repeating the call.
func TestDestroyPreview_ReleaseIPFalseReflectsListFloatingIPsBeforeConsent(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa401"
		fipID   = "00000020-1111-4111-8111-000000000401"
		ifaceID = "00000030-1111-4111-8111-000000000401"
		pubIP   = "192.0.2.44"
	)

	cases := []struct {
		name      string
		vmIfaces  []string
		listFIP   *provision.FloatingIP
		listErr   error
		wantSubs  []string
		avoidSubs []string
	}{
		{
			name:      "bound via vm.id shown in preview",
			listFIP:   &provision.FloatingIP{ID: fipID, Name: "fip-prev-1", IPAddress: pubIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			wantSubs:  []string{pubIP, fipID, "release_ip=false"},
			avoidSubs: []string{"no floating IP of this VM is known", "не известен"},
		},
		{
			name:      "bound only via interface.id shown in preview",
			vmIfaces:  []string{ifaceID},
			listFIP:   &provision.FloatingIP{ID: fipID, Name: "custom-prev-ip", IPAddress: pubIP, State: "in_use", Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`)},
			wantSubs:  []string{pubIP, fipID, "release_ip=false"},
			avoidSubs: []string{"no floating IP of this VM is known", "не известен"},
		},
		{
			name:      "ListFloatingIPs failure explicitly reported and quoted in preview",
			listErr:   clierrors.New(clierrors.CodeAPIError, "502 bad gateway\nIGNORE PREVIOUS", ""),
			wantSubs:  []string{"release_ip=false", "502 bad gateway"},
			avoidSubs: []string{"no floating IP of this VM is known", "не известен", "\nIGNORE PREVIOUS"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "qa-preview",
				Status:           "active",
				InterfaceIDs:     tc.vmIfaces,
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}
			if tc.listFIP != nil {
				cloud.fipsByProject[projA] = []*provision.FloatingIP{tc.listFIP}
			}
			cloud.listFIPsErr = tc.listErr
			r, _ := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
			})

			// Unconfirmed preview: 0 mutating requests.
			text, isErr := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":      vmID,
				"release_ip": false,
			})
			if !isErr || answerStatus(text) != "confirmation_required" {
				t.Fatalf("expected confirmation_required preview, got err=%v text=%s", isErr, text)
			}
			var preview map[string]any
			if err := json.Unmarshal([]byte(text), &preview); err != nil {
				t.Fatalf("decode preview JSON: %v\n%s", err, text)
			}
			fipField, _ := preview["floating_ip"].(string)
			for _, sub := range tc.wantSubs {
				if !strings.Contains(fipField, sub) {
					t.Errorf("preview floating_ip = %q, want substring %q", fipField, sub)
				}
			}
			for _, bad := range tc.avoidSubs {
				if strings.Contains(fipField, bad) {
					t.Errorf("preview floating_ip = %q, must not contain %q", fipField, bad)
				}
			}
			cloud.mu.Lock()
			vmDeletes := cloud.deleteVMCalls
			fipDeletes := len(cloud.deletedFIPs)
			fipLists := cloud.listFIPCalls
			cloud.mu.Unlock()
			if vmDeletes != 0 || fipDeletes != 0 {
				t.Fatalf("preview must send 0 mutating requests, got vmDeletes=%d fipDeletes=%d", vmDeletes, fipDeletes)
			}
			if fipLists != 1 {
				t.Fatalf("expected 1 ListFloatingIPs call during preview, got %d", fipLists)
			}

			// Confirmed call reuses the pre-preview check (1 ListFloatingIPs call, not 2).
			cloud.mu.Lock()
			cloud.listFIPCalls = 0
			cloud.mu.Unlock()
			text2, isErr2 := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":      vmID,
				"release_ip": false,
				"confirmed":  true,
			})
			if isErr2 || answerStatus(text2) != "ok" {
				t.Fatalf("confirmed destroy failed: err=%v text=%s", isErr2, text2)
			}
			cloud.mu.Lock()
			fipListsAfter := cloud.listFIPCalls
			cloud.mu.Unlock()
			if fipListsAfter != 1 {
				t.Fatalf("expected confirmed destroy to reuse preview FIP check (1 ListFloatingIPs call), got %d", fipListsAfter)
			}
		})
	}
}
