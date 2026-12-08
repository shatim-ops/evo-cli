// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"context"
	stderrors "errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type catalogFaultCase struct {
	name       string
	err        error
	wantReason string
	wantExit   int
	wantStatus int
}

func catalogFaultCases() []catalogFaultCase {
	return []catalogFaultCase{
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
}

func assertPreservedCatalogError(t *testing.T, err error, tc catalogFaultCase) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error, got nil", tc.name)
	}
	if !stderrors.Is(err, tc.err) {
		t.Errorf("%s: error chain lost original cause: %v", tc.name, err)
	}
	if got := clierrors.Reason(err); got != tc.wantReason {
		t.Errorf("%s: reason=%q, want %q (%v)", tc.name, got, tc.wantReason, err)
	}
	if got := clierrors.ExitCode(err); got != tc.wantExit {
		t.Errorf("%s: exit=%d, want %d (%v)", tc.name, got, tc.wantExit, err)
	}
	if tc.wantStatus != 0 {
		if got := provision.HTTPStatus(err); got != tc.wantStatus {
			t.Errorf("%s: HTTPStatus=%d, want %d (%v)", tc.name, got, tc.wantStatus, err)
		}
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "not found") || strings.Contains(low, "не найден") {
		t.Errorf("%s: wrapper must not contain not-found wording: %q", tc.name, err.Error())
	}
}

func TestResolve_ProjectOwnImagesFailurePropagatesWithoutFalseNotFound(t *testing.T) {
	for _, lang := range []string{i18n.EN, i18n.RU} {
		t.Run(lang, func(t *testing.T) {
			was := i18n.Lang()
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang(was) })

			for _, tc := range catalogFaultCases() {
				t.Run(tc.name, func(t *testing.T) {
					cloud := testCatalog()
					cloud.ownErr = tc.err
					cat := Catalog{Cloud: cloud, ProjectID: "00000000-0000-4000-8000-0000000000f1"}

					// Missing from shared catalogue: must propagate ownErr, never NOT_FOUND.
					if got, err := cat.Resolve(context.Background(), "my-private-missing"); got != nil {
						t.Fatalf("expected nil image, got %+v", got)
					} else {
						assertPreservedCatalogError(t, err, tc)
					}
					if got, err := cat.Get(context.Background(), "my-private-missing"); got != nil {
						t.Fatalf("Get: expected nil image, got %+v", got)
					} else {
						assertPreservedCatalogError(t, err, tc)
					}
					if got, err := cat.Inspect(context.Background(), "my-private-missing"); got != nil {
						t.Fatalf("Inspect: expected nil result, got %+v", got)
					} else {
						assertPreservedCatalogError(t, err, tc)
					}

					// Substring match in shared catalogue while project images are unreadable:
					// must not silently pick a shared image.
					if got, err := cat.Resolve(context.Background(), "alse-base"); got != nil {
						t.Fatalf("substring with ownErr must not substitute shared image, got %+v", got)
					} else {
						assertPreservedCatalogError(t, err, tc)
					}

					// Overview Search still shows available shared images with a warning.
					res, err := cat.Search(context.Background(), "astra", Filter{})
					if err != nil || res.Warning == "" || len(res.Images) != 3 {
						t.Errorf("overview Search must stay best-effort: err=%v res=%+v", err, res)
					}
				})
			}
		})
	}
}

