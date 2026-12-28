// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package testrules

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/cli"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

const (
	accessVM    = "00000000-0000-4000-8000-000000000001"
	accessZone  = "00000000-0000-4000-8000-000000000002"
	accessImage = "00000000-0000-4000-8000-000000000003"
)

// The subprocess runs the normal CLI, including signal handling and JSON-RPC.
// Its transport has no network connection. Only the test parent gets the POST
// password over a separate pipe, independently of the result and the file.
type accessTransport struct {
	scenario string
	oracle   io.Writer
}

func (f accessTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var result any
	switch req.URL.Path {
	case "/api/v1/auth/token":
		result = map[string]any{"access_token": "fixture", "expires_in": 3600}
	case "/api/v1/availability-zones":
		result = []provision.AvailabilityZone{{ID: accessZone, Name: "test-zone"}}
	case "/api/v1/images/" + accessImage:
		fields := []provision.ImageMetadataField{{Name: "linux_password", FieldType: "linux_password", Sensitive: true}}
		if f.scenario == "http" || f.scenario == "http-key" {
			fields = append(fields, provision.ImageMetadataField{Name: "public_key", FieldType: "public_key"})
		}
		if f.scenario == "http-getimage-fail" {
			return &http.Response{StatusCode: http.StatusNotFound, Status: "404 Not Found", Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"detail":"not found"}`)), Request: req}, nil
		}
		result = provision.ImageDetail{ID: accessImage, Name: "test-image", MetadataFields: fields}
	case "/api/v1/images":
		if req.URL.Query().Get("project_id") != "" {
			result = map[string]any{"items": []provision.Image{{ID: accessImage, Name: "test-image"}}, "total": 1}
		} else {
			result = []provision.Image{{ID: accessImage, Name: "test-image"}}
		}
	case "/api/v1/flavors":
		result = []provision.Flavor{{ID: "00000000-0000-4000-8000-000000000004", Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1, Share: "1:10", GPU: new(int), Type: &provision.FlavorType{}}}
	case "/api/v1/subnets":
		result = []provision.Subnet{{ID: "00000000-0000-4000-8000-000000000005", Default: true, Name: "default", AvailabilityZoneID: accessZone}}
	case "/api/v1/security-groups":
		result = []provision.SecurityGroup{{ID: "00000000-0000-4000-8000-000000000006", Default: true, Name: "default", AvailabilityZoneID: accessZone}}
	case "/api/v1.1/vms":
		var creates []provision.CreateVMRequest
		if req.Method != http.MethodPost || json.NewDecoder(req.Body).Decode(&creates) != nil || len(creates) != 1 {
			return nil, fmt.Errorf("invalid create request")
		}
		if (f.scenario == "http" || f.scenario == "http-key") && creates[0].ImageMetadata["public_key"] != vmAccessPublicKey {
			return nil, fmt.Errorf("VM request omitted the owner key")
		}
		if err := json.NewEncoder(f.oracle).Encode(creates[0].ImageMetadata["linux_password"]); err != nil {
			return nil, err
		}
		result = []provision.VM{{ID: accessVM, Status: "creating"}}
	case "/api/v1/vms/" + accessVM:
		status := "active"
		if f.scenario == "timeout" || f.scenario == "verbose" || f.scenario == "interrupt" ||
			f.scenario == "deploy-timeout" || f.scenario == "deploy-interrupt" {
			status = "creating"
		}
		if f.scenario == "interrupt" || f.scenario == "deploy-interrupt" {
			if err := syscall.Kill(os.Getpid(), syscall.SIGINT); err != nil {
				return nil, err
			}
		}
		result = provision.VMDetail{
			ID:    accessVM,
			State: status,
			Interfaces: []provision.VMInterface{
				{ID: "00000000-0000-4000-8000-000000000101", Primary: true, Type: "regular"},
			},
		}
	default:
		if req.Method != http.MethodGet && req.Method != http.MethodHead {
			return nil, fmt.Errorf("unexpected write to %s", req.URL.Path)
		}
		result = map[string]any{"items": []any{}, "total": 0}
	}
	body, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}
	return &http.Response{StatusCode: http.StatusOK, Status: "200 OK", Header: make(http.Header), Body: io.NopCloser(bytes.NewReader(body)), Request: req}, nil
}

// JSON-RPC nests the tool's serialized object in content[].text. Search strings
// after unescaping each layer as well as scanning the original wire bytes.
func checkVMAccessJSON(t *testing.T, name string, value any, password string) {
	t.Helper()
	switch v := value.(type) {
	case map[string]any:
		for k, item := range v {
			if k == "password" || k == "passwords" || strings.Contains(k, password) {
				t.Errorf("%s contains a credential field", name)
			}
			checkVMAccessJSON(t, name, item, password)
		}
	case []any:
		for _, item := range v {
			checkVMAccessJSON(t, name, item, password)
		}
	case string:
		if strings.Contains(v, password) {
			t.Errorf("%s contains a credential in decoded text", name)
		}
		if strings.HasPrefix(v, "{") || strings.HasPrefix(v, "[") {
			var nested any
			if json.Unmarshal([]byte(v), &nested) == nil {
				checkVMAccessJSON(t, name, nested, password)
			}
		}
	}
}

func checkVMAccessText(t *testing.T, channel, value, password string) {
	t.Helper()
	if n := strings.Count(value, password); n != 0 {
		t.Errorf("%s contains the generated password %d times", channel, n)
	}
}

// Inspect progress separately from the tool result, including JSON escaping.
func checkVMAccessEvent(t *testing.T, transport string, event map[string]any, password, token string) bool {
	t.Helper()
	progress := event["method"] == "notifications/progress"
	if progress {
		transport += " notifications/progress"
		params, _ := event["params"].(map[string]any)
		message, _ := params["message"].(string)
		if params["progressToken"] != token || message == "" {
			t.Error("missing progress message for the provision call")
		}
	}
	checkVMAccessJSON(t, transport, event, password)
	return progress
}

func TestVMAccessOutput(t *testing.T) {
	if scenario := os.Getenv("EVO_TEST_ACCESS_SCENARIO"); scenario != "" {
		httpretry.DefaultBase = accessTransport{scenario: scenario, oracle: os.NewFile(3, "create request")}
		os.Args = append([]string{"evo"}, os.Args[3:]...)
		cli.Main("test", "", "")
		return
	}
	filePattern := regexp.MustCompile(`vm-access/[0-9a-f]{32}\.txt`)
	scenarios := []string{
		"text", "json", "interrupt", "timeout", "verbose", "creating", "stdio", "stack",
		"deploy-text", "deploy-json", "deploy-interrupt", "deploy-timeout", "deploy-creating", "deploy-stdio",
	}
	for _, scenario := range scenarios {
		t.Run(scenario, func(t *testing.T) {
			t.Parallel()
			isDeploy := strings.HasPrefix(scenario, "deploy-")
			root := t.TempDir()
			conf := filepath.Join(root, "config")
			if err := os.Mkdir(conf, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(conf, "config.yaml"), []byte("journal: true\nupdate_check: false\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var password string
			run := func(stdin string, args ...string) (string, string, int) {
				t.Helper()
				ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
				defer cancel()
				cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestVMAccessOutput$", "--"}, args...)...)
				cmd.Dir = root
				timeout := "20"
				if scenario == "timeout" || scenario == "verbose" || scenario == "deploy-timeout" {
					timeout = "1"
				}
				cmd.Env = []string{
					"PATH=" + os.Getenv("PATH"), "HOME=" + root, "CLOUDRU_CONFIG_DIR=" + conf,
					"CLOUDRU_PROJECT_ID=00000000-0000-4000-8000-000000000007", "CLOUDRU_REGION=" + accessZone,
					"CLOUDRU_IMAGE_ID=" + accessImage, "CLOUDRU_KEY_ID=test", "CLOUDRU_SECRET=fixture-secret-vm-access",
					"CLOUDRU_TIMEOUT=" + timeout, "EVO_TEST_ACCESS_SCENARIO=" + scenario, "GORACE=atexit_sleep_ms=0",
				}
				rd, wr, err := os.Pipe()
				if err != nil {
					t.Fatal(err)
				}
				defer rd.Close()
				cmd.ExtraFiles = []*os.File{wr}
				var out, stderr bytes.Buffer
				interactive := scenario == "stdio" && stdin != ""
				if !interactive {
					cmd.Stdout = &out
				}
				cmd.Stderr = &stderr
				if interactive {
					input, e := cmd.StdinPipe()
					if e != nil {
						t.Fatal(e)
					}
					output, e := cmd.StdoutPipe()
					if e != nil {
						t.Fatal(e)
					}
					if e = cmd.Start(); e != nil {
						t.Fatal(e)
					}
					init, call, _ := strings.Cut(stdin, "\n")
					fmt.Fprintln(input, init)
					fmt.Fprintln(input, strings.Replace(strings.Replace(call, `"id":1`, `"id":9`, 1), `,"confirmed":true`, "", 1))
					reader := bufio.NewReader(io.TeeReader(output, &out))
					if _, e = reader.ReadBytes('\n'); e != nil {
						t.Fatal(e)
					}
					preview, e := reader.ReadBytes('\n')
					if e != nil {
						t.Fatal(e)
					}
					id := vmApprovalID(t, preview)
					fmt.Fprint(input, strings.Replace(call, `"confirmed":true`, fmt.Sprintf(`"confirmed":true,"preview_id":%q`, id), 1))
					input.Close()
					if _, e = io.Copy(io.Discard, reader); e != nil {
						t.Fatal(e)
					}
					err = cmd.Wait()
				} else {
					cmd.Stdin = strings.NewReader(stdin)
					err = cmd.Run()
				}
				wr.Close()
				var got string
				dec := json.NewDecoder(rd)
				if e := dec.Decode(&got); e == nil {
					if password != "" || got == "" || dec.Decode(new(string)) != io.EOF {
						t.Fatal("expected exactly one create with a generated password")
					}
					password = got
				} else if e != io.EOF {
					t.Fatal(e)
				}
				if ctx.Err() != nil || cmd.ProcessState == nil {
					t.Fatalf("command did not finish: %v", err)
				}
				return out.String(), stderr.String(), cmd.ProcessState.ExitCode()
			}
			args := []string{"--yes", "vm", "create", "web", "--no-public-ip"}
			var planID string
			if isDeploy {
				planOut, planErr, planCode := run("", "--json", "deploy", "plan", "--name", "web", "--external-ip=false")
				var planned struct {
					PlanID string `json:"plan_id"`
				}
				if planCode != 0 || json.Unmarshal([]byte(planOut), &planned) != nil || planned.PlanID == "" {
					t.Fatalf("deploy plan returned exit %d, no plan_id: out=%s err=%s", planCode, planOut, planErr)
				}
				planID = planned.PlanID
				args = []string{"--yes", "deploy", "apply", planID}
			}
			switch scenario {
			case "text", "deploy-text":
			case "verbose":
				args = append([]string{"--verbose"}, args...)
			default:
				args = append([]string{"--json", "--verbose"}, args...)
			}
			if scenario == "creating" || scenario == "deploy-creating" {
				args = append(args, "--wait=false")
			}
			var jobID string
			if scenario == "stack" {
				manifest := filepath.Join(root, "stack.json")
				if err := os.WriteFile(manifest, []byte(`{"name":"web","vm":{"name":"web","private":true}}`), 0600); err != nil {
					t.Fatal(err)
				}
				out, stderr, code := run("", "--json", "stack", "plan", "--manifest", manifest)
				var job struct {
					JobID string `json:"job_id"`
				}
				if code != 0 || json.Unmarshal([]byte(out), &job) != nil || job.JobID == "" {
					t.Fatalf("stack plan returned exit %d, no job: %s", code, stderr)
				}
				jobID = job.JobID
				args = []string{"--yes", "--json", "stack", "apply", jobID}
			}
			var stdin string
			if scenario == "stdio" {
				args = []string{"mcp", "--toolsets", "vm"}
				stdin = `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{}}` + "\n" + `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"provision","arguments":{"name":"web","no_public_ip":true,"confirmed":true},"_meta":{"progressToken":"test"}}}` + "\n"
			} else if scenario == "deploy-stdio" {
				args = []string{"mcp", "--toolsets", "deploy"}
				stdin = `{"jsonrpc":"2.0","id":"init","method":"initialize","params":{}}` + "\n" + fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"deploy_apply","arguments":{"plan_id":%q,"confirmed":true},"_meta":{"progressToken":"test"}}}`, planID) + "\n"
			}
			out, stderr, code := run(stdin, args...)
			want := 0
			switch scenario {
			case "interrupt", "deploy-interrupt":
				want = 130
			case "timeout", "verbose", "deploy-timeout":
				want = 1
			}
			if password == "" {
				t.Fatalf("no generated password sent in POST; exit %d, out=%s, stderr=%s", code, out, stderr)
			}
			if code != want {
				t.Errorf("exit %d, want %d (out=%s stderr=%s)", code, want, out, stderr)
			}
			checkVMAccessText(t, scenario+" stdout", out, password)
			checkVMAccessText(t, scenario+" stderr", stderr, password)
			result := out
			switch {
			case scenario == "stdio" || scenario == "deploy-stdio":
				decoder := json.NewDecoder(strings.NewReader(out))
				progress, replies := 0, 0
				for {
					var event map[string]any
					err := decoder.Decode(&event)
					if err == io.EOF {
						break
					}
					if err != nil {
						t.Fatal("malformed stdio JSON-RPC event")
					}
					if checkVMAccessEvent(t, "MCP stdio", event, password, "test") {
						progress++
					}
					if event["id"] == float64(1) {
						replies++
						answer, err := json.Marshal(event["result"])
						if err != nil {
							t.Fatal(err)
						}
						result = string(answer)
					}
				}
				if replies != 1 || progress == 0 {
					t.Fatal("expected a tool reply and progress notifications")
				}
			case scenario == "verbose":
				result = stderr
			case want != 0:
				var details map[string]any
				for line := range strings.SplitSeq(strings.TrimSpace(stderr), "\n") {
					var record map[string]any
					if json.Unmarshal([]byte(line), &record) != nil {
						t.Fatal("malformed stderr record")
					}
					checkVMAccessJSON(t, "stderr", record, password)
					if failure, ok := record["error"].(map[string]any); ok {
						details, _ = failure["details"].(map[string]any)
					}
				}
				if out != "" || details["vm_id"] != accessVM {
					t.Fatal("expected the new VM in error.details on stderr and empty stdout")
				}
				checkVMAccessJSON(t, "error.details", details, password)
				result, _ = details["access_file"].(string)
			case scenario != "text" && scenario != "deploy-text":
				var answer map[string]any
				if json.Unmarshal([]byte(out), &answer) != nil {
					t.Fatal("malformed JSON result")
				}
				checkVMAccessJSON(t, "stdout", answer, password)
			}
			path := filePattern.FindString(result)
			if path == "" || !strings.Contains(out+stderr, accessVM) {
				t.Fatalf("result omitted VM ID or access file; exit %d, out=%s, stderr=%s", code, out, stderr)
			}
			if scenario == "text" || scenario == "deploy-text" {
				if !strings.Contains(out, conf) {
					t.Errorf("%s output omitted config.Dir() (%s) alongside access_file:\n%s", scenario, conf, out)
				}
			}
			if jobID != "" {
				out, stderr, code := run("", "--json", "stack", "status", jobID)
				var answer map[string]any
				if code != 0 || json.Unmarshal([]byte(out), &answer) != nil || !strings.Contains(out, path) {
					t.Fatal("stack status omitted the saved access file")
				}
				checkVMAccessJSON(t, "stack status", answer, password)
				checkVMAccessText(t, "stack status stderr", stderr, password)
			}
			diag := filepath.Join(root, "export.jsonl")
			diagOut, diagErr, code := run("", "--json", "diag", "export", "--out", diag)
			checkVMAccessText(t, "diag export stdout", diagOut, password)
			checkVMAccessText(t, "diag export stderr", diagErr, password)
			toolMarker := `"provision"`
			if isDeploy {
				toolMarker = `"deploy_apply"`
			}
			data, err := os.ReadFile(diag)
			if code != 0 || err != nil || !bytes.Contains(data, []byte(toolMarker)) {
				t.Fatalf("export omitted the %s call", toolMarker)
			}
			checkVMAccessText(t, "diag export", string(data), password)
			// The interrupt and deferred call retain the intent. A stack records the
			// outer operation in history and the VM step in the saved job.
			required := map[string]string{
				".evo/state.json": accessVM, ".evo/history/*.jsonl": toolMarker,
			}
			if scenario == "interrupt" || scenario == "creating" || scenario == "deploy-interrupt" || scenario == "deploy-creating" {
				required[".evo/intents/*.json"] = toolMarker
			}
			if jobID != "" {
				required[".evo/history/*.jsonl"] = `"stack_apply"`
				required[".evo/stack-jobs/"+jobID+".json"] = accessVM
			}
			checkVMAccessFiles(t, root, conf, path, password, required)
		})
	}
}

