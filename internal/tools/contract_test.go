// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

const contractID = "00000000-0000-4000-8000-000000000001"

// contractCallLimit is the context of one call of the contract tests: a
// call that waits longer waits on a clock of its own (minio's retries,
// s3_retry_test.go).
const contractCallLimit = 400 * time.Millisecond

// contractRT records every request and answers with one fixed status.
// Retry-After: 0 so httpretry does not sleep (its cap is 30s).
type contractRT struct {
	mu   sync.Mutex
	reqs []string
	kind string
	// s3Host is the host:port of the contract S3 server registered by
	// contractRegCfg, so kind "404" answers S3 requests with S3 XML.
	s3Host string
	// body replaces the answer of kind "200" when set; writeBody replaces
	// it for a write (not GET or HEAD), when set.
	body, writeBody string
	embeddedTaken   string // ID of a pre-existing object for the name preflight
}

func (c *contractRT) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		_, _ = io.Copy(io.Discard, r.Body)
	}
	c.mu.Lock()
	c.reqs = append(c.reqs, r.Method+" "+r.URL.Host+r.URL.Path)
	kind, override, s3Host := c.kind, c.body, c.s3Host
	taken := c.embeddedTaken
	if c.writeBody != "" && r.Method != http.MethodGet && r.Method != http.MethodHead {
		override = c.writeBody
	}
	c.mu.Unlock()
	if kind == "conn" {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("connection refused")}
	}
	hdr := http.Header{"Content-Type": {"application/json"}, "Retry-After": {"0"}}
	body := `{"error":"refused"}`
	code := 200
	switch kind {
	case "500empty":
		code = http.StatusInternalServerError
		body = ""
	case "500text":
		code = http.StatusInternalServerError
		hdr.Set("Content-Type", "text/plain")
		body = "Request failed"
	case "ca499":
		// The CA name preflight succeeds. The create itself is refused.
		body = `{"items":[]}`
		if r.Method == http.MethodPost {
			code = 499
			body = `{"message":"Instance type by resources not found"}`
		}
	case "html":
		hdr.Set("Content-Type", "text/html")
		body = "<html><body>gateway</body></html>"
	case "empty":
		body = ""
		// A zero-byte S3 object still has metadata on HEAD and GET.
		if s3Host != "" && r.Host == s3Host {
			hdr.Set("Last-Modified", "Mon, 02 Jan 2006 15:04:05 GMT")
			hdr.Set("Content-Length", "0")
		}
	case "404":
		code = http.StatusNotFound
		host := r.URL.Host
		if host == "" {
			host = r.Host
		}
		if s3Host != "" && host == s3Host {
			hdr.Set("Content-Type", "application/xml")
			if r.Method == http.MethodHead {
				body = ""
			} else {
				body = `<?xml version="1.0" encoding="UTF-8"?><Error><Code>NoSuchBucket</Code><Message>The specified bucket does not exist</Message></Error>`
			}
		}
	case "404html":
		// A 404 the product did not write: a gateway's page, a route that
		// is not there (E1, FB13-3).
		code = 404
		hdr.Set("Content-Type", "text/html")
		body = "<html><body>404 Not Found</body></html>"
	case "404empty":
		code = 404
		body = ""
	case "404text":
		code = 404
		hdr.Set("Content-Type", "text/plain")
		body = "404 page not found"
	case "404errormsg":
		code = 404
		body = `{"error_msg":"route not found"}`
	case "404route":
		code = 404
		body = `{"code":5,"message":"Not Found","details":[]}`
	default:
		code, _ = strconv.Atoi(kind)
		if code == 0 {
			code = 500
		}
		if code == 200 {
			if override == "" || taken != "" && r.Method == http.MethodGet {
				if resp, ok := gatewayworld.EmbeddedTakenResponse(r, contractID, taken); ok {
					return resp, nil
				}
			}
			// clusterId: a node pool names its cluster, which its delete
			// reads the other pools of.
			body = `{"items":[],"total":0,"id":"` + contractID + `","clusterId":"` + contractID + `","name":"web","done":true,"status":"ACTIVE"}`
			if r.Method == http.MethodGet && r.URL.Host == "dns.api.cloud.ru" && r.URL.Path == "/v1/privateZones/"+contractID {
				body = `{"id":"` + contractID + `","projectId":"` + contractID + `","state":"ok","linkedVpcIds":["` + contractID + `"]}`
			}
			if r.Method == http.MethodGet && r.URL.Path == "/api/v1/disks/"+contractID {
				body = `{"id":"` + contractID + `","name":"web","state":"available"}`
			}
			if override != "" {
				body = override
			}
		}
	}
	return &http.Response{
		StatusCode: code,
		Status:     strconv.Itoa(code) + " status",
		Header:     hdr,
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}, nil
}

