// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/shatim-ops/evo-cli/internal/vmstage"
)

const (
	stateEast    = "00000000-0000-4000-8000-000000000001"
	stateWest    = "00000000-0000-4000-8000-0000000000ab"
	stateOther   = "00000000-0000-4000-8000-000000000003"
	stateUnknown = "00000000-0000-4000-8000-000000000004"
)

type stateBackend struct {
	provisionCloud
	reads, probes, connections []string
	keys, imageReads           int
	stage                      map[string]string
	addresses                  []*provision.FloatingIP
	addressProjects            []string
}

func (b *stateBackend) ListFloatingIPs(_ context.Context, project string) ([]*provision.FloatingIP, error) {
	b.addressProjects = append(b.addressProjects, project)
	return b.addresses, nil
}

func (b *stateBackend) GetImage(ctx context.Context, id string) (*provision.ImageDetail, error) {
	b.imageReads++
	return b.provisionCloud.GetImage(ctx, id)
}

func (b *stateBackend) GetVM(_ context.Context, id string) (*provision.VM, error) {
	b.reads = append(b.reads, id)
	return &provision.VM{ID: id, Name: "cloud-" + id, Status: "active"}, nil
}

func (b *stateBackend) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	iface := provision.VMInterface{
		ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
	}
	if len(b.addresses) == 0 {
		iface.FloatingIP = &provision.IfaceFloatingIP{IPAddress: "192.0.2.10", State: "in_use"}
	} else {
		for _, a := range b.addresses {
			if a != nil && a.BoundTo(id) {
				iface.FloatingIPID = a.ID
				iface.FloatingIP = &provision.IfaceFloatingIP{ID: a.ID, Name: a.Name, IPAddress: a.IPAddress, State: a.EffectiveState()}
				break
			}
		}
	}
	return &provision.VMDetail{
		ID: id, Name: "cloud-" + id, State: "active",
		Interfaces: []provision.VMInterface{iface},
	}, nil
}

func (b *stateBackend) Connect(_ context.Context, host string, _ int, _ string, _ []byte, _ string) error {
	b.connections = append(b.connections, host)
	return nil
}
func (*stateBackend) Close() error                                 { return nil }
func (*stateBackend) Exec(context.Context, string) (string, error) { return "", nil }
func (*stateBackend) ExecStream(_ context.Context, _ string, w, _ io.Writer) error {
	_, err := io.WriteString(w, "container log")
	return err
}
func (*stateBackend) Upload(context.Context, []deploy.FileEntry) error { return nil }
func (*stateBackend) HostKeyFingerprint() string                       { return "fixture" }
func (b *stateBackend) Start(_ context.Context, name, input, _ string) (bool, error) {
	b.stage[name] = input
	return true, nil
}
func (b *stateBackend) Read(_ context.Context, name string) (vmstage.Stage, error) {
	return vmstage.Stage{State: "done", Input: b.stage[name]}, nil
}

type stateWorld struct {
	t         *testing.T
	dir, file string
	server    *Server
	backends  map[string]*stateBackend
}

func deploymentWorld(t *testing.T, bound bool) *stateWorld {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root) // The HTTP server serves this project directory.
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	t.Setenv(config.EnvConfigDir, filepath.Join(root, "config-canary"))
	w := &stateWorld{t: t, dir: root, file: filepath.Join(root, "compose-canary.yml"), backends: map[string]*stateBackend{}}
	if err := os.WriteFile(w.file, []byte("services:\n  web:\n    image: nginx\n"), 0600); err != nil {
		t.Fatal(err)
	}
	policy := projectscope.New([]string{stateEast, stateWest, stateUnknown})
	for _, project := range []string{stateEast, stateWest, stateOther, ""} {
		w.backends[project] = &stateBackend{stage: map[string]string{}}
	}
	w.server = New(func(over map[string]any) (*engine.Engine, error) {
		project, _ := over["ProjectID"].(string)
		if project == "" {
			project = stateEast
		}
		if project == stateUnknown {
			return nil, fmt.Errorf("unavailable test configuration")
		}
		if bound && !policy.Allows(project) {
			return nil, tools.ErrProjectNotAllowed
		}
		b := w.backends[project]
		return &engine.Engine{Config: config.Config{ProjectID: project, ComposeFile: w.file, KeyID: "fixture-key", Secret: "fixture-secret"},
			StateDir: root, Cloud: b, Auth: breakToken{}, Deployer: b, Stages: b,
			SSHKeyLoader: func() ([]byte, string, error) { b.keys++; return []byte("fixture"), "fixture", nil },
			SSHDial:      func(_ context.Context, addr string) error { b.probes = append(b.probes, addr); return nil },
		}, nil
	}, "test")
	w.server.SetStateDir(root)
	if bound {
		w.server.SetProjectPolicy(policy)
	}
	return w
}

