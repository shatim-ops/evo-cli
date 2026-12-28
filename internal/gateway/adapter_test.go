// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

const adapterBearer = "test-adapter-bearer"

func fixtureAdapter(t *testing.T, name string, handle func(*http.Request) (int, string)) *adapter {
	t.Helper()
	all, err := loadAdapters()
	if err != nil || all[name] == nil {
		t.Fatalf("load %s: %v", name, err)
	}
	a := all[name]
	a.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
		if req.Header.Get("Authorization") != "Bearer "+adapterBearer || !projectscope.IsNonZeroUUID(req.Header.Get(httpretry.RequestIDHeader)) || req.GetBody != nil || !req.Close || req.URL.Scheme != "https" {
			t.Fatal("missing bearer, request ID or non-replayable HTTPS policy")
		}
		status, body := handle(req)
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})
	return a
}

func TestAdapterRunOwner(t *testing.T) {
	for _, tc := range []struct {
		nested, extra string
		valid         bool
	}{
		{"", "", true},
		{fmt.Sprintf(`,"project_id":%q`, projectscope.NilUUID), "", true},
		{fmt.Sprintf(`,"project_id":%q`, project), "", true},
		{fmt.Sprintf(`,"project_id":%q`, object), "", false},
		{`,"project_id":null`, "", false},
		{"", fmt.Sprintf(`,"project_id":%q`, object), false},
		{"", fmt.Sprintf(`,"pipeline_id":%q`, project), false},
	} {
		n := 0
		a := fixtureAdapter(t, "wf", func(req *http.Request) (int, string) {
			n++
			if req.Method != "GET" {
				t.Fatal(req.Method)
			}
			if n == 1 {
				if !strings.HasSuffix(req.URL.Path, "/pipeline/"+object) {
					t.Fatal("missing parent GET")
				}
				return 200, fmt.Sprintf(`{"project_id":%q,"id":%q,"name":"ci","type":"build"}`, project, object)
			}
			if !strings.HasSuffix(req.URL.Path, "/run/list") || req.URL.Query().Get("pipeline_id") != object {
				t.Fatal(req.URL)
			}
			return 200, fmt.Sprintf(`{"total":1,"runs":[{"id":%q,"pipeline":{"id":%q%s},"status":"done"%s}]}`, project, object, tc.nested, tc.extra)
		})
		out, sent, err := a.invoke(t.Context(), a.mod.operation("wf_run_list"), map[string]any{"project_id": project, "pipeline_id": object}, adapterBearer, [16]byte{1}, nil)
		if sent || n != 2 || (err == nil) != tc.valid || (out != nil) != tc.valid {
			t.Fatalf("%+v: %v, %d, %v", tc, err, n, out)
		}
	}
}

