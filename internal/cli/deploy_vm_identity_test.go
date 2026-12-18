// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// A single response for another VM is fatal, even if a retry would return
// the right card. Exercise each read from the preview through the last
// interface check, with and without a recorded address.
func TestDeployUpdate_HTTPVMIdentityBeforeWrites(t *testing.T) {
	for _, surface := range []string{i18n.RU, i18n.EN, "json", "mcp"} {
		for _, held := range []bool{false, true} {
			reads := int32(6)
			if held {
				// The legacy record also needs its name and a running
				// state. Each held address snapshot checks the IP and
				// interface. MCP verifies the redeemed preview separately.
				reads = 10
				if surface == "mcp" {
					reads = 12
				}
			}
			for swap := int32(1); swap <= reads; swap++ {
				t.Run(fmt.Sprintf("%s/held=%t/read=%d", surface, held, swap), func(t *testing.T) {
					checkDeployVMIdentity(t, surface, held, swap)
				})
			}
		}
	}
}

func checkDeployVMIdentity(t *testing.T, surface string, held bool, swap int32) {
	const otherID = "00000000-0000-4000-8000-000000009992"
	world := withParityWorld(t)
	path := filepath.Join(world.dir, "docker-compose.yml")
	writeFile(t, path, "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"8080:80\"\n")
	rt := &httpBindingRoundTripper{
		vmID: parityVM, vmName: "evo-web", primaryIface: "iface-web",
		fipID: parityRecordedFIP, fipIP: "203.0.113.82",
	}
	rec := state.DeploymentRecord{
		ID: rt.vmID, VMID: rt.vmID, VMName: rt.vmName, ProjectID: pvProject,
		Region: pvZone, SecurityGroupID: "sg-web", Status: "provisioned",
		SSHUser: "user1", ComposeHash: "old",
	}
	if held {
		// The legacy record needs both its name lookup and its first
		// activity poll to reach the identity check on a busy runner.
		base := toolEngine
		toolEngine = func(opts map[string]any) (*engine.Engine, error) {
			e, err := base(opts)
			if err == nil {
				e.Timings.StatusRefreshTimeout = 5 * time.Second
				e.Timings.VMPollTimeout = 5 * time.Second
			}
			return e, err
		}
		t.Cleanup(func() { toolEngine = base })
		rec.VMName, rec.Status = "", "creating"
		rec.FloatingIPID = rt.fipID
		rec.VMIP = rt.fipIP
		rt.fipGetResp = func(int32) (int, any) {
			return http.StatusOK, map[string]any{
				"id": rt.fipID, "state": "in_use", "interface": map[string]any{"id": rt.primaryIface},
			}
		}
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(rec)
	if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
		t.Fatal(err)
	}
	rt.vmDetailResp = func(n int32) (int, any) {
		id := rt.vmID
		if n == swap {
			id = otherID
		}
		iface := map[string]any{"id": rt.primaryIface, "primary": true, "type": "regular", "state": "created"}
		if held {
			iface["floating_ip"] = map[string]any{"id": rt.fipID, "ip_address": rt.fipIP, "state": "in_use"}
		}
		return http.StatusOK, map[string]any{"id": id, "name": rt.vmName, "state": "active", "interfaces": []any{iface}}
	}
	installHTTPRoundTripper(t, roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet {
			t.Errorf("unexpected mutation: %s %s", r.Method, r.URL.Path)
		}
		return rt.RoundTrip(r)
	}))
	if surface == "mcp" {
		srv := newBoundParityMCP(t)
		args := map[string]any{"compose_file": path, "project_id": pvProject}
		ans, raw, isErr := callHTTPMCPTool(t, srv, "deploy", args)
		if ans["status"] == "confirmation_required" {
			args["confirmed"] = true
			args["preview_token"] = ans["preview_token"]
			ans, raw, isErr = callHTTPMCPTool(t, srv, "deploy", args)
		}
		if !isErr || ans["reason"] != clerrors.CodeAPIError || ans["target_changed_since_consent"] != nil {
			t.Errorf("MCP isError=%t, want API_ERROR without a new prompt: %s", isErr, raw)
		}
	} else {
		args := []string{"deploy", "--yes"}
		if surface == "json" {
			args = append(args, "--json")
		} else {
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(surface)
			t.Setenv("EVO_LANG", surface)
		}
		newProcess()
		code, out, errOut := runCLI(t, "", args...)
		if code != clerrors.ExitAPI {
			t.Errorf("CLI exit=%d, want %d\nstdout=%s\nstderr=%s", code, clerrors.ExitAPI, out, errOut)
		} else if surface == "json" {
			if env := parseLastJSONLine(t, errOut); env.Error.Reason != clerrors.CodeAPIError {
				t.Errorf("CLI reason=%q, want API_ERROR", env.Error.Reason)
			}
		} else {
			want := i18n.T("VM detail response returned ID", "ответ с данными ВМ вернул ID")
			if !strings.Contains(errOut, want) || !strings.Contains(errOut, otherID) {
				t.Errorf("CLI missing localized VM mismatch: %s", errOut)
			}
		}
	}
	if n := rt.vmDetailCalls.Load(); n != swap {
		t.Errorf("VM reads=%d, want immediate refusal at %d", n, swap)
	}
	rt.assertZeroMutations(t, surface)
}

// An outstanding address receipt prompts a fresh preview even for a
// directly confirmed call. A conflicting VM card must stop that preview.
func TestDeployUpdate_HTTPVMIdentityDuringAddressQuestion(t *testing.T) {
	world := withParityWorld(t)
	path := filepath.Join(world.dir, "docker-compose.yml")
	writeFile(t, path, "services:\n  web:\n    image: nginx:1.27\n")
	rt := &httpBindingRoundTripper{vmID: parityVM, vmName: "evo-web"}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID: rt.vmID, VMID: rt.vmID, VMName: rt.vmName, ProjectID: pvProject,
		Region: pvZone, Status: "provisioned", SSHUser: "user1", ComposeHash: "old",
	})
	sf.LostFloatingIPs = []state.LostFloatingIP{{
		Name: "fip-" + rt.vmID, VMID: rt.vmID, VMName: rt.vmName, ProjectID: pvProject, Attempt: "lost-address",
	}}
	if err := state.Write(state.DefaultPath(world.dir), sf); err != nil {
		t.Fatal(err)
	}
	rt.vmDetailResp = func(n int32) (int, any) {
		id := rt.vmID
		if n == 3 {
			id = "00000000-0000-4000-8000-000000009992"
		}
		return http.StatusOK, map[string]any{"id": id, "name": rt.vmName, "state": "active"}
	}
	installHTTPRoundTripper(t, rt)
	args := map[string]any{"compose_file": path, "project_id": pvProject, "confirmed": true}
	reg := tools.New(toolEngine)
	reg.SetStateDir(world.dir)
	deploy, _ := reg.Lookup("deploy")
	raw, isErr := deploy.Handler(context.Background(), args)
	var ans map[string]any
	if !isErr || json.Unmarshal([]byte(raw), &ans) != nil || ans["reason"] != clerrors.CodeAPIError || rt.vmDetailCalls.Load() != 3 {
		t.Errorf("isError=%t, VM reads=%d, want API_ERROR at third read: %s", isErr, rt.vmDetailCalls.Load(), raw)
	}
	rt.assertZeroMutations(t, "address question")
}
