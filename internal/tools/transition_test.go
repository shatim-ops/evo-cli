// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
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
	_, h, p, writes := updateRegistry(t, root)
	return h, p, writes
}

func updateRegistry(t *testing.T, root string) (*Registry, Handler, *Plan, *int) {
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
	return r, r.commitPreviewBinding(h), p, &writes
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
		if reason == clierrors.CodeConfirmationRequired && (m["preview_reason"] != "changed_resource" || !strings.Contains(fmt.Sprint(m["hint"]), "evo disk get")) {
			t.Fatal(text)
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

func TestTransitionUntrustedAfterTemplateBinding(t *testing.T) {
	r := New(nil)
	// Emulate an update replacing a built-in in the template cache. The
	// declaration is restored before the next test binds its own registry.
	const name = "disk_resize"
	orig := decls[name]
	defer func() { decls[name] = orig }()
	d := orig
	d.BindTransitionPreview = true
	d.Untrusted.fields = nil
	d.IDArgs = nil
	decls[name] = d
	built, _ := New(nil).Lookup(name)
	dynamic := Tool{Name: name, Decl: d}
	dynamic.bindDecl()
	for _, tl := range []Tool{built, dynamic} {
		h := r.decorateTool(tl, func(context.Context, map[string]any) (string, bool) {
			return `{"status":"confirmation_required","diff":["cloud"]}`, true
		})
		text, _ := h(t.Context(), nil)
		marked, _ := decode(t, text)["_untrusted"].([]any)
		if !slices.Contains(marked, any("diff")) {
			t.Errorf("unmarked change: %s", text)
		}
	}
}

func TestTransitionLegacyIDNotOverridden(t *testing.T) {
	r := New(nil)
	h := r.gated("disk_create", func(context.Context, map[string]any) (*Plan, error) {
		return &Plan{createProject: faultProject, Preview: map[string]any{"size": 10}, Execute: func(context.Context) (string, bool) { return "ok", false }}, nil
	})
	ctx := WithConsentSession(t.Context(), "local")
	text, _ := h(ctx, map[string]any{"name": "data"})
	id := decode(t, text)["preview_id"]
	if text, bad := h(WithCaller(ctx, &Caller{ConfirmPreview: "unrelated"}), map[string]any{"name": "data", "confirmed": true, "preview_id": id}); bad || text != "ok" {
		t.Fatal(text)
	}
}

func TestDiskResizePreviewReasons(t *testing.T) {
	old := clock.Now
	defer func() { clock.Now = old }()
	now := time.Now()
	clock.Now = func() time.Time { return now }
	messages := map[string]string{}
	for _, tc := range []struct {
		issue string
		prune bool
	}{{"expired", false}, {"expired", true}, {"changed_request", false}, {"changed_resource", false}} {
		c := &guardedDisk{faultCloud: &faultCloud{}, size: 10}
		r := guardRegistry(t, c)
		h := r.handlers["disk_resize"]
		ctx := WithConsentSession(t.Context(), "first")
		args := map[string]any{"disk_id": faultDisk, "size_gb": 20}
		if text, _ := h(ctx, args); answerStatus(text) != "confirmation_required" {
			t.Fatal(text)
		}
		switch tc.issue {
		case "expired":
			now = now.Add(31 * time.Minute)
		case "changed_request":
			args["size_gb"] = 30
		case "changed_resource":
			c.size = 12
		}
		if tc.prune {
			h(WithConsentSession(t.Context(), "other"), args)
		}
		args["confirmed"] = true
		text, bad := h(ctx, args)
		m := decode(t, text)
		msg := stringArg(m, "warning")
		if !bad || c.writes != 0 || m["reason"] != clierrors.CodeConfirmationRequired || m["preview_reason"] != tc.issue || msg == "" || m["diff"] == nil || m["status"] != "confirmation_required" {
			t.Errorf("%s prune=%v, writes=%d: %s", tc.issue, tc.prune, c.writes, text)
			continue
		}
		for issue, other := range messages {
			if (issue == tc.issue) != (other == msg) {
				t.Errorf("inconsistent explanations %q and %q", msg, other)
			}
		}
		messages[tc.issue] = msg
		if text, failed := h(ctx, args); failed || c.writes != 1 {
			t.Errorf("fresh consent: %s", text)
		}
	}
}

func TestTransitionStampIntegrity(t *testing.T) {
	old := clock.Now
	defer func() { clock.Now = old }()
	now := time.Now()
	clock.Now = func() time.Time { return now }
	h, p, writes := updateFixture(t, t.TempDir())
	caller := &Caller{Yes: true}
	ctx := WithCaller(WithConsentSession(t.Context(), "cli"), caller)
	text, _ := h(ctx, nil)
	raw, err := base64.RawURLEncoding.DecodeString(stringArg(decode(t, text), "confirm_preview"))
	if err != nil || len(raw) != 8+2*sha256.Size {
		t.Fatal("missing stamp")
	}
	payload := raw[:8+sha256.Size]
	for _, change := range []string{"exp", "digest", "mac", "key", "domain", "mismatch", "expired", "forged expired"} {
		b := bytes.Clone(raw)
		want := "invalid_stamp"
		switch change {
		case "exp":
			b[7] ^= 1
		case "digest":
			b[8] ^= 1
		case "mac", "forged expired":
			b[len(b)-1] ^= 1
		case "key", "domain":
			key := p.Transition.Engine.Config.Secret
			if change == "key" {
				key += "other"
			}
			mac := hmac.New(sha256.New, []byte(key))
			if change == "key" {
				mac.Write([]byte("evo/cli-preview-v1\x00"))
			}
			mac.Write(payload)
			copy(b[len(payload):], mac.Sum(nil))
		case "mismatch":
			p.Transition.Kind = "other"
			want = "changed_request"
		case "expired":
			now = now.Add(16 * time.Minute)
			want = "expired"
		}
		caller.ConfirmPreview = base64.RawURLEncoding.EncodeToString(b)
		text, bad := h(ctx, map[string]any{"confirmed": true})
		p.Transition.Kind = "disk"
		m := decode(t, text)
		if !bad || *writes != 0 || m["preview_reason"] != want || stringArg(m, "warning") == "" || stringArg(m, "confirm_preview") == "" {
			t.Errorf("%s refused=%v writes=%d issue=%v", change, bad, *writes, m["preview_reason"])
		}
		if change == "forged expired" && strings.Contains(strings.ToLower(stringArg(m, "warning")), "expir") {
			t.Error("disclosed expiry before authenticating stamp")
		}
	}
}

func TestTransitionDigestScope(t *testing.T) {
	r, _, p, _ := updateRegistry(t, t.TempDir())
	tl, _ := r.Lookup("disk_resize")
	p.Transition.Revision = `{"id":"disk"}`
	p.Transition.Body = []byte(`{"revision":"{\"id\":\"disk\"}","name":"new"}`)
	before, err := p.bindTransition(t.Context(), r, tl)
	if err != nil {
		t.Fatal(err)
	}
	for _, change := range []string{"tool", "kind", "mode"} {
		other := tl
		x := *p.Transition
		switch change {
		case "tool":
			other.Name += "_other"
		case "kind":
			x.Kind = "interface"
		case "mode":
			other.Decl.Concurrency = ConcurrencySnapshotGuard
			x.Snapshot = map[string]any{"id": "disk"}
			x.ReadSnapshot = func(context.Context) (map[string]any, error) { return x.Snapshot, nil }
		}
		after, err := (&Plan{Transition: &x, provenProject: p.provenProject}).bindTransition(t.Context(), r, other)
		if err != nil || bytes.Equal(before, after) {
			t.Errorf("%s not bound: %v", change, err)
		}
	}
}

func TestServerCASRejectsInvalidPlan(t *testing.T) {
	for _, change := range []string{"absent", "mismatch", "unbound", "unproven"} {
		r, h, p, writes := updateRegistry(t, t.TempDir())
		switch change {
		case "absent":
			p.Transition.Body = []byte(`{"name":"new"}`)
		case "mismatch":
			p.Transition.Body = []byte(`{"revision":"1","name":"new"}`)
		case "unbound":
			r.tools[r.byName["disk_resize"]].Decl.BindTransitionPreview = false
		case "unproven":
			p.provenProject = ""
			p.Transition.TargetProject = faultProject
		}
		if text, bad := h(t.Context(), map[string]any{"confirmed": true}); !bad || answerReason(text) != clierrors.CodeConfigInvalid || *writes != 0 {
			t.Errorf("%s: %s", change, text)
		}
	}
}

func TestBoundCreateWithoutSessionEveryTool(t *testing.T) {
	r := New(nil)
	run := func(name string, ctx context.Context, resume bool, want int) {
		t.Helper()
		writes := 0
		h := r.gated(name, func(context.Context, map[string]any) (*Plan, error) {
			return &Plan{createProject: faultProject, resumingVM: resume, Preview: map[string]any{"name": "test"}, Execute: func(context.Context) (string, bool) { writes++; return "ok", false }}, nil
		})
		text, bad := h(ctx, map[string]any{"confirmed": true})
		if writes != want || bad != (want == 0) || (bad && answerReason(text) != clierrors.CodeConfirmationRequired) {
			t.Errorf("%s writes=%d: %s", name, writes, text)
		}
	}
	for _, tl := range r.Tools() {
		if tl.Decl.BindsPreview() {
			run(tl.Name, t.Context(), false, 0)
		}
	}
	run("disk_create", context.WithValue(t.Context(), stepExecKey{}, &stepExecTracker{}), false, 1)
	run("provision", t.Context(), true, 1)
}

func TestTransitionCLIWritableBeforeQuestion(t *testing.T) {
	root := t.TempDir()
	r, h, p, writes := updateRegistry(t, root)
	r.newEngine = func(map[string]any) (*engine.Engine, error) { return p.Transition.Engine, nil }
	tl, _ := r.Lookup("disk_resize")
	call := r.intended(tl, h)
	ctx := WithConsentSession(t.Context(), "cli")
	for _, dry := range []bool{false, true} {
		text, _ := call(WithCaller(ctx, &Caller{DryRun: dry}), nil)
		entries, err := os.ReadDir(root)
		if answerStatus(text) != "confirmation_required" || err != nil || len(entries) != 0 {
			t.Fatalf("%v %v %s", entries, err, text)
		}
	}
	dir := intent.Dir(root)
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	restrictIntentDir(t, dir)
	text, bad := call(WithCaller(ctx, &Caller{}), nil)
	if !bad || answerReason(text) != clierrors.CodeConfigInvalid || answerStatus(text) == "confirmation_required" || *writes != 0 {
		t.Fatalf("offered an unwritable change: %s", text)
	}
	if text, _ := call(WithCaller(ctx, &Caller{DryRun: true}), nil); answerStatus(text) != "confirmation_required" {
		t.Fatal(text)
	}
}

func TestDiskResizeExactBody(t *testing.T) {
	const wire = "{ \"size\": 20 }\n"
	type request struct{ method, path, query, body string }
	got := make(chan request, 2)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodGet {
			b, err := io.ReadAll(r.Body)
			if err != nil {
				t.Error(err)
			}
			got <- request{r.Method, r.URL.Path, r.URL.RawQuery, string(b)}
			fmt.Fprintf(w, `{"id":%q,"size":20}`, faultDisk)
			return
		}
		fmt.Fprintf(w, `{"id":%q,"size":10,"project_id":%q}`, faultDisk, faultProject)
	}))
	defer srv.Close()
	cloud := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{Config: config.Config{ProjectID: faultProject}, Auth: staticToken{}, Cloud: cloud}, nil
	})
	r.SetStateDir(t.TempDir())
	h := r.gated("disk_resize", func(ctx context.Context, a map[string]any) (*Plan, error) {
		p, err := r.planDiskResize(ctx, a)
		if err == nil {
			p.Transition.Body = []byte(wire)
		}
		return p, err
	})
	ctx := WithConsentSession(t.Context(), "http-test")
	args := map[string]any{"disk_id": faultDisk, "size_gb": 20}
	if text, _ := h(ctx, args); answerStatus(text) != "confirmation_required" || len(got) != 0 {
		t.Fatal(text)
	}
	args["confirmed"] = true
	if text, bad := h(ctx, args); bad || len(got) != 1 {
		t.Fatal(text)
	}
	if req := <-got; req != (request{http.MethodPut, "/api/v1/disks/" + faultDisk, "project_id=" + faultProject, wire}) {
		t.Errorf("request changed: %+v", req)
	}
}

