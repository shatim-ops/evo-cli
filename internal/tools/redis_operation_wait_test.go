// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/iotest"
	"testing/synctest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// The service sent headers, but the operation or cluster body stalls.
type redisStalledBody struct{ ctx context.Context }

func (b redisStalledBody) Read([]byte) (int, error) {
	<-b.ctx.Done()
	return 0, b.ctx.Err()
}

// The second read can return too late to leave any time for the final
// cluster GET. Even then the first successful read is still available.
func TestRedisOperation_LastPollAfterBothDeadlines(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := apiFakeRegistry(t, &apiFake{})
		const waitSeconds = 5
		resume := time.After((waitSeconds + 1) * time.Second)
		polls := 0
		httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.Method != http.MethodGet || req.URL.Path != "/v1/operations/"+contractID {
				t.Fatalf("unexpected Redis request: %s %s", req.Method, req.URL.Path)
			}
			polls++
			if polls == 1 {
				body := strings.NewReader(`{"id":"` + contractID + `","done":false}`)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(body)}, nil
			}
			<-req.Context().Done()
			<-resume
			return nil, req.Context().Err()
		})
		got, text, failed := callNamed(t, r, "redis_operation", map[string]any{"operation_id": contractID, "wait_seconds": waitSeconds})
		note, _ := got["note"].(string)
		if failed || polls != 2 || got["id"] != contractID || got["done"] != false || got["still_running"] != true ||
			!strings.Contains(note, i18n.T("last check", "последней проверке")) {
			t.Fatalf("lost the last successful poll at the deadline: %s", text)
		}
	})
}

func TestRedisOperation_WaitBoundsSlowHTTPReads(t *testing.T) {
	was := i18n.Lang()
	t.Cleanup(func() { i18n.SetLang(was) })
	for _, lang := range []string{"ru", "en"} {
		t.Run(lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", lang)
			i18n.SetLang(lang)
			for _, stage := range []string{"first poll", "later poll", "resource", "network timeout", "caller cancelled"} {
				t.Run(stage, func(t *testing.T) {
					synctest.Test(t, func(t *testing.T) {
						checkRedisOperationWait(t, stage)
					})
				})
			}
		})
	}
}

func checkRedisOperationWait(t *testing.T, stage string) {
	r := apiFakeRegistry(t, &apiFake{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	const wait = 5 * time.Second
	start := time.Now()
	polls := 0
	httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body io.Reader = redisStalledBody{req.Context()}
		switch req.URL.Path {
		case "/v1/operations/" + contractID:
			polls++
			switch {
			case stage == "resource":
				body = strings.NewReader(`{"id":"` + contractID + `","resource_id":"` + auditUUID + `","done":true}`)
			case stage != "first poll" && polls == 1:
				body = strings.NewReader(`{"id":"` + contractID + `","resource_id":"` + auditUUID + `","done":false}`)
			case stage == "network timeout":
				body = iotest.ErrReader(context.DeadlineExceeded)
			case stage == "caller cancelled":
				cancel()
			}
		case "/v1/clusters/" + auditUUID:
			if stage == "later poll" {
				body = strings.NewReader(`{"status":"DEPLOYING"}`)
			}
		default:
			t.Fatalf("unexpected Redis request: %s", req.URL.Path)
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(body)}, nil
	})
	tool, _ := r.Lookup("redis_operation")
	var progress bytes.Buffer
	ctx = WithCaller(ctx, &Caller{Progress: output.NewWithWriter(&progress, output.ModePlain, false)})
	text, isErr := tool.Handler(ctx, map[string]any{"operation_id": contractID, "wait_seconds": 5})
	m := parseAnswer(t, text)
	if time.Now().After(start.Add(wait)) {
		t.Fatalf("read outlived wait_seconds: took %s, answer %s", time.Since(start), text)
	}
	switch stage {
	case "first poll":
		if !isErr || m["reason"] != "API_UNREACHABLE" || m["done"] != nil || !strings.Contains(m["error"].(string), i18n.T("before the wait expired", "за время ожидания")) {
			t.Fatalf("no operation was read: %s", text)
		}
	case "network timeout", "caller cancelled":
		want := "API_UNREACHABLE"
		if stage == "caller cancelled" {
			want = "INTERRUPTED"
		}
		if !isErr || m["reason"] != want || m["still_running"] != nil {
			t.Fatalf("poll interrupted before wait_seconds: %s", text)
		}
	case "later poll":
		if isErr || polls < 2 || m["id"] != contractID || m["done"] != false || m["still_running"] != true || m["resource_status"] != "DEPLOYING" ||
			!strings.Contains(m["note"].(string), i18n.T("last check", "последней проверке")) {
			t.Fatalf("last successful poll: %s", text)
		}
		if !strings.Contains(progress.String(), i18n.T("running", "выполняется")) || strings.Contains(progress.String(), "done=false") {
			t.Errorf("pending status in progress line: %s", progress.String())
		}
		for _, key := range []string{"id", "done", "resource_id", "resource_status"} {
			if !slices.Contains(stringList(m["_untrusted"]), key) {
				t.Errorf("cloud field %q is missing from _untrusted: %s", key, text)
			}
		}
	case "resource":
		if isErr || m["done"] != true || m["resource_status_error"] != "API_UNREACHABLE" {
			t.Fatalf("terminal operation with an unread cluster: %s", text)
		}
	}
}
