// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

// D59 (final Grok run on 1.5.0 rc.1): disk_delete of a disk attached to a
// VM asked for consent, and the platform refused the delete after it (422
// «Primary disk can not be deleted without vm», API_ERROR, exit 5). The
// disk's VMs are in the GetDisk answer planDiskDelete reads already (D26):
// the call is refused before the question, USAGE, with the way out — a
// boot disk goes with its VM (destroy), a data disk is detached first
// (disk_detach). Nothing is deleted.
func TestDiskDelete_AttachedRefusedBeforeTheQuestion(t *testing.T) {
	for _, c := range []struct {
		label, vms string
		want       []string
	}{
		{"boot disk", `[{"id":"` + liveID + `","name":"web","primary":true,"state":"running"}]`, []string{"web", "destroy"}},
		{"data disk", `[{"id":"` + liveID + `","name":"web","primary":false,"state":"running"}]`, []string{"web", "disk_detach"}},
		// A shared disk on two VMs: the way out for each (review Qwen #601).
		{"two VMs", `[{"id":"` + liveID + `","name":"web","primary":true},{"id":"00000000-0000-4000-8000-0000000000e9","name":"db","primary":false}]`,
			[]string{"web", "db", "destroy", "disk_detach"}},
	} {
		for _, confirmed := range []bool{false, true} {
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, "/api/v1/disks/") {
					return false
				}
				_, _ = io.WriteString(w, `{"id":"`+liveID+`","name":"data","state":"in_use","bootable":true,"vms":`+c.vms+`}`)
				return true
			}}
			r := apiFakeRegistry(t, f)
			m, text, isErr := callNamed(t, r, "disk_delete", map[string]any{"disk_id": liveID, "confirmed": confirmed})
			hint, _ := m["hint"].(string)
			if !isErr || m["reason"] != clerrors.CodeUsage || m["status"] == "confirmation_required" {
				t.Errorf("%s (confirmed=%v): want USAGE before the question: %s", c.label, confirmed, text)
			}
			// The VMs are a data field of the answer, marked untrusted.
			vms, _ := m["attached_vms"].([]any)
			first, _ := func() (map[string]any, bool) {
				if len(vms) == 0 {
					return nil, false
				}
				v, ok := vms[0].(map[string]any)
				return v, ok
			}()
			if first["id"] != liveID || first["name"] != "web" || first["primary"] == nil {
				t.Errorf("%s: attached_vms %v", c.label, m["attached_vms"])
			}
			// The VMs are the cloud's; the error, its hint and disk_id are
			// marked as every answer's are (alwaysUntrusted, #2254, #2499).
			if u, _ := m["_untrusted"].([]any); len(u) != 4 || !slices.Contains(u, any("attached_vms")) || !slices.Contains(u, any("error")) || !slices.Contains(u, any("hint")) || !slices.Contains(u, any("disk_id")) {
				t.Errorf("%s: _untrusted %v", c.label, m["_untrusted"])
			}
			for _, w := range c.want {
				if !strings.Contains(text, w) {
					t.Errorf("%s: the answer does not name %q: %s (hint %q)", c.label, w, text, hint)
				}
			}
			for _, call := range f.calls {
				if strings.HasPrefix(call, http.MethodDelete) {
					t.Errorf("%s: %s", c.label, call)
				}
			}
		}
	}
}

// Deleting a disk already in deleting must answer already_deleting with zero
// DELETE requests and no confirmation prompt.
func TestDiskDelete_DeletingAnsweredWithoutDelete(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		deletes := 0
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			if r.Method != http.MethodGet {
				deletes++
				w.WriteHeader(http.StatusConflict)
				_, _ = io.WriteString(w, `{"message":"disk is deleting"}`)
				return true
			}
			if strings.HasPrefix(r.URL.Path, "/api/v1/disks/") {
				_, _ = io.WriteString(w, `{"id":"`+liveID+`","name":"data","state":"deleting","vms":[]}`)
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)
		m, text, isErr := callNamed(t, r, "disk_delete", map[string]any{"disk_id": liveID, "confirmed": confirmed})
		if isErr || m["status"] != "deleting" || m["already_deleting"] != true || m["resource_status"] != "deleting" {
			t.Errorf("confirmed=%v: want already_deleting without question, got %s", confirmed, text)
		}
		if deletes != 0 {
			t.Errorf("confirmed=%v: sent %d write(s), want 0: %v", confirmed, deletes, f.calls)
		}
		target, _ := m["target"].(map[string]any)
		if target["id"] != liveID || target["name"] != "data" || target["status"] != "deleting" {
			t.Errorf("confirmed=%v: unexpected target %v", confirmed, m["target"])
		}
	}
}
