// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// TestDestroyHumanPreview_ShowsOpenLeftDetailsBeforePrompt verifies that when a
// targeted destroy preview carries open_to_internet_left (with a cloud SG name
// kept out of unmarked message prose), the human CLI preview renders the rule
// details (SG name escaped on one line, shared interface count, protocol, port,
// and source CIDR) before the confirmation prompt in both EN and RU, with zero
// delete operations performed.
func TestDestroyHumanPreview_ShowsOpenLeftDetailsBeforePrompt(t *testing.T) {
	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	const sgName = "prod-sg\ncontrol-line"
	respJSON := `{
		"status": "confirmation_required",
		"message": "Security group rules in open_to_internet_left stay open to the internet after the delete. destroy permanently deletes the VM in target and all data on its disks (irreversible). Get the user's approval before proceeding.",
		"project_id": "00000000-0000-4000-8000-000000000001",
		"target": {"id": "0000a1a1-0000-4000-8000-000000000001", "name": "web"},
		"open_to_internet_left": {
			"groups": [{
				"id": "sg-1",
				"name": "prod-sg\ncontrol-line",
				"shared": true,
				"interfaces": 2,
				"rules": [{"id": "r-ssh", "protocol": "tcp", "port_range": "22:22", "source": "0.0.0.0/0"}]
			}]
		},
		"_untrusted": ["open_to_internet_left", "project_id", "target"]
	}`
	var resp map[string]any
	if err := json.Unmarshal([]byte(respJSON), &resp); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		lang       string
		wantShared string
		wantFrom   string
	}{
		{lang: i18n.EN, wantShared: "shared: 2 interface", wantFrom: "from 0.0.0.0/0"},
		{lang: i18n.RU, wantShared: "общая: интерфейсов в ней — 2", wantFrom: "с 0.0.0.0/0"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			p := toolPreview("destroy", resp)

			var outBuf, errBuf bytes.Buffer
			ok, err := confirm.Ask(t.Context(), p, confirm.Options{
				Out:   &outBuf,
				Err:   &errBuf,
				In:    strings.NewReader("n\n"),
				IsTTY: func() bool { return true },
			})
			if ok || !errors.Is(err, confirm.ErrConfirmationRequired) {
				t.Fatalf("expected decline with ErrConfirmationRequired, got ok=%v err=%v", ok, err)
			}
			out := errBuf.String()
			promptIdx := strings.LastIndex(out, strings.TrimSpace(confirm.Prompt()))
			if promptIdx < 0 {
				t.Fatalf("missing confirmation prompt in output:\n%s", out)
			}
			beforePrompt := out[:promptIdx]
			for _, want := range []string{"tcp 22:22", tc.wantFrom, tc.wantShared, `prod-sg\ncontrol-line`} {
				if !strings.Contains(beforePrompt, want) {
					t.Errorf("human preview before prompt missing %q:\n%s", want, beforePrompt)
				}
			}
			if strings.Contains(beforePrompt, sgName) {
				t.Errorf("cloud SG name must stay escaped on one line in human preview:\n%s", beforePrompt)
			}
		})
	}
}
