// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"github.com/shatim-ops/evo-cli/internal/history"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/state"
)

// deadPID is the pid of a process that ran and is gone.
func deadPID(t *testing.T) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^$")
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	return cmd.Process.Pid
}

// Settle removed every record of the same tool, resource, project and key
// but its own — not only the earlier ones and not only those of calls that
// were cut: the answer of one of two calls in flight, even a refusal,
// erased the record of the other, and a call killed after that left no
// trace (the interim delta audit of 1.9, FB19I-34; «Риск», conclusion 177,
// У6 and У8). A record is removed only when it is of the same call, began
// no later than the one that answered, and its call is not in flight: it
// said it ended, or its process is gone.
func TestSettle_OnlyAnEarlierCallThatIsNotInFlight(t *testing.T) {
	key := &state.Maker{KeyID: "k"}
	canon := []byte(`{"name":"data","size_gb":10}`)
	t0 := time.Date(2026, 11, 13, 10, 0, 0, 0, time.UTC)
	gone := deadPID(t)
	for _, c := range []struct {
		name    string
		in      Intent
		ended   bool
		removed bool
	}{
		{"a cut call of a process that is gone", Intent{PID: gone, StartedAt: t0, Canon: canon}, false, true},
		{"a call of this process that returned", Intent{PID: os.Getpid(), StartedAt: t0, Canon: canon}, true, true},
		{"a call of this process in flight", Intent{PID: os.Getpid(), StartedAt: t0, Canon: canon}, false, false},
		{"an old receipt naming an unrelated live process", Intent{PID: os.Getppid(), StartedAt: t0, Canon: canon}, false, true},
		{"a call of another live process that returned", Intent{PID: os.Getppid(), StartedAt: t0, Canon: canon}, true, true},
		{"a later call", Intent{PID: gone, StartedAt: t0.Add(2 * time.Minute), Canon: canon}, true, false},
		{"another call on the same resource", Intent{PID: gone, StartedAt: t0, Canon: []byte(`{"name":"data","size_gb":20}`)}, true, false},
		{"an operation going on", Intent{PID: gone, StartedAt: t0, Canon: canon, Held: true}, false, false},
		{"a call whose key is not known", Intent{PID: gone, StartedAt: t0, Canon: canon, Key: nil}, true, false},
		// A record of evo before the print: the same call by its name,
		// closed by a later call only.
		{"a record without a print", Intent{PID: gone, StartedAt: t0}, false, true},
		{"a later record without a print", Intent{PID: gone, StartedAt: t0.Add(2 * time.Minute)}, false, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := Dir(t.TempDir())
			c.in.Tool, c.in.Name, c.in.ProjectID = "disk_create", "data", "p"
			if c.name != "a call whose key is not known" {
				c.in.Key = key
			}
			rec, err := Open(dir, c.in)
			if err != nil {
				t.Fatal(err)
			}
			if c.in.Held {
				Hold(rec, history.Outcome{Result: history.Found})
			}
			if c.ended {
				End(rec, history.Outcome{Result: history.Found})
			}
			done, err := Open(dir, Intent{Tool: "disk_create", Name: "data", ProjectID: "p", Key: key, PID: os.Getpid(),
				StartedAt: t0.Add(time.Minute), Canon: canon})
			if err != nil {
				t.Fatal(err)
			}
			Close(done, history.Outcome{Result: history.Found})
			Settle(dir, done, history.Outcome{Result: history.Found}, nil)
			if removed := len(Pending(dir)) == 0; removed != c.removed {
				t.Errorf("removed %v, want %v: %+v", removed, c.removed, Pending(dir))
			}
		})
	}
}

