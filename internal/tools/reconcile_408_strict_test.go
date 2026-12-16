// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Direct backup_create post-408 recovery shares the same strict matching rules
// as doctor: canonical resource_id, resource_type, uniqueness (rejecting both
// duplicate matches and ambiguous unknown-source rows), and usable non-blank ID.
func TestBackupCreate_408SharedMatcherRejectsAmbiguousAndIncompleteSource(t *testing.T) {
	const diskUUIDUpper = "11111111-2222-4333-8444-5555555555AA"
	const diskUUIDLower = "11111111-2222-4333-8444-5555555555aa"
	const bkOK = "22222222-2222-4333-8444-555555555501"
	const bkCand1 = "22222222-2222-4333-8444-555555555511"
	const bkCand2 = "22222222-2222-4333-8444-555555555512"
	const bkVM = "22222222-2222-4333-8444-555555555513"

	cases := []struct {
		name        string
		afterList   string
		wantErr     bool
		wantPending int
		wantID      string
	}{
		{
			name: "two matching candidates leave intent open",
			afterList: `{"items":[` +
				`{"id":"` + bkCand1 + `","name":"snap","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}},` +
				`{"id":"` + bkCand2 + `","name":"snap","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}` +
				`],"total":2}`,
			wantErr:     true,
			wantPending: 1,
		},
		{
			name:        "wrong resource_type leaves intent open",
			afterList:   `{"items":[{"id":"` + bkVM + `","name":"snap","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"virtual_machine"}}],"total":1}`,
			wantErr:     true,
			wantPending: 1,
		},
		{
			name: "exact match plus unknown-source same-name row leaves intent open",
			afterList: `{"items":[` +
				`{"id":"` + bkCand1 + `","name":"snap","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}},` +
				`{"id":"` + bkCand2 + `","name":"snap","state":"created","resource":{"resource_id":"` + diskUUIDLower + `"}}` +
				`],"total":2}`,
			wantErr:     true,
			wantPending: 1,
		},
		{
			name:        "whitespace-only backup id leaves intent open",
			afterList:   `{"items":[{"id":"   ","name":"snap","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}],"total":1}`,
			wantErr:     true,
			wantPending: 1,
		},
		{
			name:        "unique exact match with uppercase/lowercase UUID recovers backup_id",
			afterList:   `{"items":[{"id":"` + bkOK + `","name":"snap","state":"created","resource":{"resource_id":"` + diskUUIDLower + `","resource_type":"disk"}}],"total":1}`,
			wantErr:     false,
			wantPending: 0,
			wantID:      bkOK,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var listCalls atomic.Int32
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/api/v1/disks/"):
					_, _ = rec.WriteString(`{"id":"` + diskUUIDLower + `","name":"data","size":10,"state":"available","project_id":"` + raProject + `","availability_zone":{"name":"ru.AZ-1"}}`)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups":
					if listCalls.Add(1) == 1 {
						_, _ = rec.WriteString(`{"items":[],"total":0}`)
					} else {
						_, _ = rec.WriteString(tc.afterList)
					}
				case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups":
					rec.WriteHeader(http.StatusRequestTimeout)
					_, _ = rec.WriteString(`{"message":"request timeout"}`)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
			cloud.SetToken("fixture-test-token")
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			m, text, isErr := callNamed(t, r, "backup_create", map[string]any{
				"disk_id":   diskUUIDUpper,
				"name":      "snap",
				"confirmed": true,
				"wait":      false,
			})
			if isErr != tc.wantErr {
				t.Fatalf("isErr = %v, want %v: %s", isErr, tc.wantErr, text)
			}
			if tc.wantID != "" && m["backup_id"] != tc.wantID {
				t.Errorf("backup_id = %v, want %q: %s", m["backup_id"], tc.wantID, text)
			}
			pending := intent.Pending(intent.Dir(root))
			if len(pending) != tc.wantPending {
				t.Errorf("pending intents = %d, want %d (answer=%s)", len(pending), tc.wantPending, text)
			}
		})
	}
}

