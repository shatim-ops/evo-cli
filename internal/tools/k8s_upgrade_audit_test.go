// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/base64"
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
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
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

func auditTokenForSub(sub string) auth.TokenProvider {
	if sub == "" {
		return staticToken{}
	}
	payload, _ := json.Marshal(map[string]string{"sub": sub})
	return namedStaticToken("hdr." + base64.RawURLEncoding.EncodeToString(payload) + ".sig")
}

func auditTokenForConfig(c config.Config) auth.TokenProvider {
	if c.ServiceAccountID != "" {
		return auditTokenForSub(c.ServiceAccountID)
	}
	if c.KeyID != "" {
		return auditTokenForSub("sa-for-" + c.KeyID)
	}
	return staticToken{}
}

func newAuditRegistry(t *testing.T, rt http.RoundTripper, root string, cfg config.Config, bound bool, allowed ...string) *Registry {
	return newAuditRegistryWithAuth(t, rt, root, cfg, nil, bound, allowed...)
}

func newAuditRegistryWithAuth(t *testing.T, rt http.RoundTripper, root string, cfg config.Config, tp auth.TokenProvider, bound bool, allowed ...string) *Registry {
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
		tok := tp
		if tok == nil {
			tok = auditTokenForConfig(c)
		}
		return &engine.Engine{
			Config:   c,
			Auth:     tok,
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

// Rejected preview (namedProject mismatch/error) must not record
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
			ctx := WithConsentSession(context.Background(), "mcp:session-rejected-preview")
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
			ctx := WithConsentSession(context.Background(), "mcp:session-single-snapshot")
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

// A delayed wait finisher from an older upgrade generation must not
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
			Auth:     auditTokenForConfig(cfg),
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

// Parent cluster 404 when reading a node pool must NOT delete the node
// pool's receipt or lose its known operation_id.
func TestK8sNodePoolUpgrade_ParentCluster404PreservesReceipt(t *testing.T) {
	w := defaultUpgradeWorldFor("k8s_nodepool_upgrade")
	w.opRuns = true
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:session-parent-404")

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

// After restart, a completed operation with error (json.RawMessage)
// must return API_ERROR with operation_id, platform_code and 0 extra POST
// regardless of whether the resource card shows the old or target version.
func TestK8sUpgrade_RestartOperationFailureDecodedBothCardVersions(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, cardVer := range []string{"v1.31.4", "v1.32.1"} {
			t.Run(tool+"_card_"+cardVer, func(t *testing.T) {
				w := defaultUpgradeWorldFor(tool)
				w.opRuns = true
				r1, root := newUpgradeTestRegistry(t, w)
				ctx := WithConsentSession(context.Background(), "mcp:session-restart-1")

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

				text, isErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:session-restart-2"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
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

// Active upgradeInfo.phase/desiredVersion with lagging top-level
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
			ctx := WithConsentSession(context.Background(), "mcp:session-active-phase")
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
			ctx := WithConsentSession(context.Background(), "mcp:session-contradictory-phase")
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

// Consistent handling of UPGRADING without desiredVersion/operation_id,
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
		ctx := WithConsentSession(context.Background(), "mcp:session-unknown-target")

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
		ctx := WithConsentSession(context.Background(), "mcp:session-accepted-window")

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

// Terminal error returned directly by POST with a current attempt timestamp
// must be handled without calling GET /v3/operations/{id}, even if operation
// GET is unavailable (503).
func TestK8sUpgrade_PostTerminalErrorDoesNotNeedOperationGet(t *testing.T) {
	root := t.TempDir()
	opCreatedAt := clock.Now().UTC().Format(time.RFC3339)
	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
			case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
				return jsonResp(200, fmt.Sprintf(`{"id":"op-term-err","resourceId":%q,"done":true,"createdAt":%q,"error":{"code":9,"message":"precondition failed"}}`, upgradeClusterID, opCreatedAt)), nil
			case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/"):
				return jsonResp(503, `{"message":"operations endpoint down"}`), nil
			default:
				return jsonResp(404, `{"message":"not found"}`), nil
			}
		},
	}
	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
	r := newAuditRegistry(t, rt, root, cfg, false)
	ctx := WithConsentSession(context.Background(), "mcp:session-post-terminal-err")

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

// Mismatched operation ID or foreign resource ID in GET /v3/operations/{id}
// and primary POST responses must preserve the receipt and return a neutral
// refusal without disclosing the rejected operation ID or foreign resource ID
// anywhere in the serialized response (including error, message, hint, next).
func TestK8sUpgrade_OperationIDMismatchKeepsReceipt(t *testing.T) {
	const (
		rejectedOpID = "op-different"
		foreignResID = "99999999-9999-4999-8999-999999999999"
	)

	assertNoRejectedLeak := func(t *testing.T, label, serialized string) {
		t.Helper()
		for _, marker := range []string{rejectedOpID, foreignResID} {
			if strings.Contains(serialized, marker) {
				t.Fatalf("%s leaked rejected marker %q in serialized response: %s", label, marker, serialized)
			}
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(serialized), &m); err != nil {
			t.Fatalf("%s decode response: %v (%s)", label, err, serialized)
		}
		for _, field := range []string{"error", "message", "hint", "next"} {
			val := fmt.Sprint(m[field])
			for _, marker := range []string{rejectedOpID, foreignResID} {
				if strings.Contains(val, marker) {
					t.Fatalf("%s leaked rejected marker %q in %q field: %s", label, marker, field, serialized)
				}
			}
		}
	}

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		spec, _ := k8sUpgradeTargetOf(tool)
		idKey, idVal := spec.idArg, upgradeClusterID
		if spec.isPool {
			idVal = upgradePoolID
		}

		for _, tc := range []struct {
			name      string
			getOpJSON string
		}{
			{
				"get_wrong_op_id",
				fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":true}`, rejectedOpID, idVal),
			},
			{
				"get_wrong_op_id_and_foreign_resource",
				fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":true}`, rejectedOpID, foreignResID),
			},
			{
				"get_same_op_id_foreign_resource",
				fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a001","resourceId":%q,"done":true}`, foreignResID),
			},
		} {
			t.Run(tool+"/"+tc.name, func(t *testing.T) {
				root := t.TempDir()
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
							return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a001","resourceId":%q,"done":false}`, idVal)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a001":
							return jsonResp(200, tc.getOpJSON), nil
						default:
							return jsonResp(404, `{"message":"not found"}`), nil
						}
					},
				}
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
				r := newAuditRegistry(t, rt, root, cfg, false)
				ctx := WithConsentSession(context.Background(), "mcp:session-op-id-mismatch")

				prevText, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerStatus(prevText) != "confirmation_required" {
					t.Fatalf("preview: err=%v %s", isErr, prevText)
				}
				text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
				if !isErr || answerReason(text) != clerrors.CodeAPIError {
					t.Fatalf("wait op mismatch: want API_ERROR, got err=%v reason=%s %s", isErr, answerReason(text), text)
				}
				assertNoRejectedLeak(t, "primary_wait_get", text)
				rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
				if err != nil || !found || rec.OperationID != "00000000-0000-4000-8000-00000000a001" {
					t.Fatalf("receipt must be preserved after op mismatch in wait: found=%v err=%v rec=%+v", found, err, rec)
				}

				// Recovery on retry must ALSO reject mismatched op and keep receipt without leaking markers.
				text, isErr = r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if !isErr || answerStatus(text) != "confirmation_required" {
					t.Fatalf("recovery op mismatch: want blocked confirmation_required, got err=%v %s", isErr, text)
				}
				assertNoRejectedLeak(t, "recovery_get", text)
				rec, found, err = loadK8sUpgradeReceipt(root, tool, idVal)
				if err != nil || !found || rec.OperationID != "00000000-0000-4000-8000-00000000a001" {
					t.Fatalf("receipt must stay preserved after op mismatch in recovery: found=%v err=%v rec=%+v", found, err, rec)
				}

				// Direct k8s_operation must also return neutral refusal without leaking rejected markers.
				opText, opErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a001"})
				if !opErr || answerReason(opText) != clerrors.CodeConfigInvalid {
					t.Fatalf("k8s_operation mismatch: want CONFIG_INVALID, got err=%v %s", opErr, opText)
				}
				assertNoRejectedLeak(t, "k8s_operation_get", opText)

				if rt.postCount() != 1 {
					t.Fatalf("posts=%d, want 1", rt.postCount())
				}
			})
		}

		// Primary POST returning an operation for a foreign resource must also
		// strip the rejected operation ID and foreign resource ID from the response.
		t.Run(tool+"/post_foreign_resource", func(t *testing.T) {
			root := t.TempDir()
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
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":false}`, rejectedOpID, foreignResID)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}
			cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
			r := newAuditRegistry(t, rt, root, cfg, false)
			ctx := WithConsentSession(context.Background(), "mcp:session-post-foreign-res")

			prevText, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}
			text, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if !isErr || answerReason(text) != clerrors.CodeAPIError {
				t.Fatalf("POST foreign resource: want API_ERROR, got err=%v reason=%s %s", isErr, answerReason(text), text)
			}
			assertNoRejectedLeak(t, "primary_post", text)
			var m map[string]any
			_ = json.Unmarshal([]byte(text), &m)
			if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool {
				t.Fatalf("POST foreign resource must guide verified card %s: %s", spec.readTool, text)
			}
			rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
			if err != nil || !found || rec.State != k8sUpgradeReceiptUnknown || rec.OperationID != "" {
				t.Fatalf("POST foreign resource must preserve unknown receipt without op ID: found=%v err=%v rec=%+v", found, err, rec)
			}
			if rt.postCount() != 1 {
				t.Fatalf("posts=%d, want 1", rt.postCount())
			}
		})
	}
}

// Build metadata (+build.1 vs +build.2) must be treated as distinct
// installed builds in planner and when clearing receipts.
func TestK8sUpgrade_BuildMetadataDistinctInPlannerAndReceiptClearing(t *testing.T) {
	w := defaultUpgradeWorld()
	w.clusterVersion = "v1.32.1+build.1"
	w.clusterAvail = []string{"v1.32.1+build.2"}
	w.afterOpStatus = poolRunning
	w.afterOpVersion = "v1.32.1+build.1" // still on build.1 after op done!
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:session-build-metadata")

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

// Explicit versionUpgrade.upgradeAvailable=false must refuse upgrade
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
				text, isErr := r.handlers[tool](WithConsentSession(context.Background(), "mcp:session-upgrade-available"), map[string]any{idKey: idVal, "version": "v1.32.1"})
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

// In MCP --allow-project mode, invalid version or 'latest' must fail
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

// Absolute MCP call budget bounds lock acquisition, preliminary GETs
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
		text, isErr := r.handlers["k8s_upgrade"](WithConsentSession(context.Background(), "mcp:session-budget-lock"), map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true})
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
		ctx := WithConsentSession(context.Background(), "mcp:session-budget-read")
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

// In --allow-project mode, k8s_operation must accept the operation_id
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
					return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a002","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a002":
					if r.Context().Err() == nil {
						once.Do(func() { close(waitStarted) })
					}
					select {
					case <-r.Context().Done():
						return nil, r.Context().Err()
					case <-time.After(10 * time.Millisecond):
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a002","resourceId":%q,"done":false}`, upgradeClusterID)), nil
					}
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-bound", Secret: "s-bound"}
		r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)

		sessCtx := WithConsentSession(context.Background(), "mcp:session-op-owner-cancel")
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
		if !isErr || !strings.Contains(text, "00000000-0000-4000-8000-00000000a002") || !strings.Contains(text, "k8s_operation") {
			t.Fatalf("cancelled wait should return error with 00000000-0000-4000-8000-00000000a002 and k8s_operation: err=%v %s", isErr, text)
		}

		// Same bound registry: k8s_operation must succeed (NOT CONFIG_INVALID!).
		opText, opErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a002"})
		if opErr {
			t.Fatalf("k8s_operation after cancelled wait failed: %s", opText)
		}

		// Restarted bound registry sharing root: signed receipt authorizes k8s_operation!
		rRestart := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
		opText, opErr = rRestart.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a002"})
		if opErr {
			t.Fatalf("k8s_operation after restart failed: %s", opText)
		}

		// Foreign key after restart must still be refused CONFIG_INVALID.
		foreignCfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-other", Secret: "s-other"}
		rForeign := newAuditRegistry(t, rt, root, foreignCfg, true, auditProjUUID1)
		opText, opErr = rForeign.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a002"})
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
					return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a003","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a003":
					return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a003","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-bound", Secret: "s-bound"}
		r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)

		sessCtx := WithConsentSession(context.Background(), "mcp:session-op-owner-save")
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
		if !isErr || !strings.Contains(text, "00000000-0000-4000-8000-00000000a003") || !strings.Contains(text, "receipt_save_error") {
			t.Fatalf("expected save error with 00000000-0000-4000-8000-00000000a003: err=%v %s", isErr, text)
		}
		// Follow-up k8s_operation must still succeed on the bound registry!
		opText, opErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a003"})
		if opErr {
			t.Fatalf("k8s_operation after receipt save error failed: %s", opText)
		}
	})
}

// Receipt file on disk must never persist raw error text from 503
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
	ctx := WithConsentSession(context.Background(), "mcp:session-receipt-sanitize")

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

// Lock file count stays bounded across many distinct missing targets.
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

// Key rotation within the same service account allows receipt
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
			cfg := config.Config{ProjectID: "proj-1", Region: "ru.AZ-1", KeyID: k, Secret: "secret-" + k, ServiceAccountID: sa}
			return &engine.Engine{
				Config:   cfg,
				Auth:     auditTokenForConfig(cfg),
				StateDir: root,
				Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
			}, nil
		})
		r.SetStateDir(root)
		return r
	}

	r := newReg()
	ctx := WithConsentSession(context.Background(), "mcp:session-key-rotation")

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

