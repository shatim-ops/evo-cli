// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func (r ensureFIPResult) trackedID() string {
	return firstNonEmpty(r.fipID, r.pendingFIPID, r.observedFIPID)
}

// adoptFIPCloud: the plan's VM exists with a floating IP already attached.
type adoptFIPCloud struct {
	existingCloud
	fipCreates int
}

func (c *adoptFIPCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: "vm-old", Interfaces: []provision.VMInterface{{ID: "if-1", Primary: true, Type: "regular",
		FloatingIP: &provision.IfaceFloatingIP{ID: "fip-have", IPAddress: "203.0.113.5", State: "in_use"}}}}, nil
}
func (c *adoptFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id == "fip-have" {
		return &provision.FloatingIP{ID: "fip-have", Name: "x-fip", IPAddress: "203.0.113.5", State: "in_use", VM: json.RawMessage(`{"id":"vm-old"}`)}, nil
	}
	return nil, nil
}
func (c *adoptFIPCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return &provision.FloatingIP{ID: "fip-second", IPAddress: "203.0.113.6"}, nil
}

// A retried deploy_apply uses the FIP already on the VM and returns its
// id for the state, instead of creating a second one.
func TestApply_AdoptUsesAttachedFIP(t *testing.T) {
	c := &adoptFIPCloud{}
	res, err := ApplyWithTimeout(context.Background(), c, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}, 0, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if c.fipCreates != 0 || res.PublicIP != "203.0.113.5" || res.FloatingIPID != "fip-have" {
		t.Fatalf("FIP creates %d, result %+v; want the attached fip-have", c.fipCreates, res)
	}
}

// lostFIPCloud: the VM has no FIP; the create answer is lost, the FIP exists.
type lostFIPCloud struct {
	attempt string
	adoptFIPCloud
}

func (c *lostFIPCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: "vm-old", Interfaces: []provision.VMInterface{{ID: "if-1", Primary: true, Type: "regular"}}}, nil
}
func (c *lostFIPCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.attempt = req.Description
	c.fipCreates++
	return nil, context.DeadlineExceeded
}
func (c *lostFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{{ID: "fip-user", Name: "my-reserved", IPAddress: "198.51.100.1", State: "available"},
		{ID: "fip-made", Description: c.attempt, Name: "x-fip", IPAddress: "203.0.113.7", State: "in_use", VM: json.RawMessage(`{"id":"vm-old"}`)}}, nil
}

// The lost create is found by its name and recorded; a free FIP of
// the user is never taken.
func TestApply_LostFIPCreateFoundByName(t *testing.T) {
	c := &lostFIPCloud{}
	res, err := ApplyWithTimeout(context.Background(), c, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}, 0, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.FloatingIPID != "fip-made" || res.PublicIP != "203.0.113.7" {
		t.Fatalf("result %+v; want fip-made found by name, never the user's fip-user", res)
	}
}

// noIDFIPCloud: the create answers success without an id; the FIP exists
// under its name.
type noIDFIPCloud struct{ lostFIPCloud }

func (c *noIDFIPCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.attempt = req.Description
	c.fipCreates++
	return &provision.FloatingIP{Name: "x-fip", IPAddress: "203.0.113.7", State: "available"}, nil
}

// ListFloatingIPs shows the address once it was created: the look before
// the create (an address an earlier apply asked for) finds nothing.
func (c *noIDFIPCloud) ListFloatingIPs(ctx context.Context, p string) ([]*provision.FloatingIP, error) {
	if c.fipCreates == 0 {
		return nil, nil
	}
	return c.lostFIPCloud.ListFloatingIPs(ctx, p)
}

// Fault matrix (process audit 1.2.1, 6.1): a create that answered success
// without an id was taken as done — the address was billed, recorded
// nowhere, and destroy could not release it. It is found by its name, as
// deploy does (TestFault_Deploy_EmptyBootFIPIDIsAdoptedByName).
func TestApply_FIPCreateWithoutIDFoundByName(t *testing.T) {
	c := &noIDFIPCloud{}
	res, err := ApplyWithTimeout(context.Background(), c, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}, 0, time.Time{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.FloatingIPID != "fip-made" || res.PublicIP != "203.0.113.7" || c.fipCreates != 1 {
		t.Fatalf("result %+v after %d creates; want fip-made found by name, one create", res, c.fipCreates)
	}
}

// unlistedFIPCloud: the create answer is lost and the list fails too.
type unlistedFIPCloud struct{ lostFIPCloud }

func (c *unlistedFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, context.DeadlineExceeded
}

// With the create answer lost and the list failed, the floating IP may
// exist on the VM. The note sends the user to deploy_apply again, which
// adopts the VM with the address on it, never to the console, where a
// second billed address would be attached (Qwen review of #211).
func TestApply_LostFIPUnlistedRetryNotConsole(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			got := ensureFloatingIP(context.Background(), &unlistedFIPCloud{}, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}, "vm-old", new(state.LostFloatingIP), nil)
			if lang == i18n.RU {
				if !strings.Contains(got.note, "повторите deploy_apply") || strings.Contains(strings.ToLower(got.note), "консол") {
					t.Fatalf("RU note %q: want repeat deploy_apply, not console", got.note)
				}
			} else {
				if !strings.Contains(got.note, "deploy_apply again") || strings.Contains(got.note, "console") {
					t.Fatalf("EN note %q: want deploy_apply again, not the console", got.note)
				}
			}
		})
	}
}

// A VM with the plan's name in another zone is not adopted; a stopped
// one is reported as stopped, not running.
type zoneCloud struct {
	existingCloud
	vm *provision.VM
}

func (c *zoneCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{c.vm}, nil
}
func (c *zoneCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: c.vm.ID}, nil
}

func TestApply_AdoptChecksZoneAndState(t *testing.T) {
	other := &zoneCloud{vm: &provision.VM{ID: "vm-old", Name: "x", Status: "running", Region: "zone-A"}}
	if res, err := ApplyWithTimeout(context.Background(), other, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x", Zone: RefSpec{ID: "zone-B"}}}, 0, time.Time{}, nil); err == nil {
		t.Fatalf("VM of another zone adopted: %+v", res)
	}
	stopped := &zoneCloud{vm: &provision.VM{ID: "vm-old", Name: "x", Status: "stopped", Region: "zone-B"}}
	res, err := ApplyWithTimeout(context.Background(), stopped, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x", Zone: RefSpec{ID: "zone-B"}}}, 0, time.Time{}, nil)
	if err != nil || res.Status != "stopped" {
		t.Fatalf("stopped VM: %+v, %v; want status stopped", res, err)
	}
}

// Подхваченная ВМ в creating — ожидание, затем floating IP и порты плана,
// как у новой ВМ; не готова к сроку — timeout.
type adoptCreatingCloud struct {
	existingCloud
	polls, fipCreates, rules int
}

func (c *adoptCreatingCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: "vm-old", Name: "x", Status: "creating"}}, nil
}
func (c *adoptCreatingCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	c.polls++
	if c.polls < 2 {
		return &provision.VM{ID: id, Status: "creating"}, nil
	}
	return &provision.VM{ID: id, Status: "running"}, nil
}
func (c *adoptCreatingCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: "vm-old", Interfaces: []provision.VMInterface{{ID: "if-1", Primary: true, Type: "regular", State: "created"}}}, nil
}
func (c *adoptCreatingCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}
func (c *adoptCreatingCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return &provision.FloatingIP{
		ID:        "fip-1",
		IPAddress: "203.0.113.20",
		State:     "in_use",
		Interface: json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
	}, nil
}
func (c *adoptCreatingCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}
func (c *adoptCreatingCloud) AddSecurityGroupRule(context.Context, string, string, provision.SGRule) (*provision.SGRule, error) {
	c.rules++
	return &provision.SGRule{ID: "r"}, nil
}

func TestQAB_Apply_AdoptCreatingVMWaitsThenFinishes(t *testing.T) {
	old := pollInterval
	pollInterval = time.Millisecond
	defer func() { pollInterval = old }()
	c := &adoptCreatingCloud{}
	res, err := ApplyWithTimeout(context.Background(), c, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"},
		Network: NetworkSpec{FloatingIP: true, SecurityGroupID: "sg-1"}, Ports: []int{80}}, time.Second, time.Time{}, nil)
	if err != nil || res.Status != "running" || res.PublicIP != "203.0.113.20" || c.fipCreates != 1 || c.rules != 1 {
		t.Fatalf("err=%v res=%+v fip=%d rules=%d", err, res, c.fipCreates, c.rules)
	}
}

// Ревью Grok по #87: остановленной ВМ новый floating IP не создаётся —
// он бы только оплачивался; адрес, что уже на ней, показывается.
type stoppedFIPCloud struct {
	zoneCloud
	fipCreates int
}

