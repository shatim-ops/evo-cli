// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type cliTwoVMGetErrCloud struct {
	previewCloud
	listedVM *provision.VM
	getErr   error
}

func (c cliTwoVMGetErrCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.listedVM == nil {
		return nil, nil
	}
	return []*provision.VM{c.listedVM}, nil
}

func (c cliTwoVMGetErrCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.listedVM != nil && id == c.listedVM.ID {
		return c.listedVM, nil
	}
	return nil, c.getErr
}

// End-to-end CLI and real `evo mcp` regression test for targeted destroy when
// GetVM fails with a non-404 error in a project with two recorded VMs.
func TestDestroyTargeted_CLIAndMCP_TwoVMs_GetVMFailure(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		dirVMID    = "0000a1a1-0000-4000-8000-000000000011"
		targetVMID = "0000a1a1-0000-4000-8000-000000000022"
	)

	dir := t.TempDir()
	t.Chdir(dir)
	isolateHome(t)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)

	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           "dep-dir",
		ProjectID:    pvProject,
		VMID:         dirVMID,
		VMName:       "dir-vm",
		VMIP:         "203.0.113.11",
		FloatingIPID: "fip-11",
		Status:       "running",
	})
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:           "dep-target",
		ProjectID:    pvProject,
		VMID:         targetVMID,
		VMName:       "target-vm",
		VMIP:         "203.0.113.22",
		FloatingIPID: "fip-22",
		Status:       "running",
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	withCloud(t, cliTwoVMGetErrCloud{
		listedVM: &provision.VM{ID: dirVMID, Name: "dir-vm", Status: "running"},
		getErr:   clerrors.New(clerrors.CodeAPIError, "compute API 500: temporary outage", ""),
	})

	for _, releaseIP := range []bool{false, true} {
		flag := fmt.Sprintf("--release-ip=%t", releaseIP)
		var cliJSONHints = map[string]string{}
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(fmt.Sprintf("CLI_%s_%s", lang, flag), func(t *testing.T) {
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				newProcess()
				code, _, stderr := runCLI(t, "", "vm", "delete", targetVMID, flag, "--yes")
				if code == 0 {
					t.Fatalf("expected non-zero exit, got 0 (stderr=%q)", stderr)
				}
				wantCmd := fmt.Sprintf("evo vm delete '%s' %s", targetVMID, flag)
				if !strings.Contains(stderr, wantCmd) {
					t.Errorf("CLI stderr missing %q:\n%s", wantCmd, stderr)
				}
				if strings.Contains(stderr, "evo destroy") {
					t.Errorf("CLI stderr must not recommend untargeted evo destroy:\n%s", stderr)
				}
			})

			t.Run(fmt.Sprintf("CLI_JSON_%s_%s", lang, flag), func(t *testing.T) {
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)
				newProcess()
				code, stdout, stderr := runCLI(t, "", "vm", "delete", targetVMID, flag, "--yes", "--json")
				if code == 0 || stdout != "" {
					t.Fatalf("CLI --json: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
				}
				var envelope struct {
					Error output.ErrorBody `json:"error"`
				}
				if err := json.Unmarshal([]byte(stderr), &envelope); err != nil {
					t.Fatalf("CLI --json decode stderr %q: %v", stderr, err)
				}
				if envelope.Error.Reason != clerrors.CodeAPIError {
					t.Errorf("CLI --json reason = %q, want %s", envelope.Error.Reason, clerrors.CodeAPIError)
				}
				wantCmd := fmt.Sprintf("evo vm delete '%s' %s", targetVMID, flag)
				if !strings.Contains(envelope.Error.Hint, wantCmd) {
					t.Errorf("CLI --json hint missing CLI recovery %q: %q", wantCmd, envelope.Error.Hint)
				}
				if strings.Contains(envelope.Error.Hint, "evo destroy") || strings.Contains(envelope.Error.Hint, "Call destroy with") {
					t.Errorf("CLI --json hint must keep targeted CLI recovery: %q", envelope.Error.Hint)
				}
				if hasCyrillicText(envelope.Error.Hint) {
					t.Errorf("CLI --json hint must stay in English: %q", envelope.Error.Hint)
				}
				cliJSONHints[lang] = envelope.Error.Hint
			})
		}

		t.Run(fmt.Sprintf("RealMCP_releaseIP_%t", releaseIP), func(t *testing.T) {
			prevBase := httpretry.DefaultBase
			httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				jsonResp := func(status int, body string) *http.Response {
					return &http.Response{
						StatusCode: status,
						Header:     http.Header{"Content-Type": {"application/json"}},
						Body:       io.NopCloser(strings.NewReader(body)),
						Request:    r,
					}
				}
				switch {
				case strings.HasSuffix(r.URL.Path, "/auth/token"):
					return jsonResp(http.StatusOK, `{"access_token":"fixture-iam-token-destroy-targeted","expires_in":3600}`), nil
				case r.URL.Path == "/api/v1/vms":
					return jsonResp(http.StatusOK, `{"total":1,"items":[{"id":"`+dirVMID+`","name":"dir-vm","state":"running"}]}`), nil
				case r.URL.Path == "/api/v1/vms/"+targetVMID:
					return jsonResp(http.StatusInternalServerError, `{"message":"temporary outage"}`), nil
				default:
					return jsonResp(http.StatusNotFound, `{"message":"unexpected `+r.URL.Path+`"}`), nil
				}
			})
			t.Cleanup(func() { httpretry.DefaultBase = prevBase })

			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			newProcess()
			reqBytes, err := json.Marshal(map[string]any{
				"jsonrpc": "2.0",
				"id":      1,
				"method":  "tools/call",
				"params": map[string]any{
					"name": "destroy",
					"arguments": map[string]any{
						"vm_id":      targetVMID,
						"release_ip": releaseIP,
						"confirmed":  true,
					},
				},
			})
			if err != nil {
				t.Fatal(err)
			}
			code, stdout, stderr := runCLI(t, stdioInit+string(reqBytes)+"\n", "mcp")
			if code != 0 {
				t.Fatalf("evo mcp exit=%d stderr=%q", code, stderr)
			}
			var raw string
			for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
				if strings.Contains(line, `"id":1`) {
					raw = line
					break
				}
			}
			if raw == "" {
				t.Fatalf("missing id:1 in stdout=%q stderr=%q", stdout, stderr)
			}
			ans, _ := roDecode(t, []byte(raw))
			if !ans.isErr {
				t.Fatalf("expected tool error, got %s", raw)
			}
			var fields map[string]any
			if err := json.Unmarshal([]byte(ans.text), &fields); err != nil {
				t.Fatal(err)
			}
			hint, _ := fields["hint"].(string)
			wantTarget := fmt.Sprintf("vm_id=%q, release_ip=%t", targetVMID, releaseIP)
			if !strings.Contains(hint, wantTarget) {
				t.Errorf("MCP hint = %q, want %q", hint, wantTarget)
			}
			if !strings.Contains(hint, "Get the person's approval before confirming it.") {
				t.Errorf("MCP hint missing approval caveat: %q", hint)
			}
			if strings.Contains(hint, "evo destroy") || strings.Contains(fmt.Sprint(fields["error"]), "evo destroy") {
				t.Errorf("MCP response must not suggest evo destroy: %s", ans.text)
			}
		})

		if cliJSONHints[i18n.RU] != cliJSONHints[i18n.EN] {
			t.Errorf("release_ip=%t: CLI --json hint differs by EVO_LANG: ru=%q en=%q", releaseIP, cliJSONHints[i18n.RU], cliJSONHints[i18n.EN])
		}
	}
}

