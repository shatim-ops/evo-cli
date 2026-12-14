// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

// Every confirmation_required answer tells the agent that the approval is
// the user's; nothing else in the answer changes, numbers included.
func TestWithApprovalNote(t *testing.T) {
	in := `{"status":"confirmation_required","message":"call again with confirmed=true","will_create":{"disk_gb":12345678901234567}}`
	var got map[string]json.RawMessage
	if err := json.Unmarshal([]byte(withApprovalNoteFor("", nil, in)), &got); err != nil {
		t.Fatal(err)
	}
	if string(got["approval"]) != mustJSON(t, approvalNote) {
		t.Errorf("approval = %s", got["approval"])
	}
	var wc bytes.Buffer
	if err := json.Compact(&wc, got["will_create"]); err != nil || wc.String() != `{"disk_gb":12345678901234567}` {
		t.Errorf("will_create changed: %s", got["will_create"])
	}

	for _, keep := range []string{
		`{"status":"ok","note":"confirmation_required is not this"}`,
		`not json "confirmation_required"`,
		`{"status":"confirmation_required","approval":"own"}`,
	} {
		if out := withApprovalNoteFor("", nil, keep); out != keep {
			t.Errorf("withApprovalNoteFor(%s) = %s, want it unchanged", keep, out)
		}
	}
}

func TestWithApprovalNoteForDeployPreviewToken(t *testing.T) {
	withToken := `{"status":"confirmation_required","preview_token":"tok-123","will_deploy":{"project_id":"p"}}`
	var got map[string]any
	if err := json.Unmarshal([]byte(withApprovalNoteFor("deploy", nil, withToken)), &got); err != nil {
		t.Fatal(err)
	}
	approval, _ := got["approval"].(string)
	if approval != approvalNoteDeployPreview {
		t.Fatalf("deploy preview approval = %q, want %q", approval, approvalNoteDeployPreview)
	}
	if !strings.Contains(approval, "confirmed=true") || !strings.Contains(approval, "preview_token") {
		t.Errorf("deploy preview approval %q must mention both confirmed=true and preview_token", approval)
	}

	withoutToken := `{"status":"confirmation_required","will_deploy":{"project_id":"p"}}`
	var gotNoTok map[string]any
	if err := json.Unmarshal([]byte(withApprovalNoteFor("deploy", nil, withoutToken)), &gotNoTok); err != nil {
		t.Fatal(err)
	}
	if gotNoTok["approval"] != approvalNote {
		t.Errorf("deploy without preview_token approval = %q, want standard approvalNote", gotNoTok["approval"])
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
