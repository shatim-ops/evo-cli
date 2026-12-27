// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestCloudReads_RedactCredentialsAcrossCLIAndMCP(t *testing.T) {
	const publicPEM = "-----BEGIN CERTIFICATE-----\nY2VydGlmaWNhdGU=\n-----END CERTIFICATE-----"
	const privatePEM = "-----BEGIN PRIVATE KEY-----\nfixture-private-payload\n-----END PRIVATE KEY-----"
	const jwt = "eyJmb28iOiJiYXIifQ.eyJ0ZXN0IjoxfQ.fixture-signature"
	const desc = "Info: client_secret=fixture-client Authorization: Bearer fixture-header https://example.invalid/?token=fixture-query&password=fixture-pass"
	const safeName = "public-ubuntu"
	const display = "Ubuntu LTS"
	for _, tc := range []struct {
		tool string
		cli  []string
		args map[string]any
	}{
		{"cert_get", []string{"cert", "get", parityVM}, map[string]any{"id": parityVM}},
		{"cert_list", []string{"cert", "list"}, nil},
		{"image_get", []string{"image", "get", parityVM}, map[string]any{"image_id": parityVM}},
		{"image_get", []string{"image", "get", parityVM, "--full"}, map[string]any{"image_id": parityVM, "full": true}},
		{"image_list", []string{"image", "list"}, nil},
		{"image_list", []string{"image", "list", "--all"}, map[string]any{"all": true}},
	} {
		t.Run(strings.Join(tc.cli, "_"), func(t *testing.T) {
			w, _ := withJSONWorld(t)
			installHTTPRoundTripper(t, w.rt)
			servers := parityServers(t)
			original := w.rt.extra
			cert := strings.HasPrefix(tc.tool, "cert_")
			list := strings.HasSuffix(tc.tool, "_list")
			item := map[string]any{
				"id": parityVM, "name": safeName, "display_name": display, "description": desc + "\n" + jwt,
				"primaryVersion": map[string]any{"pem": privatePEM, "certificate": publicPEM},
				"type":           "private", "project_id": pvProject,
				"availability_zones": []any{map[string]any{"availability_zone_id": pvZone, "availability_zone_name": "ru.AZ-1", "state": "created"}},
				"user_data_template": "#cloud-config\n" + privatePEM + "\nclient_secret=fixture-template",
				"image_metadata": []any{
					map[string]any{"name": "account", "display_name": "Bearer fixture-field", "default_value": "fixture-default", "sensitive": true},
					map[string]any{"name": "login", "field_type": "linux_password", "default_value": "fixture-password"},
					map[string]any{"name": "port", "default_value": "80"},
				},
			}
			// A second row exercises compact projections which omit the description.
			other := map[string]any{
				"id":   "00000000-0000-4000-8000-000000000221",
				"name": "Bearer fixture-name", "display_name": desc + "\n" + privatePEM + "\n" + jwt,
				"type": "private", "project_id": pvProject, "availability_zones": item["availability_zones"],
			}
			if !list {
				item["name"] = "Bearer fixture-name"
			}
			var path string
			var payload any = item
			if cert {
				// Certificate Manager has no image field definitions.
				delete(item, "image_metadata")
				path = "/v1/certificate"
				if list {
					payload = map[string]any{"certificates": []any{item, other}}
				}
			} else {
				path = "/api/v1/images"
				if list {
					payload = map[string]any{"items": []any{item, other}, "total": 2}
				}
			}
			if !list {
				path += "/" + parityVM
			}
			body, err := json.Marshal(payload)
			if err != nil {
				t.Fatal(err)
			}
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodGet && r.URL.Path == path {
					return httpFault(200, string(body))(r)
				}
				return original(r)
			}
			check := func(where, raw string, answer map[string]any) {
				t.Helper()
				for _, secret := range []string{"fixture-", "BEGIN PRIVATE KEY", "END PRIVATE KEY", "eyJmb28i"} {
					if strings.Contains(raw, secret) {
						t.Fatalf("%s exposed %q", where, secret)
					}
				}
				if !strings.Contains(raw, "[REDACTED]") {
					t.Fatalf("%s lacks a redacted field: %s", where, raw)
				}
				if !cert && !list && !strings.Contains(raw, "--image "+parityVM) {
					t.Fatalf("%s suggests selecting a masked name: %s", where, raw)
				}
				if answer == nil {
					return
				}
				card := answer
				if list {
					key := "images"
					if cert {
						key = "certificates"
					}
					rows, _ := answer[key].([]any)
					if len(rows) != 2 {
						t.Fatalf("%s missing rows: %s", where, raw)
					}
					for _, row := range rows {
						v, _ := row.(map[string]any)
						if v["id"] == parityVM {
							card = v
						}
					}
					if card["name"] != safeName {
						t.Fatalf("%s public name changed: %s", where, raw)
					}
				} else if !cert {
					card, _ = answer["image"].(map[string]any)
				}
				if card["id"] != parityVM || card["display_name"] != display {
					t.Fatalf("%s public fields changed: %s", where, raw)
				}
				if cert {
					primary, _ := card["primaryVersion"].(map[string]any)
					if primary["certificate"] != publicPEM {
						t.Fatalf("%s public certificate changed: %s", where, raw)
					}
				} else if tc.args["full"] == true {
					metadata, _ := card["image_metadata"].([]any)
					if len(metadata) != 3 || !strings.Contains(fmt.Sprint(card["user_data_template"]), "#cloud-config") || metadata[2].(map[string]any)["default_value"] != "80" {
						t.Fatalf("%s lost safe full image fields: %s", where, raw)
					}
				}
			}
			code, out, stderr := runCLI(t, "", tc.cli...)
			if code != 0 || out == "" {
				t.Fatalf("CLI exit=%d: %s", code, stderr)
			}
			check("CLI text", out+stderr, nil)
			code, out, stderr = runCLI(t, "", append(tc.cli, "--json")...)
			if code != 0 || !json.Valid([]byte(out)) {
				t.Fatalf("CLI JSON exit=%d: %s", code, stderr)
			}
			check("CLI JSON", out+stderr, parseObject(out))
			for where, raw := range map[string][]byte{
				"stdio": stdioRaw(t, servers.stdio, tc.tool, tc.args),
				"HTTP":  httpRaw(t, servers.http, tc.tool, tc.args),
			} {
				reply, _ := roDecode(t, raw)
				if reply.isErr || reply.rpcErr != "" {
					t.Fatalf("%s: %s", where, raw)
				}
				check(where, string(raw)+reply.text, toolTextDetails(t, tc.tool, raw))
			}
		})
	}
}

