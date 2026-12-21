// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type hostileNetworkCloud struct {
	provision.CloudAPI
	subnetName string
	sgName     string
}

func (c hostileNetworkCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return []*provision.Subnet{{
		ID:                   "00000000-0000-0000-0000-0000000000d1",
		Name:                 c.subnetName,
		AvailabilityZoneID:   pvZone,
		AvailabilityZoneName: "ru.AZ-1",
		Default:              true,
	}}, nil
}

func (c hostileNetworkCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{
		ID:                   "00000000-0000-0000-0000-0000000000c1",
		Name:                 c.sgName,
		AvailabilityZoneID:   pvZone,
		AvailabilityZoneName: "ru.AZ-1",
		Default:              true,
		Rules: []provision.SGRule{
			{Direction: "ingress", IPProtocol: "tcp", PortRange: "22:22", RemoteIPPrefix: "0.0.0.0/0"},
			{Direction: "egress", IPProtocol: "any", RemoteIPPrefix: "0.0.0.0/0"},
		},
	}}, nil
}

// Cloud subnet and security group names containing control characters, quotes,
// or ANSI escapes must be safely quoted on the human preview network line of
// vm create and deploy (both RU and EN, --dry-run stdout and unconfirmed
// stderr), while structured JSON fields keep the original values.
func TestPreviewNetworkNamesEscaped_VMCreateAndDeploy(t *testing.T) {
	const (
		hostileSubnet = "Sub\nInjectedSub\rCR\tTab \"A\" \x1b[0m"
		hostileSG     = "SG\nInjectedSG\rCR\tTab \"B\" \x1b[0m"
	)
	world := withParityWorld(t)

	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		e.Cloud = hostileNetworkCloud{
			CloudAPI:   e.Cloud,
			subnetName: hostileSubnet,
			sgName:     hostileSG,
		}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	composePath := filepath.Join(world.dir, "docker-compose.yml")
	writeFile(t, composePath, "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"8080:80\"\n")

	wantSubnet := strconv.Quote(hostileSubnet)
	wantSG := strconv.Quote(hostileSG)

	cmds := []struct {
		name string
		argv []string
	}{
		{
			name: "vm_create",
			argv: []string{"vm", "create", "webnet", "--image", pvImage, "--region", pvZone, "--port", "8080"},
		},
		{
			name: "deploy",
			argv: []string{"deploy", "--image-id", pvImage, "--region", pvZone},
		},
	}

	assertCleanText := func(t *testing.T, label, text string) {
		t.Helper()
		if strings.ContainsAny(text, "\r\x1b") {
			t.Errorf("%s contains raw CR or ESC:\n%q", label, text)
		}
		for _, line := range strings.Split(text, "\n") {
			trimmed := strings.TrimSpace(line)
			if strings.HasPrefix(trimmed, "InjectedSub") || strings.HasPrefix(trimmed, "InjectedSG") {
				t.Errorf("%s split line on raw newline from cloud name: %q", label, line)
			}
			if strings.Contains(line, "\t") {
				t.Errorf("%s contains raw TAB in preview line: %q", label, line)
			}
		}
		if !strings.Contains(text, wantSubnet) {
			t.Errorf("%s missing quoted subnet %s:\n%s", label, wantSubnet, text)
		}
		if !strings.Contains(text, wantSG) {
			t.Errorf("%s missing quoted security group %s:\n%s", label, wantSG, text)
		}
	}

	for _, c := range cmds {
		for _, lang := range []string{i18n.RU, i18n.EN} {
			t.Run(c.name+"_"+lang, func(t *testing.T) {
				t.Setenv("EVO_LANG", lang)
				prevLang := i18n.Lang()
				i18n.SetLang(lang)
				t.Cleanup(func() { i18n.SetLang(prevLang) })

				// 1. --dry-run (exit 0, preview on stdout).
				newProcess()
				dryArgv := append(append([]string(nil), c.argv...), "--dry-run")
				code, out, errOut := runCLI(t, "", dryArgv...)
				if code != 0 {
					t.Fatalf("%v exit %d: stdout=%q stderr=%q", dryArgv, code, out, errOut)
				}
				assertCleanText(t, c.name+" "+lang+" --dry-run stdout", out)
				if strings.ContainsAny(errOut, "\r\x1b") {
					t.Errorf("%s %s --dry-run stderr contains raw CR or ESC: %q", c.name, lang, errOut)
				}

				// 2. Without confirmation (exit 3, preview on stderr).
				newProcess()
				code, out, errOut = runCLI(t, "", c.argv...)
				if code != clerrors.ExitConfirmationRequired {
					t.Fatalf("%v without confirm exit %d, want %d: stdout=%q stderr=%q", c.argv, code, clerrors.ExitConfirmationRequired, out, errOut)
				}
				assertCleanText(t, c.name+" "+lang+" unconfirmed stderr", errOut)
				if strings.ContainsAny(out, "\r\x1b") {
					t.Errorf("%s %s unconfirmed stdout contains raw CR or ESC: %q", c.name, lang, out)
				}
			})
		}

		// 3. --dry-run --json preserves the original unquoted values in structured JSON.
		t.Run(c.name+"_json", func(t *testing.T) {
			t.Setenv("EVO_LANG", i18n.EN)
			prevLang := i18n.Lang()
			i18n.SetLang(i18n.EN)
			t.Cleanup(func() { i18n.SetLang(prevLang) })
			newProcess()
			jsonArgv := append([]string{"--json"}, append(append([]string(nil), c.argv...), "--dry-run")...)
			code, out, errOut := runCLI(t, "", jsonArgv...)
			if code != 0 {
				t.Fatalf("%v exit %d: stdout=%q stderr=%q", jsonArgv, code, out, errOut)
			}
			var doc map[string]any
			if err := json.Unmarshal([]byte(out), &doc); err != nil {
				t.Fatalf("invalid JSON: %v\n%s", err, out)
			}
			// Walk JSON values to verify raw cloud names are preserved in structured data.
			rawBlob, err := json.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			wantSubJSON, _ := json.Marshal(hostileSubnet)
			wantSGJSON, _ := json.Marshal(hostileSG)
			if !strings.Contains(string(rawBlob), string(wantSubJSON)) {
				t.Errorf("%s --json lost raw subnet name %s:\n%s", c.name, wantSubJSON, rawBlob)
			}
			if !strings.Contains(string(rawBlob), string(wantSGJSON)) {
				t.Errorf("%s --json lost raw security group name %s:\n%s", c.name, wantSGJSON, rawBlob)
			}
		})
	}
}
