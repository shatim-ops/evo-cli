// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

const (
	auditProjUUID1 = "11111111-1111-4111-8111-111111111111"
	auditProjUUID2 = "22222222-2222-4222-8222-222222222222"
)

// auditUpgradeRT is a flexible HTTP transport for targeted regression tests.
type auditUpgradeRT struct {
	mu     sync.Mutex
	handle func(r *http.Request) (*http.Response, error)
	gets   []string
	posts  []string
}

func (rt *auditUpgradeRT) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	if r.Method == http.MethodGet {
		rt.gets = append(rt.gets, r.URL.Path)
	}
	if r.Method == http.MethodPost {
		rt.posts = append(rt.posts, r.URL.Path)
	}
	h := rt.handle
	rt.mu.Unlock()
	return h(r)
}

func (rt *auditUpgradeRT) getCount() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.gets)
}

func (rt *auditUpgradeRT) postCount() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return len(rt.posts)
}

func (rt *auditUpgradeRT) getsMatching(prefix string) int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	n := 0
	for _, p := range rt.gets {
		if strings.HasPrefix(p, prefix) {
			n++
		}
	}
	return n
}

func previewIDOf(t *testing.T, text string) string {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("decode preview JSON: %v (%s)", err, text)
	}
	pid := stringArg(m, "preview_id")
	if pid == "" {
		t.Fatalf("missing preview_id in preview response: %s", text)
	}
	return pid
}

func jsonResp(status int, body string) *http.Response {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	rec.WriteHeader(status)
	_, _ = io.WriteString(rec, body)
	return rec.Result()
}

func newAuditRegistry(t *testing.T, rt http.RoundTripper, root string, cfg config.Config, bound bool, allowed ...string) *Registry {
	t.Helper()
	faultToolsIsolate(t)
	prevTransport := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	prevFirst := opWaitFirstDelay
	opWaitFirstDelay = time.Millisecond
	prevWait := upgradeWait
	upgradeWait = 1
	t.Cleanup(func() {
		httpretry.DefaultBase = prevTransport
		opWaitFirstDelay = prevFirst
		upgradeWait = prevWait
	})

	r := New(func(over map[string]any) (*engine.Engine, error) {
		c := cfg
		if p, _ := over["ProjectID"].(string); p != "" {
			c.ProjectID = p
		}
		if len(allowed) > 0 && !slices.Contains(allowed, projectscope.Canonical(c.ProjectID)) {
			return nil, clerrors.Wrap(clerrors.CodeConfigInvalid, "project not allowed", "", ErrProjectNotAllowed)
		}
		return &engine.Engine{
			Config:   c,
			Auth:     staticToken{},
			StateDir: root,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(root)
	if bound {
		r.SetProjectBound()
		if len(allowed) > 0 {
			r.SetProjectPolicy(projectscope.New(allowed))
		}
	}
	return r
}

func newUpgradeTestRegistry(t *testing.T, w *upgradeWorld) (*Registry, string) {
	t.Helper()
	root := t.TempDir()
	return upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key"), root
}

// HIGH-1: Rejected preview (namedProject mismatch/error) must not record
// preview binding, must propagate the error outward, and must send 0 POST.
func TestK8sUpgrade_RejectedPreviewDoesNotBindOrPost(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool+"_namedProject_rejection", func(t *testing.T) {
			root := t.TempDir()
			var clusterCalls atomic.Int32
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						n := clusterCalls.Add(1)
						// Call 1 (boundToProjects): belongs to auditProjUUID1.
						// Call 2 (planner snapshot): drifted to auditProjUUID2 -> namedProject rejects!
						proj := auditProjUUID1
						if n >= 2 {
							proj = auditProjUUID2
						}
						ver := "v1.31.4"
						if tool == "k8s_nodepool_upgrade" {
							ver = "v1.32.1"
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, proj, ver)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
					default:
						return jsonResp(500, `{"message":"unexpected"}`), nil
					}
				},
			}
			cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
			r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)

			idKey := "cluster_id"
			idVal := upgradeClusterID
			if tool == "k8s_nodepool_upgrade" {
				idKey = "nodepool_id"
				idVal = upgradePoolID
			}
			ctx := WithConsentSession(context.Background(), "mcp:test-h1")
			// Direct confirmed=true calls requireK8sUpgradePreview -> preview fails in namedProject!
			text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			if !isErr || answerReason(text) != clerrors.CodeNotFound {
				t.Fatalf("want NOT_FOUND propagated from rejected preview, got err=%v reason=%s %s", isErr, answerReason(text), text)
			}
			if rt.postCount() != 0 {
				t.Fatalf("posts=%d, want 0", rt.postCount())
			}
			// Verify no preview binding was stored!
			r.previews.mu.Lock()
			bindingCount := len(r.previews.entries)
			r.previews.mu.Unlock()
			if bindingCount != 0 {
				t.Fatalf("rejected preview stored %d binding(s), want 0", bindingCount)
			}
		})

		t.Run(tool+"_single_verified_owner_snapshot", func(t *testing.T) {
			root := t.TempDir()
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						ver := "v1.31.4"
						if tool == "k8s_nodepool_upgrade" {
							ver = "v1.32.1"
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
					default:
						return jsonResp(500, `{"message":"unexpected"}`), nil
					}
				},
			}
			cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
			r := newAuditRegistry(t, rt, root, cfg, false)

			idKey, idVal := "cluster_id", upgradeClusterID
			wantGets := 1
			if tool == "k8s_nodepool_upgrade" {
				idKey, idVal = "nodepool_id", upgradePoolID
				wantGets = 2 // 1 GET nodepool + 1 GET parent cluster; NO second lookup by namedProject!
			}
			ctx := WithConsentSession(context.Background(), "mcp:test-h1-single")
			text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerStatus(text) != "confirmation_required" {
				t.Fatalf("want confirmation_required, got err=%v %s", isErr, text)
			}
			if got := rt.getCount(); got != wantGets {
				t.Fatalf("GET count = %d, want %d (namedProject should reuse planner's verified snapshot)", got, wantGets)
			}
		})
	}
}

