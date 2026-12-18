// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestDiskCreate_ZoneAndAttachToRefusedBeforeCloud(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", pvProject)
	var requests atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		requests.Add(1)
		return contractRT{status: http.StatusBadRequest, body: `{"message":"unexpected request"}`}.RoundTrip(r)
	})
	oldClient, oldBase := httpClient, httpretry.DefaultBase
	httpClient, httpretry.DefaultBase = &http.Client{Transport: rt}, rt
	t.Cleanup(func() { httpClient, httpretry.DefaultBase = oldClient, oldBase })

	for _, mode := range []string{"--dry-run", "--yes"} {
		newProcess()
		code, stdout, stderr := runCLI(t, "", "disk", "create", "d1", "--size-gb", "10",
			"--zone", pvZone, "--attach-to", parityVM, mode, "--json")
		e, ok := errorEnvelope(stderr)
		if code != 1 || !ok || e.Code != 1 || e.Reason != clerrors.CodeUsage || stdout != "" ||
			!strings.Contains(e.Message, "zone") || !strings.Contains(e.Message, "attach_to") {
			t.Errorf("%s: exit=%d, stdout=%s stderr=%s", mode, code, stdout, stderr)
		}
	}
	for _, wire := range []string{"stdio", "http"} {
		for _, confirmed := range []bool{false, true} {
			args := map[string]any{"name": "d1", "size_gb": 10, "zone": pvZone, "attach_to": parityVM, "confirmed": confirmed}
			m, text, failed := callParityMCP(t, wire, "disk_create", args)
			msg, _ := m["error"].(string)
			if !failed || m["reason"] != clerrors.CodeUsage || m["status"] != "error" ||
				!strings.Contains(msg, "zone") || !strings.Contains(msg, "attach_to") {
				t.Errorf("MCP %s confirmed=%t: %s", wire, confirmed, text)
			}
		}
	}
	if n := requests.Load(); n != 0 {
		t.Errorf("conflicting selectors sent %d HTTP requests, want 0", n)
	}
}

