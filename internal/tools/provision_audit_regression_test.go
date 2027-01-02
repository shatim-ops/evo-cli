// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type flipListProvisionCloud struct {
	*provisionReceiptCloud
	mu            sync.Mutex
	listFn        func(call int, projectID string) ([]*provision.VM, error)
	listCalls     int
	getFn         func(call int, id string) (*provision.VM, error)
	getCalls      int
	createHook    func(ctx context.Context, req provision.CreateVMRequest, seq int) (*provision.VM, error)
	createHookSeq int
}

func newFlipListProvisionCloud() *flipListProvisionCloud {
	return &flipListProvisionCloud{provisionReceiptCloud: newProvisionReceiptCloud()}
}

func (c *flipListProvisionCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	c.mu.Lock()
	c.listCalls++
	call := c.listCalls
	fn := c.listFn
	c.mu.Unlock()
	if fn != nil {
		return fn(call, projectID)
	}
	return c.provisionReceiptCloud.ListVMsInProject(ctx, projectID)
}

func (c *flipListProvisionCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	c.getCalls++
	call := c.getCalls
	fn := c.getFn
	c.mu.Unlock()
	if fn != nil {
		return fn(call, id)
	}
	return c.provisionReceiptCloud.GetVM(ctx, id)
}

func (c *flipListProvisionCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	fn := c.createHook
	c.mu.Unlock()
	if fn != nil {
		if err := httpretry.NoteWrite(ctx); err != nil {
			return nil, err
		}
		c.mu.Lock()
		c.createHookSeq++
		seq := c.createHookSeq
		c.mu.Unlock()
		c.provisionReceiptCloud.mu.Lock()
		c.provisionReceiptCloud.createCount++
		c.provisionReceiptCloud.mu.Unlock()
		return fn(ctx, req, seq)
	}
	return c.provisionReceiptCloud.CreateVM(ctx, req)
}

func provisionAuditRegistryOnDir(t *testing.T, cloud provision.CloudAPI, root, defaultProj string, timings engine.Timings) *Registry {
	t.Helper()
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
			StateDir: root,
			Timings:  timings,
		}, nil
	})
	r.SetStateDir(root)
	return r
}

func provisionAuditBaseArgs(proj, name string) map[string]any {
	args := map[string]any{
		"project_id":   proj,
		"no_public_ip": true,
		"wait":         false,
		"image_metadata": map[string]any{
			"public_key": testProvisionReceiptPubKey,
		},
		"confirmed": true,
	}
	if name != "" {
		args["name"] = name
	}
	return args
}