// HIGH-2: A delayed wait finisher from an older upgrade generation must not
// delete the receipt of a subsequent upgrade generation created by another registry.
func TestK8sUpgrade_OldWaitCompletionDoesNotDeleteNewGenerationReceipt(t *testing.T) {
	root := t.TempDir()
	op1Blocked := make(chan struct{})
	releaseOp1 := make(chan struct{})
	var op1BlockedOnce sync.Once

	var mu sync.Mutex
	curVersion := "v1.31.4"
	op1Done := false
	op2Done := false

	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
				mu.Lock()
				v := curVersion
				mu.Unlock()
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.31.8","v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, v)), nil
			case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
				var body struct {
					Version string `json:"version"`
				}
				_ = json.NewDecoder(r.Body).Decode(&body)
				if body.Version == "v1.31.8" {
					return jsonResp(200, fmt.Sprintf(`{"id":"op-gen-1","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				}
				return jsonResp(200, fmt.Sprintf(`{"id":"op-gen-2","resourceId":%q,"done":false}`, upgradeClusterID)), nil
			case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-gen-1":
				mu.Lock()
				done := op1Done
				mu.Unlock()
				if !done {
					op1BlockedOnce.Do(func() { close(op1Blocked) })
					<-releaseOp1
				}
				return jsonResp(200, fmt.Sprintf(`{"id":"op-gen-1","resourceId":%q,"done":true}`, upgradeClusterID)), nil
			case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-gen-2":
				mu.Lock()
				done := op2Done
				mu.Unlock()
				return jsonResp(200, fmt.Sprintf(`{"id":"op-gen-2","resourceId":%q,"done":%v}`, upgradeClusterID, done)), nil
			default:
				return jsonResp(404, `{"message":"not found"}`), nil
			}
		},
	}

	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
	r1 := newAuditRegistry(t, rt, root, cfg, false)
	r2 := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   cfg,
			Auth:     staticToken{},
			StateDir: root,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	})
	r2.SetStateDir(root)

	ctx1 := WithConsentSession(context.Background(), "mcp:r1")
	prev1, isErr := r1.handlers["k8s_upgrade"](ctx1, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8"})
	if !isErr || answerStatus(prev1) != "confirmation_required" {
		t.Fatalf("r1 preview: err=%v %s", isErr, prev1)
	}
	pid1 := previewIDOf(t, prev1)

	r1Done := make(chan string, 1)
	go func() {
		text, _ := r1.handlers["k8s_upgrade"](ctx1, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8", "confirmed": true, "preview_id": pid1})
		r1Done <- text
	}()

	<-op1Blocked

	// Generation 1 completes in the cloud while r1 is still blocked in its wait.
	mu.Lock()
	curVersion = "v1.31.8"
	op1Done = true
	mu.Unlock()

	// Registry 2 sees generation 1 completed, clears gen-1 receipt, previews gen-2, and starts op-gen-2.
	ctx2 := WithConsentSession(context.Background(), "mcp:r2")
	prev2, isErr := r2.handlers["k8s_upgrade"](ctx2, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !isErr || answerStatus(prev2) != "confirmation_required" {
		t.Fatalf("r2 preview gen-2: err=%v %s", isErr, prev2)
	}
	pid2 := previewIDOf(t, prev2)
	if text, isErr := r2.handlers["k8s_upgrade"](ctx2, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": pid2}); isErr || answerStatus(text) != "upgrading" {
		t.Fatalf("r2 start gen-2: err=%v %s", isErr, text)
	}
	rec2, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found || rec2.OperationID != "op-gen-2" {
		t.Fatalf("gen-2 receipt before r1 finishes: found=%v err=%v rec=%+v", found, err, rec2)
	}

	// Unblock r1's wait: r1 finishes and attempts to remove its receipt, which must NOT delete rec2!
	close(releaseOp1)
	<-r1Done

	afterRec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found {
		t.Fatalf("gen-2 receipt was deleted by gen-1 finisher: found=%v err=%v", found, err)
	}
	if afterRec.ID != rec2.ID || afterRec.OperationID != "op-gen-2" {
		t.Fatalf("gen-2 receipt corrupted: got %+v, want ID=%s op=op-gen-2", afterRec, rec2.ID)
	}
}

// HIGH-3: Parent cluster 404 when reading a node pool must NOT delete the node
// pool's receipt or lose its known operation_id.
func TestK8sNodePoolUpgrade_ParentCluster404PreservesReceipt(t *testing.T) {
	w := defaultUpgradeWorldFor("k8s_nodepool_upgrade")
	w.opRuns = true
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:test-h3")

	// Start accepted nodepool upgrade.
	prevText, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
	if !isErr || answerStatus(prevText) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, prevText)
	}
	if text, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)}); isErr || answerStatus(text) != "upgrading" {
		t.Fatalf("start: err=%v %s", isErr, text)
	}

	// Parent cluster temporarily returns 404 while nodepool still returns 200.
	w.mu.Lock()
	w.clusterGetStatus = http.StatusNotFound
	w.mu.Unlock()

	text, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1", "confirmed": true})
	if !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("parent 404 recovery: want confirmation_required block, got err=%v %s", isErr, text)
	}
	if !strings.Contains(text, "op-upg-1") {
		t.Fatalf("parent 404 recovery must keep operation_id: %s", text)
	}
	rec, found, err := loadK8sUpgradeReceipt(root, "k8s_nodepool_upgrade", upgradePoolID)
	if err != nil || !found || rec.OperationID != "op-upg-1" {
		t.Fatalf("receipt must survive parent cluster 404: found=%v err=%v rec=%+v", found, err, rec)
	}
	if w.postCount() != 1 {
		t.Fatalf("posts=%d, want 1", w.postCount())
	}

	// Parent cluster becomes visible again -> recovery still sees op-upg-1.
	w.mu.Lock()
	w.clusterGetStatus = 0
	w.mu.Unlock()
	text, isErr = r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1", "confirmed": true})
	if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "op-upg-1") {
		t.Fatalf("after parent recovery: want upgrading with op-upg-1, got err=%v %s", isErr, text)
	}
	if w.postCount() != 1 {
		t.Fatalf("posts=%d, want 1", w.postCount())
	}
}

// HIGH-4: After restart, a completed operation with error (json.RawMessage)
// must return API_ERROR with operation_id, platform_code and 0 extra POST
// regardless of whether the resource card shows the old or target version.
func TestK8sUpgrade_RestartOperationFailureDecodedBothCardVersions(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, cardVer := range []string{"v1.31.4", "v1.32.1"} {
			t.Run(tool+"_card_"+cardVer, func(t *testing.T) {
				w := defaultUpgradeWorldFor(tool)
				w.opRuns = true
				r1, root := newUpgradeTestRegistry(t, w)
				ctx := WithConsentSession(context.Background(), "mcp:test-h4-1")

				idKey, idVal := "cluster_id", upgradeClusterID
				if tool == "k8s_nodepool_upgrade" {
					idKey, idVal = "nodepool_id", upgradePoolID
				}
				prevText, isErr := r1.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerStatus(prevText) != "confirmation_required" {
					t.Fatalf("preview: err=%v %s", isErr, prevText)
				}
				if text, isErr := r1.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)}); isErr || answerStatus(text) != "upgrading" {
					t.Fatalf("start: err=%v %s", isErr, text)
				}

				// Operation finishes with platform error; card shows either old or target version.
				w.mu.Lock()
				w.opRuns = false
				w.opError = `{"code":13,"message":"internal upgrade failure"}`
				if tool == "k8s_upgrade" {
					w.clusterVersion = cardVer
				} else {
					w.poolVersion = cardVer
				}
				w.mu.Unlock()

				// Simulate process restart with a brand new Registry sharing root.
				r2 := New(func(map[string]any) (*engine.Engine, error) {
					return &engine.Engine{
						Config:   config.Config{ProjectID: "proj-1", Region: "ru.AZ-1", KeyID: "k8s-upgrade-key", Secret: "test-secret"},
						Auth:     staticToken{},
						StateDir: root,
						Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
					}, nil
				})
				r2.SetStateDir(root)

				text, isErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:test-h4-2"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if !isErr || answerReason(text) != clerrors.CodeAPIError {
					t.Fatalf("want API_ERROR after restart, got err=%v reason=%s %s", isErr, answerReason(text), text)
				}
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				if m["operation_id"] != "op-upg-1" {
					t.Fatalf("want operation_id=op-upg-1, got %v", m["operation_id"])
				}
				details, _ := m["details"].(map[string]any)
				if details["platform_code"] != float64(13) {
					t.Fatalf("want platform_code=13, got %v (%s)", details["platform_code"], text)
				}
				if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || found {
					t.Fatalf("receipt should be removed after terminal op failure: found=%v err=%v", found, err)
				}
				if w.postCount() != 1 {
					t.Fatalf("posts=%d, want 1", w.postCount())
				}
			})
		}
	}
}

// HIGH-5: Active upgradeInfo.phase/desiredVersion with lagging top-level
// OBJECT_STATUS_RUNNING must block preview for third version and block
// already_upgraded for current version, while reporting upgrading for active target.
func TestK8sUpgrade_ActivePhaseWithLaggingRunningBlocksOtherTargets(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool+"_active_phase_lagging_running", func(t *testing.T) {
			w := defaultUpgradeWorldFor(tool)
			if tool == "k8s_upgrade" {
				w.clusterStatus = poolRunning
				w.clusterVersion = "v1.31.4"
				w.clusterDesired = "v1.31.8"
				w.clusterPhase = "CLUSTER_UPGRADE_PHASE_RUNNING"
				w.clusterAvail = []string{"v1.31.8", "v1.32.1"}
			} else {
				w.poolStatus = poolRunning
				w.poolVersion = "v1.31.4"
				w.poolDesired = "v1.31.8"
				w.poolPhase = "NODE_POOL_UPGRADE_PHASE_RUNNING"
				w.poolAvail = []string{"v1.31.8", "v1.32.1"}
			}
			r, _ := newUpgradeTestRegistry(t, w)
			ctx := WithConsentSession(context.Background(), "mcp:test-h5")
			idKey, idVal := "cluster_id", upgradeClusterID
			if tool == "k8s_nodepool_upgrade" {
				idKey, idVal = "nodepool_id", upgradePoolID
			}

			// Current version (v1.31.4): must be refused USAGE, NOT already_upgraded.
			text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.31.4"})
			if !isErr || answerReason(text) != clerrors.CodeUsage {
				t.Fatalf("current version while active upgrade: want USAGE, got err=%v reason=%s %s", isErr, answerReason(text), text)
			}
			// Active target version (v1.31.8): upgrading (0 POST, no preview).
			text, isErr = r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.31.8"})
			if isErr || answerStatus(text) != "upgrading" {
				t.Fatalf("active target version: want upgrading, got err=%v %s", isErr, text)
			}
			// Third version (v1.32.1): must be refused USAGE, NOT confirmation_required.
			text, isErr = r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerReason(text) != clerrors.CodeUsage {
				t.Fatalf("third version while active upgrade: want USAGE, got err=%v reason=%s %s", isErr, answerReason(text), text)
			}
			if w.postCount() != 0 {
				t.Fatalf("posts=%d, want 0", w.postCount())
			}
		})

		t.Run(tool+"_contradictory_desired_without_active_phase", func(t *testing.T) {
			w := defaultUpgradeWorldFor(tool)
			if tool == "k8s_upgrade" {
				w.clusterStatus = poolRunning
				w.clusterVersion = "v1.31.4"
				w.clusterDesired = "v1.31.8"
				w.clusterPhase = ""
				w.clusterAvail = []string{"v1.31.8", "v1.32.1"}
			} else {
				w.poolStatus = poolRunning
				w.poolVersion = "v1.31.4"
				w.poolDesired = "v1.31.8"
				w.poolPhase = ""
				w.poolAvail = []string{"v1.31.8", "v1.32.1"}
			}
			r, _ := newUpgradeTestRegistry(t, w)
			ctx := WithConsentSession(context.Background(), "mcp:test-h5-contra")
			idKey, idVal := "cluster_id", upgradeClusterID
			if tool == "k8s_nodepool_upgrade" {
				idKey, idVal = "nodepool_id", upgradePoolID
			}
			for _, ver := range []string{"v1.31.4", "v1.31.8", "v1.32.1"} {
				text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": ver})
				if !isErr || answerReason(text) != clerrors.CodeUsage {
					t.Fatalf("contradictory card requesting %s: want USAGE, got err=%v reason=%s %s", ver, isErr, answerReason(text), text)
				}
			}
			if w.postCount() != 0 {
				t.Fatalf("posts=%d, want 0", w.postCount())
			}
		})
	}
}

// MEDIUM-1: Consistent handling of UPGRADING without desiredVersion/operation_id,
// and never unlocking retry_confirmation after visibility window once accepted was observed.
func TestK8sUpgrade_UnknownTargetUpgradingAndAcceptedAfterVisibilityWindow(t *testing.T) {
	t.Run("upgrading_without_desiredVersion_stays_unknown_and_consistent", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		prevClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = prevClock })

		w := defaultUpgradeWorld()
		w.postStatus = http.StatusServiceUnavailable
		w.postAcceptedState = k8sStatusUpgrading
		w.postAcceptedDes = "" // no desiredVersion!
		r, root := newUpgradeTestRegistry(t, w)
		ctx := WithConsentSession(context.Background(), "mcp:test-m1-a")

		prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		if !isErr || answerStatus(prevText) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, prevText)
		}
		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		if !isErr || m["outcome"] != "unknown" {
			t.Fatalf("ambiguous POST with empty desiredVersion must stay outcome=unknown, got err=%v %s", isErr, text)
		}
		rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
		if err != nil || !found || rec.State != k8sUpgradeReceiptUnknown {
			t.Fatalf("receipt should stay unknown, got found=%v err=%v rec=%+v", found, err, rec)
		}

		// Repeat on the exact same card before and after 10+ minutes -> consistent blocked confirmation_required (not USAGE!), 0 retry_confirmation, 0 extra POST.
		for _, delta := range []time.Duration{time.Minute, 20 * time.Minute} {
			now = now.Add(delta)
			text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
			if !isErr || answerStatus(text) != "confirmation_required" || strings.Contains(text, "retry_confirmation") {
				t.Fatalf("repeat at +%v: want consistent blocked confirmation_required without retry_confirmation, got err=%v %s", delta, isErr, text)
			}
		}
		if w.postCount() != 1 {
			t.Fatalf("posts=%d, want 1", w.postCount())
		}
	})

	t.Run("previously_accepted_never_unlocks_retry_after_window", func(t *testing.T) {
		now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
		prevClock := clock.Now
		clock.Now = func() time.Time { return now }
		t.Cleanup(func() { clock.Now = prevClock })

		w := defaultUpgradeWorld()
		w.postStatus = http.StatusServiceUnavailable
		w.postAcceptedState = k8sStatusUpgrading
		w.postAcceptedDes = "v1.32.1" // explicit match -> observed accepted!
		r, root := newUpgradeTestRegistry(t, w)
		ctx := WithConsentSession(context.Background(), "mcp:test-m1-b")

		prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		if !isErr || answerStatus(prevText) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, prevText)
		}
		if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)}); isErr || answerStatus(text) != "upgrading" {
			t.Fatalf("observed accepted upgrading: err=%v %s", isErr, text)
		}
		rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
		if err != nil || !found || rec.State != k8sUpgradeReceiptAccepted {
			t.Fatalf("receipt should be accepted, got found=%v err=%v rec=%+v", found, err, rec)
		}

		// Later, card returns to RUNNING at from_version with no upgradeInfo past 10+ minutes.
		w.mu.Lock()
		w.clusterStatus = poolRunning
		w.clusterVersion = "v1.31.4"
		w.clusterDesired = ""
		w.clusterPhase = ""
		w.mu.Unlock()
		now = now.Add(30 * time.Minute)

		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
		if !isErr || answerStatus(text) != "confirmation_required" || strings.Contains(text, "retry_confirmation") {
			t.Fatalf("previously accepted upgrade must NEVER unlock retry_confirmation after window: err=%v %s", isErr, text)
		}
		if w.postCount() != 1 {
			t.Fatalf("posts=%d, want 1", w.postCount())
		}
	})
}

// MEDIUM-2: Terminal error returned directly by POST must be handled without
// calling GET /v3/operations/{id}, even if operation GET is unavailable (503).
func TestK8sUpgrade_PostTerminalErrorDoesNotNeedOperationGet(t *testing.T) {
	root := t.TempDir()
	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
			case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
				return jsonResp(200, fmt.Sprintf(`{"id":"op-term-err","resourceId":%q,"done":true,"error":{"code":9,"message":"precondition failed"}}`, upgradeClusterID)), nil
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/"):
				return jsonResp(503, `{"message":"operations endpoint down"}`), nil
			default:
				return jsonResp(404, `{"message":"not found"}`), nil
			}
		},
	}
	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
	r := newAuditRegistry(t, rt, root, cfg, false)
	ctx := WithConsentSession(context.Background(), "mcp:test-m2")

	prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !isErr || answerStatus(prevText) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, prevText)
	}
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
	if !isErr || answerReason(text) != clerrors.CodeAPIError {
		t.Fatalf("POST terminal error: want API_ERROR, got err=%v reason=%s %s", isErr, answerReason(text), text)
	}
	if !strings.Contains(text, "op-term-err") || !strings.Contains(text, "precondition failed") {
		t.Fatalf("missing op id or error details: %s", text)
	}
	if got := rt.getsMatching("/v3/operations/"); got != 0 {
		t.Fatalf("expected 0 GET /v3/operations/ calls when POST already returned terminal error, got %d", got)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || found {
		t.Fatalf("receipt should be removed after POST terminal error: found=%v err=%v", found, err)
	}
}

// MEDIUM-3: Mismatched operation ID in GET /v3/operations/{id} response must
// preserve the receipt both during initial wait and during recovery.
func TestK8sUpgrade_OperationIDMismatchKeepsReceipt(t *testing.T) {
	root := t.TempDir()
	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
			case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
				return jsonResp(200, fmt.Sprintf(`{"id":"op-expected","resourceId":%q,"done":false}`, upgradeClusterID)), nil
			case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-expected":
				// Same resourceId, WRONG operation id!
				return jsonResp(200, fmt.Sprintf(`{"id":"op-different","resourceId":%q,"done":true}`, upgradeClusterID)), nil
			default:
				return jsonResp(404, `{"message":"not found"}`), nil
			}
		},
	}
	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
	r := newAuditRegistry(t, rt, root, cfg, false)
	ctx := WithConsentSession(context.Background(), "mcp:test-m3")

	prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !isErr || answerStatus(prevText) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, prevText)
	}
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
	if !isErr || answerReason(text) != clerrors.CodeAPIError {
		t.Fatalf("wait op ID mismatch: want API_ERROR, got err=%v reason=%s %s", isErr, answerReason(text), text)
	}
	rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found || rec.OperationID != "op-expected" {
		t.Fatalf("receipt must be preserved after op ID mismatch in wait: found=%v err=%v rec=%+v", found, err, rec)
	}

	// Recovery on retry must ALSO reject mismatched op ID and keep receipt.
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
	if !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("recovery op ID mismatch: want blocked confirmation_required, got err=%v %s", isErr, text)
	}
	rec, found, err = loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found || rec.OperationID != "op-expected" {
		t.Fatalf("receipt must stay preserved after op ID mismatch in recovery: found=%v err=%v rec=%+v", found, err, rec)
	}
	if rt.postCount() != 1 {
		t.Fatalf("posts=%d, want 1", rt.postCount())
	}
}

// MEDIUM-4: Build metadata (+build.1 vs +build.2) must be treated as distinct
// installed builds in planner and when clearing receipts.
func TestK8sUpgrade_BuildMetadataDistinctInPlannerAndReceiptClearing(t *testing.T) {
	w := defaultUpgradeWorld()
	w.clusterVersion = "v1.32.1+build.1"
	w.clusterAvail = []string{"v1.32.1+build.2"}
	w.afterOpStatus = poolRunning
	w.afterOpVersion = "v1.32.1+build.1" // still on build.1 after op done!
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:test-m4")

	// Planner must open preview (NOT already_upgraded!).
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1+build.2"})
	if !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("build.1 -> build.2 preview: want confirmation_required, got err=%v %s", isErr, text)
	}
	// Confirmed POST finishes, but cloud still reports build.1 -> must NOT clear receipt or say upgraded!
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1+build.2", "confirmed": true, "preview_id": previewIDOf(t, text)})
	if !isErr || answerReason(text) != clerrors.CodeAPIError {
		t.Fatalf("after-read still on build.1: want API_ERROR, got err=%v reason=%s %s", isErr, answerReason(text), text)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || !found {
		t.Fatalf("receipt must NOT be cleared while still on build.1: found=%v err=%v", found, err)
	}

	// Once cloud actually reports build.2, recovery clears receipt and answers already_upgraded.
	w.mu.Lock()
	w.clusterVersion = "v1.32.1+build.2"
	w.mu.Unlock()
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1+build.2"})
	if isErr || answerStatus(text) != "already_upgraded" {
		t.Fatalf("once on build.2: want already_upgraded, got err=%v %s", isErr, text)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || found {
		t.Fatalf("receipt should be cleared once on build.2: found=%v err=%v", found, err)
	}
}

// MEDIUM-5: Explicit versionUpgrade.upgradeAvailable=false must refuse upgrade
// even with non-empty availableVersions, whereas absent upgradeAvailable still allows it.
func TestK8sUpgrade_UpgradeAvailableFalseRefusedWhileAbsentAllowed(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, tc := range []struct {
			name    string
			vuJSON  string
			wantErr string // "USAGE" or "confirmation_required"
		}{
			{"explicit_false_blocks", `{"upgradeAvailable":false,"availableVersions":["v1.32.1"]}`, clerrors.CodeUsage},
			{"absent_allows_preview", `{"availableVersions":["v1.32.1"]}`, "confirmation_required"},
		} {
			t.Run(tool+"_"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
							ver := "v1.31.4"
							vu := tc.vuJSON
							if tool == "k8s_nodepool_upgrade" {
								ver = "v1.32.1"
								vu = `{"upgradeAvailable":true,"availableVersions":[]}`
							}
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":%s}`, upgradeClusterID, auditProjUUID1, ver, vu)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":%s}`, upgradePoolID, upgradeClusterID, tc.vuJSON)), nil
						default:
							return jsonResp(500, `{"message":"unexpected"}`), nil
						}
					},
				}
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
				r := newAuditRegistry(t, rt, root, cfg, false)
				idKey, idVal := "cluster_id", upgradeClusterID
				if tool == "k8s_nodepool_upgrade" {
					idKey, idVal = "nodepool_id", upgradePoolID
				}
				text, isErr := r.handlers[tool](WithConsentSession(context.Background(), "mcp:test-m5"), map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr {
					t.Fatalf("expected error/preview, got %s", text)
				}
				if tc.wantErr == clerrors.CodeUsage {
					if answerReason(text) != clerrors.CodeUsage {
						t.Fatalf("want USAGE, got reason=%s %s", answerReason(text), text)
					}
				} else if answerStatus(text) != tc.wantErr {
					t.Fatalf("want status=%s, got %s", tc.wantErr, text)
				}
				if rt.postCount() != 0 {
					t.Fatalf("posts=%d, want 0", rt.postCount())
				}
			})
		}
	}
}

