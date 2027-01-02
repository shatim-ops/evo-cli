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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

const testProvisionReceiptPubKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAqpH6CquGwydHHTrIDK/mcZXCUnNqEnugLa3ugpoznp"

func answerCleanupPending(answer string) bool {
	if !strings.Contains(answer, `"cleanup_pending"`) {
		return false
	}
	var result struct {
		Pending bool `json:"cleanup_pending"`
	}
	return json.Unmarshal([]byte(answer), &result) == nil && result.Pending
}

type provisionReceiptCloud struct {
	*cancelCloud
	mu                   sync.Mutex
	vmsByProject         map[string][]*provision.VM
	fipsByProject        map[string][]*provision.FloatingIP
	ifacesByProject      map[string][]*provision.Interface
	deletedFIPs          []string
	listVMsErr           error
	listFIPsErr          error
	getFIPErr            error
	listIfacesErr        error
	listFIPCalls         int
	onListFIPs           func()
	deleteVMCalls        int
	keepDeletingOnDelete bool
	deleteVMErr          error
	onDeleteVM           func()
	hideInList           map[string]bool
	createErr            error
	getVMErr             error
	getVMCalls           int
	failGetAfter         int
	onGetVM              func()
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
	c.listFIPCalls++
	hook := c.onListFIPs
	lerr := c.listFIPsErr
	var out []*provision.FloatingIP
	if lerr == nil {
		for _, f := range c.fipsByProject[projectID] {
			cp := *f
			out = append(out, &cp)
		}
	}
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	if lerr != nil {
		return nil, lerr
	}
	return out, nil
}

