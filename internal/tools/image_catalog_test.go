// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Все UUID выдуманы.
const (
	catZone = "00000000-0000-0000-0000-00000000a001"
	catImg1 = "00000000-0000-0000-0000-000000000001"
	catImg2 = "00000000-0000-0000-0000-000000000002"
)

// catalogCloud отдаёт каталог с иконкой и шаблоном — тем, что не должно
// попадать в компактный ответ агенту.
type catalogCloud struct {
	provision.CloudAPI
	detail *provision.ImageDetail
}

func (catalogCloud) SetToken(string) {}
func (catalogCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return []*provision.AvailabilityZone{{ID: catZone, Name: "ru.AZ-1"}}, nil
}
func (catalogCloud) ListImages(_ context.Context, f ...provision.ImageFilter) ([]*provision.Image, error) {
	all := []*provision.Image{
		// Зона без имени: имя берётся из списка зон.
		{ID: catImg1, Name: "astra_1.8.1", DisplayName: "Astra Linux 1.8.1", Type: "marketplace", MinDisk: 20,
			AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: catZone, State: "created", Size: 123}}},
		{ID: catImg2, Name: "AstraLinuxSmolensk1.8.3KES", DisplayName: "Astra Linux Смоленск 1.8.3 KES", Type: "marketplace",
			AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: catZone, AvailabilityZoneName: "ru.AZ-1", State: "created"}}},
	}
	if len(f) > 0 && f[0].Name == "" && f[0].DisplayName != "" {
		return nil, nil // display_name= ничего нового не нашёл
	}
	return all, nil
}
func (catalogCloud) ListImagesInProject(context.Context, string) ([]*provision.Image, error) {
	return nil, nil
}
func (c catalogCloud) GetImage(_ context.Context, id string) (*provision.ImageDetail, error) {
	if c.detail != nil {
		d := *c.detail
		d.ID = id
		return &d, nil
	}
	return &provision.ImageDetail{ID: id, Name: "astra_1.8.1", Type: "marketplace", Icon: "<svg>x</svg>", UserDataTemplate: "#cloud-config",
		MetadataFields: []provision.ImageMetadataField{
			{Name: "name", FieldType: "linux_login", DefaultValue: "user1", MandatoryGroup: "name"},
			{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
			{Name: "linux_password", FieldType: "linux_password", MandatoryGroup: "authentication", Sensitive: true, DefaultValue: "default-secret"},
		},
		AvailZones: []provision.ImageAvailZone{{AvailabilityZoneID: catZone, AvailabilityZoneName: "ru.AZ-1", State: "created"}}}, nil
}

func catalogRegistry(t testing.TB) *Registry {
	return catalogRegistryWithDetail(t, nil)
}

func catalogRegistryWithDetail(t testing.TB, detail *provision.ImageDetail) *Registry {
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:  config.Config{ProjectID: "00000000-0000-0000-0000-0000000000f1", KeyID: "k", Secret: "s"},
			Auth:    staticToken{},
			Cloud:   catalogCloud{detail: detail},
			Printer: output.NewWithWriter(&buf, output.ModeText, false),
		}, nil
	})
	r.SetStateDir(t.TempDir())
	return r
}

func testToolHandler(r *Registry, name string) Handler {
	h := r.handlers[name]
	if r.declOf(name).BindsPreview() {
		if name == "provision" {
			return func(ctx context.Context, args map[string]any) (string, bool) {
				if args["vm_id"] != nil {
					return h(ctx, args)
				}
				return withTestApproval(h)(ctx, args)
			}
		}
		return withTestApproval(h)
	}
	return h
}

func callWithoutNewApproval(t *testing.T, r *Registry, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	text, failed := r.handlers[name](WithConsentSession(t.Context(), NewEphemeralConsentSession("test")), args)
	return decode(t, text), text, failed
}

// withTestApproval models the preview and approval in a single MCP session
// for tests of execution. Consent tests call the actual handler directly.
func withTestApproval(h Handler) Handler {
	return func(ctx context.Context, args map[string]any) (string, bool) {
		if args["confirmed"] != true || HasConsentSession(ctx) || args["preview_id"] != nil {
			return h(ctx, args)
		}
		ctx = WithConsentSession(ctx, NewEphemeralConsentSession("test"))
		text, failed := h(ctx, withoutConsent(args))
		var preview map[string]any
		if json.Unmarshal([]byte(text), &preview) != nil || preview["status"] != "confirmation_required" {
			return text, failed
		}
		confirmed := make(map[string]any, len(args)+1)
		for k, v := range args {
			confirmed[k] = v
		}
		if id, ok := preview["preview_id"].(string); ok {
			confirmed["preview_id"] = id
		}
		return h(ctx, confirmed)
	}
}