// File/dir sync errors on initial receipt publication must abort
// with 0 POST; sync errors on updating receipt to accepted must report save error.
func TestK8sUpgrade_ReceiptSyncFailuresPreventPostAndReportSaveError(t *testing.T) {
	for _, kind := range []string{"initial_file_sync", "initial_dir_sync"} {
		t.Run(kind, func(t *testing.T) {
			w := defaultUpgradeWorld()
			r, root := newUpgradeTestRegistry(t, w)
			ctx := WithConsentSession(context.Background(), "mcp:session-sync-fail-"+kind)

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
			ctx := WithConsentSession(context.Background(), "mcp:session-sync-fail-"+kind)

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

// Failure to remove receipt after a definite refusal (429) must be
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
	ctx := WithConsentSession(context.Background(), "mcp:session-receipt-remove")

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

// SemVer grammar rejects leading zeroes (v01.32.1, v1.32.1-01) before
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

// k8s_nodepool_get must mark cluster_id, upgrade_info and upgrade_versions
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
// Additional Kubernetes Upgrade Safety & Recovery Regression Tests.
// =============================================================================

// Post-preview owner drift: even AFTER a valid preview was shown for an allowed
// project, if the fresh resource card diverges to another project or loses its
// owner before execution, confirmed=true + valid preview_id MUST refuse with 0
// POST for both cluster and node pool.
func TestK8sUpgrade_PostPreviewOwnerDriftAndEmptyOwnerRefused(t *testing.T) {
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
				ctx := WithConsentSession(context.Background(), "mcp:owner-drift")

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

// After restart, repeating upgrade returns operation_id and must populate the
// full verified (project, subject) in ops cache so the original subject reads
// k8s_operation while a different subject is refused BEFORE GET.
func TestK8sUpgrade_RestartRepeatUpgradePreservesOperationOwnerSubject(t *testing.T) {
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
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a004","resourceId":%q,"done":false}`, idVal)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a004":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a004","resourceId":%q,"done":false}`, idVal)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// 1. Start upgrade in Process 1 under key-owner.
			ownerCfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-owner", Secret: "sec-owner", ServiceAccountID: "sa-owner"}
			r1 := newAuditRegistry(t, rt, root, ownerCfg, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:session-restart-p1")
			prevText, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}
			text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "00000000-0000-4000-8000-00000000a004") {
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
					Auth:     auditTokenForConfig(c),
					StateDir: root,
					Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
				}, nil
			})
			r2.SetStateDir(root)
			r2.SetProjectPolicy(projectscope.New([]string{auditProjUUID1}))

			// Repeat upgrade in Process 2 returns 00000000-0000-4000-8000-00000000a004 and populates ops cache.
			text, isErr = r2.handlers[tool](WithConsentSession(context.Background(), "mcp:session-restart-p2"), map[string]any{idKey: idVal, "version": "v1.32.1"})
			if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "00000000-0000-4000-8000-00000000a004") {
				t.Fatalf("restarted repeat upgrade: err=%v %s", isErr, text)
			}

			// Original subject reads k8s_operation successfully.
			opGetsBefore := rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a004")
			opText, opErr := r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a004"})
			if opErr {
				t.Fatalf("original subject k8s_operation failed: %s", opText)
			}
			if rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a004") != opGetsBefore+1 {
				t.Fatalf("expected 1 GET for original subject")
			}

			// Different subject on the SAME restarted registry MUST be refused BEFORE GET /v3/operations/...
			keyMu.Lock()
			curCfg = config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-foreign", Secret: "sec-foreign", ServiceAccountID: "sa-foreign"}
			keyMu.Unlock()
			opGetsBeforeForeign := rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a004")
			opText, opErr = r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a004"})
			if !opErr || answerReason(opText) != clerrors.CodeConfigInvalid {
				t.Fatalf("foreign subject after repeat upgrade must be refused CONFIG_INVALID: err=%v %s", opErr, opText)
			}
			if rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a004") != opGetsBeforeForeign {
				t.Fatalf("foreign subject reached GET /v3/operations/! gets before=%d after=%d", opGetsBeforeForeign, rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a004"))
			}
		})
	}
}

