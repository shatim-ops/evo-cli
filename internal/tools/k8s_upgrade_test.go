// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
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
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
)

const (
	upgradeClusterID = "00000000-0000-0000-0000-0000000000e1"
	upgradePoolID    = "00000000-0000-0000-0000-0000000000d1"
)

type upgradeWorld struct {
	mu                sync.Mutex
	clusterName       string
	clusterStatus     string
	clusterVersion    string
	clusterAvail      []string
	clusterDesired    string
	clusterPhase      string
	poolName          string
	poolStatus        string
	poolVersion       string
	poolClusterID     string // defaults to upgradeClusterID unless set to "-" (omit)
	poolAvail         []string
	poolDesired       string
	poolPhase         string
	getErr            error
	getStatus         int
	clusterGetStatus  int
	postStatus        int
	postErr           error
	postEmptyOpID     bool
	postAcceptedState string // if non-empty, mutates status after POST even on 503/EOF
	postAcceptedVer   string
	postAcceptedDes   string
	opRuns            bool
	opError           string
	opResourceID      string // optional override for GET /v3/operations/{id} resourceId
	opEmptyResourceID bool   // when true, GET /v3/operations/{id} omits resourceId
	lastPostTarget    string
	opCreatedAt       map[string]string
	opGetStatus       int
	afterOpStatus     string
	afterOpVersion    string
	afterOpPhase      string
	onPost            func()
	onOpGet           func()
	posts             []string
	postBodies        []string
	gets              []string
}

func defaultUpgradeWorld() *upgradeWorld {
	return &upgradeWorld{
		clusterName:    "k8s-prod",
		clusterStatus:  poolRunning,
		clusterVersion: "v1.31.4",
		clusterAvail:   []string{"v1.32.1", "v1.31.8"},
		poolName:       "pool-main",
		poolStatus:     poolRunning,
		poolVersion:    "v1.31.4",
		poolAvail:      []string{"v1.32.1", "v1.31.8"},
	}
}

func defaultUpgradeWorldFor(tool string) *upgradeWorld {
	w := defaultUpgradeWorld()
	if tool == "k8s_nodepool_upgrade" {
		// Control plane is already upgraded to v1.32.1 before upgrading the node pool.
		w.clusterVersion = "v1.32.1"
	}
	return w
}

func (w *upgradeWorld) postCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.posts)
}

func (w *upgradeWorld) getCount() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return len(w.gets)
}

func (w *upgradeWorld) clusterJSON() string {
	avail, _ := json.Marshal(w.clusterAvail)
	cp := map[string]any{}
	if w.clusterVersion != "" {
		cp["version"] = w.clusterVersion
	}
	if w.clusterDesired != "" || w.clusterPhase != "" {
		ui := map[string]any{}
		if w.clusterDesired != "" {
			ui["desiredVersion"] = w.clusterDesired
		}
		if w.clusterPhase != "" {
			ui["phase"] = w.clusterPhase
		}
		cp["upgradeInfo"] = ui
	}
	cpJSON, _ := json.Marshal(cp)
	nameJSON, _ := json.Marshal(w.clusterName)
	return fmt.Sprintf(`{"id":%q,"name":%s,"status":%q,"projectId":"proj-1","controlPlane":%s,"versionUpgrade":{"upgradeAvailable":%v,"availableVersions":%s}}`,
		upgradeClusterID, nameJSON, w.clusterStatus, cpJSON, len(w.clusterAvail) > 0, avail)
}

func (w *upgradeWorld) poolJSON() string {
	avail, _ := json.Marshal(w.poolAvail)
	cid := upgradeClusterID
	if w.poolClusterID == "-" {
		cid = ""
	} else if w.poolClusterID != "" {
		cid = w.poolClusterID
	}
	obj := map[string]any{
		"id":      upgradePoolID,
		"name":    w.poolName,
		"zone":    "ru.AZ-1",
		"version": w.poolVersion,
		"status":  w.poolStatus,
		"scalePolicy": map[string]any{
			"fixedScale": map[string]any{"count": 2},
		},
		"versionUpgrade": map[string]any{
			"upgradeAvailable":  len(w.poolAvail) > 0,
			"availableVersions": json.RawMessage(avail),
		},
	}
	if cid != "" {
		obj["clusterId"] = cid
	}
	if w.poolDesired != "" || w.poolPhase != "" {
		ui := map[string]any{}
		if w.poolDesired != "" {
			ui["desiredVersion"] = w.poolDesired
		}
		if w.poolPhase != "" {
			ui["phase"] = w.poolPhase
		}
		obj["upgradeInfo"] = ui
	}
	b, _ := json.Marshal(obj)
	return string(b)
}

func (w *upgradeWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	var hook func()
	rec := httptest.NewRecorder()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+upgradeClusterID:
		w.gets = append(w.gets, r.URL.Path)
		if w.getErr != nil {
			err := w.getErr
			w.mu.Unlock()
			return nil, err
		}
		if w.clusterGetStatus != 0 {
			http.Error(rec, `{"message":"cluster read failed"}`, w.clusterGetStatus)
			break
		}
		if w.getStatus != 0 {
			http.Error(rec, `{"message":"cluster read failed"}`, w.getStatus)
			break
		}
		_, _ = io.WriteString(rec, w.clusterJSON())
	case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+upgradePoolID:
		w.gets = append(w.gets, r.URL.Path)
		if w.getErr != nil {
			err := w.getErr
			w.mu.Unlock()
			return nil, err
		}
		if w.getStatus != 0 {
			http.Error(rec, `{"message":"nodepool read failed"}`, w.getStatus)
			break
		}
		_, _ = io.WriteString(rec, w.poolJSON())
	case r.Method == http.MethodPost && (r.URL.Path == "/v3/clusters/"+upgradeClusterID+":upgrade" || r.URL.Path == "/v3/nodePools/"+upgradePoolID+":upgrade"):
		isPool := strings.Contains(r.URL.Path, "/nodePools/")
		b, _ := io.ReadAll(r.Body)
		w.posts = append(w.posts, r.URL.Path)
		w.postBodies = append(w.postBodies, string(b))
		hook = w.onPost
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		targetVer := stringArg(body, "version")
		if w.postAcceptedState != "" {
			if isPool {
				w.poolStatus = w.postAcceptedState
				if w.postAcceptedVer != "" {
					w.poolVersion = w.postAcceptedVer
				}
				w.poolDesired = w.postAcceptedDes
			} else {
				w.clusterStatus = w.postAcceptedState
				if w.postAcceptedVer != "" {
					w.clusterVersion = w.postAcceptedVer
				}
				w.clusterDesired = w.postAcceptedDes
			}
		}
		if w.postErr != nil {
			err := w.postErr
			w.mu.Unlock()
			if hook != nil {
				hook()
			}
			return nil, err
		}
		if w.postStatus != 0 {
			http.Error(rec, fmt.Sprintf(`{"message":"upgrade status %d"}`, w.postStatus), w.postStatus)
			break
		}
		if w.postEmptyOpID {
			_, _ = io.WriteString(rec, `{}`)
			break
		}
		resID := upgradeClusterID
		if isPool {
			resID = upgradePoolID
			w.lastPostTarget = upgradePoolID
			if w.afterOpStatus != "" {
				w.poolStatus = w.afterOpStatus
			} else if !w.opRuns && w.opError == "" {
				w.poolStatus = poolRunning
				w.poolVersion = targetVer
				w.poolDesired = ""
			} else {
				w.poolStatus = k8sStatusUpgrading
				w.poolDesired = targetVer
			}
			if w.afterOpVersion != "" {
				w.poolVersion = w.afterOpVersion
			}
			if w.afterOpPhase != "" {
				w.poolPhase = w.afterOpPhase
			}
		} else {
			w.lastPostTarget = upgradeClusterID
			if w.afterOpStatus != "" {
				w.clusterStatus = w.afterOpStatus
			} else if !w.opRuns && w.opError == "" {
				w.clusterStatus = poolRunning
				w.clusterVersion = targetVer
				w.clusterDesired = ""
			} else {
				w.clusterStatus = k8sStatusUpgrading
				w.clusterDesired = targetVer
			}
			if w.afterOpVersion != "" {
				w.clusterVersion = w.afterOpVersion
			}
			if w.afterOpPhase != "" {
				w.clusterPhase = w.afterOpPhase
			}
		}
		opID := fmt.Sprintf("op-upg-%d", len(w.posts))
		if w.opCreatedAt == nil {
			w.opCreatedAt = map[string]string{}
		}
		created := clock.Now().UTC().Format(time.RFC3339)
		w.opCreatedAt[opID] = created
		_, _ = fmt.Fprintf(rec, `{"id":%q,"resourceId":%q,"done":false,"createdAt":%q}`, opID, resID, created)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/"):
		hook = w.onOpGet
		if w.opGetStatus != 0 {
			http.Error(rec, `{"message":"op read failed"}`, w.opGetStatus)
			break
		}
		opID := strings.TrimPrefix(r.URL.Path, "/v3/operations/")
		resID := w.opResourceID
		if resID == "" && !w.opEmptyResourceID {
			resID = w.lastPostTarget
			if resID == "" {
				resID = upgradeClusterID
			}
		}
		resField := ""
		if resID != "" {
			resField = fmt.Sprintf(`,"resourceId":%q`, resID)
		}
		createdField := ""
		if ts := w.opCreatedAt[opID]; ts != "" {
			createdField = fmt.Sprintf(`,"createdAt":%q`, ts)
		}
		if w.opError != "" {
			_, _ = fmt.Fprintf(rec, `{"id":%q%s%s,"done":true,"error":%s}`, opID, resField, createdField, w.opError)
			break
		}
		_, _ = fmt.Fprintf(rec, `{"id":%q%s%s,"done":%v}`, opID, resField, createdField, !w.opRuns)
	default:
		http.Error(rec, `{"message":"unexpected: `+r.Method+` `+r.URL.Path+`"}`, http.StatusNotFound)
	}
	w.mu.Unlock()
	if hook != nil {
		hook()
	}
	return rec.Result(), nil
}

