// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestVMHistorySecondPage(t *testing.T) {
	for _, scenario := range []string{"complete", "forbidden", "repeat", "early_empty", "foreign", "null_item"} {
		t.Run(scenario, func(t *testing.T) {
			vm, first, second := faultID(21), faultID(22), faultID(23)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				if r.Method != "GET" || r.URL.Path != "/api/v1/tasks" || q.Get("project_id") != faultProject || q.Get("entity_id") != vm {
					t.Errorf("unexpected %s %s", r.Method, r.URL)
					http.NotFound(w, r)
					return
				}
				task, entity := first, vm
				page := 0
				switch q.Get("offset") {
				case "0", "":
				case "1":
					page = 1
					task = second
					switch scenario {
					case "forbidden":
						w.WriteHeader(403)
						return
					case "repeat":
						task = first
					case "foreign":
						entity = faultID(24)
					}
				default:
					t.Errorf("unexpected offset %s", q.Get("offset"))
					http.NotFound(w, r)
					return
				}
				rows := []map[string]any{{"id": task, "name": "Create VM", "entity_id": entity, "entity_type": "vm", "created_time": "2026-11-21T05:53:30Z", "status": "complete", "user_email": "private@example.invalid"}}
				if scenario == "early_empty" && page == 1 {
					rows = []map[string]any{}
				}
				if scenario == "null_item" && page == 1 {
					rows[0] = nil
				}
				json.NewEncoder(w).Encode(map[string]any{"items": rows, "total": 2, "offset": page, "limit": 1})
			}))
			defer srv.Close()
			dir := t.TempDir()
			reg := New(func(map[string]any) (*engine.Engine, error) {
				adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
				return &engine.Engine{StateDir: dir, Config: config.Config{ProjectID: faultProject}, Auth: staticToken{}, Cloud: adapter, Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false)}, nil
			})
			reg.SetStateDir(dir)
			if _, ok := reg.Lookup("vm_history"); !ok {
				t.Fatal("vm_history is absent from the registry")
			}
			m, body, isErr := callNamed(t, reg, "vm_history", map[string]any{"vm_id": vm})
			if strings.Contains(body, "private@example.invalid") || !strings.Contains(body, first) {
				t.Fatalf("unexpected visible rows: %s", body)
			}
			if scenario == "forbidden" && (m["http_status"] != float64(403) || m["access_denied"] != true) {
				t.Fatalf("403 lost its structured denial: %s", body)
			}
			if scenario == "complete" {
				if isErr || !strings.Contains(body, second) {
					t.Fatalf("missing successful second page: %s", body)
				}
			} else if m["partial"] != true || strings.Contains(body, second) {
				t.Fatalf("invalid page must leave an explicit partial result: %s", body)
			}
		})
	}
}

// The OpenAPI page requires items and total. Only an actual empty array
// with total=0 establishes an empty selection.
func TestVMHistoryPageShape(t *testing.T) {
	for _, c := range []struct {
		body  string
		valid bool
	}{
		{`{"items":[],"total":0}`, true},
		{`null`, false},
		{`{}`, false},
		{`{"items":null,"total":0}`, false},
		{`{"items":[]}`, false},
		{`{"items":[],"total":-1}`, false},
		{`{"items":[],"total":0,"limit":0}`, false},
		{`{"items":[],"total":0,"offset":1}`, false},
		{`{"items":[],"total":0,"limit":101}`, false},
	} {
		var p *provision.VMTaskPage
		if err := json.Unmarshal([]byte(c.body), &p); err != nil {
			t.Fatal(err)
		}
		if got := validTaskPage(p, 0, 100, -1); got != c.valid {
			t.Errorf("%s: valid=%v, want %v", c.body, got, c.valid)
		}
	}
}

type vmHistoryRTFunc func(*http.Request) (*http.Response, error)

