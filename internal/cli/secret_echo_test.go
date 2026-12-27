// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// secretMarker is a password inside a cloud-init template: the value of a
// secret argument (CLISpec.SecretFiles) the call carries.
const secretMarker = "ASTRA2251SECRET42"

// A service that echoes the body of the request in its refusal does not
// carry the value of a secret argument into evo's answer: the template of
// image_create, with a password in it, is masked in the error over MCP
// (stdio, HTTP) and in the CLI, human and --json (Астра #2257).
func TestSecretArgs_NotEchoedInTheCloudsError(t *testing.T) {
	w, _ := withJSONWorld(t)
	srv := parityServers(t)
	original := w.rt.extra
	echoes := 0
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/images" {
			echoes++
			body, _ := io.ReadAll(r.Body)
			reply, _ := json.Marshal(map[string]string{"message": "invalid request body: " + string(body)})
			return httpFault(400, string(reply))(r)
		}
		return original(r)
	}
	args := map[string]any{"name": "img-web", "disk_id": parityVM,
		"user_data_template": "#cloud-config\npassword: " + secretMarker, "confirmed": true}
	check := func(where, text string) {
		t.Helper()
		if strings.Contains(text, secretMarker) {
			t.Errorf("%s: the secret of the template is in the answer: %s", where, text)
		}
	}
	check("mcp stdio", string(approvedStdioRaw(t, srv.stdio, "image_create", args)))
	forgetRun(w)
	h, _ := json.Marshal(toolTextDetails(t, "image_create", approvedHTTPRaw(t, srv.http, "image_create", args)))
	check("mcp http", string(h))
	forgetRun(w)
	delete(args, "confirmed")
	raw, _ := json.Marshal(args)
	for _, extra := range [][]string{nil, {"--json"}} {
		forgetRun(w)
		_, out, errOut := runCLI(t, "", append([]string{"tools", "call", "image_create", "--args-json", string(raw), "--yes"}, extra...)...)
		check("cli "+strings.Join(extra, " "), out+errOut)
	}
	// A service that echoes the template in the image it answers: the
	// success goes out without it (image_create drops it).
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/images" {
			echoes++
			body, _ := io.ReadAll(r.Body)
			var sent map[string]any
			_ = json.Unmarshal(body, &sent)
			sent["id"] = parityVM
			reply, _ := json.Marshal(sent)
			return httpFault(200, string(reply))(r)
		}
		return original(r)
	}
	forgetRun(w)
	args["confirmed"] = true
	check("mcp stdio, a success", string(approvedStdioRaw(t, srv.stdio, "image_create", args)))
	if echoes < 4 {
		t.Fatalf("the service echoed %d requests, want one per surface (4): the world did not reach the write", echoes)
	}
}

// platformWords are the words of a refusal of the platform that a call
// with no secret in it shows as they are.
const platformWords = "PLATFORM-WORDS-2419"

// A call that sends the cloud a value that may be a secret — the env of an
// app, a password or any value the caller gave in the metadata of a VM's
// image — does not carry it into evo's answer when the service echoes the
// body of the request in its refusal: over MCP (stdio, HTTP) and in the
// CLI, human and --json (the cause evo names by the code of a refusal stays:
// TestSecretWriteAnswer_ACallThatSentASecret). A VM whose metadata holds only evo's public key, login
// and hostname keeps the platform's words (аудит 1.9 rc.1, A19-2, #2419;
// the class of #2257; «Риск»: a refusal of the most frequent paid tool
// keeps what tells the agent what to do next). Not a list of arguments:
// the client that sends such a value marks the call.
func TestSecretValues_NotEchoedInTheCloudsError(t *testing.T) {
	for _, c := range []struct {
		name, tool, path string
		args             map[string]any
		secret           bool
	}{
		{"the env of an app", "ca_deploy", "/v2/containers", map[string]any{"name": "app", "image": "nginx:1.27", "env": map[string]any{"DB_PASSWORD": secretMarker}}, true},
		{"a value the caller gave", "provision", "/api/v1.1/vms", map[string]any{"name": "app", "image_metadata": map[string]any{"public_key": vmCreateOwnerKey + " " + secretMarker}}, true},
		{"evo's key and login only", "provision", "/api/v1.1/vms", map[string]any{"name": "app"}, false},
		{"the name of an env variable", "ca_deploy", "/v2/containers", map[string]any{"name": "app", "image": "nginx:1.27", "env": map[string]any{secretMarker: ""}}, true},
		{"the default of a field of an image", "image_create", "/api/v1/images", map[string]any{"name": "img-web", "disk_id": parityVM,
			"image_metadata": []any{map[string]any{"name": "admin_password", "display_name": "Password", "display_position": 1, "field_type": "plain_password", "default_value": secretMarker, "sensitive": true}}}, true},
		{"the fields of an image with no default", "image_create", "/api/v1/images", map[string]any{"name": "img-web", "disk_id": parityVM,
			"image_metadata": []any{map[string]any{"name": "admin_password", "display_name": "Password", "display_position": 1, "field_type": "plain_password", "sensitive": true}}}, false},
	} {
		t.Run(c.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			srv := parityServers(t)
			original := w.rt.extra
			echoes := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && r.URL.Path == c.path {
					echoes++
					body, _ := io.ReadAll(r.Body)
					reply, _ := json.Marshal(map[string]string{"code": "vm_quota_exceeded", "message": platformWords + ": no room for: " + string(body)})
					return httpFault(400, string(reply))(r)
				}
				return original(r)
			}
			// The preview names the variables of an app, not their values:
			// a name is the caller's own word there, and the cloud's echo
			// of it is what must not show.
			env, _ := c.args["env"].(map[string]any)
			_, named := env[secretMarker]
			check := func(where, text string, sensitive bool) {
				t.Helper()
				if sensitive && (strings.Contains(text, platformWords) || !named && strings.Contains(text, secretMarker)) {
					t.Errorf("%s: the cloud's text of a call that sent a secret is in the answer: %s", where, text)
				}
				if !sensitive && !strings.Contains(text, platformWords) {
					t.Errorf("%s: the platform's words are lost with no secret sent: %s", where, text)
				}
			}
			args := map[string]any{"confirmed": true}
			for k, v := range c.args {
				args[k] = v
			}
			stdio, httpCall := stdioRaw, httpRaw
			if c.tool == "image_create" || c.tool == "provision" {
				stdio, httpCall = approvedStdioRaw, approvedHTTPRaw
			}
			check("mcp stdio", string(stdio(t, srv.stdio, c.tool, args)), c.secret)
			forgetRun(w)
			if c.tool == "provision" && !c.secret {
				before := echoes
				refusal := httpDetails(t, srv.http, c.tool, args)
				if refusal["reason"] != "CONFIG_INVALID" || echoes != before {
					t.Fatal("server-only SSH access reached the VM request")
				}
				args["image_metadata"] = map[string]any{"public_key": vmCreateOwnerKey}
				h, _ := json.Marshal(toolTextDetails(t, c.tool, httpCall(t, srv.http, c.tool, args)))
				check("mcp http with supplied key", string(h), true)
				delete(args, "image_metadata")
			} else {
				h, _ := json.Marshal(toolTextDetails(t, c.tool, httpCall(t, srv.http, c.tool, args)))
				check("mcp http", string(h), c.secret)
			}
			delete(args, "confirmed")
			raw, _ := json.Marshal(args)
			for _, extra := range [][]string{nil, {"--json"}} {
				forgetRun(w)
				_, out, errOut := runCLI(t, "", append([]string{"tools", "call", c.tool, "--args-json", string(raw), "--yes"}, extra...)...)
				check("cli "+strings.Join(extra, " "), out+errOut, c.secret)
			}
			if echoes < 4 {
				t.Fatalf("the service echoed %d requests, want one per surface (4): the world did not reach the write", echoes)
			}
		})
	}
}

