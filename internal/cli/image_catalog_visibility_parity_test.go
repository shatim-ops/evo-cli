// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

const (
	parityVisUbuntuID        = "00000000-0000-4000-8000-000000000101"
	parityVisAstraID         = "00000000-0000-4000-8000-000000000102"
	parityVisNamelessID      = "00000000-0000-4000-8000-000000000105"
	parityVisPrivateNoProjID = "00000000-0000-4000-8000-000000000106"
	parityVisForeignID       = "00000000-0000-4000-8000-0000000001ff"
	parityVisOtherProj       = "00000000-0000-4000-8000-000000000999"
)

type visibilityFaultSpec struct {
	name       string
	status     int
	body       string
	readErr    error
	wantReason string
	wantExit   int
	want403    bool
	untrusted  bool
	humanEN    string
	humanRU    string
}

func visibilityFaultSpecs() []visibilityFaultSpec {
	return []visibilityFaultSpec{
		{
			name:       "timeout",
			readErr:    context.DeadlineExceeded,
			wantReason: clerrors.CodeAPIUnreachable,
			wantExit:   clerrors.ExitGeneral,
			humanEN:    "timed out reading /api/v1/images",
			humanRU:    "истекло время ожидания ответа /api/v1/images",
		},
		{
			name:       "http_403",
			status:     http.StatusForbidden,
			body:       `{"message":"permission denied for project images"}`,
			wantReason: clerrors.CodeAuthFailed,
			wantExit:   clerrors.ExitAuth,
			want403:    true,
			untrusted:  true,
			humanEN:    "access denied (403)",
			humanRU:    "доступ запрещён (403)",
		},
		{
			name:       "http_429",
			status:     http.StatusTooManyRequests,
			body:       `{"message":"rate limit exceeded"}`,
			wantReason: clerrors.CodeAPIRateLimited,
			wantExit:   clerrors.ExitAPI,
			untrusted:  true,
			humanEN:    "rate limit",
			humanRU:    "превышен лимит",
		},
		{
			name:       "http_503",
			status:     http.StatusServiceUnavailable,
			body:       `{"message":"backend temporarily unavailable"}`,
			wantReason: clerrors.CodeAPIError,
			wantExit:   clerrors.ExitAPI,
			untrusted:  true,
			humanEN:    "503",
			humanRU:    "503",
		},
		{
			name:       "canceled",
			readErr:    context.Canceled,
			wantReason: clerrors.ReasonInterrupted,
			wantExit:   clerrors.ExitInterrupted,
			humanEN:    "interrupted",
			humanRU:    "прервано",
		},
	}
}

type parityOwnPage struct {
	status int
	body   string
}

// visibilityParityCloud delegates image catalogue calls to a real CloudRuAdapter
// over a controllable RoundTripper, while stubbing non-image reads and failing
// on any cloud mutation.
type visibilityParityCloud struct {
	previewCloud
	adapter *provision.CloudRuAdapter

	mu                   sync.Mutex
	failOwn              *visibilityFaultSpec
	failProjView         *visibilityFaultSpec
	failNamelessProjView *visibilityFaultSpec
	failDetail           *visibilityFaultSpec
	ownPages             []parityOwnPage
	ownPageIdx           int
	sharedPage           *parityOwnPage
	projViewPage         *parityOwnPage
	extraImages          []provision.Image
	hiddenIDs            map[string]bool
	ownReads             int
	projViewReads        int
	detailReads          int
	mutations            []string
}

func newVisibilityParityCloud() *visibilityParityCloud {
	c := &visibilityParityCloud{
		hiddenIDs: map[string]bool{parityVisAstraID: true},
	}
	c.adapter = provision.NewCloudRuAdapter(&http.Client{Transport: httpretry.UserAgent(c)}, "https://fixture.invalid")
	c.adapter.SetToken("fixture-visibility-token")
	c.adapter.Backoff = time.Millisecond
	return c
}

func (c *visibilityParityCloud) ListImages(ctx context.Context, filter ...provision.ImageFilter) ([]*provision.Image, error) {
	return c.adapter.ListImages(ctx, filter...)
}

func (c *visibilityParityCloud) ListImagesInProject(ctx context.Context, projectID string) ([]*provision.Image, error) {
	return c.adapter.ListImagesInProject(ctx, projectID)
}

func (c *visibilityParityCloud) GetImage(ctx context.Context, id string) (*provision.ImageDetail, error) {
	return c.adapter.GetImage(ctx, id)
}

func (c *visibilityParityCloud) CreateVM(_ context.Context, _ provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.mutations = append(c.mutations, "CreateVM")
	c.mu.Unlock()
	return nil, fmt.Errorf("unexpected CreateVM")
}

func (c *visibilityParityCloud) CreateFloatingIP(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.mutations = append(c.mutations, "CreateFloatingIP")
	c.mu.Unlock()
	return nil, fmt.Errorf("unexpected CreateFloatingIP")
}

func (c *visibilityParityCloud) resetCounts() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ownReads, c.projViewReads, c.detailReads = 0, 0, 0
	c.ownPageIdx = 0
	c.mutations = nil
}

func (c *visibilityParityCloud) RoundTrip(r *http.Request) (*http.Response, error) {
	c.mu.Lock()
	failOwn := c.failOwn
	failProjView := c.failProjView
	failNamelessProjView := c.failNamelessProjView
	failDetail := c.failDetail
	ownPages := c.ownPages
	sharedPage := c.sharedPage
	projViewPage := c.projViewPage
	extraImages := append([]provision.Image(nil), c.extraImages...)
	hidden := make(map[string]bool, len(c.hiddenIDs))
	for k, v := range c.hiddenIDs {
		hidden[k] = v
	}
	c.mu.Unlock()

	resp := func(status int, body string) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
			Request:    r,
		}, nil
	}

	if strings.HasPrefix(r.URL.Path, "/api/v1/images/") {
		id := strings.TrimPrefix(r.URL.Path, "/api/v1/images/")
		c.mu.Lock()
		c.detailReads++
		c.mu.Unlock()
		if failDetail != nil {
			if failDetail.readErr != nil {
				return nil, failDetail.readErr
			}
			return resp(failDetail.status, failDetail.body)
		}
		switch id {
		case parityVisUbuntuID:
			return resp(http.StatusOK, fmt.Sprintf(`{"id":%q,"name":"Ubuntu-24.04","display_name":"Ubuntu 24.04","type":"public","min_disk":10,"availability_zones":[{"availability_zone_id":%q,"availability_zone_name":"ru.AZ-2","state":"created"}],"image_metadata":[{"name":"name","field_type":"linux_login","default_value":"user1","mandatory_group":"name"},{"name":"public_key","field_type":"public_key","mandatory_group":"authentication"}]}`, parityVisUbuntuID, pvZone))
		case parityVisAstraID:
			return resp(http.StatusOK, fmt.Sprintf(`{"id":%q,"name":"AstraLinuxSmolensk1.8.3KES","display_name":"Astra Linux 1.8.3","type":"marketplace","min_disk":10,"availability_zones":[{"availability_zone_id":%q,"availability_zone_name":"ru.AZ-2","state":"created"}],"image_metadata":[{"name":"name","field_type":"linux_login","default_value":"user1","mandatory_group":"name"},{"name":"public_key","field_type":"public_key","mandatory_group":"authentication"}]}`, parityVisAstraID, pvZone))
		case parityVisNamelessID:
			return resp(http.StatusOK, fmt.Sprintf(`{"id":%q,"type":"public","min_disk":10,"availability_zones":[{"availability_zone_id":%q,"availability_zone_name":"ru.AZ-2","state":"created"}],"image_metadata":[{"name":"name","field_type":"linux_login","default_value":"user1","mandatory_group":"name"},{"name":"public_key","field_type":"public_key","mandatory_group":"authentication"}]}`, parityVisNamelessID, pvZone))
		case parityVisPrivateNoProjID:
			return resp(http.StatusOK, fmt.Sprintf(`{"id":%q,"type":"private"}`, parityVisPrivateNoProjID))
		case parityVisForeignID:
			return resp(http.StatusOK, fmt.Sprintf(`{"id":%q,"name":"foreign-secret-image","type":"private","project_id":%q}`, parityVisForeignID, parityVisOtherProj))
		default:
			return resp(http.StatusNotFound, `{"message":"image missing"}`)
		}
	}

	if r.URL.Path == "/api/v1/images" {
		q := r.URL.Query()
		proj := q.Get("project_id")
		nameFilter := strings.ToLower(q.Get("name"))
		displayFilter := strings.ToLower(q.Get("display_name"))

		if proj != "" {
			// Project-scoped list without name/display_name is ListImagesInProject
			// (or nameless MissingFromProject visibility check).
			if nameFilter == "" && displayFilter == "" {
				c.mu.Lock()
				c.ownReads++
				idx := c.ownPageIdx
				if len(ownPages) > 0 && idx < len(ownPages) {
					c.ownPageIdx++
				}
				c.mu.Unlock()
				if len(ownPages) > 0 {
					if idx >= len(ownPages) {
						idx = len(ownPages) - 1
					}
					return resp(ownPages[idx].status, ownPages[idx].body)
				}
				if failOwn != nil {
					if failOwn.readErr != nil {
						return nil, failOwn.readErr
					}
					return resp(failOwn.status, failOwn.body)
				}
				if failNamelessProjView != nil {
					if failNamelessProjView.readErr != nil {
						return nil, failNamelessProjView.readErr
					}
					return resp(failNamelessProjView.status, failNamelessProjView.body)
				}
				return resp(http.StatusOK, `{"items":[],"total":0}`)
			}
			c.mu.Lock()
			c.projViewReads++
			c.mu.Unlock()
			if failProjView != nil {
				if failProjView.readErr != nil {
					return nil, failProjView.readErr
				}
				return resp(failProjView.status, failProjView.body)
			}
			if projViewPage != nil {
				return resp(projViewPage.status, projViewPage.body)
			}
		} else if sharedPage != nil {
			return resp(sharedPage.status, sharedPage.body)
		}

		all := []provision.Image{
			{
				ID:          parityVisUbuntuID,
				Name:        "Ubuntu-24.04",
				DisplayName: "Ubuntu 24.04",
				Type:        provision.ImageTypePublic,
				AvailZones:  []provision.ImageAvailZone{{AvailabilityZoneID: pvZone, AvailabilityZoneName: "ru.AZ-2", State: "created"}},
			},
			{
				ID:          parityVisAstraID,
				Name:        "AstraLinuxSmolensk1.8.3KES",
				DisplayName: "Astra Linux 1.8.3",
				Type:        provision.ImageTypeMarketplace,
				AvailZones:  []provision.ImageAvailZone{{AvailabilityZoneID: pvZone, AvailabilityZoneName: "ru.AZ-2", State: "created"}},
			},
		}
		all = append(all, extraImages...)
		var items []provision.Image
		for _, img := range all {
			if proj != "" && hidden[img.ID] {
				continue
			}
			if nameFilter != "" && !strings.Contains(strings.ToLower(img.Name), nameFilter) {
				continue
			}
			if displayFilter != "" && !strings.Contains(strings.ToLower(img.DisplayName), displayFilter) {
				continue
			}
			items = append(items, img)
		}
		if items == nil {
			items = []provision.Image{}
		}
		payload, _ := json.Marshal(map[string]any{"items": items, "total": len(items)})
		return resp(http.StatusOK, string(payload))
	}

	return resp(http.StatusNotFound, `{"message":"unexpected route"}`)
}

