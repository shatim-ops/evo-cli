// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package pager

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestAll_FollowsTokenUntilEmpty(t *testing.T) {
	var got []string
	err := All("things", func(token string) (string, error) {
		got = append(got, token)
		switch token {
		case "":
			return "p2", nil
		case "p2":
			return "p3", nil
		}
		return "", nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Join(got, ",") != ",p2,p3" {
		t.Fatalf("tokens sent: %q", got)
	}
}

// A server that answers the same token again would loop forever, and
// where its list ends is not known: an error after three requests, not a
// list that ends there (break r4, R4-6; it was the end of the list before).
func TestAll_RepeatedTokenIsError(t *testing.T) {
	calls := 0
	err := All("things", func(token string) (string, error) {
		calls++
		if token == "" {
			return "a", nil
		}
		if token == "a" {
			return "b", nil
		}
		return "a", nil // back to a token already followed
	})
	var ce *clierrors.CLIError
	if !errors.As(err, &ce) || ce.Code != clierrors.CodeAPIError ||
		!strings.HasPrefix(ce.Message, "things: ") || !strings.Contains(ce.Message, `"a"`) {
		t.Fatalf("err = %v", err)
	}
	if calls != 3 {
		t.Fatalf("calls = %d, want 3", calls)
	}
}

// StopOnRepeat keeps the end on a repeated token for a tail read that
// reports a cut itself (containerapp.Logs).
func TestUpto_StopOnRepeat(t *testing.T) {
	calls := 0
	more, err := Upto(10, func(string) (string, error) {
		calls++
		return "same", nil
	}, StopOnRepeat)
	if err != nil || more || calls != 2 {
		t.Fatalf("more = %v, err = %v, calls = %d", more, err, calls)
	}
}

// The page's own error keeps its text: no list name in front of it.
func TestAll_FetchErrorNotRenamed(t *testing.T) {
	boom := clierrors.New(clierrors.CodeNotFound, "gone", "")
	err := All("things", func(string) (string, error) { return "", boom })
	if err != boom {
		t.Fatalf("err = %v", err)
	}
}

func TestAll_ErrorPastMaxPages(t *testing.T) {
	calls := 0
	err := All("things", func(string) (string, error) {
		calls++
		return strconv.Itoa(calls), nil // a new token every time
	})
	var ce *clierrors.CLIError
	if !errors.As(err, &ce) || ce.Code != clierrors.CodeAPIError || !strings.HasPrefix(ce.Message, "things: ") || !strings.Contains(ce.Message, strconv.Itoa(MaxPages)) {
		t.Fatalf("err = %v", err)
	}
	if calls != MaxPages {
		t.Fatalf("calls = %d, want %d", calls, MaxPages)
	}
}

func TestAll_FetchErrorStops(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	err := All("things", func(string) (string, error) {
		calls++
		if calls == 2 {
			return "", boom
		}
		return "next", nil
	})
	if !errors.Is(err, boom) || calls != 2 {
		t.Fatalf("err = %v, calls = %d", err, calls)
	}
}

func TestUpto_ReportsMore(t *testing.T) {
	calls := 0
	more, err := Upto(3, func(string) (string, error) {
		calls++
		return strconv.Itoa(calls), nil // a new token every time
	})
	if err != nil || !more || calls != 3 {
		t.Fatalf("more = %v, err = %v, calls = %d", more, err, calls)
	}
	more, err = Upto(3, func(token string) (string, error) {
		if token == "" {
			return "a", nil
		}
		return "", nil
	})
	if err != nil || more {
		t.Fatalf("complete list: more = %v, err = %v", more, err)
	}
}

// IAM-10 (acceptance B-5, 06.11): past its last item the Organization API
// answers empty pages, each with a new non-empty token, and a reader of
// All stopped only at the bound — evo login answered «too many pages» to
// every person. AllUntilEmpty ends the list at a page without items, the
// first one too (an empty list); All, the reader of every other list,
// still follows the token.
func TestAllUntilEmpty_AnEmptyPageEndsTheList(t *testing.T) {
	read := func(pages []int) (items, calls int, err error) {
		err = AllUntilEmpty("organization: customers", 10, func(token string) (string, int, error) {
			n := 0
			if calls < len(pages) {
				n = pages[calls]
			}
			calls++
			items += n
			return "t" + strconv.Itoa(calls), n, nil
		})
		return
	}
	if items, calls, err := read([]int{1, 1}); err != nil || items != 2 || calls != 3 {
		t.Errorf("items then empty pages: %d items after %d requests, err %v; want 2 after 3", items, calls, err)
	}
	if items, calls, err := read(nil); err != nil || items != 0 || calls != 1 {
		t.Errorf("an empty first page: %d items after %d requests, err %v; want an empty list after 1", items, calls, err)
	}

	calls := 0
	err := All("things", func(token string) (string, error) {
		calls++
		return "t" + strconv.Itoa(calls), nil
	})
	if err == nil || calls != MaxPages {
		t.Errorf("All: %d requests, err %v — an empty page is not the end for every list", calls, err)
	}
}

// IAM-10, «Риск» to the blocker of B-5 (axis 3): «an empty page ends the
// list» is the Organization API's alone (AllUntilEmpty). Every other list
// read by All goes on past an empty page that names a next token: its rest
// is read, not cut with exit 0.
func TestAll_EmptyPageMidListIsNotTheEnd(t *testing.T) {
	var got []string
	pages := map[string]struct {
		items []string
		next  string
	}{
		"":   {[]string{"a"}, "t1"},
		"t1": {nil, "t2"}, // empty, the list goes on
		"t2": {[]string{"b"}, ""},
	}
	err := All("things", func(token string) (string, error) {
		p := pages[token]
		got = append(got, p.items...)
		return p.next, nil
	})
	if err != nil || strings.Join(got, ",") != "a,b" {
		t.Fatalf("got %q, err %v; want a,b — All stopped at the empty page and cut the list", got, err)
	}
}

func TestItemProgress_PreservesPartialOverlapAndUnknownKeys(t *testing.T) {
	var progress ItemProgress
	ids := func(ids ...string) []map[string]any {
		var rows []map[string]any
		for _, id := range ids {
			rows = append(rows, map[string]any{"id": id})
		}
		return rows
	}
	for _, page := range []struct {
		token string
		rows  []map[string]any
	}{
		{"1", ids("old")}, {"2", nil}, {"3", ids("old", "new")}, {"4", ids("new", "")},
	} {
		if err := CheckProgress(&progress, page.rows, page.token, ObjectID); err != nil {
			t.Fatal(err)
		}
	}
	err := CheckProgress(&progress, ids("new", "old"), "5", ObjectID)
	if !errors.Is(err, errIncomplete) {
		t.Fatalf("fresh token with no new IDs: %v", err)
	}
}

func TestItemProgress_TerminalOverlapChecksEquivalenceAndRejectsContinuation(t *testing.T) {
	sameVal := func(a, b map[string]any) bool { return a["v"] == b["v"] }

	t.Run("terminal_equivalent_allowed", func(t *testing.T) {
		var progress ItemProgress
		if err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "a", "v": 1}}, "p2", ObjectID, sameVal); err != nil {
			t.Fatal(err)
		}
		if err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "a", "v": 1}}, "", ObjectID, sameVal); err != nil {
			t.Fatalf("terminal equivalent duplicate should succeed: %v", err)
		}
	})

	t.Run("terminal_conflict_rejected", func(t *testing.T) {
		var progress ItemProgress
		if err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "a", "v": 1}}, "p2", ObjectID, sameVal); err != nil {
			t.Fatal(err)
		}
		err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "a", "v": 2}}, "", ObjectID, sameVal)
		if !errors.Is(err, errIncomplete) {
			t.Fatalf("terminal conflicting duplicate should fail with incomplete: %v", err)
		}
	})

	t.Run("non_terminal_duplicate_rejected", func(t *testing.T) {
		var progress ItemProgress
		if err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "a", "v": 1}}, "p2", ObjectID, sameVal); err != nil {
			t.Fatal(err)
		}
		err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "a", "v": 1}}, "p3", ObjectID, sameVal)
		if !errors.Is(err, errIncomplete) {
			t.Fatalf("continuation page with no new IDs should fail with incomplete: %v", err)
		}
	})

	t.Run("repeated_token_rejected", func(t *testing.T) {
		var progress ItemProgress
		if err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "a", "v": 1}}, "p2", ObjectID, sameVal); err != nil {
			t.Fatal(err)
		}
		err := CheckProgressAllowTerminalOverlap(&progress, []map[string]any{{"id": "b", "v": 2}}, "p2", ObjectID, sameVal)
		if !errors.Is(err, errIncomplete) {
			t.Fatalf("repeated page token should fail with incomplete: %v", err)
		}
	})
}

