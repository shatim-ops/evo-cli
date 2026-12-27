// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"math"
	"reflect"
	"regexp"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/tools"
)

// These calls have no required arguments. A client using tools/list and
// the server's own argument check should accept the reserved boolean on
// both a read and a mutation, while rejecting an unrelated boolean key.
// Evaluate just the object/boolean keywords used for these properties.
func TestPublishedSchemaAndValidatorAgreeOnConfirmed(t *testing.T) {
	const request = `{"jsonrpc":"2.0","id":2,"method":"tools/list"}`
	server := newTestServer(t)
	response := roundTrip(t, server, request)
	encoded, err := json.Marshal(response)
	if err != nil {
		t.Fatal(err)
	}
	var stdio, http struct{ Result struct{ Tools []Tool } }
	if err := json.Unmarshal(encoded, &stdio); err != nil {
		t.Fatal(err)
	}
	ts, _ := newHTTPTest(t, HTTPOptions{BearerToken: testToken})
	decodeBody(t, post(t, ts, request, nil), &http)
	for transport, published := range map[string][]Tool{"stdio": stdio.Result.Tools, "http": http.Result.Tools} {
		for _, name := range []string{"pg_list", "destroy"} {
			t.Run(transport+"/"+name, func(t *testing.T) {
				var schema map[string]any
				for _, row := range published {
					if row.Name == name {
						schema = row.InputSchema
						break
					}
				}
				tool, ok := server.reg.Lookup(name)
				if !ok || schema == nil {
					t.Fatalf("missing %s in registry or tools/list", name)
				}
				for _, key := range []string{"confirmed", "undeclared_test_argument"} {
					want := key == "confirmed"
					if advertised := rootAdmitsBoolean(t, schema, key); advertised != want {
						t.Errorf("schema accepts %s: %v, want %v", key, advertised, want)
					}
					if accepted := tools.CheckArgs(tool, map[string]any{key: true}) == nil; accepted != want {
						t.Errorf("validator accepts %s: %v, want %v", key, accepted, want)
					}
				}
			})
		}
	}
}

func rootAdmitsBoolean(t *testing.T, schema map[string]any, key string) bool {
	t.Helper()
	props, _ := schema["properties"].(map[string]any)
	rule, matched := props[key]
	rules := []any{}
	if matched {
		rules = append(rules, rule)
	}
	patterns, _ := schema["patternProperties"].(map[string]any)
	for pattern, spec := range patterns {
		ok, err := regexp.MatchString(pattern, key)
		if err != nil {
			t.Fatalf("invalid patternProperties expression %q: %v", pattern, err)
		}
		if ok {
			rules = append(rules, spec)
		}
	}
	if len(rules) == 0 {
		if extra, ok := schema["additionalProperties"]; ok {
			rules = append(rules, extra)
		}
	}
	for _, spec := range rules {
		switch v := spec.(type) {
		case bool:
			if !v {
				return false
			}
		case map[string]any:
			if typ, ok := v["type"]; ok && typ != "boolean" {
				return false
			}
		default:
			t.Fatalf("unexpected schema for %s: %v", key, v)
		}
	}
	return true
}

func TestPublishedRetryConfirmation(t *testing.T) {
	const req = `{"jsonrpc":"2.0","id":9,"method":"tools/list"}`
	for _, bound := range []bool{false, true} {
		for _, tr := range []string{"stdio", "http"} {
			s := newTestServer(t)
			if bound {
				s.SetProjectBound()
			}
			var got struct{ Result struct{ Tools []Tool } }
			if tr == "stdio" {
				b, err := json.Marshal(roundTrip(t, s, req))
				if err != nil {
					t.Fatal(err)
				}
				if err = json.Unmarshal(b, &got); err != nil {
					t.Fatal(err)
				}
			} else {
				ts := newServerFor(t, NewHTTPHandler(s, HTTPOptions{BearerToken: testToken}))
				decodeBody(t, post(t, ts, req, nil), &got)
			}
			for _, name := range []string{"backup_restore", "vm_reboot", "k8s_add_nodepool", "history", "snat_create", "dns_record_create", "vpc_route_create", "provision"} {
				var listed bool
				for _, tool := range got.Result.Tools {
					if tool.Name != name {
						continue
					}
					listed = true
					prop, _ := tool.InputSchema["properties"].(map[string]any)["retry_confirmation"].(map[string]any)
					alwaysRetry := name == "snat_create" || name == "dns_record_create" || name == "vpc_route_create" || name == "provision"
					if (prop != nil) != (alwaysRetry || bound && name != "history") || prop != nil && prop["type"] != "string" {
						t.Errorf("%s bound=%t %s retry confirmation = %v", tr, bound, name, prop)
					}
				}
				if !listed {
					t.Errorf("%s missing %s", tr, name)
				}
			}
		}
	}
}

