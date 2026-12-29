// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/shatim-ops/evo-cli/internal/vmstage"
)

func httpInitSession(t *testing.T, ts *httptest.Server) string {
	t.Helper()
	resp := post(t, ts, initLine, nil)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		t.Fatalf("initialize HTTP %d: %s", resp.StatusCode, body)
	}
	sid := resp.Header.Get(headerSessionID)
	if sid == "" {
		t.Fatal("initialize returned empty Mcp-Session-Id")
	}
	return sid
}

func httpSessionToolCall(t *testing.T, ts *httptest.Server, sid, name string, args map[string]any) (map[string]any, bool) {
	t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	body, err := json.Marshal(map[string]any{
		"jsonrpc": "2.0",
		"id":      11,
		"method":  "tools/call",
		"params": map[string]any{
			"name":      name,
			"arguments": args,
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	headers := map[string]string{}
	if sid != "" {
		headers[headerSessionID] = sid
	}
	resp := post(t, ts, string(body), headers)
	defer resp.Body.Close()
	raw, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("tools/call HTTP %d: %s", resp.StatusCode, raw)
	}
	var rpc struct {
		Result struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if err := json.Unmarshal(raw, &rpc); err != nil {
		t.Fatalf("unmarshal rpc %q: %v", raw, err)
	}
	if len(rpc.Result.Content) == 0 {
		t.Fatalf("empty tool content: %s", raw)
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(rpc.Result.Content[0].Text), &m); err != nil {
		t.Fatalf("unmarshal tool payload %q: %v", rpc.Result.Content[0].Text, err)
	}
	return m, rpc.Result.IsError
}

func TestHTTPDeploy_TwoSessionsInSameDirDoNotOverwritePreviewConsent(t *testing.T) {
	w := deploymentWorld(t, false)
	recA := localVM("vm-a", stateEast)
	recA.ComposePath = w.file
	w.save(recA)

	h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
	ts := httptest.NewServer(h)
	defer ts.Close()
	defer h.Close()

	sidA := httpInitSession(t, ts)
	sidB := httpInitSession(t, ts)

	// Session A previews update on vm-a.
	prevA, errA := httpSessionToolCall(t, ts, sidA, "deploy", map[string]any{"project_id": stateEast})
	if !errA || prevA["status"] != "confirmation_required" || prevA["vm_id"] != "vm-a" {
		t.Fatalf("session A preview = %v (err=%t), want confirmation_required vm-a", prevA, errA)
	}

	// State swaps to vm-b and session B previews update on vm-b in the same directory.
	recB := localVM("vm-b", stateEast)
	recB.ComposePath = w.file
	w.save(recB)

	prevB, errB := httpSessionToolCall(t, ts, sidB, "deploy", map[string]any{"project_id": stateEast})
	if !errB || prevB["status"] != "confirmation_required" || prevB["vm_id"] != "vm-b" {
		t.Fatalf("session B preview = %v (err=%t), want confirmation_required vm-b", prevB, errB)
	}

	// Session A sends confirmed=true using its old approval for vm-a:
	// must NOT deploy to vm-b; returns confirmation_required with 0 writes/SSH.
	staleA, staleErr := httpSessionToolCall(t, ts, sidA, "deploy", map[string]any{"project_id": stateEast, "confirmed": true})
	if !staleErr || staleA["status"] != "confirmation_required" || staleA["vm_id"] != "vm-b" || staleA["target_changed_since_consent"] != true {
		t.Fatalf("session A stale confirm = %v (err=%t), want confirmation_required vm-b target_changed_since_consent=true", staleA, staleErr)
	}
	b := w.backends[stateEast]
	if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
		t.Fatalf("stale session A confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
			len(b.connections), b.vmCreates, b.fipCreates)
	}
}

func TestMCPDeploy_ServerRestartWithSameComposeHashRequiresFreshPreview(t *testing.T) {
	w := deploymentWorld(t, false)
	recA := localVM("vm-a", stateEast)
	recA.ComposePath = w.file
	w.save(recA)

	// Server 1 shows preview for vm-a.
	h1 := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
	ts1 := httptest.NewServer(h1)
	sid1 := httpInitSession(t, ts1)
	prev, prevErr := httpSessionToolCall(t, ts1, sid1, "deploy", map[string]any{"project_id": stateEast})
	ts1.Close()
	h1.Close()
	if !prevErr || prev["status"] != "confirmation_required" || prev["vm_id"] != "vm-a" {
		t.Fatalf("server 1 preview = %v (err=%t), want confirmation_required vm-a", prev, prevErr)
	}

	// Server restarts (brand-new Server on same directory) while Compose file hash is unchanged
	// and target swaps from vm-a to vm-b.
	recB := localVM("vm-b", stateEast)
	recB.ComposePath = w.file
	w.save(recB)
	srv2 := New(func(over map[string]any) (*engine.Engine, error) {
		project, _ := over["ProjectID"].(string)
		if project == "" {
			project = stateEast
		}
		b := w.backends[project]
		return &engine.Engine{
			Config:   config.Config{ProjectID: project, ComposeFile: w.file, KeyID: "fixture-key", Secret: "fixture-secret"},
			StateDir: w.dir, Cloud: b, Auth: breakToken{}, Deployer: b, Stages: b,
			SSHKeyLoader: func() ([]byte, string, error) { b.keys++; return []byte("fixture"), "fixture", nil },
			SSHDial:      func(_ context.Context, addr string) error { b.probes = append(b.probes, addr); return nil },
		}, nil
	}, "test")
	srv2.SetStateDir(w.dir)

	h2 := NewHTTPHandler(srv2, HTTPOptions{BearerToken: testToken})
	ts2 := httptest.NewServer(h2)
	defer ts2.Close()
	defer h2.Close()
	sid2 := httpInitSession(t, ts2)

	res, isErr := httpSessionToolCall(t, ts2, sid2, "deploy", map[string]any{"project_id": stateEast, "confirmed": true})
	if !isErr || res["status"] != "confirmation_required" || res["vm_id"] != "vm-b" || res["target_changed_since_consent"] != true {
		t.Fatalf("post-restart confirm = %v (err=%t), want confirmation_required vm-b target_changed_since_consent=true", res, isErr)
	}
	b := w.backends[stateEast]
	if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
		t.Fatalf("post-restart confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
			len(b.connections), b.vmCreates, b.fipCreates)
	}
	// Ensure state.json still holds vm-b untouched (no deployed_hash updated).
	sf, err := state.Read(state.DefaultPath(w.dir))
	if err != nil || len(sf.Deployments) != 1 || sf.Deployments[0].VMID != "vm-b" || sf.Deployments[0].DeployedHash != "" {
		t.Fatalf("state after post-restart re-preview = (%+v, %v), want untouched vm-b", sf, err)
	}
}

func TestHTTPDeploy_StatelessOverlappingPreviewsRequireFreshPreview(t *testing.T) {
	w := deploymentWorld(t, false)
	recA := localVM("vm-a", stateEast)
	recA.ComposePath = w.file
	w.save(recA)

	h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
	ts := httptest.NewServer(h)
	defer ts.Close()
	defer h.Close()

	// Stateless HTTP call 1 previews vm-a (no Mcp-Session-Id).
	prevA, errA := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast})
	tokA, _ := prevA["preview_token"].(string)
	if !errA || prevA["status"] != "confirmation_required" || prevA["vm_id"] != "vm-a" || tokA == "" {
		t.Fatalf("stateless preview A = %v (err=%t), want confirmation_required vm-a with preview_token", prevA, errA)
	}

	// Target swaps to vm-b and stateless HTTP call 2 previews vm-b.
	recB := localVM("vm-b", stateEast)
	recB.ComposePath = w.file
	w.save(recB)
	prevB, errB := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast})
	tokB, _ := prevB["preview_token"].(string)
	if !errB || prevB["status"] != "confirmation_required" || prevB["vm_id"] != "vm-b" || tokB == "" || tokB == tokA {
		t.Fatalf("stateless preview B = %v (err=%t), want confirmation_required vm-b with distinct preview_token", prevB, errB)
	}

	// Client 1's stale confirmation (with tokA or without preview_token, even
	// on repeated retries) MUST NOT execute vm-b: 0 writes/SSH.
	for _, args := range []map[string]any{
		{"project_id": stateEast, "confirmed": true, "preview_token": tokA},
		{"project_id": stateEast, "confirmed": true, "preview_token": tokA},
		{"project_id": stateEast, "confirmed": true},
		{"project_id": stateEast, "confirmed": true},
	} {
		stale, staleErr := httpSessionToolCall(t, ts, "", "deploy", args)
		if !staleErr || stale["status"] != "confirmation_required" || stale["vm_id"] != "vm-b" || stale["target_changed_since_consent"] != true || stale["preview_token"] == "" {
			t.Fatalf("stateless stale confirm (%v) = %v (err=%t), want confirmation_required vm-b target_changed_since_consent=true", args, stale, staleErr)
		}
		b := w.backends[stateEast]
		if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
			t.Fatalf("stateless stale confirm (%v) caused external work: connections=%d vmCreates=%d fipCreates=%d",
				args, len(b.connections), b.vmCreates, b.fipCreates)
		}
	}

	// Client 2 confirming with its own tokB executes vm-b once, and replaying
	// tokB fails closed with 0 additional SSH connections.
	okAns, okErr := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast, "confirmed": true, "preview_token": tokB})
	if okErr || okAns["status"] != "ok" {
		t.Fatalf("stateless confirm with tokB = %v (err=%t), want ok", okAns, okErr)
	}
	connsAfter := len(w.backends[stateEast].connections)
	replayAns, replayErr := httpSessionToolCall(t, ts, "", "deploy", map[string]any{"project_id": stateEast, "confirmed": true, "preview_token": tokB})
	if !replayErr || replayAns["status"] != "confirmation_required" || replayAns["target_changed_since_consent"] != true {
		t.Fatalf("replaying spent tokB = %v (err=%t), want confirmation_required target_changed_since_consent=true", replayAns, replayErr)
	}
	if len(w.backends[stateEast].connections) != connsAfter {
		t.Fatalf("replaying spent tokB caused extra SSH connection: %d -> %d", connsAfter, len(w.backends[stateEast].connections))
	}
}

