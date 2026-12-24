// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestDecodeSurrogates_HTTPBatch(t *testing.T) {
	ts, h := newHTTPTest(t, HTTPOptions{BearerToken: testToken})
	h.srv.handlers["status"] = func(_ context.Context, args map[string]any) (string, bool) {
		if args["value"] != "😀\\ud800" {
			t.Error("unexpected or altered value reached the handler")
		}
		return `{"ok":true}`, false
	}
	const batch = `[
		{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"status","arguments":{"value":"\uDFFF"}}},
		{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"status","arguments":{"value":"\uD83D\ude00\\ud800"}}},
		{"jsonrpc":"2.0","id":"\ud800","method":"ping"}
	]`
	resp := post(t, ts, batch, nil)
	var replies []map[string]any
	decodeBody(t, resp, &replies)
	if resp.StatusCode != http.StatusOK || len(replies) != 3 {
		t.Fatal("want one HTTP batch with three replies")
	}
	if m, isErr := decodeToolResult(t, replies[0]); !isErr || m["reason"] != "USAGE" || replies[0]["id"] != float64(1) {
		t.Error("unpaired surrogate in arguments must give USAGE")
	}
	if m, isErr := decodeToolResult(t, replies[1]); isErr || m["ok"] != true {
		t.Error("valid surrogate pair or escaped backslash refused")
	}
	if replies[2]["id"] != nil || rpcCode(replies[2]) != codeParseError {
		t.Error("invalid request ID must not be echoed")
	}
}

// A tools/call whose arguments cannot be decoded, or that names arguments
// the tool does not take, is refused without the caller's text: a number
// out of range is quoted by encoding/json (Астра, #2384), a key may be a
// value in the wrong place (Астра, #2386). Both transports share this
// handler.
func TestToolCall_RefusalDoesNotRepeatTheArguments(t *testing.T) {
	const digits = "27183650904512"
	big := "1" + strings.Repeat("0", 323) + digits
	for name, args := range map[string]string{
		"exponent out of range": `{"path":"synthetic","value":` + digits + `e999}`,
		"decimal out of range":  `{"path":"synthetic","value":` + big + `}`,
		"unknown key":           `{"path":"synthetic","s3cr3tKey` + digits + `":"x"}`,
	} {
		s := newTestServer(t)
		out := &bytes.Buffer{}
		req := `{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"secret_create","arguments":` + args + `}}`
		if err := s.Run(strings.NewReader(initLine+"\n"+req+"\n"), out); err != nil {
			t.Fatal(err)
		}
		_, answer, _ := strings.Cut(out.String(), "\n")
		if !strings.Contains(answer, `"id":7`) {
			t.Fatalf("%s: no answer: %s", name, out.String())
		}
		if strings.Contains(answer, digits) || strings.Contains(answer, "s3cr3t") {
			t.Errorf("%s: the refusal repeats the arguments: %s", name, answer)
		}
	}
}
