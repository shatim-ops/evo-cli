// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

type adapterContract struct {
	Code, Method, Path string
	Query, Body, Reads []string
	Constants          map[string]string
}

// Handwritten separately from the packs, inventory and mock server. Body
// contains only kinds. Required pins the output name to its wire selector.
type adapterSnapshot struct {
	Status    int
	Confirmed *bool
	Body      map[string]any
	Required  map[string]string
	kinds     map[string]string
}

func readSnapshots(t *testing.T, group string) map[string][]adapterSnapshot {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "adapter_snapshots", group+".json"))
	if err != nil {
		t.Fatal(err)
	}
	var snapshots map[string][]adapterSnapshot
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if err := d.Decode(&snapshots); err != nil {
		t.Fatal(err)
	}
	if len(snapshots) == 0 || d.Decode(new(any)) != io.EOF {
		t.Fatal("empty or malformed snapshot file")
	}
	for name, cases := range snapshots {
		for i := range cases {
			snap := &cases[i]
			if snap.Confirmed == nil || *snap.Confirmed {
				t.Fatalf("%s %d: expected an explicitly unconfirmed snapshot", name, snap.Status)
			}
			if snap.Body == nil {
				continue
			}
			// Each leaf of the fixture is itself a kind, e.g. "uuid".
			paths, values, err := httpretry.AnswerShape(encode(t, snap.Body))
			if err != nil || len(paths) != len(values) {
				t.Fatalf("%s %d: expected only kind names", name, snap.Status)
			}
			snap.kinds = make(map[string]string, len(paths))
			for path, kinds := range values {
				if len(kinds) != 1 {
					t.Fatalf("%s %d: expected one example per path", name, snap.Status)
				}
				snap.kinds[path] = kinds[0]
			}
		}
	}
	return snapshots
}

// Compare the fully constructed HTTP request at the transport boundary.
// The Python contract job checks declarations against OpenAPI separately.
func TestAdapterHTTPInventory(t *testing.T) {
	t.Setenv(httpretry.EnvRecordAnswers, "")
	var inventory struct {
		Services []struct {
			Name     string
			Base     string `json:"base_url"`
			Requests []adapterContract
		}
	}
	raw, err := os.ReadFile("../../scripts/api-contract.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &inventory); err != nil {
		t.Fatal(err)
	}
	adapters, err := loadAdapters()
	if err != nil {
		t.Fatal(err)
	}
	inputs := gatewayworld.EmbeddedArgs()
	total := 0
	for _, svc := range inventory.Services {
		if svc.Base == "" {
			continue
		}
		a := adapters[svc.Name]
		if a == nil || svc.Base != a.mod.Endpoint {
			t.Fatalf("unexpected service or origin for %s", svc.Name)
		}
		delete(adapters, svc.Name)
		var snapshots map[string][]adapterSnapshot
		if svc.Name == "wf" || svc.Name == "repo" {
			snapshots = readSnapshots(t, svc.Name)
		}
		for _, wire := range svc.Requests {
			upstream, ok := strings.CutPrefix(wire.Code, "internal/gateway/packs/"+svc.Name+"/adapter.json:")
			op := a.ops[upstream]
			args := inputs[op.Name]
			if !ok || args == nil {
				t.Fatalf("missing or duplicate operation %s", wire.Code)
			}
			delete(inputs, op.Name)
			total++
			t.Run(op.Name, func(t *testing.T) {
				exerciseWireContract(t, a, op, maps.Clone(args), wire, nil)
				if snapshots == nil {
					return
				}
				cases := snapshots[upstream]
				delete(snapshots, upstream)
				want := slices.Clone(a.routes[upstream].Response.Success)
				// Neither create accepts 202. Exercise the refusal separately.
				if op.Mutation != nil && op.Mutation.Kind == "create" {
					want = append(want, http.StatusAccepted)
				}
				var seen []int
				for _, snap := range cases {
					seen = append(seen, snap.Status)
					t.Run(fmt.Sprint(snap.Status), func(t *testing.T) {
						exerciseWireContract(t, a, op, maps.Clone(args), wire, &snap)
					})
				}
				slices.Sort(want)
				slices.Sort(seen)
				if !slices.Equal(seen, want) {
					t.Fatalf("snapshot statuses %v, want %v", seen, want)
				}
			})
		}
		if len(snapshots) != 0 {
			t.Fatalf("unused snapshots: %v", slices.Sorted(maps.Keys(snapshots)))
		}
	}
	if total != 23 || len(inputs) != 0 || len(adapters) != 0 {
		t.Fatalf("%d requests, %d unused cases, %d unused adapters", total, len(inputs), len(adapters))
	}
}

