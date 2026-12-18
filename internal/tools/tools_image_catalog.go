// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"maps"
	"sort"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// imageListSchema is the schema of image_list and of its alias list_images.
func imageListSchema() map[string]any {
	// The values as enumProp lists them, so checkedArgs refuses others
	// (a []string enum it did not read, G13-1).
	typ := enumProp("Only this type. Default: all three.", images.Types...)
	return objSchema(map[string]any{
		"query": strProp("Substring of the name or display name, case-insensitive, e.g. 'ubuntu'. Default: the whole catalogue."),
		"type":  typ,
		"zone":  strProp("Only images ready in this availability zone: name or UUID."),
		"all":   boolProp("Also show the hidden images (the shared catalogue carries test and broken ones)."),
	})
}

// imageRow is one compact row of image_list: what an agent needs to pick an
// image, without the icon, the cloud-init template or the zone objects.
type imageRow struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	DisplayName string   `json:"display_name,omitempty"`
	Type        string   `json:"type,omitempty"`
	ZonesReady  []string `json:"zones_ready"`
	MinDiskGB   int      `json:"min_disk_gb,omitempty"`
	// AvailableInProject is false for an image of the shared catalogue the
	// project cannot create a VM from (the API answers 422 wrong_image);
	// absent otherwise.
	AvailableInProject *bool `json:"available_in_project,omitempty"`
}

// zoneNamer names zones for a row: the image's own zone name when it has
// one, else the name from the zone list, read once and only when needed.
type zoneNamer struct {
	ctx    context.Context
	eng    *engine.Engine
	byID   map[string]string
	loaded bool
	zones  []*provision.AvailabilityZone
	err    error
}

func (z *zoneNamer) load() {
	if z.loaded {
		return
	}
	z.loaded = true
	z.zones, z.err = z.eng.Cloud.ListAvailabilityZones(z.ctx)
	z.byID = map[string]string{}
	for _, zone := range z.zones {
		z.byID[zone.ID] = zone.Name
	}
}

func (z *zoneNamer) short(az provision.ImageAvailZone) string {
	name := az.AvailabilityZoneName
	if name == "" && az.AvailabilityZoneID != "" {
		z.load()
		name = z.byID[az.AvailabilityZoneID]
	}
	if name == "" {
		return az.AvailabilityZoneID
	}
	// Shortening first could expose the last component of a credential.
	public, ok := clierrors.SanitizeCloudRecord(name, httpretry.ActiveSecretsFromContext(z.ctx)...)
	if !ok {
		return clierrors.RedactedBody()
	}
	return images.ZoneShort(public)
}

func (z *zoneNamer) readyShort(zones []provision.ImageAvailZone) []string {
	out := []string{}
	for _, az := range zones {
		if provision.ZoneReady(az) {
			out = append(out, z.short(az))
		}
	}
	sort.Strings(out)
	return out
}

// zoneID resolves a zone given by name ("ru.AZ-1"), short name ("AZ-1") or
// UUID.
func (z *zoneNamer) zoneID(ref string) (string, error) {
	if looksUUID(ref) {
		return ref, nil
	}
	z.load()
	if z.err != nil {
		return "", z.err
	}
	var known []string
	for _, zone := range z.zones {
		if strings.EqualFold(zone.Name, ref) || strings.EqualFold(images.ZoneShort(zone.Name), ref) {
			return zone.ID, nil
		}
		known = append(known, zone.Name)
	}
	public, ok := clierrors.SanitizeCloudRecord(known, httpretry.ActiveSecretsFromContext(z.ctx)...)
	if !ok {
		public = []string{clierrors.RedactedBody()}
	}
	return "", clierrors.New(clierrors.CodeNotFound,
		i18n.Tf("zone %q not found", "зона %q не найдена", ref),
		i18n.Tf("Zones: %s (evo vm zones).", "Зоны: %s (evo vm zones).", strings.Join(public, ", ")))
}

