// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// placeKinds are the resources of the project another one is made in: a
// subnet, a VPC, a security group.
var placeKinds = []*ownerKind{kindSubnet, kindVPC, kindSG}

// placesWithoutKind are the arguments that name a place of a resource but
// have no ownerKind: a subnet checked by its list (whyListed), the type of
// a disk from the catalogue of the zone, or the VM a disk is placed in and
// attached to.
var placesWithoutKind = map[string]bool{"subnet_id": true, "nodes_subnet_id": true, "disk_type": true, "attach_to": true}

// An empty value of an argument that names where a resource lives inside
// the project — a subnet, a VPC, a security group, the type of a disk — is
// refused USAGE before the call, as the project and the zone are (D100):
// it was read as «not given», and the resource was made in the default
// place with exit 0 («Риск», 177; owner's decision of #1597, (а)). Every
// such argument of a changing tool is declared (Decl.Place): one of the
// kinds of a place, or a place without a kind.
func TestPlaceArgs_EmptyRefusedAndDeclared(t *testing.T) {
	r := New(nil)
	checked := 0
	for _, tl := range r.Tools() {
		if !tl.Mutating {
			continue
		}
		props, _ := tl.InputSchema["properties"].(map[string]any)
		for name := range props {
			place := placesWithoutKind[name]
			for _, a := range decls[tl.Name].IDArgs {
				if a.name != name {
					continue
				}
				switch {
				case a.target:
					// The resource a call deletes or changes is not where
					// another one lives.
					place = false
				case slices.Contains(placeKinds, a.kind):
					place = true
				}
			}
			if !place {
				continue
			}
			if !slices.Contains(decls[tl.Name].Place, name) {
				t.Errorf("%s %s: names where the resource lives, not declared in Decl.Place", tl.Name, name)
				continue
			}
			checked++
			for _, v := range []string{"", "  "} {
				err := CheckArgs(tl, map[string]any{name: v})
				if err == nil || !strings.Contains(err.Error(), name) {
					t.Errorf("%s %s=%q: an empty value is not refused USAGE before the call: %v", tl.Name, name, v, err)
				}
			}
		}
	}
	if checked < 14 {
		t.Fatalf("only %d places checked: the walk lost the tools", checked)
	}
}

// Explicit empty or whitespace attach_to on disk_create must return USAGE with
// zero HTTP calls (both with and without confirmed, in EN and RU), while
// omitting attach_to keeps creating an unattached disk available (D100).
func TestPlaceArgs_DiskCreateAttachToEmptyRefusedAndOmittedAllowed(t *testing.T) {
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })
	const (
		zoneID = "00000000-0000-4000-8000-0000000000a1"
		diskID = "00000000-0000-4000-8000-0000000000d1"
	)

	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			var hits atomic.Int32
			f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
				hits.Add(1)
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
					_, _ = w.Write([]byte(`{"items":[],"total":0}`))
					return true
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/disks":
					w.WriteHeader(http.StatusCreated)
					_, _ = w.Write([]byte(`{"id":"` + diskID + `","name":"qa","state":"available"}`))
					return true
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+diskID:
					_, _ = w.Write([]byte(`{"id":"` + diskID + `","name":"qa","state":"available"}`))
					return true
				}
				return false
			}}
			r := apiFakeRegistry(t, f)

			for _, bad := range []string{"", "  ", "\t "} {
				for _, confirmed := range []bool{false, true} {
					m, text, isErr := callNamed(t, r, "disk_create", map[string]any{
						"name":      "qa",
						"size_gb":   float64(5),
						"zone":      zoneID,
						"disk_type": "SSD",
						"attach_to": bad,
						"confirmed": confirmed,
					})
					if !isErr || m["reason"] != clierrors.CodeUsage || m["status"] == "confirmation_required" {
						t.Fatalf("attach_to=%q confirmed=%v: want USAGE before preview/write, got isErr=%v text=%s", bad, confirmed, isErr, text)
					}
				}
			}
			if n := hits.Load(); n != 0 {
				t.Fatalf("empty/whitespace attach_to sent %d HTTP requests, want 0", n)
			}

			// Omitting attach_to stays allowed: preview and confirmed unattached create both work.
			mPrev, textPrev, isErrPrev := callNamed(t, r, "disk_create", map[string]any{
				"name":      "qa",
				"size_gb":   float64(5),
				"zone":      zoneID,
				"disk_type": "SSD",
			})
			if !isErrPrev || mPrev["status"] != "confirmation_required" {
				t.Fatalf("omitted attach_to preview: want confirmation_required, got isErr=%v text=%s", isErrPrev, textPrev)
			}
			mCreate, textCreate, isErrCreate := callNamed(t, r, "disk_create", map[string]any{
				"name":      "qa",
				"size_gb":   float64(5),
				"zone":      zoneID,
				"disk_type": "SSD",
				"confirmed": true,
			})
			if isErrCreate || mCreate["status"] != "created" {
				t.Fatalf("omitted attach_to create: want created, got isErr=%v text=%s", isErrCreate, textCreate)
			}
		})
	}
}
