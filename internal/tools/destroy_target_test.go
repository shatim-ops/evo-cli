// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// targetCloud has one VM whose list entry carries no floating IP (as the
// API's VM list does); its FIP is attached until the VM is gone.
type targetCloud struct {
	provision.CloudAPI
	deleteErr   error
	vmStatus    string // "" reads as creating
	vmGone      bool
	fipTries    int
	releasedFIP string
}

// ListInterfaces: the VMs of this world have no interface listed, so the
// preview of a delete knows no group of theirs (engine.OpenLeft).
func (*targetCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}
func (*targetCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func (*targetCloud) SetToken(string) {}
func (c *targetCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.vmGone {
		return nil, nil
	}
	return []*provision.VM{{ID: "0000a1a1-0000-4000-8000-000000000001", Name: "web"}}, nil
}
func (c *targetCloud) DeleteVMInProject(context.Context, string, string) error {
	if c.deleteErr != nil {
		if clerrors.Reason(c.deleteErr) == clerrors.CodeVMNotFound {
			c.vmGone = true
		}
		return c.deleteErr
	}
	c.vmGone = true
	return nil
}
func (c *targetCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.vmGone {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
	}
	return &provision.VM{ID: id, Status: firstNonEmptyStr(c.vmStatus, "creating")}, nil
}
func (c *targetCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.releasedFIP {
		return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
	}
	return &provision.FloatingIP{ID: id}, nil
}
func (c *targetCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.fipTries++
	if c.fipTries < 2 {
		return clerrors.New(clerrors.CodeAPIError, "floating ip is attached", "")
	}
	c.releasedFIP = id
	return nil
}
func (*targetCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}

// ListSecurityGroups: destroy looks for the rules labelled for the VM (P6);
// this project has none.
func (*targetCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}

func targetRegistry(t *testing.T, cloud provision.CloudAPI) (*Registry, string) {
	t.Helper()
	return targetRegistryWith(t, cloud, config.Config{ProjectID: "p", KeyID: "k", Secret: "s"})
}

// noKey is the configuration of a world doctor runs in: a project and no
// access key. With a key doctor reads it in IAM and the Organization API,
// real hosts whose base a test does not move (offnet, nightly 15.11, #2036:
// four tests of doctor were its connections out of loopback).
var noKey = config.Config{ProjectID: "p"}

// targetRegistryWith is targetRegistry with the configuration cfg.
func targetRegistryWith(t *testing.T, cloud provision.CloudAPI, cfg config.Config) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{ID: "0000a1a1-0000-4000-8000-000000000001", VMID: "0000a1a1-0000-4000-8000-000000000001", VMIP: "203.0.113.5", FloatingIPID: "fip-1", Status: "running"})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   cfg,
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			Timings:  engine.Timings{FIPRetryInterval: time.Millisecond, DestroyPollInterval: time.Millisecond, DestroyPollTimeout: time.Second},
		}, nil
	})
	r.SetStateDir(dir)
	return r, dir
}

// destroy vm_id=… releases the VM's FIP named in the state, retrying while
// it is still attached; it used to read the list's empty flat field and
// release nothing (QA H4).
func TestDestroyTargeted_ReleasesFIPFromState(t *testing.T) {
	cloud := &targetCloud{}
	r, _ := targetRegistry(t, cloud)
	m, text, isErr := callNamed(t, r, "destroy", map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true})
	if isErr {
		t.Fatalf("destroy: %s", text)
	}
	if cloud.releasedFIP != "fip-1" || cloud.fipTries < 2 {
		t.Fatalf("released %q after %d tries, want fip-1 after a retry", cloud.releasedFIP, cloud.fipTries)
	}
	if m["released_floating_ip"] != "203.0.113.5" || !slices.Contains(stringList(m["_untrusted"]), "released_floating_ip") {
		t.Errorf("answer must carry released_floating_ip=203.0.113.5 under _untrusted: %s", text)
	}
	if msg, _ := m["message"].(string); !strings.Contains(msg, "released floating IP") || strings.Contains(msg, "203.0.113.5") {
		t.Errorf("message must mention floating IP release without leaking cloud IP: %s", text)
	}
}

type delayedFIPReleaseCloud struct {
	targetCloud
	readbacks int
}

func (c *delayedFIPReleaseCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.fipTries++
	c.releasedFIP = id
	return nil
}

func (c *delayedFIPReleaseCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.releasedFIP {
		c.readbacks++
		if c.readbacks <= 2 {
			return &provision.FloatingIP{ID: id, State: "deleting"}, nil
		}
	}
	return c.targetCloud.GetFloatingIP(ctx, id)
}

func TestDestroyTargeted_WaitsForFloatingIPRelease(t *testing.T) {
	cloud := &delayedFIPReleaseCloud{}
	r, dir := targetRegistry(t, cloud)
	out, text, failed := callNamed(t, r, "destroy", map[string]any{
		"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true,
	})
	if failed || out["cleanup_pending"] != false || out["released_floating_ip_id"] != "fip-1" ||
		cloud.fipTries != 1 || cloud.releasedFIP != "fip-1" || cloud.readbacks != 3 {
		t.Fatalf("DELETE %q count=%d, subsequent GETs=%d: %s", cloud.releasedFIP, cloud.fipTries, cloud.readbacks, text)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil || len(sf.Deployments) != 0 {
		t.Fatalf("after confirmed release: state=%+v err=%v", sf, err)
	}
}

func TestDestroyTargeted_FloatingIPReleaseHonorsMCPBudget(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &delayedFIPReleaseCloud{}
		r, dir := targetRegistry(t, cloud)
		// Expire the MCP deadline halfway through the first wait in virtual time.
		budget := httpretry.DefaultBackoff / 2
		r.SetCallBudget(budget)
		end := time.Now().Add(budget)
		out, text, failed := callNamed(t, r, "destroy", map[string]any{
			"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true,
		})
		if failed || out["cleanup_pending"] != true || out["released_floating_ip_id"] != nil ||
			cloud.fipTries != 1 || cloud.readbacks != 1 || !time.Now().Equal(end) {
			t.Fatalf("at %v, deadline=%v, DELETEs=%d, subsequent GETs=%d: %s", time.Now(), end, cloud.fipTries, cloud.readbacks, text)
		}
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil || len(sf.Deployments) != 1 || sf.Deployments[0].FloatingIPID != "fip-1" || sf.Deployments[0].Status != "destroying" {
			t.Fatalf("unconfirmed release at deadline: state=%+v err=%v", sf, err)
		}
	})
}