func TestVisibilityThreeStates_MissingMarkResolveGetInspect(t *testing.T) {
	const (
		projID   = "00000000-0000-4000-8000-0000000000f1"
		ubuntuID = "00000000-0000-0000-0000-000000000004"
		astraID  = "00000000-0000-0000-0000-000000000001"
	)

	// State (a): project view read and image is visible.
	t.Run("visible", func(t *testing.T) {
		cat := Catalog{Cloud: notInProject(), ProjectID: projID}
		missing, err := cat.MissingFromProject(context.Background(), ubuntuID, "Ubuntu-24.04")
		if err != nil || missing {
			t.Fatalf("MissingFromProject = (%v, %v), want (false, nil)", missing, err)
		}
		insp, err := cat.Inspect(context.Background(), "Ubuntu-24.04")
		if err != nil || insp.Image == nil || insp.Image.NotInProject || insp.VisibilityErr != nil {
			t.Fatalf("Inspect visible = (%+v, %v)", insp, err)
		}
	})

	// State (b): project view read and image is absent (NotInProject).
	t.Run("not_in_project", func(t *testing.T) {
		cat := Catalog{Cloud: notInProject(), ProjectID: projID}
		missing, err := cat.MissingFromProject(context.Background(), astraID, "AstraLinuxSmolensk1.8.3KES")
		if err != nil || !missing {
			t.Fatalf("MissingFromProject = (%v, %v), want (true, nil)", missing, err)
		}
		d := &provision.ImageDetail{ID: astraID, Name: "AstraLinuxSmolensk1.8.3KES", Type: provision.ImageTypeMarketplace}
		if err := cat.MarkInProject(context.Background(), d); err != nil || !d.NotInProject {
			t.Fatalf("MarkInProject = %v, NotInProject=%v", err, d.NotInProject)
		}
		insp, err := cat.Inspect(context.Background(), astraID)
		if err != nil || insp.Image == nil || !insp.Image.NotInProject || insp.VisibilityErr != nil {
			t.Fatalf("Inspect not_in_project = (%+v, %v)", insp, err)
		}
	})

	// State (c): project view read failed.
	for _, tc := range catalogFaultCases() {
		t.Run("project_view_fails/"+tc.name, func(t *testing.T) {
			cloud := notInProject()
			cloud.projErr = tc.err
			cat := Catalog{Cloud: cloud, ProjectID: projID}

			// MissingFromProject fails closed with wrapped error.
			if missing, err := cat.MissingFromProject(context.Background(), ubuntuID, "Ubuntu-24.04"); missing {
				t.Errorf("MissingFromProject returned missing=true on error")
			} else {
				assertPreservedCatalogError(t, err, tc)
			}

			// MarkInProject fails closed without marking NotInProject.
			d := &provision.ImageDetail{ID: ubuntuID, Name: "Ubuntu-24.04", Type: provision.ImageTypePublic}
			assertPreservedCatalogError(t, cat.MarkInProject(context.Background(), d), tc)
			if d.NotInProject {
				t.Errorf("MarkInProject must not set NotInProject on read error")
			}

			// Resolve and Get fail closed by both name and UUID.
			for _, ref := range []string{"Ubuntu-24.04", ubuntuID} {
				if img, err := cat.Resolve(context.Background(), ref); img != nil {
					t.Errorf("Resolve(%q) returned image on error: %+v", ref, img)
				} else {
					assertPreservedCatalogError(t, err, tc)
				}
				if det, err := cat.Get(context.Background(), ref); det != nil {
					t.Errorf("Get(%q) returned detail on error: %+v", ref, det)
				} else {
					assertPreservedCatalogError(t, err, tc)
				}
			}

			// Read-only Inspect returns card with VisibilityErr (except context.Canceled, which fails as INTERRUPTED).
			for _, ref := range []string{"Ubuntu-24.04", ubuntuID} {
				insp, err := cat.Inspect(context.Background(), ref)
				if tc.name == "canceled" {
					if insp != nil {
						t.Errorf("Inspect(%q) canceled returned result %+v", ref, insp)
					}
					assertPreservedCatalogError(t, err, tc)
					continue
				}
				if err != nil || insp == nil || insp.Image == nil {
					t.Fatalf("Inspect(%q) unexpected error: %v %+v", ref, err, insp)
				}
				if insp.Image.NotInProject {
					t.Errorf("Inspect(%q) must not mark NotInProject on failed check", ref)
				}
				assertPreservedCatalogError(t, insp.VisibilityErr, tc)
			}
		})
	}

	// Private image belonging to another project is marked NotInProject.
	t.Run("foreign_private_owner", func(t *testing.T) {
		cat := Catalog{Cloud: testCatalog(), ProjectID: projID}
		d := &provision.ImageDetail{
			ID:        "00000000-0000-4000-8000-0000000000ee",
			Name:      "foreign-private",
			Type:      provision.ImageTypePrivate,
			ProjectID: "00000000-0000-4000-8000-0000000000ff",
		}
		if err := cat.MarkInProject(context.Background(), d); err != nil || !d.NotInProject {
			t.Fatalf("MarkInProject foreign private: err=%v NotInProject=%v", err, d.NotInProject)
		}
	})
}