func TestCertRenew_ErrorsInSuccessfulResponse(t *testing.T) {
	const refusal = `[{"code":"RENEW_FAILED","message":"client_secret=fixture-renew"}]`
	for _, body := range []string{
		`{"errors":` + refusal + `}`,
		`{"id":"` + parityVM + `","done":true,"errors":` + refusal + `}`,
		`{"error":null,"errors":` + refusal + `}`,
		`{"errors":{"message":"Bearer fixture-renew"}}`,
		`{"errors":"password=fixture-renew"}`,
	} {
		t.Run("refused", func(t *testing.T) {
			w, _ := withJSONWorld(t)
			servers := parityServers(t)
			orig := w.rt.extra
			w.rt.extra = func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+parityVM+":renew" {
					return httpFault(200, body)(req)
				}
				return orig(req)
			}
			check := func(raw string) {
				t.Helper()
				if strings.Contains(raw, "fixture-renew") || strings.Contains(raw, "renewing") || strings.Contains(raw, "next_tool") {
					t.Fatal("renewal returned a credential or a successful next step")
				}
			}
			code, out, stderr := runCLI(t, "", "cert", "renew", parityVM, "--yes", "--json")
			check(out + stderr)
			if c, reason, _ := cliJSONError(t, stderr); code != 5 || c != 5 || out != "" || reason != clerrors.CodeAPIError {
				t.Fatalf("CLI exit=%d: %s", code, stderr)
			}
			forgetRun(w)
			args := map[string]any{"certificate_id": parityVM, "confirmed": true}
			for _, httpMode := range []bool{false, true} {
				var raw []byte
				if httpMode {
					raw = httpRaw(t, servers.http, "cert_renew", args)
				} else {
					raw = stdioRaw(t, servers.stdio, "cert_renew", args)
				}
				reply, _ := roDecode(t, raw)
				check(string(raw) + reply.text)
				if !reply.isErr || toolTextDetails(t, "cert_renew", raw)["reason"] != clerrors.CodeAPIError {
					t.Fatalf("HTTP=%t: %s", httpMode, raw)
				}
				forgetRun(w)
			}
		})
	}
}

