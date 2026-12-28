// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type backupHTTPWorld struct {
	mu          sync.Mutex
	diskCard    string
	listHandler func() string
	postStatus  int
	postBody    string
	posts       atomic.Int32
}

func (w *backupHTTPWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	rec.Header().Set("Content-Type", "application/json")
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(r.URL.Path, "/api/v1/disks/"):
		_, _ = rec.WriteString(w.diskCard)
	case r.Method == http.MethodGet && r.URL.Path == "/api/v1/backups":
		w.mu.Lock()
		fn := w.listHandler
		w.mu.Unlock()
		if fn != nil {
			_, _ = rec.WriteString(fn())
		} else {
			_, _ = rec.WriteString(`{"items":[],"total":0}`)
		}
	case r.Method == http.MethodPost && r.URL.Path == "/api/v1/backups":
		w.posts.Add(1)
		w.mu.Lock()
		st, body := w.postStatus, w.postBody
		w.mu.Unlock()
		if st == 0 {
			st = http.StatusCreated
		}
		if body == "" {
			body = `{"id":"unexpected-new-backup","name":"mycopy","state":"created"}`
		}
		rec.WriteHeader(st)
		_, _ = rec.WriteString(body)
	default:
		rec.WriteHeader(http.StatusNotFound)
		_, _ = rec.WriteString(`{"message":"not found"}`)
	}
	return rec.Result(), nil
}

func withBackupHTTPWorld(t *testing.T, diskIDLower string) (parityWorld, *backupHTTPWorld) {
	t.Helper()
	pw := withParityWorld(t)
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
	bw := &backupHTTPWorld{diskCard: `{"id":"` + diskIDLower + `","name":"data","size":10,"state":"available","project_id":"` + pvProject + `","availability_zone":{"name":"ru.AZ-1"}}`}
	oldBase := httpretry.DefaultBase
	httpretry.DefaultBase = bw
	t.Cleanup(func() { httpretry.DefaultBase = oldBase })

	compute := provision.NewCloudRuAdapter(&http.Client{Transport: bw}, "")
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
	return pw, bw
}

func TestBackupCreate_CLIMCP_RequiresDiskIdentity(t *testing.T) {
	const diskID = "33333333-3333-4333-8333-333333333333"
	const message = "The disk card did not identify the requested disk."
	defer i18n.SetLang(i18n.Lang())
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)
	for _, tc := range []struct{ name, field string }{
		{"missing", ""},
		{"empty", `"id":"",`},
		{"blank", `"id":"   ",`},
		{"other", `"id":"99999999-9999-4999-8999-999999999999",`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, w := withBackupHTTPWorld(t, diskID)
			w.diskCard = `{` + tc.field + `"name":"data","size":10,"state":"available","project_id":"` + pvProject + `"}`
			for _, flags := range [][]string{{"--json"}, {"--json", "--dry-run"}, {"--json", "--yes"}} {
				newProcess()
				args := append(flags, "backup", "create", "mycopy", "--disk-id", diskID, "--wait=false")
				code, stdout, stderr := runCLI(t, "", args...)
				if code != clerrors.ExitAPI || stdout != "" {
					t.Errorf("CLI %v: exit=%d stdout=%q stderr=%q", flags, code, stdout, stderr)
					continue
				}
				if c, reason, msg := cliJSONError(t, stderr); c != clerrors.ExitAPI || reason != clerrors.CodeAPIError || msg != message {
					t.Errorf("CLI %v: %s", flags, stderr)
				}
			}
			for _, confirmed := range []bool{false, true} {
				ans := callStdioTool(t, "backup_create", map[string]any{
					"disk_id": diskID, "name": "mycopy", "confirmed": confirmed, "wait": false,
				})
				got := parseObject(ans.text)
				if !ans.isErr || got["reason"] != clerrors.CodeAPIError || got["error"] != message || got["status"] != "error" {
					t.Errorf("MCP confirmed=%v: isErr=%v text=%s", confirmed, ans.isErr, ans.text)
				}
			}
			if n := w.posts.Load(); n != 0 {
				t.Errorf("POST /api/v1/backups count = %d, want 0", n)
			}
		})
	}
}

