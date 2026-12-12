// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"net/http"
	"strings"
	"sync/atomic"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestPGCreate_NonPositiveArgsCLIRUENJSONAndMCP(t *testing.T) {
	world := withParityWorld(t)
	var httpCalls atomic.Int32
	world.rt.extra = func(*http.Request) (*http.Response, error) {
		httpCalls.Add(1)
		return nil, nil
	}
	defer i18n.SetLang(i18n.Lang())

	cases := []struct {
		label     string
		cliArgs   []string
		mcpArgs   map[string]any
		wantArg   string
		forbidden []string
	}{
		{
			label:     "cpu=-7",
			cliArgs:   []string{"pg", "create", "pgneg", "--cpu=-7", "--ram=4"},
			mcpArgs:   map[string]any{"name": "pgneg", "cpu": -7, "ram": 4},
			wantArg:   "cpu",
			forbidden: []string{"-7"},
		},
		{
			label:   "ram=0",
			cliArgs: []string{"pg", "create", "pgram0", "--cpu=2", "--ram=0"},
			mcpArgs: map[string]any{"name": "pgram0", "cpu": 2, "ram": 0},
			wantArg: "ram",
		},
		{
			label:   "instances=0",
			cliArgs: []string{"pg", "create", "pginst0", "--instances=0"},
			mcpArgs: map[string]any{"name": "pginst0", "instances": 0},
			wantArg: "instances",
		},
		{
			label:   "storage-gb=0",
			cliArgs: []string{"pg", "create", "pgst0", "--storage-gb=0"},
			mcpArgs: map[string]any{"name": "pgst0", "storage_gb": 0},
			wantArg: "storage_gb",
		},
	}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Setenv("EVO_LANG", lang)
		i18n.SetLang(lang)
		for _, tc := range cases {
			// CLI text mode
			code, stdout, stderr := runCLI(t, "", tc.cliArgs...)
			if code != clerrors.ExitGeneral {
				t.Errorf("%s (%s text): exit %d, want %d (stdout=%q stderr=%q)", tc.label, lang, code, clerrors.ExitGeneral, stdout, stderr)
			}
			for _, tok := range tc.forbidden {
				if strings.Contains(stdout, tok) || strings.Contains(stderr, tok) {
					t.Errorf("%s (%s text): echoed %q (stdout=%q stderr=%q)", tc.label, lang, tok, stdout, stderr)
				}
			}

			// CLI --json mode
			code, stdout, stderr = runCLI(t, "", append([]string{"--json"}, tc.cliArgs...)...)
			c, reason, msg := cliJSONError(t, stderr)
			if code != clerrors.ExitGeneral || c != code || reason != clerrors.CodeUsage || strings.TrimSpace(stdout) != "" {
				t.Errorf("%s (%s json): exit %d, err %d %s %q, stdout %q", tc.label, lang, code, c, reason, msg, stdout)
			}
			if !strings.Contains(msg, tc.wantArg) {
				t.Errorf("%s (%s json): message %q does not name %q", tc.label, lang, msg, tc.wantArg)
			}
			for _, tok := range tc.forbidden {
				if strings.Contains(msg, tok) || strings.Contains(stderr, tok) {
					t.Errorf("%s (%s json): echoed %q in %q", tc.label, lang, tok, stderr)
				}
			}

			// MCP stdio
			ans := callStdioTool(t, "pg_create", tc.mcpArgs)
			got := parseObject(ans.text)
			if !ans.isErr || got["reason"] != clerrors.CodeUsage {
				t.Errorf("%s (%s mcp): isErr=%v text=%s, want USAGE", tc.label, lang, ans.isErr, ans.text)
			}
			if !strings.Contains(ans.text, tc.wantArg) {
				t.Errorf("%s (%s mcp): answer %s does not name %q", tc.label, lang, ans.text, tc.wantArg)
			}
			for _, tok := range tc.forbidden {
				if strings.Contains(ans.text, tok) {
					t.Errorf("%s (%s mcp): echoed %q in %s", tc.label, lang, tok, ans.text)
				}
			}
		}
	}

	if n := httpCalls.Load(); n != 0 {
		t.Errorf("pg_create invalid numeric args sent %d HTTP requests, want 0", n)
	}
}

