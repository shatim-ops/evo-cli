// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package output

import (
	"bytes"
	"encoding/json"
	"testing"
)

func TestJSONError_GoesToErrWriter(t *testing.T) {
	var stdout, stderr bytes.Buffer
	p := NewWithWriters(&stdout, &stderr, ModeJSON, false)

	if err := p.JSONError(2, "AUTH_REQUIRED", "credentials not set", "set CLOUDRU_KEY_ID", nil); err != nil {
		t.Fatal(err)
	}
	if stdout.Len() != 0 {
		t.Errorf("stdout must stay empty, got %q", stdout.String())
	}
	want := `{"error":{"code":2,"reason":"AUTH_REQUIRED","message":"credentials not set","hint":"set CLOUDRU_KEY_ID"}}` + "\n"
	if stderr.String() != want {
		t.Errorf("got %q, want %q", stderr.String(), want)
	}
}

// An error without a hint has no "hint" key, not "hint":"" (QA r4 Q10).
func TestJSONError_NoHintOmitted(t *testing.T) {
	var stderr bytes.Buffer
	p := NewWithWriters(&bytes.Buffer{}, &stderr, ModeJSON, false)

	if err := p.JSONError(4, "NOT_FOUND", "dns_zones: not found", "", nil); err != nil {
		t.Fatal(err)
	}
	want := `{"error":{"code":4,"reason":"NOT_FOUND","message":"dns_zones: not found"}}` + "\n"
	if stderr.String() != want {
		t.Errorf("got %q, want %q", stderr.String(), want)
	}
}

func TestJSONError_UntrustedMapsErrorToMessage(t *testing.T) {
	for _, tc := range []struct {
		name     string
		details  map[string]any
		wantList []string
	}{
		{
			name:     "[]any with error and hint adds message",
			details:  map[string]any{"_untrusted": []any{"error", "hint"}},
			wantList: []string{"error", "message", "hint"},
		},
		{
			name:     "[]string with error adds message",
			details:  map[string]any{"_untrusted": []string{"error"}},
			wantList: []string{"error", "message"},
		},
		{
			name:     "already containing message does not duplicate",
			details:  map[string]any{"_untrusted": []string{"error", "message", "hint"}},
			wantList: []string{"error", "message", "hint"},
		},
		{
			name:     "without error leaves _untrusted unchanged",
			details:  map[string]any{"_untrusted": []any{"log", "output"}},
			wantList: []string{"log", "output"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var stderr bytes.Buffer
			p := NewWithWriters(&bytes.Buffer{}, &stderr, ModeJSON, false)
			if err := p.JSONError(5, "API_ERROR", "cloud text", "cloud hint", tc.details); err != nil {
				t.Fatal(err)
			}
			var got struct {
				Error struct {
					Message string `json:"message"`
					Hint    string `json:"hint"`
					Details struct {
						Untrusted []string `json:"_untrusted"`
					} `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stderr.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v (%s)", err, stderr.String())
			}
			if len(got.Error.Details.Untrusted) != len(tc.wantList) {
				t.Fatalf("_untrusted = %v, want %v", got.Error.Details.Untrusted, tc.wantList)
			}
			for i := range tc.wantList {
				if got.Error.Details.Untrusted[i] != tc.wantList[i] {
					t.Errorf("_untrusted[%d] = %q, want %q (%v)", i, got.Error.Details.Untrusted[i], tc.wantList[i], got.Error.Details.Untrusted)
				}
			}
		})
	}
}