// Regression test: when ListVMs flips visibility ([] -> [VM] -> []) after a lost
// POST or after a poll timeout with accepted_id, provision must never issue a
// second CreateVM.
func TestProvisionRetry_FlipListPreservesSinglePost(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"

	t.Run("lost POST then list [] -> [VM] -> []", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		cloud := newFlipListProvisionCloud()
		cloud.createErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
		r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
			VMPollTimeout:  200 * time.Millisecond,
			VMPollInterval: 10 * time.Millisecond,
		})

		args := provisionAuditBaseArgs(projA, "vm-flip")
		_, isErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
		if !isErr || cloud.posts() != 1 {
			t.Fatalf("initial lost POST: err=%v posts=%d, want err=true posts=1", isErr, cloud.posts())
		}
		var createdVM *provision.VM
		cloud.provisionReceiptCloud.mu.Lock()
		cloud.createErr = nil
		if len(cloud.vmsByProject[projA]) > 0 {
			cp := *cloud.vmsByProject[projA][0]
			cp.Status = "active"
			createdVM = &cp
		}
		cloud.provisionReceiptCloud.mu.Unlock()
		if createdVM == nil {
			t.Fatal("expected created VM on mock cloud")
		}

		// List sequence on retry: first call returns [VM], any later call returns [].
		cloud.mu.Lock()
		cloud.listCalls = 0
		cloud.listFn = func(call int, _ string) ([]*provision.VM, error) {
			if call == 1 {
				cp := *createdVM
				return []*provision.VM{&cp}, nil
			}
			return nil, nil
		}
		cloud.mu.Unlock()

		text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), args)
		if !isErr || answerReason(text) != clierrors.CodeUsage || cloud.posts() != 1 {
			t.Fatalf("flip-list retry must refuse with USAGE and keep posts=1: err=%v posts=%d %s", isErr, cloud.posts(), text)
		}
		if !strings.Contains(text, createdVM.ID) {
			t.Errorf("expected refusal to name existing VM %s: %s", createdVM.ID, text)
		}
	})

	t.Run("poll timeout with accepted_id then list [VM] -> [] and GetVM 404", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		cloud := newFlipListProvisionCloud()
		cloud.getVMErr = stderrors.New("connection reset by peer")
		r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
			VMPollTimeout:  60 * time.Millisecond,
			VMPollInterval: 10 * time.Millisecond,
		})

		args := provisionAuditBaseArgs(projA, "vm-timeout-flip")
		args["wait"] = true
		text1, isErr1 := withTestApproval(r.handlers["provision"])(context.Background(), args)
		var m1 map[string]any
		_ = json.Unmarshal([]byte(text1), &m1)
		vmID := stringArg(m1, "vm_id")
		if !isErr1 || vmID == "" || cloud.posts() != 1 {
			t.Fatalf("poll timeout setup failed: err=%v vmID=%q posts=%d %s", isErr1, vmID, cloud.posts(), text1)
		}

		// ListVMs returns [VM] once, then [] on any subsequent read; GetVM returns 404.
		cloud.mu.Lock()
		cloud.listCalls = 0
		cloud.listFn = func(call int, _ string) ([]*provision.VM, error) {
			if call == 1 {
				return []*provision.VM{{ID: vmID, Name: "vm-timeout-flip", Status: "creating"}}, nil
			}
			return nil, nil
		}
		cloud.getFn = func(_ int, _ string) (*provision.VM, error) {
			return nil, clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
		}
		cloud.mu.Unlock()

		text2, isErr2 := withTestApproval(r.handlers["provision"])(context.Background(), args)
		if !isErr2 || cloud.posts() != 1 {
			t.Fatalf("retry after timeout with flip-list must fail without second POST: err=%v posts=%d %s", isErr2, cloud.posts(), text2)
		}
		// A third call while ListVMs is empty and GetVM is 404 must STILL keep posts == 1.
		text3, isErr3 := withTestApproval(r.handlers["provision"])(context.Background(), args)
		if !isErr3 || cloud.posts() != 1 {
			t.Fatalf("third call after flaky flip-list must still keep posts=1: err=%v posts=%d %s", isErr3, cloud.posts(), text3)
		}
	})
}

// Regression test: unnamed MCP provision (name omitted) must not bypass retry
// protection after a lost POST, even when retried in a later second.
func TestProvisionRetry_UnnamedMCPBlockedAcrossSeconds(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	prevNow := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = prevNow })

	cloud := newFlipListProvisionCloud()
	cloud.createErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
	r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
		VMPollTimeout:  200 * time.Millisecond,
		VMPollInterval: 10 * time.Millisecond,
	})

	args := provisionAuditBaseArgs(projA, "")
	text1, isErr1 := withTestApproval(r.handlers["provision"])(context.Background(), args)
	if !isErr1 || cloud.posts() != 1 {
		t.Fatalf("initial unnamed lost create: err=%v posts=%d %s", isErr1, cloud.posts(), text1)
	}
	cloud.provisionReceiptCloud.mu.Lock()
	cloud.createErr = nil
	cloud.provisionReceiptCloud.mu.Unlock()

	// Retry in the next second without name: must require fresh retry_confirmation, POST stays 1.
	now = now.Add(2 * time.Second)
	text2, isErr2 := withTestApproval(r.handlers["provision"])(context.Background(), args)
	var m2 map[string]any
	_ = json.Unmarshal([]byte(text2), &m2)
	interrupted, _ := m2["interrupted"].(map[string]any)
	token := stringArg(interrupted, "retry_confirmation")
	if !isErr2 || m2["status"] != "confirmation_required" || token == "" || cloud.posts() != 1 {
		t.Fatalf("unnamed retry in next second must require retry_confirmation and keep posts=1: err=%v posts=%d %s", isErr2, cloud.posts(), text2)
	}

	// Explicit retry_confirmation authorizes one new POST even in a later second.
	now = now.Add(2 * time.Second)
	approved := provisionAuditBaseArgs(projA, "")
	approved["retry_confirmation"] = token
	text3, isErr3 := withTestApproval(r.handlers["provision"])(context.Background(), approved)
	if isErr3 || answerStatus(text3) != "creating" || cloud.posts() != 2 {
		t.Fatalf("approved unnamed retry failed: err=%v posts=%d %s", isErr3, cloud.posts(), text3)
	}
}