func TestResolve_ExactNameAndDisplayNameFailClosedOnOwnImagesFault(t *testing.T) {
	const (
		projID      = "00000000-0000-4000-8000-0000000000f1"
		sharedUUID  = "00000000-0000-4000-8000-000000000101"
		projectUUID = "00000000-0000-4000-8000-000000000102"
	)

	// Transition healthy -> 503 with two distinct UUIDs: a project image with
	// exact Name="stable" must never be silently replaced by a shared image
	// with DisplayName="stable" when ListImagesInProject fails.
	t.Run("project_name_vs_shared_display_name_transition", func(t *testing.T) {
		cloud := &fakeCloud{
			shared: []*provision.Image{
				{ID: sharedUUID, Name: "ubuntu-vendor", DisplayName: "stable", Type: provision.ImageTypePublic, AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}}},
			},
			own: []*provision.Image{
				{ID: projectUUID, Name: "stable", DisplayName: "My Stable", Type: provision.ImageTypePrivate, ProjectID: projID},
			},
		}
		cat := Catalog{Cloud: cloud, ProjectID: projID}

		got, err := cat.Resolve(context.Background(), "stable")
		if err != nil || got == nil || got.ID != projectUUID {
			t.Fatalf("healthy Resolve(stable) = (%+v, %v), want %s", got, err, projectUUID)
		}

		for _, tc := range catalogFaultCases() {
			t.Run(tc.name, func(t *testing.T) {
				cloud.ownErr = tc.err
				if img, err := cat.Resolve(context.Background(), "stable"); img != nil {
					t.Fatalf("Resolve(stable) substituted %s on %s", img.ID, tc.name)
				} else {
					assertPreservedCatalogError(t, err, tc)
				}
				if det, err := cat.Get(context.Background(), "stable"); det != nil {
					t.Fatalf("Get(stable) substituted %s on %s", det.ID, tc.name)
				} else {
					assertPreservedCatalogError(t, err, tc)
				}
				if insp, err := cat.Inspect(context.Background(), "stable"); insp != nil {
					t.Fatalf("Inspect(stable) substituted %+v on %s", insp, tc.name)
				} else {
					assertPreservedCatalogError(t, err, tc)
				}
			})
		}
	})

	// Exact shared Name and exact shared DisplayName must also fail closed when
	// ListImagesInProject is unreadable (cannot prove no private collision / USAGE).
	t.Run("exact_shared_name_and_display_name_collision", func(t *testing.T) {
		cloud := &fakeCloud{
			shared: []*provision.Image{
				{ID: sharedUUID, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04 LTS", Type: provision.ImageTypePublic, AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}}},
			},
			own: []*provision.Image{
				{ID: projectUUID, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04 LTS", Type: provision.ImageTypePrivate, ProjectID: projID},
			},
		}
		cat := Catalog{Cloud: cloud, ProjectID: projID}

		for _, ref := range []string{"Ubuntu-24.04", "Ubuntu 24.04 LTS"} {
			if _, err := cat.Resolve(context.Background(), ref); clierrors.Reason(err) != clierrors.CodeUsage {
				t.Fatalf("healthy Resolve(%q): want USAGE ambiguity, got %v", ref, err)
			}
		}

		for _, tc := range catalogFaultCases() {
			t.Run(tc.name, func(t *testing.T) {
				cloud.ownErr = tc.err
				for _, ref := range []string{"Ubuntu-24.04", "Ubuntu 24.04 LTS"} {
					if img, err := cat.Resolve(context.Background(), ref); img != nil {
						t.Fatalf("Resolve(%q) returned %s on %s", ref, img.ID, tc.name)
					} else {
						assertPreservedCatalogError(t, err, tc)
					}
					if det, err := cat.Get(context.Background(), ref); det != nil {
						t.Fatalf("Get(%q) returned %s on %s", ref, det.ID, tc.name)
					} else {
						assertPreservedCatalogError(t, err, tc)
					}
					if insp, err := cat.Inspect(context.Background(), ref); insp != nil {
						t.Fatalf("Inspect(%q) returned %+v on %s", ref, insp, tc.name)
					} else {
						assertPreservedCatalogError(t, err, tc)
					}
				}
			})
		}
	})
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func newAdapterCatalog(t *testing.T, projectID string, fn func(*http.Request) (int, string)) Catalog {
	t.Helper()
	rt := httpretry.UserAgent(roundTripFunc(func(r *http.Request) (*http.Response, error) {
		status, body := fn(r)
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	}))
	a := provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "https://fixture.invalid")
	a.SetToken("fixture")
	a.Backoff = time.Millisecond
	return Catalog{Cloud: a, ProjectID: projectID}
}

func TestResolve_IncompleteProjectPageAndMasked404Parity(t *testing.T) {
	const projID = "00000000-0000-4000-8000-0000000000f1"

	// Incomplete pages (missing total, null total) must return API_ERROR/5,
	// whereas a complete empty page (total:0) returns NOT_FOUND/4.
	for _, tc := range []struct {
		name       string
		ownBody    string
		wantReason string
		wantExit   int
	}{
		{"missing_total", `{"items":[]}`, clierrors.CodeAPIError, clierrors.ExitAPI},
		{"null_total", `{"items":[],"total":null}`, clierrors.CodeAPIError, clierrors.ExitAPI},
		{"complete_zero_total", `{"items":[],"total":0}`, clierrors.CodeNotFound, clierrors.ExitNotFound},
	} {
		t.Run("completeness/"+tc.name, func(t *testing.T) {
			cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
				q := r.URL.Query()
				if q.Get("project_id") == projID && q.Get("name") == "" && q.Get("display_name") == "" {
					return http.StatusOK, tc.ownBody
				}
				return http.StatusOK, `{"items":[],"total":0}`
			})
			img, err := cat.Resolve(context.Background(), "target")
			if img != nil {
				t.Fatalf("expected nil image, got %+v", img)
			}
			if clierrors.Reason(err) != tc.wantReason || clierrors.ExitCode(err) != tc.wantExit {
				t.Fatalf("Resolve(target): reason=%q exit=%d (%v), want %q/%d",
					clierrors.Reason(err), clierrors.ExitCode(err), err, tc.wantReason, tc.wantExit)
			}
		})
	}

	// First-page service 404 on ListImagesInProject must produce the exact same
	// public NOT_FOUND answer as a complete empty or non-matching project list
	// (no URL, no project_id, no service message).
	t.Run("masked_first_page_404_equals_empty_and_complete", func(t *testing.T) {
		runOwn := func(pages []struct {
			status int
			body   string
		}) error {
			pageIdx := 0
			cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
				q := r.URL.Query()
				if q.Get("project_id") == projID && q.Get("name") == "" && q.Get("display_name") == "" {
					p := pages[pageIdx]
					pageIdx++
					return p.status, p.body
				}
				return http.StatusOK, `{"items":[],"total":0}`
			})
			_, err := cat.Resolve(context.Background(), "target")
			return err
		}

		errHidden := runOwn([]struct {
			status int
			body   string
		}{{http.StatusNotFound, `{"message":"private-service-message"}`}})
		errEmpty := runOwn([]struct {
			status int
			body   string
		}{{http.StatusOK, `{"items":[],"total":0}`}})
		errComplete := runOwn([]struct {
			status int
			body   string
		}{
			{http.StatusOK, `{"items":[{"id":"00000000-0000-4000-8000-000000000011","name":"other-1"}],"total":2}`},
			{http.StatusOK, `{"items":[{"id":"00000000-0000-4000-8000-000000000012","name":"other-2"}],"total":2}`},
		})

		for name, err := range map[string]error{"hidden": errHidden, "empty": errEmpty, "complete": errComplete} {
			if clierrors.Reason(err) != clierrors.CodeNotFound || clierrors.ExitCode(err) != clierrors.ExitNotFound {
				t.Fatalf("%s: reason=%q exit=%d (%v)", name, clierrors.Reason(err), clierrors.ExitCode(err), err)
			}
		}
		if errHidden.Error() != errEmpty.Error() || errHidden.Error() != errComplete.Error() {
			t.Errorf("masked 404 differs from empty/complete:\n hidden=%q\n  empty=%q\n   comp=%q", errHidden, errEmpty, errComplete)
		}
		var ceH, ceE *clierrors.CLIError
		if !stderrors.As(errHidden, &ceH) || !stderrors.As(errEmpty, &ceE) || ceH.Hint != ceE.Hint || ceH.Message != ceE.Message {
			t.Errorf("CLIError fields differ: hidden=%+v empty=%+v", ceH, ceE)
		}
		for _, leak := range []string{projID, "/api/v1/images", "private-service-message", "404"} {
			if strings.Contains(errHidden.Error(), leak) {
				t.Errorf("masked 404 leaked %q: %s", leak, errHidden.Error())
			}
		}
	})

	// Promised page 2 returning service 404 -> API_ERROR/5; gateway 404 on page 1 or 2 -> API_ERROR/5 + RouteNotFound.
	for _, tc := range []struct {
		name  string
		pages []struct {
			status int
			body   string
		}
		gateway bool
	}{
		{
			name: "service_404_page_2",
			pages: []struct {
				status int
				body   string
			}{
				{http.StatusOK, `{"items":[{"id":"00000000-0000-4000-8000-000000000011","name":"other-1"}],"total":2}`},
				{http.StatusNotFound, `{"message":"private-service-message"}`},
			},
		},
		{
			name: "gateway_404_page_1",
			pages: []struct {
				status int
				body   string
			}{{http.StatusNotFound, `{"error_msg":"Not Found"}`}},
			gateway: true,
		},
		{
			name: "gateway_404_page_2",
			pages: []struct {
				status int
				body   string
			}{
				{http.StatusOK, `{"items":[{"id":"00000000-0000-4000-8000-000000000011","name":"other-1"}],"total":2}`},
				{http.StatusNotFound, `{"error_msg":"Not Found"}`},
			},
			gateway: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pageIdx := 0
			cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
				q := r.URL.Query()
				if q.Get("project_id") == projID && q.Get("name") == "" && q.Get("display_name") == "" {
					p := tc.pages[pageIdx]
					pageIdx++
					return p.status, p.body
				}
				return http.StatusOK, `{"items":[],"total":0}`
			})
			_, err := cat.Resolve(context.Background(), "target")
			if clierrors.Reason(err) != clierrors.CodeAPIError || clierrors.ExitCode(err) != clierrors.ExitAPI {
				t.Fatalf("got reason=%q exit=%d (%v), want API_ERROR/5", clierrors.Reason(err), clierrors.ExitCode(err), err)
			}
			if tc.gateway && !httpretry.RouteNotFound(err) {
				t.Errorf("expected RouteNotFound(err)=true for gateway 404: %v", err)
			}
			if !tc.gateway && httpretry.RouteNotFound(err) {
				t.Errorf("unexpected RouteNotFound(err)=true for service page 2 404: %v", err)
			}
		})
	}
}

