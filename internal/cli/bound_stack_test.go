// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/stack"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func projectCallTransport(t *testing.T, projects []string, transport string, readOnly bool) toolCall {
	t.Helper()
	return projectServerTransport(t, newMCPServer(projects), transport, readOnly)
}

func projectServerTransport(t *testing.T, s *mcp.Server, transport string, readOnly bool) toolCall {
	t.Helper()
	if readOnly {
		s.SetReadOnly()
	}
	var server *httptest.Server
	if transport == "SSE" {
		h := mcp.NewHTTPHandler(s, mcp.HTTPOptions{BearerToken: "test-key"})
		server = httptest.NewServer(h)
		t.Cleanup(func() { h.Close(); server.Close() })
	}
	return func(name string, args map[string]any) roAnswer {
		t.Helper()
		body := roRequest("tools/call", map[string]any{"name": name, "arguments": args})
		if server == nil {
			a, _ := roDecode(t, runStdio(t, s, body))
			return a
		}
		req, err := http.NewRequest(http.MethodPost, server.URL+"/mcp", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Accept", "text/event-stream")
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer test-key")
		resp, err := server.Client().Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		for _, line := range bytes.Split(data, []byte("\n")) {
			if msg, ok := bytes.CutPrefix(line, []byte("data: ")); ok {
				a, _ := roDecode(t, msg)
				return a
			}
		}
		t.Fatalf("no response in POST stream: %s", data)
		return roAnswer{}
	}
}

func storedStackJob(t *testing.T, project, status string) *stack.Job {
	t.Helper()
	j := stack.Plan(stack.Manifest{Name: "group", VPC: &stack.VPCSpec{Name: "stack-net"}})
	j.ProjectID, j.Status = project, status
	j.Steps[0].ResourceID = "fixture-resource-" + j.ID
	j.Outputs["vpc"] = j.Steps[0].ResourceID
	if err := j.Save(); err != nil {
		t.Fatal(err)
	}
	return j
}

func TestStackJobsSharedDirectory(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		t.Run(transport+"/receipt", func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			const second = "00000000-0000-4000-8000-00000000face"
			const receipt = "0123456789abcdef0123456789abcdef"
			job := storedStackJob(t, strings.ToUpper(second), "done")
			call := projectCallTransport(t, []string{allowedProject, second}, transport, false)
			for _, key := range []string{fakeKeyID, "another-key"} {
				job.VMAccess = map[string]stack.VMAccess{"vm": {ID: receipt, Owner: state.NewMaker("", key).VMAccessOwner()}}
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}
				got := call("stack_status", map[string]any{"job_id": job.ID})
				out := parseObject(got.text)
				files, _ := out["access_files"].(map[string]any)
				if got.isErr || out["project_id"] != second || (key == fakeKeyID && files["vm"] != "vm-access/"+receipt+".txt") || (key != fakeKeyID && strings.Contains(got.text, receipt)) {
					t.Fatalf("access files of the recorded project and owner: %s", got.text)
				}
			}
		})
		t.Run(transport+"/unavailable-project", func(t *testing.T) {
			setupCLI(t)
			const unavailable = "00000000-0000-4000-8000-00000000beef"
			srv := mcp.New(func(over map[string]any) (*engine.Engine, error) {
				if over["ProjectID"] == unavailable {
					return nil, errors.New("private configuration details")
				}
				return &engine.Engine{Config: config.Config{ProjectID: allowedProject}}, nil
			}, "test")
			srv.SetStateDir(t.TempDir())
			srv.SetProjectPolicy(projectscope.New([]string{allowedProject, unavailable}))
			call := projectServerTransport(t, srv, transport, false)
			job := storedStackJob(t, unavailable, "done")
			for _, name := range []string{"stack_status", "stack_apply", "stack_destroy"} {
				got := call(name, map[string]any{"job_id": job.ID})
				absent := call(name, map[string]any{"job_id": "stk-1111111111"})
				if !got.isErr || got != absent || parseObject(got.text)["reason"] != "NOT_FOUND" {
					t.Fatalf("%s exposed unavailable project: %+v", name, got)
				}
			}
			got := call("stack_plan", map[string]any{"manifest": map[string]any{"name": "group"}})
			if got.isErr || strings.Contains(got.text, "existing_jobs") || strings.Contains(got.text, job.ID) {
				t.Fatalf("project lookup failure changed the duplicate warning: %s", got.text)
			}
		})
		for _, ro := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/readOnly-%t", transport, ro), func(t *testing.T) {
				fc := setupCLI(t)
				saveProfile(t, "default", allowedProject)
				var requests atomic.Int32
				old := httpretry.DefaultBase
				httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					requests.Add(1)
					w := httptest.NewRecorder()
					http.Error(w, "unexpected request", http.StatusBadRequest)
					return w.Result(), nil
				})
				t.Cleanup(func() { httpretry.DefaultBase = old })
				call := projectCallTransport(t, []string{allowedProject, otherProject}, transport, ro)
				a := storedStackJob(t, allowedProject, "done")
				b := storedStackJob(t, otherProject, "done")
				args := map[string]any{"manifest": map[string]any{"name": "group"}}
				want := call("stack_plan", args)
				visible := parseObject(want.text)["existing_jobs"]
				if want.isErr || !strings.Contains(want.text, a.ID) || !strings.Contains(want.text, b.ID) || parseObject(want.text)["project_id"] != allowedProject {
					t.Fatalf("admitted jobs: %+v", want)
				}
				id, _ := parseObject(want.text)["job_id"].(string)
				planned, err := stack.LoadJob(id)
				if err != nil || planned.ProjectID != allowedProject {
					t.Fatalf("saved plan: %+v, %v", planned, err)
				}
				missing := "stk-ffffffffff"
				for _, status := range []string{"planned", "running", "done", "error", "deleting", "destroyed"} {
					for _, project := range []string{"ffffffff-ffff-4fff-8fff-ffffffffffff", ""} {
						job := storedStackJob(t, project, status)
						path := filepath.Join(config.DataDir(os.Getenv("HOME")), "stack-jobs", job.ID)
						before, err := os.ReadFile(path + ".json")
						if err != nil {
							t.Fatal(err)
						}
						tools := []string{"stack_status"}
						if !ro {
							tools = append(tools, "stack_apply", "stack_destroy")
						}
						for _, name := range tools {
							for _, confirm := range []bool{false, true} {
								if name == "stack_status" && confirm {
									continue
								}
								input := map[string]any{"job_id": missing}
								if confirm {
									input["confirmed"] = true
								}
								absent := call(name, input)
								input["job_id"] = job.ID
								got := call(name, input)
								if !got.isErr || parseObject(got.text)["reason"] != "NOT_FOUND" || got != absent || strings.Contains(got.text, "stack-jobs") {
									t.Fatalf("%s/%s: %+v, missing %+v", name, status, got, absent)
								}
							}
						}
						after, err := os.ReadFile(path + ".json")
						if err != nil || !bytes.Equal(before, after) {
							t.Fatalf("changed unavailable job %s: %v", status, err)
						}
						if _, err := os.Stat(path + ".lock"); !os.IsNotExist(err) {
							t.Fatalf("unavailable job acquired a lock: %v", err)
						}
					}
				}
				got := parseObject(call("stack_plan", args).text)
				if !reflect.DeepEqual(visible, got["existing_jobs"]) || got["warning"] != parseObject(want.text)["warning"] {
					t.Fatalf("unavailable jobs changed duplicate warning: %v", got)
				}
				status := call("stack_status", map[string]any{"job_id": b.ID})
				if status.isErr || parseObject(status.text)["project_id"] != otherProject {
					t.Fatalf("second project status: %+v", status)
				}
				if ro {
					b.Status = "running"
					if err := b.Save(); err != nil {
						t.Fatal(err)
					}
					status = call("stack_status", map[string]any{"job_id": b.ID})
					if status.isErr || parseObject(status.text)["status"] != "running" || !strings.Contains(status.text, "--read-only") {
						t.Fatalf("read-only status: %+v", status)
					}
				}
				if requests.Load() != 0 || fc.iamCalls.Load() != 0 {
					t.Fatalf("examining jobs sent %d requests (%d IAM)", requests.Load(), fc.iamCalls.Load())
				}
			})
		}
	}
}