func TestRedisCreate_NonPositiveArgsCLIRUENJSONAndMCP(t *testing.T) {
	world := withParityWorld(t)
	var httpCalls atomic.Int32
	world.rt.extra = func(*http.Request) (*http.Response, error) {
		httpCalls.Add(1)
		return nil, nil
	}
	defer i18n.SetLang(i18n.Lang())

	cases := []struct {
		label     string
		tool      string
		cliArgs   []string
		mcpArgs   map[string]any
		wantArg   string
		forbidden []string
	}{
		{
			label:   "redis ram=0",
			tool:    "redis_create",
			cliArgs: []string{"redis", "create", "rz", "--cpu=1", "--ram=0"},
			mcpArgs: map[string]any{"name": "rz", "cpu": 1, "ram": 0},
			wantArg: "ram",
		},
		{
			label:   "redis ram=0 dry-run",
			tool:    "redis_create",
			cliArgs: []string{"redis", "create", "rz", "--cpu=1", "--ram=0", "--dry-run"},
			mcpArgs: map[string]any{"name": "rz", "cpu": 1, "ram": 0},
			wantArg: "ram",
		},
		{
			label:     "redis cpu=-1",
			tool:      "redis_create",
			cliArgs:   []string{"redis", "create", "rz", "--cpu=-1", "--ram=4"},
			mcpArgs:   map[string]any{"name": "rz", "cpu": -1, "ram": 4},
			wantArg:   "cpu",
			forbidden: []string{"-1"},
		},
		{
			label:   "redis replicas=0 default MASTER_REPLICA",
			tool:    "redis_create",
			cliArgs: []string{"redis", "create", "rz", "--replicas=0"},
			mcpArgs: map[string]any{"name": "rz", "replicas": 0},
			wantArg: "replicas",
		},
		{
			label:     "redis replicas=-1",
			tool:      "redis_create",
			cliArgs:   []string{"redis", "create", "rz", "--replicas=-1"},
			mcpArgs:   map[string]any{"name": "rz", "replicas": -1},
			wantArg:   "replicas",
			forbidden: []string{"-1"},
		},
		{
			label:   "redis shards=0",
			tool:    "redis_create",
			cliArgs: []string{"redis", "create", "rz", "--shards=0"},
			mcpArgs: map[string]any{"name": "rz", "shards": 0},
			wantArg: "shards",
		},
		{
			label:   "redis storage-gb=0",
			tool:    "redis_create",
			cliArgs: []string{"redis", "create", "rz", "--storage-gb=0"},
			mcpArgs: map[string]any{"name": "rz", "storage_gb": 0},
			wantArg: "storage_gb",
		},
		{
			label:   "kafka ram=0",
			tool:    "kafka_create",
			cliArgs: []string{"kafka", "create", "kz", "--cpu=1", "--ram=0"},
			mcpArgs: map[string]any{"name": "kz", "cpu": 1, "ram": 0},
			wantArg: "ram",
		},
		{
			label:     "kafka cpu=-7",
			tool:      "kafka_create",
			cliArgs:   []string{"kafka", "create", "kz", "--cpu=-7", "--ram=4"},
			mcpArgs:   map[string]any{"name": "kz", "cpu": -7, "ram": 4},
			wantArg:   "cpu",
			forbidden: []string{"-7"},
		},
		{
			label:   "kafka brokers=0",
			tool:    "kafka_create",
			cliArgs: []string{"kafka", "create", "kz", "--brokers=0"},
			mcpArgs: map[string]any{"name": "kz", "brokers": 0},
			wantArg: "brokers",
		},
		{
			label:   "kafka storage-gib=0",
			tool:    "kafka_create",
			cliArgs: []string{"kafka", "create", "kz", "--storage-gib=0"},
			mcpArgs: map[string]any{"name": "kz", "storage_gib": 0},
			wantArg: "storage_gib",
		},
	}

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Setenv("EVO_LANG", lang)
		i18n.SetLang(lang)
		for _, tc := range cases {
			// CLI text mode
			code, stdout, stderr := runCLI(t, "", tc.cliArgs...)
			if code != clerrors.ExitGeneral {
				t.Errorf("%s (%s text): exit %d, want %d (stdout=%q stderr=%q)", tc.label, lang, code, clerrors.ExitGeneral, stdout, stderr)
			}
			for _, tok := range tc.forbidden {
				if strings.Contains(stdout, tok) || strings.Contains(stderr, tok) {
					t.Errorf("%s (%s text): echoed %q (stdout=%q stderr=%q)", tc.label, lang, tok, stdout, stderr)
				}
			}

			// CLI --json mode
			code, stdout, stderr = runCLI(t, "", append([]string{"--json"}, tc.cliArgs...)...)
			c, reason, msg := cliJSONError(t, stderr)
			if code != clerrors.ExitGeneral || c != code || reason != clerrors.CodeUsage || strings.TrimSpace(stdout) != "" {
				t.Errorf("%s (%s json): exit %d, err %d %s %q, stdout %q", tc.label, lang, code, c, reason, msg, stdout)
			}
			if !strings.Contains(msg, tc.wantArg) {
				t.Errorf("%s (%s json): message %q does not name %q", tc.label, lang, msg, tc.wantArg)
			}
			for _, tok := range tc.forbidden {
				if strings.Contains(msg, tok) || strings.Contains(stderr, tok) {
					t.Errorf("%s (%s json): echoed %q in %q", tc.label, lang, tok, stderr)
				}
			}

			// MCP stdio
			ans := callStdioTool(t, tc.tool, tc.mcpArgs)
			got := parseObject(ans.text)
			if !ans.isErr || got["reason"] != clerrors.CodeUsage {
				t.Errorf("%s (%s mcp): isErr=%v text=%s, want USAGE", tc.label, lang, ans.isErr, ans.text)
			}
			if got["status"] == "confirmation_required" {
				t.Errorf("%s (%s mcp): returned confirmation_required instead of USAGE: %s", tc.label, lang, ans.text)
			}
			if !strings.Contains(ans.text, tc.wantArg) {
				t.Errorf("%s (%s mcp): answer %s does not name %q", tc.label, lang, ans.text, tc.wantArg)
			}
			for _, tok := range tc.forbidden {
				if strings.Contains(ans.text, tok) {
					t.Errorf("%s (%s mcp): echoed %q in %s", tc.label, lang, tok, ans.text)
				}
			}
		}
	}

	if n := httpCalls.Load(); n != 0 {
		t.Errorf("redis/kafka invalid numeric args sent %d HTTP requests, want 0", n)
	}

	// Omitting --ram/--cpu keeps default selection and produces dry-run preview (exit 0).
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)
	for _, cmd := range [][]string{
		{"redis", "create", "rz-default", "--dry-run", "--json"},
		{"kafka", "create", "kz-default", "--dry-run", "--json"},
	} {
		code, stdout, stderr := runCLI(t, "", cmd...)
		details, ok := dryRunDetails(stdout)
		if code != 0 || !ok || details["will_create"] == nil {
			t.Errorf("%v: exit %d, ok=%v, stdout=%q, stderr=%q", cmd, code, ok, stdout, stderr)
		}
	}
	if writes := world.rt.takeWrites(); len(writes) != 0 {
		t.Errorf("dry-run previews sent writes: %v", writes)
	}
}