// MEDIUM-6: In MCP --allow-project mode, invalid version or 'latest' must fail
// with USAGE BEFORE any ownership GET or POST.
func TestK8sUpgrade_AllowProjectValidatesVersionBeforeOwnerLookup(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, badVer := range []string{"latest", "LATEST", "not-a-version", "v01.32.1", "v1.32.1-01"} {
			t.Run(tool+"_"+badVer, func(t *testing.T) {
				root := t.TempDir()
				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						return jsonResp(500, `{"message":"must not be called"}`), nil
					},
				}
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
				r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
				idKey, idVal := "cluster_id", upgradeClusterID
				if tool == "k8s_nodepool_upgrade" {
					idKey, idVal = "nodepool_id", upgradePoolID
				}
				text, isErr := r.handlers[tool](context.Background(), map[string]any{idKey: idVal, "version": badVer, "confirmed": true})
				if !isErr || answerReason(text) != clerrors.CodeUsage {
					t.Fatalf("want USAGE before API, got err=%v reason=%s %s", isErr, answerReason(text), text)
				}
				if rt.getCount() != 0 || rt.postCount() != 0 {
					t.Fatalf("expected 0 GET and 0 POST, got gets=%d posts=%d", rt.getCount(), rt.postCount())
				}
			})
		}
	}
}

// MEDIUM-7: Absolute MCP call budget bounds lock acquisition, preliminary GETs
// and prevents any late POST after budget expiry.
func TestK8sUpgrade_MCPCallBudgetBoundsLockAndReadsNoLatePost(t *testing.T) {
	t.Run("held_lock_returns_within_budget_zero_post", func(t *testing.T) {
		root := t.TempDir()
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
		r := newAuditRegistry(t, rt, root, cfg, false)
		r.SetCallBudget(500 * time.Millisecond)

		lock, err := lockK8sUpgradeTarget(context.Background(), root, "k8s_upgrade", upgradeClusterID)
		if err != nil {
			t.Fatal(err)
		}
		defer lock.Close()

		// While the lock is held indefinitely, the call can only return because
		// the absolute MCP call budget deadline cancelled LockCreate.
		text, isErr := r.handlers["k8s_upgrade"](WithConsentSession(context.Background(), "mcp:m7-lock"), map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
		if !isErr || answerReason(text) != clerrors.CodeAPIUnreachable {
			t.Fatalf("expected budget timeout error while lock is held, got err=%v reason=%s %s", isErr, answerReason(text), text)
		}
		if rt.postCount() != 0 {
			t.Fatalf("posts=%d, want 0", rt.postCount())
		}
	})

	t.Run("slow_read_returns_within_budget_zero_post", func(t *testing.T) {
		root := t.TempDir()
		var slowRead atomic.Bool
		var readCancelled atomic.Bool
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				if slowRead.Load() {
					<-r.Context().Done()
					readCancelled.Store(true)
					return nil, r.Context().Err()
				}
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
		r := newAuditRegistry(t, rt, root, cfg, false)
		ctx := WithConsentSession(context.Background(), "mcp:m7-read")
		prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		if !isErr || answerStatus(prevText) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, prevText)
		}

		r.SetCallBudget(500 * time.Millisecond)
		slowRead.Store(true)
		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if !isErr || !readCancelled.Load() {
			t.Fatalf("expected preliminary read to be cancelled by MCP budget, got err=%v cancelled=%v %s", isErr, readCancelled.Load(), text)
		}
		if rt.postCount() != 0 {
			t.Fatalf("late POST sent after budget expired: posts=%d", rt.postCount())
		}
	})
}