func callNamed(t *testing.T, r *Registry, name string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	tl, ok := r.Lookup(name)
	if !ok {
		t.Fatalf("no tool %s", name)
	}
	h := tl.Handler
	if tl.Decl.BindsPreview() {
		h = withTestApproval(h)
	}
	text, isErr := h(context.Background(), args)
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		t.Fatalf("not JSON: %s", text)
	}
	return m, text, isErr
}

// image_list и его алиас list_images: компактные строки — без иконки,
// шаблона и объектов зон; зоны — короткими именами.
func TestImageList_CompactForMCP(t *testing.T) {
	r := catalogRegistry(t)
	for _, name := range []string{"image_list"} {
		m, text, isErr := callNamed(t, r, name, map[string]any{"query": "astra"})
		if isErr {
			t.Fatalf("%s: %s", name, text)
		}
		for _, bad := range []string{"icon", "user_data_template", "availability_zones", "<svg", "size"} {
			if strings.Contains(text, bad) {
				t.Errorf("%s answer has %q: %s", name, bad, text)
			}
		}
		rows, _ := m["images"].([]any)
		if len(rows) != 2 || m["total"] != float64(2) || m["shown"] != float64(2) {
			t.Fatalf("%s: %s", name, text)
		}
		first := rows[0].(map[string]any)
		if first["name"] != "astra_1.8.1" || first["min_disk_gb"] != float64(20) || first["zones_ready"].([]any)[0] != "AZ-1" {
			t.Errorf("%s row: %v", name, first)
		}
	}
	// list_images keeps its pre-image_list answer (MCP contract): full
	// image objects, zones included, no query argument.
	tl, _ := r.Lookup("list_images")
	if tl.Group != "image" || tl.Mutating {
		t.Errorf("list_images: group %q mutating %v", tl.Group, tl.Mutating)
	}
	m, text, isErr := callNamed(t, r, "list_images", nil)
	if rows, _ := m["images"].([]any); isErr || len(rows) == 0 || !strings.Contains(text, "availability_zones") {
		t.Errorf("list_images changed its answer: %s", text)
	}

	if m, _, isErr := callNamed(t, r, "image_list", map[string]any{"type": "gold"}); !isErr || m["error"] == nil || m["reason"] != clierrors.CodeUsage {
		t.Errorf("bad type: %v", m)
	}
	if m, _, isErr := callNamed(t, r, "image_list", map[string]any{"zone": "AZ-9"}); !isErr || m["reason"] != clierrors.CodeNotFound {
		t.Errorf("unknown zone: %v", m)
	}
}

func TestImageGet_ByNameCompactAndFull(t *testing.T) {
	r := catalogRegistry(t)
	m, text, isErr := callNamed(t, r, "image_get", map[string]any{"image": "ASTRA_1.8.1"})
	if isErr {
		t.Fatal(text)
	}
	for _, bad := range []string{`"icon"`, "user_data_template", "<svg", "default-secret"} {
		if strings.Contains(text, bad) {
			t.Errorf("default answer has %q: %s", bad, text)
		}
	}
	if _, dup := m["image"].(map[string]any)["image_metadata"]; dup {
		t.Error("default answer repeats image_metadata: fields[] carries it")
	}
	if m["ready"] != true || m["image"].(map[string]any)["id"] != catImg1 {
		t.Errorf("answer: %v", m)
	}
	fields := m["fields"].([]any)
	if f := fields[2].(map[string]any); f["filled_by"] != "evo" || f["role"] != "password" {
		t.Errorf("password field: %v", f)
	}

	_, text, _ = callNamed(t, r, "image_get", map[string]any{"image_id": catImg1, "full": true})
	if !strings.Contains(text, `"icon"`) || !strings.Contains(text, "#cloud-config") || !strings.Contains(text, `"image_metadata"`) {
		t.Errorf("full=true lacks icon/template/image_metadata: %s", text)
	}

	// Неоднозначная ссылка: USAGE и кандидаты для агента.
	m, _, isErr = callNamed(t, r, "image_get", map[string]any{"image": "astra"})
	cands, _ := m["candidates"].([]any)
	if !isErr || m["reason"] != clierrors.CodeUsage || len(cands) != 2 || cands[0].(map[string]any)["id"] == "" {
		t.Errorf("ambiguous: %v", m)
	}
	if m, _, isErr := callNamed(t, r, "image_get", map[string]any{}); !isErr || m["error"] == nil {
		t.Errorf("no image: %v", m)
	}
}

