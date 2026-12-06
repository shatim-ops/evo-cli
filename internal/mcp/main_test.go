// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// TestMain runs the tests in English, as 'evo mcp' runs the server: tool
// results, the engine's log in them and errors are English for agents.
func TestMain(m *testing.M) {
	if mode := os.Getenv("EVO_TEST_FAKE_KUBE"); mode != "" {
		runFakeKubeHelper(mode)
		return
	}
	i18n.SetLang("en")
	os.Exit(m.Run())
}

func runFakeKubeHelper(mode string) {
	if os.Getenv("KUBE_WARMUP") == "1" {
		os.Exit(0)
	}
	switch mode {
	case "repo-sleep":
		fmt.Printf("repo progress: %s\n", strings.Join(os.Args[1:], " "))
		time.Sleep(60 * time.Second)
	}
	os.Exit(0)
}
