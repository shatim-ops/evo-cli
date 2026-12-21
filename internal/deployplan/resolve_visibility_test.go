// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deployplan

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestResolve_ImageVisibilityFailureFailsClosed(t *testing.T) {
	faults := []struct {
		name       string
		err        error
		wantReason string
		wantExit   int
		wantStatus int
	}{
		{
			name:       "timeout",
			err:        clierrors.Wrap(clierrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "Check network", context.DeadlineExceeded),
			wantReason: clierrors.CodeAPIUnreachable,
			wantExit:   clierrors.ExitGeneral,
		},
		{
			name:       "http_403",
			err:        clierrors.Wrap(clierrors.CodeAuthFailed, "access denied (403)", "Grant a role", &provision.StatusError{Status: http.StatusForbidden, Body: "forbidden"}),
			wantReason: clierrors.CodeAuthFailed,
			wantExit:   clierrors.ExitAuth,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "http_429",
			err:        clierrors.Wrap(clierrors.CodeAPIRateLimited, "API rate limit exceeded", "Retry later", &provision.StatusError{Status: http.StatusTooManyRequests}),
			wantReason: clierrors.CodeAPIRateLimited,
			wantExit:   clierrors.ExitAPI,
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "http_503",
			err:        clierrors.Wrap(clierrors.CodeAPIError, "API returned status 503: unavailable", "Check status", &provision.StatusError{Status: http.StatusServiceUnavailable, Body: "unavailable"}),
			wantReason: clierrors.CodeAPIError,
			wantExit:   clierrors.ExitAPI,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "canceled",
			err:        clierrors.Wrap(clierrors.CodeAPIUnreachable, "request cancelled", "", context.Canceled),
			wantReason: clierrors.ReasonInterrupted,
			wantExit:   clierrors.ExitInterrupted,
		},
	}

	for _, tc := range faults {
		for _, ref := range []string{"Ubuntu-24.04", pvUbuntu} {
			t.Run(tc.name+"/"+ref, func(t *testing.T) {
				cloud := newProjectViewCloud()
				cloud.viewErr = tc.err
				plan, err := Resolve(context.Background(), cloud, "proj-1", Params{Image: ref})
				if plan != nil || err == nil {
					t.Fatalf("expected fail-closed refusal, got plan=%v err=%v", plan != nil, err)
				}
				if !errors.Is(err, tc.err) {
					t.Errorf("lost original error in chain: %v", err)
				}
				if got := clierrors.Reason(err); got != tc.wantReason {
					t.Errorf("reason=%q, want %q (%v)", got, tc.wantReason, err)
				}
				if got := clierrors.ExitCode(err); got != tc.wantExit {
					t.Errorf("exit=%d, want %d (%v)", got, tc.wantExit, err)
				}
				if tc.wantStatus != 0 && provision.HTTPStatus(err) != tc.wantStatus {
					t.Errorf("HTTPStatus=%d, want %d (%v)", provision.HTTPStatus(err), tc.wantStatus, err)
				}
				low := strings.ToLower(err.Error())
				if strings.Contains(low, "not found") || strings.Contains(low, "не найден") {
					t.Errorf("wrapper must not contain not-found wording: %q", err.Error())
				}
			})
		}
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type adapterImageCloud struct {
	*projectViewCloud
	adapter *provision.CloudRuAdapter
}

func (c *adapterImageCloud) ListImages(ctx context.Context, filter ...provision.ImageFilter) ([]*provision.Image, error) {
	return c.adapter.ListImages(ctx, filter...)
}

func (c *adapterImageCloud) ListImagesInProject(ctx context.Context, projectID string) ([]*provision.Image, error) {
	return c.adapter.ListImagesInProject(ctx, projectID)
}

func TestResolve_IncompleteSharedCatalogFailsClosedWithoutSubstitution(t *testing.T) {
	const (
		projID   = "00000000-0000-4000-8000-0000000000f1"
		sharedID = "00000000-0000-4000-8000-000000000101"
		ownID    = "00000000-0000-4000-8000-000000000105"
	)

	makeCloud := func(sharedBody, ownBody string) *adapterImageCloud {
		base := newProjectViewCloud()
		client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			body := sharedBody
			if r.URL.Query().Get("project_id") != "" {
				body = ownBody
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    r,
			}, nil
		})}
		adapter := provision.NewCloudRuAdapter(client, "https://compute.invalid")
		adapter.SetToken("fixture-iam-token-image-visibility")
		return &adapterImageCloud{projectViewCloud: base, adapter: adapter}
	}

	// Complete shared and project catalogues select the shared UUID.
	completeShared := `{"items":[{"id":"` + sharedID + `","name":"stable","type":"public"}],"total":1}`
	completeOwn := `{"items":[{"id":"` + ownID + `","name":"stable","type":"private"}],"total":1}`
	completeView := `{"items":[{"id":"` + sharedID + `","name":"stable","type":"public"},{"id":"` + ownID + `","name":"stable","type":"private"}],"total":2}`
	if img, err := selectImage(context.Background(), makeCloud(completeShared, completeView), projID, "stable"); err != nil || img.ID != sharedID {
		t.Fatalf("complete catalogues: got (%q, %v), want %q", img.ID, err, sharedID)
	}

	// Incomplete shared responses must fail closed with API_ERROR/5 before falling back to ownID or NOT_FOUND.
	for _, tc := range []struct {
		name       string
		sharedBody string
		ownBody    string
	}{
		{"null_total_with_own_collision", `{"items":[],"total":null}`, completeOwn},
		{"missing_total_with_own_collision", `{"items":[]}`, completeOwn},
		{"missing_total_with_empty_own", `{"items":[]}`, `{"items":[],"total":0}`},
		{"row_without_id_with_own_collision", `{"items":[{"name":"stable"}],"total":1}`, completeOwn},
	} {
		t.Run(tc.name, func(t *testing.T) {
			img, err := selectImage(context.Background(), makeCloud(tc.sharedBody, tc.ownBody), projID, "stable")
			if err == nil || img.ID != "" {
				t.Fatalf("expected API_ERROR refusal without substitution, got img=%+v err=%v", img, err)
			}
			if clierrors.Reason(err) != clierrors.CodeAPIError || clierrors.ExitCode(err) != clierrors.ExitAPI {
				t.Fatalf("reason=%q exit=%d (%v), want API_ERROR/5", clierrors.Reason(err), clierrors.ExitCode(err), err)
			}
		})
	}
}
