// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestDeleteDisk_DeletingCLIJSONAndText(t *testing.T) {
	setupDeletingDisk := func(t *testing.T) parityWorld {
		t.Helper()
		w := withParityWorld(t)
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Path == "/api/v1/disks/"+parityVM {
				if r.Method == http.MethodGet {
					return contractRT{status: http.StatusOK, body: `{"id":"` + parityVM + `","name":"data-disk","state":"deleting","vms":[]}`}.RoundTrip(r)
				}
				return contractRT{status: http.StatusConflict, body: `{"message":"disk is deleting"}`}.RoundTrip(r)
			}
			return nil, nil
		}
		return w
	}

	t.Run("json", func(t *testing.T) {
		for _, argv := range [][]string{
			{"disk", "delete", parityVM, "--json"},
			{"disk", "delete", parityVM, "--yes", "--json"},
			{"tools", "call", "disk_delete", "--arg", "disk_id=" + parityVM, "--json"},
			{"tools", "call", "disk_delete", "--arg", "disk_id=" + parityVM, "--yes", "--json"},
		} {
			w := setupDeletingDisk(t)
			out, errOut, code := execCLI(t, argv...)
			if code != 0 {
				t.Fatalf("%v: exit %d, want 0; out=%q err=%q", argv, code, out, errOut)
			}
			if writes := w.rt.takeWrites(); len(writes) != 0 {
				t.Fatalf("%v: sent writes %v, want 0", argv, writes)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Fatalf("%v: invalid JSON %q: %v", argv, out, err)
			}
			if m["status"] != "deleting" || m["already_deleting"] != true || m["resource_status"] != "deleting" {
				t.Fatalf("%v: unexpected JSON %s", argv, out)
			}
			msg, _ := m["message"].(string)
			if !strings.Contains(msg, "already being deleted") {
				t.Fatalf("%v: want English message in --json, got %q", argv, msg)
			}
		}
	})

	for _, tc := range []struct {
		lang string
		want string
	}{
		{i18n.RU, "уже удаляется"},
		{i18n.EN, "already being deleted"},
	} {
		t.Run("text_"+tc.lang, func(t *testing.T) {
			oldLang := i18n.Lang()
			t.Setenv("EVO_LANG", tc.lang)
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(oldLang) })

			for _, argv := range [][]string{
				{"disk", "delete", parityVM},
				{"disk", "delete", parityVM, "--yes"},
				{"tools", "call", "disk_delete", "--arg", "disk_id=" + parityVM},
			} {
				w := setupDeletingDisk(t)
				out, errOut, code := execCLI(t, argv...)
				if code != 0 {
					t.Fatalf("%v (%s): exit %d, want 0; out=%q err=%q", argv, tc.lang, code, out, errOut)
				}
				if writes := w.rt.takeWrites(); len(writes) != 0 {
					t.Fatalf("%v (%s): sent writes %v, want 0", argv, tc.lang, writes)
				}
				if !strings.Contains(out, tc.want) || strings.Contains(errOut, "confirmation") {
					t.Fatalf("%v (%s): want %q in stdout without confirmation prompt; out=%q err=%q", argv, tc.lang, tc.want, out, errOut)
				}
			}
		})
	}
}