// When cloud already shows active upgrade to the receipt's target version,
// a reader requesting a DIFFERENT version must still persist accepted on disk
// BEFORE returning USAGE (so the receipt never stays unknown).
func TestK8sUpgrade_PersistsAcceptedBeforeDifferentReaderVersion(t *testing.T) {
	w := defaultUpgradeWorld()
	w.postStatus = http.StatusServiceUnavailable
	r, root := newUpgradeTestRegistry(t, w)
	ctx := WithConsentSession(context.Background(), "mcp:persist-accepted")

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

// Empty resourceId in operation responses (POST and GET) must never be
// treated as matching the target or allowed to complete/clear the receipt.
func TestK8sUpgrade_EmptyResourceIDRefused(t *testing.T) {
	t.Run("empty_resourceId_on_GET_keeps_receipt", func(t *testing.T) {
		root := t.TempDir()
		rt := &auditUpgradeRT{
			handle: func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
					return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.31.4"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade":
					return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a008","resourceId":%q,"done":false}`, upgradeClusterID)), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a008":
					// Empty resourceId!
					return jsonResp(200, `{"id":"00000000-0000-4000-8000-00000000a008","done":true}`), nil
				default:
					return jsonResp(404, `{"message":"not found"}`), nil
				}
			},
		}
		cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-1", Secret: "s-1"}
		r := newAuditRegistry(t, rt, root, cfg, false)
		ctx := WithConsentSession(context.Background(), "mcp:empty-res-get")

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
		ctx := WithConsentSession(context.Background(), "mcp:empty-res-post")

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

// Invalid type or JSON null in versionUpgrade.upgradeAvailable must fail
// explicitly with API_ERROR before consent (0 POST) for both cluster and pool.
func TestK8sUpgrade_InvalidOrNullUpgradeAvailableIsAPIError(t *testing.T) {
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
				text, isErr := r.handlers[tool](WithConsentSession(context.Background(), "mcp:upgrade-avail-check"), map[string]any{idKey: idVal, "version": "v1.32.1"})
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

// Missing required version AND JSON null version in bound MCP must fail
// with USAGE BEFORE any owner GET or POST (0 GET, 0 POST) for both commands.
func TestK8sUpgrade_MissingAndNullVersionRejectedBeforeOwnerLookup(t *testing.T) {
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

// With an already-cancelled context, final receipt cleanup must NOT spin
// up a 2-second WithoutCancel timeout waiting on a held lock: it must return
// context.Canceled directly (not context.DeadlineExceeded from a 2s fallback).
func TestK8sUpgrade_CancelledContextCleanupDoesNotBlockTwoSeconds(t *testing.T) {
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

// After key rotation within the SAME service account AND server
// restart in --allow-project mode, direct k8s_operation succeeds for the rotated
// key of the same SA, while a different SA is refused BEFORE GET /v3/operations/.
func TestK8sUpgrade_KeyRotationSameServiceAccountAndRestartAllowsOperationRead(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			idKey, idVal := "cluster_id", upgradeClusterID
			if tool == "k8s_nodepool_upgrade" {
				idKey, idVal = "nodepool_id", upgradePoolID
			}
			opCreatedAt := clock.Now().UTC().Format(time.RFC3339)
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
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a005","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a005":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a005","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// 1. Start upgrade in Process 1 under SA-1 / key-v1.
			cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v1", Secret: "secret-v1", ServiceAccountID: "sa-shared-1"}
			r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:rot-restart-p1")
			prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "00000000-0000-4000-8000-00000000a005") {
				t.Fatalf("start under key-v1: err=%v %s", isErr, text)
			}

			// 2. Rotate key of SAME SA-1 to key-v2/secret-v2 AND restart server (fresh Registry).
			cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v2", Secret: "secret-v2", ServiceAccountID: "sa-shared-1"}
			r2 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
			opText, opErr := r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a005"})
			if opErr {
				t.Fatalf("k8s_operation after same-SA key rotation + restart failed: %s", opText)
			}

			// 3. Different SA after restart MUST be refused BEFORE GET /v3/operations/00000000-0000-4000-8000-00000000a005.
			cfgOther := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-other", Secret: "secret-other", ServiceAccountID: "sa-other-2"}
			rOther := newAuditRegistry(t, rt, root, cfgOther, true, auditProjUUID1)
			getsBefore := rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a005")
			opText, opErr = rOther.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a005"})
			if !opErr || answerReason(opText) != clerrors.CodeConfigInvalid {
				t.Fatalf("different SA must be refused CONFIG_INVALID: err=%v %s", opErr, opText)
			}
			if rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a005") != getsBefore {
				t.Fatalf("different SA reached GET /v3/operations/: before=%d after=%d", getsBefore, rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a005"))
			}
		})
	}
}

// Preserve BOTH primary and cleanup failure causes (and 0 POST) on:
// (a) cancellation after receipt creation before POST when cleanup fails;
// (b) failed initial receipt publication (sync error) when cleanup fails.
func TestK8sUpgrade_CancelBeforePostAndPublishFailurePreserveBothCauses(t *testing.T) {
	t.Run("cancel_after_receipt_before_post_and_remove_error", func(t *testing.T) {
		w := defaultUpgradeWorld()
		r, _ := newUpgradeTestRegistry(t, w)
		sessCtx := WithConsentSession(context.Background(), "mcp:cancel-before-post")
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
		ctx := WithConsentSession(context.Background(), "mcp:publish-fail")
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

// Mismatched or missing id in cluster, node pool, or
// parent cluster responses must be rejected before preview, POST, and success.
func TestK8sUpgrade_SnapshotIDMismatchRejected(t *testing.T) {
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
			text, isErr := r.handlers[tc.tool](WithConsentSession(context.Background(), "mcp:snap-id-check"), map[string]any{idKey: idVal, "version": "v1.32.1"})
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
		ctx := WithConsentSession(context.Background(), "mcp:snap-id-done")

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

// receipt_save_error and receipt_remove_error
// must never leak the absolute home directory path in responses.
func TestK8sUpgrade_ReceiptErrorsDoNotLeakHomeDirPath(t *testing.T) {
	const homeSentinel = "SECRET-HOME-DIR-MARKER-2927"
	root := t.TempDir() + "/" + homeSentinel
	if err := os.MkdirAll(root, 0o700); err != nil {
		t.Fatal(err)
	}

	t.Run("receipt_save_error_no_path_leak", func(t *testing.T) {
		w := defaultUpgradeWorld()
		w.opRuns = true
		r := upgradeRegistryWithDir(t, w, root, "k-1")
		ctx := WithConsentSession(context.Background(), "mcp:receipt-save-err")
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
		ctx := WithConsentSession(context.Background(), "mcp:receipt-rm-err")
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

// Ambiguous POST -> transient 404 on target resource GET -> old card at old
// version -> restart + fresh consent MUST keep unknown receipt intact and send
// strictly 1 POST total (both cluster and nodepool, CLI and --allow-project).
// Also checks that outside --allow-project, a mismatched or empty projectId on
// recovery never mutates/deletes the receipt and leaks no foreign card fields.
func TestK8sUpgrade_Transient404AndProjectCheckPreserveUnknownSinglePost(t *testing.T) {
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

				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-transient", Secret: "sec-transient", ServiceAccountID: "sa-transient"}
				var allowed []string
				if bound {
					allowed = []string{auditProjUUID1}
				}
				r1 := newAuditRegistry(t, rt, root, cfg, bound, allowed...)
				ctx1 := WithConsentSession(context.Background(), "mcp:transient-404-1")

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
					cardName = "FOREIGN-LEAK-NAME-SENTINEL"
					clusterVer = "v1.32.1"
					poolVer = "v1.32.1"
					mu.Unlock()
					text, isErr = r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !isErr || answerStatus(text) != "confirmation_required" || rt.postCount() != 1 {
						t.Fatalf("cli foreign project on recovery: want blocked unknown and 1 POST, got err=%v posts=%d %s", isErr, rt.postCount(), text)
					}
					if strings.Contains(text, "FOREIGN-LEAK-NAME-SENTINEL") || strings.Contains(text, "v1.32.1") && strings.Contains(text, `"from_version":"v1.32.1"`) {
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
				ctx2 := WithConsentSession(context.Background(), "mcp:transient-404-2")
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

// After key rotation within the same service account + server restart in
// --allow-project mode:
// (a) legitimate operation matching receipt's resource_id passes;
// (b) tampered receipt linking a foreign or empty-resourceId operation is
//
//	refused BEFORE returning any operation data, and recommends reading the
//	verified resource card instead.
func TestK8sUpgrade_KeyRotationOperationProvenanceVerification(t *testing.T) {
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
			opCreatedAt := clock.Now().UTC().Format(time.RFC3339)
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
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a006","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a006":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a006","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a007":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a007","resourceId":%q,"done":true,"error":{"code":13,"message":%q}}`, foreignClusterID, foreignSecretErr)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a008":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a008","done":true,"error":{"code":13,"message":%q}}`, foreignSecretErr)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// (a) Normal start under key-v1 + key rotation to key-v2 of same SA + restart -> passes.
			cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v1", Secret: "secret-v1", ServiceAccountID: "sa-rot-1"}
			r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:rot-prov-p1")
			prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(text) != "upgrading" {
				t.Fatalf("start under key-v1: err=%v %s", isErr, text)
			}

			cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-v2", Secret: "secret-v2", ServiceAccountID: "sa-rot-1"}
			r2 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
			opText, opErr := r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a006"})
			if opErr || !strings.Contains(opText, "00000000-0000-4000-8000-00000000a006") {
				t.Fatalf("legit same-SA key rotation must succeed: err=%v %s", opErr, opText)
			}

			// (b) Tampered receipt substituting operation_id -> foreign resourceId OR empty resourceId:
			//     MUST be refused BEFORE returning any foreign operation data and recommend reading the verified card.
			for _, badOpID := range []string{"00000000-0000-4000-8000-00000000a007", "00000000-0000-4000-8000-00000000a008"} {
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

// Project owner drift AFTER POST (both foreign projectId and empty projectId)
// in BOTH post-POST branches (completed operation and ambiguous POST) for BOTH
// k8s_upgrade and k8s_nodepool_upgrade MUST preserve the receipt, return a
// neutral diagnostic, and leak ZERO fields of the foreign card.
func TestK8sUpgrade_PostPOSTOwnerDriftPreservesReceiptWithoutLeak(t *testing.T) {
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
								driftedVer := foreignVersion
								if branch == "ambiguous_503" {
									// Reached target version on the drifted foreign card: without
									// post-POST ownership verification, k8sUpgradeAmbiguous would
									// falsely report upgraded, remove the receipt, and leak fields.
									driftedVer = "v1.32.1"
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":%q,"status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, upgradeClusterID, foreignName, driftedProj, driftedVer)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+foreignClusterID:
								driftedProj := auditProjUUID2
								if driftKind == "empty_project" {
									driftedProj = ""
								}
								driftedVer := foreignVersion
								if branch == "ambiguous_503" {
									driftedVer = "v1.32.1"
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":%q,"status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, foreignClusterID, foreignClusterName, driftedProj, driftedVer)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
								if !afterPost {
									return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"orig-pool","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
								}
								driftedVer := foreignVersion
								if branch == "ambiguous_503" {
									driftedVer = "v1.32.1"
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":%q,"zone":"ru.AZ-1","version":%q,"status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, upgradePoolID, foreignClusterID, foreignName, driftedVer)), nil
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

					cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-drift", Secret: "sec-drift", ServiceAccountID: "sa-drift"}
					r := newAuditRegistry(t, rt, root, cfg, false)
					ctx := WithConsentSession(context.Background(), "mcp:post-owner-drift")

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

// Switching profile/account mid-call (between admission and read/POST, and
// between POST and boundToProjects return) MUST keep using the single pinned
// client & sender subject for the whole call so:
// (a) POST is never sent with the switched key's token;
// (b) original sender is never locked out of k8s_operation by a post-POST conflict;
// (c) k8s_operation sends GET /v3/operations/ with the admitted key's token;
// (d) general intent and change journal record the pinned sender sa-A.
func TestK8sUpgrade_ProfileSwitchWithinSingleCallPinsClientAndSender(t *testing.T) {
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
			var intentSendersAtPost []string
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
						for _, in := range intent.Pending(intent.Dir(root)) {
							if in.Tool == tool && in.Key != nil {
								intentSendersAtPost = append(intentSendersAtPost, in.Key.ServiceAccountID)
							}
						}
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
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a009","resourceId":%q,"done":false}`, idVal)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a009":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a009","resourceId":%q,"done":false}`, idVal)), nil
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
			ctx := WithConsentSession(context.Background(), "mcp:profile-switch")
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
			sentSub := jwtSub(strings.TrimPrefix(gotPostAuths[0], "Bearer "))
			if sentSub != "sa-a" {
				t.Fatalf("expected sent bearer token sub=sa-a, got %q", sentSub)
			}
			rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
			if err != nil || !found || rec.Key == nil || rec.Key.ServiceAccountID != sentSub {
				t.Fatalf("receipt must record verified sent token sub %q: found=%v rec=%+v err=%v", sentSub, found, rec, err)
			}
			mu.Lock()
			gotIntentSenders := slices.Clone(intentSendersAtPost)
			mu.Unlock()
			if len(gotIntentSenders) == 0 || !slices.Contains(gotIntentSenders, sentSub) || slices.Contains(gotIntentSenders, "sa-B") || slices.Contains(gotIntentSenders, "sa-b") {
				t.Fatalf("general intent during POST must record verified sent token sub %q, got %v", sentSub, gotIntentSenders)
			}
			journalLines, jErr := history.ReadAll(history.DirOf(intent.Dir(root)), nil)
			if jErr != nil || len(journalLines.Lines) == 0 {
				t.Fatalf("journal must record %s entry: err=%v lines=%+v", tool, jErr, journalLines.Lines)
			}
			var matched int
			for _, ln := range journalLines.Lines {
				if ln.Tool != tool {
					continue
				}
				matched++
				if ln.Key == nil || ln.Key.ServiceAccountID != sentSub {
					t.Fatalf("journal must attribute %s to verified sent token sub %q (not sa-B), got %+v", tool, sentSub, ln.Key)
				}
			}
			if matched == 0 {
				t.Fatalf("journal had no %s line: %+v", tool, journalLines.Lines)
			}

			// 3. Key B MUST NOT be allowed to read Key A's operation.
			mu.Lock()
			activeKey = "B"
			mu.Unlock()
			bOut, bErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a009"})
			if !bErr || answerReason(bOut) != clerrors.CodeConfigInvalid {
				t.Fatalf("Key B must be refused reading Key A's operation: err=%v %s", bErr, bOut)
			}

			// 4. Key A MUST still be able to read its own operation (not locked out by conflict!).
			//    And switching profile A -> B after admission inside k8s_operation must still send GET with tokA.
			mu.Lock()
			activeKey = "A"
			opGetAuths = nil
			mu.Unlock()
			aOut, aErr := r.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a009"})
			if aErr || !strings.Contains(aOut, "00000000-0000-4000-8000-00000000a009") {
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

// First receipt creation on a fresh temporary tree MUST sync every newly
// created parent directory bottom-up up to the existing ancestor, and a sync
// failure on any newly created ancestor aborts BEFORE POST (including on retry
// while the failure persists).
func TestK8sUpgrade_FirstReceiptSyncsNewlyCreatedParentsToExistingAncestor(t *testing.T) {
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
			ID:            "rec-sync-parent-1",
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
		var failParent atomic.Bool
		failParent.Store(true)
		prev := k8sUpgradeSyncDir
		k8sUpgradeSyncDir = func(dir string) error {
			if failParent.Load() && filepath.Clean(dir) == intentDir {
				return errors.New("parent dir sync boom")
			}
			return config.SyncDir(dir)
		}
		t.Cleanup(func() { k8sUpgradeSyncDir = prev })

		rec := k8sUpgradeReceipt{
			ID:            "rec-sync-parent-fail",
			Tool:          "k8s_upgrade",
			ResourceID:    upgradeClusterID,
			ProjectID:     auditProjUUID1,
			FromVersion:   "v1.31.4",
			TargetVersion: "v1.32.1",
			State:         k8sUpgradeReceiptPending,
			StartedAt:     clock.Now(),
			UpdatedAt:     clock.Now(),
		}
		// 1st attempt with failing parent fsync -> error, no receipt.
		if err := createK8sUpgradeReceiptExclusive(root, rec); err == nil {
			t.Fatal("1st attempt: expected parent directory sync error, got nil")
		}
		if _, found, _ := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); found {
			t.Fatal("1st attempt: failed parent sync must not leave a receipt file")
		}

		// 2nd attempt while parent fsync failure persists -> MUST fail again, no receipt.
		if err := createK8sUpgradeReceiptExclusive(root, rec); err == nil {
			t.Fatal("2nd attempt: persisting parent directory sync failure must still fail, got nil")
		}
		if _, found, _ := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); found {
			t.Fatal("2nd attempt: persisting failed parent sync must not create a receipt file")
		}

		// Clear failure -> 3rd attempt succeeds and persists receipt.
		failParent.Store(false)
		if err := createK8sUpgradeReceiptExclusive(root, rec); err != nil {
			t.Fatalf("3rd attempt after clearing parent sync failure: %v", err)
		}
		if got, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || !found || got.ID != rec.ID {
			t.Fatalf("3rd attempt: expected saved receipt, got found=%v rec=%+v err=%v", found, got, err)
		}
	})
}

// Updating receipt after observing an already-accepted upgrade in
// k8sUpgradeReview must distinguish "no new request sent, earlier upgrade
// accepted" from "nothing was sent to the cloud", and include next_tool to the
// verified resource card.
func TestK8sUpgrade_ObservedAcceptanceReceiptWriteErrorDistinguishesAndGuidesCard(t *testing.T) {
	root := t.TempDir()
	w := defaultUpgradeWorld()
	w.postStatus = http.StatusServiceUnavailable
	r := upgradeRegistryWithDir(t, w, root, "k8s-observed-key")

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

// Non-terminal operations (done=false) that also carry an error object such as
// {"code":0} or contradictory error fields MUST preserve the receipt on POST,
// on GET, and across restart for both k8s_upgrade and k8s_nodepool_upgrade,
// keeping POST count strictly at 1 until a consistent terminal outcome arrives.
func TestK8sUpgrade_NonTerminalOperationErrorPreservesReceipt(t *testing.T) {
	errPayloads := []struct {
		name string
		raw  string
	}{
		{"zero_code", `{"code":0}`},
		{"contradictory_nonzero", `{"code":13,"message":"transient non-terminal error"}`},
	}

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		for _, ep := range errPayloads {
			t.Run(tool+"_"+ep.name, func(t *testing.T) {
				root := t.TempDir()
				spec, _ := k8sUpgradeTargetOf(tool)
				idKey, idVal := spec.idArg, upgradeClusterID
				if spec.isPool {
					idVal = upgradePoolID
				}
				var mu sync.Mutex
				opDone := false
				opErrRaw := ep.raw

				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						mu.Lock()
						done := opDone
						errJSON := opErrRaw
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
							return jsonResp(200, fmt.Sprintf(`{"id":"op-nonterm-1","resourceId":%q,"done":false,"error":%s}`, idVal, errJSON)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-nonterm-1":
							return jsonResp(200, fmt.Sprintf(`{"id":"op-nonterm-1","resourceId":%q,"done":%v,"error":%s}`, idVal, done, errJSON)), nil
						default:
							return jsonResp(404, `{"message":"not found"}`), nil
						}
					},
				}

				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-nt", Secret: "s-nt", ServiceAccountID: "sa-nt"}
				r1 := newAuditRegistry(t, rt, root, cfg, false)
				ctx1 := WithConsentSession(context.Background(), "mcp:nonterm-1")

				// 1. POST returns done=false + error; GET during wait also returns done=false + error.
				//    Must stay upgrading, keep the receipt on disk, and send strictly 1 POST.
				prevText, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerStatus(prevText) != "confirmation_required" {
					t.Fatalf("preview: err=%v %s", isErr, prevText)
				}
				text, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
				if isErr || answerStatus(text) != "upgrading" || !strings.Contains(text, "op-nonterm-1") {
					t.Fatalf("POST done=false+error must stay upgrading: err=%v %s", isErr, text)
				}
				if rt.postCount() != 1 {
					t.Fatalf("posts=%d, want 1", rt.postCount())
				}
				if rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found || rec.OperationID != "op-nonterm-1" {
					t.Fatalf("receipt MUST be preserved on done=false+error: found=%v rec=%+v err=%v", found, rec, err)
				}

				// 2. Restart (fresh Registry) + confirmed repeat while GET still returns done=false + error:
				//    MUST preserve receipt, observe the same operation, and send 0 new POSTs.
				r2 := newAuditRegistry(t, rt, root, cfg, false)
				ctx2 := WithConsentSession(context.Background(), "mcp:nonterm-2")
				text2, isErr := r2.handlers[tool](ctx2, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if isErr || answerStatus(text2) != "upgrading" || !strings.Contains(text2, "op-nonterm-1") {
					t.Fatalf("after restart done=false+error must keep observing op-nonterm-1: err=%v %s", isErr, text2)
				}
				if rt.postCount() != 1 {
					t.Fatalf("after restart posts=%d, want 1", rt.postCount())
				}
				if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
					t.Fatalf("receipt MUST remain on disk after restart while done=false: found=%v err=%v", found, err)
				}

				// 3. Consistent terminal failure (done=true + non-zero error) removes receipt and refuses cleanly.
				mu.Lock()
				opDone = true
				opErrRaw = `{"code":13,"message":"confirmed terminal failure"}`
				mu.Unlock()
				text3, isErr := r2.handlers[tool](ctx2, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if !isErr || answerReason(text3) != clerrors.CodeAPIError || !strings.Contains(text3, "confirmed terminal failure") {
					t.Fatalf("consistent terminal failure: want API_ERROR, got err=%v %s", isErr, text3)
				}
				if rt.postCount() != 1 {
					t.Fatalf("after terminal failure posts=%d, want 1", rt.postCount())
				}
				if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || found {
					t.Fatalf("receipt should be removed after consistent terminal failure: found=%v err=%v", found, err)
				}
			})
		}
	}
}

// Operation provenance across key rotation and same-resource history:
// historical or foreign operations belonging to the SAME resource must never
// be applied to the current upgrade receipt or disclosed via k8s_operation.
// The current receipt stays preserved, only the verified card read path
// (k8s_get / k8s_nodepool_get) is returned, and 0 new POSTs are sent.
func TestK8sUpgrade_SameResourceHistoricalAndForeignOperationProvenance(t *testing.T) {
	const (
		oldErrSecret  = "HISTORICAL-OP-SECRET-FAILURE"
		noTsErrSecret = "TIMESTAMPLESS-OP-SECRET-FAILURE"
	)

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			baseNow := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			root := t.TempDir()
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			curCreated := baseNow.Format(time.RFC3339)
			oldCreated := baseNow.Add(-10 * time.Minute).Format(time.RFC3339)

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
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a010","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a010":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a010","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a011":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a011","resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q,"error":{"code":13,"message":%q}}`, idVal, oldCreated, oldCreated, oldErrSecret)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a012":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a012","resourceId":%q,"done":true,"error":{"code":13,"message":%q}}`, idVal, noTsErrSecret)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// 1. Sender A starts upgrade under key-v1.
			cfgA1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-a-v1", Secret: "sec-a-v1", ServiceAccountID: "sa-sender-A"}
			rA1 := newAuditRegistry(t, rt, root, cfgA1, true, auditProjUUID1)
			ctxA1 := WithConsentSession(context.Background(), "mcp:prov-a1")
			prevText, _ := rA1.handlers[tool](ctxA1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			text, isErr := rA1.handlers[tool](ctxA1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(text) != "upgrading" || rt.postCount() != 1 {
				t.Fatalf("start under Sender A key-v1: err=%v posts=%d %s", isErr, rt.postCount(), text)
			}
			origRec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
			if err != nil || !found || origRec.OperationCreatedAt != curCreated {
				t.Fatalf("want saved receipt with OperationCreatedAt=%q: found=%v rec=%+v err=%v", curCreated, found, origRec, err)
			}

			// 2. Different sender B on the SAME resource cannot read Sender A's operation or clear Sender A's receipt.
			cfgB := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-b-1", Secret: "sec-b-1", ServiceAccountID: "sa-sender-B"}
			rB := newAuditRegistry(t, rt, root, cfgB, true, auditProjUUID1)
			opGetsBefore := rt.getsMatching("/v3/operations/")
			bOpText, bOpErr := rB.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a010"})
			if !bOpErr || answerReason(bOpText) != clerrors.CodeConfigInvalid || rt.getsMatching("/v3/operations/") != opGetsBefore {
				t.Fatalf("Sender B must be refused k8s_operation BEFORE GET: err=%v gets_delta=%d %s", bOpErr, rt.getsMatching("/v3/operations/")-opGetsBefore, bOpText)
			}
			bUpgText, bUpgErr := rB.handlers[tool](WithConsentSession(context.Background(), "mcp:prov-b"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			if !bUpgErr || answerStatus(bUpgText) != "confirmation_required" || strings.Contains(bUpgText, "00000000-0000-4000-8000-00000000a010") || rt.postCount() != 1 {
				t.Fatalf("Sender B upgrade on Sender A's receipt must block without disclosing 00000000-0000-4000-8000-00000000a010: err=%v posts=%d %s", bUpgErr, rt.postCount(), bUpgText)
			}
			var bm map[string]any
			_ = json.Unmarshal([]byte(bUpgText), &bm)
			if bm["read_tool"] != spec.readTool || bm["next_tool"] != spec.readTool {
				t.Fatalf("Sender B refusal must guide verified card %s: %s", spec.readTool, bUpgText)
			}

			// 3. Same key (no rotation) with tampered receipt pointing to 00000000-0000-4000-8000-00000000a011:
			//    MAC mismatch refuses BEFORE GET, preserves receipt, and does not apply old error.
			tamperedSameKey := *origRec
			tamperedSameKey.OperationID = "00000000-0000-4000-8000-00000000a011"
			if err := saveK8sUpgradeReceipt(root, tamperedSameKey); err != nil {
				t.Fatal(err)
			}
			rA1Restart := newAuditRegistry(t, rt, root, cfgA1, true, auditProjUUID1)
			oldGetsBefore := rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a011")
			sameKeyText, sameKeyErr := rA1Restart.handlers[tool](WithConsentSession(context.Background(), "mcp:prov-a1-tamper"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			if !sameKeyErr || answerStatus(sameKeyText) != "confirmation_required" || strings.Contains(sameKeyText, oldErrSecret) || rt.postCount() != 1 {
				t.Fatalf("same-key MAC tamper must preserve receipt without applying old error: err=%v posts=%d %s", sameKeyErr, rt.postCount(), sameKeyText)
			}
			if rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a011") != oldGetsBefore {
				t.Fatalf("same-key MAC mismatch must refuse before polling historical operation")
			}
			if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
				t.Fatalf("receipt must be preserved on same-key MAC tamper: found=%v err=%v", found, err)
			}

			// 4. After same-SA key rotation (key-a-v1 -> key-a-v2) + restart:
			//    (a) historical failed op of the SAME resource (older createdAt) is rejected in BOTH upgrade and k8s_operation;
			//    (b) timestamp-less failed op of the SAME resource (even with OperationCreatedAt cleared) is ALSO rejected in BOTH.
			cfgA2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-a-v2", Secret: "sec-a-v2", ServiceAccountID: "sa-sender-A"}
			for _, tc := range []struct {
				name            string
				badOpID         string
				clearOpCreated  bool
				forbiddenSecret string
			}{
				{"historical_same_resource_op", "00000000-0000-4000-8000-00000000a011", false, oldErrSecret},
				{"historical_same_resource_cleared_ts", "00000000-0000-4000-8000-00000000a011", true, oldErrSecret},
				{"timestampless_failed_same_resource_op", "00000000-0000-4000-8000-00000000a012", true, noTsErrSecret},
			} {
				t.Run(tc.name, func(t *testing.T) {
					tampered := *origRec
					tampered.OperationID = tc.badOpID
					if tc.clearOpCreated {
						tampered.OperationCreatedAt = ""
					}
					if err := saveK8sUpgradeReceipt(root, tampered); err != nil {
						t.Fatal(err)
					}
					rA2 := newAuditRegistry(t, rt, root, cfgA2, true, auditProjUUID1)

					// Both upgrade recovery and k8s_operation must refuse, keep receipt, leak nothing, and guide to verified card.
					upgOut, upgErr := rA2.handlers[tool](WithConsentSession(context.Background(), "mcp:prov-rot-"+tc.name), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !upgErr || answerStatus(upgOut) != "confirmation_required" || rt.postCount() != 1 {
						t.Fatalf("rotated %s upgrade: want blocked confirmation_required and 1 POST, got err=%v posts=%d %s", tc.name, upgErr, rt.postCount(), upgOut)
					}
					if strings.Contains(upgOut, tc.forbiddenSecret) {
						t.Fatalf("rotated %s upgrade applied/leaked foreign error %q: %s", tc.name, tc.forbiddenSecret, upgOut)
					}
					var um map[string]any
					_ = json.Unmarshal([]byte(upgOut), &um)
					if um["read_tool"] != spec.readTool || um["next_tool"] != spec.readTool {
						t.Fatalf("rotated %s upgrade must guide verified card %s: %s", tc.name, spec.readTool, upgOut)
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
						t.Fatalf("rotated %s must preserve receipt on disk: found=%v err=%v", tc.name, found, err)
					}

					opOut, opErr := rA2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": tc.badOpID})
					if !opErr || answerReason(opOut) != clerrors.CodeConfigInvalid {
						t.Fatalf("rotated %s k8s_operation: want CONFIG_INVALID, got err=%v %s", tc.name, opErr, opOut)
					}
					if strings.Contains(opOut, tc.forbiddenSecret) {
						t.Fatalf("rotated %s k8s_operation leaked foreign error %q: %s", tc.name, tc.forbiddenSecret, opOut)
					}
					var om map[string]any
					_ = json.Unmarshal([]byte(opOut), &om)
					if om["read_tool"] != spec.readTool || om["next_tool"] != spec.readTool {
						t.Fatalf("rotated %s k8s_operation must guide verified card %s: %s", tc.name, spec.readTool, opOut)
					}
				})
			}

			// 5. Restore genuine receipt -> rotated key of same SA succeeds for 00000000-0000-4000-8000-00000000a010!
			if err := saveK8sUpgradeReceipt(root, *origRec); err != nil {
				t.Fatal(err)
			}
			rA2Good := newAuditRegistry(t, rt, root, cfgA2, true, auditProjUUID1)
			okOp, okOpErr := rA2Good.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a010"})
			if okOpErr || !strings.Contains(okOp, "00000000-0000-4000-8000-00000000a010") {
				t.Fatalf("genuine 00000000-0000-4000-8000-00000000a010 after same-SA rotation must succeed: err=%v %s", okOpErr, okOp)
			}
		})
	}
}

// During k8s_nodepool_upgrade recovery, if reading the parent cluster fails or
// returns a mismatched UUID, the response MUST be constructed solely from the
// verified request ID and receipt — leaking ZERO fields from the unverified
// node pool snapshot, keeping the receipt intact, and sending 0 extra POSTs.
func TestK8sNodePoolUpgrade_UnverifiedParentErrorDoesNotLeakPoolCard(t *testing.T) {
	const (
		unverifiedPoolName  = "UNVERIFIED-POOL-NAME-MARKER"
		unverifiedClusterID = "77777777-7777-4777-8777-777777777777"
		unverifiedPoolVer   = "v1.38.8"
		wrongParentUUID     = "66666666-6666-4666-8666-666666666666"
	)

	for _, mode := range []string{"parent_read_error", "parent_uuid_mismatch"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			var mu sync.Mutex
			inRecovery := false

			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					mu.Lock()
					recov := inRecovery
					mu.Unlock()
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"orig-cluster","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.32.1"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+unverifiedClusterID:
						if mode == "parent_read_error" {
							return jsonResp(http.StatusNotFound, `{"message":"parent cluster unavailable"}`), nil
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"mismatched-parent","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.32.1"}}`, wrongParentUUID, auditProjUUID2)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						if !recov {
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"orig-pool","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":%q,"zone":"ru.AZ-1","version":%q,"status":"OBJECT_STATUS_ERROR","versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`, upgradePoolID, unverifiedClusterID, unverifiedPoolName, unverifiedPoolVer)), nil
					case r.Method == http.MethodPost && r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-np-parent-1","resourceId":%q,"done":false}`, upgradePoolID)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-np-parent-1":
						return jsonResp(200, fmt.Sprintf(`{"id":"op-np-parent-1","resourceId":%q,"done":false}`, upgradePoolID)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-np", Secret: "s-np", ServiceAccountID: "sa-np"}
			r := newAuditRegistry(t, rt, root, cfg, false)
			ctx := WithConsentSession(context.Background(), "mcp:np-parent-"+mode)

			// 1. Start accepted node pool upgrade (1 POST).
			prevText, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}
			startText, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(startText) != "upgrading" || rt.postCount() != 1 {
				t.Fatalf("start: err=%v posts=%d %s", isErr, rt.postCount(), startText)
			}

			// 2. Recovery with unverified parent -> ZERO unverified pool markers leaked, receipt preserved, 0 extra POSTs.
			mu.Lock()
			inRecovery = true
			mu.Unlock()
			out, isErr := r.handlers["k8s_nodepool_upgrade"](ctx, map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1", "confirmed": true})
			if !isErr || answerStatus(out) != "confirmation_required" {
				t.Fatalf("recovery with unverified parent: want blocked confirmation_required, got err=%v %s", isErr, out)
			}
			for _, forbidden := range []string{unverifiedPoolName, unverifiedClusterID, unverifiedPoolVer, "OBJECT_STATUS_ERROR"} {
				if strings.Contains(out, forbidden) {
					t.Fatalf("recovery leaked unverified node pool marker %q: %s", forbidden, out)
				}
			}
			if _, found, err := loadK8sUpgradeReceipt(root, "k8s_nodepool_upgrade", upgradePoolID); err != nil || !found {
				t.Fatalf("receipt must be preserved when parent verification fails: found=%v err=%v", found, err)
			}
			if rt.postCount() != 1 {
				t.Fatalf("posts=%d, want 1 (0 extra POSTs)", rt.postCount())
			}
		})
	}
}

// Routine rotation of environment credentials (CLOUDRU_KEY_ID / CLOUDRU_SECRET,
// where Config.ServiceAccountID is empty) must resolve the verified IAM token
// subject (`sub` claim) so:
// (a) rotating to a new env key of the SAME service account continues observing
//
//	the receipt and reading k8s_operation with 0 new POSTs;
//
// (b) a key of a DIFFERENT service account is refused without disclosing receipt
//
//	fields and guides to the verified resource card (k8s_get / k8s_nodepool_get);
//
// (c) an opaque non-JWT token (unprovable subject) also fails closed safely.
func TestK8sUpgrade_EnvKeyRotationResolvesIAMSubject(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			root := t.TempDir()
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			opCreatedAt := clock.Now().UTC().Format(time.RFC3339)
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
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a013","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a013":
						return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a013","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			loadEnvCfg := func(keyID, secret string) config.Config {
				t.Setenv("CLOUDRU_KEY_ID", keyID)
				t.Setenv("CLOUDRU_SECRET", secret)
				t.Setenv("CLOUDRU_PROJECT_ID", auditProjUUID1)
				t.Setenv("CLOUDRU_REGION", "ru.AZ-1")
				t.Setenv(config.EnvConfigDir, t.TempDir())
				loaded, _, err := config.ResolveWithSources(config.Options{})
				if err != nil {
					t.Fatalf("config.ResolveWithSources: %v", err)
				}
				if loaded.ServiceAccountID != "" {
					t.Fatalf("expected empty Config.ServiceAccountID for env credentials, got %q", loaded.ServiceAccountID)
				}
				return loaded
			}

			// 1. Process 1 starts upgrade with env key v1 (Config.ServiceAccountID == ""), IAM JWT sub="sa-env-shared".
			cfgV1 := loadEnvCfg("env-key-v1", "env-sec-v1")
			r1 := newAuditRegistryWithAuth(t, rt, root, cfgV1, auditTokenForSub("sa-env-shared"), true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:env-rot-1")
			prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			startText, isErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if isErr || answerStatus(startText) != "upgrading" || rt.postCount() != 1 {
				t.Fatalf("start with env key v1: err=%v posts=%d %s", isErr, rt.postCount(), startText)
			}

			// 2. Process 2 rotates env key to v2 (still Config.ServiceAccountID == "") within SAME service account (sub="sa-env-shared").
			//    Both continuing upgrade observation and k8s_operation MUST succeed with 0 extra POSTs.
			cfgV2 := loadEnvCfg("env-key-v2", "env-sec-v2")
			r2 := newAuditRegistryWithAuth(t, rt, root, cfgV2, auditTokenForSub("sa-env-shared"), true, auditProjUUID1)
			contText, contErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:env-rot-2"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			if contErr || answerStatus(contText) != "upgrading" || !strings.Contains(contText, "00000000-0000-4000-8000-00000000a013") || rt.postCount() != 1 {
				t.Fatalf("same-SA env key rotation must continue observing receipt: err=%v posts=%d %s", contErr, rt.postCount(), contText)
			}
			opText, opErr := r2.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a013"})
			if opErr || !strings.Contains(opText, "00000000-0000-4000-8000-00000000a013") {
				t.Fatalf("same-SA env key rotation must allow k8s_operation: err=%v %s", opErr, opText)
			}

			// 3. Process 3 uses env key from a DIFFERENT service account (sub="sa-env-other"):
			//    MUST refuse without disclosing receipt fields, guide to verified resource card, keep receipt, 0 new POSTs.
			cfgOther := loadEnvCfg("env-key-other", "env-sec-other")
			rOther := newAuditRegistryWithAuth(t, rt, root, cfgOther, auditTokenForSub("sa-env-other"), true, auditProjUUID1)
			otherUpg, otherUpgErr := rOther.handlers[tool](WithConsentSession(context.Background(), "mcp:env-rot-other"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			if !otherUpgErr || answerStatus(otherUpg) != "confirmation_required" || strings.Contains(otherUpg, "00000000-0000-4000-8000-00000000a013") || rt.postCount() != 1 {
				t.Fatalf("different-SA env key must be blocked without leaking receipt: err=%v posts=%d %s", otherUpgErr, rt.postCount(), otherUpg)
			}
			var om map[string]any
			_ = json.Unmarshal([]byte(otherUpg), &om)
			if om["read_tool"] != spec.readTool || om["next_tool"] != spec.readTool {
				t.Fatalf("different-SA refusal must guide verified card %s: %s", spec.readTool, otherUpg)
			}
			getsBefore := rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a013")
			otherOp, otherOpErr := rOther.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a013"})
			if !otherOpErr || answerReason(otherOp) != clerrors.CodeConfigInvalid || rt.getsMatching("/v3/operations/00000000-0000-4000-8000-00000000a013") != getsBefore {
				t.Fatalf("different-SA env key must be refused k8s_operation BEFORE GET: err=%v %s", otherOpErr, otherOp)
			}

			// 4. Process 4 uses a rotated env key with an opaque non-JWT token (unprovable subject):
			//    MUST fail closed without leaking receipt fields and guide to verified resource card.
			cfgOpaque := loadEnvCfg("env-key-opaque", "env-sec-opaque")
			rOpaque := newAuditRegistryWithAuth(t, rt, root, cfgOpaque, namedStaticToken("opaque-no-jwt-sub"), true, auditProjUUID1)
			opaqueUpg, opaqueErr := rOpaque.handlers[tool](WithConsentSession(context.Background(), "mcp:env-rot-opaque"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			if !opaqueErr || answerStatus(opaqueUpg) != "confirmation_required" || strings.Contains(opaqueUpg, "00000000-0000-4000-8000-00000000a013") || rt.postCount() != 1 {
				t.Fatalf("unprovable rotated env key must fail closed without leaking receipt: err=%v posts=%d %s", opaqueErr, rt.postCount(), opaqueUpg)
			}
			var qm map[string]any
			_ = json.Unmarshal([]byte(opaqueUpg), &qm)
			if qm["read_tool"] != spec.readTool || qm["next_tool"] != spec.readTool {
				t.Fatalf("unprovable rotated env key refusal must guide verified card %s: %s", spec.readTool, opaqueUpg)
			}
		})
	}
}

// Unified operation-attempt provenance verification across all four paths:
// (1) primary POST, (2) primary GET/wait, (3) recovery after restart, and
// (4) k8s_operation (both bound and unbound).
// Contradictory timestamps before and after restart, as well as two operations
// of the same resource with missing or close timestamps (both in-progress and
// terminal), must preserve the receipt, send 0 extra POSTs, leak no foreign
// operation fields, and guide the operator to the verified resource card.
func TestK8sUpgrade_UnifiedOperationProvenanceAllFourPaths(t *testing.T) {
	const (
		postStaleSecret = "STALE-POST-OP-SECRET-ERR"
		getStaleSecret  = "STALE-GET-OP-SECRET-ERR"
		noTsRunSecret   = "TIMESTAMPLESS-RUNNING-OP"
		noTsFailSecret  = "TIMESTAMPLESS-FAILED-OP-SECRET"
		closeTsSecret   = "CLOSE-TIMESTAMP-OP-SECRET"
	)

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			baseNow := time.Date(2026, 12, 10, 18, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			curCreated := baseNow.Format(time.RFC3339)
			oldCreated := baseNow.Add(-10 * time.Minute).Format(time.RFC3339)
			closeCreated := baseNow.Add(5 * time.Second).Format(time.RFC3339)

			// (A) Primary POST returning a predating operation (both terminal error
			//     and in-progress) must NOT delete the receipt or store the stale
			//     operation ID; it must preserve an unknown receipt, leak no error
			//     text, direct to the verified card, and keep 0 extra POSTs on retry.
			for _, postDone := range []bool{true, false} {
				name := "primary_post_predating_running"
				if postDone {
					name = "primary_post_predating_terminal_error"
				}
				t.Run(name, func(t *testing.T) {
					root := t.TempDir()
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
								if postDone {
									return jsonResp(200, fmt.Sprintf(`{"id":"op-stale-post","resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q,"error":{"code":13,"message":%q}}`, idVal, oldCreated, oldCreated, postStaleSecret)), nil
								}
								return jsonResp(200, fmt.Sprintf(`{"id":"op-stale-post","resourceId":%q,"done":false,"createdAt":%q}`, idVal, oldCreated)), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}
					cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-post", Secret: "s-post", ServiceAccountID: "sa-post"}
					r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
					ctx := WithConsentSession(context.Background(), "mcp:prov-post")
					prevText, _ := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
					out, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if !isErr || rt.postCount() != 1 {
						t.Fatalf("predating POST must fail with 1 POST: err=%v posts=%d %s", isErr, rt.postCount(), out)
					}
					if strings.Contains(out, postStaleSecret) {
						t.Fatalf("predating POST leaked foreign error %q: %s", postStaleSecret, out)
					}
					var m map[string]any
					_ = json.Unmarshal([]byte(out), &m)
					if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool {
						t.Fatalf("predating POST must guide verified card %s: %s", spec.readTool, out)
					}
					rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
					if err != nil || !found || rec.State != k8sUpgradeReceiptUnknown || rec.OperationID != "" {
						t.Fatalf("predating POST must preserve unknown receipt without op ID: found=%v rec=%+v err=%v", found, rec, err)
					}
					// Follow-up retry after restart sends 0 extra POSTs.
					r2 := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
					retryOut, retryErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:prov-post-retry"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !retryErr || answerStatus(retryOut) != "confirmation_required" || rt.postCount() != 1 {
						t.Fatalf("retry after predating POST must stay blocked with 0 extra POSTs: err=%v posts=%d %s", retryErr, rt.postCount(), retryOut)
					}
				})
			}

			// (B) Contradictory timestamp on primary GET (before restart), recovery
			//     after restart, and k8s_operation (bound & unbound) MUST all refuse
			//     identically, preserve the receipt, leak nothing, and guide to card.
			for _, tc := range []struct {
				name      string
				getOpJSON string
			}{
				{
					"predating_terminal_error",
					fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a014","resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q,"error":{"code":13,"message":%q}}`, idVal, oldCreated, oldCreated, getStaleSecret),
				},
				{
					"close_shifted_createdAt_terminal_error",
					fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a014","resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q,"error":{"code":13,"message":%q}}`, idVal, closeCreated, closeCreated, getStaleSecret),
				},
				{
					"missing_createdAt_terminal_error",
					fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a014","resourceId":%q,"done":true,"error":{"code":13,"message":%q}}`, idVal, getStaleSecret),
				},
				{
					"close_shifted_createdAt_running",
					fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a014","resourceId":%q,"done":false,"createdAt":%q}`, idVal, closeCreated),
				},
			} {
				t.Run("same_attempt_get_vs_restart/"+tc.name, func(t *testing.T) {
					root := t.TempDir()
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
								return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a014","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a014":
								return jsonResp(200, tc.getOpJSON), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}
					cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "k-get", Secret: "s-get", ServiceAccountID: "sa-get"}
					r1 := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
					ctx1 := WithConsentSession(context.Background(), "mcp:prov-get-1")
					prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})

					// 1. Primary GET inside the same call (before restart).
					out1, err1 := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if !err1 || answerReason(out1) != clerrors.CodeConfigInvalid || rt.postCount() != 1 {
						t.Fatalf("primary GET %s: want CONFIG_INVALID and 1 POST, got err=%v posts=%d %s", tc.name, err1, rt.postCount(), out1)
					}
					if strings.Contains(out1, getStaleSecret) {
						t.Fatalf("primary GET %s leaked foreign error: %s", tc.name, out1)
					}
					var m1 map[string]any
					_ = json.Unmarshal([]byte(out1), &m1)
					if m1["read_tool"] != spec.readTool || m1["next_tool"] != spec.readTool {
						t.Fatalf("primary GET %s must guide verified card %s: %s", tc.name, spec.readTool, out1)
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
						t.Fatalf("primary GET %s must preserve receipt: found=%v err=%v", tc.name, found, err)
					}

					// 2. Recovery after restart produces the same refusal, receipt preserved, 0 extra POSTs.
					r2 := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
					out2, err2 := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:prov-get-2"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !err2 || answerStatus(out2) != "confirmation_required" || rt.postCount() != 1 {
						t.Fatalf("restart recovery %s: want blocked confirmation_required and 0 extra POSTs, got err=%v posts=%d %s", tc.name, err2, rt.postCount(), out2)
					}
					if strings.Contains(out2, getStaleSecret) {
						t.Fatalf("restart recovery %s leaked foreign error: %s", tc.name, out2)
					}
					var m2 map[string]any
					_ = json.Unmarshal([]byte(out2), &m2)
					if m2["read_tool"] != spec.readTool || m2["next_tool"] != spec.readTool {
						t.Fatalf("restart recovery %s must guide verified card %s: %s", tc.name, spec.readTool, out2)
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
						t.Fatalf("restart recovery %s must preserve receipt: found=%v err=%v", tc.name, found, err)
					}

					// 3. Direct k8s_operation (both bound and unbound) refuses identically without leaking fields.
					for _, bound := range []bool{true, false} {
						var allowed []string
						if bound {
							allowed = []string{auditProjUUID1}
						}
						rOp := newAuditRegistry(t, rt, root, cfg, bound, allowed...)
						opOut, opErr := rOp.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a014"})
						if !opErr || answerReason(opOut) != clerrors.CodeConfigInvalid {
							t.Fatalf("k8s_operation (bound=%v) %s: want CONFIG_INVALID, got err=%v %s", bound, tc.name, opErr, opOut)
						}
						if strings.Contains(opOut, getStaleSecret) || strings.Contains(opOut, closeCreated) || strings.Contains(opOut, oldCreated) {
							t.Fatalf("k8s_operation (bound=%v) %s leaked foreign op fields: %s", bound, tc.name, opOut)
						}
						var om map[string]any
						_ = json.Unmarshal([]byte(opOut), &om)
						if om["read_tool"] != spec.readTool || om["next_tool"] != spec.readTool {
							t.Fatalf("k8s_operation (bound=%v) %s must guide verified card %s: %s", bound, tc.name, spec.readTool, opOut)
						}
					}
				})
			}

			// (C) Two operations of the SAME resource after key rotation + restart:
			//     missing timestamps (BOTH in-progress done=false AND terminal done=true)
			//     and close timestamps (+5s inside clock skew, BOTH done=false AND done=true)
			//     MUST be refused in BOTH upgrade recovery AND k8s_operation, preserving
			//     the receipt, sending 0 extra POSTs, and leaking no foreign op fields.
			t.Run("rotated_two_ops_same_resource_missing_or_close_timestamps", func(t *testing.T) {
				root := t.TempDir()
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
							return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a015","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a015":
							return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a015","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a016":
							return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a016","resourceId":%q,"done":false,"updatedAt":%q,"error":{"code":0,"message":%q}}`, idVal, curCreated, noTsRunSecret)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a017":
							return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a017","resourceId":%q,"done":true,"error":{"code":13,"message":%q}}`, idVal, noTsFailSecret)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a018":
							return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a018","resourceId":%q,"done":false,"createdAt":%q}`, idVal, closeCreated)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a019":
							return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a019","resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q,"error":{"code":13,"message":%q}}`, idVal, closeCreated, closeCreated, closeTsSecret)), nil
						default:
							return jsonResp(404, `{"message":"not found"}`), nil
						}
					},
				}

				cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-rot-v1", Secret: "sec-rot-v1", ServiceAccountID: "sa-rot-shared"}
				r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
				ctx1 := WithConsentSession(context.Background(), "mcp:rot-two-ops")
				prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
				startOut, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
				if startErr || answerStatus(startOut) != "upgrading" || rt.postCount() != 1 {
					t.Fatalf("start under v1: err=%v posts=%d %s", startErr, rt.postCount(), startOut)
				}
				origRec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
				if err != nil || !found {
					t.Fatalf("load receipt: found=%v err=%v", found, err)
				}

				cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-rot-v2", Secret: "sec-rot-v2", ServiceAccountID: "sa-rot-shared"}
				for _, tc := range []struct {
					name            string
					opID            string
					clearOpCreated  bool
					forbiddenMarker string
				}{
					{"missing_ts_in_progress", "00000000-0000-4000-8000-00000000a016", true, noTsRunSecret},
					{"missing_ts_terminal_failure", "00000000-0000-4000-8000-00000000a017", true, noTsFailSecret},
					{"close_ts_in_progress", "00000000-0000-4000-8000-00000000a018", false, closeCreated},
					{"close_ts_terminal_failure", "00000000-0000-4000-8000-00000000a019", false, closeTsSecret},
				} {
					t.Run(tc.name, func(t *testing.T) {
						recCopy := *origRec
						recCopy.OperationID = tc.opID
						if tc.clearOpCreated {
							recCopy.OperationCreatedAt = ""
						}
						if err := saveK8sUpgradeReceipt(root, recCopy); err != nil {
							t.Fatal(err)
						}
						r2 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)

						// Upgrade recovery refuses, preserves receipt, 0 extra POSTs, guides card.
						upgOut, upgErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:rot-"+tc.name), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
						if !upgErr || answerStatus(upgOut) != "confirmation_required" || rt.postCount() != 1 {
							t.Fatalf("%s recovery: want blocked confirmation_required and 1 POST, got err=%v posts=%d %s", tc.name, upgErr, rt.postCount(), upgOut)
						}
						if strings.Contains(upgOut, tc.forbiddenMarker) {
							t.Fatalf("%s recovery leaked foreign op marker %q: %s", tc.name, tc.forbiddenMarker, upgOut)
						}
						var um map[string]any
						_ = json.Unmarshal([]byte(upgOut), &um)
						if um["read_tool"] != spec.readTool || um["next_tool"] != spec.readTool {
							t.Fatalf("%s recovery must guide verified card %s: %s", tc.name, spec.readTool, upgOut)
						}
						if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
							t.Fatalf("%s recovery must preserve receipt: found=%v err=%v", tc.name, found, err)
						}

						// k8s_operation (both bound and unbound) ALSO refuses, even for in-progress done=false!
						for _, bound := range []bool{true, false} {
							var allowed []string
							if bound {
								allowed = []string{auditProjUUID1}
							}
							rOp := newAuditRegistry(t, rt, root, cfgV2, bound, allowed...)
							opOut, opErr := rOp.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": tc.opID})
							if !opErr || answerReason(opOut) != clerrors.CodeConfigInvalid {
								t.Fatalf("%s k8s_operation (bound=%v): want CONFIG_INVALID, got err=%v %s", tc.name, bound, opErr, opOut)
							}
							if strings.Contains(opOut, tc.forbiddenMarker) || strings.Contains(opOut, `"done"`) {
								t.Fatalf("%s k8s_operation (bound=%v) leaked foreign op fields: %s", tc.name, bound, opOut)
							}
							var om map[string]any
							_ = json.Unmarshal([]byte(opOut), &om)
							if om["read_tool"] != spec.readTool || om["next_tool"] != spec.readTool {
								t.Fatalf("%s k8s_operation (bound=%v) must guide verified card %s: %s", tc.name, bound, spec.readTool, opOut)
							}
						}
					})
				}

				// Restoring genuine receipt with matching timestamp passes under rotated key.
				if err := saveK8sUpgradeReceipt(root, *origRec); err != nil {
					t.Fatal(err)
				}
				rGood := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
				okOp, okErr := rGood.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a015"})
				if okErr || !strings.Contains(okOp, "00000000-0000-4000-8000-00000000a015") {
					t.Fatalf("genuine 00000000-0000-4000-8000-00000000a015 after key rotation must succeed: err=%v %s", okErr, okOp)
				}
			})
		})
	}
}

// Profile ServiceAccountID vs actual IAM token `sub` consistency:
// (a) Positive: when Config.ServiceAccountID agrees with the token's `sub`
//
//	(exact or differing only by case), the sent bearer token's `sub`, the
//	dedicated upgrade receipt, the general intent, and the change journal all
//	record the exact same verified subject;
//
// (b) Negative: when Config.ServiceAccountID contradicts the token's `sub`,
//
//	both preview and confirmed upgrade calls (bound and unbound) are refused
//	with CONFIG_INVALID BEFORE POST (0 POSTs, 0 receipts), and k8s_operation
//	is refused before GET /v3/operations/.
func TestK8sUpgrade_ProfileSubjectConsistencyWithTokenSub(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			opCreatedAt := clock.Now().UTC().Format(time.RFC3339)

			// (a) Positive: exact and case-normalized profile SA vs token sub, bound & unbound.
			for _, tc := range []struct {
				name      string
				profileSA string
				tokenSub  string
				bound     bool
			}{
				{"exact_bound", "sa-verified-1", "sa-verified-1", true},
				{"case_normalized_bound", "SA-Verified-1", "sa-verified-1", true},
				{"case_normalized_unbound", "SA-Verified-1", "sa-verified-1", false},
			} {
				t.Run("positive_"+tc.name, func(t *testing.T) {
					root := t.TempDir()
					var mu sync.Mutex
					var postAuths []string
					var intentSendersAtPost []string
					rt := &auditUpgradeRT{
						handle: func(r *http.Request) (*http.Response, error) {
							if r.Method == http.MethodPost {
								mu.Lock()
								postAuths = append(postAuths, r.Header.Get("Authorization"))
								for _, in := range intent.Pending(intent.Dir(root)) {
									if in.Tool == tool && in.Key != nil {
										intentSendersAtPost = append(intentSendersAtPost, in.Key.ServiceAccountID)
									}
								}
								mu.Unlock()
							}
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
								return jsonResp(200, fmt.Sprintf(`{"id":"op-sub-ok","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-sub-ok":
								return jsonResp(200, fmt.Sprintf(`{"id":"op-sub-ok","resourceId":%q,"done":false,"createdAt":%q}`, idVal, opCreatedAt)), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}
					cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-sub-1", Secret: "sec-sub-1", ServiceAccountID: tc.profileSA}
					var allowed []string
					if tc.bound {
						allowed = []string{auditProjUUID1}
					}
					r := newAuditRegistryWithAuth(t, rt, root, cfg, auditTokenForSub(tc.tokenSub), tc.bound, allowed...)
					ctx := WithConsentSession(context.Background(), "mcp:sub-ok-"+tc.name)
					prevText, prevErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
					if !prevErr || answerStatus(prevText) != "confirmation_required" {
						t.Fatalf("preview: err=%v %s", prevErr, prevText)
					}
					out, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if isErr || answerStatus(out) != "upgrading" {
						t.Fatalf("upgrade: err=%v %s", isErr, out)
					}

					mu.Lock()
					gotAuths := slices.Clone(postAuths)
					gotIntents := slices.Clone(intentSendersAtPost)
					mu.Unlock()
					if len(gotAuths) != 1 {
						t.Fatalf("expected 1 POST Authorization header, got %v", gotAuths)
					}
					sentSub := jwtSub(strings.TrimPrefix(gotAuths[0], "Bearer "))
					if sentSub != tc.tokenSub {
						t.Fatalf("sent bearer sub=%q, want %q", sentSub, tc.tokenSub)
					}
					// 1. Dedicated receipt matches sentSub literally.
					rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
					if err != nil || !found || rec.Key == nil || rec.Key.ServiceAccountID != sentSub {
						t.Fatalf("dedicated receipt SA mismatch: want %q, found=%v rec=%+v err=%v", sentSub, found, rec, err)
					}
					// 2. General intent matches sentSub literally.
					if len(gotIntents) == 0 || !slices.Contains(gotIntents, sentSub) {
						t.Fatalf("general intent SA mismatch: want %q, got %v", sentSub, gotIntents)
					}
					for _, s := range gotIntents {
						if s != sentSub {
							t.Fatalf("general intent recorded mismatched SA %q, want %q", s, sentSub)
						}
					}
					// 3. Change journal matches sentSub literally.
					jLines, jErr := history.ReadAll(history.DirOf(intent.Dir(root)), nil)
					if jErr != nil {
						t.Fatalf("read journal: %v", jErr)
					}
					matched := 0
					for _, ln := range jLines.Lines {
						if ln.Tool != tool {
							continue
						}
						matched++
						if ln.Key == nil || ln.Key.ServiceAccountID != sentSub {
							t.Fatalf("journal SA mismatch: want %q, got %+v", sentSub, ln.Key)
						}
					}
					if matched == 0 {
						t.Fatalf("no journal line recorded for %s", tool)
					}
				})
			}

			// (b) Negative: contradictory profile (Config.ServiceAccountID != token sub)
			//     MUST refuse BEFORE POST (0 POSTs, 0 receipts) in both bound and unbound
			//     modes, and refuse k8s_operation BEFORE GET /v3/operations/.
			for _, bound := range []bool{true, false} {
				name := "negative_contradictory_unbound"
				if bound {
					name = "negative_contradictory_bound"
				}
				t.Run(name, func(t *testing.T) {
					root := t.TempDir()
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
							case r.Method == http.MethodPost:
								t.Fatalf("contradictory profile must NEVER send POST (%s)", r.URL.Path)
								return jsonResp(500, `{}`), nil
							case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/"):
								t.Fatalf("contradictory profile must NEVER send GET %s", r.URL.Path)
								return jsonResp(500, `{}`), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}
					cfgBad := config.Config{
						ProjectID:        auditProjUUID1,
						Region:           "ru.AZ-1",
						KeyID:            "key-bad-profile",
						Secret:           "sec-bad-profile",
						ServiceAccountID: "sa-stale-profile",
					}
					var allowed []string
					if bound {
						allowed = []string{auditProjUUID1}
					}
					rBad := newAuditRegistryWithAuth(t, rt, root, cfgBad, auditTokenForSub("sa-actual-token"), bound, allowed...)
					ctx := WithConsentSession(context.Background(), "mcp:bad-profile")

					// Preview refused before POST.
					prevOut, prevErr := rBad.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
					if !prevErr || answerReason(prevOut) != clerrors.CodeConfigInvalid || rt.postCount() != 0 {
						t.Fatalf("contradictory profile preview: want CONFIG_INVALID and 0 POST, got err=%v posts=%d %s", prevErr, rt.postCount(), prevOut)
					}
					// Confirmed call refused before POST and writes no receipt.
					confOut, confErr := rBad.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !confErr || answerReason(confOut) != clerrors.CodeConfigInvalid || rt.postCount() != 0 {
						t.Fatalf("contradictory profile confirmed: want CONFIG_INVALID and 0 POST, got err=%v posts=%d %s", confErr, rt.postCount(), confOut)
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || found {
						t.Fatalf("contradictory profile must not write receipt: found=%v err=%v", found, err)
					}
					// k8s_operation also refused before GET /v3/operations/.
					opOut, opErr := rBad.handlers["k8s_operation"](context.Background(), map[string]any{"operation_id": "00000000-0000-4000-8000-00000000a020"})
					if !opErr || answerReason(opOut) != clerrors.CodeConfigInvalid {
						t.Fatalf("contradictory profile k8s_operation: want CONFIG_INVALID, got err=%v %s", opErr, opOut)
					}
				})
			}
		})
	}
}

