// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/errors"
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

// D132: MCP tools/call refuses secret_create with an explicit empty kms_key_id
// (both confirmed=false and confirmed=true) with USAGE, naming kms_key_id,
// zero HTTP reads/writes, and without leaking the secret value into the
// response or journal.
func TestD132_MCP_SecretCreateEmptyKmsKeyIDRefused(t *testing.T) {
	const secretCanary = "mcp-d132-secret-canary-618429"
	for _, confirmed := range []bool{false, true} {
		name := "confirmed=false"
		if confirmed {
			name = "confirmed=true"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, filepath.Join(t.TempDir(), "evo"))
			if err := config.SetJournal(true); err != nil {
				t.Fatalf("D132 enable journal: %v", err)
			}
			journal.Begin(journal.SurfaceMCPStdio, "test")

			rt := &countingFailRT{}
			old := httpretry.DefaultBase
			httpretry.DefaultBase = rt
			t.Cleanup(func() { httpretry.DefaultBase = old })

			s := newTestServer(t)
			text, isErr := call(s, "secret_create", map[string]any{
				"path":       "app/db",
				"value":      secretCanary,
				"kms_key_id": "",
				"confirmed":  confirmed,
			})
			var m map[string]any
			if err := json.Unmarshal([]byte(text), &m); err != nil {
				t.Fatalf("D132 %s: invalid JSON answer %q: %v", name, text, err)
			}
			errMsg, _ := m["error"].(string)
			if !isErr || m["reason"] != errors.CodeUsage || m["argument"] != "kms_key_id" || !strings.Contains(errMsg, "kms_key_id") {
				t.Errorf("D132 %s: isErr=%v reason=%v argument=%v error=%q (%s)", name, isErr, m["reason"], m["argument"], errMsg, text)
			}
			if n := rt.calls.Load(); n != 0 {
				t.Errorf("D132 %s: made %d HTTP calls, want 0", name, n)
			}
			if strings.Contains(text, secretCanary) {
				t.Errorf("D132 %s: secret canary leaked into MCP response: %s", name, text)
			}
			if data, err := os.ReadFile(journal.Path()); err == nil && strings.Contains(string(data), secretCanary) {
				t.Errorf("D132 %s: secret canary leaked into journal: %s", name, string(data))
			}
		})
	}
}
