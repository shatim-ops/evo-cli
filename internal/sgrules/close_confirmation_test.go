// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package sgrules

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// Compute accepted the one-rule DELETE. Its identity in the full list,
// including while deleting, determines whether the receipt can be removed.
func TestClose_ConfirmExactRuleAfterAcceptedDelete(t *testing.T) {
	old := httpretry.DefaultBackoff
	httpretry.DefaultBackoff = time.Millisecond
	t.Cleanup(func() { httpretry.DefaultBackoff = old })
	for _, tc := range []struct {
		name       string
		status     int
		state      string
		visibleFor int
		failRead   int
		wantReads  int
		wantClosed bool
	}{
		{name: "visible", status: http.StatusAccepted, state: "deleting", visibleFor: 5, wantReads: 5},
		{name: "read_failed", status: http.StatusAccepted, failRead: 1, wantReads: 1},
		{name: "removed", status: http.StatusAccepted, wantReads: 1, wantClosed: true},
		{name: "delayed", status: http.StatusNoContent, state: "deleting", visibleFor: 2, wantReads: 3, wantClosed: true},
		{name: "stale", status: http.StatusNoContent, state: "created", visibleFor: 1, wantReads: 2, wantClosed: true},
		{name: "not_found", status: http.StatusNotFound, state: "deleting", visibleFor: 1, wantReads: 2, wantClosed: true},
		{name: "later_read_failed", status: http.StatusNoContent, state: "created", visibleFor: 1, failRead: 2, wantReads: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const path = "/api/v1/security-groups/group/rules"
			deletes, reads := 0, 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == "DELETE" && r.URL.Path == path+"/owned":
					deletes++
					w.WriteHeader(tc.status)
					if tc.status == http.StatusNotFound {
						_, _ = w.Write([]byte(`[{"message":"not found"}]`))
					}
				case r.Method == "GET" && r.URL.Path == path:
					reads++
					if reads == tc.failRead {
						w.WriteHeader(http.StatusForbidden)
						return
					}
					items := []map[string]string{{"id": "other", "port_range": "80:80"}}
					if reads <= tc.visibleFor {
						items = append(items, map[string]string{"id": "owned", "state": tc.state})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"items": items, "total": len(items)})
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					w.WriteHeader(405)
				}
			}))
			defer srv.Close()
			cloud := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			cloud.Backoff = time.Millisecond
			sf := &state.File{Deployments: []state.DeploymentRecord{{ID: "vm", OpenedRules: []state.SGRule{{ID: "owned", SecurityGroupID: "group", Port: "80/tcp"}}}}}
			got := Close(t.Context(), cloud, sf, "vm", "", nil)
			Retire(sf, "vm")
			if reads != tc.wantReads || deletes != 1 {
				t.Fatalf("reads=%d DELETE=%d, want %d reads and one DELETE", reads, deletes, tc.wantReads)
			}
			if tc.wantClosed {
				if len(got.Closed) != 1 || len(got.Failed) != 0 || sf.FindDeployment("vm") != nil {
					t.Fatalf("confirmed removal: closed=%v failed=%v reads=%d DELETE=%d", got.Closed, got.Failed, reads, deletes)
				}
				return
			}
			rec := sf.FindDeployment("vm")
			if len(got.Closed) != 0 || len(got.Failed) != 1 || rec == nil || len(rec.OpenedRules) != 1 || rec.OpenedRules[0].ID != "owned" || rec.OpenedRules[0].DeleteError == "" {
				t.Fatalf("unconfirmed after %d: closed=%v failed=%v receipt=%+v reads=%d", tc.status, got.Closed, got.Failed, rec, reads)
			}
			if tc.failRead == 0 && rec.OpenedRules[0].DeleteError != "API_ERROR: The rule is still present after the delete request." {
				t.Fatalf("unexpected failure: %s", rec.OpenedRules[0].DeleteError)
			}
			got = Close(t.Context(), cloud, sf, "vm", "", nil)
			Retire(sf, "vm")
			if len(got.Closed) != 1 || len(got.Failed) != 0 || sf.FindDeployment("vm") != nil || deletes != 1 {
				t.Fatalf("retry after disappearance: closed=%v failed=%v DELETE=%d", got.Closed, got.Failed, deletes)
			}
		})
	}
}

func TestDeleteOwnedRule_CancelDuringConfirmation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		cloud := newFake()
		cloud.deleteErr["owned"] = clerrors.New(clerrors.CodeNotFound, "gone", "")
		cloud.rules["group"] = []provision.SGRule{{ID: "owned", State: "deleting"}}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		pause := httpretry.DefaultBackoff / 2
		start := time.Now()
		time.AfterFunc(pause, cancel)
		err := deleteOwnedRule(ctx, cloud, state.SGRule{ID: "owned", SecurityGroupID: "group"}, "")
		if !errors.Is(err, context.Canceled) || !time.Now().Equal(start.Add(pause)) {
			t.Fatalf("expected to stop at cancellation during the first wait, got %v at %v", err, time.Now())
		}
	})
}