// Primary POST returning a terminal failure for the same resource without
// either createdAt or updatedAt cannot prove the failure belongs to the
// current attempt: the local receipt must be preserved, the verified resource
// card must be returned as the next step, no error details or rejected op ID
// may leak, and retries must send 0 additional POSTs.
// Likewise, after key rotation (when the previous receipt HMAC cannot be
// verified with the current key), recovery must NOT trust an unverified
// (operation_id, createdAt) pair from disk to clear the receipt barrier on a
// terminal operation outcome of the same resource.
func TestK8sUpgrade_UnprovenTerminalOperationPreservesReceipt(t *testing.T) {
	const (
		postNoTsSecret = "POST-NO-TIMESTAMPS-FAILURE-SECRET"
		rotOtherSecret = "ROTATED-OTHER-OP-FAILURE-SECRET"
		postNoTsOpID   = "op-post-nots-err"
		rotOtherOpID   = "op-rot-other-term"
		rotOtherDoneOK = "op-rot-other-done"
	)

	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}

			baseNow := time.Date(2026, 12, 10, 19, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			curCreated := baseNow.Format(time.RFC3339)
			otherCreated := baseNow.Add(3 * time.Second).Format(time.RFC3339)

			// Path 1: primary POST returns terminal failure of the same resource
			// with BOTH createdAt and updatedAt absent.
			t.Run("primary_post_terminal_error_without_timestamps", func(t *testing.T) {
				root := t.TempDir()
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
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":true,"error":{"code":9,"message":%q}}`, postNoTsOpID, idVal, postNoTsSecret)), nil
						default:
							return jsonResp(404, `{"message":"not found"}`), nil
						}
					},
				}

				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-nots-post", Secret: "sec-nots-post", ServiceAccountID: "sa-nots-post"}
				r1 := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
				ctx := WithConsentSession(context.Background(), "mcp:session-post-nots")
				prevText, isErr := r1.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
				if !isErr || answerStatus(prevText) != "confirmation_required" {
					t.Fatalf("preview: err=%v %s", isErr, prevText)
				}
				out, isErr := r1.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
				if !isErr || answerReason(out) != clerrors.CodeConfigInvalid || rt.postCount() != 1 {
					t.Fatalf("timestampless POST terminal error: want CONFIG_INVALID and 1 POST, got err=%v reason=%s posts=%d %s", isErr, answerReason(out), rt.postCount(), out)
				}
				if strings.Contains(out, postNoTsSecret) || strings.Contains(out, postNoTsOpID) {
					t.Fatalf("timestampless POST terminal error leaked rejected op fields: %s", out)
				}
				var m map[string]any
				_ = json.Unmarshal([]byte(out), &m)
				if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool {
					t.Fatalf("timestampless POST terminal error must guide verified card %s: %s", spec.readTool, out)
				}
				rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
				if err != nil || !found || rec.State != k8sUpgradeReceiptUnknown || rec.OperationID != "" {
					t.Fatalf("receipt must stay preserved as unknown without op ID: found=%v err=%v rec=%+v", found, err, rec)
				}

				// Retry after restart must stay blocked with 0 additional POSTs and
				// return structured read_tool / next_tool / next_args for the verified card.
				r2 := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
				retryOut, retryErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:session-post-nots-retry"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if !retryErr || answerStatus(retryOut) != "confirmation_required" || rt.postCount() != 1 {
					t.Fatalf("retry after timestampless POST error must stay blocked with 0 extra POSTs: err=%v posts=%d %s", retryErr, rt.postCount(), retryOut)
				}
				if strings.Contains(retryOut, postNoTsSecret) || strings.Contains(retryOut, postNoTsOpID) {
					t.Fatalf("retry after timestampless POST error leaked rejected op fields: %s", retryOut)
				}
				var retryMap map[string]any
				if err := json.Unmarshal([]byte(retryOut), &retryMap); err != nil {
					t.Fatalf("decode retryOut: %v (%s)", err, retryOut)
				}
				retryNextArgs, _ := retryMap["next_args"].(map[string]any)
				if retryMap["read_tool"] != spec.readTool || retryMap["next_tool"] != spec.readTool || retryNextArgs[idKey] != idVal {
					t.Fatalf("retry after timestampless POST error must return structured next_tool/read_tool/next_args for %s (%s=%s): %s", spec.readTool, idKey, idVal, retryOut)
				}
				if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
					t.Fatalf("receipt must remain preserved after retry: found=%v err=%v", found, err)
				}
			})

			// Path 2: recovery after key rotation (same SA, new key cannot verify
			// previous receipt HMAC) when the receipt points to another terminal
			// operation of the same resource (with matching operation_id + createdAt).
			for _, tc := range []struct {
				name            string
				opID            string
				opJSON          string
				forbiddenMarker string
			}{
				{
					"rotated_recovery_other_terminal_failure_same_resource",
					rotOtherOpID,
					fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q,"error":{"code":13,"message":%q}}`, rotOtherOpID, idVal, otherCreated, otherCreated, rotOtherSecret),
					rotOtherSecret,
				},
				{
					"rotated_recovery_other_done_without_version_change",
					rotOtherDoneOK,
					fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q}`, rotOtherDoneOK, idVal, otherCreated, otherCreated),
					rotOtherDoneOK,
				},
			} {
				t.Run(tc.name, func(t *testing.T) {
					root := t.TempDir()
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
								return jsonResp(200, fmt.Sprintf(`{"id":"op-rot-orig","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-rot-orig":
								return jsonResp(200, fmt.Sprintf(`{"id":"op-rot-orig","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/"+tc.opID:
								return jsonResp(200, tc.opJSON), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}

					// 1. Start upgrade under key-v1.
					cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-rot-term-v1", Secret: "sec-rot-term-v1", ServiceAccountID: "sa-rot-term"}
					r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
					ctx1 := WithConsentSession(context.Background(), "mcp:session-rot-start")
					prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
					startOut, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if startErr || answerStatus(startOut) != "upgrading" || rt.postCount() != 1 {
						t.Fatalf("start under v1: err=%v posts=%d %s", startErr, rt.postCount(), startOut)
					}

					// 2. Substitute BOTH operation_id AND operation_created_at in the
					//    on-disk receipt to match another operation of the same resource.
					rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
					if err != nil || !found {
						t.Fatalf("load receipt: found=%v err=%v", found, err)
					}
					tampered := *rec
					tampered.OperationID = tc.opID
					tampered.OperationCreatedAt = otherCreated
					if err := saveK8sUpgradeReceipt(root, tampered); err != nil {
						t.Fatal(err)
					}

					// 3. Rotate key to key-v2 of the same SA + restart: old HMAC cannot
					//    be verified, so recovery must preserve the receipt barrier,
					//    guide to the verified resource card, and send 0 extra POSTs.
					cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-rot-term-v2", Secret: "sec-rot-term-v2", ServiceAccountID: "sa-rot-term"}
					r2 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
					recOut, recErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:session-rot-recovery"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !recErr || answerStatus(recOut) != "confirmation_required" || rt.postCount() != 1 {
						t.Fatalf("rotated recovery %s: want blocked confirmation_required and 1 POST, got err=%v posts=%d %s", tc.name, recErr, rt.postCount(), recOut)
					}
					if strings.Contains(recOut, tc.forbiddenMarker) || strings.Contains(recOut, tc.opID) {
						t.Fatalf("rotated recovery %s leaked unverified op marker: %s", tc.name, recOut)
					}
					var um map[string]any
					_ = json.Unmarshal([]byte(recOut), &um)
					if um["read_tool"] != spec.readTool || um["next_tool"] != spec.readTool {
						t.Fatalf("rotated recovery %s must guide verified card %s: %s", tc.name, spec.readTool, recOut)
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
						t.Fatalf("rotated recovery %s must preserve receipt on disk: found=%v err=%v", tc.name, found, err)
					}
				})
			}
		})
	}
}