func localVM(id, project string) state.DeploymentRecord {
	return state.DeploymentRecord{ID: id, VMID: id, ProjectID: project, VMIP: "192.0.2.10", SSHUser: "user", SSHHostKeyFingerprint: "SHA256:known", Status: "running"}
}

func (w *stateWorld) save(rows ...state.DeploymentRecord) {
	w.t.Helper()
	err := state.Write(state.DefaultPath(w.dir), &state.File{Version: 1, Deployments: rows})
	if err != nil {
		w.t.Fatal(err)
	}
}

func (w *stateWorld) call(transport, name string, args map[string]any) (text string, failed bool, stages []string) {
	w.t.Helper()
	return w.callWithPreview(transport, name, args, false)
}
func (w *stateWorld) callWithPreview(transport, name string, args map[string]any, approve bool) (text string, failed bool, stages []string) {
	w.t.Helper()
	if args == nil {
		args = map[string]any{}
	}
	argBytes, err := json.Marshal(args)
	if err != nil {
		w.t.Fatal(err)
	}
	body := fmt.Sprintf(`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":%q,"arguments":%s,"_meta":{"progressToken":"update"}}}`, name, argBytes)
	msgs := projectStream(w.t, w.server, transport, body, approve)
	if len(msgs) == 0 || string(msgs[len(msgs)-1].ID) != "9" {
		w.t.Fatalf("%s without a final reply: %v", name, msgs)
	}
	var last float64
	for _, msg := range msgs[:len(msgs)-1] {
		if msg.Method != "notifications/progress" || string(msg.Params.ProgressToken) != `"update"` || msg.Params.Progress <= last || msg.Params.Message == "" {
			w.t.Fatalf("invalid stage: %+v", msg)
		}
		stages = append(stages, msg.Params.Message)
		last = msg.Params.Progress
	}
	var answer struct {
		IsError bool
		Content []struct{ Text string }
	}
	if err := json.Unmarshal(msgs[len(msgs)-1].Result, &answer); err != nil || len(answer.Content) != 1 {
		w.t.Fatalf("invalid answer: %+v", msgs)
	}
	return answer.Content[0].Text, answer.IsError, stages
}