func setupVisibilityParityEnv(t *testing.T, cloud *visibilityParityCloud, evoYAML string, withCompose bool) string {
	t.Helper()
	dir := t.TempDir()
	t.Chdir(dir)
	isolateHome(t)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
	t.Setenv("CLOUDRU_SECRET", fakeSecret)
	t.Setenv("EVO_LANG", "en")
	if evoYAML != "" {
		if err := os.WriteFile(filepath.Join(dir, ".evo.yaml"), []byte(evoYAML), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if withCompose {
		compose := "services:\n  web:\n    image: nginx:1.27\n    ports:\n      - \"80:80\"\n"
		if err := os.WriteFile(filepath.Join(dir, "docker-compose.yml"), []byte(compose), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	withCloud(t, cloud)
	t.Setenv("CLOUDRU_PROJECT_ID", pvProject)
	t.Setenv("CLOUDRU_REGION", pvZone)
	t.Setenv("CLOUDRU_IMAGE_ID", "")
	return dir
}

func newBoundParityMCP(t *testing.T) *mcp.Server {
	t.Helper()
	s := mcp.New(func(o map[string]any) (*engine.Engine, error) {
		if p, _ := o["ProjectID"].(string); p != "" {
			if err := checkAllowedProject(projectscope.New([]string{pvProject}), p, ""); err != nil {
				return nil, err
			}
		}
		if o == nil {
			o = map[string]any{}
		}
		return toolEngine(o)
	}, "fixture")
	s.SetProjectBound()
	declareStateDir(s)
	return s
}

func callParityMCP(t *testing.T, transport, tool string, args map[string]any) (map[string]any, string, bool) {
	t.Helper()
	s := newBoundParityMCP(t)
	var raw []byte
	if transport == "stdio" {
		raw = stdioRaw(t, s, tool, args)
	} else {
		h := mcp.NewHTTPHandler(s, mcp.HTTPOptions{})
		ts := httptest.NewServer(h)
		defer ts.Close()
		defer h.Close()
		body := roRequest("tools/call", map[string]any{"name": tool, "arguments": args})
		req, err := http.NewRequest(http.MethodPost, ts.URL+"/mcp", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		resp, err := ts.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		raw, err = io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != http.StatusOK {
			t.Fatalf("HTTP %d: %s (%v)", resp.StatusCode, raw, err)
		}
	}
	ans, _ := roDecode(t, raw)
	var m map[string]any
	if err := json.Unmarshal([]byte(ans.text), &m); err != nil {
		t.Fatalf("%s %s: non-JSON answer %q: %v", transport, tool, ans.text, err)
	}
	return m, ans.text, ans.isErr
}

func runCLIJSONFailure(t *testing.T, args ...string) (int, map[string]any, string) {
	t.Helper()
	newProcess()
	full := append([]string{"--json"}, args...)
	code, stdout, stderr := runCLI(t, "", full...)
	if stdout != "" {
		t.Errorf("CLI --json failure %v wrote stdout: %q", args, stdout)
	}
	var env struct {
		Error output.ErrorBody `json:"error"`
	}
	if err := json.Unmarshal([]byte(lastLine(stderr)), &env); err != nil {
		t.Fatalf("CLI --json %v: stderr is not JSON (%v): %s", args, err, stderr)
	}
	fields := map[string]any{}
	for k, v := range env.Error.Details {
		fields[k] = v
	}
	if len(env.Error.Untrusted) > 0 {
		merged, _ := fields["_untrusted"].([]any)
		for _, u := range env.Error.Untrusted {
			if u == "message" {
				merged = append(merged, "error")
			} else {
				merged = append(merged, u)
			}
		}
		fields["_untrusted"] = merged
	}
	fields["reason"] = env.Error.Reason
	fields["error"] = env.Error.Message
	fields["hint"] = env.Error.Hint
	fields["code"] = env.Error.Code
	return code, fields, stderr
}

func assertMachineFault(t *testing.T, surface string, fields map[string]any, exit int, tc visibilityFaultSpec) {
	t.Helper()
	if fields["reason"] != tc.wantReason {
		t.Errorf("%s/%s: reason=%v, want %s (fields=%v)", surface, tc.name, fields["reason"], tc.wantReason, fields)
	}
	if surface == "CLI" && exit != tc.wantExit {
		t.Errorf("%s/%s: exit=%d, want %d (fields=%v)", surface, tc.name, exit, tc.wantExit, fields)
	}
	if tc.want403 {
		if fields["access_denied"] != true || fields["http_status"] != float64(403) {
			t.Errorf("%s/%s: missing access_denied/http_status: %v", surface, tc.name, fields)
		}
	}
	if tc.untrusted {
		u, _ := fields["_untrusted"].([]any)
		if !slices.Contains(u, any("error")) {
			t.Errorf("%s/%s: _untrusted %v missing \"error\" (fields=%v)", surface, tc.name, fields["_untrusted"], fields)
		}
	}
}

func assertHumanCLIError(t *testing.T, lang string, args []string, wantExit int, wantSubstrs ...string) {
	t.Helper()
	if len(wantSubstrs) == 0 {
		t.Fatalf("%s %v: assertHumanCLIError requires at least one expected localized substring", lang, args)
	}
	was := i18n.Lang()
	i18n.SetLang(lang)
	t.Setenv("EVO_LANG", lang)
	t.Cleanup(func() { i18n.SetLang(was) })
	newProcess()
	code, _, stderr := runCLI(t, "", args...)
	if code != wantExit {
		t.Errorf("%s %v: exit=%d, want %d; stderr=%s", lang, args, code, wantExit, stderr)
	}
	low := strings.ToLower(stderr)
	for _, wantSubstr := range wantSubstrs {
		if wantSubstr == "" {
			t.Fatalf("%s %v: empty wantSubstr is forbidden", lang, args)
		}
		if !strings.Contains(low, strings.ToLower(wantSubstr)) {
			t.Errorf("%s %v: stderr lacks %q:\n%s", lang, args, wantSubstr, stderr)
		}
	}
	for _, line := range strings.Split(low, "\n") {
		if strings.HasPrefix(line, "warning:") || strings.HasPrefix(line, "предупреждение:") {
			continue
		}
		if strings.Contains(line, "not found") || strings.Contains(line, "не найден") {
			t.Errorf("%s %v: human error must not claim not-found:\n%s", lang, args, stderr)
		}
	}
}

func humanFaultSubstrs(lang, prefixEN, prefixRU string, tc visibilityFaultSpec) []string {
	if tc.name == "canceled" {
		if lang == i18n.RU {
			return []string{"ошибка:", tc.humanRU}
		}
		return []string{"error:", tc.humanEN}
	}
	if lang == i18n.RU {
		return []string{prefixRU, tc.humanRU}
	}
	return []string{prefixEN, tc.humanEN}
}

func TestImageCatalogVisibilityParity_Provision(t *testing.T) {
	// Test both .evo.yaml image:/image_id: and explicit arguments across CLI --json, CLI text (EN/RU), stdio, HTTP.
	for _, tc := range visibilityFaultSpecs() {
		t.Run("own_images_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.failOwn = &tc
			setupVisibilityParityEnv(t, cloud, "image: my-private-missing\n", false)

			// CLI --json from .evo.yaml and explicit --image
			for _, cliArgs := range [][]string{
				{"--yes", "vm", "create", "web", "--no-public-ip", "--meta", "public_key=" + vmCreateOwnerKey},
				{"--yes", "vm", "create", "web", "--image", "my-private-missing", "--no-public-ip", "--meta", "public_key=" + vmCreateOwnerKey},
			} {
				code, fields, _ := runCLIJSONFailure(t, cliArgs...)
				assertMachineFault(t, "CLI", fields, code, tc)
			}
			// CLI text EN & RU
			assertHumanCLIError(t, i18n.EN, []string{"--yes", "vm", "create", "web", "--image", "my-private-missing", "--no-public-ip"}, tc.wantExit, humanFaultSubstrs(i18n.EN, "read project images", "чтение образов проекта", tc)...)
			assertHumanCLIError(t, i18n.RU, []string{"--yes", "vm", "create", "web", "--image", "my-private-missing", "--no-public-ip"}, tc.wantExit, humanFaultSubstrs(i18n.RU, "read project images", "чтение образов проекта", tc)...)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)

			// MCP stdio and Streamable HTTP (explicit image and .evo.yaml image)
			for _, transport := range []string{"stdio", "HTTP"} {
				for _, args := range []map[string]any{
					{"name": "web", "no_public_ip": true, "confirmed": true, "image_metadata": map[string]any{"public_key": vmCreateOwnerKey}},
					{"name": "web", "image": "my-private-missing", "no_public_ip": true, "confirmed": true, "image_metadata": map[string]any{"public_key": vmCreateOwnerKey}},
				} {
					m, _, isErr := callParityMCP(t, transport, "provision", args)
					if !isErr {
						t.Fatalf("%s provision expected error, got %v", transport, m)
					}
					assertMachineFault(t, transport, m, 0, tc)
				}
			}
			if len(cloud.mutations) != 0 {
				t.Errorf("mutations happened on error: %v", cloud.mutations)
			}
		})

		t.Run("project_view_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.failProjView = &tc
			setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisUbuntuID+"\n", false)

			for _, cliArgs := range [][]string{
				{"--yes", "vm", "create", "web", "--no-public-ip", "--meta", "public_key=" + vmCreateOwnerKey},
				{"--yes", "vm", "create", "web", "--image", "Ubuntu-24.04", "--no-public-ip", "--meta", "public_key=" + vmCreateOwnerKey},
				{"--yes", "vm", "create", "web", "--image", parityVisUbuntuID, "--no-public-ip", "--meta", "public_key=" + vmCreateOwnerKey},
			} {
				code, fields, _ := runCLIJSONFailure(t, cliArgs...)
				assertMachineFault(t, "CLI", fields, code, tc)
			}
			for _, transport := range []string{"stdio", "HTTP"} {
				for _, args := range []map[string]any{
					{"name": "web", "no_public_ip": true, "confirmed": true, "image_metadata": map[string]any{"public_key": vmCreateOwnerKey}},
					{"name": "web", "image": "Ubuntu-24.04", "no_public_ip": true, "confirmed": true, "image_metadata": map[string]any{"public_key": vmCreateOwnerKey}},
					{"name": "web", "image_id": parityVisUbuntuID, "no_public_ip": true, "confirmed": true, "image_metadata": map[string]any{"public_key": vmCreateOwnerKey}},
				} {
					m, _, isErr := callParityMCP(t, transport, "provision", args)
					if !isErr {
						t.Fatalf("%s provision expected fail-closed error, got %v", transport, m)
					}
					assertMachineFault(t, transport, m, 0, tc)
				}
			}
			if len(cloud.mutations) != 0 {
				t.Errorf("mutations happened on visibility failure: %v", cloud.mutations)
			}
		})
	}

	// Complete read: absent -> NOT_FOUND/4; NotInProject -> NOT_FOUND/4 with NotInProjectError.
	t.Run("complete_absent_and_not_in_project", func(t *testing.T) {
		cloud := newVisibilityParityCloud()
		setupVisibilityParityEnv(t, cloud, "", false)

		code, fields, _ := runCLIJSONFailure(t, "--yes", "vm", "create", "web", "--image", "no-such-image", "--no-public-ip")
		if code != clerrors.ExitNotFound || fields["reason"] != clerrors.CodeNotFound {
			t.Errorf("absent: exit=%d fields=%v", code, fields)
		}
		code, fields, _ = runCLIJSONFailure(t, "--yes", "vm", "create", "web", "--image", "AstraLinuxSmolensk1.8.3KES", "--no-public-ip")
		if code != clerrors.ExitNotFound || fields["reason"] != clerrors.CodeNotFound || !strings.Contains(fmt.Sprint(fields["error"]), "not available to the project") {
			t.Errorf("not in project: exit=%d fields=%v", code, fields)
		}
	})
}

func TestImageCatalogVisibilityParity_DeployAndPlan(t *testing.T) {
	for _, tc := range visibilityFaultSpecs() {
		t.Run("deploy_own_images_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.failOwn = &tc
			setupVisibilityParityEnv(t, cloud, "image: my-private-missing\n", true)

			// deploy --dry-run and deploy --yes via CLI --json
			for _, cliArgs := range [][]string{
				{"deploy", "--dry-run"},
				{"deploy", "--yes"},
				{"deploy", "--yes", "--image", "my-private-missing"},
				{"deploy", "plan", "--mode", "manual", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey},
			} {
				code, fields, _ := runCLIJSONFailure(t, cliArgs...)
				assertMachineFault(t, "CLI", fields, code, tc)
			}
			assertHumanCLIError(t, i18n.EN, []string{"deploy", "--dry-run"}, tc.wantExit, humanFaultSubstrs(i18n.EN, "read project images", "чтение образов проекта", tc)...)
			assertHumanCLIError(t, i18n.RU, []string{"deploy", "--dry-run"}, tc.wantExit, humanFaultSubstrs(i18n.RU, "read project images", "чтение образов проекта", tc)...)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)

			for _, transport := range []string{"stdio", "HTTP"} {
				for _, call := range []struct {
					tool string
					args map[string]any
				}{
					{"deploy", map[string]any{}},
					{"deploy", map[string]any{"image": "my-private-missing", "confirmed": true}},
					{"deploy_plan", map[string]any{"mode": "manual", "zone": pvZone, "flavor": "lowcost10-2-4", "ssh_key": vmCreateOwnerKey}},
				} {
					m, _, isErr := callParityMCP(t, transport, call.tool, call.args)
					if !isErr {
						t.Fatalf("%s %s expected error, got %v", transport, call.tool, m)
					}
					assertMachineFault(t, transport, m, 0, tc)
				}
			}
			if len(cloud.mutations) != 0 {
				t.Errorf("mutations happened: %v", cloud.mutations)
			}
		})

		t.Run("deploy_project_view_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.failProjView = &tc
			setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisUbuntuID+"\n", true)

			for _, cliArgs := range [][]string{
				{"deploy", "--dry-run"},
				{"deploy", "--yes"},
				{"deploy", "--yes", "--image", "Ubuntu-24.04"},
				{"deploy", "plan", "--mode", "manual", "--image", "Ubuntu-24.04", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey},
			} {
				code, fields, _ := runCLIJSONFailure(t, cliArgs...)
				assertMachineFault(t, "CLI", fields, code, tc)
			}
			for _, transport := range []string{"stdio", "HTTP"} {
				for _, call := range []struct {
					tool string
					args map[string]any
				}{
					{"deploy", map[string]any{}},
					{"deploy", map[string]any{"image_id": parityVisUbuntuID, "confirmed": true}},
					{"deploy_plan", map[string]any{"mode": "manual", "image": "Ubuntu-24.04", "zone": pvZone, "flavor": "lowcost10-2-4", "ssh_key": vmCreateOwnerKey}},
				} {
					m, _, isErr := callParityMCP(t, transport, call.tool, call.args)
					if !isErr {
						t.Fatalf("%s %s expected fail-closed error, got %v", transport, call.tool, m)
					}
					assertMachineFault(t, transport, m, 0, tc)
				}
			}
			if len(cloud.mutations) != 0 {
				t.Errorf("mutations happened: %v", cloud.mutations)
			}
		})
	}
}

