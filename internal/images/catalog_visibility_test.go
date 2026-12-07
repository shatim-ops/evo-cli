// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package images

import (
	"context"
	stderrors "errors"
	"net/http"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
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
