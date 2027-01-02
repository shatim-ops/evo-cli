// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

func TestNoUnsafeReplacement(t *testing.T) {
	for _, tool := range New(nil).Tools() {
		if tool.Decl.Concurrency == ConcurrencyUnsafeReplacement {
			t.Error(tool.Name)
		}
	}
}

func TestDiffPreviewSingleLine(t *testing.T) {
	bad := "a\x00\x1b\n\r\u2028\u2029\ufffd"
	d := DiffPreview{Fields: []DiffField{{"name", bad, bad + strings.Repeat("x", 700)}}, Price: bad, Delta: bad}
	lines := d.Lines(ConcurrencySnapshotGuard)
	if len(lines) != 4 || !strings.Contains(lines[0], " → ") || !strings.Contains(lines[3], "Cloud.ru") {
		t.Fatal(lines)
	}
	for _, line := range lines {
		if strings.ContainsAny(line, bad[1:]) || len([]rune(line)) > 350 {
			t.Fatal(line)
		}
	}
	if strings.Count(lines[0], `\ufffd`) != 2 {
		t.Fatal(lines)
	}
}

// Use an isolated registry to exercise an update without publishing a tool.
func updateFixture(t *testing.T, root string) (Handler, *Plan, *int) {
	t.Helper()
	r := New(nil)
	r.SetStateDir(root)
	tool := &r.tools[r.byName["disk_resize"]]
	tool.Decl.BindTransitionPreview = true
	tool.Decl.Concurrency = ConcurrencyServerCAS
	writes := 0
	x := &TransitionBinding{
		Engine: &engine.Engine{Config: config.Config{KeyID: "fixture", Secret: "test-only", ServiceAccountID: "sa"}},
		Kind:   "disk", CanonicalID: faultDisk, Revision: "9007199254740993",
		Patch: map[string]any{"name": "new"}, Body: []byte(`{"revision":"9007199254740993","name":"new"}`),
		Diff: DiffPreview{Fields: []DiffField{{"name", "old", "new"}}, Price: "12", Delta: "2"},
		Send: func(_ context.Context, b []byte) (string, bool) {
			if string(b) != `{"revision":"9007199254740993","name":"new"}` {
				t.Fatalf("unapproved body %s", b)
			}
			writes++
			return `{"status":"updated"}`, false
		},
	}
	p := &Plan{Transition: x, provenProject: faultProject}
	h := r.gated(tool.Name, func(context.Context, map[string]any) (*Plan, error) {
		return &Plan{Transition: p.Transition, provenProject: p.provenProject}, nil
	})
	return r.commitPreviewBinding(h), p, &writes
}

func TestTransitionSession(t *testing.T) {
	for _, change := range []string{"same", "revision", "body", "price", "delta", "patch", "project", "id", "key", "account", "session", "stateless", "missing", "secret"} {
		t.Run(change, func(t *testing.T) {
			h, p, writes := updateFixture(t, t.TempDir())
			ctx := WithConsentSession(t.Context(), "one")
			if change == "stateless" {
				ctx = WithStatelessConsentSession(t.Context(), "http")
			}
			text, bad := h(ctx, nil)
			if !bad || answerStatus(text) != "confirmation_required" || strings.Contains(text, "confirm_preview") || *writes != 0 {
				t.Fatal(text)
			}
			x := p.Transition
			switch change {
			case "revision":
				x.Revision = "2"
				x.Body = []byte(`{"revision":"2","name":"new"}`)
			case "body":
				x.Body = append(x.Body, ' ')
			case "price":
				x.Diff.Price = "13"
			case "delta":
				x.Diff.Delta = "3"
			case "patch":
				x.Patch = map[string]any{"name": "other"}
			case "project":
				p.provenProject = "other"
			case "id":
				x.CanonicalID = "other"
			case "key":
				x.Engine.Config.KeyID = "other"
			case "account":
				x.Engine.Config.ServiceAccountID = "other"
			case "session":
				ctx = WithConsentSession(t.Context(), "two")
			case "missing":
				ctx = t.Context()
			case "secret":
				x.Engine.Config.Secret = ""
			}
			args := map[string]any{"confirmed": true}
			text, bad = h(ctx, args)
			if change == "same" {
				if bad || *writes != 1 {
					t.Fatal(text)
				}
				if _, bad = h(ctx, args); !bad || *writes != 1 {
					t.Fatal("approval reused")
				}
			} else if !bad || *writes != 0 {
				t.Fatal(text)
			}
			if change == "stateless" && !strings.Contains(text, "Mcp-Session-Id") {
				t.Fatal(text)
			}
		})
	}
}

