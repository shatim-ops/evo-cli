// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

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
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Use the real scoped Compute list alongside the real card GET and DELETE.
// The rest of the deploy/destroy setup is shared with the CLI parity tests.
type destroyAddressList struct {
	provision.CloudAPI
	compute *provision.CloudRuAdapter
}

func (w destroyAddressList) ListFloatingIPs(ctx context.Context, project string) ([]*provision.FloatingIP, error) {
	return w.compute.ListFloatingIPs(ctx, project)
}

const (
	missingAddressBody = `[{"code":"floating_ip_not_found","message":"floating IP not found"}]`
	shortAddressBody   = "short body for declared length"
	brokenAddressBody  = "body read error"
)

// Each response has identical, parseable JSON. Only its HTTP framing differs.
func missingAddressReadback(r *http.Request, body, condition string) (*http.Response, error) {
	resp, _ := (contractRT{http.StatusNotFound, body}).RoundTrip(r)
	switch condition {
	case shortAddressBody:
		resp.ContentLength++
	case brokenAddressBody:
		resp.ContentLength = -1
		resp.Body = io.NopCloser(io.MultiReader(resp.Body, iotest.ErrReader(io.ErrUnexpectedEOF)))
	}
	if resp.ContentLength >= 0 {
		resp.Header.Set("Content-Length", strconv.FormatInt(resp.ContentLength, 10))
	}
	return resp, nil
}

// The legacy test's positive fixture stays explicit, so a change in which
// service responses count as evidence remains visible.
func TestDestroyJSON_OwnAddressConfirmedOnRetry(t *testing.T) {
	testDestroyPaidAddressOnRetry(t, false, "visible", `{"message":"gone"}`)
}

func TestDestroyJSON_ExtraAddressConfirmedOnRetry(t *testing.T) {
	testDestroyPaidAddressOnRetry(t, true, "visible", `{"message":"gone"}`)
	t.Run("retry_while_still_deleting_single_delete", func(t *testing.T) {
		testDestroyPaidAddressOnRetry(t, true, "still_deleting", `{"message":"gone"}`)
	})
}

func TestDestroyJSON_PaidAddressRequiresCompleteReadback(t *testing.T) {
	for _, receipt := range []string{"deployment address", "additional address"} {
		for _, first := range []string{"visible", "forbidden", "gateway", "other resource", shortAddressBody, brokenAddressBody} {
			t.Run(receipt+"/"+first, func(t *testing.T) {
				testDestroyPaidAddressOnRetry(t, receipt == "additional address", first, missingAddressBody)
			})
		}
	}
}

func testDestroyPaidAddressOnRetry(t *testing.T, extra bool, first, successBody string) {
	t.Helper()
	w, _ := withJSONWorld(t)
	_, done := paritySetup["deploy"](t, w)
	defer done()
	if code, out, errOut := runCLI(t, "", "--json", "deploy", "--yes"); code != 0 {
		t.Fatalf("deploy: exit %d, %s%s", code, out, errOut)
	}
	addressID := parityVM
	path := state.DefaultPath(w.dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	rec := sf.ActiveDeployment()
	neighbor := state.LostFloatingIP{ID: "00000000-0000-4000-8000-000000000009", Name: "extra", VMID: parityStoppedVM, ProjectID: rec.ProjectID}
	sf.LostFloatingIPs = append(sf.LostFloatingIPs, neighbor)
	if extra {
		addressID = "00000000-0000-4000-8000-000000000008"
		sf.LostFloatingIPs = append(sf.LostFloatingIPs, state.LostFloatingIP{ID: addressID, Name: "extra", VMID: rec.VMID, ProjectID: rec.ProjectID})
	}
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	compute := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
	base := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := base(o)
		if err == nil {
			e.Cloud = destroyAddressList{e.Cloud, compute}
		}
		return e, err
	}
	defer func() { toolEngine = base }()
	previous := w.rt.extra
	var deletes, reads int
	gone := false
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/v1/floating-ips":
			if r.Method != http.MethodGet || r.URL.Query().Get("project_id") != rec.ProjectID {
				t.Fatalf("unexpected request for project addresses: %s %s", r.Method, r.URL)
			}
			items := []map[string]any{{"id": neighbor.ID, "name": "extra", "state": "available"}}
			if !gone {
				items = append(items, map[string]any{"id": addressID, "name": "extra", "state": "available"})
			}
			body, err := json.Marshal(map[string]any{"items": items, "total": len(items)})
			if err != nil {
				t.Fatal(err)
			}
			return contractRT{200, string(body)}.RoundTrip(r)
		case "/api/v1/floating-ips/" + neighbor.ID:
			t.Fatalf("destroy accessed a different receipt's address: %s", r.Method)
		case "/api/v1/floating-ips/" + addressID:
			switch r.Method {
			case http.MethodDelete:
				if r.URL.Query().Get("project_id") != rec.ProjectID {
					t.Fatal("unscoped address delete")
				}
				deletes++
				return contractRT{http.StatusAccepted, `{}`}.RoundTrip(r)
			case http.MethodGet:
				if deletes == 0 {
					return contractRT{200, `{"id":"` + addressID + `","state":"available"}`}.RoundTrip(r)
				}
				reads++
				if gone {
					return missingAddressReadback(r, successBody, "")
				}
				switch first {
				case "visible", "still_deleting":
					return contractRT{200, `{"id":"` + addressID + `","state":"deleting"}`}.RoundTrip(r)
				case "forbidden":
					return contractRT{403, `{"message":"forbidden"}`}.RoundTrip(r)
				case "gateway":
					return contractRT{404, `{"error_msg":"Not Found"}`}.RoundTrip(r)
				case "other resource":
					return contractRT{404, `[{"code":"vm_not_found","message":"VM not found"}]`}.RoundTrip(r)
				case shortAddressBody, brokenAddressBody:
					return missingAddressReadback(r, missingAddressBody, first)
				}
			}
		}
		if r.Method == http.MethodDelete && strings.Contains(r.URL.Path, "/security-groups/") && strings.Contains(r.URL.Path, "/rules/") {
			return contractRT{status: http.StatusOK, body: `{}`}.RoundTrip(r)
		}
		return previous(r)
	}
	outcomes := []string{"partial", "destroyed"}
	if first != "visible" {
		// An inconclusive read on retry must keep either kind of receipt.
		outcomes = []string{"partial", "partial", "destroyed"}
	}
	for _, want := range outcomes {
		gone = want == "destroyed"
		newProcess()
		before := reads
		code, out, errOut := runCLI(t, "", "--json", "destroy", "--yes")
		var result struct {
			Status      string   `json:"status"`
			Unchecked   []string `json:"lost_floating_ip_ids_unconfirmed"`
			Pending     *bool    `json:"cleanup_pending"`
			Hint        *string  `json:"hint"`
			CleanupHint *string  `json:"cleanup_hint"`
		}
		if code != 0 || json.Unmarshal([]byte(out), &result) != nil || result.Status != want ||
			result.Pending == nil || *result.Pending == gone || reads == before || deletes != 1 {
			t.Fatalf("%s: exit %d, %d reads after acceptance, %d deletes (want 1): %s%s", want, code, reads-before, deletes, out, errOut)
		}
		if result.Hint != nil || (!gone && (result.CleanupHint == nil || !strings.Contains(*result.CleanupHint, "evo cleanup receipts"))) ||
			(gone && result.CleanupHint != nil) {
			t.Fatalf("%s: expected only the pending address to have a cleanup_hint, got %s", want, out)
		}
		var wantIDs []string
		if extra && !gone {
			wantIDs = []string{addressID}
		}
		if !slices.Equal(result.Unchecked, wantIDs) {
			t.Fatalf("%s: unconfirmed IDs = %v, want %v", want, result.Unchecked, wantIDs)
		}
		sf, err := state.Read(path)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Contains(sf.LostFloatingIPs, neighbor) {
			t.Fatalf("%s: unrelated receipt was changed: %+v", want, sf.LostFloatingIPs)
		}
		rec := sf.ActiveDeployment()
		hasReceipt := slices.ContainsFunc(sf.LostFloatingIPs, func(lost state.LostFloatingIP) bool { return lost.ID == addressID })
		if extra && (hasReceipt == gone || len(sf.LostFloatingIPs) > 2) {
			t.Fatalf("%s: extra address receipt %+v", want, sf.LostFloatingIPs)
		}
		if (!gone && (rec == nil || rec.FloatingIPID != parityVM)) || (gone && rec != nil) {
			t.Fatalf("%s: deployment receipt %+v", want, rec)
		}
		// Read the complete scoped list independently of the card. An
		// incomplete 404 must not report success while the recorded ID exists.
		list, err := compute.ListFloatingIPs(t.Context(), neighbor.ProjectID)
		has := func(id string) bool {
			return slices.ContainsFunc(list, func(ip *provision.FloatingIP) bool { return ip.ID == id })
		}
		if err != nil || !has(neighbor.ID) || has(addressID) == gone {
			t.Fatalf("%s: unexpected project list %v, %v", want, list, err)
		}
	}
}

// A rule retry and a receipt check are independent actions on the same destroy.
func TestDestroyJSON_RuleAndAddressHints(t *testing.T) {
	w, _ := withJSONWorld(t)
	_, done := recordDeployment(t, w)
	t.Cleanup(done)
	path := state.DefaultPath(w.dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	d := sf.ActiveDeployment()
	d.OpenedRules = []state.SGRule{{ID: "pending-rule", SecurityGroupID: "own-group", Port: "8081/tcp"}}
	const extraID = "00000000-0000-4000-8000-000000000008"
	sf.LostFloatingIPs = []state.LostFloatingIP{{ID: extraID, Name: "unconfirmed-address", VMID: d.VMID, ProjectID: d.ProjectID}}
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	previous := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodDelete && r.URL.Path == "/api/v1/security-groups/own-group/rules/pending-rule" {
			return contractRT{status: http.StatusForbidden, body: `{"message":"forbidden"}`}.RoundTrip(r)
		}
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+extraID {
			return contractRT{status: http.StatusForbidden, body: `{"message":"forbidden"}`}.RoundTrip(r)
		}
		return previous(r)
	}
	exit, out, stderr := runCLI(t, "", "--json", "destroy", "--yes")
	var result struct {
		Status      string
		Hint        string
		CleanupHint string   `json:"cleanup_hint"`
		AddressIDs  []string `json:"lost_floating_ip_ids_unconfirmed"`
		Untrusted   []string `json:"_untrusted"`
	}
	if exit != 0 || json.Unmarshal([]byte(out), &result) != nil || result.Status != "partial" ||
		!strings.Contains(result.Hint, "evo destroy") || !strings.Contains(result.CleanupHint, "evo cleanup receipts") {
		t.Fatalf("expected both recovery actions: exit %d, %s%s", exit, out, stderr)
	}
	if !slices.Equal(result.AddressIDs, []string{extraID}) {
		t.Fatalf("missing unconfirmed address ID: %s", out)
	}
	for _, field := range []string{"lost_floating_ip_ids_unconfirmed", "security_group_rules", "vm_id"} {
		if !slices.Contains(result.Untrusted, field) {
			t.Errorf("%s is missing from _untrusted: %s", field, out)
		}
	}
}

// Keep the existing VM fixture but read and delete rules through the real
// Compute client, including HTTP response classification and pagination.
type ruleReceiptCloud struct {
	provision.CloudAPI
	groups *provision.CloudRuAdapter
}

func (c ruleReceiptCloud) ListSecurityGroups(ctx context.Context, project string) ([]*provision.SecurityGroup, error) {
	return c.groups.ListSecurityGroups(ctx, project)
}

func (c ruleReceiptCloud) ListSecurityGroupRules(ctx context.Context, group string) ([]*provision.SGRule, error) {
	return c.groups.ListSecurityGroupRules(ctx, group)
}

func (c ruleReceiptCloud) DeleteSecurityGroupRule(ctx context.Context, group, id string) error {
	return c.groups.DeleteSecurityGroupRule(ctx, group, id)
}

const receiptGroupPath = "/api/v1/security-groups"

// Groups of the same name and ingress rules for the same source and port have
// different IDs. Only the ID pair on the original receipt may be deleted.
type ruleReceiptHTTP struct {
	t       *testing.T
	phase   string
	deletes []string
	reads   []string
}

func (c *ruleReceiptHTTP) RoundTrip(r *http.Request) (*http.Response, error) {
	const own = receiptGroupPath + "/owned-group/rules"
	const other = `{"id":"unrelated","direction":"ingress","ip_protocol":"tcp","port_range":"8081:8081","remote_ip_prefix":"0.0.0.0/0"}`
	f := contractRT{status: 200}
	service404 := contractRT{status: 404, body: `{"message":"Security group not found"}`}
	switch {
	case r.Method == http.MethodDelete:
		c.deletes = append(c.deletes, r.URL.Path)
		if r.URL.Path != own+"/owned-rule" {
			c.t.Errorf("DELETE outside the receipt: %s", r.URL.Path)
		}
		if c.phase == "group absent" {
			f = service404
		} else {
			f.status = http.StatusAccepted
		}
	case r.Method == http.MethodGet && r.URL.Path == receiptGroupPath:
		c.reads = append(c.reads, "project groups")
		if r.URL.Query().Get("project_id") != pvProject {
			c.t.Errorf("wrong project in group list: %v", r.URL.Query())
		}
		f.body = `{"items":[{"id":"other-group","name":"same"}],"total":1}`
		switch c.phase {
		case "deleting", "rule absent", "group still listed":
			f.body = `{"items":[{"id":"other-group","name":"same"},{"id":"owned-group","name":"same"}],"total":2}`
		case "incomplete groups":
			f.body = `{"items":[],"total":1}`
		}
	case r.Method == http.MethodGet && r.URL.Path == receiptGroupPath+"/other-group/rules":
		f.body = `{"items":[` + other + `],"total":1}`
	case r.Method == http.MethodGet && r.URL.Path == own:
		c.reads = append(c.reads, "owned group rules")
		switch c.phase {
		case "deleting":
			status := "active"
			if len(c.deletes) != 0 {
				status = "deleting"
			}
			f.body = `{"items":[` + other + `,{"id":"owned-rule","direction":"ingress","ip_protocol":"tcp","port_range":"8081:8081","remote_ip_prefix":"0.0.0.0/0","state":"` + status + `"}],"total":2}`
		case "rule absent":
			f.body = `{"items":[` + other + `],"total":1}`
		case "gateway":
			f = contractRT{status: 404, body: `{"code":5,"message":"Not Found"}`}
		case "unexplained 404":
			f = contractRT{status: 404, body: `{}`}
		case "forbidden":
			f = contractRT{status: 403, body: `{"message":"forbidden"}`}
		case "incomplete rules":
			f.body = `{"items":[],"total":1}`
		default:
			f = service404
		}
	default:
		c.t.Errorf("unexpected Compute request %s %s", r.Method, r.URL.Path)
		f.status = http.StatusMethodNotAllowed
	}
	return f.RoundTrip(r)
}

