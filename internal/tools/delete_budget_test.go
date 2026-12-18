// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

const destroyBudgetVMID = "0000a1a1-0000-4000-8000-000000000001"

type destroyBudgetCloud struct {
	targetCloud
	listDelay   time.Duration
	deleteDelay time.Duration
	getDelay    time.Duration
	onDelete    func(ctx context.Context) error
	onGet       func(ctx context.Context) (*provision.VM, error)
	listGone    bool
	getCalls    int
	deleteCalls int
}

func (c *destroyBudgetCloud) ListVMsInProject(ctx context.Context, _ string) ([]*provision.VM, error) {
	if c.listDelay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.listDelay):
		}
	}
	if c.listGone {
		return nil, nil
	}
	return []*provision.VM{{ID: destroyBudgetVMID, Name: "web", Status: firstNonEmptyStr(c.vmStatus, "running")}}, nil
}

func (c *destroyBudgetCloud) DeleteVMInProject(ctx context.Context, _, _ string) error {
	c.deleteCalls++
	if err := httpretry.NoteWrite(ctx); err != nil {
		return err
	}
	if c.onDelete != nil {
		return c.onDelete(ctx)
	}
	if c.deleteDelay > 0 {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(c.deleteDelay):
		}
	}
	return c.deleteErr
}

func (c *destroyBudgetCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	// The delays and counters below model polling after DELETE.
	if c.deleteCalls == 0 {
		return c.targetCloud.GetVM(ctx, id)
	}
	c.getCalls++
	if c.onGet != nil {
		return c.onGet(ctx)
	}
	if c.getDelay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(c.getDelay):
		}
	}
	if c.vmGone {
		return nil, clierrors.New(clierrors.CodeVMNotFound, "gone", "")
	}
	return &provision.VM{ID: destroyBudgetVMID, Name: "web", Status: firstNonEmptyStr(c.vmStatus, "deleting")}, nil
}

func (c *destroyBudgetCloud) DeleteFloatingIP(ctx context.Context, id, _ string) error {
	if err := httpretry.NoteWrite(ctx); err != nil {
		return err
	}
	c.releasedFIP = id
	return nil
}

func destroyBudgetRegistry(t *testing.T, cloud provision.CloudAPI, budget time.Duration) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              destroyBudgetVMID,
		VMID:            destroyBudgetVMID,
		VMName:          "web",
		VMIP:            "203.0.113.5",
		FloatingIPID:    "fip-1",
		FloatingIPOwned: true,
		ProjectID:       "p",
		Status:          "running",
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: "p", KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			Timings: engine.Timings{
				FIPRetryInterval:    time.Millisecond,
				DestroyPollInterval: 5 * time.Second,
				DestroyPollTimeout:  2 * time.Minute,
			},
		}, nil
	})
	r.SetStateDir(dir)
	r.SetCallBudget(budget)
	return r, dir
}

func TestDestroy_SlowGetVMAfterAcceptedDeleteKeepsHeldReceipt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &destroyBudgetCloud{
			targetCloud: targetCloud{vmStatus: "running"},
			listDelay:   100 * time.Millisecond,
			deleteDelay: 100 * time.Millisecond,
			// Slow GetVM outlasts both WaitVMGone and the post-wait reserve.
			getDelay: MCPCallBudget,
		}
		r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
		t.Chdir(dir)

		start := time.Now()
		text, isErr := r.handlers["destroy"](t.Context(), map[string]any{"name": "web", "confirmed": true})
		if time.Now().After(start.Add(MCPCallBudget)) {
			t.Fatalf("reply took %s, call budget %s", time.Since(start), MCPCallBudget)
		}
		ans := parseAnswer(t, text)
		if isErr || ans["status"] != "deleting" || ans["vm_id"] != destroyBudgetVMID {
			t.Fatalf("want deleting without error, got isErr=%v answer=%s", isErr, text)
		}
		nextArgs, _ := ans["next_args"].(map[string]any)
		if ans["next_tool"] != "destroy" || nextArgs["vm_id"] != destroyBudgetVMID || nextArgs["confirmed"] != true {
			t.Fatalf("unexpected continuation: %s", text)
		}

		pending := intent.Pending(intent.Dir(dir))
		if len(pending) != 1 {
			t.Fatalf("want 1 held receipt, got %+v", pending)
		}
		if !pending[0].Held || pending[0].Ended || pending[0].Name != "" || pending[0].Target != "vm_id="+destroyBudgetVMID {
			t.Fatalf("corrupted receipt after slow GetVM: %+v", pending[0])
		}
		notes := r.PendingNotes(dir)
		if len(notes) != 1 || !strings.Contains(notes[0], "the operation was still going") || strings.Contains(notes[0], "the outcome is unknown") {
			t.Fatalf("unexpected pending note: %v", notes)
		}

		// Following next_args once the VM is gone settles and closes the held receipt.
		cloud.getDelay = 0
		cloud.listDelay = 0
		cloud.listGone = true
		cloud.vmGone = true
		text2, isErr2 := r.handlers["destroy"](t.Context(), nextArgs)
		ans2 := parseAnswer(t, text2)
		if isErr2 || (ans2["status"] != "ok" && ans2["status"] != "already_deleted") {
			t.Fatalf("follow-up destroy failed: isErr=%v answer=%s", isErr2, text2)
		}
		if left := intent.Pending(intent.Dir(dir)); len(left) != 0 {
			t.Fatalf("held receipt remained open after successful next_args: %+v", left)
		}
	})
}