func (c *stoppedFIPCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: c.vm.ID, Interfaces: []provision.VMInterface{{ID: "if-1", Primary: true,
		FloatingIP: &provision.IfaceFloatingIP{ID: "fip-9", IPAddress: "203.0.113.9"}}}}, nil
}
func (c *stoppedFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	if id == "fip-9" {
		return &provision.FloatingIP{ID: "fip-9", Name: "x-fip", IPAddress: "203.0.113.9", State: "in_use", VM: json.RawMessage(`{"id":"vm-old"}`)}, nil
	}
	return nil, nil
}
func (c *stoppedFIPCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return &provision.FloatingIP{ID: "fip-new"}, nil
}

func TestQAB_Apply_AdoptStoppedVMCreatesNoFIP(t *testing.T) {
	c := &stoppedFIPCloud{zoneCloud: zoneCloud{vm: &provision.VM{ID: "vm-old", Name: "x", Status: "stopped"}}}
	res, err := ApplyWithTimeout(context.Background(), c, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"},
		Network: NetworkSpec{FloatingIP: true}}, 0, time.Time{}, nil)
	if err != nil || res.Status != "stopped" || c.fipCreates != 0 || res.PublicIP != "203.0.113.9" {
		t.Fatalf("err=%v res=%+v fipCreates=%d", err, res, c.fipCreates)
	}
}

// orphanOnlyFIPCloud: the create answer is lost, and the project holds a
// free floating IP of the plan's name — an orphan of an earlier VM — not
// bound to this one.
type orphanOnlyFIPCloud struct{ lostFIPCloud }

func (c *orphanOnlyFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{{ID: "fip-orphan", Name: "x-fip", IPAddress: "203.0.113.8", State: "available"}}, nil
}

// A3 (Cursor 1.2.3): the address found by name is taken only when it is
// bound to this VM. An orphan "<name>-fip" of an earlier VM was recorded as
// the new VM's public IP with the note "attached"; now none is recorded and
// the note sends the user to deploy_apply again, which adopts the VM with
// the address it has.
func TestApply_LostFIPOrphanByNameNotTaken(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			got := ensureFloatingIP(context.Background(), &orphanOnlyFIPCloud{}, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}, "vm-old", new(state.LostFloatingIP), nil)
			want := "deploy_apply again"
			if lang == i18n.RU {
				want = "повторите deploy_apply"
			}
			if got.ip != "" || got.trackedID() != "" || !strings.Contains(got.note, want) {
				t.Errorf("%s orphan taken: ip %q id %q note %q", lang, got.ip, got.trackedID(), got.note)
			}
		})
	}
}

// ownLostFIPCloud: the create answer is lost, and the address it made is
// listed in the form the answer gives it then.
type ownLostFIPCloud struct {
	lostFIPCloud
	fip provision.FloatingIP
}

func (c *ownLostFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	f := c.fip
	f.Description = c.attempt
	return []*provision.FloatingIP{&f}, nil
}

// A lost create whose address is bound through the interface confirms both ID
// and IP immediately. While still creating or attaching without confirmed
// binding, the ID is captured so retries never send a second POST, while IP
// stays empty so the plan is kept until binding is confirmed.
func TestApply_LostFIPOwnTakenInEveryForm(t *testing.T) {
	cases := []struct {
		label         string
		fip           provision.FloatingIP
		wantIP        string
		wantConfirmed bool
	}{
		{
			label: "bound through the interface",
			fip: provision.FloatingIP{ID: "fip-made", Name: "x-fip", IPAddress: "203.0.113.7", State: "in_use",
				Interface: json.RawMessage(`{"id":"if-1","name":"eth0"}`)},
			wantIP:        "203.0.113.7",
			wantConfirmed: true,
		},
		{
			label:         "being attached",
			fip:           provision.FloatingIP{ID: "fip-made", Name: "x-fip", IPAddress: "203.0.113.7", State: "attaching"},
			wantIP:        "",
			wantConfirmed: false,
		},
		{
			label:         "being created",
			fip:           provision.FloatingIP{ID: "fip-made", Name: "x-fip", IPAddress: "203.0.113.7", State: "creating"},
			wantIP:        "",
			wantConfirmed: false,
		},
	}
	for _, tc := range cases {
		c := &ownLostFIPCloud{fip: tc.fip}
		got := ensureFloatingIP(context.Background(), c, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}, "vm-old", new(state.LostFloatingIP), nil)
		if got.fatalErr != nil || got.trackedID() != "fip-made" || got.ip != tc.wantIP || got.verified != tc.wantConfirmed || (got.localizedErr == "") != tc.wantConfirmed {
			t.Errorf("%s: got %+v, want id=fip-made ip=%q verified=%v err=nil", tc.label, got, tc.wantIP, tc.wantConfirmed)
		}
	}
	// Bound to another VM's interface: not this VM's.
	c := &ownLostFIPCloud{fip: provision.FloatingIP{ID: "fip-other", Name: "x-fip", IPAddress: "203.0.113.8", State: "in_use",
		Interface: json.RawMessage(`{"id":"if-9"}`), VM: json.RawMessage(`{"id":"vm-9"}`)}}
	if got := ensureFloatingIP(context.Background(), c, &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}, "vm-old", new(state.LostFloatingIP), nil); got.trackedID() != "" {
		t.Errorf("another VM's address taken: %q", got.trackedID())
	}
}

type multiIfaceFIPCloud struct {
	existingCloud
	ifaces     []provision.VMInterface
	cards      map[string]*provision.FloatingIP
	fipCreates int
	getFIPIDs  []string
}

func (c *multiIfaceFIPCloud) GetVMDetail(_ context.Context, vmID string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: vmID, State: "running", Interfaces: append([]provision.VMInterface(nil), c.ifaces...)}, nil
}

func (c *multiIfaceFIPCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.getFIPIDs = append(c.getFIPIDs, id)
	if f, ok := c.cards[id]; ok {
		cp := *f
		return &cp, nil
	}
	return nil, clierrors.New(clierrors.CodeNotFound, "not found", "")
}

func (c *multiIfaceFIPCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return &provision.FloatingIP{ID: "fip-unexpected", IPAddress: "203.0.113.250", State: "in_use"}, nil
}