// First and retry are independent CLI invocations or new MCP servers. The
// restart receives only the exact file written after the partial destroy.
func TestDestroy_ConfirmsRuleReceiptAfterRestart(t *testing.T) {
	for _, surface := range []string{"CLI text", "CLI JSON", "stdio", "HTTP"} {
		for _, scenario := range []string{"gone immediately", "gone on retry", "unconfirmed on first call", "deleting then rule gone", "legacy mask only", "legacy cleanup project"} {
			t.Run(surface+"/"+scenario, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				probe := &ruleReceiptHTTP{t: t}
				adapter := provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.UserAgent(probe)}, "https://fixture.invalid")
				adapter.Backoff = time.Millisecond
				base := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := base(o)
					if err == nil {
						if scenario == "gone immediately" {
							e.Config.ServiceAccountID = "fixture-service-account"
						}
						e.Cloud = ruleReceiptCloud{e.Cloud, adapter}
					}
					return e, err
				}
				t.Cleanup(func() { toolEngine = base })
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				if eng.Maker() == nil {
					t.Fatal("fixture is missing its maker")
				}
				path := state.DefaultPath(w.dir)
				rec := state.DeploymentRecord{ID: "dep-rules", VMID: parityVM, VMName: "web", ProjectID: pvProject, Status: "running", CreatedBy: eng.Maker(),
					OpenedRules: []state.SGRule{{ID: "owned-rule", SecurityGroupID: "owned-group", Port: "8081/tcp"}}}
				if scenario == "legacy cleanup project" {
					rec.ProjectID, rec.CleanupProjectID = "", pvProject
				}
				if scenario == "legacy mask only" {
					rec.CreatedBy = &state.Maker{KeyID: eng.Maker().KeyID}
				}
				if err := state.Write(path, &state.File{Deployments: []state.DeploymentRecord{rec}}); err != nil {
					t.Fatal(err)
				}
				phases := []string{"group absent"}
				if scenario == "gone on retry" || scenario == "legacy cleanup project" {
					phases = []string{"deleting", "gateway", "unexplained 404", "forbidden", "incomplete rules", "incomplete groups", "group still listed", "group absent"}
				} else if scenario == "unconfirmed on first call" {
					phases = []string{"group still listed", "group absent"}
				} else if scenario == "deleting then rule gone" {
					phases = []string{"deleting", "rule absent"}
				} else if scenario == "legacy mask only" {
					// A first-page 404 and empty project inventory cannot identify
					// the original account from its old display mask. A later
					// complete read of this group's own rules settles the receipt.
					phases = []string{"group absent", "group absent", "rule absent"}
				}
				for i, phase := range phases {
					if i > 0 {
						old, err := os.ReadFile(path)
						if err != nil {
							t.Fatal(err)
						}
						dir := t.TempDir()
						path = state.DefaultPath(dir)
						if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
							t.Fatal(err)
						}
						if err := os.WriteFile(path, old, 0600); err != nil {
							t.Fatal(err)
						}
						t.Chdir(dir)
					}
					probe.phase, probe.reads = phase, nil
					answer := destroyRuleReceipt(t, surface)
					pending := i < len(phases)-1
					sf, err := state.Read(path)
					if err != nil {
						t.Fatal(err)
					}
					saved := sf.FindDeployment(rec.ID)
					if scenario == "legacy cleanup project" {
						if pending && (len(sf.Deployments) != 1 || saved == nil || saved.ProjectID != "" || saved.CleanupProjectID != pvProject) {
							t.Fatalf("%s: lost the legacy cleanup project: %+v", phase, saved)
						}
						if !pending {
							first := slices.Index(probe.reads, "owned group rules")
							if len(sf.Deployments) != 0 || first < 0 || !slices.Contains(probe.reads[first+1:], "project groups") {
								t.Fatalf("%s: no project inventory after reading the exact group: %v; deployment retained=%t, response=%s", phase, probe.reads, saved != nil, answer)
							}
						}
					}
					if pending {
						if saved == nil || len(saved.OpenedRules) != 1 || saved.OpenedRules[0].ID != "owned-rule" || saved.OpenedRules[0].SecurityGroupID != "owned-group" || saved.OpenedRules[0].DeleteError == "" {
							t.Fatalf("%s: pending receipt lost: %+v, output %s", phase, saved, answer)
						}
					} else if saved != nil {
						t.Fatalf("%s: receipt remained: %+v, output %s", phase, saved, answer)
					}
					if surface == "CLI text" {
						want := "Closed ports 8081"
						if pending {
							want = "re-run 'evo destroy'"
						}
						if !strings.Contains(answer, want) || !strings.Contains(answer, "8081") {
							t.Fatalf("%s: human output %q lacks %q / port", phase, answer, want)
						}
					} else {
						var row struct {
							Status, Hint   string
							Untrusted      []string                          `json:"_untrusted"`
							VMID           string                            `json:"vm_id"`
							CleanupPending bool                              `json:"cleanup_pending"`
							Rules          struct{ Closed, Failed []string } `json:"security_group_rules"`
						}
						if err := json.Unmarshal([]byte(answer), &row); err != nil {
							t.Fatal(err)
						}
						if !slices.Contains(row.Untrusted, "security_group_rules") {
							t.Errorf("%s: rule receipt missing from _untrusted: %s", phase, answer)
						}
						if pending && (surface == "stdio" || surface == "HTTP") && strings.Contains(row.Hint, "evo ") {
							t.Fatalf("agent was sent to a CLI for a normal rule retry: %s", answer)
						}
						if row.CleanupPending != pending {
							t.Fatalf("%s: incorrect cleanup_pending: %s", phase, answer)
						}
						if pending {
							if row.VMID != saved.VMID {
								t.Errorf("%s: pending VM %q, want %q", phase, row.VMID, saved.VMID)
							}
							j, err := history.ReadAll(filepath.Join(filepath.Dir(path), history.DirName), func(l history.Line) bool { return l.Tool == "destroy" })
							if err != nil || len(j.Lines) != 1 {
								t.Fatalf("%s: partial destroy in journal = %+v, %v", phase, j.Lines, err)
							}
							line := j.Lines[0]
							if line.Outcome != history.Unknown || line.ResourceID != saved.VMID || line.ProjectID != pvProject {
								t.Fatalf("%s: unexpected cleanup outcome: %+v", phase, line)
							}
						}
						wantHint := `destroy with vm_id="` + parityVM + `"`
						wantStatus := "ok"
						if i > 0 {
							wantStatus = "already_deleted"
						}
						if surface == "CLI JSON" {
							wantHint, wantStatus = "evo destroy", "destroyed"
							if pending {
								wantStatus = "rules_pending"
								if i == 0 {
									wantStatus = "partial"
								}
							}
						}
						if row.Status != wantStatus {
							t.Fatalf("%s: status %q, want %q", phase, row.Status, wantStatus)
						}
						if pending {
							if !strings.Contains(row.Hint, wantHint) || len(row.Rules.Failed) != 1 || !strings.HasPrefix(row.Rules.Failed[0], "8081:") || len(row.Rules.Closed) != 0 {
								t.Fatalf("%s: missing failed port or recovery step: %s", phase, answer)
							}
						} else if !slices.Equal(row.Rules.Closed, []string{"8081"}) || len(row.Rules.Failed) != 0 {
							t.Fatalf("%s: missing confirmed closure: %s", phase, answer)
						}
					}
					for _, write := range w.rt.takeWrites() {
						if i != 0 || write != "DELETE compute.api.cloud.ru/api/v1/vms/"+parityVM {
							t.Fatalf("%s: unrelated write outside rule cleanup: %s", phase, write)
						}
					}
					if len(probe.deletes) > 1 || i > 0 && len(probe.deletes) != 1 {
						t.Fatalf("%s: unexpected rule DELETEs %v", phase, probe.deletes)
					}
				}
			})
		}
	}
}

// Even a visible VM cannot authorize a rule from another project or maker.
// Run both preview and confirmation with the same state a restart would read.
func TestDestroy_RejectsRuleReceiptOutsideRecordedScope(t *testing.T) {
	for _, scenario := range []string{"other cleanup project", "conflicting projects", "other maker"} {
		t.Run(scenario, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			_, done := recordDeployment(t, w)
			t.Cleanup(done)
			path := state.DefaultPath(w.dir)
			sf, err := state.Read(path)
			if err != nil {
				t.Fatal(err)
			}
			e, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			d := sf.ActiveDeployment()
			d.ProjectID, d.CleanupProjectID, d.CreatedBy = "", pvProject, e.Maker()
			d.OpenedRules = []state.SGRule{{ID: "owned-rule", SecurityGroupID: "owned-group", Port: "8081/tcp", DeleteError: "unconfirmed"}}
			switch scenario {
			case "other cleanup project":
				d.CleanupProjectID = "other-project"
			case "conflicting projects":
				d.ProjectID, d.CleanupProjectID = pvProject, "other-project"
			case "other maker":
				d.CreatedBy = state.NewMaker("", "another-fixture-key")
			}
			if err := state.Write(path, sf); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, confirmed := range []bool{false, true} {
				newProcess()
				flag := "--dry-run"
				if confirmed {
					flag = "--yes"
				}
				code, out, stderr := runCLI(t, "", "--json", "destroy", flag)
				refusal, ok := errorEnvelope(stderr)
				if code == 0 || !ok || refusal.Reason != "CONFIG_INVALID" || strings.Contains(out+stderr, `"status":"confirmed"`) {
					t.Errorf("CLI %s: exit %d: %s %s", flag, code, out, stderr)
				}
				for _, restricted := range []bool{false, true} {
					agent := mcp.New(toolEngine, "fixture")
					declareStateDir(agent)
					if restricted {
						agent.SetProjectBound()
					}
					reply, _ := (roServers{}).stdio(t, agent, "tools/call", map[string]any{"name": "destroy", "arguments": map[string]any{"vm_id": parityVM, "confirmed": confirmed}})
					reason := "CONFIG_INVALID"
					if restricted {
						reason = "NOT_FOUND"
					}
					if !reply.isErr || reply.rpcErr != "" || !strings.Contains(reply.text, reason) {
						t.Errorf("MCP (confirmed=%t restricted=%t): %+v", confirmed, restricted, reply)
					}
				}
				after, err := os.ReadFile(path)
				writes := w.rt.takeWrites()
				if err != nil || !bytes.Equal(before, after) || len(writes) != 0 {
					t.Fatalf("scope refusal (confirmed=%t): state unchanged=%t, writes=%v, read error=%v", confirmed, bytes.Equal(before, after), writes, err)
				}
			}
		})
	}
}

func destroyRuleReceipt(t *testing.T, surface string) string {
	t.Helper()
	if strings.HasPrefix(surface, "CLI") {
		args := []string{"destroy", "--yes"}
		if surface == "CLI JSON" {
			args = append(args, "--json")
		}
		code, out, errOut := runCLI(t, "", args...)
		if code != 0 {
			t.Fatalf("destroy exit=%d: %s%s", code, out, errOut)
		}
		if surface == "CLI text" {
			return out + errOut
		}
		return out
	}
	return callDestroyMCP(t, surface, map[string]any{"vm_id": parityVM, "confirmed": true})
}

func callDestroyMCP(t *testing.T, surface string, args map[string]any) string {
	t.Helper()
	agent := mcp.New(toolEngine, "fixture")
	declareStateDir(agent)
	params := map[string]any{"name": "destroy", "arguments": args}
	var servers roServers
	var a roAnswer
	if surface == "stdio" {
		a, _ = servers.stdio(t, agent, "tools/call", params)
	} else {
		h := mcp.NewHTTPHandler(agent, mcp.HTTPOptions{BearerToken: "parity-token"})
		defer h.Close()
		servers.roHTTP = httptest.NewServer(h)
		defer servers.roHTTP.Close()
		a, _ = servers.http(t, "tools/call", params)
	}
	if a.isErr || a.rpcErr != "" {
		t.Fatalf("destroy MCP refusal: %+v", a)
	}
	return a.text
}

type destroyWireAnswer struct {
	failed bool
	body   map[string]any
	text   string
}

func destroyOver(t *testing.T, surface string, servers parityMCP) destroyWireAnswer {
	t.Helper()
	var a destroyWireAnswer
	if strings.HasPrefix(surface, "CLI") {
		args := []string{"destroy", "--yes"}
		if surface == "CLI targeted" {
			args = []string{"vm", "delete", parityVM, "--yes"}
		}
		if surface != "CLI text" {
			args = append(args, "--json")
		}
		var exit int
		var out, stderr string
		synctest.Test(t, func(t *testing.T) {
			exit, out, stderr = runDestroyCLI(t, args...)
		})
		a.failed = exit != 0
		a.text = out + stderr
		if exit != 0 && exit != 5 {
			t.Fatalf("unexpected destroy exit %d: %s", exit, a.text)
		}
		if surface == "CLI text" {
			return a
		}
		if a.failed {
			e, ok := errorEnvelope(stderr)
			if !ok || e.Code != 5 {
				t.Fatalf("missing API error: %s", a.text)
			}
			a.body = e.Details
			if a.body == nil {
				a.body = map[string]any{}
			}
			a.body["hint"] = e.Hint
			return a
		}
		if err := json.Unmarshal([]byte(out), &a.body); err != nil {
			t.Fatalf("invalid CLI JSON: %v: %s", err, out)
		}
		return a
	}
	args := map[string]any{"name": "destroy", "arguments": map[string]any{"vm_id": parityVM, "confirmed": true}}
	wires := roServers{roHTTP: servers.http}
	var answer roAnswer
	if surface == "stdio" {
		synctest.Test(t, func(t *testing.T) {
			answer, _ = wires.stdio(t, servers.stdio, "tools/call", args)
		})
	} else {
		answer, _ = wires.http(t, "tools/call", args)
	}
	a.failed, a.text = answer.isErr, answer.text
	if answer.rpcErr != "" || json.Unmarshal([]byte(a.text), &a.body) != nil {
		t.Fatalf("invalid MCP answer: %+v", answer)
	}
	return a
}

func TestDestroy_ExpectedVMIPAcrossClients(t *testing.T) {
	const boundIP = "203.0.113.10"
	for _, surface := range []string{"CLI JSON", "CLI targeted", "stdio"} {
		for _, flag := range []string{"true", "false", "absent"} {
			for _, tc := range []struct {
				name, vmIP, expected string
				pending              bool
			}{
				{"mismatch", "", "203.0.113.11", true},
				{"mismatch_with_vm_ip", boundIP, "203.0.113.11", true},
				{"match", "", boundIP, false},
				{"empty", boundIP, "", false},
			} {
				t.Run(surface+"/"+flag+"/"+tc.name, func(t *testing.T) {
					w, fake := withJSONWorld(t)
					path := state.DefaultPath(w.dir)
					// The normal state writer omits an explicit false.
					rec := map[string]any{
						"id": "deployment", "vm_id": parityVM, "project_id": pvProject,
						"status": "running", "floating_ip_id": parityRecordedFIP,
						"vm_ip": tc.vmIP, "expected_vm_ip": tc.expected,
					}
					if flag != "absent" {
						rec["floating_ip_unconfirmed"] = flag == "true"
					}
					if flag == "true" {
						// An unconfirmed binding needs separate proof of ownership
						// before a matching address can be released.
						rec["floating_ip_owned"] = true
					}
					data, err := json.Marshal(map[string]any{"deployments": []any{rec}})
					if err != nil {
						t.Fatal(err)
					}
					if err := config.WriteFilePrivate(path, data); err != nil {
						t.Fatal(err)
					}

					a := destroyOver(t, surface, parityServers(t))
					writes := w.rt.takeWrites()
					var deletes []string
					for _, write := range writes {
						if strings.HasPrefix(write, "DELETE compute.api.cloud.ru/api/v1/floating-ips/") {
							deletes = append(deletes, write)
						}
					}
					if a.failed || !fake.gone() || (a.body["cleanup_pending"] == true) != tc.pending {
						t.Fatalf("want VM gone, cleanup_pending=%t, writes=%v, got %s", tc.pending, writes, a.text)
					}
					sf, err := state.Read(path)
					if err != nil {
						t.Fatal(err)
					}
					left := sf.FindDeployment("deployment")
					if tc.pending {
						if len(deletes) != 0 || left == nil || left.Status != "destroying" || left.FloatingIPID != parityRecordedFIP || left.ExpectedVMIP != tc.expected {
							t.Fatalf("expected address kept for retry, deletes=%v, receipt=%+v", deletes, left)
						}
					} else if len(deletes) != 1 || !strings.HasSuffix(deletes[0], "/"+parityRecordedFIP) || left != nil {
						t.Fatalf("expected recorded address released once, deletes=%v, receipt=%+v", deletes, left)
					}
				})
			}
		}
	}
}

// Only polling should consume DestroyPollTimeout or the MCP call budget.
// In particular, writing receipts and scheduling the immediate first poll
// must not advance the clock, even on a busy runner under -race.
func runDestroyPollCase(t *testing.T, name string, check func(*testing.T)) {
	t.Helper()
	t.Run(name, func(t *testing.T) {
		synctest.Test(t, check)
	})
}

// Use the CLI entry point below signal.NotifyContext: a process-wide
// signal listener cannot participate in synctest's virtual clock.
func runDestroyCLI(t *testing.T, args ...string) (int, string, string) {
	t.Helper()
	return runCLIWith(t, func(args []string) int {
		return runContext(t.Context(), args)
	}, "", args...)
}

// Keep the real loopback transport outside the virtual clock. Reading the
// body to EOF starts a background socket read that would stall virtual time.
// Each stateless POST gets its own handler and cancellation scope.
func destroyPollHTTPServer(t *testing.T) *httptest.Server {
	t.Helper()
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
			return
		}
		synctest.Test(t, func(t *testing.T) {
			h := mcp.NewHTTPHandler(newParityServer(), mcp.HTTPOptions{BearerToken: "parity-token"})
			defer h.Close()
			req := r.WithContext(t.Context())
			req.Body = io.NopCloser(bytes.NewReader(body))
			h.ServeHTTP(w, req)
		})
	}))
	t.Cleanup(ts.Close)
	return ts
}

// A provider that accepts DELETE but keeps returning the VM must exhaust
// DestroyPollTimeout. The later caller deadline makes a lost timer fail too.
func TestDestroyPollTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		w, _ := withJSONWorld(t)
		_, done := recordDeployment(t, w)
		t.Cleanup(done)
		eng, err := toolEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		eng.Timings.DestroyPollInterval = 10 * time.Millisecond
		eng.Timings.DestroyPollTimeout = 50 * time.Millisecond
		var accepted time.Time
		polls := 0
		original := w.rt.extra
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.Method == http.MethodDelete {
				if r.URL.Path != "/api/v1/vms/"+parityVM || !accepted.IsZero() {
					t.Fatalf("unexpected DELETE %s", r.URL.Path)
				}
				accepted = time.Now()
				return contractRT{http.StatusAccepted, "{}"}.RoundTrip(r)
			}
			if !accepted.IsZero() && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+parityVM {
				polls++
				return contractRT{http.StatusOK, `{"id":"` + parityVM + `","state":"deleting"}`}.RoundTrip(r)
			}
			return original(r)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 2*eng.Timings.DestroyPollTimeout)
		defer cancel()
		err = eng.Destroy(ctx, engine.DestroyOptions{Force: true})
		if !errors.Is(err, engine.ErrDeletionUnconfirmed) || clerrors.Reason(err) != clerrors.CodeAPIError ||
			ctx.Err() != nil || polls < 2 || !time.Now().Equal(accepted.Add(eng.Timings.DestroyPollTimeout)) {
			t.Fatalf("want DestroyPollTimeout after repeated GETs, got polls=%d elapsed=%v caller=%v err=%v", polls, time.Since(accepted), ctx.Err(), err)
		}
		sf, err := state.Read(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if rec := sf.ActiveDeployment(); rec == nil || rec.Status != "destroying" || rec.FloatingIPID != parityRecordedFIP {
			t.Fatalf("lost pending deployment or floating IP: %+v", rec)
		}
	})
}