type unreadableAddresses struct{ fipNameCloud }

func (*unreadableAddresses) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return nil, clerrors.New(clerrors.CodeAPIError, "address read refused", "")
}

type changedReceiptCloud struct {
	fipNameCloud
	afterVMDelete  func()
	preDeleteReads []string
	addressReads   []string
}

func (c *changedReceiptCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	if c.vmGone && c.afterVMDelete != nil {
		c.afterVMDelete()
		c.afterVMDelete = nil
	}
	return c.targetCloud.GetVM(ctx, id)
}

func (c *changedReceiptCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if c.vmGone {
		c.addressReads = append(c.addressReads, id)
	} else {
		c.preDeleteReads = append(c.preDeleteReads, id)
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "gone", "")
}

func TestDestroyTargeted_ReceiptErrorsKeepKnownAddressIDs(t *testing.T) {
	const vmID = "0000a1a1-0000-4000-8000-000000000001"
	for _, fault := range []string{"read", "scope", "write"} {
		t.Run(fault, func(t *testing.T) {
			cloud := &changedReceiptCloud{}
			r, dir := targetRegistry(t, cloud)
			path := state.DefaultPath(dir)
			mark := state.LostFloatingIP{ID: "original-ip", ProjectID: "p", VMID: vmID, Name: "original"}
			sf := &state.File{LostFloatingIPs: []state.LostFloatingIP{mark}}
			if err := state.Write(path, sf); err != nil {
				t.Fatal(err)
			}
			cloud.afterVMDelete = func() {
				switch fault {
				case "read":
					if err := os.WriteFile(path, []byte("{"), 0600); err != nil {
						t.Fatal(err)
					}
				case "scope":
					other := mark
					other.ID, other.Name, other.CreatedBy = "other-ip", "other", &state.Maker{ServiceAccountID: "another-account"}
					sf.LostFloatingIPs = append(sf.LostFloatingIPs, other)
					if err := state.Write(path, sf); err != nil {
						t.Fatal(err)
					}
				case "write":
					lock := filepath.Join(filepath.Dir(path), "state.lock")
					if err := os.Rename(lock, lock+".bak"); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(lock, 0700); err != nil {
						t.Fatal(err)
					}
				}
			}
			text, failed := r.handlers["destroy"](t.Context(), map[string]any{"vm_id": vmID, "confirmed": true})
			var answer struct {
				Pending bool     `json:"cleanup_pending"`
				IDs     []string `json:"lost_floating_ip_ids_unconfirmed"`
			}
			if failed || json.Unmarshal([]byte(text), &answer) != nil || !answer.Pending || !slices.Equal(answer.IDs, []string{mark.ID}) {
				t.Fatalf("outstanding receipts after VM deletion: %s", text)
			}
			var wantReads []string
			if fault == "write" {
				wantReads = []string{mark.ID}
				saved, err := state.Read(path)
				if err != nil || !slices.Equal(saved.LostFloatingIPs, sf.LostFloatingIPs) {
					t.Fatalf("receipt after failed write: %+v, %v", saved, err)
				}
			}
			if !slices.Equal(cloud.preDeleteReads, []string{mark.ID}) {
				t.Errorf("pre-delete address reads = %v, want [%s]", cloud.preDeleteReads, mark.ID)
			}
			if !slices.Equal(cloud.addressReads, wantReads) {
				t.Errorf("post-delete address reads = %v, want %v", cloud.addressReads, wantReads)
			}
		})
	}
}

func TestDestroyErrorFieldsKeepUnconfirmedIDs(t *testing.T) {
	ids := []string{"pending-ip"}
	fields := destroyErrorFields(clerrors.New(clerrors.CodeStateCorrupted, "save failed", ""), engine.DestroyResult{
		VMID: "vm-1", CleanupPending: true, UnconfirmedFloatingIPIDs: ids,
	})
	got, _ := fields["lost_floating_ip_ids_unconfirmed"].([]string)
	if !slices.Equal(got, ids) {
		t.Fatalf("missing address IDs: %v", fields)
	}
}

// A retry without an explicit target uses the VM on the remaining rule receipt.
func TestDestroy_RuleCleanupErrorKeepsRecordedVM(t *testing.T) {
	r, dir := targetRegistry(t, &targetCloud{})
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	eng.Auth = refusingToken{}
	r.newEngine = func(map[string]any) (*engine.Engine, error) { return eng, nil }
	rec := state.DeploymentRecord{ID: "deployment-1", VMID: "vm-1", ProjectID: eng.Config.ProjectID,
		Status: "destroyed", OpenedRules: []state.SGRule{{ID: "rule-1", SecurityGroupID: "group-1"}}}
	if err := state.Write(state.DefaultPath(dir), &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
		t.Fatal(err)
	}
	text, failed := r.handlers["destroy"](t.Context(), map[string]any{"confirmed": true})
	var fields map[string]any
	if !failed || json.Unmarshal([]byte(text), &fields) != nil || fields["reason"] != clerrors.CodeAuthFailed ||
		fields["vm_id"] != rec.VMID || fields["cleanup_pending"] != true {
		t.Fatalf("unexpected cleanup error: %s", text)
	}
}