func TestProjectDeploymentReads(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		t.Run(transport, func(t *testing.T) {
			w := deploymentWorld(t, true)
			east, west := localVM("vm-east", stateEast), localVM("vm-west", stateWest)
			east.Source = state.SourceProvision
			west.ComposePath = w.file
			foreign, legacy := localVM("vm-foreign", stateOther), localVM("vm-legacy", "")
			for _, name := range []string{"list", "status", "status refresh", "logs"} {
				tool, args := name, map[string]any{}
				if strings.HasPrefix(name, "status") {
					tool = "status"
					args["refresh"] = name == "status refresh"
				}
				w.save(east, west)
				clean, failed, _ := w.call(transport, tool, args)
				if failed {
					t.Fatal(clean)
				}
				w.save(localVM("unknown-vm", stateUnknown), foreign, legacy, east, west)
				got, failed, _ := w.call(transport, tool, args)
				if failed || got != clean || strings.Contains(got, "compose_path") || strings.Contains(got, "canary") {
					t.Fatalf("%s with neighbors: %s vs %s", name, got, clean)
				}
				switch tool {
				case "list":
					if !strings.Contains(got, east.ID) || !strings.Contains(got, west.ID) {
						t.Fatal(got)
					}
				case "status":
					var v struct {
						VMID    string   `json:"vm_id"`
						Others  []string `json:"other_active_vm_ids"`
						Checked bool     `json:"cloud_checked"`
					}
					if err := json.Unmarshal([]byte(got), &v); err != nil || v.VMID != west.ID || !slices.Equal(v.Others, []string{east.ID}) || v.Checked != (name == "status refresh") {
						t.Fatal(got)
					}
				case "logs":
					if !strings.Contains(got, "container log") {
						t.Fatal(got)
					}
				}
			}
			westCalls := w.backends[stateWest]
			if !slices.Equal(westCalls.reads, []string{west.ID, west.ID, west.ID, west.ID}) || len(westCalls.connections) != 2 || westCalls.keys != 2 {
				t.Fatalf("calls in selected project: reads %v ssh %v keys %d", westCalls.reads, westCalls.connections, westCalls.keys)
			}
			eastCalls := w.backends[stateEast]
			if len(eastCalls.reads)+len(eastCalls.connections)+eastCalls.keys != 0 {
				t.Fatal("used the default project for another project's VM")
			}
		})
	}
}

func TestProjectDeploymentUnavailable(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		t.Run(transport, func(t *testing.T) {
			w := deploymentWorld(t, true)
			for _, id := range []string{stateOther, "", stateUnknown} {
				rec := localVM("hidden-vm", id)
				rec.ComposePath = `C:\hidden-directory\compose.yml`
				w.save(rec)
				path := state.DefaultPath(w.dir)
				before, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				for _, confirmed := range []bool{false, true} {
					text, failed, stages := w.call(transport, "deploy", map[string]any{"confirmed": confirmed, "image_id": "00000000-0000-4000-8000-000000000007"})
					if !failed || !strings.Contains(text, "NOT_FOUND") || strings.Contains(text, "hidden-") || len(stages) != 0 {
						t.Fatalf("unexpected deploy response: %s %v", text, stages)
					}
				}
				for _, tool := range []string{"list", "status", "logs"} {
					text, failed, stages := w.call(transport, tool, nil)
					if strings.Contains(text, "hidden-") || len(stages) != 0 || failed != (tool == "logs") {
						t.Fatalf("%s exposed hidden deployment: %s", tool, text)
					}
				}
				after, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(before, after) {
					t.Fatalf("state changed: %v", err)
				}
				for _, b := range w.backends {
					if len(b.reads)+len(b.probes)+len(b.connections)+b.vmCreates+b.fipCreates+b.keys+b.imageReads != 0 {
						t.Fatal("unavailable deployment performed external work")
					}
				}
			}
		})
	}
}

func TestProjectDeploymentUpdate(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		for _, project := range []string{stateEast, stateWest} {
			t.Run(transport+"/"+project, func(t *testing.T) {
				w := deploymentWorld(t, true)
				rec, foreign, legacy := localVM("vm-selected", project), localVM("vm-foreign", stateOther), localVM("vm-legacy", "")
				foreign.ComposePath = `C:\another-deployment\compose.yml`
				w.save(rec, foreign, legacy)
				args := map[string]any{"project_id": project}
				if transport == "stdio" {
					args["compose_file"] = w.file
				}
				preview, _, _ := w.call(transport, "deploy", args)
				if !strings.Contains(preview, "confirmation_required") || !strings.Contains(preview, rec.ID) || !strings.Contains(preview, "does not record") || strings.Contains(preview, "canary") {
					t.Fatalf("preview: %s", preview)
				}
				var pv map[string]any
				if err := json.Unmarshal([]byte(preview), &pv); err != nil || pv["preview_token"] == "" {
					t.Fatalf("preview missing preview_token: %s", preview)
				}
				args["confirmed"] = true
				args["preview_token"] = pv["preview_token"]
				text, failed, stages := w.call(transport, "deploy", args)
				if failed || !strings.Contains(text, "updated") || strings.Contains(text, "canary") || strings.Contains(text, "compose_path") {
					t.Fatalf("update: %s", text)
				}
				progress := strings.Join(stages, "\n")
				if len(stages) < 2 || !strings.Contains(progress, "does not record") || strings.Contains(progress, "canary") {
					t.Fatalf("update stages: %v", stages)
				}
				f, err := state.Read(state.DefaultPath(w.dir))
				if err != nil || len(f.Deployments) != 3 || f.Deployments[0].ComposePath != w.file || f.Deployments[0].DeployedHash == "" || !reflect.DeepEqual(f.Deployments[1:], []state.DeploymentRecord{foreign, legacy}) {
					t.Fatalf("state after update: %+v, %v", f, err)
				}
				if calls := w.backends[project]; len(calls.reads) == 0 || len(calls.probes) == 0 || len(calls.connections) == 0 {
					t.Fatal("missing external work in selected project")
				}
			})
		}
	}
}