func TestDestroy_VMIdentityOnLastReadAfterDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &destroyBudgetCloud{}
		cloud.onGet = func(ctx context.Context) (*provision.VM, error) {
			if cloud.getCalls == 1 {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return &provision.VM{Status: "deleted"}, nil
		}
		r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
		t.Chdir(dir)
		text, isErr := r.handlers["destroy"](t.Context(), map[string]any{"vm_id": destroyBudgetVMID, "confirmed": true})
		ans := parseAnswer(t, text)
		if !isErr || ans["reason"] != clierrors.CodeAPIError || ans["status"] != "partial" ||
			ans["cleanup_pending"] != true || ans["vm_status"] != nil || ans["floating_ip_id"] != "fip-1" {
			t.Errorf("want identity error with pending cleanup, got %s", text)
		}
		if cloud.deleteCalls != 1 || cloud.getCalls != 2 || cloud.releasedFIP != "" {
			t.Errorf("delete calls=%d, polls=%d, released=%q", cloud.deleteCalls, cloud.getCalls, cloud.releasedFIP)
		}
	})
}

func TestDestroy_ReportsLastObservedVMStatusWhenLaterReadsTimeOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &destroyBudgetCloud{targetCloud: targetCloud{vmStatus: "running"}}
		cloud.onGet = func(ctx context.Context) (*provision.VM, error) {
			if cloud.getCalls == 1 {
				return &provision.VM{ID: destroyBudgetVMID, Status: "stopping"}, nil
			}
			<-ctx.Done()
			return nil, ctx.Err()
		}
		r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
		t.Chdir(dir)
		text, isErr := r.handlers["destroy"](t.Context(), map[string]any{"name": "web", "confirmed": true})
		ans := parseAnswer(t, text)
		if isErr || ans["status"] != "deleting" || ans["vm_status"] != "stopping" {
			t.Fatalf("want the last state observed after DELETE, got %s", text)
		}
		if cloud.getCalls != 2 {
			t.Errorf("want one successful poll and one timed out poll, got %d calls", cloud.getCalls)
		}
	})
}

func TestDestroy_UnknownVMStatusIsMarkedUntrusted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &destroyBudgetCloud{
			onGet: func(context.Context) (*provision.VM, error) {
				return &provision.VM{ID: destroyBudgetVMID, Status: "stopping\ncustom-state-text-999"}, nil
			},
		}
		r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
		t.Chdir(dir)
		text, isErr := r.handlers["destroy"](t.Context(), map[string]any{"name": "web", "confirmed": true})
		ans := parseAnswer(t, text)
		if isErr || ans["status"] != "deleting" || ans["vm_status"] != "unknown" {
			t.Fatalf("want deleting with unknown vm_status, got %s", text)
		}
		if !slices.Contains(stringList(ans["_untrusted"]), "vm_status") {
			t.Errorf("vm_status missing from _untrusted: %s", text)
		}
	})
}