func TestStackJobStorageErrors(t *testing.T) {
	for _, tr := range []string{"stdio", "SSE"} {
		t.Run(tr, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			call := projectCallTransport(t, []string{allowedProject}, tr, false)
			j := storedStackJob(t, allowedProject, "planned")
			home := os.Getenv("HOME")
			dir := filepath.Join(config.DataDir(home), "stack-jobs")
			if err := os.Mkdir(filepath.Join(dir, j.ID+".lock"), 0700); err != nil {
				t.Fatal(err)
			}
			lock := call("stack_status", map[string]any{"job_id": j.ID})
			if err := os.Rename(dir, dir+"-saved"); err != nil {
				t.Fatal(err)
			}
			writeFile(t, dir, "not a directory")
			save := call("stack_plan", map[string]any{"manifest": map[string]any{"name": "group"}})
			for _, a := range []roAnswer{lock, save} {
				if !a.isErr || parseObject(a.text)["hint"] == nil || strings.Contains(a.text, home) || strings.Contains(a.text, "stack-jobs") {
					t.Fatalf("storage error: %+v", a)
				}
			}
		})
	}
}

func TestUnrestrictedStackJob(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", allowedProject)
	j := storedStackJob(t, "", "planned")
	for _, tr := range []string{"stdio", "SSE"} {
		call := projectCallTransport(t, nil, tr, false)
		a := call("stack_status", map[string]any{"job_id": j.ID})
		if a.isErr || !strings.Contains(a.text, j.Steps[0].ResourceID) {
			t.Fatalf("%s legacy status: %+v", tr, a)
		}
		missing := call("stack_status", map[string]any{"job_id": "stk-1111111111"})
		if !strings.Contains(missing.text, "stack-jobs") {
			t.Fatalf("unrestricted missing job: %+v", missing)
		}
	}
	for _, lang := range []string{"en", "ru"} {
		t.Setenv("EVO_LANG", lang)
		code, out, errOut := runCLI(t, "", "--json", "stack", "status", j.ID)
		var record map[string]any
		if code != 0 || json.Unmarshal([]byte(out), &record) != nil || record["job_id"] != j.ID {
			t.Fatalf("CLI %s status: %d %s %s", lang, code, out, errOut)
		}
	}
}

