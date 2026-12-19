// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package cli

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// When .evo or .evo/intents is a symlink to an empty external directory, a
// mutating CLI call must fail closed with CONFIG_INVALID, send 0 cloud
// mutations, and leave the external directory completely empty (no intents/
// subdirectory and no .lock file).
func TestCLI_SymlinkIntentsDirLeavesExternalTargetEmpty(t *testing.T) {
	const vmID = "00000019-eeee-4111-8111-000000000501"

	cases := []struct {
		name  string
		setup func(t *testing.T, workDir, outsideDir string)
	}{
		{
			name: "dot_evo_symlink",
			setup: func(t *testing.T, workDir, outsideDir string) {
				t.Helper()
				evoDir := filepath.Join(workDir, ".evo")
				if err := os.RemoveAll(evoDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outsideDir, evoDir); err != nil {
					t.Fatalf("symlink .evo: %v", err)
				}
			},
		},
		{
			name: "dot_evo_intents_symlink",
			setup: func(t *testing.T, workDir, outsideDir string) {
				t.Helper()
				intentsDir := intent.Dir(workDir)
				if err := os.MkdirAll(filepath.Dir(intentsDir), 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.RemoveAll(intentsDir); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(outsideDir, intentsDir); err != nil {
					t.Fatalf("symlink .evo/intents: %v", err)
				}
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			outsideDir := t.TempDir()
			tc.setup(t, w.dir, outsideDir)

			var cloudWrites atomic.Int32
			inner := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					if r.Method != http.MethodGet && r.Method != http.MethodHead {
						cloudWrites.Add(1)
					}
					if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/vms" || r.URL.Path == "/api/v1.1/vms") {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_ = json.NewEncoder(rec).Encode(map[string]any{
							"items": []map[string]any{{
								"id": vmID, "name": "symlink-vm", "state": "running",
								"availability_zone": map[string]any{"id": pvZone, "name": "ru.AZ-1"},
								"flavor":            map[string]any{"id": pvFlavor, "name": "gen-2-4"},
							}},
							"total": 1,
						})
						return rec.Result(), nil
					}
					if r.Method == http.MethodGet && (r.URL.Path == "/api/v1/floating-ips" || r.URL.Path == "/api/v1/interfaces" || r.URL.Path == "/api/v1/security-groups") {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
						return rec.Result(), nil
					}
				}
				return inner(r)
			}

			newProcess()
			code, stdout, stderr := runCLI(t, "", "--json", "--yes", "vm", "delete", vmID)
			if code != 2 {
				t.Fatalf("exit code = %d, want 2 (%s)\nstdout: %s\nstderr: %s",
					code, clerrors.CodeConfigInvalid, stdout, stderr)
			}
			raw := stderr
			if raw == "" {
				raw = stdout
			}
			var errResp map[string]any
			if err := json.Unmarshal([]byte(raw), &errResp); err != nil {
				t.Fatalf("invalid JSON error: %v (%q)", err, raw)
			}
			errObj, _ := errResp["error"].(map[string]any)
			if errObj == nil || errObj["reason"] != clerrors.CodeConfigInvalid {
				t.Fatalf("want error.reason=%s, got %s", clerrors.CodeConfigInvalid, raw)
			}
			if got := cloudWrites.Load(); got != 0 {
				t.Fatalf("expected 0 cloud mutations across symlinked intents dir, got %d", got)
			}

			entries, err := os.ReadDir(outsideDir)
			if err != nil {
				t.Fatalf("ReadDir(%q): %v", outsideDir, err)
			}
			if len(entries) != 0 {
				var names []string
				for _, e := range entries {
					names = append(names, e.Name())
				}
				t.Fatalf("external symlink target was modified: entries=%v, want empty", names)
			}
		})
	}
}

