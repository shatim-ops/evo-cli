// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"sort"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// TestUntrustedIDs_VPCAndDiskJSONAndStatusOrigin verifies that cloud IDs in
// repeat create refusals, VPC/disk deletes and already_deleted answers carry
// consistent "_untrusted" markers, while evo's own status values stay outside
// "_untrusted" and cloud-originated status fields are marked.
func TestUntrustedIDs_VPCAndDiskJSONAndStatusOrigin(t *testing.T) {
	const (
		vpcID   = "00000000-0000-4000-8000-000000000101"
		diskID  = "00000000-0000-4000-8000-000000000102"
		zoneID  = "00000000-0000-4000-8000-000000000103"
		opID    = "00000000-0000-4000-8000-000000000104"
		projID  = "00000000-0000-4000-8000-000000000105"
		vpcName = "existing-vpc"
		dskName = "existing-disk"
	)

	var (
		vpcStatus  = "ACTIVE"
		vpcGone    = false
		vpcOpDone  = true
		diskGone   = false
		diskExists = true
		diskState  = "available"
	)

	fake := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		w.Header().Set("Content-Type", "application/json")
		switch {
		// VPC endpoints
		case r.URL.Host == "vpc.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs":
			_, _ = io.WriteString(w, `{"vpcs":[{"id":"`+vpcID+`","name":"`+vpcName+`","status":"`+vpcStatus+`"}]}`)
			return true
		case r.URL.Host == "vpc.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/"+vpcID:
			if vpcGone {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"code":5,"message":"not found"}`)
				return true
			}
			_, _ = io.WriteString(w, `{"id":"`+vpcID+`","name":"`+vpcName+`","status":"`+vpcStatus+`","projectId":"`+projID+`"}`)
			return true
		case r.URL.Host == "vpc.api.cloud.ru" && r.Method == http.MethodDelete && r.URL.Path == "/v1/vpcs/"+vpcID:
			_, _ = io.WriteString(w, `{"id":"`+opID+`","done":false}`)
			return true
		case r.URL.Host == "vpc.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/v1/vpcs/operations/"+opID:
			b, _ := json.Marshal(map[string]any{"id": opID, "done": vpcOpDone})
			_, _ = w.Write(b)
			return true

		// Compute / Disk endpoints
		case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones":
			_, _ = io.WriteString(w, `{"items":[{"id":"`+zoneID+`","name":"ru.AZ-1"}]}`)
			return true
		case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/disk-types":
			_, _ = io.WriteString(w, `{"items":[{"id":"dt-1","name":"SSD"}]}`)
			return true
		case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks":
			if diskExists {
				_, _ = io.WriteString(w, `{"items":[{"id":"`+diskID+`","name":"`+dskName+`","state":"`+diskState+`","size":10}],"total":1}`)
			} else {
				_, _ = io.WriteString(w, `{"items":[],"total":0}`)
			}
			return true
		case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodPost && r.URL.Path == "/api/v1/disks":
			_, _ = io.WriteString(w, `{"id":"`+diskID+`","name":"new-disk","state":"`+diskState+`","size":10}`)
			return true
		case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+diskID:
			if diskGone {
				w.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(w, `{"message":"not found"}`)
				return true
			}
			_, _ = io.WriteString(w, `{"id":"`+diskID+`","name":"`+dskName+`","state":"`+diskState+`","size":10,"project_id":"`+projID+`","vms":[]}`)
			return true
		case r.URL.Host == "compute.api.cloud.ru" && r.Method == http.MethodDelete && r.URL.Path == "/api/v1/disks/"+diskID:
			w.WriteHeader(http.StatusNoContent)
			return true
		}
		return false
	}}

	old := httpretry.DefaultBase
	httpretry.DefaultBase = fake
	t.Cleanup(func() { httpretry.DefaultBase = old })

	dir := t.TempDir()
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: projID, KeyID: "k", Secret: "s", Region: zoneID},
			Auth:     staticToken{},
			Cloud:    provision.NewCloudRuAdapter(&http.Client{Transport: fake}, ""),
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
		}, nil
	})
	r.SetStateDir(dir)

	assertMarked := func(label string, m map[string]any, text string, wantMarked, wantUnmarked []string) {
		t.Helper()
		u := stringList(m["_untrusted"])
		for _, f := range wantMarked {
			if !slices.Contains(u, f) {
				t.Errorf("%s: _untrusted %v lacks %q\n%s", label, u, f, text)
			}
		}
		for _, f := range wantUnmarked {
			if slices.Contains(u, f) {
				t.Errorf("%s: _untrusted %v must not mark evo-owned field %q\n%s", label, u, f, text)
			}
		}
	}

	// 1. Repeat vpc_create refusal: existing_id marked, evo status ("error") unmarked.
	m, text, isErr := callNamed(t, r, "vpc_create", map[string]any{"name": vpcName})
	if !isErr || m["reason"] != "USAGE" || m["existing_id"] != vpcID || m["status"] != "error" {
		t.Fatalf("vpc_create repeat refusal: %s", text)
	}
	assertMarked("vpc_create repeat", m, text, []string{"existing_id", "error", "hint"}, []string{"status", "reason"})

	// 2. Repeat disk_create refusal: existing_id marked, evo status ("error") unmarked.
	m, text, isErr = callNamed(t, r, "disk_create", map[string]any{"name": dskName, "size_gb": 10, "zone": zoneID})
	if !isErr || m["reason"] != "USAGE" || m["existing_id"] != diskID || m["status"] != "error" {
		t.Fatalf("disk_create repeat refusal: %s", text)
	}
	assertMarked("disk_create repeat", m, text, []string{"existing_id", "error", "hint"}, []string{"status", "reason"})

	// 3. vpc_delete confirmed (done -> deleted): id and operation_id marked, evo status ("deleted") unmarked.
	vpcOpDone = true
	m, text, isErr = callNamed(t, r, "vpc_delete", map[string]any{"id": vpcID, "confirmed": true})
	if isErr || m["status"] != "deleted" || m["id"] != vpcID {
		t.Fatalf("vpc_delete deleted: %s", text)
	}
	assertMarked("vpc_delete deleted", m, text, []string{"id", "operation_id"}, []string{"status"})

	// 4. vpc_delete confirmed (wait=false -> deleting): id, operation_id, next_args marked, evo status ("deleting") unmarked.
	m, text, isErr = callNamed(t, r, "vpc_delete", map[string]any{"id": vpcID, "confirmed": true, "wait": false})
	if isErr || m["status"] != "deleting" || m["id"] != vpcID {
		t.Fatalf("vpc_delete deleting: %s", text)
	}
	assertMarked("vpc_delete deleting", m, text, []string{"id", "operation_id", "next_args"}, []string{"status"})

	// 5. vpc_delete status origin: cloud status ("CREATING" / "DELETING") in resource_status & target is marked,
	// while evo's top-level status ("error" / "deleting") is not marked.
	vpcStatus = "CREATING"
	m, text, isErr = callNamed(t, r, "vpc_delete", map[string]any{"id": vpcID})
	if !isErr || m["status"] != "error" || m["resource_status"] != "CREATING" {
		t.Fatalf("vpc_delete creating refusal: %s", text)
	}
	assertMarked("vpc_delete creating", m, text, []string{"resource_status", "target", "error", "hint"}, []string{"status", "reason"})

	vpcStatus = "DELETING"
	m, text, isErr = callNamed(t, r, "vpc_delete", map[string]any{"id": vpcID})
	if isErr || m["status"] != "deleting" || m["resource_status"] != "DELETING" {
		t.Fatalf("vpc_delete already_deleting: %s", text)
	}
	assertMarked("vpc_delete already_deleting", m, text, []string{"resource_status", "target"}, []string{"status", "already_deleting"})
	vpcStatus = "ACTIVE"

	// 6. disk_delete confirmed (deleted): disk_id marked, evo status ("deleted") unmarked.
	m, text, isErr = callNamed(t, r, "disk_delete", map[string]any{"disk_id": diskID, "confirmed": true})
	if isErr || m["status"] != "deleted" || m["disk_id"] != diskID {
		t.Fatalf("disk_delete deleted: %s", text)
	}
	assertMarked("disk_delete deleted", m, text, []string{"disk_id"}, []string{"status"})

	// 7. disk_create success (available -> created): cloud disk object (id, name, state) is marked,
	// while evo's top-level status ("created") stays unmarked; creating state marks disk_id and disk_state.
	diskExists = false
	diskState = "available"
	m, text, isErr = callNamed(t, r, "disk_create", map[string]any{"name": "new-disk", "size_gb": 10, "zone": zoneID, "confirmed": true})
	if isErr || m["status"] != "created" || m["disk"] == nil {
		t.Fatalf("disk_create created: %s", text)
	}
	assertMarked("disk_create created", m, text, []string{"disk"}, []string{"status"})

	diskState = "creating"
	r.SetCallBudget(containerBudget)
	m, text, isErr = callNamed(t, r, "disk_create", map[string]any{"name": "creating-disk", "size_gb": 10, "zone": zoneID, "confirmed": true})
	if isErr || (m["status"] != "creating" && m["status"] != "waiting") || m["disk_id"] != diskID {
		t.Fatalf("disk_create creating: %s", text)
	}
	assertMarked("disk_create creating", m, text, []string{"disk", "disk_id", "disk_state", "next_args"}, []string{"status"})

	// 8. already_deleted for both VPC and disk: cloud ID marked, evo status ("already_deleted") & existed unmarked.
	vpcGone = true
	diskGone = true
	for _, confirmed := range []bool{false, true} {
		m, text, isErr = callNamed(t, r, "vpc_delete", map[string]any{"id": vpcID, "confirmed": confirmed})
		if isErr || m["status"] != "already_deleted" || m["existed"] != false || m["id"] != vpcID {
			t.Fatalf("vpc_delete already_deleted confirmed=%v: %s", confirmed, text)
		}
		assertMarked("vpc_delete already_deleted", m, text, []string{"id"}, []string{"status", "existed"})

		m, text, isErr = callNamed(t, r, "disk_delete", map[string]any{"disk_id": diskID, "confirmed": confirmed})
		if isErr || m["status"] != "already_deleted" || m["existed"] != false || m["disk_id"] != diskID {
			t.Fatalf("disk_delete already_deleted confirmed=%v: %s", confirmed, text)
		}
		assertMarked("disk_delete already_deleted", m, text, []string{"disk_id"}, []string{"status", "existed"})
	}
}

// TestAlreadyDeleted_MarksTargetIDConsistently verifies across every declared
// delete tool that already_deleted marks its target identifier field in
// "_untrusted" and keeps evo's own status and existed fields unmarked.
func TestAlreadyDeleted_MarksTargetIDConsistently(t *testing.T) {
	r := goneRegistry(t)
	var names []string
	for name := range allDeletes() {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		d := decls[name].Delete
		for _, confirmed := range []bool{false, true} {
			args := goneArgs(name, d)
			if confirmed {
				args["confirmed"] = true
			}
			m, text, isErr := callNamed(t, r, name, args)
			if isErr || m["status"] != "already_deleted" {
				t.Fatalf("%s confirmed=%v: expected already_deleted, got %s", name, confirmed, text)
			}
			u := stringList(m["_untrusted"])
			if !slices.Contains(u, d.arg) {
				t.Errorf("%s confirmed=%v: already_deleted _untrusted %v lacks target key %q\n%s", name, confirmed, u, d.arg, text)
			}
			for _, evoField := range []string{"status", "existed"} {
				if slices.Contains(u, evoField) {
					t.Errorf("%s confirmed=%v: already_deleted _untrusted %v must not mark evo field %q\n%s", name, confirmed, u, evoField, text)
				}
			}
		}
	}
}
