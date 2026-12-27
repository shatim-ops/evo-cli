// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"strings"
	"testing"
)

func TestDiskResize_HostAdvice(t *testing.T) {
	bm := []any{map[string]any{"id": "bm-1"}}
	for _, tc := range []struct {
		name         string
		vms, servers []any
		want         string
	}{
		{"Bare Metal", []any{}, bm, "Bare Metal"},
		{"Bare Metal without vms", nil, bm, "Bare Metal"},
		{"unidentified", []any{}, []any{}, ""},
		{"boot disk on VM", []any{map[string]any{"id": agentDiskVM}}, []any{}, "/dev/vda"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := map[string]any{"id": faultDisk, "state": "in_use", "bootable": true, "size": float64(20), "servers": tc.servers}
			if tc.vms != nil {
				d["vms"] = tc.vms
			}
			r, c := agentDiskWorld(t, d)
			for _, confirmed := range []bool{false, true} {
				m, text, failed := callNamed(t, r, "disk_resize", map[string]any{"disk_id": faultDisk, "size_gb": float64(40), "confirmed": confirmed})
				advice := stringArg(m, "message")
				if confirmed {
					advice = stringArg(m, "note")
					if failed || len(c.writes) != 1 {
						t.Fatal(text)
					}
				} else if m["status"] != "confirmation_required" || len(c.writes) != 0 {
					t.Fatal(text)
				}
				if advice == "" || strings.Contains(advice, "Bare Metal") != (tc.want == "Bare Metal") || strings.Contains(advice, "/dev/vda") != (confirmed && tc.want == "/dev/vda") {
					t.Fatal(text)
				}
				if len(tc.vms) == 0 && (strings.Contains(advice, "VM") || strings.Contains(advice, "ВМ")) {
					t.Fatal(text)
				}
			}
		})
	}
}

func TestDiskResize_RejectsMalformedAttachments(t *testing.T) {
	for _, key := range []string{"vms", "servers"} {
		for _, value := range []any{nil, "bad", []any{map[string]any{"id": ""}}} {
			r, c := agentDiskWorld(t, map[string]any{"id": faultDisk, "state": "available", "size": float64(20), key: value})
			for _, confirmed := range []bool{false, true} {
				m, text, failed := callNamed(t, r, "disk_resize", map[string]any{"disk_id": faultDisk, "size_gb": float64(40), "confirmed": confirmed})
				if !failed || m["reason"] != "API_ERROR" || len(c.writes) != 0 {
					t.Fatal(text)
				}
			}
		}
	}
}