func TestStackApplyUsesJobProject(t *testing.T) {
	for _, tr := range []string{"stdio", "SSE"} {
		t.Run(tr, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", allowedProject)
			j := stack.Plan(stack.Manifest{Name: "group", VPC: &stack.VPCSpec{Name: "stack-net"}})
			j.ProjectID = otherProject
			if err := j.Save(); err != nil {
				t.Fatal(err)
			}
			old := httpretry.DefaultBase
			var gets, posts, deletes atomic.Int32
			var owner atomic.Value
			owner.Store(otherProject)
			httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "127.0.0.1" {
					return old.RoundTrip(r)
				}
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/v1/vpcs" && r.Method == http.MethodGet:
					if r.URL.Query().Get("project_id") != otherProject {
						t.Errorf("list used %s", r.URL)
					}
					gets.Add(1)
					fmt.Fprint(w, `{"vpcs":[]}`)
				case r.URL.Path == "/v1/vpcs" && r.Method == http.MethodPost:
					var req map[string]any
					if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req["projectId"] != otherProject {
						t.Errorf("create used %v: %v", req, err)
					}
					posts.Add(1)
					fmt.Fprint(w, `{"id":"00000000-0000-4000-8000-000000000033","resourceId":"00000000-0000-4000-8000-000000000034"}`)
				case r.URL.Path == "/v1/vpcs/00000000-0000-4000-8000-000000000034":
					if r.Method == http.MethodDelete {
						deletes.Add(1)
						fmt.Fprint(w, `{"done":true,"id":"00000000-0000-4000-8000-000000000035"}`)
					} else {
						fmt.Fprintf(w, `{"id":"00000000-0000-4000-8000-000000000034","projectId":%q,"state":"READY"}`, owner.Load())
					}
				case strings.Contains(r.URL.Path, "/operations/"):
					fmt.Fprintf(w, `{"done":%t}`, strings.HasSuffix(r.URL.Path, "000000000035"))
				default:
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					http.Error(w, "unexpected request", http.StatusBadRequest)
				}
				return w.Result(), nil
			})
			t.Cleanup(func() { httpretry.DefaultBase = old })
			call := projectCallTransport(t, []string{allowedProject, otherProject}, tr, false)
			args := map[string]any{"job_id": j.ID}
			preview := call("stack_apply", args)
			if parseObject(preview.text)["status"] != "confirmation_required" || !strings.Contains(preview.text, otherProject) {
				t.Fatalf("preview: %+v", preview)
			}
			args["confirmed"] = true
			got := call("stack_apply", args)
			if got.isErr || parseObject(got.text)["project_id"] != otherProject || posts.Load() != 1 || gets.Load() == 0 {
				t.Fatalf("apply: %+v (%d reads, %d creates)", got, gets.Load(), posts.Load())
			}
			// A step whose resource has since moved to another admitted project
			// cannot authorize deletion there.
			for _, p := range []string{allowedProject, otherProject} {
				job := stack.Plan(j.Manifest)
				job.ProjectID = otherProject
				job.Outputs["vpc"] = "00000000-0000-4000-8000-000000000034"
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}
				owner.Store(p)
				args = map[string]any{"job_id": job.ID}
				if a := call("stack_destroy", args); parseObject(a.text)["status"] != "confirmation_required" || parseObject(a.text)["project_id"] != otherProject {
					t.Fatalf("destroy preview: %+v", a)
				}
				args["confirmed"] = true
				if a := call("stack_destroy", args); a.isErr || parseObject(a.text)["status"] != "destroyed" {
					t.Fatalf("destroy: %+v", a)
				}
				want := int32(0)
				if p == otherProject {
					want = 1
				}
				if deletes.Load() != want {
					t.Fatalf("deletes after %s: %d", p, deletes.Load())
				}
			}
		})
	}
}