// The same arguments on another resource are another call: a name that
// now resolves to another group (renamed, its name taken by a new one) —
// the call there says nothing of the cut call on the first, whose record
// stays (R-101). Same arguments and the same target, or a record with no
// target, are settled as before.
func TestSettle_TheSameArgumentsOnAnotherTargetAreAnotherCall(t *testing.T) {
	key := &state.Maker{KeyID: "k"}
	canon := []byte(`{"security_group":"db","ports":"8080"}`)
	t0 := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	gone := deadPID(t)
	for _, c := range []struct {
		name, was, now string
		removed        bool
	}{
		{"another target", "security_group=g1", "security_group=g2", false},
		{"the same target", "security_group=g1", "security_group=g1", true},
		{"the record names no target", "", "security_group=g2", true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := Dir(t.TempDir())
			if _, err := Open(dir, Intent{Tool: "sg_rule_create", Target: c.was, ProjectID: "p", Key: key, PID: gone, StartedAt: t0, Canon: canon}); err != nil {
				t.Fatal(err)
			}
			done, err := Open(dir, Intent{Tool: "sg_rule_create", Target: c.now, ProjectID: "p", Key: key, PID: os.Getpid(),
				StartedAt: t0.Add(time.Minute), Canon: canon})
			if err != nil {
				t.Fatal(err)
			}
			Close(done, history.Outcome{Result: history.Found})
			Settle(dir, done, history.Outcome{Result: history.Found}, nil)
			if removed := len(Pending(dir)) == 0; removed != c.removed {
				t.Errorf("removed %v, want %v: %+v", removed, c.removed, Pending(dir))
			}
		})
	}
}

// The same arguments with the same target on other parties are another
// call: the VM a name resolved to is now another VM — the record of the
// cut call stays (R-101 at disk_attach, fip_attach, open_ports). The same
// parties, or a record that names none (evo before them), are settled as
// before.
func TestSettle_TheSameArgumentsOnOtherPartiesAreAnotherCall(t *testing.T) {
	key := &state.Maker{KeyID: "k"}
	canon := []byte(`{"disk_id":"d1","vm":"web"}`)
	t0 := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	gone := deadPID(t)
	for _, c := range []struct {
		name     string
		was, now []string
		removed  bool
	}{
		{"other parties", []string{"vm=v1"}, []string{"vm=v2"}, false},
		{"the same parties", []string{"vm=v1"}, []string{"vm=v1"}, true},
		{"the record names no parties", nil, []string{"vm=v2"}, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			dir := Dir(t.TempDir())
			if _, err := Open(dir, Intent{Tool: "disk_attach", Target: "disk_id=d1", Parties: c.was, ProjectID: "p", Key: key, PID: gone,
				StartedAt: t0, Canon: canon}); err != nil {
				t.Fatal(err)
			}
			done, err := Open(dir, Intent{Tool: "disk_attach", Target: "disk_id=d1", Parties: c.now, ProjectID: "p", Key: key, PID: os.Getpid(),
				StartedAt: t0.Add(time.Minute), Canon: canon})
			if err != nil {
				t.Fatal(err)
			}
			Close(done, history.Outcome{Result: history.Found})
			Settle(dir, done, history.Outcome{Result: history.Found}, nil)
			if removed := len(Pending(dir)) == 0; removed != c.removed {
				t.Errorf("removed %v, want %v: %+v", removed, c.removed, Pending(dir))
			}
		})
	}
}

// The print tells the same arguments in the same record and shows nothing
// between two records: the id of the record is in the hash.
func TestPrint_OfTheRecordNotOfTheArgumentsAlone(t *testing.T) {
	dir := Dir(t.TempDir())
	canon := []byte(`{"name":"data"}`)
	a, _ := Open(dir, Intent{Tool: "disk_create", Name: "data", Canon: canon})
	b, _ := Open(dir, Intent{Tool: "disk_create", Name: "data", Canon: canon})
	if a.Print == "" || a.Print == b.Print {
		t.Errorf("two records of the same call have the prints %q and %q", a.Print, b.Print)
	}
	for _, in := range Pending(dir) {
		if !in.SameCall(canon) || in.SameCall([]byte(`{"name":"other"}`)) || in.SameCall(nil) {
			t.Errorf("the record read back does not tell its call: %+v", in)
		}
	}
	// The file of a record is the owner's alone, as the state is.
	if info, err := os.Stat(recordPath(dir, a.ID)); err != nil || (info.Mode().Perm()&0o077 != 0 && os.PathSeparator == '/') {
		t.Errorf("the file of the record: %v, %v", info.Mode().Perm(), err)
	}
}

