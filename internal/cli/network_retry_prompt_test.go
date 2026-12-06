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
