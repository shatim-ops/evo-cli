// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/loginworld"
	"github.com/shatim-ops/evo-cli/internal/mk8s"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// inventoryHosts are the hosts of the JSON world whose first label is not
// the name of the service in scripts/api-contract.json.
var inventoryHosts = map[string]string{
	"id.cloud.ru": "oidc",
}

// bodiesNotInInventory are the fields of request bodies known to be sent and
// not listed in scripts/api-contract.json: "METHOD service path: field" →
// why, and what closes it. It only shrinks: a field not here fails the test,
// and so does a line whose field the inventory now has or the code no longer
// sends. Empty: its deadline 1.9 is met, and a new line comes with a
// deadline of its own and its plan line (release plan 1.9, «Инварианты до
// новых изменяющих операций», Н2).
var bodiesNotInInventory = map[string]string{}

// bodiesNotSent are the requests whose body the inventory lists and no
// case of the JSON world sends: "METHOD service path" → why. Their fields
// are compared with nothing here. It only shrinks: a new request with a
// body comes with a case of the world that sends it. Closes by 1.10: the
// bodies of the worlds of internal/login and internal/auth join the check
// (backlog of the process, docs/internal/audits/process-handoff.md).
var bodiesNotSent = map[string]string{}

// inventoryRequest is a request of scripts/api-contract.json: the segments
// of its path and the fields of its body.
type inventoryRequest struct {
	service, method, path string
	body                  []string
	hasBody               bool
}

func inventoryWrites(t *testing.T) []inventoryRequest {
	t.Helper()
	var contract struct {
		Services []struct {
			Name     string `json:"name"`
			Requests []struct {
				Method string    `json:"method"`
				Path   string    `json:"path"`
				Body   *[]string `json:"body"`
			} `json:"requests"`
		} `json:"services"`
	}
	if err := json.Unmarshal(mustReadRepo(t, "scripts/api-contract.json"), &contract); err != nil {
		t.Fatalf("scripts/api-contract.json: %v", err)
	}
	var out []inventoryRequest
	for _, s := range contract.Services {
		for _, r := range s.Requests {
			if r.Method == "GET" {
				continue
			}
			req := inventoryRequest{service: s.Name, method: r.Method, path: r.Path}
			if r.Body != nil {
				req.body, req.hasBody = *r.Body, true
			}
			out = append(out, req)
		}
	}
	return out
}

// templateName is a {name} of a path of the inventory.
var templateName = regexp.MustCompile(`\\\{[^/}]+\\\}`)

// pathMatches reports whether the path of a request is the template of the
// inventory: a {name} of the template stands for anything within a segment
// ("/v1/certificate/{id}:renew").
func pathMatches(template, path string) bool {
	re := templateName.ReplaceAllString(regexp.QuoteMeta(template), `[^/]+`)
	ok, err := regexp.MatchString("^"+re+"$", path)
	return err == nil && ok
}

// bodyFields are the fields a JSON body sends, as the inventory names
// them: "a.b" for a field of an object, "a[].b" for one of the objects of
// a list. An empty object or list is the field itself.
func bodyFields(v any, prefix string, out map[string]bool) {
	switch x := v.(type) {
	case map[string]any:
		if len(x) == 0 && prefix != "" {
			out[prefix] = true
		}
		for k, child := range x {
			p := k
			if prefix != "" {
				p = prefix + "." + k
			}
			bodyFields(child, p, out)
		}
	case []any:
		if len(x) == 0 {
			out[prefix] = true
		}
		for _, child := range x {
			bodyFields(child, prefix+"[]", out)
		}
	default:
		out[strings.TrimSuffix(prefix, "[]")] = true
	}
}