// During primary GET wait, a mismatch against the recorded OperationCreatedAt
// on the FIRST poll (even when done=false and within clock skew of StartedAt)
// must fail immediately without executing a second GET /v3/operations/ poll,
// preserve the receipt, and direct the caller to the verified resource card.
func TestK8sUpgrade_PrimaryGetWaitStopsImmediatelyOnCreatedAtMismatch(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			baseNow := time.Date(2026, 12, 10, 20, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			curCreated := baseNow.Format(time.RFC3339)
			shiftedCreated := baseNow.Add(5 * time.Second).Format(time.RFC3339)

			var opGetCalls atomic.Int32
			root := t.TempDir()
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
						return jsonResp(200, fmt.Sprintf(`{"id":"op-wait-ts","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-wait-ts":
						n := opGetCalls.Add(1)
						if n == 1 {
							// First GET returns done=false with shifted createdAt (within clock skew,
							// so ONLY checking against saved OperationCreatedAt catches it).
							return jsonResp(200, fmt.Sprintf(`{"id":"op-wait-ts","resourceId":%q,"done":false,"createdAt":%q}`, idVal, shiftedCreated)), nil
						}
						// Second GET would return matching createdAt + done=true if polling did not stop on poll #1.
						return jsonResp(200, fmt.Sprintf(`{"id":"op-wait-ts","resourceId":%q,"done":true,"createdAt":%q}`, idVal, curCreated)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-wait-ts", Secret: "sec-wait-ts", ServiceAccountID: "sa-wait-ts"}
			r := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
			ctx := WithConsentSession(context.Background(), "mcp:session-wait-ts")
			prevText, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1"})
			if !isErr || answerStatus(prevText) != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", isErr, prevText)
			}

			out, isErr := r.handlers[tool](ctx, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if !isErr || answerReason(out) != clerrors.CodeConfigInvalid {
				t.Fatalf("primary GET createdAt mismatch: want CONFIG_INVALID, got err=%v reason=%s %s", isErr, answerReason(out), out)
			}
			if got := opGetCalls.Load(); got != 1 {
				t.Fatalf("primary GET polling must stop immediately on first createdAt mismatch: got %d GETs, want 1", got)
			}
			var m map[string]any
			_ = json.Unmarshal([]byte(out), &m)
			if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool {
				t.Fatalf("primary GET mismatch must guide verified card %s: %s", spec.readTool, out)
			}
			if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
				t.Fatalf("receipt must be preserved: found=%v err=%v", found, err)
			}
			if rt.postCount() != 1 {
				t.Fatalf("posts=%d, want 1", rt.postCount())
			}
		})
	}
}

// Shared operation poller via k8s_operation must treat done=false with
// error={"code":0,"message":""} as non-terminal and keep polling until done.
func TestK8sOperation_WaitNonTerminalZeroCodeErrorContinuesPolling(t *testing.T) {
	root := t.TempDir()
	var opGets atomic.Int32
	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/00000000-0000-4000-8000-00000000a021":
				n := opGets.Add(1)
				if n == 1 {
					return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a021","resourceId":%q,"done":false,"error":{"code":0,"message":""}}`, upgradeClusterID)), nil
				}
				return jsonResp(200, fmt.Sprintf(`{"id":"00000000-0000-4000-8000-00000000a021","resourceId":%q,"done":true}`, upgradeClusterID)), nil
			default:
				return jsonResp(404, `{"message":"not found"}`), nil
			}
		},
	}
	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-zero-err", Secret: "sec-zero-err"}
	r := newAuditRegistry(t, rt, root, cfg, false)

	out, isErr := r.handlers["k8s_operation"](context.Background(), map[string]any{
		"operation_id": "00000000-0000-4000-8000-00000000a021",
		"wait_seconds": 5,
	})
	if isErr {
		t.Fatalf("k8s_operation wait failed: %s", out)
	}
	if got := opGets.Load(); got != 2 {
		t.Fatalf("expected 2 operation polls (zero-code error must not terminate wait), got %d", got)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil {
		t.Fatalf("decode k8s_operation response: %v (%s)", err, out)
	}
	if m["done"] != true {
		t.Fatalf("expected final done=true after polling past zero-code error, got %s", out)
	}
}

