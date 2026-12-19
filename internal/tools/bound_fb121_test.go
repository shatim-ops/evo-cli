// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// D31 (audit Fable 1.2.1): a server bound to its projects (--allow-project)
// answers a right call as the unbound one does, and names a broken setup
// for what it is.

// FB121-2: vm_get takes a VM's name in vm_id; bound, the name was checked
// against the ids of the project and the call got NOT_FOUND. A value that
// is not a UUID addresses no VM by id — the handler finds it by name in the
// server's project — so the check passes it; a UUID must still be one of
// the project's (a VM of the project may be named like a foreign VM's id:
// matching names would let that id through).
func TestProjectBound_VMGetByNameInVMID(t *testing.T) {
	f := &ownerFake{}
	r := ownerRegistry(t, f, true, ownProject)
	m, text, isErr := callNamed(t, r, "vm_get", map[string]any{"vm_id": "res-" + resMine[len(resMine)-2:]})
	if isErr && m["reason"] == "NOT_FOUND" && strings.Contains(text, "--allow-project") {
		t.Errorf("vm_get by name in vm_id on a bound server: %s", text)
	}
	m, text, _ = callNamed(t, r, "vm_get", map[string]any{"vm_id": resForeign})
	if m["reason"] != "NOT_FOUND" {
		t.Errorf("vm_get of a foreign VM's id: %s", text)
	}
}

// Under --allow-project, every tool that reads a VM card by ID must confirm
// project membership before GET /api/v1/vms/{id}, including for UUID-like
// strings with non-hex characters (which looksUUID treats as IDs) and for
// tools that never resolve VM names (tg_create).
func TestProjectBound_VMRefConfirmedBeforeReadByID(t *testing.T) {
	const (
		nonHexUUIDLike   = "00000000-0000-0000-0000-00000000000z"
		validNameLikeID  = "a0000000-0000-0000-0000-00000000000z"
		nonUUIDForeignID = "foreign-vm-id"
	)

	assertNoVMCardRead := func(t *testing.T, label string, log []string) {
		t.Helper()
		for _, q := range log {
			if strings.Contains(q, "/api/v1/vms/") {
				t.Errorf("%s: read VM card by ID without prior project confirmation: %q (log=%v)", label, q, log)
			}
		}
	}

	for _, tc := range []struct {
		name     string
		tool     string
		args     map[string]any
		wantCode string
	}{
		{"vm_console name non-hex UUID-like", "vm_console", map[string]any{"name": nonHexUUIDLike}, "NOT_FOUND"},
		{"vm_console vm_id non-hex UUID-like", "vm_console", map[string]any{"vm_id": nonHexUUIDLike}, "USAGE"},
		{"vm_console name valid-name UUID-like", "vm_console", map[string]any{"name": validNameLikeID}, "NOT_FOUND"},
		{"tg_create targets non-hex UUID-like", "tg_create", map[string]any{"name": "tg-probe", "targets": []any{map[string]any{"id": nonHexUUIDLike}}}, "NOT_FOUND"},
		{"tg_create vm_id non-hex UUID-like", "tg_create", map[string]any{"name": "tg-probe", "vm_id": nonHexUUIDLike}, "USAGE"},
		{"tg_create vm_id foreign UUID", "tg_create", map[string]any{"name": "tg-probe", "vm_id": resForeign}, "NOT_FOUND"},
		{"tg_create targets non-UUID", "tg_create", map[string]any{"name": "tg-probe", "targets": []any{map[string]any{"id": nonUUIDForeignID}}}, "NOT_FOUND"},
		{"vm_start vm_id non-hex UUID-like", "vm_start", map[string]any{"vm_id": nonHexUUIDLike}, "USAGE"},
		{"vm_start name non-hex UUID-like", "vm_start", map[string]any{"name": nonHexUUIDLike}, "NOT_FOUND"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject)
			m, text, isErr := callNamed(t, r, tc.tool, tc.args)
			if !isErr || m["reason"] != tc.wantCode {
				t.Fatalf("%s: got isErr=%v reason=%v text=%s, want %s", tc.name, isErr, m["reason"], text, tc.wantCode)
			}
			assertNoVMCardRead(t, tc.name, f.log())
		})
	}

	// vm_get accepts a valid VM name that looks like a UUID, resolves it via
	// the project's VM list, and never calls GET /api/v1/vms/{ref} directly.
	t.Run("vm_get valid-name UUID-like resolves via project list", func(t *testing.T) {
		f := &ownerFake{}
		r := ownerRegistry(t, f, true, ownProject)
		_, _, isErr := callNamed(t, r, "vm_get", map[string]any{"name": validNameLikeID})
		if !isErr {
			t.Fatal("expected error for absent VM name")
		}
		assertNoVMCardRead(t, "vm_get", f.log())
	})

	// Defense-in-depth below CheckArgs: boundToProjects itself still refuses a
	// non-hex UUID-like vm_id on tg_create with NOT_FOUND and zero VM card reads.
	t.Run("tg_create vm_id non-hex UUID-like boundToProjects defense", func(t *testing.T) {
		f := &ownerFake{}
		r := ownerRegistry(t, f, true, ownProject)
		text, isErr := r.unchecked["tg_create"](context.Background(), map[string]any{"name": "tg-probe", "vm_id": nonHexUUIDLike})
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		if !isErr || m["reason"] != "NOT_FOUND" {
			t.Fatalf("unchecked tg_create vm_id non-hex UUID-like: got isErr=%v reason=%v text=%s, want NOT_FOUND", isErr, m["reason"], text)
		}
		assertNoVMCardRead(t, "unchecked tg_create vm_id non-hex UUID-like", f.log())
	})

	// Allowed VM ID: project VM list must be queried strictly before reading
	// the VM card by ID.
	for _, tc := range []struct {
		name string
		tool string
		args map[string]any
	}{
		{"vm_console allowed UUID", "vm_console", map[string]any{"vm_id": resMine}},
		{"tg_create allowed UUID", "tg_create", map[string]any{"name": "tg-ok", "targets": []any{map[string]any{"id": resMine}}}},
		{"tg_create vm_id allowed UUID", "tg_create", map[string]any{"name": "tg-ok", "vm_id": resMine}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &ownerFake{}
			r := ownerRegistry(t, f, true, ownProject)
			_, _, _ = callNamed(t, r, tc.tool, tc.args)
			log := f.log()
			listIdx, cardIdx := -1, -1
			for i, q := range log {
				if strings.HasSuffix(q, "/api/v1/vms") && listIdx == -1 {
					listIdx = i
				}
				if strings.HasSuffix(q, "/api/v1/vms/"+resMine) && cardIdx == -1 {
					cardIdx = i
				}
			}
			if listIdx == -1 || cardIdx == -1 || listIdx >= cardIdx {
				t.Fatalf("%s: expected GET .../api/v1/vms before GET .../api/v1/vms/%s, got log=%v", tc.name, resMine, log)
			}
		})
	}
}

