// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/xml"
	"fmt"
	"io"
	"mime"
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
// of its path, its code site, and the fields of its body.
type inventoryRequest struct {
	service, method, path, code string
	host                        string
	body                        []string
	hasBody                     bool
}

func inventoryWrites(t *testing.T) []inventoryRequest {
	t.Helper()
	var contract struct {
		Services []struct {
			Name     string `json:"name"`
			BaseURL  string `json:"base_url"`
			Requests []struct {
				Method string    `json:"method"`
				Path   string    `json:"path"`
				Code   string    `json:"code"`
				Body   *[]string `json:"body"`
			} `json:"requests"`
		} `json:"services"`
	}
	if err := json.Unmarshal(mustReadRepo(t, "scripts/api-contract.json"), &contract); err != nil {
		t.Fatalf("scripts/api-contract.json: %v", err)
	}
	var out []inventoryRequest
	for _, s := range contract.Services {
		// A fixed base_url can have a different first label and a path
		// prefix that the OpenAPI path template does not include.
		base, err := url.Parse(s.BaseURL)
		if err != nil || s.BaseURL != "" && (base.Scheme != "https" || base.Host == "") {
			t.Fatalf("invalid base_url for %s: %q", s.Name, s.BaseURL)
		}
		for _, r := range s.Requests {
			if r.Method == "GET" {
				continue
			}
			req := inventoryRequest{service: s.Name, host: base.Host, method: r.Method, path: strings.TrimSuffix(base.Path, "/") + r.Path, code: r.Code}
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

// isFormContractRoute reports whether the route's contract body format is
// application/x-www-form-urlencoded rather than JSON.
func isFormContractRoute(method, service, path string) bool {
	return method == http.MethodPost && service == "oidc" && path == "/auth/system/openid/token"
}

// parseSentBody extracts the field names from a recorded request body.
// URL-encoded forms are accepted strictly for routes whose contract uses
// application/x-www-form-urlencoded AND whose request Content-Type header
// declares application/x-www-form-urlencoded; every other non-empty body
// must be valid JSON. hasBody is false only when body is empty/whitespace.
func parseSentBody(method, service, path, contentType, body string) (map[string]bool, url.Values, bool, error) {
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		return nil, nil, false, nil
	}
	if isFormContractRoute(method, service, path) {
		mediaType, _, err := mime.ParseMediaType(contentType)
		if err != nil || mediaType != "application/x-www-form-urlencoded" {
			return nil, nil, true, fmt.Errorf("form route %s %s %s sent Content-Type %q, want application/x-www-form-urlencoded", method, service, path, contentType)
		}
		vals, err := url.ParseQuery(trimmed)
		if err != nil || len(vals) == 0 {
			return nil, nil, true, fmt.Errorf("invalid form body for %s %s %s", method, service, path)
		}
		fields := make(map[string]bool, len(vals))
		for k := range vals {
			fields[k] = true
		}
		return fields, vals, true, nil
	}
	var parsed any
	if err := json.Unmarshal([]byte(trimmed), &parsed); err != nil {
		return nil, nil, true, fmt.Errorf("non-JSON body for %s %s %s (Content-Type %q): %w", method, service, path, contentType, err)
	}
	raw := map[string]bool{}
	bodyFields(parsed, "", raw)
	fields := make(map[string]bool, len(raw))
	for f := range raw {
		// A body that is a list (POST vms) sends the fields of
		// its items: the inventory names them without the list.
		fields[strings.TrimPrefix(f, "[].")] = true
	}
	return fields, nil, true, nil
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

// pickInventoryEntry selects the inventory entry matching a sent request.
// For POST oidc /auth/system/openid/token (which has two contract entries:
// client_credentials in internal/auth and authorization_code in
// internal/login), selection is driven strictly by grant_type and the
// entry's contract branch (code), never by fitting against e.body.
func pickInventoryEntry(matches []*inventoryRequest, method, service, path string, formVals url.Values) (*inventoryRequest, error) {
	if len(matches) == 1 {
		return matches[0], nil
	}
	if isFormContractRoute(method, service, path) {
		grantType := formVals.Get("grant_type")
		var wantCodePrefix string
		switch grantType {
		case "client_credentials":
			wantCodePrefix = "internal/auth/"
		case "authorization_code":
			wantCodePrefix = "internal/login/"
		default:
			return nil, fmt.Errorf("unexpected OIDC grant_type %q for %s %s %s", grantType, method, service, path)
		}
		var picked *inventoryRequest
		for _, e := range matches {
			if strings.HasPrefix(e.code, wantCodePrefix) {
				if picked != nil {
					return nil, fmt.Errorf("multiple OIDC contract entries match code prefix %q", wantCodePrefix)
				}
				picked = e
			}
		}
		if picked == nil {
			return nil, fmt.Errorf("no OIDC contract entry with code prefix %q for grant_type=%s", wantCodePrefix, grantType)
		}
		return picked, nil
	}
	return nil, fmt.Errorf("ambiguous inventory entries (%d) for %s %s %s", len(matches), method, service, path)
}

type contractWrite struct {
	source      string
	method      string
	host        string
	path        string
	rawQuery    string
	contentType string
	body        string
}

func captureWrite(r *http.Request, source string, rewrite func(*http.Request) string) contractWrite {
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	host := r.URL.Host
	if rewrite != nil {
		if h := rewrite(r); h != "" {
			host = h
		}
	}
	return contractWrite{
		source:      source,
		method:      r.Method,
		host:        host,
		path:        r.URL.Path,
		rawQuery:    r.URL.RawQuery,
		contentType: r.Header.Get("Content-Type"),
		body:        string(body),
	}
}

type contractLoginStore struct{}

func (contractLoginStore) Profile(login.Audience) string           { return "default" }
func (contractLoginStore) Previous(login.Audience) *login.Previous { return nil }
func (contractLoginStore) Save(login.Audience, login.Saved) error  { return nil }

type recordingTransport struct {
	mu      sync.Mutex
	base    http.RoundTripper
	source  string
	rewrite func(*http.Request) string // optional Cloud.ru host override for local loginworld
	writes  []contractWrite
}

func (rt *recordingTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		cw := captureWrite(r, rt.source, rt.rewrite)
		rt.mu.Lock()
		rt.writes = append(rt.writes, cw)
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
			source: "deployplan.QuoteVM",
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
		out = append(out, rec.writes...)
	}

	// 2. Private DNS zone & private DNS record via real dns_zone_create and
	// dns_record_create tools in the JSON world.
	{
		prevExtra := w.rt.extra
		privZoneCreated := false
		var dnsMu sync.Mutex
		var dnsSource string
		var dnsWrites []contractWrite
		w.rt.extra = func(r *http.Request) (*http.Response, error) {
			if r.URL.Host == "dns.api.cloud.ru" {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					dnsMu.Lock()
					src := dnsSource
					dnsMu.Unlock()
					cw := captureWrite(r, src, nil)
					dnsMu.Lock()
					dnsWrites = append(dnsWrites, cw)
					dnsMu.Unlock()
				}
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
			dnsMu.Lock()
			dnsSource = call.tool
			dnsWrites = nil
			dnsMu.Unlock()
			tl, ok := reg.Lookup(call.tool)
			if !ok {
				t.Fatalf("registry missing %s", call.tool)
			}
			text, isErr := callWithApproval(tl, ctx, call.args)
			if isErr {
				t.Fatalf("%s failed: %s", call.tool, text)
			}
			dnsMu.Lock()
			out = append(out, dnsWrites...)
			dnsMu.Unlock()
		}
		w.rt.extra = prevExtra
	}

	// 3. IAM key→token exchange via internal/auth.
	{
		rec := &recordingTransport{
			source: "auth.IAMProvider",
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
		out = append(out, rec.writes...)
	}

	// 4. OIDC client-credentials exchange via internal/mk8s.
	{
		rec := &recordingTransport{
			source: "mk8s.FetchOIDCToken",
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
		out = append(out, rec.writes...)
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
		rec := &recordingTransport{source: run.name, base: baseTransport, rewrite: rewriteHost}

		prevBase := httpretry.DefaultBase
		httpretry.DefaultBase = rec
		aud := run.audience
		loginCtx, cancelLogin := context.WithTimeout(ctx, 30*time.Second)
		browserErr := make(chan error, 1)
		browserStarted := false
		cfg := login.Default(func(string, string) {}, func(authURL string) error {
			browserStarted = true
			go func() {
				fail := func(err error) {
					browserErr <- err
					cancelLogin()
				}
				c := lw.Client()
				resp, err := c.Get(authURL)
				if err != nil {
					fail(fmt.Errorf("authorize GET: %w", err))
					return
				}
				resp.Body.Close()
				loc := resp.Header.Get("Location")
				cb, err := url.Parse(loc)
				if err != nil || loc == "" || cb.Host == "" {
					fail(fmt.Errorf("invalid authorize redirect Location %q: %v", loc, err))
					return
				}
				resp, err = c.Get(cb.String())
				if err != nil {
					fail(fmt.Errorf("callback GET: %w", err))
					return
				}
				page, err := io.ReadAll(resp.Body)
				resp.Body.Close()
				if err != nil {
					fail(fmt.Errorf("read consent page: %w", err))
					return
				}
				sm, cm := stateRe.FindSubmatch(page), consentRe.FindSubmatch(page)
				if sm == nil || cm == nil {
					fail(fmt.Errorf("consent form missing state/consent fields"))
					return
				}
				r, err := c.PostForm("http://"+cb.Host+"/grant", url.Values{
					"state":    {string(sm[1])},
					"consent":  {string(cm[1])},
					"project":  {loginworld.Project},
					"audience": {string(aud)},
					"ttl":      {"7"},
				})
				if err != nil {
					fail(fmt.Errorf("grant POST: %w", err))
					return
				}
				r.Body.Close()
				if r.StatusCode >= 400 {
					fail(fmt.Errorf("grant POST status %d", r.StatusCode))
					return
				}
				browserErr <- nil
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

		_, loginErr := login.Login(loginCtx, cfg, login.Choice{For: aud, Days: 7}, contractLoginStore{})
		cancelLogin()
		httpretry.DefaultBase = prevBase
		var bErr error
		if browserStarted {
			bErr = <-browserErr
		}
		if bErr != nil {
			t.Fatalf("%s: simulated browser failed: %v (loginErr=%v)", run.name, bErr, loginErr)
		}
		if loginErr != nil {
			t.Fatalf("%s: login.Login: %v", run.name, loginErr)
		}
		out = append(out, rec.writes...)
	}

	return out
}

func isCreateBucketConfigurationXML(body string) bool {
	dec := xml.NewDecoder(strings.NewReader(body))
	sawRoot := false
	depth := 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			return sawRoot && depth == 0
		}
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			if depth == 0 {
				if sawRoot || t.Name.Local != "CreateBucketConfiguration" {
					return false
				}
				sawRoot = true
			}
			depth++
		case xml.EndElement:
			depth--
			if depth < 0 {
				return false
			}
		case xml.CharData:
			if depth == 0 && len(bytes.TrimSpace(t)) > 0 {
				return false
			}
		}
	}
}

// isS3NonJSONWrite reports whether cw is one of the known S3 object/bucket
// non-JSON PUT calls on s3.cloud.ru: PutObject (from s3_put, which may carry
// arbitrary user bytes including application/json files like config.json) or
// MakeBucket (from s3_bucket_create, sending full CreateBucketConfiguration XML).
// Any unknown source, query subresource (?tagging, ?lifecycle), non-PUT method,
// or malformed XML returns false so it is validated against scripts/api-contract.json.
func isS3NonJSONWrite(cw contractWrite) bool {
	if cw.host != "s3.cloud.ru" || cw.method != http.MethodPut {
		return false
	}
	if cw.rawQuery != "" || strings.Contains(cw.path, "?") {
		return false
	}
	p := strings.Trim(cw.path, "/")
	if p == "" {
		return false
	}
	bucket, key, hasKey := strings.Cut(p, "/")
	if bucket == "" {
		return false
	}
	switch cw.source {
	case "s3_put":
		// PutObject uploads raw user object bytes to /<bucket>/<key>.
		// User objects may legitimately be JSON (e.g. config.json).
		return hasKey && key != ""
	case "s3_bucket_create":
		// MakeBucket sends complete CreateBucketConfiguration XML to /<bucket>/.
		if hasKey {
			return false
		}
		if mediaType, _, err := mime.ParseMediaType(cw.contentType); err == nil && (mediaType == "application/json" || strings.HasSuffix(mediaType, "+json")) {
			return false
		}
		trimmed := strings.TrimSpace(cw.body)
		if trimmed == "" {
			return false
		}
		return isCreateBucketConfigurationXML(trimmed)
	default:
		return false
	}
}

// checkContractWrite checks a single recorded non-GET write against the API
// contract inventory, recording any discrepancies in found and marking matched
// entries in seen. Returns true when a body was validated against the inventory.
func checkContractWrite(cw contractWrite, inventory []inventoryRequest, found map[string]string, seen map[*inventoryRequest]bool) bool {
	if !strings.HasSuffix(cw.host, ".cloud.ru") {
		return false // the cluster's own API, a registry: not Cloud.ru's
	}
	if isS3NonJSONWrite(cw) {
		return false // S3 bucket XML / raw object PUT, not a JSON API contract route
	}
	service := inventoryHosts[cw.host]
	if service == "" {
		service, _, _ = strings.Cut(cw.host, ".")
	}
	key := cw.method + " " + service + " "
	var matches []*inventoryRequest
	for i := range inventory {
		e := &inventory[i]
		sameHost := e.host == cw.host || e.host == "" && e.service == service
		if sameHost && e.method == cw.method && pathMatches(e.path, cw.path) {
			matches = append(matches, e)
		}
	}
	fields, formVals, hasBody, err := parseSentBody(cw.method, service, cw.path, cw.contentType, cw.body)
	if err != nil {
		found[key+cw.path+": invalid body"] = fmt.Sprintf("%s: %v", cw.source, err)
		return false
	}
	if !hasBody {
		if len(matches) > 0 {
			allRequireBody := true
			for _, e := range matches {
				if !e.hasBody {
					allRequireBody = false
					break
				}
			}
			if allRequireBody {
				found[key+cw.path+": empty body"] = fmt.Sprintf("%s sends no body, while the inventory declares a request body", cw.source)
			}
		}
		return false // empty body
	}
	if len(matches) == 0 {
		found[key+cw.path+": the request"] = fmt.Sprintf("%s sends it, and no request of the inventory is %s %s of %s", cw.source, cw.method, cw.path, service)
		return true
	}
	entry, err := pickInventoryEntry(matches, cw.method, service, cw.path, formVals)
	if err != nil {
		found[key+cw.path+": schema match"] = fmt.Sprintf("%s: %v", cw.source, err)
		return true
	}
	if entry.hasBody && len(entry.body) == 0 && !strings.HasPrefix(strings.TrimSpace(cw.body), "{") {
		found[key+entry.path+": empty object"] = fmt.Sprintf("%s sends %q, want empty JSON object {}", cw.source, strings.TrimSpace(cw.body))
		return true
	}
	seen[entry] = true
	for f := range fields {
		if !listed(entry.body, f) {
			found[key+entry.path+": "+f] = fmt.Sprintf("%s sends the field, and the inventory's body does not name it", cw.source)
		}
	}
	return true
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
	var worldMu sync.Mutex
	var worldSource string
	var worldWrites []contractWrite
	baseExtra := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			worldMu.Lock()
			src := worldSource
			worldMu.Unlock()
			cw := captureWrite(r, src, nil)
			worldMu.Lock()
			worldWrites = append(worldWrites, cw)
			worldMu.Unlock()
		}
		return baseExtra(r)
	}
	cases, _, _ := jsonCases(t)
	found := map[string]string{}
	seen := map[*inventoryRequest]bool{}
	sent := 0

	for _, c := range cases {
		worldMu.Lock()
		worldSource = c.tool.Name
		worldWrites = nil
		worldMu.Unlock()
		_ = runJSONCase(t, c, w, fake)
		worldMu.Lock()
		batch := append([]contractWrite(nil), worldWrites...)
		worldMu.Unlock()
		for _, cw := range batch {
			if checkContractWrite(cw, inventory, found, seen) {
				sent++
			}
		}
	}
	for _, cw := range extraContractWrites(t, w, fake) {
		if checkContractWrite(cw, inventory, found, seen) {
			sent++
		}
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
		if e := &inventory[i]; e.hasBody && !seen[e] {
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

func TestParseSentBody_StrictContentType(t *testing.T) {
	// URL-encoded form body on a JSON route MUST fail as invalid JSON.
	for _, ct := range []string{"application/x-www-form-urlencoded", "application/json", ""} {
		if _, _, _, err := parseSentBody(http.MethodPut, "compute", "/api/v1/vms/vm-1", ct, "name=web&state=running"); err == nil {
			t.Errorf("JSON route PUT compute /api/v1/vms/vm-1 with Content-Type %q accepted URL-encoded form body", ct)
		}
	}
	// Valid JSON on a JSON route succeeds.
	fields, formVals, hasBody, err := parseSentBody(http.MethodPut, "compute", "/api/v1/vms/vm-1", "application/json", `{"name":"web"}`)
	if err != nil || !hasBody || !fields["name"] || formVals != nil {
		t.Fatalf("valid JSON body failed: fields=%v formVals=%v hasBody=%v err=%v", fields, formVals, hasBody, err)
	}
	// Empty JSON object "{}" still counts as having a body (e.g. POST :getKubeConfig).
	fields, _, hasBody, err = parseSentBody(http.MethodPost, "mk8s", "/v3/clusters/c-1:getKubeConfig", "application/json", `{}`)
	if err != nil || !hasBody || len(fields) != 0 {
		t.Fatalf("empty JSON object failed: fields=%v hasBody=%v err=%v", fields, hasBody, err)
	}
	// OIDC token route requires application/x-www-form-urlencoded Content-Type.
	if _, _, _, err := parseSentBody(http.MethodPost, "oidc", "/auth/system/openid/token", "application/json", "grant_type=client_credentials&client_id=k&client_secret=s"); err == nil {
		t.Error("OIDC form route accepted application/json Content-Type")
	}
	fields, formVals, hasBody, err = parseSentBody(http.MethodPost, "oidc", "/auth/system/openid/token", "application/x-www-form-urlencoded; charset=utf-8", "grant_type=client_credentials&client_id=k&client_secret=s")
	if err != nil || !hasBody || !fields["grant_type"] || !fields["client_secret"] || formVals.Get("grant_type") != "client_credentials" {
		t.Fatalf("valid OIDC form body failed: fields=%v formVals=%v hasBody=%v err=%v", fields, formVals, hasBody, err)
	}
}

func TestPickInventoryEntry_OIDCGrantTypeAndSwappedSchemas(t *testing.T) {
	inventory := inventoryWrites(t)
	var matches []*inventoryRequest
	for i := range inventory {
		if e := &inventory[i]; e.service == "oidc" && e.method == http.MethodPost && e.path == "/auth/system/openid/token" {
			cp := *e
			cp.body = append([]string(nil), e.body...)
			matches = append(matches, &cp)
		}
	}
	if len(matches) != 2 {
		t.Fatalf("expected 2 OIDC token entries in api-contract.json, got %d", len(matches))
	}

	ccFields, ccVals, _, err := parseSentBody(http.MethodPost, "oidc", "/auth/system/openid/token", "application/x-www-form-urlencoded", "grant_type=client_credentials&client_id=k&client_secret=s")
	if err != nil {
		t.Fatal(err)
	}
	acFields, acVals, _, err := parseSentBody(http.MethodPost, "oidc", "/auth/system/openid/token", "application/x-www-form-urlencoded", "grant_type=authorization_code&code=c&redirect_uri=http://127.0.0.1/cb&client_id=evo&code_verifier=v")
	if err != nil {
		t.Fatal(err)
	}

	// Normal order: each grant_type selects its own branch and covers all sent fields.
	ccEntry, err := pickInventoryEntry(matches, http.MethodPost, "oidc", "/auth/system/openid/token", ccVals)
	if err != nil || !strings.HasPrefix(ccEntry.code, "internal/auth/") {
		t.Fatalf("client_credentials picked %+v, err=%v", ccEntry, err)
	}
	for f := range ccFields {
		if !listed(ccEntry.body, f) {
			t.Errorf("client_credentials field %q missing from %v", f, ccEntry.body)
		}
	}
	acEntry, err := pickInventoryEntry(matches, http.MethodPost, "oidc", "/auth/system/openid/token", acVals)
	if err != nil || !strings.HasPrefix(acEntry.code, "internal/login/") {
		t.Fatalf("authorization_code picked %+v, err=%v", acEntry, err)
	}
	for f := range acFields {
		if !listed(acEntry.body, f) {
			t.Errorf("authorization_code field %q missing from %v", f, acEntry.body)
		}
	}

	// Unknown grant_type MUST fail.
	if _, err := pickInventoryEntry(matches, http.MethodPost, "oidc", "/auth/system/openid/token", url.Values{"grant_type": {"refresh_token"}}); err == nil {
		t.Error("unknown grant_type was accepted")
	}

	// Mutation test: swap body schemas between the two OIDC entries; validation MUST fail.
	matches[0].body, matches[1].body = matches[1].body, matches[0].body
	ccSwapped, err := pickInventoryEntry(matches, http.MethodPost, "oidc", "/auth/system/openid/token", ccVals)
	if err != nil {
		t.Fatalf("pickInventoryEntry after swap failed unexpectedly: %v", err)
	}
	if listed(ccSwapped.body, "client_secret") {
		t.Errorf("swapped client_credentials schema still accepted client_secret: %v", ccSwapped.body)
	}
	acSwapped, err := pickInventoryEntry(matches, http.MethodPost, "oidc", "/auth/system/openid/token", acVals)
	if err != nil {
		t.Fatalf("pickInventoryEntry after swap failed unexpectedly: %v", err)
	}
	if listed(acSwapped.body, "code_verifier") {
		t.Errorf("swapped authorization_code schema still accepted code_verifier: %v", acSwapped.body)
	}
}

func TestContract_S3HostDoesNotBypassUnknownOrJSONWrites(t *testing.T) {
	inventory := inventoryWrites(t)

	// Any synthetic JSON write or unknown POST route to s3.cloud.ru MUST be
	// rejected by the contract check (never silently bypassed).
	for _, cw := range []contractWrite{
		{
			source:      "synthetic-post-json",
			method:      http.MethodPost,
			host:        "s3.cloud.ru",
			path:        "/unknown-route",
			contentType: "application/json",
			body:        `{"key":"value"}`,
		},
		{
			source:      "synthetic-put-json",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-new/",
			contentType: "application/json",
			body:        `{"location":"ru-central-1"}`,
		},
		{
			source:      "synthetic-post-raw",
			method:      http.MethodPost,
			host:        "s3.cloud.ru",
			path:        "/unknown-route",
			contentType: "text/plain",
			body:        "raw-data",
		},
		{
			source:      "synthetic-put-object-tagging-query",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-web/k.txt",
			rawQuery:    "tagging",
			contentType: "application/xml",
			body:        `<Tagging><TagSet/></Tagging>`,
		},
		{
			source:      "synthetic-put-bucket-lifecycle-query",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-new/",
			rawQuery:    "lifecycle",
			contentType: "application/xml",
			body:        `<LifecycleConfiguration/>`,
		},
		{
			source:      "s3_bucket_create",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-new/",
			contentType: "application/xml",
			body:        `<?xml version="1.0" encoding="UTF-8"?><Other/>`,
		},
		{
			source:      "s3_bucket_create",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-new/",
			contentType: "application/xml",
			body:        `<CreateBucketConfiguration><LocationConstraint>ru-central-1`,
		},
		{
			source:      "s3_put",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-web/k.txt",
			rawQuery:    "tagging",
			contentType: "application/xml",
			body:        `<Tagging><TagSet/></Tagging>`,
		},
		{
			source:      "synthetic-put-object-json",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-web/config.json",
			contentType: "application/json",
			body:        `{"env":"prod"}`,
		},
	} {
		found := map[string]string{}
		seen := map[*inventoryRequest]bool{}
		checkContractWrite(cw, inventory, found, seen)
		if len(found) == 0 {
			t.Errorf("%s (%s https://%s%s?%s) was silently bypassed instead of failing contract check", cw.source, cw.method, cw.host, cw.path, cw.rawQuery)
		}
	}

	// captureWrite must preserve r.URL.RawQuery so XML subresource PUTs such as
	// PUT /bucket/key?tagging are not mistaken for raw object uploads.
	for _, rawURL := range []string{
		"https://s3.cloud.ru/bucket-web/k.txt?tagging",
		"https://s3.cloud.ru/bucket-new/?lifecycle",
	} {
		req, err := http.NewRequest(http.MethodPut, rawURL, strings.NewReader(`<Tagging><TagSet/></Tagging>`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Content-Type", "application/xml")
		cw := captureWrite(req, "captured-s3-xml-query", nil)
		if cw.rawQuery == "" {
			t.Fatalf("captureWrite dropped query for %s", rawURL)
		}
		if isS3NonJSONWrite(cw) {
			t.Errorf("isS3NonJSONWrite wrongly bypassed %s", rawURL)
		}
		found := map[string]string{}
		seen := map[*inventoryRequest]bool{}
		checkContractWrite(cw, inventory, found, seen)
		if len(found) == 0 {
			t.Errorf("captured %s was silently bypassed instead of failing contract check", rawURL)
		}
	}

	// Known non-JSON S3 PUT operations (object upload and CreateBucketConfiguration XML)
	// are allowed to pass without failing JSON parsing.
	for _, cw := range []contractWrite{
		{
			source:      "s3_put",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-web/k.txt",
			contentType: "application/octet-stream",
			body:        "hello",
		},
		{
			source:      "s3_put",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-web/config.json",
			contentType: "application/json",
			body:        `{"env":"prod","debug":false}`,
		},
		{
			source:      "s3_bucket_create",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-new/",
			contentType: "application/xml",
			body:        `<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>ru-central-1</LocationConstraint></CreateBucketConfiguration>`,
		},
		{
			source:      "s3_bucket_create",
			method:      http.MethodPut,
			host:        "s3.cloud.ru",
			path:        "/bucket-new/",
			contentType: "application/xml",
			body:        `<?xml version="1.0" encoding="UTF-8"?><CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><LocationConstraint>ru-central-1</LocationConstraint></CreateBucketConfiguration>`,
		},
	} {
		found := map[string]string{}
		seen := map[*inventoryRequest]bool{}
		checkContractWrite(cw, inventory, found, seen)
		if len(found) != 0 {
			t.Errorf("%s (%s https://%s%s) unexpectedly failed: %v", cw.source, cw.method, cw.host, cw.path, found)
		}
	}
}

func TestContract_EmptyJSONObjectBodyRequired(t *testing.T) {
	inventory := inventoryWrites(t)

	// Every inventory entry with body: [] (ca_start, ca_stop, cert_renew)
	// MUST be covered by a real {} JSON object body and MUST fail if the
	// client drops the body (empty body instead of {}).
	cases := []struct {
		source string
		host   string
		path   string
	}{
		{"ca_start", "containers.api.cloud.ru", "/v2/containers/app:start"},
		{"ca_stop", "containers.api.cloud.ru", "/v2/containers/app:stop"},
		{"cert_renew", "certificatemanager.api.cloud.ru", "/v1/certificate/00000000-0000-4000-8000-000000000001:renew"},
	}
	for _, tc := range cases {
		t.Run(tc.source, func(t *testing.T) {
			found := map[string]string{}
			seen := map[*inventoryRequest]bool{}
			ok := checkContractWrite(contractWrite{
				source:      tc.source,
				method:      http.MethodPost,
				host:        tc.host,
				path:        tc.path,
				contentType: "application/json",
				body:        "{}",
			}, inventory, found, seen)
			if !ok || len(found) != 0 || len(seen) != 1 {
				t.Fatalf("%s with {} failed: ok=%v found=%v seen=%d", tc.source, ok, found, len(seen))
			}

			// Dropping the body (empty string) MUST be flagged in found AND
			// leave the entry unseen (failing e.hasBody && !seen[e]).
			foundEmpty := map[string]string{}
			seenEmpty := map[*inventoryRequest]bool{}
			checkContractWrite(contractWrite{
				source:      tc.source,
				method:      http.MethodPost,
				host:        tc.host,
				path:        tc.path,
				contentType: "application/json",
				body:        "",
			}, inventory, foundEmpty, seenEmpty)
			if len(foundEmpty) == 0 {
				t.Errorf("%s with empty body was not reported in found", tc.source)
			}
			if len(seenEmpty) != 0 {
				t.Errorf("%s with empty body wrongly marked inventory entry as seen", tc.source)
			}

			// Non-object JSON (e.g. null) for body: [] MUST also fail.
			foundNull := map[string]string{}
			seenNull := map[*inventoryRequest]bool{}
			checkContractWrite(contractWrite{
				source:      tc.source,
				method:      http.MethodPost,
				host:        tc.host,
				path:        tc.path,
				contentType: "application/json",
				body:        "null",
			}, inventory, foundNull, seenNull)
			if len(foundNull) == 0 || len(seenNull) != 0 {
				t.Errorf("%s with null body was not rejected: found=%v seen=%d", tc.source, foundNull, len(seenNull))
			}
		})
	}
}