// Regression test: continuing an existing VM (either from a held wait=false
// receipt with temporary 404 + empty list, or from next_args whose VM vanishes
// between reads) must never create a second VM or return a new UUID.
func TestProvisionContinue_BoundUUIDNeverCreatesSecondVM(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"

	t.Run("held wait=false receipt with temporary 404 and empty list", func(t *testing.T) {
		t.Setenv(config.EnvConfigDir, t.TempDir())
		root := t.TempDir()
		cloud := newFlipListProvisionCloud()
		r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
			VMPollTimeout:  200 * time.Millisecond,
			VMPollInterval: 10 * time.Millisecond,
		})

		args := provisionAuditBaseArgs(projA, "vm-held")
		text1, isErr1 := withTestApproval(r.handlers["provision"])(context.Background(), args)
		var m1 map[string]any
		_ = json.Unmarshal([]byte(text1), &m1)
		origID := stringArg(m1, "vm_id")
		if isErr1 || m1["status"] != "creating" || origID == "" || cloud.posts() != 1 {
			t.Fatalf("initial wait=false create failed: err=%v posts=%d %s", isErr1, cloud.posts(), text1)
		}

		// Simulate transient 404 on GetVM and empty ListVMs.
		cloud.mu.Lock()
		cloud.getFn = func(_ int, _ string) (*provision.VM, error) {
			return nil, clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
		}
		cloud.listFn = func(_ int, _ string) ([]*provision.VM, error) {
			return nil, nil
		}
		cloud.mu.Unlock()

		text2, isErr2 := withTestApproval(r.handlers["provision"])(context.Background(), args)
		var m2 map[string]any
		_ = json.Unmarshal([]byte(text2), &m2)
		if !isErr2 || m2["reason"] != clierrors.CodeVMNotFound || cloud.posts() != 1 {
			t.Fatalf("held receipt with 404 + empty list must refuse with VM_NOT_FOUND and posts=1: err=%v posts=%d %s", isErr2, cloud.posts(), text2)
		}
		if gotID := stringArg(m2, "vm_id"); gotID != "" && gotID != origID {
			t.Fatalf("unexpected new vm_id %q (orig %q): %s", gotID, origID, text2)
		}
		// Local creating deployment record must not be dropped on transient 404.
		sf, err := state.Read(state.DefaultPath(root))
		if err != nil || sf.FindDeployment(origID) == nil {
			t.Fatalf("expected creating deployment record for %s to remain after transient 404, err=%v sf=%+v", origID, err, sf)
		}
	})

	for _, vanishAfterGet := range []int{1, 2} {
		t.Run(fmt.Sprintf("next_args VM vanishes after GetVM #%d", vanishAfterGet), func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			root := t.TempDir()
			cloud := newFlipListProvisionCloud()
			r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
				VMPollTimeout:  200 * time.Millisecond,
				VMPollInterval: 10 * time.Millisecond,
			})

			args := provisionAuditBaseArgs(projA, "vm-next")
			text1, isErr1 := withTestApproval(r.handlers["provision"])(context.Background(), args)
			var m1 map[string]any
			_ = json.Unmarshal([]byte(text1), &m1)
			origID := stringArg(m1, "vm_id")
			nextArgs, _ := m1["next_args"].(map[string]any)
			if isErr1 || origID == "" || len(nextArgs) == 0 || cloud.posts() != 1 {
				t.Fatalf("initial wait=false create failed: err=%v posts=%d %s", isErr1, cloud.posts(), text1)
			}

			// VM exists for the first vanishAfterGet GetVM reads, then disappears (404 + empty list).
			cloud.mu.Lock()
			cloud.getCalls = 0
			cloud.getFn = func(call int, id string) (*provision.VM, error) {
				if call <= vanishAfterGet && id == origID {
					return &provision.VM{ID: origID, Name: "vm-next", Status: "creating"}, nil
				}
				return nil, clierrors.New(clierrors.CodeVMNotFound, "vm not found", "")
			}
			cloud.listFn = func(_ int, _ string) ([]*provision.VM, error) {
				return nil, nil
			}
			cloud.mu.Unlock()

			text2, isErr2 := withTestApproval(r.handlers["provision"])(context.Background(), nextArgs)
			var m2 map[string]any
			_ = json.Unmarshal([]byte(text2), &m2)
			if !isErr2 || m2["reason"] != clierrors.CodeVMNotFound || cloud.posts() != 1 {
				t.Fatalf("next_args after VM vanished must refuse with VM_NOT_FOUND and posts=1: err=%v posts=%d %s", isErr2, cloud.posts(), text2)
			}
			if gotID := stringArg(m2, "vm_id"); gotID != "" && gotID != origID {
				t.Fatalf("unexpected new vm_id %q (orig %q): %s", gotID, origID, text2)
			}
		})
	}
}

