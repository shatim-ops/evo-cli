// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func TestInterruptedRecordDeletionRetainsItsOperation(t *testing.T) {
	for _, tc := range []struct {
		name, project string
		localCreate   bool
	}{
		{"local creation receipt", dbaasProject, true},
		{"existing cloud record", dbaasProject, false},
		{"existing cloud record in uppercase project", strings.ToUpper(dbaasProject), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			root := t.TempDir()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			deletes, polls := 0, 0
			api := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch req.URL.Path {
				case "/v1/publicZones":
					fmt.Fprintf(w, `{"zones":[{"id":%q,"domain":"east.example."}]}`, receiptZone)
				case "/v1/privateZones":
					io.WriteString(w, `{"zones":[]}`)
				case "/v1/publicRecordsSole":
					if req.Method == http.MethodPost {
						fmt.Fprintf(w, `{"id":%q}`, receiptOperationID)
					} else {
						io.WriteString(w, `{"records":[]}`)
					}
				case "/v1/publicRecordsSole/" + resMine:
					if req.Method == http.MethodDelete {
						deletes++
						fmt.Fprintf(w, `{"id":%q}`, resOther)
					} else {
						fmt.Fprintf(w, `{"id":%q,"publicZoneId":%q,"name":"www","type":"A"}`, resMine, receiptZone)
					}
				case "/v1/operations/" + resOther:
					polls++
					if polls == 1 {
						cancel()
					}
					fmt.Fprintf(w, `{"id":%q,"done":false}`, resOther)
				default:
					t.Fatalf("unexpected %s %s", req.Method, req.URL.Path)
				}
				return true
			}}
			fresh := func() *Registry {
				r := apiFakeRegistry(t, api)
				build := r.newEngine
				r.newEngine = func(overrides map[string]any) (*engine.Engine, error) {
					eng, err := build(overrides)
					eng.Config.ProjectID = tc.project
					return eng, err
				}
				r.SetStateDir(root)
				r.SetProjectPolicy(projectscope.New([]string{dbaasProject}))
				return r
			}
			r := fresh()
			if tc.localCreate {
				_, text, bad := callNamed(t, r, "dns_record_create", map[string]any{"zone_id": receiptZone, "type": "public", "name": "www", "record_type": "A", "value": "192.0.2.1", "confirmed": true})
				if bad || madeFiles(t, r) != 1 {
					t.Fatal(text)
				}
			}
			remove, _ := r.Lookup("dns_record_delete")
			text, bad := remove.Handler(ctx, map[string]any{"record_id": resMine, "type": "public", "confirmed": true})
			var reply map[string]any
			if json.Unmarshal([]byte(text), &reply) != nil || !bad || reply["reason"] != clierrors.ReasonInterrupted ||
				reply["operation_id"] != resOther || deletes != 1 || polls != 1 {
				t.Fatalf("deletes=%d polls=%d: %s", deletes, polls, text)
			}
			owner, known := r.ops.lookup("dns", resOther)
			if !known || owner.project != dbaasProject || owner.fingerprint == "" || owner.conflict {
				t.Fatalf("owner of returned operation: %+v, known=%t", owner, known)
			}
			read := func(reg *Registry) {
				t.Helper()
				m, reply, bad := callNamed(t, reg, "dns_operation", map[string]any{"operation_id": resOther})
				if bad || m["id"] != resOther {
					t.Fatal(reply)
				}
			}
			read(r)
			if tc.localCreate {
				restarted := fresh()
				if saved, ok := restarted.savedNetworkOperation(context.Background(), "dns", resOther); !ok || saved != owner {
					t.Fatalf("persisted owner %+v, known=%t, want %+v", saved, ok, owner)
				}
				read(restarted)
			}
		})
	}
}
