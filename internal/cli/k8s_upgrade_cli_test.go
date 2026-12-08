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
		rt.clusterStatus = "OBJECT_STATUS_RUNNING"
		rt.clusterVersion = "v1.32.1"
		_, _ = io.WriteString(rec, `{"id":"op-cli-1","resourceId":"`+addonClusterID+`","done":true}`)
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

func TestCLI_K8sUpgradeRussianLocalizationAndJSONEnglish(t *testing.T) {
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
		t.Errorf("--json upgrade must keep English next text:\n%s", out)
	}
}
