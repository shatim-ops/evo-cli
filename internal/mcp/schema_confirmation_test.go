// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"encoding/json"
	"regexp"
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
			for _, name := range []string{"backup_restore", "vm_reboot", "k8s_add_nodepool", "history", "snat_create", "dns_record_create", "vpc_route_create"} {
				var listed bool
				for _, tool := range got.Result.Tools {
					if tool.Name != name {
						continue
					}
					listed = true
					prop, _ := tool.InputSchema["properties"].(map[string]any)["retry_confirmation"].(map[string]any)
					network := name == "snat_create" || name == "dns_record_create" || name == "vpc_route_create"
					if (prop != nil) != (network || bound && name != "history") || prop != nil && prop["type"] != "string" {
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

// rootObjectValid evaluates JSON Schema 2020-12 root object keywords used by
// published tool schemas: required, properties, patternProperties,
// additionalProperties, type, and minLength.
func rootObjectValid(t *testing.T, schema, obj map[string]any) bool {
	t.Helper()
	if req, ok := schema["required"].([]any); ok {
		for _, r := range req {
			name, _ := r.(string)
			if _, present := obj[name]; !present {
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
			if !schemaValueValid(t, key, spec, val) {
				return false
			}
		}
	}
	return true
}

func schemaValueValid(t *testing.T, key string, spec, val any) bool {
	t.Helper()
	switch s := spec.(type) {
	case bool:
		return s
	case map[string]any:
		if typ, ok := s["type"].(string); ok {
			switch typ {
			case "string":
				str, ok := val.(string)
				if !ok {
					return false
				}
				if minLen, ok := s["minLength"].(float64); ok && len([]rune(str)) < int(minLen) {
					return false
				}
			case "boolean":
				if _, ok := val.(bool); !ok {
					return false
				}
			default:
				t.Fatalf("unsupported schema type %q for %s", typ, key)
			}
		}
		return true
	default:
		t.Fatalf("unexpected schema for %s: %v", key, spec)
		return false
	}
}
