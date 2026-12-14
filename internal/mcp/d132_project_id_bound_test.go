// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

type recordingFailRT struct {
	mu   sync.Mutex
	urls []string
}

func (rt *recordingFailRT) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.mu.Lock()
	rt.urls = append(rt.urls, r.URL.String())
	rt.mu.Unlock()
	return &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{"message":"test stop"}`)),
		Request:    r,
	}, nil
}

func (rt *recordingFailRT) reset() {
	rt.mu.Lock()
	rt.urls = nil
	rt.mu.Unlock()
}

func (rt *recordingFailRT) snapshot() []string {
	rt.mu.Lock()
	defer rt.mu.Unlock()
	out := make([]string, len(rt.urls))
	copy(out, rt.urls)
	return out
}

// D132: In a project-bound MCP server (--allow-project), project_id must pass
// strict UUID format validation before canonicalization/trimming. Leading or
// trailing whitespace, non-UUID strings, and empty/blank values must return
// USAGE with zero HTTP requests for every tool accepting UUID project_id, while
// valid lower- and upper-case UUIDs continue to normalize and honor project
// isolation.
func TestD132_MCP_AllowProjectValidatesProjectIDBeforeCanonical(t *testing.T) {
	const (
		allowedID = "cccccccc-1111-4222-8333-000000000003"
		deniedID  = "dddddddd-1111-4222-8333-000000000004"
	)

	policy := projectscope.New([]string{allowedID})
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv(config.EnvConfigDir, dir)

	rt := &recordingFailRT{}
	old := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = old })

	var (
		mu              sync.Mutex
		factoryCalls    int
		seenProjectArgs []string
	)
	resetCounters := func() {
		rt.reset()
		mu.Lock()
		factoryCalls = 0
		seenProjectArgs = nil
		mu.Unlock()
	}

	s := New(func(over map[string]any) (*engine.Engine, error) {
		mu.Lock()
		factoryCalls++
		if p, ok := over["ProjectID"].(string); ok {
			seenProjectArgs = append(seenProjectArgs, p)
		}
		mu.Unlock()

		project, _ := over["ProjectID"].(string)
		if project == "" {
			project = allowedID
		}
		if !policy.Allows(project) {
			return nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
				fmt.Sprintf("project %s is not allowed on this server", project),
				"", tools.ErrProjectNotAllowed)
		}
		return &engine.Engine{
			Config: config.Config{
				ProjectID: project,
				Region:    "00000000-0000-4000-8000-0000000000a1",
				ImageID:   "00000000-0000-4000-8000-0000000000b1",
				KeyID:     "fixture-key",
				Secret:    "fixture-secret",
			},
			StateDir: dir,
			Auth:     breakToken{},
			Cloud:    &provisionCloud{},
		}, nil
	}, "test")
	s.SetStateDir(dir)
	s.SetProjectPolicy(policy)

	toolCases := []struct {
		name           string
		baseArgs       map[string]any
		enforcesPolicy bool
	}{
		{"deploy", map[string]any{}, true},
		{"provision", map[string]any{"name": "web"}, true},
		{"iam_service_accounts", map[string]any{}, false},
		{"org_quotas", map[string]any{}, false},
		{"history", map[string]any{}, true},
		{"billing_consumption", map[string]any{"start": "2026-01-01"}, true},
		{"billing_finops", map[string]any{}, true},
		{"stack_plan", map[string]any{"manifest": map[string]any{"name": "example"}}, true},
	}

	invalidValues := []struct {
		name string
		val  string
	}{
		{"allowed_trailing_space", allowedID + " "},
		{"allowed_leading_space", " " + allowedID},
		{"denied_trailing_space", deniedID + " "},
		{"denied_leading_space", " " + deniedID},
		{"not_a_uuid", "not-a-uuid"},
		{"empty", ""},
		{"spaces_only", "   "},
	}

	for _, tc := range toolCases {
		for _, iv := range invalidValues {
			t.Run(tc.name+"/invalid/"+iv.name, func(t *testing.T) {
				resetCounters()
				args := maps.Clone(tc.baseArgs)
				args["project_id"] = iv.val
				text, isErr := call(s, tc.name, args)
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("invalid JSON answer %q: %v", text, err)
				}
				errMsg, _ := m["error"].(string)
				if !isErr || m["reason"] != clierrors.CodeUsage || m["argument"] != "project_id" || !strings.Contains(errMsg, "project_id") {
					t.Errorf("isErr=%v reason=%v argument=%v error=%q (%s)", isErr, m["reason"], m["argument"], errMsg, text)
				}
				if strings.TrimSpace(iv.val) != "" && strings.Contains(text, iv.val) {
					t.Errorf("refusal echoed invalid value %q: %s", iv.val, text)
				}
				if urls := rt.snapshot(); len(urls) != 0 {
					t.Errorf("made %d HTTP calls (%v), want 0", len(urls), urls)
				}
				mu.Lock()
				calls := factoryCalls
				mu.Unlock()
				if calls != 0 {
					t.Errorf("engine factory called %d times, want 0", calls)
				}
			})
		}

		for _, vc := range []struct {
			name string
			val  string
		}{
			{"allowed_lower", allowedID},
			{"allowed_upper", strings.ToUpper(allowedID)},
		} {
			t.Run(tc.name+"/valid/"+vc.name, func(t *testing.T) {
				resetCounters()
				args := maps.Clone(tc.baseArgs)
				args["project_id"] = vc.val
				text, _ := call(s, tc.name, args)
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("invalid JSON answer %q: %v", text, err)
				}
				if m["reason"] == clierrors.CodeUsage {
					t.Fatalf("valid UUID %q refused as USAGE: %s", vc.val, text)
				}
				if m["reason"] == clierrors.CodeConfigInvalid {
					t.Fatalf("allowed UUID %q refused as CONFIG_INVALID: %s", vc.val, text)
				}
				mu.Lock()
				seen := append([]string(nil), seenProjectArgs...)
				mu.Unlock()
				if tc.enforcesPolicy {
					if len(seen) == 0 || seen[0] != allowedID {
						t.Errorf("factory saw ProjectID=%v, want canonical %q", seen, allowedID)
					}
				} else {
					urls := rt.snapshot()
					if len(urls) == 0 || !strings.Contains(urls[0], allowedID) {
						t.Errorf("request URLs=%v, want canonical %q", urls, allowedID)
					}
				}
			})
		}

		if tc.enforcesPolicy {
			for _, dc := range []struct {
				name string
				val  string
			}{
				{"denied_lower", deniedID},
				{"denied_upper", strings.ToUpper(deniedID)},
			} {
				t.Run(tc.name+"/denied/"+dc.name, func(t *testing.T) {
					resetCounters()
					args := maps.Clone(tc.baseArgs)
					args["project_id"] = dc.val
					text, isErr := call(s, tc.name, args)
					var m map[string]any
					if err := json.Unmarshal([]byte(text), &m); err != nil {
						t.Fatalf("invalid JSON answer %q: %v", text, err)
					}
					if !isErr || m["reason"] != clierrors.CodeConfigInvalid {
						t.Fatalf("disallowed UUID %q: isErr=%v reason=%v, want CONFIG_INVALID (%s)", dc.val, isErr, m["reason"], text)
					}
					if urls := rt.snapshot(); len(urls) != 0 {
						t.Errorf("disallowed UUID made %d HTTP calls (%v), want 0", len(urls), urls)
					}
				})
			}
		}
	}
}