func TestDestroy_AcceptedDeleteAtBudgetBoundaryReturnsDeleting(t *testing.T) {
	for _, selector := range []struct {
		name string
		args map[string]any
	}{
		{"by name", map[string]any{"name": "web", "confirmed": true}},
		{"by vm_id", map[string]any{"vm_id": destroyBudgetVMID, "confirmed": true}},
	} {
		t.Run(selector.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cloud := &destroyBudgetCloud{
					targetCloud: targetCloud{vmStatus: "running"},
					onDelete: func(ctx context.Context) error {
						// Accepted DELETE finishes right when the MCP delete budget expires.
						<-ctx.Done()
						return nil
					},
					onGet: func(ctx context.Context) (*provision.VM, error) {
						return nil, ctx.Err()
					},
				}
				r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
				t.Chdir(dir)

				start := time.Now()
				text, isErr := r.handlers["destroy"](t.Context(), selector.args)
				if time.Now().After(start.Add(MCPCallBudget)) {
					t.Fatalf("reply took %s, call budget %s", time.Since(start), MCPCallBudget)
				}
				ans := parseAnswer(t, text)
				if isErr || ans["status"] != "deleting" || ans["vm_status"] != "deleting" || ans["vm_id"] != destroyBudgetVMID {
					t.Fatalf("want deleting without error at budget boundary, got isErr=%v answer=%s", isErr, text)
				}
				nextArgs, _ := ans["next_args"].(map[string]any)
				if ans["next_tool"] != "destroy" || nextArgs["vm_id"] != destroyBudgetVMID || nextArgs["confirmed"] != true {
					t.Fatalf("missing continuation at budget boundary: %s", text)
				}
				if cloud.getCalls != 0 {
					t.Errorf("expected no GetVM call after budget expired, got %d", cloud.getCalls)
				}

				pending := intent.Pending(intent.Dir(dir))
				if len(pending) != 1 || !pending[0].Held || pending[0].Ended || pending[0].Target != "vm_id="+destroyBudgetVMID {
					t.Fatalf("want 1 held receipt for vm_id, got %+v", pending)
				}

				// Follow-up using next_args closes the receipt cleanly.
				cloud.onDelete = nil
				cloud.onGet = nil
				cloud.listGone = true
				cloud.vmGone = true
				text2, isErr2 := r.handlers["destroy"](t.Context(), nextArgs)
				if isErr2 {
					t.Fatalf("follow-up destroy failed: %s", text2)
				}
				if left := intent.Pending(intent.Dir(dir)); len(left) != 0 {
					t.Fatalf("receipt left open after follow-up: %+v", left)
				}
			})
		})
	}

	t.Run("caller cancel stays unconfirmed partial", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			cloud := &destroyBudgetCloud{
				targetCloud: targetCloud{vmStatus: "running"},
				onDelete: func(context.Context) error {
					cancel()
					return nil
				},
			}
			r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
			t.Chdir(dir)

			text, isErr := r.handlers["destroy"](ctx, map[string]any{"vm_id": destroyBudgetVMID, "confirmed": true})
			ans := parseAnswer(t, text)
			if !isErr || ans["status"] != "partial" {
				t.Fatalf("caller cancel should stay partial error, got isErr=%v answer=%s", isErr, text)
			}
			pending := intent.Pending(intent.Dir(dir))
			if len(pending) != 1 || pending[0].Held || !pending[0].Ended {
				t.Fatalf("caller cancel should keep ended unknown receipt, got %+v", pending)
			}
		})
	})
}

