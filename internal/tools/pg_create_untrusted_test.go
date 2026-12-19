// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"fmt"
	"net/http"
	"slices"
	"testing"
)

func TestPGCreateMarksCloudFields(t *testing.T) {
	faultToolsIsolate(t)
	for _, tc := range []struct{ name, suffix string }{
		{"ordinary", ""}, {"multiline", "\nsecond line"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			subnetName := "main" + tc.suffix
			clusterID := auditUUID + tc.suffix
			r := apiFakeRegistry(t, &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
				switch {
				case req.URL.Path == "/api/v1/subnets":
					fmt.Fprintf(w, `{"items":[{"id":"sn-1","name":%q,"default":true,"availability_zone":{"id":%q,"name":"ru.AZ-1"}}]}`, subnetName, zoneAZ1)
				case req.Method == http.MethodPost && req.URL.Path == "/v1/clusters":
					fmt.Fprintf(w, `{"id":"op-1","resource_id":%q}`, clusterID)
				case req.URL.Path == "/v1/clusters/"+clusterID:
					fmt.Fprint(w, `{"status":"CREATING"}`)
				case req.URL.Path == "/v3/quotas/usages":
					fmt.Fprint(w, `{"usages":[]}`)
				default:
					return pgFake(w, req)
				}
				return true
			}})
			args := map[string]any{"name": "new", "specification_id": pgFakeStd}
			preview, raw, isErr := callNamed(t, r, "pg_create", args)
			willCreate, _ := preview["will_create"].(map[string]any)
			if !isErr || preview["status"] != "confirmation_required" || willCreate["subnet_name"] != subnetName {
				t.Fatalf("unexpected pg_create preview: %s", raw)
			}
			if !slices.Contains(marked(preview), "will_create") {
				t.Errorf("preview _untrusted = %v, missing will_create", marked(preview))
			}

			args["confirmed"] = true
			answer, raw, isErr := callNamed(t, r, "pg_create", args)
			created, _ := answer["created"].(map[string]any)
			if isErr || answer["status"] != "creating" || created["subnet_name"] != subnetName || answer["cluster_id"] != clusterID {
				t.Fatalf("unexpected pg_create answer: %s", raw)
			}
			for _, field := range []string{"created", "cluster_id"} {
				if !slices.Contains(marked(answer), field) {
					t.Errorf("create _untrusted = %v, missing %s", marked(answer), field)
				}
			}
		})
	}
}
