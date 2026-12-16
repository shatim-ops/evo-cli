// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package tools

import (
	"bytes"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

type symlinkCreateAPI struct {
	posts atomic.Int32
}

func (a *symlinkCreateAPI) RoundTrip(req *http.Request) (*http.Response, error) {
	out := httptest.NewRecorder()
	out.Header().Set("Content-Type", "application/json")
	if req.Method == http.MethodPost || req.Method == http.MethodPut || req.Method == http.MethodPatch || req.Method == http.MethodDelete {
		a.posts.Add(1)
		out.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(out, `{"id":"00000000-0000-4000-8000-000000000099","operation_id":"00000000-0000-4000-8000-0000000000c9"}`)
		return out.Result(), nil
	}
	path := req.URL.Path
	switch {
	case path == "/v1/publicZones":
		_ = json.NewEncoder(out).Encode(map[string]any{
			"zones": []map[string]any{{"id": receiptZone, "domain": "east.example.", "projectId": raProject}},
		})
	case path == "/v1/privateZones":
		_, _ = io.WriteString(out, `{"zones":[]}`)
	case path == "/v1/publicRecordsSole":
		_, _ = io.WriteString(out, `{"records":[]}`)
	case path == "/v1/vpcs/"+faultVPC:
		_ = json.NewEncoder(out).Encode(map[string]any{"id": faultVPC, "projectId": raProject})
	case strings.HasSuffix(path, "/routes/static"):
		_, _ = io.WriteString(out, `{"routes":[]}`)
	case path == "/api/v1/nat-gateways":
		_, _ = io.WriteString(out, `{"items":[],"total":0}`)
	default:
		out.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(out, `{"message":"not found"}`)
	}
	return out.Result(), nil
}

// Replacing a create receipt file (or receipt directory) with a symlink must
// fail closed with CONFIG_INVALID before any mutating POST is sent, without
// opening or modifying the external target file.
func TestNetworkCreate_SymlinkReceiptFailsClosed(t *testing.T) {
	t.Setenv(config.EnvConfigDir, t.TempDir())
	now := time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC)
	restore := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = restore })

	const zoneAZ = "00000000-0000-4000-8000-0000000000a9"
	const opID = "00000000-0000-4000-8000-0000000000c9"
	const resID = "00000000-0000-4000-8000-0000000000e9"

	toolsCases := []struct {
		name      string
		tool      string
		args      map[string]any
		seedMade  madeCall
		seedObs   bool
		intentRec intent.Intent
	}{
		{
			name: "dns_record_create",
			tool: "dns_record_create",
			args: map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.10"},
			seedMade: madeCall{
				Tool:        "dns_record_create",
				Name:        "www\x00a",
				Target:      "zone_id=" + receiptZone,
				ID:          resID,
				OperationID: opID,
				Next:        "dns_operation",
				NextArgs:    map[string]any{"operation_id": opID},
				StartedAt:   now.Add(-time.Minute),
			},
			intentRec: intent.Intent{
				Tool:      "dns_record_create",
				Name:      "www\x00a",
				Target:    "zone_id=" + receiptZone,
				PID:       99999999,
				Counts:    true,
				Sent:      true,
				Ended:     true,
				StartedAt: now.Add(-2 * time.Minute),
				EndedAt:   now.Add(-2 * time.Minute),
			},
		},
		{
			name: "vpc_route_create",
			tool: "vpc_route_create",
			args: map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resMine},
			seedMade: madeCall{
				Tool:        "vpc_route_create",
				Name:        "192.0.2.0/24",
				Target:      "vpc_id=" + faultVPC,
				ID:          resID,
				OperationID: opID,
				Next:        "vpc_operation",
				NextArgs:    map[string]any{"operation_id": opID},
				StartedAt:   now.Add(-time.Minute),
			},
			intentRec: intent.Intent{
				Tool:      "vpc_route_create",
				Name:      "192.0.2.0/24",
				Target:    "vpc_id=" + faultVPC,
				PID:       99999999,
				Counts:    true,
				Sent:      true,
				Ended:     true,
				StartedAt: now.Add(-2 * time.Minute),
				EndedAt:   now.Add(-2 * time.Minute),
			},
		},
		{
			name: "snat_create",
			tool: "snat_create",
			args: map[string]any{"name": "nat-symlink", "availability_zone_id": zoneAZ},
			seedMade: madeCall{
				Tool:      "snat_create",
				Name:      "nat-symlink",
				Target:    "availability_zone_id=" + zoneAZ,
				ID:        resID,
				Next:      "snat_list",
				StartedAt: now.Add(-time.Minute),
			},
			seedObs: true,
			intentRec: intent.Intent{
				Tool:      "snat_create",
				Name:      "nat-symlink",
				Target:    "availability_zone_id=" + zoneAZ,
				PID:       99999999,
				Counts:    true,
				Sent:      true,
				Ended:     true,
				StartedAt: now.Add(-2 * time.Minute),
				EndedAt:   now.Add(-2 * time.Minute),
			},
		},
	}

	for _, tc := range toolsCases {
		locations := []string{"made_receipt_symlink", "intent_receipt_symlink", "made_dir_symlink"}
		if tc.seedObs {
			locations = append(locations, "observed_receipt_symlink")
		}
		for _, loc := range locations {
			t.Run(tc.name+"/"+loc, func(t *testing.T) {
				api := &symlinkCreateAPI{}
				r := waitingRegistry(t, api)
				eng, err := r.newEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				root, _ := r.stateDir()
				intentsDir := intent.Dir(root)

				outsideDir := t.TempDir()
				outsideTarget := filepath.Join(outsideDir, "sentinel.json")
				sentinel := []byte(`{"sentinel":"must-not-be-read-or-modified"}`)
				if err := os.WriteFile(outsideTarget, sentinel, 0o600); err != nil {
					t.Fatal(err)
				}
				// Also verify that when non-root, chmod 0000 on target cannot change behavior because target is never opened.
				targetMode := os.FileMode(0o600)
				if os.Geteuid() != 0 {
					targetMode = 0o000
					if err := os.Chmod(outsideTarget, targetMode); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(outsideTarget, 0o600) })
				}

				switch loc {
				case "made_receipt_symlink":
					receiptPath := seedMadeReceipt(t, MadeDir(root), eng, tc.seedMade)
					if err := os.Remove(receiptPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideTarget, receiptPath); err != nil {
						t.Fatal(err)
					}
				case "observed_receipt_symlink":
					receiptPath := seedMadeReceipt(t, readyGatewayDir(root), eng, tc.seedMade)
					if err := os.Remove(receiptPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideTarget, receiptPath); err != nil {
						t.Fatal(err)
					}
				case "intent_receipt_symlink":
					rec := tc.intentRec
					rec.ProjectID = eng.Config.ProjectID
					rec.Key = eng.Maker()
					rec.KeyFingerprint = makerFingerprint(eng)
					opened, err := intent.Open(intentsDir, rec)
					if err != nil {
						t.Fatal(err)
					}
					receiptPath := filepath.Join(intentsDir, opened.ID+".json")
					if err := os.Remove(receiptPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideTarget, receiptPath); err != nil {
						t.Fatal(err)
					}
				case "made_dir_symlink":
					if err := os.MkdirAll(intentsDir, 0o700); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideDir, MadeDir(root)); err != nil {
						t.Fatal(err)
					}
				}

				// Check confirmed, unconfirmed (omitted and false), and dry-run modes.
				modes := []struct {
					label  string
					dryRun bool
					extra  map[string]any
				}{
					{"confirmed", false, map[string]any{"confirmed": true}},
					{"unconfirmed_omitted", false, nil},
					{"unconfirmed_false", false, map[string]any{"confirmed": false}},
					{"dry_run", true, nil},
				}
				for _, m := range modes {
					callArgs := maps.Clone(tc.args)
					for k, v := range m.extra {
						callArgs[k] = v
					}
					var out map[string]any
					var text string
					var failed bool
					if m.dryRun {
						out, text, failed = callNamedDryRun(t, r, tc.tool, callArgs)
					} else {
						out, text, failed = callNamed(t, r, tc.tool, callArgs)
					}
					if !failed || out["status"] != "error" || out["reason"] != clierrors.CodeConfigInvalid || api.posts.Load() != 0 {
						t.Fatalf("%s/%s [%s]: expected CONFIG_INVALID error and 0 POSTs, failed=%v posts=%d text=%s",
							tc.name, loc, m.label, failed, api.posts.Load(), text)
					}
				}

				if targetMode == 0o000 {
					if err := os.Chmod(outsideTarget, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				after, err := os.ReadFile(outsideTarget)
				if err != nil || !bytes.Equal(after, sentinel) {
					t.Fatalf("external target file changed: err=%v got=%q", err, after)
				}
				outsideEntries, err := os.ReadDir(outsideDir)
				if err != nil || len(outsideEntries) != 1 || outsideEntries[0].Name() != "sentinel.json" {
					t.Fatalf("external dir modified: err=%v entries=%v", err, outsideEntries)
				}
			})
		}
	}
}