type invalidCreatingIDCloud struct {
	previewCloud
	vmID   string
	listed []*provision.VM
}

func (c invalidCreatingIDCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return c.listed, nil
}

func (c invalidCreatingIDCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	return &provision.VM{ID: c.vmID, Name: req.Name, Status: "creating"}, nil
}

func (c invalidCreatingIDCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Name: "web", Status: "creating"}, nil
}

func (c invalidCreatingIDCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func (c invalidCreatingIDCloud) ListImagesInProject(context.Context, string) ([]*provision.Image, error) {
	return nil, nil
}

// End-to-end CLI and real `evo mcp` regression test for non-UUID VM IDs
// returned during `provision` and `deploy_apply` (wait=false / status=creating).
func TestCreatingInvalidVMID_CLIAndMCP_NoCarriedConsent(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		invalidID = "invalid-id"
		planID    = "plan-0123456789ab"
	)

	dir := t.TempDir()
	t.Chdir(dir)
	isolateHome(t)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
	withCloud(t, invalidCreatingIDCloud{vmID: invalidID})

	// 1. CLI `evo vm create` with --wait=false in RU.
	t.Run("CLI_RU_vm_create", func(t *testing.T) {
		t.Setenv("EVO_LANG", i18n.RU)
		i18n.SetLang(i18n.RU)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "vm", "create", "web", "--no-public-ip", "--wait=false", "--yes", "--image", "Ubuntu 22.04", "--region", pvZone, "--flavor", "lowcost10-2-4", "--meta", "public_key="+vmCreateOwnerKey)
		if code != 0 {
			t.Fatalf("evo vm create exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		combined := stdout + "\n" + stderr
		if !strings.Contains(combined, "evo vm list") || !strings.Contains(strings.ToLower(combined), "спросите человека") {
			t.Errorf("CLI RU vm create must direct to evo vm list and ask the person:\n%s", combined)
		}
		if !strings.Contains(combined, "в текущем проекте") || strings.Contains(strings.ToLower(combined), "в другом проекте") {
			t.Errorf("CLI RU vm create must scope vm list to current project:\n%s", combined)
		}
		for _, forbidden := range []string{"команда продолжит эту ВМ", "не создаст вторую", "вторую не создаст"} {
			if strings.Contains(combined, forbidden) {
				t.Errorf("CLI RU vm create must not contain %q:\n%s", forbidden, combined)
			}
		}
	})

	installInvalidVMHTTP := func(t *testing.T, listedJSON string) {
		t.Helper()
		prevBase := httpretry.DefaultBase
		httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			jsonResp := func(status int, body string) *http.Response {
				return &http.Response{
					StatusCode: status,
					Header:     http.Header{"Content-Type": {"application/json"}},
					Body:       io.NopCloser(strings.NewReader(body)),
					Request:    r,
				}
			}
			switch {
			case strings.HasSuffix(r.URL.Path, "/auth/token"):
				return jsonResp(http.StatusOK, `{"access_token":"fixture-iam-token-invalid-vm","expires_in":3600}`), nil
			case r.URL.Path == "/api/v1/availability-zones":
				return jsonResp(http.StatusOK, `{"items":[{"id":"`+pvZone+`","name":"ru.AZ-1"}]}`), nil
			case r.URL.Path == "/api/v1/flavors":
				return jsonResp(http.StatusOK, `{"total":1,"items":[{"id":"`+pvFlavor+`","name":"lowcost10-2-4","cpu":2,"ram":4,"availability_zones":[{"availability_zone_id":"`+pvZone+`","availability_zone_name":"ru.AZ-1","enabled":true}]}]}`), nil
			case r.URL.Path == "/api/v1/images":
				return jsonResp(http.StatusOK, `{"total":1,"items":[{"id":"`+pvImage+`","name":"Ubuntu 22.04"}]}`), nil
			case r.URL.Path == "/api/v1/images/"+pvImage:
				return jsonResp(http.StatusOK, `{"id":"`+pvImage+`","name":"Ubuntu 22.04","min_disk":20,"image_metadata":[{"name":"public_key","field_type":"public_key","mandatory_group":"authentication"}]}`), nil
			case r.URL.Path == "/api/v1/disk-types":
				return jsonResp(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000e6","name":"SSD"}]}`), nil
			case r.URL.Path == "/api/v1/subnets":
				return jsonResp(http.StatusOK, `{"items":[{"id":"00000000-0000-0000-0000-0000000000d1","name":"Default_ru.AZ-1","availability_zone_id":"`+pvZone+`","default":true}]}`), nil
			case r.URL.Path == "/api/v1/security-groups":
				return jsonResp(http.StatusOK, `{"total":1,"items":[{"id":"00000000-0000-0000-0000-0000000000c1","name":"SSH-access_ru.AZ-1","availability_zone_id":"`+pvZone+`","default":true}]}`), nil
			case r.URL.Path == "/api/v1/floating-ips":
				return jsonResp(http.StatusOK, `{"items":[]}`), nil
			case r.URL.Path == "/api/v1/vms" && r.Method == http.MethodGet:
				if listedJSON == "" {
					return jsonResp(http.StatusOK, `{"total":0,"items":[]}`), nil
				}
				return jsonResp(http.StatusOK, `{"total":1,"items":[`+listedJSON+`]}`), nil
			case (r.URL.Path == "/api/v1/vms" || r.URL.Path == "/api/v1.1/vms") && r.Method == http.MethodPost:
				return jsonResp(http.StatusCreated, `[{"id":"`+invalidID+`","name":"web-mcp","state":"creating"}]`), nil
			case r.URL.Path == "/api/v1/vms/"+invalidID:
				return jsonResp(http.StatusOK, `{"id":"`+invalidID+`","name":"web-mcp","state":"creating"}`), nil
			default:
				return jsonResp(http.StatusNotFound, `{"message":"unexpected `+r.Method+` `+r.URL.Path+`"}`), nil
			}
		})
		t.Cleanup(func() { httpretry.DefaultBase = prevBase })
	}

	// 2. Real `evo mcp` `provision` with wait=false.
	t.Run("RealMCP_provision", func(t *testing.T) {
		installInvalidVMHTTP(t, "")
		t.Setenv("EVO_LANG", i18n.RU)
		i18n.SetLang(i18n.RU)
		newProcess()
		args := map[string]any{
			"name":           "web-mcp",
			"no_public_ip":   true,
			"wait":           false,
			"confirmed":      true,
			"image":          "Ubuntu 22.04",
			"region":         pvZone,
			"flavor":         "lowcost10-2-4",
			"image_metadata": map[string]any{"public_key": vmCreateOwnerKey}}
		raw := runApprovedProvision(t, args)
		ans, _ := roDecode(t, []byte(raw))
		if ans.isErr {
			t.Fatalf("unexpected error: %s", raw)
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(ans.text), &fields); err != nil {
			t.Fatal(err)
		}
		if fields["status"] != "creating" || fields["vm_id"] != invalidID {
			t.Fatalf("unexpected provision result: %s", ans.text)
		}
		if _, ok := fields["next_tool"]; ok {
			t.Errorf("MCP provision with invalid ID must not emit next_tool: %s", ans.text)
		}
		if _, ok := fields["next_args"]; ok {
			t.Errorf("MCP provision with invalid ID must not emit next_args: %s", ans.text)
		}
		nextText, _ := fields["next"].(string)
		if !strings.Contains(nextText, "vm_list") || strings.Contains(nextText, "confirmed=true") {
			t.Errorf("MCP provision next = %q, want vm_list and no confirmed=true", nextText)
		}
		if !strings.Contains(nextText, "in this project") || strings.Contains(strings.ToLower(nextText), "in another project") {
			t.Errorf("MCP provision next must scope vm_list to current project: %q", nextText)
		}
		if !strings.Contains(strings.ToLower(nextText), "ask the person") {
			t.Errorf("MCP provision next missing human consent caveat: %q", nextText)
		}
	})

	// 3. CLI `evo deploy apply` and real `evo mcp` `deploy_apply` with wait=false.
	savePlan := func(t *testing.T, id string) {
		t.Helper()
		p := &deployplan.Plan{
			PlanID:    id,
			ProjectID: pvProject,
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(time.Hour),
			VM: deployplan.VMSpec{
				Name:   "web-plan",
				Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
				Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-2-4", VCPUs: 2, RAMGB: 4},
				Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu 22.04"},
				Disk:   deployplan.DiskSpec{SizeGB: 20, Type: "SSD"},
			},
			Network: deployplan.NetworkSpec{
				SubnetID:        "00000000-0000-0000-0000-0000000000d1",
				SecurityGroupID: "00000000-0000-0000-0000-0000000000c1",
			},
			SSH:                deployplan.SSHSpec{Login: "user1", KeyName: "user-key"},
			PublicKey:          vmCreateOwnerKey,
			CallerSSHKey:       true,
			SSHKeyFingerprint:  deployplan.KeyFingerprint(vmCreateOwnerKey),
			MetaSchemaVerified: true,
			SSHKeyFields:       []string{"public_key"},
			MetaStatic:         map[string]string{"public_key": vmCreateOwnerKey},
		}
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("CLI_RU_deploy_apply", func(t *testing.T) {
		withCloud(t, invalidCreatingIDCloud{
			vmID: invalidID,
			listed: []*provision.VM{{
				ID:        invalidID,
				Name:      "web-plan",
				Status:    "creating",
				CreatedAt: time.Now().Add(time.Second),
			}},
		})
		savePlan(t, planID)
		t.Setenv("EVO_LANG", i18n.RU)
		i18n.SetLang(i18n.RU)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "deploy", "apply", planID, "--wait=false", "--yes")
		if code != 0 {
			t.Fatalf("evo deploy apply exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		combined := stdout + "\n" + stderr
		if !strings.Contains(combined, "evo vm list") || !strings.Contains(strings.ToLower(combined), "спросите человека") {
			t.Errorf("CLI RU deploy apply must direct to evo vm list and ask the person:\n%s", combined)
		}
		if !strings.Contains(combined, "в текущем проекте") || strings.Contains(strings.ToLower(combined), "в другом проекте") {
			t.Errorf("CLI RU deploy apply must scope vm list to current project:\n%s", combined)
		}
		for _, forbidden := range []string{"команда продолжит эту ВМ", "не создаст вторую", "вторую не создаст"} {
			if strings.Contains(combined, forbidden) {
				t.Errorf("CLI RU deploy apply must not contain %q:\n%s", forbidden, combined)
			}
		}
	})

	t.Run("RealMCP_deploy_apply", func(t *testing.T) {
		created := time.Now().Add(time.Minute).UTC().Format(time.RFC3339)
		installInvalidVMHTTP(t, `{"id":"`+invalidID+`","name":"web-plan","state":"creating","created_time":"`+created+`"}`)
		const mcpPlanID = "plan-0123456789ac"
		savePlan(t, mcpPlanID)
		t.Setenv("EVO_LANG", i18n.RU)
		i18n.SetLang(i18n.RU)
		newProcess()
		reqBytes, _ := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "deploy_apply",
				"arguments": map[string]any{
					"plan_id":   mcpPlanID,
					"wait":      false,
					"confirmed": true,
				},
			},
		})
		code, stdout, stderr := runCLI(t, stdioInit+string(reqBytes)+"\n", "mcp")
		if code != 0 {
			t.Fatalf("evo mcp exit=%d stderr=%q", code, stderr)
		}
		var raw string
		for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
			if strings.Contains(line, `"id":1`) {
				raw = line
				break
			}
		}
		if raw == "" {
			t.Fatalf("missing id:1 in stdout=%q stderr=%q", stdout, stderr)
		}
		ans, _ := roDecode(t, []byte(raw))
		if ans.isErr {
			t.Fatalf("unexpected error: %s", raw)
		}
		var fields map[string]any
		if err := json.Unmarshal([]byte(ans.text), &fields); err != nil {
			t.Fatal(err)
		}
		if fields["status"] != "creating" || fields["vm_id"] != invalidID {
			t.Fatalf("unexpected deploy_apply result: %s", ans.text)
		}
		if _, ok := fields["next_tool"]; ok {
			t.Errorf("MCP deploy_apply with invalid ID must not emit next_tool: %s", ans.text)
		}
		if _, ok := fields["next_args"]; ok {
			t.Errorf("MCP deploy_apply with invalid ID must not emit next_args: %s", ans.text)
		}
		nextText, _ := fields["next"].(string)
		if !strings.Contains(nextText, "vm_list") || strings.Contains(nextText, "confirmed=true") {
			t.Errorf("MCP deploy_apply next = %q, want vm_list and no confirmed=true", nextText)
		}
		if !strings.Contains(nextText, "in this project") || strings.Contains(strings.ToLower(nextText), "in another project") {
			t.Errorf("MCP deploy_apply next must scope vm_list to current project: %q", nextText)
		}
		if !strings.Contains(strings.ToLower(nextText), "ask the person") {
			t.Errorf("MCP deploy_apply next missing human consent caveat: %q", nextText)
		}
	})
}