func TestTransitionCLIProcesses(t *testing.T) {
	const name = "EVO_TEST_TRANSITION_ROOT"
	if root := os.Getenv(name); root != "" {
		h, _, writes := updateFixture(t, root)
		token := os.Getenv("EVO_TEST_TRANSITION_TOKEN")
		ctx := WithCaller(t.Context(), &Caller{DryRun: token == "", Yes: token != "", ConfirmPreview: token})
		text, bad := h(ctx, map[string]any{"confirmed": token != ""})
		if token == "" {
			stamp := stringArg(decode(t, text), "confirm_preview")
			if stamp == "" || !bad || *writes != 0 {
				t.Fatal(text)
			}
			fmt.Println("stamp", stamp)
		} else if bad || *writes != 1 {
			t.Fatal(text)
		}
		return
	}
	root := t.TempDir()
	run := func(stamp string) string {
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestTransitionCLIProcesses$")
		cmd.Env = append(os.Environ(), name+"="+root, "EVO_TEST_TRANSITION_TOKEN="+stamp)
		cmd.Dir = root
		b, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("%v: %s", err, b)
		}
		return string(b)
	}
	_, rest, ok := strings.Cut(run(""), "stamp ")
	if !ok {
		t.Fatal("no CLI fingerprint")
	}
	if files, err := os.ReadDir(root); err != nil || len(files) != 0 {
		t.Fatalf("%v %v", files, err)
	}
	run(strings.Fields(rest)[0])
}

func TestTransitionCLIRefusal(t *testing.T) {
	old := clock.Now
	defer func() { clock.Now = old }()
	now := time.Now()
	clock.Now = func() time.Time { return now }
	h, p, writes := updateFixture(t, t.TempDir())
	c := &Caller{Yes: true}
	ctx := WithCaller(WithConsentSession(t.Context(), "cli"), c)
	text, _ := h(ctx, nil)
	stamp := stringArg(decode(t, text), "confirm_preview")
	secret := p.Transition.Engine.Config.Secret
	if stamp == "" || signTransitionPreview("", make([]byte, 32)) != "" {
		t.Fatal("missing or unsigned stamp")
	}
	for _, change := range []string{"tamper", "project", "target", "body", "expired", "empty"} {
		c.ConfirmPreview = stamp
		p.provenProject = faultProject
		p.Transition.CanonicalID = faultDisk
		p.Transition.Body = []byte(`{"revision":"9007199254740993","name":"new"}`)
		switch change {
		case "tamper":
			c.ConfirmPreview = stamp[:32] + "!" + stamp[33:]
		case "project":
			p.provenProject = "other"
		case "target":
			p.Transition.CanonicalID = "other"
		case "body":
			p.Transition.Body = append(p.Transition.Body, ' ')
		case "expired":
			now = now.Add(15*time.Minute + time.Nanosecond)
		case "empty":
			p.Transition.Engine.Config.Secret = ""
		}
		text, bad := h(ctx, map[string]any{"confirmed": true})
		if !bad || *writes != 0 {
			t.Fatalf("%s: %s", change, text)
		}
		if change == "empty" {
			if answerReason(text) != clierrors.CodeAuthRequired {
				t.Fatal(text)
			}
			p.Transition.Engine.Config.Secret = secret
		} else if answerStatus(text) != "confirmation_required" || stringArg(decode(t, text), "confirm_preview") == "" {
			t.Fatal(text)
		}
	}
}

func TestBoundCreateWithoutSession(t *testing.T) {
	r := New(nil)
	count := 0
	h := r.gated("disk_create", func(context.Context, map[string]any) (*Plan, error) {
		return &Plan{createProject: faultProject, Preview: map[string]any{"size": 10}, Execute: func(context.Context) (string, bool) { count++; return "", false }}, nil
	})
	if text, bad := h(context.Background(), map[string]any{"confirmed": true}); !bad || count != 0 || answerReason(text) != clierrors.CodeConfirmationRequired {
		t.Fatal(text)
	}
}

type guardedDisk struct {
	*faultCloud
	size          any
	second        any
	reads, writes int
	onSend        func()
	firstRead     chan struct{}
}

func (c *guardedDisk) GetDisk(context.Context, string) (map[string]any, error) {
	c.reads++
	if c.reads == 1 && c.firstRead != nil {
		close(c.firstRead)
	}
	d := map[string]any{"id": faultDisk, "name": "data"}
	if c.size != nil {
		d["size"] = c.size
	}
	if c.reads > 1 && c.second != nil {
		if c.second == "rename" {
			d["name"] = "changed"
		} else {
			d["size"] = c.second
		}
	}
	return d, nil
}

func (c *guardedDisk) ResizeDisk(ctx context.Context, id string, size int, _ string) (map[string]any, error) {
	if err := httpretry.NoteWriteStrict(ctx); err != nil {
		return nil, err
	}
	c.writes++
	if c.onSend != nil {
		c.onSend()
	}
	return map[string]any{"id": id, "size": size}, nil
}

func guardRegistry(t *testing.T, c *guardedDisk) *Registry {
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{Config: config.Config{ProjectID: faultProject, KeyID: "k", Secret: "s"}, Auth: staticToken{}, Cloud: c}, nil
	})
	r.SetStateDir(t.TempDir())
	return r
}

