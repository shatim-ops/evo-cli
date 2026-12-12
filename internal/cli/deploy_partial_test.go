// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestDeployFailureIdentity(t *testing.T) {
	for _, tc := range []struct {
		name, vmID, reason, outcome string
	}{
		{"create refused", "", clerrors.CodeConfigInvalid, history.Error},
		{"address reply lost after VM creation", parityVM, clerrors.CodeAPIError, history.Unknown},
	} {
		for _, surface := range []string{"cli", "mcp"} {
			t.Run(tc.name+"/"+surface, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				// The receipt has the resolved zone UUID. The journal starts
				// with the configured name and must take the UUID from deploy.
				t.Setenv("CLOUDRU_REGION", "ru.AZ-1")
				writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n")
				world := w.rt.extra
				vmPosts, addressPosts := 0, 0
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Host == "compute.api.cloud.ru" {
						switch {
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
							vmPosts++
							if tc.vmID == "" {
								return consentJSON(http.StatusConflict, `{"code":"vm_with_this_data_already_exists"}`), nil
							}
							return consentJSON(http.StatusCreated, `[{"id":"`+tc.vmID+`","availability_zone_id":"`+pvZone+`","state":"creating"}]`), nil
						case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
							addressPosts++
							if addressPosts == 1 {
								// Deploy will retry the address after boot.
								return consentJSON(http.StatusBadRequest, `{"message":"boot address refused"}`), nil
							}
							return consentJSON(http.StatusCreated, `{}`), nil
						}
					}
					return world(r)
				}

				var fields map[string]any
				if surface == "cli" {
					newProcess()
					code, out, stderr := runCLI(t, "", "deploy", "--yes", "--json")
					env, ok := errorEnvelope(stderr)
					if code == 0 || !ok || env.Reason != tc.reason || out != "" {
						t.Fatalf("exit %d, stdout %q, stderr %s", code, out, stderr)
					}
					fields = env.Details
				} else {
					srv := parityServers(t).stdio
					prevRaw := stdioRaw(t, srv, "deploy", map[string]any{})
					prevReply, _ := roDecode(t, prevRaw)
					prevObj := parseObject(prevReply.text)
					if !prevReply.isErr || prevObj["status"] != "confirmation_required" || prevObj["preview_token"] == "" {
						t.Fatalf("unexpected MCP deploy preview: %s", prevRaw)
					}
					raw := stdioRaw(t, srv, "deploy", map[string]any{"confirmed": true, "preview_token": prevObj["preview_token"]})
					reply, _ := roDecode(t, raw)
					fields = parseObject(reply.text)
					if !reply.isErr || fields["reason"] != tc.reason {
						t.Fatalf("unexpected MCP result: %s", raw)
					}
				}

				if vmPosts != 1 {
					t.Fatalf("VM create attempts = %d, want 1", vmPosts)
				}
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				j, err := history.ReadAll(history.DirOf(intent.Dir(w.dir)), nil)
				if err != nil || len(j.Lines) != 1 || j.Skipped != 0 {
					t.Fatalf("journal = %+v, error %v", j, err)
				}
				line := j.Lines[0]
				if line.Tool != "deploy" || line.Surface != surface || line.ProjectID != pvProject ||
					line.Outcome != tc.outcome || line.ResourceID != tc.vmID || line.Reason != tc.reason {
					t.Errorf("unexpected deploy history: %+v", line)
				}
				if tc.vmID == "" {
					if _, hasID := fields["vm_id"]; hasID || len(sf.Deployments) != 0 || len(sf.LostFloatingIPs) != 0 || addressPosts != 1 {
						t.Errorf("refused VM create: fields %v, state %+v, address requests %d", fields, sf, addressPosts)
					}
					return
				}
				rec := sf.ActiveComposeDeployment()
				if addressPosts != 2 || rec == nil || rec.Status != "provisioned" || rec.VMID != tc.vmID || rec.Region != pvZone {
					t.Fatalf("created VM: state %+v, address requests %d", rec, addressPosts)
				}
				if fields["vm_id"] != rec.VMID || fields["region"] != rec.Region || line.Zone != rec.Region {
					t.Errorf("created VM %s in %s: fields %v, journal zone %q", rec.VMID, rec.Region, fields, line.Zone)
				}

				if len(sf.LostFloatingIPs) != 1 || sf.LostFloatingIPs[0].VMID != rec.VMID {
					t.Fatalf("unanswered address request for %s: %+v", rec.VMID, sf.LostFloatingIPs)
				}
				// Cleanup exposes the receipt once destroy reaches the address
				// whose reservation returned no ID.
				code, out, stderr := runCLI(t, "", "destroy", "--yes", "--json")
				if code != 0 || parseObject(out)["cleanup_pending"] != true {
					t.Fatalf("destroy: exit %d, stdout %q, stderr %s", code, out, stderr)
				}
				code, out, stderr = runCLI(t, "", "cleanup", "receipts", "--json")
				var listing struct {
					Receipts []map[string]any `json:"receipts"`
				}
				if code != 0 || json.Unmarshal([]byte(out), &listing) != nil || len(listing.Receipts) != 1 {
					t.Fatalf("cleanup receipts: exit %d, stdout %q, stderr %s", code, out, stderr)
				}
				receipt := listing.Receipts[0]
				if receipt["vm_id"] != rec.VMID || receipt["region"] != rec.Region || receipt["project_id"] != pvProject {
					t.Errorf("receipt for %s in %s: %v", rec.VMID, rec.Region, receipt)
				}
			})
		}
	}
}
