// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestRecoveryHints_CLIAndMCP(t *testing.T) {
	previous := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(previous) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		setLanguage := func(t *testing.T) {
			t.Helper()
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			newProcess()
		}
		t.Run(lang+"/missing-DNS-record", func(t *testing.T) {
			w, _ := withJSONWorld(t)
			setLanguage(t)
			base := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				switch r.URL.Path {
				case "/v1/publicRecordsSole/" + parityVM, "/v1/privateRecordsSole/" + parityVM:
					return consentJSON(http.StatusNotFound, `{"message":"record not found"}`), nil
				}
				return base(r)
			}
			for _, vis := range []string{"", "private"} {
				argv := []string{"dns", "record-get", parityVM}
				args := map[string]any{"record_id": parityVM}
				if vis != "" {
					argv = append(argv, "--type", vis)
					args["type"] = vis
				}
				code, out, stderr := runCLI(t, "", argv...)
				if code != clerrors.ExitNotFound || !strings.Contains(stderr, "evo dns records <zone-id>") || strings.Contains(out+stderr, "dns_records") {
					t.Fatalf("CLI %q: exit %d %s %s", vis, code, out, stderr)
				}
				m, raw, failed := callStdioMCPTool(t, newParityServer(), "dns_record_get", args)
				hint, _ := m["hint"].(string)
				if !failed || m["reason"] != clerrors.CodeNotFound || !strings.Contains(hint, "dns_records (zone_id)") || strings.Contains(hint, "evo dns") {
					t.Fatalf("MCP %q: %s", vis, raw)
				}
			}
			if writes := w.rt.takeWrites(); len(writes) != 0 {
				t.Fatalf("record lookup sent writes: %v", writes)
			}
		})

		t.Run(lang+"/deleting-DNS-record", func(t *testing.T) {
			w, _ := withJSONWorld(t)
			setLanguage(t)
			base := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == "/v1/publicRecordsSole/"+parityVM {
					return consentJSON(http.StatusOK, `{"id":"`+parityVM+`","name":"www","status":"DELETING"}`), nil
				}
				return base(r)
			}
			argv := []string{"dns", "record-delete", parityVM, "--wait=false", "--yes"}
			code, out, stderr := runCLI(t, "", argv...)
			if code != 0 || !strings.Contains(out, `evo dns record-get "`+parityVM+`" --type public`) ||
				!strings.Contains(out, "DELETING") || !strings.Contains(out, i18n.T("Check later", "Проверить позже")) {
				t.Fatalf("CLI exit %d %s %s", code, out, stderr)
			}
			for _, key := range []string{"dns_record_get", "next_tool", "next_args"} {
				if strings.Contains(out+stderr, key) {
					t.Errorf("CLI showed %q: %s %s", key, out, stderr)
				}
			}
			check := func(m map[string]any, raw string) {
				t.Helper()
				next, _ := m["next_args"].(map[string]any)
				if m["status"] != "deleting" || m["already_deleting"] != true || m["next_tool"] != "dns_record_get" ||
					next["record_id"] != parityVM || next["type"] != "public" || strings.Contains(raw, "evo dns record-get") {
					t.Errorf("lost DNS read step: %s", raw)
				}
			}
			code, out, stderr = runCLI(t, "", append(argv, "--json")...)
			if code != 0 {
				t.Fatalf("CLI JSON exit %d %s %s", code, out, stderr)
			}
			check(parseObject(out), out)
			i18n.SetLang(lang)
			m, raw, failed := callStdioMCPTool(t, newParityServer(), "dns_record_delete", map[string]any{"record_id": parityVM, "wait": false, "confirmed": true})
			if failed {
				t.Fatalf("MCP: %s", raw)
			}
			check(m, raw)
			if writes := w.rt.takeWrites(); len(writes) != 0 {
				t.Fatalf("repeated deletion sent writes: %v", writes)
			}
		})

		t.Run(lang+"/disk-creation", func(t *testing.T) {
			f := newCreateReceiptWorld(t, "cli", "disk", true)
			f.createDisk(t, true, receiptZoneID, receiptTypeID)
			setLanguage(t)
			tty := confirm.StdinIsTTY
			confirm.StdinIsTTY = func() bool { return false }
			t.Cleanup(func() { confirm.StdinIsTTY = tty })
			code, out, stderr := runCLI(t, "", "disk", "create", "data", "--size-gb", "10", "--zone", receiptZoneID, "--disk-type", receiptTypeID, "--yes")
			if code != clerrors.ExitConfirmationRequired || !strings.Contains(stderr, "evo disk create") || !strings.Contains(stderr, "evo disk list") ||
				strings.Contains(out+stderr, "disk_create") || strings.Contains(out+stderr, "disk_list") {
				t.Fatalf("CLI exit %d %s %s", code, out, stderr)
			}
			m, raw, failed := callStdioMCPTool(t, newParityServer(), "disk_create", map[string]any{
				"name": "data", "size_gb": 10, "zone": receiptZoneID, "disk_type": receiptTypeID, "confirmed": true,
			})
			msg, _ := m["message"].(string)
			cut, _ := m["interrupted"].(map[string]any)
			token, _ := cut["retry_confirmation"].(string)
			if !failed || m["reason"] != clerrors.CodeConfirmationRequired || !strings.Contains(msg, "disk_create") ||
				!strings.Contains(msg, "disk_list") || strings.Contains(msg, "evo disk") || cut["read_tool"] != "disk_list" || token == "" {
				t.Fatalf("MCP: %s", raw)
			}
			if f.posts.Load() != 1 || len(intent.Pending(intent.Dir(f.root))) != 1 {
				t.Fatal("retry must keep the original receipt and send no new POST")
			}
		})

		t.Run(lang+"/doctor-retained-address", func(t *testing.T) {
			w, fake := withJSONWorld(t)
			setLanguage(t)
			t.Setenv("EVO_NO_UPDATE_CHECK", "1")
			fake.vmGone = true
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			rec, err := intent.Open(intent.Dir(w.dir), intent.Intent{
				Tool: "destroy", Target: "vm_id=" + parityVM, ProjectID: eng.Config.ProjectID, StartedAt: clock.Now(), Key: eng.Maker(),
				Surface: "cli", Sent: true, Counts: true, Ended: true, FloatingIPRetained: true, RetainedFloatingIPUnknown: true,
			})
			if err != nil {
				t.Fatal(err)
			}
			code, out, stderr := runCLI(t, "", "doctor")
			if code != 0 || !strings.Contains(out, "evo vpc fips") || strings.Contains(out+stderr, "list_floating_ips") ||
				!strings.Contains(out, i18n.T("unconfirmed floating IP", "неподтверждённый floating IP")) {
				t.Fatalf("CLI exit %d %s %s", code, out, stderr)
			}
			_, raw, failed := callStdioMCPTool(t, newParityServer(), "doctor", map[string]any{})
			detail := doctorCheckDetail(t, raw, "pending operation")
			if failed || !strings.Contains(detail, "list_floating_ips") || strings.Contains(detail, "evo vpc fips") {
				t.Fatalf("MCP: %s", raw)
			}
			if left := intent.Pending(rec.Dir); len(left) != 1 || left[0].ID != rec.ID || !left[0].RetainedFloatingIPUnknown {
				t.Fatalf("changed retained address receipt: %+v", left)
			}
		})
	}
}
