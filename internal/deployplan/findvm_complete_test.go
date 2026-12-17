// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestFindVMByName_RequiresCompleteListAndUniqueValidRows(t *testing.T) {
	const (
		proj = "00000019-1111-4111-8111-000000000001"
		vmA  = "00000019-1111-4111-8111-00000000000a"
		vmB  = "00000019-1111-4111-8111-00000000000b"
	)

	makeAdapter := func(t *testing.T, body string) *provision.CloudRuAdapter {
		t.Helper()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(w, body)
		}))
		t.Cleanup(srv.Close)
		return provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	}

	t.Run("incomplete envelope without total returns error", func(t *testing.T) {
		cloud := makeAdapter(t, `{"items":[{"id":"`+vmA+`","name":"app","state":"running"}]}`)
		if vm, err := findVMByName(context.Background(), cloud, proj, "app"); err == nil || vm != nil {
			t.Fatalf("findVMByName(no total) = (%v, %v), want (nil, error)", vm, err)
		}
	})

	t.Run("duplicate live VMs with same name returns error", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"items": []map[string]any{
				{"id": vmA, "name": "app", "state": "running"},
				{"id": vmB, "name": "app", "state": "running"},
			},
			"total": 2,
		})
		cloud := makeAdapter(t, string(body))
		if vm, err := findVMByName(context.Background(), cloud, proj, "app"); err == nil || vm != nil {
			t.Fatalf("findVMByName(duplicate) = (%v, %v), want (nil, error)", vm, err)
		}
	})

	t.Run("second live VM with empty name returns error", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"items": []map[string]any{
				{"id": vmA, "name": "app", "state": "running"},
				{"id": vmB, "name": "", "state": "running"},
			},
			"total": 2,
		})
		cloud := makeAdapter(t, string(body))
		if vm, err := findVMByName(context.Background(), cloud, proj, "app"); err == nil || vm != nil {
			t.Fatalf("findVMByName(empty name) = (%v, %v), want (nil, error)", vm, err)
		}
	})

	t.Run("unique valid VM returns match", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"items": []map[string]any{
				{"id": vmA, "name": "app", "state": "running"},
				{"id": vmB, "name": "other", "state": "running"},
			},
			"total": 2,
		})
		cloud := makeAdapter(t, string(body))
		vm, err := findVMByName(context.Background(), cloud, proj, "app")
		if err != nil || vm == nil || vm.ID != vmA {
			t.Fatalf("findVMByName(unique) = (%v, %v), want %s", vm, err, vmA)
		}
	})

	t.Run("duplicate row with same ID returns error", func(t *testing.T) {
		body, _ := json.Marshal(map[string]any{
			"items": []map[string]any{
				{"id": vmA, "name": "app", "state": "running"},
				{"id": vmA, "name": "app", "state": "running"},
			},
			"total": 2,
		})
		cloud := makeAdapter(t, string(body))
		if vm, err := findVMByName(context.Background(), cloud, proj, "app"); err == nil || vm != nil {
			t.Fatalf("findVMByName(duplicate same ID) = (%v, %v), want (nil, error)", vm, err)
		}
	})

	t.Run("placeholder and control char IDs return error", func(t *testing.T) {
		for _, bad := range []string{"<nil>", "null", "undefined", "!!", " ", "id\nline"} {
			body, _ := json.Marshal(map[string]any{
				"items": []map[string]any{
					{"id": bad, "name": "app", "state": "running"},
				},
				"total": 1,
			})
			cloud := makeAdapter(t, string(body))
			if vm, err := findVMByName(context.Background(), cloud, proj, "app"); err == nil || vm != nil {
				t.Fatalf("findVMByName(bad id %q) = (%v, %v), want (nil, error)", bad, vm, err)
			}
		}
	})
}
