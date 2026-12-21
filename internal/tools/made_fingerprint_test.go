// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestTGCreate_NestedTargetUUIDCanonicalization(t *testing.T) {
	const (
		vm  = "00000000-0000-4000-8000-0000000000aB"
		nic = "00000000-0000-4000-8000-0000000000Cd"
		op  = "00000000-0000-4000-8000-0000000000ef"
	)
	for _, tc := range []struct {
		name, id, nextID, nextNIC string
		repeat                    bool
	}{
		{"unchanged", vm, vm, nic, true},
		{"target", vm, strings.ToLower(vm), nic, true},
		{"interface", vm, vm, strings.ToUpper(nic), true},
		{"opaque", "vm-Xy", "vm-xy", nic, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, reads atomic.Int32
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				w := httptest.NewRecorder()
				switch req.Method + " " + req.URL.Path {
				case "GET /v2/targetGroups":
					fmt.Fprint(w, `{"target_groups":[]}`)
				case "POST /v2/targetGroups":
					var body struct {
						Targets []map[string]string `json:"target_vm_specs"`
					}
					err := json.NewDecoder(req.Body).Decode(&body)
					if posts.Add(1) == 1 && (err != nil || len(body.Targets) != 1 || body.Targets[0]["id"] != tc.id || body.Targets[0]["interface_id"] != nic) {
						t.Errorf("changed request body: %+v, %v", body, err)
					}
					fmt.Fprintf(w, `{"id":%q,"done":false}`, op)
				case "GET /v2/operations/" + op:
					reads.Add(1)
					fmt.Fprintf(w, `{"id":%q,"done":false}`, op)
				default:
					t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
				return w.Result(), nil
			})
			r := raRegistry(t, api, ifaceCloud{}, nil)
			call := func(id, iface string) map[string]any {
				target := map[string]any{"id": id, "interface_id": iface}
				args := map[string]any{"name": "web", "targets": []any{target}, "confirmed": true}
				out, text, failed := callNamed(t, r, "tg_create", args)
				if failed || target["id"] != id || target["interface_id"] != iface {
					t.Fatalf("changed target or failed call: %+v, %s", target, text)
				}
				return out
			}
			if first := call(tc.id, nic); first["status"] != "creating" || first["operation_id"] != op {
				t.Fatalf("initial create: %v", first)
			}
			out := call(tc.nextID, tc.nextNIC)
			rep, _ := out["repeat_of"].(map[string]any)
			if tc.repeat {
				if posts.Load() != 1 || reads.Load() != 1 || out["status"] != "waiting" || rep["operation_id"] != op {
					t.Fatalf("posts=%d reads=%d repeat=%v", posts.Load(), reads.Load(), out)
				}
				root, _ := r.stateDir()
				canon := fmt.Sprintf(`{"name":"web","targets":[{"id":%q,"interface_id":%q}]}`, strings.ToLower(vm), strings.ToLower(nic))
				sum := sha256.Sum256([]byte("tg_create\x00" + canon + "\x00web\x00\x00"))
				data, err := os.ReadFile(filepath.Join(MadeDir(root), fmt.Sprintf("%x.json", sum[:12])))
				var receipt map[string]any
				if err != nil || json.Unmarshal(data, &receipt) != nil || receipt["args_version"] != float64(1) ||
					receipt["args_fingerprint"] != fmt.Sprintf("%x", sum) || bytes.Contains(data, []byte(vm)) || bytes.Contains(data, []byte(nic)) {
					t.Fatalf("missing or invalid argument fingerprint: %v", err)
				}
			} else if posts.Load() != 2 || reads.Load() != 0 || rep != nil {
				t.Fatalf("opaque targets conflated: posts=%d reads=%d result=%v", posts.Load(), reads.Load(), out)
			}
		})
	}
}

func TestCanonicalArgs_StructuredValues(t *testing.T) {
	r := New(nil)
	id := strings.ToUpper(raCluster)
	first := map[string]any{"id": id, "password": "omitted", "name": id}
	last := map[string]any{"interface_id": id}
	makePrint := func(a, b any) string {
		return string(r.canonArgs("pg_user_create", map[string]any{"password": "omitted", "options": map[string]any{"items": []any{a, b}}}))
	}
	got := makePrint(first, last)
	want := fmt.Sprintf(`{"options":{"items":[{"id":%q,"name":%q},{"interface_id":%q}]}}`, raCluster, id, raCluster)
	if got != want || got == makePrint(last, first) || first["password"] != "omitted" || first["id"] != id {
		t.Fatalf("structured arguments: got %s want %s", got, want)
	}
}