func TestDeleteIntent_DeadlineAfterCloudAnswerDoesNotCorruptReceipt(t *testing.T) {
	t.Run("beginIntent closes definite outcomes after internal delete deadline", func(t *testing.T) {
		cases := []struct {
			name   string
			answer string
			isErr  bool
		}{
			{"deleted", `{"status":"deleted","name":"web"}`, false},
			{"deleting with read next_tool", `{"status":"deleting","name":"web","operation_id":"op-1","next_tool":"ca_get","next_args":{"name":"web"}}`, false},
			{"definite 4xx refusal", errAnswer(&provision.StatusError{Status: 409, Body: "in use"}, nil), true},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := ownerRegistry(t, &ownerFake{}, false, ownProject)
					eng, _ := r.newEngine(nil)
					dir := intent.Dir(eng.StateDir)
					r.SetCallBudget(10 * time.Second)
					tl, _ := r.Lookup("ca_delete")
					h := r.budgeted("ca_delete", r.intended(tl, func(ctx context.Context, _ map[string]any) (string, bool) {
						if err := httpretry.NoteWrite(ctx); err != nil {
							t.Fatalf("NoteWrite: %v", err)
						}
						// Cross the internal delete deadline after the cloud answered.
						<-ctx.Done()
						return tc.answer, tc.isErr
					}))

					h(t.Context(), map[string]any{"name": "web", "confirmed": true})
					if left := intent.Pending(dir); len(left) != 0 {
						t.Fatalf("definite answer after internal delete deadline left unknown receipt: %+v", left)
					}
				})
			})
		}
	})

	t.Run("beginIntent keeps unknown outcome when internal delete deadline cuts write", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(eng.StateDir)
			r.SetCallBudget(10 * time.Second)
			tl, _ := r.Lookup("ca_delete")
			h := r.budgeted("ca_delete", r.intended(tl, func(ctx context.Context, _ map[string]any) (string, bool) {
				if err := httpretry.NoteWrite(ctx); err != nil {
					t.Fatalf("NoteWrite: %v", err)
				}
				<-ctx.Done()
				return errResult(ctx.Err()), true
			}))

			h(t.Context(), map[string]any{"name": "web", "confirmed": true})
			left := intent.Pending(dir)
			if len(left) != 1 || !left[0].Sent || !left[0].Ended || left[0].Held {
				t.Fatalf("want ended sent receipt for unanswered write, got %+v", left)
			}
		})
	})

	t.Run("beginIntent still keeps receipt on real caller cancel or external deadline", func(t *testing.T) {
		for _, mode := range []string{"caller cancel", "caller external deadline", "caller cancel after delete deadline"} {
			t.Run(mode, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := ownerRegistry(t, &ownerFake{}, false, ownProject)
					eng, _ := r.newEngine(nil)
					dir := intent.Dir(eng.StateDir)
					r.SetCallBudget(10 * time.Second)
					tl, _ := r.Lookup("ca_delete")

					ctx := t.Context()
					var cancel context.CancelFunc
					switch mode {
					case "caller cancel":
						ctx, cancel = context.WithCancel(ctx)
					case "caller external deadline":
						ctx, cancel = context.WithTimeout(ctx, 2*time.Second)
					case "caller cancel after delete deadline":
						ctx, cancel = context.WithCancel(ctx)
					}
					defer cancel()

					h := r.budgeted("ca_delete", r.intended(tl, func(ctx context.Context, _ map[string]any) (string, bool) {
						if err := httpretry.NoteWrite(ctx); err != nil {
							t.Fatalf("NoteWrite: %v", err)
						}
						switch mode {
						case "caller cancel":
							cancel()
						case "caller external deadline":
							<-ctx.Done()
						case "caller cancel after delete deadline":
							<-ctx.Done()
							cancel()
						}
						return `{"status":"deleted","name":"web"}`, false
					}))

					h(ctx, map[string]any{"name": "web", "confirmed": true})
					left := intent.Pending(dir)
					if len(left) != 1 || !left[0].Sent || !left[0].Ended {
						t.Fatalf("%s: want ended sent receipt, got %+v", mode, left)
					}
				})
			})
		}
	})

	t.Run("cutSendOf distinguishes internal delete deadline from caller cancel", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			answer      string
			isErr       bool
			cancelOuter bool
			wantCut     bool
			wantClosed  bool
		}{
			{
				name:   "definite still-deleting after internal delete deadline",
				answer: `{"status":"deleting","vm_id":"` + destroyBudgetVMID + `","next_tool":"destroy","next_args":{"vm_id":"` + destroyBudgetVMID + `","confirmed":true}}`,
			},
			{
				name:       "definite ok after internal delete deadline closes held receipt",
				answer:     `{"status":"ok","deleted_vm":"` + destroyBudgetVMID + `"}`,
				wantClosed: true,
			},
			{
				name:    "unknown outcome after internal delete deadline marks CutSend",
				answer:  `{"status":"error","reason":"API_UNREACHABLE"}`,
				isErr:   true,
				wantCut: true,
			},
			{
				name:        "real caller cancel marks CutSend",
				answer:      `{"status":"deleting","vm_id":"` + destroyBudgetVMID + `","next_tool":"destroy","next_args":{"vm_id":"` + destroyBudgetVMID + `","confirmed":true}}`,
				cancelOuter: true,
				wantCut:     true,
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := ownerRegistry(t, &ownerFake{}, false, ownProject)
					eng, _ := r.newEngine(nil)
					dir := intent.Dir(eng.StateDir)
					r.SetCallBudget(10 * time.Second)
					tl, _ := r.Lookup("destroy")

					// Seed a held destroy receipt on destroyBudgetVMID.
					first := r.budgeted("destroy", r.intended(tl, func(ctx context.Context, _ map[string]any) (string, bool) {
						return `{"status":"deleting","vm_id":"` + destroyBudgetVMID + `","next_tool":"destroy","next_args":{"vm_id":"` + destroyBudgetVMID + `","confirmed":true}}`, false
					}))
					first(t.Context(), map[string]any{"vm_id": destroyBudgetVMID, "confirmed": true})
					if held := intent.Pending(dir); len(held) != 1 || !held[0].Held || !held[0].CutSend.IsZero() {
						t.Fatalf("seed held receipt failed: %+v", held)
					}

					ctx, cancel := context.WithCancel(t.Context())
					defer cancel()
					cont := r.budgeted("destroy", r.intended(tl, func(ctx context.Context, _ map[string]any) (string, bool) {
						if err := httpretry.NoteWrite(ctx); err != nil {
							t.Fatalf("NoteWrite: %v", err)
						}
						<-ctx.Done()
						if tc.cancelOuter {
							cancel()
						}
						return tc.answer, tc.isErr
					}))
					cont(ctx, map[string]any{"vm_id": destroyBudgetVMID, "confirmed": true})

					left := intent.Pending(dir)
					if tc.wantClosed {
						if len(left) != 0 {
							t.Fatalf("expected held receipt closed, got %+v", left)
						}
						return
					}
					if len(left) != 1 || !left[0].Held {
						t.Fatalf("expected 1 held receipt, got %+v", left)
					}
					if gotCut := !left[0].CutSend.IsZero(); gotCut != tc.wantCut {
						t.Fatalf("CutSend set=%v, want %v: %+v", gotCut, tc.wantCut, left[0])
					}
				})
			})
		}
	})
}

