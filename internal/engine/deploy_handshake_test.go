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
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestWaitForSSH_HandshakeRetry_D6_D13_D14_D69_D80(t *testing.T) {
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
				t.Fatalf("D6/D13/D14/D69/D80 attempts = %d, want 2", attempts)
			}
			if scenario == "recovers" {
				if err != nil {
					t.Fatalf("D6/D13/D14/D69/D80 retry failed: %v", err)
				}
				return
			}
			var result *clerrors.CLIError
			if !errors.As(err, &result) || result.Code != clerrors.CodeSSHTimeout || !strings.Contains(result.Hint, "accepted TCP") {
				t.Fatalf("D6/D13/D14/D69/D80 want SSH_TIMEOUT with TCP/SSH diagnosis, got %+v", result)
			}
		})
	}
}