// Verify RecordedFIPID priority over a different interface FIP, primary
// interface selection across multiple interfaces, intra-interface floating_ip_id
// vs floating_ip.trackedID() conflict detection, and RU/EN VM/interface ID ordering.
func TestEnsureFloatingIP_PriorityMultiInterfaceConflictAndArgOrder(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmID    = "00000000-0000-4000-8000-00000000aa11"
		secIfID = "00000000-0000-4000-8000-00000000bb11"
		priIfID = "00000000-0000-4000-8000-00000000bb22"
		fipA    = "00000000-0000-4000-8000-00000000cc01"
		fipB    = "00000000-0000-4000-8000-00000000cc02"
	)

	t.Run("recorded_fip_rejected_when_primary_interface_has_different_fip", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &multiIfaceFIPCloud{
			ifaces: []provision.VMInterface{
				{ID: priIfID, Primary: true, Type: "regular", FloatingIP: &provision.IfaceFloatingIP{ID: fipB, IPAddress: "203.0.113.2", State: "in_use"}},
			},
			cards: map[string]*provision.FloatingIP{
				fipA: {ID: fipA, State: "attaching"},
				fipB: {ID: fipB, IPAddress: "203.0.113.2", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + priIfID + `"}`)},
			},
		}
		plan := &Plan{PlanID: "plan-0123456789ab", ProjectID: "p-1", VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}, RecordedFIPID: fipA}
		got := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		if got.fatalErr == nil || clierrors.Reason(got.fatalErr) != clierrors.CodeAPIError {
			t.Fatalf("got err=%v (reason=%s), want API_ERROR", got.fatalErr, clierrors.Reason(got.fatalErr))
		}
		if got.trackedID() != fipA || got.ip != "" || got.verified {
			t.Fatalf("got %+v, want preserved id=%s empty ip unverified", got, fipA)
		}
		if c.fipCreates != 0 || len(c.getFIPIDs) != 0 {
			t.Fatalf("fipCreates=%d getFIPIDs=%v, want 0/empty", c.fipCreates, c.getFIPIDs)
		}
	})

	t.Run("secondary_interface_fip_ignored_while_recorded_fip_pending_on_primary", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &multiIfaceFIPCloud{
			ifaces: []provision.VMInterface{
				{ID: secIfID, Primary: false, Type: "regular", FloatingIP: &provision.IfaceFloatingIP{ID: fipB, IPAddress: "203.0.113.2", State: "in_use"}},
				{ID: priIfID, Primary: true, Type: "regular"},
			},
			cards: map[string]*provision.FloatingIP{
				fipA: {ID: fipA, State: "attaching"},
				fipB: {ID: fipB, IPAddress: "203.0.113.2", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + secIfID + `"}`)},
			},
		}
		plan := &Plan{PlanID: "plan-0123456789ab", ProjectID: "p-1", VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}, RecordedFIPID: fipA}
		got := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		if got.fatalErr != nil || got.verified || got.ip != "" || got.trackedID() != fipA {
			t.Fatalf("got %+v, want pending recorded id=%s with empty ip and verified=false", got, fipA)
		}
		if c.fipCreates != 0 || len(c.getFIPIDs) != 1 || c.getFIPIDs[0] != fipA {
			t.Fatalf("fipCreates=%d getFIPIDs=%v, want 0 and [%s]", c.fipCreates, c.getFIPIDs, fipA)
		}
	})

	t.Run("primary_interface_selected_over_earlier_secondary_interface", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &multiIfaceFIPCloud{
			ifaces: []provision.VMInterface{
				{ID: secIfID, Primary: false, Type: "regular", FloatingIP: &provision.IfaceFloatingIP{ID: fipB, IPAddress: "203.0.113.2", State: "in_use"}},
				{ID: priIfID, Primary: true, Type: "regular", FloatingIP: &provision.IfaceFloatingIP{ID: fipA, IPAddress: "203.0.113.1", State: "in_use"}},
			},
			cards: map[string]*provision.FloatingIP{
				fipA: {ID: fipA, IPAddress: "203.0.113.1", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + priIfID + `"}`)},
				fipB: {ID: fipB, IPAddress: "203.0.113.2", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + secIfID + `"}`)},
			},
		}
		plan := &Plan{PlanID: "plan-0123456789ab", ProjectID: "p-1", VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}
		got := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		if got.fatalErr != nil || !got.verified || got.trackedID() != fipA || got.ip != "203.0.113.1" {
			t.Fatalf("got %+v, want primary fipA 203.0.113.1", got)
		}
	})

	t.Run("missing_interface_fip_id_argument_order_ru_and_en", func(t *testing.T) {
		c := &multiIfaceFIPCloud{
			ifaces: []provision.VMInterface{
				{ID: priIfID, Primary: true, Type: "regular", FloatingIP: &provision.IfaceFloatingIP{IPAddress: "203.0.113.10"}},
			},
		}
		plan := &Plan{PlanID: "plan-0123456789ab", ProjectID: "p-1", VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}

		i18n.SetLang(i18n.EN)
		gotEN := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		wantEN := `floating IP on VM "` + vmID + `" interface "` + priIfID + `" has no ID`
		if gotEN.fatalErr == nil || !strings.Contains(gotEN.fatalErr.Error(), wantEN) {
			t.Fatalf("EN err = %v, want substring %q", gotEN.fatalErr, wantEN)
		}

		i18n.SetLang(i18n.RU)
		gotRU := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		wantRU := `у floating IP на интерфейсе "` + priIfID + `" ВМ "` + vmID + `" отсутствует ID`
		if gotRU.fatalErr == nil || !strings.Contains(gotRU.fatalErr.Error(), wantRU) {
			t.Fatalf("RU err = %v, want substring %q", gotRU.fatalErr, wantRU)
		}
	})

	t.Run("secondary_interface_conflict_without_expected_fip_does_not_return_conflicting_id_and_recovers", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &multiIfaceFIPCloud{
			ifaces: []provision.VMInterface{
				{ID: priIfID, Primary: true, Type: "regular", FloatingIPID: fipA, FloatingIP: &provision.IfaceFloatingIP{ID: fipA, IPAddress: "203.0.113.1", State: "in_use"}},
				{ID: secIfID, Primary: false, Type: "regular", FloatingIPID: fipB, FloatingIP: &provision.IfaceFloatingIP{ID: fipA, IPAddress: "203.0.113.2", State: "in_use"}},
			},
			cards: map[string]*provision.FloatingIP{
				fipA: {ID: fipA, IPAddress: "203.0.113.1", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + priIfID + `"}`)},
			},
		}
		plan := &Plan{PlanID: "plan-0123456789ab", ProjectID: "p-1", VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}
		got1 := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		if got1.fatalErr == nil || clierrors.Reason(got1.fatalErr) != clierrors.CodeAPIError {
			t.Fatalf("call 1: err=%v (reason=%s), want API_ERROR", got1.fatalErr, clierrors.Reason(got1.fatalErr))
		}
		if got1.trackedID() != "" || got1.ip != "" || got1.verified {
			t.Fatalf("call 1: got %+v, want empty id/ip/unverified (must not pin conflicting secondary ID %s)", got1, fipB)
		}
		if !strings.Contains(got1.fatalErr.Error(), fipB) || !strings.Contains(got1.fatalErr.Error(), fipA) {
			t.Fatalf("call 1: error must diagnose both conflicting IDs: %v", got1.fatalErr)
		}
		if c.fipCreates != 0 {
			t.Fatalf("call 1: fipCreates=%d, want 0", c.fipCreates)
		}

		// Cloud fixes the secondary interface; retry with empty RecordedFIPID recovers primary A.
		c.ifaces[1] = provision.VMInterface{ID: secIfID, Primary: false, Type: "regular"}
		got2 := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		if got2.fatalErr != nil || !got2.verified || got2.trackedID() != fipA || got2.ip != "203.0.113.1" {
			t.Fatalf("call 2: got %+v, want verified primary %s 203.0.113.1", got2, fipA)
		}
		if c.fipCreates != 0 {
			t.Fatalf("call 2: fipCreates=%d, want 0", c.fipCreates)
		}
	})

	t.Run("stopped_vm_preserves_recorded_fip_and_ignores_mismatched_ip", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &stoppedFIPCloud{zoneCloud: zoneCloud{vm: &provision.VM{ID: "vm-old", Name: "x", Status: "stopped"}}}
		plan := &Plan{
			ProjectID:     "p-1",
			Owned:         ownedOld,
			VM:            VMSpec{Name: "x"},
			Network:       NetworkSpec{FloatingIP: true},
			RecordedFIPID: fipA,
		}
		res, err := ApplyWithTimeout(context.Background(), c, plan, 0, time.Time{}, nil)
		if err != nil || res.Status != "stopped" {
			t.Fatalf("err=%v res=%+v, want stopped", err, res)
		}
		if res.FloatingIPID != fipA || res.PublicIP != "" || res.FIPConfirmed {
			t.Fatalf("res=%+v, want preserved RecordedFIPID=%s, empty PublicIP, FIPConfirmed=false", res, fipA)
		}
		if c.fipCreates != 0 {
			t.Fatalf("fipCreates=%d, want 0", c.fipCreates)
		}
	})
}

type explicitPrimaryCreateCloud struct {
	multiIfaceFIPCloud
	vmID           string
	vmStatus       string
	detailErr      error
	nilDetail      bool
	onGetVMDetail  func()
	getDetailCalls int
	createdFIPID   string
	createdIP      string
	createdIfaces  []string
	listFIPsCalled int
	sgListCalls    int
	sgAddCalls     int
}

func (c *explicitPrimaryCreateCloud) status() string {
	if c.vmStatus != "" {
		return c.vmStatus
	}
	return "running"
}

func (c *explicitPrimaryCreateCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: c.vmID, Name: "x", Status: c.status()}}, nil
}

func (c *explicitPrimaryCreateCloud) GetVM(context.Context, string) (*provision.VM, error) {
	return &provision.VM{ID: c.vmID, Name: "x", Status: c.status()}, nil
}

func (c *explicitPrimaryCreateCloud) GetVMDetail(_ context.Context, vmID string) (*provision.VMDetail, error) {
	c.getDetailCalls++
	if c.onGetVMDetail != nil {
		c.onGetVMDetail()
	}
	if c.detailErr != nil {
		return nil, c.detailErr
	}
	if c.nilDetail {
		return nil, nil
	}
	var ifaces []provision.VMInterface
	if c.ifaces != nil {
		ifaces = append([]provision.VMInterface{}, c.ifaces...)
	}
	return &provision.VMDetail{ID: vmID, State: c.status(), Interfaces: ifaces}, nil
}

func (c *explicitPrimaryCreateCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.listFIPsCalled++
	return nil, nil
}