func TestProjectComposeDiagnostics(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		for _, bound := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/bound-%t", transport, bound), func(t *testing.T) {
				w := deploymentWorld(t, bound)
				rec := localVM("existing", stateEast)
				rec.ComposePath = filepath.Join(w.dir, "recorded-canary.yml")
				w.save(rec)
				for _, tool := range []string{"list", "status", "deploy"} {
					text, failed, _ := w.call(transport, tool, map[string]any{})
					if failed != (tool == "deploy") || strings.Contains(text, "recorded-canary") == bound || strings.Contains(text, "compose-canary") && bound {
						t.Fatalf("%s: %s", tool, text)
					}
					if bound && tool == "deploy" && !strings.Contains(text, "different Compose file") {
						t.Fatal(text)
					}
				}
				if transport == "SSE" {
					text, failed, _ := w.call(transport, "deploy", map[string]any{"compose_file": filepath.Join(t.TempDir(), "outside-canary.yml")})
					if !failed || !strings.Contains(text, "working directory") || strings.Contains(text, "outside-canary") == bound {
						t.Fatalf("HTTP path restriction: %s", text)
					}
				}
				w.save()
				if err := os.Remove(w.file); err != nil {
					t.Fatal(err)
				}
				for _, confirmed := range []bool{false, true} {
					text, failed, _ := w.call(transport, "deploy", map[string]any{"confirmed": confirmed})
					if !failed || !strings.Contains(text, "COMPOSE_NOT_FOUND") || strings.Contains(text, "compose-canary") == bound {
						t.Fatal(text)
					}
				}
			})
		}
	}
}