func exerciseWireContract(t *testing.T, a *adapter, op Operation, args map[string]any, wire adapterContract, snap *adapterSnapshot) {
	t.Helper()
	const projectID = "00000000-0000-4000-8000-000000000098"
	args["project_id"] = projectID
	for _, arg := range op.Args {
		if _, ok := args[arg.Name]; ok {
			continue
		}
		switch {
		case len(arg.Enum) > 0:
			args[arg.Name] = arg.Enum[0]
		case arg.Format == "uuid":
			args[arg.Name] = object
		default:
			args[arg.Name] = "test-" + arg.Name
		}
	}
	route := a.routes[op.UpstreamName]
	wire.checkProjectReads(t, route.Response)
	var record string
	if snap != nil {
		if snap.Status != http.StatusAccepted {
			if err := snap.check(op, route.Response, wire.Reads); err != nil {
				t.Fatal(err)
			}
		}
		record = filepath.Join(t.TempDir(), "answers.jsonl")
		t.Setenv(httpretry.EnvRecordAnswers, record)
	}
	key := [16]byte{1}
	if p := route.Request.Page; p != nil && p.Mode == "cursor" {
		var page adapterPage
		if err := page.init(a.mod, op, *p, args, key); err != nil {
			t.Fatal(err)
		}
		// Ask for the next page to exercise all query parameters.
		cursor, err := page.next(map[string]any{strings.TrimPrefix(p.Next, "/"): "more"}, 1)
		if err != nil || cursor == "" {
			t.Fatal("missing continuation", err)
		}
		args["page_token"] = cursor
	}
	target := a.mod.Endpoint + wire.Path
	for k, v := range args {
		if s, ok := v.(string); ok {
			target = strings.ReplaceAll(target, "{"+k+"}", s)
		}
	}
	sent, guarded := 0, false
	a.client.Transport = transportFunc(func(r *http.Request) (*http.Response, error) {
		if route.Guard != "" && !guarded {
			if r.Method != http.MethodGet || r.Body != nil && r.Body != http.NoBody {
				t.Fatal("invalid guard")
			}
			guarded = true
		} else {
			sent++
			path, _, _ := strings.Cut(r.URL.String(), "?")
			if r.Method != wire.Method || path != target {
				t.Fatalf("%s %s, want %s %s", r.Method, path, wire.Method, target)
			}
			wire.checkFields(t, r, args)
			if snap != nil {
				w := httptest.NewRecorder()
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(snap.Status)
				if snap.Body != nil {
					body := sampleAnswer(t, "", snap.Body, args)
					if err := json.NewEncoder(w).Encode(body); err != nil {
						t.Fatal(err)
					}
				}
				return w.Result(), nil
			}
		}
		resp, ok := gatewayworld.EmbeddedResponse(r, projectID)
		if !ok {
			t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		}
		return resp, nil
	})
	var begin func() error
	if op.Mutation != nil {
		begin = func() error { return nil }
	}
	ctx := httpretry.CountWrites(t.Context(), nil)
	_, wrote, err := a.invoke(ctx, op, args, adapterBearer, key, begin)
	var wantErr error
	if snap != nil && snap.Status == http.StatusAccepted {
		wantErr = errProvider
	}
	if err != wantErr || wrote != (op.Mutation != nil) || sent != 1 || guarded != (route.Guard != "") {
		t.Fatalf("invoke: sent %d, wrote %t, guard %t, error %v", sent, wrote, guarded, err)
	}
	if snap != nil {
		snap.checkRecord(t, record, guarded)
	}
}

// Check the recorded status and leaf kinds even for an unrecognized 202.
// The optional guard contributes one earlier line in the same file.
func (s adapterSnapshot) checkRecord(t *testing.T, path string, guarded bool) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	lines := bytes.Split(bytes.TrimSpace(raw), []byte("\n"))
	if guarded {
		lines = lines[1:]
	}
	var rec struct {
		Status int
		Form   string
		Paths  map[string]string
	}
	if len(lines) != 1 || json.Unmarshal(lines[0], &rec) != nil || rec.Status != s.Status {
		t.Fatal("expected one record with the snapshot status")
	}
	form := "json"
	if s.Body == nil {
		form = "empty"
	}
	if rec.Form != form || !maps.Equal(rec.Paths, s.kinds) {
		t.Fatal("recorded shape differs from snapshot")
	}
}