func (c *explicitPrimaryCreateCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	c.createdIfaces = append(c.createdIfaces, req.InterfaceID)
	return &provision.FloatingIP{
		ID:        c.createdFIPID,
		IPAddress: c.createdIP,
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"` + c.vmID + `"}`),
		Interface: json.RawMessage(`{"id":"` + req.InterfaceID + `"}`),
	}, nil
}

func (c *explicitPrimaryCreateCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	c.sgListCalls++
	return nil, nil
}

func (c *explicitPrimaryCreateCloud) AddSecurityGroupRule(_ context.Context, _, _ string, r provision.SGRule) (*provision.SGRule, error) {
	c.sgAddCalls++
	r.ID = "rule-" + r.PortRange
	return &r, nil
}

// Verify that ensureFloatingIP and attachedFloatingIP require a single
// explicitly marked primary=true interface with a non-empty ID before
// inspecting FIP cards or reserving a new paid floating IP.
func TestEnsureFloatingIP_RequiresUnambiguousExplicitPrimary(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmID   = "00000000-0000-4000-8000-00000000aa21"
		iface1 = "00000000-0000-4000-8000-00000000bb21"
		iface2 = "00000000-0000-4000-8000-00000000bb22"
		fipA   = "00000000-0000-4000-8000-00000000cc21"
		fipNew = "00000000-0000-4000-8000-00000000cc22"
		fipIP  = "203.0.113.41"
		planID = "plan-0123456789ef"
	)

	ambiguousCases := []struct {
		name   string
		ifaces []provision.VMInterface
	}{
		{
			name: "none_primary_with_fip",
			ifaces: []provision.VMInterface{
				{ID: iface1, Primary: false, Type: "regular", FloatingIPID: fipA, FloatingIP: &provision.IfaceFloatingIP{ID: fipA, IPAddress: fipIP, State: "in_use"}},
				{ID: iface2, Primary: false, Type: "regular"},
			},
		},
		{
			name: "none_primary_without_fip",
			ifaces: []provision.VMInterface{
				{ID: iface1, Primary: false, Type: "regular"},
				{ID: iface2, Primary: false, Type: "regular"},
			},
		},
		{
			name: "double_primary_with_fip",
			ifaces: []provision.VMInterface{
				{ID: iface1, Primary: true, Type: "regular"},
				{ID: iface2, Primary: true, Type: "regular", FloatingIPID: fipA, FloatingIP: &provision.IfaceFloatingIP{ID: fipA, IPAddress: fipIP, State: "in_use"}},
			},
		},
		{
			name: "double_primary_without_fip",
			ifaces: []provision.VMInterface{
				{ID: iface1, Primary: true, Type: "regular"},
				{ID: iface2, Primary: true, Type: "regular"},
			},
		},
		{
			name: "empty_primary_id",
			ifaces: []provision.VMInterface{
				{ID: "   ", Primary: true, Type: "regular", FloatingIPID: fipA, FloatingIP: &provision.IfaceFloatingIP{ID: fipA, IPAddress: fipIP, State: "in_use"}},
			},
		},
	}

	for _, tc := range ambiguousCases {
		for _, recorded := range []string{"", fipA} {
			for _, cliMode := range []bool{false, true} {
				sub := tc.name + "/rec_" + recorded + "/cli_" + strconv.FormatBool(cliMode)
				t.Run(sub, func(t *testing.T) {
					c := &explicitPrimaryCreateCloud{
						multiIfaceFIPCloud: multiIfaceFIPCloud{
							ifaces: tc.ifaces,
							cards: map[string]*provision.FloatingIP{
								fipA: {ID: fipA, IPAddress: fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"` + iface2 + `"}`)},
							},
						},
						vmID:         vmID,
						createdFIPID: fipNew,
						createdIP:    fipIP,
					}
					plan := &Plan{
						PlanID:        planID,
						ProjectID:     "p-1",
						VM:            VMSpec{Name: "x"},
						Network:       NetworkSpec{FloatingIP: true},
						RecordedFIPID: recorded,
					}
					i18n.SetLang(i18n.EN)
					got := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil, ApplyOptions{CLI: cliMode})
					if got.fatalErr == nil || clierrors.Reason(got.fatalErr) != clierrors.CodeAPIError {
						t.Fatalf("EN err=%v (reason=%s), want API_ERROR", got.fatalErr, clierrors.Reason(got.fatalErr))
					}
					if got.ip != "" || got.verified || got.trackedID() != recorded {
						t.Fatalf("got %+v, want empty ip, verified=false, preserved id=%q", got, recorded)
					}
					if c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.listFIPsCalled != 0 {
						t.Fatalf("side effects create=%d getFIP=%v listFIP=%d, want all 0", c.fipCreates, c.getFIPIDs, c.listFIPsCalled)
					}

					i18n.SetLang(i18n.RU)
					gotRU := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil, ApplyOptions{CLI: cliMode})
					if gotRU.fatalErr == nil || clierrors.Reason(gotRU.fatalErr) != clierrors.CodeAPIError {
						t.Fatalf("RU err=%v (reason=%s), want API_ERROR", gotRU.fatalErr, clierrors.Reason(gotRU.fatalErr))
					}
					if !strings.Contains(gotRU.fatalErr.Error(), "нет подтверждённого основного интерфейса") {
						t.Fatalf("RU err=%q, want localized primary interface diagnostic", gotRU.fatalErr.Error())
					}

					addr := attachedFloatingIP(context.Background(), c, plan, vmID, nil)
					if addr.fatalErr != nil || addr.ip != "" || addr.fipID != recorded {
						t.Fatalf("attachedFloatingIP=%+v, want empty IP, preserved ID %q and no error", addr, recorded)
					}
				})
			}
		}
	}

	t.Run("positive_single_explicit_primary_creates_on_primary_interface", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &explicitPrimaryCreateCloud{
			multiIfaceFIPCloud: multiIfaceFIPCloud{
				ifaces: []provision.VMInterface{
					{ID: iface1, Primary: false, Type: "regular"},
					{ID: iface2, Primary: true, Type: "regular"},
				},
			},
			vmID:         vmID,
			createdFIPID: fipNew,
			createdIP:    fipIP,
		}
		plan := &Plan{
			PlanID:    planID,
			ProjectID: "p-1",
			VM:        VMSpec{Name: "x"},
			Network:   NetworkSpec{FloatingIP: true},
		}
		got := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil)
		if got.fatalErr != nil || !got.verified || got.trackedID() != fipNew || got.ip != fipIP {
			t.Fatalf("got %+v, want verified %s %s", got, fipNew, fipIP)
		}
		if c.fipCreates != 1 || len(c.createdIfaces) != 1 || c.createdIfaces[0] != iface2 {
			t.Fatalf("createdIfaces=%v fipCreates=%d, want [%s] / 1", c.createdIfaces, c.fipCreates, iface2)
		}
	})

	for _, tc := range ambiguousCases {
		for _, cliMode := range []bool{false, true} {
			sub := "private_plan/" + tc.name + "/cli_" + strconv.FormatBool(cliMode)
			t.Run(sub, func(t *testing.T) {
				c := &explicitPrimaryCreateCloud{
					multiIfaceFIPCloud: multiIfaceFIPCloud{
						ifaces: tc.ifaces,
					},
					vmID: vmID,
				}
				plan := &Plan{
					PlanID:    planID,
					ProjectID: "p-1",
					Owned:     []string{vmID},
					VM:        VMSpec{Name: "x"},
					Network:   NetworkSpec{FloatingIP: false, SecurityGroupID: "sg-1"},
					Ports:     []int{80},
				}
				i18n.SetLang(i18n.EN)
				res, err := ApplyWithOptions(context.Background(), c, plan, 0, time.Time{}, nil, ApplyOptions{CLI: cliMode})
				if err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("EN err=%v (reason=%s), want API_ERROR", err, clierrors.Reason(err))
				}
				if res == nil || res.Status != "partial" || res.PublicIP != "" || res.FloatingIPID != "" || res.FIPConfirmed {
					t.Fatalf("res=%+v, want partial without public IP/FIP", res)
				}
				if c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.listFIPsCalled != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 {
					t.Fatalf("side effects createFIP=%d getFIP=%v listFIP=%d sgList=%d sgAdd=%d, want all 0",
						c.fipCreates, c.getFIPIDs, c.listFIPsCalled, c.sgListCalls, c.sgAddCalls)
				}

				i18n.SetLang(i18n.RU)
				gotRU := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil, ApplyOptions{CLI: cliMode})
				if gotRU.fatalErr == nil || clierrors.Reason(gotRU.fatalErr) != clierrors.CodeAPIError {
					t.Fatalf("RU err=%v (reason=%s), want API_ERROR", gotRU.fatalErr, clierrors.Reason(gotRU.fatalErr))
				}
				if !strings.Contains(gotRU.fatalErr.Error(), "нет подтверждённого основного интерфейса") {
					t.Fatalf("RU err=%q, want localized primary interface diagnostic", gotRU.fatalErr.Error())
				}
			})
		}
	}

	t.Run("private_plan/positive_single_explicit_primary_opens_ports_without_fip", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &explicitPrimaryCreateCloud{
			multiIfaceFIPCloud: multiIfaceFIPCloud{
				ifaces: []provision.VMInterface{
					{ID: iface1, Primary: false, Type: "regular"},
					{ID: iface2, Primary: true, Type: "regular"},
				},
			},
			vmID: vmID,
		}
		plan := &Plan{
			PlanID:    planID,
			ProjectID: "p-1",
			Owned:     []string{vmID},
			VM:        VMSpec{Name: "x"},
			Network:   NetworkSpec{FloatingIP: false, SecurityGroupID: "sg-1"},
			Ports:     []int{80},
		}
		res, err := ApplyWithTimeout(context.Background(), c, plan, 0, time.Time{}, nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res == nil || res.Status != "running" || !res.FIPConfirmed || res.PublicIP != "" || res.FloatingIPID != "" {
			t.Fatalf("res=%+v, want running private VM with FIPConfirmed=true and no public IP", res)
		}
		if c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.listFIPsCalled != 0 || c.sgAddCalls != 1 {
			t.Fatalf("side effects createFIP=%d getFIP=%v listFIP=%d sgAdd=%d, want 0/[]/0/1",
				c.fipCreates, c.getFIPIDs, c.listFIPsCalled, c.sgAddCalls)
		}
	})

	unavailableCases := []struct {
		name      string
		detailErr error
		nilDetail bool
		ifaces    []provision.VMInterface
		wantRU    string
	}{
		{
			name:      "get_vm_detail_error",
			detailErr: clierrors.New(clierrors.CodeAPIError, "compute API unavailable", ""),
			wantRU:    "не удалось подтвердить основной интерфейс",
		},
		{
			name:      "detail_nil",
			nilDetail: true,
			wantRU:    "нет подтверждённого основного интерфейса",
		},
		{
			name:   "interfaces_nil",
			ifaces: nil,
			wantRU: "нет подтверждённого основного интерфейса",
		},
		{
			name:   "interfaces_empty",
			ifaces: []provision.VMInterface{},
			wantRU: "нет подтверждённого основного интерфейса",
		},
	}

	for _, tc := range unavailableCases {
		for _, cliMode := range []bool{false, true} {
			sub := "private_plan/" + tc.name + "/cli_" + strconv.FormatBool(cliMode)
			t.Run(sub, func(t *testing.T) {
				c := &explicitPrimaryCreateCloud{
					multiIfaceFIPCloud: multiIfaceFIPCloud{
						ifaces: tc.ifaces,
					},
					vmID:      vmID,
					detailErr: tc.detailErr,
					nilDetail: tc.nilDetail,
				}
				plan := &Plan{
					PlanID:    planID,
					ProjectID: "p-1",
					Owned:     []string{vmID},
					VM:        VMSpec{Name: "x"},
					Network:   NetworkSpec{FloatingIP: false, SecurityGroupID: "sg-1"},
					Ports:     []int{80},
				}
				i18n.SetLang(i18n.EN)
				res, err := ApplyWithOptions(context.Background(), c, plan, 0, time.Time{}, nil, ApplyOptions{CLI: cliMode})
				if err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Fatalf("EN err=%v (reason=%s), want API_ERROR", err, clierrors.Reason(err))
				}
				if res == nil || res.Status != "partial" || res.PublicIP != "" || res.FloatingIPID != "" || res.FIPConfirmed {
					t.Fatalf("res=%+v, want partial without public IP/FIP", res)
				}
				if c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.listFIPsCalled != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 {
					t.Fatalf("side effects createFIP=%d getFIP=%v listFIP=%d sgList=%d sgAdd=%d, want all 0",
						c.fipCreates, c.getFIPIDs, c.listFIPsCalled, c.sgListCalls, c.sgAddCalls)
				}

				i18n.SetLang(i18n.RU)
				gotRU := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil, ApplyOptions{CLI: cliMode})
				if gotRU.fatalErr == nil || clierrors.Reason(gotRU.fatalErr) != clierrors.CodeAPIError {
					t.Fatalf("RU err=%v (reason=%s), want API_ERROR", gotRU.fatalErr, clierrors.Reason(gotRU.fatalErr))
				}
				if gotRU.verified || gotRU.ip != "" || gotRU.trackedID() != "" {
					t.Fatalf("RU outcome=%+v, want unverified empty outcome", gotRU)
				}
				if !strings.Contains(gotRU.fatalErr.Error(), tc.wantRU) {
					t.Fatalf("RU err=%q, want substring %q", gotRU.fatalErr.Error(), tc.wantRU)
				}
			})
		}
	}

	t.Run("private_plan/cancel_during_get_vm_detail_preserves_interrupted", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		ctx, cancel := context.WithCancel(context.Background())
		c := &explicitPrimaryCreateCloud{
			vmID:          vmID,
			detailErr:     context.Canceled,
			onGetVMDetail: cancel,
		}
		plan := &Plan{
			PlanID:    planID,
			ProjectID: "p-1",
			Owned:     []string{vmID},
			VM:        VMSpec{Name: "x"},
			Network:   NetworkSpec{FloatingIP: false, SecurityGroupID: "sg-1"},
			Ports:     []int{80},
		}
		res, err := ApplyWithTimeout(ctx, c, plan, 0, time.Time{}, nil)
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("err=%v, want wrapped context.Canceled", err)
		}
		if res == nil || res.Status != "interrupted" || res.FIPConfirmed {
			t.Fatalf("res=%+v, want interrupted with FIPConfirmed=false", res)
		}
		if c.fipCreates != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 {
			t.Fatalf("side effects createFIP=%d sgList=%d sgAdd=%d, want all 0", c.fipCreates, c.sgListCalls, c.sgAddCalls)
		}
	})

	t.Run("private_plan/budget_expired_building_preserves_creating", func(t *testing.T) {
		i18n.SetLang(i18n.EN)
		c := &explicitPrimaryCreateCloud{
			vmID:     vmID,
			vmStatus: "building",
		}
		plan := &Plan{
			PlanID:    planID,
			ProjectID: "p-1",
			Owned:     []string{vmID},
			VM:        VMSpec{Name: "x"},
			Network:   NetworkSpec{FloatingIP: false, SecurityGroupID: "sg-1"},
			Ports:     []int{80},
		}
		res, err := ApplyWithTimeout(context.Background(), c, plan, time.Second, time.Now().Add(-time.Millisecond), nil)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if res == nil || res.Status != "creating" || res.FIPConfirmed {
			t.Fatalf("res=%+v, want creating with FIPConfirmed=false", res)
		}
		if c.getDetailCalls != 0 || c.fipCreates != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 {
			t.Fatalf("side effects getDetail=%d createFIP=%d sgList=%d sgAdd=%d, want all 0",
				c.getDetailCalls, c.fipCreates, c.sgListCalls, c.sgAddCalls)
		}
	})

	publicUnavailableModes := []struct {
		name     string
		recorded string
		cards    map[string]*provision.FloatingIP
	}{
		{
			name:     "public_plan_recorded_fip_vm_only_card",
			recorded: fipA,
			cards: map[string]*provision.FloatingIP{
				// Card confirms only VMID with no interface field: must NOT pass
				// verifyFIPCard when primary interface is unavailable.
				fipA: {ID: fipA, IPAddress: fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			},
		},
		{
			name:     "public_plan_without_recorded_fip",
			recorded: "",
		},
	}

	for _, pm := range publicUnavailableModes {
		for _, tc := range unavailableCases {
			for _, cliMode := range []bool{false, true} {
				sub := pm.name + "/" + tc.name + "/cli_" + strconv.FormatBool(cliMode)
				t.Run(sub, func(t *testing.T) {
					prevWait := SSHPortWait
					prevDial := DialSSH
					tcp22 := 0
					SSHPortWait = 100 * time.Millisecond
					DialSSH = func(context.Context, string, time.Duration) error {
						tcp22++
						return nil
					}
					t.Cleanup(func() {
						SSHPortWait = prevWait
						DialSSH = prevDial
					})

					c := &explicitPrimaryCreateCloud{
						multiIfaceFIPCloud: multiIfaceFIPCloud{
							ifaces: tc.ifaces,
							cards:  pm.cards,
						},
						vmID:         vmID,
						detailErr:    tc.detailErr,
						nilDetail:    tc.nilDetail,
						createdFIPID: fipNew,
						createdIP:    fipIP,
					}
					plan := &Plan{
						PlanID:        planID,
						ProjectID:     "p-1",
						Owned:         []string{vmID},
						VM:            VMSpec{Name: "x"},
						Network:       NetworkSpec{FloatingIP: true, SecurityGroupID: "sg-1"},
						RecordedFIPID: pm.recorded,
						Ports:         []int{80},
					}

					i18n.SetLang(i18n.EN)
					res, err := ApplyWithOptions(context.Background(), c, plan, 0, time.Time{}, nil, ApplyOptions{CLI: cliMode})
					if err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
						t.Fatalf("EN err=%v (reason=%s), want API_ERROR", err, clierrors.Reason(err))
					}
					var ceEN *clierrors.CLIError
					if !errors.As(err, &ceEN) {
						t.Fatalf("EN err=%T, want *clierrors.CLIError", err)
					}
					wantHintEN := "Check vm_get"
					if cliMode {
						wantHintEN = "Check the VM interfaces"
					}
					if !strings.Contains(ceEN.Hint, wantHintEN) {
						t.Fatalf("EN hint=%q, want primaryUnconfirmedHint containing %q", ceEN.Hint, wantHintEN)
					}
					if res == nil || res.Status != "partial" || res.PublicIP != "" || res.FloatingIPID != pm.recorded || res.FIPConfirmed || res.SSH != "" {
						t.Fatalf("res=%+v, want partial without public IP/SSH and preserved FloatingIPID=%q", res, pm.recorded)
					}
					if c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.listFIPsCalled != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 || tcp22 != 0 {
						t.Fatalf("side effects createFIP=%d getFIP=%v listFIP=%d sgList=%d sgAdd=%d tcp22=%d, want all 0",
							c.fipCreates, c.getFIPIDs, c.listFIPsCalled, c.sgListCalls, c.sgAddCalls, tcp22)
					}

					i18n.SetLang(i18n.RU)
					gotRU := ensureFloatingIP(context.Background(), c, plan, vmID, new(state.LostFloatingIP), nil, ApplyOptions{CLI: cliMode})
					if gotRU.fatalErr == nil || clierrors.Reason(gotRU.fatalErr) != clierrors.CodeAPIError {
						t.Fatalf("RU err=%v (reason=%s), want API_ERROR", gotRU.fatalErr, clierrors.Reason(gotRU.fatalErr))
					}
					if gotRU.verified || gotRU.ip != "" || gotRU.trackedID() != pm.recorded {
						t.Fatalf("RU outcome=%+v, want unverified empty ip and preserved id=%q", gotRU, pm.recorded)
					}
					if !strings.Contains(gotRU.fatalErr.Error(), tc.wantRU) {
						t.Fatalf("RU err=%q, want substring %q", gotRU.fatalErr.Error(), tc.wantRU)
					}
					var ceRU *clierrors.CLIError
					if !errors.As(gotRU.fatalErr, &ceRU) {
						t.Fatalf("RU err=%T, want *clierrors.CLIError", gotRU.fatalErr)
					}
					wantHintRU := "Проверьте vm_get"
					if cliMode {
						wantHintRU = "Проверьте интерфейсы ВМ"
					}
					if !strings.Contains(ceRU.Hint, wantHintRU) {
						t.Fatalf("RU hint=%q, want primaryUnconfirmedHint containing %q", ceRU.Hint, wantHintRU)
					}
				})
			}
		}
	}

	for _, recorded := range []string{"", fipA} {
		t.Run("public_plan/cancel_during_get_vm_detail_preserves_interrupted/rec_"+recorded, func(t *testing.T) {
			i18n.SetLang(i18n.EN)
			ctx, cancel := context.WithCancel(context.Background())
			c := &explicitPrimaryCreateCloud{
				vmID:          vmID,
				detailErr:     context.Canceled,
				onGetVMDetail: cancel,
			}
			plan := &Plan{
				PlanID:        planID,
				ProjectID:     "p-1",
				Owned:         []string{vmID},
				VM:            VMSpec{Name: "x"},
				Network:       NetworkSpec{FloatingIP: true, SecurityGroupID: "sg-1"},
				RecordedFIPID: recorded,
				Ports:         []int{80},
			}
			res, err := ApplyWithTimeout(ctx, c, plan, 0, time.Time{}, nil)
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("err=%v, want wrapped context.Canceled", err)
			}
			if res == nil || res.Status != "interrupted" || res.FIPConfirmed || res.FloatingIPID != recorded {
				t.Fatalf("res=%+v, want interrupted with FIPConfirmed=false and FloatingIPID=%q", res, recorded)
			}
			if c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 {
				t.Fatalf("side effects createFIP=%d getFIP=%v sgList=%d sgAdd=%d, want all 0",
					c.fipCreates, c.getFIPIDs, c.sgListCalls, c.sgAddCalls)
			}
		})

		t.Run("public_plan/budget_expired_building_preserves_creating/rec_"+recorded, func(t *testing.T) {
			i18n.SetLang(i18n.EN)
			c := &explicitPrimaryCreateCloud{
				vmID:     vmID,
				vmStatus: "building",
			}
			plan := &Plan{
				PlanID:        planID,
				ProjectID:     "p-1",
				Owned:         []string{vmID},
				VM:            VMSpec{Name: "x"},
				Network:       NetworkSpec{FloatingIP: true, SecurityGroupID: "sg-1"},
				RecordedFIPID: recorded,
				Ports:         []int{80},
			}
			res, err := ApplyWithTimeout(context.Background(), c, plan, time.Second, time.Now().Add(-time.Millisecond), nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if res == nil || res.Status != "creating" || res.FIPConfirmed {
				t.Fatalf("res=%+v, want creating with FIPConfirmed=false", res)
			}
			if c.getDetailCalls != 0 || c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 {
				t.Fatalf("side effects getDetail=%d createFIP=%d getFIP=%v sgList=%d sgAdd=%d, want all 0",
					c.getDetailCalls, c.fipCreates, c.getFIPIDs, c.sgListCalls, c.sgAddCalls)
			}
		})
	}
}