// Sanitize the rows after filtering and resolution. A redacted name must
// never influence which resource a later operation selects.
func publicImageRows[T any](ctx context.Context, rows []T) ([]T, error) {
	extra := httpretry.ActiveSecretsFromContext(ctx)
	out := make([]T, 0, len(rows))
	for _, row := range rows {
		clean, ok := clierrors.SanitizeCloudRecord(row, extra...)
		if !ok {
			return nil, clierrors.New(clierrors.CodeAPIError, clierrors.RedactedBody(), "")
		}
		out = append(out, clean)
	}
	return out, nil
}

// handleImageList searches the image catalogue. Read-only.
func (s *Registry) handleImageList(ctx context.Context, args map[string]any) (string, bool) {
	f := images.Filter{Type: stringArg(args, "type"), All: boolArg(args, "all", false)}
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	zn := &zoneNamer{ctx: ctx, eng: eng}
	if ref := strings.TrimSpace(stringArg(args, "zone")); ref != "" {
		if f.ZoneID, err = zn.zoneID(ref); err != nil {
			return errResult(err), true
		}
	}
	cat := images.Catalog{Cloud: eng.Cloud, ProjectID: eng.Config.ProjectID}
	res, err := cat.Search(ctx, stringArg(args, "query"), f)
	if err != nil {
		return errResult(err), true
	}
	rows := make([]imageRow, 0, len(res.Images))
	for _, img := range res.Images {
		row := imageRow{
			ID: img.ID, Name: img.Name, DisplayName: img.DisplayName, Type: img.Type,
			ZonesReady: zn.readyShort(img.AvailZones), MinDiskGB: img.MinDisk,
		}
		if img.NotInProject {
			row.AvailableInProject = new(bool)
		}
		rows = append(rows, row)
	}
	public, err := publicImageRows(ctx, rows)
	if err != nil {
		return errResult(err), true
	}
	out := map[string]any{"images": public, "shown": len(rows), "total": res.Total, "hidden": res.Hidden}
	if res.HiddenNotInProject > 0 {
		out["hidden_not_in_project"] = res.HiddenNotInProject
	}
	if res.HiddenNotInProject > 0 || hasNotInProject(res.Images) {
		out["note"] = i18n.T(notInProjectNote, notInProjectNoteRU)
	}
	if res.Warning != "" {
		out["warning"] = res.Warning
	}
	return toJSON(out), false
}

// notInProjectNote explains available_in_project=false and
// hidden_not_in_project to an agent.
const notInProjectNote = "Some images of the shared Cloud.ru catalogue are not available to this project (the catalogue as the project sees it, project_id=, leaves them out): a VM cannot be created from them — provision, deploy and deploy_plan refuse them before anything is created (the API would answer 422 wrong_image). Why is unverified: probably the Marketplace product has to be connected to the project first."
const notInProjectNoteRU = "Часть образов общего каталога Cloud.ru недоступна этому проекту (каталог проекта их не включает): создать ВМ из них нельзя — provision, deploy и deploy_plan отклонят вызов заранее (API вернул бы 422 wrong_image). Причина не подтверждена: вероятно, продукт Маркетплейса нужно сначала подключить к проекту."

func hasNotInProject(list []*provision.Image) bool {
	for _, img := range list {
		if img.NotInProject {
			return true
		}
	}
	return false
}

// imageCandidates are the images an ambiguous name matches, for the error
// answer (errAnswer).
func imageCandidates(amb *images.AmbiguousError) []map[string]any {
	cands := make([]map[string]any, 0, len(amb.Candidates))
	for _, c := range amb.Candidates {
		cand := map[string]any{"id": c.ID, "name": c.Name, "display_name": c.DisplayName, "type": c.Type}
		if c.NotInProject {
			cand["available_in_project"] = false
		}
		cands = append(cands, cand)
	}
	return cands
}

