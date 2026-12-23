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
	"net/http"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type mixedPreviewCloud struct {
	provision.CloudAPI
	reads *atomic.Int32
	err   error
}

func (c mixedPreviewCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	c.reads.Add(1)
	return []*provision.SGRule{{ID: "external", IPProtocol: "tcp", Direction: "ingress", PortRange: "80:80", Description: "private cloud text"}}, c.err
}

func TestD13_TargetedDestroyPortRulesInHumanPreview(t *testing.T) {
	w := withParityWorld(t)
	_, done := recordDeployment(t, w)
	t.Cleanup(done)
	path := state.DefaultPath(w.dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	const sg = "00000000-0000-0000-0000-0000000000c1"
	d := sf.ActiveDeployment()
	d.SecurityGroupID = sg
	d.OpenedRules = []state.SGRule{
		{ID: "rule-80", SecurityGroupID: sg, Port: "80/tcp"},
		{ID: "rule-443", SecurityGroupID: sg, Port: "443/tcp"},
	}
	sf.UpsertDeployment(state.DeploymentRecord{ID: "other", VMID: parityStoppedVM, Status: "running",
		ProjectID: pvProject, SecurityGroupID: sg, SecurityGroupPorts: []string{"443/tcp"}})
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	want := []string{`delete rule "rule-80" (port 80) in security group "` + sg + `"`,
		`keep port 443 in security group "` + sg + `" (still needed by deployment "other")`}
	server := newParityServer()
	deploy := stdioDetails(t, server, "deploy", map[string]any{})
	ports, ok := deploy["port_rules"].(map[string]any)
	if !ok || ports["status"] == nil || ports["source"] == nil || ports["rules"] == nil || ports["lines"] == nil {
		t.Fatalf("D13 deploy port_rules object: %v", deploy)
	}
	for _, target := range []struct{ key, value string }{{"vm_id", parityVM}, {"name", "web"}} {
		t.Run(target.key, func(t *testing.T) {
			resp := stdioDetails(t, server, "destroy", map[string]any{target.key: target.value})
			if !reflect.DeepEqual(resp["port_rules"], []any{want[0], want[1]}) {
				t.Fatalf("D13 targeted destroy port_rules array: %v", resp)
			}
			lines := strings.Join(toolPreview("destroy", resp).Lines, "\n")
			newProcess()
			code, out, errOut := runCLI(t, "", "tools", "call", "destroy", "--arg", target.key+"="+target.value, "--dry-run")
			if code != 0 {
				t.Fatalf("D13 targeted destroy dry run: %d, %s", code, errOut)
			}
			for _, line := range want {
				encoded, err := json.Marshal(line)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(lines, string(encoded)) {
					t.Errorf("D13 toolPreview missing %q: %s", encoded, lines)
				}
				if !strings.Contains(out, string(encoded)) {
					t.Errorf("D13 human dry run missing %q: %s", encoded, out)
				}
			}
		})
	}
}

func TestDeployPreviewShowsUnrecognizedPortRulesVerbatim(t *testing.T) {
	for _, raw := range []any{
		[]string{"unrecognized rule"},
		map[string]any{"status": "future_status", "rules": []any{}},
		map[string]any{"status": "checked", "rules": "unexpected field type"},
	} {
		resp := map[string]any{"port_rules": raw}
		if got, want := toolPreview("deploy", resp).Lines, argLines(resp); !reflect.DeepEqual(got, want) {
			t.Errorf("lost port_rules in the human preview: %v, want %v", got, want)
		}
	}
}

func TestD6_D13_D14_DeployPortPlanAcrossCLIAndMCP(t *testing.T) {
	withParityWorld(t)
	saveProfile(t, "agent", pvProject)
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n    ports: [\"443:443\",\"80:80\"]\n")
	original := toolEngine
	var reads atomic.Int32
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := original(o)
		if err == nil {
			e.Cloud = mixedPreviewCloud{CloudAPI: e.Cloud, reads: &reads}
		}
		return e, err
	}
	t.Cleanup(func() { toolEngine = original })
	mcp := stdioDetails(t, newParityServer(), "deploy", map[string]any{})
	p, ok := mcp["port_rules"].(map[string]any)
	want := []any{map[string]any{"port": "80/tcp", "action": "reuse", "destroy_action": "keep"}, map[string]any{"port": "443/tcp", "action": "create"}}
	if !ok || reads.Load() != 1 || !reflect.DeepEqual(p["rules"], want) || p["status"] != "checked" || p["source"] != "0.0.0.0/0" ||
		!reflect.DeepEqual(mcp["open_ports"], []any{float64(80), float64(443)}) || mcp["open_udp_ports"] != nil {
		t.Fatalf("D6/D13/D14 MCP reads=%d details=%v", reads.Load(), mcp)
	}
	for _, args := range [][]string{{"deploy", "--dry-run", "--json", "--profile", "agent"}, {"tools", "call", "deploy", "--dry-run", "--json"}} {
		before := reads.Load()
		newProcess()
		code, out, errOut := runCLI(t, "", args...)
		got, ok := dryRunDetails(out)
		if !ok || code != 0 || reads.Load() != before+1 || !reflect.DeepEqual(got["port_rules"], p) || strings.Contains(out, "private cloud text") {
			t.Fatalf("D6/D13/D14 %v: exit %d, reads %d, %s %s", args, code, reads.Load()-before, out, errOut)
		}
	}

	e, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	var out, errOut bytes.Buffer
	e.Printer = output.NewWithWriters(&out, &errOut, output.ModeJSON, false)
	before := reads.Load()
	err = e.Deploy(context.Background(), engine.DeployOptions{ComposeFile: e.Config.ComposeFile, Region: e.Config.Region, DryRun: true})
	direct, ok := dryRunDetails(out.String())
	if err != nil || !ok || reads.Load() != before+1 || !reflect.DeepEqual(direct["port_rules"], p) {
		t.Fatalf("D13/D14 direct engine, reads %d: %v %s", reads.Load()-before, err, out.String())
	}

	savedTTY, savedIn := confirm.StdinIsTTY, confirm.Stdin
	confirm.StdinIsTTY = func() bool { return true }
	t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = savedTTY, savedIn; i18n.SetLang("en") })
	for _, tc := range []struct{ lang, add, keep string }{{"en", "create ingress rules for 443/tcp", "Destroy will keep them."}, {"ru", "создаст входящие правила для 443/tcp", "Destroy сохранит их."}} {
		t.Setenv("EVO_LANG", tc.lang)
		i18n.SetLang(tc.lang)
		confirm.Stdin = strings.NewReader("n\n")
		before := reads.Load()
		newProcess()
		_, _, errOut := runCLI(t, "", "deploy")
		q := strings.LastIndex(errOut, strings.TrimSpace(confirm.Prompt()))
		if q < 0 || !strings.Contains(errOut[:q], tc.add) || !strings.Contains(errOut[:q], tc.keep) || reads.Load() != before+1 {
			t.Fatalf("D6/D13/D14 %s consent, reads %d: %s", tc.lang, reads.Load()-before, errOut)
		}
	}
}

