// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/journal"
)

type countingFailRT struct {
	calls atomic.Int32
}

func (rt *countingFailRT) RoundTrip(r *http.Request) (*http.Response, error) {
	rt.calls.Add(1)
	return nil, fmt.Errorf("unexpected HTTP call %s %s", r.Method, r.URL.String())
}

// D132: CLI --json refuses secret_create with an explicit empty kms_key_id
// (both without --yes and with --yes) with USAGE (exit 1), naming kms_key_id,
// zero HTTP reads/writes, and never writing the secret value to output or
// the journal.
func TestD132_CLI_SecretCreateEmptyKmsKeyIDRefused(t *testing.T) {
	const secretCanary = "cli-d132-secret-canary-773194"
	cases := []struct {
		name string
		args []string
	}{
		{
			name: "secret create preview",
			args: []string{"--json", "secret", "create", "app/db", "--value", secretCanary, "--kms-key-id", ""},
		},
		{
			name: "secret create confirmed",
			args: []string{"--json", "--yes", "secret", "create", "app/db", "--value", secretCanary, "--kms-key-id", ""},
		},
		{
			name: "tools call preview",
			args: []string{"--json", "tools", "call", "secret_create", "--args-json", `{"path":"app/db","value":"` + secretCanary + `","kms_key_id":""}`},
		},
		{
			name: "tools call confirmed",
			args: []string{"--json", "--yes", "tools", "call", "secret_create", "--args-json", `{"path":"app/db","value":"` + secretCanary + `","kms_key_id":""}`},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupCLI(t)
			t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
			t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
			t.Setenv("CLOUDRU_PROJECT_ID", "11111111-1111-1111-1111-111111111111")
			if code, _, errOut := runCLI(t, "", "diag", "on"); code != 0 {
				t.Fatalf("D132 diag on failed: code=%d err=%s", code, errOut)
			}
			rt := &countingFailRT{}
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			code, out, errOut := runCLI(t, "", tc.args...)
			if code != clerrors.ExitGeneral {
				t.Fatalf("D132 %s: exit=%d, want %d; stdout=%q stderr=%q", tc.name, code, clerrors.ExitGeneral, out, errOut)
			}
			if out != "" {
				t.Errorf("D132 %s: expected empty stdout on --json error, got %q", tc.name, out)
			}
			final := lastJSONError(t, errOut)
			if final.Reason != clerrors.CodeUsage || !strings.Contains(final.Message, "kms_key_id") {
				t.Errorf("D132 %s: got error=%+v, want USAGE naming kms_key_id", tc.name, final)
			}
			if n := rt.calls.Load(); n != 0 {
				t.Errorf("D132 %s: made %d HTTP calls, want 0", tc.name, n)
			}
			if strings.Contains(out+errOut, secretCanary) {
				t.Errorf("D132 %s: secret canary leaked into output: stdout=%q stderr=%q", tc.name, out, errOut)
			}
			if data, err := os.ReadFile(journal.Path()); err == nil && strings.Contains(string(data), secretCanary) {
				t.Errorf("D132 %s: secret canary leaked into journal: %s", tc.name, string(data))
			}
		})
	}
}