// Reproduce the original file format independently of the current writer.
// It stored only a filename digest, computed over unmodified UUID spelling.
func writeOldCreateReceipt(t *testing.T, r *Registry, tool, name, target, project, account, key string, args map[string]any) string {
	t.Helper()
	canon, err := json.Marshal(args)
	if err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256([]byte(tool + "\x00" + string(canon) + "\x00" + name + "\x00" + target + "\x00"))
	root, _ := r.stateDir()
	dir := MadeDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(dir, fmt.Sprintf("%x.json", sum[:12]))
	b, err := json.Marshal(map[string]any{
		"tool": tool, "name": name, "target": target, "project_id": project,
		"key": state.NewMaker(account, key), "key_fingerprint": intent.KeyFingerprint(key),
		"id": raClusterMissing, "next": "k8s_operation", "next_args": map[string]any{"operation_id": raTG, "wait_seconds": opWaitMaxSeconds}, "started_at": clock.Now(),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, b, 0o600); err != nil {
		t.Fatal(err)
	}
	return file
}

func TestMadeRepeat_LegacyClusterReceiptScope(t *testing.T) {
	const (
		subnet = "00000000-0000-4000-8000-0000000000ab"
		mixed  = "00000000-0000-4000-8000-0000000000aB"
		upper  = "00000000-0000-4000-8000-0000000000AB"
	)
	for _, tc := range []struct {
		name, oldSubnet, requestedSubnet, project, account, key, cluster, status string
	}{
		{"upper", upper, subnet, raProject, "", "k", "web", "waiting"},
		{"lower", subnet, upper, raProject, "", "k", "web", "waiting"},
		{"mixed", mixed, subnet, raProject, "", "k", "web", "confirmation_required"},
		{"other project", mixed, subnet, raVPCOther, "", "k", "web", "creating"},
		{"other key", mixed, subnet, raProject, "", "z", "web", "creating"},
		{"other account", mixed, subnet, raProject, raClusterSA, "k", "web", "creating"},
		{"other name", mixed, subnet, raProject, "", "k", "db", "creating"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reads atomic.Int32
			base := &raAPI{}
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet || req.URL.Path != "/v3/operations/"+raTG {
					return base.RoundTrip(req)
				}
				reads.Add(1)
				w := httptest.NewRecorder()
				fmt.Fprintf(w, `{"id":%q,"done":false}`, raTG)
				return w.Result(), nil
			})
			cloud := raCloud{subnets: []*provision.Subnet{{ID: tc.requestedSubnet, Name: "vip", AvailabilityZoneID: raAZ1}}}
			r := raRegistry(t, api, cloud, func(c *config.Config) {
				if tc.account != "" {
					c.ServiceAccountID = "x" // staticToken subject
				}
			})
			args := map[string]any{"name": tc.cluster, "subnet_id": tc.oldSubnet, "cluster_sa_id": raClusterSA, "zone": "ru.AZ-1"}
			file := writeOldCreateReceipt(t, r, "k8s_create", tc.cluster, "", tc.project, tc.account, tc.key, args)
			before, err := os.ReadFile(file)
			if err != nil {
				t.Fatal(err)
			}
			args["name"], args["subnet_id"], args["confirmed"] = "web", tc.requestedSubnet, true
			m, text, failed := callNamed(t, r, "k8s_create", args)
			rep, _ := m["repeat_of"].(map[string]any)
			var posts, gets int
			switch tc.status {
			case "creating":
				posts = 1
			case "waiting":
				gets = 1
			}
			if m["status"] != tc.status || failed != (tc.status == "confirmation_required") || (rep != nil) != (posts == 0) || base.postCount() != posts || int(reads.Load()) != gets {
				t.Fatalf("posts=%d reads=%d want %s, got %s", base.postCount(), reads.Load(), tc.status, text)
			}
			if rep != nil && rep["id"] != raClusterMissing {
				t.Fatalf("wrong receipt reference: %s", text)
			}
			if after, err := os.ReadFile(file); err != nil || !bytes.Equal(before, after) {
				t.Fatalf("previous receipt changed: %v", err)
			}
		})
	}
}

func TestMadeRepeat_LegacyNodePoolParent(t *testing.T) {
	api := &raAPI{flavors: fmt.Sprintf(`[{"flavorId":"fl-1","name":%q,"cpu":2,"ram":4}]`, raVPCOther)}
	cloud := raCloud{subnets: []*provision.Subnet{{ID: raTG, Name: "nodes", AvailabilityZoneID: raAZ1}}}
	r := raRegistry(t, api, cloud, nil)
	args := map[string]any{"name": "workers", "cluster_id": raCluster, "nodes_subnet_id": raTG, "zone": raAZ1, "flavor": raVPCOther, "security_group_id": raClusterSA}
	old := maps.Clone(args)
	old["nodes_subnet_id"] = strings.ToUpper(raTG)
	writeOldCreateReceipt(t, r, "k8s_add_nodepool", "workers", "cluster_id="+raCluster, "", "", "k", old)
	args["cluster_id"], args["confirmed"] = strings.ToUpper(raCluster), true
	out, text, failed := callNamed(t, r, "k8s_add_nodepool", args)
	if !failed || out["status"] != "confirmation_required" || out["repeat_of"] == nil || api.postCount() != 0 {
		t.Fatalf("expected old receipt to require review: posts=%d result=%s", api.postCount(), text)
	}
	args["cluster_id"] = raClusterNoZone
	out, text, failed = callNamed(t, r, "k8s_add_nodepool", args)
	if failed || out["status"] != "creating" || out["repeat_of"] != nil || api.postCount() != 1 {
		t.Fatalf("other parent blocked: posts=%d result=%s", api.postCount(), text)
	}
}
