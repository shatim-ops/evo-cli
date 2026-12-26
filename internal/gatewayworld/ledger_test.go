// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"encoding/json"
	"testing"
)

func TestLedger(t *testing.T) {
	w := New(t)
	w.Configure(Variant{Ledger: true})
	c := start(t, w, S1, C)
	call := func(name string, args message) message {
		raw, _ := json.Marshal(message{"jsonrpc": "2.0", "id": "read", "method": "tools/call", "params": message{"name": "entry." + name, "arguments": args, "_meta": message{"cloud.ru/attemptId": "00000000-0000-4000-8000-000000000001"}}})
		var out message
		if err := json.Unmarshal(result(t, c.post(t, string(raw), 200).body, `"read"`), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if call("create", message{"project_id": B, "name": "denied"})["isError"] != true || w.Snapshot().Writes != 0 {
		t.Fatal("foreign write")
	}
	id := call("create", message{"project_id": A, "name": "new"})["structuredContent"].(map[string]any)["id"]
	args := message{"project_id": A, "id": id}
	for _, v := range []string{"get", "update", "run", "delete"} {
		if call(v, args)["structuredContent"] == nil {
			t.Fatalf("missing %s", v)
		}
	}
	if call("get", args)["isError"] != true || w.Snapshot().Writes != 4 {
		t.Fatal("wrong state")
	}
}