func TestDeleteGate_DeadlineGuards(t *testing.T) {
	t.Run("stops before Execute when delete deadline expires during plan", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			r := ownerRegistry(t, &ownerFake{}, false, ownProject)
			eng, _ := r.newEngine(nil)
			dir := intent.Dir(eng.StateDir)
			r.SetCallBudget(10 * time.Second)
			tl, _ := r.Lookup("ca_delete")

			executed := false
			h := r.budgeted("ca_delete", r.intended(tl, r.gated("ca_delete", func(ctx context.Context, _ map[string]any) (*Plan, error) {
				<-ctx.Done()
				return &Plan{
					Execute: func(context.Context) (string, bool) {
						executed = true
						return `{"status":"deleted"}`, false
					},
				}, nil
			})))

			text, isErr := h(t.Context(), map[string]any{"name": "web", "confirmed": true})
			ans := parseAnswer(t, text)
			if executed {
				t.Fatal("Execute ran after the delete call budget expired during plan")
			}
			if !isErr || ans["reason"] != clierrors.CodeAPIUnreachable {
				t.Fatalf("want API_UNREACHABLE error, got isErr=%v answer=%s", isErr, text)
			}
			if left := intent.Pending(dir); len(left) != 0 {
				t.Fatalf("unsent timed-out call left receipt: %+v", left)
			}
		})
	})

	t.Run("rewrites ca_delete deadline answer only when a write was sent", func(t *testing.T) {
		for _, tc := range []struct {
			name        string
			sent        bool
			execErr     error
			wantNext    bool
			wantPending int
		}{
			{"unsent deadline error keeps raw error", false, context.DeadlineExceeded, false, 0},
			{"sent deadline error adds ca_get next step", true, context.DeadlineExceeded, true, 1},
			{"sent canceled error under delete deadline adds ca_get next step", true, context.Canceled, true, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				synctest.Test(t, func(t *testing.T) {
					r := ownerRegistry(t, &ownerFake{}, false, ownProject)
					eng, _ := r.newEngine(nil)
					dir := intent.Dir(eng.StateDir)
					r.SetCallBudget(10 * time.Second)
					tl, _ := r.Lookup("ca_delete")

					h := r.budgeted("ca_delete", r.intended(tl, r.gated("ca_delete", func(context.Context, map[string]any) (*Plan, error) {
						return &Plan{
							Execute: func(ctx context.Context) (string, bool) {
								if tc.sent {
									if err := httpretry.NoteWrite(ctx); err != nil {
										t.Fatalf("NoteWrite: %v", err)
									}
								}
								<-ctx.Done()
								return errResult(tc.execErr), true
							},
						}, nil
					})))

					text, isErr := h(t.Context(), map[string]any{"name": "web", "confirmed": true})
					ans := parseAnswer(t, text)
					if !isErr || ans["reason"] != clierrors.CodeAPIUnreachable {
						t.Fatalf("want API_UNREACHABLE error, got isErr=%v answer=%s", isErr, text)
					}
					if tc.wantNext {
						nextArgs, _ := ans["next_args"].(map[string]any)
						if ans["next_tool"] != "ca_get" || nextArgs["name"] != "web" || ans["name"] != "web" {
							t.Fatalf("missing ca_get continuation: %s", text)
						}
					} else {
						if ans["next_tool"] != nil || ans["next_args"] != nil {
							t.Fatalf("unsent error must not add ca_get continuation: %s", text)
						}
						if msg, _ := ans["error"].(string); strings.Contains(msg, "before its outcome was known") {
							t.Fatalf("unsent error must not claim unknown delete outcome: %s", text)
						}
					}
					if left := intent.Pending(dir); len(left) != tc.wantPending {
						t.Fatalf("pending receipts = %d, want %d: %+v", len(left), tc.wantPending, left)
					}
				})
			})
		}
	})

	t.Run("deleteDeadlineAnswer handles ReasonInterrupted and guards", func(t *testing.T) {
		args := map[string]any{"name": "web"}
		interrupted := errResult(context.Canceled)
		got := parseAnswer(t, deleteDeadlineAnswer("ca_delete", args, interrupted))
		nextArgs, _ := got["next_args"].(map[string]any)
		if got["reason"] != clierrors.CodeAPIUnreachable || got["next_tool"] != "ca_get" || nextArgs["name"] != "web" {
			t.Fatalf("ReasonInterrupted was not rewritten to ca_get continuation: %v", got)
		}

		// Non-ca_delete tools, acknowledged operations, and platform refusals stay untouched.
		if unchanged := deleteDeadlineAnswer("disk_delete", args, interrupted); unchanged != interrupted {
			t.Errorf("non-ca_delete answer changed: %s", unchanged)
		}
		withOp := errAnswer(context.Canceled, map[string]any{"operation_id": "op-1"})
		if unchanged := deleteDeadlineAnswer("ca_delete", args, withOp); unchanged != withOp {
			t.Errorf("error with operation_id changed: %s", unchanged)
		}
		refusal := errResult(clierrors.New(clierrors.CodeAPIError, "refused", ""))
		if unchanged := deleteDeadlineAnswer("ca_delete", args, refusal); unchanged != refusal {
			t.Errorf("API_ERROR refusal changed: %s", unchanged)
		}
	})
}