func TestSettle_AcceptedIDDistinguishesNamelessCreates(t *testing.T) {
	key := &state.Maker{KeyID: "ab…cd"}
	const fp = "fp-owner-1"
	canon := []byte(`{}`)
	t0 := time.Date(2026, 11, 14, 10, 0, 0, 0, time.UTC)
	gone := deadPID(t)
	dir := Dir(t.TempDir())
	mine, err := Open(dir, Intent{Tool: "deploy", ProjectID: "p", Key: key, KeyFingerprint: fp, PID: gone, StartedAt: t0, Canon: canon, AcceptedID: "vm-1"})
	if err != nil {
		t.Fatal(err)
	}
	other, err := Open(dir, Intent{Tool: "deploy", ProjectID: "p", Key: key, KeyFingerprint: fp, PID: gone, StartedAt: t0, Canon: canon, AcceptedID: "vm-2"})
	if err != nil {
		t.Fatal(err)
	}
	// A refusal with no accepted resource ID settles neither record.
	refused, err := Open(dir, Intent{Tool: "deploy", ProjectID: "p", Key: key, KeyFingerprint: fp, PID: os.Getpid(), StartedAt: t0.Add(time.Minute), Canon: canon})
	if err != nil {
		t.Fatal(err)
	}
	Close(refused, history.Outcome{Result: history.Error})
	Settle(dir, refused, history.Outcome{Result: history.Unknown}, nil)
	if len(Pending(dir)) != 2 {
		t.Fatalf("refusal without resource ID settled nameless creates: %+v", Pending(dir))
	}
	// A failed deploy that still echoes vm_id (e.g. COMPOSE_FAILED -> Unknown)
	// must NOT settle an earlier open deploy of that VM.
	composeFailed, err := Open(dir, Intent{Tool: "deploy", ProjectID: "p", Key: key, KeyFingerprint: fp, PID: os.Getpid(), StartedAt: t0.Add(90 * time.Second), Canon: canon, AcceptedID: "vm-1"})
	if err != nil {
		t.Fatal(err)
	}
	Close(composeFailed, history.Outcome{Result: history.Unknown, Reason: "COMPOSE_FAILED", ResourceID: "vm-1"})
	Settle(dir, composeFailed, history.Outcome{Result: history.Unknown, Reason: "COMPOSE_FAILED", ResourceID: "vm-1"}, nil)
	if len(Pending(dir)) != 2 {
		t.Fatalf("COMPOSE_FAILED with vm_id settled nameless creates: %+v", Pending(dir))
	}
	// A legacy nameless create with empty AcceptedID is never closed by a retry
	// unless its resource ID is proven to match.
	legacy, err := Open(dir, Intent{Tool: "deploy", ProjectID: "p", Key: key, KeyFingerprint: fp, PID: gone, StartedAt: t0, Canon: canon})
	if err != nil {
		t.Fatal(err)
	}
	// A legacy nameless record with only a display mask (no fingerprint, no
	// service account ID) must NOT be closed even when the display mask matches
	// and AcceptedID matches: two raw keys can share the same display mask.
	maskedLegacy, err := Open(dir, Intent{Tool: "deploy", ProjectID: "p", Key: &state.Maker{KeyID: "ab…cd"}, PID: gone, StartedAt: t0, Canon: canon, AcceptedID: "vm-1"})
	if err != nil {
		t.Fatal(err)
	}
	// A successful retry for vm-1 closes only vm-1 with positive SameMaker and
	// leaves vm-2, legacy, and maskedLegacy open.
	done, err := Open(dir, Intent{Tool: "deploy", ProjectID: "p", Key: key, KeyFingerprint: fp, PID: os.Getpid(), StartedAt: t0.Add(2 * time.Minute), Canon: canon, AcceptedID: "vm-1"})
	if err != nil {
		t.Fatal(err)
	}
	Close(done, history.Outcome{Result: history.Found, ResourceID: "vm-1"})
	Settle(dir, done, history.Outcome{Result: history.Found, ResourceID: "vm-1"}, nil)
	left := Pending(dir)
	if len(left) != 3 {
		t.Fatalf("pending = %+v, want %s (vm-2), %s (legacy), and %s (masked legacy)", left, other.ID, legacy.ID, maskedLegacy.ID)
	}
	var keptMasked bool
	for _, p := range left {
		if p.ID == mine.ID {
			t.Fatalf("pending still contains settled %s: %+v", mine.ID, left)
		}
		if p.ID == maskedLegacy.ID {
			keptMasked = true
		}
	}
	if !keptMasked {
		t.Fatalf("legacy receipt from another masked key was removed: %+v", left)
	}
}

