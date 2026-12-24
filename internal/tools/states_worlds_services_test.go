// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// stateWorldRT routes HTTP requests in state-world tests and records every
// request sent by a tool handler.
type stateWorldRT struct {
	mu     sync.Mutex
	reqs   []string
	handle func(r *http.Request) (int, string)
}

func (rt *stateWorldRT) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
	}
	rt.mu.Lock()
	rt.reqs = append(rt.reqs, r.Method+" "+r.URL.Host+r.URL.Path)
	rt.mu.Unlock()
	code, body := 200, `{}`
	if rt.handle != nil {
		code, body = rt.handle(r)
	}
	return &http.Response{
		StatusCode: code,
		Status:     strconv.Itoa(code) + " status",
		Header:     http.Header{"Content-Type": {"application/json"}, "Retry-After": {"0"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

func (rt *stateWorldRT) writes() int {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return contractWrites(rt.reqs)
}

func (rt *stateWorldRT) snapshot() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return append([]string(nil), rt.reqs...)
}

// stateWorldReg builds a Registry wired to a custom RoundTripper using the
// same isolated environment and short timings as contractReg.
func stateWorldReg(t *testing.T, rt http.RoundTripper) *Registry {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv("APPDATA", home)
	t.Setenv("LOCALAPPDATA", home)
	t.Setenv(config.EnvConfigDir, filepath.Join(home, "evo"))
	t.Setenv("EVO_LANG", "en")
	old := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = old })
	dir := t.TempDir()
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
	cloud.Backoff = time.Millisecond
	cloud.SetToken("a.eyJzdWIiOiJ4In0.c")
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{
				ProjectID: contractID, Region: contractID, ImageID: contractID,
				KeyID: "k", Secret: "s",
			},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			Timings: engine.Timings{
				VMPollInterval: time.Millisecond, VMPollTimeout: 5 * time.Millisecond,
				VMProgressInterval: time.Hour, SSHRetryInterval: time.Millisecond,
				FIPPollInterval: time.Millisecond, DestroyPollInterval: time.Millisecond,
			},
		}, nil
	})
	r.SetStateDir(dir)
	contractRecords = intent.Dir(dir)
	t.Cleanup(func() { contractRecords = "" })
	return r
}

// svcStateRow describes what a service tool answers for a resource in a given
// specification state — a row of its table «state → answer».
type svcStateRow string

const (
	// Refused before the question with USAGE naming the existing resource and
	// its state; 0 writes for both confirmed=false and confirmed=true.
	svcRowTakenUsage svcStateRow = "refused: name taken"
	// Offline preview asks on confirmed=false; confirmed=true reads the list
	// and refuses with USAGE naming the existing resource; 0 writes either way.
	svcRowAsksThenTaken svcStateRow = "asks offline, then refused: name taken"
	// Refused before the question because the resource is still being created
	// (D61): USAGE with resource_status; 0 writes either way.
	svcRowPassingRefused svcStateRow = "refused: still creating"
	svcRowAlreadyDeleted svcStateRow = "already_deleted"
	// Asks for confirmation without a state warning; 1 write after confirmed=true.
	svcRowAsks svcStateRow = "asks"
	// Asks for confirmation with a warning naming the state; 1 write after confirmed=true.
	svcRowAsksWarned svcStateRow = "asks with warning"
)

