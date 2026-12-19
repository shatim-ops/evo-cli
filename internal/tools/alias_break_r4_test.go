// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import "testing"

// Пробельная строка в одном из пары аргументов после TrimSpace исчезает,
// и остаётся второй. Оба поля при этом были переданы.
func TestBreakR4_R4_11_WhitespaceAliasSilentlyTaken(t *testing.T) {
	id := "00000000-0000-4000-8000-000000000001"
	runUsageCases(t, []usageCase{
		{"vm_get", map[string]any{"vm_id": " ", "name": "web"}, "not both"},
		{"vm_get", map[string]any{"vm_id": id, "name": " \t"}, "not both"},
		{"vm_start", map[string]any{"vm_id": " ", "name": "web"}, "not both"},
		{"destroy", map[string]any{"vm_id": " ", "name": "web"}, "not both"},
		{"deploy", map[string]any{"image": "ubuntu", "image_id": " "}, "not both"},
		{"provision", map[string]any{"image": "ubuntu", "image_id": " "}, "not both"},
		{"image_get", map[string]any{"image": " ", "image_id": id}, "not both"},
		{"image_get", map[string]any{"image": "ubuntu", "image_id": " "}, "not both"},
		{"backup_create", map[string]any{"name": "bk", "vm_id": " ", "disk_id": id}, "not both"},
		{"release_floating_ip", map[string]any{"id": " ", "ip_address": "192.0.2.10"}, "not both"},
		{"vpc_route_create", map[string]any{"vpc_id": id, "subnet": "10.0.0.0/24", "next_hop_vm_id": " ", "next_hop_vip_id": id}, "pass one next hop"},
		// REL-10: пустое значение называется раньше расхождения пары.
		{"pg_get", map[string]any{"id": " ", "cluster_id": id}, "empty value of id"},
		{"pg_delete", map[string]any{"id": " ", "cluster_id": id, "confirmed": true}, "empty value of id"},
		// REL-11: у tg_create пробельный vm_id даёт empty value of vm_id.
		{"tg_create", map[string]any{"name": "tg", "vm_id": " ", "targets": []any{map[string]any{"id": id}}}, "empty value of vm_id"},
	})
}