// After key rotation (when the old receipt HMAC can no longer be verified), a
// done=true operation without error must NOT delete the receipt barrier simply
// because the card's current version matches an unverified rec.TargetVersion
// while the original attempt targeted another version. Both cluster and node
// pool upgrades must keep the receipt on disk, guide the caller to the
// verified card in next_tool/read_tool, and send 0 additional POSTs.
func TestK8sUpgrade_RotatedKeyDoneOpRequiresVerifiedTargetVersion(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			baseNow := time.Date(2026, 12, 11, 10, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			curCreated := baseNow.Format(time.RFC3339)
			doneOpID := "op-rot-done-other"
			doneCreated := baseNow.Add(3 * time.Second).Format(time.RFC3339)

			for _, mode := range []string{"done_op_matching_current_card", "stripped_op_matching_current_card"} {
				t.Run(mode, func(t *testing.T) {
					root := t.TempDir()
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
								return jsonResp(200, fmt.Sprintf(`{"id":"op-rot-target-orig","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/op-rot-target-orig":
								return jsonResp(200, fmt.Sprintf(`{"id":"op-rot-target-orig","resourceId":%q,"done":false,"createdAt":%q}`, idVal, curCreated)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/"+doneOpID:
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":true,"createdAt":%q,"updatedAt":%q}`, doneOpID, idVal, doneCreated, doneCreated)), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}

					// 1. Start original upgrade attempt targeting v1.32.1 under key-v1.
					cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-rot-tv-v1", Secret: "sec-rot-tv-v1", ServiceAccountID: "sa-rot-tv"}
					r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
					ctx1 := WithConsentSession(context.Background(), "mcp:rot-tv-start")
					prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
					startOut, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if startErr || answerStatus(startOut) != "upgrading" || rt.postCount() != 1 {
						t.Fatalf("start under v1: err=%v posts=%d %s", startErr, rt.postCount(), startOut)
					}

					// 2. Tamper on-disk receipt so TargetVersion matches the card's
					//    current version (v1.31.4), while the original attempt aimed
					//    for v1.32.1.
					rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
					if err != nil || !found {
						t.Fatalf("load receipt: found=%v err=%v", found, err)
					}
					tampered := *rec
					tampered.TargetVersion = "v1.31.4"
					if mode == "done_op_matching_current_card" {
						tampered.OperationID = doneOpID
						tampered.OperationCreatedAt = doneCreated
					} else {
						tampered.OperationID = ""
						tampered.OperationCreatedAt = ""
						tampered.OperationMAC = nil
					}
					if err := saveK8sUpgradeReceipt(root, tampered); err != nil {
						t.Fatal(err)
					}

					// 3. Rotate key within the same SA and restart. Recovery must
					//    NOT trust unverified rec.TargetVersion, must keep the
					//    receipt on disk, return the card in next_tool, and send 0
					//    additional POSTs.
					cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-rot-tv-v2", Secret: "sec-rot-tv-v2", ServiceAccountID: "sa-rot-tv"}
					r2 := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
					recOut, recErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:rot-tv-retry"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if !recErr || answerStatus(recOut) != "confirmation_required" || rt.postCount() != 1 {
						t.Fatalf("%s: want blocked confirmation_required with 1 POST, got err=%v posts=%d %s", mode, recErr, rt.postCount(), recOut)
					}
					if strings.Contains(recOut, doneOpID) {
						t.Fatalf("%s: leaked unverified op ID %q: %s", mode, doneOpID, recOut)
					}
					var rm map[string]any
					if err := json.Unmarshal([]byte(recOut), &rm); err != nil {
						t.Fatalf("decode recovery output: %v (%s)", err, recOut)
					}
					nextArgs, _ := rm["next_args"].(map[string]any)
					if rm["read_tool"] != spec.readTool || rm["next_tool"] != spec.readTool || nextArgs[idKey] != idVal {
						t.Fatalf("%s: must guide verified card %s (%s=%s): %s", mode, spec.readTool, idKey, idVal, recOut)
					}
					if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
						t.Fatalf("%s: receipt must remain preserved on disk: found=%v err=%v", mode, found, err)
					}
				})
			}
		})
	}
}