func TestAdapterProjectPrefix(t *testing.T) {
	const owner = "aaaaaaaa-0000-4000-8000-000000000001"
	const path = owner + "/demo"
	for _, tc := range []struct {
		label string
		value any
		extra doc
		want  error
	}{
		{"prefix only", path, nil, nil},
		{"case folded UUID", strings.ToUpper(owner) + "/demo", nil, nil},
		{"consistent owners", path, doc{"project_id": owner, "projectId": owner}, nil},
		{"foreign", project + "/demo", nil, errIdentity},
		{"foreign with matching project", project + "/demo", doc{"project_id": owner}, errIdentity},
		{"zero UUID", projectscope.NilUUID + "/demo", nil, errIdentity},
		{"missing separator", owner, nil, errIdentity},
		{"empty suffix", owner + "/", nil, errIdentity},
		{"nested", owner + "/a/b", nil, errIdentity},
		{"dot", owner + "/.", nil, errIdentity},
		{"parent", owner + "/..", nil, errIdentity},
		{"blank", owner + "/ ", nil, errIdentity},
		{"control", owner + "/a\nb", nil, errIdentity},
		{"invisible", owner + "/a\u200bb", nil, errIdentity},
		{"missing", nil, nil, errIdentity},
		{"missing with matching project", nil, doc{"project_id": owner}, errIdentity},
		{"wrong type", 1, nil, errIdentity},
		{"conflicting project_id", path, doc{"project_id": project}, errIdentity},
		{"conflicting projectId", path, doc{"projectId": project}, errIdentity},
	} {
		for _, name := range []string{"repo_git_list", "repo_git_get", "repo_git_create"} {
			t.Run(name+"/"+tc.label, func(t *testing.T) {
				row := doc{"id": object, "type": "git", "name": "demo"}
				maps.Copy(row, tc.extra)
				body := row
				code := http.StatusOK
				a := fixtureAdapter(t, "repo", func(*http.Request) (int, string) {
					return code, string(encode(t, body))
				})
				op := a.mod.operation(name)
				args := doc{"project_id": owner}
				var begin func() error
				if op.Profile == getProfile {
					args["id"] = object
					row["size"], row["branches_count"], row["commits_count"] = 0, 0, 0
					if tc.value != nil {
						row["clone"] = doc{"repo_path": tc.value}
					}
				} else if tc.value != nil {
					row["uri"] = tc.value
				}
				switch op.Profile {
				case listProfile:
					// A bad second row must invalidate the entire page.
					first := doc{"id": project, "type": "git", "name": "first", "uri": owner + "/first"}
					body = doc{"total": 2, "repositories": []doc{first, row}}
				case mutationProfile:
					args["name"] = "demo"
					code = http.StatusCreated
					begin = func() error { return nil }
				}
				ctx := httpretry.CountWrites(t.Context(), nil)
				out, sent, err := a.invoke(ctx, op, args, adapterBearer, [16]byte{1}, begin)
				if err != tc.want || sent != (begin != nil) || (out == nil) != (tc.want != nil) {
					t.Fatalf("sent=%v, output=%v, error=%v, want %v", sent, out, err, tc.want)
				}
				if err != nil {
					return
				}
				item := out["module_answer"].(doc)
				if op.Profile == listProfile {
					item = item["items"].([]any)[1].(doc)
				}
				if item["id"] != object || item["name"] != "demo" || item["project_id"] != nil || item["uri"] != nil || item["clone"] != nil {
					t.Fatalf("unexpected projection: %v", item)
				}
			})
		}
	}
}

func TestAdapterPrefixDeleteGuard(t *testing.T) {
	// A matching ID must not permit deletion after a foreign guard read.
	a := fixtureAdapter(t, "repo", func(req *http.Request) (int, string) {
		if req.Method != http.MethodGet {
			t.Fatal("sent a write after an unverified read")
		}
		return 200, string(encode(t, doc{
			"id": object, "type": "git", "name": "demo", "clone": doc{"repo_path": object + "/demo"},
			"size": 0, "branches_count": 0, "commits_count": 0,
		}))
	})
	args := doc{"project_id": project, "id": object}
	begin := func() error { t.Fatal("opened a receipt for a foreign object"); return nil }
	ctx := httpretry.CountWrites(t.Context(), nil)
	if out, sent, err := a.invoke(ctx, a.mod.operation("repo_git_delete"), args, adapterBearer, [16]byte{}, begin); out != nil || sent || err != errIdentity {
		t.Fatalf("output=%v, sent=%t, error=%v", out, sent, err)
	}
}

func TestAdapterWriteGuard(t *testing.T) {
	n := 0
	begin := func() error { n++; return nil }
	opened := 0
	ctx := httpretry.CountWrites(t.Context(), func() (bool, error) { opened++; return true, nil })
	status := "building"
	app := func(branch string) string {
		return fmt.Sprintf(`{"id":%q,"project_id":%q,"branch":%q,"name":"test","status":%q}`, object, project, branch, status)
	}
	writes := 0
	a := fixtureAdapter(t, "wf", func(r *http.Request) (int, string) {
		if r.Method == http.MethodGet {
			return 200, app("original")
		}
		writes++
		if r.Method != http.MethodPatch || n != 1 || opened != 1 {
			t.Fatal("unguarded PATCH")
		}
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != `{"branch":"release"}` {
			t.Fatalf("unexpected body %s", raw)
		}
		return 200, app("release")
	})
	op := a.mod.operation("wf_app_update")
	args := map[string]any{"project_id": project, "id": object, "branch": "release"}
	if _, sent, err := a.invoke(ctx, op, args, adapterBearer, [16]byte{}, begin); err == nil || sent || n != 0 || writes != 0 {
		t.Fatal("write during active operation")
	}
	status = "ready"
	out, sent, err := a.invoke(ctx, op, args, adapterBearer, [16]byte{}, begin)
	if err != nil || !sent || writes != 1 || out["module_answer"].(map[string]any)["branch"] != "release" {
		t.Fatalf("unexpected result %v %v", out, err)
	}
	if _, sent, err := a.invoke(ctx, op, args, adapterBearer, [16]byte{}, begin); err == nil || sent || writes != 1 {
		t.Fatal("replayed PATCH")
	}
}