func TestImageCatalogVisibilityParity_Init(t *testing.T) {
	for _, tc := range visibilityFaultSpecs() {
		t.Run("own_images_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			dir := setupVisibilityParityEnv(t, cloud, "", false)
			cloud.failOwn = &tc

			code, fields, _ := runCLIJSONFailure(t, "init", "--non-interactive", "--image", "my-private-missing")
			assertMachineFault(t, "CLI", fields, code, tc)
			assertHumanCLIError(t, i18n.EN, []string{"init", "--non-interactive", "--image", "my-private-missing"}, tc.wantExit, humanFaultSubstrs(i18n.EN, "read project images", "чтение образов проекта", tc)...)
			assertHumanCLIError(t, i18n.RU, []string{"init", "--non-interactive", "--image", "my-private-missing"}, tc.wantExit, humanFaultSubstrs(i18n.RU, "read project images", "чтение образов проекта", tc)...)
			if _, err := os.Stat(filepath.Join(dir, ".evo.yaml")); err == nil {
				t.Errorf("init created .evo.yaml on error")
			}
		})

		t.Run("project_view_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			dir := setupVisibilityParityEnv(t, cloud, "", false)
			cloud.failProjView = &tc

			for _, ref := range []string{"Ubuntu-24.04", parityVisUbuntuID} {
				code, fields, _ := runCLIJSONFailure(t, "init", "--non-interactive", "--image", ref)
				assertMachineFault(t, "CLI", fields, code, tc)
			}
			assertHumanCLIError(t, i18n.EN, []string{"init", "--non-interactive", "--image", "Ubuntu-24.04"}, tc.wantExit, humanFaultSubstrs(i18n.EN, "check image visibility in project", "проверка доступности образа в проекте", tc)...)
			assertHumanCLIError(t, i18n.RU, []string{"init", "--non-interactive", "--image", "Ubuntu-24.04"}, tc.wantExit, humanFaultSubstrs(i18n.RU, "check image visibility in project", "проверка доступности образа в проекте", tc)...)
			if _, err := os.Stat(filepath.Join(dir, ".evo.yaml")); err == nil {
				t.Errorf("init created .evo.yaml on project view failure")
			}
		})
	}

	t.Run("complete_absent_and_not_in_project", func(t *testing.T) {
		cloud := newVisibilityParityCloud()
		dir := setupVisibilityParityEnv(t, cloud, "", false)

		code, fields, _ := runCLIJSONFailure(t, "init", "--non-interactive", "--image", "no-such-image")
		if code != clerrors.ExitNotFound || fields["reason"] != clerrors.CodeNotFound {
			t.Errorf("init absent: exit=%d fields=%v", code, fields)
		}
		code, fields, _ = runCLIJSONFailure(t, "init", "--non-interactive", "--image", parityVisAstraID)
		if code != clerrors.ExitNotFound || fields["reason"] != clerrors.CodeNotFound || !strings.Contains(fmt.Sprint(fields["error"]), "not available to the project") {
			t.Errorf("init not in project: exit=%d fields=%v", code, fields)
		}
		if _, err := os.Stat(filepath.Join(dir, ".evo.yaml")); err == nil {
			t.Errorf("init created .evo.yaml on refusal")
		}
	})
}