func TestHTTPDeploy_SameSessionOverlappingPreviewsAndCidrChange(t *testing.T) {
	t.Run("changed_cidr_with_valid_preview_token_requires_new_preview", func(t *testing.T) {
		w := deploymentWorld(t, false)
		recA := localVM("vm-a", stateEast)
		recA.ComposePath = w.file
		w.save(recA)

		h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		defer ts.Close()
		defer h.Close()

		sid := httpInitSession(t, ts)

		// Preview with restricted CIDR 10.0.0.0/8 and capture its valid preview_token.
		prev, errPrev := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast, "cidr": "10.0.0.0/8"})
		tok, _ := prev["preview_token"].(string)
		if !errPrev || prev["status"] != "confirmation_required" || prev["vm_id"] != "vm-a" || tok == "" {
			t.Fatalf("preview with cidr = %v (err=%t), want confirmation_required vm-a with preview_token", prev, errPrev)
		}

		// Confirm carrying the valid preview_token from preview 1, changing ONLY cidr to 0.0.0.0/0:
		// must require a fresh preview with target_changed_since_consent=true and 0 external work.
		stale, staleErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{
			"project_id":    stateEast,
			"cidr":          "0.0.0.0/0",
			"confirmed":     true,
			"preview_token": tok,
		})
		freshTok, _ := stale["preview_token"].(string)
		if !staleErr || stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true || freshTok == "" || freshTok == tok {
			t.Fatalf("confirm with valid token and changed cidr = %v (err=%t), want confirmation_required target_changed_since_consent=true with fresh preview_token", stale, staleErr)
		}
		b := w.backends[stateEast]
		if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
			t.Fatalf("changed cidr confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
				len(b.connections), b.vmCreates, b.fipCreates)
		}
	})

	t.Run("missing_preview_token_requires_new_preview", func(t *testing.T) {
		w := deploymentWorld(t, false)
		recA := localVM("vm-a", stateEast)
		recA.ComposePath = w.file
		w.save(recA)

		h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
		ts := httptest.NewServer(h)
		defer ts.Close()
		defer h.Close()

		sid := httpInitSession(t, ts)

		prev, errPrev := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast, "cidr": "10.0.0.0/8"})
		if !errPrev || prev["status"] != "confirmation_required" || prev["vm_id"] != "vm-a" {
			t.Fatalf("preview with cidr = %v (err=%t), want confirmation_required vm-a", prev, errPrev)
		}

		stale, staleErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast, "cidr": "10.0.0.0/8", "confirmed": true})
		if !staleErr || stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true {
			t.Fatalf("confirm without preview_token = %v (err=%t), want confirmation_required target_changed_since_consent=true", stale, staleErr)
		}
		b := w.backends[stateEast]
		if len(b.connections) != 0 || b.vmCreates != 0 || b.fipCreates != 0 {
			t.Fatalf("missing token confirm caused external work: connections=%d vmCreates=%d fipCreates=%d",
				len(b.connections), b.vmCreates, b.fipCreates)
		}
	})
}