func checkVMAccessFiles(t *testing.T, root, conf, path, password string, required map[string]string) {
	t.Helper()
	dir := filepath.Join(conf, "vm-access")
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm() != 0700 {
		t.Fatal("expected a private access directory with mode 0700")
	}
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) != 1 || !entries[0].Type().IsRegular() || path != "vm-access/"+entries[0].Name() {
		t.Fatal("expected exactly one file at the reported path")
	}
	err = filepath.WalkDir(root, func(name string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, name)
		if err != nil {
			return err
		}
		if strings.Contains(rel, password) {
			return fmt.Errorf("generated password in a file or directory name")
		}
		if d.IsDir() {
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("unexpected file type in fixture directory: %s", d.Name())
		}
		data, err := os.ReadFile(name)
		if err != nil {
			return err
		}
		if name == filepath.Join(conf, path) {
			info, err := d.Info()
			if err != nil || info.Mode().Perm() != 0600 || string(data) != password {
				t.Error("access file differs from POST or has unsafe permissions")
			}
			return nil
		}
		checkVMAccessText(t, rel, string(data), password)
		for pattern, marker := range required {
			if match, _ := filepath.Match(pattern, rel); match && bytes.Contains(data, []byte(marker)) {
				delete(required, pattern)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	for pattern := range required {
		t.Errorf("%s omitted the operation", pattern)
	}
}