// serviceStateRows is the table «state → answer» for AR, Certificate Manager,
// Secret Manager, and NLB create tools, one row per state of
// scripts/api-contract-states.json.
var serviceStateRows = map[string]map[string]svcStateRow{
	"ar_create": {
		"CREATING": svcRowTakenUsage,
		"ACTIVE":   svcRowTakenUsage,
		"ERROR":    svcRowTakenUsage,
	},
	"ar_delete": {
		"CREATING": svcRowPassingRefused,
		"ACTIVE":   svcRowAsks,
		"ERROR":    svcRowAsksWarned,
	},
	"cert_delete": {
		"CERTIFICATE_STATE_UNSPECIFIED": svcRowAsks,
		"CERTIFICATE_STATE_ACTIVE":      svcRowAsks,
		"CERTIFICATE_STATE_EXPIRED":     svcRowAsks,
	},
	"cert_import": {
		"CERTIFICATE_STATE_UNSPECIFIED": svcRowAsksThenTaken,
		"CERTIFICATE_STATE_ACTIVE":      svcRowAsksThenTaken,
		"CERTIFICATE_STATE_EXPIRED":     svcRowAsksThenTaken,
	},
	"cert_issue_le": {
		"CERTIFICATE_STATE_UNSPECIFIED": svcRowAsksThenTaken,
		"CERTIFICATE_STATE_ACTIVE":      svcRowAsksThenTaken,
		"CERTIFICATE_STATE_EXPIRED":     svcRowAsksThenTaken,
	},
	"cert_renew": {
		"CERTIFICATE_STATE_UNSPECIFIED": svcRowAsks,
		"CERTIFICATE_STATE_ACTIVE":      svcRowAsks,
		"CERTIFICATE_STATE_EXPIRED":     svcRowAsks,
	},
	"secret_create": {
		"STATE_UNSPECIFIED": svcRowTakenUsage,
		"ENABLED":           svcRowTakenUsage,
		"DISABLED":          svcRowTakenUsage,
		"DESTROYED":         svcRowTakenUsage,
	},
	"secret_delete": {
		"STATE_UNSPECIFIED": svcRowAsks,
		"ENABLED":           svcRowAsks,
		"DISABLED":          svcRowAsks,
		"DESTROYED":         svcRowAlreadyDeleted,
	},
	"secret_add_version": {
		"STATE_UNSPECIFIED": svcRowAsks,
		"ENABLED":           svcRowAsks,
		"DISABLED":          svcRowAsks,
		"DESTROYED":         svcRowAsks,
	},
	"lb_create": {
		"NLB_STATUS_UNSPECIFIED":      svcRowTakenUsage,
		"NLB_STATUS_CREATING":         svcRowTakenUsage,
		"NLB_STATUS_ERROR_CREATING":   svcRowTakenUsage,
		"NLB_STATUS_RUNNING":          svcRowTakenUsage,
		"NLB_STATUS_UPDATING":         svcRowTakenUsage,
		"NLB_STATUS_ERROR_UPDATING":   svcRowTakenUsage,
		"NLB_STATUS_DELETING":         svcRowTakenUsage,
		"NLB_STATUS_ERROR_DELETING":   svcRowTakenUsage,
		"NLB_STATUS_DELETED":          svcRowTakenUsage,
		"NLB_STATUS_SUSPENDING":       svcRowTakenUsage,
		"NLB_STATUS_SUSPENDED":        svcRowTakenUsage,
		"NLB_STATUS_ERROR_SUSPENDING": svcRowTakenUsage,
		"NLB_STATUS_RESUMING":         svcRowTakenUsage,
		"NLB_STATUS_ERROR_RESUMING":   svcRowTakenUsage,
	},
	"tg_create": {
		"TARGET_GROUP_STATUS_UNSPECIFIED":    svcRowTakenUsage,
		"TARGET_GROUP_STATUS_CREATING":       svcRowTakenUsage,
		"TARGET_GROUP_STATUS_ERROR_CREATING": svcRowTakenUsage,
		"TARGET_GROUP_STATUS_CREATED":        svcRowTakenUsage,
		"TARGET_GROUP_STATUS_UPDATING":       svcRowTakenUsage,
		"TARGET_GROUP_STATUS_ERROR_UPDATING": svcRowTakenUsage,
		"TARGET_GROUP_STATUS_DELETING":       svcRowTakenUsage,
		"TARGET_GROUP_STATUS_ERROR_DELETING": svcRowTakenUsage,
		"TARGET_GROUP_STATUS_DELETED":        svcRowTakenUsage,
	},
}

func init() { addStateRows(stateRowsOf, serviceStateRows) }

func TestStates_Services_EveryStateOfTheSpecHasAWorld(t *testing.T) {
	for toolName, rows := range serviceStateRows {
		for state, row := range rows {
			for _, confirmed := range []bool{false, true} {
				rt := serviceStateWorld(toolName, state)
				r := stateWorldReg(t, rt)
				tl, ok := r.Lookup(toolName)
				if !ok {
					t.Fatalf("serviceStateRows names %s, which is no tool", toolName)
				}
				args := serviceStateArgs(toolName, confirmed)
				text, isErr, pan := contractCall(tl, args, 5*time.Second)
				if pan != "" {
					t.Fatalf("%s in %s confirmed=%v panicked: %s", toolName, state, confirmed, pan)
				}
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				writes := rt.writes()
				wantWrites := 0
				var problem string
				switch row {
				case svcRowTakenUsage:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["existing_id"] != contractID || !strings.Contains(text, state) {
						problem = "not USAGE naming existing_id and state"
					}
				case svcRowAsksThenTaken:
					if confirmed {
						if !isErr || m["reason"] != clerrors.CodeUsage || m["existing_id"] != contractID || !strings.Contains(text, state) {
							problem = "confirmed call did not refuse taken name with USAGE"
						}
					} else if m["status"] != "confirmation_required" {
						problem = "no question"
					}
				case svcRowPassingRefused:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["resource_status"] != state {
						problem = "not USAGE with resource_status"
					}
				case svcRowAlreadyDeleted:
					if isErr || m["status"] != "already_deleted" || m["existed"] != false || m["resource_status"] != state {
						problem = "not already_deleted with existed=false and resource_status"
					}
				case svcRowAsks, svcRowAsksWarned:
					if confirmed {
						wantWrites = 1
						if isErr {
							problem = "write after consent returned error"
						}
					} else if m["status"] != "confirmation_required" {
						problem = "no question"
					} else {
						warn, _ := m["warning"].(string)
						hasWarn := strings.Contains(warn, state)
						if (row == svcRowAsksWarned) != hasWarn {
							problem = "warning mismatch: " + warn
						}
					}
				}
				if problem != "" {
					t.Errorf("%s in %s (%s), confirmed=%v: %s: %s", toolName, state, row, confirmed, problem, text)
				}
				if writes != wantWrites {
					t.Errorf("%s in %s (%s), confirmed=%v: %d writes, want %d: %v", toolName, state, row, confirmed, writes, wantWrites, rt.snapshot())
				}
			}
		}
	}
}

