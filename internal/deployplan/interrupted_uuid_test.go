// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestFinishApply_InterruptedRequiresStrictUUID(t *testing.T) {
	prevLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(prevLang) })

	const validID = "00000000-0000-4000-8000-0000000000a1"
	badIDs := []string{
		"aaaaaaaa-bbbb; marker",
		"aaaaaaaa-bbbb-\nnext-line",
		validID + "\nnext-line",
		validID + "-suffix",
		"aaaaaaaa-bbbb-cccc",
	}

	plan := &Plan{ProjectID: "p-1", VM: VMSpec{Name: "web"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for _, lang := range []string{i18n.RU, i18n.EN} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)

			// Valid full UUID goes into the command/ID branch.
			res, err := finishApply(ctx, nil, plan, &provision.VM{ID: validID, Status: "building"}, time.Now(), time.Minute, ApplyOptions{PollInterval: time.Minute}, time.Time{}, nil, "")
			if err == nil || !errors.Is(err, context.Canceled) {
				t.Fatalf("valid UUID: got err=%v, want context.Canceled", err)
			}
			if res == nil || res.Status != "interrupted" || res.VMID != validID {
				t.Fatalf("valid UUID: unexpected result %+v", res)
			}
			msg := err.Error()
			if lang == i18n.RU {
				if !strings.Contains(msg, "evo vm get "+validID) || !strings.Contains(msg, "evo vm delete "+validID) {
					t.Errorf("RU valid UUID missing CLI commands: %s", msg)
				}
				if !strings.Contains(strings.ToLower(msg), "спросите человека") {
					t.Errorf("RU valid UUID missing human consent caveat: %s", msg)
				}
			} else {
				if !strings.Contains(msg, validID) || !strings.Contains(msg, "vm_get") {
					t.Errorf("EN valid UUID missing expected hint: %s", msg)
				}
				if !strings.Contains(strings.ToLower(msg), "ask the person") {
					t.Errorf("EN valid UUID missing human consent caveat: %s", msg)
				}
			}

			// Prefix-only or trailing-payload IDs must never reach evo vm get/delete.
			for _, bad := range badIDs {
				res, err := finishApply(ctx, nil, plan, &provision.VM{ID: bad, Status: "building"}, time.Now(), time.Minute, ApplyOptions{PollInterval: time.Minute}, time.Time{}, nil, "")
				if err == nil || !errors.Is(err, context.Canceled) {
					t.Fatalf("bad ID %q: got err=%v, want context.Canceled", bad, err)
				}
				if res == nil || res.Status != "interrupted" {
					t.Fatalf("bad ID %q: unexpected result %+v", bad, res)
				}
				got := err.Error()
				if strings.Contains(got, "evo vm get") || strings.Contains(got, "evo vm delete") {
					t.Errorf("%s bad ID %q interpolated into command: %s", lang, bad, got)
				}
				for _, deny := range []string{"повторите evo deploy apply", "call deploy_apply again", "подхвачена", "adopted"} {
					if strings.Contains(got, deny) {
						t.Errorf("%s bad ID %q must not promise plan adoption (%q): %s", lang, bad, deny, got)
					}
				}
				if !strings.Contains(got, strconv.Quote(bad)) {
					t.Errorf("%s bad ID %q is not quoted in error: %s", lang, bad, got)
				}
				if !strings.Contains(got, "evo vm list") {
					t.Errorf("%s bad ID %q missing evo vm list hint: %s", lang, bad, got)
				}
				if lang == i18n.RU {
					if !strings.Contains(strings.ToLower(got), "спросите человека") {
						t.Errorf("RU bad ID %q missing human consent caveat: %s", bad, got)
					}
					if !strings.Contains(got, "в текущем проекте") || strings.Contains(strings.ToLower(got), "в другом проекте") {
						t.Errorf("RU bad ID %q must scope vm list to current project: %s", bad, got)
					}
				} else {
					if !strings.Contains(strings.ToLower(got), "ask the person") {
						t.Errorf("EN bad ID %q missing human consent caveat: %s", bad, got)
					}
					if !strings.Contains(got, "in this project") || strings.Contains(strings.ToLower(got), "in another project") {
						t.Errorf("EN bad ID %q must scope vm list to current project: %s", bad, got)
					}
				}
			}
		})
	}
}