func TestImageCreate_DefaultsPreservePublicFields(t *testing.T) {
	const name = "ubuntu-custom"
	for _, tc := range []struct {
		value     string
		sensitive bool
	}{
		{"80", false}, {"true", false}, {"ubuntu", false}, {"fixture-sensitive-value", true},
	} {
		t.Run(tc.value, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			servers := parityServers(t)
			orig := w.rt.extra
			w.rt.extra = func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/api/v1/images" {
					switch req.Method {
					case http.MethodGet:
						return httpFault(200, `{"items":[],"total":0}`)(req)
					case http.MethodPost:
						return httpFault(200, fmt.Sprintf(`{"id":%q,"name":%q,"is_public":true,"status":"created","note":%q,"user_data_template":"true","userDataTemplate":"true","image_metadata":[{"default_value":%q}],"imageMetadata":[{"defaultValue":%q}]}`, parityVM, name, tc.value, tc.value, tc.value))(req)
					}
				}
				return orig(req)
			}
			args := map[string]any{
				"name": name, "disk_id": parityVM, "zone": "ru.AZ-1", "user_data_template": "true",
				"image_metadata": []any{map[string]any{"name": "param", "display_name": "Param", "display_position": 1, "default_value": tc.value, "sensitive": tc.sensitive}},
			}
			check := func(raw string, response map[string]any) {
				t.Helper()
				if tc.sensitive && strings.Contains(raw, tc.value) {
					t.Fatal("sensitive image default exposed")
				}
				for _, field := range []string{"user_data_template", "userDataTemplate", "default_value", "defaultValue"} {
					if strings.Contains(raw, `"`+field+`":`) {
						t.Fatalf("unexpected %s in creation result: %s", field, raw)
					}
				}
				card, _ := response["image"].(map[string]any)
				note := tc.value
				if tc.sensitive {
					note = "[REDACTED]"
				}
				if response["status"] != "building" || card["id"] != parityVM || card["name"] != name || card["status"] != "created" || card["is_public"] != true || card["note"] != note {
					t.Fatalf("image fields changed: %s", raw)
				}
			}
			argJSON, err := json.Marshal(args)
			if err != nil {
				t.Fatal(err)
			}
			code, out, stderr := runCLI(t, "", "tools", "call", "image_create", "--args-json", string(argJSON), "--yes", "--json")
			if code != 0 {
				t.Fatalf("CLI exit=%d: %s", code, stderr)
			}
			check(out+stderr, parseObject(out))
			forgetRun(w)
			args["confirmed"] = true
			raw := approvedStdioRaw(t, servers.stdio, "image_create", args)
			reply, _ := roDecode(t, raw)
			if reply.isErr || reply.rpcErr != "" {
				t.Fatalf("MCP: %s", raw)
			}
			check(string(raw)+reply.text, toolTextDetails(t, "image_create", raw))
		})
	}
}