// Explicit empty or whitespace attach_to on disk_create must return USAGE
// (exit 1) with zero HTTP calls across CLI (RU/EN/--json/text, with and
// without --yes), evo tools call, and MCP stdio, while omitting attach_to
// keeps creating an unattached disk available (D100).
func TestDiskCreate_EmptyAttachToRefusedAndOmittedAllowed(t *testing.T) {
	const (
		zoneID = "00000000-0000-4000-8000-0000000000a1"
		diskID = "00000000-0000-4000-8000-0000000000d1"
	)
	defer i18n.SetLang(i18n.Lang())

	var hits atomic.Int32
	var posts atomic.Int32
	rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		hits.Add(1)
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
			_, _ = rec.WriteString(`{"items":[],"total":0}`)
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/disks":
			posts.Add(1)
			rec.WriteHeader(http.StatusCreated)
			_, _ = rec.WriteString(`{"id":"` + diskID + `","name":"qa","state":"available"}`)
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+diskID:
			_, _ = rec.WriteString(`{"id":"` + diskID + `","name":"qa","state":"available"}`)
		default:
			rec.WriteHeader(http.StatusNotFound)
			_, _ = rec.WriteString(`{"message":"not found"}`)
		}
		return rec.Result(), nil
	})

	_ = withParityWorld(t)
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })

	compute := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
	compute.SetToken("fake-token")
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		e.Cloud = compute
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run("refused/"+lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)

			cliCases := []struct {
				name string
				args []string
				json bool
			}{
				{"cli_eq_empty_preview_json", []string{"--json", "disk", "create", "qa", "--size-gb", "5", "--zone", zoneID, "--disk-type", "SSD", "--attach-to="}, true},
				{"cli_eq_empty_yes_json", []string{"--json", "--yes", "disk", "create", "qa", "--size-gb", "5", "--zone", zoneID, "--disk-type", "SSD", "--attach-to="}, true},
				{"cli_space_yes_json", []string{"--json", "--yes", "disk", "create", "qa", "--size-gb", "5", "--zone", zoneID, "--disk-type", "SSD", "--attach-to", "  "}, true},
				{"cli_eq_empty_yes_text", []string{"--yes", "disk", "create", "qa", "--size-gb", "5", "--zone", zoneID, "--disk-type", "SSD", "--attach-to="}, false},
				{"cli_space_preview_text", []string{"disk", "create", "qa", "--size-gb", "5", "--zone", zoneID, "--disk-type", "SSD", "--attach-to", "  "}, false},
				{"tools_call_arg_empty_json", []string{"--json", "--yes", "tools", "call", "disk_create", "--arg", "name=qa", "--arg", "size_gb=5", "--arg", "zone=" + zoneID, "--arg", "disk_type=SSD", "--arg", "attach_to="}, true},
				{"tools_call_json_space_preview", []string{"--json", "tools", "call", "disk_create", "--args-json", `{"name":"qa","size_gb":5,"zone":"` + zoneID + `","disk_type":"SSD","attach_to":"  "}`}, true},
			}
			for _, tc := range cliCases {
				newProcess()
				code, stdout, stderr := runCLI(t, "", tc.args...)
				if code != clerrors.ExitGeneral {
					t.Fatalf("%s: exit=%d, want %d; stdout=%q stderr=%q", tc.name, code, clerrors.ExitGeneral, stdout, stderr)
				}
				if tc.json {
					c, reason, msg := cliJSONError(t, stderr)
					if c != clerrors.ExitGeneral || reason != clerrors.CodeUsage || strings.TrimSpace(stdout) != "" {
						t.Fatalf("%s: err=(%d,%s,%q) stdout=%q", tc.name, c, reason, msg, stdout)
					}
				} else if strings.TrimSpace(stderr) == "" {
					t.Fatalf("%s: expected error text on stderr", tc.name)
				}
			}

			for _, bad := range []string{"", "  "} {
				for _, confirmed := range []bool{false, true} {
					ans := callStdioTool(t, "disk_create", map[string]any{
						"name":      "qa",
						"size_gb":   float64(5),
						"zone":      zoneID,
						"disk_type": "SSD",
						"attach_to": bad,
						"confirmed": confirmed,
					})
					got := parseObject(ans.text)
					if !ans.isErr || got["reason"] != clerrors.CodeUsage || got["status"] == "confirmation_required" {
						t.Fatalf("mcp attach_to=%q confirmed=%v: want USAGE, got isErr=%v text=%s", bad, confirmed, ans.isErr, ans.text)
					}
				}
			}
		})
	}

	if n := hits.Load(); n != 0 {
		t.Fatalf("empty/whitespace attach_to sent %d HTTP requests, want 0", n)
	}
	if n := posts.Load(); n != 0 {
		t.Fatalf("empty/whitespace attach_to sent %d POST requests, want 0", n)
	}

	// Positive control: omitting attach_to creates an unattached disk via CLI and MCP.
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	newProcess()
	code, stdout, stderr := runCLI(t, "", "--json", "--yes", "disk", "create", "qa", "--size-gb", "5", "--zone", zoneID, "--disk-type", "SSD")
	if code != 0 {
		t.Fatalf("CLI omitted attach_to: exit=%d stdout=%q stderr=%q", code, stdout, stderr)
	}
	if got := parseObject(stdout); got["status"] != "created" {
		t.Fatalf("CLI omitted attach_to: want created, got %s", stdout)
	}

	// Each positive control starts with no receipt for the other creation.
	t.Chdir(t.TempDir())
	ans := callStdioTool(t, "disk_create", map[string]any{
		"name":      "qa",
		"size_gb":   float64(5),
		"zone":      zoneID,
		"disk_type": "SSD",
		"confirmed": true,
	})
	if ans.isErr || parseObject(ans.text)["status"] != "created" {
		t.Fatalf("MCP omitted attach_to: want created, got isErr=%v text=%s", ans.isErr, ans.text)
	}
	if n := posts.Load(); n != 2 {
		t.Errorf("omitted attach_to POST count = %d, want 2", n)
	}
}
