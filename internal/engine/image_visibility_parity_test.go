// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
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

func TestBootImage_ExactNameCollisionNeverSubstitutesSharedImage(t *testing.T) {
	const (
		sharedUUID  = "00000000-0000-4000-8000-000000000101"
		projectUUID = "00000000-0000-4000-8000-000000000102"
	)
	cloud := catalogForDeploy()
	sharedImg := &provision.Image{
		ID: sharedUUID, Name: "ubuntu-vendor", DisplayName: "stable", Type: provision.ImageTypePublic,
		AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
	}
	projectImg := &provision.Image{
		ID: projectUUID, Name: "stable", DisplayName: "Project Stable", Type: provision.ImageTypePrivate, ProjectID: "proj-1",
	}
	cloud.listImagesFn = func(_ context.Context) ([]*provision.Image, error) {
		return []*provision.Image{sharedImg}, nil
	}
	var ownErr error
	cloud.listImagesInProjFn = func(context.Context, string) ([]*provision.Image, error) {
		if ownErr != nil {
			return nil, ownErr
		}
		return []*provision.Image{projectImg}, nil
	}
	cloud.getImageFn = func(_ context.Context, id string) (*provision.ImageDetail, error) {
		switch id {
		case projectUUID:
			return &provision.ImageDetail{ID: projectUUID, Name: "stable", Type: provision.ImageTypePrivate, ProjectID: "proj-1"}, nil
		case sharedUUID:
			return &provision.ImageDetail{ID: sharedUUID, Name: "ubuntu-vendor", DisplayName: "stable", Type: provision.ImageTypePublic}, nil
		}
		return nil, clerrors.New(clerrors.CodeNotFound, "missing", "")
	}

	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	eng.Config.ImageID, eng.Config.Image = "", "stable"

	// Healthy read picks the project image (exact Name beats shared DisplayName).
	got, err := eng.BootImage(context.Background(), eng.Config.ProjectID)
	if err != nil || got == nil || got.ID != projectUUID {
		t.Fatalf("healthy BootImage(stable) = (%+v, %v), want %s", got, err, projectUUID)
	}

	// Transition to 503 on own images: must fail closed and never substitute sharedUUID.
	tc503 := engineImageFaults()[3]
	ownErr = tc503.err
	if img, err := eng.BootImage(context.Background(), eng.Config.ProjectID); img != nil {
		t.Fatalf("503 BootImage(stable) substituted %s", img.ID)
	} else {
		checkEngineFault(t, err, tc503)
	}
	err = eng.Deploy(context.Background(), newDeployOpts(t, dir))
	checkEngineFault(t, err, tc503)
	if cloud.createCalled {
		t.Errorf("Deploy mutated cloud after 503 on own images")
	}
}

