// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// choiceArgNames are the resource shape / encryption key arguments that must
// never silently fall back to a default when passed as empty or whitespace
// (D100 extension, #2571).
var choiceArgNames = []string{"kms_key_id", "flavor", "specification_id"}

// choiceListFilters are list-tool filter arguments that share a name with
// choiceArgNames and already get minLength: 1 through listSpecs.
var choiceListFilters = map[string]string{
	"vm_list flavor": "list filter declared in listSpecs (already minLength: 1)",
}

// An empty or whitespace kms_key_id, flavor or specification_id is refused
// USAGE before preview on every tool that declares it, while omitting the key
// stays allowed (#2571). The list is closed across the whole registry.
func TestChoiceArgs_EmptyRefusedAndDeclared(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		t.Run(lang, func(t *testing.T) {
			r := New(nil)
			checked := 0
			for name, d := range decls {
				tl, ok := r.Lookup(name)
				for _, arg := range d.Choice {
					if !ok {
						t.Fatalf("%s: declared, not a tool", name)
					}
					checked++
					// Absence of the key is valid at the schema layer.
					if err := CheckArgs(tl, map[string]any{}); err != nil {
						t.Errorf("%s without %s: CheckArgs refused absent key: %v", name, arg, err)
					}
					for _, v := range []string{"", " ", "\t\n "} {
						err := CheckArgs(tl, map[string]any{arg: v})
						if err == nil || !strings.Contains(err.Error(), arg) {
							t.Errorf("%s %s=%q: not refused USAGE by CheckArgs: %v", name, arg, v, err)
						}
						m, text, isErr := callNamed(t, r, name, map[string]any{arg: v})
						if !isErr || m["status"] == "confirmation_required" {
							t.Errorf("%s %s=%q: handler did not refuse before preview: %s", name, arg, v, text)
							continue
						}
						wantReason(t, name+" "+arg, m, text, "USAGE")
					}
				}
			}
			if checked != 11 {
				t.Fatalf("checked %d choice pairs, want 11 (update if tools changed)", checked)
			}
			for _, tl := range r.Tools() {
				props, _ := tl.InputSchema["properties"].(map[string]any)
				for name := range props {
					if !slices.Contains(choiceArgNames, name) {
						continue
					}
					if choiceListFilters[tl.Name+" "+name] != "" {
						for _, v := range []string{"", " "} {
							if err := CheckArgs(tl, map[string]any{name: v}); err == nil {
								t.Errorf("%s %s=%q: list filter must also refuse empty value", tl.Name, name, v)
							}
						}
						continue
					}
					if !slices.Contains(decls[tl.Name].Choice, name) {
						t.Errorf("%s %s: must be declared in Decl.Choice (#2571)", tl.Name, name)
					}
				}
			}
		})
	}
}

