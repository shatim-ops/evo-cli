// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
)

func TestPGCreateRepeatUsesFirstList(t *testing.T) {
	const accepted = "01234567-0000-4000-8000-0000000000ab"
	const op = "01234567-0000-4000-8000-0000000000cd"
	for _, scenario := range []string{"stale second list", "consistent", "duplicate name", "unreadable", "renamed", "deleted"} {
		t.Run(scenario, func(t *testing.T) {
			faultToolsIsolate(t)
			now := time.Now()
			old := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = old })
			posts, lists := 0, 0
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				switch {
				case r.Method == "POST" && r.URL.Path == "/v1/clusters":
					posts++
					fmt.Fprintf(w, `{"id":%q,"resource_id":%q,"done":false}`, op, accepted)
				case r.URL.Path == "/v1/clusters":
					if posts == 0 {
						fmt.Fprint(w, `{"clusters":[]}`)
						return true
					}
					lists++
					name, st := "new", "READY"
					extra := ""
					switch scenario {
					case "stale second list":
						if lists > 1 {
							fmt.Fprint(w, `{"clusters":[]}`)
							return true
						}
					case "unreadable":
						http.Error(w, "unavailable", 500)
						return true
					case "duplicate name":
						extra = fmt.Sprintf(`,{"id":%q,"name":"new","status":"READY"}`, goneID)
					case "renamed":
						name = "changed"
					case "deleted":
						st = "DELETED"
					}
					fmt.Fprintf(w, `{"clusters":[{"id":%q,"name":%q,"status":%q}%s]}`, accepted, name, st, extra)
				case r.URL.Path == "/v1/clusters/"+accepted:
					fmt.Fprint(w, `{"status":"CREATING"}`)
				case r.URL.Path == "/v3/quotas/usages":
					fmt.Fprint(w, `{"usages":[]}`)
				case r.URL.Path == "/v1/operations/"+op:
					fmt.Fprintf(w, `{"id":%q,"resource_id":%q,"done":%v}`, op, accepted, scenario == "deleted")
				default:
					return pgFake(w, r)
				}
				return true
			}}
			r := apiFakeRegistry(t, f)
			args := map[string]any{"name": "new", "specification_id": pgFakeStd, "confirmed": true}
			first, raw, failed := callNamed(t, r, "pg_create", args)
			if failed || first["cluster_id"] != accepted || posts != 1 || madeFiles(t, r) != 1 {
				t.Fatalf("first: %d posts, %s", posts, raw)
			}
			root, _ := r.stateDir()
			r = apiFakeRegistry(t, f)
			r.SetStateDir(root)
			if scenario == "deleted" {
				now = now.Add(2 * madeListGrace)
			}
			m, raw, failed := callNamed(t, r, "pg_create", args)
			switch scenario {
			case "renamed", "deleted":
				if failed || posts != 2 {
					t.Errorf("original name available: posts=%d: %s", posts, raw)
				}
			case "unreadable":
				if posts != 1 || madeFiles(t, r) != 1 || m["repeat_of"] == nil {
					t.Errorf("unknown: posts=%d: %s", posts, raw)
				}
			default:
				if !failed || m["reason"] != "USAGE" || m["existing_id"] != accepted || lists != 1 || posts != 1 || madeFiles(t, r) != 1 {
					t.Errorf("lists=%d posts=%d receipts=%d: %s", lists, posts, madeFiles(t, r), raw)
				}
			}
		})
	}
}
