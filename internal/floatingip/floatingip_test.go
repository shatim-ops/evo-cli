// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package floatingip

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// fakeCloud is a cloud of floating IPs: create answers err (made: the
// address exists all the same), the list hides what was made for lag
// reads.
type fakeCloud struct {
	provision.CloudAPI
	err     error
	made    bool
	lag     int
	creates int
	lists   int
	deleted []string
	fips    []*provision.FloatingIP
}

func (c *fakeCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.creates++
	f := &provision.FloatingIP{ID: "fip-" + req.Name, Name: req.Name, Description: req.Description, IPAddress: "203.0.113.5", State: "available"}
	if c.err != nil {
		if c.made {
			c.fips = append(c.fips, f)
		}
		return nil, c.err
	}
	c.fips = append(c.fips, f)
	return f, nil
}

func (c *fakeCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	c.lists++
	if c.lag > 0 {
		c.lag--
		return nil, nil
	}
	return c.fips, nil
}

func (c *fakeCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.deleted = append(c.deleted, id)
	return nil
}

func (c *fakeCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	for _, f := range c.fips {
		if f.ID == id && !slices.Contains(c.deleted, id) {
			return f, nil
		}
	}
	return nil, clerrors.New(clerrors.CodeNotFound, "floating IP not found", "")
}

func status(code int) error {
	return clerrors.Wrap(clerrors.CodeAPIError, "x", "", &provision.StatusError{Status: code})
}

var req = provision.CreateFloatingIPRequest{Name: "fip-web-1", ProjectID: "p"}

// One create, whatever its outcome: a refusal is returned for the caller
// to send again (nothing was made); no answer is looked up by the exact
// name, and one the list does not show is a LostError — never a second
// create (D107; «Риск», conclusion 180, У1).
func TestReserve_SendsOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		err       error
		made, lag bool
		want      string // "ok", "refused", "lost", "found"
	}{
		{"answered", nil, false, false, "ok"},
		{"refused 409", status(409), false, false, "refused"},
		{"quota", clerrors.Wrap(clerrors.CodeAPIError, "x", "", &provision.StatusError{Status: 403, Body: "quota exceeded"}), false, false, "refused"},
		{"503 made and listed", status(503), true, false, "found"},
		{"503 made, list behind", status(503), true, true, "lost"},
		{"408 not made", status(408), false, false, "lost"},
		{"transport", errors.New("connection reset"), false, false, "lost"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeCloud{err: tc.err, made: tc.made}
			if tc.lag {
				c.lag = 10
			}
			f, err := Reserve(context.Background(), c, req, Free, time.Millisecond, nil)
			got := "ok"
			switch _, lost := AsLost(err); {
			case lost:
				got = "lost"
			case err != nil:
				got = "refused"
			case tc.made:
				got = "found"
			}
			if got != tc.want || c.creates != 1 {
				t.Fatalf("got %s (f %v, err %v) after %d creates; want %s after 1", got, f, err, c.creates, tc.want)
			}
		})
	}
}

// К1: the address is taken by its exact name, bound to nothing or to the
// VM; one of another VM is not.
func TestFind_ExactNameAndOwner(t *testing.T) {
	bound := func(id string) json.RawMessage { return json.RawMessage(`{"id":"` + id + `"}`) }
	c := &fakeCloud{fips: []*provision.FloatingIP{
		{ID: "a", Name: "fip-web-1x"},
		{ID: "b", Name: "fip-web-1", VM: bound("vm-other"), State: "in_use"},
	}}
	if f := Find(context.Background(), c, "p", "fip-web-1", FreeOrOf("vm-1")); f != nil {
		t.Fatalf("took %s: a prefix, or an address of another VM", f.ID)
	}
	c.fips = append(c.fips, &provision.FloatingIP{ID: "c", Name: "fip-web-1", VM: bound("vm-1"), State: "in_use"})
	if f := Find(context.Background(), c, "p", "fip-web-1", FreeOrOf("vm-1")); f == nil || f.ID != "c" {
		t.Fatalf("got %v, want the address on vm-1", f)
	}
}