func TestDeployPortReasonParity(t *testing.T) {
	const canary = "FOREIGN_PROJECT_CANARY"
	const body = "raw API error AUTH_FAILED 403 " + canary
	for _, tc := range []struct {
		name, reason string
		update       bool
		err          error
	}{
		{"create cloud failure", "cloud_read_failed", false, errors.New(body)},
		{"update permission denied", "auth_or_permission", true, fmt.Errorf("list: %w", clerrors.New(clerrors.CodeAuthFailed, body, ""))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := withParityWorld(t)
			saveProfile(t, "agent", pvProject)
			t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
			t.Setenv("CLOUDRU_SECRET", fakeSecret)
			if tc.update {
				_, done := recordDeployment(t, w)
				t.Cleanup(done)
				path := state.DefaultPath(w.dir)
				sf, err := state.Read(path)
				if err != nil {
					t.Fatal(err)
				}
				sf.ActiveDeployment().SecurityGroupID = "00000000-0000-0000-0000-0000000000c1"
				if err := state.Write(path, sf); err != nil {
					t.Fatal(err)
				}
			} else {
				writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n    ports: [\"80:80\"]\n")
			}
			var reads atomic.Int32
			original := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := original(o)
				if err == nil {
					e.Cloud = mixedPreviewCloud{CloudAPI: e.Cloud, reads: &reads, err: tc.err}
				}
				return e, err
			}
			t.Cleanup(func() { toolEngine = original })
			check := func(text string) {
				t.Helper()
				if strings.Contains(text, canary) || strings.Contains(text, "raw API error") || strings.Contains(text, "private cloud text") {
					t.Fatalf("leaked cloud data: %s", text)
				}
				if writes := w.rt.takeWrites(); len(writes) != 0 {
					t.Fatalf("preview wrote to cloud: %v", writes)
				}
			}
			raw := stdioRaw(t, newParityServer(), "deploy", map[string]any{})
			check(string(raw))
			mcp := toolTextDetails(t, "deploy", raw)
			p, ok := mcp["port_rules"].(map[string]any)
			if !ok || reads.Load() != 1 || p["status"] != "not_checked" || p["reason"] != tc.reason || !reflect.DeepEqual(p["rules"], []any{}) || mcp["update"] != tc.update {
				t.Fatalf("MCP preview %v, reads %d", mcp, reads.Load())
			}
			for _, args := range [][]string{{"deploy", "--dry-run", "--profile", "agent"}, {"tools", "call", "deploy", "--dry-run"}} {
				newProcess()
				before := reads.Load()
				code, out, stderr := runCLI(t, "", append(args, "--json")...)
				check(out + stderr)
				got, ok := dryRunDetails(out)
				if !ok || code != 0 || !reflect.DeepEqual(got["port_rules"], p) || reads.Load() != before+1 {
					t.Fatalf("%v exit %d, reads %d: %s %s", args, code, reads.Load()-before, out, stderr)
				}
				newProcess()
				code, out, stderr = runCLI(t, "", args...)
				check(out + stderr)
				if code != 0 || !strings.Contains(out+stderr, tc.reason) {
					t.Fatalf("human %v exit %d: %s %s", args, code, out, stderr)
				}
			}
		})
	}
}

