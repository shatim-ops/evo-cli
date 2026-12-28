// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"os"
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

// Compare the fully constructed HTTP request at the transport boundary.
// The Python contract job checks declarations against OpenAPI separately.
func TestAdapterHTTPInventory(t *testing.T) {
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
				exerciseWireContract(t, a, op, args, wire)
			})
		}
	}
	if total != 23 || len(inputs) != 0 || len(adapters) != 0 {
		t.Fatalf("%d requests, %d unused cases, %d unused adapters", total, len(inputs), len(adapters))
	}
}

func exerciseWireContract(t *testing.T, a *adapter, op Operation, args map[string]any, wire adapterContract) {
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
	if err != nil || wrote != (op.Mutation != nil) || sent != 1 || guarded != (route.Guard != "") {
		t.Fatalf("invoke: sent %d, wrote %t, guard %t, error %v", sent, wrote, guarded, err)
	}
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