// parseSentBody extracts the field names from a recorded request body:
// JSON objects/arrays, or application/x-www-form-urlencoded forms (OIDC token
// exchanges). Returns ok=false for empty bodies or raw uploads.
func parseSentBody(body string) (map[string]bool, bool) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return nil, false
	}
	var parsed any
	if json.Unmarshal([]byte(trimmed), &parsed) == nil {
		raw := map[string]bool{}
		bodyFields(parsed, "", raw)
		fields := make(map[string]bool, len(raw))
		for f := range raw {
			// A body that is a list (POST vms) sends the fields of
			// its items: the inventory names them without the list.
			fields[strings.TrimPrefix(f, "[].")] = true
		}
		return fields, true
	}
	if strings.Contains(trimmed, "=") && !strings.ContainsAny(trimmed, "\r\n{[<") {
		if vals, err := url.ParseQuery(trimmed); err == nil && len(vals) > 0 {
			fields := make(map[string]bool, len(vals))
			for k := range vals {
				fields[k] = true
			}
			return fields, true
		}
	}
	return nil, false
}

// listed reports whether the inventory names field: itself, or an object
// or a list it is inside of (the inventory names a free-form object —
// labels, metadata — once, not by its keys).
func listed(inventory []string, field string) bool {
	for _, f := range inventory {
		if field == f || strings.HasPrefix(field, f+".") || strings.HasPrefix(field, f+"[]") {
			return true
		}
	}
	return false
}

// pickInventoryEntry picks the inventory entry matching a sent request. When
// scripts/api-contract.json lists two distinct body schemas for the same
// METHOD + service + path (POST oidc /auth/system/openid/token: client
// credentials vs authorization code), it selects the schema that covers the
// sent fields so both entries are independently validated and must be seen.
func pickInventoryEntry(matches []*inventoryRequest, fields map[string]bool, seen map[*inventoryRequest]bool) *inventoryRequest {
	if len(matches) == 1 {
		return matches[0]
	}
	best := matches[0]
	bestUnlisted := len(fields) + 1
	bestCovered := -1
	for _, e := range matches {
		unlisted, covered := 0, 0
		for f := range fields {
			if listed(e.body, f) {
				covered++
			} else {
				unlisted++
			}
		}
		better := unlisted < bestUnlisted ||
			(unlisted == bestUnlisted && covered > bestCovered) ||
			(unlisted == bestUnlisted && covered == bestCovered && !seen[e] && seen[best])
		if better {
			best, bestUnlisted, bestCovered = e, unlisted, covered
		}
	}
	return best
}

type contractWrite struct {
	source string
	write  string
}

type contractLoginStore struct{}

func (contractLoginStore) Profile(login.Audience) string           { return "default" }
func (contractLoginStore) Previous(login.Audience) *login.Previous { return nil }
func (contractLoginStore) Save(login.Audience, login.Saved) error  { return nil }

type recordingTransport struct {
	mu      sync.Mutex
	base    http.RoundTripper
	rewrite func(*http.Request) string // optional Cloud.ru host override for local loginworld
	writes  []string
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		var body []byte
		if r.Body != nil {
			body, _ = io.ReadAll(r.Body)
			r.Body = io.NopCloser(bytes.NewReader(body))
		}
		host := r.URL.Host
		if rt.rewrite != nil {
			if h := rt.rewrite(r); h != "" {
				host = h
			}
		}
		rt.mu.Lock()
		rt.writes = append(rt.writes, r.Method+" "+host+r.URL.Path+"?"+r.URL.RawQuery+" "+string(body))
		rt.mu.Unlock()
	}
	return rt.base.RoundTrip(r)
}