// The destroy message explains how to verify a missing floating-IP receipt
// in either language without embedding receipt.Name in unmarked prose. The
// receipt remains available for that check.
func TestDestroyTargeted_MissingAddressReceiptInBothLanguages(t *testing.T) {
	original := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(original) })
	const vmID = "0000a1a1-0000-4000-8000-000000000001"
	for _, tc := range []struct{ lang, guidance string }{
		{i18n.EN, "The receipt was kept. Check the request and address ID in the cloud"},
		{i18n.RU, "Квитанция сохранена. Перед решением об освобождении сверьте запрос и ID адреса в облаке"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			cloud := &unreadableAddresses{}
			r, dir := targetRegistry(t, cloud)
			path := state.DefaultPath(dir)
			receipt := state.LostFloatingIP{Name: "missing-address", ProjectID: "p", VMID: vmID, VMName: "web", RequestedAt: time.Unix(1792000000, 0).UTC()}
			foreign := receipt
			foreign.Name, foreign.ID, foreign.ProjectID = "foreign-address", "foreign-id", "other"
			marks := []state.LostFloatingIP{receipt, foreign}
			ids := []string{"ip-first", "ip-second"}
			for _, id := range ids {
				mark := receipt
				mark.Name, mark.ID = "address-"+id, id
				marks = append(marks, mark)
			}
			if err := state.Write(path, &state.File{LostFloatingIPs: marks}); err != nil {
				t.Fatal(err)
			}
			m, text, failed := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			var answer struct {
				Status         string   `json:"status"`
				Message        string   `json:"message"`
				CleanupPending bool     `json:"cleanup_pending"`
				NotFound       []string `json:"lost_floating_ips_not_found"`
				Unconfirmed    []string `json:"lost_floating_ip_ids_unconfirmed"`
				Untrusted      []string `json:"_untrusted"`
			}
			if err := json.Unmarshal([]byte(text), &answer); err != nil || failed || !answer.CleanupPending || !slices.Equal(answer.Unconfirmed, ids) {
				t.Fatalf("expected outstanding address cleanup, got %s", text)
			}
			if !slices.Equal(answer.NotFound, []string{receipt.Name}) {
				t.Errorf("lost_floating_ips_not_found = %v, want [%s]: %s", answer.NotFound, receipt.Name, text)
			}
			if !slices.Contains(answer.Untrusted, "lost_floating_ips_not_found") || !slices.Contains(answer.Untrusted, "lost_floating_ip_ids_unconfirmed") {
				t.Errorf("_untrusted = %v, must include lost_floating_ips_not_found and lost_floating_ip_ids_unconfirmed: %s", answer.Untrusted, text)
			}
			if slices.Contains(answer.Untrusted, "status") || slices.Contains(answer.Untrusted, "message") {
				t.Errorf("_untrusted = %v, must not mark status or message: %s", answer.Untrusted, text)
			}
			if answer.Status != "ok" || m["status"] != "ok" {
				t.Errorf("status = %q, want ok: %s", answer.Status, text)
			}
			if !strings.Contains(answer.Message, tc.guidance) || !strings.Contains(answer.Message, "lost_floating_ips_not_found") ||
				strings.Contains(answer.Message, receipt.Name) || strings.Contains(text, foreign.Name) || cloud.releasedFIP != "" {
				t.Errorf("expected verification of the missing address without leaking receipt.Name into message: %s", text)
			}
			sf, err := state.Read(path)
			if err != nil || !slices.Equal(sf.LostFloatingIPs, marks) {
				t.Errorf("receipts after destroy: %v (%v)", sf, err)
			}
		})
	}
}

// A lost floating-IP receipt found in the project's floating IP list is
// released; its name appears only in _untrusted-marked lost_floating_ips_released
// and never in unmarked message prose in either language.
func TestDestroyTargeted_ReleasedAddressReceiptInBothLanguages(t *testing.T) {
	original := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(original) })
	const vmID = "0000a1a1-0000-4000-8000-000000000001"
	for _, tc := range []struct{ lang, outcome string }{
		{i18n.EN, "released floating IP requested with no answer from the cloud (see lost_floating_ips_released)"},
		{i18n.RU, "освобождён floating IP, запрошенный ранее без ответа облака (см. lost_floating_ips_released)"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			receipt := state.LostFloatingIP{ID: "fip-lost-1", Name: "lost-fip-release", ProjectID: "p", VMID: vmID, VMName: "web", RequestedAt: time.Unix(1792000000, 0).UTC()}
			foreign := receipt
			foreign.Name, foreign.ID, foreign.ProjectID = "foreign-address", "foreign-id", "other"
			cloud := &fipNameCloud{
				fips: []*provision.FloatingIP{{ID: "fip-lost-1", Name: receipt.Name}},
			}
			r, dir := targetRegistry(t, cloud)
			path := state.DefaultPath(dir)
			if err := state.Write(path, &state.File{LostFloatingIPs: []state.LostFloatingIP{receipt, foreign}}); err != nil {
				t.Fatal(err)
			}
			_, text, failed := callNamed(t, r, "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
			var answer struct {
				Status         string   `json:"status"`
				Message        string   `json:"message"`
				CleanupPending bool     `json:"cleanup_pending"`
				Released       []string `json:"lost_floating_ips_released"`
				Untrusted      []string `json:"_untrusted"`
			}
			if err := json.Unmarshal([]byte(text), &answer); err != nil || failed || answer.CleanupPending {
				t.Fatalf("expected clean release of lost address receipt, got %s", text)
			}
			if answer.Status != "ok" || cloud.releasedFIP != "fip-lost-1" {
				t.Errorf("status=%q releasedFIP=%q, want ok and fip-lost-1: %s", answer.Status, cloud.releasedFIP, text)
			}
			if !slices.Equal(answer.Released, []string{receipt.Name}) {
				t.Errorf("lost_floating_ips_released = %v, want [%s]: %s", answer.Released, receipt.Name, text)
			}
			if !slices.Contains(answer.Untrusted, "lost_floating_ips_released") {
				t.Errorf("_untrusted = %v, must include lost_floating_ips_released: %s", answer.Untrusted, text)
			}
			if slices.Contains(answer.Untrusted, "status") || slices.Contains(answer.Untrusted, "message") {
				t.Errorf("_untrusted = %v, must not mark status or message: %s", answer.Untrusted, text)
			}
			if !strings.Contains(answer.Message, tc.outcome) || strings.Contains(answer.Message, receipt.Name) || strings.Contains(text, foreign.Name) {
				t.Errorf("message must mention release via lost_floating_ips_released without leaking receipt.Name or foreign receipt: %s", text)
			}
			sf, err := state.Read(path)
			if err != nil || !slices.Equal(sf.LostFloatingIPs, []state.LostFloatingIP{foreign}) {
				t.Errorf("receipts after release = %+v (%v), want only foreign receipt", sf, err)
			}
		})
	}
}

