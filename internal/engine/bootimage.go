// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	stderrors "errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// BootImage reads the configured boot image with its metadata fields:
// image_id by UUID as it is (one read and the project's check), image by a
// catalogue reference — an exact name, a display name or a UUID
// (images.Resolve: ambiguous is USAGE with the candidates, none is
// NOT_FOUND). Neither set is CONFIG_INVALID. An image of the shared
// catalogue the project cannot use is NOT_FOUND here, before anything is
// created: the create call would answer 422 wrong_image
// (images.NotInProjectError).
func (e *Engine) BootImage(ctx context.Context, projectID string) (*provision.ImageDetail, error) {
	cat := images.Catalog{Cloud: e.Cloud, ProjectID: projectID}
	var img *provision.ImageDetail
	switch {
	case e.Config.ImageID != "":
		d, err := e.Cloud.GetImage(ctx, e.Config.ImageID)
		if err != nil {
			return nil, clerrors.Prefix(i18n.T("get image details: ", "сведения об образе: "), err)
		}
		if d == nil || d.ID == "" {
			return nil, images.NotFoundError(e.Config.ImageID)
		}
		if err := cat.MarkInProject(ctx, d); err != nil {
			return nil, err
		}
		img = d
	case e.Config.Image != "":
		d, err := cat.Get(ctx, e.Config.Image)
		if err != nil {
			return nil, err
		}
		img = d
	}
	if img != nil {
		if img.NotInProject {
			return nil, images.NotInProjectError(firstNonEmpty(img.Name, img.ID))
		}
		return img, nil
	}
	return nil, errNoBootImage()
}

func errNoBootImage() error {
	return &MissingSettingError{Arg: "image", ce: clerrors.New(clerrors.CodeConfigInvalid,
		i18n.T("no boot image: image and image_id are not set", "не задан образ: нет ни image, ни image_id"),
		i18n.T("Set image (a name from 'evo image list') or image_id in .evo.yaml ('evo init' picks one), or pass image in the call.",
			"Задайте image (имя из 'evo image list') или image_id в .evo.yaml ('evo init' выберет образ сам) или передайте image в вызове."))}
}

func errNoZone() error { return NoZoneError("region") }

// NoZoneError is the refusal of a call that needs an availability zone and
// has none — not arg of the call, not region of .evo.yaml or the profile:
// CONFIG_INVALID with missing [arg] (D15; disk_create's zone, D86). The
// hint names no evo configure: a profile of evo login has no zone, and
// configure would ask for its key again (B-5 (г), #1142).
func NoZoneError(arg string) error {
	return &MissingSettingError{Arg: arg, ce: clerrors.New(clerrors.CodeConfigInvalid,
		i18n.Tf("no availability zone is set (%s)", "не задана зона доступности (%s)", arg),
		i18n.Tf("Pass %s in the call — a zone name such as ru.AZ-2 (the list: evo vm zones) — or set region in .evo.yaml.",
			"Передайте %s в вызове — имя зоны, например ru.AZ-2 (список — evo vm zones), — или задайте region в .evo.yaml.", arg))}
}

// MissingSettingError is a setting a new VM of deploy cannot do without,
// set nowhere: the call's argument, .evo.yaml, the profile and the
// environment all leave it empty. Arg is the tool argument that sets it,
// for the "missing" of the answer.
type MissingSettingError struct {
	Arg string
	ce  *clerrors.CLIError
}

func (e *MissingSettingError) Error() string { return e.ce.Error() }
func (e *MissingSettingError) Unwrap() error { return e.ce }

// MissingSetting is the argument a MissingSettingError names, "" for any
// other error.
func MissingSetting(err error) string {
	var e *MissingSettingError
	if stderrors.As(err, &e) {
		return e.Arg
	}
	return ""
}