func TestImageCatalogVisibilityParity_ImageGet(t *testing.T) {
	// 1. Image absent from shared catalogue + project own images read fails -> propagates error (never false NOT_FOUND).
	for _, tc := range visibilityFaultSpecs() {
		t.Run("own_images_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.failOwn = &tc
			setupVisibilityParityEnv(t, cloud, "", false)

			code, fields, _ := runCLIJSONFailure(t, "image", "get", "my-private-missing")
			assertMachineFault(t, "CLI", fields, code, tc)
			assertHumanCLIError(t, i18n.EN, []string{"image", "get", "my-private-missing"}, tc.wantExit, humanFaultSubstrs(i18n.EN, "read project images", "чтение образов проекта", tc)...)
			assertHumanCLIError(t, i18n.RU, []string{"image", "get", "my-private-missing"}, tc.wantExit, humanFaultSubstrs(i18n.RU, "read project images", "чтение образов проекта", tc)...)
			t.Setenv("EVO_LANG", "en")
			i18n.SetLang(i18n.EN)

			for _, transport := range []string{"stdio", "HTTP"} {
				m, _, isErr := callParityMCP(t, transport, "image_get", map[string]any{"image": "my-private-missing"})
				if !isErr {
					t.Fatalf("%s image_get expected error, got %v", transport, m)
				}
				assertMachineFault(t, transport, m, 0, tc)
			}
		})
	}

	// 2. Shared image found + project visibility check fails -> read-only card explicitly reports
	// unverified visibility (no "create" offered; warning marked untrusted); canceled -> INTERRUPTED/130.
	for _, tc := range visibilityFaultSpecs() {
		t.Run("project_view_fail/"+tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.failProjView = &tc
			setupVisibilityParityEnv(t, cloud, "", false)

			if tc.name == "canceled" {
				for _, ref := range []string{"Ubuntu-24.04", parityVisUbuntuID} {
					code, fields, _ := runCLIJSONFailure(t, "image", "get", ref)
					assertMachineFault(t, "CLI", fields, code, tc)
					for _, transport := range []string{"stdio", "HTTP"} {
						m, _, isErr := callParityMCP(t, transport, "image_get", map[string]any{"image": ref})
						if !isErr {
							t.Fatalf("%s image_get canceled expected error, got %v", transport, m)
						}
						assertMachineFault(t, transport, m, 0, tc)
					}
				}
				return
			}

			checkUnverifiedCard := func(t *testing.T, surface string, m map[string]any) {
				t.Helper()
				if m["project_visibility_checked"] != false {
					t.Errorf("%s: project_visibility_checked=%v, want false: %v", surface, m["project_visibility_checked"], m)
				}
				if m["project_visibility_reason"] != tc.wantReason {
					t.Errorf("%s: project_visibility_reason=%v, want %s: %v", surface, m["project_visibility_reason"], tc.wantReason, m)
				}
				if _, hasCreate := m["create"]; hasCreate {
					t.Errorf("%s: card with unverified visibility must not offer create: %v", surface, m)
				}
				if _, hasAvail := m["available_in_project"]; hasAvail {
					t.Errorf("%s: card with unverified visibility must not claim available_in_project: %v", surface, m)
				}
				if w, _ := m["warning"].(string); w == "" {
					t.Errorf("%s: missing warning: %v", surface, m)
				}
				u, _ := m["_untrusted"].([]any)
				if !slices.Contains(u, any("warning")) {
					t.Errorf("%s: _untrusted %v missing \"warning\"", surface, m["_untrusted"])
				}
			}

			for _, ref := range []string{"Ubuntu-24.04", parityVisUbuntuID} {
				// CLI --json
				newProcess()
				code, stdout, stderr := runCLI(t, "", "--json", "image", "get", ref)
				if code != 0 {
					t.Fatalf("CLI --json image get %s: exit=%d stderr=%s", ref, code, stderr)
				}
				var cliObj map[string]any
				if err := json.Unmarshal([]byte(stdout), &cliObj); err != nil {
					t.Fatalf("CLI --json image get %s: %v (%s)", ref, err, stdout)
				}
				checkUnverifiedCard(t, "CLI", cliObj)

				// MCP stdio and Streamable HTTP
				for _, transport := range []string{"stdio", "HTTP"} {
					m, _, isErr := callParityMCP(t, transport, "image_get", map[string]any{"image": ref})
					if isErr {
						t.Fatalf("%s image_get %s unexpected error: %v", transport, ref, m)
					}
					checkUnverifiedCard(t, transport, m)
				}
			}

			// Human output (EN & RU): explicit unverified status, no "Create a VM:" / "Создать ВМ:".
			for _, langCheck := range []struct {
				lang      string
				wantLine  string
				forbidCmd string
			}{
				{i18n.EN, "availability NOT verified", "Create a VM:"},
				{i18n.RU, "доступность НЕ проверена", "Создать ВМ:"},
			} {
				was := i18n.Lang()
				i18n.SetLang(langCheck.lang)
				t.Setenv("EVO_LANG", langCheck.lang)
				newProcess()
				code, stdout, stderr := runCLI(t, "", "image", "get", parityVisUbuntuID)
				i18n.SetLang(was)
				if code != 0 {
					t.Fatalf("%s image get: exit=%d stderr=%s", langCheck.lang, code, stderr)
				}
				if !strings.Contains(stdout, langCheck.wantLine) {
					t.Errorf("%s image get output lacks %q:\n%s", langCheck.lang, langCheck.wantLine, stdout)
				}
				if strings.Contains(stdout, langCheck.forbidCmd) {
					t.Errorf("%s image get offered %q despite unverified visibility:\n%s", langCheck.lang, langCheck.forbidCmd, stdout)
				}
				if stderr == "" {
					t.Errorf("%s image get expected warning on stderr", langCheck.lang)
				}
			}
			t.Setenv("EVO_LANG", "en")
		})
	}
}