// When the verified resource card reports a terminal error phase (FAILED),
// both retry review and planner must preserve the confirmed phase message and
// guide the caller to the verified card with next_tool/read_tool/next_args,
// while including operation_id ONLY when provenance is proven (never echoing a
// tampered same-key or unverified post-rotation rec.OperationID anywhere in
// the serialized response).
func TestK8sUpgrade_TerminalPhaseHidesUnverifiedOperationIDAndGuidesCard(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			failedPhase := "CLUSTER_UPGRADE_PHASE_FAILED"
			if spec.isPool {
				idVal = upgradePoolID
				failedPhase = "NODE_POOL_UPGRADE_PHASE_FAILED"
			}
			baseNow := time.Date(2026, 12, 11, 11, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			curCreated := baseNow.Format(time.RFC3339)
			origOpID := "op-phase-orig-1"
			foreignOpID := "op-foreign-secret-999"

			var cardFailed atomic.Bool
			root := t.TempDir()
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						ver := "v1.31.4"
						if spec.isPool {
							ver = "v1.32.1"
						}
						cpPhaseJSON := ""
						if !spec.isPool && cardFailed.Load() {
							cpPhaseJSON = fmt.Sprintf(`,"upgradeInfo":{"phase":%q}`, failedPhase)
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q%s},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver, cpPhaseJSON)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						phaseJSON := ""
						if spec.isPool && cardFailed.Load() {
							phaseJSON = fmt.Sprintf(`,"upgradeInfo":{"phase":%q}`, failedPhase)
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}%s}`, upgradePoolID, upgradeClusterID, phaseJSON)), nil
					case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":false,"createdAt":%q}`, origOpID, idVal, curCreated)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/"+origOpID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":false,"createdAt":%q}`, origOpID, idVal, curCreated)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/"+foreignOpID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":false,"createdAt":%q}`, foreignOpID, idVal, curCreated)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// 1. Start genuine upgrade under key-v1.
			cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-phase-v1", Secret: "sec-phase-v1", ServiceAccountID: "sa-phase"}
			r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:phase-start")
			prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			startOut, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if startErr || answerStatus(startOut) != "upgrading" || rt.postCount() != 1 {
				t.Fatalf("start under v1: err=%v posts=%d %s", startErr, rt.postCount(), startOut)
			}
			origRec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
			if err != nil || !found {
				t.Fatalf("load receipt: found=%v err=%v", found, err)
			}

			// Switch the verified card into terminal FAILED phase.
			cardFailed.Store(true)

			assertPhaseResponse := func(t *testing.T, label, out string, isErr bool, wantOpID string, forbiddenOpID string) {
				t.Helper()
				if !isErr || answerReason(out) != clerrors.CodeAPIError {
					t.Fatalf("%s: want API_ERROR, got err=%v reason=%s %s", label, isErr, answerReason(out), out)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("%s: decode json: %v (%s)", label, err, out)
				}
				if m["phase"] != failedPhase || m[idKey] != idVal {
					t.Fatalf("%s: must report confirmed phase %s and %s=%s: %s", label, failedPhase, idKey, idVal, out)
				}
				nextArgs, _ := m["next_args"].(map[string]any)
				if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool || nextArgs[idKey] != idVal {
					t.Fatalf("%s: must return read_tool/next_tool/next_args for %s (%s=%s): %s", label, spec.readTool, idKey, idVal, out)
				}
				if wantOpID != "" {
					if m["operation_id"] != wantOpID {
						t.Fatalf("%s: want verified operation_id=%q: %s", label, wantOpID, out)
					}
				} else {
					if _, has := m["operation_id"]; has {
						t.Fatalf("%s: must not include unverified operation_id: %s", label, out)
					}
				}
				if forbiddenOpID != "" && strings.Contains(out, forbiddenOpID) {
					t.Fatalf("%s: serialized response leaked unverified operation_id %q: %s", label, forbiddenOpID, out)
				}
			}

			// 2. Positive control: valid same-key HMAC includes verified operation_id and next_tool.
			okOut, okErr := r1.handlers[tool](WithConsentSession(context.Background(), "mcp:phase-ok"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			assertPhaseResponse(t, "verified_same_key_review", okOut, okErr, origOpID, foreignOpID)
			okPlan, okPlanErr := r1.planK8sResourceUpgrade(withCallProject(context.Background(), auditProjUUID1), map[string]any{idKey: idVal, "version": "v1.32.1"}, spec)
			if okPlanErr != nil || okPlan == nil {
				t.Fatalf("verified_same_key_plan: err=%v plan=%v", okPlanErr, okPlan)
			}
			assertPhaseResponse(t, "verified_same_key_plan", okPlan.answer, okPlan.answerErr, origOpID, foreignOpID)

			// 3. Same key, tampered rec.OperationID (invalid HMAC): both review and planner
			//    must omit foreignOpID everywhere in the serialized response.
			tampered := *origRec
			tampered.OperationID = foreignOpID
			if err := saveK8sUpgradeReceipt(root, tampered); err != nil {
				t.Fatal(err)
			}
			rSame := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
			badOut, badErr := rSame.handlers[tool](WithConsentSession(context.Background(), "mcp:phase-tampered"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			assertPhaseResponse(t, "tampered_same_key_review", badOut, badErr, "", foreignOpID)
			badPlan, badPlanErr := rSame.planK8sResourceUpgrade(withCallProject(context.Background(), auditProjUUID1), map[string]any{idKey: idVal, "version": "v1.32.1"}, spec)
			if badPlanErr != nil || badPlan == nil {
				t.Fatalf("tampered_same_key_plan: err=%v plan=%v", badPlanErr, badPlan)
			}
			assertPhaseResponse(t, "tampered_same_key_plan", badPlan.answer, badPlan.answerErr, "", foreignOpID)

			// 4. Rotated key + restart with unverified foreignOpID on disk: both review
			//    and planner must omit foreignOpID everywhere and guide the verified card.
			cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-phase-v2", Secret: "sec-phase-v2", ServiceAccountID: "sa-phase"}
			rRot := newAuditRegistry(t, rt, root, cfgV2, true, auditProjUUID1)
			rotOut, rotErr := rRot.handlers[tool](WithConsentSession(context.Background(), "mcp:phase-rot"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			assertPhaseResponse(t, "rotated_unverified_review", rotOut, rotErr, "", foreignOpID)
			rotPlan, rotPlanErr := rRot.planK8sResourceUpgrade(withCallProject(context.Background(), auditProjUUID1), map[string]any{idKey: idVal, "version": "v1.32.1"}, spec)
			if rotPlanErr != nil || rotPlan == nil {
				t.Fatalf("rotated_unverified_plan: err=%v plan=%v", rotPlanErr, rotPlan)
			}
			assertPhaseResponse(t, "rotated_unverified_plan", rotPlan.answer, rotPlan.answerErr, "", foreignOpID)

			if rt.postCount() != 1 {
				t.Fatalf("expected 1 total POST across all phase refusals, got %d", rt.postCount())
			}
			if _, found, err := loadK8sUpgradeReceipt(root, tool, idVal); err != nil || !found {
				t.Fatalf("receipt must remain preserved on disk: found=%v err=%v", found, err)
			}
		})
	}
}

// An incomplete receipt without operation_id (empty KeyFingerprint, missing
// ReceiptMAC, or tampered TargetVersion) must NEVER lose its barrier when the
// card's current version matches rec.TargetVersion. Both cluster and node pool
// upgrades must keep the receipt on disk, guide next_tool to the verified card,
// emit no new preview, and send 0 additional POSTs. A genuine signed receipt
// without operation_id (after 503) still clears once the card reaches the
// authenticated TargetVersion under the same key.
func TestK8sUpgrade_IncompleteReceiptPreservesBarrierOnMatchingCard(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			baseNow := time.Date(2026, 12, 12, 6, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			for _, mode := range []string{
				"empty_key_fingerprint_same_sa_no_op",
				"missing_receipt_mac_same_key_no_op",
				"tampered_target_version_same_key_no_op",
			} {
				t.Run(mode, func(t *testing.T) {
					root := t.TempDir()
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
								return jsonResp(503, `{"message":"backend timeout"}`), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}

					// 1. Start genuine upgrade under key-v1 -> 503 leaves unknown receipt without operation_id.
					cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-incomp-v1", Secret: "sec-incomp-v1", ServiceAccountID: "sa-incomp"}
					r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
					ctx1 := WithConsentSession(context.Background(), "mcp:incomp-start")
					prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
					_, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if !startErr || rt.postCount() != 1 {
						t.Fatalf("start 503: want error and 1 POST, got err=%v posts=%d", startErr, rt.postCount())
					}

					// 2. Corrupt/strip the receipt so TargetVersion matches card's current version (v1.31.4).
					rec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
					if err != nil || !found {
						t.Fatalf("load receipt: found=%v err=%v", found, err)
					}
					broken := *rec
					broken.TargetVersion = "v1.31.4"
					broken.OperationID = ""
					broken.OperationCreatedAt = ""
					broken.OperationMAC = nil
					switch mode {
					case "empty_key_fingerprint_same_sa_no_op":
						broken.KeyFingerprint = ""
						broken.ReceiptMAC = nil
					case "missing_receipt_mac_same_key_no_op":
						broken.ReceiptMAC = nil
					case "tampered_target_version_same_key_no_op":
						// Keep original KeyFingerprint and ReceiptMAC (signed for v1.32.1),
						// while TargetVersion was altered to v1.31.4.
					}
					if err := saveK8sUpgradeReceipt(root, broken); err != nil {
						t.Fatal(err)
					}

					// 3. Restart and retry (both confirmed and unconfirmed preview attempts):
					//    receipt MUST stay on disk, next_tool -> card, NO preview, 0 additional POSTs.
					r2 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
					for _, confirmed := range []bool{false, true} {
						args := map[string]any{idKey: idVal, "version": "v1.32.1"}
						if confirmed {
							args["confirmed"] = true
						}
						out, isErr := r2.handlers[tool](WithConsentSession(context.Background(), fmt.Sprintf("mcp:incomp-retry-%v", confirmed)), args)
						if !isErr || answerStatus(out) != "confirmation_required" || rt.postCount() != 1 {
							t.Fatalf("%s (confirmed=%v): want blocked confirmation_required with 1 POST, got err=%v posts=%d %s", mode, confirmed, isErr, rt.postCount(), out)
						}
						var m map[string]any
						if err := json.Unmarshal([]byte(out), &m); err != nil {
							t.Fatalf("%s: decode output: %v (%s)", mode, err, out)
						}
						if _, hasPreview := m["preview"]; hasPreview {
							t.Fatalf("%s (confirmed=%v): must NOT open a new preview: %s", mode, confirmed, out)
						}
						if _, hasPreviewID := m["preview_id"]; hasPreviewID {
							t.Fatalf("%s (confirmed=%v): must NOT issue preview_id: %s", mode, confirmed, out)
						}
						nextArgs, _ := m["next_args"].(map[string]any)
						if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool || nextArgs[idKey] != idVal {
							t.Fatalf("%s (confirmed=%v): must guide verified card %s (%s=%s): %s", mode, confirmed, spec.readTool, idKey, idVal, out)
						}
						if _, stillThere, lerr := loadK8sUpgradeReceipt(root, tool, idVal); lerr != nil || !stillThere {
							t.Fatalf("%s (confirmed=%v): receipt must stay preserved on disk: found=%v err=%v", mode, confirmed, stillThere, lerr)
						}
					}
				})
			}

			// Positive control: genuine signed receipt without operation_id (after 503)
			// clears cleanly once the card reaches the authenticated TargetVersion under the same key.
			t.Run("genuine_signed_no_op_clears_on_verified_target", func(t *testing.T) {
				root := t.TempDir()
				var upgraded atomic.Bool
				rt := &auditUpgradeRT{
					handle: func(r *http.Request) (*http.Response, error) {
						switch {
						case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
							ver := "v1.31.4"
							if spec.isPool || upgraded.Load() {
								ver = "v1.32.1"
							}
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver)), nil
						case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
							ver := "v1.31.4"
							if upgraded.Load() {
								ver = "v1.32.1"
							}
							return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":%q,"status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID, ver)), nil
						case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
							return jsonResp(503, `{"message":"backend timeout"}`), nil
						default:
							return jsonResp(404, `{"message":"not found"}`), nil
						}
					},
				}
				cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-gen-no-op", Secret: "sec-gen-no-op", ServiceAccountID: "sa-gen-no-op"}
				r1 := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
				ctx1 := WithConsentSession(context.Background(), "mcp:gen-start")
				prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
				_, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
				if !startErr || rt.postCount() != 1 {
					t.Fatalf("start 503: want error and 1 POST, got err=%v posts=%d", startErr, rt.postCount())
				}
				upgraded.Store(true)
				r2 := newAuditRegistry(t, rt, root, cfg, true, auditProjUUID1)
				out, isErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:gen-done"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
				if isErr || answerStatus(out) != "already_upgraded" || rt.postCount() != 1 {
					t.Fatalf("genuine signed receipt completion: want already_upgraded with 1 POST, got err=%v posts=%d %s", isErr, rt.postCount(), out)
				}
				if _, stillThere, lerr := loadK8sUpgradeReceipt(root, tool, idVal); lerr != nil || stillThere {
					t.Fatalf("genuine signed receipt should be removed after authenticated completion: found=%v err=%v", stillThere, lerr)
				}
			})
		})
	}
}