// The repeat: the address of the mark, listed, is taken and its mark
// goes; not listed — the question, until a person answered; answered —
// the call goes on and the mark stays (Т4).
func TestSettle_FindsThenAsks(t *testing.T) {
	mark := state.LostFloatingIP{Name: "fip-web-1", Attempt: "this-call", ProjectID: "p", VMName: "web", RequestedAt: time.Unix(1, 0)}
	sf := &state.File{}
	Note(sf, mark)
	c := &fakeCloud{}
	if _, err := Settle(context.Background(), c, sf, "p", "web", "", Free); err == nil {
		t.Fatal("not listed, not answered: want the question")
	} else if ask, ok := AsAsk(err); !ok || ask.Mark.Name != "fip-web-1" {
		t.Fatalf("err %v, want an AskError of fip-web-1", err)
	}
	Answer(sf, "p", "fip-web-1")
	if f, err := Settle(context.Background(), c, sf, "p", "web", "", Free); f != nil || err != nil || len(sf.LostFloatingIPs) != 1 {
		t.Fatalf("answered: f %v err %v marks %v; want nothing and the mark kept", f, err, sf.LostFloatingIPs)
	}
	c.fips = []*provision.FloatingIP{{ID: "fip-1", Name: "fip-web-1", Description: "this-call", State: "available"}}
	if f, err := Settle(context.Background(), c, sf, "p", "web", "", Free); err != nil || f == nil || f.ID != "fip-1" || len(sf.LostFloatingIPs) != 0 {
		t.Fatalf("listed: f %v err %v marks %v; want fip-1 and no mark", f, err, sf.LostFloatingIPs)
	}
	if c.creates != 0 {
		t.Fatalf("Settle sent %d creates", c.creates)
	}
}

// destroy: a listed address is released, one not listed is named and its
// mark closes (Т3, Т4).
func TestRelease_ReleasesOrNames(t *testing.T) {
	sf := &state.File{}
	Note(sf, state.LostFloatingIP{Name: "fip-a", Attempt: "this-call", ProjectID: "p", VMName: "web", VMID: "vm-1"})
	Note(sf, state.LostFloatingIP{Name: "fip-b", ProjectID: "p", VMName: "web"})
	Note(sf, state.LostFloatingIP{Name: "fip-c", ProjectID: "p", VMName: "other"})
	c := &fakeCloud{fips: []*provision.FloatingIP{{ID: "id-a", Name: "fip-a", Description: "this-call", State: "available"}}}
	rel, miss, err := Release(context.Background(), c, sf, "p", "web", "vm-1", "")
	if err == nil || len(rel) != 1 || rel[0].Name != "fip-a" || len(miss) != 1 || miss[0].Name != "fip-b" {
		t.Fatalf("released %v missing %v err %v", rel, miss, err)
	}
	if len(c.deleted) != 1 || c.deleted[0] != "id-a" || len(sf.LostFloatingIPs) != 2 || sf.LostFloatingIPs[0].Name != "fip-b" || sf.LostFloatingIPs[1].Name != "fip-c" {
		t.Fatalf("deleted %v, marks %v; want id-a and the unresolved and the other VM's marks", c.deleted, sf.LostFloatingIPs)
	}
}

// Apply keeps the marks another process wrote between the read and the
// write.
func TestApply_KeepsOthers(t *testing.T) {
	a := state.LostFloatingIP{Name: "a", ProjectID: "p"}
	b := state.LostFloatingIP{Name: "b", ProjectID: "p"}
	other := state.LostFloatingIP{Name: "o", ProjectID: "p"}
	disk := &state.File{LostFloatingIPs: []state.LostFloatingIP{a, other}}
	bAnswered := b
	bAnswered.Answered = true
	Apply(disk, []state.LostFloatingIP{a}, []state.LostFloatingIP{bAnswered})
	got := map[string]bool{}
	for _, m := range disk.LostFloatingIPs {
		got[m.Name] = m.Answered
	}
	if len(got) != 2 || !got["b"] {
		t.Fatalf("marks %+v; want o kept, a gone, b answered", disk.LostFloatingIPs)
	}
	if _, ok := got["o"]; !ok {
		t.Fatalf("the mark another process wrote is lost: %+v", disk.LostFloatingIPs)
	}
}