// extraContractWrites exercises real client and tool code for the Cloud.ru
// requests that the standard parity JSON cases do not send: compute price
// calculation, private DNS zone/record creation, IAM token exchange, OIDC
// client-credentials & authorization-code exchanges, and evo login IAM writes.
func extraContractWrites(t *testing.T, w parityWorld, fake *jsonFake) []contractWrite {
	t.Helper()
	var out []contractWrite
	ctx := context.Background()

	// 1. Compute price-calculation via internal/deployplan + internal/provision.
	{
		rec := &recordingTransport{
			base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rw := httptest.NewRecorder()
				rw.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rw, `{"total_price_hour":1.5,"total_price_month":1080}`)
				return rw.Result(), nil
			}),
		}
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: rec}, "")
		cloud.SetToken("contract-token")
		if _, err := deployplan.QuoteVM(ctx, cloud, deployplan.PriceInput{
			ProjectID: parityVM,
			VM: deployplan.VMSpec{
				Flavor: deployplan.FlavorSpec{ID: parityVM},
				Image:  deployplan.RefSpec{ID: pvImage},
				Disk:   deployplan.DiskSpec{TypeID: parityVM, SizeGB: 10},
			},
			PublicIP: true,
		}); err != nil {
			t.Fatalf("deployplan.QuoteVM: %v", err)
		}
		for _, wr := range rec.writes {
			out = append(out, contractWrite{source: "deployplan.QuoteVM", write: wr})
		}
	}

	// 2. Private DNS zone & private DNS record via real dns_zone_create and
	// dns_record_create tools in the JSON world.
	{
		prevExtra := w.rt.extra
		privZoneCreated := false
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "dns.api.cloud.ru" {
				fake.record(r)
				rw := httptest.NewRecorder()
				rw.Header().Set("Content-Type", "application/json")
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/dnsServers":
					_, _ = io.WriteString(rw, `{"servers":[{"vpcId":"`+parityVM+`"}]}`)
					return rw.Result(), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/privateZones":
					if privZoneCreated {
						_, _ = io.WriteString(rw, `{"zones":[{"id":"`+parityVM+`","name":"priv-zone","domain":"priv.example.com.","state":"ACTIVE"}]}`)
					} else {
						_, _ = io.WriteString(rw, `{"zones":[]}`)
					}
					return rw.Result(), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/privateZones/"+parityVM:
					_, _ = io.WriteString(rw, `{"id":"`+parityVM+`","name":"priv-zone","domain":"priv.example.com.","state":"ACTIVE"}`)
					return rw.Result(), nil
				case r.Method == http.MethodGet && r.URL.Path == "/v1/privateRecordsSole":
					_, _ = io.WriteString(rw, `{"records":[]}`)
					return rw.Result(), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v1/privateZones":
					privZoneCreated = true
					_, _ = io.WriteString(rw, jsonOp)
					return rw.Result(), nil
				case r.Method == http.MethodPost && r.URL.Path == "/v1/privateRecordsSole":
					_, _ = io.WriteString(rw, jsonOp)
					return rw.Result(), nil
				}
			}
			return prevExtra(r)
		}
		reg := newRegistry()
		for _, call := range []struct {
			tool string
			args map[string]any
		}{
			{"dns_zone_create", map[string]any{
				"name": "priv-zone", "domain": "priv.example.com.", "type": "private",
				"vpc_id": parityVM, "description": "internal", "confirmed": true,
			}},
			{"dns_record_create", map[string]any{
				"zone_id": parityVM, "type": "private", "name": "app",
				"record_type": "a", "value": "192.0.2.10", "ttl": float64(300), "confirmed": true,
			}},
		} {
			fake.reset()
			tl, ok := reg.Lookup(call.tool)
			if !ok {
				t.Fatalf("registry missing %s", call.tool)
			}
			text, isErr := tl.Handler(ctx, call.args)
			if isErr {
				t.Fatalf("%s failed: %s", call.tool, text)
			}
			for _, wr := range fake.takeWrites() {
				out = append(out, contractWrite{source: call.tool, write: wr})
			}
		}
		w.rt.extra = prevExtra
	}

	// 3. IAM key→token exchange via internal/auth.
	{
		rec := &recordingTransport{
			base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rw := httptest.NewRecorder()
				rw.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rw, `{"access_token":"contract-iam-token","expires_in":3600}`)
				return rw.Result(), nil
			}),
		}
		prov := auth.NewIAMProvider(auth.Credentials{KeyID: "contract-key", Secret: "contract-secret"}, &http.Client{Transport: rec}, nil)
		if _, err := prov.Token(ctx); err != nil {
			t.Fatalf("auth.IAMProvider.Token: %v", err)
		}
		for _, wr := range rec.writes {
			out = append(out, contractWrite{source: "auth.IAMProvider", write: wr})
		}
	}

	// 4. OIDC client-credentials exchange via internal/mk8s.
	{
		rec := &recordingTransport{
			base: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				rw := httptest.NewRecorder()
				rw.Header().Set("Content-Type", "application/json")
				_, _ = io.WriteString(rw, `{"access_token":"contract-oidc-token","id_token":"contract-id-token"}`)
				return rw.Result(), nil
			}),
		}
		prevBase := httpretry.DefaultBase
		httpretry.DefaultBase = rec
		_, err := mk8s.FetchOIDCToken(ctx, auth.OIDCTokenURL, "contract-key", "contract-secret")
		httpretry.DefaultBase = prevBase
		if err != nil {
			t.Fatalf("mk8s.FetchOIDCToken: %v", err)
		}
		for _, wr := range rec.writes {
			out = append(out, contractWrite{source: "mk8s.FetchOIDCToken", write: wr})
		}
	}

	// 5. evo login (internal/login + internal/iamadmin + internal/auth) on
	// loginworld: fresh account with RoleCollision covers bulk-evaluate,
	// serviceAccounts POST, permissions POST (both roleName and roleId),
	// accessKeys POST, auth/token POST, and OIDC authorization_code POST;
	// PermShorter covers permissions PUT.
	stateRe := regexp.MustCompile(`name="state" value="([^"]+)"`)
	consentRe := regexp.MustCompile(`name="consent" value="([^"]+)"`)
	for _, run := range []struct {
		name     string
		variant  loginworld.Variant
		audience login.Audience
	}{
		{"login(fresh+role-collision)", loginworld.Variant{AnyLoopbackPort: true, RoleCollision: true}, login.ForAgent},
		{"login(extend-permission)", loginworld.Variant{AnyLoopbackPort: true, Perm: loginworld.PermShorter}, login.ForMe},
	} {
		lw := loginworld.New(t, run.variant)
		lwURL, err := url.Parse(lw.URL)
		if err != nil {
			t.Fatal(err)
		}
		rewriteHost := func(r *http.Request) string {
			if r.URL.Host != lwURL.Host {
				return ""
			}
			if strings.HasPrefix(r.URL.Path, "/auth/") {
				return "id.cloud.ru"
			}
			return "iam.api.cloud.ru"
		}
		baseTransport := lw.Client().Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		rec := &recordingTransport{base: baseTransport, rewrite: rewriteHost}

		prevBase := httpretry.DefaultBase
		httpretry.DefaultBase = rec
		aud := run.audience
		cfg := login.Default(func(string, string) {}, func(authURL string) error {
			go func() {
				c := lw.Client()
				resp, err := c.Get(authURL)
				if err != nil {
					return
				}
				resp.Body.Close()
				cb, _ := url.Parse(resp.Header.Get("Location"))
				resp, err = c.Get(cb.String())
				if err != nil {
					return
				}
				page, _ := io.ReadAll(resp.Body)
				resp.Body.Close()
				sm, cm := stateRe.FindSubmatch(page), consentRe.FindSubmatch(page)
				if sm == nil || cm == nil {
					return
				}
				r, err := c.PostForm("http://"+cb.Host+"/grant", url.Values{
					"state":    {string(sm[1])},
					"consent":  {string(cm[1])},
					"project":  {loginworld.Project},
					"audience": {string(aud)},
					"ttl":      {"7"},
				})
				if err == nil {
					r.Body.Close()
				}
			}()
			return nil
		})
		cfg.Issuer = lw.Issuer
		cfg.OrgBase = lw.URL
		cfg.AdminBase = lw.URL
		cfg.KeyToken = lw.URL + "/api/v1/auth/token"
		cfg.Trusted = func(u string) bool { return strings.HasPrefix(u, lw.URL+"/") }
		cfg.HTTP = &http.Client{Timeout: 10 * time.Second, Transport: rec, CheckRedirect: lw.Client().CheckRedirect}
		cfg.Ports = []int{0}
		cfg.Now = time.Now
		cfg.LockPath = t.TempDir() + "/login.lock"

		_, loginErr := login.Login(ctx, cfg, login.Choice{For: aud, Days: 7}, contractLoginStore{})
		httpretry.DefaultBase = prevBase
		if loginErr != nil {
			t.Fatalf("%s: login.Login: %v", run.name, loginErr)
		}
		for _, wr := range rec.writes {
			out = append(out, contractWrite{source: run.name, write: wr})
		}
	}

	return out
}