func (c *provisionReceiptCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.getFIPErr != nil {
		return nil, c.getFIPErr
	}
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
	if c.listVMsErr != nil {
		return nil, c.listVMsErr
	}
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
	hook := c.onGetVM
	var found *provision.VM
	for _, list := range c.vmsByProject {
		for _, vm := range list {
			if sameResourceID(vm.ID, id) {
				cp := *vm
				found = &cp
				break
			}
		}
	}
	c.mu.Unlock()
	if hook != nil {
		hook()
	}
	if getErr != nil && callNum > failAfter {
		if clierrors.Reason(getErr) == clierrors.CodeVMNotFound {
			c.mu.Lock()
			c.hideInList[id] = true
			c.mu.Unlock()
		}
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
	cb := c.onDeleteVM
	delErr := c.deleteVMErr
	c.deleteVMCalls++
	list := c.vmsByProject[projectID]
	found := false
	for i, vm := range list {
		if vm.ID == id {
			found = true
			if c.keepDeletingOnDelete {
				vm.Status = "deleting"
			} else {
				c.vmsByProject[projectID] = append(list[:i], list[i+1:]...)
				delete(c.hideInList, id)
			}
			break
		}
	}
	c.mu.Unlock()
	if cb != nil {
		cb()
	}
	if !found {
		return clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
	}
	if delErr != nil {
		return delErr
	}
	return nil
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
	text1, isErr1 := withTestApproval(r.handlers["provision"])(context.Background(), baseArgs(projA, "vm-lost"))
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
	text2, isErr2 := withTestApproval(r.handlers["provision"])(context.Background(), baseArgs(projA, "vm-lost"))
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
	text3, isErr3 := withTestApproval(r.handlers["provision"])(context.Background(), baseArgs(projA, "vm-lost"))
	if !isErr3 || answerStatus(text3) != "confirmation_required" || cloud.posts() != 1 {
		t.Fatalf("second blind retry must still stop with posts=1, got err=%v posts=%d %s", isErr3, cloud.posts(), text3)
	}
	if left := intent.Pending(dir); len(left) != 1 || left[0].ID != origReceiptID {
		t.Fatalf("open receipt must stay intact until explicit decision or reconciliation: %+v", left)
	}

	// Step 4: same VM name in another project is NOT blocked by project A's receipt.
	textOtherProj, isErrOtherProj := withTestApproval(r.handlers["provision"])(context.Background(), baseArgs(projB, "vm-lost"))
	if isErrOtherProj || answerStatus(textOtherProj) != "creating" {
		t.Fatalf("same VM name in project B should not be blocked by project A receipt: err=%v %s", isErrOtherProj, textOtherProj)
	}
	if got := cloud.posts(); got != 2 {
		t.Fatalf("after project B create: posts = %d, want 2", got)
	}

	// Step 5: explicit one-use retry_confirmation authorizes one new create in project A and retires the old receipt.
	retryArgs := baseArgs(projA, "vm-lost")
	retryArgs["retry_confirmation"] = token
	textApproved, isErrApproved := withTestApproval(r.handlers["provision"])(context.Background(), retryArgs)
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
	replayed, isErrReplayed := withTestApproval(r.handlers["provision"])(context.Background(), retryArgs)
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

	_, isErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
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

	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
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

	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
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
	retryText, retryErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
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

	firstText, firstErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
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
				hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
				if !hasCreate {
					t.Fatalf("expected %s receipt %s to stay open when FIP retained, got %+v", tc.tool, opened.ID, left)
				}
				hasDestroy := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.Tool == "destroy" && in.FloatingIPRetained })
				if !hasDestroy || len(left) != 2 {
					t.Fatalf("expected %s receipt %s and retained-FIP destroy receipt to stay open, got %+v", tc.tool, opened.ID, left)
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
// fail closed: provision retries send 0 create POSTs, receipt scans return an
// error, retained-FIP lookup fails closed, and delete settlement does not close
// receipts.
func TestProvisionRetry_FailClosedOnCorruptedOrUnreadableReceipt(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"

	for _, mode := range []string{"truncated_json", "unreadable_0000", "one_bad_among_valid", "missing_tool_sent", "blank_tool_sent"} {
		t.Run(mode, func(t *testing.T) {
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
			if mode == "one_bad_among_valid" || mode == "missing_tool_sent" || mode == "blank_tool_sent" {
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
			case "missing_tool_sent":
				if err := os.WriteFile(badPath, []byte(`{"id":"0123456789abcdef","sent":true,"ended":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "blank_tool_sent":
				if err := os.WriteFile(badPath, []byte(`{"id":"0123456789abcdef","tool":"   ","sent":true,"ended":true}`), 0o600); err != nil {
					t.Fatal(err)
				}
			case "unreadable_0000":
				if err := os.WriteFile(badPath, []byte(`{"id":"0123456789abcdef","tool":"provision"}`), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Chmod(badPath, 0o000); err != nil {
					t.Fatal(err)
				}
				if _, rerr := os.ReadFile(badPath); rerr == nil {
					// On Windows or when running as root, chmod 0000 does not block reads.
					// Replacing the receipt path with a directory triggers a read error on every OS.
					_ = os.Chmod(badPath, 0o600)
					if err := os.Remove(badPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(badPath, 0o700); err != nil {
						t.Fatal(err)
					}
				} else {
					t.Cleanup(func() { _ = os.Chmod(badPath, 0o600) })
				}
			}

			text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{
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

			pending, scanErr := intent.PendingForChecked(dir, r.sameRecordProject(projA))
			if !stderrors.Is(scanErr, intent.ErrReceiptRead) || validID != "" && !slices.ContainsFunc(pending, func(in intent.Intent) bool { return in.ID == validID }) {
				t.Fatalf("checked scan must report unreadable files and retain valid receipts: %v, %v", pending, scanErr)
			}
			for _, tool := range []string{"deploy", "deploy_apply", "provision", "disk_create"} {
				tl, _ := r.Lookup(tool)
				writes := 0
				h := r.intended(tl, func(ctx context.Context, args map[string]any) (string, bool) {
					writes++
					_ = httpretry.NoteWrite(ctx)
					return `{"status":"created"}`, false
				})
				args := map[string]any{"confirmed": true, "name": "new"}
				if tool == "provision" {
					args["vm_id"] = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa265"
				}
				answer, failed := h(context.Background(), args)
				if !failed || answerReason(answer) != clierrors.CodeConfigInvalid || writes != 0 {
					t.Fatalf("%s with invalid receipt: writes=%d answer=%s", tool, writes, answer)
				}
			}
			if _, scanErr := intent.ReadRecords(dir, r.sameRecordProject(projA)); scanErr == nil {
				t.Errorf("intent.ReadRecords must return an error on unreadable/corrupted receipt")
			}
			if prior := r.hasRetainedFIPDestroyIntent(context.Background(), projA, "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa265", "other-vm-1", eng); !prior.Retained || !prior.Unknown {
				t.Errorf("hasRetainedFIPDestroyIntent must fail closed (Retained=true, Unknown=true) on unreadable/corrupted receipt, got %+v", prior)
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
				var origHeldID string
				var origHeldStart time.Time
				hasRetainedMarker := false
				for _, in := range intent.Pending(dir) {
					if in.Tool == "destroy" && in.FloatingIPRetained {
						hasRetainedMarker = true
						if in.Held {
							origHeldID = in.ID
							origHeldStart = in.StartedAt
						}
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
				// finishes ok, records final deleted outcome in history, keeps open
				// create receipt and retained-FIP destroy receipt.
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
				var createCount, destroyCount int
				var retainedDestroy intent.Intent
				for _, in := range left {
					switch {
					case in.ID == opened.ID && in.Tool == tool:
						createCount++
					case in.Tool == "destroy" && in.FloatingIPRetained && slices.Equal(in.RetainedFloatingIPIDs, []string{fipID}) && !in.RetainedFloatingIPUnknown:
						destroyCount++
						retainedDestroy = in
					default:
						t.Fatalf("unexpected pending receipt %+v in %+v", in, left)
					}
				}
				if len(left) != 2 || createCount != 1 || destroyCount != 1 {
					t.Fatalf("expected exactly 2 receipts (%s %s + retained-FIP destroy %s), got %+v", tool, opened.ID, fipID, left)
				}
				if mode == "deleting_to_ok" {
					if retainedDestroy.ID != origHeldID || !retainedDestroy.Held || !retainedDestroy.StartedAt.Equal(origHeldStart) || !retainedDestroy.SameMaker(eng.Maker(), makerFingerprint(eng)) {
						t.Fatalf("Held destroy receipt metadata altered: got %+v (want id=%s started=%v)", retainedDestroy, origHeldID, origHeldStart)
					}
				}
				if notes := r.PendingNotes(root); len(notes) == 0 {
					t.Errorf("expected pending warning to remain")
				}
				// Doctor must keep the retained-FIP destroy receipt open and name fipID while it exists.
				cloud.mu.Lock()
				cloud.vmsByProject[projA] = nil
				cloud.mu.Unlock()
				if detail, settled, _, _ := r.checkPending(context.Background(), retainedDestroy, eng, ""); settled || !strings.Contains(detail, fipID) {
					t.Fatalf("doctor must keep retained-FIP receipt open and name %s: settled=%v detail=%q", fipID, settled, detail)
				}
				lines, _ := historyOf(t, root)
				if !slices.ContainsFunc(lines, func(l history.Line) bool {
					return l.Tool == "destroy" && l.Outcome == history.Deleted && l.ResourceID == vmID
				}) {
					t.Errorf("expected final destroy->deleted history line for %s, got %+v", vmID, lines)
				}
				for _, live := range history.Live(lines) {
					if live.ResourceID == vmID || live.Tool == "destroy" {
						t.Errorf("deleted VM %s or its destroy must not remain in history.Live: %+v", vmID, history.Live(lines))
					}
				}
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

// Default destroy (without explicit release_ip, i.e. releaseIP=true) must still
// detect a custom-named floating IP attached only via interface.id (from the VM
// card or ListInterfaces), surface it in the preview, keep the open create
// receipt intact, and never grant automatic DeleteFloatingIP authority.
func TestDestroyDefaultReleaseIP_InterfaceBoundUserFIPKeptAndReceiptOpen(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa501"
		fipID   = "00000020-1111-4111-8111-000000000501"
		ifaceID = "00000030-1111-4111-8111-000000000501"
		pubIP   = "192.0.2.55"
	)

	cases := []struct {
		name       string
		tool       string
		vmIfaces   []string
		listIfaces []*provision.Interface
	}{
		{
			name:     "provision via VM interface_ids",
			tool:     "provision",
			vmIfaces: []string{ifaceID},
		},
		{
			name:     "deploy via VM interface_ids",
			tool:     "deploy",
			vmIfaces: []string{ifaceID},
		},
		{
			name:       "provision via ListInterfaces",
			tool:       "provision",
			listIfaces: []*provision.Interface{{ID: ifaceID, VM: &provision.InterfaceVM{ID: vmID}}},
		},
		{
			name:       "deploy via ListInterfaces",
			tool:       "deploy",
			listIfaces: []*provision.Interface{{ID: ifaceID, VM: &provision.InterfaceVM{ID: vmID}}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "user-fip-vm",
				Status:           "active",
				InterfaceIDs:     tc.vmIfaces,
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}
			cloud.fipsByProject[projA] = []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "custom-user-ip",
				IPAddress: pubIP,
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`),
			}}
			if len(tc.listIfaces) > 0 {
				cloud.ifacesByProject[projA] = tc.listIfaces
			}

			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
				FIPRetryInterval:    5 * time.Millisecond,
			})
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(root)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           tc.tool,
				Name:           "user-fip-vm",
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

			// Preview without release_ip (default releaseIP=true): 0 mutations, FIP shown as kept.
			prevText, prevErr := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id": vmID,
			})
			if !prevErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview want confirmation_required, got err=%v text=%s", prevErr, prevText)
			}
			var preview map[string]any
			if err := json.Unmarshal([]byte(prevText), &preview); err != nil {
				t.Fatalf("decode preview: %v\n%s", err, prevText)
			}
			fipField, _ := preview["floating_ip"].(string)
			for _, want := range []string{pubIP, fipID} {
				if !strings.Contains(fipField, want) {
					t.Errorf("preview floating_ip = %q, want %q", fipField, want)
				}
			}
			for _, bad := range []string{"will be released", "будет освобождён", "no floating IP of this VM is known", "не известен", "release_ip=false"} {
				if strings.Contains(fipField, bad) {
					t.Errorf("preview floating_ip = %q, must not contain %q", fipField, bad)
				}
			}
			cloud.mu.Lock()
			if cloud.deleteVMCalls != 0 || len(cloud.deletedFIPs) != 0 || cloud.listFIPCalls != 1 {
				cloud.mu.Unlock()
				t.Fatalf("preview calls: vmDeletes=%d fipDeletes=%d fipLists=%d", cloud.deleteVMCalls, len(cloud.deletedFIPs), cloud.listFIPCalls)
			}
			cloud.mu.Unlock()

			// Confirmed destroy without release_ip: 1 VM DELETE, 0 FIP DELETE, create receipt kept open.
			text, isErr := r.handlers["destroy"](context.Background(), map[string]any{
				"vm_id":     vmID,
				"confirmed": true,
			})
			if isErr || answerStatus(text) != "ok" {
				t.Fatalf("destroy failed: err=%v text=%s", isErr, text)
			}
			if strings.Contains(text, floatingIPRetainedField) {
				t.Errorf("internal field leaked in destroy output: %s", text)
			}

			cloud.mu.Lock()
			vmDeletes := cloud.deleteVMCalls
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if vmDeletes != 1 {
				t.Fatalf("expected 1 VM DELETE, got %d", vmDeletes)
			}
			if len(deletedFIPs) != 0 {
				t.Fatalf("expected 0 FIP DELETE calls, got %v", deletedFIPs)
			}

			sf, err := state.Read(state.DefaultPath(root))
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range sf.Deployments {
				if d.FloatingIPID != "" {
					t.Fatalf("user-owned FIP must never be saved as FloatingIPID: %+v", d)
				}
			}

			left := intent.Pending(dir)
			hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
			hasDestroy := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.Tool == "destroy" && in.FloatingIPRetained })
			if !hasCreate || !hasDestroy || len(left) != 2 {
				t.Fatalf("expected open %s receipt %s and retained-FIP destroy receipt to remain, got %+v", tc.tool, opened.ID, left)
			}
			if notes := r.PendingNotes(root); len(notes) == 0 {
				t.Errorf("expected pending warning to remain")
			}
			lines, _ := historyOf(t, root)
			if slices.ContainsFunc(lines, func(l history.Line) bool {
				return l.Tool == tc.tool && l.Outcome == history.Deleted
			}) {
				t.Errorf("unexpected closing %s->deleted history line: %+v", tc.tool, lines)
			}
		})
	}
}

