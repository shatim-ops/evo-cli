// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxReplyBytes  = 1 << 20
	maxEvents      = 64
	maxPages       = 16
	maxDepth       = 64
	maxCursorBytes = 4096
)

type objectMap map[string]json.RawMessage

// Keep exact key spelling and original bytes until the profile validates
// structuredContent. Even discarded text, metadata and notifications may
// contain duplicates or an escaped copy of the credential.
func reflects(value string, secrets []string) bool {
	for _, secret := range secrets {
		if secret != "" && (value == secret || len(secret) >= 8 && strings.Contains(value, secret)) {
			return true
		}
	}
	return false
}

type responseGuard struct {
	token   string
	secrets []string
}

func (g responseGuard) contains(s string) bool {
	return g.token != "" && strings.Contains(s, g.token) || reflects(s, g.secrets)
}

func (g responseGuard) checkResponseValue(d *json.Decoder, depth int, expectedID json.Number) bool {
	if depth > maxDepth {
		return false
	}
	tok, err := d.Token()
	if err != nil {
		return false
	}
	switch tok {
	case json.Delim('{'):
		seen := map[string]bool{}
		for d.More() {
			key, err := d.Token()
			k, ok := key.(string)
			if err != nil || !ok || seen[k] || !safeText(k) || g.contains(k) {
				return false
			}
			seen[k] = true
			if depth == 0 && k == "id" && expectedID != "" {
				// Only the exact integer issued by this client is correlation
				// data. Nested IDs and every key remain provider-controlled.
				id, err := d.Token()
				if err != nil || id != expectedID {
					return false
				}
				continue
			}
			if !g.checkResponseValue(d, depth+1, expectedID) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		for d.More() {
			if !g.checkResponseValue(d, depth+1, expectedID) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	default:
		switch v := tok.(type) {
		case string:
			return !g.contains(v)
		case json.Number:
			return !g.contains(v.String())
		case bool:
			return !g.contains(strconv.FormatBool(v))
		default:
			return true
		}
	}
}

func asObject(data []byte) objectMap {
	var v objectMap
	if json.Unmarshal(data, &v) != nil {
		return nil
	}
	return v
}

func stringField(data []byte) string {
	var s string
	_ = json.Unmarshal(data, &s)
	return s
}

func (g responseGuard) rpcResult(data []byte, id int) (objectMap, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if !utf8.Valid(data) || g.token != "" && bytes.Contains(data, []byte(g.token)) || !g.checkResponseValue(d, 0, json.Number(strconv.Itoa(id))) {
		return nil, errJSON
	}
	msg := asObject(data)
	if stringField(msg["jsonrpc"]) != "2.0" || msg["error"] != nil {
		return nil, errJSON
	}
	if msg["id"] == nil && msg["result"] == nil && stringField(msg["method"]) == "notifications/tools/list_changed" {
		return nil, nil
	}
	result := asObject(msg["result"])
	if msg["method"] != nil || msg["id"] == nil || result == nil {
		return nil, errJSON
	}
	return result, nil
}

// The original contract rejects even short token substrings and classifies
// failures while reading a response body as malformed responses.
func readRPC(r io.Reader, sse bool, id int, token string) (objectMap, error) {
	result, err := responseGuard{token: token}.readRPC(r, sse, id)
	if err == errNetwork {
		err = errJSON
	}
	return result, err
}

func (g responseGuard) readRPC(r io.Reader, sse bool, id int) (objectMap, error) {
	if !sse {
		data, err := io.ReadAll(io.LimitReader(r, maxReplyBytes+1))
		if err != nil {
			return nil, errNetwork
		}
		if len(data) > maxReplyBytes {
			return nil, errSize
		}
		result, err := g.rpcResult(data, id)
		if result == nil {
			return nil, errJSON
		}
		return result, err
	}
	// Stop at the correlated result, without waiting for the server to
	// close a stream. The limit includes comments, separators and newlines.
	reader := bufio.NewReader(io.LimitReader(r, maxReplyBytes+1))
	var event bytes.Buffer
	events, used := 0, 0
	for {
		line, err := reader.ReadBytes('\n')
		used += len(line)
		if used > maxReplyBytes {
			return nil, errSize
		}
		if err != nil && err != io.EOF {
			return nil, errNetwork
		}
		if err != nil {
			return nil, errJSON
		}
		if used == len(line) {
			line = bytes.TrimPrefix(line, []byte("\xef\xbb\xbf"))
		}
		line = bytes.TrimSuffix(bytes.TrimSuffix(line, []byte("\n")), []byte("\r"))
		if len(line) != 0 {
			if v, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				event.Write(bytes.TrimPrefix(v, []byte(" ")))
				event.WriteByte('\n')
			}
			continue
		}
		if event.Len() == 0 {
			continue
		}
		events++
		if events > maxEvents {
			return nil, errSize
		}
		result, err := g.rpcResult(event.Bytes(), id)
		if err != nil || result != nil {
			return result, err
		}
		event.Reset()
	}
}

// Preserve the required-name binding for old reads. New profiles also
// bind the advertised properties and their types. Descriptions and
// provider annotations never supply any local rules.
func (op Operation) matchesInputs(raw []byte) bool {
	schema := asObject(raw)
	var required []string
	expected := op.ProviderInputSchema()
	if stringField(schema["type"]) != "object" || json.Unmarshal(schema["required"], &required) != nil {
		return false
	}
	slices.Sort(required)
	slices.Sort(expected.Required)
	if !slices.Equal(required, expected.Required) {
		return false
	}
	if op.Profile == getProfile || op.Profile == "" {
		return true
	}
	props := asObject(schema["properties"])
	if len(props) != len(expected.Properties) {
		return false
	}
	for k, want := range expected.Properties {
		prop := asObject(props[k])
		if stringField(prop["type"]) != want.Type {
			return false
		}
		if want.Items != nil && stringField(asObject(prop["items"])["type"]) != want.Items.Type {
			return false
		}
	}
	return true
}

func (s *session) discover(operations []Operation, target string) error {
	names := make(map[string]int)
	cursors := map[string]bool{}
	params := map[string]string{}
	valid := false
	for range maxPages {
		page, err := s.post("tools/list", params)
		if err != nil {
			return err
		}
		var list []objectMap
		if json.Unmarshal(page["tools"], &list) != nil || list == nil {
			return errJSON
		}
		for _, tool := range list {
			name := stringField(tool["name"])
			if name == "" {
				return errJSON
			}
			names[name]++
			if name == target {
				for _, op := range operations {
					if op.UpstreamName == name {
						valid = op.matchesInputs(tool["inputSchema"])
					}
				}
			}
		}
		if page["nextCursor"] == nil {
			for _, op := range operations {
				if names[op.UpstreamName] != 1 {
					return errBinding
				}
			}
			if !valid {
				return errOperation
			}
			return nil
		}
		cursor := stringField(page["nextCursor"])
		if cursor == "" || len(cursor) > maxCursorBytes || cursors[cursor] {
			return errJSON
		}
		cursors[cursor] = true
		params["cursor"] = cursor
	}
	return errSize
}

func (op Operation) projectResult(args map[string]any, result objectMap) (map[string]any, error) {
	data, present := result["structuredContent"]
	if flag := result["isError"]; flag != nil && string(flag) != "false" {
		meta := asObject(result["_meta"])
		status := stringField(meta["cloud.ru/objectStatus"])
		if op.Profile == mutationProfile {
			if string(flag) != "true" || present {
				return nil, errObject
			}
			if len(meta) == 1 && status == NotFoundOrHidden {
				return nil, errAbsent
			}
			if len(meta) == 2 && stringField(meta["cloud.ru/outcome"]) == "rejected_before_effect" {
				switch stringField(meta["cloud.ru/reason"]) {
				case "invalid", "conflict":
					return nil, errRefused
				case "forbidden":
					return nil, errForbidden
				case "rate_limited":
					return nil, errRate
				}
			}
			return nil, errObject
		}
		if IsNotFoundOrHidden(string(flag) == "true", map[string]any{"cloud.ru/objectStatus": status}, present) {
			return nil, errAbsent
		}
		return nil, errObject
	}
	return op.ProjectResponse(args, data)
}