func TestAdapterContinuation(t *testing.T) {
	args := map[string]any{"project_id": project, "search": "demo", "limit": 1}
	key := [16]byte{1}
	calls := 0
	get := func(args map[string]any, k [16]byte) (map[string]any, error) {
		a := fixtureAdapter(t, "repo", func(r *http.Request) (int, string) {
			q := r.URL.Query()
			if q.Get("limit") != "1" || q.Get("type") != "git" || q.Get("offset") != fmt.Sprint(calls) || q.Get("search") != "demo" {
				t.Fatalf("query %v", q)
			}
			calls++
			return 200, fmt.Sprintf(`{"total":2,"repositories":[{"id":%q,"uri":%q,"type":"git","name":"demo","default_branch":""}]}`, object, project+"/demo")
		})
		out, _, err := a.invoke(t.Context(), a.mod.operation("repo_git_list"), args, adapterBearer, k, nil)
		if err != nil {
			return nil, err
		}
		return out["module_answer"].(map[string]any), nil
	}
	first, err := get(args, key)
	if err != nil {
		t.Fatal(err)
	}
	token, ok := first["next_page_token"].(string)
	if !ok || !pageToken.MatchString(token) {
		t.Fatal("invalid continuation")
	}
	args["page_token"] = token
	for name, val := range map[string]any{"project_id": object, "limit": 2, "search": "other", "page_token": token + "a"} {
		bad := maps.Clone(args)
		bad[name] = val
		if _, err := get(bad, key); err == nil {
			t.Fatalf("unbound %s", name)
		}
	}
	if _, err := get(args, [16]byte{2}); err == nil || calls != 1 {
		t.Fatal("changed key")
	}
	last, err := get(args, key)
	if err != nil || calls != 2 || last["next_page_token"] != nil {
		t.Fatal(err, calls)
	}
}

func TestAdapterMetadata(t *testing.T) {
	all, err := loadAdapters()
	if err != nil || len(all) != 3 {
		t.Fatal(err)
	}
	for group, count := range map[string]int{"wf": 13, "repo": 4, "cnapp": 6} {
		a := all[group]
		if a == nil || len(a.mod.Tools) != count {
			t.Fatalf("%s count", group)
		}
		for _, op := range a.mod.Tools {
			if op.Profile == getProfile && op.ID.Format != "uuid" {
				t.Errorf("%s accepts an untyped ID", op.Name)
			}
			if err := a.mod.checkEntrySize(op); err != nil {
				t.Error(err)
			}
		}
	}
	a := all["wf"]
	op := a.mod.operation("wf_app_create")
	name, arg := a.preflight(op)
	if name != "repo_git_get" || arg != "repository_id" {
		t.Fatal(name, arg)
	}
	b, _ := json.Marshal(op)
	if strings.Contains(string(b), "repository_url") {
		t.Fatal("URL accepted")
	}
	if _, _, err := a.invoke(context.Background(), op, map[string]any{"project_id": project, "branch": "release"}, adapterBearer, [16]byte{}, nil); err == nil {
		t.Fatal("missing repository")
	}
}

func TestAdapterStopFreshGuard(t *testing.T) {
	for _, state := range []string{"done", "failed", "canceled"} {
		t.Run(state, func(t *testing.T) {
			reads := 0
			a := fixtureAdapter(t, "wf", func(r *http.Request) (int, string) {
				if r.Method != http.MethodGet {
					t.Fatal("terminal run received a write")
				}
				reads++
				return 200, fmt.Sprintf(`{"id":%q,"status":%q,"pipeline_id":%q,"pipeline":{"id":%q,"project_id":%q}}`, object, state, project, project, project)
			})
			op := a.mod.operation("wf_run_stop")
			proof := map[string]any{"status": state}
			if state == "canceled" {
				if a.already(op, proof) != "already_stopped" || a.checkState(op, proof) != nil {
					t.Fatal("missing idempotent answer")
				}
			} else if a.already(op, proof) != "" || a.checkState(op, proof) == nil {
				t.Fatal("terminal state did not refuse before consent")
			}
			args := map[string]any{"id": object, "project_id": project}
			begin := func() error { t.Fatal("opened a receipt for a terminal run"); return nil }
			ctx := httpretry.CountWrites(t.Context(), nil)
			if _, sent, err := a.invoke(ctx, op, args, adapterBearer, [16]byte{}, begin); err == nil || sent || reads != 1 {
				t.Fatalf("stale approval: reads %d, sent %v, error %v", reads, sent, err)
			}
		})
	}
}