// Primary interface confirmation must run strictly before ConflictingFloatingIPInterface:
// when a VM card simultaneously has an ambiguous/missing/empty-ID primary interface
// AND conflicting floating_ip_id vs floating_ip.id, ensureFloatingIP must report
// primaryUnconfirmedHint (EN and RU) rather than fipUnconfirmedHint; when a single
// explicit primary interface with a non-empty ID is present alongside the FIP conflict,
// it must continue to report fipUnconfirmedHint.
func TestEnsureFloatingIP_PrimaryConfirmedBeforeFIPConflictHint(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		planID      = "plan-primary-before-fip-conflict"
		vmID        = "00000000-0000-4000-8000-00000000a801"
		fipA        = "00000000-0000-4000-8000-00000000a80a"
		fipConflict = "00000000-0000-4000-8000-00000000a80b"
		fipNew      = "00000000-0000-4000-8000-00000000a80c"
		fipIP       = "203.0.113.88"
	)

	cases := []struct {
		name               string
		ifaces             []provision.VMInterface
		wantPrimaryHint    bool
		wantFIPConflictErr bool
	}{
		{
			name: "no_primary_with_fip_conflict",
			ifaces: []provision.VMInterface{
				{ID: "iface-1", Primary: false},
				{
					ID:           "iface-2",
					Primary:      false,
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipConflict, IPAddress: fipIP},
				},
			},
			wantPrimaryHint: true,
		},
		{
			name: "double_primary_with_fip_conflict",
			ifaces: []provision.VMInterface{
				{ID: "iface-1", Primary: true},
				{
					ID:           "iface-2",
					Primary:      true,
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipConflict, IPAddress: fipIP},
				},
			},
			wantPrimaryHint: true,
		},
		{
			name: "empty_primary_id_with_fip_conflict",
			ifaces: []provision.VMInterface{
				{
					ID:           "",
					Primary:      true,
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipConflict, IPAddress: fipIP},
				},
			},
			wantPrimaryHint: true,
		},
		{
			name: "single_explicit_primary_with_fip_conflict",
			ifaces: []provision.VMInterface{
				{ID: "iface-1", Primary: false},
				{
					ID:           "iface-2",
					Primary:      true,
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipConflict, IPAddress: fipIP},
				},
			},
			wantPrimaryHint:    false,
			wantFIPConflictErr: true,
		},
	}

	for _, recorded := range []string{"", fipA} {
		recName := "no_recorded_fip"
		if recorded != "" {
			recName = "with_recorded_fip"
		}
		for _, tc := range cases {
			for _, cliMode := range []bool{false, true} {
				sub := recName + "/" + tc.name + "/cli_" + strconv.FormatBool(cliMode)
				t.Run(sub, func(t *testing.T) {
					c := &explicitPrimaryCreateCloud{
						multiIfaceFIPCloud: multiIfaceFIPCloud{
							ifaces: tc.ifaces,
							cards: map[string]*provision.FloatingIP{
								fipA: {ID: fipA, IPAddress: fipIP, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
							},
						},
						vmID:         vmID,
						createdFIPID: fipNew,
						createdIP:    fipIP,
					}
					plan := &Plan{
						PlanID:        planID,
						ProjectID:     "p-1",
						Owned:         []string{vmID},
						VM:            VMSpec{Name: "x"},
						Network:       NetworkSpec{FloatingIP: true, SecurityGroupID: "sg-1"},
						RecordedFIPID: recorded,
						Ports:         []int{80},
					}

					for _, lang := range []string{i18n.EN, i18n.RU} {
						i18n.SetLang(lang)
						res, err := ApplyWithOptions(context.Background(), c, plan, 0, time.Time{}, nil, ApplyOptions{CLI: cliMode})
						if err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
							t.Fatalf("%s err=%v (reason=%s), want API_ERROR", lang, err, clierrors.Reason(err))
						}
						if res == nil || res.Status != "partial" || res.PublicIP != "" || res.FloatingIPID != recorded || res.FIPConfirmed || res.SSH != "" {
							t.Fatalf("%s res=%+v, want partial without public_ip/ssh and preserved FloatingIPID=%q", lang, res, recorded)
						}
						var ce *clierrors.CLIError
						if !errors.As(err, &ce) {
							t.Fatalf("%s err=%T, want *clierrors.CLIError", lang, err)
						}
						var wantHint, forbidHint string
						switch {
						case tc.wantPrimaryHint && lang == i18n.EN && cliMode:
							wantHint, forbidHint = "Check the VM interfaces", "Check evo vpc fips"
						case tc.wantPrimaryHint && lang == i18n.EN && !cliMode:
							wantHint, forbidHint = "Check vm_get", "Check list_floating_ips"
						case tc.wantPrimaryHint && lang == i18n.RU && cliMode:
							wantHint, forbidHint = "Проверьте интерфейсы ВМ", "Проверьте evo vpc fips"
						case tc.wantPrimaryHint && lang == i18n.RU && !cliMode:
							wantHint, forbidHint = "Проверьте vm_get", "Проверьте list_floating_ips"
						case !tc.wantPrimaryHint && lang == i18n.EN && cliMode:
							wantHint, forbidHint = "Check evo vpc fips", "Check the VM interfaces"
						case !tc.wantPrimaryHint && lang == i18n.EN && !cliMode:
							wantHint, forbidHint = "Check list_floating_ips", "Check vm_get"
						case !tc.wantPrimaryHint && lang == i18n.RU && cliMode:
							wantHint, forbidHint = "Проверьте evo vpc fips", "Проверьте интерфейсы ВМ"
						default:
							wantHint, forbidHint = "Проверьте list_floating_ips", "Проверьте vm_get"
						}
						if !strings.Contains(ce.Hint, wantHint) || strings.Contains(ce.Hint, forbidHint) {
							t.Fatalf("%s hint=%q, want %q and not %q", lang, ce.Hint, wantHint, forbidHint)
						}
						if tc.wantFIPConflictErr && !strings.Contains(err.Error(), fipA) && !strings.Contains(err.Error(), fipConflict) {
							t.Fatalf("%s err=%q, want conflicting FIP IDs", lang, err.Error())
						}
					}
					if c.fipCreates != 0 || len(c.getFIPIDs) != 0 || c.listFIPsCalled != 0 || c.sgListCalls != 0 || c.sgAddCalls != 0 {
						t.Fatalf("side effects createFIP=%d getFIP=%v listFIP=%d sgList=%d sgAdd=%d, want all 0",
							c.fipCreates, c.getFIPIDs, c.listFIPsCalled, c.sgListCalls, c.sgAddCalls)
					}
				})
			}
		}
	}
}

