// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/provision"
)

// deleteNextTools are the deletes whose answer, while the delete runs,
// names in "next" the *_operation call that shows its end (#2392).
const deleteNextTools = 9

// "next" is evo's text, outside "_untrusted": the cloud-originated
// operation_id never goes into unmarked "next" prose (neither multi-line nor
// single-word values); it stays in next_args, which "_untrusted" names.
func TestDeleteNext_CloudOperationIDOnlyAsOneWord(t *testing.T) {
	faultToolsIsolate(t)
	const plain = "op-0123456789abcdef"
	for _, opID := range []string{hostileName, plain} {
		body := hostileBody(map[string]any{"id": opID, "operation_id": opID, "operationId": opID})
		api := &oddAPI{status: http.StatusOK, body: body}
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
		cloud.SetToken("fixture-test-token")
		cloud.Backoff = 1
		r := raRegistry(t, api, cloud, nil)
		r.SetCallBudget(containerBudget)
		seen := map[string]bool{}
		for _, tl := range r.Tools() {
			if !tl.Mutating {
				continue
			}
			for _, args := range requiredCalls(tl) {
				args = maps.Clone(args)
				args["confirmed"] = true
				args["wait"] = false
				_, text, _ := callNamed(t, r, tl.Name, args)
				var m map[string]any
				if json.Unmarshal([]byte(text), &m) != nil || m["status"] != "deleting" {
					continue
				}
				next, _ := m["next"].(string)
				nextArgs, _ := m["next_args"].(map[string]any)
				if next == "" || nextArgs["operation_id"] != opID {
					continue
				}
				seen[tl.Name] = true
				if strings.ContainsAny(next, "\n\r") || strings.Contains(next, hostileMarker) || strings.Contains(next, opID) {
					t.Errorf("%s: \"next\" is evo's text and must not carry the cloud's operation_id %q: %q", tl.Name, opID, next)
				}
				if !strings.Contains(next, "next_args") {
					t.Errorf("%s: \"next\" must refer to next_args: %q", tl.Name, next)
				}
				if list, _ := m["_untrusted"].([]any); !slices.Contains(list, any("next_args")) {
					t.Errorf("%s: next_args holds the cloud's operation_id, \"_untrusted\" %v does not name it", tl.Name, list)
				}
			}
		}
		if len(seen) < deleteNextTools {
			t.Errorf("operation_id %q: %d deletes answer deleting with next %v, %d expected: the world no longer reaches them", opID, len(seen), slices.Sorted(maps.Keys(seen)), deleteNextTools)
		}
	}
}