type projectDiskCloud struct {
	*guardedDisk
	first, next map[string]any
	sentProject string
}

func (c *projectDiskCloud) GetDisk(ctx context.Context, id string) (map[string]any, error) {
	d, err := c.guardedDisk.GetDisk(ctx, id)
	fields := c.first
	if c.reads > 1 && c.next != nil {
		fields = c.next
	}
	for k, v := range fields {
		d[k] = v
	}
	return d, err
}

func (c *projectDiskCloud) ResizeDisk(ctx context.Context, id string, size int, project string) (map[string]any, error) {
	c.sentProject = project
	return c.guardedDisk.ResizeDisk(ctx, id, size, project)
}

func TestDiskCardProjectForResize(t *testing.T) {
	for _, tc := range []struct {
		name        string
		config      string
		first, next map[string]any
		bound       bool
		proven      string
		failAt      int
	}{
		{"foreign", faultProject, map[string]any{"project_id": "other"}, nil, false, "", 1},
		{"empty", faultProject, map[string]any{"project_id": ""}, nil, false, "", 1},
		{"spaces", faultProject, map[string]any{"projectId": " "}, nil, false, "", 1},
		{"wrong type", faultProject, map[string]any{"projectId": 1}, nil, false, "", 1},
		{"null", faultProject, map[string]any{"project_id": nil}, nil, false, "", 1},
		{"broken nested", faultProject, map[string]any{"project": map[string]any{}}, nil, false, "", 1},
		{"null nested", faultProject, map[string]any{"project": nil}, nil, false, "", 1},
		{"conflict", faultProject, map[string]any{"project_id": faultProject, "project": map[string]any{"id": "other"}}, nil, false, "", 1},
		{"aliases", faultProject, map[string]any{"project_id": faultProject, "projectId": "other"}, nil, false, "", 1},
		{"locked", faultProject, map[string]any{"projectId": faultProject}, map[string]any{"projectId": "other"}, false, faultProject, 2},
		{"locked empty", faultProject, nil, map[string]any{"project_id": ""}, false, "", 2},
		{"locked foreign", faultProject, nil, map[string]any{"project_id": "other"}, false, "", 2},
		{"card only", "", map[string]any{"project_id": faultProject}, nil, false, faultProject, 0},
		{"nested", "", map[string]any{"project": map[string]any{"id": faultProject}}, nil, false, faultProject, 0},
		{"camel", "", map[string]any{"projectId": faultProject}, nil, false, faultProject, 0},
		{"no proof", faultProject, nil, nil, false, "", 0},
		{"admitted", faultProject, nil, nil, true, faultProject, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &projectDiskCloud{guardedDisk: &guardedDisk{faultCloud: &faultCloud{}, size: 10}, first: tc.first, next: tc.next}
			r := New(func(map[string]any) (*engine.Engine, error) {
				return &engine.Engine{Config: config.Config{ProjectID: tc.config}, Auth: staticToken{}, Cloud: c}, nil
			})
			r.SetStateDir(t.TempDir())
			ctx := httpretry.CountWrites(t.Context(), nil)
			if tc.bound {
				r.projectBound = true
				ctx = withCallProject(ctx, faultProject)
			}
			args := map[string]any{"disk_id": faultDisk, "size_gb": 20}
			h := r.gated("disk_resize", func(ctx context.Context, args map[string]any) (*Plan, error) {
				p, err := r.planDiskResize(ctx, args)
				if err == nil && p.provenProject != tc.proven {
					t.Errorf("project proof=%q want %q", p.provenProject, tc.proven)
				}
				return p, err
			})
			if tc.failAt != 1 {
				args["confirmed"] = true
			}
			text, bad := h(ctx, args)
			if tc.failAt != 0 {
				if !bad || answerStatus(text) == "confirmation_required" || c.reads != tc.failAt || c.writes != 0 || answerReason(text) == clierrors.CodeConfirmationRequired {
					t.Errorf("reads=%d writes=%d %s", c.reads, c.writes, text)
				}
			} else if bad || c.writes != 1 || c.sentProject != faultProject {
				t.Errorf("project %q: %s", c.sentProject, text)
			}
		})
	}
}