func (c *contractRT) take() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := c.reqs
	c.reqs = nil
	return out
}

func contractWrites(reqs []string) int {
	n := 0
	for _, q := range reqs {
		if !strings.HasPrefix(q, "GET ") && !strings.HasPrefix(q, "HEAD ") {
			n++
		}
	}
	return n
}

func contractReg(t *testing.T, rt *contractRT) *Registry {
	t.Helper()
	return contractRegCfg(t, rt, nil)
}

type contractWorld struct {
	rt    *contractRT
	s3URL string
}

func newContractWorld(t *testing.T, rt *contractRT) *contractWorld {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", home)
	t.Setenv("EVO_LANG", "en")
	old := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = old })
	s3 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		resp, err := rt.RoundTrip(r)
		if err != nil {
			http.Error(w, "conn", http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	t.Cleanup(s3.Close)
	rt.mu.Lock()
	rt.s3Host = s3.Listener.Addr().String()
	rt.mu.Unlock()
	return &contractWorld{rt: rt, s3URL: s3.URL}
}

func (w *contractWorld) newReg(t *testing.T, edit func(*config.Config)) (*Registry, string) {
	t.Helper()
	dir := t.TempDir()
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: w.rt}, "")
	cloud.Backoff = time.Microsecond
	cloud.SetToken("a.eyJzdWIiOiJ4In0.c")
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		cfg := config.Config{
			ProjectID: contractID, Region: contractID, ImageID: contractID,
			KeyID: "k", Secret: "fixture-contract-secret",
			S3: config.S3Config{Endpoint: w.s3URL, AccessKey: "a", SecretKey: "fixture-s3-secret"},
		}
		if edit != nil {
			edit(&cfg)
		}
		return &engine.Engine{
			Config:   cfg,
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: dir,
			Timings: engine.Timings{
				VMPollInterval: time.Millisecond, VMPollTimeout: 5 * time.Millisecond,
				VMProgressInterval: time.Hour, SSHRetryInterval: time.Millisecond,
				FIPPollInterval: time.Millisecond, DestroyPollInterval: time.Millisecond,
			},
		}, nil
	})
	r.SetStateDir(dir)
	return r, intent.Dir(dir)
}

// contractRegCfg is contractReg with the configuration changed by edit
// (nil keeps it).
func contractRegCfg(t *testing.T, rt *contractRT, edit func(*config.Config)) *Registry {
	t.Helper()
	r, records := newContractWorld(t, rt).newReg(t, edit)
	contractRecords = records
	t.Cleanup(func() { contractRecords = "" })
	return r
}

// contractRecords is the directory of the call records of the registry
// contractRegCfg built last. A sweep sends every tool every answer of the
// cloud through one registry, and most of those calls end with an outcome
// unknown: their records stay, and every later call reads them all. Each
// call of a sweep is a call of its own world — contractCall starts it with
// no record of the calls before it.
var contractRecords string

// forgetContractRecordsIn removes the records in dir and leaves
// the directory and the files being written: a sweep that calls its tools
// from several goroutines (walkLang) has a call writing its record there
// at the same moment. There the record of a call still going may be removed
// by the call of another goroutine: the answers do not change, and such a
// sweep does not tell what became of a record — the tests of the records
// (TestIntent_*, TestStateDir_*) do.
func forgetContractRecordsIn(dir string) {
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if name := e.Name(); strings.HasSuffix(name, ".json") && !strings.HasPrefix(name, ".") {
			_ = os.Remove(filepath.Join(dir, name))
		}
	}
}