// Regression test: when an explicitly approved retry receives HTTP 400 (refusal
// without creating a VM), the original unknown-outcome receipt must remain open
// so a subsequent blind confirmed=true retry is still blocked (POST stays 2).
func TestProvisionRetry_ApprovedRetryRefusedKeepsOriginalReceipt(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	dir := intent.Dir(root)
	cloud := newFlipListProvisionCloud()
	cloud.createErr = clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
	r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
		VMPollTimeout:  200 * time.Millisecond,
		VMPollInterval: 10 * time.Millisecond,
	})

	args := provisionAuditBaseArgs(projA, "vm-refused-retry")
	// POST #1: lost response -> opens receipt R1.
	_, isErr1 := withTestApproval(r.handlers["provision"])(context.Background(), args)
	if !isErr1 || cloud.posts() != 1 {
		t.Fatalf("POST #1 expected error and posts=1, got err=%v posts=%d", isErr1, cloud.posts())
	}
	pending1 := intent.Pending(dir)
	if len(pending1) != 1 {
		t.Fatalf("expected 1 open receipt after POST #1, got %+v", pending1)
	}
	origReceiptID := pending1[0].ID

	// Obtain retry_confirmation token.
	textTok, isErrTok := withTestApproval(r.handlers["provision"])(context.Background(), args)
	var mTok map[string]any
	_ = json.Unmarshal([]byte(textTok), &mTok)
	interrupted, _ := mTok["interrupted"].(map[string]any)
	token := stringArg(interrupted, "retry_confirmation")
	if !isErrTok || token == "" || cloud.posts() != 1 {
		t.Fatalf("expected retry_confirmation token and posts=1: err=%v posts=%d %s", isErrTok, cloud.posts(), textTok)
	}

	// POST #2: approved retry receives HTTP 400 refusal.
	cloud.mu.Lock()
	cloud.createHook = func(_ context.Context, _ provision.CreateVMRequest, seq int) (*provision.VM, error) {
		if seq == 1 {
			return nil, &provision.StatusError{Status: 400, Body: "invalid request"}
		}
		return &provision.VM{ID: "00000000-0000-4000-8000-000000000099", Name: "vm-refused-retry", Status: "creating"}, nil
	}
	cloud.mu.Unlock()

	approved := provisionAuditBaseArgs(projA, "vm-refused-retry")
	approved["retry_confirmation"] = token
	text2, isErr2 := withTestApproval(r.handlers["provision"])(context.Background(), approved)
	if !isErr2 || cloud.posts() != 2 {
		t.Fatalf("POST #2 expected HTTP 400 error and posts=2: err=%v posts=%d %s", isErr2, cloud.posts(), text2)
	}

	// Original receipt R1 MUST still be open!
	pending2 := intent.Pending(dir)
	if len(pending2) != 1 || pending2[0].ID != origReceiptID {
		t.Fatalf("original receipt %s must remain open after HTTP 400 retry refusal, got %+v", origReceiptID, pending2)
	}

	// Blind confirmed=true repeat (no retry_confirmation) MUST be blocked; total POST stays 2.
	text3, isErr3 := withTestApproval(r.handlers["provision"])(context.Background(), args)
	if !isErr3 || answerStatus(text3) != "confirmation_required" || cloud.posts() != 2 {
		t.Fatalf("blind retry after HTTP 400 must be blocked with posts=2: err=%v posts=%d %s", isErr3, cloud.posts(), text3)
	}
}

