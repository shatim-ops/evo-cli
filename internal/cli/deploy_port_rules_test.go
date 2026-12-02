// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type mixedPreviewCloud struct {
	provision.CloudAPI
	reads *atomic.Int32
}

func (c mixedPreviewCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	c.reads.Add(1)
	return []*provision.SGRule{{ID: "external", IPProtocol: "tcp", Direction: "ingress", PortRange: "80:80", Description: "private cloud text"}}, nil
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
			e.Cloud = mixedPreviewCloud{e.Cloud, &reads}
		}
		return e, err
	}
	t.Cleanup(func() { toolEngine = original })
	mcp := stdioDetails(t, parityServers(t).stdio, "deploy", map[string]any{})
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