func TestDeleteBudget_RegistryAndOpWaitBoundaries(t *testing.T) {
	t.Run("beforeReply budgetLeft callBound callEndCtx and nested deletes", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			if got := beforeReply(45 * time.Second); got != 43*time.Second {
				t.Errorf("beforeReply(45s) = %s, want 43s", got)
			}
			if got := beforeReply(10 * time.Second); got != 9*time.Second {
				t.Errorf("beforeReply(10s) = %s, want 9s", got)
			}
			if got := beforeReply(0); got != 0 {
				t.Errorf("beforeReply(0) = %s, want 0", got)
			}

			// Unbounded context (CLI).
			if left, ok := budgetLeft(t.Context()); ok || left != 0 {
				t.Errorf("unbounded budgetLeft = (%s, %v), want (0, false)", left, ok)
			}
			if bound, capped := callBound(t.Context(), 10*time.Second); capped || bound != 10*time.Second {
				t.Errorf("unbounded callBound = (%s, %v), want (10s, false)", bound, capped)
			}
			endCtx, endCancel := callEndCtx(t.Context())
			defer endCancel()
			if _, ok := endCtx.Deadline(); ok {
				t.Errorf("unbounded callEndCtx unexpectedly set a deadline")
			}

			r := New(nil)
			r.SetCallBudget(MCPCallBudget)

			// Delete tool: hard deadline at until, budgetLeft applies beforeReply once,
			// callBound does not apply beforeReply a second time, callEndCtx keeps raw until.
			start := time.Now()
			r.budgeted("ca_delete", func(ctx context.Context, _ map[string]any) (string, bool) {
				if !hasDeleteDeadline(ctx) {
					t.Fatal("delete tool missing deleteDeadlineKey")
				}
				dl, ok := ctx.Deadline()
				if !ok || !dl.Equal(start.Add(MCPCallBudget)) {
					t.Fatalf("delete deadline = (%v, %v), want %v", dl, ok, start.Add(MCPCallBudget))
				}
				if left, capped := budgetLeft(ctx); !capped || left != 43*time.Second {
					t.Errorf("delete budgetLeft = (%s, %v), want (43s, true)", left, capped)
				}
				if bound, capped := callBound(ctx, 60*time.Second); !capped || bound != 43*time.Second {
					t.Errorf("delete callBound(60s) = (%s, %v), want (43s, true)", bound, capped)
				}
				if bound, capped := callBound(ctx, 10*time.Second); capped || bound != 10*time.Second {
					t.Errorf("delete callBound(10s) = (%s, %v), want (10s, false)", bound, capped)
				}
				eCtx, cancel := callEndCtx(ctx)
				defer cancel()
				if edl, ok := eCtx.Deadline(); !ok || !edl.Equal(start.Add(MCPCallBudget)) {
					t.Errorf("delete callEndCtx deadline = (%v, %v), want %v", edl, ok, start.Add(MCPCallBudget))
				}

				// Nested delete inherits the same absolute deadline, not a fresh budget.
				time.Sleep(10 * time.Second)
				r.budgeted("disk_delete", func(inner context.Context, _ map[string]any) (string, bool) {
					idl, ok := inner.Deadline()
					if !ok || !idl.Equal(start.Add(MCPCallBudget)) {
						t.Errorf("nested delete deadline = (%v, %v), want %v", idl, ok, start.Add(MCPCallBudget))
					}
					if callerErr(inner) != nil {
						t.Errorf("nested callerErr = %v, want nil", callerErr(inner))
					}
					return `{"status":"ok"}`, false
				})(ctx, nil)
				return `{"status":"ok"}`, false
			})(t.Context(), nil)

			// Non-delete tool: no hard deadline on ctx, budgetLeft returns full remaining time,
			// callBound applies beforeReply once.
			start2 := time.Now()
			r.budgeted("vm_get", func(ctx context.Context, _ map[string]any) (string, bool) {
				if hasDeleteDeadline(ctx) {
					t.Fatal("non-delete tool should not carry deleteDeadlineKey")
				}
				if _, ok := ctx.Deadline(); ok {
					t.Fatal("non-delete tool should not have a hard context deadline")
				}
				if left, capped := budgetLeft(ctx); !capped || left != 45*time.Second {
					t.Errorf("non-delete budgetLeft = (%s, %v), want (45s, true)", left, capped)
				}
				if bound, capped := callBound(ctx, 60*time.Second); !capped || bound != 43*time.Second {
					t.Errorf("non-delete callBound(60s) = (%s, %v), want (43s, true)", bound, capped)
				}
				eCtx, cancel := callEndCtx(ctx)
				defer cancel()
				if edl, ok := eCtx.Deadline(); !ok || !edl.Equal(start2.Add(MCPCallBudget)) {
					t.Errorf("non-delete callEndCtx deadline = (%v, %v), want %v", edl, ok, start2.Add(MCPCallBudget))
				}
				return `{"status":"ok"}`, false
			})(t.Context(), nil)
		})
	})

	t.Run("waitForOpJSON handles errDeleteDeadline vs caller cancel and transport errors", func(t *testing.T) {
		t.Run("first read canceled under delete deadline converts to DeadlineExceeded", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := New(nil)
				r.SetCallBudget(10 * time.Second)
				r.budgeted("ca_delete", func(ctx context.Context, _ map[string]any) (string, bool) {
					// Advance past the delete deadline so ctx has Cause == errDeleteDeadline.
					<-ctx.Done()
					m, err := waitForOpJSON(ctx, 45, func(pollCtx context.Context) (map[string]any, error) {
						<-pollCtx.Done()
						return nil, context.Canceled
					})
					if m != nil || !errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
						t.Fatalf("got (%v, %v), want (nil, DeadlineExceeded)", m, err)
					}
					return `{"status":"ok"}`, false
				})(t.Context(), nil)
			})
		})

		t.Run("first read canceled without delete deadline preserves Canceled", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := New(nil)
				r.SetCallBudget(10 * time.Second)
				r.budgeted("k8s_operation", func(ctx context.Context, _ map[string]any) (string, bool) {
					m, err := waitForOpJSON(ctx, 45, func(pollCtx context.Context) (map[string]any, error) {
						<-pollCtx.Done()
						return nil, context.Canceled
					})
					if m != nil || !errors.Is(err, context.Canceled) {
						t.Fatalf("non-delete poll got (%v, %v), want (nil, Canceled)", m, err)
					}
					return `{"status":"ok"}`, false
				})(t.Context(), nil)
			})
		})

		t.Run("first read non-canceled error under delete deadline is preserved", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := New(nil)
				r.SetCallBudget(10 * time.Second)
				boom := errors.New("upstream 502")
				r.budgeted("ca_delete", func(ctx context.Context, _ map[string]any) (string, bool) {
					<-ctx.Done()
					m, err := waitForOpJSON(ctx, 45, func(context.Context) (map[string]any, error) {
						return nil, boom
					})
					if m != nil || !errors.Is(err, boom) {
						t.Fatalf("got (%v, %v), want (nil, boom)", m, err)
					}
					return `{"status":"ok"}`, false
				})(t.Context(), nil)
			})
		})

		t.Run("second read and sleep cut by errDeleteDeadline return still_running", func(t *testing.T) {
			for _, cutOn := range []string{"second read", "sleep"} {
				t.Run(cutOn, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						r := New(nil)
						r.SetCallBudget(5 * time.Second)
						r.budgeted("ca_delete", func(ctx context.Context, _ map[string]any) (string, bool) {
							calls := 0
							m, err := waitForOpJSON(ctx, 45, func(pollCtx context.Context) (map[string]any, error) {
								calls++
								if calls == 1 {
									if cutOn == "sleep" {
										time.Sleep(4 * time.Second)
									}
									return map[string]any{"done": false, "status": "RUNNING"}, nil
								}
								<-ctx.Done()
								return nil, context.Canceled
							})
							if err != nil || m["still_running"] != true {
								t.Fatalf("%s: got (%v, %v), want still_running without error", cutOn, m, err)
							}
							return `{"status":"ok"}`, false
						})(t.Context(), nil)
					})
				})
			}
		})

		t.Run("real caller cancel after errDeleteDeadline is not masked", func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := New(nil)
				r.SetCallBudget(5 * time.Second)
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				r.budgeted("ca_delete", func(ctx context.Context, _ map[string]any) (string, bool) {
					<-ctx.Done()
					cancel()
					m, err := waitForOpJSON(ctx, 45, func(context.Context) (map[string]any, error) {
						return nil, context.Canceled
					})
					if m != nil || !errors.Is(err, context.Canceled) {
						t.Fatalf("got (%v, %v), want (nil, Canceled)", m, err)
					}
					return `{"status":"ok"}`, false
				})(ctx, nil)
			})
		})
	})

	t.Run("withCallerDeadlineMessage ignores non-error and non-deadline contexts", func(t *testing.T) {
		original := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(original) })
		i18n.SetLang(i18n.RU)

		bare := errResult(context.DeadlineExceeded)
		expired, cancelExpired := context.WithDeadline(t.Context(), time.Time{})
		defer cancelExpired()
		canceled, cancelCtx := context.WithCancel(t.Context())
		cancelCtx()

		if got, failed := withCallerDeadlineMessage(func(context.Context, map[string]any) (string, bool) {
			return bare, false
		})(expired, nil); got != bare || failed {
			t.Errorf("non-error answer changed: (%s, %v)", got, failed)
		}
		if got, failed := withCallerDeadlineMessage(func(context.Context, map[string]any) (string, bool) {
			return bare, true
		})(canceled, nil); got != bare || !failed {
			t.Errorf("canceled context answer changed: (%s, %v)", got, failed)
		}
		if got, failed := withCallerDeadlineMessage(func(context.Context, map[string]any) (string, bool) {
			return bare, true
		})(t.Context(), nil); got != bare || !failed {
			t.Errorf("live context answer changed: (%s, %v)", got, failed)
		}
	})
}