// MEDIUM-8: In --allow-project mode, k8s_operation must accept the operation_id
// returned after wait cancellation, after receipt save failure, and after restart.
func TestK8sUpgrade_AllowProjectOperationOwnerOnCancelSaveErrorAndRestart(t *testing.T) {
	t.Run("cancelled_wait_and_restart", func(t *testing.T) {
		root := t.TempDir()
		waitStarted := make(chan struct{})
		var once sync.Once
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
					return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
					return jsonResp(200, fmt.Sprintf(`{"id":"op-bound-1","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-bound-1":
					if r.Context().Err() == nil {
						once.Do(func() { close(waitStarted) })
					}
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(10 * time.Millisecond):
						return jsonResp(200, fmt.Sprintf(`{"id":"op-bound-1","resourceId":%q,"done":false}`, upgradeClusterID)), nil
					}
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-bound", Secret: "s-bound"}
		r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)

		sessCtx := WithConsentSession(context.Background(), "mcp:m8-cancel")
		prevText, isErr := r.handlers["k8s_upgrade"](sessCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		if !isErr || answerStatus(prevText) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, prevText)
		}

		callCtx, cancel := context.WithCancel(sessCtx)
		go func() {
			<-waitStarted
			cancel()
		}()
		text, isErr := r.handlers["k8s_upgrade"](callCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if !isErr || !strings.Contains(text, "op-bound-1") || !strings.Contains(text, "k8s_operation") {
			t.Fatalf("cancelled wait should return error with op-bound-1 and k8s_operation: err=%v %s", isErr, text)
		}

		// Same bound registry: k8s_operation must succeed (NOT CONFIG_INVALID!).
		opText, opErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-bound-1"})
		if opErr {
			t.Fatalf("k8s_operation after cancelled wait failed: %s", opText)
		}

		// Restarted bound registry sharing root: signed receipt authorizes k8s_operation!
		rRestart := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
		opText, opErr = rRestart.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-bound-1"})
		if opErr {
			t.Fatalf("k8s_operation after restart failed: %s", opText)
		}

		// Foreign key after restart must still be refused CONFIG_INVALID.
		foreignCfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-other", Secret: "s-other"}
		rForeign := newAuditRegistry(t, rt, root, foreignCfg, true, auditProjUUID1)
		opText, opErr = rForeign.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-bound-1"})
		if !opErr || answerReason(opText) != clerrors.CodeConfigInvalid {
			t.Fatalf("foreign key must be refused CONFIG_INVALID: err=%v %s", opErr, opText)
		}
	})

	t.Run("receipt_save_error_still_remembers_op_owner", func(t *testing.T) {
		root := t.TempDir()
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
					return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
					return jsonResp(200, fmt.Sprintf(`{"id":"op-bound-saveerr","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-bound-saveerr":
					return jsonResp(200, fmt.Sprintf(`{"id":"op-bound-saveerr","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-bound", Secret: "s-bound"}
		r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)

		sessCtx := WithConsentSession(context.Background(), "mcp:m8-save")
		prevText, isErr := r.handlers["k8s_upgrade"](sessCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		if !isErr || answerStatus(prevText) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, prevText)
		}

		// Fail the second file sync (updating pending -> accepted in saveK8sUpgradeReceipt).
		var syncCalls atomic.Int32
		prevSync := k8sUpgradeSyncFile
		k8sUpgradeSyncFile = func(f *os.File) error {
			if syncCalls.Add(1) >= 2 {
				return errors.New("injected accepted sync failure")
			}
			return f.Sync()
		}
		t.Cleanup(func() { k8sUpgradeSyncFile = prevSync })

		text, isErr := r.handlers["k8s_upgrade"](sessCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if !isErr || !strings.Contains(text, "op-bound-saveerr") || !strings.Contains(text, "receipt_save_error") {
			t.Fatalf("expected save error with op-bound-saveerr: err=%v %s", isErr, text)
		}
		// Follow-up k8s_operation must still succeed on the bound registry!
		opText, opErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-bound-saveerr"})
		if opErr {
			t.Fatalf("k8s_operation after receipt save error failed: %s", opText)
		}
	})
}

// MEDIUM-10: Receipt file on disk must never persist raw error text from 503
// responses; it should only store structured error code and HTTP status.
func TestK8sUpgrade_ReceiptDoesNotStoreRawErrorText(t *testing.T) {
	const sentinel = "CONTROL-MARKER-503-NO-PERSIST"
	root := t.TempDir()
	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
			case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
				return jsonResp(503, fmt.Sprintf(`{"message":"proxy diagnostic: %s"}`, sentinel)), nil
			default:
				return jsonResp(404, `{"message":"not found"}`), nil
			}
		},
	}
	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
	r := newAuditRegistry(t, rt, root, cfg, false)
	ctx := WithConsentSession(context.Background(), "mcp:test-m10")

	prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !isErr || answerStatus(prevText) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, prevText)
	}
	if _, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)}); !isErr {
		t.Fatal("expected 503 error")
	}

	raw, err := os.ReadFile(k8sUpgradeReceiptPath(root, "k8s_upgrade", upgradeClusterID))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte(sentinel)) {
		t.Fatalf("receipt bytes contain raw 503 sentinel text: %s", string(raw))
	}
	var rec k8sUpgradeReceipt
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.LastHTTPStatus != 503 || rec.LastErrorCode != clerrors.CodeAPIError {
		t.Fatalf("want status=503 code=API_ERROR, got status=%d code=%q (%s)", rec.LastHTTPStatus, rec.LastErrorCode, string(raw))
	}
}

// MEDIUM-11: Lock file count stays bounded across many distinct missing targets.
func TestK8sUpgrade_LockFileCountBoundedAcrossMissingTargets(t *testing.T) {
	root := t.TempDir()
	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			return jsonResp(404, `{"message":"not found"}`), nil
		},
	}
	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
	r := newAuditRegistry(t, rt, root, cfg, false)

	const missingTargets = 80
	for i := 0; i < missingTargets; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-%012d", i+1)
		_, _ = r.handlers["k8s_upgrade"](context.Background(), map[string]any{"cluster_id": id, "version": "v1.32.1"})
	}
	entries, err := os.ReadDir(k8sUpgradeReceiptDir(root))
	if err != nil {
		t.Fatal(err)
	}
	lockFiles := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".lock") {
			lockFiles++
		}
	}
	if lockFiles == 0 || lockFiles > k8sUpgradeLockStripes {
		t.Fatalf("lock file count = %d, want 1..%d (bounded across %d distinct missing targets)", lockFiles, k8sUpgradeLockStripes, missingTargets)
	}
}

// MEDIUM-12: Key rotation within the same service account allows receipt
// recovery while requiring fresh consent for a new write; a different service
// account is refused.
func TestK8sUpgrade_SameServiceAccountKeyRotationRecoveryRequiresFreshConsent(t *testing.T) {
	w := defaultUpgradeWorld()
	w.opRuns = true
	root := t.TempDir()
	faultToolsIsolate(t)
	prevTransport := httpretry.DefaultBase
	httpretry.DefaultBase = w
	prevFirst := opWaitFirstDelay
	opWaitFirstDelay = time.Millisecond
	prevWait := upgradeWait
	upgradeWait = 1
	t.Cleanup(func() {
		httpretry.DefaultBase = prevTransport
		opWaitFirstDelay = prevFirst
		upgradeWait = prevWait
	})

	var mu sync.Mutex
	curKey := "key-alpha"
	curSA := "sa-shared-1"
	newReg := func() *Registry {
		r := New(func(map[string]any) (*engine.Engine, error) {
			mu.Lock()
			k, sa := curKey, curSA
			mu.Unlock()
			return &engine.Engine{
				Config:   config.Config{ProjectID: "proj-1", Region: "ru.AZ-1", KeyID: k, Secret: "secret-" + k, ServiceAccountID: sa},
				Auth:     staticToken{},
				StateDir: root,
				Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		r.SetStateDir(root)
		return r
	}

	r := newReg()
	ctx := WithConsentSession(context.Background(), "mcp:test-m12")

	// 1. Start upgrade under sa-shared-1 / key-alpha.
	prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8"})
	if !isErr || answerStatus(prevText) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, prevText)
	}
	if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8", "confirmed": true, "preview_id": previewIDOf(t, prevText)}); isErr || answerStatus(text) != "upgrading" {
		t.Fatalf("start: err=%v %s", isErr, text)
	}

	// 2. Rotate key within the SAME service account -> recovery succeeds!
	mu.Lock()
	curKey = "key-beta"
	mu.Unlock()
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8"})
	if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "op-upg-1") {
		t.Fatalf("same-SA rotated key recovery: want upgrading with op-upg-1, got err=%v %s", isErr, text)
	}

	// 3. Different service account -> recovery refused!
	mu.Lock()
	curKey = "key-gamma"
	curSA = "sa-other-2"
	mu.Unlock()
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8"})
	if !isErr || answerStatus(text) != "confirmation_required" || strings.Contains(text, "op-upg-1") {
		t.Fatalf("different SA must be refused by safeRetryStop: err=%v %s", isErr, text)
	}

	// 4. Switch back to sa-shared-1 / key-beta, complete v1.31.8, then request v1.32.1 with confirmed=true:
	//    must clear old receipt AND still require fresh preview under key-beta (0 extra POST until confirmed again).
	mu.Lock()
	curKey = "key-beta"
	curSA = "sa-shared-1"
	mu.Unlock()
	w.mu.Lock()
	w.opRuns = false
	w.clusterStatus = poolRunning
	w.clusterVersion = "v1.31.8"
	w.mu.Unlock()

	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
	if !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("new write under rotated key must require fresh preview: err=%v %s", isErr, text)
	}
	if w.postCount() != 1 {
		t.Fatalf("posts=%d, want 1 (fresh consent required before second POST)", w.postCount())
	}
}

// MEDIUM-13: File/dir sync errors on initial receipt publication must abort
// with 0 POST; sync errors on updating receipt to accepted must report save error.
func TestK8sUpgrade_ReceiptSyncFailuresPreventPostAndReportSaveError(t *testing.T) {
	for _, kind := range []string{"initial_file_sync", "initial_dir_sync"} {
		t.Run(kind, func(t *testing.T) {
			w := defaultUpgradeWorld()
			r, root := newUpgradeTestRegistry(t, w)
			ctx := WithConsentSession(context.Background(), "mcp:m13-"+kind)

			prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}

			if kind == "initial_file_sync" {
				prev := k8sUpgradeSyncFile
				k8sUpgradeSyncFile = func(*os.File) error { return errors.New("file sync boom") }
				t.Cleanup(func() { k8sUpgradeSyncFile = prev })
			} else {
				prev := k8sUpgradeSyncDir
				k8sUpgradeSyncDir = func(string) error { return errors.New("dir sync boom") }
				t.Cleanup(func() { k8sUpgradeSyncDir = prev })
			}

			text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if !isErr || answerReason(text) != clerrors.CodeConfigInvalid {
				t.Fatalf("%s: want CONFIG_INVALID, got err=%v reason=%s %s", kind, isErr, answerReason(text), text)
			}
			if w.postCount() != 0 {
				t.Fatalf("%s: posts=%d, want 0", kind, w.postCount())
			}
			if _, found, _ := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); found {
				t.Fatalf("%s: failed initial publication must not leave a pending receipt", kind)
			}
		})
	}
	for _, kind := range []string{"accepted_file_sync", "accepted_dir_sync"} {
		t.Run(kind, func(t *testing.T) {
			w := defaultUpgradeWorld()
			w.opRuns = true
			r, _ := newUpgradeTestRegistry(t, w)
			ctx := WithConsentSession(context.Background(), "mcp:m13-"+kind)

			prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}

			if kind == "accepted_file_sync" {
				var calls atomic.Int32
				prev := k8sUpgradeSyncFile
				k8sUpgradeSyncFile = func(f *os.File) error {
					if calls.Add(1) >= 2 {
						return errors.New("accepted file sync boom")
					}
					return f.Sync()
				}
				t.Cleanup(func() { k8sUpgradeSyncFile = prev })
			} else {
				var calls atomic.Int32
				prev := k8sUpgradeSyncDir
				k8sUpgradeSyncDir = func(dir string) error {
					if calls.Add(1) >= 2 {
						return errors.New("accepted dir sync boom")
					}
					return config.SyncDir(dir)
				}
				t.Cleanup(func() { k8sUpgradeSyncDir = prev })
			}

			text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if !isErr || answerReason(text) != clerrors.CodeConfigInvalid || !strings.Contains(text, "receipt_save_error") || !strings.Contains(text, "op-upg-1") {
				t.Fatalf("%s: want CONFIG_INVALID + receipt_save_error + op-upg-1, got err=%v reason=%s %s", kind, isErr, answerReason(text), text)
			}
		})
	}
}

// MEDIUM-14: Failure to remove receipt after a definite refusal (429) must be
// reported alongside the original refusal with a safe machine reason (no raw path),
// and keep the receipt blocked until authoritative platform outcome (no blind second POST).
func TestK8sUpgrade_ReceiptRemoveFailureReportedAndRecoverable(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	prevClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = prevClock })

	w := defaultUpgradeWorld()
	w.postStatus = http.StatusTooManyRequests
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:test-m14")

	prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !isErr || answerStatus(prevText) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, prevText)
	}

	failRemove := true
	prevRemove := k8sUpgradeRemoveHook
	k8sUpgradeRemoveHook = func(path string) error {
		if failRemove {
			return fmt.Errorf("remove %s: %w", path, os.ErrPermission)
		}
		return os.Remove(path)
	}
	t.Cleanup(func() { k8sUpgradeRemoveHook = prevRemove })

	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
	if !isErr || answerReason(text) != clerrors.CodeAPIRateLimited {
		t.Fatalf("want original API_RATE_LIMITED, got err=%v reason=%s %s", isErr, answerReason(text), text)
	}
	var rmResp map[string]any
	_ = json.Unmarshal([]byte(text), &rmResp)
	if rmResp["receipt_remove_error"] != "permission_denied" {
		t.Fatalf("must surface safe receipt_remove_error alongside 429 refusal: %s", text)
	}
	if strings.Contains(text, root) {
		t.Fatalf("receipt_remove_error must not leak absolute path %q: %s", root, text)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || !found {
		t.Fatalf("pending receipt remains on disk after remove failure: found=%v err=%v", found, err)
	}

	// Elapsed time alone must NOT unlock retry_confirmation or send a second POST.
	failRemove = false
	w.mu.Lock()
	w.postStatus = 0
	w.mu.Unlock()
	now = now.Add(30 * time.Minute)
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
	if !isErr || answerStatus(text) != "confirmation_required" || strings.Contains(text, "retry_confirmation") || w.postCount() != 1 {
		t.Fatalf("must remain blocked without timer-based retry: err=%v posts=%d %s", isErr, w.postCount(), text)
	}

	// Authoritative platform completion clears the receipt cleanly with 0 extra POST.
	w.mu.Lock()
	w.clusterVersion = "v1.32.1"
	w.mu.Unlock()
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if isErr || answerStatus(text) != "already_upgraded" || w.postCount() != 1 {
		t.Fatalf("authoritative completion: want already_upgraded and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || found {
		t.Fatalf("receipt should be cleared after authoritative completion: found=%v err=%v", found, err)
	}
}

// LOW-1: SemVer grammar rejects leading zeroes (v01.32.1, v1.32.1-01) before
// any HTTP request while accepting prerelease identifiers with hyphens (v1.32.1-rc-1).
func TestK8sUpgrade_VersionGrammarExamplesBeforeHTTP(t *testing.T) {
	for _, bad := range []string{"v01.32.1", "v1.32.1-01"} {
		t.Run("reject_"+bad, func(t *testing.T) {
			w := defaultUpgradeWorld()
			r, _ := newUpgradeTestRegistry(t, w)
			text, isErr := r.handlers["k8s_upgrade"](context.Background(), map[string]any{"cluster_id": upgradeClusterID, "version": bad})
			if !isErr || answerReason(text) != clerrors.CodeUsage {
				t.Fatalf("%s: want USAGE, got err=%v reason=%s %s", bad, isErr, answerReason(text), text)
			}
			if w.getCount() != 0 || w.postCount() != 0 {
				t.Fatalf("%s: expected 0 HTTP calls, got gets=%d posts=%d", bad, w.getCount(), w.postCount())
			}
		})
	}
	t.Run("accept_v1.32.1-rc-1", func(t *testing.T) {
		w := defaultUpgradeWorld()
		w.clusterAvail = []string{"v1.32.1-rc-1"}
		r, _ := newUpgradeTestRegistry(t, w)
		text, isErr := r.handlers["k8s_upgrade"](context.Background(), map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1-rc-1"})
		if !isErr || answerStatus(text) != "confirmation_required" {
			t.Fatalf("v1.32.1-rc-1: want confirmation_required preview, got err=%v %s", isErr, text)
		}
		if w.getCount() == 0 {
			t.Fatal("v1.32.1-rc-1 should pass syntax validation and reach GET")
		}
	})
}

// LOW-4: k8s_nodepool_get must mark cluster_id, upgrade_info and upgrade_versions
// inside _untrusted in the actual response.
func TestK8sNodePoolGet_MarksClusterIDUntrusted(t *testing.T) {
	w := defaultUpgradeWorldFor("k8s_nodepool_upgrade")
	w.poolDesired = "v1.32.1"
	w.poolPhase = "NODE_POOL_UPGRADE_PHASE_RUNNING"
	r, _ := newUpgradeTestRegistry(t, w)

	text, isErr := r.handlers["k8s_nodepool_get"](context.Background(), map[string]any{"nodepool_id": upgradePoolID})
	if isErr {
		t.Fatalf("k8s_nodepool_get failed: %s", text)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatal(err)
	}
	untrusted := stringList(m["_untrusted"])
	for _, field := range []string{"cluster_id", "upgrade_info", "upgrade_versions"} {
		if !slices.Contains(untrusted, field) {
			t.Errorf("_untrusted=%v missing %q (full response: %s)", untrusted, field, text)
		}
	}
}

// =============================================================================
// Round-2 Regression Tests (HIGH-2, HIGH-3, M1, M3, M5, M6, M7, M8+M12, M14,
// snapshot ID mismatch, and home-path disclosure).
// =============================================================================

// R2 HIGH-2: Even AFTER a valid preview was shown for an allowed project,
// if the fresh resource card diverges to another project or loses its owner
// before execution, confirmed=true + valid preview_id MUST refuse with 0 POST
// for both cluster and node pool.
func TestK8sUpgrade_R2_High2_PostPreviewOwnerDriftAndEmptyOwnerRefused(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, driftMode := range []string{"foreign_project", "empty_owner"} {
			t.Run(tool+"_"+driftMode, func(t *testing.T) {
				root := t.TempDir()
				var clusterGets atomic.Int32
				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
							n := clusterGets.Add(1)
							// Preview call:
							//   GET 1 (boundToProjects) -> auditProjUUID1
							//   GET 2 (planner snapshot) -> auditProjUUID1
							// Confirm call:
							//   GET 3 (boundToProjects) -> auditProjUUID1 (admits!)
							//   GET 4+ (k8sUpgradeReview / planner) -> drifted or empty owner!
							proj := auditProjUUID1
							if n >= 4 {
								if driftMode == "foreign_project" {
									proj = auditProjUUID2
								} else {
									proj = ""
								}
							}
							ver := "v1.31.4"
							if tool == "k8s_nodepool_upgrade" {
								ver = "v1.32.1"
							}
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, proj, ver)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
						case r.Method == http.MethodPost:
							return jsonResp(200, fmt.Sprintf(`{"id":"op-should-not-run","resourceId":%q,"done":true}`, upgradeClusterID)), nil
						default:
							return jsonResp(404, `{"message":"unexpected"}`), nil
						}
					},
				}
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
				r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)

				idKey, idVal := "cluster_id", upgradeClusterID
				if tool == "k8s_nodepool_upgrade" {
					idKey, idVal = "nodepool_id", upgradePoolID
				}
				ctx := WithConsentSession(context.Background(), "mcp:r2-high2")

				// 1. Valid preview succeeds and issues preview_id.
				prevText, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerStatus(prevText) != "confirmation_required" {
					t.Fatalf("valid preview: want confirmation_required, got err=%v %s", isErr, prevText)
				}
				pid := previewIDOf(t, prevText)

				// 2. Confirm with valid preview_id, but fresh owner drifted/vanished -> refusal & 0 POST!
				text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": pid})
				wantReason := clerrors.CodeNotFound
				if driftMode == "empty_owner" {
					wantReason = clerrors.CodeConfigInvalid
				}
				if !isErr || answerReason(text) != wantReason {
					t.Fatalf("%s/%s: want %s, got err=%v reason=%s %s", tool, driftMode, wantReason, isErr, answerReason(text), text)
				}
				if rt.postCount() != 0 {
					t.Fatalf("%s/%s: sent %d POST(s), want 0", tool, driftMode, rt.postCount())
				}
			})
		}
	}
}

// R2 HIGH-3: After restart, repeating upgrade returns operation_id and must
// populate the full verified (project, subject) in ops cache so the original
// subject reads k8s_operation while a different subject is refused BEFORE GET.
func TestK8sUpgrade_R2_High3_RestartRepeatUpgradePreservesOperationOwnerSubject(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			idKey, idVal := "cluster_id", upgradeClusterID
			if tool == "k8s_nodepool_upgrade" {
				idKey, idVal = "nodepool_id", upgradePoolID
			}
			var mu sync.Mutex
			started := false
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					isStarted := started
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						st := poolRunning
						ver := "v1.31.4"
						ui := ""
						if tool == "k8s_nodepool_upgrade" {
							ver = "v1.32.1"
						} else if isStarted {
							st = k8sStatusUpgrading
							ui = `,"upgradeInfo":{"desiredVersion":"v1.32.1","phase":"CLUSTER_UPGRADE_PHASE_RUNNING"}`
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":%q,"projectId":%q,"controlPlane":{"version":%q%s},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, st, auditProjUUID1, ver, ui)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						st := poolRunning
						ui := ""
						if isStarted {
							st = k8sStatusUpgrading
							ui = `,"upgradeInfo":{"desiredVersion":"v1.32.1","phase":"NODE_POOL_UPGRADE_PHASE_RUNNING"}`
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":%q%s,"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID, st, ui)), nil
					case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
						mu.Lock()
						started = true
						mu.Unlock()
						return jsonResp(200, fmt.Sprintf(`{"id":"op-restart-h3","resourceId":%q,"done":false}`, idVal)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-restart-h3":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-restart-h3","resourceId":%q,"done":false}`, idVal)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// 1. Start upgrade in Process 1 under key-owner.
			ownerCfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-owner", Secret: "sec-owner", ServiceAccountID: "sa-owner"}
			r1 := newAuditRegistry(t, rt, root, ownerCfg, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:h3-p1")
			prevText, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}
			text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "op-restart-h3") {
				t.Fatalf("start: err=%v %s", isErr, text)
			}

			// 2. Process 2 (restart): dynamic key provider (as in evo mcp HTTP/stdio).
			var keyMu sync.Mutex
			curCfg := ownerCfg
			r2 := New(func(over map[string]any) (*engine.Engine, error) {
				keyMu.Lock()
				c := curCfg
				keyMu.Unlock()
				if p, _ := over["ProjectID"].(string); p != "" {
					c.ProjectID = p
				}
				if projectscope.Canonical(c.ProjectID) != auditProjUUID1 {
					return nil, clerrors.Wrap(clerrors.CodeConfigInvalid, "project not allowed", "", ErrProjectNotAllowed)
				}
				return &engine.Engine{
					Config:   c,
					Auth:     staticToken{},
					StateDir: root,
					Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
				}, nil
			})
			r2.SetStateDir(root)
			r2.SetProjectPolicy(projectscope.New([]string{auditProjUUID1}))

			// Repeat upgrade in Process 2 returns op-restart-h3 and populates ops cache.
			text, isErr = r2.handlers[tool](WithConsentSession(context.Background(), "mcp:h3-p2"), map[string]any{idKey: idVal, "version": "v1.32.1"})
			if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "op-restart-h3") {
				t.Fatalf("restarted repeat upgrade: err=%v %s", isErr, text)
			}

			// Original subject reads k8s_operation successfully.
			opGetsBefore := rt.getsMatching("/v3/operations/op-restart-h3")
			opText, opErr := r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-restart-h3"})
			if opErr {
				t.Fatalf("original subject k8s_operation failed: %s", opText)
			}
			if rt.getsMatching("/v3/operations/op-restart-h3") != opGetsBefore+1 {
				t.Fatalf("expected 1 GET for original subject")
			}

			// Different subject on the SAME restarted registry MUST be refused BEFORE GET /v3/operations/...
			keyMu.Lock()
			curCfg = config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-foreign", Secret: "sec-foreign", ServiceAccountID: "sa-foreign"}
			keyMu.Unlock()
			opGetsBeforeForeign := rt.getsMatching("/v3/operations/op-restart-h3")
			opText, opErr = r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-restart-h3"})
			if !opErr || answerReason(opText) != clerrors.CodeConfigInvalid {
				t.Fatalf("foreign subject after repeat upgrade must be refused CONFIG_INVALID: err=%v %s", opErr, opText)
			}
			if rt.getsMatching("/v3/operations/op-restart-h3") != opGetsBeforeForeign {
				t.Fatalf("foreign subject reached GET /v3/operations/! gets before=%d after=%d", opGetsBeforeForeign, rt.getsMatching("/v3/operations/op-restart-h3"))
			}
		})
	}
}

// R2 M1: When cloud already shows active upgrade to the receipt's target version,
// a reader requesting a DIFFERENT version must still persist accepted on disk
// BEFORE returning USAGE (so the receipt never stays unknown).
func TestK8sUpgrade_R2_M1_PersistsAcceptedBeforeDifferentReaderVersion(t *testing.T) {
	w := defaultUpgradeWorld()
	w.postStatus = http.StatusServiceUnavailable
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:r2-m1")

	prevText, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8"})
	if !isErr || answerStatus(prevText) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, prevText)
	}
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
	if !isErr || !strings.Contains(text, `"outcome": "unknown"`) {
		t.Fatalf("503 initial send: want unknown outcome, got err=%v %s", isErr, text)
	}
	rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found || rec.State != k8sUpgradeReceiptUnknown {
		t.Fatalf("expected unknown receipt, got found=%v err=%v rec=%+v", found, err, rec)
	}

	// Cloud now shows UPGRADING to v1.31.8 (receipt's target), while reader asks for v1.32.1.
	w.mu.Lock()
	w.clusterStatus = k8sStatusUpgrading
	w.clusterDesired = "v1.31.8"
	w.mu.Unlock()

	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !isErr || answerReason(text) != clerrors.CodeUsage {
		t.Fatalf("different target while upgrading: want USAGE, got err=%v reason=%s %s", isErr, answerReason(text), text)
	}
	rec, found, err = loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found || rec.State != k8sUpgradeReceiptAccepted {
		t.Fatalf("receipt must be persisted as accepted even when reader requested a different version: found=%v err=%v rec=%+v", found, err, rec)
	}
	if w.postCount() != 1 {
		t.Fatalf("posts=%d, want 1", w.postCount())
	}
}