func TestBootImage_NamelessSharedCardFailsClosedOnVisibilityError(t *testing.T) {
	tc503 := engineImageFaults()[3]
	cloud := catalogForDeploy()
	cloud.getImageFn = func(_ context.Context, id string) (*provision.ImageDetail, error) {
		return &provision.ImageDetail{ID: id, Type: provision.ImageTypePublic}, nil
	}
	projReads := 0
	cloud.projectViewFn = func(context.Context, provision.ImageFilter) ([]*provision.Image, error) {
		projReads++
		return nil, tc503.err
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	eng.Config.ImageID, eng.Config.Image = imgUbuntu, ""

	if img, err := eng.BootImage(context.Background(), eng.Config.ProjectID); img != nil {
		t.Fatalf("BootImage returned nameless shared image on 503: %+v", img)
	} else {
		checkEngineFault(t, err, tc503)
	}
	if projReads == 0 {
		t.Errorf("expected visibility check read for nameless shared card, got 0")
	}
}

func TestPreview_GetImageUUIDFailureFailsClosed(t *testing.T) {
	for _, tc := range engineImageFaults() {
		t.Run(tc.name, func(t *testing.T) {
			cloud := catalogForDeploy()
			cloud.getImageFn = func(context.Context, string) (*provision.ImageDetail, error) {
				return nil, tc.err
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			eng.Config.ImageID, eng.Config.Image = imgUbuntu, ""

			// 1. Provision preview (CompletePreview) by UUID fails closed.
			p := CreatePreview{
				Resource:  ResourceVM,
				ProjectID: eng.Config.ProjectID,
				VM: &deployplan.VMSpec{
					Name:   "web",
					Zone:   deployplan.RefSpec{ID: "z1", Name: "ru.AZ-1"},
					Flavor: deployplan.FlavorSpec{Name: "small"},
					Image:  deployplan.RefSpec{ID: imgUbuntu},
				},
			}
			err := eng.CompletePreview(context.Background(), &p)
			checkEngineFault(t, err, tc)

			// 2. Deploy preview (DeployPreview) with UUID in .evo.yaml fails closed.
			composePath := filepath.Join(dir, "docker-compose.yml")
			if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:1.27\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			eng.Config.ComposeFile = composePath
			dp, err := eng.DeployPreview(context.Background(), "0.0.0.0/0")
			if dp != nil {
				t.Errorf("DeployPreview returned preview on GetImage fault: %+v", dp)
			}
			checkEngineFault(t, err, tc)
		})
	}
}

func TestInit_SecondResolvePreservesVisibilityAndErrors(t *testing.T) {
	tc503 := engineImageFaults()[3]

	// 1. First lookup confirms Ubuntu; second lookup fails with 503 -> must fail closed and not write .evo.yaml.
	t.Run("second_lookup_503_fails_closed", func(t *testing.T) {
		cloud := catalogForDeploy()
		calls := 0
		cloud.projectViewFn = func(ctx context.Context, f provision.ImageFilter) ([]*provision.Image, error) {
			calls++
			// First Resolve("Ubuntu-24.04") performs 2 search calls (name= and display_name=);
			// the second Resolve starts on call 3.
			if calls > 2 {
				return nil, tc503.err
			}
			return []*provision.Image{{ID: imgUbuntu, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04", Type: provision.ImageTypePublic}}, nil
		}
		eng, _ := newTestEngine(t, cloud, newMockDeployer())
		path := filepath.Join(t.TempDir(), ".evo.yaml")
		err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: "Ubuntu-24.04"})
		checkEngineFault(t, err, tc503)
		if _, statErr := os.Stat(path); statErr == nil {
			t.Errorf("init wrote %s despite 503 on second lookup", path)
		}
	})

	// 2. First lookup confirms Ubuntu; second lookup reads project view cleanly and Ubuntu is now absent -> refused.
	t.Run("second_lookup_not_in_project_refuses", func(t *testing.T) {
		cloud := catalogForDeploy()
		calls := 0
		cloud.projectViewFn = func(ctx context.Context, f provision.ImageFilter) ([]*provision.Image, error) {
			calls++
			if calls > 2 {
				return nil, nil
			}
			return []*provision.Image{{ID: imgUbuntu, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04", Type: provision.ImageTypePublic}}, nil
		}
		eng, _ := newTestEngine(t, cloud, newMockDeployer())
		path := filepath.Join(t.TempDir(), ".evo.yaml")
		err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: "Ubuntu-24.04"})
		if clerrors.Reason(err) != clerrors.CodeNotFound || !strings.Contains(err.Error(), "not available to the project") {
			t.Fatalf("second lookup NotInProject: got %v, want NotInProjectError", err)
		}
		if _, statErr := os.Stat(path); statErr == nil {
			t.Errorf("init wrote %s despite NotInProject on second lookup", path)
		}
	})

	// 3. Ambiguous image name on second lookup falls back to image_id only when latest visibility still confirms it.
	const dupUUID = "00000000-0000-4000-8000-00000000c002"
	for _, hiddenOnSecond := range []bool{false, true} {
		name := "ambiguous_fallback_visible_writes_uuid"
		if hiddenOnSecond {
			name = "ambiguous_fallback_not_in_project_refuses"
		}
		t.Run(name, func(t *testing.T) {
			cloud := catalogForDeploy()
			img1 := &provision.Image{
				ID: imgUbuntu, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04 Unique", Type: provision.ImageTypePublic,
				AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
			}
			img2 := &provision.Image{
				ID: dupUUID, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04 Copy", Type: provision.ImageTypePublic,
				AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
			}
			cloud.listImagesFn = func(_ context.Context) ([]*provision.Image, error) {
				return []*provision.Image{img1, img2}, nil
			}
			calls := 0
			cloud.projectViewFn = func(_ context.Context, _ provision.ImageFilter) ([]*provision.Image, error) {
				calls++
				if hiddenOnSecond && calls > 2 {
					return []*provision.Image{img2}, nil
				}
				return []*provision.Image{img1, img2}, nil
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			path := filepath.Join(t.TempDir(), ".evo.yaml")
			// Display name matches img1 uniquely, while img1.Name ("Ubuntu-24.04") is ambiguous with img2.
			err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: "Ubuntu 24.04 Unique"})
			if hiddenOnSecond {
				if clerrors.Reason(err) != clerrors.CodeNotFound || !strings.Contains(err.Error(), "not available to the project") {
					t.Fatalf("expected NotInProjectError when ambiguous target became hidden, got %v", err)
				}
				if _, statErr := os.Stat(path); statErr == nil {
					t.Errorf("init wrote %s despite target becoming NotInProject", path)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected UUID fallback on visible ambiguity, got %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "image_id: "+imgUbuntu) {
				t.Errorf("expected image_id fallback in .evo.yaml, got:\n%s", raw)
			}
		})
	}
}

func TestInit_SecondResolveManyCandidatesAndDisappearedUUID(t *testing.T) {
	// 1. 11 same-name images: selected image is 11th in sort order (outside truncated AmbiguousError.Candidates[:10]).
	for _, hiddenOnSecond := range []bool{true, false} {
		name := "eleventh_candidate_visible_writes_uuid"
		if hiddenOnSecond {
			name = "eleventh_candidate_hidden_refuses"
		}
		t.Run(name, func(t *testing.T) {
			cloud := catalogForDeploy()
			all := make([]*provision.Image, 0, 11)
			for i := 1; i <= 11; i++ {
				disp := fmt.Sprintf("Candidate %02d", i)
				if i == 11 {
					disp = "Zzz Target Unique"
				}
				all = append(all, &provision.Image{
					ID:          fmt.Sprintf("00000000-0000-4000-8000-00000000d0%02d", i),
					Name:        "shared-same-name",
					DisplayName: disp,
					Type:        provision.ImageTypePublic,
					AvailZones:  []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
				})
			}
			targetID := all[10].ID
			cloud.listImagesFn = func(_ context.Context) ([]*provision.Image, error) {
				return all, nil
			}
			calls := 0
			cloud.projectViewFn = func(_ context.Context, _ provision.ImageFilter) ([]*provision.Image, error) {
				calls++
				if hiddenOnSecond && calls > 2 {
					return all[:10], nil
				}
				return all, nil
			}
			eng, _ := newTestEngine(t, cloud, newMockDeployer())
			path := filepath.Join(t.TempDir(), ".evo.yaml")
			err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: "Zzz Target Unique"})
			if hiddenOnSecond {
				if clerrors.Reason(err) != clerrors.CodeNotFound || !strings.Contains(err.Error(), "not available to the project") {
					t.Fatalf("expected NotInProjectError for hidden 11th candidate, got %v", err)
				}
				if _, statErr := os.Stat(path); statErr == nil {
					t.Errorf("init wrote %s for hidden 11th candidate", path)
				}
				return
			}
			if err != nil {
				t.Fatalf("expected visible 11th candidate to write image_id, got %v", err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(raw), "image_id: "+targetID) {
				t.Errorf("expected image_id: %s in .evo.yaml, got:\n%s", targetID, raw)
			}
		})
	}

	// 2. Original UUID disappears on second read while another UUID remains under the same Name -> must refuse and not write.
	t.Run("disappeared_uuid_on_second_read_refuses", func(t *testing.T) {
		const (
			origUUID  = "00000000-0000-4000-8000-00000000e001"
			otherUUID = "00000000-0000-4000-8000-00000000e002"
		)
		cloud := catalogForDeploy()
		orig := &provision.Image{
			ID: origUUID, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04 Original", Type: provision.ImageTypePublic,
			AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
		}
		other := &provision.Image{
			ID: otherUUID, Name: "Ubuntu-24.04", DisplayName: "Ubuntu 24.04 Replacement", Type: provision.ImageTypePublic,
			AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
		}
		listCalls := 0
		cloud.listImagesFn = func(_ context.Context) ([]*provision.Image, error) {
			listCalls++
			if listCalls <= 2 {
				return []*provision.Image{orig}, nil
			}
			return []*provision.Image{other}, nil
		}
		viewCalls := 0
		cloud.projectViewFn = func(_ context.Context, _ provision.ImageFilter) ([]*provision.Image, error) {
			viewCalls++
			if viewCalls <= 2 {
				return []*provision.Image{orig}, nil
			}
			return []*provision.Image{other}, nil
		}
		eng, _ := newTestEngine(t, cloud, newMockDeployer())
		path := filepath.Join(t.TempDir(), ".evo.yaml")
		err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: "Ubuntu 24.04 Original"})
		if clerrors.Reason(err) != clerrors.CodeNotFound || clerrors.ExitCode(err) != clerrors.ExitNotFound {
			t.Fatalf("expected NOT_FOUND/4 for disappeared UUID, got %v", err)
		}
		if _, statErr := os.Stat(path); statErr == nil {
			t.Errorf("init wrote %s despite original UUID disappearing", path)
		}
	})
}