func TestAdapterHostileReply(t *testing.T) {
	for _, doc := range []string{
		`{"id":"first","id":"second"}`, `{"object":{"a":1,"\u0061":2}}`, `{"x":"test-adapter-\u0062earer"}`,
		`{"x":{"test-adapter-bearer":true}}`, `{"ignored":"test-adapter-bearer"}`, `{}{}`, `[]`, `null`,
		`{"x":` + strings.Repeat("[", maxDepth+1) + "0" + strings.Repeat("]", maxDepth+1) + "}",
	} {
		if _, err := adapterDocument([]byte(doc), adapterBearer); err == nil {
			t.Fatal("accepted ambiguous or reflected data")
		}
	}
	for _, tc := range []struct {
		code int
		body string
		want error
	}{
		{403, `{"id":"hidden"}`, errAbsent},
		{404, `{"message":"hidden"}`, errAbsent},
		{307, `{}`, errProvider},
		{200, strings.Repeat(" ", maxReplyBytes+1), errProvider},
	} {
		n := 0
		a := fixtureAdapter(t, "cnapp", func(r *http.Request) (int, string) {
			n++
			return tc.code, tc.body
		})
		out, sent, err := a.invoke(t.Context(), a.mod.operation("cnapp_resource_get"), map[string]any{"project_id": project, "id": object}, adapterBearer, [16]byte{}, nil)
		if n != 1 || out != nil || sent || err != tc.want {
			t.Fatalf("%d: calls %d, error %v", tc.code, n, err)
		}
	}
}

func TestAdapterCursorBound(t *testing.T) {
	adapters, err := loadAdapters()
	if err != nil {
		t.Fatal(err)
	}
	a := adapters["cnapp"]
	args := map[string]any{"project_id": project, "limit": 7}
	key := [16]byte{1}
	bind := func(name string) (adapterPage, error) {
		op := a.mod.operation(name)
		var page adapterPage
		err := page.init(a.mod, op, *a.routes[op.UpstreamName].Request.Page, args, key)
		return page, err
	}
	p, err := bind("cnapp_finding_list")
	if err != nil {
		t.Fatal(err)
	}
	cursor := strings.Repeat("q", 367)
	token, err := p.next(map[string]any{"nextPageToken": cursor}, 1)
	if err != nil || len(token) != 512 {
		t.Fatalf("boundary: %d, %v", len(token), err)
	}
	if _, err := p.next(map[string]any{"nextPageToken": cursor + "x"}, 1); err == nil {
		t.Fatal("oversize cursor")
	}
	args["page_token"] = token
	if _, err := bind("cnapp_resource_list"); err == nil {
		t.Fatal("cursor crossed operation")
	}
	resume, err := bind("cnapp_finding_list")
	if err != nil || resume.cursor != cursor {
		t.Fatal("continuation was not recovered")
	}
	if _, err := resume.next(map[string]any{"nextPageToken": cursor}, 1); err == nil {
		t.Fatal("repeated cursor")
	}
}

