// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

type engineImageFault struct {
	name       string
	err        error
	wantReason string
	wantExit   int
	wantStatus int
}

func engineImageFaults() []engineImageFault {
	return []engineImageFault{
		{
			name:       "timeout",
			err:        clerrors.Wrap(clerrors.CodeAPIUnreachable, "cannot reach Cloud.ru API", "Check network", context.DeadlineExceeded),
			wantReason: clerrors.CodeAPIUnreachable,
			wantExit:   clerrors.ExitGeneral,
		},
		{
			name:       "http_403",
			err:        clerrors.Wrap(clerrors.CodeAuthFailed, "access denied (403)", "Grant a role", &provision.StatusError{Status: http.StatusForbidden, Body: "forbidden"}),
			wantReason: clerrors.CodeAuthFailed,
			wantExit:   clerrors.ExitAuth,
			wantStatus: http.StatusForbidden,
		},
		{
			name:       "http_429",
			err:        clerrors.Wrap(clerrors.CodeAPIRateLimited, "API rate limit exceeded", "Retry later", &provision.StatusError{Status: http.StatusTooManyRequests}),
			wantReason: clerrors.CodeAPIRateLimited,
			wantExit:   clerrors.ExitAPI,
			wantStatus: http.StatusTooManyRequests,
		},
		{
			name:       "http_503",
			err:        clerrors.Wrap(clerrors.CodeAPIError, "API returned status 503: unavailable", "Check status", &provision.StatusError{Status: http.StatusServiceUnavailable, Body: "unavailable"}),
			wantReason: clerrors.CodeAPIError,
			wantExit:   clerrors.ExitAPI,
			wantStatus: http.StatusServiceUnavailable,
		},
		{
			name:       "canceled",
			err:        clerrors.Wrap(clerrors.CodeAPIUnreachable, "request cancelled", "", context.Canceled),
			wantReason: clerrors.ReasonInterrupted,
			wantExit:   clerrors.ExitInterrupted,
		},
	}
}

func checkEngineFault(t *testing.T, err error, tc engineImageFault) {
	t.Helper()
	if err == nil {
		t.Fatalf("%s: expected error, got nil", tc.name)
	}
	if !stderrors.Is(err, tc.err) {
		t.Errorf("%s: lost wrapped cause: %v", tc.name, err)
	}
	if got := clerrors.Reason(err); got != tc.wantReason {
		t.Errorf("%s: reason=%q, want %q (%v)", tc.name, got, tc.wantReason, err)
	}
	if got := clerrors.ExitCode(err); got != tc.wantExit {
		t.Errorf("%s: exit=%d, want %d (%v)", tc.name, got, tc.wantExit, err)
	}
	if tc.wantStatus != 0 && provision.HTTPStatus(err) != tc.wantStatus {
		t.Errorf("%s: HTTPStatus=%d, want %d (%v)", tc.name, provision.HTTPStatus(err), tc.wantStatus, err)
	}
	low := strings.ToLower(err.Error())
	if strings.Contains(low, "not found") || strings.Contains(low, "не найден") {
		t.Errorf("%s: wrapper must not contain not-found wording: %q", tc.name, err.Error())
	}
}

func TestBootImage_AndDeploy_OwnCatalogAndVisibilityFaults(t *testing.T) {
	for _, tc := range engineImageFaults() {
		t.Run("own_images/"+tc.name, func(t *testing.T) {
			cloud := catalogForDeploy()
			cloud.listImagesInProjFn = func(context.Context, string) ([]*provision.Image, error) {
				return nil, tc.err
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			eng.Config.ImageID, eng.Config.Image = "", "my-private-image"

			img, err := eng.BootImage(context.Background(), eng.Config.ProjectID)
			if img != nil {
				t.Fatalf("BootImage returned image on error: %+v", img)
			}
			checkEngineFault(t, err, tc)

			err = eng.Deploy(context.Background(), newDeployOpts(t, dir))
			checkEngineFault(t, err, tc)
			if cloud.createCalled {
				t.Errorf("Deploy mutated cloud after project image read failure")
			}
		})

		for _, mode := range []struct {
			name    string
			imageID string
			image   string
		}{
			{"image_name", "", "Ubuntu-24.04"},
			{"image_id", imgUbuntu, ""},
		} {
			t.Run("project_view/"+mode.name+"/"+tc.name, func(t *testing.T) {
				cloud := catalogForDeploy()
				cloud.projectViewFn = func(context.Context, provision.ImageFilter) ([]*provision.Image, error) {
					return nil, tc.err
				}
				eng, dir := newTestEngine(t, cloud, newMockDeployer())
				eng.Config.ImageID, eng.Config.Image = mode.imageID, mode.image

				img, err := eng.BootImage(context.Background(), eng.Config.ProjectID)
				if img != nil {
					t.Fatalf("BootImage returned image on visibility error: %+v", img)
				}
				checkEngineFault(t, err, tc)

				err = eng.Deploy(context.Background(), newDeployOpts(t, dir))
				checkEngineFault(t, err, tc)
				if cloud.createCalled {
					t.Errorf("Deploy mutated cloud after project visibility failure")
				}
			})
		}
	}
}

func TestInit_OwnCatalogAndVisibilityFaultsFailClosed(t *testing.T) {
	for _, tc := range engineImageFaults() {
		t.Run("own_images/"+tc.name, func(t *testing.T) {
			cloud := catalogForDeploy()
			cloud.listImagesInProjFn = func(context.Context, string) ([]*provision.Image, error) {
				return nil, tc.err
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			path := filepath.Join(t.TempDir(), ".evo.yaml")
			err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: "my-private-image"})
			checkEngineFault(t, err, tc)
			if _, statErr := os.Stat(path); statErr == nil {
				t.Errorf("init wrote %s despite project catalog failure", path)
			}
		})

		for _, ref := range []string{"Ubuntu-24.04", imgUbuntu} {
			t.Run("project_view/"+ref+"/"+tc.name, func(t *testing.T) {
				cloud := catalogForDeploy()
				cloud.projectViewFn = func(context.Context, provision.ImageFilter) ([]*provision.Image, error) {
					return nil, tc.err
				}
				eng, _ := newTestEngine(t, cloud, newMockDeployer())
				path := filepath.Join(t.TempDir(), ".evo.yaml")
				err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: ref})
				checkEngineFault(t, err, tc)
				if _, statErr := os.Stat(path); statErr == nil {
					t.Errorf("init wrote %s despite project visibility failure", path)
				}
			})
		}
	}
}
