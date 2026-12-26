// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Hold both calls at the same cloud operation so each stream has progress
// while the other one is active. The fake ends before creating a VM.
type overlappingCreate struct {
	provisionCloud
	entered chan struct{}
	release chan struct{}
}

func (c *overlappingCreate) CreateVM(ctx context.Context, _ provision.CreateVMRequest) (*provision.VM, error) {
	c.entered <- struct{}{}
	select {
	case <-c.release:
		return nil, errors.New("mock create unavailable")
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func TestBoundHTTPProgressStaysWithTheCall(t *testing.T) {
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	cloud := &overlappingCreate{entered: make(chan struct{}, 2), release: make(chan struct{})}
	s := provisionServer(t, cloud)
	s.SetProjectBound()
	ts := newServerFor(t, NewHTTPHandler(s, HTTPOptions{BearerToken: testToken}))
	defer close(cloud.release)
	type stream struct {
		data []byte
		err  error
	}
	var replies []chan stream
	for _, name := range []string{"fixture-east", "fixture-west"} {
		session := initSession(t, ts)
		body := strings.Replace(progressCall(fmt.Sprintf("%q", name)), `"web"`, fmt.Sprintf("%q", name), 1)
		body = approveHTTP(t, ts, session, body)
		req := mcpRequest(t, t.Context(), ts, http.MethodPost, body, map[string]string{headerSessionID: session, "Accept": "text/event-stream"})
		reply := make(chan stream, 1)
		replies = append(replies, reply)
		go func() {
			resp, err := ts.Client().Do(req)
			if err != nil {
				reply <- stream{err: err}
				return
			}
			defer resp.Body.Close()
			data, err := io.ReadAll(resp.Body)
			reply <- stream{data, err}
		}()
	}
	for range replies {
		select {
		case <-cloud.entered:
		case <-time.After(15 * time.Second):
			t.Fatal("calls did not overlap at the fake cloud")
		}
	}
	// Each waiting call consumes one signal; the deferred close also releases
	// calls on assertion failure.
	for range replies {
		cloud.release <- struct{}{}
	}
	for i, name := range []string{"fixture-east", "fixture-west"} {
		answer := <-replies[i]
		if answer.err != nil {
			t.Fatal(answer.err)
		}
		var stage float64
		var final, ownName bool
		scan := bufio.NewScanner(bytes.NewReader(answer.data))
		for scan.Scan() {
			data, ok := strings.CutPrefix(scan.Text(), "data: ")
			if !ok {
				continue
			}
			var m rpcMessage
			if err := json.Unmarshal([]byte(data), &m); err != nil {
				t.Fatal(err)
			}
			if final {
				t.Fatal("event after final reply")
			}
			if len(m.Result) > 0 {
				final = true
				continue
			}
			other := []string{"fixture-west", "fixture-east"}[i]
			if m.Method != "notifications/progress" || string(m.Params.ProgressToken) != fmt.Sprintf("%q", name) || m.Params.Progress <= stage || m.Params.Message == "" || strings.Contains(m.Params.Message, other) {
				t.Fatalf("%s received another call's progress: %+v", name, m)
			}
			stage = m.Params.Progress
			ownName = ownName || strings.Contains(m.Params.Message, name)
		}
		if scan.Err() != nil || !final || !ownName || stage == 0 {
			t.Errorf("%s missing progress or final result: %s", name, answer.data)
		}
	}
}

type countPolls struct{ requests atomic.Int32 }

func (c *countPolls) RoundTrip(*http.Request) (*http.Response, error) {
	c.requests.Add(1)
	return nil, errors.New("unexpected poll")
}

func TestBoundRefusalHasNoProgressOrPolling(t *testing.T) {
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	old := httpretry.DefaultBase
	cloud := new(countPolls)
	httpretry.DefaultBase = cloud
	t.Cleanup(func() { httpretry.DefaultBase = old })
	for _, transport := range []string{"stdio", "SSE"} {
		for _, body := range []string{
			`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"pg_operation","arguments":{"operation_id":"11111111-2222-4333-8444-555555555555"},"_meta":{"progressToken":"denied"}}}`,
			`{"jsonrpc":"2.0","id":9,"method":"tools/call","params":{"name":"history","arguments":{"project_id":"11111111-2222-4333-8444-555555555555"},"_meta":{"progressToken":"denied"}}}`,
		} {
			s := provisionServer(t, &provisionCloud{})
			s.SetProjectBound()
			var raw string
			if transport == "stdio" {
				var b bytes.Buffer
				if err := s.Run(strings.NewReader(initLine+"\n"+body+"\n"), &b); err != nil {
					t.Fatal(err)
				}
				_, raw, _ = strings.Cut(b.String(), "\n")
			} else {
				ts := httptest.NewServer(NewHTTPHandler(s, HTTPOptions{BearerToken: testToken}))
				t.Cleanup(ts.Close)
				data, err := io.ReadAll(post(t, ts, body, map[string]string{"Accept": "text/event-stream"}).Body)
				if err != nil {
					t.Fatal(err)
				}
				_, raw, _ = strings.Cut(string(data), "data: ")
			}
			var m struct {
				ID     int
				Result struct {
					Content []struct{ Text string }
					IsError bool
				}
			}
			if err := json.Unmarshal([]byte(raw), &m); err != nil || m.ID != 9 || !m.Result.IsError || len(m.Result.Content) != 1 || !strings.Contains(m.Result.Content[0].Text, "CONFIG_INVALID") || cloud.requests.Load() != 0 {
				t.Fatalf("%s refusal: %s (polls %d)", transport, raw, cloud.requests.Load())
			}
		}
	}
}