func TestAdapterTransportPolicy(t *testing.T) {
	t.Setenv("HTTPS_PROXY", "https://proxy.invalid")
	c := adapterHTTP()
	tr := c.Transport.(*http.Transport)
	if tr.Proxy != nil || tr.DialContext == nil || tr.DialTLSContext != nil ||
		tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify || tr.TLSClientConfig.MinVersion < tls.VersionTLS12 ||
		tr.ForceAttemptHTTP2 || tr.Protocols == nil || !tr.Protocols.HTTP1() || tr.Protocols.HTTP2() ||
		!slices.Equal(tr.TLSClientConfig.NextProtos, []string{"http/1.1"}) || !tr.DisableKeepAlives || !tr.DisableCompression ||
		tr.MaxResponseHeaderBytes != 32<<10 || c.Timeout <= 0 || c.Timeout > 9*time.Second || tr.TLSHandshakeTimeout <= 0 || tr.TLSHandshakeTimeout > 5*time.Second {
		t.Fatal("unsafe outbound transport")
	}
	loop := netip.MustParseAddr("127.0.0.1")
	// A synthetic global-unicast address used only for classification.
	public := netip.MustParsePrefix("2000::/3").Addr().Next()
	if !allPublic([]netip.Addr{public}) || allPublic(nil) || allPublic([]netip.Addr{public, loop}) || allPublic([]netip.Addr{loop, public}) {
		t.Fatal("incorrect DNS answer policy")
	}
	for _, address := range []string{"127.0.0.1:443", "[::1]:443", "[::ffff:127.0.0.1]:443", "127.0.0.1:80"} {
		if conn, err := tr.DialContext(t.Context(), "tcp", address); conn != nil || err != errNetwork {
			if conn != nil {
				conn.Close()
			}
			t.Fatal("unsafe address reached the socket dialer")
		}
	}
}

func TestAdapterRedirectAndSendBoundary(t *testing.T) {
	all, err := loadAdapters()
	if err != nil {
		t.Fatal(err)
	}
	a := all["repo"]
	op := a.mod.operation("repo_git_create")
	call := adapterCall{adapter: a, route: a.routes[op.UpstreamName], token: adapterBearer, args: map[string]any{"project_id": project, "name": "demo"}}
	ids := map[string]bool{}
	for _, code := range []int{301, 302, 303, 307, 308, 429, 503} {
		opened, requests := 0, 0
		begin := func() error { opened++; return nil }
		ctx := httpretry.CountWrites(t.Context(), nil)
		a.client.Transport = transportFunc(func(req *http.Request) (*http.Response, error) {
			requests++
			id := req.Header.Get("X-Request-Id")
			if requests != 1 || opened != 1 || req.Method != "POST" || req.Header.Get("Authorization") != "Bearer "+adapterBearer || req.GetBody != nil ||
				!projectscope.IsNonZeroUUID(id) || ids[id] || len(req.Header.Values("X-Request-Id")) != 1 || !req.Close {
				t.Fatal("unexpected replay or missing strict request headers")
			}
			ids[id] = true
			return &http.Response{StatusCode: code, Header: http.Header{"Location": {"https://redirect.invalid"}}, Body: http.NoBody}, nil
		})
		req, err := call.newRequest(ctx)
		if err != nil {
			t.Fatal(err)
		}
		for _, tamper := range []func(*http.Request, *Operation){
			func(r *http.Request, _ *Operation) { r.Method = "GET" },
			func(r *http.Request, _ *Operation) { r.Host = "redirect.invalid" },
			func(r *http.Request, _ *Operation) { r.URL.Host = "redirect.invalid"; r.Host = r.URL.Host },
			func(_ *http.Request, op *Operation) { op.Name = "unknown" },
			func(_ *http.Request, op *Operation) { op.Profile = getProfile },
		} {
			changed, other := req.Clone(ctx), op
			tamper(changed, &other)
			if _, sent, err := a.roundTrip(ctx, changed, other, begin); err == nil || sent || opened != 0 || requests != 0 {
				t.Fatal("tampered request passed the write boundary")
			}
		}
		if _, sent, err := a.roundTrip(ctx, req, op, nil); err == nil || sent || requests != 0 {
			t.Fatal("write without receipt")
		}
		resp, sent, err := a.roundTrip(ctx, req, op, begin)
		if err != nil || !sent || requests != 1 || resp.StatusCode != code {
			t.Fatalf("unexpected result for HTTP %d: %v", code, err)
		}
		resp.Body.Close()
	}
}

func TestAdapterRecoveryListRequiresUniqueUsableRead(t *testing.T) {
	plans, err := adapterPlans()
	if err != nil {
		t.Fatal(err)
	}
	a := plans["wf"]
	run, list := a.ops["pipeline.run"], a.ops["run.list"]
	if got, err := a.recoveryList(run); err != nil || got != list.Name {
		t.Fatalf("recovery read %q: %v", got, err)
	}
	other := list
	other.Name = "other_list"
	blocked := list
	blocked.Args = append(slices.Clone(list.Args), Argument{Name: "result_id", Required: true})
	for label, candidates := range map[string][]Operation{
		"different parent": {a.ops["app.deployments"]},
		"missing argument": {blocked},
		"ambiguous":        {list, other},
	} {
		a.mod.Tools = candidates
		if got, err := a.recoveryList(run); err != errBinding || got != "" {
			t.Errorf("%s: recovery read %q, error %v", label, got, err)
		}
	}
}