// A VM still being created: a clear "come back later", nothing deleted.
func TestDestroyTargeted_NotDeletableYet(t *testing.T) {
	cloud := &targetCloud{deleteErr: clerrors.Wrap(clerrors.CodeAPIError, "API returned status 409", "",
		&provision.StatusError{Status: 409, Body: "creating"})}
	r, _ := targetRegistry(t, cloud)
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true})
	if !isErr || !strings.Contains(text, "not_deletable_yet") || !strings.Contains(text, "again") {
		t.Fatalf("answer = %s", text)
	}
	m := decode(t, text)
	if !slices.Contains(stringList(m["_untrusted"]), "message") || m["message"] == nil {
		t.Errorf("unmarked refusal message: %s", text)
	}
	if cloud.fipTries != 0 {
		t.Errorf("FIP touched while the VM still exists")
	}
}

// goneCloud: the VM was deleted outside evo — not in the list, 404 on GET;
// its FIP is free to release.
type goneCloud struct {
	targetCloud
	getCalls int
}

func (*goneCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}
func (c *goneCloud) GetVM(context.Context, string) (*provision.VM, error) {
	c.getCalls++
	return nil, clerrors.New(clerrors.CodeVMNotFound, "resource not found", "")
}
func (c *goneCloud) DeleteVMInProject(context.Context, string, string) error {
	panic("the VM is gone: nothing to delete")
}
func (c *goneCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.releasedFIP = id
	return nil
}

// destroy vm_id=… for a VM deleted outside evo: the record goes (and its
// FIP is released), the answer says "already deleted". It used to answer
// "no VM matching" and keep the record, so status showed it forever.
func TestDestroyTargeted_AlreadyGoneCleansState(t *testing.T) {
	cloud := &goneCloud{}
	r, dir := targetRegistry(t, cloud)
	path := state.DefaultPath(dir)
	initial, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	initial.Deployments[0].ProjectID = "p"
	if err := state.Write(path, initial); err != nil {
		t.Fatal(err)
	}
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true})
	if isErr || !strings.Contains(text, `"status": "already_deleted"`) || !strings.Contains(text, "already deleted") {
		t.Fatalf("answer = %s", text)
	}
	if cloud.releasedFIP != "fip-1" {
		t.Errorf("released FIP %q, want fip-1", cloud.releasedFIP)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range sf.Deployments {
		if d.VMID == "0000a1a1-0000-4000-8000-000000000001" && d.Status != "destroyed" {
			t.Errorf("record kept: %+v", d)
		}
	}
	if a := sf.ActiveDeployment(); a != nil {
		t.Errorf("active deployment left: %+v", a)
	}

	// A VM this directory never recorded and the project does not list:
	// already deleted (exit 0, D26; it was VM_NOT_FOUND, exit 4 — release
	// audit, A-004), and the cloud is not asked for it by id.
	cloud = &goneCloud{}
	r, _ = targetRegistry(t, cloud)
	text, isErr = r.handlers["destroy"](context.Background(), map[string]any{"vm_id": "0000a1a1-0000-4000-8000-0000000000ff", "confirmed": true})
	if isErr || !strings.Contains(text, `"status": "already_deleted"`) || !strings.Contains(text, "0000a1a1-0000-4000-8000-0000000000ff") || cloud.getCalls != 0 {
		t.Errorf("unrecorded VM: answer %s, GET calls %d", text, cloud.getCalls)
	}
}

// PriceCalculation: у подделки нет API цены — превью берёт оценку по карте.
func (*targetCloud) PriceCalculation(context.Context, string, provision.PriceCalculationRequest) (*provision.PriceCalculation, error) {
	return nil, errNoPriceAPI
}

// failingGetCloud: the VM is not in the list and GET /vms/{id} fails with
// something other than 404 — the cloud did not say the VM is gone.
type failingGetCloud struct{ goneCloud }

func (*failingGetCloud) GetVM(context.Context, string) (*provision.VM, error) {
	return nil, clerrors.New(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "")
}

// destroy vm_id for a recorded VM missing from the list whose GET fails:
// the answer says the check failed (not "no VM matching") and the record
// stays, nothing released.
func TestDestroyTargeted_GetFailsKeepsRecord(t *testing.T) {
	cloud := &failingGetCloud{}
	r, dir := targetRegistry(t, cloud)
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true})
	if !isErr || strings.Contains(text, "no VM matching") || !strings.Contains(text, "record is kept") {
		t.Fatalf("answer = %s", text)
	}
	if cloud.releasedFIP != "" {
		t.Errorf("FIP released: %q", cloud.releasedFIP)
	}
	sf, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if a := sf.ActiveDeployment(); a == nil || a.VMID != "0000a1a1-0000-4000-8000-000000000001" || a.Status != "running" {
		t.Errorf("record changed: %+v", a)
	}
}