// R2 M3: Empty resourceId in operation responses (POST and GET) must never be
// treated as matching the target or allowed to complete/clear the receipt.
func TestK8sUpgrade_R2_M3_EmptyResourceIDRefused(t *testing.T) {
	t.Run("empty_resourceId_on_GET_keeps_receipt", func(t *testing.T) {
		root := t.TempDir()
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
					return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
					return jsonResp(200, fmt.Sprintf(`{"id":"op-empty-res","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-empty-res":
					// Empty resourceId!
					return jsonResp(200, `{"id":"op-empty-res","done":true}`), nil
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
		r := newAuditRegistry(t, rt, root, cfg, false)
		ctx := WithConsentSession(context.Background(), "mcp:r2-m3-get")

		prevText, _ := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if !isErr || answerReason(text) != clerrors.CodeAPIError {
			t.Fatalf("empty resourceId on GET op: want API_ERROR, got err=%v reason=%s %s", isErr, answerReason(text), text)
		}
		if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || !found {
			t.Fatalf("receipt must be preserved when operation GET omits resourceId: found=%v err=%v", found, err)
		}
		// Recovery retry must also reject empty resourceId and keep receipt.
		text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		if !isErr || answerStatus(text) != "confirmation_required" {
			t.Fatalf("recovery with empty resourceId: want blocked confirmation_required, got err=%v %s", isErr, text)
		}
		if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || !found {
			t.Fatalf("receipt must remain on disk after recovery empty resourceId: found=%v err=%v", found, err)
		}
	})

	t.Run("empty_resourceId_on_POST_treated_as_ambiguous_not_accepted", func(t *testing.T) {
		root := t.TempDir()
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
					return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
					return jsonResp(200, `{"id":"op-no-res","done":true}`), nil
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
		r := newAuditRegistry(t, rt, root, cfg, false)
		ctx := WithConsentSession(context.Background(), "mcp:r2-m3-post")

		prevText, _ := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if !isErr || answerReason(text) != clerrors.CodeAPIError {
			t.Fatalf("empty resourceId on POST op: want API_ERROR, got err=%v reason=%s %s", isErr, answerReason(text), text)
		}
		rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
		if err != nil || !found || rec.State != k8sUpgradeReceiptUnknown {
			t.Fatalf("receipt must stay unknown when POST op omits resourceId: found=%v err=%v rec=%+v", found, err, rec)
		}
	})
}

// R2 M5: Invalid type or JSON null in versionUpgrade.upgradeAvailable must fail
// explicitly with API_ERROR before consent (0 POST) for both cluster and pool.
func TestK8sUpgrade_R2_M5_InvalidOrNullUpgradeAvailableIsAPIError(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, tc := range []struct {
			name   string
			vuJSON string
		}{
			{"null", `{"upgradeAvailable":null,"availableVersions":["v1.32.1"]}`},
			{"string_false", `{"upgradeAvailable":"false","availableVersions":["v1.32.1"]}`},
			{"number_zero", `{"upgradeAvailable":0,"availableVersions":["v1.32.1"]}`},
		} {
			t.Run(tool+"_"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
							ver := "v1.31.4"
							vu := tc.vuJSON
							if tool == "k8s_nodepool_upgrade" {
								ver = "v1.32.1"
								vu = `{"upgradeAvailable":true,"availableVersions":[]}`
							}
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":%s}`, upgradeClusterID, auditProjUUID1, ver, vu)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":%s}`, upgradePoolID, upgradeClusterID, tc.vuJSON)), nil
						default:
							return jsonResp(500, `{"message":"unexpected"}`), nil
						}
					},
				}
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
				r := newAuditRegistry(t, rt, root, cfg, false)
				idKey, idVal := "cluster_id", upgradeClusterID
				if tool == "k8s_nodepool_upgrade" {
					idKey, idVal = "nodepool_id", upgradePoolID
				}
				text, isErr := r.handlers[tool](WithConsentSession(context.Background(), "mcp:r2-m5"), map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerReason(text) != clerrors.CodeAPIError || answerStatus(text) == "confirmation_required" {
					t.Fatalf("%s/%s: want API_ERROR before consent, got err=%v reason=%s %s", tool, tc.name, isErr, answerReason(text), text)
				}
				if rt.postCount() != 0 {
					t.Fatalf("posts=%d, want 0", rt.postCount())
				}
			})
		}
	}
}