// The resource state is independent of the response: accepting DELETE does
// not prove the VM or its open rule disappeared. An unrestricted MCP client
// can retry its own tool; evidence about an old IP request is human work.
func TestDestroyContinuationAcrossClients(t *testing.T) {
	for _, surface := range []string{"CLI text", "CLI JSON", "CLI targeted", "stdio", "HTTP"} {
		for _, scenario := range []string{"vm_still_visible", "rule_still_visible", "receipt_needs_person", "complete"} {
			t.Run(surface+"/"+scenario, func(t *testing.T) {
				w, _ := withJSONWorld(t)
				lang := i18n.Lang()
				i18n.SetLang(i18n.EN)
				t.Cleanup(func() { i18n.SetLang(lang) })
				_, done := recordDeployment(t, w)
				t.Cleanup(done)
				path := state.DefaultPath(w.dir)
				sf, err := state.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				rec := sf.ActiveDeployment()
				rec.VMIP, rec.FloatingIPID = "", ""
				probe := &ruleReceiptHTTP{t: t, phase: "deleting"}
				adapter := provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.UserAgent(probe)}, "https://compute.fixture.invalid")
				adapter.Backoff = time.Millisecond
				base := toolEngine
				toolEngine = func(opts map[string]any) (*engine.Engine, error) {
					e, err := base(opts)
					if err == nil {
						e.Timings.DestroyPollTimeout = 40 * time.Millisecond
						if scenario == "rule_still_visible" {
							e.Cloud = ruleReceiptCloud{e.Cloud, adapter}
						}
					}
					return e, err
				}
				t.Cleanup(func() { toolEngine = base })
				eng, err := toolEngine(nil)
				if err != nil {
					t.Fatal(err)
				}
				rec.CreatedBy = eng.Maker()
				if scenario == "rule_still_visible" {
					rec.OpenedRules = []state.SGRule{{ID: "owned-rule", SecurityGroupID: "owned-group", Port: "8081/tcp"}}
				}
				if scenario == "receipt_needs_person" {
					sf.LostFloatingIPs = []state.LostFloatingIP{{Name: "pending-address", VMID: rec.VMID, ProjectID: rec.ProjectID}}
				}
				if err := state.Write(path, sf); err != nil {
					t.Fatal(err)
				}
				holdVM := scenario == "vm_still_visible"
				old := w.rt.extra
				readsAfterDelete, deletes := 0, 0
				w.rt.extra = func(r *http.Request) (*http.Response, error) {
					if r.URL.Path == "/api/v1/vms/"+parityVM {
						if r.Method == "DELETE" {
							deletes++
							if holdVM {
								return contractRT{202, "{}"}.RoundTrip(r)
							}
						}
						if r.Method == "GET" && deletes > 0 && holdVM {
							readsAfterDelete++
							return contractRT{200, `{"id":"` + parityVM + `","name":"evo-web","state":"deleting"}`}.RoundTrip(r)
						}
					}
					return old(r)
				}
				servers := parityMCP{stdio: newParityServer()}
				if surface == "HTTP" {
					servers.http = destroyPollHTTPServer(t)
				}
				a := destroyOver(t, surface, servers)
				wantFailed := scenario == "vm_still_visible"
				if a.failed != wantFailed {
					t.Fatalf("failed=%t, want %t: %s", a.failed, wantFailed, a.text)
				}
				pending := scenario != "complete"
				sf, err = state.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				if deletes != 1 || (wantFailed && readsAfterDelete == 0) {
					t.Fatalf("fixture: VM DELETE=%d, later GET=%d", deletes, readsAfterDelete)
				}
				if (sf.FindDeployment(rec.ID) != nil) != pending {
					t.Fatalf("pending=%t did not match the local receipt: %s", pending, a.text)
				}
				if surface == "CLI text" {
					if pending {
						command := "evo destroy"
						if scenario == "receipt_needs_person" {
							command = "evo cleanup receipts"
						}
						if !strings.Contains(a.text, command) {
							t.Errorf("missing runnable continuation %q: %s", command, a.text)
						}
					}
				} else {
					id := a.body["vm_id"]
					if id == nil {
						id = a.body["deleted_vm"]
					}
					if id != parityVM {
						t.Errorf("missing or incorrect known VM ID: %v", a.body)
					}
					if wantFailed && !strings.HasPrefix(surface, "CLI") && (a.body["status"] != "partial" || a.body["reason"] != "API_ERROR") {
						t.Errorf("uncertain deletion lost its error/partial outcome: %v", a.body)
					}
					if pending && a.body["cleanup_pending"] != true {
						t.Errorf("unsettled cleanup lacks cleanup_pending=true: %v", a.body)
					}
					if surface == "CLI JSON" && !wantFailed {
						wantStatus := "destroyed"
						if pending {
							wantStatus = "partial"
						}
						if a.body["status"] != wantStatus || a.body["cleanup_pending"] != pending {
							t.Errorf("directory CLI contract: %v", a.body)
						}
					}
				}
				if !pending {
					return
				}
				if surface == "stdio" || surface == "HTTP" {
					hint := fmt.Sprint(a.body["hint"], " ", a.body["next_step"], " ", a.body["next_call"], " ", a.body["next_tool"], " ", a.body["next_args"])
					var names []string
					wires := roServers{roHTTP: servers.http}
					if surface == "stdio" {
						_, names = wires.stdio(t, servers.stdio, "tools/list", map[string]any{})
					} else {
						_, names = wires.http(t, "tools/list", map[string]any{})
					}
					if !slices.Contains(names, "destroy") {
						t.Fatal("the recommended retry tool is absent from this server")
					}
					if scenario == "receipt_needs_person" {
						h := strings.ToLower(hint)
						// The actor must be identified for the local receipts command
						// itself. A later request for evidence does not authorize this
						// client to run shell commands on someone else's machine.
						at := strings.Index(h, "evo cleanup receipts")
						pre := ""
						if at >= 0 {
							pre = h[:at]
						}
						if at < 0 || !(strings.Contains(pre, "person") || strings.Contains(pre, "operator") || strings.Contains(pre, "human") || strings.Contains(pre, "owner") || strings.Contains(pre, "user")) {
							t.Errorf("local verification not handed to person: %s", hint)
						}
					} else if !(strings.Contains(hint, "destroy") && strings.Contains(hint, "vm_id") && strings.Contains(hint, parityVM)) {
						t.Errorf("MCP continuation lacks callable destroy and its actual vm_id: %s", hint)
					}
				}
				if scenario == "receipt_needs_person" {
					exit, listing, stderr := runCLI(t, "", "cleanup", "receipts", "--json", "--deployment-id", rec.ID)
					if exit != 0 || !strings.Contains(listing, "pending-address") {
						t.Fatalf("human receipt lookup: %d %s%s", exit, listing, stderr)
					}
					return
				}
				// Verify the recommended same-target operation actually settles the
				// real receipt when the provider subsequently confirms completion.
				holdVM = false
				probe.phase = "rule absent"
				retried := destroyOver(t, surface, servers)
				sf, err = state.Read(path)
				if retried.failed || err != nil || sf.FindDeployment(rec.ID) != nil {
					t.Fatalf("retry did not settle the same deployment: %v %s", err, retried.text)
				}
			})
		}
	}
}

type namedFIPDestroyCloud struct {
	*cliDestroyUntrustedCloud
}

func (*namedFIPDestroyCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return []*provision.AvailabilityZone{{ID: "az-1", Name: "ru.AZ-1"}}, nil
}

func (c *namedFIPDestroyCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if id == c.releasedFIP {
		return c.cliDestroyUntrustedCloud.GetFloatingIP(ctx, id)
	}
	for _, f := range c.fips {
		if f != nil && f.ID == id {
			cp := *f
			return &cp, nil
		}
	}
	return c.cliDestroyUntrustedCloud.GetFloatingIP(ctx, id)
}

// End-to-end CLI destroy preview & execution parity: a deployment record with
// FloatingIPUnconfirmed=true and FloatingIPOwned=false pointing to a foreign
// floating IP must show keep (never release) in CLI --dry-run (text & JSON) and
// perform 0 DeleteFloatingIP calls on --yes. For an owned address, the preview
// makes release conditional until the binding is verified.
func TestDestroyCLICommandPreviewParity_FloatingIPUnconfirmedVsOwned(t *testing.T) {
	const (
		vmID  = "22222222-2222-4222-8222-222222229a01"
		fipID = "33333333-3333-4333-8333-333333339b01"
		fipIP = "203.0.113.91"
	)

	for _, tc := range []struct {
		name        string
		owned       bool
		unconfirmed bool
		wantAction  string
		wantText    string
		forbidText  string
		wantFIPDels int
	}{
		{
			name:        "unconfirmed_foreign_kept",
			owned:       false,
			unconfirmed: true,
			wantAction:  "keep",
			wantText:    "keep floating IP",
			forbidText:  "release floating IP",
			wantFIPDels: 0,
		},
		{
			name:        "owned_released",
			owned:       true,
			unconfirmed: true,
			wantAction:  "release_if_confirmed",
			wantText:    "binding unconfirmed",
			forbidText:  "release floating IP",
			wantFIPDels: 1,
		},
		{
			name:        "owned_confirmed_released",
			owned:       true,
			wantAction:  "release",
			wantText:    "release floating IP",
			forbidText:  "keep floating IP",
			wantFIPDels: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			cloud := &namedFIPDestroyCloud{
				cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
					vm: &provision.VM{ID: vmID, Name: "web-qa", Status: "active", FloatingIP: fipIP},
					fips: []*provision.FloatingIP{{
						ID:        fipID,
						Name:      "corp-static-fip",
						IPAddress: fipIP,
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					}},
				},
			}
			base := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := base(o)
				if err != nil {
					return nil, err
				}
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "web-qa",
				VMIP:                  fipIP,
				FloatingIPID:          fipID,
				FloatingIPOwned:       tc.owned,
				FloatingIPUnconfirmed: tc.unconfirmed,
				ProjectID:             pvProject,
				Region:                "az-1",
				ZoneName:              "ru.AZ-1",
				Status:                "running",
				CreatedAt:             time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			// 1. CLI text --dry-run preview.
			code, out, errOut := runCLI(t, "", "destroy", "--dry-run")
			combined := out + errOut
			if code != 0 || !strings.Contains(combined, tc.wantText) || strings.Contains(combined, tc.forbidText) {
				t.Fatalf("destroy --dry-run exit=%d want %q forbid %q:\n%s", code, tc.wantText, tc.forbidText, combined)
			}

			// 2. CLI JSON --dry-run preview.
			code, out, errOut = runCLI(t, "", "destroy", "--dry-run", "--json")
			if code != 0 {
				t.Fatalf("destroy --dry-run --json exit=%d: %s %s", code, out, errOut)
			}
			if !strings.Contains(out, `"action": "`+tc.wantAction+`"`) && !strings.Contains(out, `"action":"`+tc.wantAction+`"`) {
				t.Fatalf("destroy --dry-run --json did not have floating_ip action=%q:\n%s", tc.wantAction, out)
			}

			// 3. CLI --yes execution matches preview.
			code, out, errOut = runCLI(t, "", "destroy", "--yes")
			if code != 0 {
				t.Fatalf("destroy --yes exit=%d: %s %s", code, out, errOut)
			}
			if cloud.vmDel != 1 || cloud.fipDel != tc.wantFIPDels {
				t.Fatalf("destroy --yes deletes = (VM:%d, FIP:%d), want (1, %d)", cloud.vmDel, cloud.fipDel, tc.wantFIPDels)
			}
		})
	}
}

type parityDestroyCloud struct {
	*cliDestroyUntrustedCloud
	getFIPNotFound bool
	returnVM       bool
	onDeleteVM     func(*parityDestroyCloud)
}

func (c *parityDestroyCloud) DeleteVMInProject(ctx context.Context, id, project string) error {
	err := c.cliDestroyUntrustedCloud.DeleteVMInProject(ctx, id, project)
	if err == nil && c.onDeleteVM != nil {
		c.onDeleteVM(c)
	}
	return err
}

func (c *parityDestroyCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.returnVM && c.vmDel == 0 && c.vm != nil && c.vm.ID == id {
		cp := *c.vm
		return &cp, nil
	}
	return c.cliDestroyUntrustedCloud.GetVM(context.Background(), id)
}

func (*parityDestroyCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return []*provision.AvailabilityZone{{ID: "az-1", Name: "ru.AZ-1"}}, nil
}

func (c *parityDestroyCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	notFoundErr := clerrors.Wrap(clerrors.CodeNotFound, "floating IP not found", "", &provision.StatusError{Status: http.StatusNotFound, Body: `{"code":"floating_ip_not_found","message":"floating IP not found"}`})
	if c.getFIPNotFound || id == c.releasedFIP {
		return nil, notFoundErr
	}
	for _, f := range c.fips {
		if f != nil && f.ID == id {
			cp := *f
			return &cp, nil
		}
	}
	return nil, notFoundErr
}

func (c *parityDestroyCloud) DeleteFloatingIP(ctx context.Context, id, project string) error {
	c.fipDel++
	c.releasedFIP = id
	return nil
}

// Parity between all 4 destroy preview surfaces (CLI text, CLI JSON with
// parsed resources[type=floating_ip] and resources[type=state_record],
// untargeted MCP, targeted MCP by vm_id) and actual execution across:
//   - already absent floating IP (HTTP 404),
//   - conflicting record (floating IP attached to another VM -> record kept, partial),
//   - legacy/foreign record with IP and no floating_ip_id (kept everywhere, 0 FIP DELETEs),
//   - confirmed owned floating IP (released everywhere, 1 FIP DELETE).
type previewResource struct {
	Type    string `json:"type"`
	ID      string `json:"id"`
	Address string `json:"address"`
	Action  string `json:"action"`
	Note    string `json:"note"`
}

func findResource(t *testing.T, resources []previewResource, typ string) previewResource {
	t.Helper()
	for _, r := range resources {
		if r.Type == typ {
			return r
		}
	}
	t.Fatalf("resource type %q not found in %+v", typ, resources)
	return previewResource{}
}