func upgradeRegistryWithDir(t *testing.T, w *upgradeWorld, root, keyID string) *Registry {
	t.Helper()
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
	if keyID == "" {
		keyID = "k8s-upgrade-key"
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: "proj-1", Region: "ru.AZ-1", KeyID: keyID, Secret: "test-secret"},
			Auth:     staticToken{},
			StateDir: root,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(root)
	return r
}

func upgradeRegistry(t *testing.T, w *upgradeWorld) *Registry {
	t.Helper()
	return upgradeRegistryWithDir(t, w, t.TempDir(), "k8s-upgrade-key")
}

// upgradeBudgetRegistry keeps the production wait and poll intervals so
// budget tests prove the MCP call budget cuts the wait without spinning under
// -race on Windows.
func upgradeBudgetRegistry(t *testing.T, w *upgradeWorld) *Registry {
	t.Helper()
	faultToolsIsolate(t)
	prevTransport := httpretry.DefaultBase
	httpretry.DefaultBase = w
	t.Cleanup(func() { httpretry.DefaultBase = prevTransport })
	root := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: "proj-1", Region: "ru.AZ-1", KeyID: "k8s-upgrade-key", Secret: "test-secret"},
			Auth:     staticToken{},
			StateDir: root,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(root)
	return r
}

// previewThenConfirm runs the required preview call (asserting confirmation_required
// and 0 new POSTs) and then runs the matching confirmed=true call.
func previewThenConfirm(t *testing.T, r *Registry, w *upgradeWorld, tool string, baseArgs map[string]any) (map[string]any, string, bool) {
	t.Helper()
	beforePosts := w.postCount()
	prevArgs := make(map[string]any, len(baseArgs))
	for k, v := range baseArgs {
		if k == "confirmed" {
			continue
		}
		prevArgs[k] = v
	}
	pm, ptext, perr := callNamed(t, r, tool, prevArgs)
	if !perr || pm["status"] != "confirmation_required" || w.postCount() != beforePosts {
		t.Fatalf("%s preview before confirm: want confirmation_required with 0 new POST, got err=%v posts=%d %s", tool, perr, w.postCount()-beforePosts, ptext)
	}
	pid := stringArg(pm, "preview_id")
	if pid == "" {
		t.Fatalf("%s preview before confirm missing preview_id: %s", tool, ptext)
	}
	confArgs := make(map[string]any, len(prevArgs)+2)
	for k, v := range prevArgs {
		confArgs[k] = v
	}
	confArgs["confirmed"] = true
	confArgs["preview_id"] = pid
	return callNamed(t, r, tool, confArgs)
}

// upgradeStateRow is what k8s_upgrade / k8s_nodepool_upgrade answers in each
// status of the specification enum (scripts/api-contract-states.json).
type upgradeStateRow string

const (
	upgradeRowAsks         upgradeStateRow = "asks"
	upgradeRowTransitional upgradeStateRow = "refused: transitional"
	upgradeRowUpgrading    upgradeStateRow = "refused: upgrading"
	upgradeRowGoing        upgradeStateRow = "refused: nothing to upgrade"
	upgradeRowNotRunning   upgradeStateRow = "refused: not running"
)

var k8sUpgradeStateRows = map[string]map[string]upgradeStateRow{
	"k8s_upgrade": {
		"OBJECT_STATUS_PENDING":      upgradeRowTransitional,
		"OBJECT_STATUS_PROVISIONING": upgradeRowTransitional,
		"OBJECT_STATUS_RUNNING":      upgradeRowAsks,
		"OBJECT_STATUS_RESUMING":     upgradeRowTransitional,
		"OBJECT_STATUS_DELETING":     upgradeRowGoing,
		"OBJECT_STATUS_ERROR":        upgradeRowNotRunning,
		"OBJECT_STATUS_SCALING_UP":   upgradeRowTransitional,
		"OBJECT_STATUS_SCALING_DOWN": upgradeRowTransitional,
		"OBJECT_STATUS_STOPPING":     upgradeRowTransitional,
		"OBJECT_STATUS_STOPPED":      upgradeRowNotRunning,
		"OBJECT_STATUS_SUSPENDING":   upgradeRowTransitional,
		"OBJECT_STATUS_SUSPENDED":    upgradeRowNotRunning,
		"OBJECT_STATUS_UPGRADING":    upgradeRowUpgrading,
		"OBJECT_STATUS_EDITING":      upgradeRowTransitional,
		"OBJECT_STATUS_ADDING":       upgradeRowTransitional,
		"OBJECT_STATUS_DELETED":      upgradeRowGoing,
	},
	"k8s_nodepool_upgrade": {
		"OBJECT_STATUS_PENDING":      upgradeRowTransitional,
		"OBJECT_STATUS_PROVISIONING": upgradeRowTransitional,
		"OBJECT_STATUS_RUNNING":      upgradeRowAsks,
		"OBJECT_STATUS_RESUMING":     upgradeRowTransitional,
		"OBJECT_STATUS_DELETING":     upgradeRowGoing,
		"OBJECT_STATUS_ERROR":        upgradeRowNotRunning,
		"OBJECT_STATUS_SCALING_UP":   upgradeRowTransitional,
		"OBJECT_STATUS_SCALING_DOWN": upgradeRowTransitional,
		"OBJECT_STATUS_STOPPING":     upgradeRowTransitional,
		"OBJECT_STATUS_STOPPED":      upgradeRowNotRunning,
		"OBJECT_STATUS_SUSPENDING":   upgradeRowTransitional,
		"OBJECT_STATUS_SUSPENDED":    upgradeRowNotRunning,
		"OBJECT_STATUS_UPGRADING":    upgradeRowUpgrading,
		"OBJECT_STATUS_EDITING":      upgradeRowTransitional,
		"OBJECT_STATUS_ADDING":       upgradeRowTransitional,
		"OBJECT_STATUS_DELETED":      upgradeRowGoing,
	},
}