func TestSnapshotGuardWaitAndAfterSend(t *testing.T) {
	c := &guardedDisk{faultCloud: &faultCloud{}, size: 10}
	r := guardRegistry(t, c)
	args := map[string]any{"disk_id": faultDisk, "size_gb": 20, "confirmed": true}
	ctx := withConfirmAttempted(t.Context())
	other := &TransitionBinding{Kind: "disk"}
	unlock, err := other.ReserveTarget(ctx, r, faultProject, faultDisk)
	if err != nil {
		t.Fatal(err)
	}
	for _, cancelled := range []bool{false, true} {
		wait, stop := context.WithTimeout(ctx, 40*time.Millisecond)
		if cancelled {
			stop()
		}
		_, err := other.ReserveTarget(wait, r, faultProject, faultDisk)
		stop()
		if err == nil || clierrors.Reason(err) == clierrors.CodeConfigInvalid || !strings.Contains(err.Error(), "another call") || (cancelled && clierrors.Reason(err) != clierrors.ReasonInterrupted) {
			t.Errorf("cancelled=%t: %v", cancelled, err)
		}
	}
	unlock()
	after := false
	h := r.gated("disk_resize", func(ctx context.Context, args map[string]any) (*Plan, error) {
		p, err := r.planDiskResize(ctx, args)
		if err != nil {
			return nil, err
		}
		p.Transition.AfterSend = func(ctx context.Context, text string) (string, bool) {
			wait, stop := context.WithTimeout(ctx, time.Second)
			defer stop()
			release, err := other.ReserveTarget(wait, r, faultProject, faultDisk)
			if err != nil {
				t.Fatalf("lock held during poll: %v", err)
			}
			release()
			after = true
			return text, false
		}
		return p, nil
	})
	if text, bad := h(httpretry.CountWrites(t.Context(), nil), args); bad || !after || c.writes != 1 {
		t.Fatal(text)
	}
}