func (s adapterSnapshot) reads() []string {
	var paths []string
	for p := range s.kinds {
		paths = append(paths, strings.ReplaceAll(p, ".[]", "[]"))
	}
	slices.Sort(paths)
	return paths
}

func (s adapterSnapshot) check(op Operation, response adapterResponse, reads []string) error {
	schema := op.UserOutputSchema()
	if op.Profile == listProfile {
		schema = *schema.Properties["items"].ObjectItems
	}
	required := map[string]string{}
	for _, name := range schema.Required {
		required[name] = response.Fields[name]
	}
	if !maps.Equal(required, s.Required) {
		return fmt.Errorf("required selectors %v, snapshot %v", required, s.Required)
	}
	paths := s.reads()
	if !slices.Equal(paths, slices.Sorted(slices.Values(reads))) {
		return fmt.Errorf("inventory reads %v, snapshot %v", reads, paths)
	}
	return nil
}

// Supply synthetic values only in memory. The response structure comes
// entirely from the snapshot, including the non-empty item of each list.
func sampleAnswer(t *testing.T, key string, shape any, args map[string]any) any {
	t.Helper()
	switch v := shape.(type) {
	case map[string]any:
		out := map[string]any{}
		for k, child := range v {
			out[k] = sampleAnswer(t, k, child, args)
		}
		return out
	case []any:
		if len(v) != 1 {
			t.Fatal("expected one sample item")
		}
		return []any{sampleAnswer(t, key, v[0], args)}
	case string:
		switch v {
		case "uuid":
			if key == "project_id" {
				return args[key]
			}
			if key == "application_id" && args["app_id"] != nil {
				return args["app_id"]
			}
			if args["pipeline_id"] != nil {
				return args["pipeline_id"]
			}
			if args["id"] != nil {
				return args["id"]
			}
			return object
		case "number":
			return 1
		case "name":
			switch key {
			case "uri", "repo_path":
				return args["project_id"].(string) + "/sample"
			case "type":
				return "git"
			case "status":
				return "running"
			}
			return "sample"
		}
	}
	t.Fatalf("unexpected snapshot kind for %s", key)
	return nil
}

// Project proofs are read from the wire even when the fields are not
// returned to the caller. List selectors are relative to each item.
func (w adapterContract) checkProjectReads(t *testing.T, response adapterResponse) {
	t.Helper()
	dotted := func(path string) string {
		return strings.ReplaceAll(strings.TrimPrefix(path, "/"), "/", ".")
	}
	prefix := ""
	if response.Items != "" {
		prefix = dotted(response.Items) + "[]."
	}
	p := response.Project
	for _, path := range []string{p.Path, p.PrefixPath, p.Link, p.EmbeddedID} {
		if path == "" {
			continue
		}
		if field := prefix + dotted(path); !slices.Contains(w.Reads, field) {
			t.Errorf("missing project proof %q in reads", field)
		}
	}
}

func (w adapterContract) checkFields(t *testing.T, r *http.Request, args map[string]any) {
	t.Helper()
	values := r.URL.Query()
	if len(values) != len(w.Query) {
		t.Fatalf("query %v, want %v", values, w.Query)
	}
	for _, item := range w.Query {
		k, v, constant := strings.Cut(item, "=")
		if len(values[k]) != 1 || constant && values.Get(k) != v {
			t.Errorf("query %q mismatch: %v", item, values)
		}
	}
	if len(w.Body) == 0 {
		if r.Body != nil && r.Body != http.NoBody {
			t.Error("unexpected body")
		}
		return
	}
	if r.Body == nil {
		t.Fatal("missing body")
	}
	raw, err := io.ReadAll(r.Body)
	if err != nil {
		t.Fatal(err)
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatal(err)
	}
	if got := slices.Sorted(maps.Keys(body)); !slices.Equal(got, slices.Sorted(slices.Values(w.Body))) {
		t.Fatalf("body fields %v, want %v", got, w.Body)
	}
	for _, k := range w.Body {
		want := args[k]
		if fixed, ok := w.Constants[k]; ok {
			want = fixed
		}
		if want == nil || string(encode(t, body[k])) != string(encode(t, want)) {
			t.Errorf("wrong source for field %s", k)
		}
	}
}

