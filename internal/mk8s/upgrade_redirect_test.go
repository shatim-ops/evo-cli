// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestUpgradePOST_DoesNotFollow307Or308Redirects(t *testing.T) {
	for _, status := range []int{http.StatusTemporaryRedirect, http.StatusPermanentRedirect} {
		for _, target := range []string{"cluster", "nodepool"} {
			t.Run(target+"_"+http.StatusText(status), func(t *testing.T) {
				var posts atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPost {
						posts.Add(1)
					}
					if r.URL.Path == "/redirected-target" {
						t.Errorf("followed HTTP %d redirect with %s", status, r.Method)
						return
					}
					w.Header().Set("Location", "/redirected-target")
					w.WriteHeader(status)
					_, _ = w.Write([]byte(`{"message":"redirected"}`))
				}))
				defer srv.Close()

				cli := New("fixture-iam-token-upgrade-redirect", "proj-1", srv.URL)
				var err error
				if target == "cluster" {
					_, err = cli.UpgradeCluster(context.Background(), "c-1", "v1.32.1")
				} else {
					_, err = cli.UpgradeNodePool(context.Background(), "np-1", "v1.32.1")
				}
				if err == nil {
					t.Fatalf("expected error on HTTP %d, got nil", status)
				}
				if got := posts.Load(); got != 1 {
					t.Fatalf("POST count = %d, want exactly 1 (must not follow HTTP %d redirect)", got, status)
				}
				var unknown *clierrors.UnknownResponseError
				if !errors.As(err, &unknown) || unknown.Status != status {
					t.Fatalf("expected UnknownResponseError with status %d, got %v", status, err)
				}
				if reason := clierrors.Reason(err); reason != clierrors.CodeAPIError || !intent.OutcomeUnknown(reason, unknown.Status) {
					t.Fatalf("expected unknown outcome for HTTP %d, got %s", status, reason)
				}
			})
		}
	}
}