type detailIDOverrideCloud struct {
	explicitPrimaryCreateCloud
	detailID string
}

func (c *detailIDOverrideCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	detail, err := c.explicitPrimaryCreateCloud.GetVMDetail(ctx, id)
	if detail != nil {
		detail.ID = c.detailID
	}
	return detail, err
}

func TestApply_StoppedVMIdentityBeforeFloatingIP(t *testing.T) {
	for _, tc := range []struct {
		name, id string
		readErr  error
		reject   bool
	}{
		{"adapter", "", provision.MissingVMID(testMadeVMID), true},
		{"empty", "", nil, true},
		{"blank", "   ", nil, true},
		{"different", testLostVMID, nil, true},
		{"unreachable", "", context.DeadlineExceeded, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &detailIDOverrideCloud{detailID: tc.id}
			c.vmID, c.vmStatus, c.detailErr = testMadeVMID, "stopped", tc.readErr
			c.ifaces = []provision.VMInterface{{ID: "if-1", Primary: true,
				FloatingIP: &provision.IfaceFloatingIP{ID: "fip-9", IPAddress: "203.0.113.9"}}}
			plan := &Plan{ProjectID: "p-1", Owned: []string{c.vmID}, VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true}}
			res, err := ApplyWithTimeout(t.Context(), c, plan, 0, time.Time{}, nil)
			if tc.reject {
				if res != nil || !provision.IsVMIDMismatch(err) || clierrors.Reason(err) != clierrors.CodeAPIError {
					t.Errorf("want VM identity error, got result %+v, error %v", res, err)
				}
			} else if err != nil || res == nil || res.Status != "stopped" || res.PublicIP != "" || res.FIPConfirmed {
				t.Errorf("want stopped VM without confirmed address, got result %+v, error %v", res, err)
			}
			if c.getDetailCalls != 1 || len(c.getFIPIDs) != 0 || c.listFIPsCalled != 0 || c.fipCreates != 0 {
				t.Errorf("VM reads=%d, floating IP reads=%v lists=%d creates=%d", c.getDetailCalls, c.getFIPIDs, c.listFIPsCalled, c.fipCreates)
			}
		})
	}
}