// TestContract_WorldBodiesInTheInventory keeps the fields evo sends in the
// inventory of its requests (owner's decision 11.11, Н2). The check of the
// inventory against the specifications of Cloud.ru (scripts/api-contract-
// check.py, job contract) sees a body only as the inventory lists it: a
// field the code sends and the inventory does not name is checked against
// nothing — not that the platform has it, nor its impact on the price. The
// bodies are those of the JSON world: every command and tool with a case
// of parity, called with consent, plus real client calls for price
// calculation, private DNS, IAM auth, OIDC token exchange and evo login. A
// write the world sees and the inventory does not have fails too: the paths
// were compared by the literals of the code only (code-uncovered), not by
// what is sent.
func TestContract_WorldBodiesInTheInventory(t *testing.T) {
	inventory := inventoryWrites(t)
	w, fake := withJSONWorld(t)
	cases, _, _ := jsonCases(t)
	found := map[string]string{}
	seen := map[*inventoryRequest]bool{}
	sent := 0

	checkWrite := func(source, write string) {
		method, rest, _ := strings.Cut(write, " ")
		rawURL, body, _ := strings.Cut(rest, " ")
		rawURL, _, _ = strings.Cut(rawURL, "?")
		host, path, _ := strings.Cut(rawURL, "/")
		path = "/" + path
		if !strings.HasSuffix(host, ".cloud.ru") {
			return // the cluster's own API, a registry: not Cloud.ru's
		}
		service := inventoryHosts[host]
		if service == "" {
			service, _, _ = strings.Cut(host, ".")
		}
		fields, ok := parseSentBody(body)
		if !ok {
			return // no body, or an opaque upload
		}
		sent++
		var matches []*inventoryRequest
		for i := range inventory {
			if e := &inventory[i]; e.service == service && e.method == method && pathMatches(e.path, path) {
				matches = append(matches, e)
			}
		}
		key := method + " " + service + " "
		if len(matches) == 0 {
			found[key+path+": the request"] = fmt.Sprintf("%s sends it, and no request of the inventory is %s %s of %s", source, method, path, service)
			return
		}
		entry := pickInventoryEntry(matches, fields, seen)
		seen[entry] = true
		for f := range fields {
			if !listed(entry.body, f) {
				found[key+entry.path+": "+f] = fmt.Sprintf("%s sends the field, and the inventory's body does not name it", source)
			}
		}
	}

	for _, c := range cases {
		r := runJSONCase(t, c, w, fake)
		for _, write := range append(r.cliWrites, r.toolWrites...) {
			checkWrite(c.tool.Name, write)
		}
	}
	for _, cw := range extraContractWrites(t, w, fake) {
		checkWrite(cw.source, cw.write)
	}

	if sent == 0 {
		t.Fatal("the JSON world recorded no body: the check sees nothing")
	}
	keys := make([]string, 0, len(found))
	for k := range found {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if bodiesNotInInventory[k] == "" {
			t.Errorf("%s — %s: add it to \"body\" of the request in scripts/api-contract.json (the check against the specification then sees it)", k, found[k])
		}
	}
	for k := range bodiesNotInInventory {
		if found[k] == "" {
			t.Errorf("bodiesNotInInventory names %q, which is in the inventory now or is no longer sent: remove the line", k)
		}
	}
	unseen := map[string]bool{}
	for i := range inventory {
		if e := &inventory[i]; e.hasBody && len(e.body) > 0 && !seen[e] {
			unseen[e.method+" "+e.service+" "+e.path] = true
		}
	}
	for k := range unseen {
		if bodiesNotSent[k] == "" {
			t.Errorf("%s: the inventory lists its body, and no case of the JSON world sends the request — its fields are compared with nothing: give the tool a case of parity whose write goes through the HTTP world (a fake of CloudAPI alone sends no body)", k)
		}
	}
	for k := range bodiesNotSent {
		if !unseen[k] {
			t.Errorf("bodiesNotSent names %q, which the world sends now or the inventory no longer has: remove the line", k)
		}
	}
	t.Logf("bodies compared: %d; requests of the inventory with a body the world does not send: %d", sent, len(unseen))
}
