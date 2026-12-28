// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway_test

import (
	"os"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/cli"
	"github.com/shatim-ops/evo-cli/internal/gateway"
)

// Use the real entry point, including signal handling and os.Exit. Only the
// test binary contains the fixture loader, signing root and loopback dialer.
func TestLedgerCommand(t *testing.T) {
	if os.Getenv("LEDGER_CHILD") != "1" || len(os.Args) < 4 || os.Args[2] != "--" {
		return
	}
	gateway.ConfigureLedgerCommand(t)
	os.Args = append([]string{"evo"}, os.Args[3:]...)
	cli.Main("1.11.0", "", "")
}