func parseCLIJSONResources(t *testing.T, raw string) []previewResource {
	t.Helper()
	var env struct {
		Preview struct {
			Details struct {
				Resources []previewResource `json:"resources"`
			} `json:"details"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("decode CLI --json preview: %v\n%s", err, raw)
	}
	return env.Preview.Details.Resources
}

func parseMCPFolderResources(t *testing.T, raw string) []previewResource {
	t.Helper()
	var env struct {
		Resources []previewResource `json:"resources"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		t.Fatalf("decode MCP folder preview: %v\n%s", err, raw)
	}
	return env.Resources
}

func TestDestroyPreviewParity_AllSurfacesAndExecution(t *testing.T) {
	const (
		vmID      = "22222222-2222-4222-8222-222222229c01"
		otherVMID = "22222222-2222-4222-8222-222222229c02"
		fipID     = "33333333-3333-4333-8333-333333339d01"
		fipIP     = "203.0.113.95"
	)

	for _, tc := range []struct {
		name               string
		rec                state.DeploymentRecord
		lostFIPs           []state.LostFloatingIP
		markOwnedFalse     bool
		vmFloatingIP       string
		fips               []*provision.FloatingIP
		onDeleteVM         func(*parityDestroyCloud)
		getFIPNotFound     bool
		wantFIPAction      string
		wantStateAction    string
		wantCLIText        []string
		forbidCLIText      []string
		wantTargetedFIP    string
		forbidTargetedFIP  string
		wantTargetedRetain bool
		wantFIPDeletes     int
		wantExecStatus     string
		wantStateRetained  bool
		wantFIPConflict    bool
	}{
		{
			name: "already_absent_fip_404_unowned",
			rec: state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "web-gone",
				VMIP:                  fipIP,
				FloatingIPID:          fipID,
				FloatingIPOwned:       false,
				FloatingIPUnconfirmed: true,
			},
			getFIPNotFound:    true,
			wantFIPAction:     "already_gone",
			wantStateAction:   "remove",
			wantCLIText:       []string{"already absent in the cloud", "remove the deployment from local state"},
			forbidCLIText:     []string{"release floating IP"},
			wantTargetedFIP:   "already absent in the cloud",
			forbidTargetedFIP: "will be released",
			wantFIPDeletes:    0,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "already_absent_fip_404_owned",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-gone-owned",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			getFIPNotFound:    true,
			wantFIPAction:     "already_gone",
			wantStateAction:   "remove",
			wantCLIText:       []string{"already absent in the cloud", "remove the deployment from local state"},
			forbidCLIText:     []string{"release floating IP"},
			wantTargetedFIP:   "already absent in the cloud",
			forbidTargetedFIP: "will be released",
			wantFIPDeletes:    0,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "conflict_fip_attached_to_other_vm",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-conflict",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + otherVMID + `"}`),
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "legacy_foreign_ip_without_fip_id",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-legacy",
				VMIP:         fipIP,
				FloatingIPID: "",
			},
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "corp-static-fip",
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			}},
			wantFIPAction:     "keep",
			wantStateAction:   "remove",
			wantCLIText:       []string{"keep floating IP", "remove the deployment from local state"},
			forbidCLIText:     []string{"release floating IP"},
			wantTargetedFIP:   "will be kept",
			forbidTargetedFIP: "will be released",
			wantFIPDeletes:    0,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "owned_valid_fip_released",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-owned",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			}},
			wantFIPAction:     "release",
			wantStateAction:   "remove",
			wantCLIText:       []string{"release floating IP", "remove the deployment from local state"},
			forbidCLIText:     []string{"keep floating IP"},
			wantTargetedFIP:   "will be released",
			forbidTargetedFIP: "will be kept",
			wantFIPDeletes:    1,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "legacy_no_fip_id_no_ip_found_by_name",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "evo-legacy-empty",
				VMIP:         "",
				FloatingIPID: "",
			},
			vmFloatingIP: "",
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			}},
			wantFIPAction:     "release",
			wantStateAction:   "remove",
			wantCLIText:       []string{"release floating IP", fipID, fipIP, "remove the deployment from local state"},
			forbidCLIText:     []string{"keep floating IP"},
			wantTargetedFIP:   "will be released",
			forbidTargetedFIP: "will be kept",
			wantFIPDeletes:    1,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "explicit_foreign_owned_false_with_id_evo_name",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "evo-foreign-id",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: false,
			},
			markOwnedFalse: true,
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      provision.DefaultBootFIPName("evo-foreign-id"),
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			}},
			wantFIPAction:     "keep",
			wantStateAction:   "remove",
			wantCLIText:       []string{"keep floating IP", "remove the deployment from local state"},
			forbidCLIText:     []string{"release floating IP"},
			wantTargetedFIP:   "will be kept",
			forbidTargetedFIP: "will be released",
			wantFIPDeletes:    0,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "explicit_foreign_owned_false_no_id_evo_name",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "evo-foreign-noid",
				VMIP:            fipIP,
				FloatingIPID:    "",
				FloatingIPOwned: false,
			},
			markOwnedFalse: true,
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      provision.DefaultBootFIPName("evo-foreign-noid"),
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			}},
			wantFIPAction:     "keep",
			wantStateAction:   "remove",
			wantCLIText:       []string{"keep floating IP", "remove the deployment from local state"},
			forbidCLIText:     []string{"release floating IP"},
			wantTargetedFIP:   "will be kept",
			forbidTargetedFIP: "will be released",
			wantFIPDeletes:    0,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "explicit_foreign_owned_false_empty_id_and_ip_from_vm_card",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "evo-foreign-vmcard",
				VMIP:            "",
				FloatingIPID:    "",
				FloatingIPOwned: false,
			},
			markOwnedFalse:    true,
			vmFloatingIP:      fipIP,
			fips:              nil,
			wantFIPAction:     "keep",
			wantStateAction:   "remove",
			wantCLIText:       []string{"keep floating IP", fipIP, "remove the deployment from local state"},
			forbidCLIText:     []string{"release floating IP"},
			wantTargetedFIP:   "will be kept",
			forbidTargetedFIP: "will be released",
			wantFIPDeletes:    0,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "explicit_foreign_owned_false_empty_id_and_ip_from_bound_fip",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "evo-foreign-boundfip",
				VMIP:            "",
				FloatingIPID:    "",
				FloatingIPOwned: false,
			},
			markOwnedFalse: true,
			vmFloatingIP:   "",
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "corp-static-bound",
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			}},
			wantFIPAction:     "keep",
			wantStateAction:   "remove",
			wantCLIText:       []string{"keep floating IP", fipIP, "remove the deployment from local state"},
			forbidCLIText:     []string{"release floating IP"},
			wantTargetedFIP:   "will be kept",
			forbidTargetedFIP: "will be released",
			wantFIPDeletes:    0,
			wantExecStatus:    "destroyed",
			wantStateRetained: false,
		},
		{
			name: "d08_owned_fip_address_mismatch_unconfirmed_binding",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-d08",
				VMIP:            "127.0.0.2",
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			vmFloatingIP: "127.0.0.2",
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: "127.0.0.9",
				State:     "in_use",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "legacy_no_vmname_no_owned_fip_address_conflict",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "",
				VMIP:            "203.0.113.10",
				FloatingIPID:    fipID,
				FloatingIPOwned: false,
			},
			vmFloatingIP: "203.0.113.10",
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "",
				IPAddress: "203.0.113.99",
				State:     "available",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "explicit_foreign_owned_false_with_id_address_conflict",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "evo-foreign-conflict",
				VMIP:            "203.0.113.10",
				FloatingIPID:    fipID,
				FloatingIPOwned: false,
			},
			markOwnedFalse: true,
			vmFloatingIP:   "203.0.113.10",
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "corp-static-fip",
				IPAddress: "203.0.113.99",
				State:     "available",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
			wantFIPConflict:    true,
		},
		{
			name: "status_in_use_empty_state_unbound",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-status-in-use",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			vmFloatingIP: fipIP,
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "",
				Status:    "in_use",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
			wantFIPConflict:    true,
		},
		{
			name: "status_active_empty_state_unbound",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-status-active",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			vmFloatingIP: fipIP,
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "",
				Status:    "active",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
			wantFIPConflict:    true,
		},
		{
			name: "status_deleting_empty_state",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-status-deleting",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			vmFloatingIP: fipIP,
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "",
				Status:    "deleting",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "state_erasing",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-state-erasing",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			vmFloatingIP: fipIP,
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "ERASING",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "state_padded_deleting",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-state-padded-deleting",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			vmFloatingIP: fipIP,
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     " deleting ",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "vm_ip_only_no_local_fip_or_ip_empty_fip_list",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-vm-ip-only",
				VMIP:         "",
				FloatingIPID: "",
			},
			vmFloatingIP:       fipIP,
			fips:               nil,
			wantFIPAction:      "keep",
			wantStateAction:    "remove",
			wantCLIText:        []string{"keep floating IP", fipIP, "remove the deployment from local state"},
			forbidCLIText:      []string{"release floating IP", "keep the deployment in local state for retry"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "will be released",
			wantTargetedRetain: false,
			wantFIPDeletes:     0,
			wantExecStatus:     "destroyed",
			wantStateRetained:  false,
		},
		{
			name: "lost_fip_with_id_status_deleting",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-id-status-deleting",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-1",
				ProjectID:   pvProject,
				VMName:      "web-lost-id-status-deleting",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-1",
				IPAddress:   fipIP,
				State:       "",
				Status:      "deleting",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "lost_fip_with_id_state_erasing",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-id-state-erasing",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-2",
				ProjectID:   pvProject,
				VMName:      "web-lost-id-state-erasing",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-2",
				IPAddress:   fipIP,
				State:       "ERASING",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "lost_fip_with_id_state_padded_deleting",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-id-state-padded-deleting",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-3",
				ProjectID:   pvProject,
				VMName:      "web-lost-id-state-padded-deleting",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-3",
				IPAddress:   fipIP,
				State:       " deleting ",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "lost_fip_without_id_status_deleting",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-noid-status-deleting",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-4",
				ProjectID:   pvProject,
				VMName:      "web-lost-noid-status-deleting",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-4",
				IPAddress:   fipIP,
				State:       "",
				Status:      "deleting",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "lost_fip_without_id_state_erasing",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-noid-state-erasing",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-5",
				ProjectID:   pvProject,
				VMName:      "web-lost-noid-state-erasing",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-5",
				IPAddress:   fipIP,
				State:       "ERASING",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "lost_fip_without_id_state_padded_deleting",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-noid-state-padded-deleting",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-6",
				ProjectID:   pvProject,
				VMName:      "web-lost-noid-state-padded-deleting",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-6",
				IPAddress:   fipIP,
				State:       " deleting ",
			}},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "lost_fip_with_id_available_released",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-id-release",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-7",
				ProjectID:   pvProject,
				VMName:      "web-lost-id-release",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-7",
				IPAddress:   fipIP,
				State:       "available",
			}},
			wantFIPAction:      "release",
			wantStateAction:    "remove",
			wantCLIText:        []string{"release floating IP", "extra-lost-fip", "remove the deployment from local state"},
			forbidCLIText:      []string{"keep floating IP"},
			wantTargetedFIP:    "will be released",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: false,
			wantFIPDeletes:     1,
			wantExecStatus:     "destroyed",
			wantStateRetained:  false,
		},
		{
			name: "lost_fip_without_id_available_released",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-noid-release",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-8",
				ProjectID:   pvProject,
				VMName:      "web-lost-noid-release",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-8",
				IPAddress:   fipIP,
				State:       "available",
			}},
			wantFIPAction:      "release",
			wantStateAction:    "remove",
			wantCLIText:        []string{"release floating IP", "extra-lost-fip", "remove the deployment from local state"},
			forbidCLIText:      []string{"keep floating IP"},
			wantTargetedFIP:    "will be released",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: false,
			wantFIPDeletes:     1,
			wantExecStatus:     "destroyed",
			wantStateRetained:  false,
		},
		{
			name: "lost_fip_with_id_in_use_unbound_transitions_available_on_delete_vm",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-id-inuse-avail",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-9",
				ProjectID:   pvProject,
				VMName:      "web-lost-id-inuse-avail",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-9",
				IPAddress:   fipIP,
				State:       "in_use",
			}},
			onDeleteVM: func(c *parityDestroyCloud) {
				for _, f := range c.fips {
					if f != nil && f.ID == fipID {
						f.State = "available"
						f.Status = ""
					}
				}
			},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
		{
			name: "lost_fip_without_id_in_use_unbound_transitions_available_on_delete_vm",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-lost-noid-inuse-avail",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				Name:        "extra-lost-fip",
				Attempt:     "evo-fip-lost-10",
				ProjectID:   pvProject,
				VMName:      "web-lost-noid-inuse-avail",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-lost-fip",
				Description: "evo-fip-lost-10",
				IPAddress:   fipIP,
				State:       "in_use",
			}},
			onDeleteVM: func(c *parityDestroyCloud) {
				for _, f := range c.fips {
					if f != nil && f.ID == fipID {
						f.State = "available"
						f.Status = ""
					}
				}
			},
			wantFIPAction:      "keep",
			wantStateAction:    "keep",
			wantCLIText:        []string{"keep floating IP", "extra-lost-fip", "keep the deployment in local state for retry"},
			forbidCLIText:      []string{"release floating IP", "remove the deployment from local state"},
			wantTargetedFIP:    "will be kept",
			forbidTargetedFIP:  "none:",
			wantTargetedRetain: true,
			wantFIPDeletes:     0,
			wantExecStatus:     "partial",
			wantStateRetained:  true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := func(t *testing.T) (parityWorld, *parityDestroyCloud) {
				t.Helper()
				w := withParityWorld(t)
				vmIP := tc.vmFloatingIP
				if vmIP == "" && tc.rec.VMIP != "" {
					vmIP = tc.rec.VMIP
				}
				fipsCopy := make([]*provision.FloatingIP, 0, len(tc.fips))
				for _, f := range tc.fips {
					if f != nil {
						cp := *f
						fipsCopy = append(fipsCopy, &cp)
					}
				}
				cloud := &parityDestroyCloud{
					cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
						vm:   &provision.VM{ID: vmID, Name: tc.rec.VMName, Status: "active", FloatingIP: vmIP},
						fips: fipsCopy,
					},
					getFIPNotFound: tc.getFIPNotFound,
					returnVM:       tc.vmFloatingIP != "",
					onDeleteVM:     tc.onDeleteVM,
				}
				base := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := base(o)
					if err != nil {
						return nil, err
					}
					e.Cloud = cloud
					return e, nil
				}
				t.Cleanup(func() { toolEngine = base })

				rec := tc.rec
				if tc.markOwnedFalse {
					rec.MarkFloatingIPNotOwned()
				}
				rec.ProjectID = pvProject
				rec.Region = "az-1"
				rec.ZoneName = "ru.AZ-1"
				rec.Status = "running"
				rec.CreatedAt = time.Now().Add(-time.Minute)
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(rec)
				sf.LostFloatingIPs = append([]state.LostFloatingIP(nil), tc.lostFIPs...)
				if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
					t.Fatal(err)
				}
				return w, cloud
			}

			w, cloud := setup(t)
			beforePreview, err := os.ReadFile(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}

			// 1. CLI text --dry-run preview.
			code, out, errOut := runCLI(t, "", "destroy", "--dry-run")
			combined := out + errOut
			if code != 0 {
				t.Fatalf("CLI text preview exit=%d:\n%s", code, combined)
			}
			for _, want := range tc.wantCLIText {
				if !strings.Contains(combined, want) {
					t.Errorf("CLI text preview missing %q:\n%s", want, combined)
				}
			}
			for _, forbid := range tc.forbidCLIText {
				if strings.Contains(combined, forbid) {
					t.Errorf("CLI text preview must not contain %q:\n%s", forbid, combined)
				}
			}

			// 2. CLI JSON --dry-run preview (parsed resources[type=floating_ip] and resources[type=state_record]).
			code, out, errOut = runCLI(t, "", "destroy", "--dry-run", "--json")
			if code != 0 {
				t.Fatalf("CLI JSON preview exit=%d: %s %s", code, out, errOut)
			}
			cliRes := parseCLIJSONResources(t, out)
			if got := findResource(t, cliRes, "floating_ip"); got.Action != tc.wantFIPAction {
				t.Errorf("CLI JSON floating_ip resource = %+v, want action=%q", got, tc.wantFIPAction)
			}
			if got := findResource(t, cliRes, "state_record"); got.Action != tc.wantStateAction {
				t.Errorf("CLI JSON state_record resource = %+v, want action=%q", got, tc.wantStateAction)
			}

			// 3. Untargeted MCP destroy({}) preview.
			reg := newRegistry()
			tool, ok := reg.Lookup("destroy")
			if !ok {
				t.Fatal("destroy tool not found")
			}
			mcpFolderText, _ := tool.Handler(context.Background(), map[string]any{})
			mcpRes := parseMCPFolderResources(t, mcpFolderText)
			if got := findResource(t, mcpRes, "floating_ip"); got.Action != tc.wantFIPAction {
				t.Errorf("MCP folder floating_ip resource = %+v, want action=%q", got, tc.wantFIPAction)
			}
			if got := findResource(t, mcpRes, "state_record"); got.Action != tc.wantStateAction {
				t.Errorf("MCP folder state_record resource = %+v, want action=%q", got, tc.wantStateAction)
			}

			// 4. Targeted MCP destroy({vm_id}) preview.
			mcpTargetText, _ := tool.Handler(context.Background(), map[string]any{"vm_id": vmID})
			var mcpTarget map[string]any
			if err := json.Unmarshal([]byte(mcpTargetText), &mcpTarget); err != nil {
				t.Fatalf("decode MCP targeted preview: %v\n%s", err, mcpTargetText)
			}
			targetFIP, _ := mcpTarget["floating_ip"].(string)
			if !strings.Contains(targetFIP, tc.wantTargetedFIP) || strings.Contains(targetFIP, tc.forbidTargetedFIP) {
				t.Errorf("MCP targeted floating_ip = %q, want %q and forbid %q", targetFIP, tc.wantTargetedFIP, tc.forbidTargetedFIP)
			}
			msg, _ := mcpTarget["message"].(string)
			if tc.wantTargetedRetain {
				if !strings.Contains(msg, "kept for retry") {
					t.Errorf("MCP targeted message = %q, want mention that local record is kept for retry", msg)
				}
			} else if strings.Contains(msg, "kept for retry") {
				t.Errorf("MCP targeted message = %q, must not mention kept for retry", msg)
			}
			afterPreview, err := os.ReadFile(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if string(beforePreview) != string(afterPreview) {
				t.Fatalf("destroy previews mutated state.json:\nbefore: %s\nafter:  %s", beforePreview, afterPreview)
			}
			if cloud.vmDel != 0 || cloud.fipDel != 0 {
				t.Fatalf("destroy previews issued deletes: vmDel=%d fipDel=%d", cloud.vmDel, cloud.fipDel)
			}

			// 5. CLI --yes --json execution matches preview.
			code, out, errOut = runCLI(t, "", "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("CLI destroy --yes --json exit=%d: %s %s", code, out, errOut)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(out), &execOut); err != nil {
				t.Fatalf("decode CLI destroy --yes --json: %v\n%s", err, out)
			}
			if execOut["status"] != tc.wantExecStatus {
				t.Errorf("CLI destroy status = %v, want %q (out=%s)", execOut["status"], tc.wantExecStatus, out)
			}
			if cloud.vmDel != 1 || cloud.fipDel != tc.wantFIPDeletes {
				t.Errorf("CLI destroy deletes = (VM:%d, FIP:%d), want (1, %d)", cloud.vmDel, cloud.fipDel, tc.wantFIPDeletes)
			}
			sfAfter, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			hasActive := sfAfter.ActiveDeployment() != nil
			if hasActive != tc.wantStateRetained {
				t.Errorf("CLI destroy retained state = %t, want %t (deployments=%+v)", hasActive, tc.wantStateRetained, sfAfter.Deployments)
			}
			if len(tc.lostFIPs) > 0 {
				wantLostCount := 0
				if tc.wantStateRetained {
					wantLostCount = len(tc.lostFIPs)
				}
				if len(sfAfter.LostFloatingIPs) != wantLostCount {
					t.Errorf("CLI destroy LostFloatingIPs = %+v, want count %d", sfAfter.LostFloatingIPs, wantLostCount)
				}
			}
			if tc.wantFIPConflict {
				if active := sfAfter.ActiveDeployment(); active == nil || !active.FloatingIPConflict {
					t.Errorf("CLI destroy active record = %+v, want FloatingIPConflict=true", active)
				}
			}

			// 6. Targeted MCP confirmed=true execution matches preview.
			w2, cloud2 := setup(t)
			reg2 := newRegistry()
			tool2, _ := reg2.Lookup("destroy")
			execTargetText, execTargetErr := tool2.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if execTargetErr {
				t.Fatalf("MCP targeted destroy confirmed failed: %s", execTargetText)
			}
			if cloud2.vmDel != 1 || cloud2.fipDel != tc.wantFIPDeletes {
				t.Errorf("MCP targeted destroy deletes = (VM:%d, FIP:%d), want (1, %d)", cloud2.vmDel, cloud2.fipDel, tc.wantFIPDeletes)
			}
			sfAfter2, err := state.Read(state.DefaultPath(w2.dir))
			if err != nil {
				t.Fatal(err)
			}
			hasActive2 := sfAfter2.ActiveDeployment() != nil
			if hasActive2 != tc.wantStateRetained {
				t.Errorf("MCP targeted destroy retained state = %t, want %t (deployments=%+v)", hasActive2, tc.wantStateRetained, sfAfter2.Deployments)
			}
			if len(tc.lostFIPs) > 0 {
				wantLostCount := 0
				if tc.wantStateRetained {
					wantLostCount = len(tc.lostFIPs)
				}
				if len(sfAfter2.LostFloatingIPs) != wantLostCount {
					t.Errorf("MCP targeted destroy LostFloatingIPs = %+v, want count %d", sfAfter2.LostFloatingIPs, wantLostCount)
				}
			}
			var mcpExec map[string]any
			if err := json.Unmarshal([]byte(execTargetText), &mcpExec); err != nil {
				t.Fatalf("decode MCP targeted destroy JSON: %v\n%s", err, execTargetText)
			}
			if tc.wantExecStatus == "partial" {
				if mcpExec["status"] != "partial" || mcpExec["cleanup_pending"] != true {
					t.Errorf("MCP targeted destroy = %s, want status=partial cleanup_pending=true", execTargetText)
				}
			} else if tc.wantExecStatus == "destroyed" {
				if mcpExec["status"] != "ok" {
					t.Errorf("MCP targeted destroy status = %v, want ok (out=%s)", mcpExec["status"], execTargetText)
				}
			}
			if tc.wantFIPConflict {
				if active2 := sfAfter2.ActiveDeployment(); active2 == nil || !active2.FloatingIPConflict {
					t.Errorf("MCP targeted destroy active record = %+v, want FloatingIPConflict=true", active2)
				}
			}
		})
	}
}

// Confirmed JSON preview emitted to stderr by 'evo destroy --yes --json' must
// carry the exact same preview.details.resources as 'evo destroy --dry-run --json'
// for both primary owned floating IPs (floating_ip: release) and deleting extra
// lost floating IPs (floating_ip: keep, state_record: keep).
func TestDestroyCLI_YesJSONConfirmedPreviewMatchesDryRun(t *testing.T) {
	const (
		vmID  = "22222222-2222-4222-8222-222222229c51"
		fipID = "33333333-3333-4333-8333-333333339d51"
		fipIP = "203.0.113.151"
	)
	for _, tc := range []struct {
		name            string
		rec             state.DeploymentRecord
		lostFIPs        []state.LostFloatingIP
		fips            []*provision.FloatingIP
		wantFIPAction   string
		wantStateAction string
		wantExecStatus  string
		wantFIPDeletes  int
	}{
		{
			name: "primary_owned_fip_release",
			rec: state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-confirm-owned",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
			},
			fips: []*provision.FloatingIP{{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			}},
			wantFIPAction:   "release",
			wantStateAction: "remove",
			wantExecStatus:  "destroyed",
			wantFIPDeletes:  1,
		},
		{
			name: "deleting_lost_fip_keep",
			rec: state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "web-confirm-deleting-lost",
				VMIP:         "",
				FloatingIPID: "",
			},
			lostFIPs: []state.LostFloatingIP{{
				ID:          fipID,
				Name:        "extra-deleting-fip",
				Attempt:     "evo-fip-confirm-del-1",
				ProjectID:   pvProject,
				VMName:      "web-confirm-deleting-lost",
				VMID:        vmID,
				RequestedAt: time.Now().Add(-time.Minute),
			}},
			fips: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        "extra-deleting-fip",
				Description: "evo-fip-confirm-del-1",
				IPAddress:   fipIP,
				Status:      "deleting",
			}},
			wantFIPAction:   "keep",
			wantStateAction: "keep",
			wantExecStatus:  "partial",
			wantFIPDeletes:  0,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			cloud := &parityDestroyCloud{
				cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
					vm:   &provision.VM{ID: vmID, Name: tc.rec.VMName, Status: "active", FloatingIP: tc.rec.VMIP},
					fips: tc.fips,
				},
			}
			base := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := base(o)
				if err != nil {
					return nil, err
				}
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			rec := tc.rec
			rec.ProjectID = pvProject
			rec.Region = "az-1"
			rec.ZoneName = "ru.AZ-1"
			rec.Status = "running"
			rec.CreatedAt = time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(rec)
			sf.LostFloatingIPs = append([]state.LostFloatingIP(nil), tc.lostFIPs...)
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			code, dryOut, dryErr := runCLI(t, "", "destroy", "--dry-run", "--json")
			if code != 0 {
				t.Fatalf("destroy --dry-run --json exit=%d: %s %s", code, dryOut, dryErr)
			}
			dryRes := parseCLIJSONResources(t, dryOut)

			code, yesOut, yesErr := runCLI(t, "", "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("destroy --yes --json exit=%d: %s %s", code, yesOut, yesErr)
			}
			var confirmEnv struct {
				Status  string `json:"status"`
				Preview struct {
					Details struct {
						Resources []previewResource `json:"resources"`
					} `json:"details"`
				} `json:"preview"`
			}
			if err := json.NewDecoder(strings.NewReader(yesErr)).Decode(&confirmEnv); err != nil {
				t.Fatalf("decode stderr confirmed envelope: %v\nstderr=%s", err, yesErr)
			}
			if confirmEnv.Status != "confirmed" {
				t.Fatalf("stderr envelope status = %q, want confirmed (%s)", confirmEnv.Status, yesErr)
			}
			yesRes := confirmEnv.Preview.Details.Resources
			if len(yesRes) != len(dryRes) {
				t.Fatalf("confirmed preview resources = %+v, dry-run resources = %+v", yesRes, dryRes)
			}
			for i := range dryRes {
				if yesRes[i] != dryRes[i] {
					t.Errorf("resource[%d] mismatch:\nconfirmed: %+v\ndry-run:   %+v", i, yesRes[i], dryRes[i])
				}
			}
			if got := findResource(t, yesRes, "floating_ip"); got.Action != tc.wantFIPAction {
				t.Errorf("confirmed floating_ip action = %q, want %q (%+v)", got.Action, tc.wantFIPAction, got)
			}
			if got := findResource(t, yesRes, "state_record"); got.Action != tc.wantStateAction {
				t.Errorf("confirmed state_record action = %q, want %q (%+v)", got.Action, tc.wantStateAction, got)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(yesOut), &execOut); err != nil {
				t.Fatalf("decode stdout result: %v\n%s", err, yesOut)
			}
			if execOut["status"] != tc.wantExecStatus {
				t.Errorf("exec status = %v, want %q (%s)", execOut["status"], tc.wantExecStatus, yesOut)
			}
			if cloud.fipDel != tc.wantFIPDeletes {
				t.Errorf("fipDel = %d, want %d", cloud.fipDel, tc.wantFIPDeletes)
			}
		})
	}
}

type sequentialDestroyCloud struct {
	*parityDestroyCloud
	onDeleteVM  func()
	listOmitIPs bool
}

func (c *sequentialDestroyCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	if c.vmDel > 0 {
		return nil, nil
	}
	vms, err := c.parityDestroyCloud.ListVMsInProject(ctx, projectID)
	if err != nil || !c.listOmitIPs {
		return vms, err
	}
	out := make([]*provision.VM, 0, len(vms))
	for _, v := range vms {
		if v == nil {
			continue
		}
		cp := *v
		cp.FloatingIP = ""
		cp.PublicIP = ""
		out = append(out, &cp)
	}
	return out, nil
}

func (c *sequentialDestroyCloud) DeleteVMInProject(ctx context.Context, id, projectID string) error {
	if c.vmDel > 0 {
		return clerrors.New(clerrors.CodeVMNotFound, "gone", "")
	}
	err := c.parityDestroyCloud.DeleteVMInProject(ctx, id, projectID)
	if err == nil && c.onDeleteVM != nil {
		c.onDeleteVM()
	}
	return err
}

// Two sequential destroy runs (CLI and targeted MCP) in the same world when
// local state has empty VMIP, the live VM carries an IP, and the recorded FIP
// card reports a different IP without confirmed VM binding must both return
// partial, retain the record, and issue 0 FIP DELETEs across both runs.
func TestDestroy_EmptyRecordedVMIP_SequentialDestroyPreservesConflict(t *testing.T) {
	const (
		vmID  = "22222222-2222-4222-8222-222222229e01"
		fipID = "33333333-3333-4333-8333-333333339f01"
	)

	setup := func(t *testing.T) (parityWorld, *sequentialDestroyCloud) {
		t.Helper()
		w := withParityWorld(t)
		cloud := &sequentialDestroyCloud{
			parityDestroyCloud: &parityDestroyCloud{
				cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
					vm: &provision.VM{ID: vmID, Name: "web-seq", Status: "active", FloatingIP: "203.0.113.10"},
					fips: []*provision.FloatingIP{{
						ID:        fipID,
						Name:      "fip-" + vmID,
						IPAddress: "203.0.113.99",
						State:     "available",
					}},
				},
				returnVM: true,
			},
		}
		base := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := base(o)
			if err != nil {
				return nil, err
			}
			e.Cloud = cloud
			return e, nil
		}
		t.Cleanup(func() { toolEngine = base })

		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              vmID,
			VMID:            vmID,
			VMName:          "web-seq",
			VMIP:            "",
			FloatingIPID:    fipID,
			FloatingIPOwned: true,
			ProjectID:       pvProject,
			Region:          "az-1",
			ZoneName:        "ru.AZ-1",
			Status:          "running",
			CreatedAt:       time.Now().Add(-time.Minute),
		})
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
		return w, cloud
	}

	t.Run("cli_two_sequential_runs", func(t *testing.T) {
		w, cloud := setup(t)
		for run := 1; run <= 2; run++ {
			code, out, errOut := runCLI(t, "", "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("run %d: CLI destroy --yes --json exit=%d: %s %s", run, code, out, errOut)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(out), &execOut); err != nil {
				t.Fatalf("run %d: decode CLI destroy JSON: %v\n%s", run, err, out)
			}
			if execOut["status"] != "partial" {
				t.Fatalf("run %d: CLI destroy status = %v, want partial (out=%s)", run, execOut["status"], out)
			}
			if run == 2 {
				warn, _ := execOut["floating_ip_warning"].(string)
				if !strings.Contains(warn, "Conflicting evidence") || strings.Contains(warn, "bound to another VM") {
					t.Fatalf("run %d: floating_ip_warning = %q, want neutral conflict explanation without claiming another VM binding", run, warn)
				}
			}
			if cloud.fipDel != 0 {
				t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			active := sf.ActiveDeployment()
			if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict {
				t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true", run, active, fipID)
			}
		}
		if cloud.vmDel != 1 || cloud.fipDel != 0 {
			t.Fatalf("after 2 CLI runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
		}
	})

	t.Run("mcp_two_sequential_runs", func(t *testing.T) {
		w, cloud := setup(t)
		reg := newRegistry()
		tool, ok := reg.Lookup("destroy")
		if !ok {
			t.Fatal("destroy tool not found")
		}
		for run := 1; run <= 2; run++ {
			raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if isErr {
				t.Fatalf("run %d: MCP targeted destroy returned error: %s", run, raw)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(raw), &ans); err != nil {
				t.Fatalf("run %d: decode MCP destroy JSON: %v\n%s", run, err, raw)
			}
			if ans["status"] != "partial" {
				t.Fatalf("run %d: MCP destroy status = %v, want partial (out=%s)", run, ans["status"], raw)
			}
			if ans["cleanup_pending"] != true {
				t.Fatalf("run %d: MCP destroy cleanup_pending = %v, want true (out=%s)", run, ans["cleanup_pending"], raw)
			}
			if run == 2 {
				warn, _ := ans["warning"].(string)
				if !strings.Contains(warn, "Conflicting evidence") || strings.Contains(warn, "bound to another VM") {
					t.Fatalf("run %d: MCP warning = %q, want neutral conflict explanation without claiming another VM binding", run, warn)
				}
			}
			if cloud.fipDel != 0 {
				t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			active := sf.ActiveDeployment()
			if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict {
				t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true", run, active, fipID)
			}
		}
		if cloud.vmDel != 1 || cloud.fipDel != 0 {
			t.Fatalf("after 2 MCP runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
		}
	})
}

// When a record explicitly marks floating_ip_owned=false with a recorded
// FloatingIPID and VMIP, but the cloud card is available with a different
// address and no confirmed VM binding, sequential CLI and targeted MCP destroy
// runs must both report partial, preserve FloatingIPConflict=true and the
// explicit foreign marker, issue 0 FIP DELETEs, and emit a neutral retry
// conflict warning without falsely claiming another VM binding.
func TestDestroy_ExplicitForeignFIPAddressConflict_SequentialRuns(t *testing.T) {
	const (
		vmID  = "22222222-2222-4222-8222-222222229e11"
		fipID = "33333333-3333-4333-8333-333333339f11"
	)

	setup := func(t *testing.T) (parityWorld, *sequentialDestroyCloud) {
		t.Helper()
		w := withParityWorld(t)
		cloud := &sequentialDestroyCloud{
			parityDestroyCloud: &parityDestroyCloud{
				cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
					vm: &provision.VM{ID: vmID, Name: "web-foreign-conflict", Status: "active", FloatingIP: "203.0.113.10"},
					fips: []*provision.FloatingIP{{
						ID:        fipID,
						Name:      "corp-static-fip",
						IPAddress: "203.0.113.99",
						State:     "available",
					}},
				},
				returnVM: true,
			},
		}
		base := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := base(o)
			if err != nil {
				return nil, err
			}
			e.Cloud = cloud
			return e, nil
		}
		t.Cleanup(func() { toolEngine = base })

		rec := state.DeploymentRecord{
			ID:           vmID,
			VMID:         vmID,
			VMName:       "web-foreign-conflict",
			VMIP:         "203.0.113.10",
			FloatingIPID: fipID,
			ProjectID:    pvProject,
			Region:       "az-1",
			ZoneName:     "ru.AZ-1",
			Status:       "running",
			CreatedAt:    time.Now().Add(-time.Minute),
		}
		rec.MarkFloatingIPNotOwned()
		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(rec)
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
		return w, cloud
	}

	t.Run("cli_two_sequential_runs", func(t *testing.T) {
		w, cloud := setup(t)
		for run := 1; run <= 2; run++ {
			code, out, errOut := runCLI(t, "", "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("run %d: CLI destroy --yes --json exit=%d: %s %s", run, code, out, errOut)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(out), &execOut); err != nil {
				t.Fatalf("run %d: decode CLI destroy JSON: %v\n%s", run, err, out)
			}
			if execOut["status"] != "partial" {
				t.Fatalf("run %d: CLI destroy status = %v, want partial (out=%s)", run, execOut["status"], out)
			}
			warn, _ := execOut["floating_ip_warning"].(string)
			if warn == "" || strings.Contains(warn, "bound to another VM") {
				t.Fatalf("run %d: floating_ip_warning = %q, want non-empty warning without false VM-binding claim", run, warn)
			}
			if run == 1 && (!strings.Contains(warn, "203.0.113.99") || !strings.Contains(warn, "203.0.113.10")) {
				t.Fatalf("run 1: floating_ip_warning = %q, want mismatched addresses", warn)
			}
			if run == 2 && (!strings.Contains(warn, "Conflicting evidence") || !strings.Contains(warn, "Automatic release is blocked")) {
				t.Fatalf("run 2: floating_ip_warning = %q, want neutral conflict explanation", warn)
			}
			if cloud.fipDel != 0 {
				t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			active := sf.ActiveDeployment()
			if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict || !active.ExplicitForeignFloatingIP() {
				t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true ExplicitForeignFloatingIP=true", run, active, fipID)
			}
		}
		if cloud.vmDel != 1 || cloud.fipDel != 0 {
			t.Fatalf("after 2 CLI runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
		}
	})

	t.Run("mcp_two_sequential_runs", func(t *testing.T) {
		w, cloud := setup(t)
		reg := newRegistry()
		tool, ok := reg.Lookup("destroy")
		if !ok {
			t.Fatal("destroy tool not found")
		}
		for run := 1; run <= 2; run++ {
			raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if isErr {
				t.Fatalf("run %d: MCP targeted destroy returned error: %s", run, raw)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(raw), &ans); err != nil {
				t.Fatalf("run %d: decode MCP destroy JSON: %v\n%s", run, err, raw)
			}
			if ans["status"] != "partial" || ans["cleanup_pending"] != true {
				t.Fatalf("run %d: MCP destroy answer = %s, want status=partial cleanup_pending=true", run, raw)
			}
			warn, _ := ans["warning"].(string)
			if warn == "" || strings.Contains(warn, "bound to another VM") {
				t.Fatalf("run %d: MCP warning = %q, want non-empty warning without false VM-binding claim", run, warn)
			}
			if run == 2 && !strings.Contains(warn, "Conflicting evidence") {
				t.Fatalf("run 2: MCP warning = %q, want neutral conflict explanation", warn)
			}
			if cloud.fipDel != 0 {
				t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			active := sf.ActiveDeployment()
			if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict || !active.ExplicitForeignFloatingIP() {
				t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true ExplicitForeignFloatingIP=true", run, active, fipID)
			}
		}
		if cloud.vmDel != 1 || cloud.fipDel != 0 {
			t.Fatalf("after 2 MCP runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
		}
	})
}

// Unbound floating IP cards with empty State and Status="in_use" or "active"
// must block automatic DELETE FIP across both 1st and 2nd CLI and MCP runs,
// persisting FloatingIPConflict=true and returning status=partial.
func TestDestroy_StatusInUseAndActiveEmptyState_TwoRunsZeroDeletes(t *testing.T) {
	for _, status := range []string{"in_use", "active"} {
		t.Run("status_"+status, func(t *testing.T) {
			const (
				vmID  = "22222222-2222-4222-8222-222222229f51"
				fipID = "33333333-3333-4333-8333-333333339f51"
			)
			setup := func(t *testing.T) (parityWorld, *sequentialDestroyCloud) {
				t.Helper()
				w := withParityWorld(t)
				cloud := &sequentialDestroyCloud{
					parityDestroyCloud: &parityDestroyCloud{
						cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
							vm: &provision.VM{ID: vmID, Name: "web-status-" + status, Status: "active", FloatingIP: "203.0.113.10"},
							fips: []*provision.FloatingIP{{
								ID:        fipID,
								Name:      "fip-" + vmID,
								IPAddress: "203.0.113.10",
								State:     "",
								Status:    status,
							}},
						},
						returnVM: true,
					},
				}
				base := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := base(o)
					if err != nil {
						return nil, err
					}
					e.Cloud = cloud
					return e, nil
				}
				t.Cleanup(func() { toolEngine = base })

				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:              vmID,
					VMID:            vmID,
					VMName:          "web-status-" + status,
					VMIP:            "203.0.113.10",
					FloatingIPID:    fipID,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					Region:          "az-1",
					ZoneName:        "ru.AZ-1",
					Status:          "running",
					CreatedAt:       time.Now().Add(-time.Minute),
				})
				if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
					t.Fatal(err)
				}
				return w, cloud
			}

			runDestroyPollCase(t, "cli_two_runs", func(t *testing.T) {
				w, cloud := setup(t)
				for run := 1; run <= 2; run++ {
					code, out, errOut := runDestroyCLI(t, "destroy", "--yes", "--json")
					if code != 0 {
						t.Fatalf("run %d: CLI destroy exit=%d: %s %s", run, code, out, errOut)
					}
					var execOut map[string]any
					if err := json.Unmarshal([]byte(out), &execOut); err != nil {
						t.Fatalf("run %d: decode CLI destroy JSON: %v\n%s", run, err, out)
					}
					if execOut["status"] != "partial" {
						t.Fatalf("run %d: CLI destroy status = %v, want partial (out=%s)", run, execOut["status"], out)
					}
					if cloud.fipDel != 0 {
						t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
					}
					sf, err := state.Read(state.DefaultPath(w.dir))
					if err != nil {
						t.Fatal(err)
					}
					if active := sf.ActiveDeployment(); active == nil || !active.FloatingIPConflict {
						t.Fatalf("run %d: active record = %+v, want FloatingIPConflict=true", run, active)
					}
				}
			})

			runDestroyPollCase(t, "mcp_two_runs", func(t *testing.T) {
				w, cloud := setup(t)
				reg := newRegistry()
				tool, _ := reg.Lookup("destroy")
				for run := 1; run <= 2; run++ {
					raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if isErr {
						t.Fatalf("run %d: MCP targeted destroy returned error: %s", run, raw)
					}
					var ans map[string]any
					if err := json.Unmarshal([]byte(raw), &ans); err != nil {
						t.Fatalf("run %d: decode MCP destroy JSON: %v\n%s", run, err, raw)
					}
					if ans["status"] != "partial" {
						t.Fatalf("run %d: MCP destroy status = %v, want partial (out=%s)", run, ans["status"], raw)
					}
					if cloud.fipDel != 0 {
						t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
					}
					sf, err := state.Read(state.DefaultPath(w.dir))
					if err != nil {
						t.Fatal(err)
					}
					if active := sf.ActiveDeployment(); active == nil || !active.FloatingIPConflict {
						t.Fatalf("run %d: active record = %+v, want FloatingIPConflict=true", run, active)
					}
				}
			})

			// If DELETE VM transitions the previously unbound in_use/active FIP
			// card to available, FloatingIPConflict=true must already have been
			// persisted before DELETE VM so both runs stay partial with 0 DELETE FIP.
			runDestroyPollCase(t, "cli_two_runs_transitions_to_available_on_delete_vm", func(t *testing.T) {
				w, cloud := setup(t)
				cloud.onDeleteVM = func() {
					cloud.fips[0].State = "available"
					cloud.fips[0].Status = "available"
				}
				for run := 1; run <= 2; run++ {
					code, out, errOut := runDestroyCLI(t, "destroy", "--yes", "--json")
					if code != 0 {
						t.Fatalf("run %d: CLI destroy exit=%d: %s %s", run, code, out, errOut)
					}
					var execOut map[string]any
					if err := json.Unmarshal([]byte(out), &execOut); err != nil {
						t.Fatalf("run %d: decode CLI destroy JSON: %v\n%s", run, err, out)
					}
					if execOut["status"] != "partial" {
						t.Fatalf("run %d: CLI destroy status = %v, want partial (out=%s)", run, execOut["status"], out)
					}
					if cloud.fipDel != 0 {
						t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
					}
					sf, err := state.Read(state.DefaultPath(w.dir))
					if err != nil {
						t.Fatal(err)
					}
					if active := sf.ActiveDeployment(); active == nil || !active.FloatingIPConflict {
						t.Fatalf("run %d: active record = %+v, want FloatingIPConflict=true", run, active)
					}
				}
				if cloud.vmDel != 1 || cloud.fipDel != 0 {
					t.Fatalf("after 2 CLI runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
				}
			})

			runDestroyPollCase(t, "mcp_two_runs_transitions_to_available_on_delete_vm", func(t *testing.T) {
				w, cloud := setup(t)
				cloud.onDeleteVM = func() {
					cloud.fips[0].State = "available"
					cloud.fips[0].Status = "available"
				}
				reg := newRegistry()
				tool, _ := reg.Lookup("destroy")
				for run := 1; run <= 2; run++ {
					raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
					if isErr {
						t.Fatalf("run %d: MCP targeted destroy returned error: %s", run, raw)
					}
					var ans map[string]any
					if err := json.Unmarshal([]byte(raw), &ans); err != nil {
						t.Fatalf("run %d: decode MCP destroy JSON: %v\n%s", run, err, raw)
					}
					if ans["status"] != "partial" || ans["cleanup_pending"] != true {
						t.Fatalf("run %d: MCP destroy answer = %s, want status=partial cleanup_pending=true", run, raw)
					}
					if cloud.fipDel != 0 {
						t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
					}
					sf, err := state.Read(state.DefaultPath(w.dir))
					if err != nil {
						t.Fatal(err)
					}
					if active := sf.ActiveDeployment(); active == nil || !active.FloatingIPConflict {
						t.Fatalf("run %d: active record = %+v, want FloatingIPConflict=true", run, active)
					}
				}
				if cloud.vmDel != 1 || cloud.fipDel != 0 {
					t.Fatalf("after 2 MCP runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
				}
			})
		})
	}

	// Re-checking the fresh FIP card after DELETE VM (attempt 0) must catch
	// transitions that occurred during VM deletion (bound to target VM ->
	// in_use bound to another VM, or bound to target VM -> deleting) without
	// reusing the pre-delete card as authorization to DELETE FIP, while still
	// releasing the VM's own address when it detaches cleanly.
	const (
		transVMID      = "22222222-2222-4222-8222-222222229f61"
		transOtherVMID = "22222222-2222-4222-8222-222222229f62"
		transFIPID     = "33333333-3333-4333-8333-333333339f61"
	)
	setupBoundTransition := func(t *testing.T, onDeleteVM func(c *sequentialDestroyCloud)) (parityWorld, *sequentialDestroyCloud) {
		t.Helper()
		w := withParityWorld(t)
		cloud := &sequentialDestroyCloud{
			parityDestroyCloud: &parityDestroyCloud{
				cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
					vm: &provision.VM{ID: transVMID, Name: "web-transition", Status: "active", FloatingIP: "203.0.113.10"},
					fips: []*provision.FloatingIP{{
						ID:        transFIPID,
						Name:      "fip-" + transVMID,
						IPAddress: "203.0.113.10",
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + transVMID + `"}`),
					}},
				},
				returnVM: true,
			},
		}
		if onDeleteVM != nil {
			cloud.onDeleteVM = func() { onDeleteVM(cloud) }
		}
		base := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := base(o)
			if err != nil {
				return nil, err
			}
			e.Cloud = cloud
			return e, nil
		}
		t.Cleanup(func() { toolEngine = base })

		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              transVMID,
			VMID:            transVMID,
			VMName:          "web-transition",
			VMIP:            "203.0.113.10",
			FloatingIPID:    transFIPID,
			FloatingIPOwned: true,
			ProjectID:       pvProject,
			Region:          "az-1",
			ZoneName:        "ru.AZ-1",
			Status:          "running",
			CreatedAt:       time.Now().Add(-time.Minute),
		})
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
		return w, cloud
	}

	t.Run("bound_to_target_transitions_to_other_vm_on_delete_vm", func(t *testing.T) {
		mutateToOther := func(c *sequentialDestroyCloud) {
			c.fips[0].State = "in_use"
			c.fips[0].Status = "in_use"
			c.fips[0].VM = json.RawMessage(`{"id":"` + transOtherVMID + `"}`)
		}
		runDestroyPollCase(t, "cli", func(t *testing.T) {
			w, cloud := setupBoundTransition(t, mutateToOther)
			for run := 1; run <= 2; run++ {
				if run == 2 {
					// Even if the address later becomes available, the persisted conflict blocks retry DELETE.
					cloud.fips[0].State = "available"
					cloud.fips[0].Status = "available"
					cloud.fips[0].VM = nil
				}
				code, out, errOut := runDestroyCLI(t, "destroy", "--yes", "--json")
				if code != 0 {
					t.Fatalf("run %d: CLI destroy exit=%d: %s %s", run, code, out, errOut)
				}
				var execOut map[string]any
				if err := json.Unmarshal([]byte(out), &execOut); err != nil {
					t.Fatalf("run %d: decode CLI destroy JSON: %v\n%s", run, err, out)
				}
				if execOut["status"] != "partial" || execOut["cleanup_pending"] != true {
					t.Fatalf("run %d: CLI destroy = %s, want status=partial cleanup_pending=true", run, out)
				}
				if cloud.fipDel != 0 {
					t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
				}
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if active := sf.ActiveDeployment(); active == nil || !active.FloatingIPConflict {
					t.Fatalf("run %d: active record = %+v, want FloatingIPConflict=true", run, active)
				}
			}
			if cloud.vmDel != 1 || cloud.fipDel != 0 {
				t.Fatalf("after 2 CLI runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
			}
		})
		runDestroyPollCase(t, "mcp", func(t *testing.T) {
			w, cloud := setupBoundTransition(t, mutateToOther)
			reg := newRegistry()
			tool, _ := reg.Lookup("destroy")
			for run := 1; run <= 2; run++ {
				if run == 2 {
					cloud.fips[0].State = "available"
					cloud.fips[0].Status = "available"
					cloud.fips[0].VM = nil
				}
				raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": transVMID, "confirmed": true})
				if isErr {
					t.Fatalf("run %d: MCP targeted destroy returned error: %s", run, raw)
				}
				var ans map[string]any
				if err := json.Unmarshal([]byte(raw), &ans); err != nil {
					t.Fatalf("run %d: decode MCP destroy JSON: %v\n%s", run, err, raw)
				}
				if ans["status"] != "partial" || ans["cleanup_pending"] != true {
					t.Fatalf("run %d: MCP destroy = %s, want status=partial cleanup_pending=true", run, raw)
				}
				if cloud.fipDel != 0 {
					t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
				}
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if active := sf.ActiveDeployment(); active == nil || !active.FloatingIPConflict {
					t.Fatalf("run %d: active record = %+v, want FloatingIPConflict=true", run, active)
				}
			}
			if cloud.vmDel != 1 || cloud.fipDel != 0 {
				t.Fatalf("after 2 MCP runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
			}
		})
	})

	t.Run("bound_to_target_transitions_to_deleting_on_delete_vm", func(t *testing.T) {
		mutateToDeleting := func(c *sequentialDestroyCloud) {
			c.fips[0].State = "deleting"
			c.fips[0].Status = "deleting"
			c.fips[0].VM = nil
		}
		runDestroyPollCase(t, "cli", func(t *testing.T) {
			w, cloud := setupBoundTransition(t, mutateToDeleting)
			code, out, errOut := runDestroyCLI(t, "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("CLI destroy exit=%d: %s %s", code, out, errOut)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(out), &execOut); err != nil {
				t.Fatalf("decode CLI destroy JSON: %v\n%s", err, out)
			}
			if execOut["status"] != "partial" || execOut["cleanup_pending"] != true {
				t.Fatalf("CLI destroy = %s, want status=partial cleanup_pending=true", out)
			}
			if cloud.vmDel != 1 || cloud.fipDel != 0 {
				t.Fatalf("deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if active := sf.ActiveDeployment(); active == nil || active.FloatingIPID != transFIPID {
				t.Fatalf("active record = %+v, want preserved FloatingIPID=%q", active, transFIPID)
			}
		})
		runDestroyPollCase(t, "mcp", func(t *testing.T) {
			w, cloud := setupBoundTransition(t, mutateToDeleting)
			reg := newRegistry()
			tool, _ := reg.Lookup("destroy")
			raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": transVMID, "confirmed": true})
			if isErr {
				t.Fatalf("MCP targeted destroy returned error: %s", raw)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(raw), &ans); err != nil {
				t.Fatalf("decode MCP destroy JSON: %v\n%s", err, raw)
			}
			if ans["status"] != "partial" || ans["cleanup_pending"] != true {
				t.Fatalf("MCP destroy = %s, want status=partial cleanup_pending=true", raw)
			}
			if cloud.vmDel != 1 || cloud.fipDel != 0 {
				t.Fatalf("deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if active := sf.ActiveDeployment(); active == nil || active.FloatingIPID != transFIPID {
				t.Fatalf("active record = %+v, want preserved FloatingIPID=%q", active, transFIPID)
			}
		})
	})

	t.Run("bound_to_target_transitions_to_available_releases_own_fip", func(t *testing.T) {
		mutateToAvailable := func(c *sequentialDestroyCloud) {
			c.fips[0].State = "available"
			c.fips[0].Status = "available"
			c.fips[0].VM = nil
		}
		runDestroyPollCase(t, "cli", func(t *testing.T) {
			w, cloud := setupBoundTransition(t, mutateToAvailable)
			code, out, errOut := runDestroyCLI(t, "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("CLI destroy exit=%d: %s %s", code, out, errOut)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(out), &execOut); err != nil {
				t.Fatalf("decode CLI destroy JSON: %v\n%s", err, out)
			}
			if execOut["status"] != "destroyed" {
				t.Fatalf("CLI destroy status = %v, want destroyed (out=%s)", execOut["status"], out)
			}
			if cloud.vmDel != 1 || cloud.fipDel != 1 {
				t.Fatalf("deletes = (VM:%d, FIP:%d), want (1, 1)", cloud.vmDel, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if active := sf.ActiveDeployment(); active != nil {
				t.Fatalf("active record = %+v, want retired", active)
			}
		})
		runDestroyPollCase(t, "mcp", func(t *testing.T) {
			w, cloud := setupBoundTransition(t, mutateToAvailable)
			reg := newRegistry()
			tool, _ := reg.Lookup("destroy")
			raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": transVMID, "confirmed": true})
			if isErr {
				t.Fatalf("MCP targeted destroy returned error: %s", raw)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(raw), &ans); err != nil {
				t.Fatalf("decode MCP destroy JSON: %v\n%s", err, raw)
			}
			if ans["status"] != "ok" {
				t.Fatalf("MCP destroy status = %v, want ok (out=%s)", ans["status"], raw)
			}
			if cloud.vmDel != 1 || cloud.fipDel != 1 {
				t.Fatalf("deletes = (VM:%d, FIP:%d), want (1, 1)", cloud.vmDel, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if active := sf.ActiveDeployment(); active != nil {
				t.Fatalf("active record = %+v, want retired", active)
			}
		})
	})
}

// Even when CreatedAt is zero and VMIP is empty, destroy preview (all 4
// surfaces) and sequential CLI/MCP execution must fetch the live VM IP before
// DELETE VM, detect the mismatch against an available FIP card (203.0.113.77
// vs live 203.0.113.10), keep the record with FloatingIPConflict=true, return
// partial, and issue 0 DELETE FIP across both runs.
func TestDestroy_ZeroCreatedAtEmptyVMIP_AllPreviewsAndSequentialConflict(t *testing.T) {
	const (
		vmID  = "22222222-2222-4222-8222-222222229e77"
		fipID = "33333333-3333-4333-8333-333333339f77"
	)

	setup := func(t *testing.T) (parityWorld, *sequentialDestroyCloud) {
		t.Helper()
		w := withParityWorld(t)
		cloud := &sequentialDestroyCloud{
			parityDestroyCloud: &parityDestroyCloud{
				cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
					vm: &provision.VM{ID: vmID, Name: "web-zero-ts", Status: "active", FloatingIP: "203.0.113.10"},
					fips: []*provision.FloatingIP{{
						ID:        fipID,
						Name:      "fip-" + vmID,
						IPAddress: "203.0.113.77",
						State:     "available",
					}},
				},
				returnVM: true,
			},
		}
		base := toolEngine
		toolEngine = func(o map[string]any) (*engine.Engine, error) {
			e, err := base(o)
			if err != nil {
				return nil, err
			}
			e.Cloud = cloud
			return e, nil
		}
		t.Cleanup(func() { toolEngine = base })

		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:              vmID,
			VMID:            vmID,
			VMName:          "web-zero-ts",
			VMIP:            "",
			FloatingIPID:    fipID,
			FloatingIPOwned: true,
			ProjectID:       pvProject,
			Region:          "az-1",
			ZoneName:        "ru.AZ-1",
			Status:          "running",
			CreatedAt:       time.Time{},
		})
		if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
			t.Fatal(err)
		}
		return w, cloud
	}

	t.Run("all_four_previews_keep_keep", func(t *testing.T) {
		w, cloud := setup(t)
		beforePreview, err := os.ReadFile(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		// 1. CLI text --dry-run
		code, out, errOut := runCLI(t, "", "destroy", "--dry-run")
		combined := out + errOut
		if code != 0 || !strings.Contains(combined, "keep floating IP") || !strings.Contains(combined, "keep the deployment in local state for retry") {
			t.Fatalf("CLI text preview exit=%d:\n%s", code, combined)
		}
		// 2. CLI JSON --dry-run
		code, out, errOut = runCLI(t, "", "destroy", "--dry-run", "--json")
		if code != 0 {
			t.Fatalf("CLI JSON preview exit=%d: %s %s", code, out, errOut)
		}
		cliRes := parseCLIJSONResources(t, out)
		if got := findResource(t, cliRes, "floating_ip"); got.Action != "keep" {
			t.Errorf("CLI JSON floating_ip = %+v, want keep", got)
		}
		if got := findResource(t, cliRes, "state_record"); got.Action != "keep" {
			t.Errorf("CLI JSON state_record = %+v, want keep", got)
		}
		// 3. Untargeted MCP destroy({})
		reg := newRegistry()
		tool, _ := reg.Lookup("destroy")
		mcpFolderText, _ := tool.Handler(context.Background(), map[string]any{})
		mcpRes := parseMCPFolderResources(t, mcpFolderText)
		if got := findResource(t, mcpRes, "floating_ip"); got.Action != "keep" {
			t.Errorf("MCP folder floating_ip = %+v, want keep", got)
		}
		if got := findResource(t, mcpRes, "state_record"); got.Action != "keep" {
			t.Errorf("MCP folder state_record = %+v, want keep", got)
		}
		// 4. Targeted MCP destroy({vm_id})
		mcpTargetText, _ := tool.Handler(context.Background(), map[string]any{"vm_id": vmID})
		var mcpTarget map[string]any
		if err := json.Unmarshal([]byte(mcpTargetText), &mcpTarget); err != nil {
			t.Fatalf("decode MCP targeted preview: %v\n%s", err, mcpTargetText)
		}
		targetFIP, _ := mcpTarget["floating_ip"].(string)
		msg, _ := mcpTarget["message"].(string)
		if !strings.Contains(targetFIP, "will be kept") || !strings.Contains(msg, "kept for retry") {
			t.Errorf("MCP targeted preview floating_ip=%q message=%q, want will be kept + kept for retry", targetFIP, msg)
		}
		afterPreview, err := os.ReadFile(state.DefaultPath(w.dir))
		if err != nil {
			t.Fatal(err)
		}
		if string(beforePreview) != string(afterPreview) {
			t.Fatalf("previews mutated state.json")
		}
		if cloud.vmDel != 0 || cloud.fipDel != 0 {
			t.Fatalf("previews issued deletes: vmDel=%d fipDel=%d", cloud.vmDel, cloud.fipDel)
		}
	})

	t.Run("cli_two_sequential_runs", func(t *testing.T) {
		w, cloud := setup(t)
		for run := 1; run <= 2; run++ {
			code, out, errOut := runCLI(t, "", "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("run %d: CLI destroy exit=%d: %s %s", run, code, out, errOut)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(out), &execOut); err != nil {
				t.Fatalf("run %d: decode CLI destroy JSON: %v\n%s", run, err, out)
			}
			if execOut["status"] != "partial" {
				t.Fatalf("run %d: CLI destroy status = %v, want partial (out=%s)", run, execOut["status"], out)
			}
			if cloud.fipDel != 0 {
				t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			active := sf.ActiveDeployment()
			if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict {
				t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true", run, active, fipID)
			}
		}
		if cloud.vmDel != 1 || cloud.fipDel != 0 {
			t.Fatalf("after 2 CLI runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
		}
	})

	t.Run("mcp_two_sequential_runs", func(t *testing.T) {
		w, cloud := setup(t)
		reg := newRegistry()
		tool, _ := reg.Lookup("destroy")
		for run := 1; run <= 2; run++ {
			raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
			if isErr {
				t.Fatalf("run %d: MCP targeted destroy returned error: %s", run, raw)
			}
			var ans map[string]any
			if err := json.Unmarshal([]byte(raw), &ans); err != nil {
				t.Fatalf("run %d: decode MCP destroy JSON: %v\n%s", run, err, raw)
			}
			if ans["status"] != "partial" || ans["cleanup_pending"] != true {
				t.Fatalf("run %d: MCP destroy answer = %s, want status=partial cleanup_pending=true", run, raw)
			}
			if cloud.fipDel != 0 {
				t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
			}
			sf, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			active := sf.ActiveDeployment()
			if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict {
				t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true", run, active, fipID)
			}
		}
		if cloud.vmDel != 1 || cloud.fipDel != 0 {
			t.Fatalf("after 2 MCP runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
		}
	})

	// Split mock: ListVMsInProject omits FloatingIP/PublicIP while GetVM
	// returns live IP 203.0.113.10 conflicting with available FIP 203.0.113.77.
	// All 4 previews must keep/keep and both CLI and targeted MCP runs must
	// stay partial with FloatingIPConflict=true and 0 DELETE FIP.
	t.Run("list_omits_ip_get_vm_has_ip", func(t *testing.T) {
		setupSplit := func(t *testing.T) (parityWorld, *sequentialDestroyCloud) {
			t.Helper()
			w, cloud := setup(t)
			cloud.listOmitIPs = true
			return w, cloud
		}

		t.Run("all_four_previews_keep_keep", func(t *testing.T) {
			w, cloud := setupSplit(t)
			beforePreview, err := os.ReadFile(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			code, out, errOut := runCLI(t, "", "destroy", "--dry-run")
			combined := out + errOut
			if code != 0 || !strings.Contains(combined, "keep floating IP") || !strings.Contains(combined, "keep the deployment in local state for retry") {
				t.Fatalf("CLI text preview exit=%d:\n%s", code, combined)
			}
			code, out, errOut = runCLI(t, "", "destroy", "--dry-run", "--json")
			if code != 0 {
				t.Fatalf("CLI JSON preview exit=%d: %s %s", code, out, errOut)
			}
			cliRes := parseCLIJSONResources(t, out)
			if got := findResource(t, cliRes, "floating_ip"); got.Action != "keep" {
				t.Errorf("CLI JSON floating_ip = %+v, want keep", got)
			}
			if got := findResource(t, cliRes, "state_record"); got.Action != "keep" {
				t.Errorf("CLI JSON state_record = %+v, want keep", got)
			}
			reg := newRegistry()
			tool, _ := reg.Lookup("destroy")
			mcpFolderText, _ := tool.Handler(context.Background(), map[string]any{})
			mcpRes := parseMCPFolderResources(t, mcpFolderText)
			if got := findResource(t, mcpRes, "floating_ip"); got.Action != "keep" {
				t.Errorf("MCP folder floating_ip = %+v, want keep", got)
			}
			if got := findResource(t, mcpRes, "state_record"); got.Action != "keep" {
				t.Errorf("MCP folder state_record = %+v, want keep", got)
			}
			mcpTargetText, _ := tool.Handler(context.Background(), map[string]any{"vm_id": vmID})
			var mcpTarget map[string]any
			if err := json.Unmarshal([]byte(mcpTargetText), &mcpTarget); err != nil {
				t.Fatalf("decode MCP targeted preview: %v\n%s", err, mcpTargetText)
			}
			targetFIP, _ := mcpTarget["floating_ip"].(string)
			msg, _ := mcpTarget["message"].(string)
			if !strings.Contains(targetFIP, "will be kept") || !strings.Contains(msg, "kept for retry") {
				t.Errorf("MCP targeted preview floating_ip=%q message=%q, want will be kept + kept for retry", targetFIP, msg)
			}
			afterPreview, err := os.ReadFile(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if string(beforePreview) != string(afterPreview) {
				t.Fatalf("previews mutated state.json")
			}
			if cloud.vmDel != 0 || cloud.fipDel != 0 {
				t.Fatalf("previews issued deletes: vmDel=%d fipDel=%d", cloud.vmDel, cloud.fipDel)
			}
		})

		t.Run("cli_two_sequential_runs", func(t *testing.T) {
			w, cloud := setupSplit(t)
			for run := 1; run <= 2; run++ {
				code, out, errOut := runCLI(t, "", "destroy", "--yes", "--json")
				if code != 0 {
					t.Fatalf("run %d: CLI destroy exit=%d: %s %s", run, code, out, errOut)
				}
				var execOut map[string]any
				if err := json.Unmarshal([]byte(out), &execOut); err != nil {
					t.Fatalf("run %d: decode CLI destroy JSON: %v\n%s", run, err, out)
				}
				if execOut["status"] != "partial" {
					t.Fatalf("run %d: CLI destroy status = %v, want partial (out=%s)", run, execOut["status"], out)
				}
				if cloud.fipDel != 0 {
					t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
				}
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				active := sf.ActiveDeployment()
				if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict {
					t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true", run, active, fipID)
				}
			}
			if cloud.vmDel != 1 || cloud.fipDel != 0 {
				t.Fatalf("after 2 CLI runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
			}
		})

		t.Run("mcp_two_sequential_runs", func(t *testing.T) {
			w, cloud := setupSplit(t)
			reg := newRegistry()
			tool, _ := reg.Lookup("destroy")
			for run := 1; run <= 2; run++ {
				raw, isErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				if isErr {
					t.Fatalf("run %d: MCP targeted destroy returned error: %s", run, raw)
				}
				var ans map[string]any
				if err := json.Unmarshal([]byte(raw), &ans); err != nil {
					t.Fatalf("run %d: decode MCP destroy JSON: %v\n%s", run, err, raw)
				}
				if ans["status"] != "partial" || ans["cleanup_pending"] != true {
					t.Fatalf("run %d: MCP destroy answer = %s, want status=partial cleanup_pending=true", run, raw)
				}
				if cloud.fipDel != 0 {
					t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
				}
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				active := sf.ActiveDeployment()
				if active == nil || active.FloatingIPID != fipID || active.VMIP != "203.0.113.10" || !active.FloatingIPConflict {
					t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q VMIP=203.0.113.10 FloatingIPConflict=true", run, active, fipID)
				}
			}
			if cloud.vmDel != 1 || cloud.fipDel != 0 {
				t.Fatalf("after 2 MCP runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
			}
		})
	})
}

type splitListGetLostFIPCloud struct {
	*parityDestroyCloud
	listFIPs []*provision.FloatingIP
	listSet  bool
}

func (c *splitListGetLostFIPCloud) ListFloatingIPs(ctx context.Context, projectID string) ([]*provision.FloatingIP, error) {
	if c.listSet {
		out := make([]*provision.FloatingIP, 0, len(c.listFIPs))
		for _, f := range c.listFIPs {
			if f != nil {
				cp := *f
				out = append(out, &cp)
			}
		}
		return out, nil
	}
	return c.parityDestroyCloud.ListFloatingIPs(ctx, projectID)
}

// When ListFloatingIPs returns available (or omits a receipt with ID) while the
// full GET card before DELETE VM is in_use without confirmed binding, and GET
// transitions to available after DELETE VM, both CLI and targeted MCP must
// preview keep, return partial with cleanup_pending=true, send 0 DELETE FIP,
// and retain both the deployment record and the conflicted receipt.
func TestDestroy_LostFIP_ListAvailableGetInUseUnbound_TransitionsAvailable(t *testing.T) {
	const (
		vmID    = "22222222-2222-4222-8222-222222229e81"
		fipID   = "33333333-3333-4333-8333-333333339f81"
		fipIP   = "203.0.113.181"
		fipName = "extra-split-fip"
		attempt = "evo-fip-split-list-get-1"
	)

	for _, tc := range []struct {
		name     string
		recID    string
		listFIPs []*provision.FloatingIP
	}{
		{
			name:  "with_id_list_available",
			recID: fipID,
			listFIPs: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        fipName,
				Description: attempt,
				IPAddress:   fipIP,
				State:       "available",
			}},
		},
		{
			name:     "with_id_omitted_from_list",
			recID:    fipID,
			listFIPs: []*provision.FloatingIP{},
		},
		{
			name:  "without_id_list_available",
			recID: "",
			listFIPs: []*provision.FloatingIP{{
				ID:          fipID,
				Name:        fipName,
				Description: attempt,
				IPAddress:   fipIP,
				State:       "available",
			}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			setup := func(t *testing.T) (parityWorld, *splitListGetLostFIPCloud) {
				t.Helper()
				w := withParityWorld(t)
				baseCloud := &parityDestroyCloud{
					cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
						vm: &provision.VM{ID: vmID, Name: "web-split-lost", Status: "active"},
						fips: []*provision.FloatingIP{{
							ID:          fipID,
							Name:        fipName,
							Description: attempt,
							IPAddress:   fipIP,
							State:       "in_use",
						}},
					},
					returnVM: true,
				}
				baseCloud.onDeleteVM = func(c *parityDestroyCloud) {
					for _, f := range c.fips {
						if f != nil && f.ID == fipID {
							f.State = "available"
							f.Status = ""
						}
					}
				}
				cloud := &splitListGetLostFIPCloud{
					parityDestroyCloud: baseCloud,
					listFIPs:           tc.listFIPs,
					listSet:            true,
				}
				base := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := base(o)
					if err != nil {
						return nil, err
					}
					e.Cloud = cloud
					return e, nil
				}
				t.Cleanup(func() { toolEngine = base })

				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:        vmID,
					VMID:      vmID,
					VMName:    "web-split-lost",
					ProjectID: pvProject,
					Region:    "az-1",
					ZoneName:  "ru.AZ-1",
					Status:    "running",
					CreatedAt: time.Now().Add(-time.Minute),
				})
				sf.LostFloatingIPs = []state.LostFloatingIP{{
					ID:          tc.recID,
					Name:        fipName,
					Attempt:     attempt,
					ProjectID:   pvProject,
					VMName:      "web-split-lost",
					VMID:        vmID,
					RequestedAt: time.Now().Add(-time.Minute),
				}}
				if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
					t.Fatal(err)
				}
				return w, cloud
			}

			t.Run("cli", func(t *testing.T) {
				w, cloud := setup(t)
				code, dryOut, dryErr := runCLI(t, "", "destroy", "--dry-run", "--json")
				if code != 0 {
					t.Fatalf("destroy --dry-run --json exit=%d: %s %s", code, dryOut, dryErr)
				}
				res := parseCLIJSONResources(t, dryOut)
				if got := findResource(t, res, "floating_ip"); got.Action != "keep" {
					t.Fatalf("CLI preview floating_ip = %+v, want keep", got)
				}
				if got := findResource(t, res, "state_record"); got.Action != "keep" {
					t.Fatalf("CLI preview state_record = %+v, want keep", got)
				}

				code, out, errOut := runCLI(t, "", "destroy", "--yes", "--json")
				if code != 0 {
					t.Fatalf("destroy --yes --json exit=%d: %s %s", code, out, errOut)
				}
				var execOut map[string]any
				if err := json.Unmarshal([]byte(out), &execOut); err != nil {
					t.Fatalf("decode CLI destroy JSON: %v\n%s", err, out)
				}
				if execOut["status"] != "partial" || execOut["cleanup_pending"] != true {
					t.Fatalf("CLI destroy answer = %s, want status=partial cleanup_pending=true", out)
				}
				if cloud.fipDel != 0 {
					t.Fatalf("CLI destroy FIP deletes = %d, want 0", cloud.fipDel)
				}
				sfAfter, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if sfAfter.ActiveDeployment() == nil || len(sfAfter.LostFloatingIPs) != 1 || !sfAfter.LostFloatingIPs[0].Conflict {
					t.Fatalf("CLI destroy retained state = %+v, want active deployment and conflicted receipt", sfAfter)
				}
			})

			t.Run("targeted_mcp", func(t *testing.T) {
				w, cloud := setup(t)
				reg := newRegistry()
				tool, ok := reg.Lookup("destroy")
				if !ok {
					t.Fatal("destroy tool not found")
				}
				prevText, prevErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID})
				if !prevErr {
					t.Fatalf("targeted preview unexpectedly succeeded: %s", prevText)
				}
				var prev map[string]any
				if err := json.Unmarshal([]byte(prevText), &prev); err != nil {
					t.Fatalf("decode MCP preview: %v\n%s", err, prevText)
				}
				fipText, _ := prev["floating_ip"].(string)
				if !strings.Contains(fipText, "will be kept") || strings.Contains(fipText, "will be released") {
					t.Fatalf("targeted preview floating_ip = %q, want keep and no release", fipText)
				}

				execText, execErr := tool.Handler(context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
				if execErr {
					t.Fatalf("targeted destroy returned error: %s", execText)
				}
				var ans map[string]any
				if err := json.Unmarshal([]byte(execText), &ans); err != nil {
					t.Fatalf("decode MCP answer: %v\n%s", err, execText)
				}
				if ans["status"] != "partial" || ans["cleanup_pending"] != true {
					t.Fatalf("targeted destroy answer = %s, want status=partial cleanup_pending=true", execText)
				}
				if cloud.fipDel != 0 {
					t.Fatalf("targeted destroy FIP deletes = %d, want 0", cloud.fipDel)
				}
				sfAfter, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				if sfAfter.ActiveDeployment() == nil || len(sfAfter.LostFloatingIPs) != 1 || !sfAfter.LostFloatingIPs[0].Conflict {
					t.Fatalf("targeted destroy retained state = %+v, want active deployment and conflicted receipt", sfAfter)
				}
			})
		})
	}
}

type transientPreview404Cloud struct {
	*parityDestroyCloud
	getFIPCalls int
	first404    bool
}

func (c *transientPreview404Cloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	c.getFIPCalls++
	if c.first404 && c.getFIPCalls == 1 {
		return nil, clerrors.Wrap(clerrors.CodeNotFound, "floating IP not found", "", &provision.StatusError{
			Status: http.StatusNotFound,
			Body:   `{"code":"floating_ip_not_found","message":"floating IP not found"}`,
		})
	}
	return c.parityDestroyCloud.GetFloatingIP(ctx, id)
}

// When the confirmed JSON preview GET /floating-ips/{id} returns a transient
// 404 (DestroyFIPAlreadyGone) but the next GET in the execution phase returns
// the live cloud card, CLI destroy --yes --json must NOT trust the preview's
// already_gone and drop the local record: it must run real execution-phase
// verification and handle the card (blocking on conflict or actually deleting
// a releasable owned address).
func TestDestroyCLI_YesJSON_TransientPreview404DoesNotSkipExecution(t *testing.T) {
	const (
		vmID      = "22222222-2222-4222-8222-222222229e91"
		otherVMID = "22222222-2222-4222-8222-222222229e92"
		fipID     = "33333333-3333-4333-8333-333333339f91"
		fipIP     = "203.0.113.191"
	)

	for _, tc := range []struct {
		name           string
		card           *provision.FloatingIP
		wantExecStatus string
		wantFIPDeletes int
		wantRetained   bool
	}{
		{
			name: "execution_sees_conflicting_live_card",
			card: &provision.FloatingIP{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + otherVMID + `"}`),
			},
			wantExecStatus: "partial",
			wantFIPDeletes: 0,
			wantRetained:   true,
		},
		{
			name: "execution_sees_releasable_owned_card",
			card: &provision.FloatingIP{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			},
			wantExecStatus: "destroyed",
			wantFIPDeletes: 1,
			wantRetained:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			cloud := &transientPreview404Cloud{
				parityDestroyCloud: &parityDestroyCloud{
					cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
						vm:   &provision.VM{ID: vmID, Name: "web-preview-404", Status: "active", FloatingIP: fipIP},
						fips: []*provision.FloatingIP{tc.card},
					},
					returnVM: true,
				},
				first404: true,
			}
			base := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := base(o)
				if err != nil {
					return nil, err
				}
				e.Cloud = cloud
				return e, nil
			}
			t.Cleanup(func() { toolEngine = base })

			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:              vmID,
				VMID:            vmID,
				VMName:          "web-preview-404",
				VMIP:            fipIP,
				FloatingIPID:    fipID,
				FloatingIPOwned: true,
				ProjectID:       pvProject,
				Region:          "az-1",
				ZoneName:        "ru.AZ-1",
				Status:          "running",
				CreatedAt:       time.Now().Add(-time.Minute),
			})
			if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
				t.Fatal(err)
			}

			code, out, errOut := runCLI(t, "", "destroy", "--yes", "--json")
			if code != 0 {
				t.Fatalf("destroy --yes --json exit=%d: %s %s", code, out, errOut)
			}
			var confirmEnv struct {
				Status  string `json:"status"`
				Preview struct {
					Details struct {
						Resources []previewResource `json:"resources"`
					} `json:"details"`
				} `json:"preview"`
			}
			if err := json.NewDecoder(strings.NewReader(errOut)).Decode(&confirmEnv); err != nil {
				t.Fatalf("decode stderr confirmed envelope: %v\nstderr=%s", err, errOut)
			}
			if got := findResource(t, confirmEnv.Preview.Details.Resources, "floating_ip"); got.Action != "already_gone" {
				t.Fatalf("confirmed preview floating_ip = %+v, want already_gone from transient 404", got)
			}
			var execOut map[string]any
			if err := json.Unmarshal([]byte(out), &execOut); err != nil {
				t.Fatalf("decode stdout result: %v\n%s", err, out)
			}
			if execOut["status"] != tc.wantExecStatus {
				t.Fatalf("exec status = %v, want %q (out=%s)", execOut["status"], tc.wantExecStatus, out)
			}
			if cloud.fipDel != tc.wantFIPDeletes {
				t.Fatalf("FIP deletes = %d, want %d", cloud.fipDel, tc.wantFIPDeletes)
			}
			if cloud.getFIPCalls < 2 {
				t.Fatalf("GetFloatingIP calls = %d, want >= 2 (preview + execution)", cloud.getFIPCalls)
			}
			sfAfter, err := state.Read(state.DefaultPath(w.dir))
			if err != nil {
				t.Fatal(err)
			}
			if (sfAfter.ActiveDeployment() != nil) != tc.wantRetained {
				t.Fatalf("retained deployment = %+v, want retained=%t", sfAfter.ActiveDeployment(), tc.wantRetained)
			}
			if tc.wantRetained && !sfAfter.ActiveDeployment().FloatingIPConflict {
				t.Fatalf("retained deployment missing FloatingIPConflict=true: %+v", sfAfter.ActiveDeployment())
			}
		})
	}
}