// R2 M6: Missing required version AND JSON null version in bound MCP must fail
// with USAGE BEFORE any owner GET or POST (0 GET, 0 POST) for both commands.
func TestK8sUpgrade_R2_M6_MissingAndNullVersionRejectedBeforeOwnerLookup(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		idKey, idVal := "cluster_id", upgradeClusterID
		if tool == "k8s_nodepool_upgrade" {
			idKey, idVal = "nodepool_id", upgradePoolID
		}
		cases := []struct {
			name string
			args map[string]any
		}{
			{"missing_version", map[string]any{idKey: idVal}},
			{"missing_version_confirmed", map[string]any{idKey: idVal, "confirmed": true}},
			{"null_version", map[string]any{idKey: idVal, "version": nil}},
			{"null_version_confirmed", map[string]any{idKey: idVal, "version": nil, "confirmed": true}},
		}
		for _, tc := range cases {
			t.Run(tool+"_"+tc.name, func(t *testing.T) {
				root := t.TempDir()
				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						return jsonResp(500, `{"message":"must not be called"}`), nil
					},
				}
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
				r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)

				text, isErr := r.handlers[tool](context.Background(), tc.args)
				if !isErr || answerReason(text) != clerrors.CodeUsage {
					t.Fatalf("%s/%s: want USAGE, got err=%v reason=%s %s", tool, tc.name, isErr, answerReason(text), text)
				}
				if rt.getCount() != 0 || rt.postCount() != 0 {
					t.Fatalf("%s/%s: want 0 GET and 0 POST, got gets=%d posts=%d", tool, tc.name, rt.getCount(), rt.postCount())
				}
			})
		}
	}
}

// R2 M7: With an already-cancelled context, final receipt cleanup must NOT spin
// up a 2-second WithoutCancel timeout waiting on a held lock: it must return
// context.Canceled directly (not context.DeadlineExceeded from a 2s fallback).
func TestK8sUpgrade_R2_M7_CancelledContextCleanupDoesNotBlockTwoSeconds(t *testing.T) {
	root := t.TempDir()
	lock, err := lockK8sUpgradeTarget(context.Background(), root, "k8s_upgrade", upgradeClusterID)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()

	cancelledCtx, cancel := context.WithCancel(context.Background())
	cancel()

	rmErr := removeK8sUpgradeReceiptIfMatch(cancelledCtx, root, "k8s_upgrade", upgradeClusterID, "rec-1", false)
	if !errors.Is(rmErr, context.Canceled) || errors.Is(rmErr, context.DeadlineExceeded) {
		t.Fatalf("want immediate context.Canceled (not 2s DeadlineExceeded), got %v", rmErr)
	}
}