// Regression test: concurrent provision calls from independent Registry
// instances sharing the same StateDir must serialize under the target lock and
// send at most 1 CreateVM POST when the first POST loses its response.
func TestProvisionRetry_ConcurrentSharedStateDirMaxOnePost(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"

	for _, tc := range []struct {
		label string
		n     int
		name  string
	}{
		{"2_named", 2, "vm-race-2"},
		{"10_named", 10, "vm-race-10"},
		{"4_unnamed", 4, ""},
	} {
		t.Run(tc.label, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, t.TempDir())
			root := t.TempDir()
			cloud := newFlipListProvisionCloud()

			// Barrier on first POST: hold the lost-response POST briefly so all
			// siblings contend concurrently while the first call is in flight and
			// right as it ends with a lost response.
			firstStarted := make(chan struct{})
			releaseFirst := make(chan struct{})
			var firstOnce sync.Once
			cloud.mu.Lock()
			cloud.createHook = func(_ context.Context, _ provision.CreateVMRequest, seq int) (*provision.VM, error) {
				if seq == 1 {
					firstOnce.Do(func() { close(firstStarted) })
					<-releaseFirst
				}
				return nil, clierrors.New(clierrors.CodeAPIUnreachable, "connection reset by peer", "")
			}
			cloud.mu.Unlock()

			regs := make([]*Registry, tc.n)
			for i := range tc.n {
				regs[i] = provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
					VMPollTimeout:  200 * time.Millisecond,
					VMPollInterval: 10 * time.Millisecond,
				})
			}

			start := make(chan struct{})
			var wg sync.WaitGroup
			for i := range tc.n {
				wg.Add(1)
				go func(idx int) {
					defer wg.Done()
					<-start
					_, _ = withTestApproval(regs[idx].handlers["provision"])(context.Background(), provisionAuditBaseArgs(projA, tc.name))
				}(i)
			}
			close(start)

			select {
			case <-firstStarted:
			case <-time.After(5 * time.Second):
				t.Fatal("timed out waiting for first CreateVM POST")
			}
			// Let remaining goroutines race against the in-flight receipt, then finish POST #1 with lost response.
			time.Sleep(40 * time.Millisecond)
			close(releaseFirst)
			wg.Wait()

			if got := cloud.posts(); got != 1 {
				t.Fatalf("%s: concurrent calls sent %d POSTs, want at most 1", tc.label, got)
			}
		})
	}
}

// Regression test: when two open ID-less provision receipts share the same name
// and vm_list returns a single VM with that name, neither receipt may be closed
// (2 -> 2) and no new POST may be sent.
func TestProvisionRetry_AmbiguousIDLessReceiptsNotClosedBySingleVM(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"
	t.Setenv(config.EnvConfigDir, t.TempDir())
	root := t.TempDir()
	dir := intent.Dir(root)
	cloud := newFlipListProvisionCloud()
	cloud.vmsByProject[projA] = []*provision.VM{
		{ID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa010", Name: "vm-ambig", Status: "active"},
	}
	r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
		VMPollTimeout:  200 * time.Millisecond,
		VMPollInterval: 10 * time.Millisecond,
	})
	eng, err := r.newEngine(map[string]any{"ProjectID": projA})
	if err != nil {
		t.Fatal(err)
	}
	dead := exitedPID(t)
	t0 := time.Now().Add(-2 * time.Minute)
	for i := range 2 {
		if _, err := intent.Open(dir, intent.Intent{
			Tool: "provision", Name: "vm-ambig", ProjectID: projA,
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			PID: dead, StartedAt: t0.Add(time.Duration(i) * time.Second),
			Sent: true, Ended: true,
		}); err != nil {
			t.Fatal(err)
		}
	}

	text, isErr := withTestApproval(r.handlers["provision"])(context.Background(), provisionAuditBaseArgs(projA, "vm-ambig"))
	if !isErr || cloud.posts() != 0 {
		t.Fatalf("ambiguous ID-less receipts must stop with 0 POSTs: err=%v posts=%d %s", isErr, cloud.posts(), text)
	}
	if left := intent.Pending(dir); len(left) != 2 {
		t.Fatalf("both ambiguous ID-less receipts must remain open (2 -> 2), got %d: %+v", len(left), left)
	}
}