func TestDiskResizeSnapshotGuard(t *testing.T) {
	for _, size := range []any{nil, 0, -1, "12", 1.25, 16385, json.Number("NaN")} {
		c := &guardedDisk{faultCloud: &faultCloud{}, size: size}
		m, text, bad := callNamed(t, guardRegistry(t, c), "disk_resize", map[string]any{"disk_id": faultDisk, "size_gb": 20})
		if !bad || m["reason"] != clierrors.CodeAPIError || c.writes != 0 {
			t.Fatal(text)
		}
	}
	for _, second := range []any{"rename", 12, 20, 21} {
		c := &guardedDisk{faultCloud: &faultCloud{}, size: 10, second: second}
		m, text, bad := callNamed(t, guardRegistry(t, c), "disk_resize", map[string]any{"disk_id": faultDisk, "size_gb": 20, "confirmed": true})
		reason := clierrors.CodeConfirmationRequired
		if second == 20 || second == 21 {
			reason = clierrors.CodeUsage
		}
		if !bad || m["reason"] != reason || c.writes != 0 || c.reads != 2 {
			t.Fatal(text)
		}
	}
}

func TestDiskResizeLockThroughResponse(t *testing.T) {
	c := &guardedDisk{faultCloud: &faultCloud{}, size: 10}
	r := guardRegistry(t, c)
	h := r.handlers["disk_resize"]
	ctx := WithConsentSession(t.Context(), "client")
	args := map[string]any{"disk_id": faultDisk, "size_gb": 20}
	for _, dry := range []bool{false, true} {
		text, _ := h(WithCaller(ctx, &Caller{DryRun: dry}), args)
		if answerStatus(text) != "confirmation_required" || !strings.Contains(text, "10 → 20") || !strings.Contains(text, "Cloud.ru") {
			t.Fatal(text)
		}
		if entries, err := os.ReadDir(r.StateDir()); err != nil || len(entries) != 0 {
			t.Fatalf("preview wrote files %v %v", entries, err)
		}
	}
	competing := &TransitionBinding{Kind: "disk"}
	entered, finish := make(chan struct{}), make(chan struct{})
	c.onSend = func() { close(entered); <-finish }
	args["confirmed"] = true
	done := make(chan string, 1)
	go func() { text, _ := h(ctx, args); done <- text }()
	select {
	case <-entered:
	case text := <-done:
		t.Fatal(text)
	case <-time.After(5 * time.Second):
		t.Fatal("no PUT")
	}
	wait, cancel := context.WithTimeout(withConfirmAttempted(ctx), 80*time.Millisecond)
	defer cancel()
	release, err := competing.ReserveTarget(wait, r, faultProject, faultDisk)
	close(finish)
	if err == nil {
		release()
		t.Fatal("released at markSent")
	}
	if wait.Err() != context.DeadlineExceeded {
		t.Fatal(err)
	}
	if text := <-done; answerStatus(text) != "resized" || c.writes != 1 {
		t.Fatal(text)
	}
	after, stop := context.WithTimeout(withConfirmAttempted(ctx), time.Second)
	defer stop()
	release, err = competing.ReserveTarget(after, r, faultProject, faultDisk)
	if err != nil {
		t.Fatal(err)
	}
	release()
}

// A second client has already planned its resize before the first PUT
// completes. Only its read under the shared lock can see the new size.
func TestDiskResizeRechecksAfterWaiting(t *testing.T) {
	c := &guardedDisk{faultCloud: &faultCloud{}, size: 10, second: 15, firstRead: make(chan struct{})}
	r := guardRegistry(t, c)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	other := &TransitionBinding{Kind: "disk"}
	unlock, err := other.ReserveTarget(withConfirmAttempted(ctx), r, faultProject, faultDisk)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan string, 1)
	go func() {
		text, _ := r.handlers["disk_resize"](ctx, map[string]any{"disk_id": faultDisk, "size_gb": 20, "confirmed": true})
		done <- text
	}()
	select {
	case <-c.firstRead:
	case text := <-done:
		unlock()
		t.Fatal(text)
	case <-ctx.Done():
		unlock()
		t.Fatal(ctx.Err())
	}
	select {
	case text := <-done:
		unlock()
		t.Fatalf("did not wait for the other mutation: %s", text)
	case <-time.After(80 * time.Millisecond):
	}
	unlock()
	text := <-done
	if answerReason(text) != clierrors.CodeConfirmationRequired || c.reads != 2 || c.writes != 0 {
		t.Fatal(text)
	}
}

func TestDiskResizeChecksDisplayedSnapshot(t *testing.T) {
	c := &guardedDisk{faultCloud: &faultCloud{}, size: 10, second: "rename"}
	r := guardRegistry(t, c)
	ctx := WithConsentSession(t.Context(), "client")
	args := map[string]any{"disk_id": faultDisk, "size_gb": 20}
	h := r.handlers["disk_resize"]
	text, _ := h(ctx, args)
	if answerStatus(text) != "confirmation_required" {
		t.Fatal(text)
	}
	args["confirmed"] = true
	text, _ = h(ctx, args)
	if answerReason(text) != clierrors.CodeConfirmationRequired || c.writes != 0 || c.reads != 2 {
		t.Fatal(text)
	}
}