type deployNetworkCloud struct {
	provisionCloud
	subnets []*provision.Subnet
	sgs     []*provision.SecurityGroup
	stages  map[string]string
}

func (*deployNetworkCloud) ListDiskTypes(context.Context, string) ([]*provision.DiskType, error) {
	return []*provision.DiskType{{ID: "00000000-0000-4000-8000-0000000000d5", Name: "SSD"}}, nil
}

func (*deployNetworkCloud) PriceCalculation(context.Context, string, provision.PriceCalculationRequest) (*provision.PriceCalculation, error) {
	return nil, io.EOF
}

func (c *deployNetworkCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*provision.Subnet, len(c.subnets))
	for i, s := range c.subnets {
		cp := *s
		out[i] = &cp
	}
	return out, nil
}

func (c *deployNetworkCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make([]*provision.SecurityGroup, len(c.sgs))
	for i, g := range c.sgs {
		cp := *g
		out[i] = &cp
	}
	return out, nil
}

func (c *deployNetworkCloud) AddSecurityGroupRule(_ context.Context, _, _ string, rule provision.SGRule) (*provision.SGRule, error) {
	rule.ID = "rule-1"
	return &rule, nil
}

func (c *deployNetworkCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{
		ID: id, Name: "evo-app", State: "active",
		Interfaces: []provision.VMInterface{{
			ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
			FloatingIP: &provision.IfaceFloatingIP{ID: "00000000-0000-4000-8000-0000000000d1", IPAddress: "203.0.113.21", State: "in_use"},
		}},
	}, nil
}