// R2 M8 + M12: After key rotation within the SAME service account AND server
// restart in --allow-project mode, direct k8s_operation succeeds for the rotated
// key of the same SA, while a different SA is refused BEFORE GET /v3/operations/.
func TestK8sUpgrade_R2_M8_M12_KeyRotationSameServiceAccountAndRestartAllowsOperationRead(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			idKey, idVal := "cluster_id", upgradeClusterID
			if tool == "k8s_nodepool_upgrade" {
				idKey, idVal = "nodepool_id", upgradePoolID
			}
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						ver := "v1.31.4"
						if tool == "k8s_nodepool_upgrade" {
							ver = "v1.32.1"
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
					case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
						return jsonResp(200, fmt.Sprintf(`{"id":"op-rot-1","resourceId":%q,"done":false}`, idVal)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-rot-1":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-rot-1","resourceId":%q,"done":false}`, idVal)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// 1. Start upgrade in Process 1 under SA-1 / key-v1.
			cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v1", Secret: "secret-v1", ServiceAccountID: "sa-shared-1"}
			r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:r2-m12-p1")
			prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "op-rot-1") {
				t.Fatalf("start under key-v1: err=%v %s", isErr, text)
			}

			// 2. Rotate key of SAME SA-1 to key-v2/secret-v2 AND restart server (fresh Registry).
			cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v2", Secret: "secret-v2", ServiceAccountID: "sa-shared-1"}
			r2 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
			opText, opErr := r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-rot-1"})
			if opErr {
				t.Fatalf("k8s_operation after same-SA key rotation + restart failed: %s", opText)
			}

			// 3. Different SA after restart MUST be refused BEFORE GET /v3/operations/op-rot-1.
			cfgOther := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-other", Secret: "secret-other", ServiceAccountID: "sa-other-2"}
			rOther := newAuditRegistry(t, rt, root, cfgOther, true, auditProjUUID1)
			getsBefore := rt.getsMatching("/v3/operations/op-rot-1")
			opText, opErr = rOther.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-rot-1"})
			if !opErr || answerReason(opText) != clerrors.CodeConfigInvalid {
				t.Fatalf("different SA must be refused CONFIG_INVALID: err=%v %s", opErr, opText)
			}
			if rt.getsMatching("/v3/operations/op-rot-1") != getsBefore {
				t.Fatalf("different SA reached GET /v3/operations/: before=%d after=%d", getsBefore, rt.getsMatching("/v3/operations/op-rot-1"))
			}
		})
	}
}

// R2 M14: Preserve BOTH primary and cleanup failure causes (and 0 POST) on:
// (a) cancellation after receipt creation before POST when cleanup fails;
// (b) failed initial receipt publication (sync error) when cleanup fails.
func TestK8sUpgrade_R2_M14_CancelBeforePostAndPublishFailurePreserveBothCauses(t *testing.T) {
	t.Run("cancel_after_receipt_before_post_and_remove_error", func(t *testing.T) {
		w := defaultUpgradeWorld()
		r, _ := newUpgradeTestRegistry(t, w)
		sessCtx := WithConsentSession(context.Background(), "mcp:r2-m14-cancel")
		prevText, _ := r.handlers["k8s_upgrade"](sessCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		pid := previewIDOf(t, prevText)

		callCtx, cancel := context.WithCancel(sessCtx)
		defer cancel()

		prevDirSync := k8sUpgradeSyncDir
		k8sUpgradeSyncDir = func(dir string) error {
			// Receipt file has just been created and synced; cancel right before POST!
			cancel()
			return config.SyncDir(dir)
		}
		t.Cleanup(func() { k8sUpgradeSyncDir = prevDirSync })

		prevRemove := k8sUpgradeRemoveHook
		k8sUpgradeRemoveHook = func(path string) error {
			return fmt.Errorf("remove %s: %w", path, os.ErrPermission)
		}
		t.Cleanup(func() { k8sUpgradeRemoveHook = prevRemove })

		text, isErr := r.handlers["k8s_upgrade"](callCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": pid})
		if !isErr {
			t.Fatalf("expected error, got %s", text)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		if m["receipt_remove_error"] != "permission_denied" {
			t.Fatalf("must preserve receipt_remove_error alongside cancellation: %s", text)
		}
		if !strings.Contains(strings.ToLower(stringArg(m, "error")), "cancel") {
			t.Fatalf("must preserve cancellation error cause: %s", text)
		}
		if w.postCount() != 0 {
			t.Fatalf("posts=%d, want 0", w.postCount())
		}
	})

	t.Run("initial_publish_sync_error_and_remove_error", func(t *testing.T) {
		w := defaultUpgradeWorld()
		r, _ := newUpgradeTestRegistry(t, w)
		ctx := WithConsentSession(context.Background(), "mcp:r2-m14-pub")
		prevText, _ := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		pid := previewIDOf(t, prevText)

		prevSync := k8sUpgradeSyncFile
		k8sUpgradeSyncFile = func(*os.File) error { return errors.New("injected disk sync error") }
		t.Cleanup(func() { k8sUpgradeSyncFile = prevSync })

		prevRemove := k8sUpgradeRemoveHook
		k8sUpgradeRemoveHook = func(path string) error { return fmt.Errorf("remove %s: %w", path, os.ErrPermission) }
		t.Cleanup(func() { k8sUpgradeRemoveHook = prevRemove })

		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": pid})
		if !isErr || answerReason(text) != clerrors.CodeConfigInvalid {
			t.Fatalf("want CONFIG_INVALID, got err=%v reason=%s %s", isErr, answerReason(text), text)
		}
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		if m["receipt_save_error"] != "state_io_error" || m["receipt_remove_error"] != "permission_denied" {
			t.Fatalf("must preserve both receipt_save_error and receipt_remove_error: %s", text)
		}
		if w.postCount() != 0 {
			t.Fatalf("posts=%d, want 0", w.postCount())
		}
	})
}

// R2 Additional Finding 1: Mismatched or missing id in cluster, node pool, or
// parent cluster responses must be rejected before preview, POST, and success.
func TestK8sUpgrade_R2_Add1_SnapshotIDMismatchRejected(t *testing.T) {
	const wrongUUID = "99999999-9999-4999-8999-999999999999"

	cases := []struct {
		name      string
		tool      string
		clusterID string
		poolID    string
	}{
		{"cluster_wrong_id", "k8s_upgrade", wrongUUID, upgradePoolID},
		{"cluster_empty_id", "k8s_upgrade", "", upgradePoolID},
		{"pool_wrong_id", "k8s_nodepool_upgrade", upgradeClusterID, wrongUUID},
		{"pool_empty_id", "k8s_nodepool_upgrade", upgradeClusterID, ""},
		{"parent_cluster_wrong_id", "k8s_nodepool_upgrade", wrongUUID, upgradePoolID},
		{"parent_cluster_empty_id", "k8s_nodepool_upgrade", "", upgradePoolID},
	}
	for _, tc := range cases {
		t.Run(tc.name+"_before_preview", func(t *testing.T) {
			root := t.TempDir()
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						ver := "v1.31.4"
						if tc.tool == "k8s_nodepool_upgrade" {
							ver = "v1.32.1"
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, tc.clusterID, auditProjUUID1, ver)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, tc.poolID, upgradeClusterID)), nil
					default:
						return jsonResp(500, `{"message":"unexpected"}`), nil
					}
				},
			}
			cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
			r := newAuditRegistry(t, rt, root, cfg, false)
			idKey, idVal := "cluster_id", upgradeClusterID
			if tc.tool == "k8s_nodepool_upgrade" {
				idKey, idVal = "nodepool_id", upgradePoolID
			}
			text, isErr := r.handlers[tc.tool](WithConsentSession(context.Background(), "mcp:r2-add1"), map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerReason(text) != clerrors.CodeAPIError || answerStatus(text) == "confirmation_required" {
				t.Fatalf("%s: want API_ERROR before preview, got err=%v reason=%s %s", tc.name, isErr, answerReason(text), text)
			}
			if rt.postCount() != 0 {
				t.Fatalf("%s: posts=%d, want 0", tc.name, rt.postCount())
			}
		})
	}

	// Post-completion read returning mismatched cluster id must NOT report upgraded or clear receipt.
	t.Run("mismatch_on_post_completion_read_never_claims_upgraded", func(t *testing.T) {
		root := t.TempDir()
		var posted atomic.Bool
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
					if posted.Load() {
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"wrong","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.32.1"},"versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, wrongUUID, auditProjUUID1)), nil
					}
					return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
					posted.Store(true)
					return jsonResp(200, fmt.Sprintf(`{"id":"op-add1","resourceId":%q,"done":true}`, upgradeClusterID)), nil
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
		r := newAuditRegistry(t, rt, root, cfg, false)
		ctx := WithConsentSession(context.Background(), "mcp:r2-add1-done")

		prevText, _ := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if isErr || answerStatus(text) == "upgraded" {
			t.Fatalf("mismatched post-completion card must NOT report upgraded: err=%v %s", isErr, text)
		}
		if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || !found {
			t.Fatalf("receipt must remain on disk when post-completion card id mismatched: found=%v err=%v", found, err)
		}
	})
}

// R2 Additional Finding 2 (LOW): receipt_save_error and receipt_remove_error
// must never leak the absolute home directory path in responses.
func TestK8sUpgrade_R2_Add2_ReceiptErrorsDoNotLeakHomeDirPath(t *testing.T) {
	const homeSentinel = "SECRET-HOME-DIR-MARKER-2927"
	root := t.TempDir() + "/" + homeSentinel
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("receipt_save_error_no_path_leak", func(t *testing.T) {
		w := defaultUpgradeWorld()
		w.opRuns = true
		r := upgradeRegistryWithDir(t, w, root, "k-1")
		ctx := WithConsentSession(context.Background(), "mcp:r2-low-save")
		prevText, _ := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})

		var calls atomic.Int32
		prevSync := k8sUpgradeSyncFile
		k8sUpgradeSyncFile = func(f *os.File) error {
			if calls.Add(1) >= 2 {
				return fmt.Errorf("sync %s/receipt.json: %w", root, os.ErrPermission)
			}
			return f.Sync()
		}
		t.Cleanup(func() { k8sUpgradeSyncFile = prevSync })

		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if !isErr || !strings.Contains(text, "receipt_save_error") {
			t.Fatalf("want error with receipt_save_error, got err=%v %s", isErr, text)
		}
		if strings.Contains(text, homeSentinel) {
			t.Fatalf("response leaked home directory marker %q: %s", homeSentinel, text)
		}
	})

	t.Run("receipt_remove_error_no_path_leak", func(t *testing.T) {
		w := defaultUpgradeWorld()
		w.postStatus = http.StatusTooManyRequests
		root2 := t.TempDir() + "/" + homeSentinel
		if err := os.MkdirAll(root2, 0o700); err != nil {
			t.Fatal(err)
		}
		r := upgradeRegistryWithDir(t, w, root2, "k-1")
		ctx := WithConsentSession(context.Background(), "mcp:r2-low-rm")
		prevText, _ := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})

		prevRemove := k8sUpgradeRemoveHook
		k8sUpgradeRemoveHook = func(path string) error {
			return fmt.Errorf("remove %s: %w", path, os.ErrPermission)
		}
		t.Cleanup(func() { k8sUpgradeRemoveHook = prevRemove })

		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
		if !isErr || !strings.Contains(text, "receipt_remove_error") {
			t.Fatalf("want error with receipt_remove_error, got err=%v %s", isErr, text)
		}
		if strings.Contains(text, homeSentinel) {
			t.Fatalf("response leaked home directory marker %q: %s", homeSentinel, text)
		}
	})
}

type namedStaticToken string

func (s namedStaticToken) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: string(s), ExpiresAt: clock.Now().Add(time.Hour)}, nil
}

// R3 HIGH-1: Ambiguous POST -> transient 404 on target resource GET -> old card
// at old version -> restart + fresh consent MUST keep unknown receipt intact
// and send strictly 1 POST total (both cluster and nodepool, CLI and --allow-project).
// Also checks that outside --allow-project, a mismatched or empty projectId on
// recovery never mutates/deletes the receipt and leaks no foreign card fields.
func TestK8sUpgrade_R3_High1_Transient404AndProjectCheckPreserveUnknownSinglePost(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, bound := range []bool{false, true} {
			mode := "cli"
			if bound {
				mode = "allow_project"
			}
			t.Run(tool+"_"+mode, func(t *testing.T) {
				root := t.TempDir()
				idKey, idVal := "cluster_id", upgradeClusterID
				if tool == "k8s_nodepool_upgrade" {
					idKey, idVal = "nodepool_id", upgradePoolID
				}
				var mu sync.Mutex
				postStatus := http.StatusServiceUnavailable
				target404 := false
				clusterVer := "v1.31.4"
				if tool == "k8s_nodepool_upgrade" {
					clusterVer = "v1.32.1"
				}
				poolVer := "v1.31.4"
				cardProj := auditProjUUID1
				cardName := "k8s-orig"

				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						mu.Lock()
						ps := postStatus
						is404 := target404
						cv, pv := clusterVer, poolVer
						proj, name := cardProj, cardName
						mu.Unlock()
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
							if tool == "k8s_upgrade" && is404 {
								return jsonResp(http.StatusNotFound, `{"message":"temporarily missing"}`), nil
							}
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":%q,"status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, name, proj, cv)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
							if tool == "k8s_nodepool_upgrade" && is404 {
								return jsonResp(http.StatusNotFound, `{"message":"temporarily missing"}`), nil
							}
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":%q,"zone":"ru.AZ-1","version":%q,"status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID, name, pv)), nil
						case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
							if ps != 0 {
								return jsonResp(ps, `{"message":"service unavailable"}`), nil
							}
							return jsonResp(200, fmt.Sprintf(`{"id":"op-second-forbidden","resourceId":%q,"done":true}`, idVal)), nil
						default:
							return jsonResp(404, `{"message":"unexpected"}`), nil
						}
					},
				}

				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-h1", Secret: "sec-h1", ServiceAccountID: "sa-h1"}
				var allowed []string
				if bound {
					allowed = []string{auditProjUUID1}
				}
				r1 := newAuditRegistry(t, rt, root, cfg, bound, allowed...)
				ctx1 := WithConsentSession(context.Background(), "mcp:r3-h1-1")

				// 1. Preview + confirmed POST -> 503 ambiguous -> unknown receipt created (1 POST).
				prevText, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerStatus(prevText) != "confirmation_required" {
					t.Fatalf("preview: err=%v %s", isErr, prevText)
				}
				text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
				if !isErr || rt.postCount() != 1 {
					t.Fatalf("503 ambiguous: want err and 1 POST, got err=%v posts=%d %s", isErr, rt.postCount(), text)
				}
				if rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found || rec.State != k8sUpgradeReceiptUnknown {
					t.Fatalf("want unknown receipt after 503: found=%v rec=%+v err=%v", found, rec, err)
				}

				// 2. Transient 404 on GET target resource -> MUST preserve receipt and stay unknown (0 extra POST).
				mu.Lock()
				postStatus = 0
				target404 = true
				mu.Unlock()
				text, isErr = r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if !isErr || rt.postCount() != 1 {
					t.Fatalf("during transient 404: want error and 1 POST total, got err=%v posts=%d %s", isErr, rt.postCount(), text)
				}
				if !bound && answerStatus(text) != "confirmation_required" {
					t.Fatalf("cli transient 404 must stay blocked unknown confirmation_required: %s", text)
				}
				if rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found || rec.State != k8sUpgradeReceiptUnknown {
					t.Fatalf("receipt MUST survive transient 404: found=%v rec=%+v err=%v", found, rec, err)
				}

				// 3. Outside --allow-project, foreign projectId on recovery must ALSO keep receipt and leak nothing.
				if !bound {
					mu.Lock()
					target404 = false
					cardProj = auditProjUUID2
					cardName = "FOREIGN-LEAK-NAME-H1"
					clusterVer = "v1.32.1"
					poolVer = "v1.32.1"
					mu.Unlock()
					text, isErr = r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !isErr || answerStatus(text) != "confirmation_required" || rt.postCount() != 1 {
						t.Fatalf("cli foreign project on recovery: want blocked unknown and 1 POST, got err=%v posts=%d %s", isErr, rt.postCount(), text)
					}
					if strings.Contains(text, "FOREIGN-LEAK-NAME-H1") || strings.Contains(text, "v1.32.1") && strings.Contains(text, `"from_version":"v1.32.1"`) {
						t.Fatalf("cli foreign project on recovery leaked foreign card fields: %s", text)
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
						t.Fatalf("receipt must NOT be deleted when foreign card appears on recovery: found=%v err=%v", found, err)
					}
					mu.Lock()
					cardProj = auditProjUUID1
					cardName = "k8s-orig"
					if tool == "k8s_upgrade" {
						clusterVer = "v1.31.4"
					}
					poolVer = "v1.31.4"
					mu.Unlock()
				}

				// 4. Visibility returns with old card at old version -> restart (new Registry) + fresh preview + confirm
				//    MUST remain blocked with strictly 1 POST total!
				mu.Lock()
				target404 = false
				mu.Unlock()
				r2 := newAuditRegistry(t, rt, root, cfg, bound, allowed...)
				ctx2 := WithConsentSession(context.Background(), "mcp:r3-h1-2")
				prev2, isErr := r2.handlers[tool](ctx2, map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerStatus(prev2) != "confirmation_required" || rt.postCount() != 1 {
					t.Fatalf("after restart preview: want blocked confirmation_required and 1 POST, got err=%v posts=%d %s", isErr, rt.postCount(), prev2)
				}
				var pm map[string]any
				_ = json.Unmarshal([]byte(prev2), &pm)
				if stringArg(pm, "preview_id") != "" {
					t.Fatalf("blocked unknown receipt must NOT issue a preview_id: %s", prev2)
				}
				text2, isErr := r2.handlers[tool](ctx2, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if !isErr || answerStatus(text2) != "confirmation_required" || rt.postCount() != 1 {
					t.Fatalf("after restart confirmed retry: want blocked unknown and strictly 1 POST, got err=%v posts=%d %s", isErr, rt.postCount(), text2)
				}
			})
		}
	}
}

// R3 HIGH-2: After key rotation within the same service account + server
// restart in --allow-project mode:
// (a) legitimate operation matching receipt's resource_id passes;
// (b) tampered receipt linking a foreign or empty-resourceId operation is
//
//	refused BEFORE returning any operation data, and recommends reading the
//	verified resource card instead.
func TestK8sUpgrade_R3_High2_KeyRotationOperationProvenanceVerification(t *testing.T) {
	const foreignClusterID = "99999999-9999-4999-8999-999999999999"
	const foreignSecretErr = "SECRET-FOREIGN-OP-ERROR-2927"

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						ver := "v1.31.4"
						if spec.isPool {
							ver = "v1.32.1"
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
					case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
						return jsonResp(200, fmt.Sprintf(`{"id":"op-legit-1","resourceId":%q,"done":false}`, idVal)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-legit-1":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-legit-1","resourceId":%q,"done":false}`, idVal)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-foreign-1":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-foreign-1","resourceId":%q,"done":true,"error":{"code":13,"message":%q}}`, foreignClusterID, foreignSecretErr)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-empty-res":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-empty-res","done":true,"error":{"code":13,"message":%q}}`, foreignSecretErr)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// (a) Normal start under key-v1 + key rotation to key-v2 of same SA + restart -> passes.
			cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v1", Secret: "secret-v1", ServiceAccountID: "sa-rot-1"}
			r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:r3-h2-p1")
			prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(text) != "upgrading" {
				t.Fatalf("start under key-v1: err=%v %s", isErr, text)
			}

			cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v2", Secret: "secret-v2", ServiceAccountID: "sa-rot-1"}
			r2 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
			opText, opErr := r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-legit-1"})
			if opErr || !strings.Contains(opText, "op-legit-1") {
				t.Fatalf("legit same-SA key rotation must succeed: err=%v %s", opErr, opText)
			}

			// (b) Tampered receipt substituting operation_id -> foreign resourceId OR empty resourceId:
			//     MUST be refused BEFORE returning any foreign operation data and recommend reading the verified card.
			for _, badOpID := range []string{"op-foreign-1", "op-empty-res"} {
				t.Run("tampered_"+badOpID, func(t *testing.T) {
					rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
					if err != nil || !found {
						t.Fatalf("load receipt: found=%v err=%v", found, err)
					}
					tampered := *rec
					tampered.OperationID = badOpID
					if err := saveK8sUpgradeReceipt(root, tampered); err != nil {
						t.Fatalf("save tampered receipt: %v", err)
					}
					r3 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
					out, isErr := r3.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": badOpID})
					if !isErr || answerReason(out) != clerrors.CodeConfigInvalid {
						t.Fatalf("tampered %s: want CONFIG_INVALID refusal, got err=%v %s", badOpID, isErr, out)
					}
					if strings.Contains(out, foreignClusterID) || strings.Contains(out, foreignSecretErr) {
						t.Fatalf("tampered %s leaked foreign operation data: %s", badOpID, out)
					}
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("decode refusal: %v (%s)", err, out)
					}
					if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool {
						t.Fatalf("tampered %s must guide reading verified card %s: %s", badOpID, spec.readTool, out)
					}
				})
			}
		})
	}
}

