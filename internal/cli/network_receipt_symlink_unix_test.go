// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package cli

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Replacing a create receipt file in intents/made/ or intents/ with a symlink
// must stop CLI text, --json, and --dry-run invocations fail-closed with exit
// code 2 (CONFIG_INVALID), 0 POST requests, and without reading or modifying
// the external target file.
func TestCLI_NetworkCreateSymlinkReceiptFailsClosed(t *testing.T) {
	const opID = "00000000-0000-4000-8000-0000000000c8"
	const resID = "00000000-0000-4000-8000-0000000000e8"

	cases := []struct {
		name     string
		tool     string
		cliArgs  []string
		postPath string
		listPath string
		listBody string
		postBody string
		resName  string
		target   string
	}{
		{
			name:     "dns_record_create",
			tool:     "dns_record_create",
			cliArgs:  []string{"dns", "record-create", pvImage, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.10"},
			postPath: "/v1/publicRecordsSole",
			listPath: "/v1/publicRecordsSole",
			listBody: `{"records":[]}`,
			postBody: fmt.Sprintf(`{"id":%q}`, opID),
			resName:  "www\x00a",
			target:   "zone_id=" + pvImage,
		},
		{
			name:     "vpc_route_create",
			tool:     "vpc_route_create",
			cliArgs:  []string{"vpc", "route-create", parityVM, "--subnet", "192.0.2.0/24", "--next-hop-vm-id", parityVM, "--next-hop-interface-id", parityNIC},
			postPath: "/v1/vpcs/" + parityVM + "/routes/static",
			listPath: "/v1/vpcs/" + parityVM + "/routes/static",
			listBody: `{"routes":[]}`,
			postBody: fmt.Sprintf(`{"id":%q}`, opID),
			resName:  "192.0.2.0/24",
			target:   "vpc_id=" + parityVM,
		},
		{
			name:     "snat_create",
			tool:     "snat_create",
			cliArgs:  []string{"snat", "create", "nat-link", "--availability-zone-id", pvZone},
			postPath: "/api/v1/nat-gateways",
			listPath: "/api/v1/nat-gateways",
			listBody: `{"items":[],"total":0}`,
			postBody: fmt.Sprintf(`{"id":%q,"name":"nat-link","status":"CREATING","nat_type":%q,"availability_zone":{"id":%q,"name":"ru.AZ-1"}}`, resID, provision.NATTypePublicSNAT, pvZone),
			resName:  "nat-link",
			target:   "availability_zone_id=" + pvZone,
		},
	}

	for _, tc := range cases {
		for _, loc := range []string{"made_receipt", "intent_receipt"} {
			t.Run(tc.name+"/"+loc, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
				t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
				confirm.StdinIsTTY = func() bool { return false }

				var posts atomic.Int32
				base := w.rt.extra
				w.rt.extra = func(req *http.Request) (*http.Response, error) {
					if req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones" {
						resp := httptest.NewRecorder()
						fmt.Fprintf(resp, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, pvImage, eng.Config.ProjectID)
						return resp.Result(), nil
					}
					if req.Method == http.MethodGet && req.URL.Path == tc.listPath {
						resp := httptest.NewRecorder()
						fmt.Fprint(resp, tc.listBody)
						return resp.Result(), nil
					}
					if req.Method == http.MethodPost && req.URL.Path == tc.postPath {
						posts.Add(1)
						resp := httptest.NewRecorder()
						fmt.Fprint(resp, tc.postBody)
						return resp.Result(), nil
					}
					return base(req)
				}

				outsideDir := t.TempDir()
				outsideTarget := filepath.Join(outsideDir, "outside-secret.json")
				sentinel := []byte(`{"sentinel":"do-not-open-or-modify"}`)
				if err := os.WriteFile(outsideTarget, sentinel, 0o600); err != nil {
					t.Fatal(err)
				}

				intentsDir := intent.Dir(w.dir)
				switch loc {
				case "made_receipt":
					// Perform one confirmed create to generate the authentic made/*.json filename, then swap it for a symlink.
					newProcess()
					code, stdout, stderr := runCLI(t, "", append(append([]string{}, tc.cliArgs...), "--yes")...)
					if code != 0 || posts.Load() != 1 {
						t.Fatalf("seed create failed: code=%d posts=%d stdout=%q stderr=%q", code, posts.Load(), stdout, stderr)
					}
					madeFiles, err := filepath.Glob(filepath.Join(tools.MadeDir(w.dir), "*.json"))
					if err != nil || len(madeFiles) != 1 {
						t.Fatalf("expected 1 made receipt, got %v (err=%v)", madeFiles, err)
					}
					if err := os.Remove(madeFiles[0]); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideTarget, madeFiles[0]); err != nil {
						t.Fatal(err)
					}
				case "intent_receipt":
					opened, err := intent.Open(intentsDir, intent.Intent{
						Tool:      tc.tool,
						Name:      tc.resName,
						Target:    tc.target,
						ProjectID: eng.Config.ProjectID,
						Key:       eng.Maker(),
						PID:       99999999,
						Counts:    true,
						Sent:      true,
						Ended:     true,
						StartedAt: time.Now().UTC().Add(-2 * time.Minute),
						EndedAt:   time.Now().UTC().Add(-2 * time.Minute),
					})
					if err != nil {
						t.Fatal(err)
					}
					recPath := filepath.Join(intentsDir, opened.ID+".json")
					if err := os.Remove(recPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Symlink(outsideTarget, recPath); err != nil {
						t.Fatal(err)
					}
				}

				if os.Geteuid() != 0 {
					if err := os.Chmod(outsideTarget, 0o000); err != nil {
						t.Fatal(err)
					}
					t.Cleanup(func() { _ = os.Chmod(outsideTarget, 0o600) })
				}
				postsBefore := posts.Load()

				for _, mode := range []struct {
					name   string
					flags  []string
					isJSON bool
				}{
					{"text_yes", []string{"--yes"}, false},
					{"json_yes", []string{"--yes", "--json"}, true},
					{"json_dry_run", []string{"--dry-run", "--json"}, true},
				} {
					newProcess()
					code, stdout, stderr := runCLI(t, "", append(append([]string{}, tc.cliArgs...), mode.flags...)...)
					if code != clerrors.ExitAuth {
						t.Fatalf("%s/%s [%s]: exit=%d, want %d (stdout=%q stderr=%q)", tc.name, loc, mode.name, code, clerrors.ExitAuth, stdout, stderr)
					}
					if posts.Load() != postsBefore {
						t.Fatalf("%s/%s [%s]: sent POST despite symlink receipt (before=%d after=%d)", tc.name, loc, mode.name, postsBefore, posts.Load())
					}
					if mode.isJSON {
						raw := stderr
						if raw == "" {
							raw = stdout
						}
						var obj map[string]any
						if err := json.Unmarshal([]byte(raw), &obj); err != nil {
							t.Fatalf("%s/%s [%s]: invalid JSON error: %v (%q)", tc.name, loc, mode.name, err, raw)
						}
						errObj, _ := obj["error"].(map[string]any)
						if errObj == nil || errObj["reason"] != clerrors.CodeConfigInvalid {
							t.Fatalf("%s/%s [%s]: want error.reason=CONFIG_INVALID, got %s", tc.name, loc, mode.name, raw)
						}
					}
				}

				if os.Geteuid() != 0 {
					if err := os.Chmod(outsideTarget, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				after, err := os.ReadFile(outsideTarget)
				if err != nil || !bytes.Equal(after, sentinel) {
					t.Fatalf("external symlink target modified: err=%v got=%q", err, after)
				}
			})
		}
	}
}