func TestSettleRecords_LegacyTrimmedSelectorPrints(t *testing.T) {
	t0 := time.Date(2026, 4, 15, 12, 0, 0, 0, time.UTC)
	gone := deadPID(t)
	keyA := &state.Maker{ServiceAccountID: "sa-a", KeyID: "key-a"}
	keyB := &state.Maker{ServiceAccountID: "sa-b", KeyID: "key-b"}
	trim := []string{"id", "ip_address"}

	openLegacy := func(t *testing.T, dir string, in Intent) Intent {
		t.Helper()
		rec, err := Open(dir, in)
		if err != nil {
			t.Fatalf("Open: %v", err)
		}
		if !in.Held && in.PID != os.Getpid() {
			End(rec, history.Outcome{Result: history.Unknown})
		}
		return rec
	}

	t.Run("legacy_spaced_ip_settles_with_trimmed_canon", func(t *testing.T) {
		dir := Dir(t.TempDir())
		openLegacy(t, dir, Intent{
			Tool: "release_floating_ip", Name: "  203.0.113.10  ", Target: "id=fip-a",
			ProjectID: "proj-1", Key: keyA, KeyFingerprint: KeyFingerprint("k-a"),
			PID: gone, StartedAt: t0, Counts: true, Sent: true,
			Canon: []byte(`{"ip_address":"  203.0.113.10  "}`),
		})
		done := Intent{
			Tool: "release_floating_ip", Name: "203.0.113.10", ProjectID: "proj-1",
			Key: keyA, KeyFingerprint: KeyFingerprint("k-a"),
			StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
			TrimSelectors: trim,
		}
		settled, kept := SettleRecords(dir, done, history.Outcome{Result: history.Found}, nil)
		if len(settled) != 1 || len(kept) != 0 || len(Pending(dir)) != 0 {
			t.Fatalf("want 1 settled, 0 kept, 0 pending; got settled=%d kept=%d pending=%d", len(settled), len(kept), len(Pending(dir)))
		}
	})

	t.Run("legacy_spaced_id_settles_with_trimmed_canon", func(t *testing.T) {
		dir := Dir(t.TempDir())
		openLegacy(t, dir, Intent{
			Tool: "release_floating_ip", Target: "id=  fip-a  ",
			ProjectID: "proj-1", Key: keyA, KeyFingerprint: KeyFingerprint("k-a"),
			PID: gone, StartedAt: t0, Counts: true, Sent: true,
			Canon: []byte(`{"id":"  fip-a  "}`),
		})
		done := Intent{
			Tool: "release_floating_ip", Target: "id=fip-a", ProjectID: "proj-1",
			Key: keyA, KeyFingerprint: KeyFingerprint("k-a"),
			StartedAt: t0.Add(time.Minute), Canon: []byte(`{"id":"fip-a"}`),
			TrimSelectors: trim,
		}
		settled, kept := SettleRecords(dir, done, history.Outcome{Result: history.Found}, nil)
		if len(settled) != 1 || len(kept) != 0 || len(Pending(dir)) != 0 {
			t.Fatalf("want 1 settled, 0 kept, 0 pending; got settled=%d kept=%d pending=%d", len(settled), len(kept), len(Pending(dir)))
		}
	})

	t.Run("rejects_mismatched_print_target_project_key_parties_or_inflight", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			legacy   Intent
			done     Intent
			wantKept int
		}{
			{
				name: "undeclared_trim_selector",
				legacy: Intent{
					Tool: "release_floating_ip", Name: " 203.0.113.10 ", Target: "id=fip-a",
					ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0, Counts: true, Sent: true,
					Canon: []byte(`{"ip_address":" 203.0.113.10 "}`),
				},
				done: Intent{
					Tool: "release_floating_ip", Name: "203.0.113.10", ProjectID: "proj-1", Key: keyA,
					StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
				},
			},
			{
				name: "different_extra_arg_in_print",
				legacy: Intent{
					Tool: "release_floating_ip", Name: " 203.0.113.10 ", Target: "id=fip-a",
					ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0, Counts: true, Sent: true,
					Canon: []byte(`{"extra":"x","ip_address":" 203.0.113.10 "}`),
				},
				done: Intent{
					Tool: "release_floating_ip", Name: "203.0.113.10", ProjectID: "proj-1", Key: keyA,
					StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
					TrimSelectors: trim,
				},
			},
			{
				name: "different_resolved_uuid",
				legacy: Intent{
					Tool: "release_floating_ip", Name: " 203.0.113.10 ", Target: "id=fip-a",
					ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0, Counts: true, Sent: true,
					Canon: []byte(`{"ip_address":" 203.0.113.10 "}`),
				},
				done: Intent{
					Tool: "release_floating_ip", Name: "203.0.113.10", Target: "id=fip-b", ProjectID: "proj-1", Key: keyA,
					StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
					TrimSelectors: trim,
				},
			},
			{
				name: "different_project",
				legacy: Intent{
					Tool: "release_floating_ip", Name: " 203.0.113.10 ", Target: "id=fip-a",
					ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0, Counts: true, Sent: true,
					Canon: []byte(`{"ip_address":" 203.0.113.10 "}`),
				},
				done: Intent{
					Tool: "release_floating_ip", Name: "203.0.113.10", ProjectID: "proj-2", Key: keyA,
					StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
					TrimSelectors: trim,
				},
			},
			{
				name: "different_key",
				legacy: Intent{
					Tool: "release_floating_ip", Name: " 203.0.113.10 ", Target: "id=fip-a",
					ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0, Counts: true, Sent: true,
					Canon: []byte(`{"ip_address":" 203.0.113.10 "}`),
				},
				done: Intent{
					Tool: "release_floating_ip", Name: "203.0.113.10", ProjectID: "proj-1", Key: keyB,
					StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
					TrimSelectors: trim,
				},
				wantKept: 1,
			},
			{
				name: "different_parties",
				legacy: Intent{
					Tool: "release_floating_ip", Name: " 203.0.113.10 ", Target: "id=fip-a",
					Parties: []string{"vm=vm-1"}, ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0, Counts: true, Sent: true,
					Canon: []byte(`{"ip_address":" 203.0.113.10 "}`),
				},
				done: Intent{
					Tool: "release_floating_ip", Name: "203.0.113.10", Parties: []string{"vm=vm-2"}, ProjectID: "proj-1", Key: keyA,
					StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
					TrimSelectors: trim,
				},
			},
			{
				name: "active_inflight_sender",
				legacy: Intent{
					Tool: "release_floating_ip", Name: " 203.0.113.10 ", Target: "id=fip-a",
					ProjectID: "proj-1", Key: keyA, PID: os.Getpid(), StartedAt: t0, Counts: true, Sent: true,
					Canon: []byte(`{"ip_address":" 203.0.113.10 "}`),
				},
				done: Intent{
					Tool: "release_floating_ip", Name: "203.0.113.10", ProjectID: "proj-1", Key: keyA,
					StartedAt: t0.Add(time.Minute), Canon: []byte(`{"ip_address":"203.0.113.10"}`),
					TrimSelectors: trim,
				},
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				dir := Dir(t.TempDir())
				rec := openLegacy(t, dir, tc.legacy)
				defer Close(rec, history.Outcome{Result: history.Unknown})
				settled, kept := SettleRecords(dir, tc.done, history.Outcome{Result: history.Found}, nil)
				if len(settled) != 0 || len(kept) != tc.wantKept || len(Pending(dir)) != 1 {
					t.Fatalf("%s: settled=%d kept=%d (want %d) pending=%d (want 1)",
						tc.name, len(settled), len(kept), tc.wantKept, len(Pending(dir)))
				}
			})
		}
	})
}

