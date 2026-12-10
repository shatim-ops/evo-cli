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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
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
	if text, isErr := r1.handlers["k8s_upgrade"](ctx1, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("r1 preview: err=%v %s", isErr, text)
	}

	r1Done := make(chan string, 1)
	go func() {
		text, _ := r1.handlers["k8s_upgrade"](ctx1, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8", "confirmed": true})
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
	if text, isErr := r2.handlers["k8s_upgrade"](ctx2, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("r2 preview gen-2: err=%v %s", isErr, text)
	}
	if text, isErr := r2.handlers["k8s_upgrade"](ctx2, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true}); isErr || answerStatus(text) != "upgrading" {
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
	if text, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, text)
	}
	if text, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1", "confirmed": true}); isErr || answerStatus(text) != "upgrading" {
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
				if text, isErr := r1.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
					t.Fatalf("preview: err=%v %s", isErr, text)
				}
				if text, isErr := r1.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true}); isErr || answerStatus(text) != "upgrading" {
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

		if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, text)
		}
		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		if !isErr || m["outcome"] != "unknown" {
			t.Fatalf("ambiguous POST with empty desiredVersion must stay outcome=unknown, got err=%v %s", isErr, text)
		}
		rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
		if err != nil || !found || rec.State != k8sUpgradeReceiptUnknown {
			t.Fatalf("receipt should stay unknown, got found=%v err=%v rec=%+v", found, err, rec)
		}

		// Repeat on the exact same card before and after visibility window -> consistent blocked confirmation_required (not USAGE!), 0 retry_confirmation, 0 extra POST.
		for _, delta := range []time.Duration{time.Minute, k8sUpgradeVisibilityWindow + time.Minute} {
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

		if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, text)
		}
		if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true}); isErr || answerStatus(text) != "upgrading" {
			t.Fatalf("observed accepted upgrading: err=%v %s", isErr, text)
		}
		rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
		if err != nil || !found || rec.State != k8sUpgradeReceiptAccepted {
			t.Fatalf("receipt should be accepted, got found=%v err=%v rec=%+v", found, err, rec)
		}

		// Later, card returns to RUNNING at from_version with no upgradeInfo past visibility window.
		w.mu.Lock()
		w.clusterStatus = poolRunning
		w.clusterVersion = "v1.31.4"
		w.clusterDesired = ""
		w.clusterPhase = ""
		w.mu.Unlock()
		now = now.Add(k8sUpgradeVisibilityWindow + 5*time.Minute)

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

	if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, text)
	}
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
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

	if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, text)
	}
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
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
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1+build.2", "confirmed": true})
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
		if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, text)
		}

		r.SetCallBudget(500 * time.Millisecond)
		slowRead.Store(true)
		text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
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
		if text, isErr := r.handlers["k8s_upgrade"](sessCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, text)
		}

		callCtx, cancel := context.WithCancel(sessCtx)
		go func() {
			<-waitStarted
			cancel()
		}()
		text, isErr := r.handlers["k8s_upgrade"](callCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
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
		if text, isErr := r.handlers["k8s_upgrade"](sessCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
			t.Fatalf("preview: err=%v %s", isErr, text)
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

		text, isErr := r.handlers["k8s_upgrade"](sessCtx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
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

	if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, text)
	}
	if _, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true}); !isErr {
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
	if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, text)
	}
	if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.31.8", "confirmed": true}); isErr || answerStatus(text) != "upgrading" {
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

			if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, text)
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

			text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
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

			if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, text)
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

			text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
			if !isErr || answerReason(text) != clerrors.CodeConfigInvalid || !strings.Contains(text, "receipt_save_error") || !strings.Contains(text, "op-upg-1") {
				t.Fatalf("%s: want CONFIG_INVALID + receipt_save_error + op-upg-1, got err=%v reason=%s %s", kind, isErr, answerReason(text), text)
			}
		})
	}
}

// MEDIUM-14: Failure to remove receipt after a definite refusal (429) must be
// reported alongside the original refusal and allow subsequent recovery.
func TestK8sUpgrade_ReceiptRemoveFailureReportedAndRecoverable(t *testing.T) {
	now := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	prevClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = prevClock })

	w := defaultUpgradeWorld()
	w.postStatus = http.StatusTooManyRequests
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:test-m14")

	if text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"}); !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("preview: err=%v %s", isErr, text)
	}

	failRemove := true
	prevRemove := k8sUpgradeRemoveHook
	k8sUpgradeRemoveHook = func(path string) error {
		if failRemove {
			return errors.New("injected remove failure")
		}
		return os.Remove(path)
	}
	t.Cleanup(func() { k8sUpgradeRemoveHook = prevRemove })

	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
	if !isErr || answerReason(text) != clerrors.CodeAPIRateLimited {
		t.Fatalf("want original API_RATE_LIMITED, got err=%v reason=%s %s", isErr, answerReason(text), text)
	}
	if !strings.Contains(text, "receipt_remove_error") || !strings.Contains(text, "injected remove failure") {
		t.Fatalf("must surface receipt_remove_error alongside 429 refusal: %s", text)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || !found {
		t.Fatalf("pending receipt remains on disk after remove failure: found=%v err=%v", found, err)
	}

	// Recovery path: restore remove capability, advance past visibility window,
	// obtain retry_confirmation, and complete upgrade on the next attempt.
	failRemove = false
	w.mu.Lock()
	w.postStatus = 0
	w.mu.Unlock()
	now = now.Add(k8sUpgradeVisibilityWindow + time.Minute)

	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("recovery preview: err=%v %s", isErr, text)
	}
	var pm map[string]any
	_ = json.Unmarshal([]byte(text), &pm)
	interrupted, _ := pm["interrupted"].(map[string]any)
	retryToken, _ := interrupted["retry_confirmation"].(string)
	if retryToken == "" {
		t.Fatalf("expected retry_confirmation after window: %s", text)
	}

	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "retry_confirmation": retryToken})
	if isErr || answerStatus(text) != "upgraded" {
		t.Fatalf("recovered upgrade: want upgraded, got err=%v %s", isErr, text)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || found {
		t.Fatalf("receipt should be cleared after recovered upgrade: found=%v err=%v", found, err)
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