// Запись ВМ другого проекта: 404 на GET /vms/{id} не доказывает, что ВМ нет
// — ничего не удаляется, запись остаётся (ревью Fable на #81).
func TestDestroyTargeted_RecordOfAnotherProject(t *testing.T) {
	cloud := &goneCloud{}
	r, dir := targetRegistry(t, cloud)
	path := state.DefaultPath(dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	for i := range sf.Deployments {
		sf.Deployments[i].ProjectID = "p-other"
		// And another key (L3): the project rule speaks first, it names
		// the project, and no GET goes out (Qwen on #1124).
		sf.Deployments[i].CreatedBy = &state.Maker{KeyID: "othe****0001"}
	}
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true})
	if !isErr || !strings.Contains(text, "another project") || !strings.Contains(text, `"reason": "CONFIG_INVALID"`) ||
		cloud.getCalls != 0 || cloud.releasedFIP != "" {
		t.Fatalf("answer %s, GET calls %d, released %q", text, cloud.getCalls, cloud.releasedFIP)
	}
	sf, _ = state.Read(path)
	if a := sf.ActiveDeployment(); a == nil || a.VMID != "0000a1a1-0000-4000-8000-000000000001" {
		t.Errorf("record dropped: %+v", sf.Deployments)
	}
}

// Release plan 1.6, «destroy ВМ, которую платформа не удаляет» (#558,
// E11 of the Grok rc.1 run): destroy by vm_id answered «still being
// created or changing state … call again in a minute» for a VM read in
// error_deleting, which will not go by itself. The answer names the state
// it read and the way out (engine.DeleteWayOut, as the CLI destroy), and
// the floating IP that may still be billed. The MCP path uses the release
// tool after checking the outcome. The VM's FIP is not touched.
func TestDestroyTargeted_RefusedForGoodNamesTheWayOutAndTheFIP(t *testing.T) {
	cloud := &targetCloud{vmStatus: "error_deleting", deleteErr: clerrors.Wrap(clerrors.CodeAPIError, "API returned status 409", "",
		&provision.StatusError{Status: 409, Body: `{"code":"vm_can_not_be_deleted"}`})}
	r, _ := targetRegistry(t, cloud)
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true})
	for _, want := range []string{"error_deleting", "support", "release_floating_ip", "fip-1"} {
		if !isErr || !strings.Contains(text, want) {
			t.Errorf("answer does not say %q: %s", want, text)
		}
	}
	if strings.Contains(text, "still being created") {
		t.Errorf("answer guesses the state it read: %s", text)
	}
	if cloud.fipTries != 0 {
		t.Errorf("FIP touched while the VM still exists")
	}
	// An explicit decision to keep the address still applies on refusal.
	args := map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true, "release_ip": false}
	text, isErr = r.handlers["destroy"](context.Background(), args)
	if !isErr || !strings.Contains(text, "fip-1") || strings.Contains(text, "release_floating_ip") || cloud.fipTries != 0 {
		t.Errorf("refused VM deletion with release_ip=false: %s, address deletes=%d", text, cloud.fipTries)
	}

}

type foreignProjectVMCloud struct {
	provision.CloudAPI
	vms         []*provision.VM
	deleteCalls int
	detailCalls int
}

func (*foreignProjectVMCloud) SetToken(string) {}
func (*foreignProjectVMCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}
func (*foreignProjectVMCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}
func (*foreignProjectVMCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}
func (c *foreignProjectVMCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return c.vms, nil
}
func (c *foreignProjectVMCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deleteCalls++
	return nil
}
func (c *foreignProjectVMCloud) GetVM(context.Context, string) (*provision.VM, error) {
	return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
}
func (c *foreignProjectVMCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	c.detailCalls++
	return &provision.VMDetail{ID: "unexpected"}, nil
}