func TestApply_KeepsConcurrentAttemptOfSameName(t *testing.T) {
	first := state.LostFloatingIP{Name: "shared", ProjectID: "p", Attempt: "first"}
	second := state.LostFloatingIP{Name: "shared", ProjectID: "p", Attempt: "second"}
	disk := &state.File{LostFloatingIPs: []state.LostFloatingIP{first}}
	Note(disk, second)
	Apply(disk, []state.LostFloatingIP{first}, nil)
	if len(disk.LostFloatingIPs) != 1 || disk.LostFloatingIPs[0].Attempt != second.Attempt {
		t.Fatalf("closing the first attempt lost the second: %+v", disk.LostFloatingIPs)
	}
}

// A single request proves ownership of one address. When names collide,
// neither cleanup nor adoption depends on the order in the cloud list.
func TestTwoOfOneName_BothOrders(t *testing.T) {
	bound := &provision.FloatingIP{ID: "on-vm", Name: "fip-vm-1", State: "in_use", VM: json.RawMessage(`{"id":"vm-1"}`)}
	free := &provision.FloatingIP{ID: "free", Name: "fip-vm-1", Description: "this-call", State: "available"}
	mark := state.LostFloatingIP{Name: "fip-vm-1", Attempt: "this-call", ProjectID: "p", VMName: "web", VMID: "vm-1", Answered: true}
	for _, order := range [][]*provision.FloatingIP{{bound, free}, {free, bound}} {
		sf := &state.File{}
		Note(sf, mark)
		c := &fakeCloud{fips: order}
		rel, miss, err := Release(context.Background(), c, sf, "p", "web", "vm-1", "on-vm")
		if err != nil || len(rel) != 1 || len(miss) != 0 || !slices.Equal(c.deleted, []string{"free"}) {
			t.Fatalf("released %v, missing %v, deleted %v, err %v", rel, miss, c.deleted, err)
		}
		sf = &state.File{}
		Note(sf, mark)
		f, err := Settle(context.Background(), c, sf, "p", "web", "vm-1", FreeOrOf("vm-1"))
		if err != nil || f == nil || f.ID != "free" || len(sf.LostFloatingIPs) != 0 {
			t.Fatalf("took %v (%v), marks %v; want precisely the address of this attempt", f, err, sf.LostFloatingIPs)
		}
	}
}

func TestRelease_PreservesPreexistingFreeAddressAfterUnknownCreate(t *testing.T) {
	for _, attempt := range []string{"", "this-call"} {
		c := &fakeCloud{fips: []*provision.FloatingIP{{ID: "earlier", Name: "shared", State: "available"}}}
		sf := &state.File{}
		Note(sf, state.LostFloatingIP{Name: "shared", Attempt: attempt, ProjectID: "p", VMName: "web"})
		rel, miss, err := Release(context.Background(), c, sf, "p", "web", "", "")
		if err == nil || len(rel) != 0 || len(miss) != 0 || len(c.deleted) != 0 || len(sf.LostFloatingIPs) != 1 {
			t.Fatalf("attempt %q: released %v, missing %v, err %v, deleted %v, marks %v", attempt, rel, miss, err, c.deleted, sf.LostFloatingIPs)
		}
		if f, err := Settle(context.Background(), c, sf, "p", "web", "", Free); f != nil || err == nil {
			t.Fatalf("adopted unproven address %v: %v", f, err)
		}
	}
}

func TestRelease_KeepsUnlistedAttemptThroughRepeatedDestroy(t *testing.T) {
	ctx := context.Background()
	c := &fakeCloud{}
	sf := &state.File{}
	mark := state.LostFloatingIP{Name: "shared", Attempt: "this-call", ProjectID: "p", VMName: "web"}
	Note(sf, mark)
	for range 2 {
		rel, miss, err := Release(ctx, c, sf, "p", "web", "", "")
		if err == nil || len(rel) != 0 || len(miss) != 1 || len(sf.LostFloatingIPs) != 1 || len(c.deleted) != 0 {
			t.Fatalf("unresolved request: released %v, missing %v, err %v, state %v, deleted %v", rel, miss, err, sf, c.deleted)
		}
	}
	c.fips = []*provision.FloatingIP{{Name: "shared", ID: "earlier"}, {Name: "shared", ID: "own", Description: "this-call"}}
	rel, miss, err := Release(ctx, c, sf, "p", "web", "", "")
	if err != nil || len(rel) != 1 || len(miss) != 0 || len(sf.LostFloatingIPs) != 0 || !slices.Equal(c.deleted, []string{"own"}) {
		t.Fatalf("confirmed request: released %v, missing %v, err %v, state %v, deleted %v", rel, miss, err, sf, c.deleted)
	}
}