type stackLifecycleCloud struct {
	previewCloud
}

func (c stackLifecycleCloud) ListVMsInProject(ctx context.Context, project string) ([]*provision.VM, error) {
	return c.CloudAPI.ListVMsInProject(ctx, project)
}

type stackVMBackend struct {
	fake                              jsonFake
	creates, deletes, primaryRequests atomic.Int32
}

func (vm *stackVMBackend) cloud(t *testing.T, project string) stackLifecycleCloud {
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if project != otherProject {
			vm.primaryRequests.Add(1)
			return consentJSON(http.StatusOK, "[]"), nil
		}
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/images":
			return consentJSON(http.StatusOK, `[{"id":"`+pvImage+`","name":"Ubuntu 22.04","public":true}]`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
			if r.URL.Query().Get("project_id") != project {
				t.Errorf("VM list used %s", r.URL)
			}
			if vm.creates.Load() == 0 || vm.fake.gone() {
				return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
			}
			return consentJSON(http.StatusOK, `{"items":[{"id":"`+parityVM+`","name":"web","state":"running"}],"total":1}`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
			var req []provision.CreateVMRequest
			if err := json.NewDecoder(r.Body).Decode(&req); err != nil || len(req) != 1 || req[0].ProjectID != project {
				t.Errorf("VM create has wrong project: %+v, %v", req, err)
			}
			vm.creates.Add(1)
			vm.fake.mu.Lock()
			vm.fake.fipBound = true
			vm.fake.mu.Unlock()
		case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+parityVM:
			if r.URL.Query().Get("project_id") != project {
				t.Errorf("VM delete used %s", r.URL)
			}
			vm.deletes.Add(1)
			vm.fake.mu.Lock()
			vm.fake.fipBound = false
			vm.fake.mu.Unlock()
		case r.Method == http.MethodGet && (r.URL.Path == "/api/v1/floating-ips" || r.URL.Path == "/api/v1/interfaces" || strings.HasSuffix(r.URL.Path, "/rules")):
			return consentJSON(http.StatusOK, `{"items":[],"total":0}`), nil
		}
		if resp := vm.fake.answer(r); resp != nil {
			return resp, nil
		}
		t.Errorf("unexpected request %s %s", r.Method, r.URL)
		return consentJSON(http.StatusBadRequest, "{}"), nil
	})
	return stackLifecycleCloud{previewCloud{provision.NewCloudRuAdapter(&http.Client{Transport: transport}, "")}}
}