// A ca_deploy call carrying env values that receives HTTP 200 with a terminal
// operation error echoing the env value in error.message and error.code must
// hide the control value across human CLI, --json CLI, MCP stdio, and MCP HTTP
// in both EN and RU locales.
func TestCADeploy_EnvNotEchoedInHTTP200TerminalFailure(t *testing.T) {
	const controlVal = "CONTROL-ENV-VAL-2909"
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang("en") })

			w, _ := withJSONWorld(t)
			srv := parityServers(t)
			original := w.rt.extra
			echoes := 0
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.Method == http.MethodPost && r.URL.Path == "/v2/containers" {
					echoes++
					body := fmt.Sprintf(`{"id":"op-ca-fail","done":true,"error":{"code":"BAD_ENV_%s","message":"invalid env value %s"}}`, controlVal, controlVal)
					return httpFault(200, body)(r)
				}
				return original(r)
			}
			check := func(where, text string) {
				t.Helper()
				if strings.Contains(text, controlVal) {
					t.Errorf("%s (%s): leaked env control value: %s", where, lang, text)
				}
				if strings.Contains(text, "platform_code") {
					t.Errorf("%s (%s): leaked platform_code: %s", where, lang, text)
				}
			}

			args := map[string]any{
				"name":      "secret-app",
				"image":     "nginx:1.27",
				"env":       map[string]any{"API_TOKEN": controlVal},
				"confirmed": true,
			}
			checkMCP := func(where string, raw []byte) {
				t.Helper()
				check(where, string(raw))
				result, _ := parseObject(string(raw))["result"].(map[string]any)
				fields := toolTextDetails(t, "ca_deploy", raw)
				if result["isError"] != true || fields["reason"] != "API_ERROR" {
					t.Fatalf("%s: expected isError and API_ERROR", where)
				}
			}
			checkMCP("mcp stdio", stdioRaw(t, srv.stdio, "ca_deploy", args))
			forgetRun(w)
			checkMCP("mcp http", httpRaw(t, srv.http, "ca_deploy", args))
			checkCLI := func(where string, jsonMode bool, code int, out, errOut string) {
				t.Helper()
				check(where, out+errOut)
				if code != 5 {
					t.Errorf("%s: exit %d, want 5", where, code)
				}
				if jsonMode {
					if c, reason, _ := cliJSONError(t, errOut); c != 5 || reason != "API_ERROR" || out != "" {
						t.Errorf("%s: expected only a JSON API_ERROR with code 5", where)
					}
				}
			}

			delete(args, "confirmed")
			raw, _ := json.Marshal(args)
			for _, extra := range [][]string{nil, {"--json"}} {
				forgetRun(w)
				code, out, errOut := runCLI(t, "", append([]string{"tools", "call", "ca_deploy", "--args-json", string(raw), "--yes"}, extra...)...)
				checkCLI("cli tools call "+strings.Join(extra, " "), len(extra) > 0, code, out, errOut)
			}
			for _, extra := range [][]string{nil, {"--json"}} {
				forgetRun(w)
				code, out, errOut := runCLI(t, "", append([]string{"ca", "deploy", "secret-app", "--image", "nginx:1.27", "--env", "API_TOKEN=" + controlVal, "--yes"}, extra...)...)
				checkCLI("cli ca deploy "+strings.Join(extra, " "), len(extra) > 0, code, out, errOut)
			}
			if echoes < 6 {
				t.Fatalf("expected 6 POST requests across surfaces, got %d", echoes)
			}
		})
	}
}