func init() { addStateRows(stateRowsOf, k8sUpgradeStateRows) }

func TestK8sUpgrade_EveryStatusOfTheSpecHasAWorld(t *testing.T) {
	for tool, rows := range k8sUpgradeStateRows {
		spec, _ := k8sUpgradeTargetOf(tool)
		targetID := upgradeClusterID
		if spec.isPool {
			targetID = upgradePoolID
		}
		for status, row := range rows {
			for _, confirmed := range []bool{false, true} {
				w := defaultUpgradeWorldFor(tool)
				if spec.isPool {
					w.poolStatus = status
					if status == k8sStatusUpgrading {
						w.poolDesired = "v1.31.8"
					}
				} else {
					w.clusterStatus = status
					if status == k8sStatusUpgrading {
						w.clusterDesired = "v1.31.8"
					}
				}
				r := upgradeRegistry(t, w)
				args := map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": confirmed}
				var m map[string]any
				var text string
				var isErr bool
				if row == upgradeRowAsks && confirmed {
					m, text, isErr = previewThenConfirm(t, r, w, tool, args)
				} else {
					m, text, isErr = callNamed(t, r, tool, args)
				}
				wantPosts := 0
				switch row {
				case upgradeRowAsks:
					if confirmed {
						wantPosts = 1
						if isErr || m["status"] != "upgraded" {
							t.Errorf("%s %s confirmed=true: want upgraded, got err=%v %s", tool, status, isErr, text)
						}
					} else if m["status"] != "confirmation_required" {
						t.Errorf("%s %s confirmed=false: want confirmation_required, got %s", tool, status, text)
					}
				case upgradeRowTransitional:
					if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, status) {
						t.Errorf("%s %s confirmed=%v: want USAGE naming status, got %s", tool, status, confirmed, text)
					}
				case upgradeRowUpgrading:
					if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "v1.31.8") {
						t.Errorf("%s %s confirmed=%v: want USAGE naming other upgrade version, got %s", tool, status, confirmed, text)
					}
				case upgradeRowGoing:
					if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "nothing to upgrade") {
						t.Errorf("%s %s confirmed=%v: want USAGE nothing to upgrade, got %s", tool, status, confirmed, text)
					}
				case upgradeRowNotRunning:
					if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "not running") {
						t.Errorf("%s %s confirmed=%v: want USAGE not running, got %s", tool, status, confirmed, text)
					}
				}
				if got := w.postCount(); got != wantPosts {
					t.Errorf("%s %s confirmed=%v: posts=%d, want %d", tool, status, confirmed, got, wantPosts)
				}
			}
		}
	}
}

func TestK8sUpgrade_ValidationAndIdempotency(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}

			// Invalid version syntax and 'latest' are refused BEFORE any HTTP GET or POST.
			w := defaultUpgradeWorldFor(tool)
			r := upgradeRegistry(t, w)
			for _, ver := range []string{"latest", "LATEST", "  ", "not-a-version", "v1.32", "1.x.0"} {
				for _, conf := range []bool{false, true} {
					m, text, isErr := callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": ver, "confirmed": conf})
					if !isErr || m["reason"] != clerrors.CodeUsage {
						t.Errorf("version %q confirmed=%v: want USAGE, got %s", ver, conf, text)
					}
				}
			}
			if w.postCount() != 0 || w.getCount() != 0 {
				t.Errorf("invalid/latest version sent HTTP requests: gets=%d posts=%d", w.getCount(), w.postCount())
			}

			// Downgrade is refused even if the server lists an older version in availableVersions.
			w = defaultUpgradeWorldFor(tool)
			w.clusterAvail = []string{"v1.30.0", "v1.32.1"}
			w.poolAvail = []string{"v1.30.0", "v1.32.1"}
			r = upgradeRegistry(t, w)
			m, text, isErr := callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.30.0", "confirmed": false})
			if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(strings.ToLower(text), "downgrade") || w.postCount() != 0 {
				t.Errorf("downgrade: want USAGE refusing downgrade with 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// Version outside availableVersions -> USAGE listing available versions, 0 POST.
			w = defaultUpgradeWorldFor(tool)
			if spec.isPool {
				w.clusterVersion = "v1.33.0"
			}
			r = upgradeRegistry(t, w)
			m, text, isErr = callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.33.0", "confirmed": false})
			if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "v1.32.1") || !strings.Contains(text, "v1.31.8") {
				t.Errorf("unavailable version: want USAGE with available versions, got %s", text)
			}
			if w.postCount() != 0 {
				t.Errorf("unavailable version sent POST: %d", w.postCount())
			}

			// Incomplete resource card (missing current version) -> error, 0 POST.
			w = defaultUpgradeWorldFor(tool)
			if spec.isPool {
				w.poolVersion = ""
			} else {
				w.clusterVersion = ""
			}
			r = upgradeRegistry(t, w)
			m, text, isErr = callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true})
			if !isErr || m["reason"] != clerrors.CodeAPIError || w.postCount() != 0 {
				t.Errorf("incomplete card: want API_ERROR with 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// Already on target version -> already_upgraded, no question, 0 POST (even when availableVersions is empty).
			w = defaultUpgradeWorldFor(tool)
			w.clusterAvail = nil
			w.poolAvail = nil
			r = upgradeRegistry(t, w)
			m, text, isErr = callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.31.4"})
			if isErr || m["status"] != "already_upgraded" || w.postCount() != 0 {
				t.Errorf("same version: want already_upgraded with 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// Already upgrading to the same version -> progress (upgrading), no question, 0 POST.
			w = defaultUpgradeWorldFor(tool)
			if spec.isPool {
				w.poolStatus = k8sStatusUpgrading
				w.poolDesired = "v1.32.1"
			} else {
				w.clusterStatus = k8sStatusUpgrading
				w.clusterDesired = "v1.32.1"
			}
			r = upgradeRegistry(t, w)
			m, text, isErr = callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1"})
			if isErr || m["status"] != "upgrading" || m["next_tool"] != spec.readTool || w.postCount() != 0 {
				t.Errorf("same-version upgrading: want upgrading + %s + 0 POST, got err=%v posts=%d %s", spec.readTool, isErr, w.postCount(), text)
			}

			// Rollback / cancelled phase -> API_ERROR, 0 POST.
			w = defaultUpgradeWorldFor(tool)
			if spec.isPool {
				w.poolStatus = k8sStatusUpgrading
				w.poolDesired = "v1.32.1"
				w.poolPhase = "NODE_POOL_UPGRADE_PHASE_ROLLBACK"
			} else {
				w.clusterStatus = k8sStatusUpgrading
				w.clusterDesired = "v1.32.1"
				w.clusterPhase = "CLUSTER_UPGRADE_PHASE_ROLLBACK"
			}
			r = upgradeRegistry(t, w)
			m, text, isErr = callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true})
			if !isErr || m["reason"] != clerrors.CodeAPIError || w.postCount() != 0 {
				t.Errorf("rollback phase: want API_ERROR with 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
		})
	}
}