func TestStackVMProjectLifecycle(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		for _, defaultProject := range []string{allowedProject, ""} {
			t.Run(fmt.Sprintf("%s/default-%t", transport, defaultProject != ""), func(t *testing.T) {
				setupCLI(t)
				saveProfile(t, "default", defaultProject)
				t.Setenv("CLOUDRU_IMAGE_ID", pvImage)
				t.Setenv("CLOUDRU_REGION", pvZone)

				var vm stackVMBackend
				policy := projectscope.New([]string{allowedProject, otherProject})
				factory := mcpEngineFactory(policy, startTargets(policy))
				engineFor := func(over map[string]any) (*engine.Engine, error) {
					e, err := factory(over)
					if err != nil {
						return nil, err
					}
					e.Cloud, e.Auth, e.Timings = vm.cloud(t, e.Config.ProjectID), previewToken{}, parityTimings
					return e, nil
				}
				server := func() *mcp.Server {
					s := mcp.New(engineFor, "test")
					declareStateDir(s)
					s.SetProjectPolicy(policy)
					return s
				}
				local := projectServerTransport(t, server(), "stdio", false)
				call := local
				if transport == "SSE" {
					call = projectServerTransport(t, server(), transport, false)
				}
				plan := call("stack_plan", map[string]any{"project_id": otherProject, "manifest": map[string]any{"name": "group", "vm": map[string]any{"name": "web"}}})
				job, _ := parseObject(plan.text)["job_id"].(string)
				if plan.isErr || job == "" {
					t.Fatalf("plan: %s", plan.text)
				}
				stored, err := stack.LoadJob(job)
				if err != nil || stored.ProjectID != otherProject {
					t.Fatalf("planned job for wrong project: %+v, %v", stored, err)
				}
				args := map[string]any{"job_id": job}
				if got := local("stack_apply", args); parseObject(got.text)["status"] != "confirmation_required" || !strings.Contains(got.text, otherProject) {
					t.Fatalf("apply preview: %s", got.text)
				}
				args["confirmed"] = true
				// Creating a VM with the local deployment key uses stdio.
				applied := local("stack_apply", args)
				if applied.isErr || parseObject(applied.text)["status"] != "done" || vm.creates.Load() != 1 {
					t.Fatalf("apply: %s (VM creates %d)", applied.text, vm.creates.Load())
				}
				delete(args, "confirmed")
				preview := call("stack_destroy", args)
				if parseObject(preview.text)["status"] != "confirmation_required" || parseObject(preview.text)["project_id"] != otherProject || vm.deletes.Load() != 0 {
					t.Fatalf("destroy preview: %s (VM deletes %d)", preview.text, vm.deletes.Load())
				}
				args["confirmed"] = true
				got := call("stack_destroy", args)
				stored, err = stack.LoadJob(job)
				if got.isErr || parseObject(got.text)["status"] != "destroyed" || err != nil || !stored.Destroyed() || !vm.fake.gone() || vm.deletes.Load() != 1 || vm.primaryRequests.Load() != 0 {
					t.Fatalf("destroy: %s, stored job %+v (%v), VM gone %t, VM deletes %d, other-project requests %d", got.text, stored, err, vm.fake.gone(), vm.deletes.Load(), vm.primaryRequests.Load())
				}
			})
		}
	}
}

