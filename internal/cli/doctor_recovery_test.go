// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestDoctorRecoversVMCreation(t *testing.T) {
	const name = "test\nvm"
	const first = "other\nid"
	const second = "my-id"
	for _, tc := range []struct {
		test, lang, target, recorded string
		json                         bool
		list                         []string
		wantID, message              string
	}{
		{test: "ambiguous in Russian", lang: "ru", list: []string{first, second}, message: "неоднозначно"},
		{test: "ambiguous in English", lang: "en", list: []string{first, second}, message: "ambiguous"},
		{test: "ambiguous in JSON", lang: "ru", json: true, list: []string{first, second}, message: "ambiguous"},
		{test: "unique name with image target", lang: "en", target: "image_id=boot", list: []string{first}, wantID: first},
		{test: "continued by VM ID", lang: "en", target: "vm_id=" + second, list: []string{first, second}, wantID: second},
		{test: "interrupted after VM ID", lang: "en", recorded: second, list: []string{first, second}, wantID: second},
		{test: "missing recorded VM", lang: "en", recorded: second, list: []string{first}, message: second},
	} {
		t.Run(tc.test, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", pvProject)
			t.Setenv("EVO_NO_UPDATE_CHECK", "1")
			t.Setenv("EVO_LANG", tc.lang)
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(tc.lang)

			reads := 0
			base := httpretry.DefaultBase
			httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "127.0.0.1" {
					return base.RoundTrip(r)
				}
				if r.Method != http.MethodGet || r.URL.Hostname() != "compute.api.cloud.ru" ||
					r.URL.Path != "/api/v1/vms" || r.URL.Query().Get("project_id") != pvProject {
					t.Errorf("unexpected cloud request: %s %s", r.Method, r.URL)
					return nil, fmt.Errorf("unexpected cloud request")
				}
				// Return one VM per page, including a namesake on the next page.
				offset := r.URL.Query().Get("offset")
				if reads >= len(tc.list) || reads > 0 && offset != strconv.Itoa(reads) {
					return nil, fmt.Errorf("unexpected VM list offset %q on read %d", offset, reads+1)
				}
				items := []map[string]string{{"id": tc.list[reads], "name": name}}
				body, err := json.Marshal(map[string]any{"items": items, "total": len(tc.list)})
				if err != nil {
					return nil, err
				}
				reads++
				return contractRT{status: http.StatusOK, body: string(body)}.RoundTrip(r)
			})
			t.Cleanup(func() { httpretry.DefaultBase = base })

			dir := intent.Dir(".")
			in, err := intent.Open(dir, intent.Intent{Tool: "provision", Name: name, Target: tc.target, ProjectID: pvProject})
			if err != nil {
				t.Fatal(err)
			}
			intent.End(in, history.Outcome{Kind: "VM", ResourceID: tc.recorded})
			args := []string{"doctor"}
			if tc.json {
				args = append(args, "--json")
			}
			code, out, stderr := runCLI(t, "", args...)
			if code != 0 || reads != len(tc.list) {
				t.Fatalf("doctor exit %d, VM list reads %d\n%s%s", code, reads, out, stderr)
			}
			var detail string
			if tc.json {
				var answer struct {
					Checks []struct {
						Name, Status, Detail string
						Untrusted            []string `json:"_untrusted"`
					}
				}
				if err := json.Unmarshal([]byte(out), &answer); err != nil {
					t.Fatal(err)
				}
				for _, c := range answer.Checks {
					if c.Name == "pending operation" {
						if c.Status != "warn" || !slices.Contains(c.Untrusted, "detail") {
							t.Errorf("pending check: status %q, _untrusted %v", c.Status, c.Untrusted)
						}
						detail = c.Detail
					}
				}
			} else {
				for line := range strings.SplitSeq(out, "\n") {
					if strings.Contains(line, i18n.T("pending operation", "незавершённая операция")) {
						detail = line
						break
					}
				}
			}
			if detail == "" || !strings.Contains(detail, tc.message) || strings.Contains(out, name) || strings.Contains(detail, first) {
				t.Errorf("unexpected recovery message: %q", detail)
			}
			if tc.wantID == "" && tc.recorded == "" {
				for _, value := range []string{name, first, second} {
					if !strings.Contains(detail, strconv.Quote(value)) {
						t.Errorf("missing quoted %q in %q", value, detail)
					}
				}
				for _, closed := range []string{"found", "the record is closed", "запись закрыта"} {
					if strings.Contains(detail, closed) {
						t.Errorf("ambiguous create reported as closed: %q", detail)
					}
				}
			}
			left := intent.Pending(dir)
			if tc.wantID == "" {
				if len(left) != 1 || left[0].ID != in.ID {
					t.Errorf("expected open intent %s, got %+v", in.ID, left)
				}
			} else if len(left) != 0 || !strings.Contains(detail, strconv.Quote(tc.wantID)) {
				t.Errorf("expected recovery of %q, pending %+v, output %q", tc.wantID, left, detail)
			}
			j, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			var found []string
			for _, l := range j.Lines {
				if l.IntentID == in.ID && l.Outcome == history.Found {
					found = append(found, l.ResourceID)
				}
			}
			if tc.wantID == "" && len(found) != 0 || tc.wantID != "" && !slices.Equal(found, []string{tc.wantID}) {
				t.Errorf("found IDs in journal: %q, expected %q", found, tc.wantID)
			}
		})
	}
}