type preDeleteFIPTransitionCloud struct {
	*parityDestroyCloud
	mu               sync.Mutex
	fipID            string
	preview404       bool
	preDeleteCard    *provision.FloatingIP
	postDeleteCard   *provision.FloatingIP
	getFIPCalls      int
	vmDeleted        bool
	onBeforeDeleteVM func()
}

func (c *preDeleteFIPTransitionCloud) GetFloatingIP(_ context.Context, id string) (*provision.FloatingIP, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if id != c.fipID {
		return nil, clerrors.Wrap(clerrors.CodeNotFound, "floating IP not found", "", &provision.StatusError{
			Status: http.StatusNotFound,
			Body:   `{"code":"floating_ip_not_found","message":"floating IP not found"}`,
		})
	}
	c.getFIPCalls++
	if c.vmDeleted {
		cp := *c.postDeleteCard
		return &cp, nil
	}
	if c.preview404 && c.getFIPCalls == 1 {
		return nil, clerrors.Wrap(clerrors.CodeNotFound, "floating IP not found", "", &provision.StatusError{
			Status: http.StatusNotFound,
			Body:   `{"code":"floating_ip_not_found","message":"floating IP not found"}`,
		})
	}
	cp := *c.preDeleteCard
	return &cp, nil
}

func (c *preDeleteFIPTransitionCloud) DeleteVMInProject(ctx context.Context, id, projectID string) error {
	c.mu.Lock()
	deleted := c.vmDeleted
	hook := c.onBeforeDeleteVM
	c.mu.Unlock()
	if deleted {
		return clerrors.New(clerrors.CodeVMNotFound, "not found", "")
	}
	if hook != nil {
		hook()
	}
	err := c.parityDestroyCloud.DeleteVMInProject(ctx, id, projectID)
	if err == nil {
		c.mu.Lock()
		c.vmDeleted = true
		c.returnVM = false
		c.vm = nil
		cp := *c.postDeleteCard
		c.fips = []*provision.FloatingIP{&cp}
		c.mu.Unlock()
	}
	return err
}

func (c *preDeleteFIPTransitionCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	c.mu.Lock()
	deleted := c.vmDeleted
	c.mu.Unlock()
	if deleted {
		return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
	}
	return c.parityDestroyCloud.GetVM(ctx, id)
}

func (c *preDeleteFIPTransitionCloud) ListVMsInProject(ctx context.Context, projectID string) ([]*provision.VM, error) {
	c.mu.Lock()
	deleted := c.vmDeleted
	c.mu.Unlock()
	if deleted {
		return nil, nil
	}
	return c.parityDestroyCloud.ListVMsInProject(ctx, projectID)
}

// Primary FIP pre-delete conflicts (NAT gateway, available card with foreign
// VM or foreign interface binding, with or without a transient 404 during
// preview) must persist floating_ip_conflict=true BEFORE DELETE VM, send 0
// DELETE FIP when the address transitions to available after DELETE VM, return
// partial with cleanup_pending=true, and keep the conflict on repeat destroy
// across both local CLI (evo destroy) and targeted CLI (evo vm delete).
func TestDestroy_PrimaryFIPPreDeleteNATAndForeignAvailable_PersistsConflictBeforeDeleteVM(t *testing.T) {
	const (
		vmID      = "22222222-2222-4222-8222-222222229a01"
		otherVMID = "22222222-2222-4222-8222-222222229a02"
		fipID     = "33333333-3333-4333-8333-333333339a01"
		fipIP     = "203.0.113.195"
	)

	cases := []struct {
		name          string
		preview404    bool
		preDeleteCard *provision.FloatingIP
	}{
		{
			name:       "preview_404_predelete_nat_postdelete_available",
			preview404: true,
			preDeleteCard: &provision.FloatingIP{
				ID:         fipID,
				Name:       "fip-" + vmID,
				IPAddress:  fipIP,
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-gw-1"}`),
			},
		},
		{
			name:       "preview_nat_predelete_nat_postdelete_available",
			preview404: false,
			preDeleteCard: &provision.FloatingIP{
				ID:         fipID,
				Name:       "fip-" + vmID,
				IPAddress:  fipIP,
				State:      "in_use",
				NATGateway: json.RawMessage(`{"id":"nat-gw-1"}`),
			},
		},
		{
			name:       "predelete_available_foreign_vm_postdelete_available",
			preview404: false,
			preDeleteCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "available",
				VM:        json.RawMessage(`{"id":"` + otherVMID + `"}`),
			},
		},
		{
			name:       "predelete_available_foreign_iface_postdelete_available",
			preview404: false,
			preDeleteCard: &provision.FloatingIP{
				ID:        fipID,
				Name:      "fip-" + vmID,
				IPAddress: fipIP,
				State:     "available",
				Interface: json.RawMessage(`{"id":"iface-foreign-1","vm_id":"` + otherVMID + `"}`),
			},
		},
	}

	modes := []struct {
		name string
		argv []string
	}{
		{name: "local_cli", argv: []string{"destroy", "--yes", "--json"}},
		{name: "targeted_cli", argv: []string{"vm", "delete", vmID, "--yes", "--json"}},
	}

	for _, tc := range cases {
		for _, mode := range modes {
			t.Run(tc.name+"/"+mode.name, func(t *testing.T) {
				w := withParityWorld(t)
				postDelete := &provision.FloatingIP{
					ID:        fipID,
					Name:      "fip-" + vmID,
					IPAddress: fipIP,
					State:     "available",
				}
				preCopy := *tc.preDeleteCard
				cloud := &preDeleteFIPTransitionCloud{
					parityDestroyCloud: &parityDestroyCloud{
						cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
							vm:   &provision.VM{ID: vmID, Name: "web-predelete", Status: "active", FloatingIP: fipIP},
							fips: []*provision.FloatingIP{&preCopy},
						},
						returnVM: true,
					},
					fipID:          fipID,
					preview404:     tc.preview404,
					preDeleteCard:  &preCopy,
					postDeleteCard: postDelete,
				}
				var sawConflictBeforeDeleteVM bool
				var sawFIPIDBeforeDeleteVM string
				cloud.onBeforeDeleteVM = func() {
					sfBefore, err := state.Read(state.DefaultPath(w.dir))
					if err != nil {
						t.Errorf("read state before DELETE VM: %v", err)
						return
					}
					if active := sfBefore.ActiveDeployment(); active != nil {
						sawConflictBeforeDeleteVM = active.FloatingIPConflict
						sawFIPIDBeforeDeleteVM = active.FloatingIPID
					}
				}

				base := toolEngine
				toolEngine = func(o map[string]any) (*engine.Engine, error) {
					e, err := base(o)
					if err != nil {
						return nil, err
					}
					e.Cloud = cloud
					return e, nil
				}
				t.Cleanup(func() { toolEngine = base })

				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:              vmID,
					VMID:            vmID,
					VMName:          "web-predelete",
					VMIP:            fipIP,
					FloatingIPID:    fipID,
					FloatingIPOwned: true,
					ProjectID:       pvProject,
					Region:          "az-1",
					ZoneName:        "ru.AZ-1",
					Status:          "running",
					CreatedAt:       time.Now().Add(-time.Minute),
				})
				if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
					t.Fatal(err)
				}

				for run := 1; run <= 2; run++ {
					code, out, errOut := runCLI(t, "", mode.argv...)
					if code != 0 {
						t.Fatalf("run %d: CLI %v exit=%d: stdout=%s stderr=%s", run, mode.argv, code, out, errOut)
					}
					var ans map[string]any
					if err := json.Unmarshal([]byte(out), &ans); err != nil {
						t.Fatalf("run %d: decode JSON: %v\n%s", run, err, out)
					}
					if ans["status"] != "partial" || ans["cleanup_pending"] != true {
						t.Fatalf("run %d: answer = %s, want status=partial cleanup_pending=true", run, out)
					}
					if cloud.fipDel != 0 {
						t.Fatalf("run %d: FIP deletes = %d, want 0", run, cloud.fipDel)
					}
					if run == 1 {
						if !sawConflictBeforeDeleteVM || sawFIPIDBeforeDeleteVM != fipID {
							t.Fatalf("before DELETE VM: FloatingIPConflict=%v FloatingIPID=%q, want true and %q", sawConflictBeforeDeleteVM, sawFIPIDBeforeDeleteVM, fipID)
						}
					}
					sfAfter, err := state.Read(state.DefaultPath(w.dir))
					if err != nil {
						t.Fatal(err)
					}
					active := sfAfter.ActiveDeployment()
					if active == nil || active.FloatingIPID != fipID || !active.FloatingIPConflict {
						t.Fatalf("run %d: retained record = %+v, want FloatingIPID=%q and FloatingIPConflict=true", run, active, fipID)
					}
				}
				if cloud.vmDel != 1 || cloud.fipDel != 0 {
					t.Fatalf("after 2 runs: deletes = (VM:%d, FIP:%d), want (1, 0)", cloud.vmDel, cloud.fipDel)
				}
			})
		}
	}
}