func TestDestroy_StoppingResumesOnlyAnEarlierDelete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := &destroyBudgetCloud{targetCloud: targetCloud{vmStatus: "stopping"}}
		r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
		t.Chdir(dir)
		args := map[string]any{"vm_id": destroyBudgetVMID, "confirmed": true}
		for step := 1; step <= 2; step++ {
			reads := cloud.getCalls
			text, isErr := r.handlers["destroy"](t.Context(), args)
			ans := parseAnswer(t, text)
			if isErr || ans["status"] != "deleting" || ans["vm_status"] != "stopping" ||
				!slices.Contains(stringList(ans["_untrusted"]), "vm_status") || ans["next_tool"] != "destroy" {
				t.Fatalf("step %d: %s", step, text)
			}
			if cloud.deleteCalls != 1 || cloud.releasedFIP != "" || cloud.getCalls <= reads {
				t.Fatalf("step %d: deletes=%d, new reads=%d, released=%q", step, cloud.deleteCalls, cloud.getCalls-reads, cloud.releasedFIP)
			}
			if pending := intent.Pending(intent.Dir(dir)); len(pending) != 1 || !pending[0].Held {
				t.Fatalf("step %d: held receipts = %+v", step, pending)
			}
			args, _ = ans["next_args"].(map[string]any)
		}

		cloud.vmGone, cloud.listGone = true, true
		text, isErr := r.handlers["destroy"](t.Context(), args)
		if isErr || cloud.deleteCalls != 1 || cloud.releasedFIP != "fip-1" || len(intent.Pending(intent.Dir(dir))) != 0 {
			t.Fatalf("cleanup: deletes=%d, released=%q, %s", cloud.deleteCalls, cloud.releasedFIP, text)
		}
	})
}