// Regression test: doctor must match create receipts with an AcceptedID strictly
// by UUID across all resource types (including disks and floating IPs), never
// closing receipt A when the list contains only a same-named resource B.
func TestDoctor_AcceptedIDNotClosedBySameNameOtherUUID(t *testing.T) {
	const (
		idA = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaa111"
		idB = "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbb222"
	)
	for _, tc := range []struct {
		tool  string
		list  string
		reply string
	}{
		{
			tool:  "disk_create",
			list:  "disk_list",
			reply: fmt.Sprintf(`{"disks":[{"id":%q,"name":"data","state":"available"}]}`, idB),
		},
		{
			tool:  "allocate_floating_ip",
			list:  "list_floating_ips",
			reply: fmt.Sprintf(`{"floating_ips":[{"id":%q,"name":"edge-ip","state":"active"}]}`, idB),
		},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			r, root := historyRegistry(t, false)
			dir := intent.Dir(root)
			in, err := intent.Open(dir, intent.Intent{
				Tool:       tc.tool,
				Name:       "data",
				AcceptedID: idA,
				Sent:       true,
				Ended:      true,
			})
			if err != nil {
				t.Fatal(err)
			}
			if tc.tool == "allocate_floating_ip" {
				// Re-open with matching name "edge-ip" to prove same-name fallback is blocked.
				intent.Close(in, settledOutcome(in, idA))
				in, err = intent.Open(dir, intent.Intent{
					Tool:       tc.tool,
					Name:       "edge-ip",
					AcceptedID: idA,
					Sent:       true,
					Ended:      true,
				})
				if err != nil {
					t.Fatal(err)
				}
			}

			check := doctorCheckWithList(t, r, tc.list, tc.reply)
			if check.Status != CheckWarn {
				t.Fatalf("%s: expected CheckWarn when listed ID %s != AcceptedID %s, got %+v", tc.tool, idB, idA, check)
			}
			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != in.ID || left[0].AcceptedID != idA {
				t.Fatalf("%s: receipt A (%s) must remain open, got %+v", tc.tool, idA, left)
			}
		})
	}
}

// Regression test: when provisionReserve waits on the target lock and hits
// context.DeadlineExceeded or context.Canceled, the returned error must carry
// localized CLI-language context in both ru and en and send zero POSTs.
func TestProvisionReceipt_LockWaitDeadlineAndCancelLocalized(t *testing.T) {
	const projA = "11111111-1111-4111-8111-111111111111"
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, lang := range []string{i18n.RU, i18n.EN} {
		for _, mode := range []string{"deadline", "cancel"} {
			t.Run(lang+"/"+mode, func(t *testing.T) {
				i18n.SetLang(lang)
				t.Setenv(config.EnvConfigDir, t.TempDir())
				root := t.TempDir()
				cloud := newFlipListProvisionCloud()
				r := provisionAuditRegistryOnDir(t, cloud, root, projA, engine.Timings{
					VMPollTimeout:  100 * time.Millisecond,
					VMPollInterval: 10 * time.Millisecond,
				})
				scope := provisionLockScope(projA, "", "")
				held, err := intent.LockCreate(context.Background(), intent.Dir(root), scope)
				if err != nil {
					t.Fatal(err)
				}
				defer held.Close()

				var ctx context.Context
				var cancel context.CancelFunc
				wantReason := clierrors.CodeAPIUnreachable
				if mode == "deadline" {
					ctx, cancel = context.WithTimeout(context.Background(), 25*time.Millisecond)
				} else {
					ctx, cancel = context.WithCancel(context.Background())
					cancel()
					wantReason = clierrors.ReasonInterrupted
				}
				defer cancel()

				args := map[string]any{"confirmed": true}
				text, isErr := withTestApproval(r.handlers["provision"])(ctx, args)
				if !isErr {
					t.Fatalf("expected error while target lock is held, got ok: %s", text)
				}
				if cloud.posts() != 0 {
					t.Fatalf("posts=%d, want 0", cloud.posts())
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("invalid JSON answer %q: %v", text, err)
				}
				reason, _ := m["reason"].(string)
				if reason != wantReason {
					t.Fatalf("reason=%q, want %q: %s", reason, wantReason, text)
				}
				for field, val := range answerLanguageFields(m) {
					if issue := answerLanguageIssue(lang, reason, field, val, args); issue != "" {
						t.Errorf("%s/%s %s=%q failed language check: %s", lang, mode, field, val, issue)
					}
				}
			})
		}
	}
}