// After HTTP 408 on backup_restore when two candidate disks appear, the call
// must return the original error with disk_ids, leave the intent open, and
// require fresh confirmation on repeat without sending a second POST.
func TestBackupRestore_408WithMultipleDisksKeepsPendingAndReturnsCandidates(t *testing.T) {
	const backupID = "22222222-2222-4333-8444-555555555501"
	const diskTypeID = "22222222-2222-4333-8444-555555555502"
	const zoneID = "22222222-2222-4333-8444-555555555503"
	root := t.TempDir()
	var restorePosts atomic.Int32
	var listDisksCalls atomic.Int32

	rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups/"+backupID:
			_, _ = rec.WriteString(`{"id":"` + backupID + `","name":"bk","state":"created","project_id":"` + raProject + `","resource":{"resource_type":"disk","resource_id":"src-1","resource_exists":true,"resource_state":{"name":"orig","size":20,"disk_type":{"id":"` + diskTypeID + `","name":"SSD"},"availability_zone":{"id":"` + zoneID + `","name":"ru.AZ-1"}}}}`)
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/disk-types":
			_, _ = rec.WriteString(`{"items":[{"id":"` + diskTypeID + `","name":"SSD"}]}`)
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/disks":
			if listDisksCalls.Add(1) == 1 {
				_, _ = rec.WriteString(`{"items":[],"total":0}`)
			} else {
				now := time.Now().UTC().Format(time.RFC3339)
				_, _ = fmt.Fprintf(rec, `{"items":[{"id":"d-cand-1","name":"restored","state":"available","created_time":%q},{"id":"d-cand-2","name":"restored","state":"available","created_time":%q}],"total":2}`, now, now)
			}
		case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups/"+backupID+"/action":
			restorePosts.Add(1)
			rec.WriteHeader(http.StatusRequestTimeout)
			_, _ = rec.WriteString(`{"message":"request timeout"}`)
		default:
			rec.WriteHeader(http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
	cloud.SetToken("fixture-test-token")
	old := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = old })

	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)

	m, text, isErr := callNamed(t, r, "backup_restore", map[string]any{
		"backup_id": backupID,
		"name":      "restored",
		"confirmed": true,
		"wait":      false,
	})
	if !isErr {
		t.Fatalf("expected error on 408 with multiple candidates, got: %s", text)
	}
	ids, _ := m["disk_ids"].([]any)
	if len(ids) != 2 {
		t.Fatalf("expected 2 candidate disk_ids, got %v (%s)", m["disk_ids"], text)
	}
	pending := intent.Pending(intent.Dir(root))
	if len(pending) != 1 {
		t.Fatalf("pending intents = %d, want 1", len(pending))
	}

	// Repeat with confirmed=true must ask for confirmation again and send 0 new POSTs.
	m2, text2, _ := callNamed(t, r, "backup_restore", map[string]any{
		"backup_id": backupID,
		"name":      "restored",
		"confirmed": true,
		"wait":      false,
	})
	if m2["status"] != "confirmation_required" || m2["interrupted"] == nil {
		t.Fatalf("repeat must require fresh confirmation with interrupted details, got: %s", text2)
	}
	if n := restorePosts.Load(); n != 1 {
		t.Errorf("restore POST count = %d, want 1", n)
	}
}