// imageRefNotBoth is the refusal of a call with both image and image_id
// (image_get, provision, deploy).
func imageRefNotBoth() error {
	return clierrors.New(clierrors.CodeUsage,
		i18n.T("pass image or image_id, not both", "укажите image или image_id, не оба"),
		i18n.T("image takes a name or a UUID; image_id is the same as image with a UUID.",
			"image — имя или UUID образа; image_id — то же, что image с UUID."))
}

// handleImageGet returns one image by name or UUID: a card with what evo
// fills in its metadata fields and what the person must, and the command
// that creates a VM from it. The icon, the cloud-init template and the raw
// metadata fields only with full=true: they are kilobytes of an agent's
// context.
func (s *Registry) handleImageGet(ctx context.Context, args map[string]any) (string, bool) {
	// Both: the image was taken and image_id dropped without a word (QA
	// 20.10, QA-11); one of only spaces was dropped as well (break r4,
	// R4-11).
	ref, _, err := oneOfArgs(args, imageRefNotBoth(), "image", "image_id")
	if err != nil {
		return errResult(err), true
	}
	if ref == "" {
		return usageT("'image' (name or UUID) or 'image_id' is required", "нужен 'image' (имя или UUID) или 'image_id'"), true
	}
	full := boolArg(args, "full", false)
	eng, err := s.authedEngine(ctx, nil)
	if err != nil {
		return errResult(err), true
	}
	cat := images.Catalog{Cloud: eng.Cloud, ProjectID: eng.Config.ProjectID}
	res, err := cat.Inspect(ctx, ref)
	if err != nil {
		return errResult(err), true
	}
	img := res.Image

	var card map[string]any
	b, _ := json.Marshal(img)
	_ = json.Unmarshal(b, &card)
	// Always omit sensitive defaults. Only mask copies across the card for
	// values long enough to distinguish from common catalogue placeholders.
	// Active credentials keep their fail-closed handling at any length.
	var extra []string
	metadata, _ := card["image_metadata"].([]any)
	for i, field := range img.MetadataFields {
		if !images.SensitiveDefault(field) {
			continue
		}
		if clierrors.CanMaskExactSecret(field.DefaultValue) {
			extra = append(extra, field.DefaultValue)
		}
		if i < len(metadata) {
			row, _ := metadata[i].(map[string]any)
			delete(row, "default_value")
		}
	}
	extra = append(extra, httpretry.ActiveSecretsFromContext(ctx)...)
	compact := func() {
		delete(card, "icon")
		delete(card, "user_data_template")
		// fields[] below carries the metadata fields, without the defaults
		// of secret ones.
		delete(card, "image_metadata")
	}
	if !full {
		compact()
	}

	zn := &zoneNamer{ctx: ctx, eng: eng}
	fields := images.Fields(img.MetadataFields)
	needs := images.NeedsUser(fields)
	if needs == nil {
		needs = []string{}
	}
	summary := map[string]any{
		"zone_states":     zoneStates(img),
		"zones_ready":     zn.readyShort(img.AvailZones),
		"fields":          fields,
		"fields_required": needs,
	}
	out := map[string]any{
		"image": card,
		"ready": img.Ready(),
		"create": map[string]any{
			"tool": "provision",
			"args": map[string]any{"image_id": img.ID},
		},
	}
	maps.Copy(out, summary)
	switch {
	case img.NotInProject:
		// No "create": provision would refuse it.
		delete(out, "create")
		out["available_in_project"] = false
		out["note"] = i18n.T(
			notInProjectNote+" Pick another image: image_list (it hides such images by default).",
			notInProjectNoteRU+" Выберите другой образ через image_list (по умолчанию такие образы скрыты).",
		)
	case res.VisibilityErr != nil:
		// Project visibility was not verified: do not claim availability or
		// offer "create" as if the check had succeeded.
		delete(out, "create")
		reason, msg, _ := errReason(res.VisibilityErr, nil)
		out["project_visibility_checked"] = false
		out["project_visibility_reason"] = reason
		out["warning"] = i18n.Tf("project availability was not verified: %s",
			"доступность образа в проекте не проверена: %s", msg)
		out["note"] = i18n.T(
			"Could not verify whether this image is available to the project (reading the project-scoped catalogue failed). Retry before creating a VM from it.",
			"Не удалось проверить, доступен ли этот образ в проекте (ошибка чтения каталога проекта). Повторите проверку перед созданием ВМ из него.",
		)
	case len(needs) > 0:
		quoted := make([]string, len(needs))
		for i, f := range needs {
			quoted[i] = quoteCloud(f)
		}
		out["note"] = i18n.Tf(
			"The image has mandatory fields evo cannot fill (%s): pass them to provision in image_metadata (CLI: --meta field=value), or the call is refused before anything is created.",
			"У образа есть обязательные поля, которые evo не заполняет сам (%s): передайте их в provision через image_metadata (CLI: --meta имя=значение), иначе вызов будет отклонён до создания ВМ.",
			strings.Join(quoted, ", "),
		)
		cloudText(out, "note")
	}
	// Sanitize the card and the derived field list and zone labels together.
	// An oversized icon must not erase the compact view or the availability
	// check. Never generate a command from a partially hidden card.
	clean, ok := clierrors.SanitizeCloudRecord(out, extra...)
	if !ok && full {
		compact()
		clean, ok = clierrors.SanitizeCloudRecord(out, extra...)
		if ok {
			notice := i18n.T("Only the compact image card can be shown safely.", "Безопасно показать можно только краткую карточку образа.")
			clean["warning"] = strings.TrimSpace(stringArg(clean, "warning") + " " + notice)
		}
	}
	if !ok {
		limited := map[string]any{"image": clierrors.SanitizeCloudReceipt(card, extra...), "warning": clierrors.RedactedBody(), "ready": img.Ready()}
		// Even a compact description can exceed the body limit. Keep the
		// summary only if it passes the same checks independently.
		if public, safe := clierrors.SanitizeCloudRecord(summary, extra...); safe {
			maps.Copy(limited, public)
		}
		for _, k := range []string{"available_in_project", "project_visibility_checked"} {
			if out[k] == false {
				limited[k] = false
			}
		}
		return toJSON(limited), false
	}
	if create, ok := clean["create"].(map[string]any); ok {
		public, _ := clean["image"].(map[string]any)
		ref := images.CommandRef(stringArg(public, "name"), stringArg(public, "id"))
		create["cli"] = "evo vm create <vm-name> --image " + images.ShellQuote(ref) + images.MetaFlags(stringSliceArg(clean, "fields_required"), "<value>")
	}
	return toJSON(clean), false
}

// handleListImages is list_images as it was before image_list: the full
// image objects of the shared catalogue plus the project's own, no
// arguments. Its answer is part of the MCP contract, so it stays; new
// callers should use image_list.
func (s *Registry) handleListImages(ctx context.Context, args map[string]any) (string, bool) {
	eng, err := s.newEngine(nil)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	eng.Cloud.SetToken(tok.Value)

	images, err := eng.Cloud.ListImages(ctx)
	if err != nil {
		return failed(ctx, err, nil), true
	}
	// The shared catalogue does not contain images built inside the project, so
	// they are fetched separately and merged — otherwise a freshly built image
	// is missing from the very list used to find it.
	seen := make(map[string]bool, len(images))
	for _, img := range images {
		seen[img.ID] = true
	}
	own, ownErr := eng.Cloud.ListImagesInProject(ctx, eng.Config.ProjectID)
	for _, img := range own {
		if !seen[img.ID] {
			images = append(images, img)
		}
	}
	public, err := publicImageRows(ctx, images)
	if err != nil {
		return errResult(err), true
	}
	res := map[string]any{"images": public}
	if ownErr != nil {
		res["warning"] = "не удалось получить образы проекта: " + ownErr.Error()
	}
	return toJSON(res), false
}