func serviceStateArgs(toolName string, confirmed bool) map[string]any {
	switch toolName {
	case "ar_create":
		return map[string]any{"name": "web", "confirmed": confirmed}
	case "ar_delete":
		return map[string]any{"id": contractID, "confirmed": confirmed}
	case "cert_delete":
		return map[string]any{"id": contractID, "confirmed": confirmed}
	case "cert_import":
		return map[string]any{
			"name":               "web",
			"server_certificate": "LS0tLS1CRUdJTiBDRVJUSUZJQ0FURS0tLS0tCg==",
			"private_key":        "LS0tLS1CRUdJTiBQUklWQVRFIEtFWS0tLS0tCg==",
			"confirmed":          confirmed,
		}
	case "cert_issue_le":
		return map[string]any{"name": "web", "dns_names": []any{"example.com"}, "confirmed": confirmed}
	case "cert_renew":
		return map[string]any{"certificate_id": contractID, "confirmed": confirmed}
	case "secret_create":
		return map[string]any{"path": "web", "value": "s3cr3t!", "confirmed": confirmed}
	case "secret_delete":
		return map[string]any{"path": "web", "confirmed": confirmed}
	case "secret_add_version":
		return map[string]any{"path": "web", "value": "s3cr3t!", "confirmed": confirmed}
	case "lb_create":
		return map[string]any{"name": "web", "target_group_id": contractID, "port": 80, "confirmed": confirmed}
	case "tg_create":
		return map[string]any{"name": "web", "vm_id": contractID, "confirmed": confirmed}
	}
	return map[string]any{"confirmed": confirmed}
}

func serviceStateWorld(toolName, state string) *stateWorldRT {
	return &stateWorldRT{handle: func(r *http.Request) (int, string) {
		switch toolName {
		case "ar_create":
			if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/v1/registries") {
				return 200, `{"registries":[{"id":"` + contractID + `","name":"web","status":"` + state + `"}]}`
			}
		case "ar_delete":
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v1/registries/") {
				return 200, `{"id":"` + contractID + `","name":"web","status":"` + state + `"}`
			}
			if r.Method == http.MethodDelete {
				return 200, `{"id":"op-ar-1","done":true}`
			}
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/operations") {
				return 200, `{"id":"op-ar-1","done":true}`
			}
		case "cert_delete":
			if r.Method == http.MethodGet {
				return 200, `{"id":"` + contractID + `","name":"web","state":"` + state + `"}`
			}
			return 200, `{}`
		case "cert_import", "cert_issue_le":
			if r.Method == http.MethodGet {
				return 200, `{"certificates":[{"id":"` + contractID + `","name":"web","state":"` + state + `"}]}`
			}
			return 200, `{"id":"` + contractID + `","name":"web","state":"` + state + `"}`
		case "cert_renew":
			if r.Method == http.MethodGet {
				return 200, `{"id":"` + contractID + `","name":"web","state":"` + state + `"}`
			}
			return 200, `{"id":"op-cert-1","done":true}`
		case "secret_create":
			if r.Method == http.MethodGet {
				return 200, `{"secrets":[{"id":"` + contractID + `","name":"web","path":"web","state":"` + state + `"}]}`
			}
			return 200, `{"secret":{"id":"` + contractID + `","path":"web","state":"` + state + `"}}`
		case "secret_delete":
			if r.Method == http.MethodGet {
				return 200, `{"secret":{"id":"` + contractID + `","path":"web","state":"` + state + `"}}`
			}
			return 200, `{}`
		case "secret_add_version":
			return 200, `{"version":{"id":1,"state":"` + state + `"}}`
		case "lb_create":
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v2/networkLoadBalancers") {
				return 200, `{"balancers":[{"id":"` + contractID + `","name":"web","status":"` + state + `"}]}`
			}
		case "tg_create":
			if r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/v2/targetGroups") {
				return 200, `{"target_groups":[{"id":"` + contractID + `","name":"web","status":"` + state + `"}]}`
			}
		}
		return 200, `{"items":[],"id":"` + contractID + `","name":"web","status":"` + state + `","done":true}`
	}}
}
