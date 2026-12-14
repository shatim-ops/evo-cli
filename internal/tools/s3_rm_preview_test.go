// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

func TestS3Rm_PreviewMentionsVersioningAndNoUnconditionalPermanentClaim(t *testing.T) {
	cases := []struct {
		lang       string
		wantSubstr []string
		forbid     []string
	}{
		{
			lang:       i18n.EN,
			wantSubstr: []string{"s3_rm deletes s3://", "versioning", "previous object versions", "billed"},
			forbid:     []string{"permanently deletes"},
		},
		{
			lang:       i18n.RU,
			wantSubstr: []string{"s3_rm удалит s3://", "версионирование", "предыдущие версии", "тарифицироваться"},
			forbid:     []string{"безвозвратно удаляет"},
		},
	}

	origLang := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(origLang) })

	for _, tc := range cases {
		t.Run(tc.lang, func(t *testing.T) {
			i18n.SetLang(tc.lang)
			text := liveDelete(t, "s3_rm", map[string]any{"bucket": liveName, "key": liveName})
			var m map[string]any
			if err := json.Unmarshal([]byte(text), &m); err != nil {
				t.Fatalf("decode preview: %v\n%s", err, text)
			}
			if m["status"] != "confirmation_required" {
				t.Fatalf("status = %v, want confirmation_required (%s)", m["status"], text)
			}
			msg, _ := m["message"].(string)
			for _, want := range tc.wantSubstr {
				if !strings.Contains(msg, want) {
					t.Errorf("%s preview message %q missing %q", tc.lang, msg, want)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(msg, bad) {
					t.Errorf("%s preview message %q must not contain %q", tc.lang, msg, bad)
				}
			}
		})
	}
}