// Omitting kms_key_id, flavor or specification_id still reaches preview / plan
// with the default, whereas passing "" or "   " refuses USAGE before preview
// and sends zero cloud requests (#2571).
func TestChoiceArgs_AbsentDiffersFromEmpty(t *testing.T) {
	t.Run("secret_create kms_key_id", func(t *testing.T) {
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method == http.MethodGet && strings.Contains(r.URL.Host, "secret") {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"secrets":[]}`))
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)
		for _, bad := range []string{"", "   "} {
			m, text, isErr := callNamed(t, r, "secret_create", map[string]any{"path": "app/db", "value": "s", "kms_key_id": bad})
			if !isErr || m["status"] == "confirmation_required" {
				t.Fatalf("kms_key_id=%q: want USAGE before preview, got: %s", bad, text)
			}
			wantReason(t, "secret_create empty kms_key_id", m, text, "USAGE")
		}
		if n := f.count(); n != 0 {
			t.Errorf("empty kms_key_id sent %d HTTP requests, want 0", n)
		}
		// Absent key proceeds to preview.
		m, text, _ := callNamed(t, r, "secret_create", map[string]any{"path": "app/db", "value": "s"})
		if m["status"] != "confirmation_required" {
			t.Fatalf("secret_create without kms_key_id: want preview, got: %s", text)
		}
	})

	t.Run("k8s flavor", func(t *testing.T) {
		f := &raAPI{flavors: `[{"flavorId":"fl-2-4","name":"gen-2-4","cpu":2,"ram":4}]`}
		r := raRegistry(t, f, raCloud{
			subnets: raSubnets(),
			sgs:     []*provision.SecurityGroup{{ID: "sg-az1", Name: "SSH-access_ru.AZ-1", AvailabilityZoneID: raAZ1}},
		}, nil)
		for _, tc := range []struct {
			tool string
			base map[string]any
		}{
			{"k8s_plan", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "00000000-0000-0000-0000-000000000001"}},
			{"k8s_create", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "00000000-0000-0000-0000-000000000001"}},
			{"k8s_add_nodepool", map[string]any{"cluster_id": "00000000-0000-0000-0000-000000000002"}},
		} {
			for _, bad := range []string{"", "   "} {
				args := map[string]any{"flavor": bad}
				for k, v := range tc.base {
					args[k] = v
				}
				m, text, isErr := callNamed(t, r, tc.tool, args)
				if !isErr || m["status"] == "confirmation_required" {
					t.Fatalf("%s flavor=%q: want USAGE before preview, got: %s", tc.tool, bad, text)
				}
				wantReason(t, tc.tool+" empty flavor", m, text, "USAGE")
			}
		}
		if n := f.postCount(); n != 0 {
			t.Errorf("empty flavor sent %d POST", n)
		}
		// Absent flavor proceeds to plan / preview.
		m, text, _ := callNamed(t, r, "k8s_create", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": "00000000-0000-0000-0000-000000000001"})
		if m["status"] != "confirmation_required" {
			t.Fatalf("k8s_create without flavor: want preview, got: %s", text)
		}
	})

	t.Run("dbaas specification_id", func(t *testing.T) {
		f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
			if r.Method != http.MethodGet {
				return false
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case strings.HasSuffix(r.URL.Path, "/v1/clusters") && strings.Contains(r.URL.Host, "postgresql"):
				_, _ = w.Write([]byte(`{"clusters":[]}`))
				return true
			case strings.Contains(r.URL.Host, "postgresql") && strings.HasSuffix(r.URL.Path, "/versions"):
				_, _ = w.Write([]byte(`{"versions":[{"name":"16"}]}`))
				return true
			case strings.Contains(r.URL.Host, "postgresql") && strings.HasSuffix(r.URL.Path, "/specifications"):
				_, _ = w.Write([]byte(`{"specifications":[{"id":"sp-pg","cpu":2,"memory":4,"deployment_mode":"standard","min_storage":50,"max_hosts":2}]}`))
				return true
			}
			return false
		}}
		r := apiFakeRegistry(t, f)
		for _, tool := range []string{"pg_create", "kafka_create", "redis_create"} {
			for _, bad := range []string{"", "   "} {
				m, text, isErr := callNamed(t, r, tool, map[string]any{"name": "svc", "specification_id": bad})
				if !isErr || m["status"] == "confirmation_required" {
					t.Fatalf("%s specification_id=%q: want USAGE before preview, got: %s", tool, bad, text)
				}
				wantReason(t, tool+" empty specification_id", m, text, "USAGE")
			}
		}
		if n := f.count(); n != 0 {
			t.Errorf("empty specification_id sent %d HTTP requests, want 0", n)
		}
		// Absent specification_id with cpu+ram proceeds to preview.
		m, text, _ := callNamed(t, r, "pg_create", map[string]any{"name": "svc", "cpu": float64(2), "ram": float64(4)})
		if m["status"] != "confirmation_required" {
			t.Fatalf("pg_create without specification_id: want preview, got: %s", text)
		}
	})
}