func TestBackupCreate_CLIMCP_IncompleteSourceAndPost408NoDuplicatePost(t *testing.T) {
	const diskUUIDUpper = "11111111-2222-4333-8444-5555555555AA"
	const diskUUIDLower = "11111111-2222-4333-8444-5555555555aa"
	const bkID = "22222222-2222-4333-8444-5555555555bb"

	cases := []struct {
		name     string
		itemJSON string
	}{
		{
			name:     "missing_resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `"}}`,
		},
		{
			name:     "empty_resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":""}}`,
		},
		{
			name:     "null_resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":null}}`,
		},
		{
			name:     "unknown_resource_type",
			itemJSON: `{"id":"` + bkID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"unknown"}}`,
		},
	}

	defer i18n.SetLang(i18n.Lang())

	for _, tc := range cases {
		t.Run(tc.name+"/cli_and_mcp_pre_create", func(t *testing.T) {
			_, bw := withBackupHTTPWorld(t, diskUUIDLower)
			bw.listHandler = func() string { return `{"items":[` + tc.itemJSON + `],"total":1}` }

			for _, lang := range []string{i18n.EN, i18n.RU} {
				t.Setenv("EVO_LANG", lang)
				i18n.SetLang(lang)

				// CLI --json (without --yes, with --yes, and with --dry-run) must all refuse with API_ERROR.
				for _, extraFlags := range [][]string{nil, {"--yes"}, {"--dry-run"}} {
					newProcess()
					args := append([]string{"--json"}, extraFlags...)
					args = append(args, "backup", "create", "mycopy", "--disk-id", diskUUIDUpper, "--wait=false")
					code, stdout, stderr := runCLI(t, "", args...)
					c, reason, msg := cliJSONError(t, stderr)
					if code != clerrors.ExitAPI || c != clerrors.ExitAPI || reason != clerrors.CodeAPIError || strings.TrimSpace(stdout) != "" {
						t.Fatalf("lang=%s flags=%v: exit=%d err=(%d,%s,%q) stdout=%q", lang, extraFlags, code, c, reason, msg, stdout)
					}
				}

				// CLI text mode must also exit with ExitAPI.
				newProcess()
				code, _, stderr := runCLI(t, "", "backup", "create", "mycopy", "--disk-id", diskUUIDUpper, "--yes", "--wait=false")
				if code != clerrors.ExitAPI || strings.TrimSpace(stderr) == "" {
					t.Fatalf("lang=%s text: exit=%d want %d stderr=%q", lang, code, clerrors.ExitAPI, stderr)
				}

				// MCP stdio (preview and confirmed) must refuse with API_ERROR.
				for _, confirmed := range []bool{false, true} {
					ans := callStdioTool(t, "backup_create", map[string]any{
						"disk_id":   diskUUIDUpper,
						"name":      "mycopy",
						"confirmed": confirmed,
						"wait":      false,
					})
					got := parseObject(ans.text)
					if !ans.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] == "confirmation_required" || got["status"] == "already_exists" {
						t.Fatalf("lang=%s mcp confirmed=%v: want API_ERROR, got isErr=%v text=%s", lang, confirmed, ans.isErr, ans.text)
					}
				}
			}
			if n := bw.posts.Load(); n != 0 {
				t.Errorf("POST count = %d, want 0", n)
			}
		})

		t.Run(tc.name+"/mcp_post_408_repeat_zero_new_posts", func(t *testing.T) {
			pw, bw := withBackupHTTPWorld(t, diskUUIDLower)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)

			bw.listHandler = func() string {
				if bw.posts.Load() == 0 {
					return `{"items":[],"total":0}`
				}
				return `{"items":[` + tc.itemJSON + `],"total":1}`
			}
			bw.postStatus = http.StatusRequestTimeout
			bw.postBody = `{"message":"request timeout"}`

			// 1. Confirmed MCP call hits HTTP 408; post-408 list returns incomplete source.
			ans1, _ := roDecode(t, approvedStdioRaw(t, newParityServer(), "backup_create", map[string]any{
				"disk_id":   diskUUIDUpper,
				"name":      "mycopy",
				"confirmed": true,
				"wait":      false,
			}))
			if !ans1.isErr {
				t.Fatalf("call 1 after 408: expected error, got %s", ans1.text)
			}
			if n := bw.posts.Load(); n != 1 {
				t.Fatalf("call 1 after 408: POST count = %d, want 1 (ans=%s)", n, ans1.text)
			}
			if pending := intent.Pending(intent.Dir(pw.dir)); len(pending) != 1 {
				t.Fatalf("call 1 after 408: pending intents = %d, want 1", len(pending))
			}

			// 2. Doctor keeps the pending intent open and warns about incomplete source.
			newProcess()
			code, docOut, docErr := runCLI(t, "", "--json", "doctor")
			if code != 0 && code != 1 {
				t.Fatalf("doctor exit=%d stdout=%s stderr=%s", code, docOut, docErr)
			}
			if pending := intent.Pending(intent.Dir(pw.dir)); len(pending) != 1 {
				t.Fatalf("after doctor: pending intents = %d, want 1 (out=%s)", len(pending), docOut)
			}
			if detail := doctorCheckDetail(t, docOut, "pending operation"); !strings.Contains(detail, "without complete source details") {
				t.Fatalf("doctor pending operation detail = %q, want incomplete source details warning", detail)
			}

			// 3. MCP preview repeat refuses with API_ERROR, keeps intent open, sends 0 new POSTs.
			ans2 := callStdioTool(t, "backup_create", map[string]any{
				"disk_id": diskUUIDUpper,
				"name":    "mycopy",
				"wait":    false,
			})
			got2 := parseObject(ans2.text)
			if !ans2.isErr || got2["reason"] != clerrors.CodeAPIError || got2["status"] == "confirmation_required" {
				t.Fatalf("call 2 preview repeat: want API_ERROR, got isErr=%v text=%s", ans2.isErr, ans2.text)
			}
			if n := bw.posts.Load(); n != 1 {
				t.Fatalf("call 2 preview repeat: POST count = %d, want 1", n)
			}
			if pending := intent.Pending(intent.Dir(pw.dir)); len(pending) != 1 {
				t.Fatalf("call 2 preview repeat: pending intents = %d, want 1", len(pending))
			}

			// 4. First confirmed MCP repeat returns interrupted confirmation_required
			// without will_create, retires the asked interrupted intent, and sends 0 new POSTs.
			ans3 := callStdioTool(t, "backup_create", map[string]any{
				"disk_id":   diskUUIDUpper,
				"name":      "mycopy",
				"confirmed": true,
				"wait":      false,
			})
			got3 := parseObject(ans3.text)
			if !ans3.isErr || got3["status"] != "confirmation_required" || got3["interrupted"] == nil || got3["will_create"] != nil {
				t.Fatalf("call 3 confirmed repeat: want interrupted confirmation_required without will_create, got isErr=%v text=%s", ans3.isErr, ans3.text)
			}
			if pending := intent.Pending(intent.Dir(pw.dir)); len(pending) != 0 {
				t.Fatalf("call 3 confirmed repeat: pending intents = %d, want 0 after interrupted question", len(pending))
			}
			if n := bw.posts.Load(); n != 1 {
				t.Fatalf("call 3 confirmed repeat: POST count = %d, want 1", n)
			}

			// 5. Subsequent confirmed MCP repeat still refuses with API_ERROR, leaves 0 pending intents, and sends 0 new POSTs.
			ans4 := callStdioTool(t, "backup_create", map[string]any{
				"disk_id":   diskUUIDUpper,
				"name":      "mycopy",
				"confirmed": true,
				"wait":      false,
			})
			got4 := parseObject(ans4.text)
			if !ans4.isErr || got4["reason"] != clerrors.CodeAPIError || got4["status"] == "confirmation_required" || got4["status"] == "already_exists" {
				t.Fatalf("call 4 confirmed repeat: want API_ERROR, got isErr=%v text=%s", ans4.isErr, ans4.text)
			}
			if pending := intent.Pending(intent.Dir(pw.dir)); len(pending) != 0 {
				t.Fatalf("call 4 confirmed repeat: pending intents = %d, want 0", len(pending))
			}
			if n := bw.posts.Load(); n != 1 {
				t.Fatalf("call 4 confirmed repeat: POST count = %d, want 1", n)
			}
		})
	}
}

