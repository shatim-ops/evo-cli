// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestWaitForSSH_HandshakeRetry_D80(t *testing.T) {
	for _, scenario := range []string{"recovers", "stays silent"} {
		t.Run(scenario, func(t *testing.T) {
			dep := newMockDeployer()
			attempts := 0
			dep.hold = func(context.Context, string) error {
				attempts++
				if attempts == 2 && scenario == "recovers" {
					return nil
				}
				return dialErr(deploy.ErrHandshakeTimeout)
			}
			engine, _ := newTestEngine(t, &mockCloudAPI{}, dep)
			err := engine.waitForSSH(context.Background(), "127.0.0.1", "user1", "", &state.SSHWait{Since: clock.Now(), Limit: 2})
			if attempts != 2 {
				t.Fatalf("D80 attempts = %d, want 2", attempts)
			}
			if scenario == "recovers" {
				if err != nil {
					t.Fatalf("D80 retry failed: %v", err)
				}
				return
			}
			var result *clerrors.CLIError
			if !errors.As(err, &result) || result.Code != clerrors.CodeSSHTimeout || !strings.Contains(result.Hint, "accepted TCP") {
				t.Fatalf("D80 want SSH_TIMEOUT with TCP/SSH diagnosis, got %+v", result)
			}
		})
	}
}

func TestSSHHandshakeTimeoutDiagnosis_D6(t *testing.T) {
	defer i18n.SetLang(i18n.Lang())
	for _, tc := range []struct{ lang, want string }{
		{i18n.EN, "Diagnosis: port 22 of 127.0.0.1 accepted TCP, but the SSH handshake did not finish in time."},
		{i18n.RU, "Диагноз: порт 22 адреса 127.0.0.1 принял TCP-соединение, но согласование SSH не завершилось в срок."},
	} {
		i18n.SetLang(tc.lang)
		if got := sshDiagnosis(dialErr(deploy.ErrHandshakeTimeout), "127.0.0.1"); got != tc.want {
			t.Errorf("D6 diagnosis (%s) = %q, want %q", tc.lang, got, tc.want)
		}
	}
}