// deploy_apply must reject mismatched non-empty detail.ID, embedded
// primary.FloatingIP in detaching/deleting/error* states, and nested
// interface.nat_gateway references, with 0 TCP/SSH dials, status=partial,
// empty PublicIP, and FIPConfirmed=false.
func TestApply_RejectsDetailIDMismatchNestedDetachingAndInterfaceNAT(t *testing.T) {
	prevDial := DialSSH
	prevWait := SSHPortWait
	t.Cleanup(func() {
		DialSSH = prevDial
		SSHPortWait = prevWait
	})
	SSHPortWait = 20 * time.Millisecond

	const (
		vmID      = "00000000-0000-4000-8000-00000000a404"
		otherVMID = "00000000-0000-4000-8000-00000000b404"
		ifaceID   = "00000000-0000-4000-8000-00000000c404"
		fipID     = "00000000-0000-4000-8000-00000000f404"
		planID    = "plan-0123456789c4"
		fipIP     = "203.0.113.144"
	)

	cases := []struct {
		name     string
		detailID string
		ifaces   []provision.VMInterface
		fipCard  *provision.FloatingIP
	}{
		{
			name:     "detail_id_mismatch",
			detailID: otherVMID,
			ifaces: []provision.VMInterface{{
				ID:           ifaceID,
				Primary:      true,
				Type:         "regular",
				FloatingIPID: fipID,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "in_use"},
			}},
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			},
		},
		{
			name:     "embedded_primary_fip_detaching",
			detailID: vmID,
			ifaces: []provision.VMInterface{{
				ID:           ifaceID,
				Primary:      true,
				Type:         "regular",
				FloatingIPID: fipID,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "detaching"},
			}},
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
			},
		},
		{
			name:     "nested_interface_nat_gateway",
			detailID: vmID,
			ifaces: []provision.VMInterface{{
				ID:           ifaceID,
				Primary:      true,
				Type:         "regular",
				FloatingIPID: fipID,
				FloatingIP:   &provision.IfaceFloatingIP{ID: fipID, IPAddress: fipIP, State: "in_use"},
			}},
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":"` + ifaceID + `","nat_gateway":{"id":"nat-404"}}`),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dials := 0
			DialSSH = func(_ context.Context, _ string, _ time.Duration) error {
				dials++
				return nil
			}
			c := &detailIDOverrideCloud{
				explicitPrimaryCreateCloud: explicitPrimaryCreateCloud{
					multiIfaceFIPCloud: multiIfaceFIPCloud{
						ifaces: tc.ifaces,
						cards:  map[string]*provision.FloatingIP{fipID: tc.fipCard},
					},
					vmID: vmID,
				},
				detailID: tc.detailID,
			}
			plan := &Plan{
				PlanID:        planID,
				ProjectID:     "p-1",
				Owned:         []string{vmID},
				VM:            VMSpec{Name: "x"},
				Network:       NetworkSpec{FloatingIP: true, SecurityGroupID: "sg-1"},
				RecordedFIPID: fipID,
				Ports:         []int{80},
			}
			res, err := ApplyWithOptions(context.Background(), c, plan, 0, time.Time{}, nil, ApplyOptions{})
			if err == nil || clierrors.Reason(err) != clierrors.CodeAPIError {
				t.Fatalf("err = %v (reason=%s), want API_ERROR", err, clierrors.Reason(err))
			}
			if res == nil || res.Status != "partial" || res.PublicIP != "" || res.FloatingIPID != fipID || res.FIPConfirmed || res.SSH != "" {
				t.Fatalf("res = %+v, want partial with preserved FloatingIPID=%s, empty PublicIP/SSH, FIPConfirmed=false", res, fipID)
			}
			if dials != 0 {
				t.Fatalf("DialSSH called %d times, want 0", dials)
			}
		})
	}
}

type applyReadCloud struct {
	adoptCreatingCloud
	read func(context.Context, string) (*provision.VM, error)
}

func (c *applyReadCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	c.polls++
	return c.read(ctx, id)
}