func (f vmHistoryRTFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type blockingToken struct{}

func (blockingToken) Token(ctx context.Context) (auth.Token, error) {
	<-ctx.Done()
	return auth.Token{}, ctx.Err()
}

func TestVMHistoryCallBudget(t *testing.T) {
	vm, first, second := faultID(31), faultID(32), faultID(33)

	t.Run("expired before first page makes zero GETs", func(t *testing.T) {
		var gets atomic.Int32
		client := &http.Client{Transport: vmHistoryRTFunc(func(r *http.Request) (*http.Response, error) {
			gets.Add(1)
			return nil, fmt.Errorf("unexpected GET %s", r.URL)
		})}
		dir := t.TempDir()
		reg := New(func(map[string]any) (*engine.Engine, error) {
			adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
			return &engine.Engine{
				StateDir: dir,
				Config:   config.Config{ProjectID: faultProject},
				Auth:     blockingToken{},
				Cloud:    adapter,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
			}, nil
		})
		reg.SetStateDir(dir)
		reg.SetCallBudget(worldBudget)

		var isErr bool
		m, text := callWithin(t, func(ctx context.Context) (string, bool) {
			var body string
			body, isErr = reg.handlers["vm_history"](ctx, map[string]any{"vm_id": vm})
			return body, isErr
		}, worldBudget+readsPastBudget)

		if !isErr || gets.Load() != 0 {
			t.Fatalf("isErr=%v gets=%d body=%s, want error with 0 GETs", isErr, gets.Load(), text)
		}
		if m["reason"] != clierrors.CodeAPIUnreachable {
			t.Fatalf("reason=%v, want %s: %s", m["reason"], clierrors.CodeAPIUnreachable, text)
		}
	})

	t.Run("expired during second page preserves verified prefix and stops pagination", func(t *testing.T) {
		var gets atomic.Int32
		client := &http.Client{Transport: vmHistoryRTFunc(func(r *http.Request) (*http.Response, error) {
			n := gets.Add(1)
			offset := r.URL.Query().Get("offset")
			if n == 1 && (offset == "0" || offset == "") {
				body := fmt.Sprintf(`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Create VM","status":"complete","created_time":"2026-11-21T05:53:30Z","user_email":"canary-budget@example.invalid"}],"total":3,"offset":0,"limit":1}`, first, vm)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			}
			<-r.Context().Done()
			return nil, r.Context().Err()
		})}
		dir := t.TempDir()
		reg := New(func(map[string]any) (*engine.Engine, error) {
			adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
			return &engine.Engine{
				StateDir: dir,
				Config:   config.Config{ProjectID: faultProject},
				Auth:     staticToken{},
				Cloud:    adapter,
				Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
			}, nil
		})
		reg.SetStateDir(dir)
		reg.SetCallBudget(worldBudget)

		var isErr bool
		m, text := callWithin(t, func(ctx context.Context) (string, bool) {
			var body string
			body, isErr = reg.handlers["vm_history"](ctx, map[string]any{"vm_id": vm})
			return body, isErr
		}, worldBudget+readsPastBudget)

		if !isErr || m["partial"] != true || m["count"] != float64(1) || !strings.Contains(text, first) || strings.Contains(text, second) {
			t.Fatalf("unexpected partial budget answer: isErr=%v body=%s", isErr, text)
		}
		if m["reason"] != clierrors.CodeAPIUnreachable {
			t.Fatalf("reason=%v, want %s: %s", m["reason"], clierrors.CodeAPIUnreachable, text)
		}
		if strings.Contains(text, "canary-budget") {
			t.Fatalf("leaked canary in partial budget answer: %s", text)
		}
		if got := gets.Load(); got != 2 {
			t.Fatalf("GET count=%d, want 2 (no further pages after budget expiry)", got)
		}
	})
}

func TestVMHistoryCancelAfterHeaders(t *testing.T) {
	vm, first := faultID(41), faultID(42)
	const canary = "cancel-body-canary"

	for _, pageToCancel := range []int{1, 2} {
		t.Run(fmt.Sprintf("page_%d", pageToCancel), func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			started := make(chan struct{})
			var gets atomic.Int32
			client := &http.Client{Transport: vmHistoryRTFunc(func(r *http.Request) (*http.Response, error) {
				n := int(gets.Add(1))
				if n < pageToCancel {
					body := fmt.Sprintf(`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Create VM","status":"complete","created_time":"2026-11-21T05:53:30Z","user_email":%q}],"total":2,"offset":0,"limit":1}`, first, vm, canary)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}
				pr, pw := io.Pipe()
				go func() {
					defer pw.Close()
					_, _ = io.WriteString(pw, `{"items":[{"user_email":"`+canary+`",`)
					close(started)
					<-r.Context().Done()
					_ = pw.CloseWithError(r.Context().Err())
				}()
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: pr, Request: r}, nil
			})}
			dir := t.TempDir()
			reg := New(func(map[string]any) (*engine.Engine, error) {
				adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
				return &engine.Engine{
					StateDir: dir,
					Config:   config.Config{ProjectID: faultProject},
					Auth:     staticToken{},
					Cloud:    adapter,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
				}, nil
			})
			reg.SetStateDir(dir)

			go func() {
				<-started
				cancel()
			}()

			body, isErr := reg.handlers["vm_history"](ctx, map[string]any{"vm_id": vm})
			var m map[string]any
			if err := json.Unmarshal([]byte(body), &m); err != nil {
				t.Fatalf("invalid JSON %q: %v", body, err)
			}
			if !isErr || m["reason"] != clierrors.ReasonInterrupted {
				t.Fatalf("isErr=%v reason=%v body=%s, want INTERRUPTED", isErr, m["reason"], body)
			}
			if strings.Contains(body, "unexpected format") || strings.Contains(body, canary) {
				t.Fatalf("wrong classification or leaked body: %s", body)
			}
			if pageToCancel == 1 {
				if m["partial"] == true || strings.Contains(body, first) {
					t.Fatalf("page 1 cancel should not carry rows: %s", body)
				}
			} else {
				if m["partial"] != true || m["count"] != float64(1) || !strings.Contains(body, first) {
					t.Fatalf("page 2 cancel lost verified prefix: %s", body)
				}
			}
		})
	}
}