// Through the real CloudRuAdapter (not synthetic StatusError), HTTP 404 and
// non-Once HTTP 429 must preserve their typed HTTP status so definiteRefusal
// returns true and backup_restore does NOT reconcile/adopt a same-named disk.
func TestCloudRuAdapter_404And429PreserveStatusAndStopBackupRestoreReconcile(t *testing.T) {
	const backupID = "33333333-2222-4333-8444-555555555501"
	const diskTypeID = "33333333-2222-4333-8444-555555555502"
	const zoneID = "33333333-2222-4333-8444-555555555503"

	for _, status := range []int{http.StatusNotFound, http.StatusTooManyRequests} {
		t.Run(fmt.Sprintf("HTTP_%d", status), func(t *testing.T) {
			root := t.TempDir()
			var listDisksAfterPost atomic.Int32
			var postSent atomic.Bool

			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/backups/"+backupID:
					_, _ = rec.WriteString(`{"id":"` + backupID + `","name":"bk","state":"created","project_id":"` + raProject + `","resource":{"resource_type":"disk","resource_id":"src-1","resource_exists":true,"resource_state":{"name":"orig","size":20,"disk_type":{"id":"` + diskTypeID + `","name":"SSD"},"availability_zone":{"id":"` + zoneID + `","name":"ru.AZ-1"}}}}`)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/disk-types":
					_, _ = rec.WriteString(`{"items":[{"id":"` + diskTypeID + `","name":"SSD"}]}`)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/disks":
					if postSent.Load() {
						listDisksAfterPost.Add(1)
						now := time.Now().UTC().Format(time.RFC3339)
						_, _ = fmt.Fprintf(rec, `{"items":[{"id":"foreign-disk","name":"restored","state":"available","created_time":%q}],"total":1}`, now)
					} else {
						_, _ = rec.WriteString(`{"items":[],"total":0}`)
					}
				case req.Method == http.MethodPost && req.URL.Path == "/api/v1/backups/"+backupID+"/action":
					postSent.Store(true)
					rec.WriteHeader(status)
					_, _ = rec.WriteString(`{"message":"refused"}`)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
			cloud.SetToken("fixture-test-token")
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			// Direct adapter check outside httpretry.Once: typed status must be preserved.
			_, directErr := cloud.RestoreBackup(context.Background(), backupID, provision.RestoreDiskConfig{Name: "x"})
			if got := provision.HTTPStatus(directErr); got != status {
				t.Fatalf("CloudRuAdapter HTTPStatus = %d, want %d (err=%v)", got, status, directErr)
			}
			if !definiteRefusal(directErr) {
				t.Fatalf("definiteRefusal(%v) = false, want true", directErr)
			}

			// Reset state and run full backup_restore tool through the real adapter.
			postSent.Store(false)
			listDisksAfterPost.Store(0)
			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			m, text, isErr := callNamed(t, r, "backup_restore", map[string]any{
				"backup_id": backupID,
				"name":      "restored",
				"confirmed": true,
				"wait":      false,
			})
			if !postSent.Load() {
				t.Fatalf("HTTP %d: RestoreBackup POST never fired (answer=%s)", status, text)
			}
			if !isErr {
				t.Fatalf("expected error on HTTP %d, got success: %s", status, text)
			}
			if m["disk_id"] != nil {
				t.Errorf("adopted foreign disk on definite HTTP %d refusal: %s", status, text)
			}
			if n := listDisksAfterPost.Load(); n != 0 {
				t.Errorf("list disks called %d times after definite HTTP %d refusal, want 0", n, status)
			}
			if pending := intent.Pending(intent.Dir(root)); len(pending) != 0 {
				t.Errorf("definite HTTP %d refusal left %d pending intents, want 0", status, len(pending))
			}
		})
	}
}

// sg_rule_create must NOT adopt an identical concurrent rule after a definite
// 403/422 refusal, while preserving the 409 -> already_exists contract.
func TestSGRuleCreate_DefiniteRefusalDoesNotAdoptConcurrentRule_409StillAlreadyExists(t *testing.T) {
	const groupID = "44444444-2222-4333-8444-555555555501"
	const ruleID = "44444444-2222-4333-8444-555555555599"

	for _, tc := range []struct {
		name       string
		status     int
		wantErr    bool
		wantStatus string
	}{
		{"403 forbidden returns error even if identical rule appears", http.StatusForbidden, true, ""},
		{"422 unprocessable returns error even if identical rule appears", http.StatusUnprocessableEntity, true, ""},
		{"409 conflict keeps already_exists contract", http.StatusConflict, false, "already_exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			var postDone atomic.Bool
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/security-groups":
					_, _ = rec.WriteString(`{"items":[{"id":"` + groupID + `","name":"web-sg","project_id":"` + raProject + `","availability_zone":{"id":"az-1","name":"ru.AZ-1"}}],"total":1}`)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/security-groups/"+groupID:
					_, _ = rec.WriteString(`{"id":"` + groupID + `","name":"web-sg","project_id":"` + raProject + `","availability_zone":{"id":"az-1","name":"ru.AZ-1"}}`)
				case req.Method == http.MethodGet && req.URL.Path == "/api/v1/security-groups/"+groupID+"/rules":
					if !postDone.Load() {
						_, _ = rec.WriteString(`{"items":[],"total":0}`)
					} else {
						_, _ = rec.WriteString(`{"items":[{"id":"` + ruleID + `","direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"443","remote_ip_prefix":"10.0.0.0/8","state":"created"}],"total":1}`)
					}
				case req.Method == http.MethodPost && req.URL.Path == "/api/v1/security-groups/"+groupID+"/rules":
					postDone.Store(true)
					rec.WriteHeader(tc.status)
					_, _ = rec.WriteString(`{"message":"refused"}`)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
			cloud.SetToken("fixture-test-token")
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			m, text, isErr := callNamed(t, r, "sg_rule_create", map[string]any{
				"security_group": groupID,
				"direction":      "ingress",
				"protocol":       "tcp",
				"ports":          "443",
				"cidr":           "10.0.0.0/8",
				"confirmed":      true,
			})
			if !postDone.Load() {
				t.Fatalf("HTTP %d: AddSecurityGroupRule POST never fired (answer=%s)", tc.status, text)
			}
			if isErr != tc.wantErr {
				t.Fatalf("HTTP %d: isErr = %v, want %v: %s", tc.status, isErr, tc.wantErr, text)
			}
			if tc.wantErr {
				if m["rule_id"] != nil {
					t.Errorf("HTTP %d must not adopt concurrent rule_id: %s", tc.status, text)
				}
			} else {
				if m["status"] != tc.wantStatus || m["rule_id"] != ruleID {
					t.Errorf("HTTP %d: want status=%s rule_id=%s, got: %s", tc.status, tc.wantStatus, ruleID, text)
				}
			}
		})
	}
}