func TestStackDestroyRequiresVMAbsence(t *testing.T) {
	const project = "00000000-0000-4000-8000-00000000aabb"
	const foreign = "00000000-0000-4000-8000-00000000ccdd"
	const target = "00000000-0000-4000-8000-00000000ffee"
	const unrelated = "00000000-0000-4000-8000-00000000ddcc"
	const visible = `{"items":[{"id":"` + target + `","name":"private-vm","state":"running"}],"total":1}`
	const absent = `{"items":[{"id":"` + unrelated + `","name":"another-private-vm"}],"total":1}`
	for _, transport := range []string{"stdio", "SSE"} {
		var unverified, gone string
		for _, tc := range []struct {
			name, recordedProject, first, confirmation string
			httpStatus                                 int
			wantGone                                   bool
		}{
			{"legacy-uppercase", strings.ToUpper(project), visible, visible, 200, false},
			{"uppercase-vm-id-on-recheck", project, absent, strings.Replace(visible, target, strings.ToUpper(target), 1), 200, false},
			{"replaced-receipt", project, visible, visible, 200, false},
			{"list-error", strings.ToUpper(project), visible, `{"message":"private-service-error"}`, 403, false},
			{"unidentified-row", strings.ToUpper(project), visible, `{"items":[{"name":"private-vm"}],"total":1}`, 200, false},
			{"absent", project, absent, absent, 200, true},
			{"other-project", foreign, absent, absent, 200, true},
		} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				setupCLI(t)
				saveProfile(t, "default", allowedProject)
				job := stack.Plan(stack.Manifest{Name: "group", VM: &stack.VMSpec{Name: "web"}})
				job.ProjectID, job.Status = strings.ToUpper(project), "done"
				job.Outputs["vm"] = target
				job.Steps[0].Status, job.Steps[0].ResourceID = "done", target
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}
				dir, err := stateDir()
				if err != nil {
					t.Fatal(err)
				}
				path := state.DefaultPath(dir)
				sf := &state.File{Deployments: []state.DeploymentRecord{{ID: target, VMID: target, ProjectID: tc.recordedProject, Status: "running", Source: state.SourceProvision}}}
				if err := state.Write(path, sf); err != nil {
					t.Fatal(err)
				}
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}

				// Replace the receipt between preview and the locked VM delete.
				// The response must withhold the replacement's owner and details.
				replacing := tc.name == "replaced-receipt"
				wantState := before
				if replacing {
					wantState = bytes.ReplaceAll(before, []byte(project), []byte(foreign))
				}
				var replaced atomic.Bool

				var reads atomic.Int32
				policy := projectscope.New([]string{allowedProject, project})
				factory := mcpEngineFactory(policy, startTargets(policy))
				s := mcp.New(func(over map[string]any) (*engine.Engine, error) {
					eng, err := factory(over)
					if err != nil {
						return nil, err
					}
					rt := roundTripFunc(func(r *http.Request) (*http.Response, error) {
						if requested := r.URL.Query().Get("project_id"); requested != "" && requested != project {
							t.Errorf("request used another project: %s", r.URL)
							return consentJSON(http.StatusBadRequest, "{}"), nil
						}
						if eng.Config.ProjectID == project && tc.first == visible && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+target {
							return consentJSON(http.StatusOK, `{"id":"`+target+`","name":"private-vm","state":"running"}`), nil
						}
						if eng.Config.ProjectID == project && r.Method == http.MethodGet && replacing {
							switch r.URL.Path {
							case "/api/v1/security-groups":
								if replaced.CompareAndSwap(false, true) {
									if err := os.WriteFile(path, wantState, 0600); err != nil {
										t.Errorf("replace receipt: %v", err)
									}
								}
								return consentJSON(http.StatusOK, "[]"), nil
							case "/api/v1/floating-ips", "/api/v1/interfaces":
								return consentJSON(http.StatusOK, "[]"), nil
							}
						}
						if eng.Config.ProjectID != project || r.URL.Query().Get("project_id") != project || r.Method != http.MethodGet || r.URL.Path != "/api/v1/vms" {
							t.Errorf("unexpected request with engine project %s: %s %s", eng.Config.ProjectID, r.Method, r.URL)
							return consentJSON(http.StatusBadRequest, "{}"), nil
						}
						if reads.Add(1) == 1 {
							return consentJSON(http.StatusOK, tc.first), nil
						}
						return consentJSON(tc.httpStatus, tc.confirmation), nil
					})
					eng.Auth, eng.Cloud = previewToken{}, provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "")
					return eng, nil
				}, "test")
				s.SetStateDir(dir)
				s.SetProjectPolicy(policy)
				call := projectServerTransport(t, s, transport, false)
				got := call("stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
				stored, err := stack.LoadJob(job.ID)
				if err != nil {
					t.Fatal(err)
				}
				out := parseObject(got.text)
				if vmReads := reads.Load(); vmReads != 2 || got.isErr == tc.wantGone || stored.Destroyed() != tc.wantGone || out["status"] != stored.Status || stored.Outputs["vm"] != target {
					t.Fatalf("VM lists %d, stored status %q, destroy result %s", vmReads, stored.Status, got.text)
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(wantState, after) || replaced.Load() != replacing {
					t.Fatalf("deployment record changed: %v", err)
				}
				for _, hidden := range []string{target, strings.ToUpper(target), unrelated, foreign, dir, "private-vm", "private-service-error"} {
					if strings.Contains(got.text, hidden) {
						t.Fatalf("exposed %q in result: %s", hidden, got.text)
					}
				}
				if tc.wantGone {
					if gone != "" && got.text != gone {
						t.Fatalf("absent and other-project results differed: %s", got.text)
					}
					gone = got.text
				} else {
					if stored.Status != "destroy_failed" || out["reason"] != "API_ERROR" || unverified != "" && got.text != unverified {
						t.Fatalf("unexpected unverified deletion result: %s", got.text)
					}
					unverified = got.text
				}
			})
		}
	}
}