func TestInit_NamelessImageByUniqueDisplayNameWritesUUID(t *testing.T) {
	const namelessUUID = "00000000-0000-4000-8000-00000000f001"
	cloud := catalogForDeploy()
	nameless := &provision.Image{
		ID:          namelessUUID,
		Name:        "",
		DisplayName: "Nameless Ubuntu 24.04",
		OS:          "ubuntu",
		Type:        provision.ImageTypePublic,
		AvailZones:  []provision.ImageAvailZone{{AvailabilityZoneID: "z1", State: "created"}},
	}
	cloud.listImagesFn = func(_ context.Context) ([]*provision.Image, error) {
		return []*provision.Image{nameless}, nil
	}
	cloud.projectViewFn = func(_ context.Context, _ provision.ImageFilter) ([]*provision.Image, error) {
		return []*provision.Image{nameless}, nil
	}
	cloud.listImagesInProjFn = func(context.Context, string) ([]*provision.Image, error) {
		return []*provision.Image{nameless}, nil
	}
	eng, _ := newTestEngine(t, cloud, newMockDeployer())
	path := filepath.Join(t.TempDir(), ".evo.yaml")
	if err := eng.Init(context.Background(), InitOptions{Path: path, NonInteractive: true, Image: "Nameless Ubuntu 24.04"}); err != nil {
		t.Fatalf("Init(nameless by DisplayName) failed: %v", err)
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), "image_id: "+namelessUUID) {
		t.Errorf("expected image_id: %s in .evo.yaml, got:\n%s", namelessUUID, raw)
	}
}