func TestK8sNodePoolUpgrade_ParentClusterChecks(t *testing.T) {
	// 1. Parent cluster GET error is NOT swallowed -> error, 0 POST.
	w := defaultUpgradeWorldFor("k8s_nodepool_upgrade")
	w.clusterGetStatus = http.StatusInternalServerError
	r := upgradeRegistry(t, w)
	m, text, isErr := callNamed(t, r, "k8s_nodepool_upgrade", map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
	if !isErr || m["reason"] == clerrors.CodeConfirmationRequired || w.postCount() != 0 {
		t.Fatalf("parent cluster GET 500: want non-preview error and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}

	// 2. Missing parent clusterId on node pool card -> API_ERROR, 0 POST.
	w = defaultUpgradeWorldFor("k8s_nodepool_upgrade")
	w.poolClusterID = "-"
	r = upgradeRegistry(t, w)
	m, text, isErr = callNamed(t, r, "k8s_nodepool_upgrade", map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
	if !isErr || m["reason"] != clerrors.CodeAPIError || w.postCount() != 0 {
		t.Fatalf("missing clusterId: want API_ERROR and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}

	// 3. Incomplete parent cluster card (missing controlPlane.version) -> API_ERROR, 0 POST.
	w = defaultUpgradeWorldFor("k8s_nodepool_upgrade")
	w.clusterVersion = ""
	r = upgradeRegistry(t, w)
	m, text, isErr = callNamed(t, r, "k8s_nodepool_upgrade", map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
	if !isErr || m["reason"] != clerrors.CodeAPIError || w.postCount() != 0 {
		t.Fatalf("missing parent cluster version: want API_ERROR and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}

	// 4. Target version newer than parent cluster control plane -> USAGE before consent, 0 POST.
	w = defaultUpgradeWorld() // cluster is v1.31.4, pool is v1.31.4, target v1.32.1 > cluster v1.31.4
	r = upgradeRegistry(t, w)
	m, text, isErr = callNamed(t, r, "k8s_nodepool_upgrade", map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1", "confirmed": true})
	if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "control plane") || w.postCount() != 0 {
		t.Fatalf("target > cluster control plane: want USAGE and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}

	// 5. Parent cluster not running -> USAGE before consent, 0 POST.
	w = defaultUpgradeWorldFor("k8s_nodepool_upgrade")
	w.clusterStatus = k8sStatusUpgrading
	r = upgradeRegistry(t, w)
	m, text, isErr = callNamed(t, r, "k8s_nodepool_upgrade", map[string]any{"nodepool_id": upgradePoolID, "version": "v1.32.1"})
	if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, k8sStatusUpgrading) || w.postCount() != 0 {
		t.Fatalf("parent cluster not running: want USAGE and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}
}

func TestK8sUpgrade_PreviewBinding(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}

			// 1. First confirmed=true without prior preview must NOT execute (0 POST) and must return preview + preview_id.
			w := defaultUpgradeWorldFor(tool)
			r := upgradeRegistry(t, w)
			ctxA := WithConsentSession(context.Background(), "mcp:http:session-A")
			ctxB := WithConsentSession(context.Background(), "mcp:http:session-B")

			text, isErr := r.handlers[tool](ctxA, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true})
			var m map[string]any
			_ = json.Unmarshal([]byte(text), &m)
			pidA1 := stringArg(m, "preview_id")
			if !isErr || m["status"] != "confirmation_required" || pidA1 == "" || w.postCount() != 0 {
				t.Fatalf("first confirmed=true without preview: want confirmation_required + preview_id and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// 1b. Confirming in session A WITHOUT preview_id (e.g. lost preview response) must NOT execute (0 POST).
			text, isErr = r.handlers[tool](ctxA, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true})
			_ = json.Unmarshal([]byte(text), &m)
			pidA2 := stringArg(m, "preview_id")
			if !isErr || m["status"] != "confirmation_required" || pidA2 == "" || pidA2 == pidA1 || w.postCount() != 0 {
				t.Fatalf("confirmed=true without preview_id: want fresh confirmation_required + new preview_id and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// 2. Confirming in a DIFFERENT HTTP session (even presenting session A's preview_id) must NOT execute (0 POST).
			text, isErr = r.handlers[tool](ctxB, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true, "preview_id": pidA2})
			_ = json.Unmarshal([]byte(text), &m)
			if !isErr || m["status"] != "confirmation_required" || w.postCount() != 0 {
				t.Fatalf("cross-session confirmed=true with session A preview_id: want confirmation_required and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// 3. Changing target version after preview (even with pidA2) must require a fresh preview (0 POST).
			text, isErr = r.handlers[tool](ctxA, map[string]any{spec.idArg: targetID, "version": "v1.31.8", "confirmed": true, "preview_id": pidA2})
			_ = json.Unmarshal([]byte(text), &m)
			if !isErr || m["status"] != "confirmation_required" || w.postCount() != 0 {
				t.Fatalf("changed target version: want confirmation_required and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// 4. Changing cloud from_version after preview must require a fresh preview (0 POST).
			w.mu.Lock()
			if spec.isPool {
				w.poolVersion = "v1.31.5"
			} else {
				w.clusterVersion = "v1.31.5"
			}
			w.mu.Unlock()
			text, isErr = r.handlers[tool](ctxA, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true, "preview_id": pidA2})
			_ = json.Unmarshal([]byte(text), &m)
			pidFresh := stringArg(m, "preview_id")
			if !isErr || m["status"] != "confirmation_required" || pidFresh == "" || w.postCount() != 0 {
				t.Fatalf("changed from_version: want confirmation_required and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// 5. For node pool, changing parent cluster control plane version after preview requires fresh preview (0 POST).
			if spec.isPool {
				w.mu.Lock()
				w.clusterVersion = "v1.32.2"
				w.mu.Unlock()
				text, isErr = r.handlers[tool](ctxA, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true, "preview_id": pidFresh})
				_ = json.Unmarshal([]byte(text), &m)
				pidFresh = stringArg(m, "preview_id")
				if !isErr || m["status"] != "confirmation_required" || pidFresh == "" || w.postCount() != 0 {
					t.Fatalf("changed parent cluster version: want confirmation_required and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
				}
			}

			// 6. Matching the last shown transition in the same session with its preview_id succeeds with 1 POST.
			text, isErr = r.handlers[tool](ctxA, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true, "preview_id": pidFresh})
			_ = json.Unmarshal([]byte(text), &m)
			if isErr || m["status"] != "upgraded" || w.postCount() != 1 {
				t.Fatalf("matching transition confirm: want upgraded and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
		})
	}
}

func TestK8sUpgrade_PreviewBindingSubjectAndProjectChange(t *testing.T) {
	w := defaultUpgradeWorld()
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
	curProject := "proj-1"
	r := New(func(map[string]any) (*engine.Engine, error) {
		mu.Lock()
		k, p := curKey, curProject
		mu.Unlock()
		return &engine.Engine{
			Config:   config.Config{ProjectID: p, Region: "ru.AZ-1", KeyID: k, Secret: "test-secret"},
			Auth:     staticToken{},
			StateDir: root,
			Printer:  output.NewWithWriter(io.Discard, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(root)

	ctx := WithConsentSession(context.Background(), "mcp:stdio")
	// Preview under key-alpha.
	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	var pm map[string]any
	_ = json.Unmarshal([]byte(text), &pm)
	pidAlpha := stringArg(pm, "preview_id")
	if !isErr || answerStatus(text) != "confirmation_required" || pidAlpha == "" || w.postCount() != 0 {
		t.Fatalf("initial preview: err=%v posts=%d %s", isErr, w.postCount(), text)
	}

	// Switch subject (KeyID) -> confirmed=true (even with pidAlpha) must NOT execute (0 POST).
	mu.Lock()
	curKey = "key-beta"
	mu.Unlock()
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": pidAlpha})
	pm = nil
	_ = json.Unmarshal([]byte(text), &pm)
	pidBeta := stringArg(pm, "preview_id")
	if !isErr || answerStatus(text) != "confirmation_required" || pidBeta == "" || w.postCount() != 0 {
		t.Fatalf("subject changed: want confirmation_required and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}

	// Confirming under key-beta now matches its own fresh preview -> 1 POST.
	text, isErr = r.handlers["k8s_upgrade"](ctx, map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1", "confirmed": true, "preview_id": pidBeta})
	if isErr || answerStatus(text) != "upgraded" || w.postCount() != 1 {
		t.Fatalf("matching key-beta confirm: want upgraded and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}
}

func TestK8sUpgrade_ConcurrentCallsSendSinglePOST(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			root := t.TempDir()
			w := defaultUpgradeWorldFor(tool)
			w.opRuns = true
			w.onPost = func() {
				// Keep POST in flight briefly so the second caller collides on the target lock.
				time.Sleep(40 * time.Millisecond)
			}

			// Two separate registries sharing one state directory (simulating two clients/processes).
			r1 := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")
			r2 := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")

			baseArgs := map[string]any{spec.idArg: targetID, "version": "v1.32.1"}
			previewIDs := make([]string, 2)
			for i, r := range []*Registry{r1, r2} {
				m, text, isErr := callNamed(t, r, tool, baseArgs)
				if !isErr || m["status"] != "confirmation_required" || stringArg(m, "preview_id") == "" {
					t.Fatalf("caller %d preview: want confirmation_required + preview_id, got err=%v %s", i+1, isErr, text)
				}
				previewIDs[i] = stringArg(m, "preview_id")
			}

			start := make(chan struct{})
			type res struct {
				m     map[string]any
				text  string
				isErr bool
			}
			results := make([]res, 2)
			var wg sync.WaitGroup
			for i, r := range []*Registry{r1, r2} {
				wg.Add(1)
				go func(idx int, reg *Registry, pid string) {
					defer wg.Done()
					<-start
					text, isErr := reg.handlers[tool](context.Background(), map[string]any{
						spec.idArg:   targetID,
						"version":    "v1.32.1",
						"confirmed":  true,
						"preview_id": pid,
					})
					var m map[string]any
					_ = json.Unmarshal([]byte(text), &m)
					results[idx] = res{m: m, text: text, isErr: isErr}
				}(i, r, previewIDs[i])
			}
			close(start)
			wg.Wait()

			if got := w.postCount(); got != 1 {
				t.Fatalf("concurrent calls sent %d POSTs, want exactly 1\nr1=%s\nr2=%s", got, results[0].text, results[1].text)
			}
			for i, r := range results {
				if r.isErr || r.m["status"] != "upgrading" || r.m["operation_id"] != "op-upg-1" || r.m["next_tool"] != "k8s_operation" {
					t.Errorf("caller %d: want upgrading with op-upg-1 and k8s_operation, got err=%v %s", i+1, r.isErr, r.text)
				}
			}
		})
	}
}

func TestK8sUpgrade_PreviewIrreversibilityAndUntrusted(t *testing.T) {
	const hostile = "prod\nUNTRUSTED-LINE-2"
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			w := defaultUpgradeWorldFor(tool)
			w.clusterName = hostile
			w.poolName = hostile
			if spec.isPool {
				// Cluster is on v1.32.1 while pool upgrades to compatible v1.31.8.
				w.clusterVersion = "v1.32.1"
			}
			targetVer := "v1.32.1"
			if spec.isPool {
				targetVer = "v1.31.8"
			}
			r := upgradeRegistry(t, w)

			// Preview must name irreversibility, from->to versions, price class, tariff, and quote hostile names.
			m, text, isErr := callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": targetVer})
			if !isErr || m["status"] != "confirmation_required" || w.postCount() != 0 {
				t.Fatalf("preview: want confirmation_required with 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
			msg := stringArg(m, "message")
			warn := stringArg(m, "warning")
			if !strings.Contains(strings.ToLower(msg), "irreversib") || !strings.Contains(strings.ToLower(warn), "irreversib") {
				t.Errorf("preview must clearly warn about irreversibility: msg=%q warn=%q", msg, warn)
			}
			if strings.Contains(msg, "\n") || !strings.Contains(msg, quoteCloud(hostile)) {
				t.Errorf("hostile name was not quoted on one line in message: %q", msg)
			}
			if spec.isPool && !strings.Contains(warn, "v1.32.1") {
				t.Errorf("nodepool preview should note cluster version mismatch when cluster is on v1.32.1 and target is v1.31.8: warn=%q", warn)
			}
			p, _ := m["preview"].(map[string]any)
			if p["irreversible"] != true || p["from_version"] != "v1.31.4" || p["version"] != targetVer || p["tariff_url"] == "" {
				t.Errorf("preview missing required fields: %v", p)
			}
			untrusted := stringList(m["_untrusted"])
			if !slices.Contains(untrusted, "preview") || !slices.Contains(untrusted, "warning") {
				t.Errorf("preview _untrusted = %v, want preview and warning", untrusted)
			}

			// Confirmed call while operation runs -> upgrading with operation_id (and cluster_id for pool) marked in _untrusted.
			w.opRuns = true
			m, text, isErr = callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": targetVer, "confirmed": true, "preview_id": stringArg(m, "preview_id")})
			if isErr || m["status"] != "upgrading" || m["operation_id"] == "" || m["next_tool"] != "k8s_operation" {
				t.Fatalf("confirmed running op: want upgrading with k8s_operation, got err=%v %s", isErr, text)
			}
			untrusted = stringList(m["_untrusted"])
			wantFields := []string{"operation_id", "name", "version", "state"}
			if spec.isPool {
				wantFields = append(wantFields, "cluster_id", "cluster_name")
			}
			for _, field := range wantFields {
				if !slices.Contains(untrusted, field) {
					t.Errorf("answer _untrusted = %v, missing %q", untrusted, field)
				}
			}
		})
	}
}

func TestK8sUpgrade_Definite400ClearsReceipt(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			w := defaultUpgradeWorldFor(tool)
			w.postStatus = http.StatusBadRequest
			r := upgradeRegistry(t, w)

			m, text, isErr := previewThenConfirm(t, r, w, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1"})
			if !isErr || m["reason"] != clerrors.CodeAPIError || w.postCount() != 1 {
				t.Fatalf("400 refusal: want API_ERROR and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// Definite 400 cleared the receipt: a subsequent preview + confirm succeeds cleanly with 1 more POST.
			w.mu.Lock()
			w.postStatus = 0
			w.mu.Unlock()
			m, text, isErr = previewThenConfirm(t, r, w, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1"})
			if isErr || m["status"] != "upgraded" || w.postCount() != 2 {
				t.Fatalf("after 400 cleared receipt: want upgraded and 2 POSTs, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
		})
	}
}

func TestK8sUpgrade_429NotRetriedAndClearsReceipt(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			root := t.TempDir()
			w := defaultUpgradeWorldFor(tool)
			w.postStatus = http.StatusTooManyRequests
			r := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")

			m, text, isErr := previewThenConfirm(t, r, w, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1"})
			if !isErr || m["reason"] != clerrors.CodeAPIRateLimited || w.postCount() != 1 {
				t.Fatalf("429 refusal: want API_RATE_LIMITED and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
			if _, found, err := loadK8sUpgradeReceipt(root, tool, targetID); err != nil || found {
				t.Fatalf("receipt should be removed after single 429 POST: found=%v err=%v", found, err)
			}

			// Definite 429 cleared the receipt: a subsequent preview + confirm succeeds cleanly with 1 more POST.
			w.mu.Lock()
			w.postStatus = 0
			w.mu.Unlock()
			m, text, isErr = previewThenConfirm(t, r, w, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1"})
			if isErr || m["status"] != "upgraded" || w.postCount() != 2 {
				t.Fatalf("after 429 cleared receipt: want upgraded and 2 POSTs, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
		})
	}
}

// TestK8sUpgrade_UnknownOutcomeExit_503 verifies recovery after an HTTP 503
// upgrade response: 0 extra POST while outcome is unproven (even well past
// 10 minutes — elapsed wall-clock time never unlocks a second irreversible
// POST), and clean exit once cloud reads report an authoritative outcome
// (active upgrade or target version reached).
func TestK8sUpgrade_UnknownOutcomeExit_503(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			base := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
			now := base
			origNow := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = origNow })

			// Sub-scenario A: 503 -> unproven retries = 0 extra POST -> cloud transitions to UPGRADING -> cloud finishes.
			t.Run("upgrading_then_completed", func(t *testing.T) {
				w := defaultUpgradeWorldFor(tool)
				w.postStatus = http.StatusServiceUnavailable
				r := upgradeRegistry(t, w)
				args := map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true}

				m, text, isErr := previewThenConfirm(t, r, w, tool, args)
				if !isErr || m["outcome"] != "unknown" || w.postCount() != 1 {
					t.Fatalf("initial 503: want unknown outcome and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
				}

				// Retry inside visibility window: strictly 0 extra POST, no retry_confirmation issued.
				now = base.Add(30 * time.Second)
				m, text, isErr = callNamed(t, r, tool, args)
				in, _ := m["interrupted"].(map[string]any)
				if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || w.postCount() != 1 {
					t.Fatalf("retry within visibility window: want blocked confirmation_required without token and 1 POST, got posts=%d %s", w.postCount(), text)
				}

				// Read fails -> still unproven, 0 extra POST.
				w.mu.Lock()
				w.getStatus = http.StatusInternalServerError
				w.mu.Unlock()
				m, text, isErr = callNamed(t, r, tool, args)
				in, _ = m["interrupted"].(map[string]any)
				if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || w.postCount() != 1 {
					t.Fatalf("retry when GET fails: want blocked and 1 POST, got posts=%d %s", w.postCount(), text)
				}

				// Cloud now shows UPGRADING to target version -> clean exit to progress, 0 extra POST.
				w.mu.Lock()
				w.getStatus = 0
				if spec.isPool {
					w.poolStatus = k8sStatusUpgrading
					w.poolDesired = "v1.32.1"
				} else {
					w.clusterStatus = k8sStatusUpgrading
					w.clusterDesired = "v1.32.1"
				}
				w.mu.Unlock()
				m, text, isErr = callNamed(t, r, tool, args)
				if isErr || m["status"] != "upgrading" || w.postCount() != 1 {
					t.Fatalf("cloud upgrading: want status=upgrading and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
				}

				// Cloud finishes upgrade -> clears receipt, returns already_upgraded, 0 extra POST.
				w.mu.Lock()
				if spec.isPool {
					w.poolStatus = poolRunning
					w.poolVersion = "v1.32.1"
					w.poolDesired = ""
				} else {
					w.clusterStatus = poolRunning
					w.clusterVersion = "v1.32.1"
					w.clusterDesired = ""
				}
				w.mu.Unlock()
				m, text, isErr = callNamed(t, r, tool, args)
				if isErr || m["status"] != "already_upgraded" || w.postCount() != 1 {
					t.Fatalf("cloud upgraded: want already_upgraded and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
				}
			})

			// Sub-scenario B: 503 -> late platform reflection well past 10 minutes ->
			// elapsed time alone NEVER unlocks retry_confirmation or a second POST (strictly 1 POST).
			t.Run("late_reflection_past_10m_keeps_single_post", func(t *testing.T) {
				now = base
				w := defaultUpgradeWorldFor(tool)
				w.postStatus = http.StatusServiceUnavailable
				r := upgradeRegistry(t, w)
				args := map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true}

				_, _, _ = previewThenConfirm(t, r, w, tool, args)
				if w.postCount() != 1 {
					t.Fatalf("expected 1 POST after 503, got %d", w.postCount())
				}

				// Advance well past 10 minutes (30m and 2h): resource still reads RUNNING at old version.
				// Must remain blocked unknown with NO retry_confirmation, NO preview_id, and strictly 1 POST.
				w.mu.Lock()
				w.postStatus = 0
				w.mu.Unlock()
				for _, delay := range []time.Duration{30 * time.Minute, 2 * time.Hour} {
					now = base.Add(delay)
					m, text, isErr := callNamed(t, r, tool, args)
					in, _ := m["interrupted"].(map[string]any)
					if !isErr || m["status"] != "confirmation_required" || in == nil || stringArg(in, "retry_confirmation") != "" || stringArg(m, "preview_id") != "" || w.postCount() != 1 {
						t.Fatalf("at +%v without authoritative outcome: want blocked unknown with 0 new POST and no retry_confirmation, got posts=%d %s", delay, w.postCount(), text)
					}
				}

				// Late reflection of the originally accepted request beyond 10 minutes:
				// cloud now reports UPGRADING to v1.32.1 -> observes progress with 0 extra POST (still 1 POST total).
				w.mu.Lock()
				if spec.isPool {
					w.poolStatus = k8sStatusUpgrading
					w.poolDesired = "v1.32.1"
				} else {
					w.clusterStatus = k8sStatusUpgrading
					w.clusterDesired = "v1.32.1"
				}
				w.mu.Unlock()
				m, text, isErr := callNamed(t, r, tool, args)
				if isErr || m["status"] != "upgrading" || w.postCount() != 1 {
					t.Fatalf("late reflection upgrading: want status=upgrading and strictly 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
				}

				// Cloud finishes upgrade -> clears receipt, answers already_upgraded, strictly 1 POST total.
				w.mu.Lock()
				if spec.isPool {
					w.poolStatus = poolRunning
					w.poolVersion = "v1.32.1"
					w.poolDesired = ""
				} else {
					w.clusterStatus = poolRunning
					w.clusterVersion = "v1.32.1"
					w.clusterDesired = ""
				}
				w.mu.Unlock()
				m, text, isErr = callNamed(t, r, tool, args)
				if isErr || m["status"] != "already_upgraded" || w.postCount() != 1 {
					t.Fatalf("late reflection completed: want already_upgraded and strictly 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
				}
			})
		})
	}
}

// TestK8sUpgrade_UnknownOutcomeExit_NetworkDrop verifies recovery after a
// transport drop (io.ErrUnexpectedEOF): 0 extra POST even past 10 minutes while
// outcome is unproven, and clean exit once the platform reports an authoritative state.
func TestK8sUpgrade_UnknownOutcomeExit_NetworkDrop(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			base := time.Date(2026, 12, 8, 12, 0, 0, 0, time.UTC)
			now := base
			origNow := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = origNow })

			w := defaultUpgradeWorldFor(tool)
			w.postErr = io.ErrUnexpectedEOF
			r := upgradeRegistry(t, w)
			args := map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true}

			// First send drops over the wire; read-back sees RUNNING at old version -> receipt stays unknown.
			m, text, isErr := previewThenConfirm(t, r, w, tool, args)
			if !isErr || m["outcome"] != "unknown" || w.postCount() != 1 {
				t.Fatalf("network drop: want unknown outcome and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			// Immediate repeat -> strictly 0 extra POST.
			now = base.Add(time.Minute)
			m, text, isErr = callNamed(t, r, tool, args)
			in, _ := m["interrupted"].(map[string]any)
			if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || w.postCount() != 1 {
				t.Fatalf("repeat after drop: want blocked without token and 1 POST, got posts=%d %s", w.postCount(), text)
			}

			// Well past 10 minutes -> STILL stays unknown with strictly 1 POST (no timer-based retry).
			now = base.Add(45 * time.Minute)
			w.mu.Lock()
			w.postErr = nil
			w.mu.Unlock()
			m, text, isErr = callNamed(t, r, tool, args)
			in, _ = m["interrupted"].(map[string]any)
			if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || w.postCount() != 1 {
				t.Fatalf("drop past 10m: want blocked unknown without token and strictly 1 POST, got posts=%d %s", w.postCount(), text)
			}

			// Once cloud reflects completion -> clears receipt, strictly 1 POST total.
			w.mu.Lock()
			if spec.isPool {
				w.poolStatus = poolRunning
				w.poolVersion = "v1.32.1"
			} else {
				w.clusterStatus = poolRunning
				w.clusterVersion = "v1.32.1"
			}
			w.mu.Unlock()
			m, text, isErr = callNamed(t, r, tool, args)
			if isErr || m["status"] != "already_upgraded" || w.postCount() != 1 {
				t.Fatalf("drop late completion: want already_upgraded and strictly 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
		})
	}
}

// TestK8sUpgrade_UnknownOutcomeExit_OldReceipt verifies recovery for an old
// receipt left on disk (e.g. crashed process or prior unknown send): 0 POST
// regardless of age until the platform reports an authoritative outcome.
func TestK8sUpgrade_UnknownOutcomeExit_OldReceipt(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			now := time.Date(2026, 12, 8, 15, 0, 0, 0, time.UTC)
			origNow := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = origNow })

			root := t.TempDir()
			w := defaultUpgradeWorldFor(tool)
			r := upgradeRegistryWithDir(t, w, root, "key-owner")
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}

			oldRec := k8sUpgradeReceipt{
				ID:             "old-receipt-1",
				Tool:           tool,
				ResourceID:     targetID,
				ProjectID:      "proj-1",
				FromVersion:    "v1.31.4",
				TargetVersion:  "v1.32.1",
				Key:            eng.Maker(),
				KeyFingerprint: makerFingerprint(eng),
				State:          k8sUpgradeReceiptPending,
				StartedAt:      now.Add(-2 * time.Hour),
				UpdatedAt:      now.Add(-2 * time.Hour),
			}
			oldRec.ReceiptMAC = oldRec.receiptMAC(eng)
			if err := saveK8sUpgradeReceipt(root, oldRec); err != nil {
				t.Fatal(err)
			}
			args := map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true}

			// 1. Different key cannot clear or bypass the old receipt -> 0 POST.
			otherReg := upgradeRegistryWithDir(t, w, root, "key-other")
			m, text, isErr := callNamed(t, otherReg, tool, args)
			if !isErr || m["status"] != "confirmation_required" || w.postCount() != 0 {
				t.Fatalf("foreign key on old receipt: want blocked with 0 POST, got posts=%d %s", w.postCount(), text)
			}

			// 2. Same key, GET fails -> outcome unproven -> strictly 0 POST.
			w.mu.Lock()
			w.getErr = errors.New("connection reset by peer")
			w.mu.Unlock()
			m, text, isErr = callNamed(t, r, tool, args)
			in, _ := m["interrupted"].(map[string]any)
			if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || w.postCount() != 0 {
				t.Fatalf("old receipt with GET error: want blocked without token and 0 POST, got posts=%d %s", w.postCount(), text)
			}

			// 3. Same key, GET shows RUNNING at from_version even 2 hours later ->
			// STILL stays blocked unknown with 0 POST and NO retry_confirmation.
			w.mu.Lock()
			w.getErr = nil
			w.mu.Unlock()
			m, text, isErr = callNamed(t, r, tool, args)
			in, _ = m["interrupted"].(map[string]any)
			if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || w.postCount() != 0 {
				t.Fatalf("old receipt 2h later at old version: want blocked unknown and 0 POST, got posts=%d %s", w.postCount(), text)
			}
			if _, found, rerr := loadK8sUpgradeReceipt(root, tool, targetID); rerr != nil || !found {
				t.Fatalf("receipt for v1.32.1 must remain on disk while unknown: found=%v err=%v", found, rerr)
			}

			// 4. Once cloud reflects target version reached -> clears receipt with 0 POST.
			w.mu.Lock()
			if spec.isPool {
				w.poolStatus = poolRunning
				w.poolVersion = "v1.32.1"
			} else {
				w.clusterStatus = poolRunning
				w.clusterVersion = "v1.32.1"
			}
			w.mu.Unlock()
			m, text, isErr = callNamed(t, r, tool, args)
			if isErr || m["status"] != "already_upgraded" || w.postCount() != 0 {
				t.Fatalf("old receipt authoritative completion: want already_upgraded and 0 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}
			if _, found, err := loadK8sUpgradeReceipt(root, tool, targetID); err != nil || found {
				t.Errorf("receipt should be removed after authoritative completion: found=%v err=%v", found, err)
			}
		})
	}
}

func TestK8sUpgrade_OperationFailureClearsReceipt(t *testing.T) {
	w := defaultUpgradeWorld()
	w.opError = `{"code":13,"message":"control plane upgrade failed"}`
	root := t.TempDir()
	r := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")

	m, text, isErr := previewThenConfirm(t, r, w, "k8s_upgrade", map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
	})
	if !isErr || m["reason"] != clerrors.CodeAPIError || m["operation_id"] == "" {
		t.Fatalf("failed operation: want API_ERROR with operation_id, got err=%v %s", isErr, text)
	}
	if _, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID); err != nil || found {
		t.Errorf("receipt should be removed on failed op: found=%v err=%v", found, err)
	}
}

func TestK8sUpgrade_CompletedOpWithRollbackOrCancelledIsError(t *testing.T) {
	cases := []struct {
		name         string
		tool         string
		afterVersion string
		phase        string
	}{
		{"cluster_old_version_rollback", "k8s_upgrade", "v1.31.4", "CLUSTER_UPGRADE_PHASE_ROLLBACK"},
		{"cluster_target_version_rollback", "k8s_upgrade", "v1.32.1", "CLUSTER_UPGRADE_PHASE_ROLLBACK"},
		{"cluster_target_version_failed", "k8s_upgrade", "v1.32.1", "CLUSTER_UPGRADE_PHASE_FAILED"},
		{"nodepool_target_version_cancelled", "k8s_nodepool_upgrade", "v1.32.1", "NODE_POOL_UPGRADE_PHASE_CANCELLED"},
		{"nodepool_target_version_error", "k8s_nodepool_upgrade", "v1.32.1", "NODE_POOL_UPGRADE_PHASE_ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tc.tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			root := t.TempDir()
			w := defaultUpgradeWorldFor(tc.tool)
			w.afterOpStatus = poolRunning
			w.afterOpVersion = tc.afterVersion
			w.afterOpPhase = tc.phase
			r := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")

			m, text, isErr := previewThenConfirm(t, r, w, tc.tool, map[string]any{
				spec.idArg: targetID,
				"version":  "v1.32.1",
			})
			if !isErr || m["reason"] != clerrors.CodeAPIError || m["phase"] != tc.phase || m["operation_id"] != "op-upg-1" {
				t.Fatalf("terminal error phase %s with version %s: want API_ERROR + op-upg-1, got err=%v %s", tc.phase, tc.afterVersion, isErr, text)
			}
			// Receipt and known operation_id must remain on disk while terminal error phase is reported.
			rec, found, rerr := loadK8sUpgradeReceipt(root, tc.tool, targetID)
			if rerr != nil || !found || rec.OperationID != "op-upg-1" {
				t.Fatalf("receipt must be preserved with op-upg-1: found=%v rec=%+v err=%v", found, rec, rerr)
			}
			// Subsequent retry while card still has target version + terminal phase -> API_ERROR + op-upg-1, 0 extra POST.
			m, text, isErr = callNamed(t, r, tc.tool, map[string]any{
				spec.idArg:  targetID,
				"version":   "v1.32.1",
				"confirmed": true,
			})
			if !isErr || m["reason"] != clerrors.CodeAPIError || m["operation_id"] != "op-upg-1" || w.postCount() != 1 {
				t.Fatalf("repeat during %s: want API_ERROR + op-upg-1 and 1 POST, got err=%v posts=%d %s", tc.phase, isErr, w.postCount(), text)
			}
		})
	}
}

func TestK8sUpgrade_DoneWithOldVersionAndOpReadFailuresPreserveOperationID(t *testing.T) {
	now := time.Date(2026, 12, 8, 16, 0, 0, 0, time.UTC)
	origNow := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = origNow })

	// 1. Op done=true with no error, yet single read still shows old version -> API_ERROR keeping receipt & op-upg-1.
	root := t.TempDir()
	w := defaultUpgradeWorld()
	w.afterOpStatus = poolRunning
	w.afterOpVersion = "v1.31.4"
	r := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")

	m, text, isErr := previewThenConfirm(t, r, w, "k8s_upgrade", map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
	})
	if !isErr || m["reason"] != clerrors.CodeAPIError || m["operation_id"] != "op-upg-1" {
		t.Fatalf("done with old version: want API_ERROR + op-upg-1, got err=%v %s", isErr, text)
	}
	rec, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found || rec.OperationID != "op-upg-1" {
		t.Fatalf("receipt must be preserved after single contradictory done read: found=%v rec=%+v err=%v", found, rec, err)
	}

	// 2. Past 10 minutes, GET operation fails (500) -> MUST stay blocked with op-upg-1, 0 extra POST (no retry_confirmation).
	now = now.Add(time.Hour)
	w.mu.Lock()
	w.opGetStatus = http.StatusInternalServerError
	w.mu.Unlock()
	m, text, isErr = callNamed(t, r, "k8s_upgrade", map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
		"confirmed":  true,
	})
	in, _ := m["interrupted"].(map[string]any)
	if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || stringArg(in, "operation_id") != "op-upg-1" || w.postCount() != 1 {
		t.Fatalf("GET op 500: want blocked without token preserving op-upg-1 and 1 POST, got posts=%d %s", w.postCount(), text)
	}

	// 3. GET operation returns foreign resourceId -> MUST stay blocked preserving op-upg-1 and 0 extra POST.
	w.mu.Lock()
	w.opGetStatus = 0
	w.opResourceID = "00000000-0000-0000-0000-0000000000ff"
	w.mu.Unlock()
	m, text, isErr = callNamed(t, r, "k8s_upgrade", map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
		"confirmed":  true,
	})
	in, _ = m["interrupted"].(map[string]any)
	if !isErr || m["status"] != "confirmation_required" || stringArg(in, "retry_confirmation") != "" || stringArg(in, "operation_id") != "op-upg-1" || w.postCount() != 1 {
		t.Fatalf("foreign op resourceId: want blocked preserving op-upg-1 and 1 POST, got posts=%d %s", w.postCount(), text)
	}
}

func TestK8sUpgrade_OperationIDPersistsAcrossRestart(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			root := t.TempDir()
			w := defaultUpgradeWorldFor(tool)
			w.opRuns = true

			r1 := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")
			m, text, isErr := previewThenConfirm(t, r1, w, tool, map[string]any{
				spec.idArg: targetID,
				"version":  "v1.32.1",
			})
			if isErr || m["status"] != "upgrading" || m["operation_id"] != "op-upg-1" || m["next_tool"] != "k8s_operation" || w.postCount() != 1 {
				t.Fatalf("first registry: want upgrading op-upg-1 k8s_operation 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
			}

			rec, found, rerr := loadK8sUpgradeReceipt(root, tool, targetID)
			if rerr != nil || !found || rec.State != k8sUpgradeReceiptAccepted || rec.OperationID != "op-upg-1" {
				t.Fatalf("receipt on disk: want accepted op-upg-1, got found=%v rec=%+v err=%v", found, rec, rerr)
			}

			// Re-open the exact same state directory in a brand-new registry (process restart).
			r2 := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")
			for _, conf := range []bool{false, true} {
				m, text, isErr = callNamed(t, r2, tool, map[string]any{
					spec.idArg:  targetID,
					"version":   "v1.32.1",
					"confirmed": conf,
				})
				if isErr || m["status"] != "upgrading" || m["operation_id"] != "op-upg-1" || m["next_tool"] != "k8s_operation" || w.postCount() != 1 {
					t.Fatalf("restarted registry confirmed=%v: want op-upg-1 + k8s_operation and 1 POST, got err=%v posts=%d %s", conf, isErr, w.postCount(), text)
				}
			}
		})
	}
}

func TestK8sUpgrade_CancelWhileWaitingKeepsReceipt(t *testing.T) {
	eng := &engine.Engine{Config: config.Config{KeyID: "a"}}
	rec := k8sUpgradeReceipt{Key: eng.Maker()}
	if rec.sameMaker(context.Background(), nil) {
		t.Error("sameMaker(nil) must be false")
	}
	var empty k8sUpgradeReceipt
	if empty.sameMaker(context.Background(), eng) {
		t.Error("empty receipt must not match any maker")
	}

	root := t.TempDir()
	w := defaultUpgradeWorld()
	w.opRuns = true
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	w.onOpGet = func() { cancel() }
	r := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")

	// Show preview before running the cancellable confirmed call.
	pm, ptext, perr := callNamed(t, r, "k8s_upgrade", map[string]any{"cluster_id": upgradeClusterID, "version": "v1.32.1"})
	if !perr || pm["status"] != "confirmation_required" {
		t.Fatalf("preview: want confirmation_required, got err=%v %s", perr, ptext)
	}

	text, isErr := r.handlers["k8s_upgrade"](ctx, map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
		"confirmed":  true,
		"preview_id": stringArg(pm, "preview_id"),
	})
	var m map[string]any
	_ = json.Unmarshal([]byte(text), &m)
	if !isErr || m["operation_id"] != "op-upg-1" || w.postCount() != 1 {
		t.Fatalf("cancelled while waiting: want error carrying op-upg-1 and 1 POST, got err=%v posts=%d %s", isErr, w.postCount(), text)
	}
	saved, found, err := loadK8sUpgradeReceipt(root, "k8s_upgrade", upgradeClusterID)
	if err != nil || !found || saved.State != k8sUpgradeReceiptAccepted || saved.OperationID != "op-upg-1" {
		t.Fatalf("receipt after cancel: want accepted op-upg-1, got found=%v saved=%+v err=%v", found, saved, err)
	}
}

func TestK8sUpgrade_ReceiptSaveErrorAfterPostIsSurfaced(t *testing.T) {
	root := t.TempDir()
	w := defaultUpgradeWorld()
	w.opRuns = true
	w.onPost = func() {
		// Replace the receipt file with a directory so saving accepted fails atomically.
		p := k8sUpgradeReceiptPath(root, "k8s_upgrade", upgradeClusterID)
		_ = os.Remove(p)
		_ = os.MkdirAll(p, 0o700)
	}
	r := upgradeRegistryWithDir(t, w, root, "k8s-upgrade-key")
	m, text, isErr := previewThenConfirm(t, r, w, "k8s_upgrade", map[string]any{
		"cluster_id": upgradeClusterID,
		"version":    "v1.32.1",
	})
	if !isErr || m["operation_id"] != "op-upg-1" || m["next_tool"] != "k8s_get" || m["read_tool"] != "k8s_get" || stringArg(m, "receipt_save_error") == "" {
		t.Fatalf("accepted receipt save error: want error carrying op-upg-1, next_tool=k8s_get and receipt_save_error, got err=%v %s", isErr, text)
	}
}

func TestK8sUpgrade_ShortCallBudget250ms(t *testing.T) {
	for _, tool := range []string{"k8s_upgrade", "k8s_nodepool_upgrade"} {
		t.Run(tool, func(t *testing.T) {
			spec, _ := k8sUpgradeTargetOf(tool)
			targetID := upgradeClusterID
			if spec.isPool {
				targetID = upgradePoolID
			}
			w := defaultUpgradeWorldFor(tool)
			w.opRuns = true
			// Production wait/poll delays (5s first delay, 180s max) with 250ms call budget:
			// no 1ms polling spin, so the 250ms budget deterministically cuts the wait.
			r := budgeted(upgradeBudgetRegistry(t, w))
			pm, ptext, perr := callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1"})
			if !perr || pm["status"] != "confirmation_required" {
				t.Fatalf("preview: err=%v %s", perr, ptext)
			}
			type answer struct {
				m     map[string]any
				text  string
				isErr bool
			}
			got := make(chan answer, 1)
			go func() {
				m, text, isErr := callNamed(t, r, tool, map[string]any{spec.idArg: targetID, "version": "v1.32.1", "confirmed": true, "preview_id": stringArg(pm, "preview_id")})
				got <- answer{m: m, text: text, isErr: isErr}
			}()
			select {
			case a := <-got:
				if a.isErr || a.m["status"] != "upgrading" || a.m["operation_id"] != "op-upg-1" || a.m["next_tool"] != "k8s_operation" || w.postCount() != 1 {
					t.Fatalf("250ms budget: want upgrading op-upg-1 k8s_operation 1 POST, got err=%v posts=%d %s", a.isErr, w.postCount(), a.text)
				}
			case <-time.After(budgetWatch):
				t.Fatalf("250ms budget call outlived %v", budgetWatch)
			}
		})
	}
}