// doctor must reject incomplete uniqueness evidence (exact match + same-name
// row missing resource_type or resource_id, or whitespace-only backup id) and
// canonicalize UUID case while keeping non-UUID IDs case-sensitive.
func TestDoctor_BackupCreate_IncompleteEvidenceAndUUIDCase(t *testing.T) {
	const diskUUIDUpper = "AAAAAAAA-BBBB-4CCC-8DDD-EEEEEEEEEEEE"
	const diskUUIDLower = "aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee"
	const bkUUIDOK = "22222222-2222-4333-8444-555555555502"
	const bkUUID1 = "22222222-2222-4333-8444-555555555521"
	const bkUUID2 = "22222222-2222-4333-8444-555555555522"
	const bkUUIDCase = "22222222-2222-4333-8444-555555555523"

	cases := []struct {
		name           string
		target         string
		backups        []any
		wantPending    int
		forbidUsableID bool
	}{
		{
			name:   "exact match plus row missing resource_type stays open",
			target: "disk_id=" + diskUUIDLower,
			backups: []any{
				map[string]any{"id": bkUUID1, "name": "daily", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
				map[string]any{"id": bkUUID2, "name": "daily", "state": "created", "resource_id": diskUUIDLower},
			},
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:   "exact match plus row missing resource_id stays open",
			target: "disk_id=" + diskUUIDLower,
			backups: []any{
				map[string]any{"id": bkUUID1, "name": "daily", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
				map[string]any{"id": bkUUID2, "name": "daily", "state": "created", "resource_type": "disk"},
			},
			wantPending:    1,
			forbidUsableID: true,
		},
		{
			name:   "whitespace-only backup id stays open",
			target: "disk_id=" + diskUUIDLower,
			backups: []any{
				map[string]any{"id": "   \t ", "name": "daily", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			},
			wantPending: 1,
		},
		{
			name:   "same disk UUID in uppercase intent and lowercase API matches and closes",
			target: "disk_id=" + diskUUIDUpper,
			backups: []any{
				map[string]any{"id": bkUUIDOK, "name": "daily", "state": "created", "resource_id": diskUUIDLower, "resource_type": "disk"},
			},
			wantPending: 0,
		},
		{
			name:   "non-UUID identifier stays case-sensitive",
			target: "disk_id=Disk-ABC",
			backups: []any{
				map[string]any{"id": bkUUIDCase, "name": "daily", "state": "created", "resource_id": "disk-abc", "resource_type": "disk"},
			},
			wantPending:    1,
			forbidUsableID: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, root := historyRegistry(t, false)
			dir := intent.Dir(root)
			if _, err := intent.Open(dir, intent.Intent{
				Tool: "backup_create", Name: "daily", Target: tc.target,
			}); err != nil {
				t.Fatal(err)
			}
			bJSON, err := json.Marshal(map[string]any{"backups": tc.backups})
			if err != nil {
				t.Fatal(err)
			}
			check := doctorCheckWithList(t, r, "backup_list", string(bJSON))
			if tc.forbidUsableID && strings.Contains(strings.ToLower(check.Detail), "usable backup id") {
				t.Errorf("doctor failed on backup ID instead of source/uniqueness check: %+v", check)
			}
			pending := intent.Pending(dir)
			if len(pending) != tc.wantPending {
				t.Errorf("pending intents = %d, want %d", len(pending), tc.wantPending)
			}
		})
	}
}

// secret_create on HTTP 408 must return API_ERROR with neutral unknown-outcome
// wording, keep the pending intent open, and never leak the secret value (plain
// or base64) into the tool response, receipt, or local journal files.
func TestSecretCreate_HTTP408(t *testing.T) {
	oldLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(oldLang) })

	const secretVal = "top-secret-408-canary-value-9f8e7d"
	secretB64 := base64.StdEncoding.EncodeToString([]byte(secretVal))

	cases := []struct {
		name    string
		lang    string
		wantSub []string
		forbid  []string
	}{
		{
			name:    "en",
			lang:    i18n.EN,
			wantSub: []string{"408", "outcome is unknown"},
			forbid:  []string{"refused", "rejected", "отклонил запрос", "Отказ"},
		},
		{
			name:    "ru",
			lang:    i18n.RU,
			wantSub: []string{"408", "исход операции неизвестен"},
			forbid:  []string{"отклонил запрос", "Отказ", "refused", "rejected"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			root := t.TempDir()
			var posts atomic.Int32

			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v2/secret":
					_, _ = rec.WriteString(`{"secrets":[]}`)
				case req.Method == http.MethodPost && req.URL.Path == "/v2/secret":
					posts.Add(1)
					rec.WriteHeader(http.StatusRequestTimeout)
					_, _ = rec.WriteString(`{"message":"request timeout"}`)
				default:
					rec.WriteHeader(http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{
					Config:   config.Config{ProjectID: raProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Printer:  output.NewWithWriter(ioDiscard{}, output.ModeText, false),
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			m, text, isErr := callNamed(t, r, "secret_create", map[string]any{
				"path":      "app/db",
				"value":     secretVal,
				"confirmed": true,
			})
			if !isErr {
				t.Fatalf("expected error on HTTP 408, got success: %s", text)
			}
			if posts.Load() != 1 {
				t.Fatalf("POST count = %d, want 1", posts.Load())
			}
			if m["status"] != "error" || m["reason"] != clierrors.CodeAPIError {
				t.Fatalf("status=%v reason=%v, want error / %s (text=%s)", m["status"], m["reason"], clierrors.CodeAPIError, text)
			}
			full := stringArg(m, "error") + "\n" + stringArg(m, "hint") + "\n" + stringArg(m, "warning")
			for _, sub := range tc.wantSub {
				if !strings.Contains(strings.ToLower(full), strings.ToLower(sub)) {
					t.Errorf("408 response missing %q:\n%s", sub, text)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(full, bad) {
					t.Errorf("408 response must not contain %q:\n%s", bad, text)
				}
			}
			if strings.Contains(text, secretVal) || strings.Contains(text, secretB64) {
				t.Fatalf("secret value leaked into response: %s", text)
			}

			pending := intent.Pending(intent.Dir(root))
			if len(pending) != 1 || pending[0].Tool != "secret_create" || !pending[0].Sent || !pending[0].Ended {
				t.Fatalf("pending intents = %+v, want 1 ended sent secret_create intent", pending)
			}

			// Verify neither raw secret nor base64 payload leaked into any file
			// in the state directory (intent receipts or history journal).
			err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
				if err != nil || d.IsDir() {
					return err
				}
				data, readErr := os.ReadFile(path)
				if readErr != nil {
					return readErr
				}
				content := string(data)
				if strings.Contains(content, secretVal) || strings.Contains(content, secretB64) {
					t.Errorf("secret value leaked into local file %s", path)
				}
				return nil
			})
			if err != nil {
				t.Fatalf("walk state dir: %v", err)
			}
		})
	}
}

// Keep unused import check satisfied when clierrors is referenced in helpers.
var _ = clierrors.CodeUsage