type manualDeadlineCtx struct {
	context.Context
	done chan struct{}
	once sync.Once
}

func newManualDeadlineCtx(parent context.Context) *manualDeadlineCtx {
	return &manualDeadlineCtx{Context: parent, done: make(chan struct{})}
}

func (c *manualDeadlineCtx) Done() <-chan struct{} { return c.done }

func (c *manualDeadlineCtx) Err() error {
	select {
	case <-c.done:
		return context.DeadlineExceeded
	default:
		return nil
	}
}

func (c *manualDeadlineCtx) expire() { c.once.Do(func() { close(c.done) }) }

// D69: an external caller context.DeadlineExceeded after HTTP 200 headers must
// report API_UNREACHABLE (not INTERRUPTED or malformed JSON) and preserve
// verified rows from earlier pages.
func TestD69_VMHistoryExternalDeadlineAfterHeaders(t *testing.T) {
	vm, first := faultID(45), faultID(46)
	const canary = "deadline-body-canary"

	for _, pageToExpire := range []int{1, 2} {
		t.Run(fmt.Sprintf("page_%d", pageToExpire), func(t *testing.T) {
			ctx := newManualDeadlineCtx(t.Context())
			defer ctx.expire()
			started := make(chan struct{})
			var gets atomic.Int32
			client := &http.Client{Transport: vmHistoryRTFunc(func(r *http.Request) (*http.Response, error) {
				n := int(gets.Add(1))
				if n < pageToExpire {
					body := fmt.Sprintf(`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Create VM","status":"complete","created_time":"2026-11-21T05:53:30Z","user_email":%q}],"total":2,"offset":0,"limit":1}`, first, vm, canary)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}
				pr, pw := io.Pipe()
				go func() {
					defer pw.Close()
					_, _ = io.WriteString(pw, `{"items":[{"user_email":"`+canary+`",`)
					close(started)
					<-r.Context().Done()
					_ = pw.CloseWithError(r.Context().Err())
				}()
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: pr, Request: r}, nil
			})}
			dir := t.TempDir()
			reg := New(func(map[string]any) (*engine.Engine, error) {
				adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
				return &engine.Engine{
					StateDir: dir,
					Config:   config.Config{ProjectID: faultProject},
					Auth:     staticToken{},
					Cloud:    adapter,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
				}, nil
			})
			reg.SetStateDir(dir)

			go func() {
				<-started
				ctx.expire()
			}()

			body, isErr := reg.handlers["vm_history"](ctx, map[string]any{"vm_id": vm})
			var m map[string]any
			if err := json.Unmarshal([]byte(body), &m); err != nil {
				t.Fatalf("invalid JSON %q: %v", body, err)
			}
			if !isErr || m["reason"] != clierrors.CodeAPIUnreachable {
				t.Fatalf("isErr=%v reason=%v body=%s, want %s", isErr, m["reason"], body, clierrors.CodeAPIUnreachable)
			}
			if strings.Contains(body, "unexpected format") || strings.Contains(body, canary) {
				t.Fatalf("wrong classification or leaked body: %s", body)
			}
			if got := int(gets.Load()); got != pageToExpire {
				t.Fatalf("GET count=%d, want %d", got, pageToExpire)
			}
			if pageToExpire == 1 {
				if m["partial"] == true || strings.Contains(body, first) {
					t.Fatalf("page 1 deadline should not carry rows: %s", body)
				}
			} else {
				if m["partial"] != true || m["count"] != float64(1) || !strings.Contains(body, first) {
					t.Fatalf("page 2 deadline lost verified prefix: %s", body)
				}
			}
		})
	}
}