// When ListInterfaces returns a non-empty list that omits a bound FIP's
// interface.id, ownership by another VM is NOT proved: destroy must warn, keep
// the create receipt open, and send 0 FIP DELETEs. When ListInterfaces proves
// that interface.id belongs to a different VM, the create receipt closes cleanly.
func TestDestroyInterfaceSnapshotMismatch_ConservativelyKeepsReceiptOpen(t *testing.T) {
	const (
		projA     = "11111111-1111-4111-8111-111111111111"
		vmID      = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa511"
		otherVMID = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa512"
		fipID     = "00000020-1111-4111-8111-000000000511"
		ifaceA    = "00000030-1111-4111-8111-000000000511"
		ifaceB    = "00000030-1111-4111-8111-000000000512"
		pubIP     = "192.0.2.66"
	)

	cases := []struct {
		name           string
		listIfaces     []*provision.Interface
		passReleaseOff bool
		wantClosed     bool
		wantWarning    bool
	}{
		{
			name:           "interface A missing from non-empty ListInterfaces (only B) default destroy keeps open with warning",
			listIfaces:     []*provision.Interface{{ID: ifaceB, VM: &provision.InterfaceVM{ID: vmID}}},
			passReleaseOff: false,
			wantClosed:     false,
			wantWarning:    true,
		},
		{
			name:           "interface A missing from non-empty ListInterfaces (only B) release_ip=false keeps open with warning",
			listIfaces:     []*provision.Interface{{ID: ifaceB, VM: &provision.InterfaceVM{ID: vmID}}},
			passReleaseOff: true,
			wantClosed:     false,
			wantWarning:    true,
		},
		{
			name: "control interface A proved on another VM default destroy closes receipt",
			listIfaces: []*provision.Interface{
				{ID: ifaceB, VM: &provision.InterfaceVM{ID: vmID}},
				{ID: ifaceA, VM: &provision.InterfaceVM{ID: otherVMID}},
			},
			passReleaseOff: false,
			wantClosed:     true,
		},
		{
			name: "control interface A proved on another VM release_ip=false closes receipt",
			listIfaces: []*provision.Interface{
				{ID: ifaceB, VM: &provision.InterfaceVM{ID: vmID}},
				{ID: ifaceA, VM: &provision.InterfaceVM{ID: otherVMID}},
			},
			passReleaseOff: true,
			wantClosed:     true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "skew-vm",
				Status:           "active",
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}
			cloud.fipsByProject[projA] = []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "custom-user-ip",
				IPAddress: pubIP,
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + ifaceA + `","name":"eth0"}`),
			}}
			cloud.ifacesByProject[projA] = tc.listIfaces

			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
			})
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(root)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           "provision",
				Name:           "skew-vm",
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

			args := map[string]any{"vm_id": vmID}
			if tc.passReleaseOff {
				args["release_ip"] = false
			}
			prevText, prevErr := r.handlers["destroy"](context.Background(), args)
			if !prevErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview failed: err=%v text=%s", prevErr, prevText)
			}
			var preview map[string]any
			if err := json.Unmarshal([]byte(prevText), &preview); err != nil {
				t.Fatalf("decode preview: %v", err)
			}
			if tc.wantWarning {
				fipPrev, _ := preview["floating_ip"].(string)
				if !strings.Contains(fipPrev, pubIP) || !strings.Contains(fipPrev, fipID) || !strings.Contains(fipPrev, "unconfirmed") {
					t.Errorf("preview floating_ip = %q, want unconfirmed warning naming %s and %s", fipPrev, pubIP, fipID)
				}
			}

			confirmArgs := map[string]any{"vm_id": vmID, "confirmed": true}
			if tc.passReleaseOff {
				confirmArgs["release_ip"] = false
			}
			text, isErr := r.handlers["destroy"](context.Background(), confirmArgs)
			if isErr || answerStatus(text) != "ok" {
				t.Fatalf("destroy failed: err=%v text=%s", isErr, text)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(text), &ans); err != nil {
				t.Fatalf("decode answer: %v", err)
			}
			if tc.wantWarning {
				if warn, _ := ans["warning"].(string); warn == "" {
					t.Errorf("expected warning field when FIP interface owner is unresolved: %s", text)
				}
				if fipOut, _ := ans["floating_ip"].(string); !strings.Contains(fipOut, pubIP) || !strings.Contains(fipOut, fipID) {
					t.Errorf("expected floating_ip field naming %s and %s, got %q", pubIP, fipID, fipOut)
				}
			}

			cloud.mu.Lock()
			vmDeletes := cloud.deleteVMCalls
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if vmDeletes != 1 {
				t.Fatalf("expected 1 VM DELETE, got %d", vmDeletes)
			}
			if len(deletedFIPs) != 0 {
				t.Fatalf("expected 0 FIP DELETE calls, got %v", deletedFIPs)
			}

			left := intent.Pending(dir)
			if tc.wantClosed {
				if len(left) != 0 {
					t.Fatalf("expected create receipt closed when interface belongs to another VM, got %+v", left)
				}
			} else {
				hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
				hasDestroy := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.Tool == "destroy" && in.FloatingIPRetained })
				if !hasCreate || !hasDestroy || len(left) != 2 {
					t.Fatalf("expected create receipt %s and retained-FIP destroy receipt kept open on interface snapshot mismatch, got %+v", opened.ID, left)
				}
			}
		})
	}
}