func TestImageCatalogVisibilityParity_AllowProjectBoundary(t *testing.T) {
	cloud := newVisibilityParityCloud()
	// Make own images and project view fail loudly so any leak into Resolve/BootImage is caught.
	boom := visibilityFaultSpec{status: http.StatusInternalServerError, body: `{"message":"must not reach catalog"}`}
	cloud.failOwn = &boom
	cloud.failProjView = &boom
	setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisForeignID+"\n", true)

	for _, transport := range []string{"stdio", "HTTP"} {
		t.Run(transport+"/foreign_image_uuid_arg", func(t *testing.T) {
			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"image_get", map[string]any{"image_id": parityVisForeignID}},
				{"image_get", map[string]any{"image": parityVisForeignID}},
				{"provision", map[string]any{"name": "web", "image_id": parityVisForeignID, "no_public_ip": true, "confirmed": true}},
				{"provision", map[string]any{"name": "web", "image": parityVisForeignID, "no_public_ip": true}},
				{"deploy", map[string]any{"image_id": parityVisForeignID}},
				{"deploy_plan", map[string]any{"mode": "manual", "image": parityVisForeignID, "zone": pvZone, "flavor": "lowcost10-2-4", "ssh_key": vmCreateOwnerKey}},
			} {
				cloud.resetCounts()
				m, raw, isErr := callParityMCP(t, transport, call.tool, call.args)
				if !isErr || m["reason"] != clerrors.CodeNotFound {
					t.Errorf("%s %s: want neutral NOT_FOUND, got isErr=%v %s", transport, call.tool, isErr, raw)
				}
				if strings.Contains(raw, parityVisOtherProj) || strings.Contains(raw, "foreign-secret-image") {
					t.Errorf("%s %s leaked foreign image metadata: %s", transport, call.tool, raw)
				}
				if cloud.ownReads != 0 || cloud.projViewReads != 0 || cloud.detailReads != 1 {
					t.Errorf("%s %s reads: own=%d projView=%d detail=%d, want 0/0/1", transport, call.tool, cloud.ownReads, cloud.projViewReads, cloud.detailReads)
				}
			}
		})

		t.Run(transport+"/foreign_image_uuid_from_evo_yaml", func(t *testing.T) {
			for _, call := range []struct {
				tool string
				args map[string]any
			}{
				{"provision", map[string]any{"name": "web", "no_public_ip": true}},
				{"provision", map[string]any{"name": "web", "no_public_ip": true, "confirmed": true}},
				{"deploy", map[string]any{}},
				{"deploy_plan", map[string]any{"mode": "manual", "zone": pvZone, "flavor": "lowcost10-2-4", "ssh_key": vmCreateOwnerKey}},
			} {
				cloud.resetCounts()
				m, raw, isErr := callParityMCP(t, transport, call.tool, call.args)
				if !isErr || m["reason"] != clerrors.CodeNotFound {
					t.Errorf("%s %s (.evo.yaml): want neutral NOT_FOUND, got isErr=%v %s", transport, call.tool, isErr, raw)
				}
				if strings.Contains(raw, parityVisOtherProj) || strings.Contains(raw, "foreign-secret-image") {
					t.Errorf("%s %s (.evo.yaml) leaked foreign image metadata: %s", transport, call.tool, raw)
				}
				if cloud.ownReads != 0 || cloud.projViewReads != 0 || cloud.detailReads != 1 {
					t.Errorf("%s %s (.evo.yaml) reads: own=%d projView=%d detail=%d, want 0/0/1", transport, call.tool, cloud.ownReads, cloud.projViewReads, cloud.detailReads)
				}
			}
		})

		t.Run(transport+"/foreign_project_id", func(t *testing.T) {
			for _, call := range []struct {
				tool       string
				args       map[string]any
				wantReason string
			}{
				{"provision", map[string]any{"name": "web", "project_id": parityVisOtherProj, "image": "Ubuntu-24.04"}, clerrors.CodeConfigInvalid},
				{"deploy", map[string]any{"project_id": parityVisOtherProj, "image": "Ubuntu-24.04"}, clerrors.CodeConfigInvalid},
				{"deploy_plan", map[string]any{"project_id": parityVisOtherProj, "image": "Ubuntu-24.04"}, clerrors.CodeUsage},
			} {
				cloud.resetCounts()
				m, raw, isErr := callParityMCP(t, transport, call.tool, call.args)
				if !isErr || m["reason"] != call.wantReason {
					t.Errorf("%s %s foreign project_id: reason=%v (isErr=%v), want %s; raw=%s", transport, call.tool, m["reason"], isErr, call.wantReason, raw)
				}
				if cloud.ownReads != 0 || cloud.projViewReads != 0 || cloud.detailReads != 0 {
					t.Errorf("%s %s foreign project_id touched cloud: own=%d projView=%d detail=%d", transport, call.tool, cloud.ownReads, cloud.projViewReads, cloud.detailReads)
				}
			}
		})
	}
}