func TestStackDestroyConfirmsVMDeleteNotFound(t *testing.T) {
	const target = "00000000-0000-4000-8000-00000000ffee"
	const card = `{"id":"` + target + `","name":"private-vm","state":"running"}`
	const visible = `{"items":[` + card + `],"total":1}`
	const absent = `{"items":[],"total":0}`
	var unverified string
	for _, transport := range []string{"stdio", "SSE"} {
		for _, tc := range []struct {
			name, after string
			code        int
			bound, gone bool
		}{
			{"still-visible", strings.Replace(visible, target, strings.ToUpper(target), 1), 200, true, false},
			{"list-denied", `{"message":"private-service-error"}`, 403, true, false},
			{"absent", absent, 200, true, true},
			{"unrestricted", absent, 200, false, true},
		} {
			t.Run(transport+"/"+tc.name, func(t *testing.T) {
				setupCLI(t)
				var projects []string
				defaultProject, wantReads := otherProject, int32(2)
				if tc.bound {
					projects = []string{allowedProject, otherProject}
					defaultProject = allowedProject
				}
				saveProfile(t, "default", defaultProject)
				job := stack.Plan(stack.Manifest{Name: "group", VM: &stack.VMSpec{Name: "web"}})
				job.ProjectID, job.Status = otherProject, "done"
				job.Outputs["vm"] = target
				job.Steps[0].Status, job.Steps[0].ResourceID = "done", target
				if err := job.Save(); err != nil {
					t.Fatal(err)
				}

				var reads, deletes atomic.Int32
				base := httpretry.DefaultBase
				httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if r.URL.Hostname() == "127.0.0.1" && r.URL.Path == "/iam/token" {
						return base.RoundTrip(r)
					}
					project := r.URL.Query().Get("project_id")
					switch {
					case r.URL.Host != "compute.api.cloud.ru" || (project != "" && project != otherProject):
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms" && project == otherProject:
						if reads.Add(1) == 1 {
							return consentJSON(http.StatusOK, visible), nil
						}
						if deletes.Load() != 1 {
							t.Error("VM list read again before DELETE")
						}
						return consentJSON(tc.code, tc.after), nil
					case r.Method == http.MethodDelete && r.URL.Path == "/api/v1/vms/"+target && project == otherProject:
						if reads.Load() != 1 {
							t.Error("DELETE outside its initial project lookup")
						}
						deletes.Add(1)
						return consentJSON(http.StatusNotFound, `{"message":"private-delete-reply"}`), nil
					case r.Method == http.MethodGet && deletes.Load() == 0:
						switch r.URL.Path {
						case "/api/v1/security-groups", "/api/v1/interfaces", "/api/v1/floating-ips":
							return consentJSON(http.StatusOK, absent), nil
						case "/api/v1/vms/" + target:
							return consentJSON(http.StatusOK, card), nil
						}
					}
					t.Errorf("unexpected request %s %s", r.Method, r.URL)
					return consentJSON(http.StatusBadRequest, "{}"), nil
				})
				t.Cleanup(func() { httpretry.DefaultBase = base })
				call := projectCallTransport(t, projects, transport, false)
				got := call("stack_destroy", map[string]any{"job_id": job.ID, "confirmed": true})
				stored, err := stack.LoadJob(job.ID)
				if err != nil {
					t.Fatal(err)
				}
				out := parseObject(got.text)
				if reads.Load() != wantReads || deletes.Load() != 1 || got.isErr == tc.gone || stored.Destroyed() != tc.gone || stored.Outputs["vm"] != target || out["status"] != stored.Status {
					t.Fatalf("lists %d, deletes %d, saved status %q, destroy result %s", reads.Load(), deletes.Load(), stored.Status, got.text)
				}
				deleted, _ := out["deleted"].([]any)
				failed, _ := out["failed"].([]any)
				if tc.gone {
					if !reflect.DeepEqual(deleted, []any{"vm (already gone)"}) || len(failed) != 0 || out["reason"] != nil {
						t.Fatalf("unexpected completed deletion: %s", got.text)
					}
				} else {
					const message = "vm: VM deletion could not be verified. Ask the operator to check the deployment and repeat stack_destroy."
					if stored.Status != "destroy_failed" || out["reason"] != "API_ERROR" || len(deleted) != 0 || !reflect.DeepEqual(failed, []any{message}) || (unverified != "" && unverified != got.text) {
						t.Fatalf("unexpected unverified deletion: %s", got.text)
					}
					unverified = got.text
				}
				for _, hidden := range []string{target, strings.ToUpper(target), allowedProject, otherProject, os.Getenv("HOME"), "private-vm", "private-service-error", "private-delete-reply"} {
					if strings.Contains(fmt.Sprint(out), hidden) {
						t.Fatalf("exposed %q: %s", hidden, got.text)
					}
				}
			})
		}
	}
}