func TestProjectDeploymentAddressReceipt(t *testing.T) {
	for _, transport := range []string{"stdio", "SSE"} {
		t.Run(transport, func(t *testing.T) {
			w := deploymentWorld(t, true)
			rec := localVM("existing", stateWest)
			rec.VMIP = ""
			mark := state.LostFloatingIP{VMID: rec.VMID, Name: "pending-address", ID: "found-address", ProjectID: strings.ToUpper(stateWest)}
			other := mark
			other.ProjectID = stateOther
			path := state.DefaultPath(w.dir)
			if err := state.Write(path, &state.File{Version: 1, Deployments: []state.DeploymentRecord{rec}, LostFloatingIPs: []state.LostFloatingIP{other, mark}}); err != nil {
				t.Fatal(err)
			}
			args := map[string]any{"project_id": stateWest}
			beforePreview, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			text, _, _ := w.call(transport, "deploy", args)
			afterPreview, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(beforePreview, afterPreview) {
				t.Fatalf("unconfirmed deploy preview mutated state.json:\nbefore: %s\nafter:  %s", beforePreview, afterPreview)
			}
			sf, err := state.Read(path)
			if !strings.Contains(text, mark.Name) || err != nil || !reflect.DeepEqual(sf.LostFloatingIPs, []state.LostFloatingIP{other, mark}) {
				t.Fatalf("receipt after question: %s, %+v, %v", text, sf, err)
			}
			b := w.backends[stateWest]
			if !slices.Equal(b.addressProjects, []string{stateWest}) {
				t.Fatalf("address reads after preview = %v, want [%s]", b.addressProjects, stateWest)
			}
			var pv map[string]any
			if err := json.Unmarshal([]byte(text), &pv); err != nil || pv["preview_token"] == "" {
				t.Fatalf("address preview missing preview_token: %s", text)
			}
			b.addresses = []*provision.FloatingIP{{ID: mark.ID, Name: mark.Name, VM: json.RawMessage(`{"id":"existing"}`), State: "in_use", IPAddress: "192.0.2.12"}}
			args["confirmed"] = true
			args["preview_token"] = pv["preview_token"]
			// The address appeared after preview (auto/ask -> existing): the old
			// token must return a refreshed preview with a new token and 0 writes.
			driftText, driftFailed, _ := w.call(transport, "deploy", args)
			if !driftFailed {
				t.Fatalf("confirm with stale auto/ask token after address appeared unexpectedly succeeded: %s", driftText)
			}
			var pv2 map[string]any
			if err := json.Unmarshal([]byte(driftText), &pv2); err != nil || pv2["status"] != "confirmation_required" || pv2["preview_token"] == "" || pv2["preview_token"] == pv["preview_token"] {
				t.Fatalf("refreshed preview after address appeared = %s, want confirmation_required with fresh preview_token", driftText)
			}
			if afterDrift, rerr := os.ReadFile(path); rerr != nil || !bytes.Equal(beforePreview, afterDrift) {
				t.Fatalf("stale confirm mutated state.json: err=%v", rerr)
			}
			if b.fipCreates != 0 || len(b.connections) != 0 {
				t.Fatalf("stale confirm performed writes/connections: fipCreates=%d conns=%v", b.fipCreates, b.connections)
			}
			if !slices.Equal(b.addressProjects, []string{stateWest, stateWest, stateWest}) {
				t.Fatalf("address reads after stale confirm refusal = %v, want 3x %s", b.addressProjects, stateWest)
			}
			args["preview_token"] = pv2["preview_token"]
			text, failed, _ := w.call(transport, "deploy", args)
			sf, err = state.Read(path)
			if failed || err != nil || !strings.Contains(text, "updated") || sf.Deployments[0].FloatingIPID != mark.ID || !reflect.DeepEqual(sf.LostFloatingIPs, []state.LostFloatingIP{other}) || b.fipCreates != 0 || !slices.Equal(b.addressProjects, []string{stateWest, stateWest, stateWest, stateWest, stateWest}) {
				t.Fatalf("receipt after update: %s, %+v, %v, projects %v", text, sf, err, b.addressProjects)
			}
		})
	}
}