func TestApply_VMReadDeadline(t *testing.T) {
	for _, tc := range []struct {
		name             string
		call, poll, user time.Duration
		status           string
	}{
		{"call", 2 * time.Second, 3 * time.Second, 4 * time.Second, "creating"},
		{"poll", 3 * time.Second, 2 * time.Second, 4 * time.Second, "timeout"},
		{"caller", 4 * time.Second, 3 * time.Second, 2 * time.Second, "interrupted"},
		{"ready_at_deadline", 2 * time.Second, 3 * time.Second, 4 * time.Second, "running"},
		{"both_expired", -time.Second, -time.Second, 4 * time.Second, "creating"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				start := time.Now()
				ctx, cancel := context.WithTimeout(t.Context(), tc.user)
				defer cancel()
				c := &applyReadCloud{read: func(ctx context.Context, id string) (*provision.VM, error) {
					if d, ok := ctx.Deadline(); !ok || !d.Equal(start.Add(min(tc.call, tc.poll, tc.user))) {
						t.Errorf("GET deadline = %v", d)
					}
					<-ctx.Done()
					if tc.status == "running" {
						return &provision.VM{ID: id, Status: "running"}, nil
					}
					return nil, ctx.Err()
				}}
				vm := &provision.VM{ID: "vm-old", Status: "creating"}
				p := &Plan{ProjectID: "p-1", Owned: ownedOld, VM: VMSpec{Name: "x"}}
				res, err := finishApply(ctx, c, p, vm, start, tc.poll, ApplyOptions{PollInterval: time.Second}, start.Add(tc.call), nil, "")
				wantReads := 1
				if tc.call < 0 {
					wantReads = 0
				}
				if c.polls != wantReads || res == nil || res.Status != tc.status || res.VMID != vm.ID || !errors.Is(err, ctx.Err()) {
					t.Fatalf("VM reads %d, result %+v, err %v, want %d reads and %s", c.polls, res, err, wantReads, tc.status)
				}
			})
		})
	}
}

type bindingPollCloud struct {
	adoptCreatingCloud
	reads   int
	detail  func(context.Context, *provision.VMDetail)
	observe func(context.Context, int) (*provision.FloatingIP, error)
}

func (c *bindingPollCloud) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	d, err := c.adoptCreatingCloud.GetVMDetail(ctx, id)
	if c.detail != nil {
		c.detail(ctx, d)
	}
	return d, err
}

func (c *bindingPollCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fipCreates++
	return &provision.FloatingIP{ID: "fip-1", Name: req.Name}, nil
}

func (c *bindingPollCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id != "fip-1" {
		return nil, errors.New("unexpected address")
	}
	c.reads++
	return c.observe(ctx, c.reads)
}

func applyWithBinding(t *testing.T, c *bindingPollCloud, until time.Time, opts ApplyOptions) (*ApplyResult, error) {
	t.Helper()
	opts.Adopted = &provision.VM{ID: "vm-old", Status: "running"}
	p := &Plan{ProjectID: "p-1", VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true, SecurityGroupID: "sg-1"}, Ports: []int{80}}
	return ApplyWithOptions(t.Context(), c, p, 0, until, nil, opts)
}

func TestApply_FloatingIPBindingPoll(t *testing.T) {
	old := DialSSH
	t.Cleanup(func() { DialSSH = old })
	for _, tc := range []struct {
		name   string
		state  string
		mutate func(*provision.FloatingIP)
	}{
		{"attached", "in_use", nil},
		{"error", "error_attaching", nil},
		{"deleting", "deleting", nil},
		{"detaching", "detaching", nil},
		{"other_vm", "attaching", func(f *provision.FloatingIP) { f.VM = json.RawMessage(`{"id":"other"}`); f.Interface = nil }},
		{"other_interface", "attaching", func(f *provision.FloatingIP) { f.Interface = json.RawMessage(`{"id":"other"}`) }},
		{"wrong_id", "attaching", func(f *provision.FloatingIP) { f.ID = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &bindingPollCloud{observe: func(_ context.Context, n int) (*provision.FloatingIP, error) {
				switch n {
				case 1:
					return &provision.FloatingIP{ID: "fip-1", State: "creating"}, nil
				case 2:
					return &provision.FloatingIP{ID: "fip-1", State: "attaching"}, nil
				}
				f := &provision.FloatingIP{ID: "fip-1", State: tc.state, IPAddress: "203.0.113.8", VM: json.RawMessage(`{"id":"vm-old"}`), Interface: json.RawMessage(`{"id":"if-1"}`)}
				if tc.mutate != nil {
					tc.mutate(f)
				}
				return f, nil
			}}
			dials := 0
			DialSSH = func(context.Context, string, time.Duration) error {
				dials++
				if c.reads != 3 {
					t.Error("SSH before the final observation")
				}
				return nil
			}
			res, err := applyWithBinding(t, c, time.Time{}, ApplyOptions{})
			if res == nil || res.FloatingIPID != "fip-1" || c.fipCreates != 1 || c.reads != 3 {
				t.Fatalf("res=%+v err=%v creates=%d reads=%d", res, err, c.fipCreates, c.reads)
			}
			if tc.name == "attached" {
				if err != nil || !res.FIPConfirmed || res.Status != "running" || res.PublicIP != "203.0.113.8" || dials != 1 || c.rules != 1 {
					t.Fatalf("res=%+v err=%v dials=%d rules=%d", res, err, dials, c.rules)
				}
			} else if err == nil && !res.FloatingIPConflict || res.Status == "creating" || res.FIPConfirmed || res.PublicIP != "" || dials != 0 || c.rules != 0 {
				t.Fatalf("unsafe binding: res=%+v err=%v dials=%d rules=%d", res, err, dials, c.rules)
			}
		})
	}
}

func TestApply_FloatingIPInterfaceFailure(t *testing.T) {
	c := &bindingPollCloud{}
	c.detail = func(_ context.Context, d *provision.VMDetail) {
		if c.reads == 1 {
			d.Interfaces[0].FloatingIP = &provision.IfaceFloatingIP{ID: "fip-1", State: "error_attaching"}
		}
	}
	c.observe = func(_ context.Context, n int) (*provision.FloatingIP, error) {
		if n > 1 {
			t.Fatal("read another card after a terminal state on the VM")
		}
		return &provision.FloatingIP{ID: "fip-1", State: "attaching"}, nil
	}
	res, err := applyWithBinding(t, c, time.Now().Add(5*time.Second), ApplyOptions{})
	if err == nil || !strings.Contains(err.Error(), "error_attaching") || res == nil || res.FIPConfirmed || res.Status != "partial" || c.fipCreates != 1 || c.rules != 0 {
		t.Fatalf("res=%+v err=%v reads=%d rules=%d", res, err, c.reads, c.rules)
	}
}

func TestApply_FloatingIPContinuationReadDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		until := time.Now().Add(5 * time.Second)
		checkDeadline := func(ctx context.Context) {
			if end, ok := ctx.Deadline(); !ok || !end.Equal(until) {
				t.Fatalf("unexpected continuation deadline %v", end)
			}
		}
		c := &bindingPollCloud{}
		c.detail = func(ctx context.Context, _ *provision.VMDetail) { checkDeadline(ctx) }
		c.observe = func(ctx context.Context, _ int) (*provision.FloatingIP, error) {
			checkDeadline(ctx)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		p := &Plan{ProjectID: "p-1", VM: VMSpec{Name: "x"}, Network: NetworkSpec{FloatingIP: true},
			RecordedFIPID: "fip-1", RecordedFIPVMID: "vm-old", RecordedFIPOwned: true}
		opts := ApplyOptions{Adopted: &provision.VM{ID: "vm-old", Status: "running"}}
		res, err := ApplyWithOptions(t.Context(), c, p, 0, until, nil, opts)
		// No observation established that the address was still attaching.
		if err == nil || res == nil || res.FloatingIPID != "fip-1" || res.FIPConfirmed || c.rules != 0 || c.fipCreates != 0 || c.reads != 1 || !time.Now().Equal(until) {
			t.Fatalf("res=%+v err=%v reads=%d time=%v", res, err, c.reads, time.Now())
		}
	})
}

func TestApply_FloatingIPReadDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		until := time.Now().Add(5 * time.Second)
		refreshed := 0
		c := &bindingPollCloud{observe: func(ctx context.Context, n int) (*provision.FloatingIP, error) {
			if end, ok := ctx.Deadline(); !ok || !end.Equal(until) {
				t.Fatalf("unexpected deadline %v", end)
			}
			switch n {
			case 1:
				return &provision.FloatingIP{ID: "fip-1", State: "creating"}, nil
			case 2:
				return nil, clierrors.New(clierrors.CodeAuthExpired, "expired", "")
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}}
		res, err := applyWithBinding(t, c, until, ApplyOptions{RefreshAuth: func(context.Context) error { refreshed++; return nil }})
		if err != nil || res == nil || res.Status != "creating" || res.VMStatus != "running" || res.FloatingIPID != "fip-1" || res.FIPConfirmed || c.rules != 0 || c.fipCreates != 1 || c.reads != 3 || refreshed != 1 || !time.Now().Equal(until) {
			t.Fatalf("res=%+v err=%v reads=%d refreshes=%d time=%v", res, err, c.reads, refreshed, time.Now())
		}
	})
}