func TestPublishedSchemaAndValidatorAgreeOnS3RegionAlias(t *testing.T) {
	const request = `{"jsonrpc":"2.0","id":10,"method":"tools/list"}`
	server := newTestServer(t)
	encoded, err := json.Marshal(roundTrip(t, server, request))
	if err != nil {
		t.Fatal(err)
	}
	var stdio, httpResp struct{ Result struct{ Tools []Tool } }
	if err := json.Unmarshal(encoded, &stdio); err != nil {
		t.Fatal(err)
	}
	ts, _ := newHTTPTest(t, HTTPOptions{BearerToken: testToken})
	decodeBody(t, post(t, ts, request, nil), &httpResp)

	tool, ok := server.reg.Lookup("s3_bucket_create")
	if !ok {
		t.Fatal("missing s3_bucket_create in registry")
	}

	cases := []struct {
		name string
		args map[string]any
		want bool
	}{
		{"legacy region valid", map[string]any{"bucket": "bk-compat", "region": "ru-central-1"}, true},
		{"canonical s3_region valid", map[string]any{"bucket": "bk-compat", "s3_region": "ru-central-1"}, true},
		{"bucket only valid", map[string]any{"bucket": "bk-compat"}, true},
		{"both region and s3_region rejected", map[string]any{"bucket": "bk-compat", "region": "ru-central-1", "s3_region": "ru-central-1"}, false},
		{"legacy region empty rejected", map[string]any{"bucket": "bk-compat", "region": ""}, false},
		{"canonical s3_region empty rejected", map[string]any{"bucket": "bk-compat", "s3_region": ""}, false},
		{"legacy region non-string rejected", map[string]any{"bucket": "bk-compat", "region": float64(123)}, false},
		{"unknown property rejected", map[string]any{"bucket": "bk-compat", "undeclared_key": "x"}, false},
	}

	for transport, published := range map[string][]Tool{"stdio": stdio.Result.Tools, "http": httpResp.Result.Tools} {
		t.Run(transport, func(t *testing.T) {
			var schema map[string]any
			for _, row := range published {
				if row.Name == "s3_bucket_create" {
					schema = row.InputSchema
					break
				}
			}
			if schema == nil {
				t.Fatal("missing s3_bucket_create in tools/list")
			}
			props, _ := schema["properties"].(map[string]any)
			if _, hasRegionProp := props["region"]; hasRegionProp {
				t.Errorf("s3_bucket_create.properties must not declare region (collides with global --region flag)")
			}
			s3Prop, _ := props["s3_region"].(map[string]any)
			if s3Prop["type"] != "string" || s3Prop["minLength"] != float64(1) {
				t.Errorf("s3_bucket_create.properties.s3_region = %v, want string with minLength 1", s3Prop)
			}
			patterns, _ := schema["patternProperties"].(map[string]any)
			regionRule, _ := patterns["^region$"].(map[string]any)
			if regionRule["type"] != "string" || regionRule["minLength"] != float64(1) {
				t.Errorf("s3_bucket_create.patternProperties[^region$] = %v, want string with minLength 1", regionRule)
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					if advertised := rootObjectValid(t, schema, tc.args); advertised != tc.want {
						t.Errorf("published schema accepts %v: %v, want %v", tc.args, advertised, tc.want)
					}
					if accepted := tools.CheckArgs(tool, tc.args) == nil; accepted != tc.want {
						t.Errorf("CheckArgs accepts %v: %v, want %v", tc.args, accepted, tc.want)
					}
				})
			}
		})
	}
}

// rootObjectValid evaluates JSON Schema 2020-12 keywords recursively so nested
// restrictions (allOf/anyOf/oneOf/not/if-then-else, dependentSchemas, etc.)
// cannot silently slip past published schema checks.
func rootObjectValid(t *testing.T, schema, obj map[string]any) bool {
	t.Helper()
	return schemaValueValid(t, "$", schema, obj)
}