// The create after a person's yes bears another name than the address of
// the mark, so each mark finds only its own.
func TestNameFor_AnotherNameAfterAYes(t *testing.T) {
	sf := &state.File{}
	if got := NameFor(sf, "p", "fip-vm-1", time.Unix(100, 0)); got != "fip-vm-1" {
		t.Fatalf("no mark: %s", got)
	}
	Note(sf, state.LostFloatingIP{Name: "fip-vm-1", ProjectID: "p", Answered: true})
	if got := NameFor(sf, "p", "fip-vm-1", time.Unix(100, 0)); got == "fip-vm-1" || !strings.HasPrefix(got, "fip-vm-1-") {
		t.Fatalf("with the mark: %s, want another name", got)
	}
}

// A read-modify-write started before a human resolution must neither
// resurrect the receipt nor overwrite a new request that reused its name.
func TestApply_PreservesNewerReconciliation(t *testing.T) {
	old := state.LostFloatingIP{Name: "same", ProjectID: "project", VMID: "vm", RequestedAt: time.Unix(123, 0)}
	answered := old
	answered.Answered = true
	gone := &state.File{}
	Apply(gone, []state.LostFloatingIP{old}, []state.LostFloatingIP{answered})
	if len(gone.LostFloatingIPs) != 0 {
		t.Fatal("stale update restored the resolved receipt")
	}
	newer := old
	newer.RequestedAt = time.Unix(456, 0)
	for _, after := range [][]state.LostFloatingIP{nil, {answered}} {
		disk := &state.File{LostFloatingIPs: []state.LostFloatingIP{newer}}
		Apply(disk, []state.LostFloatingIP{old}, after)
		if len(disk.LostFloatingIPs) != 1 || !sameMark(disk.LostFloatingIPs[0], newer) {
			t.Fatal("stale update changed the new request")
		}
	}
}