func TestNamedKeepsParseContextAndCause(t *testing.T) {
	cause := Incomplete("null page")
	err := Named("service: clusters", fmt.Errorf("parse clusters: %w", cause))
	if !strings.Contains(err.Error(), "service: clusters: parse clusters:") || !errors.Is(err, cause) {
		t.Fatalf("lost parse context or cause: %v", err)
	}
	var coded *clierrors.CLIError
	if !errors.As(err, &coded) || coded.Code != cause.Code || coded.Hint != cause.Hint {
		t.Fatalf("lost reason or hint: %v", err)
	}
}

func TestIncompleteWithCause_PreservesIncompleteAndCloudError(t *testing.T) {
	cloud := &clierrors.CloudError{Service: "s3", Status: 404, Body: "page not found"}
	err := IncompleteWithCause("S3 returned 404 on a continuation page", cloud)
	if !IsIncomplete(err) {
		t.Fatalf("IsIncomplete(err) = false, want true (%v)", err)
	}
	if got := clierrors.Reason(err); got != clierrors.CodeAPIError {
		t.Fatalf("Reason(err) = %q, want %q", got, clierrors.CodeAPIError)
	}
	if got := clierrors.ExitCode(err); got != clierrors.ExitAPI {
		t.Fatalf("ExitCode(err) = %d, want %d", got, clierrors.ExitAPI)
	}
	var ce *clierrors.CloudError
	if !errors.As(err, &ce) || ce.Status != 404 || ce.Service != "s3" {
		t.Fatalf("errors.As(*CloudError) = %+v, want s3/404", ce)
	}
	named := Named("s3: list objects", err)
	if !IsIncomplete(named) || !errors.As(named, &ce) || ce.Status != 404 {
		t.Fatalf("Named lost IsIncomplete or CloudError: %v", named)
	}
}