func schemaValueValid(t *testing.T, path string, spec, val any) bool {
	t.Helper()
	switch s := spec.(type) {
	case bool:
		return s
	case map[string]any:
		for kw := range s {
			switch kw {
			case "type", "const", "enum",
				"minLength", "maxLength", "pattern",
				"minimum", "maximum",
				"minItems", "maxItems", "items",
				"required", "properties", "patternProperties", "additionalProperties",
				"dependentSchemas", "dependentRequired",
				"allOf", "anyOf", "oneOf", "not", "if", "then", "else",
				"description", "title", "default", "examples", "format",
				"$schema", "$id", "$comment", "readOnly", "writeOnly", "deprecated":
			default:
				t.Fatalf("unsupported JSON Schema keyword %q at %s", kw, path)
			}
		}
		if rawType, ok := s["type"]; ok && !matchesSchemaType(t, path, rawType, val) {
			return false
		}
		if want, ok := s["const"]; ok && !reflect.DeepEqual(val, want) {
			return false
		}
		if rawEnum, ok := s["enum"]; ok {
			enum, ok := rawEnum.([]any)
			if !ok {
				t.Fatalf("invalid enum at %s: %T", path, rawEnum)
			}
			matched := false
			for _, candidate := range enum {
				if reflect.DeepEqual(val, candidate) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		if str, ok := val.(string); ok {
			if minLen, ok := s["minLength"].(float64); ok && len([]rune(str)) < int(minLen) {
				return false
			}
			if maxLen, ok := s["maxLength"].(float64); ok && len([]rune(str)) > int(maxLen) {
				return false
			}
			if pat, ok := s["pattern"].(string); ok {
				matched, err := regexp.MatchString(pat, str)
				if err != nil {
					t.Fatalf("invalid pattern %q at %s: %v", pat, path, err)
				}
				if !matched {
					return false
				}
			}
		}
		if num, ok := val.(float64); ok {
			if minVal, ok := s["minimum"].(float64); ok && num < minVal {
				return false
			}
			if maxVal, ok := s["maximum"].(float64); ok && num > maxVal {
				return false
			}
		}
		if arr, ok := val.([]any); ok {
			if minItems, ok := s["minItems"].(float64); ok && len(arr) < int(minItems) {
				return false
			}
			if maxItems, ok := s["maxItems"].(float64); ok && len(arr) > int(maxItems) {
				return false
			}
			if itemSpec, ok := s["items"]; ok {
				for idx, elem := range arr {
					if !schemaValueValid(t, path+"["+string(rune('0'+idx%10))+"]", itemSpec, elem) {
						return false
					}
				}
			}
		}
		if obj, ok := val.(map[string]any); ok {
			if !objectKeywordsValid(t, path, s, obj) {
				return false
			}
		}
		if rawAll, ok := s["allOf"]; ok {
			subs, ok := rawAll.([]any)
			if !ok {
				t.Fatalf("invalid allOf at %s: %T", path, rawAll)
			}
			for _, sub := range subs {
				if !schemaValueValid(t, path+".allOf", sub, val) {
					return false
				}
			}
		}
		if rawAny, ok := s["anyOf"]; ok {
			subs, ok := rawAny.([]any)
			if !ok {
				t.Fatalf("invalid anyOf at %s: %T", path, rawAny)
			}
			matched := false
			for _, sub := range subs {
				if schemaValueValid(t, path+".anyOf", sub, val) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
		if rawOne, ok := s["oneOf"]; ok {
			subs, ok := rawOne.([]any)
			if !ok {
				t.Fatalf("invalid oneOf at %s: %T", path, rawOne)
			}
			matches := 0
			for _, sub := range subs {
				if schemaValueValid(t, path+".oneOf", sub, val) {
					matches++
				}
			}
			if matches != 1 {
				return false
			}
		}
		if sub, ok := s["not"]; ok {
			if schemaValueValid(t, path+".not", sub, val) {
				return false
			}
		}
		if cond, ok := s["if"]; ok {
			if schemaValueValid(t, path+".if", cond, val) {
				if thenSpec, ok := s["then"]; ok && !schemaValueValid(t, path+".then", thenSpec, val) {
					return false
				}
			} else if elseSpec, ok := s["else"]; ok && !schemaValueValid(t, path+".else", elseSpec, val) {
				return false
			}
		}
		return true
	default:
		t.Fatalf("unexpected schema at %s: %v", path, spec)
		return false
	}
}

func objectKeywordsValid(t *testing.T, path string, schema, obj map[string]any) bool {
	t.Helper()
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			name, _ := r.(string)
			if _, present := obj[name]; !present {
				return false
			}
		}
	}
	if depReq, ok := schema["dependentRequired"].(map[string]any); ok {
		for trigger, rawNeeds := range depReq {
			if _, present := obj[trigger]; !present {
				continue
			}
			needs, ok := rawNeeds.([]any)
			if !ok {
				t.Fatalf("invalid dependentRequired.%s at %s: %T", trigger, path, rawNeeds)
			}
			for _, r := range needs {
				name, _ := r.(string)
				if _, has := obj[name]; !has {
					return false
				}
			}
		}
	}
	if depSchemas, ok := schema["dependentSchemas"].(map[string]any); ok {
		for trigger, sub := range depSchemas {
			if _, present := obj[trigger]; !present {
				continue
			}
			if !schemaValueValid(t, path+".dependentSchemas."+trigger, sub, obj) {
				return false
			}
		}
	}
	props, _ := schema["properties"].(map[string]any)
	patterns, _ := schema["patternProperties"].(map[string]any)
	for key, val := range obj {
		var rules []any
		if rule, ok := props[key]; ok {
			rules = append(rules, rule)
		}
		for pattern, spec := range patterns {
			matched, err := regexp.MatchString(pattern, key)
			if err != nil {
				t.Fatalf("invalid patternProperties expression %q: %v", pattern, err)
			}
			if matched {
				rules = append(rules, spec)
			}
		}
		if len(rules) == 0 {
			if extra, ok := schema["additionalProperties"]; ok {
				rules = append(rules, extra)
			}
		}
		for _, spec := range rules {
			if !schemaValueValid(t, path+"."+key, spec, val) {
				return false
			}
		}
	}
	return true
}

func matchesSchemaType(t *testing.T, path string, rawType, val any) bool {
	t.Helper()
	checkOne := func(typ string) bool {
		switch typ {
		case "object":
			_, ok := val.(map[string]any)
			return ok
		case "string":
			_, ok := val.(string)
			return ok
		case "boolean":
			_, ok := val.(bool)
			return ok
		case "number":
			_, ok := val.(float64)
			return ok
		case "integer":
			n, ok := val.(float64)
			return ok && n == math.Trunc(n)
		case "array":
			_, ok := val.([]any)
			return ok
		case "null":
			return val == nil
		default:
			t.Fatalf("unsupported schema type %q at %s", typ, path)
			return false
		}
	}
	switch typ := rawType.(type) {
	case string:
		return checkOne(typ)
	case []any:
		for _, item := range typ {
			s, ok := item.(string)
			if !ok {
				t.Fatalf("non-string type entry %v at %s", item, path)
			}
			if checkOne(s) {
				return true
			}
		}
		return false
	default:
		t.Fatalf("unexpected type keyword %T at %s", rawType, path)
		return false
	}
}

func TestPublishedSchemaEvaluatorEnforcesNestedConstraints(t *testing.T) {
	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties": map[string]any{
			"bucket":    map[string]any{"type": "string", "minLength": float64(1)},
			"s3_region": map[string]any{"type": "string", "minLength": float64(1)},
		},
		"patternProperties": map[string]any{
			"^region$": map[string]any{
				"type":      "string",
				"minLength": float64(1),
				"allOf":     []any{map[string]any{"minLength": float64(20)}},
			},
		},
	}
	if rootObjectValid(t, schema, map[string]any{"bucket": "bk-compat", "region": "ru-central-1"}) {
		t.Fatal("evaluator ignored nested allOf minLength restriction on patternProperties")
	}
}

