// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
)

func TestHistory_D43_CheckedSummaryCounts(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.EN)
	const answer = `{"checked":{"read":12,"gone":3,"would_close":4,"not_checked":{"too_new":5,"no_key":2}}}`
	var out strings.Builder
	p := output.NewWithWriter(&out, output.ModePlain, false)
	if err := renderHistory(p, &out, nil, answer); err != nil {
		t.Fatalf("D43: render checked history: %v", err)
	}
	const want = "Checked: 12 read by id, 3 confirmed deleted, 4 not seen by this key, 7 not read."
	if !strings.Contains(out.String(), want) {
		t.Errorf("D43: want %q in %q", want, out.String())
	}
}

func TestHistory_D43_CheckedTextMatchesJSON(t *testing.T) {
	w, _ := withJSONWorld(t)
	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatalf("D43: build test engine: %v", err)
	}
	const deletedID = "00000000-0000-4000-8000-000000000001"
	const liveID = "00000000-0000-4000-8000-000000000002"
	for i, id := range []string{deletedID, liveID} {
		line := history.Line{
			Time: clock.Now().Add(-time.Hour).Format(time.RFC3339), Tool: "pg_create", Kind: "PostgreSQL cluster",
			ResourceID: id, Outcome: history.Created, IntentID: fmt.Sprintf("%016x", i+1), ProjectID: pvProject, Key: eng.Maker(),
		}
		if err := history.Append(history.DirOf(intent.Dir(w.dir)), line); err != nil {
			t.Fatalf("D43: append journal line: %v", err)
		}
	}
	old := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		id, card := strings.CutPrefix(r.URL.Path, "/v1/clusters/")
		if r.Method == http.MethodGet && r.URL.Host == "postgresql.api.cloud.ru" && card && (id == deletedID || id == liveID) {
			status := "READY"
			if id == deletedID {
				status = "ERASED"
			}
			body := fmt.Sprintf(`{"id":%q,"project_id":%q,"status":%q}`, id, pvProject, status)
			return contractRT{status: http.StatusOK, body: body}.RoundTrip(r)
		}
		return old(r)
	}

	for _, tc := range []struct{ lang, liveHeading, summary string }{
		{"ru", "Живое — может оставаться в облаке:", "Проверено: прочитано по id %d, подтверждено удалений %d, этот ключ не видит %d, не прочитано %d."},
		{"en", "Live — may still be in the cloud:", "Checked: %d read by id, %d confirmed deleted, %d not seen by this key, %d not read."},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(tc.lang)
			t.Setenv("EVO_LANG", tc.lang)
			code, raw, stderr := runCLI(t, "", "history", "--check", "--json")
			var data struct {
				Live      []historyEntry
				CheckNote string `json:"check_note"`
				Checked   struct {
					Read, Gone int
					WouldClose int            `json:"would_close"`
					NotChecked map[string]int `json:"not_checked"`
				}
			}
			if code != 0 || json.Unmarshal([]byte(raw), &data) != nil {
				t.Fatalf("D43: history --check --json exited %d: %s%s", code, raw, stderr)
			}
			c := data.Checked
			if c.Read != 2 || c.Gone != 1 || c.WouldClose != 0 || len(c.NotChecked) != 0 ||
				len(data.Live) != 1 || data.Live[0].ResourceID != liveID || data.Live[0].Result != "there" {
				t.Fatalf("D43: expected a confirmed deletion and a live cluster: %s", raw)
			}
			code, out, stderr := runCLI(t, "", "history", "--check")
			if code != 0 {
				t.Fatalf("D43: history --check exited %d: %s%s", code, out, stderr)
			}
			_, live, ok := strings.Cut(out, tc.liveHeading)
			live, _, _ = strings.Cut(live, "\n\n")
			if !ok || !strings.Contains(live, data.Live[0].ResourceID) || strings.Contains(live, deletedID) {
				t.Errorf("D43: live table differs from JSON: %s", live)
			}
			want := fmt.Sprintf(tc.summary, c.Read, c.Gone, c.WouldClose, 0)
			if !strings.Contains(out, want) {
				t.Errorf("D43: want %q in %s", want, out)
			}
			if tc.lang == "ru" {
				for _, phrase := range []string{
					"would_close — чтение по ID ключом, которым отправлен вызов",
					"После проверки кластер PostgreSQL или Redis с совпадающим ID в ERASED или DELETED исключён из корневого массива live.",
					"`history` ничего не пишет:",
				} {
					if !strings.Contains(out, phrase) {
						t.Errorf("D43: text output missing %q: %s", phrase, out)
					}
				}
				_, noteLine, ok := strings.Cut(out, "would_close — ")
				if !ok {
					t.Errorf("D43: missing Russian check_note in output: %s", out)
				} else {
					noteLine, _, _ = strings.Cut(noteLine, "\n")
					if strings.Contains(noteLine, "по id") {
						t.Errorf("D43: Russian check_note mixes lowercase id with ID: %q", noteLine)
					}
				}
			}
		})
	}
}