// R3 MEDIUM-1: Project owner drift AFTER POST (both foreign projectId and empty
// projectId) in BOTH post-POST branches (completed operation and ambiguous POST)
// for BOTH k8s_upgrade and k8s_nodepool_upgrade MUST preserve the receipt,
// return a neutral diagnostic, and leak ZERO fields of the foreign card.
func TestK8sUpgrade_R3_Medium1_PostPOSTOwnerDriftPreservesReceiptWithoutLeak(t *testing.T) {
	const (
		foreignName        = "FOREIGN-CARD-NAME-SENTINEL"
		foreignClusterName = "FOREIGN-PARENT-CLUSTER-SENTINEL"
		foreignClusterID   = "88888888-8888-4888-8888-888888888888"
		foreignVersion     = "v1.39.9"
	)

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, branch := range []string{"done_op", "ambiguous_503"} {
			for _, driftKind := range []string{"foreign_project", "empty_project"} {
				t.Run(tool+"_"+branch+"_"+driftKind, func(t *testing.T) {
					root := t.TempDir()
					spec, _ := k8sUpgradeTargetOf(tool)
					idKey, idVal := spec.idArg, upgradeClusterID
					if spec.isPool {
						idVal = upgradePoolID
					}

					var posted atomic.Bool
					rt := &auditUpgradeRT{
						handle: func(r *http.Request) (*http.Response, error) {
							afterPost := posted.Load()
							switch {
							case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
								if !afterPost {
									ver := "v1.31.4"
									if spec.isPool {
										ver = "v1.32.1"
									}
									return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"orig-cluster","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver)), nil
								}
								driftedProj := auditProjUUID2
								if driftKind == "empty_project" {
									driftedProj = ""
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":%q,"status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, upgradeClusterID, foreignName, driftedProj, foreignVersion)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+foreignClusterID:
								driftedProj := auditProjUUID2
								if driftKind == "empty_project" {
									driftedProj = ""
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":%q,"status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, foreignClusterID, foreignClusterName, driftedProj, foreignVersion)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
								if !afterPost {
									return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"orig-pool","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":%q,"zone":"ru.AZ-1","version":%q,"status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, upgradePoolID, foreignClusterID, foreignName, foreignVersion)), nil
							case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
								posted.Store(true)
								if branch == "ambiguous_503" {
									return jsonResp(http.StatusServiceUnavailable, `{"message":"temporary 503"}`), nil
								}
								return jsonResp(200, fmt.Sprintf(`{"id":"op-drift-1","resourceId":%q,"done":true}`, idVal)), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}

					cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-m1", Secret: "sec-m1", ServiceAccountID: "sa-m1"}
					r := newAuditRegistry(t, rt, root, cfg, false)
					ctx := WithConsentSession(context.Background(), "mcp:r3-m1")

					prevText, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
					if !isErr || answerStatus(prevText) != "confirmation_required" {
						t.Fatalf("preview: err=%v %s", isErr, prevText)
					}
					text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if !isErr {
						t.Fatalf("post-POST owner drift must fail with neutral diagnostic, got success: %s", text)
					}
					if answerStatus(text) == "upgraded" || answerStatus(text) == "upgrading" {
						t.Fatalf("post-POST owner drift must NOT report upgraded/upgrading: %s", text)
					}
					for _, forbidden := range []string{foreignName, foreignClusterName, foreignClusterID, foreignVersion, auditProjUUID2} {
						if strings.Contains(text, forbidden) {
							t.Fatalf("post-POST owner drift leaked foreign card field %q: %s", forbidden, text)
						}
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
						t.Fatalf("receipt MUST be preserved on post-POST owner drift: found=%v err=%v", found, err)
					}
				})
			}
		}
	}
}

// R3 MEDIUM-2: Switching profile/account mid-call (between admission and
// read/POST, and between POST and boundToProjects return) MUST keep using the
// single pinned client & sender subject for the whole call so:
// (a) POST is never sent with the switched key's token;
// (b) original sender is never locked out of k8s_operation by a post-POST conflict;
// (c) k8s_operation sends GET /v3/operations/ with the admitted key's token.
func TestK8sUpgrade_R3_Medium2_ProfileSwitchWithinSingleCallPinsClientAndSender(t *testing.T) {
	const (
		tokA = "tok-A.eyJzdWIiOiJzYS1hIn0.sig"
		tokB = "tok-B.eyJzdWIiOiJzYS1iIn0.sig"
	)

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}

			var mu sync.Mutex
			activeKey := "A"
			var postAuths []string
			var opGetAuths []string
			switchOnFirstGet := false
			switchOnPost := false
			firstGetSeen := false

			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					if r.Method == http.MethodGet && !firstGetSeen && switchOnFirstGet {
						firstGetSeen = true
						// Simulate profile switching on disk right after admission GET!
						activeKey = "B"
					}
					if r.Method == http.MethodPost {
						postAuths = append(postAuths, r.Header.Get("Authorization"))
						if switchOnPost {
							// Simulate profile switching on disk right after POST before returning!
							activeKey = "B"
						}
					}
					if r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/") {
						opGetAuths = append(opGetAuths, r.Header.Get("Authorization"))
					}
					mu.Unlock()

					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						ver := "v1.31.4"
						if spec.isPool {
							ver = "v1.32.1"
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
					case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
						return jsonResp(200, fmt.Sprintf(`{"id":"op-m2-1","resourceId":%q,"done":false}`, idVal)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-m2-1":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-m2-1","resourceId":%q,"done":false}`, idVal)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			faultToolsIsolate(t)
			prevTransport := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			prevFirst := opWaitFirstDelay
			opWaitFirstDelay = time.Millisecond
			prevWait := upgradeWait
			upgradeWait = 1
			t.Cleanup(func() {
				httpretry.DefaultBase = prevTransport
				opWaitFirstDelay = prevFirst
				upgradeWait = prevWait
			})

			r := New(func(over map[string]any) (*engine.Engine, error) {
				mu.Lock()
				cur := activeKey
				mu.Unlock()
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-A", Secret: "sec-A", ServiceAccountID: "sa-A"}
				tok := namedStaticToken(tokA)
				if cur == "B" {
					cfg = config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-B", Secret: "sec-B", ServiceAccountID: "sa-B"}
					tok = namedStaticToken(tokB)
				}
				if p, _ := over["ProjectID"].(string); p != "" {
					cfg.ProjectID = p
				}
				if projectscope.Canonical(cfg.ProjectID) != auditProjUUID1 {
					return nil, clerrors.Wrap(clerrors.CodeConfigInvalid, "project not allowed", "", ErrProjectNotAllowed)
				}
				return &engine.Engine{
					Config:   cfg,
					Auth:     tok,
					StateDir: root,
					Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
				}, nil
			})
			r.SetStateDir(root)
			r.SetProjectPolicy(projectscope.New([]string{auditProjUUID1}))

			// 1. Preview under Key A.
			ctx := WithConsentSession(context.Background(), "mcp:r3-m2")
			prevText, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}
			pid := previewIDOf(t, prevText)

			// 2. Confirmed call: profile switches from A -> B right after admission GET AND during POST.
			mu.Lock()
			switchOnFirstGet = true
			switchOnPost = true
			firstGetSeen = false
			mu.Unlock()

			text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": pid})
			if isErr || answerStatus(text) != "upgrading" {
				t.Fatalf("confirmed call across mid-call profile switch: want upgrading, got err=%v %s", isErr, text)
			}
			mu.Lock()
			gotPostAuths := slices.Clone(postAuths)
			mu.Unlock()
			if len(gotPostAuths) != 1 || gotPostAuths[0] != "Bearer "+tokA {
				t.Fatalf("POST must use pinned admission token A, got %v", gotPostAuths)
			}
			rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
			if err != nil || !found || rec.Key == nil || rec.Key.ServiceAccountID != "sa-A" {
				t.Fatalf("receipt must record pinned sender sa-A: found=%v rec=%+v err=%v", found, rec, err)
			}

			// 3. Key B MUST NOT be allowed to read Key A's operation.
			mu.Lock()
			activeKey = "B"
			mu.Unlock()
			bOut, bErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-m2-1"})
			if !bErr || answerReason(bOut) != clerrors.CodeConfigInvalid {
				t.Fatalf("Key B must be refused reading Key A's operation: err=%v %s", bErr, bOut)
			}

			// 4. Key A MUST still be able to read its own operation (not locked out by conflict!).
			//    And switching profile A -> B after admission inside k8s_operation must still send GET with tokA.
			mu.Lock()
			activeKey = "A"
			opGetAuths = nil
			mu.Unlock()
			aOut, aErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "op-m2-1"})
			if aErr || !strings.Contains(aOut, "op-m2-1") {
				t.Fatalf("original sender Key A must NOT be locked out of k8s_operation: err=%v %s", aErr, aOut)
			}
			mu.Lock()
			gotOpAuths := slices.Clone(opGetAuths)
			mu.Unlock()
			if len(gotOpAuths) == 0 || gotOpAuths[0] != "Bearer "+tokA {
				t.Fatalf("k8s_operation must use admitted token A, got %v", gotOpAuths)
			}
		})
	}
}

// R3 MEDIUM-3: First receipt creation on a fresh temporary tree MUST sync every
// newly created parent directory bottom-up up to the existing ancestor, and a
// sync failure on any newly created ancestor aborts BEFORE POST.
func TestK8sUpgrade_R3_Medium3_FirstReceiptSyncsNewlyCreatedParentsToExistingAncestor(t *testing.T) {
	t.Run("syncs_all_new_parents_and_existing_ancestor", func(t *testing.T) {
		root := t.TempDir()
		var synced []string
		prev := k8sUpgradeSyncDir
		k8sUpgradeSyncDir = func(dir string) error {
			synced = append(synced, filepath.Clean(dir))
			return config.SyncDir(dir)
		}
		t.Cleanup(func() { k8sUpgradeSyncDir = prev })

		rec := k8sUpgradeReceipt{
			ID:            "rec-m3-1",
			Tool:          "k8s_upgrade",
			ResourceID:    upgradeClusterID,
			ProjectID:     auditProjUUID1,
			FromVersion:   "v1.31.4",
			TargetVersion: "v1.32.1",
			State:         k8sUpgradeReceiptPending,
			StartedAt:     clock.Now(),
			UpdatedAt:     clock.Now(),
		}
		if err := createK8sUpgradeReceiptExclusive(root, rec); err != nil {
			t.Fatalf("createK8sUpgradeReceiptExclusive: %v", err)
		}
		wantDirs := []string{
			filepath.Clean(k8sUpgradeReceiptDir(root)),
			filepath.Clean(intent.Dir(root)),
			filepath.Clean(filepath.Dir(intent.Dir(root))),
			filepath.Clean(root),
		}
		for _, want := range wantDirs {
			if !slices.Contains(synced, want) {
				t.Errorf("missing directory fsync for %q; synced=%v", want, synced)
			}
		}
	})

	t.Run("ancestor_sync_failure_blocks_post_and_leaves_no_receipt", func(t *testing.T) {
		root := t.TempDir()
		intentDir := filepath.Clean(intent.Dir(root))
		prev := k8sUpgradeSyncDir
		k8sUpgradeSyncDir = func(dir string) error {
			if filepath.Clean(dir) == intentDir {
				return errors.New("parent dir sync boom")
			}
			return config.SyncDir(dir)
		}
		t.Cleanup(func() { k8sUpgradeSyncDir = prev })

		rec := k8sUpgradeReceipt{
			ID:            "rec-m3-fail",
			Tool:          "k8s_upgrade",
			ResourceID:    upgradeClusterID,
			ProjectID:     auditProjUUID1,
			FromVersion:   "v1.31.4",
			TargetVersion: "v1.32.1",
			State:         k8sUpgradeReceiptPending,
			StartedAt:     clock.Now(),
			UpdatedAt:     clock.Now(),
		}
		if err := createK8sUpgradeReceiptExclusive(root, rec); err == nil {
			t.Fatal("expected parent directory sync error, got nil")
		}
		if _, found, _ := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); found {
			t.Fatal("failed parent sync must not leave a receipt file")
		}
	})
}

// R3 LOW: Updating receipt after observing an already-accepted upgrade in
// k8sUpgradeReview must distinguish "no new request sent, earlier upgrade
// accepted" from "nothing was sent to the cloud", and include next_tool to the
// verified resource card.
func TestK8sUpgrade_R3_Low_ObservedAcceptanceReceiptWriteErrorDistinguishesAndGuidesCard(t *testing.T) {
	root := t.TempDir()
	w := defaultUpgradeWorld()
	w.postStatus = http.StatusServiceUnavailable
	r := upgradeRegistryWithDir(t, w, root, "k8s-low-key")

	// 1. Create unknown receipt via 503.
	_, _, isErr := previewThenConfirm(t, r, w, "k8s_upgrade", map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
	})
	if !isErr || w.postCount() != 1 {
		t.Fatalf("expected 503 unknown and 1 POST, got err=%v posts=%d", isErr, w.postCount())
	}

	// 2. Cloud now shows active upgrade matching target version, but saving receipt fails.
	w.mu.Lock()
	w.postStatus = 0
	w.clusterStatus = k8sStatusUpgrading
	w.clusterDesired = "v1.32.1"
	w.mu.Unlock()
	prevSync := k8sUpgradeSyncFile
	k8sUpgradeSyncFile = func(*os.File) error { return os.ErrPermission }
	t.Cleanup(func() { k8sUpgradeSyncFile = prevSync })

	m, text, isErr := callNamed(t, r, "k8s_upgrade", map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
		"confirmed":  true,
	})
	if !isErr || m["reason"] != clerrors.CodeConfigInvalid || m["next_tool"] != "k8s_get" || m["read_tool"] != "k8s_get" || m["receipt_save_error"] != "permission_denied" {
		t.Fatalf("want CONFIG_INVALID + next_tool=k8s_get + receipt_save_error, got err=%v %s", isErr, text)
	}
	if strings.Contains(text, "Nothing was sent to the cloud") {
		t.Fatalf("error must distinguish earlier cloud acceptance from nothing sent: %s", text)
	}
	if !strings.Contains(text, "already accepted") {
		t.Fatalf("error must state cloud already accepted earlier upgrade: %s", text)
	}
	if w.postCount() != 1 {
		t.Fatalf("posts=%d, want 1", w.postCount())
	}
}