func TestSharedImageWithProjectID_ConsistentVisibilityByNameAndUUID(t *testing.T) {
	const (
		targetProj    = "00000000-0000-4000-8000-0000000000f1"
		publisherProj = "00000000-0000-4000-8000-000000000999"
		pubUUID       = "00000000-0000-4000-8000-000000000201"
		mktUUID       = "00000000-0000-4000-8000-000000000202"
	)

	for _, card := range []struct {
		name   string
		id     string
		typ    string
		public bool
	}{
		{"public_with_project_id", pubUUID, provision.ImageTypePublic, true},
		{"marketplace_with_project_id", mktUUID, provision.ImageTypeMarketplace, false},
	} {
		t.Run(card.name, func(t *testing.T) {
			makeCloud := func() *fakeCloud {
				return &fakeCloud{
					shared: []*provision.Image{
						{
							ID:         card.id,
							Name:       card.name,
							Type:       card.typ,
							Public:     card.public,
							ProjectID:  publisherProj,
							AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
						},
					},
				}
			}

			// 1. Healthy & visible in targetProj: both name and UUID query project view and see NotInProject=false.
			cloud := makeCloud()
			cat := Catalog{Cloud: cloud, ProjectID: targetProj}
			d := &provision.ImageDetail{ID: card.id, Name: card.name, Type: card.typ, Public: card.public, ProjectID: publisherProj}
			if err := cat.MarkInProject(context.Background(), d); err != nil || d.NotInProject {
				t.Fatalf("visible MarkInProject: err=%v NotInProject=%v", err, d.NotInProject)
			}
			if len(cloud.queries) == 0 {
				t.Fatalf("visible MarkInProject made 0 visibility queries")
			}
			for _, ref := range []string{card.name, card.id} {
				got, err := cat.Resolve(context.Background(), ref)
				if err != nil || got == nil || got.NotInProject {
					t.Fatalf("visible Resolve(%q) = (%+v, %v)", ref, got, err)
				}
			}

			// 2. Healthy & hidden from targetProj: both name and UUID report NotInProject=true.
			cloud = makeCloud()
			cloud.hidden = map[string]bool{card.id: true}
			cat = Catalog{Cloud: cloud, ProjectID: targetProj}
			d = &provision.ImageDetail{ID: card.id, Name: card.name, Type: card.typ, Public: card.public, ProjectID: publisherProj}
			if err := cat.MarkInProject(context.Background(), d); err != nil || !d.NotInProject {
				t.Fatalf("hidden MarkInProject: err=%v NotInProject=%v", err, d.NotInProject)
			}
			for _, ref := range []string{card.name, card.id} {
				got, err := cat.Resolve(context.Background(), ref)
				if err != nil || got == nil || !got.NotInProject {
					t.Fatalf("hidden Resolve(%q) = (%+v, %v), want NotInProject=true", ref, got, err)
				}
			}

			// 3. Project view 503: both name and UUID fail closed with 503.
			tc503 := catalogFaultCases()[3]
			cloud = makeCloud()
			cloud.projErr = tc503.err
			cat = Catalog{Cloud: cloud, ProjectID: targetProj}
			d = &provision.ImageDetail{ID: card.id, Name: card.name, Type: card.typ, Public: card.public, ProjectID: publisherProj}
			assertPreservedCatalogError(t, cat.MarkInProject(context.Background(), d), tc503)
			if d.NotInProject {
				t.Errorf("503 MarkInProject must not set NotInProject")
			}
			for _, ref := range []string{card.name, card.id} {
				if img, err := cat.Resolve(context.Background(), ref); img != nil {
					t.Errorf("503 Resolve(%q) returned %+v", ref, img)
				} else {
					assertPreservedCatalogError(t, err, tc503)
				}
				insp, err := cat.Inspect(context.Background(), ref)
				if err != nil || insp == nil || insp.Image == nil {
					t.Fatalf("503 Inspect(%q) = (%+v, %v)", ref, insp, err)
				}
				assertPreservedCatalogError(t, insp.VisibilityErr, tc503)
			}
		})
	}
}