func TestBackupCreate_CLIMCP_BlankIDAndOrderIndependence(t *testing.T) {
	const diskUUIDUpper = "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"
	const diskUUIDLower = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const validID1 = "11111111-1111-4111-8111-111111111111"
	const validID2 = "22222222-2222-4222-8222-222222222222"

	defer i18n.SetLang(i18n.Lang())

	for _, badID := range []struct {
		name string
		val  string
	}{
		{"space_id", " "},
		{"not_uuid_id", "not-uuid"},
	} {
		t.Run("single_"+badID.name+"_refused_in_cli_mcp_and_doctor", func(t *testing.T) {
			pw, bw := withBackupHTTPWorld(t, diskUUIDLower)
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			bw.listHandler = func() string {
				return `{"items":[{"id":"` + badID.val + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}],"total":1}`
			}

			for _, flags := range [][]string{{"--json"}, {"--json", "--yes"}} {
				newProcess()
				args := append(flags, "backup", "create", "mycopy", "--disk-id", diskUUIDUpper, "--wait=false")
				code, stdout, stderr := runCLI(t, "", args...)
				c, reason, msg := cliJSONError(t, stderr)
				if code != clerrors.ExitAPI || c != clerrors.ExitAPI || reason != clerrors.CodeAPIError || strings.TrimSpace(stdout) != "" {
					t.Fatalf("cli %v: exit=%d err=(%d,%s,%q) stdout=%q", flags, code, c, reason, msg, stdout)
				}
			}

			for _, confirmed := range []bool{false, true} {
				ans := callStdioTool(t, "backup_create", map[string]any{
					"disk_id":   diskUUIDUpper,
					"name":      "mycopy",
					"confirmed": confirmed,
					"wait":      false,
				})
				got := parseObject(ans.text)
				if !ans.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] == "already_exists" {
					t.Fatalf("mcp confirmed=%v: want API_ERROR (not already_exists), got isErr=%v text=%s", confirmed, ans.isErr, ans.text)
				}
			}

			if n := bw.posts.Load(); n != 0 {
				t.Errorf("POST count = %d, want 0", n)
			}

			dir := intent.Dir(pw.dir)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "backup_create", Name: "mycopy", Target: "disk_id=" + diskUUIDUpper, ProjectID: pvProject,
			}); err != nil {
				t.Fatal(err)
			}
			newProcess()
			_, docOut, docErr := runCLI(t, "", "--json", "doctor")
			if pending := intent.Pending(dir); len(pending) != 1 {
				t.Fatalf("doctor: pending intents = %d, want 1 (stdout=%s stderr=%s)", len(pending), docOut, docErr)
			}
			if status := doctorCheckStatus(t, docOut, "pending operation"); status != "warn" {
				t.Fatalf("doctor pending operation status = %q, want warn (stdout=%s)", status, docOut)
			}
		})
	}

	pairs := []struct {
		name string
		rowA string
		rowB string
	}{
		{
			name: "blank_id_and_valid_uuid",
			rowA: `{"id":" ","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			rowB: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
		},
		{
			name: "exact_and_missing_resource_type",
			rowA: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			rowB: `{"id":"` + validID2 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `"}}`,
		},
		{
			name: "exact_and_null_resource_type",
			rowA: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			rowB: `{"id":"` + validID2 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":null}}`,
		},
		{
			name: "exact_and_unknown_resource_type",
			rowA: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			rowB: `{"id":"` + validID2 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"unknown"}}`,
		},
		{
			name: "not_uuid_id_and_valid_uuid",
			rowA: `{"id":"not-uuid","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
			rowB: `{"id":"` + validID1 + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}`,
		},
	}

	for _, tc := range pairs {
		t.Run("order_independent_"+tc.name, func(t *testing.T) {
			var cliMsgs [2]string
			var mcpTexts [2][2]string
			var docDetails [2]string

			for i, order := range [][]string{{tc.rowA, tc.rowB}, {tc.rowB, tc.rowA}} {
				pw, bw := withBackupHTTPWorld(t, diskUUIDLower)
				t.Setenv("EVO_LANG", i18n.EN)
				i18n.SetLang(i18n.EN)
				body := `{"items":[` + strings.Join(order, ",") + `],"total":2}`
				bw.listHandler = func() string { return body }

				// CLI --json --yes
				newProcess()
				code, stdout, stderr := runCLI(t, "", "--json", "--yes", "backup", "create", "mycopy", "--disk-id", diskUUIDUpper, "--wait=false")
				c, reason, msg := cliJSONError(t, stderr)
				if code != clerrors.ExitAPI || c != clerrors.ExitAPI || reason != clerrors.CodeAPIError || strings.TrimSpace(stdout) != "" {
					t.Fatalf("order=%d cli: exit=%d err=(%d,%s,%q) stdout=%q", i, code, c, reason, msg, stdout)
				}
				cliMsgs[i] = msg

				// MCP stdio (preview and confirmed)
				for j, confirmed := range []bool{false, true} {
					ans := callStdioTool(t, "backup_create", map[string]any{
						"disk_id":   diskUUIDUpper,
						"name":      "mycopy",
						"confirmed": confirmed,
						"wait":      false,
					})
					got := parseObject(ans.text)
					if !ans.isErr || got["reason"] != clerrors.CodeAPIError || got["status"] == "already_exists" {
						t.Fatalf("order=%d mcp confirmed=%v: want API_ERROR (not already_exists), got isErr=%v text=%s", i, confirmed, ans.isErr, ans.text)
					}
					mcpTexts[i][j] = ans.text
				}

				if n := bw.posts.Load(); n != 0 {
					t.Errorf("order=%d POST count = %d, want 0", i, n)
				}

				// Doctor agreement on the same API list order.
				dir := intent.Dir(pw.dir)
				if _, err := intent.Open(dir, intent.Intent{
					Tool: "backup_create", Name: "mycopy", Target: "disk_id=" + diskUUIDUpper, ProjectID: pvProject,
				}); err != nil {
					t.Fatal(err)
				}
				newProcess()
				_, docOut, docErr := runCLI(t, "", "--json", "doctor")
				if pending := intent.Pending(dir); len(pending) != 1 {
					t.Fatalf("order=%d doctor: pending intents = %d, want 1 (stdout=%s stderr=%s)", i, len(pending), docOut, docErr)
				}
				docDetails[i] = doctorCheckDetail(t, docOut, "pending operation")
			}

			if cliMsgs[0] != cliMsgs[1] {
				t.Errorf("CLI error message depends on API order:\norder0=%q\norder1=%q", cliMsgs[0], cliMsgs[1])
			}
			for j, confirmed := range []bool{false, true} {
				if mcpTexts[0][j] != mcpTexts[1][j] {
					t.Errorf("MCP (confirmed=%v) answer depends on API order:\norder0=%s\norder1=%s", confirmed, mcpTexts[0][j], mcpTexts[1][j])
				}
			}
			if docDetails[0] == "" || !strings.Contains(docDetails[0], "ambiguous") || docDetails[0] != docDetails[1] {
				t.Errorf("doctor pending operation detail depends on API order or missing:\norder0=%q\norder1=%q", docDetails[0], docDetails[1])
			}
		})
	}
}

func TestBackupCreate_CLI_DoctorRequiresCompleteListAndValidUUID(t *testing.T) {
	const (
		diskUUID = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
		bkUUID   = "11111111-1111-4111-8111-111111111111"
	)
	defer i18n.SetLang(i18n.Lang())
	t.Setenv("EVO_LANG", i18n.EN)
	i18n.SetLang(i18n.EN)

	pw, bw := withBackupHTTPWorld(t, diskUUID)
	dir := intent.Dir(pw.dir)
	if _, err := intent.Open(dir, intent.Intent{
		Tool: "backup_create", Name: "mycopy", Target: "disk_id=" + diskUUID, ProjectID: pvProject,
	}); err != nil {
		t.Fatal(err)
	}

	item := `{"id":"` + bkUUID + `","name":"mycopy","state":"created","resource":{"resource_id":"` + diskUUID + `","resource_type":"disk"}}`
	for _, tc := range []struct {
		name string
		body string
	}{
		{"missing_total", `{"items":[` + item + `]}`},
		{"null_total", `{"items":[` + item + `],"total":null}`},
		{"null_offset", `{"items":[` + item + `],"total":1,"offset":null}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bw.mu.Lock()
			bw.listHandler = func() string { return tc.body }
			bw.mu.Unlock()
			newProcess()
			_, docOut, docErr := runCLI(t, "", "--json", "doctor")
			if pending := intent.Pending(dir); len(pending) != 1 {
				t.Fatalf("%s: pending intents = %d, want 1 (stdout=%s stderr=%s)", tc.name, len(pending), docOut, docErr)
			}
			if status := doctorCheckStatus(t, docOut, "pending operation"); status != "warn" {
				t.Fatalf("%s: status = %q, want warn (stdout=%s)", tc.name, status, docOut)
			}
		})
	}

	// Complete list with valid UUID closes the intent with ok and backup_create returns already_exists.
	bw.mu.Lock()
	bw.listHandler = func() string { return `{"items":[` + item + `],"total":1}` }
	bw.mu.Unlock()

	newProcess()
	code, stdout, stderr := runCLI(t, "", "--json", "--yes", "backup", "create", "mycopy", "--disk-id", diskUUID, "--wait=false")
	if code != 0 || parseObject(stdout)["status"] != "already_exists" || parseObject(stdout)["backup_id"] != bkUUID {
		t.Fatalf("valid UUID backup_create: code=%d stdout=%s stderr=%s", code, stdout, stderr)
	}

	newProcess()
	_, docOut, docErr := runCLI(t, "", "--json", "doctor")
	if pending := intent.Pending(dir); len(pending) != 0 {
		t.Fatalf("complete list doctor: pending intents = %d, want 0 (stdout=%s stderr=%s)", len(pending), docOut, docErr)
	}
	if status := doctorCheckStatus(t, docOut, "pending operation"); status != "ok" {
		t.Fatalf("complete list doctor: status = %q, want ok (stdout=%s)", status, docOut)
	}
}

func doctorCheckDetail(t *testing.T, rawJSON, checkName string) string {
	t.Helper()
	var report struct {
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
			Detail string `json:"detail"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &report); err != nil {
		t.Fatalf("doctor JSON invalid: %v (%s)", err, rawJSON)
	}
	for _, c := range report.Checks {
		if c.Name == checkName {
			return c.Detail
		}
	}
	return ""
}

func doctorCheckStatus(t *testing.T, rawJSON, checkName string) string {
	t.Helper()
	var report struct {
		Checks []struct {
			Name   string `json:"name"`
			Status string `json:"status"`
		} `json:"checks"`
	}
	if err := json.Unmarshal([]byte(rawJSON), &report); err != nil {
		t.Fatalf("doctor JSON invalid: %v (%s)", err, rawJSON)
	}
	for _, c := range report.Checks {
		if c.Name == checkName {
			return c.Status
		}
	}
	return ""
}