func TestPublishedConfirmationDescriptions(t *testing.T) {
	forEachListMode(t, func(t *testing.T, s *Server) {
		for _, tool := range s.ListTools() {
			props, _ := tool.InputSchema["properties"].(map[string]any)
			for _, key := range []string{"preview_id", "preview_token", "retry_confirmation"} {
				raw, published := props[key]
				if !published {
					continue
				}
				prop, _ := raw.(map[string]any)
				desc, _ := prop["description"].(string)
				label := strings.ReplaceAll(strings.TrimSpace(desc), " ", "_")
				if label == "" || strings.EqualFold(label, key) {
					t.Errorf("%s.%s needs a meaningful description, got %q", tool.Name, key, desc)
				}
			}
		}
	})
}

func TestPublishedPreviewToken(t *testing.T) {
	s := newTestServer(t)
	// Decode the wire representation so the schema evaluator sees JSON numbers.
	raw, err := json.Marshal(s.ListTools())
	if err != nil {
		t.Fatal(err)
	}
	var listed []Tool
	if err := json.Unmarshal(raw, &listed); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"provision", "deploy_apply"} {
		t.Run(name, func(t *testing.T) {
			tool, ok := s.reg.Lookup(name)
			var schema map[string]any
			for _, row := range listed {
				if row.Name == name {
					schema = row.InputSchema
				}
			}
			if !ok || schema == nil {
				t.Fatal("missing tool in registry or tools/list")
			}
			props, _ := schema["properties"].(map[string]any)
			patterns, _ := schema["patternProperties"].(map[string]any)
			if _, found := patterns["^preview_token$"]; found || props["preview_token"] == nil {
				t.Error("preview_token must appear only in properties")
			}
			for _, tc := range []struct {
				token any
				want  bool
			}{{"pt-0123456789abcdef01234567", true}, {"", false}, {true, false}} {
				args := map[string]any{"preview_token": tc.token}
				if name == "deploy_apply" {
					args["plan_id"] = "plan-0123456789ab"
				}
				if rootObjectValid(t, schema, args) != tc.want {
					t.Errorf("schema: unexpected result for token type %T, want accepted=%t", tc.token, tc.want)
				}
				if err := tools.CheckArgs(tool, args); (err == nil) != tc.want {
					t.Errorf("CheckArgs: %v for token type %T, want accepted=%t", err, tc.token, tc.want)
				}
			}
		})
	}
}
