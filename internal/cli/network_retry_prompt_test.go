// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestNetworkCreateStopsWithoutAnActionableRetry(t *testing.T) {
	w, fake := withJSONWorld(t)
	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(eng.Config.KeyID)))
	base := w.rt.extra
	oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
	t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
	for _, tc := range []struct {
		name, fingerprint, advice string
		ended, unavailable        bool
	}{
		{"ongoing", fingerprint, "Check the admitted resource", false, false},
		{"unknown key", "another key", "Ask the server operator", true, false},
		{"unavailable catalogue", fingerprint, "Check dns_records", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := intent.Dir(w.dir)
			record, err := intent.Open(dir, intent.Intent{ProjectID: eng.Config.ProjectID, Tool: "dns_record_create",
				Target: "zone_id=" + pvImage, Name: "www\x00a", Key: eng.Maker(), KeyFingerprint: tc.fingerprint,
				PID: os.Getpid(), Sent: true, Counts: true, Ended: tc.ended})
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { intent.Close(record, history.Outcome{Result: history.Unknown}) })
			w.rt.extra = func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v1/publicZones" {
					return base(req)
				}
				resp := httptest.NewRecorder()
				if tc.unavailable {
					resp.Header().Set("Retry-After", "0")
					http.Error(resp, "catalogue unavailable", http.StatusServiceUnavailable)
				} else {
					fmt.Fprintf(resp, `{"zones":[{"id":%q,"domain":"east.example."}]}`, pvImage)
				}
				return resp.Result(), nil
			}
			for _, flags := range [][]string{{}, {"--yes"}, {"--yes", "--json"}} {
				fake.reset()
				confirm.StdinIsTTY = func() bool { return len(flags) == 0 }
				input := strings.NewReader("yes\n")
				confirm.Stdin = input
				line := []string{"dns", "record-create", pvImage, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.7"}
				code, out, stderr := runCLI(t, "", append(line, flags...)...)
				if code != clierrors.ExitConfirmationRequired || out != "" || !strings.Contains(stderr, tc.advice) || input.Len() != len("yes\n") || strings.Contains(stderr, "Proceed?") || strings.Contains(stderr, "Confirmed:") {
					t.Fatalf("%v: exit %d, stdout %q, stderr %q, unread input %d", flags, code, out, stderr, input.Len())
				}
				if len(flags) == 2 {
					failure, _ := parseObject(stderr)["error"].(map[string]any)
					if failure["reason"] != clierrors.CodeConfirmationRequired {
						t.Fatalf("expected a single confirmation-required error: %s", stderr)
					}
					if tc.unavailable {
						details, _ := failure["details"].(map[string]any)
						if details["cause_reason"] != clierrors.CodeAPIError {
							t.Fatalf("missing cause of the preflight failure: %s", stderr)
						}
					}
				}
				if writes := fake.takeWrites(); len(writes) != 0 {
					t.Fatalf("%v: writes %v", flags, writes)
				}
				if left, err := intent.ReadRecords(dir, func(string) bool { return true }); err != nil || len(left) != 1 || left[0].ID != record.ID {
					t.Fatalf("%v: interrupted request changed: %+v (err=%v)", flags, left, err)
				}
			}
		})
	}
}