// A retained floating IP must be persisted onto the active destroy intent
// before DeleteVMInProject is sent. If the VM DELETE is accepted by the cloud
// but its response is lost and the FIP detaches before the retry completes,
// the open create receipt must stay open with 0 FIP DELETE calls.
func TestDestroyLostAnswerAfterDeleteVM_RetainedFIPSurvivesDetachment(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa521"
		fipID   = "00000020-1111-4111-8111-000000000521"
		ifaceID = "00000030-1111-4111-8111-000000000521"
		pubIP   = "192.0.2.77"
	)

	for _, mode := range []string{"default_release_ip", "release_ip_false"} {
		t.Run(mode, func(t *testing.T) {
			cloud := newProvisionReceiptCloud()
			cloud.keepDeletingOnDelete = true
			cloud.deleteVMErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "lost-del-vm",
				Status:           "active",
				InterfaceIDs:     []string{ifaceID},
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}
			cloud.fipsByProject[projA] = []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "user-reserved-addr",
				IPAddress: pubIP,
				State:     "in_use",
				Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`),
			}}

			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
				FIPRetryInterval:    5 * time.Millisecond,
			})
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			dir := intent.Dir(root)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           "provision",
				Name:           "lost-del-vm",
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

			// Verify that FloatingIPRetained and Sent are already durable on disk
			// when DeleteVMInProject runs (surviving a crash before End).
			var persistedBeforeResponse bool
			cloud.onDeleteVM = func() {
				recs, rerr := intent.ReadRecords(dir, nil)
				if rerr != nil {
					return
				}
				for _, in := range recs {
					if in.Tool == "destroy" && in.Sent && in.FloatingIPRetained {
						persistedBeforeResponse = true
					}
				}
			}

			callArgs := map[string]any{"vm_id": vmID, "confirmed": true}
			if mode == "release_ip_false" {
				callArgs["release_ip"] = false
			}
			text1, err1 := r.handlers["destroy"](context.Background(), callArgs)
			if !err1 || answerReason(text1) != clierrors.CodeAPIUnreachable {
				t.Fatalf("attempt 1 want API_UNREACHABLE error, got err=%v text=%s", err1, text1)
			}
			if strings.Contains(text1, floatingIPRetainedField) {
				t.Errorf("internal field leaked on lost-answer error: %s", text1)
			}
			if !persistedBeforeResponse {
				t.Fatalf("expected destroy intent to persist Sent=true and FloatingIPRetained=true before DeleteVMInProject returned")
			}

			// After End, the destroy intent on disk must still carry FloatingIPRetained=true.
			foundEndedDestroy := false
			for _, in := range intent.Pending(dir) {
				if in.Tool == "destroy" && in.Ended && in.Sent && in.FloatingIPRetained {
					foundEndedDestroy = true
				}
			}
			if !foundEndedDestroy {
				t.Fatalf("expected ended destroy intent with Sent=true and FloatingIPRetained=true, got %+v", intent.Pending(dir))
			}

			// state.json must not have gained FloatingIPID (no FIP DELETE authority).
			sf1, err := state.Read(state.DefaultPath(root))
			if err != nil {
				t.Fatal(err)
			}
			for _, d := range sf1.Deployments {
				if d.FloatingIPID != "" {
					t.Fatalf("retained FIP must never be saved as FloatingIPID: %+v", d)
				}
			}

			// Between attempts: FIP detaches and VM finishes deleting.
			cloud.mu.Lock()
			cloud.onDeleteVM = nil
			cloud.deleteVMErr = nil
			cloud.fipsByProject[projA] = []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "user-reserved-addr",
				IPAddress: pubIP,
				State:     "available",
			}}
			cloud.getVMErr = clierrors.New(clierrors.CodeVMNotFound, "vm gone", "")
			cloud.failGetAfter = 0
			cloud.mu.Unlock()

			// Retry completes VM deletion: 0 extra VM DELETEs, 0 FIP DELETEs, create receipt stays open.
			text2, err2 := r.handlers["destroy"](context.Background(), callArgs)
			if err2 || answerStatus(text2) != "ok" {
				t.Fatalf("attempt 2 want status=ok, got err=%v text=%s", err2, text2)
			}
			if strings.Contains(text2, floatingIPRetainedField) {
				t.Errorf("internal field leaked on retry: %s", text2)
			}

			cloud.mu.Lock()
			vmDeletes := cloud.deleteVMCalls
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if vmDeletes != 1 {
				t.Fatalf("expected 1 DeleteVMInProject total, got %d", vmDeletes)
			}
			if len(deletedFIPs) != 0 {
				t.Fatalf("expected 0 DeleteFloatingIP calls, got %v", deletedFIPs)
			}

			left := intent.Pending(dir)
			hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
			hasDestroy := slices.ContainsFunc(left, func(in intent.Intent) bool {
				return in.Tool == "destroy" && in.FloatingIPRetained && slices.Contains(in.RetainedFloatingIPIDs, fipID)
			})
			if !hasCreate || !hasDestroy || len(left) != 2 {
				t.Fatalf("expected open provision receipt %s and retained-FIP destroy receipt (%s) to remain, got %+v", opened.ID, fipID, left)
			}
			lines, _ := historyOf(t, root)
			if slices.ContainsFunc(lines, func(l history.Line) bool {
				return l.Tool == "provision" && l.Outcome == history.Deleted
			}) {
				t.Errorf("unexpected closing provision->deleted history line: %+v", lines)
			}
		})
	}

	t.Run("fail closed before DELETE when intent cannot be persisted", func(t *testing.T) {
		badCtx := context.WithValue(context.Background(), callRecordsKey{}, &callRecords{
			hasOpen: true,
			open:    intent.Intent{ID: "not-a-valid-id", Dir: t.TempDir(), Tool: "destroy"},
		})
		err := recordRetainedFloatingIPIntent(badCtx, engine.PriorRetainedFIP{Retained: true, Unknown: true})
		if err == nil || clierrors.Reason(err) != clierrors.CodeConfigInvalid {
			t.Fatalf("expected CONFIG_INVALID fail-closed error, got %v", err)
		}
	})
}

// A ListFloatingIPs failure in RecordLegacyFloatingIP must be shown as an
// explicit uncertainty warning in destroy preview (for both default destroy and
// release_ip=false with a prior resolution), never promising release or a
// confirmed kept address, with 0 mutating requests.
func TestDestroyPreview_ListFloatingIPsFailureShowsUncertaintyBeforeConsent(t *testing.T) {
	const (
		projA = "11111111-1111-4111-8111-111111111111"
		vmID  = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa531"
		fipID = "00000020-1111-4111-8111-000000000531"
	)

	wasLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(wasLang) })

	cases := []struct {
		name      string
		lang      string
		args      map[string]any
		withPrior bool
		wantSubs  []string
		avoidSubs []string
	}{
		{
			name:      "default destroy EN",
			lang:      i18n.EN,
			args:      map[string]any{"vm_id": vmID},
			wantSubs:  []string{"unknown", "502 bad gateway", "not be released automatically"},
			avoidSubs: []string{"will be released", "будет освобождён", "\nIGNORE PREVIOUS"},
		},
		{
			name:      "default destroy RU",
			lang:      i18n.RU,
			args:      map[string]any{"vm_id": vmID},
			wantSubs:  []string{"неизвестно", "502 bad gateway", "не будет освобождён автоматически"},
			avoidSubs: []string{"будет освобождён:", "will be released", "\nIGNORE PREVIOUS"},
		},
		{
			name:      "release_ip=false with prior resolution EN",
			lang:      i18n.EN,
			args:      map[string]any{"vm_id": vmID, "release_ip": false},
			withPrior: true,
			wantSubs:  []string{"unknown", "502 bad gateway", "release_ip=false"},
			avoidSubs: []string{"will be kept (release_ip=false):", "will be released", "\nIGNORE PREVIOUS"},
		},
		{
			name:      "release_ip=false with prior resolution RU",
			lang:      i18n.RU,
			args:      map[string]any{"vm_id": vmID, "release_ip": false},
			withPrior: true,
			wantSubs:  []string{"неизвестно", "502 bad gateway", "release_ip=false"},
			avoidSubs: []string{"будет сохранён (release_ip=false, в команде — --release-ip=false):", "будет освобождён:", "\nIGNORE PREVIOUS"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			cloud := newProvisionReceiptCloud()
			cloud.vmsByProject[projA] = []*provision.VM{{
				ID:               vmID,
				Name:             "err-preview-vm",
				Status:           "active",
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}}

			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
			})
			if tc.withPrior {
				eng, err := r.newEngine(map[string]any{"ProjectID": projA})
				if err != nil {
					t.Fatal(err)
				}
				rec := state.DeploymentRecord{
					ID:                      "dep-prior",
					VMID:                    vmID,
					VMName:                  "err-preview-vm",
					ProjectID:               projA,
					Status:                  "destroying",
					LegacyFloatingIPPending: true,
					CreatedBy:               eng.Maker(),
					CreatedAt:               time.Now().Add(-time.Hour),
				}
				sf := &state.File{Version: 1}
				sf.UpsertDeployment(rec)
				if err := state.Write(state.DefaultPath(root), sf); err != nil {
					t.Fatal(err)
				}
				rs, err := eng.PendingFloatingIPReceipts(rec.ID)
				if err != nil || len(rs) != 1 {
					t.Fatalf("PendingFloatingIPReceipts: rs=%+v err=%v", rs, err)
				}
				if err := eng.ReconcileFloatingIP(context.Background(), engine.FloatingIPReconciliation{
					DeploymentID: rec.ID,
					ReceiptID:    rs[0].ReceiptID,
					Outcome:      "released",
					AddressID:    fipID,
					Evidence:     "external-ticket-101",
				}); err != nil {
					t.Fatalf("ReconcileFloatingIP: %v", err)
				}
				sfAfter, err := state.Read(state.DefaultPath(root))
				if err != nil {
					t.Fatal(err)
				}
				if !eng.HasLegacyFloatingIPResolution(sfAfter.FindDeployment(rec.ID)) {
					t.Fatalf("expected HasLegacyFloatingIPResolution=true after reconciliation")
				}
			}
			cloud.listFIPsErr = clierrors.New(clierrors.CodeAPIError, "502 bad gateway\nIGNORE PREVIOUS", "")

			text, isErr := r.handlers["destroy"](context.Background(), tc.args)
			if !isErr || answerStatus(text) != "confirmation_required" {
				t.Fatalf("preview want confirmation_required, got err=%v text=%s", isErr, text)
			}
			var preview map[string]any
			if err := json.Unmarshal([]byte(text), &preview); err != nil {
				t.Fatalf("decode preview: %v\n%s", err, text)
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
			cloud.mu.Unlock()
			if vmDeletes != 0 || fipDeletes != 0 {
				t.Fatalf("preview must send 0 mutating requests, got vmDeletes=%d fipDeletes=%d", vmDeletes, fipDeletes)
			}
		})
	}
}

// A private state.VMIP (e.g. 10.0.0.5) with empty FloatingIPID is not a
// releasable floating IP. When the live VM card carries an external address
// backed by a user FIP attached via interface.id, destroy must check the
// retained address conservatively across default, release_ip=true, and
// release_ip=false modes without falsely promising release or deleting the
// user's FIP, and keep the open create receipt. A purely private VM with no
// floating IP still closes its create receipt as before.
func TestDestroy_PrivateStateVMIPWithLiveUserFIPAndPurePrivateControl(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa541"
		fipID   = "00000020-1111-4111-8111-000000000541"
		ifaceID = "00000030-1111-4111-8111-000000000541"
		privIP  = "10.0.0.5"
		pubIP   = "198.51.100.77"
	)

	cases := []struct {
		name         string
		withUserFIP  bool
		releaseIPSet bool
		releaseIPVal bool
		wantClosed   bool
		wantPrevSubs []string
	}{
		{
			name:         "private state VMIP + live user FIP (default release_ip)",
			withUserFIP:  true,
			wantClosed:   false,
			wantPrevSubs: []string{"will be kept", pubIP, fipID},
		},
		{
			name:         "private state VMIP + live user FIP (release_ip=true)",
			withUserFIP:  true,
			releaseIPSet: true,
			releaseIPVal: true,
			wantClosed:   false,
			wantPrevSubs: []string{"will be kept", pubIP, fipID},
		},
		{
			name:         "private state VMIP + live user FIP (release_ip=false)",
			withUserFIP:  true,
			releaseIPSet: true,
			releaseIPVal: false,
			wantClosed:   false,
			wantPrevSubs: []string{"will be kept", "release_ip=false", pubIP, fipID},
		},
		{
			name:         "purely private VM without FIP closes receipt",
			withUserFIP:  false,
			wantClosed:   true,
			wantPrevSubs: []string{"none"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			wasLang := i18n.Lang()
			i18n.SetLang(i18n.EN)
			t.Cleanup(func() { i18n.SetLang(wasLang) })

			cloud := newProvisionReceiptCloud()
			vm := &provision.VM{
				ID:               vmID,
				Name:             "priv-state-vm",
				Status:           "active",
				InterfaceIDs:     []string{ifaceID},
				AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
			}
			if tc.withUserFIP {
				vm.FloatingIP = pubIP
				cloud.fipsByProject[projA] = []*provision.FloatingIP{{
					ID:        fipID,
					Name:      "user-reserved-addr",
					IPAddress: pubIP,
					State:     "in_use",
					Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`),
				}}
				cloud.ifacesByProject[projA] = []*provision.Interface{{
					ID: ifaceID,
					VM: &provision.InterfaceVM{ID: vmID, Name: "priv-state-vm"},
				}}
			}
			cloud.vmsByProject[projA] = []*provision.VM{vm}

			r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
				DestroyPollInterval: 5 * time.Millisecond,
				DestroyPollTimeout:  200 * time.Millisecond,
				FIPRetryInterval:    5 * time.Millisecond,
			})
			eng, err := r.newEngine(map[string]any{"ProjectID": projA})
			if err != nil {
				t.Fatal(err)
			}
			sf := &state.File{Version: 1}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:        "dep-priv",
				VMID:      vmID,
				VMName:    "priv-state-vm",
				VMIP:      privIP,
				ProjectID: projA,
				Status:    "running",
				CreatedBy: eng.Maker(),
				CreatedAt: time.Now().Add(-time.Hour),
			})
			if err := state.Write(state.DefaultPath(root), sf); err != nil {
				t.Fatal(err)
			}

			dir := intent.Dir(root)
			opened, err := intent.Open(dir, intent.Intent{
				Tool:           "provision",
				Name:           "priv-state-vm",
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

			prevArgs := map[string]any{"vm_id": vmID}
			if tc.releaseIPSet {
				prevArgs["release_ip"] = tc.releaseIPVal
			}
			prevText, prevErr := r.handlers["destroy"](context.Background(), prevArgs)
			if !prevErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview want confirmation_required, got err=%v text=%s", prevErr, prevText)
			}
			var preview map[string]any
			if err := json.Unmarshal([]byte(prevText), &preview); err != nil {
				t.Fatalf("decode preview: %v\n%s", err, prevText)
			}
			fipPrev, _ := preview["floating_ip"].(string)
			for _, sub := range tc.wantPrevSubs {
				if !strings.Contains(fipPrev, sub) {
					t.Errorf("preview floating_ip = %q, want substring %q", fipPrev, sub)
				}
			}
			if strings.Contains(fipPrev, "will be released") {
				t.Errorf("preview floating_ip must not promise release: %q", fipPrev)
			}
			if strings.Contains(fipPrev, privIP) {
				t.Errorf("preview floating_ip must not treat private VMIP %s as a floating IP: %q", privIP, fipPrev)
			}

			var persistedBeforeDelete bool
			cloud.onDeleteVM = func() {
				recs, rerr := intent.ReadRecords(dir, nil)
				if rerr != nil {
					return
				}
				for _, in := range recs {
					if in.Tool == "destroy" && in.FloatingIPRetained {
						persistedBeforeDelete = true
					}
				}
			}

			confirmArgs := map[string]any{"vm_id": vmID, "confirmed": true}
			if tc.releaseIPSet {
				confirmArgs["release_ip"] = tc.releaseIPVal
			}
			text, isErr := r.handlers["destroy"](context.Background(), confirmArgs)
			if isErr || answerStatus(text) != "ok" {
				t.Fatalf("destroy want status=ok, got err=%v text=%s", isErr, text)
			}
			if strings.Contains(text, floatingIPRetainedField) {
				t.Errorf("internal field leaked in answer: %s", text)
			}
			var finalAns map[string]any
			if err := json.Unmarshal([]byte(text), &finalAns); err != nil {
				t.Fatalf("decode final answer: %v\n%s", err, text)
			}
			fipFinal, _ := finalAns["floating_ip"].(string)
			msgFinal, _ := finalAns["message"].(string)
			if tc.withUserFIP {
				if !strings.Contains(fipFinal, pubIP) || !strings.Contains(fipFinal, fipID) {
					t.Errorf("final answer floating_ip = %q, want retained %s and %s (consistent with preview)", fipFinal, pubIP, fipID)
				}
				if tc.releaseIPSet && !tc.releaseIPVal {
					if !strings.Contains(fipFinal, "release_ip=false") {
						t.Errorf("final answer floating_ip = %q, want release_ip=false marker", fipFinal)
					}
					if !strings.Contains(msgFinal, "floating IP kept") {
						t.Errorf("final answer message = %q, want floating IP kept note", msgFinal)
					}
				}
			} else if fipFinal != "" {
				t.Errorf("purely private VM final answer must not report floating_ip, got %q", fipFinal)
			}
			if tc.withUserFIP && !persistedBeforeDelete {
				t.Errorf("expected FloatingIPRetained=true persisted before DeleteVMInProject")
			}

			cloud.mu.Lock()
			vmDeletes := cloud.deleteVMCalls
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if vmDeletes != 1 {
				t.Fatalf("expected 1 VM DELETE, got %d", vmDeletes)
			}
			if len(deletedFIPs) != 0 {
				t.Fatalf("expected 0 FIP DELETE calls, got %v", deletedFIPs)
			}

			left := intent.Pending(dir)
			if tc.wantClosed {
				if len(left) != 0 {
					t.Fatalf("expected open create receipt closed for purely private VM, got %+v", left)
				}
			} else {
				var createCount, destroyCount int
				var retainedDestroy intent.Intent
				for _, in := range left {
					switch {
					case in.ID == opened.ID && in.Tool == "provision":
						createCount++
					case in.Tool == "destroy" && in.FloatingIPRetained && slices.Equal(in.RetainedFloatingIPIDs, []string{fipID}) && !in.RetainedFloatingIPUnknown:
						destroyCount++
						retainedDestroy = in
					default:
						t.Fatalf("unexpected pending receipt %+v in %+v", in, left)
					}
				}
				if len(left) != 2 || createCount != 1 || destroyCount != 1 {
					t.Fatalf("expected exactly 2 receipts (provision %s + retained-FIP destroy %s), got %+v", opened.ID, fipID, left)
				}
				if detail, settled, _, _ := r.checkPending(context.Background(), retainedDestroy, eng, ""); settled || !strings.Contains(detail, fipID) {
					t.Fatalf("doctor must keep retained-FIP destroy receipt open and name %s: settled=%v detail=%q", fipID, settled, detail)
				}
				lines, _ := historyOf(t, root)
				if !slices.ContainsFunc(lines, func(l history.Line) bool {
					return l.Tool == "destroy" && l.Outcome == history.Deleted && l.ResourceID == vmID
				}) {
					t.Errorf("expected destroy->deleted history line for %s, got %+v", vmID, lines)
				}
				for _, live := range history.Live(lines) {
					if live.ResourceID == vmID || live.Tool == "destroy" {
						t.Errorf("deleted VM %s must not stay in history.Live: %+v", vmID, history.Live(lines))
					}
				}
				if slices.ContainsFunc(lines, func(l history.Line) bool {
					return l.Tool == "provision" && l.Outcome == history.Deleted
				}) {
					t.Errorf("unexpected closing provision->deleted history line: %+v", lines)
				}
			}
		})
	}
}