func TestDestroy_AllowProjectRejectsForeignProjectVMRow(t *testing.T) {
	const (
		allowedProj = "00000000-0000-4000-8000-000000000001"
		foreignProj = "00000000-0000-4000-8000-000000000002"
		foreignVMID = "0000a1a1-0000-4000-8000-0000000000f2"
		omittedVMID = "0000a1a1-0000-4000-8000-0000000000a1"
	)
	cloud := &foreignProjectVMCloud{
		vms: []*provision.VM{
			{
				ID:         foreignVMID,
				ProjectID:  "  " + foreignProj + "  ",
				Name:       "foreign-secret-vm",
				Status:     "running",
				FloatingIP: "198.51.100.77",
			},
			{
				ID:     omittedVMID,
				Name:   "allowed-no-project-id",
				Status: "running",
			},
		},
	}
	dir := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: allowedProj, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
		}, nil
	})
	r.SetStateDir(dir)
	r.SetProjectPolicy(projectscope.New([]string{allowedProj}))
	r.SetProjectBound()

	destroyTool, ok := r.Lookup("destroy")
	if !ok {
		t.Fatal("destroy tool missing")
	}
	for _, tc := range []struct {
		label string
		args  map[string]any
		leaks []string
	}{
		{
			label: "destroy_by_vm_id_confirmed",
			args:  map[string]any{"vm_id": foreignVMID, "confirmed": true},
			leaks: []string{"foreign-secret-vm", foreignProj, "198.51.100.77"},
		},
		{
			label: "destroy_by_vm_id_preview",
			args:  map[string]any{"vm_id": foreignVMID},
			leaks: []string{"foreign-secret-vm", foreignProj, "198.51.100.77"},
		},
		{
			label: "destroy_by_name_confirmed",
			args:  map[string]any{"name": "foreign-secret-vm", "confirmed": true},
			leaks: []string{foreignVMID, foreignProj, "198.51.100.77"},
		},
	} {
		text, isErr := destroyTool.Handler(context.Background(), tc.args)
		var out map[string]any
		if !isErr || json.Unmarshal([]byte(text), &out) != nil || out["reason"] != clerrors.CodeNotFound {
			t.Fatalf("%s: got isErr=%v text=%s, want NOT_FOUND", tc.label, isErr, text)
		}
		for _, leak := range tc.leaks {
			if strings.Contains(text, leak) {
				t.Fatalf("%s: response leaked %q: %s", tc.label, leak, text)
			}
		}
	}
	if cloud.deleteCalls != 0 {
		t.Fatalf("foreign VM triggered %d DELETE calls, want 0", cloud.deleteCalls)
	}

	vmGetTool, ok := r.Lookup("vm_get")
	if !ok {
		t.Fatal("vm_get tool missing")
	}
	text, isErr := vmGetTool.Handler(context.Background(), map[string]any{"vm_id": foreignVMID})
	var getOut map[string]any
	if !isErr || json.Unmarshal([]byte(text), &getOut) != nil || getOut["reason"] != clerrors.CodeNotFound {
		t.Fatalf("vm_get foreign VM: got isErr=%v text=%s, want NOT_FOUND", isErr, text)
	}
	if cloud.detailCalls != 0 {
		t.Fatalf("vm_get foreign VM called GetVMDetail %d times, want 0", cloud.detailCalls)
	}

	vmListTool, ok := r.Lookup("vm_list")
	if !ok {
		t.Fatal("vm_list tool missing")
	}
	listText, listErr := vmListTool.Handler(context.Background(), nil)
	if listErr || strings.Contains(listText, foreignVMID) || strings.Contains(listText, "foreign-secret-vm") {
		t.Fatalf("vm_list leaked foreign VM: err=%v text=%s", listErr, listText)
	}
	if !strings.Contains(listText, omittedVMID) {
		t.Fatalf("vm_list dropped VM with empty project_id: %s", listText)
	}
}

type boundHeldGetVMCloud struct {
	provision.CloudAPI
	listVMs     []*provision.VM
	getVMCard   *provision.VM
	getVMErr    error
	fips        []*provision.FloatingIP
	deleteVMs   int
	deletedFIPs []string
}

func (*boundHeldGetVMCloud) SetToken(string) {}
func (*boundHeldGetVMCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}
func (*boundHeldGetVMCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return nil, nil
}
func (c *boundHeldGetVMCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	out := make([]*provision.FloatingIP, 0, len(c.fips))
	for _, f := range c.fips {
		cp := *f
		out = append(out, &cp)
	}
	return out, nil
}
func (c *boundHeldGetVMCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	for _, f := range c.fips {
		if f.ID == id {
			cp := *f
			return &cp, nil
		}
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "floating IP not found", "")
}
func (c *boundHeldGetVMCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.deletedFIPs = append(c.deletedFIPs, id)
	for i, f := range c.fips {
		if f.ID == id {
			c.fips = append(c.fips[:i], c.fips[i+1:]...)
			return nil
		}
	}
	return clerrors.New(clerrors.CodeNotFound, "floating IP not found", "")
}
func (c *boundHeldGetVMCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	out := make([]*provision.VM, 0, len(c.listVMs))
	for _, v := range c.listVMs {
		cp := *v
		out = append(out, &cp)
	}
	return out, nil
}
func (c *boundHeldGetVMCloud) GetVM(context.Context, string) (*provision.VM, error) {
	if c.getVMErr != nil {
		return nil, c.getVMErr
	}
	if c.getVMCard == nil {
		return nil, nil
	}
	cp := *c.getVMCard
	return &cp, nil
}
func (c *boundHeldGetVMCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deleteVMs++
	return nil
}