func TestMarkInProject_NamelessSharedCardChecksByID(t *testing.T) {
	const (
		projID   = "00000000-0000-4000-8000-0000000000f1"
		ubuntuID = "00000000-0000-4000-8000-000000000301"
	)

	// 1. Project view returns 503 -> must query (reads > 0) and fail closed.
	t.Run("project_view_503", func(t *testing.T) {
		projReads := 0
		cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
			if r.URL.Path == "/api/v1/images/"+ubuntuID {
				return http.StatusOK, `{"id":"` + ubuntuID + `","type":"public"}`
			}
			if r.URL.Path == "/api/v1/images" && r.URL.Query().Get("project_id") == projID {
				projReads++
				return http.StatusServiceUnavailable, `{"message":"unavailable"}`
			}
			return http.StatusOK, `{"items":[],"total":0}`
		})
		if img, err := cat.Resolve(context.Background(), ubuntuID); img != nil || clierrors.Reason(err) != clierrors.CodeAPIError || clierrors.ExitCode(err) != clierrors.ExitAPI {
			t.Fatalf("Resolve(nameless) = (%+v, %v), want API_ERROR/5", img, err)
		}
		if projReads == 0 {
			t.Fatalf("expected project visibility read for nameless card, got 0")
		}
		insp, err := cat.Inspect(context.Background(), ubuntuID)
		if err != nil || insp == nil || insp.Image == nil || insp.VisibilityErr == nil || clierrors.Reason(insp.VisibilityErr) != clierrors.CodeAPIError {
			t.Fatalf("Inspect(nameless) = (%+v, %v), want card with VisibilityErr=API_ERROR", insp, err)
		}
	})

	// 2. Project view succeeds without ID -> NotInProject=true.
	t.Run("hidden_from_project", func(t *testing.T) {
		cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
			if r.URL.Path == "/api/v1/images/"+ubuntuID {
				return http.StatusOK, `{"id":"` + ubuntuID + `","type":"public"}`
			}
			return http.StatusOK, `{"items":[],"total":0}`
		})
		img, err := cat.Resolve(context.Background(), ubuntuID)
		if err != nil || img == nil || !img.NotInProject {
			t.Fatalf("Resolve(nameless hidden) = (%+v, %v), want NotInProject=true", img, err)
		}
	})

	// 3. Project view succeeds with ID -> NotInProject=false.
	t.Run("visible_in_project", func(t *testing.T) {
		cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
			if r.URL.Path == "/api/v1/images/"+ubuntuID {
				return http.StatusOK, `{"id":"` + ubuntuID + `","type":"public"}`
			}
			return http.StatusOK, `{"items":[{"id":"` + ubuntuID + `","name":"Ubuntu-24.04"}],"total":1}`
		})
		img, err := cat.Resolve(context.Background(), ubuntuID)
		if err != nil || img == nil || img.NotInProject {
			t.Fatalf("Resolve(nameless visible) = (%+v, %v), want NotInProject=false", img, err)
		}
	})
}

