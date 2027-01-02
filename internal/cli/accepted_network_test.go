// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestAcceptedVPCRepeatCLI(t *testing.T) {
	for _, verb := range []string{"delete", "create"} {
		t.Run(verb, func(t *testing.T) {
			w := setupVPCDelete(t)
			root, err := stateDir()
			if err != nil {
				t.Fatal(err)
			}
			w.reset("ACTIVE")
			args := []string{"vpc", verb, deleteVPCID, "--yes", "--json"}
			writes := 0
			restore := intent.DurableSyncDir
			defer func() { intent.DurableSyncDir = restore }()
			if verb == "delete" {
				args = append(args, "--wait=false")
			} else {
				args[2] = "test-net"
				base := httpretry.DefaultBase
				httpretry.DefaultBase = cfgRTFunc(func(req *http.Request) (*http.Response, error) {
					if req.URL.Path != "/v1/vpcs" {
						return base.RoundTrip(req)
					}
					out := httptest.NewRecorder()
					if req.Method == "POST" {
						writes++
						intent.DurableSyncDir = func(string) error { return io.ErrShortWrite }
						fmt.Fprintf(out, `{"id":%q,"resourceId":%q,"done":false}`, deleteVPCOp, deleteVPCID)
					} else {
						io.WriteString(out, `{"vpcs":[]}`)
					}
					return out.Result(), nil
				})
			}
			newProcess()
			_, out, diag := runCLI(t, "", args...)
			intent.DurableSyncDir = restore
			if left := intent.Pending(intent.Dir(root)); len(left) != 1 || !left[0].VerificationPending {
				t.Fatalf("checkpoint: %s%s", out, diag)
			}
			w.reset("404")
			newProcess()
			code, out, diag := runCLI(t, "", args...)
			if code != 0 || len(intent.Pending(intent.Dir(root))) != 0 || writes > 1 || strings.Contains(w.trace(), "DELETE") {
				t.Fatalf("exit %d %s %s%s", code, w.trace(), out, diag)
			}
		})
	}
}