func TestDestroy_AllowProjectHeldContinuationChecksGetVMProject(t *testing.T) {
	const (
		allowedProj = "00000000-0000-4000-8000-000000000001"
		foreignProj = "00000000-0000-4000-8000-000000000002"
		vmID        = "0000a1a1-0000-4000-8000-0000000000f9"
		fipID       = "0000f1f1-0000-4000-8000-0000000000f9"
		fipIP       = "203.0.113.55"
	)

	setup := func(t *testing.T, cloud *boundHeldGetVMCloud) (*Registry, string, string, intent.Intent, []byte) {
		t.Helper()
		dir := t.TempDir()
		statePath := state.DefaultPath(dir)
		newEng := func() *engine.Engine {
			var buf bytes.Buffer
			return &engine.Engine{
				Config:   config.Config{ProjectID: allowedProj, KeyID: "key-bound-held", Secret: "sec-bound-held"},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&buf, output.ModeText, false),
				StateDir: dir,
			}
		}
		eng := newEng()
		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              vmID,
			VMID:            vmID,
			VMName:          "web-p",
			ProjectID:       allowedProj,
			VMIP:            fipIP,
			FloatingIPID:    fipID,
			FloatingIPOwned: true,
			Status:          "running",
			CreatedBy:       eng.Maker(),
			CreatedAt:       time.Now(),
			UpdatedAt:       time.Now(),
		})
		if err := state.Write(statePath, sf); err != nil {
			t.Fatal(err)
		}
		origStateBytes, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}

		in, err := intent.Open(intent.Dir(dir), intent.Intent{
			Tool:           "destroy",
			Target:         "vm_id=" + vmID,
			ProjectID:      allowedProj,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			Sent:           true,
		})
		if err != nil {
			t.Fatal(err)
		}
		intent.Hold(in, history.Outcome{Result: history.Unknown, Kind: "VM", ResourceID: vmID, CleanupPending: true})

		r := New(func(map[string]any) (*engine.Engine, error) { return newEng(), nil })
		r.SetStateDir(dir)
		r.SetProjectPolicy(projectscope.New([]string{allowedProj}))
		return r, dir, statePath, in, origStateBytes
	}

	assertUnchanged := func(t *testing.T, dir, statePath string, origStateBytes []byte, in intent.Intent, cloud *boundHeldGetVMCloud) {
		t.Helper()
		if cloud.deleteVMs != 0 || len(cloud.deletedFIPs) != 0 {
			t.Fatalf("expected 0 DELETE calls, got vm=%d fips=%v", cloud.deleteVMs, cloud.deletedFIPs)
		}
		gotStateBytes, err := os.ReadFile(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotStateBytes, origStateBytes) {
			t.Fatalf("state.json was modified:\nbefore: %s\nafter:  %s", origStateBytes, gotStateBytes)
		}
		pending := intent.Pending(intent.Dir(dir))
		if len(pending) != 1 || pending[0].ID != in.ID || !pending[0].Held {
			t.Fatalf("expected Held receipt %s unchanged, got %+v", in.ID, pending)
		}
		j, err := history.ReadAll(history.DirOf(intent.Dir(dir)), nil)
		if err != nil {
			t.Fatal(err)
		}
		liveUnknown := false
		for _, l := range history.LiveByProject(j.Lines) {
			if l.IntentID == in.ID && l.Outcome == history.Unknown {
				liveUnknown = true
			}
		}
		if !liveUnknown {
			t.Fatalf("expected history.Unknown to remain live for %s, got %+v", in.ID, j.Lines)
		}
		for _, l := range j.Lines {
			if l.IntentID == in.ID && (l.Outcome == history.Deleted || l.Outcome == history.AlreadyDeleted) {
				t.Fatalf("unexpected terminal delete line %s for %s: %+v", l.Outcome, in.ID, j.Lines)
			}
		}
	}

	foreignCard := &provision.VM{
		ID:         vmID,
		ProjectID:  " " + foreignProj + " ",
		Name:       "foreign-secret-vm",
		Status:     "running",
		FloatingIP: "198.51.100.99",
	}

	for _, tc := range []struct {
		name      string
		listVMs   []*provision.VM
		getVMCard *provision.VM
		wantCode  string
		leaks     []string
	}{
		{
			name:      "foreign_getvm_with_foreign_list_row_returns_NOT_FOUND",
			listVMs:   []*provision.VM{foreignCard},
			getVMCard: foreignCard,
			wantCode:  clerrors.CodeNotFound,
			leaks:     []string{"foreign-secret-vm", foreignProj, "198.51.100.99", "live VM", "активную ВМ", stateReadErrorField, boundAbsentConfirmedField},
		},
		{
			name:      "foreign_getvm_with_empty_list_returns_NOT_FOUND",
			listVMs:   nil,
			getVMCard: foreignCard,
			wantCode:  clerrors.CodeNotFound,
			leaks:     []string{"foreign-secret-vm", foreignProj, "198.51.100.99", "live VM", "активную ВМ", stateReadErrorField, boundAbsentConfirmedField},
		},
		{
			name:    "own_project_getvm_matching_project_id_returns_API_ERROR",
			listVMs: nil,
			getVMCard: &provision.VM{
				ID:        vmID,
				ProjectID: allowedProj,
				Name:      "web-p",
				Status:    "running",
			},
			wantCode: clerrors.CodeAPIError,
			leaks:    []string{stateReadErrorField, boundAbsentConfirmedField},
		},
		{
			name:    "own_project_getvm_empty_project_id_returns_API_ERROR",
			listVMs: nil,
			getVMCard: &provision.VM{
				ID:     vmID,
				Name:   "web-p",
				Status: "running",
			},
			wantCode: clerrors.CodeAPIError,
			leaks:    []string{stateReadErrorField, boundAbsentConfirmedField},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &boundHeldGetVMCloud{
				listVMs:   tc.listVMs,
				getVMCard: tc.getVMCard,
				fips: []*provision.FloatingIP{
					{ID: fipID, Name: "evo-web-p", IPAddress: fipIP, State: "available"},
				},
			}
			r, dir, statePath, in, origStateBytes := setup(t, cloud)
			destroyTool, ok := r.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool missing")
			}

			for _, call := range []struct {
				label string
				args  map[string]any
			}{
				{label: "preview", args: map[string]any{"vm_id": vmID}},
				{label: "confirmed", args: map[string]any{"vm_id": vmID, "confirmed": true}},
			} {
				text, isErr := destroyTool.Handler(context.Background(), call.args)
				var out map[string]any
				if !isErr || json.Unmarshal([]byte(text), &out) != nil || out["reason"] != tc.wantCode {
					t.Fatalf("%s: got isErr=%v text=%s, want reason=%s", call.label, isErr, text, tc.wantCode)
				}
				for _, leak := range tc.leaks {
					if strings.Contains(text, leak) {
						t.Fatalf("%s: response leaked %q: %s", call.label, leak, text)
					}
				}
				assertUnchanged(t, dir, statePath, origStateBytes, in, cloud)
			}
		})
	}

	t.Run("getvm_404_continues_deferred_cleanup", func(t *testing.T) {
		cloud := &boundHeldGetVMCloud{
			listVMs:  nil,
			getVMErr: clerrors.New(clerrors.CodeVMNotFound, "vm not found", ""),
			fips: []*provision.FloatingIP{
				{ID: fipID, Name: "evo-web-p", IPAddress: fipIP, State: "available"},
			},
		}
		r, dir, statePath, in, _ := setup(t, cloud)
		destroyTool, ok := r.Lookup("destroy")
		if !ok {
			t.Fatal("destroy tool missing")
		}

		prevText, _ := destroyTool.Handler(context.Background(), map[string]any{"vm_id": vmID})
		var prev map[string]any
		if json.Unmarshal([]byte(prevText), &prev) != nil || prev["status"] != "confirmation_required" {
			t.Fatalf("preview on 404 want confirmation_required, got text=%s", prevText)
		}

		text, isErr := destroyTool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
		var out map[string]any
		if isErr || json.Unmarshal([]byte(text), &out) != nil || out["status"] != "already_deleted" || out["cleanup_pending"] == true {
			t.Fatalf("confirmed on 404 want already_deleted without cleanup_pending, got err=%v text=%s", isErr, text)
		}
		if cloud.deleteVMs != 0 || !slices.Equal(cloud.deletedFIPs, []string{fipID}) {
			t.Fatalf("confirmed on 404 deletes: vm=%d fips=%v, want vm=0 fips=[%s]", cloud.deleteVMs, cloud.deletedFIPs, fipID)
		}
		sfAfter, err := state.Read(statePath)
		if err != nil {
			t.Fatal(err)
		}
		if sfAfter.FindDeployment(vmID) != nil {
			t.Fatalf("expected deployment %s retired from state.json, got %+v", vmID, sfAfter.Deployments)
		}
		if pending := intent.Pending(intent.Dir(dir)); len(pending) != 0 {
			t.Fatalf("expected Held receipt %s closed after 404 continuation, got %+v", in.ID, pending)
		}
		j, err := history.ReadAll(history.DirOf(intent.Dir(dir)), nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, l := range history.LiveByProject(j.Lines) {
			if l.IntentID == in.ID {
				t.Fatalf("expected %s settled in history, got live %+v", in.ID, l)
			}
		}
	})
}