func TestImageCatalogVisibilityParity_ExactSharedNameOwnFailIncompleteMasked404AndPreviewUUID(t *testing.T) {
	// 1. Exact shared Name ("Ubuntu-24.04") and exact DisplayName ("Ubuntu 24.04") fail closed
	// across CLI and MCP when ListImagesInProject fails (no silent substitution of shared image).
	t.Run("exact_shared_name_and_display_name_fail_on_own_images_fault", func(t *testing.T) {
		for _, tc := range visibilityFaultSpecs() {
			t.Run(tc.name, func(t *testing.T) {
				cloud := newVisibilityParityCloud()
				cloud.failOwn = &tc
				dir := setupVisibilityParityEnv(t, cloud, "image: Ubuntu-24.04\n", true)

				for _, ref := range []string{"Ubuntu-24.04", "Ubuntu 24.04"} {
					for _, cliArgs := range [][]string{
						{"--yes", "vm", "create", "web", "--image", ref, "--no-public-ip", "--meta", "public_key=" + vmCreateOwnerKey},
						{"deploy", "--yes", "--image", ref},
						{"image", "get", ref},
					} {
						code, fields, _ := runCLIJSONFailure(t, cliArgs...)
						assertMachineFault(t, "CLI", fields, code, tc)
					}
					for _, transport := range []string{"stdio", "HTTP"} {
						for _, call := range []struct {
							tool string
							args map[string]any
						}{
							{"provision", map[string]any{"name": "web", "image": ref, "no_public_ip": true, "confirmed": true, "image_metadata": map[string]any{"public_key": vmCreateOwnerKey}}},
							{"deploy", map[string]any{"image": ref, "confirmed": true}},
							{"image_get", map[string]any{"image": ref}},
						} {
							m, _, isErr := callParityMCP(t, transport, call.tool, call.args)
							if !isErr {
								t.Fatalf("%s %s(%q) expected fail-closed error, got %v", transport, call.tool, ref, m)
							}
							assertMachineFault(t, transport, m, 0, tc)
						}
					}
				}
				_ = os.Remove(filepath.Join(dir, ".evo.yaml"))
				for _, ref := range []string{"Ubuntu-24.04", "Ubuntu 24.04"} {
					code, fields, _ := runCLIJSONFailure(t, "init", "--non-interactive", "--image", ref)
					assertMachineFault(t, "CLI", fields, code, tc)
					if _, statErr := os.Stat(filepath.Join(dir, ".evo.yaml")); statErr == nil {
						t.Errorf("init wrote .evo.yaml on own-images fault for %q", ref)
					}
				}
				if len(cloud.mutations) != 0 {
					t.Errorf("mutations happened on own-images fault: %v", cloud.mutations)
				}
			})
		}
	})

	// 2. Incomplete project page (missing total / total:null) vs complete total:0 for .evo.yaml deploy plan.
	t.Run("configured_deploy_plan_incomplete_project_page", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			body       string
			wantReason string
			wantExit   int
		}{
			{"missing_total", `{"items":[]}`, clerrors.CodeAPIError, clerrors.ExitAPI},
			{"null_total", `{"items":[],"total":null}`, clerrors.CodeAPIError, clerrors.ExitAPI},
			{"zero_total", `{"items":[],"total":0}`, clerrors.CodeNotFound, clerrors.ExitNotFound},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cloud := newVisibilityParityCloud()
				cloud.ownPages = []parityOwnPage{{http.StatusOK, tc.body}}
				setupVisibilityParityEnv(t, cloud, "image: target-missing\n", true)

				code, fields, _ := runCLIJSONFailure(t, "deploy", "plan", "--mode", "manual", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey)
				if code != tc.wantExit || fields["reason"] != tc.wantReason {
					t.Errorf("CLI deploy plan (%s): exit=%d reason=%v, want %d/%s (fields=%v)", tc.name, code, fields["reason"], tc.wantExit, tc.wantReason, fields)
				}
				for _, transport := range []string{"stdio", "HTTP"} {
					cloud.resetCounts()
					m, _, isErr := callParityMCP(t, transport, "deploy_plan", map[string]any{"mode": "manual", "zone": pvZone, "flavor": "lowcost10-2-4", "ssh_key": vmCreateOwnerKey})
					if !isErr || m["reason"] != tc.wantReason {
						t.Errorf("%s deploy_plan (%s): isErr=%v reason=%v, want %s (%v)", transport, tc.name, isErr, m["reason"], tc.wantReason, m)
					}
				}
			})
		}
	})

	// 3. First-page service 404 on ListImagesInProject must be indistinguishable from
	// complete empty / non-matching project pages across CLI JSON, CLI text, stdio, HTTP;
	// promised page 2 service 404 and gateway 404 must fail with API_ERROR/5.
	t.Run("configured_deploy_plan_masked_404_parity", func(t *testing.T) {
		cloud := newVisibilityParityCloud()
		setupVisibilityParityEnv(t, cloud, "image: target-missing\n", true)

		runJSON := func(pages []parityOwnPage) (int, map[string]any, string) {
			cloud.ownPages = pages
			cloud.resetCounts()
			return runCLIJSONFailure(t, "deploy", "plan", "--mode", "manual", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey)
		}
		service404 := parityOwnPage{http.StatusNotFound, `{"message":"private-service-message"}`}
		gateway404 := parityOwnPage{http.StatusNotFound, `{"error_msg":"Not Found"}`}
		row1 := parityOwnPage{http.StatusOK, `{"items":[{"id":"00000000-0000-4000-8000-000000000031","name":"other-1"}],"total":2}`}
		row2 := parityOwnPage{http.StatusOK, `{"items":[{"id":"00000000-0000-4000-8000-000000000032","name":"other-2"}],"total":2}`}

		codeH, fieldsH, stderrH := runJSON([]parityOwnPage{service404})
		codeE, _, stderrE := runJSON([]parityOwnPage{{http.StatusOK, `{"items":[],"total":0}`}})
		codeC, _, stderrC := runJSON([]parityOwnPage{row1, row2})
		if codeH != clerrors.ExitNotFound || codeE != clerrors.ExitNotFound || codeC != clerrors.ExitNotFound {
			t.Fatalf("exits: hidden=%d empty=%d complete=%d, want 4", codeH, codeE, codeC)
		}
		if stderrH != stderrE || stderrH != stderrC {
			t.Errorf("CLI --json masked 404 differs:\n hidden=%s\n  empty=%s\n   comp=%s", stderrH, stderrE, stderrC)
		}
		for _, leak := range []string{pvProject, "/api/v1/images", "private-service-message", "404"} {
			if strings.Contains(stderrH, leak) {
				t.Errorf("masked 404 leaked %q: %s", leak, stderrH)
			}
		}
		if _, hasDenied := fieldsH["access_denied"]; hasDenied {
			t.Errorf("masked 404 exposed access_denied: %v", fieldsH)
		}
		if _, hasStatus := fieldsH["http_status"]; hasStatus {
			t.Errorf("masked 404 exposed http_status: %v", fieldsH)
		}

		// Same parity on MCP stdio and HTTP.
		for _, transport := range []string{"stdio", "HTTP"} {
			callWith := func(pages []parityOwnPage) string {
				cloud.ownPages = pages
				cloud.resetCounts()
				m, raw, isErr := callParityMCP(t, transport, "deploy_plan", map[string]any{"mode": "manual", "zone": pvZone, "flavor": "lowcost10-2-4", "ssh_key": vmCreateOwnerKey})
				if !isErr || m["reason"] != clerrors.CodeNotFound {
					t.Fatalf("%s: want NOT_FOUND, got isErr=%v %s", transport, isErr, raw)
				}
				return raw
			}
			rawH := callWith([]parityOwnPage{service404})
			rawE := callWith([]parityOwnPage{{http.StatusOK, `{"items":[],"total":0}`}})
			rawC := callWith([]parityOwnPage{row1, row2})
			if rawH != rawE || rawH != rawC {
				t.Errorf("%s masked 404 differs:\n hidden=%s\n  empty=%s\n   comp=%s", transport, rawH, rawE, rawC)
			}
		}

		// Service 404 on promised page 2 and gateway 404 on page 1 -> API_ERROR/5.
		for _, tc := range []struct {
			name    string
			pages   []parityOwnPage
			gateway bool
		}{
			{"service_page_2", []parityOwnPage{row1, service404}, false},
			{"gateway_page_1", []parityOwnPage{gateway404}, true},
			{"gateway_page_2", []parityOwnPage{row1, gateway404}, true},
		} {
			code, fields, _ := runJSON(tc.pages)
			if code != clerrors.ExitAPI || fields["reason"] != clerrors.CodeAPIError {
				t.Errorf("%s: exit=%d fields=%v, want API_ERROR/5", tc.name, code, fields)
			}
			if tc.gateway && fields["hint"] != clerrors.RouteNotFoundHint() {
				t.Errorf("%s: hint=%v, want RouteNotFoundHint", tc.name, fields["hint"])
			}
		}
	})

	// 4. Incomplete shared card without name checks visibility by ID (never skips on 503).
	t.Run("nameless_shared_card_visibility_503", func(t *testing.T) {
		tc503 := visibilityFaultSpecs()[3]
		cloud := newVisibilityParityCloud()
		cloud.failNamelessProjView = &tc503
		setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisNamelessID+"\n", true)

		// provision / deploy fail closed with 503.
		code, fields, _ := runCLIJSONFailure(t, "--yes", "vm", "create", "web", "--no-public-ip", "--meta", "public_key="+vmCreateOwnerKey)
		assertMachineFault(t, "CLI", fields, code, tc503)
		if cloud.ownReads == 0 {
			t.Errorf("expected visibility query for nameless card, got 0")
		}

		// image_get card reports unverified visibility and omits create.
		for _, transport := range []string{"stdio", "HTTP"} {
			m, _, isErr := callParityMCP(t, transport, "image_get", map[string]any{"image_id": parityVisNamelessID})
			if isErr {
				t.Fatalf("%s image_get(nameless) unexpected error: %v", transport, m)
			}
			if m["project_visibility_checked"] != false || m["project_visibility_reason"] != clerrors.CodeAPIError {
				t.Errorf("%s image_get(nameless): want unverified API_ERROR, got %v", transport, m)
			}
			if _, hasCreate := m["create"]; hasCreate {
				t.Errorf("%s image_get(nameless) must not offer create: %v", transport, m)
			}
		}
	})

	// 5. GetImage failure for UUID stops preview before consent on CLI --dry-run, stdio, and HTTP.
	t.Run("preview_get_image_uuid_503_fails_closed", func(t *testing.T) {
		for _, tc := range visibilityFaultSpecs() {
			t.Run(tc.name, func(t *testing.T) {
				cloud := newVisibilityParityCloud()
				cloud.failDetail = &tc
				setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisUbuntuID+"\n", true)

				code, fields, _ := runCLIJSONFailure(t, "deploy", "--dry-run")
				assertMachineFault(t, "CLI", fields, code, tc)
				for _, transport := range []string{"stdio", "HTTP"} {
					for _, call := range []struct {
						tool string
						args map[string]any
					}{
						{"provision", map[string]any{"name": "web", "no_public_ip": true}},
						{"deploy", map[string]any{}},
					} {
						m, _, isErr := callParityMCP(t, transport, call.tool, call.args)
						if !isErr {
							t.Fatalf("%s %s preview expected fail-closed error on GetImage fault, got %v", transport, call.tool, m)
						}
						assertMachineFault(t, transport, m, 0, tc)
					}
				}
				if len(cloud.mutations) != 0 {
					t.Errorf("mutations happened on GetImage preview fault: %v", cloud.mutations)
				}
			})
		}
	})
}