func TestMarkInProject_NamelessSharedCardMasked404AndMissingIDRow(t *testing.T) {
	const (
		projID   = "00000000-0000-4000-8000-0000000000f1"
		ubuntuID = "00000000-0000-4000-8000-000000000301"
	)

	// 1. First-page service 404 on project view matches complete empty (total:0) with no leak.
	t.Run("first_page_404_matches_empty_complete", func(t *testing.T) {
		run := func(status int, body string) *InspectResult {
			cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
				if r.URL.Path == "/api/v1/images/"+ubuntuID {
					return http.StatusOK, `{"id":"` + ubuntuID + `","type":"public"}`
				}
				return status, body
			})
			insp, err := cat.Inspect(context.Background(), ubuntuID)
			if err != nil || insp == nil || insp.Image == nil {
				t.Fatalf("Inspect(%d) = (%+v, %v)", status, insp, err)
			}
			img, rerr := cat.Resolve(context.Background(), ubuntuID)
			if rerr != nil || img == nil || !img.NotInProject {
				t.Fatalf("Resolve(%d) = (%+v, %v), want NotInProject=true", status, img, rerr)
			}
			return insp
		}
		empty := run(http.StatusOK, `{"items":[],"total":0}`)
		masked := run(http.StatusNotFound, `{"message":"private-service-message"}`)
		if !empty.Image.NotInProject || empty.VisibilityErr != nil {
			t.Fatalf("empty Inspect = %+v, want NotInProject=true VisibilityErr=nil", empty)
		}
		if !masked.Image.NotInProject || masked.VisibilityErr != nil {
			t.Fatalf("masked 404 Inspect = %+v, want NotInProject=true VisibilityErr=nil (same as empty)", masked)
		}
	})

	// 2. Project-view row without ID must return API_ERROR, never false available_in_project=false.
	t.Run("row_without_id_fails_closed", func(t *testing.T) {
		cat := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
			if r.URL.Path == "/api/v1/images/"+ubuntuID {
				return http.StatusOK, `{"id":"` + ubuntuID + `","type":"public"}`
			}
			return http.StatusOK, `{"items":[{"name":"mine"}],"total":1}`
		})
		missing, err := cat.MissingFromProject(context.Background(), ubuntuID, "")
		if missing || err == nil || clierrors.Reason(err) != clierrors.CodeAPIError || clierrors.ExitCode(err) != clierrors.ExitAPI {
			t.Fatalf("MissingFromProject(row without id) = (%v, %v), want (false, API_ERROR/5)", missing, err)
		}
		insp, err := cat.Inspect(context.Background(), ubuntuID)
		if err != nil || insp == nil || insp.Image == nil || insp.Image.NotInProject || insp.VisibilityErr == nil || clierrors.Reason(insp.VisibilityErr) != clierrors.CodeAPIError {
			t.Fatalf("Inspect(row without id) = (%+v, %v), want NotInProject=false VisibilityErr=API_ERROR", insp, err)
		}
		if img, err := cat.Resolve(context.Background(), ubuntuID); img != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("Resolve(row without id) = (%+v, %v), want API_ERROR", img, err)
		}
	})

	// 3. Promised continuation 404 and gateway route 404 stay API_ERROR (not masked).
	t.Run("continuation_404_and_route_404_fail_closed", func(t *testing.T) {
		const otherID = "00000000-0000-4000-8000-000000000399"
		catCont := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
			if r.URL.Path == "/api/v1/images/"+ubuntuID {
				return http.StatusOK, `{"id":"` + ubuntuID + `","type":"public"}`
			}
			if r.URL.Query().Get("offset") == "" {
				return http.StatusOK, `{"items":[{"id":"` + otherID + `","name":"other"}],"total":2}`
			}
			return http.StatusNotFound, `{"message":"page gone"}`
		})
		if img, err := catCont.Resolve(context.Background(), ubuntuID); img != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("continuation 404 Resolve = (%+v, %v), want API_ERROR", img, err)
		}

		catRoute := newAdapterCatalog(t, projID, func(r *http.Request) (int, string) {
			if r.URL.Path == "/api/v1/images/"+ubuntuID {
				return http.StatusOK, `{"id":"` + ubuntuID + `","type":"public"}`
			}
			return http.StatusNotFound, `404 page not found`
		})
		if img, err := catRoute.Resolve(context.Background(), ubuntuID); img != nil || clierrors.Reason(err) != clierrors.CodeAPIError {
			t.Fatalf("route 404 Resolve = (%+v, %v), want API_ERROR", img, err)
		}
	})
}