// contractCall runs a handler and names a panic of its own. A runtime
// fault (nil dereference, index out of range) is not survived: the run
// that goes on after a recovered hardware fault can corrupt the heap on
// windows/amd64 (golang/go#81238), so it fails the package with the
// handler's stack (testrules, TestRecoverInTestsRepanicsARuntimeFault).
func contractCall(tl Tool, args map[string]any, limit time.Duration) (text string, isErr bool, pan string) {
	return contractCallIn(contractRecords, tl, args, limit)
}

func contractCallIn(recordsDir string, tl Tool, args map[string]any, limit time.Duration) (text string, isErr bool, pan string) {
	defer func() {
		if p := recover(); p != nil {
			if _, fault := p.(runtime.Error); fault {
				panic(p)
			}
			pan = "panic"
		}
	}()
	forgetContractRecordsIn(recordsDir)
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	text, isErr = tl.Handler(ctx, args)
	return text, isErr, ""
}

func contractReason(text string) (reason, status string) {
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		return "", ""
	}
	reason, _ = m["reason"].(string)
	status, _ = m["status"].(string)
	return reason, status
}

func schemaRequired(tl Tool) []string {
	switch r := tl.InputSchema["required"].(type) {
	case []string:
		return append([]string(nil), r...)
	case []any:
		var out []string
		for _, n := range r {
			if s, ok := n.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func schemaProps(tl Tool) map[string]any {
	props, _ := tl.InputSchema["properties"].(map[string]any)
	return props
}

// contractArgs fills the schema with values that pass the type check.
// Names are "web": a UUID is rejected by the Cloud.ru name rule before the gate.
func contractArgs(tl Tool) map[string]any {
	if tl.Decl.Embedded {
		// Parent and child IDs differ. Cursors and approvals can only
		// come from an earlier call.
		args := gatewayworld.EmbeddedArgs()[tl.Name]
		args["project_id"] = contractID
		return args
	}
	args := map[string]any{}
	for k, raw := range schemaProps(tl) {
		p, _ := raw.(map[string]any)
		if enum, ok := p["enum"].([]any); ok && len(enum) > 0 {
			args[k] = enum[0]
			continue
		}
		switch p["type"] {
		case "boolean":
			args[k] = false
		case "integer", "number":
			if strings.Contains(k, "port") {
				args[k] = float64(8080)
			} else if strings.Contains(k, "size") || strings.HasSuffix(k, "_gb") {
				args[k] = float64(10)
			} else {
				args[k] = float64(2)
			}
		case "array":
			args[k] = []any{float64(80)}
			// A list of strings by the schema (minItems, ruledList).
			if p["minItems"] != nil {
				args[k] = sampleList(tl, k, contractID)
			}
		case "object":
			args[k] = map[string]any{"name": "web"}
		default:
			switch {
			case p["format"] == "cidr":
				args[k] = "10.0.0.0/16"
			case k == "job_id":
				args[k] = "stk-0123456789"
			case k == "plan_id":
				args[k] = "plan-0123456789ab"
			case strings.Contains(k, "base64"):
				args[k] = "YQ=="
			case strings.Contains(k, "url"):
				args[k] = "https://example.invalid/chart"
			case strings.Contains(k, "name") || k == "bucket" || k == "key" || k == "path":
				args[k] = "web"
			case k == "args":
				args[k] = "delete pod web"
			default:
				args[k] = contractID
			}
		}
	}
	// Keep the default call eligible for an actual request. The conflict
	// cases are exercised separately before any HTTP request.
	switch tl.Name {
	case "k8s_kubeconfig":
		delete(args, "embed_token") // Exercise the default, consented export.
	case "s3_put":
		delete(args, "content_base64")
	case "subnet_create":
		delete(args, "availability_zone_id")
	case "subnet_delete":
		delete(args, "name") // The confirmed call uses the UUID shown in its preview.
	}
	if tl.Name == "k8s_kubectl" {
		args["args"] = "delete pod web"
	}
	if tl.Name == "k8s_helm" {
		args["action"] = "install"
		args["repo_url"] = "https://example.invalid/chart"
		args["release"] = "web"
		args["chart"] = "web"
	}
	delete(args, "retry_confirmation") // First delivery has no recovery decision.
	delete(args, "preview_id")         // First delivery has no issued preview_id.
	delete(args, "confirmed")
	return args
}

// A tool with required arguments answers USAGE for {} and for
// {"confirmed": true}, and the transport is not used. docs/mcp.md
// «Ошибки»: USAGE — аргументы отвергнуты, в облако ничего не ушло.
func TestContract_EmptyRequiredIsUsage(t *testing.T) {
	rt := &contractRT{kind: "500"}
	reg := contractReg(t, rt)
	nTools, nRequired := 0, 0
	for _, tl := range reg.Tools() {
		nTools++
		req := schemaRequired(tl)
		if len(req) == 0 {
			continue
		}
		nRequired++
		for _, args := range []map[string]any{nil, {"confirmed": true}} {
			rt.take()
			text, isErr, pan := contractCall(tl, args, 200*time.Millisecond)
			n := len(rt.take())
			reason, _ := contractReason(text)
			if pan != "" || !isErr || reason != clerrors.CodeUsage || n != 0 {
				t.Errorf("%s args=%v panic=%s err=%v reason=%s reqs=%d text=%.180s", tl.Name, args, pan, isErr, reason, n, text)
			}
		}
	}
	t.Logf("tools=%d with required=%d", nTools, nRequired)
	if nTools < 100 || nRequired < 50 {
		t.Fatalf("registry too small: tools=%d with required=%d", nTools, nRequired)
	}
}

// Bad confirmed values are USAGE before the handler (docs/mcp.md: a scalar
// of the wrong type is USAGE). Absent and null confirmed do not write.
// k8s_kubectl without a writing verb is a read and is not in this loop's
// "delete" arguments. cert_private_key and secret_value are not Mutating:
// they ask consent because they reveal a secret (Decl.Sensitive).
func TestContract_GateNoWrite(t *testing.T) {
	rt := &contractRT{kind: "500"}
	reg := contractReg(t, rt)
	var mutating int
	for _, tl := range reg.Tools() {
		if !tl.Mutating {
			continue
		}
		mutating++
		for _, v := range []any{"true", float64(1), "yes", []any{}} {
			rt.take()
			text, _, pan := contractCall(tl, map[string]any{"confirmed": v}, 200*time.Millisecond)
			n := len(rt.take())
			reason, _ := contractReason(text)
			if pan != "" || reason != clerrors.CodeUsage || n != 0 {
				t.Errorf("%s confirmed=%v panic=%s reason=%s reqs=%d text=%.160s", tl.Name, v, pan, reason, n, text)
			}
		}
		args := contractArgs(tl)
		for _, label := range []string{"absent", "null"} {
			call := args
			if label == "null" {
				call = make(map[string]any, len(args)+1)
				for k, v := range args {
					call[k] = v
				}
				call["confirmed"] = nil
			}
			rt.take()
			text, _, pan := contractCall(tl, call, 200*time.Millisecond)
			reqs := rt.take()
			reason, status := contractReason(text)
			if pan != "" || contractWrites(reqs) != 0 {
				t.Errorf("%s %s panic=%s writes=%d reason=%s status=%s text=%.160s", tl.Name, label, pan, contractWrites(reqs), reason, status, text)
			}
		}
	}
	t.Logf("mutating=%d", mutating)
	if mutating < 40 {
		t.Fatalf("mutating tools: %d", mutating)
	}
}

// The second half of the gate: a write (anything but GET/HEAD) without
// confirmed is a defect. Kept separate so the type sweep stays obviously green.
func TestContract_GatePreviewDoesNotWrite(t *testing.T) {
	rt := &contractRT{kind: "200"}
	reg := contractReg(t, rt)
	for _, tl := range reg.Tools() {
		if !tl.Mutating {
			continue
		}
		args := contractArgs(tl)
		for _, label := range []string{"absent", "null"} {
			call := args
			if label == "null" {
				call = make(map[string]any, len(args)+1)
				for k, v := range args {
					call[k] = v
				}
				call["confirmed"] = nil
			}
			rt.take()
			text, isErr, pan := contractCall(tl, call, 250*time.Millisecond)
			reqs := rt.take()
			reason, status := contractReason(text)
			// already_deleted is no error and no write: a delete of what the
			// cloud does not have answers so already in the preview (D26).
			if pan != "" || contractWrites(reqs) != 0 || !isErr && status != "already_deleted" {
				t.Errorf("%s %s panic=%s writes=%d err=%v reason=%s status=%s text=%.180s", tl.Name, label, pan, contractWrites(reqs), isErr, reason, status, text)
			}
			// Не confirmation_required, но и не запись — так задумано:
			// USAGE до облака (имя, enum); NOT_FOUND родителя уже на превью;
			// already_deleted — удаление того, чего нет (D26);
			// need_specification — меню спецификаций, только GET.
		}
	}
}

// required ⊂ properties; every property has a type the checker understands;
// confirmed is on every mutating tool. The only non-mutating tools with
// confirmed are Decl.Sensitive (cert_private_key, secret_value, k8s_kubeconfig): they reveal
// a secret (internal/tools/registry.go). Annotations are TestToolsList_Annotations.
func TestContract_Schema(t *testing.T) {
	reg := New(func(map[string]any) (*engine.Engine, error) { return nil, nil })
	reg.SetStateDir(t.TempDir())
	known := map[string]bool{"string": true, "integer": true, "number": true, "boolean": true, "array": true, "object": true}
	for _, tl := range reg.Tools() {
		props := schemaProps(tl)
		for _, name := range schemaRequired(tl) {
			if _, ok := props[name]; !ok {
				t.Errorf("%s: required %q is not a property", tl.Name, name)
			}
		}
		for name, raw := range props {
			p, _ := raw.(map[string]any)
			typ, _ := p["type"].(string)
			if !known[typ] {
				t.Errorf("%s: property %s type %q", tl.Name, name, typ)
			}
			if typ == "array" {
				items, _ := p["items"].(map[string]any)
				it, _ := items["type"].(string)
				if it != "" && !known[it] {
					t.Errorf("%s: %s items type %q", tl.Name, name, it)
				}
			}
		}
		_, has := props["confirmed"]
		if tl.Mutating && !has {
			t.Errorf("%s: mutating without confirmed", tl.Name)
		}
		if !tl.Mutating && has && !IsSensitive(tl) {
			t.Errorf("%s: read-only tool has confirmed", tl.Name)
		}
		if IsSensitive(tl) && (!has || tl.Mutating) {
			t.Errorf("%s: sensitive tool must take confirmed and not be mutating", tl.Name)
		}
	}
}

// HTTP statuses the sweep feeds to every tool that actually calls the cloud.
// Shell tools are not this surface.
var contractHTTPSkip = map[string]bool{"k8s_kubectl": true, "k8s_apply": true, "k8s_helm": true}

// contractAPIArgs starts from the type sweep. Other tests need all the
// alternatives in contractArgs to build their own calls and conflicts.
func contractAPIArgs(tl Tool) map[string]any {
	args := contractArgs(tl)
	for _, group := range slices.Concat(tl.Decl.RequiredOneOf, tl.Decl.ExclusiveArgs) {
		for _, k := range group[1:] {
			delete(args, k)
		}
	}
	switch tl.Name {
	case "k8s_plan", "k8s_create":
		args["master_count"] = float64(1)
		fallthrough
	case "k8s_upgrade", "k8s_nodepool_upgrade":
		args["version"] = "v1.32.1"
	case "provision":
		delete(args, continuedVMArg)
		args["ports"] = []any{"80"}
	case "deploy_plan":
		// Start a fresh plan without a saved plan, key or compose file.
		args = map[string]any{"name": "web", "mode": "auto"}
	case "image_create":
		delete(args, "image_metadata")
	case "sg_rule_create":
		args["ports"] = "443"
		delete(args, "remote_group")
	case "vpc_route_create":
		// The VIP next hop takes neither a VM interface nor a router zone.
		delete(args, "next_hop_interface_id")
		delete(args, "next_hop_az")
	case "dns_zone_create":
		args["domain"] = "example.invalid."
		delete(args, "vpc_id")
	case "dns_record_create":
		args["record_type"], args["value"] = "a", "192.0.2.1"
	case "billing_consumption", "billing_finops":
		args["start"], args["end"] = "2026-07-01", "2026-07-02"
	case "stack_plan":
		args["manifest"] = map[string]any{"name": "web", "vm": map[string]any{"name": "web"}}
	case "metrics_history":
		args["match"], args["since"] = "cpu_usage", "30m"
	case "audit_events":
		args["since"] = "30m"
		delete(args, "page_token") // The first page has no continuation token.
	case "cert_issue_le":
		args["dns_names"] = []any{"web.example.invalid"}
	}
	if takesConsent(tl) {
		args["confirmed"] = true
	}
	return args
}

// contractMinReached counts checked tool/status pairs, including the DNS
// absence checks. Ratchet only upwards as more calls reach the transport.
const contractMinReached = 2274

type contractPair struct{ tool, kind string }

type contractException struct {
	tool, kinds   string
	decision, why string
	// A reason or status replaces the usual error check and still counts
	// towards reached. Other successes lie outside the error contract.
	reason, status string
	success        func(map[string]any) bool
}

const contractNonJSON = "non-JSON"

// Expand each row into individual pairs. The sweep consumes a pair only
// when the transport was used and the reply matches its declared meaning.
func contractExceptions(t *testing.T, reg *Registry) map[contractPair]contractException {
	t.Helper()
	const probes = "400 403 404 409 422 429 500 502 html empty"
	waiting := func(m map[string]any) bool { return m["status"] == "waiting" }
	rows := []contractException{
		{tool: "org_projects", kinds: "400 403 404", decision: "D14",
			why: "A project key can work in the active project without permission to list projects.",
			success: func(m map[string]any) bool {
				projects, ok := m["projects"]
				return ok && projects == nil && m["active"] == contractID
			}},
		{tool: "whoami", kinds: probes + " conn", decision: "D88",
			why: "Unavailable inventory leaves the project count unknown. A rejected key still fails.",
			success: func(m map[string]any) bool {
				_, visible := m["visible_projects"]
				return !visible && m["project_id"] == contractID
			}},
		{tool: "doctor", kinds: probes, decision: "D94",
			why:     "An HTTP response proves reachability. Rejected credentials and connection failures still fail.",
			success: func(m map[string]any) bool { return m["ok"] == true }},
		{tool: "dns_record_get", kinds: "400", decision: "D40",
			why: "DNS reports an absent record ID as a bad request.", reason: clerrors.CodeNotFound},
		{tool: "dns_record_delete", kinds: "400", decision: "D40",
			why: "A missing DNS record is already deleted.", status: "already_deleted"},
		{tool: "ca_start", kinds: "empty", decision: "D111",
			why: "Without an operation receipt the start is still pending.", success: waiting},
		{tool: "ca_stop", kinds: "empty", decision: "D111",
			why: "Without an operation receipt the stop is still pending.", success: waiting},
		{tool: "metrics_history", kinds: "empty", decision: "D122",
			why: "A complete export with no matching series has zero lines.",
			success: func(m map[string]any) bool {
				series, ok := m["series"].([]any)
				return ok && len(series) == 0 && m["count"] == float64(0)
			}},
		{tool: "metrics_scrape", kinds: "empty", decision: contractNonJSON,
			why:     "Prometheus text exposition can be empty.",
			success: func(m map[string]any) bool { return m["format"] == "prometheus-text" && m["exposition"] == "" }},
		{tool: "s3_get", kinds: "empty", decision: contractNonJSON,
			why:     "An S3 object can contain zero bytes.",
			success: func(m map[string]any) bool { return m["size"] == float64(0) && m["content"] == "" }},
		{tool: "s3_put", kinds: "empty", decision: contractNonJSON,
			why:     "S3 acknowledges a successful PUT without a response body.",
			success: func(m map[string]any) bool { return m["status"] == "ok" }},
	}

	decision := regexp.MustCompile(`^D[0-9]+$`)
	pending := make(map[contractPair]contractException)
	for _, e := range rows {
		if _, ok := reg.Lookup(e.tool); !ok {
			t.Errorf("unknown tool in contract exceptions: %q", e.tool)
		}
		if strings.TrimSpace(e.why) == "" {
			t.Errorf("%s %s: missing why for contract exception", e.tool, e.kinds)
		}
		nonJSON := e.decision == contractNonJSON && e.kinds == "empty" && e.success != nil
		if !nonJSON && !decision.MatchString(e.decision) {
			t.Errorf("%s %s: invalid decision %q", e.tool, e.kinds, e.decision)
		}
		kinds := strings.Fields(e.kinds)
		if len(kinds) == 0 {
			t.Errorf("%s: contract exception has no kinds", e.tool)
		}
		for _, kind := range kinds {
			pair := contractPair{e.tool, kind}
			if _, ok := pending[pair]; ok {
				t.Errorf("%s %s: duplicate contract exception", e.tool, kind)
			}
			pending[pair] = e
		}
	}
	return pending
}

func (e contractException) matches(text string, isErr bool, req, s3Host string) bool {
	var m map[string]any
	if json.Unmarshal([]byte(text), &m) != nil {
		return false
	}
	// Only object storage and Prometheus text replies may omit a decision.
	if e.decision == contractNonJSON && !strings.Contains(req, " "+s3Host+"/") && m["format"] != "prometheus-text" {
		return false
	}
	switch {
	case e.reason != "":
		return isErr && m["reason"] == e.reason
	case e.status != "":
		return !isErr && m["status"] == e.status
	default:
		return !isErr && e.success != nil && e.success(m)
	}
}

func TestContract_APIStatusReason(t *testing.T) {
	t.Setenv("CLOUDRU_AGREEMENT_ID", contractID)
	kinds := []string{"400", "401", "403", "404", "409", "422", "429", "500", "502", "html", "empty", "conn"}
	rt := &contractRT{}
	reg := contractReg(t, rt)
	pending := contractExceptions(t, reg)
	var reached, skipped int
	for _, tl := range reg.Tools() {
		if contractHTTPSkip[tl.Name] {
			skipped++
			continue
		}
		args := contractAPIArgs(tl)
		var hidden string
		var missing []string
		for _, kind := range kinds {
			rt.kind = kind
			rt.take()
			// TestMain shortens retry backoff. Give connection failures the
			// same time to reach the transport as every other case.
			text, isErr, pan := contractCall(tl, args, contractCallLimit)
			reqs := rt.take()
			if pan != "" {
				t.Errorf("%s %s panicked", tl.Name, kind)
				continue
			}
			if len(reqs) == 0 {
				missing = append(missing, kind)
				if tl.Decl.Embedded && (kind == "403" || kind == "404") {
					t.Errorf("%s %s: missing denied-request check: %.200s", tl.Name, kind, text)
				}
				continue
			}
			// A module must not disclose whether an object in another
			// project exists. A hidden target does not prove deletion.
			if tl.Decl.Embedded && (kind == "403" || kind == "404") {
				reached++
				reason, _ := contractReason(text)
				if !isErr || reason != clerrors.CodeNotFound || strings.Contains(text, "access_denied") ||
					strings.Contains(text, "http_status") || strings.Contains(text, "refused") {
					t.Errorf("%s %s: want opaque NOT_FOUND: %.300s", tl.Name, kind, text)
				}
				if kind == "403" {
					hidden = text
				} else if hidden != text {
					t.Errorf("%s: 403 and 404 differ: %.300s / %.300s", tl.Name, hidden, text)
				}
				continue
			}
			pair := contractPair{tl.Name, kind}
			if e, ok := pending[pair]; ok {
				if !e.matches(text, isErr, reqs[0], rt.s3Host) {
					reason, status := contractReason(text)
					t.Errorf("%s %s: err=%v reason=%q status=%q, want %s", tl.Name, kind, isErr, reason, status, e.why)
					continue
				}
				delete(pending, pair)
				if e.success == nil {
					reached++
				}
				continue
			}
			reached++
			if _, del := deleteOf(tl.Name); del && kind == "404" && !isErr {
				// A 404 on the delete target is a done delete (D26); a 404 on
				// the parent stays NOT_FOUND and takes the check below.
				if !strings.Contains(text, `"status": "already_deleted"`) {
					t.Errorf("%s 404 success that is not already_deleted: %.200s", tl.Name, text)
				}
				continue
			}
			reason, _ := contractReason(text)
			if !isErr || reason == "" || reason == clerrors.ReasonGeneral {
				t.Errorf("%s %s reason=%q err=%v reqs=%v text=%.200s", tl.Name, kind, reason, isErr, reqs, text)
				continue
			}
			if !contractReasonOK(kind, reqs, text, reason) {
				t.Errorf("%s %s reason=%s want per exit-codes reqs=%v text=%.200s", tl.Name, kind, reason, reqs, text)
			}
			// A refusal of rights says so in fields of its own, whatever the
			// service; its reason stays (A10, decision 21.10).
			if kind == "403" {
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				if m["access_denied"] != true || m["http_status"] != float64(403) {
					t.Errorf("%s 403: no access_denied/http_status: %.300s", tl.Name, text)
				}
			}
		}
		if len(missing) > 0 && len(missing) < len(kinds) {
			t.Logf("%s: no transport request for %v", tl.Name, missing)
		}
	}
	t.Logf("reached=%d shell_skipped=%d", reached, skipped)
	for pair := range pending {
		t.Errorf("%s %s: unused contract exception, remove it", pair.tool, pair.kind)
	}
	if reached < contractMinReached {
		t.Fatalf("only %d tool/status pairs reached the transport (minimum %d, skipped shell %d)", reached, contractMinReached, skipped)
	}
}

func contractReasonOK(kind string, reqs []string, text, reason string) bool {
	compute := true
	for _, q := range reqs {
		if !strings.Contains(q, "compute.api.cloud.ru") {
			compute = false
		}
	}
	if strings.Contains(text, "dbaas API") || strings.Contains(text, "vpc API") || strings.Contains(text, "nlb API") {
		compute = false
	}
	switch kind {
	case "404":
		return reason == clerrors.CodeNotFound || reason == clerrors.CodeVMNotFound
	case "429":
		return reason == clerrors.CodeAPIRateLimited
	case "401":
		if compute {
			return reason == clerrors.CodeAuthExpired
		}
		return reason == clerrors.CodeAPIError || reason == clerrors.CodeAuthExpired || reason == clerrors.CodeAuthFailed
	case "403":
		if compute {
			return reason == clerrors.CodeAuthFailed
		}
		// docs/exit-codes.md: 403 from vpc, dns, … is still 5; their clients
		// do not distinguish the status.
		return reason == clerrors.CodeAPIError || reason == clerrors.CodeAuthFailed
	case "400", "409", "422", "500", "502":
		return reason == clerrors.CodeAPIError
	case "html", "empty":
		return reason == clerrors.CodeAPIError || reason == clerrors.CodeAPIUnreachable
	case "conn":
		return reason == clerrors.CodeAPIUnreachable
	}
	return false
}

// sampleList is a value of list argument k of tl that its rules take: a
// value of the closed list of a filter by several states, else id.
func sampleList(tl Tool, k, id string) []any {
	for _, f := range listSpecs[tl.Name].filters {
		if f.arg == k && len(f.values) > 0 {
			return []any{f.values[0]}
		}
	}
	return []any{id}
}