type deletedTargetCloud struct {
	targetCloud
	deletes int
}

func (c *deletedTargetCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: "0000a1a1-0000-4000-8000-000000000001", Name: "web", Status: "deleted"}}, nil
}

func (c *deletedTargetCloud) DeleteVMInProject(context.Context, string, string) error {
	c.deletes++
	return clerrors.New(clerrors.CodeVMNotFound, "gone", "")
}

func TestDestroyTargeted_DeletedListRowReconcilesIPWithoutDelete(t *testing.T) {
	for _, gone := range []bool{false, true} {
		c := &deletedTargetCloud{targetCloud: targetCloud{vmGone: gone, vmStatus: "DELETED"}}
		r, _ := targetRegistry(t, c)
		_, text, failed := callNamed(t, r, "destroy", map[string]any{"vm_id": "0000a1a1-0000-4000-8000-000000000001", "confirmed": true})
		if failed || c.deletes != 0 || c.releasedFIP != "fip-1" {
			t.Errorf("card gone=%v: deletes=%d released=%q: %s", gone, c.deletes, c.releasedFIP, text)
		}
	}
}

type unidentifiedTargetCloud struct{ deletedTargetCloud }

func (*unidentifiedTargetCloud) GetVM(context.Context, string) (*provision.VM, error) {
	return &provision.VM{Status: "deleted"}, nil
}

func TestDestroyTargeted_DeletedCardRequiresVMIdentity(t *testing.T) {
	const id = "0000a1a1-0000-4000-8000-000000000001"
	for _, confirmed := range []bool{false, true} {
		c := &unidentifiedTargetCloud{}
		r, dir := targetRegistry(t, c)
		m, raw, failed := callNamed(t, r, "destroy", map[string]any{"vm_id": id, "confirmed": confirmed})
		sf, err := state.Read(state.DefaultPath(dir))
		if err != nil || sf.FindDeployment(id) == nil || !failed || m["reason"] != "API_ERROR" || c.deletes != 0 || c.fipTries != 0 {
			t.Errorf("confirmed=%v state err=%v deletes=%d releases=%d: %s", confirmed, err, c.deletes, c.fipTries, raw)
		}
	}
}

func TestDestroyTargeted_ProjectUUIDCase(t *testing.T) {
	const project = "abcdefab-0000-4000-8000-000000000001"
	c := &targetCloud{}
	r, dir := targetRegistryWith(t, c, config.Config{ProjectID: project, KeyID: "k", Secret: "s"})
	const id = "0000a1a1-0000-4000-8000-000000000001"
	writeRecords(t, dir, state.DeploymentRecord{ID: id, VMID: id, ProjectID: strings.ToUpper(project), Status: "running"})
	_, text, failed := callNamed(t, r, "destroy", map[string]any{"vm_id": id, "confirmed": true})
	if failed || !c.vmGone {
		t.Errorf("delete=%v: %s", c.vmGone, text)
	}
}

func TestDestroyTargeted_AdoptedCLIHint(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	const id = "0000a1a1-0000-4000-8000-000000000001"
	for _, lang := range []string{"en", "ru"} {
		i18n.SetLang(lang)
		created := time.Now().Add(-24 * time.Hour)
		r, dir := sgRegistry(t, &sgCloud{vm: &provision.VM{ID: id, Name: "web", CreatedAt: created, Status: "running"}})
		writeRecords(t, dir, state.DeploymentRecord{ID: id, VMID: id, VMName: "web", Status: "running", CreatedAt: time.Now()})
		text, failed := r.handlers["destroy"](WithCaller(t.Context(), &Caller{Yes: true}), map[string]any{"vm_id": id})
		var m map[string]any
		if json.Unmarshal([]byte(text), &m) != nil || !failed || m["reason"] != "USAGE" || !strings.Contains(text, "evo vm delete") || strings.Contains(text, "vm_delete") || strings.Contains(text, "destroy") {
			t.Errorf("%s: %s", lang, text)
		}
	}
}
