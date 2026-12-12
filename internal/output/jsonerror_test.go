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
		name        string
		details     map[string]any
		wantTop     []string
		wantDetails []string
	}{
		{
			name:    "[]any with error and hint maps to top-level message and hint",
			details: map[string]any{"_untrusted": []any{"error", "hint"}},
			wantTop: []string{"message", "hint"},
		},
		{
			name:    "[]string with error maps to top-level message",
			details: map[string]any{"_untrusted": []string{"error"}},
			wantTop: []string{"message"},
		},
		{
			name:    "already containing message does not duplicate",
			details: map[string]any{"_untrusted": []string{"error", "message", "hint"}},
			wantTop: []string{"message", "hint"},
		},
		{
			name:        "without error leaves detail _untrusted unchanged",
			details:     map[string]any{"log": "line", "output": "text", "_untrusted": []any{"log", "output"}},
			wantDetails: []string{"log", "output"},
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
					Message   string   `json:"message"`
					Hint      string   `json:"hint"`
					Untrusted []string `json:"_untrusted"`
					Details   struct {
						Untrusted []string `json:"_untrusted"`
					} `json:"details"`
				} `json:"error"`
			}
			if err := json.Unmarshal(stderr.Bytes(), &got); err != nil {
				t.Fatalf("decode: %v (%s)", err, stderr.String())
			}
			if len(got.Error.Untrusted) != len(tc.wantTop) {
				t.Fatalf("error._untrusted = %v, want %v (%s)", got.Error.Untrusted, tc.wantTop, stderr.String())
			}
			for i := range tc.wantTop {
				if got.Error.Untrusted[i] != tc.wantTop[i] {
					t.Errorf("error._untrusted[%d] = %q, want %q (%v)", i, got.Error.Untrusted[i], tc.wantTop[i], got.Error.Untrusted)
				}
			}
			if len(got.Error.Details.Untrusted) != len(tc.wantDetails) {
				t.Fatalf("details._untrusted = %v, want %v (%s)", got.Error.Details.Untrusted, tc.wantDetails, stderr.String())
			}
			for i := range tc.wantDetails {
				if got.Error.Details.Untrusted[i] != tc.wantDetails[i] {
					t.Errorf("details._untrusted[%d] = %q, want %q (%v)", i, got.Error.Details.Untrusted[i], tc.wantDetails[i], got.Error.Details.Untrusted)
				}
			}
		})
	}
}

func TestJSONError_SplitsUntrustedAcrossErrorAndDetails(t *testing.T) {
	t.Run("message_hint_and_detail_field", func(t *testing.T) {
		var stderr bytes.Buffer
		p := NewWithWriters(&bytes.Buffer{}, &stderr, ModeJSON, false)
		orig := map[string]any{
			"existing_id": "18181818-1818-4181-8181-181818181818",
			"_untrusted":  []any{"error", "hint", "existing_id", "nonexistent_key"},
		}
		if err := p.JSONError(1, "USAGE", `a disk named "qa-disk-dup" already exists`, "Use the existing one.", orig); err != nil {
			t.Fatal(err)
		}
		want := `{"error":{"code":1,"reason":"USAGE","message":"a disk named \"qa-disk-dup\" already exists","hint":"Use the existing one.","details":{"_untrusted":["existing_id"],"existing_id":"18181818-1818-4181-8181-181818181818"},"_untrusted":["message","hint"]}}` + "\n"
		if stderr.String() != want {
			t.Errorf("got  %s\nwant %s", stderr.String(), want)
		}
		// Input map must not be mutated.
		if got, _ := orig["_untrusted"].([]any); len(got) != 4 {
			t.Errorf("input details map was mutated: %v", orig)
		}
	})

	t.Run("only_error_omits_empty_details", func(t *testing.T) {
		var stderr bytes.Buffer
		p := NewWithWriters(&bytes.Buffer{}, &stderr, ModeJSON, false)
		if err := p.JSONError(5, "API_ERROR", "HTTP 500", "", map[string]any{"_untrusted": []string{"error", "hint"}}); err != nil {
			t.Fatal(err)
		}
		want := `{"error":{"code":5,"reason":"API_ERROR","message":"HTTP 500","_untrusted":["message"]}}` + "\n"
		if stderr.String() != want {
			t.Errorf("got  %s\nwant %s", stderr.String(), want)
		}
	})

	t.Run("trusted_details_without_nested_untrusted", func(t *testing.T) {
		var stderr bytes.Buffer
		p := NewWithWriters(&bytes.Buffer{}, &stderr, ModeJSON, false)
		if err := p.JSONError(2, "AUTH_FAILED", "403 forbidden", "", map[string]any{
			"access_denied": true,
			"http_status":   403,
			"_untrusted":    []string{"error"},
		}); err != nil {
			t.Fatal(err)
		}
		want := `{"error":{"code":2,"reason":"AUTH_FAILED","message":"403 forbidden","details":{"access_denied":true,"http_status":403},"_untrusted":["message"]}}` + "\n"
		if stderr.String() != want {
			t.Errorf("got  %s\nwant %s", stderr.String(), want)
		}
	})
}