func (*deployNetworkCloud) Connect(context.Context, string, int, string, []byte, string) error {
	return nil
}
func (*deployNetworkCloud) Close() error                                 { return nil }
func (*deployNetworkCloud) Exec(context.Context, string) (string, error) { return "", nil }
func (*deployNetworkCloud) ExecStream(context.Context, string, io.Writer, io.Writer) error {
	return nil
}
func (*deployNetworkCloud) Upload(context.Context, []deploy.FileEntry) error { return nil }
func (*deployNetworkCloud) HostKeyFingerprint() string                       { return "SHA256:net-test" }
func (c *deployNetworkCloud) Start(_ context.Context, name, input, _ string) (bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.stages == nil {
		c.stages = map[string]string{}
	}
	c.stages[name] = input
	return true, nil
}
func (c *deployNetworkCloud) Read(_ context.Context, name string) (vmstage.Stage, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return vmstage.Stage{State: "done", Input: c.stages[name]}, nil
}

func TestMCPDeploy_NetworkChangesRequireFreshConsent(t *testing.T) {
	const (
		zoneID    = "00000000-0000-4000-8000-000000000002"
		imageID   = "00000000-0000-4000-8000-0000000000a1"
		subnetA   = "00000000-0000-4000-8000-0000000000b1"
		subnetB   = "00000000-0000-4000-8000-0000000000b2"
		sgA       = "00000000-0000-4000-8000-0000000000c1"
		sgB       = "00000000-0000-4000-8000-0000000000c2"
		sgAltName = "sg-alt"
	)

	cases := []struct {
		name      string
		mutate    func(t *testing.T, dir string, cloud *deployNetworkCloud)
		wantSubID string
		wantSGID  string
	}{
		{
			name: "security_group_in_evo_yaml",
			mutate: func(t *testing.T, dir string, _ *deployNetworkCloud) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, ".evo.yaml"), []byte("security_group: "+sgAltName+"\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			},
			wantSubID: subnetA,
			wantSGID:  sgB,
		},
		{
			name: "default_subnet_uuid_changed",
			mutate: func(_ *testing.T, _ string, cloud *deployNetworkCloud) {
				cloud.mu.Lock()
				cloud.subnets = []*provision.Subnet{{ID: subnetB, Name: "default", AvailabilityZoneID: zoneID}}
				cloud.mu.Unlock()
			},
			wantSubID: subnetB,
			wantSGID:  sgA,
		},
		{
			name: "default_security_group_uuid_changed",
			mutate: func(_ *testing.T, _ string, cloud *deployNetworkCloud) {
				cloud.mu.Lock()
				cloud.sgs = []*provision.SecurityGroup{{ID: sgB, Name: "default", Default: true, AvailabilityZoneID: zoneID}}
				cloud.mu.Unlock()
			},
			wantSubID: subnetA,
			wantSGID:  sgB,
		},
		{
			name: "both_subnet_and_security_group_uuid_changed",
			mutate: func(_ *testing.T, _ string, cloud *deployNetworkCloud) {
				cloud.mu.Lock()
				cloud.subnets = []*provision.Subnet{{ID: subnetB, Name: "default", AvailabilityZoneID: zoneID}}
				cloud.sgs = []*provision.SecurityGroup{{ID: sgB, Name: "default", Default: true, AvailabilityZoneID: zoneID}}
				cloud.mu.Unlock()
			},
			wantSubID: subnetB,
			wantSGID:  sgB,
		},
	}

	for _, bound := range []bool{false, true} {
		mode := "unrestricted"
		if bound {
			mode = "allow_project"
		}
		for _, tc := range cases {
			t.Run(mode+"/"+tc.name, func(t *testing.T) {
				dir := t.TempDir()
				t.Chdir(dir)
				t.Setenv("HOME", dir)
				t.Setenv(config.EnvConfigDir, filepath.Join(dir, "cfg"))
				composePath := filepath.Join(dir, "docker-compose.yml")
				if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o600); err != nil {
					t.Fatal(err)
				}

				cloud := &deployNetworkCloud{
					subnets: []*provision.Subnet{{ID: subnetA, Name: "default", AvailabilityZoneID: zoneID}},
					sgs: []*provision.SecurityGroup{
						{ID: sgA, Name: "default", Default: true, AvailabilityZoneID: zoneID},
						{ID: sgB, Name: sgAltName, AvailabilityZoneID: zoneID},
					},
				}
				policy := projectscope.New([]string{stateEast})
				srv := New(func(over map[string]any) (*engine.Engine, error) {
					project, _ := over["ProjectID"].(string)
					if project == "" {
						project = stateEast
					}
					if bound && !policy.Allows(project) {
						return nil, tools.ErrProjectNotAllowed
					}
					sg := ""
					if raw, err := os.ReadFile(filepath.Join(dir, ".evo.yaml")); err == nil {
						for _, line := range strings.Split(string(raw), "\n") {
							if v, ok := strings.CutPrefix(strings.TrimSpace(line), "security_group:"); ok {
								sg = strings.TrimSpace(v)
							}
						}
					}
					cfg := config.Config{
						ProjectID:     project,
						Region:        zoneID,
						ImageID:       imageID,
						Flavor:        "lowcost10-1-1",
						ComposeFile:   composePath,
						ProjectName:   "app",
						SecurityGroup: sg,
						KeyID:         "fixture-key",
						Secret:        "fixture-secret",
					}
					return &engine.Engine{
						Config:       cfg,
						StateDir:     dir,
						Cloud:        cloud,
						Auth:         breakToken{},
						Deployer:     cloud,
						Stages:       cloud,
						SSHKeyLoader: func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil },
						SSHDial:      func(context.Context, string) error { return nil },
					}, nil
				}, "test")
				srv.SetStateDir(dir)
				if bound {
					srv.SetProjectPolicy(policy)
				}

				h := NewHTTPHandler(srv, HTTPOptions{BearerToken: testToken})
				ts := httptest.NewServer(h)
				defer ts.Close()
				defer h.Close()

				sid := httpInitSession(t, ts)
				baseArgs := map[string]any{"project_id": stateEast}

				// 1. Obtain initial preview and capture preview_token.
				prev, prevErr := httpSessionToolCall(t, ts, sid, "deploy", baseArgs)
				tok1, _ := prev["preview_token"].(string)
				if !prevErr || prev["status"] != "confirmation_required" || tok1 == "" {
					t.Fatalf("initial preview = %v (err=%t), want confirmation_required with preview_token", prev, prevErr)
				}

				// 2. Mutate effective deployment network configuration.
				tc.mutate(t, dir, cloud)

				// 3. Confirm with stale preview_token -> must require fresh consent with 0 resource POSTs.
				stale, staleErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{
					"project_id":    stateEast,
					"confirmed":     true,
					"preview_token": tok1,
				})
				tok2, _ := stale["preview_token"].(string)
				if !staleErr || stale["status"] != "confirmation_required" || stale["target_changed_since_consent"] != true || tok2 == "" || tok2 == tok1 {
					t.Fatalf("stale confirm = %v (err=%t), want confirmation_required target_changed_since_consent=true with fresh preview_token", stale, staleErr)
				}
				cloud.mu.Lock()
				fipBefore, vmBefore := cloud.fipCreates, cloud.vmCreates
				cloud.mu.Unlock()
				if fipBefore != 0 || vmBefore != 0 {
					t.Fatalf("stale confirm created cloud resources: fipCreates=%d vmCreates=%d, want 0", fipBefore, vmBefore)
				}

				// 4. Confirming with the refreshed preview_token proceeds with the updated network UUIDs.
				okAns, okErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{
					"project_id":    stateEast,
					"confirmed":     true,
					"preview_token": tok2,
				})
				if okErr || okAns["status"] != "ok" {
					t.Fatalf("fresh token confirm = %v (err=%t), want status=ok", okAns, okErr)
				}
				cloud.mu.Lock()
				fipAfter, vmAfter, req := cloud.fipCreates, cloud.vmCreates, cloud.req
				cloud.mu.Unlock()
				if fipAfter != 1 || vmAfter != 1 {
					t.Fatalf("fresh token confirm creates = (fip=%d, vm=%d), want (1, 1)", fipAfter, vmAfter)
				}
				if len(req.Interfaces) != 1 || req.Interfaces[0].SubnetID != tc.wantSubID || len(req.Interfaces[0].SecurityGroups) != 1 || req.Interfaces[0].SecurityGroups[0] != tc.wantSGID {
					t.Fatalf("CreateVM interfaces = %+v, want subnet=%s sg=%s", req.Interfaces, tc.wantSubID, tc.wantSGID)
				}
			})
		}
	}
}