func TestDestroy_PollRefusalAfterAcceptedDelete(t *testing.T) {
	for _, status := range []int{400, 503} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				cloud := &destroyBudgetCloud{}
				cloud.onGet = func(context.Context) (*provision.VM, error) {
					if cloud.getCalls == 1 {
						return nil, clierrors.Wrap(clierrors.CodeAPIError, http.StatusText(status), "", &provision.StatusError{Status: status})
					}
					cloud.listGone = true
					return nil, clierrors.New(clierrors.CodeVMNotFound, "gone", "")
				}
				r, dir := destroyBudgetRegistry(t, cloud, MCPCallBudget)
				t.Chdir(dir)
				text, isErr := r.handlers["destroy"](t.Context(), map[string]any{"vm_id": destroyBudgetVMID, "confirmed": true})
				ans := parseAnswer(t, text)
				if cloud.deleteCalls != 1 {
					t.Errorf("deletes=%d, want 1", cloud.deleteCalls)
				}
				if status == http.StatusBadRequest {
					if !isErr || ans["status"] != "partial" || ans["cleanup_pending"] != true ||
						ans["reason"] != clierrors.CodeAPIError || cloud.getCalls != 1 || cloud.releasedFIP != "" ||
						len(intent.Pending(intent.Dir(dir))) != 1 {
						t.Fatalf("terminal poll error: reads=%d released=%q, %s", cloud.getCalls, cloud.releasedFIP, text)
					}
				} else if isErr || ans["status"] != "ok" || cloud.getCalls != 2 || cloud.releasedFIP != "fip-1" {
					t.Fatalf("transient poll error: reads=%d released=%q, %s", cloud.getCalls, cloud.releasedFIP, text)
				}
			})
		})
	}
}