func TestD119_CLIVisibilityWaitShowsReadCommand(t *testing.T) {
	w, fake := withJSONWorld(t)
	eng, err := toolEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	fingerprint := fmt.Sprintf("%x", sha256.Sum256([]byte(eng.Config.KeyID)))
	now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
	oldNow := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldNow })
	oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
	t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })

	dir := intent.Dir(w.dir)
	record, err := intent.Open(dir, intent.Intent{
		ProjectID:      eng.Config.ProjectID,
		Tool:           "dns_record_create",
		Target:         "zone_id=" + pvImage,
		Name:           "www\x00a",
		Key:            eng.Maker(),
		KeyFingerprint: fingerprint,
		PID:            os.Getpid(),
		Sent:           true,
		Counts:         true,
		Ended:          true,
		StartedAt:      now,
		EndedAt:        now,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { intent.Close(record, history.Outcome{Result: history.Unknown}) })

	base := w.rt.extra
	w.rt.extra = func(req *http.Request) (*http.Response, error) {
		if req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones" {
			resp := httptest.NewRecorder()
			fmt.Fprintf(resp, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, pvImage, eng.Config.ProjectID)
			return resp.Result(), nil
		}
		if req.Method == http.MethodGet && req.URL.Path == "/v1/publicRecordsSole" {
			resp := httptest.NewRecorder()
			fmt.Fprint(resp, `{"records":[]}`)
			return resp.Result(), nil
		}
		return base(req)
	}

	line := []string{"dns", "record-create", pvImage, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.7"}
	wantCmd := "evo dns records " + pvImage
	for _, flags := range [][]string{{"--yes"}, {"--yes", "--json"}, {"--dry-run", "--json"}} {
		fake.reset()
		confirm.StdinIsTTY = func() bool { return false }
		confirm.Stdin = strings.NewReader("yes\n")
		code, stdout, stderr := runCLI(t, "", append(line, flags...)...)
		if code != clierrors.ExitConfirmationRequired || stdout != "" || len(fake.takeWrites()) != 0 {
			t.Fatalf("D119 %v: exit=%d stdout=%q stderr=%q", flags, code, stdout, stderr)
		}
		if !strings.Contains(stderr, wantCmd) {
			t.Fatalf("D119 %v: stderr missing CLI read command %q: %s", flags, wantCmd, stderr)
		}
		if strings.Contains(stderr, "Proceed?") {
			t.Fatalf("D119 %v: must not prompt during visibility wait: %s", flags, stderr)
		}
		if len(flags) == 2 {
			failure, _ := parseObject(stderr)["error"].(map[string]any)
			details, _ := failure["details"].(map[string]any)
			interrupted, _ := details["interrupted"].(map[string]any)
			wait, _ := interrupted["wait_seconds"].(float64)
			if int(wait) != 60 {
				t.Fatalf("D119 %v: wait_seconds=%v, want 60: %s", flags, interrupted["wait_seconds"], stderr)
			}
		}
	}
}

func TestD119_NetworkCreateHelpENUsesYesAndDescribesVisibilityWindow(t *testing.T) {
	cmds := [][]string{
		{"dns", "record-create", "--help"},
		{"vpc", "route-create", "--help"},
		{"snat", "create", "--help"},
	}

	t.Run("en", func(t *testing.T) {
		t.Setenv("EVO_LANG", "en")
		i18n.SetLang("en")
		t.Cleanup(func() { i18n.SetLang("en") })
		for _, args := range cmds {
			code, stdout, stderr := runCLI(t, "", args...)
			if code != 0 || stderr != "" {
				t.Fatalf("en %v: exit=%d stderr=%q stdout=%q", args, code, stderr, stdout)
			}
			if strings.Contains(stdout, "confirmed=true") {
				t.Errorf("en %v: CLI help must not mention MCP confirmed=true:\n%s", args, stdout)
			}
			for _, want := range []string{"Requires --yes after the user approves.", "--yes", "visibility window", "exit code 3"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("en %v: CLI help missing %q:\n%s", args, want, stdout)
				}
			}
		}
	})

	t.Run("ru", func(t *testing.T) {
		t.Setenv("EVO_LANG", "ru")
		i18n.SetLang("ru")
		t.Cleanup(func() { i18n.SetLang("en") })
		for _, args := range cmds {
			code, stdout, stderr := runCLI(t, "", args...)
			if code != 0 || stderr != "" {
				t.Fatalf("ru %v: exit=%d stderr=%q stdout=%q", args, code, stderr, stdout)
			}
			if strings.Contains(stdout, "confirmed=true") {
				t.Errorf("ru %v: CLI help must not mention MCP confirmed=true:\n%s", args, stdout)
			}
			for _, want := range []string{"--yes", "окно видимости", "тайм-аута", "без вопроса", "кодом 3"} {
				if !strings.Contains(stdout, want) {
					t.Errorf("ru %v: CLI help missing %q:\n%s", args, want, stdout)
				}
			}
		}
	})
}