func TestDeployPlan_ExplicitImageIncompleteSharedCatalogFailsClosed(t *testing.T) {
	const (
		sharedStableID = parityVisUbuntuID
		ownStableID    = "00000000-0000-4000-8000-000000000105"
	)

	completeShared := fmt.Sprintf(`{"items":[{"id":%q,"name":"stable","display_name":"Stable Shared","type":"public","availability_zones":[{"availability_zone_id":%q,"availability_zone_name":"ru.AZ-2","state":"created"}]}],"total":1}`, sharedStableID, pvZone)
	completeOwn := fmt.Sprintf(`{"items":[{"id":%q,"name":"stable","display_name":"Stable Own","type":"private"}],"total":1}`, ownStableID)

	// Baseline: complete shared + own catalogues saves a plan referencing the shared UUID.
	t.Run("complete_shared_saves_shared_uuid", func(t *testing.T) {
		cloud := newVisibilityParityCloud()
		cloud.sharedPage = &parityOwnPage{status: http.StatusOK, body: completeShared}
		cloud.projViewPage = &parityOwnPage{status: http.StatusOK, body: completeShared}
		cloud.ownPages = []parityOwnPage{{status: http.StatusOK, body: completeOwn}}
		dir := setupVisibilityParityEnv(t, cloud, "", false)

		newProcess()
		exit, stdout, stderr := runCLI(t, "", "deploy", "plan", "--mode", "manual", "--image", "stable", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey, "--json")
		if exit != 0 {
			t.Fatalf("baseline deploy plan failed: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
		}
		var out map[string]any
		if err := json.Unmarshal([]byte(stdout), &out); err != nil {
			t.Fatalf("decode baseline plan output: %v (%s)", err, stdout)
		}
		planID, _ := out["plan_id"].(string)
		saved, err := deployplan.Load(dir, planID)
		if err != nil {
			t.Fatalf("deployplan.Load(%q): %v", planID, err)
		}
		if saved.VM.Image.ID != sharedStableID {
			t.Fatalf("saved plan image_id=%q, want shared %q", saved.VM.Image.ID, sharedStableID)
		}
	})

	// Regression: incomplete shared page (total:null or missing total) must fail closed with API_ERROR/5 and save NO plan.
	for _, tc := range []struct {
		name       string
		sharedBody string
		ownBody    string
	}{
		{"null_total_with_own_collision", `{"items":[],"total":null}`, completeOwn},
		{"missing_total_with_own_collision", `{"items":[]}`, completeOwn},
		{"missing_total_with_empty_own", `{"items":[]}`, `{"items":[],"total":0}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.sharedPage = &parityOwnPage{status: http.StatusOK, body: tc.sharedBody}
			cloud.ownPages = []parityOwnPage{{status: http.StatusOK, body: tc.ownBody}}
			dir := setupVisibilityParityEnv(t, cloud, "", false)

			code, fields, _ := runCLIJSONFailure(t, "deploy", "plan", "--mode", "manual", "--image", "stable", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey)
			if code != clerrors.ExitAPI || fields["reason"] != clerrors.CodeAPIError {
				t.Fatalf("CLI deploy plan(%s): exit=%d fields=%v, want API_ERROR/5", tc.name, code, fields)
			}
			if entries, err := os.ReadDir(filepath.Join(dir, ".evo", "plans")); err == nil && len(entries) > 0 {
				t.Errorf("CLI deploy plan(%s) saved a plan despite incomplete shared catalogue: %v", tc.name, entries)
			}

			for _, transport := range []string{"stdio", "HTTP"} {
				cloud.resetCounts()
				m, _, isErr := callParityMCP(t, transport, "deploy_plan", map[string]any{
					"mode":    "manual",
					"image":   "stable",
					"zone":    pvZone,
					"flavor":  "lowcost10-2-4",
					"ssh_key": vmCreateOwnerKey,
				})
				if !isErr || m["reason"] != clerrors.CodeAPIError {
					t.Fatalf("%s deploy_plan(%s): isErr=%v resp=%v, want API_ERROR", transport, tc.name, isErr, m)
				}
			}
		})
	}
}

func TestCLI_ImageGet_NamelessCardSuggestsUUIDForCreate(t *testing.T) {
	cloud := newVisibilityParityCloud()
	cloud.ownPages = []parityOwnPage{{
		status: http.StatusOK,
		body:   fmt.Sprintf(`{"items":[{"id":%q,"name":"","type":"public"}],"total":1}`, parityVisNamelessID),
	}}
	// Configure a DIFFERENT image in .evo.yaml to prove running the suggested command never falls back to .evo.yaml.
	setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisUbuntuID+"\n", false)

	newProcess()
	exit, stdout, stderr := runCLI(t, "", "image", "get", parityVisNamelessID)
	if exit != 0 {
		t.Fatalf("evo image get(nameless) failed: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
	if strings.Contains(stdout, "--image ''") {
		t.Fatalf("human image get card suggested empty --image '':\n%s", stdout)
	}
	wantFlag := "--image " + parityVisNamelessID
	if !strings.Contains(stdout, wantFlag) {
		t.Fatalf("human image get card missing %q:\n%s", wantFlag, stdout)
	}

	// Execute the suggested command with --dry-run --no-public-ip --json and confirm the preview selects parityVisNamelessID.
	cloud.resetCounts()
	newProcess()
	exit, stdout, stderr = runCLI(t, "", "vm", "create", "test-vm", "--image", parityVisNamelessID, "--meta", "public_key="+vmCreateOwnerKey, "--dry-run", "--no-public-ip", "--json")
	if exit != 0 {
		t.Fatalf("dry-run vm create with suggested UUID failed: exit=%d stdout=%s stderr=%s", exit, stdout, stderr)
	}
	var out struct {
		Preview struct {
			Details struct {
				Preview struct {
					VM struct {
						Image struct {
							ID string `json:"id"`
						} `json:"image"`
					} `json:"vm"`
				} `json:"preview"`
			} `json:"details"`
		} `json:"preview"`
	}
	if err := json.Unmarshal([]byte(stdout), &out); err != nil {
		t.Fatalf("decode dry-run JSON: %v (%s)", err, stdout)
	}
	if out.Preview.Details.Preview.VM.Image.ID != parityVisNamelessID {
		t.Fatalf("preview.details.preview.vm.image.id=%q, want %q (not .evo.yaml %q); stdout=%s", out.Preview.Details.Preview.VM.Image.ID, parityVisNamelessID, parityVisUbuntuID, stdout)
	}
}

func TestImageGet_NamelessSharedCardMasked404AndMissingIDRow(t *testing.T) {
	// 1. First-page service 404 produces the exact same machine card as complete empty (total:0), with no URL/project leak.
	t.Run("first_page_404_equals_empty_complete", func(t *testing.T) {
		fetch := func(status int, body string) map[string]string {
			res := map[string]string{}
			for _, transport := range []string{"stdio", "HTTP"} {
				cloud := newVisibilityParityCloud()
				cloud.ownPages = []parityOwnPage{{status: status, body: body}}
				setupVisibilityParityEnv(t, cloud, "", false)
				m, raw, isErr := callParityMCP(t, transport, "image_get", map[string]any{"image_id": parityVisNamelessID})
				if isErr {
					t.Fatalf("%s image_get(%d) unexpected error: %s", transport, status, raw)
				}
				if m["available_in_project"] != false {
					t.Errorf("%s image_get(%d): want available_in_project=false, got %s", transport, status, raw)
				}
				if _, hasChecked := m["project_visibility_checked"]; hasChecked {
					t.Errorf("%s image_get(%d): unexpected project_visibility_checked in %s", transport, status, raw)
				}
				if _, hasCreate := m["create"]; hasCreate {
					t.Errorf("%s image_get(%d): unexpected create in %s", transport, status, raw)
				}
				for _, leak := range []string{pvProject, "/api/v1/images", "private-service-message"} {
					if strings.Contains(raw, leak) {
						t.Errorf("%s image_get(%d) leaked %q in %s", transport, status, leak, raw)
					}
				}
				res[transport] = raw
			}
			return res
		}
		empty := fetch(http.StatusOK, `{"items":[],"total":0}`)
		masked := fetch(http.StatusNotFound, `{"message":"private-service-message"}`)
		for _, transport := range []string{"stdio", "HTTP"} {
			if empty[transport] != masked[transport] {
				t.Errorf("%s nameless card diverged:\nempty:  %s\nmasked: %s", transport, empty[transport], masked[transport])
			}
		}
	})

	// 2. Project-view row without ID fails visibility check with API_ERROR instead of false available_in_project=false.
	t.Run("row_without_id_reports_unverified_api_error", func(t *testing.T) {
		cloud := newVisibilityParityCloud()
		cloud.ownPages = []parityOwnPage{{status: http.StatusOK, body: `{"items":[{"name":"mine"}],"total":1}`}}
		setupVisibilityParityEnv(t, cloud, "", false)

		for _, transport := range []string{"stdio", "HTTP"} {
			cloud.resetCounts()
			m, raw, isErr := callParityMCP(t, transport, "image_get", map[string]any{"image_id": parityVisNamelessID})
			if isErr {
				t.Fatalf("%s image_get(missing id row) unexpected error: %s", transport, raw)
			}
			if m["project_visibility_checked"] != false || m["project_visibility_reason"] != clerrors.CodeAPIError {
				t.Errorf("%s image_get(missing id row): want unverified API_ERROR, got %s", transport, raw)
			}
			if _, hasAvail := m["available_in_project"]; hasAvail {
				t.Errorf("%s image_get(missing id row) must not claim available_in_project: %s", transport, raw)
			}
			if _, hasCreate := m["create"]; hasCreate {
				t.Errorf("%s image_get(missing id row) must not offer create: %s", transport, raw)
			}
		}
	})
}

func TestProjectBound_ConfiguredPrivateNoProjectID_MCPStdioAndHTTP(t *testing.T) {
	boundCalls := []struct {
		tool string
		args map[string]any
	}{
		{"provision", map[string]any{"name": "web", "no_public_ip": true}},
		{"deploy_plan", map[string]any{"mode": "manual", "zone": pvZone, "flavor": "lowcost10-2-4", "ssh_key": vmCreateOwnerKey}},
	}

	// 1. Incomplete own-images page (missing total) must return API_ERROR, not NOT_FOUND.
	t.Run("incomplete_own_page_returns_api_error", func(t *testing.T) {
		for _, transport := range []string{"stdio", "HTTP"} {
			for _, call := range boundCalls {
				cloud := newVisibilityParityCloud()
				cloud.ownPages = []parityOwnPage{{status: http.StatusOK, body: `{"items":[]}`}}
				setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisPrivateNoProjID+"\n", false)

				m, raw, isErr := callParityMCP(t, transport, call.tool, call.args)
				if !isErr || m["reason"] != clerrors.CodeAPIError {
					t.Errorf("%s %s(incomplete own list): want API_ERROR, got isErr=%v %s", transport, call.tool, isErr, raw)
				}
			}
		}
	})

	// 2. First-page service 404 on own-images list matches complete empty (total:0) with identical neutral message and no leak.
	t.Run("masked_first_page_404_equals_empty_complete", func(t *testing.T) {
		run := func(transport, tool string, args map[string]any, status int, body string) string {
			cloud := newVisibilityParityCloud()
			cloud.ownPages = []parityOwnPage{{status: status, body: body}}
			setupVisibilityParityEnv(t, cloud, "image_id: "+parityVisPrivateNoProjID+"\n", false)

			m, raw, isErr := callParityMCP(t, transport, tool, args)
			if !isErr || m["reason"] != clerrors.CodeNotFound {
				t.Fatalf("%s %s(%d): want NOT_FOUND, got isErr=%v %s", transport, tool, status, isErr, raw)
			}
			for _, leak := range []string{pvProject, "/api/v1/images", "private-service-message", "404"} {
				if strings.Contains(raw, leak) {
					t.Errorf("%s %s(%d) leaked %q in %s", transport, tool, status, leak, raw)
				}
			}
			return raw
		}

		for _, transport := range []string{"stdio", "HTTP"} {
			for _, call := range boundCalls {
				empty := run(transport, call.tool, call.args, http.StatusOK, `{"items":[],"total":0}`)
				masked := run(transport, call.tool, call.args, http.StatusNotFound, `{"message":"private-service-message"}`)
				if empty != masked {
					t.Errorf("%s %s first-page 404 diverged from empty complete:\nempty:  %s\nmasked: %s", transport, call.tool, empty, masked)
				}
			}
		}
	})
}

func TestInit_NamelessVisibleImageInFullProjectList(t *testing.T) {
	nameless := provision.Image{
		ID:          parityVisNamelessID,
		Name:        "",
		DisplayName: "Ubuntu Display Only",
		OS:          "ubuntu",
		Type:        provision.ImageTypePublic,
		AvailZones:  []provision.ImageAvailZone{{AvailabilityZoneID: pvZone, AvailabilityZoneName: "ru.AZ-2", State: "created"}},
	}
	namelessListJSON, err := json.Marshal(map[string]any{
		"items": []provision.Image{nameless},
		"total": 1,
	})
	if err != nil {
		t.Fatal(err)
	}

	t.Run("by_unique_display_name_writes_uuid", func(t *testing.T) {
		cloud := newVisibilityParityCloud()
		cloud.extraImages = []provision.Image{nameless}
		cloud.ownPages = []parityOwnPage{{
			status: http.StatusOK,
			body:   string(namelessListJSON),
		}}
		dir := setupVisibilityParityEnv(t, cloud, "", false)

		newProcess()
		code, stdout, stderr := runCLI(t, "", "--json", "init", "--non-interactive", "--image", "Ubuntu Display Only")
		if code != 0 {
			t.Fatalf("evo --json init --non-interactive --image %q failed: exit=%d stdout=%s stderr=%s", "Ubuntu Display Only", code, stdout, stderr)
		}
		if cloud.ownReads == 0 {
			t.Fatalf("expected full project list to be read via CloudRuAdapter, got ownReads=0")
		}
		raw, err := os.ReadFile(filepath.Join(dir, ".evo.yaml"))
		if err != nil {
			t.Fatalf("expected .evo.yaml to be written: %v", err)
		}
		if !strings.Contains(string(raw), "image_id: "+parityVisNamelessID) {
			t.Errorf("expected image_id: %s in .evo.yaml, got:\n%s", parityVisNamelessID, raw)
		}
	})

	for _, tc := range []struct {
		name string
		body string
	}{
		{"row_without_id_fails_closed", `{"items":[{"name":"broken-without-id","display_name":"Broken"}],"total":1}`},
		{"row_with_blank_id_fails_closed", `{"items":[{"id":"   ","name":"broken-blank-id","display_name":"Broken"}],"total":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := newVisibilityParityCloud()
			cloud.extraImages = []provision.Image{nameless}
			cloud.ownPages = []parityOwnPage{{
				status: http.StatusOK,
				body:   tc.body,
			}}
			dir := setupVisibilityParityEnv(t, cloud, "", false)

			code, fields, _ := runCLIJSONFailure(t, "init", "--non-interactive", "--image", "Ubuntu Display Only")
			if code != clerrors.ExitAPI || fields["reason"] != clerrors.CodeAPIError {
				t.Fatalf("CLI init(%s): exit=%d fields=%v, want API_ERROR/%d", tc.name, code, fields, clerrors.ExitAPI)
			}
			if _, statErr := os.Stat(filepath.Join(dir, ".evo.yaml")); statErr == nil {
				t.Errorf("CLI init(%s) wrote .evo.yaml despite invalid project image row", tc.name)
			}
		})
	}

	t.Run("id_only_row_in_project_list_allows_init_and_fails_deploy_plan_closed", func(t *testing.T) {
		ownWithNameless := fmt.Sprintf(`{"items":[{"id":%q,"name":"requested-own","type":"private"},{"id":%q,"name":"","type":"public"}],"total":2}`, parityVisPrivateNoProjID, parityVisNamelessID)

		// Catalog selection (evo init) accepts an ID-only visible row in the full project list.
		cloud := newVisibilityParityCloud()
		cloud.ownPages = []parityOwnPage{{status: http.StatusOK, body: ownWithNameless}}
		dir := setupVisibilityParityEnv(t, cloud, "", false)

		newProcess()
		code, stdout, stderr := runCLI(t, "", "--json", "init", "--non-interactive", "--image", "Ubuntu-24.04")
		if code != 0 {
			t.Fatalf("evo --json init with ID-only project row failed: exit=%d stdout=%s stderr=%s", code, stdout, stderr)
		}
		if cloud.ownReads == 0 {
			t.Fatalf("expected full project list to be read during init, got ownReads=0")
		}
		if raw, err := os.ReadFile(filepath.Join(dir, ".evo.yaml")); err != nil || !strings.Contains(string(raw), "image: Ubuntu-24.04") {
			t.Errorf("expected image: Ubuntu-24.04 in .evo.yaml, err=%v raw=%s", err, raw)
		}

		// deployplan matches project rows strictly by Name or ID and rejects nameless project rows with API_ERROR/5.
		cloud = newVisibilityParityCloud()
		cloud.ownPages = []parityOwnPage{{status: http.StatusOK, body: ownWithNameless}}
		dir = setupVisibilityParityEnv(t, cloud, "", false)

		code, fields, _ := runCLIJSONFailure(t, "deploy", "plan", "--mode", "manual", "--image", "requested-own", "--zone", pvZone, "--flavor", "lowcost10-2-4", "--ssh-key", vmCreateOwnerKey)
		if code != clerrors.ExitAPI || fields["reason"] != clerrors.CodeAPIError {
			t.Fatalf("CLI deploy plan with nameless project row: exit=%d fields=%v, want API_ERROR/%d", code, fields, clerrors.ExitAPI)
		}
		if cloud.ownReads == 0 {
			t.Fatalf("expected full project list to be read during deploy plan, got ownReads=0")
		}
		if entries, err := os.ReadDir(filepath.Join(dir, ".evo", "plans")); err == nil && len(entries) > 0 {
			t.Errorf("CLI deploy plan saved a plan despite nameless project row: %v", entries)
		}
	})
}