// End-to-end OIDC error body canary check: when the OIDC token exchange fails
// with an HTTP error body containing a sensitive canary, neither CLI
// diagnostics, CLI --json, nor real `evo mcp` (`k8s_kubeconfig`) may echo that
// canary.
func TestK8sKubeconfig_OIDCErrorBodyCanaryNotLeaked_CLIAndMCP(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		clusterID = "0000c1c1-0000-4000-8000-000000000033"
		canary    = "CANARY-OIDC-BODY-LEAK-774129"
		rawKC     = "apiVersion: v1\nkind: Config\nusers:\n- name: c\n  user:\n    exec:\n      args:\n      - --iam-url=https://id.cloud.ru/auth/system/openid/token\n"
	)
	encodedKC := base64.StdEncoding.EncodeToString([]byte(rawKC))

	dir := t.TempDir()
	t.Chdir(dir)
	isolateHome(t)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)

	exchanges := 0
	allowExchange := false
	prevBase := httpretry.DefaultBase
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		jsonResp := func(status int, body string) *http.Response {
			return &http.Response{
				StatusCode: status,
				Header:     http.Header{"Content-Type": {"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}
		}
		switch {
		case strings.HasSuffix(r.URL.Path, "/auth/token"):
			return jsonResp(http.StatusOK, `{"access_token":"fixture-iam-token-kubeconfig","expires_in":3600}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/v3/clusters/"+clusterID:
			return jsonResp(http.StatusOK, `{"id":"`+clusterID+`","name":"demo","projectId":"`+pvProject+`"}`), nil
		case strings.Contains(r.URL.Path, ":getKubeConfig"):
			return jsonResp(http.StatusOK, `{"config":"`+encodedKC+`"}`), nil
		case strings.HasSuffix(r.URL.Path, "/openid/token"):
			exchanges++
			if allowExchange {
				return jsonResp(http.StatusOK, `{"id_token":"fixture-cli-oidc"}`), nil
			}
			return jsonResp(http.StatusUnauthorized, `{"error":"invalid_client","echo":"`+canary+`"}`), nil
		default:
			return jsonResp(http.StatusNotFound, `{"message":"unexpected `+r.URL.Path+`"}`), nil
		}
	})
	t.Cleanup(func() { httpretry.DefaultBase = prevBase })

	t.Run("CLI_consent", func(t *testing.T) {
		for _, test := range []struct {
			flag           string
			code, requests int
			want           string
		}{
			{"--embed-token=false", 0, 0, "cloudlogin"},
			{"--embed-token=true", 3, 0, "OIDC"},
			{"", 3, 0, "CONFIRMATION_REQUIRED"},
			{"--yes", 0, 1, "fixture-cli-oidc"},
		} {
			newProcess()
			args := []string{"k8s", "kubeconfig", clusterID, "--json"}
			if test.flag != "" {
				args = append(args, test.flag)
			}
			allowExchange = true
			code, stdout, stderr := runCLI(t, "", args...)
			allowExchange = false
			if code != test.code || exchanges != test.requests || !strings.Contains(stdout+stderr, test.want) {
				t.Errorf("%s exit=%d OIDC exchanges=%d stdout=%s stderr=%s", test.flag, code, exchanges, stdout, stderr)
			}
		}
	})
	t.Run("CLI_RU", func(t *testing.T) {
		t.Setenv("EVO_LANG", i18n.RU)
		i18n.SetLang(i18n.RU)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "k8s", "kubeconfig", clusterID, "--yes")
		if code == 0 {
			t.Fatalf("expected non-zero exit, got 0 (stdout=%q stderr=%q)", stdout, stderr)
		}
		if strings.Contains(stdout+stderr, canary) {
			t.Errorf("CLI RU leaked OIDC error body canary:\nstdout=%q\nstderr=%q", stdout, stderr)
		}
		if !strings.Contains(stderr, "HTTP 401") {
			t.Errorf("CLI RU missing HTTP 401 status:\n%s", stderr)
		}
	})

	t.Run("CLI_JSON", func(t *testing.T) {
		t.Setenv("EVO_LANG", i18n.RU)
		i18n.SetLang(i18n.RU)
		newProcess()
		code, stdout, stderr := runCLI(t, "", "k8s", "kubeconfig", clusterID, "--yes", "--json")
		if code == 0 || stdout != "" {
			t.Fatalf("CLI --json: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
		}
		if strings.Contains(stderr, canary) {
			t.Errorf("CLI --json leaked OIDC error body canary:\n%s", stderr)
		}
		if !strings.Contains(stderr, "HTTP 401") {
			t.Errorf("CLI --json missing HTTP 401 status:\n%s", stderr)
		}
	})

	t.Run("RealMCP_k8s_kubeconfig", func(t *testing.T) {
		t.Setenv("EVO_LANG", i18n.RU)
		i18n.SetLang(i18n.RU)
		newProcess()
		reqBytes, err := json.Marshal(map[string]any{
			"jsonrpc": "2.0",
			"id":      1,
			"method":  "tools/call",
			"params": map[string]any{
				"name": "k8s_kubeconfig",
				"arguments": map[string]any{
					"cluster_id":  clusterID,
					"embed_token": true, "confirmed": true,
				},
			},
		})
		if err != nil {
			t.Fatal(err)
		}
		code, stdout, stderr := runCLI(t, stdioInit+string(reqBytes)+"\n", "mcp")
		if code != 0 {
			t.Fatalf("evo mcp exit=%d stderr=%q", code, stderr)
		}
		if strings.Contains(stdout+stderr, canary) {
			t.Errorf("MCP k8s_kubeconfig leaked OIDC error body canary:\nstdout=%q\nstderr=%q", stdout, stderr)
		}
		var raw string
		for _, line := range strings.Split(strings.TrimSpace(stdout), "\n") {
			if strings.Contains(line, `"id":1`) {
				raw = line
				break
			}
		}
		if raw == "" {
			t.Fatalf("missing id:1 in stdout=%q stderr=%q", stdout, stderr)
		}
		ans, _ := roDecode(t, []byte(raw))
		if !ans.isErr {
			t.Fatalf("expected error from k8s_kubeconfig, got %s", raw)
		}
		if !strings.Contains(ans.text, "HTTP 401") {
			t.Errorf("MCP k8s_kubeconfig error missing HTTP 401: %s", ans.text)
		}
	})
}

type deployApplyScenarioCloud struct {
	previewCloud
	vmID        string
	createErr   error
	createdDesc string
	listed      []*provision.VM
	getErr      error
	onGetVM     func()
}

func (c *deployApplyScenarioCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.createdDesc = req.Description
	if c.createErr != nil {
		c.listed = []*provision.VM{{
			ID:                  c.vmID,
			Name:                req.Name,
			CreationDescription: req.Description,
			Status:              "creating",
			CreatedAt:           time.Now(),
		}}
		return nil, c.createErr
	}
	return &provision.VM{ID: c.vmID, Name: req.Name, CreationDescription: req.Description, Status: "creating"}, nil
}

func (c *deployApplyScenarioCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return c.listed, nil
}

func (c *deployApplyScenarioCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	if c.onGetVM != nil {
		c.onGetVM()
	}
	if c.getErr != nil {
		return nil, c.getErr
	}
	return &provision.VM{ID: id, Name: "web-plan", Status: "creating"}, nil
}

func (c *deployApplyScenarioCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}

func (c *deployApplyScenarioCloud) ListImagesInProject(context.Context, string) ([]*provision.Image, error) {
	return nil, nil
}

// End-to-end tests through the real CLI command handler (RU and EN) verifying
// surface separation in deploy apply (lost response, cancellation) and
// disappeared-VM continuation (vm create --vm-id and deploy apply --vm-id),
// plus MCP parity preserving tool names and machine arguments.
func TestDeployApplyAndProvision_LostCancelGone_RealCLI_RUEN(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const (
		vmUUID = "00000000-0000-4000-8000-00000000c601"
		planID = "plan-0123456789cd"
	)

	makePlan := func(t *testing.T, dir string) {
		t.Helper()
		p := &deployplan.Plan{
			PlanID:    planID,
			ProjectID: pvProject,
			CreatedAt: time.Now(),
			ExpiresAt: time.Now().Add(time.Hour),
			VM: deployplan.VMSpec{
				Name:   "web-plan",
				Zone:   deployplan.RefSpec{ID: pvZone, Name: "ru.AZ-1"},
				Flavor: deployplan.FlavorSpec{ID: pvFlavor, Name: "lowcost10-2-4", VCPUs: 2, RAMGB: 4},
				Image:  deployplan.RefSpec{ID: pvImage, Name: "Ubuntu 22.04"},
				Disk:   deployplan.DiskSpec{SizeGB: 20, Type: "SSD"},
			},
			Network: deployplan.NetworkSpec{
				SubnetID:        "00000000-0000-0000-0000-0000000000d1",
				SecurityGroupID: "00000000-0000-0000-0000-0000000000c1",
			},
			SSH:                deployplan.SSHSpec{Login: "user1", KeyName: "user-key"},
			PublicKey:          vmCreateOwnerKey,
			CallerSSHKey:       true,
			SSHKeyFingerprint:  deployplan.KeyFingerprint(vmCreateOwnerKey),
			MetaSchemaVerified: true,
			SSHKeyFields:       []string{"public_key"},
			MetaStatic:         map[string]string{"public_key": vmCreateOwnerKey},
		}
		if err := deployplan.Save(dir, p); err != nil {
			t.Fatal(err)
		}
	}

	setupEnv := func(t *testing.T, cloud provision.CloudAPI) string {
		t.Helper()
		dir := t.TempDir()
		t.Chdir(dir)
		isolateHome(t)
		t.Setenv("USERPROFILE", dir)
		t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
		t.Setenv("CLOUDRU_SECRET", fakeSecret)
		t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
		withCloud(t, cloud)
		base := toolEngine
		toolEngine = func(opts map[string]any) (*engine.Engine, error) {
			e, err := base(opts)
			if err == nil {
				e.Timings.VMPollInterval = time.Millisecond
			}
			return e, err
		}
		t.Cleanup(func() { toolEngine = base })
		return dir
	}

	cliDeny := []string{"deploy_apply", "vm_get", "destroy vm_id", "confirmed"}

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run("deploy_apply_lost_create/"+lang, func(t *testing.T) {
			cloud := &deployApplyScenarioCloud{
				vmID:      vmUUID,
				createErr: errors.New("connection reset by peer"),
			}
			dir := setupEnv(t, cloud)
			makePlan(t, dir)
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			newProcess()

			code, _, stderr := runCLI(t, "", "deploy", "apply", planID, "--yes")
			if code == 0 {
				t.Fatalf("expected non-zero exit on lost create, got 0 (stderr=%q)", stderr)
			}
			want := []string{"evo deploy apply", "evo vm get " + vmUUID, "evo vm delete " + vmUUID}
			if lang == i18n.RU {
				want = append(want, "спросите человека")
			} else {
				want = append(want, "ask the person")
			}
			for _, w := range want {
				if !strings.Contains(stderr, w) {
					t.Errorf("CLI %s lost create missing %q:\n%s", lang, w, stderr)
				}
			}
			for _, deny := range cliDeny {
				if strings.Contains(stderr, deny) {
					t.Errorf("CLI %s lost create leaked MCP token %q:\n%s", lang, deny, stderr)
				}
			}
		})

		t.Run("deploy_apply_cancelled/"+lang, func(t *testing.T) {
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cloud := &deployApplyScenarioCloud{
				vmID:    vmUUID,
				onGetVM: cancel,
			}
			dir := setupEnv(t, cloud)
			makePlan(t, dir)
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			newProcess()

			oldTTY := confirm.StdinIsTTY
			confirm.StdinIsTTY = func() bool { return false }
			t.Cleanup(func() { confirm.StdinIsTTY = oldTTY })

			root := newRootCmd()
			root.SetArgs([]string{"deploy", "apply", planID, "--yes"})
			var out, errOut bytes.Buffer
			root.SetOut(&out)
			root.SetErr(&errOut)
			_, err := root.ExecuteContextC(ctx)
			if err == nil {
				t.Fatalf("expected cancellation error, got nil (stdout=%q stderr=%q)", out.String(), errOut.String())
			}
			combined := errOut.String() + "\n" + err.Error()
			want := []string{"evo deploy apply", "evo vm get " + vmUUID, "evo vm delete " + vmUUID}
			if lang == i18n.RU {
				want = append(want, "спросите человека")
			} else {
				want = append(want, "ask the person")
			}
			for _, w := range want {
				if !strings.Contains(combined, w) {
					t.Errorf("CLI %s cancelled missing %q:\n%s", lang, w, combined)
				}
			}
			for _, deny := range append(append([]string(nil), cliDeny...), "(destroy)") {
				if strings.Contains(combined, deny) {
					t.Errorf("CLI %s cancelled leaked MCP token %q:\n%s", lang, deny, combined)
				}
			}
		})

		t.Run("vm_create_disappeared_vm/"+lang, func(t *testing.T) {
			cloud := &deployApplyScenarioCloud{
				vmID:   vmUUID,
				getErr: clerrors.New(clerrors.CodeVMNotFound, "not found", ""),
			}
			setupEnv(t, cloud)
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			newProcess()

			code, _, stderr := runCLI(t, "", "vm", "create", "web-plan", "--vm-id", vmUUID, "--yes", "--no-public-ip", "--image", "Ubuntu 22.04", "--region", pvZone, "--flavor", "lowcost10-2-4", "--meta", "public_key="+vmCreateOwnerKey)
			if code != clerrors.ExitNotFound {
				t.Fatalf("exit=%d want=%d\nstderr:\n%s", code, clerrors.ExitNotFound, stderr)
			}
			want := []string{"evo vm create", "--vm-id", "--yes", "evo vm delete " + vmUUID}
			if lang == i18n.RU {
				want = append(want, "спросите человека")
			} else {
				want = append(want, "ask the person")
			}
			for _, w := range want {
				if !strings.Contains(stderr, w) {
					t.Errorf("CLI %s vm create gone missing %q:\n%s", lang, w, stderr)
				}
			}
			for _, deny := range append(append([]string(nil), cliDeny...), "provision") {
				if strings.Contains(stderr, deny) {
					t.Errorf("CLI %s vm create gone leaked MCP token %q:\n%s", lang, deny, stderr)
				}
			}
		})

		t.Run("deploy_apply_disappeared_vm/"+lang, func(t *testing.T) {
			cloud := &deployApplyScenarioCloud{
				vmID:   vmUUID,
				getErr: clerrors.New(clerrors.CodeVMNotFound, "not found", ""),
			}
			dir := setupEnv(t, cloud)
			makePlan(t, dir)
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			newProcess()

			code, _, stderr := runCLI(t, "", "deploy", "apply", planID, "--vm-id", vmUUID, "--yes")
			if code != clerrors.ExitNotFound {
				t.Fatalf("exit=%d want=%d\nstderr:\n%s", code, clerrors.ExitNotFound, stderr)
			}
			want := []string{"evo deploy apply", "--vm-id", "--yes", "evo vm delete " + vmUUID}
			if lang == i18n.RU {
				want = append(want, "спросите человека")
			} else {
				want = append(want, "ask the person")
			}
			for _, w := range want {
				if !strings.Contains(stderr, w) {
					t.Errorf("CLI %s deploy apply gone missing %q:\n%s", lang, w, stderr)
				}
			}
			for _, deny := range cliDeny {
				if strings.Contains(stderr, deny) {
					t.Errorf("CLI %s deploy apply gone leaked MCP token %q:\n%s", lang, deny, stderr)
				}
			}
		})
	}

	t.Run("mcp_disappeared_vm_keeps_tool_names", func(t *testing.T) {
		cloud := &deployApplyScenarioCloud{
			vmID:   vmUUID,
			getErr: clerrors.New(clerrors.CodeVMNotFound, "not found", ""),
		}
		dir := setupEnv(t, cloud)
		makePlan(t, dir)
		i18n.SetLang(i18n.EN)
		newProcess()

		tl, ok := newRegistry().Lookup("deploy_apply")
		if !ok {
			t.Fatal("deploy_apply tool not found")
		}
		text, isErr := tl.Handler(context.Background(), map[string]any{
			"plan_id":   planID,
			"vm_id":     vmUUID,
			"confirmed": true,
		})
		if !isErr {
			t.Fatalf("expected MCP error, got: %s", text)
		}
		for _, want := range []string{"deploy_apply", "without vm_id", "without confirmed", "destroy vm_id=" + vmUUID, "ask the person"} {
			if !strings.Contains(text, want) {
				t.Errorf("MCP disappeared VM missing %q:\n%s", want, text)
			}
		}
		for _, deny := range []string{"evo deploy apply", "--vm-id", "--yes", "evo vm delete"} {
			if strings.Contains(text, deny) {
				t.Errorf("MCP disappeared VM leaked CLI syntax %q:\n%s", deny, text)
			}
		}
	})
}

// runApprovedProvision talks to the real stdio command. Both calls share
// its process, state directory and consent session.
func runApprovedProvision(t *testing.T, args map[string]any) string {
	t.Helper()
	delete(args, "confirmed")
	code, out, stderr := runCLIWith(t, func(argv []string) int {
		in, client, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer in.Close()
		reader, server, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		oldIn, oldOut := os.Stdin, os.Stdout
		os.Stdin, os.Stdout = in, server
		defer func() { os.Stdin, os.Stdout = oldIn, oldOut }()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer client.Close()
			fmt.Fprint(client, stdioInit)
			send := func(id int) error {
				return json.NewEncoder(client).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "method": "tools/call", "params": map[string]any{"name": "provision", "arguments": args}})
			}
			if send(2) != nil {
				return
			}
			sc := bufio.NewScanner(reader)
			sc.Buffer(make([]byte, 4096), 1<<20)
			for sc.Scan() {
				var envelope struct{ ID any }
				if json.Unmarshal(sc.Bytes(), &envelope) != nil {
					return
				}
				switch envelope.ID {
				case float64(2):
					preview, err := toolTextObject(sc.Bytes())
					if err != nil || preview["preview_id"] == nil || preview["status"] != "confirmation_required" {
						t.Error("missing VM approval ID")
						return
					}
					args["preview_id"], args["confirmed"] = preview["preview_id"], true
					if send(1) != nil {
						return
					}
				case float64(1):
					fmt.Fprintln(oldOut, sc.Text())
					return
				}
			}
		}()
		code := run(argv)
		server.Close()
		<-done
		return code
	}, "", "mcp")
	if code != 0 || out == "" {
		t.Fatalf("evo mcp exit=%d stderr=%q", code, stderr)
	}
	return out
}