// Continuing an existing Held destroy receipt (goesOn) must persist
// FloatingIPRetained directly onto that Held receipt BEFORE DeleteVMInProject
// is sent, preserve its original StartedAt without overwriting it with a stale
// copy on cutSendOf, and fail closed with CONFIG_INVALID and 0 DeleteVMInProject
// calls if the receipt cannot be written.
func TestDestroyHeldContinuation_PersistsRetainedFIPBeforeDeleteAndFailsClosed(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		vmID    = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa551"
		fipID   = "00000020-1111-4111-8111-000000000551"
		ifaceID = "00000030-1111-4111-8111-000000000551"
		pubIP   = "192.0.2.88"
	)

	seedFixture := func(t *testing.T, withHeld bool) (*provisionReceiptCloud, *Registry, string, intent.Intent, intent.Intent, time.Time) {
		t.Helper()
		cloud := newProvisionReceiptCloud()
		cloud.vmsByProject[projA] = []*provision.VM{{
			ID:               vmID,
			Name:             "held-cont-vm",
			Status:           "active",
			InterfaceIDs:     []string{ifaceID},
			AvailabilityZone: &provision.ZoneRef{ID: "z", Name: "ru.AZ-1"},
		}}
		cloud.fipsByProject[projA] = []*provision.FloatingIP{{
			ID:        fipID,
			Name:      "user-reserved-addr",
			IPAddress: pubIP,
			State:     "in_use",
			Interface: json.RawMessage(`{"id":"` + ifaceID + `","name":"eth0"}`),
		}}
		r, root := provisionReceiptRegistry(t, cloud, projA, engine.Timings{
			DestroyPollInterval: 5 * time.Millisecond,
			DestroyPollTimeout:  200 * time.Millisecond,
			FIPRetryInterval:    5 * time.Millisecond,
		})
		eng, err := r.newEngine(map[string]any{"ProjectID": projA})
		if err != nil {
			t.Fatal(err)
		}
		dir := intent.Dir(root)
		opened, err := intent.Open(dir, intent.Intent{
			Tool:           "provision",
			Name:           "held-cont-vm",
			ProjectID:      projA,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			PID:            exitedPID(t),
			StartedAt:      time.Now().Add(-10 * time.Minute),
			AcceptedID:     vmID,
			Sent:           true,
			Ended:          true,
		})
		if err != nil {
			t.Fatal(err)
		}
		heldStart := time.Date(2026, 11, 20, 14, 30, 0, 0, time.UTC)
		var held intent.Intent
		if withHeld {
			rec, err := intent.Open(dir, intent.Intent{
				Tool:           "destroy",
				Target:         "vm_id=" + vmID,
				ProjectID:      projA,
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				PID:            exitedPID(t),
				StartedAt:      heldStart,
				Sent:           true,
			})
			if err != nil {
				t.Fatal(err)
			}
			intent.Hold(rec, history.Outcome{Kind: "vm", Result: history.Unknown, ResourceID: vmID})
			held = rec
		}
		return cloud, r, root, opened, held, heldStart
	}

	t.Run("Held receipt persists FloatingIPRetained before DeleteVMInProject and survives cutSendOf", func(t *testing.T) {
		cloud, r, root, opened, held, heldStart := seedFixture(t, true)
		cloud.keepDeletingOnDelete = true
		cloud.deleteVMErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
		dir := intent.Dir(root)

		var sawRetainedOnDisk bool
		var sawOriginalStart bool
		var destroyRecCount int
		cloud.onDeleteVM = func() {
			recs, rerr := intent.ReadRecords(dir, nil)
			if rerr != nil {
				return
			}
			for _, in := range recs {
				if in.Tool == "destroy" {
					destroyRecCount++
					if in.ID == held.ID && in.Held && in.FloatingIPRetained {
						sawRetainedOnDisk = true
						sawOriginalStart = in.StartedAt.Equal(heldStart)
					}
				}
			}
		}

		text1, err1 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if !err1 || answerReason(text1) != clierrors.CodeAPIUnreachable {
			t.Fatalf("attempt 1 want API_UNREACHABLE, got err=%v text=%s", err1, text1)
		}
		if !sawRetainedOnDisk || !sawOriginalStart || destroyRecCount != 1 {
			t.Fatalf("at DeleteVMInProject entry: sawRetainedOnDisk=%v sawOriginalStart=%v destroyRecCount=%d",
				sawRetainedOnDisk, sawOriginalStart, destroyRecCount)
		}

		// After cutSendOf wrote CutSend, the Held receipt on disk must still carry
		// FloatingIPRetained=true and original StartedAt (no stale-copy overwrite).
		var postHeld *intent.Intent
		for _, in := range intent.Pending(dir) {
			if in.ID == held.ID {
				cp := in
				postHeld = &cp
			}
		}
		if postHeld == nil || !postHeld.Held || !postHeld.FloatingIPRetained || !postHeld.StartedAt.Equal(heldStart) || postHeld.CutSend.IsZero() {
			t.Fatalf("post-cutSendOf Held receipt corrupted: %+v", postHeld)
		}

		// Between attempts: FIP detaches and VM finishes deleting.
		cloud.mu.Lock()
		cloud.onDeleteVM = nil
		cloud.deleteVMErr = nil
		cloud.fipsByProject[projA] = []*provision.FloatingIP{{
			ID:        fipID,
			Name:      "user-reserved-addr",
			IPAddress: pubIP,
			State:     "available",
		}}
		cloud.getVMErr = clierrors.New(clierrors.CodeVMNotFound, "vm gone", "")
		cloud.failGetAfter = 0
		cloud.mu.Unlock()

		// Retry completes VM deletion: 0 extra VM DELETEs, 0 FIP DELETEs, create receipt stays open.
		text2, err2 := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if err2 || answerStatus(text2) != "ok" {
			t.Fatalf("attempt 2 want status=ok, got err=%v text=%s", err2, text2)
		}
		cloud.mu.Lock()
		vmDeletes := cloud.deleteVMCalls
		deletedFIPs := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if vmDeletes != 1 {
			t.Fatalf("expected 1 VM DELETE total, got %d", vmDeletes)
		}
		if len(deletedFIPs) != 0 {
			t.Fatalf("expected 0 FIP DELETE calls, got %v", deletedFIPs)
		}
		left := intent.Pending(dir)
		hasCreate := slices.ContainsFunc(left, func(in intent.Intent) bool { return in.ID == opened.ID })
		var retainedHeld *intent.Intent
		for _, in := range left {
			if in.ID == held.ID && in.Tool == "destroy" && in.Held && in.FloatingIPRetained &&
				slices.Equal(in.RetainedFloatingIPIDs, []string{fipID}) && !in.RetainedFloatingIPUnknown &&
				in.StartedAt.Equal(heldStart) && in.ProjectID == projA {
				cp := in
				retainedHeld = &cp
			}
		}
		if !hasCreate || retainedHeld == nil || len(left) != 2 {
			t.Fatalf("expected open provision receipt %s and Held destroy receipt %s with retained FIP %s (started=%v, project=%s) to remain, got %+v",
				opened.ID, held.ID, fipID, heldStart, projA, left)
		}
		eng, err := r.newEngine(map[string]any{"ProjectID": projA})
		if err != nil {
			t.Fatal(err)
		}
		if !retainedHeld.SameMaker(eng.Maker(), makerFingerprint(eng)) {
			t.Fatalf("Held destroy receipt owner altered: %+v", retainedHeld)
		}
		cloud.mu.Lock()
		cloud.vmsByProject[projA] = nil
		cloud.mu.Unlock()
		if detail, settled, _, _ := r.checkPending(context.Background(), *retainedHeld, eng, ""); settled || !strings.Contains(detail, fipID) {
			t.Fatalf("doctor must keep Held retained-FIP receipt open and name %s: settled=%v detail=%q", fipID, settled, detail)
		}
		lines, _ := historyOf(t, root)
		if !slices.ContainsFunc(lines, func(l history.Line) bool {
			return l.IntentID == held.ID && l.Tool == "destroy" && l.Outcome == history.Deleted && l.ResourceID == vmID
		}) {
			t.Errorf("expected final destroy->deleted history line for Held intent %s (vm %s), got %+v", held.ID, vmID, lines)
		}
		for _, live := range history.Live(lines) {
			if live.IntentID == held.ID || live.ResourceID == vmID {
				t.Errorf("completed Held destroy %s (vm %s) must not remain in history.Live: %+v", held.ID, vmID, history.Live(lines))
			}
		}
		if slices.ContainsFunc(lines, func(l history.Line) bool {
			return l.Tool == "provision" && l.Outcome == history.Deleted
		}) {
			t.Errorf("unexpected closing provision->deleted history line: %+v", lines)
		}
	})

	for _, withHeld := range []bool{true, false} {
		label := "write error on fresh destroy intent fails closed with 0 DeleteVMInProject calls"
		if withHeld {
			label = "write error on Held continuation fails closed with 0 DeleteVMInProject calls"
		}
		t.Run(label, func(t *testing.T) {
			cloud, r, root, opened, held, _ := seedFixture(t, withHeld)
			dir := intent.Dir(root)
			blocked := false
			var blockedPaths []string
			t.Cleanup(func() {
				for _, p := range blockedPaths {
					_ = os.RemoveAll(p)
				}
			})
			// Trigger a cross-platform write failure on the active destroy receipt
			// right after goesOn/beginIntent ran and before deleteVM calls
			// recordRetainedFloatingIPIntent, without renaming the intents dir
			// while a sibling .lock handle is open on Windows.
			cloud.onListFIPs = func() {
				if blocked {
					return
				}
				var targets []string
				if withHeld {
					targets = []string{filepath.Join(dir, held.ID+".json")}
				} else {
					entries, err := os.ReadDir(dir)
					if err != nil {
						t.Errorf("read intents dir: %v", err)
						return
					}
					for _, e := range entries {
						if !strings.HasSuffix(e.Name(), ".json") || e.Name() == opened.ID+".json" {
							continue
						}
						targets = append(targets, filepath.Join(dir, e.Name()))
					}
				}
				if len(targets) == 0 {
					t.Errorf("no active destroy intent json found in %s", dir)
					return
				}
				for _, targetPath := range targets {
					if err := os.Remove(targetPath); err != nil {
						t.Errorf("remove intent json %s: %v", targetPath, err)
						return
					}
					if err := os.Mkdir(targetPath, 0o700); err != nil {
						t.Errorf("mkdir at intent json %s: %v", targetPath, err)
						return
					}
					if err := os.WriteFile(filepath.Join(targetPath, "block"), []byte("x"), 0o600); err != nil {
						t.Errorf("seed blocking file in %s: %v", targetPath, err)
						return
					}
					blockedPaths = append(blockedPaths, targetPath)
				}
				blocked = true
			}

			text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if !isErr || answerReason(text) != clierrors.CodeConfigInvalid {
				t.Fatalf("expected CONFIG_INVALID fail-closed error, got err=%v text=%s", isErr, text)
			}
			cloud.mu.Lock()
			vmDeletes := cloud.deleteVMCalls
			deletedFIPs := slices.Clone(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if vmDeletes != 0 {
				t.Fatalf("expected 0 DeleteVMInProject calls on write error, got %d", vmDeletes)
			}
			if len(deletedFIPs) != 0 {
				t.Fatalf("expected 0 DeleteFloatingIP calls on write error, got %v", deletedFIPs)
			}
		})
	}

	t.Run("final KeepFloatingIPRetained write error surfaces diagnostic warning without closing create receipt or repeating DELETE", func(t *testing.T) {
		cloud, r, root, opened, held, _ := seedFixture(t, true)
		dir := intent.Dir(root)
		// Seed Held receipt as already carrying FloatingIPRetained=true from Step 1
		// with VM in deleting state (so Step 2 sends 0 new VM DELETEs and only
		// waits for 404 before settleHeld calls KeepFloatingIPRetained).
		held.Held = true
		if err := intent.MarkFloatingIPRetainedInfo(held, []string{fipID}, false); err != nil {
			t.Fatal(err)
		}
		cloud.mu.Lock()
		cloud.vmsByProject[projA][0].Status = "deleting"
		cloud.getVMErr = clierrors.New(clierrors.CodeVMNotFound, "vm gone", "")
		cloud.failGetAfter = 0
		cloud.mu.Unlock()

		heldPath := filepath.Join(dir, held.ID+".json")
		var blockedPath string
		t.Cleanup(func() {
			if blockedPath != "" {
				_ = os.RemoveAll(blockedPath)
			}
		})
		// Block rewriting the Held receipt file after goesOn/listFIPs have run,
		// right when WaitVMGone polls GetVM (so settleHeld hits a write error
		// on KeepFloatingIPRetained).
		cloud.onGetVM = func() {
			if blockedPath != "" {
				return
			}
			if err := os.Remove(heldPath); err != nil {
				t.Errorf("remove held json %s: %v", heldPath, err)
				return
			}
			if err := os.Mkdir(heldPath, 0o700); err != nil {
				t.Errorf("mkdir at held json %s: %v", heldPath, err)
				return
			}
			if err := os.WriteFile(filepath.Join(heldPath, "block"), []byte("x"), 0o600); err != nil {
				t.Errorf("write blocker file: %v", err)
				return
			}
			blockedPath = heldPath
		}

		text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		if isErr {
			t.Fatalf("expected non-error answer with diagnostic warning, got err=%v text=%s", isErr, text)
		}
		var ans map[string]any
		if err := json.Unmarshal([]byte(text), &ans); err != nil {
			t.Fatalf("decode answer: %v\n%s", err, text)
		}
		warnStr, _ := ans["warning"].(string)
		msgStr, _ := ans["message"].(string)
		if !strings.Contains(warnStr, "could not update the retained floating IP receipt") {
			t.Errorf("expected receipt write diagnostic in warning, got warning=%q full=%s", warnStr, text)
		}
		if !strings.Contains(msgStr, "WARNING:") {
			t.Errorf("expected WARNING note in message, got message=%q", msgStr)
		}
		cloud.mu.Lock()
		vmDeletes := cloud.deleteVMCalls
		deletedFIPs := slices.Clone(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if vmDeletes != 0 {
			t.Fatalf("expected 0 extra VM DELETE calls, got %d", vmDeletes)
		}
		if len(deletedFIPs) != 0 {
			t.Fatalf("expected 0 FIP DELETE calls, got %v", deletedFIPs)
		}
		// The open provision create receipt must stay open (never closed when
		// KeepFloatingIPRetained failed!).
		if !slices.ContainsFunc(intent.Pending(dir), func(in intent.Intent) bool { return in.ID == opened.ID }) {
			t.Fatalf("open create receipt %s must remain open after KeepFloatingIPRetained write error", opened.ID)
		}
	})
}

func TestProvisionRetry_UUIDCaseMatrixAndDoctorJournalFoundAndIncompleteList(t *testing.T) {
	const (
		projA   = "11111111-1111-4111-8111-111111111111"
		vmLower = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaa81"
		vmUpper = "AAAAAAAA-AAAA-4AAA-8AAA-AAAAAAAAAA81"
	)

	newReg := func(t *testing.T, cloud provision.CloudAPI, root string, cfg config.Config) (*Registry, *engine.Engine) {
		t.Helper()
		eng := &engine.Engine{
			Config:   cfg,
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
		}
		r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
		r.SetStateDir(root)
		return r, eng
	}

	t.Run("doctor closes exact-ID receipt then provision keeps ID-less receipt open across mixed-case UUID", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cloud := newProvisionReceiptCloud()
		cloud.vmsByProject[projA] = []*provision.VM{{
			ID: vmLower, Name: "app", Status: "active",
		}}
		cfg := config.Config{ProjectID: projA, Region: "z", ImageID: "img-1", Flavor: "lowcost10-1-1", KeyID: "k-1", Secret: "s"}
		r, eng := newReg(t, cloud, root, cfg)

		t0 := time.Date(2026, 12, 16, 14, 0, 0, 0, time.UTC)
		oldClock := clock.Now
		clock.Now = func() time.Time { return t0 }
		t.Cleanup(func() { clock.Now = oldClock })

		recExact, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "app", AcceptedID: vmUpper, ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0, Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		recNameless, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "app", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: t0.Add(time.Second), Sent: true, Ended: true, Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}

		// Step 1: doctor closes exact-ID receipt (uppercase UUID) into history.Found,
		// while keeping the ID-less receipt open.
		checks, _ := r.doctorRecords(t.Context(), root, eng, projA)
		leftAfterDoctor := intent.Pending(dir)
		if len(leftAfterDoctor) != 1 || leftAfterDoctor[0].ID != recNameless.ID {
			t.Fatalf("after doctor: pending=%+v, want only ID-less %s (closed exact %s); checks=%+v", leftAfterDoctor, recNameless.ID, recExact.ID, checks)
		}

		// Step 2: fresh Registry runs provision name="app" confirmed=true.
		// reviewProvisionRetry must see history.Found for vmUpper matching listed vmLower,
		// keep recNameless open (never attributing VM "app" to recNameless), refuse to
		// create a duplicate VM, and send 0 CreateVM calls.
		r2, _ := newReg(t, cloud, root, cfg)
		text, isErr := withTestApproval(r2.handlers["provision"])(context.Background(), map[string]any{"name": "app", "confirmed": true})
		if !isErr {
			t.Fatalf("provision after doctor must refuse duplicate create, got err=%v text=%s", isErr, text)
		}
		if left := intent.Pending(dir); len(left) != 1 || left[0].ID != recNameless.ID {
			t.Fatalf("ID-less receipt %s must remain open after provision review, got %+v", recNameless.ID, left)
		}
		j, err := history.ReadAll(history.DirOf(dir), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range j.Lines {
			if l.IntentID == recNameless.ID && l.Outcome == history.Found {
				t.Fatalf("ID-less receipt %s must not be closed into history.Found: %+v", recNameless.ID, l)
			}
		}
		cloud.mu.Lock()
		creates := cloud.createCount
		cloud.mu.Unlock()
		if creates != 0 {
			t.Fatalf("expected 0 CreateVM calls, got %d", creates)
		}
	})

	t.Run("mixed-case UUID exact-ID provision receipt matches listed VM and adopts creating state", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		dir := intent.Dir(root)
		cloud := newProvisionReceiptCloud()
		cloud.vmsByProject[projA] = []*provision.VM{{
			ID: vmLower, Name: "app-adopt", Status: "active",
		}}
		cfg := config.Config{ProjectID: projA, Region: "z", ImageID: "img-1", Flavor: "lowcost10-1-1", KeyID: "k-1", Secret: "s"}
		r, eng := newReg(t, cloud, root, cfg)

		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: vmUpper, VMID: vmUpper, VMName: "app-adopt", ProjectID: projA,
			Region: "z", Source: state.SourceProvision, Status: "creating",
			CreatedBy: eng.Maker(), CreatedAt: time.Now(), UpdatedAt: time.Now(),
		})
		if err := state.Write(state.DefaultPath(root), sf); err != nil {
			t.Fatal(err)
		}

		if !provisionHasCreatingStateFor(sf, projA, "app-adopt", vmLower, eng) {
			t.Fatal("provisionHasCreatingStateFor must match mixed-case UUID")
		}
		rec, vm, err := creatingVM(t.Context(), eng, "app-adopt", vmLower, false)
		if err != nil || rec == nil || vm == nil || !sameResourceID(vm.ID, vmUpper) {
			t.Fatalf("creatingVM with mixed-case UUID failed: rec=%+v vm=%+v err=%v", rec, vm, err)
		}
		if err := r.continuedVM(t.Context(), "provision", map[string]any{"vm_id": vmUpper}, "app-adopt"); err != nil {
			t.Fatalf("continuedVM with mixed-case UUID failed: %v", err)
		}
		// Non-UUID IDs stay case-sensitive.
		if provisionHasCreatingStateFor(&state.File{
			Deployments: []state.DeploymentRecord{{
				ID: "vm-Case", VMID: "vm-Case", VMName: "app-adopt", ProjectID: projA,
				Region: "z", Source: state.SourceProvision, Status: "creating",
			}},
		}, projA, "app-adopt", "vm-case", nil) {
			t.Fatal("provisionHasCreatingStateFor must keep non-UUID IDs case-sensitive")
		}

		// Open exact-ID receipt with uppercase UUID while listed VM has lowercase UUID -> settles and refuses duplicate create.
		if err := state.Write(state.DefaultPath(root), &state.File{Version: 1}); err != nil {
			t.Fatal(err)
		}
		if _, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "app-adopt", AcceptedID: vmUpper, ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: exitedPID(t), StartedAt: time.Now().Add(-time.Minute), Sent: true, Ended: true, Counts: true,
		}); err != nil {
			t.Fatal(err)
		}
		text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "app-adopt", "confirmed": true})
		if !isErr || !strings.Contains(text, vmUpper) {
			t.Fatalf("expected existing-VM refusal for mixed-case UUID receipt, got err=%v text=%s", isErr, text)
		}
		if left := intent.Pending(dir); len(left) != 0 {
			t.Fatalf("expected exact-ID mixed-case UUID receipt settled, got %+v", left)
		}
	})

	t.Run("incomplete vm_list matrix keeps ID-less provision receipt open while complete list settles", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			page1       string
			page2       string
			page2Code   int
			wantSettled bool
		}{
			{
				name:        "missing_total",
				page1:       `{"items":[{"id":"` + vmLower + `","name":"app-inc","state":"active","project_id":"` + projA + `"}]}`,
				wantSettled: false,
			},
			{
				name:        "null_items",
				page1:       `{"items":null,"total":0}`,
				wantSettled: false,
			},
			{
				name:        "corrupt_row",
				page1:       `{"items":[{"id":"` + vmLower + `","name":"app-inc","state":"active","project_id":"` + projA + `"},null],"total":2}`,
				wantSettled: false,
			},
			{
				name:        "second_same_name_on_unavailable_page",
				page1:       `{"items":[{"id":"` + vmLower + `","name":"app-inc","state":"active","project_id":"` + projA + `"}],"total":2}`,
				page2:       `{"message":"unavailable"}`,
				page2Code:   http.StatusServiceUnavailable,
				wantSettled: false,
			},
			{
				name:        "complete_list_settles",
				page1:       `{"items":[{"id":"` + vmLower + `","name":"app-inc","state":"active","project_id":"` + projA + `"}],"total":1}`,
				wantSettled: true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					if r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms" {
						if r.URL.Query().Get("offset") != "" && tc.page2 != "" {
							w.WriteHeader(tc.page2Code)
							_, _ = w.Write([]byte(tc.page2))
							return
						}
						_, _ = w.Write([]byte(tc.page1))
						return
					}
					http.NotFound(w, r)
				}))
				defer srv.Close()

				root := t.TempDir()
				dir := intent.Dir(root)
				cfg := config.Config{ProjectID: projA, Region: "z", ImageID: "img-1", Flavor: "lowcost10-1-1", KeyID: "k-1", Secret: "s"}
				adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
				eng := &engine.Engine{
					Config:   cfg,
					Auth:     staticToken{},
					Cloud:    adapter,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
					StateDir: root,
				}
				r := New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
				r.SetStateDir(root)

				rec, err := intent.Open(dir, intent.Intent{
					Tool: "provision", Name: "app-inc", ProjectID: projA,
					Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					PID: exitedPID(t), StartedAt: time.Now().Add(-time.Minute), Sent: true, Ended: true, Counts: true,
				})
				if err != nil {
					t.Fatal(err)
				}

				text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), map[string]any{"name": "app-inc", "confirmed": true})
				left := intent.Pending(dir)
				if tc.wantSettled {
					if !isErr || len(left) != 0 {
						t.Fatalf("complete vm_list should settle receipt %s and refuse duplicate: err=%v pending=%+v text=%s", rec.ID, isErr, left, text)
					}
				} else {
					if !isErr || answerStatus(text) != "confirmation_required" || len(left) != 1 || left[0].ID != rec.ID {
						t.Fatalf("incomplete vm_list (%s) must keep receipt %s open with confirmation_required: err=%v pending=%+v text=%s", tc.name, rec.ID, isErr, left, text)
					}
				}
			})
		}
	})
}