func TestVMHistoryPageLimitAndBodyBoundary(t *testing.T) {
	vm := faultID(50)

	for _, total := range []int{32, 33} {
		t.Run(fmt.Sprintf("total_%d", total), func(t *testing.T) {
			var gets atomic.Int32
			client := &http.Client{Transport: vmHistoryRTFunc(func(r *http.Request) (*http.Response, error) {
				gets.Add(1)
				off, err := strconv.Atoi(r.URL.Query().Get("offset"))
				if err != nil {
					t.Fatalf("offset=%q: %v", r.URL.Query().Get("offset"), err)
				}
				id := faultID(100 + off)
				body := fmt.Sprintf(`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Task %d","status":"complete","created_time":"2026-11-21T05:53:30Z"}],"total":%d,"offset":%d,"limit":1}`, id, vm, off, total, off)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
			})}
			dir := t.TempDir()
			reg := New(func(map[string]any) (*engine.Engine, error) {
				adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
				return &engine.Engine{
					StateDir: dir,
					Config:   config.Config{ProjectID: faultProject},
					Auth:     staticToken{},
					Cloud:    adapter,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
				}, nil
			})
			reg.SetStateDir(dir)
			m, body, isErr := callNamed(t, reg, "vm_history", map[string]any{"vm_id": vm})
			if m["source"] != "Compute Tasks" || m["truncated"] != nil || m["limit_hit"] != nil || m["pages"] != nil {
				t.Fatalf("unexpected history response: %s", body)
			}
			if gets.Load() != 32 {
				t.Fatalf("total=%d: GETs=%d, want 32", total, gets.Load())
			}
			if total == 32 {
				if isErr || m["partial"] != false || m["count"] != float64(32) {
					t.Fatalf("32 pages must succeed: isErr=%v body=%s", isErr, body)
				}
			} else {
				if !isErr || m["partial"] != true || m["status"] != "partial" || m["count"] != float64(32) || m["reason"] != clierrors.CodeAPIError {
					t.Fatalf("33rd page needed must fail partial with 32 rows: isErr=%v body=%s", isErr, body)
				}
			}
		})
	}

	const maxBody = 4 << 20
	for _, extra := range []int{0, 1} {
		t.Run(fmt.Sprintf("second_page_4MiB_plus_%d", extra), func(t *testing.T) {
			first, second := faultID(61), faultID(62)
			client := &http.Client{Transport: vmHistoryRTFunc(func(r *http.Request) (*http.Response, error) {
				off := r.URL.Query().Get("offset")
				if off == "0" || off == "" {
					body := fmt.Sprintf(`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Start VM","status":"complete","created_time":"2026-11-21T05:53:30Z"}],"total":2,"offset":0,"limit":1}`, first, vm)
					return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: r}, nil
				}
				prefix := fmt.Sprintf(`{"items":[{"id":%q,"entity_id":%q,"entity_type":"vm","name":"Stop VM","status":"complete","created_time":"2026-11-21T05:54:30Z"}],"total":2,"offset":1,"limit":1}`, second, vm)
				padded := prefix + strings.Repeat(" ", maxBody-len(prefix)+extra)
				return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(padded)), Request: r}, nil
			})}
			dir := t.TempDir()
			reg := New(func(map[string]any) (*engine.Engine, error) {
				adapter := provision.NewCloudRuAdapter(client, "https://compute.example.invalid")
				return &engine.Engine{
					StateDir: dir,
					Config:   config.Config{ProjectID: faultProject},
					Auth:     staticToken{},
					Cloud:    adapter,
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeJSON, false),
				}, nil
			})
			reg.SetStateDir(dir)
			m, body, isErr := callNamed(t, reg, "vm_history", map[string]any{"vm_id": vm})
			if extra == 0 {
				if isErr || m["partial"] != false || m["count"] != float64(2) || !strings.Contains(body, first) || !strings.Contains(body, second) {
					t.Fatalf("exact 4 MiB 2nd page must succeed: isErr=%v body=%s", isErr, body)
				}
			} else {
				if !isErr || m["partial"] != true || m["count"] != float64(1) || !strings.Contains(body, first) || strings.Contains(body, second) {
					t.Fatalf("4 MiB + 1 byte 2nd page must fail partial with 1st row: isErr=%v body=%s", isErr, body)
				}
			}
		})
	}
}
