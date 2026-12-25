// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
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
func checkRPCValue(d *json.Decoder, secret string, depth int) bool {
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
			if err != nil || !ok || seen[k] || !safeText(k) || strings.Contains(k, secret) {
				return false
			}
			seen[k] = true
			if !checkRPCValue(d, secret, depth+1) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim('}')
	case json.Delim('['):
		for d.More() {
			if !checkRPCValue(d, secret, depth+1) {
				return false
			}
		}
		end, err := d.Token()
		return err == nil && end == json.Delim(']')
	default:
		str, ok := tok.(string)
		return !ok || !strings.Contains(str, secret)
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

func rpcResult(data []byte, id int, secret string) (objectMap, error) {
	d := json.NewDecoder(bytes.NewReader(data))
	d.UseNumber()
	if !utf8.Valid(data) || bytes.Contains(data, []byte(secret)) || !checkRPCValue(d, secret, 0) {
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
	if msg["method"] != nil || string(msg["id"]) != strconv.Itoa(id) || result == nil {
		return nil, errJSON
	}
	return result, nil
}

func readRPC(r io.Reader, sse bool, id int, secret string) (objectMap, error) {
	if !sse {
		data, err := readDocument(r, maxReplyBytes)
		if err != nil {
			return nil, err
		}
		result, err := rpcResult(data, id, secret)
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
		result, err := rpcResult(event.Bytes(), id, secret)
		if err != nil || result != nil {
			return result, err
		}
		event.Reset()
	}
}

// Only the required input names bind a live operation. Extra optional
// properties, annotations and the provider's output schema grant nothing.
func matchesInputs(raw []byte) bool {
	schema := asObject(raw)
	var required []string
	if stringField(schema["type"]) != "object" || json.Unmarshal(schema["required"], &required) != nil || len(required) != 2 {
		return false
	}
	a, b := required[0], required[1]
	return a == "id" && b == "project_id" || a == "project_id" && b == "id"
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
				valid = matchesInputs(tool["inputSchema"])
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
		if IsNotFoundOrHidden(string(flag) == "true", map[string]any{"cloud.ru/objectStatus": status}, present) {
			return nil, errAbsent
		}
		return nil, errObject
	}
	return op.ProjectResponse(args, data)
}