func TestImageGet_AmbiguousCandidatesAreSafe(t *testing.T) {
	w, _ := withJSONWorld(t)
	installHTTPRoundTripper(t, w.rt)
	servers := parityServers(t)
	original := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/images" {
			return httpFault(200, `{"items":[{"id":"`+parityVM+`","name":"ubuntu-a","display_name":"Bearer fixture-ambiguous","type":"private"},{"id":"00000000-0000-4000-8000-000000000221","name":"ubuntu-b","display_name":"Ubuntu Server","type":"private"}],"total":2}`)(r)
		}
		return original(r)
	}
	check := func(where, raw string) {
		t.Helper()
		if strings.Contains(raw, "fixture-ambiguous") || !strings.Contains(raw, "[REDACTED]") || !strings.Contains(raw, "Ubuntu Server") {
			t.Fatalf("%s: unsafe or incomplete ambiguity: %s", where, raw)
		}
	}
	for _, asJSON := range []bool{false, true} {
		argv := []string{"image", "get", "ubuntu"}
		if asJSON {
			argv = append(argv, "--json")
		}
		code, out, stderr := runCLI(t, "", argv...)
		if code != 1 || out != "" {
			t.Fatalf("CLI exit=%d: %s%s", code, out, stderr)
		}
		if asJSON {
			if exit, reason, _ := cliJSONError(t, stderr); exit != 1 || reason != clerrors.CodeUsage {
				t.Fatalf("CLI JSON: %s", stderr)
			}
		}
		check("CLI", stderr)
	}
	args := map[string]any{"image": "ubuntu"}
	for where, raw := range map[string][]byte{"stdio": stdioRaw(t, servers.stdio, "image_get", args), "HTTP": httpRaw(t, servers.http, "image_get", args)} {
		reply, _ := roDecode(t, raw)
		m := toolTextDetails(t, "image_get", raw)
		candidates, _ := m["candidates"].([]any)
		if !reply.isErr || m["reason"] != clerrors.CodeUsage || len(candidates) != 2 || !strings.Contains(string(raw), parityVM) {
			t.Fatalf("%s: %s", where, raw)
		}
		check(where, string(raw)+reply.text)
	}
}

func TestImageGet_OversizeCardKeepsAvailability(t *testing.T) {
	russian(t)
	cloud := withImageCloud(t)
	id := imgID(1)
	img := cloud.detail[id]
	img.Icon = strings.Repeat("x", 70000) + "Bearer fixture-icon"
	cloud.hidden[id] = true
	check := func(compact bool) {
		t.Helper()
		out, stderr, code := execCLI(t, "image", "get", id, "--full")
		if code != 0 || !strings.Contains(out, "НЕ доступен") || strings.Contains(out, "evo vm create") || strings.Contains(out+stderr, "fixture-") {
			t.Fatalf("unsafe CLI card, exit=%d: %.500s", code, out+stderr)
		}
		out, stderr, code = execCLI(t, "--json", "image", "get", id, "--full")
		m := parseObject(out)
		card, _ := m["image"].(map[string]any)
		fields, _ := m["fields"].([]any)
		if code != 0 || card["id"] != id || m["available_in_project"] != false || m["ready"] != true || m["create"] != nil || m["warning"] == nil || strings.Contains(out+stderr, "fixture-") {
			t.Fatalf("unsafe JSON card, exit=%d: %.500s", code, out+stderr)
		}
		if compact && (card["name"] != img.Name || len(fields) != len(img.MetadataFields)) {
			t.Fatalf("compact view lost fields: %.500s", out)
		}
	}
	check(true)
	img.Description = strings.Repeat("x", 70000) + "Bearer fixture-detail"
	check(false)
}

func TestImageList_UnknownZoneMasksSuggestions(t *testing.T) {
	w, _ := withJSONWorld(t)
	installHTTPRoundTripper(t, w.rt)
	original := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/availability-zones" {
			return httpFault(200, `{"items":[{"id":"`+pvZone+`","name":"Bearer fixture-zone"}],"total":1}`)(r)
		}
		return original(r)
	}
	code, out, stderr := runCLI(t, "", "image", "list", "--zone", "missing", "--json")
	if code != clerrors.ExitNotFound || !strings.Contains(stderr, "[REDACTED]") || strings.Contains(out+stderr, "fixture-zone") {
		t.Fatalf("exit=%d: %s%s", code, out, stderr)
	}
}