func TestD119_VisibilityWaitWarningNoFalseShowsIt(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		readTool string
		postPath string
		listPath string
		emptyRes string
	}{
		{
			name:     "dns_record_create",
			args:     []string{"dns", "record-create", pvImage, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.7"},
			readTool: "dns_records",
			postPath: "/v1/publicRecordsSole",
			listPath: "/v1/publicRecordsSole",
			emptyRes: `{"records":[]}`,
		},
		{
			name:     "vpc_route_create",
			args:     []string{"vpc", "route-create", parityVM, "--subnet", "192.0.2.0/24", "--next-hop-vm-id", parityVM, "--next-hop-interface-id", parityNIC},
			readTool: "vpc_routes",
			postPath: "/v1/vpcs/" + parityVM + "/routes/static",
			listPath: "/v1/vpcs/" + parityVM + "/routes/static",
			emptyRes: `{"routes":[]}`,
		},
		{
			name:     "snat_create",
			args:     []string{"snat", "create", "nat-new", "--availability-zone-id", pvZone},
			readTool: "snat_list",
			postPath: "/api/v1/nat-gateways",
			listPath: "/api/v1/nat-gateways",
			emptyRes: `{"items":[],"total":0}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
			oldNow := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldNow })
			oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
			t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
			confirm.StdinIsTTY = func() bool { return false }

			var posts atomic.Int32
			base := w.rt.extra
			w.rt.extra = func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones" {
					resp := httptest.NewRecorder()
					fmt.Fprintf(resp, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, pvImage, eng.Config.ProjectID)
					return resp.Result(), nil
				}
				if req.Method == http.MethodGet && req.URL.Path == tc.listPath {
					resp := httptest.NewRecorder()
					fmt.Fprint(resp, tc.emptyRes)
					return resp.Result(), nil
				}
				if req.Method == http.MethodPost && req.URL.Path == tc.postPath {
					posts.Add(1)
					resp := httptest.NewRecorder()
					resp.Header().Set("Retry-After", "0")
					http.Error(resp, "temporary 503", http.StatusServiceUnavailable)
					return resp.Result(), nil
				}
				return base(req)
			}

			// First create with --yes receives HTTP 503 and leaves one POST + an interrupted intent.
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang("en")
			newProcess()
			firstCode, _, firstErr := runCLI(t, "", append(append([]string{}, tc.args...), "--yes")...)
			if firstCode == 0 || posts.Load() != 1 {
				t.Fatalf("first create: exit=%d posts=%d stderr=%q", firstCode, posts.Load(), firstErr)
			}

			// Repeat in RU, EN, and --json: exit 3, still 1 POST, no "shows it" / "его показывает".
			modes := []struct {
				name       string
				lang       string
				extraFlags []string
				wantSub    string
				forbidSub  string
				isJSON     bool
			}{
				{
					name:       "ru",
					lang:       "ru",
					extraFlags: []string{"--yes"},
					wantSub:    fmt.Sprintf(`проверьте результат через %q`, tc.readTool),
					forbidSub:  "его показывает",
				},
				{
					name:       "en",
					lang:       "en",
					extraFlags: []string{"--yes"},
					wantSub:    fmt.Sprintf(`check the result with %q`, tc.readTool),
					forbidSub:  "shows it",
				},
				{
					name:       "json",
					lang:       "en",
					extraFlags: []string{"--yes", "--json"},
					wantSub:    fmt.Sprintf(`check the result with %q`, tc.readTool),
					forbidSub:  "shows it",
					isJSON:     true,
				},
			}
			for _, m := range modes {
				t.Run(m.name, func(t *testing.T) {
					t.Setenv("EVO_LANG", m.lang)
					i18n.SetLang(m.lang)
					t.Cleanup(func() { i18n.SetLang("en") })
					newProcess()
					code, stdout, stderr := runCLI(t, "", append(append([]string{}, tc.args...), m.extraFlags...)...)
					if code != clierrors.ExitConfirmationRequired || stdout != "" {
						t.Fatalf("exit=%d (want %d), stdout=%q, stderr=%q", code, clierrors.ExitConfirmationRequired, stdout, stderr)
					}
					if posts.Load() != 1 {
						t.Fatalf("posts=%d, want 1 (no duplicate POST during visibility window)", posts.Load())
					}
					if !m.isJSON {
						if !strings.Contains(stderr, m.wantSub) {
							t.Errorf("stderr missing %q:\n%s", m.wantSub, stderr)
						}
						if strings.Contains(stderr, m.forbidSub) {
							t.Errorf("stderr must not contain %q:\n%s", m.forbidSub, stderr)
						}
					}
					if m.isJSON {
						dec := json.NewDecoder(strings.NewReader(stderr))
						var gotWarn bool
						var gotErr bool
						for dec.More() {
							var obj map[string]any
							if err := dec.Decode(&obj); err != nil {
								t.Fatalf("decode stderr JSON: %v\n%s", err, stderr)
							}
							if wStr, ok := obj["warning"].(string); ok {
								gotWarn = true
								if !strings.Contains(wStr, m.wantSub) || strings.Contains(wStr, m.forbidSub) {
									t.Errorf("warning JSON field=%q, want %q and no %q", wStr, m.wantSub, m.forbidSub)
								}
							}
							if errObj, ok := obj["error"].(map[string]any); ok {
								gotErr = true
								details, _ := errObj["details"].(map[string]any)
								interrupted, _ := details["interrupted"].(map[string]any)
								wait, _ := interrupted["wait_seconds"].(float64)
								if errObj["reason"] != clierrors.CodeConfirmationRequired || interrupted["read_tool"] != tc.readTool || int(wait) != 60 || interrupted["retry_confirmation"] != nil {
									t.Errorf("unexpected error JSON: %v", errObj)
								}
							}
						}
						if !gotWarn || !gotErr {
							t.Fatalf("expected both warning and error JSON objects in stderr (gotWarn=%v gotErr=%v):\n%s", gotWarn, gotErr, stderr)
						}
					}
				})
			}
			if want := map[string]string{"dns_records": "evo dns records " + pvImage, "vpc_routes": "evo vpc routes " + parityVM}[tc.readTool]; want != "" {
				now = now.Add(2 * time.Minute)
				for _, flags := range [][]string{{"--yes"}, {"--yes", "--json"}} {
					newProcess()
					code, out, stderr := runCLI(t, "", append(append([]string{}, tc.args...), flags...)...)
					if len(flags) == 2 {
						env := parseObject(out)
						if env["status"] != "confirmation_required" || !strings.Contains(fmt.Sprint(env["hint"]), want) {
							t.Fatalf("expected JSON preview with %q: %s", want, out)
						}
					} else if out != "" {
						t.Fatalf("unexpected text stdout %q", out)
					}
					if code != 3 || posts.Load() != 1 || !strings.Contains(stderr, want) {
						t.Fatalf("after visibility window: expected %q, exit=%d posts=%d: %s%s", want, code, posts.Load(), out, stderr)
					}
				}
			}
		})
	}
}

func TestNetworkCreateSlowListReadWaitSeconds(t *testing.T) {
	cases := []struct {
		name     string
		args     []string
		readTool string
		readCmd  string
		postPath string
		listPath string
		emptyRes string
	}{
		{
			name:     "dns_record_create",
			args:     []string{"dns", "record-create", pvImage, "www", "--type", "public", "--record-type", "a", "--value", "192.0.2.7"},
			readTool: "dns_records",
			readCmd:  "evo dns records " + pvImage,
			postPath: "/v1/publicRecordsSole",
			listPath: "/v1/publicRecordsSole",
			emptyRes: `{"records":[]}`,
		},
		{
			name:     "vpc_route_create",
			args:     []string{"vpc", "route-create", parityVM, "--subnet", "192.0.2.0/24", "--next-hop-vm-id", parityVM, "--next-hop-interface-id", parityNIC},
			readTool: "vpc_routes",
			readCmd:  "evo vpc routes " + parityVM,
			postPath: "/v1/vpcs/" + parityVM + "/routes/static",
			listPath: "/v1/vpcs/" + parityVM + "/routes/static",
			emptyRes: `{"routes":[]}`,
		},
		{
			name:     "snat_create",
			args:     []string{"snat", "create", "nat-new", "--availability-zone-id", pvZone},
			readTool: "snat_list",
			readCmd:  "evo snat list",
			postPath: "/api/v1/nat-gateways",
			listPath: "/api/v1/nat-gateways",
			emptyRes: `{"items":[],"total":0}`,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			eng, err := toolEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			baseTime := time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC)
			var mu sync.Mutex
			now := baseTime
			var listDelay time.Duration
			oldNow := clock.Now
			clock.Now = func() time.Time {
				mu.Lock()
				defer mu.Unlock()
				return now
			}
			t.Cleanup(func() { clock.Now = oldNow })
			oldTTY, oldIn := confirm.StdinIsTTY, confirm.Stdin
			t.Cleanup(func() { confirm.StdinIsTTY, confirm.Stdin = oldTTY, oldIn })
			confirm.StdinIsTTY = func() bool { return false }

			setClock := func(at time.Time, delay time.Duration) {
				mu.Lock()
				now = at
				listDelay = delay
				mu.Unlock()
			}

			var posts atomic.Int32
			base := w.rt.extra
			w.rt.extra = func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones" {
					resp := httptest.NewRecorder()
					fmt.Fprintf(resp, `{"zones":[{"id":%q,"domain":"east.example.","projectId":%q}]}`, pvImage, eng.Config.ProjectID)
					return resp.Result(), nil
				}
				if req.Method == http.MethodGet && req.URL.Path == tc.listPath {
					mu.Lock()
					now = now.Add(listDelay)
					mu.Unlock()
					resp := httptest.NewRecorder()
					fmt.Fprint(resp, tc.emptyRes)
					return resp.Result(), nil
				}
				if req.Method == http.MethodPost && req.URL.Path == tc.postPath {
					posts.Add(1)
					resp := httptest.NewRecorder()
					resp.Header().Set("Retry-After", "0")
					http.Error(resp, "temporary 503", http.StatusServiceUnavailable)
					return resp.Result(), nil
				}
				return base(req)
			}

			// First create with --yes receives HTTP 503 at baseTime.
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang("en")
			newProcess()
			firstCode, _, firstErr := runCLI(t, "", append(append([]string{}, tc.args...), "--yes")...)
			if firstCode == 0 || posts.Load() != 1 {
				t.Fatalf("first create: exit=%d posts=%d stderr=%q", firstCode, posts.Load(), firstErr)
			}

			// 1. Slow 5s list read inside window -> wait_seconds=55 in JSON, "55 s"/"55 с" in EN/RU.
			for _, m := range []struct {
				name       string
				lang       string
				extraFlags []string
				wantSub    string
				forbidSub  string
				isJSON     bool
			}{
				{"en_5s", "en", []string{"--yes"}, "Wait 55 s", "60 s", false},
				{"ru_5s", "ru", []string{"--yes"}, "Подождите 55 с", "60 с", false},
				{"json_5s", "en", []string{"--yes", "--json"}, "", "", true},
			} {
				t.Run(m.name, func(t *testing.T) {
					t.Setenv("EVO_LANG", m.lang)
					i18n.SetLang(m.lang)
					t.Cleanup(func() { i18n.SetLang("en") })
					setClock(baseTime, 5*time.Second)
					newProcess()
					code, stdout, stderr := runCLI(t, "", append(append([]string{}, tc.args...), m.extraFlags...)...)
					if code != clierrors.ExitConfirmationRequired || stdout != "" || posts.Load() != 1 || strings.Contains(stderr, "Proceed?") {
						t.Fatalf("exit=%d posts=%d stdout=%q stderr=%q", code, posts.Load(), stdout, stderr)
					}
					if !m.isJSON {
						if !strings.Contains(stderr, m.wantSub) || !strings.Contains(stderr, tc.readCmd) || strings.Contains(stderr, m.forbidSub) {
							t.Fatalf("stderr=%q, want %q and %q, forbid %q", stderr, m.wantSub, tc.readCmd, m.forbidSub)
						}
						return
					}
					dec := json.NewDecoder(strings.NewReader(stderr))
					var gotErr bool
					for dec.More() {
						var obj map[string]any
						if err := dec.Decode(&obj); err != nil {
							t.Fatalf("decode stderr JSON: %v\n%s", err, stderr)
						}
						if errObj, ok := obj["error"].(map[string]any); ok {
							gotErr = true
							details, _ := errObj["details"].(map[string]any)
							interrupted, _ := details["interrupted"].(map[string]any)
							wait, _ := interrupted["wait_seconds"].(float64)
							if errObj["reason"] != clierrors.CodeConfirmationRequired || interrupted["read_tool"] != tc.readTool || int(wait) != 55 || interrupted["retry_confirmation"] != nil {
								t.Fatalf("unexpected JSON error: %v", errObj)
							}
						}
					}
					if !gotErr {
						t.Fatalf("missing error JSON in stderr:\n%s", stderr)
					}
				})
			}

			// 2. Slow list read crossing 58s -> 61s -> no stale positive wait_seconds in JSON/EN/RU.
			for _, m := range []struct {
				name       string
				lang       string
				extraFlags []string
				forbid     []string
				isJSON     bool
			}{
				{"en_crossing", "en", []string{"--yes"}, []string{"Wait 2 s", "wait 2 s", "Wait 0 s", "wait 0 s"}, false},
				{"ru_crossing", "ru", []string{"--yes"}, []string{"Подождите 2 с", "подождите 2 с", "Подождите 0 с", "подождите 0 с"}, false},
				{"json_crossing", "en", []string{"--yes", "--json"}, nil, true},
			} {
				t.Run(m.name, func(t *testing.T) {
					t.Setenv("EVO_LANG", m.lang)
					i18n.SetLang(m.lang)
					t.Cleanup(func() { i18n.SetLang("en") })
					setClock(baseTime.Add(58*time.Second), 3*time.Second)
					newProcess()
					code, stdout, stderr := runCLI(t, "", append(append([]string{}, tc.args...), m.extraFlags...)...)
					if code != clierrors.ExitConfirmationRequired || stdout != "" || posts.Load() != 1 || strings.Contains(stderr, "Proceed?") {
						t.Fatalf("exit=%d posts=%d stdout=%q stderr=%q", code, posts.Load(), stdout, stderr)
					}
					if !m.isJSON {
						if !strings.Contains(stderr, tc.readCmd) {
							t.Fatalf("stderr missing CLI read command %q:\n%s", tc.readCmd, stderr)
						}
						for _, bad := range m.forbid {
							if strings.Contains(stderr, bad) {
								t.Fatalf("stderr must not contain stale wait %q:\n%s", bad, stderr)
							}
						}
						return
					}
					dec := json.NewDecoder(strings.NewReader(stderr))
					var gotErr bool
					for dec.More() {
						var obj map[string]any
						if err := dec.Decode(&obj); err != nil {
							t.Fatalf("decode stderr JSON: %v\n%s", err, stderr)
						}
						if errObj, ok := obj["error"].(map[string]any); ok {
							gotErr = true
							details, _ := errObj["details"].(map[string]any)
							interrupted, _ := details["interrupted"].(map[string]any)
							if errObj["reason"] != clierrors.CodeConfirmationRequired || interrupted["read_tool"] != tc.readTool || interrupted["wait_seconds"] != nil || interrupted["retry_confirmation"] != nil {
								t.Fatalf("crossing 58s->61s must omit wait_seconds and retry_confirmation: %v", errObj)
							}
						}
					}
					if !gotErr {
						t.Fatalf("missing error JSON in stderr:\n%s", stderr)
					}
				})
			}
		})
	}
}