func TestSettleByID_CanonicalizesUUIDCasePreservesNonUUIDCase(t *testing.T) {
	const (
		vmLower = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeee0101"
		vmUpper = "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEE0101"
	)
	t0 := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	keyA := &state.Maker{ServiceAccountID: "sa-a", KeyID: "k-a"}
	gone := deadPID(t)

	t.Run("mixed-case UUID AcceptedID and vm_id target settle", func(t *testing.T) {
		dir := Dir(t.TempDir())
		rec, err := Open(dir, Intent{
			Tool: "deploy_apply", Target: "vm_id=" + vmUpper, AcceptedID: vmUpper,
			ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0,
			Counts: true, Sent: true, Ended: true,
			Canon: []byte(`{"path":"."}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		releaseOwner(rec)
		done := Intent{
			Tool: "deploy_apply", AcceptedID: vmLower, ProjectID: "proj-1", Key: keyA,
			StartedAt: t0.Add(time.Minute), Canon: []byte(`{"path":"."}`),
		}
		settled, _ := SettleRecordsWithIDs(dir, done, history.Outcome{Result: history.Found, ResourceID: vmLower}, nil, true, nil)
		if len(settled) != 1 || settled[0].ID != rec.ID || len(Pending(dir)) != 0 {
			t.Fatalf("expected mixed-case UUID receipt settled: settled=%+v pending=%+v", settled, Pending(dir))
		}
	})

	t.Run("non-UUID ID remains case-sensitive", func(t *testing.T) {
		dir := Dir(t.TempDir())
		rec, err := Open(dir, Intent{
			Tool: "deploy_apply", AcceptedID: "vm-Alpha",
			ProjectID: "proj-1", Key: keyA, PID: gone, StartedAt: t0,
			Counts: true, Sent: true, Ended: true,
			Canon: []byte(`{"path":"."}`),
		})
		if err != nil {
			t.Fatal(err)
		}
		releaseOwner(rec)
		done := Intent{
			Tool: "deploy_apply", AcceptedID: "vm-alpha", ProjectID: "proj-1", Key: keyA,
			StartedAt: t0.Add(time.Minute), Canon: []byte(`{"path":"."}`),
		}
		settled, _ := SettleRecordsWithIDs(dir, done, history.Outcome{Result: history.Found, ResourceID: "vm-alpha"}, nil, true, nil)
		if len(settled) != 0 || len(Pending(dir)) != 1 {
			t.Fatalf("expected non-UUID case mismatch not to settle: settled=%+v pending=%+v", settled, Pending(dir))
		}
	})
}