func TestMCPDeploy_InitialApprovalHintMentionsPreviewTokenAndConfirmsOnFirstTry(t *testing.T) {
	const (
		zoneID  = "00000000-0000-4000-8000-000000000002"
		imageID = "00000000-0000-4000-8000-0000000000a1"
		subnetA = "00000000-0000-4000-8000-0000000000b1"
		sgA     = "00000000-0000-4000-8000-0000000000c1"
	)

	for _, bound := range []bool{false, true} {
		mode := "unrestricted"
		if bound {
			mode = "allow_project"
		}
		t.Run(mode+"/create", func(t *testing.T) {
			dir := t.TempDir()
			t.Chdir(dir)
			t.Setenv("HOME", dir)
			t.Setenv(config.EnvConfigDir, filepath.Join(dir, "cfg"))
			composePath := filepath.Join(dir, "docker-compose.yml")
			if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			cloud := &deployNetworkCloud{
				subnets: []*provision.Subnet{{ID: subnetA, Name: "default", AvailabilityZoneID: zoneID}},
				sgs:     []*provision.SecurityGroup{{ID: sgA, Name: "default", Default: true, AvailabilityZoneID: zoneID}},
			}
			policy := projectscope.New([]string{stateEast})
			srv := New(func(over map[string]any) (*engine.Engine, error) {
				project, _ := over["ProjectID"].(string)
				if project == "" {
					project = stateEast
				}
				if bound && !policy.Allows(project) {
					return nil, tools.ErrProjectNotAllowed
				}
				cfg := config.Config{
					ProjectID:   project,
					Region:      zoneID,
					ImageID:     imageID,
					Flavor:      "lowcost10-1-1",
					ComposeFile: composePath,
					ProjectName: "app",
					KeyID:       "fixture-key",
					Secret:      "fixture-secret",
				}
				return &engine.Engine{
					Config:       cfg,
					StateDir:     dir,
					Cloud:        cloud,
					Auth:         breakToken{},
					Deployer:     cloud,
					Stages:       cloud,
					SSHKeyLoader: func() ([]byte, string, error) { return []byte("k"), "ssh-ed25519 AAAA", nil },
					SSHDial:      func(context.Context, string) error { return nil },
				}, nil
			}, "test")
			srv.SetStateDir(dir)
			if bound {
				srv.SetProjectPolicy(policy)
			}

			h := NewHTTPHandler(srv, HTTPOptions{BearerToken: testToken})
			ts := httptest.NewServer(h)
			defer ts.Close()
			defer h.Close()

			sid := httpInitSession(t, ts)
			prev, prevErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast})
			tok, _ := prev["preview_token"].(string)
			approval, _ := prev["approval"].(string)
			if !prevErr || prev["status"] != "confirmation_required" || tok == "" {
				t.Fatalf("initial preview = %v (err=%t), want confirmation_required with preview_token", prev, prevErr)
			}
			if !strings.Contains(approval, "confirmed=true") || !strings.Contains(approval, "preview_token") {
				t.Fatalf("initial deploy approval = %q, want both confirmed=true and preview_token", approval)
			}
			if approval != approvalNoteDeployPreview {
				t.Fatalf("initial deploy approval = %q, want approvalNoteDeployPreview", approval)
			}

			// Repeat with unchanged params + confirmed=true + returned preview_token:
			// consent must pass on the first attempt without target_changed_since_consent.
			okAns, okErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{
				"project_id":    stateEast,
				"confirmed":     true,
				"preview_token": tok,
			})
			if okErr || okAns["status"] != "ok" || okAns["target_changed_since_consent"] != nil {
				t.Fatalf("confirmed deploy = %v (err=%t), want status=ok on first try", okAns, okErr)
			}
			cloud.mu.Lock()
			fipAfter, vmAfter := cloud.fipCreates, cloud.vmCreates
			cloud.mu.Unlock()
			if fipAfter != 1 || vmAfter != 1 {
				t.Fatalf("confirmed deploy creates = (fip=%d, vm=%d), want (1, 1)", fipAfter, vmAfter)
			}
		})

		t.Run(mode+"/update", func(t *testing.T) {
			w := deploymentWorld(t, bound)
			rec := localVM("vm-u1", stateEast)
			rec.ComposePath = w.file
			w.save(rec)

			h := NewHTTPHandler(w.server, HTTPOptions{BearerToken: testToken})
			ts := httptest.NewServer(h)
			defer ts.Close()
			defer h.Close()

			sid := httpInitSession(t, ts)
			prev, prevErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{"project_id": stateEast})
			tok, _ := prev["preview_token"].(string)
			approval, _ := prev["approval"].(string)
			if !prevErr || prev["status"] != "confirmation_required" || tok == "" {
				t.Fatalf("initial update preview = %v (err=%t), want confirmation_required with preview_token", prev, prevErr)
			}
			if !strings.Contains(approval, "confirmed=true") || !strings.Contains(approval, "preview_token") {
				t.Fatalf("initial update deploy approval = %q, want both confirmed=true and preview_token", approval)
			}
			if approval != approvalNoteDeployPreview {
				t.Fatalf("initial update deploy approval = %q, want approvalNoteDeployPreview", approval)
			}

			okAns, okErr := httpSessionToolCall(t, ts, sid, "deploy", map[string]any{
				"project_id":    stateEast,
				"confirmed":     true,
				"preview_token": tok,
			})
			if okErr || okAns["status"] != "ok" || okAns["target_changed_since_consent"] != nil {
				t.Fatalf("confirmed update deploy = %v (err=%t), want status=ok on first try", okAns, okErr)
			}
			if got := len(w.backends[stateEast].connections); got == 0 {
				t.Fatalf("confirmed update deploy connections = %d, want > 0", got)
			}
		})
	}
}
