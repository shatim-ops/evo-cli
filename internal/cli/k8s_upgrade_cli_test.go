// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

type cliK8sUpgradeRT struct {
	mu                sync.Mutex
	clusterStatus     string
	clusterVersion    string
	clusterDesired    string
	poolStatus        string
	poolVersion       string
	poolDesired       string
	mutateOnSecondGet bool
	postStatus        int
	clusterGets       int
	posts             int
}

func (rt *cliK8sUpgradeRT) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rec := httptest.NewRecorder()
	switch {
	case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+addonClusterID:
		rt.clusterGets++
		if rt.mutateOnSecondGet && rt.clusterGets == 2 {
			rt.clusterVersion = "v1.31.5"
		}
		ui := ""
		if rt.clusterDesired != "" {
			ui = `,"upgradeInfo":{"desiredVersion":"` + rt.clusterDesired + `"}`
		}
		_, _ = io.WriteString(rec, `{"id":"`+addonClusterID+`","name":"k8s-dev","status":"`+rt.clusterStatus+`","projectId":"`+pvProject+`","controlPlane":{"version":"`+rt.clusterVersion+`"`+ui+`},"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1","v1.31.8"]}}`)
	case r.Method == http.MethodGet && r.URL.Path == "/v3/nodePools/"+parityVM:
		ui := ""
		if rt.poolDesired != "" {
			ui = `,"upgradeInfo":{"desiredVersion":"` + rt.poolDesired + `"}`
		}
		_, _ = io.WriteString(rec, `{"id":"`+parityVM+`","clusterId":"`+addonClusterID+`","name":"pool-1","zone":"ru.AZ-1","version":"`+rt.poolVersion+`","status":"`+rt.poolStatus+`"`+ui+`,"versionUpgrade":{"upgradeAvailable":true,"availableVersions":["v1.32.1","v1.31.8"]}}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v3/clusters/"+addonClusterID+":upgrade":
		rt.posts++
		if rt.postStatus != 0 {
			http.Error(rec, `{"message":"service unavailable"}`, rt.postStatus)
			break
		}
		rt.clusterStatus = "OBJECT_STATUS_RUNNING"
		rt.clusterVersion = "v1.32.1"
		_, _ = io.WriteString(rec, `{"id":"op-cli-1","resourceId":"`+addonClusterID+`","done":true}`)
	case r.Method == http.MethodPost && r.URL.Path == "/v3/nodePools/"+parityVM+":upgrade":
		rt.posts++
		if rt.postStatus != 0 {
			http.Error(rec, `{"message":"service unavailable"}`, rt.postStatus)
			break
		}
		rt.poolStatus = "OBJECT_STATUS_RUNNING"
		rt.poolVersion = "v1.32.1"
		_, _ = io.WriteString(rec, `{"id":"op-cli-2","resourceId":"`+parityVM+`","done":true}`)
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/v3/operations/"):
		_, _ = io.WriteString(rec, `{"id":"op-cli-1","resourceId":"`+addonClusterID+`","done":true}`)
	default:
		http.Error(rec, `{"message":"unexpected"}`, http.StatusNotFound)
	}
	return rec.Result(), nil
}

func withCLIK8sUpgradeRT(t *testing.T, rt *cliK8sUpgradeRT) {
	t.Helper()
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
	oldRT := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	oldEng := toolEngine
	stoppedClock(t)
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := buildEngine(o)
		if err != nil {
			return nil, err
		}
		e.Auth = previewToken{}
		return e, nil
	}
	t.Cleanup(func() {
		httpretry.DefaultBase = oldRT
		toolEngine = oldEng
	})
}

func TestCLI_K8sUpgradeFirstYesAndInteractiveChangeRefusal(t *testing.T) {
	// 1. First explicit human CLI --yes succeeds on the very first command with 1 POST.
	rt := &cliK8sUpgradeRT{
		clusterStatus:  "OBJECT_STATUS_RUNNING",
		clusterVersion: "v1.31.4",
		poolStatus:     "OBJECT_STATUS_RUNNING",
		poolVersion:    "v1.31.4",
	}
	withCLIK8sUpgradeRT(t, rt)
	out, errOut, code := execCLI(t, "--yes", "--json", "k8s", "upgrade", addonClusterID, "--version", "v1.32.1")
	if code != 0 || rt.posts != 1 {
		t.Fatalf("first CLI --yes: exit=%d posts=%d out=%s err=%s", code, rt.posts, out, errOut)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(out), &m); err != nil || m["status"] != "upgraded" {
		t.Fatalf("first CLI --yes output: %s", out)
	}

	// 2. Interactive CLI: if cluster from_version changes while prompt is open, answering 'y' sends 0 POST.
	rt2 := &cliK8sUpgradeRT{
		clusterStatus:     "OBJECT_STATUS_RUNNING",
		clusterVersion:    "v1.31.4",
		poolStatus:        "OBJECT_STATUS_RUNNING",
		poolVersion:       "v1.31.4",
		mutateOnSecondGet: true,
	}
	withCLIK8sUpgradeRT(t, rt2)
	prevTTY, prevIn := confirm.StdinIsTTY, confirm.Stdin
	confirm.StdinIsTTY = func() bool { return true }
	confirm.Stdin = strings.NewReader("y\n")
	t.Cleanup(func() {
		confirm.StdinIsTTY = prevTTY
		confirm.Stdin = prevIn
	})
	out, errOut, code = execCLI(t, "k8s", "upgrade", addonClusterID, "--version", "v1.32.1")
	if code != clerrors.ExitConfirmationRequired || rt2.posts != 0 {
		t.Fatalf("interactive CLI after transition changed: want exit %d and 0 POST, got exit=%d posts=%d out=%s err=%s",
			clerrors.ExitConfirmationRequired, code, rt2.posts, out, errOut)
	}
}

func TestCLI_K8sUpgradeD6RussianLocalizationAndJSONEnglish(t *testing.T) {
	rt := &cliK8sUpgradeRT{
		clusterStatus:  "OBJECT_STATUS_UPGRADING",
		clusterVersion: "v1.31.4",
		clusterDesired: "v1.32.1",
		poolStatus:     "OBJECT_STATUS_UPGRADING",
		poolVersion:    "v1.31.4",
		poolDesired:    "v1.32.1",
	}
	withCLIK8sUpgradeRT(t, rt)

	// Russian human CLI must localize the next instruction (no English "shows the upgrade progress").
	prevLang := i18n.Lang()
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	for _, args := range [][]string{
		{"k8s", "upgrade", addonClusterID, "--version", "v1.32.1"},
		{"k8s", "nodepool-upgrade", parityVM, "--version", "v1.32.1"},
	} {
		out, errOut, code := execCLI(t, args...)
		if code != 0 {
			t.Fatalf("%v: exit=%d err=%s", args, code, errOut)
		}
		if strings.Contains(out, "shows the upgrade progress") || strings.Contains(out, "shows when the upgrade ends") {
			t.Errorf("%v (RU CLI): leaked English next text:\n%s", args, out)
		}
		if !strings.Contains(out, "ход обновления показывает") {
			t.Errorf("%v (RU CLI): missing Russian next instruction:\n%s", args, out)
		}
	}

	// CLI --json keeps English even when default CLI language is Russian (D6).
	code, out, errOut := runCLI(t, "", "--json", "k8s", "upgrade", addonClusterID, "--version", "v1.32.1")
	if code != 0 {
		t.Fatalf("--json upgrade: exit=%d err=%s", code, errOut)
	}
	if !strings.Contains(out, "shows the upgrade progress") {
		t.Errorf("D6: --json upgrade must keep English next text:\n%s", out)
	}
}

// HIGH-4 (CLI): After a 503 unknown outcome, even well past 10 minutes,
// repeating CLI with --yes OR interactively answering 'y' MUST stay blocked
// with ExitConfirmationRequired and strictly 1 POST total, until the cloud
// reflects the accepted upgrade.
func TestCLI_K8sUpgradeLateReflectionPast10mKeepsSinglePost(t *testing.T) {
	for _, tc := range []struct {
		name           string
		args           []string
		clusterVersion string
		poolVersion    string
		isPool         bool
	}{
		{"cluster", []string{"k8s", "upgrade", addonClusterID, "--version", "v1.32.1"}, "v1.31.4", "v1.31.4", false},
		{"nodepool", []string{"k8s", "nodepool-upgrade", parityVM, "--version", "v1.32.1"}, "v1.32.1", "v1.31.4", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rt := &cliK8sUpgradeRT{
				clusterStatus:  "OBJECT_STATUS_RUNNING",
				clusterVersion: tc.clusterVersion,
				poolStatus:     "OBJECT_STATUS_RUNNING",
				poolVersion:    tc.poolVersion,
				postStatus:     http.StatusServiceUnavailable,
			}
			withCLIK8sUpgradeRT(t, rt)
			workDir := t.TempDir()
			t.Chdir(workDir)
			t.Setenv("HOME", workDir)
			t.Setenv("CLOUDRU_CONFIG_DIR", workDir)
			t.Setenv("CLOUDRU_KEY_ID", "cli-test-key")
			t.Setenv("CLOUDRU_SECRET", "cli-test-secret")

			base := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
			now := base
			origNow := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = origNow })

			// 1. Initial --yes sends 1 POST -> 503 -> unknown outcome receipt saved.
			yesArgs := append([]string{"--yes", "--json"}, tc.args...)
			code, out, errOut := runCLI(t, "", yesArgs...)
			if code == 0 || rt.posts != 1 {
				t.Fatalf("initial 503: want non-zero exit and 1 POST, got code=%d posts=%d out=%s err=%s", code, rt.posts, out, errOut)
			}

			// 2. Advance 45 minutes (well past 10m): CLI --yes must stay blocked with 0 new POST.
			now = base.Add(45 * time.Minute)
			rt.mu.Lock()
			rt.postStatus = 0
			rt.mu.Unlock()
			code, out, errOut = runCLI(t, "", yesArgs...)
			if code != clerrors.ExitConfirmationRequired || rt.posts != 1 {
				t.Fatalf("CLI --yes at +45m: want ExitConfirmationRequired and strictly 1 POST, got code=%d posts=%d out=%s err=%s", code, rt.posts, out, errOut)
			}

			// 3. Interactive CLI answering 'y' at +45m must ALSO stay blocked with strictly 1 POST.
			prevTTY, prevIn := confirm.StdinIsTTY, confirm.Stdin
			confirm.StdinIsTTY = func() bool { return true }
			confirm.Stdin = strings.NewReader("y\n")
			t.Cleanup(func() {
				confirm.StdinIsTTY = prevTTY
				confirm.Stdin = prevIn
			})
			code, out, errOut = runCLI(t, "", tc.args...)
			if code != clerrors.ExitConfirmationRequired || rt.posts != 1 {
				t.Fatalf("interactive CLI at +45m: want ExitConfirmationRequired and strictly 1 POST, got code=%d posts=%d out=%s err=%s", code, rt.posts, out, errOut)
			}

			// 4. Late cloud reflection: upgrade finishes -> CLI reports already_upgraded and strictly 1 POST.
			rt.mu.Lock()
			if tc.isPool {
				rt.poolVersion = "v1.32.1"
			} else {
				rt.clusterVersion = "v1.32.1"
			}
			rt.mu.Unlock()
			code, out, errOut = runCLI(t, "", yesArgs...)
			if code != 0 || rt.posts != 1 || !strings.Contains(out, `"already_upgraded"`) {
				t.Fatalf("late reflection completed: want exit 0, already_upgraded, strictly 1 POST, got code=%d posts=%d out=%s err=%s", code, rt.posts, out, errOut)
			}
		})
	}
}