func TestAdapterInvalidBindings(t *testing.T) {
	manifest, err := packFiles.ReadFile("packs/wf/manifest.json")
	if err != nil {
		t.Fatal(err)
	}
	spec, err := packFiles.ReadFile("packs/wf/adapter.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range [][2]string{
		{`"method": "GET"`, `"method": "POST"`},
		{`"method": "PATCH"`, `"method": "GET"`},
		{`"guard": "run.get"`, `"guard": "run.stop"`},
		{`"guard_arg": "pipeline_id"`, `"guard_arg": "app_id"`},
		{`"embedded_id": "/pipeline_id"`, `"embedded_id": "/other_id"`},
		{`"zero_for_guarded_parent": true`, `"zero_for_guarded_parent": true, "lookup": "pipeline.get"`},
		{`"preflight": {`, `"no_external_refs": true, "preflight": {`},
		{`"attempt_header": "X-Request-Id"`, `"attempt_header": "Authorization"`},
		{`"name": "/name"`, `"name": "/access_token"`},
		{`"timeout_ms": 9000`, `"timeout_ms": 30000`},
		{`"path": "/project/{project_id}/application/list"`, `"path": "/project/{project_id}/../admin"`},
	} {
		bad := strings.Replace(string(spec), change[0], change[1], 1)
		if bad == string(spec) {
			t.Errorf("mutation did not apply: %s", change[0])
			continue
		}
		if _, err := compileAdapter("wf", manifest, []byte(bad)); err == nil {
			t.Errorf("accepted %s", change[1])
		}
	}
}

func TestAdapterInvalidPrefixBindings(t *testing.T) {
	const prefix = `"prefix_path": "/uri"`
	for _, tc := range []struct {
		group, from string
		bad         []string
	}{
		{"repo", ",\n          " + prefix, []string{""}},                             // Missing both selectors.
		{"repo", `"kind": "object"` + "\n", []string{`"kind": "object", ` + prefix}}, // Empty response.
		{"repo", prefix, []string{
			`"prefix_path": "uri"`,
			`"prefix_path": "/"`,
			`"prefix_path": "/clone//repo_path"`,
			`"prefix_path": "/uri/"`,
			`"prefix_path": "", "path": "/project_id"`,
			prefix + `, "path": "/project_id"`,
			prefix + `, "zero_for_guarded_parent": true`,
			prefix + `, "zero_for_guarded_parent": false`,
			prefix + `, "lookup": "git.get"`,
			prefix + `, "link": "/id"`,
			prefix + `, "embedded_id": "/id"`,
		}},
		{"wf", `"kind": "parent"`, []string{`"kind": "parent", ` + prefix}},
	} {
		manifest, err := packFiles.ReadFile("packs/" + tc.group + "/manifest.json")
		if err != nil {
			t.Fatal(err)
		}
		spec, err := packFiles.ReadFile("packs/" + tc.group + "/adapter.json")
		if err != nil {
			t.Fatal(err)
		}
		for _, bad := range tc.bad {
			modified := change(t, spec, tc.from, bad)
			if _, err := compileAdapter(tc.group, manifest, modified); !errors.Is(err, errBinding) {
				t.Errorf("%s: %v, want invalid binding", bad, err)
			}
		}
	}
}

func TestAdapterNestedRunGuard(t *testing.T) {
	all, err := loadAdapters()
	if err != nil {
		t.Fatal(err)
	}
	a := all["wf"]
	op := a.mod.operation("wf_app_update")
	for _, tc := range []struct {
		app, run string
		accepted bool
	}{
		{"ready", "done", true}, {"ready", "failed", true}, {"ready", "canceled", true}, {"ready", "internal_error", true},
		{"ready", "running", false}, {"ready", "pending", false}, {"ready", "unknown", false},
		{"for_create", "done", false}, {"deploying", "done", false}, {"building", "done", false}, {"running", "done", false}, {"", "done", false},
	} {
		proof := map[string]any{"status": tc.app, "run_status": tc.run}
		if err := a.checkState(op, proof); (err == nil) != tc.accepted {
			t.Errorf("app %q with run %q: %v", tc.app, tc.run, err)
		}
	}
}