func TestDeployPortForeignProjectRefusal(t *testing.T) {
	w := withParityWorld(t)
	_, done := recordDeployment(t, w)
	t.Cleanup(done)
	const canary = "FOREIGN_PROJECT_CANARY"
	path := state.DefaultPath(w.dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	d := sf.ActiveDeployment()
	d.ID, d.ProjectID, d.VMID, d.VMName, d.SecurityGroupID = canary, canary, canary, canary, canary
	for _, tc := range []struct {
		status, reason string
		exit           int
	}{
		{"running", "CONFIG_INVALID", 2},
		{"destroying", "VM_PROVISION_FAILED", 1},
		{"error", "VM_PROVISION_FAILED", 1},
	} {
		d.Status = tc.status
		if err := state.Write(path, sf); err != nil {
			t.Fatal(err)
		}
		newProcess()
		code, out, stderr := runCLI(t, "", "deploy", "--dry-run", "--json")
		if code != tc.exit || !strings.Contains(out+stderr, tc.reason) || strings.Contains(out+stderr, canary) || len(w.rt.takeWrites()) != 0 {
			t.Fatalf("foreign %s: exit %d: %s %s", tc.status, code, out, stderr)
		}
	}
}

// Route the list through the real Compute adapter, including error decoding
// and HTTP retries. The default previewCloud supplies a successful group.
type portGroupHTTPCloud struct{ parityCloud }

func (c portGroupHTTPCloud) ListSecurityGroups(ctx context.Context, project string) ([]*provision.SecurityGroup, error) {
	return c.previewCloud.CloudAPI.ListSecurityGroups(ctx, project)
}

func TestDeployPortGroupListHTTPParity(t *testing.T) {
	const body = `{"message":"FOREIGN_PROJECT_CANARY_3013","detail":"RAW_CLOUD_SECRET_BODY_3013"}`
	for _, tc := range []struct {
		status   int
		reason   string
		liveExit int
	}{
		{http.StatusForbidden, "auth_or_permission", clerrors.ExitAuth},
		{http.StatusInternalServerError, "cloud_read_failed", clerrors.ExitAPI},
		{http.StatusServiceUnavailable, "cloud_read_failed", clerrors.ExitAPI},
	} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			w := withParityWorld(t)
			t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
			t.Setenv("CLOUDRU_SECRET", fakeSecret)
			writeFile(t, "docker-compose.yml", "services:\n  web:\n    image: nginx\n    ports: [\"80:80\"]\n")
			original := toolEngine
			toolEngine = func(o map[string]any) (*engine.Engine, error) {
				e, err := original(o)
				if err == nil {
					e.Cloud = portGroupHTTPCloud{e.Cloud.(parityCloud)}
				}
				return e, err
			}
			t.Cleanup(func() { toolEngine = original })
			var reads atomic.Int32
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/api/v1/security-groups" && r.URL.Query().Get("project_id") == pvProject {
					reads.Add(1)
					return contractRT{status: tc.status, body: body}.RoundTrip(r)
				}
				if strings.HasSuffix(r.URL.Path, "/rules") {
					t.Error("read rules without selecting a security group")
				}
				return nil, nil
			}
			check := func(surface, text string) int32 {
				t.Helper()
				if strings.Contains(text, "FOREIGN_PROJECT_CANARY") || strings.Contains(text, "RAW_CLOUD_SECRET_BODY") {
					t.Errorf("%s leaked the group list error body", surface)
				}
				if writes := w.rt.takeWrites(); len(writes) != 0 {
					t.Errorf("%s wrote to the cloud: %v", surface, writes)
				}
				return reads.Swap(0)
			}
			raw := stdioRaw(t, newParityServer(), "deploy", map[string]any{})
			wantReads := check("MCP", string(raw))
			mcp := toolTextDetails(t, "deploy", raw)
			ports, ok := mcp["port_rules"].(map[string]any)
			if wantReads == 0 || !ok || ports["status"] != "not_checked" || ports["reason"] != tc.reason || !reflect.DeepEqual(ports["rules"], []any{}) {
				t.Fatalf("MCP group reads %d, port_rules %v", wantReads, ports)
			}
			newProcess()
			code, out, stderr := runCLI(t, "", "deploy", "--dry-run", "--json")
			got, ok := dryRunDetails(out)
			if n := check("CLI JSON", out+stderr); code != 0 || !ok || n != wantReads || !reflect.DeepEqual(got["port_rules"], ports) {
				t.Errorf("CLI JSON exit %d, reads %d (MCP %d), port_rules %v", code, n, wantReads, got["port_rules"])
			}
			newProcess()
			code, out, stderr = runCLI(t, "", "deploy", "--dry-run")
			if n := check("CLI text", out+stderr); code != 0 || n != wantReads || !strings.Contains(out+stderr, "not checked") || !strings.Contains(out+stderr, tc.reason) {
				t.Errorf("CLI text exit %d, reads %d (MCP %d), expected unchecked preview with %s", code, n, wantReads, tc.reason)
			}
			// Outside dry-run the same read must still stop deployment
			// before consent, with the original exit code and no API body.
			newProcess()
			code, out, stderr = runCLI(t, "", "deploy", "--json")
			if n := check("live CLI", out+stderr); code != tc.liveExit || n != wantReads {
				t.Errorf("live CLI exit %d (want %d), reads %d (want %d)", code, tc.liveExit, n, wantReads)
			}
		})
	}
}