// DeployInputError refuses a new VM of deploy without an image: no read
// can give one, so the call fails whatever the person answers, and it is
// refused before the question on every surface — the preview of the tool,
// its confirmed call and evo deploy alike (D48, the rule of D15 for
// provision). An image that is set but not found is the catalogue's
// refusal (BootImage: NOT_FOUND), not this one. A zone that is not set is
// resolveNetwork's to refuse: deploy still takes the only subnet of a
// project whose zone is unknown (owner's decision 28.10: not in 1.4.1).
func (e *Engine) DeployInputError() error {
	if e.ImageRef() == "" {
		return errNoBootImage()
	}
	return nil
}

// ImageRef is the configured boot image as a person gave it: image_id or
// image, "" when neither is set.
func (e *Engine) ImageRef() string {
	return firstNonEmpty(e.Config.ImageID, e.Config.Image)
}

// inProjectFile makes a refused image_metadata value (USAGE from
// images.FillMetadata) a project-file error: deploy reads the values from
// .evo.yaml, so that is what to fix.
func inProjectFile(err error) error {
	var ce *clerrors.CLIError
	if stderrors.As(err, &ce) && ce.Code == clerrors.CodeUsage {
		return clerrors.New(clerrors.CodeConfigInvalid, "image_metadata (.evo.yaml): "+ce.Message, ce.Hint)
	}
	return err
}

// CheckUserAuthorizedKeys inspects <dataDir>/user_authorized_keys (or the
// legacy captain_authorized_keys fallback) inside the active data directory
// (.evo or legacy .cloudru-vm) without following symlinks and validates every
// active line with images.ValidateUserAuthorizedKeysContent, refusing legacy
// ssh-dss (DSA) keys, garbage lines, private key blocks, and malformed entries
// with CONFIG_INVALID before any IAM/HTTP calls (D134). Missing files,
// non-regular files (symlinks), blank/comment-only files, and valid modern
// keys (including with standard authorized_keys options such as no-pty) return
// nil.
func CheckUserAuthorizedKeys(stateDir string) error {
	if strings.TrimSpace(stateDir) == "" {
		return nil
	}
	dir := config.DataDir(stateDir)
	name := "user_authorized_keys"
	raw, err := config.ReadFileNoFollow(filepath.Join(dir, name))
	if os.IsNotExist(err) {
		name = "captain_authorized_keys"
		raw, err = config.ReadFileNoFollow(filepath.Join(dir, name))
	}
	if err != nil {
		return nil
	}
	return images.ValidateUserAuthorizedKeysContent(filepath.Base(dir)+"/"+name, string(raw))
}

// fillDeployMetadata applies the shared image_metadata rules for Compose deploy
// and its pre-consent preview (DeployPreview). Compose supports a single-line
// or multiline OpenSSH authorized_keys list (blank lines and '#' comments
// allowed) in declared key fields, preserving the exact value verbatim when
// valid; every active line is validated by images.ParseOwnerPublicKeyLine
// (rejecting ssh-dss/DSA, malformed entries, internal CR/NUL bytes, and
// unknown/malformed authorized_keys options) before consent (D134).
func (e *Engine) fillDeployMetadata(fields []provision.ImageMetadataField, vmName string, genPassword func() string) (map[string]string, images.Result, error) {
	imgMeta, filled, err := images.FillMetadata(fields, images.Inputs{
		PublicKey:   e.SSHPubKey,
		KeyLater:    true,
		Hostname:    vmName,
		Login:       "ubuntu",
		GenPassword: genPassword,
		Values:      e.Config.ImageMetadata,
	})
	if err != nil {
		return nil, filled, inProjectFile(err)
	}
	for _, f := range fields {
		if !images.IsKeyMetadataField(f) {
			continue
		}
		if v, ok := e.Config.ImageMetadata[f.Name]; ok {
			if err := images.ValidateAuthorizedKeysMetadataField(f.Name, v); err != nil {
				return nil, filled, err
			}
		}
	}
	return imgMeta, filled, nil
}