// When a genuine upgrade receipt observes an operation that already reports
// done=true while the resource card still reports OBJECT_STATUS_UPGRADING
// (both after key rotation + restart and on same-key restart), both cluster
// and node pool upgrades must guide next_tool to the resource card
// (k8s_get / k8s_nodepool_get) instead of polling k8s_operation again, while
// keeping the receipt on disk and sending 0 additional POSTs.
func TestK8sUpgrade_DoneOpWithActiveCardGuidesResourceCard(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			baseNow := time.Date(2026, 12, 12, 6, 30, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			opID := "op-done-active-card"
			opCreated := baseNow.Format(time.RFC3339)

			for _, mode := range []string{"rotated_key_restart", "same_key_restart"} {
				t.Run(mode, func(t *testing.T) {
					root := t.TempDir()
					var opDone atomic.Bool
					var cardUpgrading atomic.Bool
					rt := &auditUpgradeRT{
						handle: func(r *http.Request) (*http.Response, error) {
							switch {
							case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
								ver := "v1.31.4"
								st := "OBJECT_STATUS_RUNNING"
								ui := ""
								if spec.isPool {
									ver = "v1.32.1"
								} else if cardUpgrading.Load() {
									st = k8sStatusUpgrading
									ui = `,"upgradeInfo":{"desiredVersion":"v1.32.1","phase":"CLUSTER_UPGRADE_PHASE_IN_PROGRESS"}`
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":%q,"projectId":%q,"controlPlane":{"version":%q%s},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, st, auditProjUUID1, ver, ui)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
								st := "OBJECT_STATUS_RUNNING"
								ui := ""
								if spec.isPool && cardUpgrading.Load() {
									st = k8sStatusUpgrading
									ui = `,"upgradeInfo":{"desiredVersion":"v1.32.1","phase":"NODE_POOL_UPGRADE_PHASE_IN_PROGRESS"}`
								}
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":%q,"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}%s}`, upgradePoolID, upgradeClusterID, st, ui)), nil
							case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
								cardUpgrading.Store(true)
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":false,"createdAt":%q}`, opID, idVal, opCreated)), nil
							case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/"+opID:
								return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":%v,"createdAt":%q,"updatedAt":%q}`, opID, idVal, opDone.Load(), opCreated, opCreated)), nil
							default:
								return jsonResp(404, `{"message":"not found"}`), nil
							}
						},
					}

					// 1. Start genuine upgrade under key-v1.
					cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-done-act-v1", Secret: "sec-done-act-v1", ServiceAccountID: "sa-done-act"}
					r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
					ctx1 := WithConsentSession(context.Background(), "mcp:done-act-start")
					prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
					startOut, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
					if startErr || answerStatus(startOut) != "upgrading" || rt.postCount() != 1 {
						t.Fatalf("start: err=%v posts=%d %s", startErr, rt.postCount(), startOut)
					}

					// 2. Operation now reports done=true while the resource card still shows OBJECT_STATUS_UPGRADING.
					opDone.Store(true)
					retryCfg := cfgV1
					if mode == "rotated_key_restart" {
						retryCfg = config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-done-act-v2", Secret: "sec-done-act-v2", ServiceAccountID: "sa-done-act"}
					}
					r2 := newAuditRegistry(t, rt, root, retryCfg, true, auditProjUUID1)
					out, isErr := r2.handlers[tool](WithConsentSession(context.Background(), "mcp:done-act-retry"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
					if isErr || answerStatus(out) != "upgrading" || rt.postCount() != 1 {
						t.Fatalf("%s: want status=upgrading with 1 POST, got err=%v posts=%d %s", mode, isErr, rt.postCount(), out)
					}
					var m map[string]any
					if err := json.Unmarshal([]byte(out), &m); err != nil {
						t.Fatalf("%s: decode json: %v (%s)", mode, err, out)
					}
					nextArgs, _ := m["next_args"].(map[string]any)
					if m["next_tool"] != spec.readTool || m["read_tool"] != spec.readTool || nextArgs[idKey] != idVal {
						t.Fatalf("%s: done op + active card must guide %s (%s=%s), not k8s_operation: %s", mode, spec.readTool, idKey, idVal, out)
					}
					if _, stillThere, lerr := loadK8sUpgradeReceipt(root, tool, idVal); lerr != nil || !stillThere {
						t.Fatalf("%s: receipt must remain preserved on disk: found=%v err=%v", mode, stillThere, lerr)
					}
				})
			}
		})
	}
}

// When reading the resource card fails during recovery, k8sUpgradeBlockedUnknown
// must include OperationID ONLY when verified by a valid current-key HMAC.
// Tampered, empty-fingerprint, or post-rotation operation IDs must be omitted
// from BOTH top-level fields and nested interrupted metadata (and absent from
// the entire serialized JSON response), while keeping the receipt on disk and
// sending 0 additional POSTs.
func TestK8sUpgrade_CardReadErrorHidesUnverifiedOperationID(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			idKey, idVal := spec.idArg, upgradeClusterID
			if spec.isPool {
				idVal = upgradePoolID
			}
			baseNow := time.Date(2026, 12, 12, 7, 0, 0, 0, time.UTC)
			prevClock := clock.Now
			clock.Now = func() time.Time { return baseNow }
			t.Cleanup(func() { clock.Now = prevClock })

			origOpID := "op-card-err-orig-1"
			foreignOpID := "op-card-err-foreign-999"
			opCreated := baseNow.Format(time.RFC3339)

			var failCardRead atomic.Bool
			root := t.TempDir()
			rt := &auditUpgradeRT{
				handle: func(r *http.Request) (*http.Response, error) {
					switch {
					case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
						if failCardRead.Load() {
							return jsonResp(404, `{"message":"cluster read failed"}`), nil
						}
						ver := "v1.31.4"
						if spec.isPool {
							ver = "v1.32.1"
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":%q},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradeClusterID, auditProjUUID1, ver)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
						if failCardRead.Load() {
							return jsonResp(404, `{"message":"node pool read failed"}`), nil
						}
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
					case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":false,"createdAt":%q}`, origOpID, idVal, opCreated)), nil
					case r.Method == http.MethodGet && r.URL.Path == "/v3/operations/"+origOpID:
						return jsonResp(200, fmt.Sprintf(`{"id":%q,"resourceId":%q,"done":false,"createdAt":%q}`, origOpID, idVal, opCreated)), nil
					default:
						return jsonResp(404, `{"message":"not found"}`), nil
					}
				},
			}

			// 1. Start genuine upgrade under key-v1.
			cfgV1 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-carderr-v1", Secret: "sec-carderr-v1", ServiceAccountID: "sa-carderr"}
			r1 := newAuditRegistry(t, rt, root, cfgV1, true, auditProjUUID1)
			ctx1 := WithConsentSession(context.Background(), "mcp:carderr-start")
			prevText, _ := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1"})
			startOut, startErr := r1.handlers[tool](ctx1, map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true, "preview_id": previewIDOf(t, prevText)})
			if startErr || answerStatus(startOut) != "upgrading" || rt.postCount() != 1 {
				t.Fatalf("start: err=%v posts=%d %s", startErr, rt.postCount(), startOut)
			}
			origRec, found, err := loadK8sUpgradeReceipt(root, tool, idVal)
			if err != nil || !found {
				t.Fatalf("load receipt: found=%v err=%v", found, err)
			}

			// Simulate card read error during recovery.
			failCardRead.Store(true)
			stateDirHint := filepath.ToSlash(filepath.Join(".evo", "intents"))

			assertCardErr := func(t *testing.T, label, out string, isErr bool, wantOpID, forbiddenOpID string) {
				t.Helper()
				if !isErr || answerStatus(out) != "confirmation_required" || rt.postCount() != 1 {
					t.Fatalf("%s: want blocked confirmation_required with 1 POST, got err=%v posts=%d %s", label, isErr, rt.postCount(), out)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(out), &m); err != nil {
					t.Fatalf("%s: decode json: %v (%s)", label, err, out)
				}
				nextArgs, _ := m["next_args"].(map[string]any)
				if m["read_tool"] != spec.readTool || m["next_tool"] != spec.readTool || nextArgs[idKey] != idVal {
					t.Fatalf("%s: must guide %s (%s=%s): %s", label, spec.readTool, idKey, idVal, out)
				}
				if msg, _ := m["message"].(string); !strings.Contains(msg, stateDirHint) {
					t.Fatalf("%s: unknown message should mention state directory scope (%s): %s", label, stateDirHint, out)
				}
				in, _ := m["interrupted"].(map[string]any)
				if wantOpID != "" {
					if m["operation_id"] != wantOpID || in["operation_id"] != wantOpID {
						t.Fatalf("%s: want verified operation_id=%q at top and interrupted: %s", label, wantOpID, out)
					}
				} else {
					if _, hasTop := m["operation_id"]; hasTop {
						t.Fatalf("%s: must NOT include top-level operation_id: %s", label, out)
					}
					if _, hasNested := in["operation_id"]; hasNested {
						t.Fatalf("%s: must NOT include interrupted.operation_id: %s", label, out)
					}
				}
				if forbiddenOpID != "" && strings.Contains(out, forbiddenOpID) {
					t.Fatalf("%s: serialized JSON leaked unverified operation_id %q: %s", label, forbiddenOpID, out)
				}
				if _, stillThere, lerr := loadK8sUpgradeReceipt(root, tool, idVal); lerr != nil || !stillThere {
					t.Fatalf("%s: receipt must remain preserved on disk: found=%v err=%v", label, stillThere, lerr)
				}
			}

			// 2. Positive control: valid same-key HMAC includes verified origOpID.
			// Use unbound mode so the card read error directly hits k8sUpgradeReview's
			// readK8sUpgradeSnapshot early return -> k8sUpgradeBlockedUnknown.
			rSame := newAuditRegistry(t, rt, root, cfgV1, false)
			okOut, okErr := rSame.handlers[tool](WithConsentSession(context.Background(), "mcp:carderr-ok"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			assertCardErr(t, "verified_same_key", okOut, okErr, origOpID, foreignOpID)

			// 3. Rotated key + restart on genuine receipt: origOpID cannot be verified by current-key HMAC -> omitted everywhere.
			cfgV2 := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-carderr-v2", Secret: "sec-carderr-v2", ServiceAccountID: "sa-carderr"}
			rRot := newAuditRegistry(t, rt, root, cfgV2, false)
			rotOut, rotErr := rRot.handlers[tool](WithConsentSession(context.Background(), "mcp:carderr-rot"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			assertCardErr(t, "rotated_key_restart", rotOut, rotErr, "", origOpID)

			// 4. Same key, tampered OperationID (invalid HMAC): foreignOpID omitted everywhere.
			tampered := *origRec
			tampered.OperationID = foreignOpID
			if err := saveK8sUpgradeReceipt(root, tampered); err != nil {
				t.Fatal(err)
			}
			badOut, badErr := rSame.handlers[tool](WithConsentSession(context.Background(), "mcp:carderr-tampered"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			assertCardErr(t, "tampered_same_key", badOut, badErr, "", foreignOpID)

			// 5. Empty KeyFingerprint + matching SA + foreign OperationID: foreignOpID omitted everywhere.
			noFP := *origRec
			noFP.KeyFingerprint = ""
			noFP.OperationID = foreignOpID
			if err := saveK8sUpgradeReceipt(root, noFP); err != nil {
				t.Fatal(err)
			}
			noFPOut, noFPErr := rSame.handlers[tool](WithConsentSession(context.Background(), "mcp:carderr-nofp"), map[string]any{idKey: idVal, "version": "v1.32.1", "confirmed": true})
			assertCardErr(t, "empty_fingerprint_same_sa", noFPOut, noFPErr, "", foreignOpID)
		})
	}
}

// Russian preview wording uses correct accusative case for node pools
// ("необратимо обновляет группу узлов") and capitalizes the sentence after the
// period for both cluster and node pool previews.
func TestK8sUpgrade_RussianPreviewWording(t *testing.T) {
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	root := t.TempDir()
	rt := &auditUpgradeRT{
		handle: func(r *http.Request) (*http.Response, error) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"name":"c1","status":"OBJECT_STATUS_RUNNING","projectId":%q,"controlPlane":{"version":"v1.32.1"},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.2"]}}`, upgradeClusterID, auditProjUUID1)), nil
			case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
				return jsonResp(200, fmt.Sprintf(`{"id":%q,"clusterId":%q,"name":"np1","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING","versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1"]}}`, upgradePoolID, upgradeClusterID)), nil
			default:
				return jsonResp(404, `{"message":"not found"}`), nil
			}
		},
	}
	cfg := config.Config{ProjectID: auditProjUUID1, Region: "ru.AZ-1", KeyID: "key-ru-wording", Secret: "sec-ru-wording"}
	r := newAuditRegistry(t, rt, root, cfg, false)

	npOut, npErr := r.handlers["k8s_nodepool_upgrade"](context.Background(), map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
	if !npErr || answerStatus(npOut) != "confirmation_required" {
		t.Fatalf("nodepool preview: err=%v %s", npErr, npOut)
	}
	var npMap map[string]any
	if err := json.Unmarshal([]byte(npOut), &npMap); err != nil {
		t.Fatalf("decode nodepool preview: %v", err)
	}
	npMsg, _ := npMap["message"].(string)
	if !strings.Contains(npMsg, "необратимо обновляет группу узлов") || strings.Contains(npMsg, "необратимо обновляет группа узлов") {
		t.Fatalf("nodepool RU preview must use accusative case: %q", npMsg)
	}
	if !strings.Contains(npMsg, ". Узлы будут пересозданы") {
		t.Fatalf("nodepool RU preview must capitalize sentence after period: %q", npMsg)
	}

	clOut, clErr := r.handlers["k8s_upgrade"](context.Background(), map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.2"})
	if !clErr || answerStatus(clOut) != "confirmation_required" {
		t.Fatalf("cluster preview: err=%v %s", clErr, clOut)
	}
	var clMap map[string]any
	if err := json.Unmarshal([]byte(clOut), &clMap); err != nil {
		t.Fatalf("decode cluster preview: %v", err)
	}
	clMsg, _ := clMap["message"].(string)
	if !strings.Contains(clMsg, "необратимо обновляет кластер Kubernetes") || !strings.Contains(clMsg, ". Компоненты плоскости управления будут обновлены") {
		t.Fatalf("cluster RU preview wording mismatch: %q", clMsg)
	}
}