type interactivePreviewFailFIPCloud struct {
	*parityDestroyCloud
	failFirstGet bool
	getCalls     int
}

func (c *interactivePreviewFailFIPCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	c.getCalls++
	if c.failFirstGet && c.getCalls == 1 {
		return nil, &provision.StatusError{Status: http.StatusInternalServerError}
	}
	return c.parityDestroyCloud.GetFloatingIP(ctx, id)
}

// In interactive 'evo destroy' (without --yes), if GET /floating-ips/{id} fails
// during preview (so the user sees keep/conflict and confirms that preview) and
// then succeeds during execution, execution must NOT DELETE the floating IP
// until the user reviews and confirms a fresh preview showing release.
func TestDestroyCLI_InteractivePreviewFIPReadError_BlocksDeleteOnExecution(t *testing.T) {
	const (
		vmID  = "22222222-2222-4222-8222-222222229e98"
		fipID = "33333333-3333-4333-8333-333333339f98"
		fipIP = "203.0.113.198"
	)
	w := withParityWorld(t)
	cloud := &interactivePreviewFailFIPCloud{
		parityDestroyCloud: &parityDestroyCloud{
			cliDestroyUntrustedCloud: &cliDestroyUntrustedCloud{
				vm: &provision.VM{ID: vmID, Name: "web-interactive-fip", Status: "active", FloatingIP: fipIP},
				fips: []*provision.FloatingIP{{
					ID:        fipID,
					Name:      "fip-" + vmID,
					IPAddress: fipIP,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				}},
			},
			returnVM: true,
		},
		failFirstGet: true,
	}
	base := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := base(o)
		if err != nil {
			return nil, err
		}
		e.Cloud = cloud
		return e, nil
	}
	t.Cleanup(func() { toolEngine = base })

	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:              vmID,
		VMID:            vmID,
		VMName:          "web-interactive-fip",
		VMIP:            fipIP,
		FloatingIPID:    fipID,
		FloatingIPOwned: true,
		ProjectID:       pvProject,
		Region:          "az-1",
		ZoneName:        "ru.AZ-1",
		Status:          "running",
		CreatedAt:       time.Now().Add(-time.Minute),
	})
	if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
		t.Fatal(err)
	}

	oldTTY := confirm.StdinIsTTY
	oldIn := confirm.Stdin
	confirm.StdinIsTTY = func() bool { return true }
	confirm.Stdin = strings.NewReader("y\n")
	t.Cleanup(func() {
		confirm.StdinIsTTY = oldTTY
		confirm.Stdin = oldIn
	})

	// Interactive 'evo destroy' (no --yes): preview GET fails (shows keep/conflict),
	// user answers y, execution GET succeeds -> must NOT DELETE the FIP yet.
	code, out, errOut := runCLI(t, "", "destroy")
	if code != 0 {
		t.Fatalf("interactive destroy exit=%d\nstdout=%s\nstderr=%s", code, out, errOut)
	}
	if cloud.fipDel != 0 {
		t.Fatalf("interactive destroy deleted %d FIPs after preview GET error, want 0", cloud.fipDel)
	}
	if cloud.getCalls < 2 {
		t.Fatalf("GetFloatingIP calls = %d, want >= 2 (preview + execution)", cloud.getCalls)
	}
	sfAfter, err := state.Read(state.DefaultPath(w.dir))
	if err != nil {
		t.Fatal(err)
	}
	if active := sfAfter.ActiveDeployment(); active == nil || active.FloatingIPID != fipID {
		t.Fatalf("expected deployment record with FloatingIPID=%q retained for fresh release consent, got %+v", fipID, active)
	}

	// Second interactive 'evo destroy': preview GET now succeeds (shows release),
	// user answers y -> now DELETE FIP is authorized and runs.
	confirm.Stdin = strings.NewReader("y\n")
	code2, out2, errOut2 := runCLI(t, "", "destroy")
	if code2 != 0 {
		t.Fatalf("second interactive destroy exit=%d\nstdout=%s\nstderr=%s", code2, out2, errOut2)
	}
	if cloud.fipDel != 1 {
		t.Fatalf("second interactive destroy deleted %d FIPs after explicit release preview, want 1", cloud.fipDel)
	}
}