// Change both the adapter and the inventory as a regeneration would.
// The unchanged snapshot must still reject the new binding.
func TestAdapterSnapshotDrift(t *testing.T) {
	adapters, err := loadAdapters()
	if err != nil {
		t.Fatal(err)
	}
	for group, upstream := range map[string]string{"wf": "pipeline.list", "repo": "git.list"} {
		a := adapters[group]
		op := a.ops[upstream]
		snap := readSnapshots(t, group)[upstream][0]
		resp := a.routes[upstream].Response
		resp.Fields = maps.Clone(resp.Fields)
		prefix := strings.TrimPrefix(resp.Items, "/") + "[]."
		reads := snap.reads()
		index := slices.Index(reads, prefix+"name")
		if index < 0 {
			t.Fatal("missing name in control snapshot")
		}
		if err := snap.check(op, resp, reads); err != nil {
			t.Fatal(err)
		}
		resp.Fields["name"] = "/title"
		reads[index] = prefix + "title"
		if snap.check(op, resp, reads) == nil {
			t.Fatal("regenerated rename passed")
		}
		delete(resp.Fields, "name")
		item := *op.Item
		item.Fields = slices.DeleteFunc(slices.Clone(item.Fields), func(f Field) bool { return f.Name == "name" })
		op.Item = &item
		if snap.check(op, resp, slices.Delete(reads, index, index+1)) == nil {
			t.Fatal("regenerated deletion passed")
		}
	}
}

func TestAdapterRecordAnswers(t *testing.T) {
	for _, status := range []int{200, 202, 429, 503} {
		t.Run(fmt.Sprint(status), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "answers.jsonl")
			t.Setenv(httpretry.EnvRecordAnswers, path)
			requests := 0
			a := fixtureAdapter(t, "wf", func(req *http.Request) (int, string) {
				requests++
				if !req.Close || req.URL.Query().Get("search") != "private-query" {
					t.Fatal("unexpected request")
				}
				return status, `{"applications":[{"id":"` + object + `","project_id":"` + project + `","name":"private-name","branch":"private-branch","port":8765,"labels":{"PrivateKey":"private-label"}}],"total":1}`
			})
			base := a.client.Transport
			a.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
				resp, err := base.RoundTrip(req)
				resp.Header.Set("Set-Cookie", "private-cookie")
				return resp, err
			})
			args := map[string]any{"project_id": project, "search": "private-query"}
			_, _, err := a.invoke(t.Context(), a.ops["app.list"], args, adapterBearer, [16]byte{1}, nil)
			if requests != 1 || (status == 200) != (err == nil) {
				t.Fatalf("requests %d, error %v", requests, err)
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			for _, marker := range []string{adapterBearer, project, object, "Authorization", "Bearer", "X-Request-Id", "Content-Type", "Set-Cookie", "private-", "PrivateKey", "8765"} {
				if bytes.Contains(raw, []byte(marker)) {
					t.Fatal("value or header leaked")
				}
			}
			want := map[string]any{
				"request": "GET https://pipeline.cloud.ru/public-api/v1/project/{id}/application/list",
				"status":  status, "form": "json", "paths": map[string]string{
					"applications.[].id": "uuid", "applications.[].project_id": "uuid", "applications.[].name": "name",
					"applications.[].branch": "name", "applications.[].port": "number", "applications.[].*.*": "name", "total": "number",
				},
			}
			if !bytes.Equal(raw, append(encode(t, want), '\n')) {
				t.Fatal("expected exactly one JSONL shape")
			}
			info, err := os.Stat(path)
			if err != nil || runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
				t.Fatal("expected private file")
			}
		})
	}
}

func TestAdapterRecorderNonRegularFile(t *testing.T) {
	dir := t.TempDir()
	path, link := filepath.Join(dir, "answers"), filepath.Join(dir, "link")
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, link); err != nil {
		if runtime.GOOS != "windows" {
			t.Fatal(err)
		}
		// Without symlink privileges, exercise refusal of a directory.
		t.Log("symlink creation unavailable, testing directory instead")
		link = dir
	}
	t.Setenv(httpretry.EnvRecordAnswers, link)
	requests := 0
	a := fixtureAdapter(t, "repo", func(*http.Request) (int, string) {
		requests++
		return http.StatusOK, `{"id":"` + object + `","name":"sample","type":"git","uri":"` + project + `/sample"}`
	})
	ctx := httpretry.CountWrites(t.Context(), nil)
	args := map[string]any{"project_id": project, "name": "sample"}
	_, wrote, err := a.invoke(ctx, a.ops["git.create"], args, adapterBearer, [16]byte{1}, func() error { return nil })
	if err != nil || !wrote || requests != 1 {
		t.Fatalf("recording failure changed the POST: wrote %t, requests %d, error %v", wrote, requests, err)
	}
	if info, err := os.Stat(path); err != nil || info.Size() != 0 {
		t.Fatal("recorder wrote through a link")
	}
}