// FB121-5: the factory refusing a resource's project is NOT_FOUND, as for
// a resource that is gone; any other error of the factory (a broken
// profile, no key) is that error, not "not found in the projects of this
// server" — a broken setup hid under "no such resource".
func TestProjectBound_FactoryErrorIsItsOwn(t *testing.T) {
	f := &ownerFake{}
	old := httpretry.DefaultBase
	httpretry.DefaultBase = f
	t.Cleanup(func() { httpretry.DefaultBase = old })
	dir := t.TempDir()
	r := New(func(over map[string]any) (*engine.Engine, error) {
		p := ownProject
		if v, _ := over["ProjectID"].(string); v != "" {
			p = v
		}
		switch p {
		case ownOther:
			return nil, clierrors.New(clierrors.CodeConfigInvalid, "profile broken-profile: bad YAML", "Fix the profile.")
		case ownForeign:
			return nil, clierrors.Wrap(clierrors.CodeConfigInvalid, "project "+p+" is not allowed on this server", "", ErrProjectNotAllowed)
		}
		var buf bytes.Buffer
		return &engine.Engine{
			Config:   config.Config{ProjectID: p, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    provision.NewCloudRuAdapter(&http.Client{Transport: f}, ""),
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
		}, nil
	})
	r.SetStateDir(dir)
	r.SetProjectBound()
	m, text, _ := callNamed(t, r, "pg_get", map[string]any{"cluster_id": resOther})
	if m["reason"] != "CONFIG_INVALID" || !strings.Contains(text, "broken-profile") {
		t.Errorf("a factory error: want it as it is, got %s", text)
	}
	m, text, _ = callNamed(t, r, "pg_get", map[string]any{"cluster_id": resForeign})
	if m["reason"] != "NOT_FOUND" || strings.Contains(text, ownForeign) {
		t.Errorf("a project the server does not allow: want NOT_FOUND naming no project, got %s", text)
	}
}

// The check's own GET refused (403: the key may not read the resource) is
// that refusal, not NOT_FOUND: only a resource the API says is not there
// reads as gone.
func TestProjectBound_CheckGET403IsNotNotFound(t *testing.T) {
	f := &apiFake{own: func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodGet && strings.Contains(r.URL.Path, resForeign) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"message":"access denied"}`))
			return true
		}
		return false
	}}
	r := apiFakeRegistry(t, f)
	r.SetProjectBound()
	m, text, _ := callNamed(t, r, "pg_get", map[string]any{"cluster_id": resForeign})
	if m["reason"] == "NOT_FOUND" || m["reason"] == nil {
		t.Errorf("a 403 of the check: %s", text)
	}
}