// Replacing an open Held destroy receipt .evo/intents/<id>.json with a symlink
// to an external file must cause CLI `evo destroy --yes --json` to fail closed
// with CONFIG_INVALID, sending 0 VM DELETEs and 0 FIP DELETEs, while leaving
// both state.json and the external target file byte-for-byte unchanged.
func TestCLI_Destroy_SymlinkHeldReceiptFailsClosed(t *testing.T) {
	const (
		vmID = "00000019-ffff-4111-8111-000000000601"
		ifA  = "00000031-1111-4111-8111-000000000601"
		fipA = "00000021-1111-4111-8111-000000000601"
		ipA  = "192.0.2.231"
	)

	w, _ := withJSONWorld(t)
	prevEngine := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := prevEngine(o)
		if err != nil {
			return nil, err
		}
		if jc, ok := e.Cloud.(jsonCloud); ok {
			e.Cloud = cutProvisionCloud{jsonCloud: jc}
		}
		e.Timings.DestroyPollInterval = 10 * time.Millisecond
		e.Timings.DestroyPollTimeout = 200 * time.Millisecond
		return e, nil
	}
	t.Cleanup(func() { toolEngine = prevEngine })

	statePath := state.DefaultPath(w.dir)
	sf := &state.File{
		Version: 1,
		Deployments: []state.DeploymentRecord{{
			ID:           "dep-symlink-held",
			VMID:         vmID,
			VMName:       "symlink-held-vm",
			VMIP:         ipA,
			FloatingIPID: fipA,
			ProjectID:    pvProject,
			Status:       "destroying",
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}},
	}
	if err := state.Write(statePath, sf); err != nil {
		t.Fatal(err)
	}
	stateBefore, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	stateSHA := sha256.Sum256(stateBefore)

	// Open a valid Held destroy receipt, then replace it with a symlink to an external file.
	dir := intent.Dir(w.dir)
	rec, err := intent.Open(dir, intent.Intent{
		Tool:      "destroy",
		Target:    "vm_id=" + vmID,
		ProjectID: pvProject,
		PID:       os.Getpid(),
		StartedAt: time.Now().Add(-time.Minute),
		Sent:      true,
		Held:      true,
		Counts:    true,
	})
	if err != nil {
		t.Fatal(err)
	}
	heldPath := filepath.Join(dir, rec.ID+".json")
	outsideTarget := filepath.Join(t.TempDir(), "outside-secret.json")
	outsideContent := []byte(`{"sentinel":"must-remain-untouched"}`)
	if err := os.WriteFile(outsideTarget, outsideContent, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(heldPath); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideTarget, heldPath); err != nil {
		t.Fatalf("symlink held receipt: %v", err)
	}

	var mu sync.Mutex
	vmDeletes := 0
	fipDeletes := 0
	inner := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" {
			p := r.URL.Path
			switch {
			case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/vms/"):
				mu.Lock()
				vmDeletes++
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNoContent)
				return rec.Result(), nil
			case r.Method == http.MethodDelete && strings.HasPrefix(p, "/api/v1/floating-ips/"):
				mu.Lock()
				fipDeletes++
				mu.Unlock()
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNoContent)
				return rec.Result(), nil
			case r.Method == http.MethodGet && (p == "/api/v1/vms" || p == "/api/v1.1/vms"):
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/vms/"+vmID:
				rec := httptest.NewRecorder()
				rec.WriteHeader(http.StatusNotFound)
				_, _ = io.WriteString(rec, `{"detail":"vm not found"}`)
				return rec.Result(), nil
			case r.Method == http.MethodGet && p == "/api/v1/floating-ips":
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(rec).Encode(map[string]any{
					"items": []map[string]any{{
						"id": fipA, "name": "evo-symlink-held-vm", "ip_address": ipA, "state": "available",
						"interface": map[string]any{"id": ifA},
					}},
					"total": 1,
				})
				return rec.Result(), nil
			case r.Method == http.MethodGet && (p == "/api/v1/interfaces" || p == "/api/v1/security-groups"):
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rec, `{"items":[],"total":0}`)
				return rec.Result(), nil
			}
		}
		return inner(r)
	}

	newProcess()
	code, stdout, stderr := runCLI(t, "", "--json", "--yes", "destroy")
	if code != 2 {
		t.Fatalf("evo destroy --yes --json exit code = %d, want 2 (%s)\nstdout: %s\nstderr: %s",
			code, clerrors.CodeConfigInvalid, stdout, stderr)
	}
	raw := stderr
	if raw == "" {
		raw = stdout
	}
	var errResp map[string]any
	if err := json.Unmarshal([]byte(raw), &errResp); err != nil {
		t.Fatalf("invalid JSON error: %v (%q)", err, raw)
	}
	errObj, _ := errResp["error"].(map[string]any)
	if errObj == nil || errObj["reason"] != clerrors.CodeConfigInvalid {
		t.Fatalf("want error.reason=%s, got %s", clerrors.CodeConfigInvalid, raw)
	}

	mu.Lock()
	gotVM, gotFIP := vmDeletes, fipDeletes
	mu.Unlock()
	if gotVM != 0 || gotFIP != 0 {
		t.Fatalf("expected 0 VM DELETEs and 0 FIP DELETEs, got vm=%d fip=%d", gotVM, gotFIP)
	}

	stateAfter, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(stateAfter) != stateSHA {
		t.Fatalf("state.json was modified on refused destroy")
	}

	outsideAfter, err := os.ReadFile(outsideTarget)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(outsideAfter, outsideContent) {
		t.Fatalf("external symlink target was modified: got %q, want %q", outsideAfter, outsideContent)
	}
}