func TestImageGet_SensitiveDefaultsKeepSummary(t *testing.T) {
	const hidden = "00000000-0000-0000-0000-000000000003"
	for _, tc := range []struct {
		name, id, value, description string
		wantDescription              any // nil when the description is omitted
	}{
		{"digit", catImg1, "0", "version 10", "version 10"},
		{"dash", hidden, "-", "base-os", "base-os"},
		{"login", hidden, "root", "chroot", "chroot"},
		{"boolean", catImg1, "true", "", ""},
		{"padded", catImg1, " false ", "", ""},
		{"six bytes", catImg1, "abcdef", "copied abcdef", "copied [REDACTED]"},
		{"oversize", hidden, "-", strings.Repeat("x", 70_000), nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := catalogRegistryWithDetail(t, &provision.ImageDetail{
				Name: "base-os", Type: "marketplace", Description: tc.description,
				UserDataTemplate: "#cloud-config\n" + tc.description,
				MetadataFields: []provision.ImageMetadataField{
					{Name: "credential", Sensitive: true, DefaultValue: tc.value},
					{Name: "account", MandatoryGroup: "account"},
				},
				AvailZones: []provision.ImageAvailZone{{AvailabilityZoneName: "ru.AZ-1", State: "created"}},
			})
			for _, full := range []bool{false, true} {
				m, text, isErr := callNamed(t, r, "image_get", map[string]any{"image_id": tc.id, "full": full})
				card, _ := m["image"].(map[string]any)
				fields, _ := m["fields"].([]any)
				needs, _ := m["fields_required"].([]any)
				states, _ := m["zone_states"].(map[string]any)
				ready, _ := m["zones_ready"].([]any)
				if isErr || card["id"] != tc.id || len(fields) != 2 || len(needs) != 1 || needs[0] != "account" ||
					states["ru.AZ-1"] != "created" || len(ready) != 1 || ready[0] != "AZ-1" {
					t.Fatalf("full=%t: missing image data: %.500s", full, text)
				}
				if tc.id == hidden && (m["available_in_project"] != false || m["create"] != nil) {
					t.Fatalf("full=%t: lost project restriction", full)
				}
				if _, ok := fields[0].(map[string]any)["default_value"]; ok || strings.Contains(text, "abcdef") {
					t.Fatalf("full=%t: exposed sensitive default", full)
				}
				if card["description"] != tc.wantDescription {
					t.Fatalf("full=%t: unexpected description", full)
				}
				if tc.wantDescription == nil {
					if m["warning"] == nil {
						t.Fatalf("full=%t: unsafe oversized image", full)
					}
					continue
				}
				if strings.Contains(text, clierrors.RedactedBody()) {
					t.Fatalf("full=%t: unexpected masking: %.500s", full, text)
				}
				if full {
					metadata, _ := card["image_metadata"].([]any)
					if len(metadata) != 2 {
						t.Fatal("full card lost metadata")
					}
					if _, ok := metadata[0].(map[string]any)["default_value"]; ok {
						t.Fatal("full card exposed sensitive default")
					}
				}
			}
		})
	}
}

func TestImageGet_ShortActiveSecretStillRedacts(t *testing.T) {
	r := catalogRegistryWithDetail(t, &provision.ImageDetail{
		Name: "base-os", Type: "marketplace", Description: "echo xy12",
		MetadataFields: []provision.ImageMetadataField{{Name: "xy12", Sensitive: true, DefaultValue: "xy12"}},
	})
	ctx := httpretry.WithActiveSecrets(t.Context(), "xy12")
	for _, full := range []bool{false, true} {
		text, isErr := r.handleImageGet(ctx, map[string]any{"image_id": catImg1, "full": full})
		var m map[string]any
		if isErr || json.Unmarshal([]byte(text), &m) != nil || strings.Contains(text, "xy12") ||
			m["warning"] != clierrors.RedactedBody() || m["create"] != nil {
			t.Fatalf("full=%t: unsafe image response", full)
		}
	}
}

// PriceCalculation: у подделки нет API цены — превью берёт оценку по карте.
func (catalogCloud) PriceCalculation(context.Context, string, provision.PriceCalculationRequest) (*provision.PriceCalculation, error) {
	return nil, errNoPriceAPI
}

func TestImageList_RedactionBudgetPerRow(t *testing.T) {
	const token = "eyJmb28iOiJiYXIifQ.eyJ0ZXN0IjoxfQ.fixture-signature"
	zn := zoneNamer{ctx: t.Context()}
	zone := zn.short(provision.ImageAvailZone{AvailabilityZoneName: token})
	if strings.Contains(zone, "fixture-signature") {
		t.Fatal("abbreviating the zone exposed a credential")
	}
	rows := make([]imageRow, 128)
	for i := range rows {
		rows[i] = imageRow{ID: catImg1, Name: "ubuntu", DisplayName: strings.Repeat("x", 550) + " Bearer fixture-credential", ZonesReady: []string{"AZ-1"}}
	}
	public, err := publicImageRows(t.Context(), rows)
	if err != nil || len(public) != len(rows) {
		t.Fatalf("got %d rows: %v", len(public), err)
	}
	for i, row := range public {
		if row.ID != catImg1 || row.Name != "ubuntu" || !strings.HasSuffix(row.DisplayName, "Bearer [REDACTED]") || !strings.HasSuffix(rows[i].DisplayName, "fixture-credential") {
			t.Fatalf("row %d not sanitized independently", i)
		}
	}
}