func TestProjectProvisionRecoversAddress(t *testing.T) {
	const zone = "00000000-0000-4000-8000-000000000002"
	const imageID = "00000000-0000-4000-8000-0000000000a1"
	const vmID = "00000000-0000-4000-8000-0000000000e1"
	const addressID = "00000000-0000-4000-8000-0000000000d1"
	for _, transport := range []string{"stdio", "SSE"} {
		for _, stage := range []string{"boot", "live"} {
			t.Run(transport+"/"+stage, func(t *testing.T) {
				t.Setenv(config.EnvConfigDir, t.TempDir())
				w := &stateWorld{t: t, dir: t.TempDir()}
				defaultCloud, cloud := new(stateBackend), new(stateBackend)
				w.server = New(func(over map[string]any) (*engine.Engine, error) {
					project, _ := over["ProjectID"].(string)
					b := defaultCloud
					switch project {
					case "", stateEast:
						project = stateEast
					case stateWest:
						b = cloud
					default:
						return nil, tools.ErrProjectNotAllowed
					}
					return &engine.Engine{Config: config.Config{ProjectID: project, Region: zone, ImageID: imageID, KeyID: "test", Secret: "test"},
						StateDir: w.dir, Cloud: b, Auth: breakToken{}, Printer: output.NewWithWriter(io.Discard, output.ModeText, false),
						Timings: engine.Timings{VMPollInterval: time.Millisecond, FIPPollInterval: time.Millisecond}}, nil
				}, "test")
				w.server.SetStateDir(w.dir)
				w.server.SetProjectPolicy(projectscope.New([]string{stateEast, stateWest}))
				mark := state.LostFloatingIP{Name: "saved-address", VMName: "web", ProjectID: " " + strings.ToUpper(stateWest) + " ", ID: addressID}
				rec := state.DeploymentRecord{ID: vmID, VMID: vmID, VMName: mark.VMName, Status: "creating", Source: state.SourceProvision, ProjectID: mark.ProjectID, Region: zone}
				if stage == "live" {
					mark.VMID = vmID
				}
				var rows []state.DeploymentRecord
				var neighbors []state.LostFloatingIP
				for _, project := range []string{stateEast, stateOther, ""} {
					other := mark
					other.ProjectID = project
					neighbors = append(neighbors, other)
					row := rec
					row.ID, row.VMID, row.ProjectID = "neighbor-"+project, "neighbor-"+project, project
					rows = append(rows, row)
				}
				initial := slices.Clone(rows)
				if stage == "live" {
					initial = append(initial, rec)
				}
				path := state.DefaultPath(w.dir)
				if err := state.Write(path, &state.File{Deployments: initial, LostFloatingIPs: append(slices.Clone(neighbors), mark)}); err != nil {
					t.Fatal(err)
				}
				args := map[string]any{"project_id": strings.ToUpper(stateWest), "name": mark.VMName, "image_metadata": map[string]any{"public_key": provisionOwnerKey}}
				text, _, _ := w.call(transport, "provision", args)
				if stage == "boot" {
					mark.Answered = true
					sf, err := state.Read(path)
					if !strings.Contains(text, mark.Name) || err != nil || !reflect.DeepEqual(sf.LostFloatingIPs, append(slices.Clone(neighbors), mark)) {
						t.Fatalf("address question: %s, %+v, %v", text, sf, err)
					}
				} else if !strings.Contains(text, "adopts") || !strings.Contains(text, vmID) {
					t.Fatalf("missing recorded VM in preview: %s", text)
				}
				if cloud.vmCreates != 0 || cloud.fipCreates != 0 {
					t.Fatal("preview created a resource")
				}
				address := &provision.FloatingIP{ID: addressID, Name: mark.Name, State: "available", IPAddress: "203.0.113.21"}
				if stage == "live" {
					address.State = "in_use"
					address.VM = json.RawMessage(`{"id":"` + vmID + `"}`)
				}
				cloud.addresses = []*provision.FloatingIP{address}
				args["confirmed"] = true
				text, failed, _ := w.callWithPreview(transport, "provision", args, stage == "boot")
				sf, err := state.Read(path)
				if failed || err != nil || !strings.Contains(text, address.IPAddress) || !reflect.DeepEqual(sf.LostFloatingIPs, neighbors) ||
					len(sf.Deployments) != len(rows)+1 || !reflect.DeepEqual(sf.Deployments[:len(rows)], rows) || sf.Deployments[len(rows)].FloatingIPID != addressID {
					t.Fatalf("address recovery: %s, %+v, %v", text, sf, err)
				}
				wantCreates := 0
				if stage == "boot" {
					wantCreates = 1
				} else if sf.Deployments[len(rows)].ProjectID != rec.ProjectID {
					t.Fatal("adoption changed the stored project of the VM access receipt")
				}
				if cloud.fipCreates != 0 || cloud.vmCreates != wantCreates || defaultCloud.imageReads+len(defaultCloud.reads)+len(defaultCloud.addressProjects)+defaultCloud.vmCreates+defaultCloud.fipCreates != 0 {
					t.Fatal("unexpected cloud operations during recovery")
				}
				for _, id := range cloud.reads {
					if id != vmID {
						t.Fatalf("queried unrelated VM %q", id)
					}
				}
				if len(cloud.addressProjects) == 0 || slices.ContainsFunc(cloud.addressProjects, func(project string) bool { return project != stateWest }) {
					t.Fatalf("address lookup outside the selected project: %v", cloud.addressProjects)
				}
			})
		}
	}
}
