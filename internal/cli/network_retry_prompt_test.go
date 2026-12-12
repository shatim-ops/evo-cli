// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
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
				if left := intent.Records(dir, func(string) bool { return true }); len(left) != 1 || left[0].ID != record.ID {
					t.Fatalf("%v: interrupted request changed: %+v", flags, left)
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