// Recovering an ID-less lost floating IP receipt in Release must require a
// strictly verified complete project list ({items, total} envelope across all
// pages). Incomplete/inconsistent pages, bare arrays, or ambiguous matches must
// keep the receipt and send 0 DELETEs.
func TestRelease_IDLessRecovery_StrictCompleteInventory(t *testing.T) {
	const (
		projID  = "11111111-1111-4111-8111-111111111111"
		fipID   = "00000021-1111-4111-8111-000000000021"
		fipID2  = "00000021-1111-4111-8111-000000000022"
		otherID = "00000021-1111-4111-8111-000000000099"
		attempt = "evo-fip-attempt-1"
	)

	matchRow := `{"id":"` + fipID + `","name":"fip-web-1","description":"` + attempt + `","ip_address":"203.0.113.10","state":"available"}`
	matchRow2 := `{"id":"` + fipID2 + `","name":"fip-web-1","description":"` + attempt + `","ip_address":"203.0.113.12","state":"available"}`
	matchRowNoID := `{"name":"fip-web-1","description":"` + attempt + `","ip_address":"203.0.113.13","state":"available"}`
	matchRowEmptyID := `{"id":"","name":"fip-web-1","description":"` + attempt + `","ip_address":"203.0.113.14","state":"available"}`
	matchRowBlankID := `{"id":"   ","name":"fip-web-1","description":"` + attempt + `","ip_address":"203.0.113.15","state":"available"}`
	otherRow := `{"id":"` + otherID + `","name":"other-fip","description":"other","ip_address":"203.0.113.99","state":"available"}`

	cases := []struct {
		name        string
		markAttempt string
		pages       []string
		lastStatus  int
		wantRelease bool
	}{
		{
			name:        "short page without total keeps receipt",
			markAttempt: attempt,
			pages:       []string{`{"items":[` + matchRow + `]}`},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "inconsistent total across pages keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRow + `],"total":3,"offset":0}`,
				`{"items":[` + otherRow + `],"total":2,"offset":1}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "incomplete page sequence (page 2 returns 404) keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRow + `],"total":2,"offset":0}`,
				`{"message":"not found"}`,
			},
			lastStatus:  http.StatusNotFound,
			wantRelease: false,
		},
		{
			name:        "incomplete page sequence (page 2 empty before total) keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRow + `],"total":2,"offset":0}`,
				`{"items":[],"total":2,"offset":1}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "ambiguous ID-less mark (two matching candidates in complete list) keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRow + `,` + matchRow2 + `],"total":2,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "two matching candidates with second missing ID keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRow + `,` + matchRowNoID + `],"total":2,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "two matching candidates with second empty ID keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRow + `,` + matchRowEmptyID + `],"total":2,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "two matching candidates with second whitespace ID keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRow + `,` + matchRowBlankID + `],"total":2,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "sole matching candidate with missing ID keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRowNoID + `],"total":1,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "sole matching candidate with empty ID keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRowEmptyID + `],"total":1,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "sole matching candidate with whitespace ID keeps receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + matchRowBlankID + `],"total":1,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "ambiguous ID-less mark without attempt token keeps receipt",
			markAttempt: "",
			pages: []string{
				`{"items":[` + matchRow + `],"total":1,"offset":0}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "bare JSON array rejected under strict complete inventory and keeps receipt",
			markAttempt: attempt,
			pages:       []string{`[` + matchRow + `]`},
			lastStatus:  http.StatusOK,
			wantRelease: false,
		},
		{
			name:        "complete multi-page list with unique confirmed match releases and closes receipt",
			markAttempt: attempt,
			pages: []string{
				`{"items":[` + otherRow + `],"total":2,"offset":0}`,
				`{"items":[` + matchRow + `],"total":2,"offset":1}`,
			},
			lastStatus:  http.StatusOK,
			wantRelease: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var mu sync.Mutex
			listCalls := 0
			deletedIDs := []string{}
			fipAlive := true

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
					mu.Lock()
					idx := listCalls
					listCalls++
					mu.Unlock()
					if idx >= len(tc.pages) {
						idx = len(tc.pages) - 1
					}
					if idx == len(tc.pages)-1 {
						w.WriteHeader(tc.lastStatus)
					}
					_, _ = io.WriteString(w, tc.pages[idx])
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					mu.Lock()
					alive := fipAlive
					mu.Unlock()
					if !alive {
						w.WriteHeader(http.StatusNotFound)
						_, _ = io.WriteString(w, `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`)
						return
					}
					_, _ = io.WriteString(w, matchRow)
				case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/floating-ips/"+fipID:
					mu.Lock()
					deletedIDs = append(deletedIDs, fipID)
					fipAlive = false
					mu.Unlock()
					w.WriteHeader(http.StatusNoContent)
				default:
					t.Errorf("unexpected HTTP request: %s %s", r.Method, r.URL.String())
					w.WriteHeader(http.StatusInternalServerError)
				}
			}))
			defer srv.Close()

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			adapter.SetToken("test-token")

			sf := &state.File{}
			Note(sf, state.LostFloatingIP{
				Name:      "fip-web-1",
				Attempt:   tc.markAttempt,
				ProjectID: projID,
				VMName:    "web",
				VMID:      "vm-1",
			})

			released, _, err := Release(context.Background(), adapter, sf, projID, "web", "vm-1", "")
			mu.Lock()
			gotDeletes := slices.Clone(deletedIDs)
			mu.Unlock()

			if tc.wantRelease {
				if err != nil || len(released) != 1 || released[0].ID != fipID {
					t.Fatalf("expected release of %s, got released=%+v err=%v", fipID, released, err)
				}
				if !slices.Equal(gotDeletes, []string{fipID}) {
					t.Fatalf("expected DELETE [%s], got %v", fipID, gotDeletes)
				}
				if len(sf.LostFloatingIPs) != 0 {
					t.Fatalf("expected receipt closed after confirmed release, left=%+v", sf.LostFloatingIPs)
				}
				return
			}

			if err == nil {
				t.Fatalf("expected error keeping receipt open, got nil (released=%+v)", released)
			}
			if len(released) != 0 {
				t.Fatalf("expected 0 released marks, got %+v", released)
			}
			if len(gotDeletes) != 0 {
				t.Fatalf("expected 0 DELETE requests on unverified/ambiguous list, got %v", gotDeletes)
			}
			if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].ID != "" {
				t.Fatalf("expected ID-less receipt preserved on disk, got %+v", sf.LostFloatingIPs)
			}
		})
	}
}

func TestStrictInventory_MissingOrBlankID_FailClosedAcrossFindSettleRelease(t *testing.T) {
	const (
		projID  = "11111111-1111-4111-8111-111111111111"
		fipID   = "00000021-1111-4111-8111-000000000021"
		attempt = "evo-fip-attempt-blank-id"
	)
	validRow := &provision.FloatingIP{ID: fipID, Name: "fip-web-1", Description: attempt, IPAddress: "203.0.113.10", State: "available"}
	emptyRow := &provision.FloatingIP{ID: "", Name: "fip-web-1", Description: attempt, IPAddress: "203.0.113.11", State: "available"}
	blankRow := &provision.FloatingIP{ID: "   ", Name: "fip-web-1", Description: attempt, IPAddress: "203.0.113.12", State: "available"}

	cases := []struct {
		name      string
		fips      []*provision.FloatingIP
		wantValid bool
	}{
		{name: "two candidates with second empty ID", fips: []*provision.FloatingIP{validRow, emptyRow}, wantValid: false},
		{name: "two candidates with second whitespace ID", fips: []*provision.FloatingIP{validRow, blankRow}, wantValid: false},
		{name: "sole candidate with empty ID", fips: []*provision.FloatingIP{emptyRow}, wantValid: false},
		{name: "sole candidate with whitespace ID", fips: []*provision.FloatingIP{blankRow}, wantValid: false},
		{name: "sole valid candidate control", fips: []*provision.FloatingIP{validRow}, wantValid: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &fakeCloud{fips: tc.fips}
			own := func(f provision.FloatingIP) bool { return f.Description == attempt && Free(f) }

			// 1. Find
			found := Find(context.Background(), c, projID, "fip-web-1", own)
			if tc.wantValid {
				if found == nil || found.ID != fipID {
					t.Fatalf("Find() = %+v, want %s", found, fipID)
				}
			} else if found != nil {
				t.Fatalf("Find() = %+v, want nil on incomplete inventory", found)
			}

			// 2. Settle (unanswered and answered)
			for _, answered := range []bool{false, true} {
				sf := &state.File{}
				Note(sf, state.LostFloatingIP{
					Name:      "fip-web-1",
					Attempt:   attempt,
					ProjectID: projID,
					VMName:    "web",
					VMID:      "vm-1",
					Answered:  answered,
				})
				got, err := Settle(context.Background(), c, sf, projID, "web", "vm-1", Free)
				if tc.wantValid {
					if err != nil || got == nil || got.ID != fipID || len(sf.LostFloatingIPs) != 0 {
						t.Fatalf("Settle(answered=%v) = (%+v, %v), left=%+v; want %s settled", answered, got, err, sf.LostFloatingIPs, fipID)
					}
					continue
				}
				if got != nil || err == nil {
					t.Fatalf("Settle(answered=%v) = (%+v, %v), want nil and error", answered, got, err)
				}
				if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].ID != "" {
					t.Fatalf("Settle(answered=%v) must keep ID-less mark intact, got %+v", answered, sf.LostFloatingIPs)
				}
			}

			// 3. Release
			c.deleted = nil
			sf := &state.File{}
			Note(sf, state.LostFloatingIP{
				Name:      "fip-web-1",
				Attempt:   attempt,
				ProjectID: projID,
				VMName:    "web",
				VMID:      "vm-1",
			})
			released, _, err := Release(context.Background(), c, sf, projID, "web", "vm-1", "")
			if tc.wantValid {
				if err != nil || len(released) != 1 || released[0].ID != fipID || !slices.Equal(c.deleted, []string{fipID}) || len(sf.LostFloatingIPs) != 0 {
					t.Fatalf("Release() control = released=%+v deleted=%v left=%+v err=%v", released, c.deleted, sf.LostFloatingIPs, err)
				}
				return
			}
			if err == nil || len(released) != 0 || len(c.deleted) != 0 {
				t.Fatalf("Release() = released=%+v deleted=%v err=%v; want 0 deletes, 0 released, non-nil err", released, c.deleted, err)
			}
			if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].ID != "" {
				t.Fatalf("Release() must preserve ID-less receipt, got %+v", sf.LostFloatingIPs)
			}
		})
	}
}

func TestCanonicalUUIDMatching_PreservesExactNonUUIDEquality(t *testing.T) {
	const (
		projLower = "11111111-abcd-4111-8111-11111111111f"
		projUpper = "11111111-ABCD-4111-8111-11111111111F"
		vmLower   = "00000019-abcd-4111-8111-00000000061e"
		vmUpper   = "00000019-ABCD-4111-8111-00000000061E"
		otherProj = "22222222-abcd-4111-8111-22222222222f"
	)

	t.Run("UUID VMID and ProjectID match case-insensitively", func(t *testing.T) {
		sf := &state.File{
			LostFloatingIPs: []state.LostFloatingIP{
				{Name: "fip-upper-mark", ProjectID: projUpper, VMID: vmUpper, VMName: "web"},
				{Name: "fip-other-proj", ProjectID: otherProj, VMID: vmUpper, VMName: "web"},
			},
		}
		got := Of(sf, projLower, "", vmLower)
		if len(got) != 1 || got[0].Name != "fip-upper-mark" {
			t.Fatalf("Of(lower query vs upper mark) = %+v, want [fip-upper-mark]", got)
		}
		sfLower := &state.File{
			LostFloatingIPs: []state.LostFloatingIP{
				{Name: "fip-lower-mark", ProjectID: projLower, VMID: vmLower, VMName: "web"},
			},
		}
		got2 := Of(sfLower, projUpper, "", vmUpper)
		if len(got2) != 1 || got2[0].Name != "fip-lower-mark" {
			t.Fatalf("Of(upper query vs lower mark) = %+v, want [fip-lower-mark]", got2)
		}
		Forget(sf, state.LostFloatingIP{Name: "fip-upper-mark", ProjectID: projLower, VMID: vmLower, VMName: "web"})
		if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].Name != "fip-other-proj" {
			t.Fatalf("Forget(lower key vs upper mark) left %+v, want only fip-other-proj", sf.LostFloatingIPs)
		}
	})

	t.Run("arbitrary non-UUID VMIDs remain strictly case-sensitive", func(t *testing.T) {
		sf := &state.File{
			LostFloatingIPs: []state.LostFloatingIP{
				{Name: "fip-nonuuid", ProjectID: "proj-A", VMID: "vm-Alpha", VMName: "web"},
			},
		}
		if got := Of(sf, "proj-A", "", "vm-alpha"); len(got) != 0 {
			t.Fatalf("Of matched non-UUID with different case: %+v", got)
		}
		if got := Of(sf, "proj-a", "", "vm-Alpha"); len(got) != 0 {
			t.Fatalf("Of matched non-UUID project with different case: %+v", got)
		}
		if got := Of(sf, "proj-A", "", "vm-Alpha"); len(got) != 1 || got[0].Name != "fip-nonuuid" {
			t.Fatalf("Of exact non-UUID = %+v, want [fip-nonuuid]", got)
		}
		Forget(sf, state.LostFloatingIP{Name: "fip-nonuuid", ProjectID: "proj-A", VMID: "vm-alpha", VMName: "web"})
		if len(sf.LostFloatingIPs) != 1 {
			t.Fatalf("Forget removed non-UUID mark with different case: %+v", sf.LostFloatingIPs)
		}
	})
}
