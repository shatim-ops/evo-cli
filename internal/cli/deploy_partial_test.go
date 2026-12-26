// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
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
				if tc.vmID != "" {
					// The first VM read reports running. Give it room under -race
					// so both surfaces reach the second address request.
					prevEngine := toolEngine
					toolEngine = func(o map[string]any) (*engine.Engine, error) {
						e, err := prevEngine(o)
						if err == nil {
							e.Timings.VMPollTimeout = 5 * time.Second
						}
						return e, err
					}
					t.Cleanup(func() { toolEngine = prevEngine })
				}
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
					srv := newParityServer()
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

type mutateOnReadReader struct {
	once   bool
	onRead func()
	r      *strings.Reader
}

func (m *mutateOnReadReader) Read(p []byte) (int, error) {
	if !m.once {
		m.once = true
		if m.onRead != nil {
			m.onRead()
		}
	}
	return m.r.Read(p)
}

type driftListFIPCloud struct {
	provision.CloudAPI
	occupied *atomic.Bool
	baseFIP  string
}

func (c driftListFIPCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	if c.occupied.Load() {
		return []*provision.FloatingIP{{
			ID:        "fip-occupied",
			Name:      c.baseFIP,
			IPAddress: "203.0.113.55",
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"vm-other"}`),
		}}, nil
	}
	return nil, nil
}

// Interactive 'evo deploy' must pass the floating IP shown at the prompt into
// eng.Deploy as ExpectedFIP: when the cloud FIP list changes while the user is
// answering the prompt, deploy must stop before sending any CreateFloatingIP or
// CreateVM POST.
func TestDeployInteractive_FIPDriftBetweenPromptAndPOST_StopsBeforePOST(t *testing.T) {
	w, _ := withJSONWorld(t)
	t.Setenv("CLOUDRU_REGION", "ru.AZ-1")
	writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n")

	vmName := "evo-" + filepathBase(w.dir)
	baseFIP := provision.DefaultBootFIPName(vmName)

	var occupied atomic.Bool
	var fipPosts, vmPosts atomic.Int32
	world := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" {
			switch {
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1/floating-ips":
				fipPosts.Add(1)
				return consentJSON(http.StatusCreated, `{"id":"fip-bad","name":"unexpected","ip_address":"203.0.113.56","state":"available"}`), nil
			case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
				vmPosts.Add(1)
				return consentJSON(http.StatusCreated, `[{"id":"vm-bad","availability_zone_id":"`+pvZone+`","state":"creating"}]`), nil
			}
		}
		return world(r)
	}
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		e.Cloud = driftListFIPCloud{CloudAPI: e.Cloud, occupied: &occupied, baseFIP: baseFIP}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
	confirm.StdinIsTTY = func() bool { return true }
	confirm.Stdin = &mutateOnReadReader{
		onRead: func() { occupied.Store(true) },
		r:      strings.NewReader("y\n"),
	}
	t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })

	newProcess()
	code, _, stderr := runCLI(t, "", "deploy")
	if code != 3 {
		t.Fatalf("interactive evo deploy after FIP drift: exit %d, want 3\nstderr:\n%s", code, stderr)
	}
	if !strings.Contains(stderr, baseFIP) {
		t.Fatalf("interactive prompt did not show initial floating IP %q:\n%s", baseFIP, stderr)
	}
	if fipPosts.Load() != 0 || vmPosts.Load() != 0 {
		t.Fatalf("paid writes after interactive FIP drift: fipPosts=%d vmPosts=%d, want 0/0", fipPosts.Load(), vmPosts.Load())
	}
}

func filepathBase(dir string) string {
	dir = strings.TrimRight(dir, "/\\")
	if idx := strings.LastIndexAny(dir, "/\\"); idx >= 0 {
		dir = dir[idx+1:]
	}
	return strings.ToLower(dir)
}