func TestDiskResizeUnrelatedBindingsCannotEvict(t *testing.T) {
	c := &guardedDisk{faultCloud: &faultCloud{}, size: 10}
	r := guardRegistry(t, c)
	ctx := WithConsentSession(t.Context(), "client")
	h := r.handlers["disk_resize"]
	args := map[string]any{"disk_id": faultDisk, "size_gb": 20}
	if text, _ := h(ctx, args); answerStatus(text) != "confirmation_required" {
		t.Fatal(text)
	}
	for i := range previewBindingMaxSize {
		key := fmt.Sprint(i)
		r.recordPreviewBinding("other", key, key)
	}
	args["confirmed"] = true
	args["size_gb"] = 30
	if text, bad := h(ctx, args); !bad || c.writes != 0 || decode(t, text)["preview_reason"] != "changed_request" {
		t.Fatal(text)
	}
}

func TestSnapshotGuardCapacity(t *testing.T) {
	r := New(nil)
	var resource [sha256.Size]byte
	for i := range previewBindingMaxSize {
		if _, err := r.checkSnapshot("session", fmt.Sprint(i), "old", resource, false); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := r.checkSnapshot("other", "new", "key", resource, false); err == nil || clierrors.Reason(err) != clierrors.CodeServerBusy {
		t.Fatalf("full store: %v", err)
	}
	if issue, err := r.checkSnapshot("session", "0", "new", resource, true); err != nil || issue != changedRequest {
		t.Fatalf("old preview lost: %q, %v", issue, err)
	}
	r.DropConsentSession("session")
	if _, err := r.checkSnapshot("other", "new", "key", resource, false); err != nil {
		t.Fatal(err)
	}
}
