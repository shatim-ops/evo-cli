// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

const sampleProject = "00000000-0000-0000-0000-000000000001"

type sampleCall struct {
	t             *testing.T
	reg           *Registry
	tl            Tool
	ctx           context.Context
	args, current map[string]any
	root          string
	sent, planned int
	cut, missing  bool
	record        intent.Intent
}

func sampleMutation(kind string) ExternalOp {
	op := sampleExternalRead()
	op.Kind, op.MutationKind, op.ObjectKind = "mutation", kind, "widget"
	op.Verb, op.Name = kind, "sample_"+kind
	op.Module, op.Version, op.ManifestSHA256, op.Address = "sample", "1", strings.Repeat("a", 64), "https://example.invalid"
	op.TokenSource, op.ProjectProof, op.ReadAfter = "env", "object", "sample_get"
	op.Handler = nil
	op.Cost, op.EffectsEN, op.EffectsRU = "unknown", "Changes immediately", "Меняется сразу"
	op.SecretArgs, op.ObjectArgs = []string{"value"}, []string{"settings"}
	props := op.InputSchema["properties"].(map[string]any)
	props["name"], props["value"], props["settings"], props["wait"] = strProp("Name"), strProp("Value"), map[string]any{"type": "object"}, boolProp("Wait")
	if kind == "create" {
		op.IDArgName = ""
		delete(props, "id")
		delete(op.InputSchema, "required")
	} else {
		op.TargetArg = "id"
	}
	op.Plan = func(context.Context, map[string]any) (map[string]any, error) { return nil, nil }
	op.Send = func(context.Context, map[string]any) (string, bool) { panic("unexpected send") }
	return op
}

func sampleFixture(t *testing.T, kind, source string) *sampleCall {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	f := &sampleCall{t: t, root: root, ctx: WithConsentSession(t.Context(), "mcp:sample"),
		args:    map[string]any{"project_id": sampleProject, "name": "one", "value": "hidden-sample", "settings": map[string]any{"z": "nested-sample", "a": 1}, "wait": false},
		current: map[string]any{"id": "a", "state": "open"}}
	op := sampleMutation(kind)
	if kind != "create" {
		f.args["id"] = "a"
	}
	op.TokenSource = source
	op.Plan = func(ctx context.Context, args map[string]any) (map[string]any, error) {
		f.planned++
		if args["confirmed"] != nil || args["preview_id"] != nil || isReadOnlyPreview(ctx) {
			t.Fatal("incorrect preflight context")
		}
		if f.missing {
			return nil, clierrors.New(clierrors.CodeNotFound, "missing", "")
		}
		return f.current, nil
	}
	op.Send = func(ctx context.Context, args map[string]any) (string, bool) {
		if args["confirmed"] != nil || args["preview_id"] != nil || !secretsent.Sent(ctx) {
			t.Fatal("unsafe send")
		}
		if err := httpretry.NoteWriteStrict(ctx); err != nil {
			t.Fatal(err)
		}
		records := slices.DeleteFunc(f.pending(), func(in intent.Intent) bool { return in.ProjectID != args["project_id"] })
		if len(records) != 1 || !records[0].Sent || !records[0].InFlight() {
			t.Fatalf("send without its own marked record: %d", len(records))
		}
		f.record = records[0]
		f.sent++
		if f.cut {
			return `{"reason":"API_UNREACHABLE","error":"cut"}`, true
		}
		status := map[string]string{"create": "created", "update": "updated", "action": "accepted", "delete": "deleted"}[kind]
		return toJSON(map[string]any{"id": "a", "status": status}), false
	}
	var factory EngineFactory
	if source == "profile" {
		factory = func(map[string]any) (*engine.Engine, error) {
			e := &engine.Engine{}
			e.Config.ProjectID = sampleProject
			e.Config.KeyID = "sample"
			e.Config.Secret = "sample-profile"
			return e, nil
		}
	}
	r, err := NewWithExternal(factory, []ExternalOp{op})
	if err != nil {
		t.Fatal(err)
	}
	r.SetStateDir(root)
	f.reg = r
	f.tl, _ = r.Lookup(op.Name)
	return f
}

func (f *sampleCall) pending() []intent.Intent { return intent.Pending(intent.Dir(f.root)) }

func (f *sampleCall) call(id string) map[string]any {
	f.t.Helper()
	args := maps.Clone(f.args)
	if id != "" {
		args["confirmed"], args["preview_id"] = true, id
	}
	text, failed := f.tl.Handler(f.ctx, args)
	var out map[string]any
	if json.Unmarshal([]byte(text), &out) != nil || strings.Contains(text, "hidden-sample") || failed != (out["reason"] != nil || out["status"] == "confirmation_required") {
		f.t.Fatal("invalid or unsafe answer")
	}
	return out
}

func (f *sampleCall) preview() string {
	f.t.Helper()
	out := f.call("")
	if out["status"] != "confirmation_required" || stringArg(out, "preview_id") == "" {
		f.t.Fatalf("no preview: %v", out)
	}
	return stringArg(out, "preview_id")
}

func (f *sampleCall) interrupt() {
	f.t.Helper()
	f.cut = true
	if out := f.call(f.preview()); out["reason"] != "API_UNREACHABLE" || len(f.pending()) != 1 {
		f.t.Fatalf("cut: %v", out)
	}
	f.cut = false
}

func TestExternalOpRegistration(t *testing.T) {
	op := sampleMutation("action")
	list := sampleExternalRead()
	list.Kind, list.Name, list.Verb, list.IDArgName = "list", "sample_list", "list", ""
	delete(list.InputSchema["properties"].(map[string]any), "id")
	delete(list.InputSchema, "required")
	r, err := NewWithExternal(nil, []ExternalOp{sampleExternalRead(), list, op})
	if err != nil {
		t.Fatal(err)
	}
	tl, _ := r.Lookup(op.Name)
	p := tl.InputSchema["properties"].(map[string]any)
	if !tl.Mutating || !AlwaysNeedsConsent(tl) || p["preview_id"].(map[string]any)["description"] != "From the approved preview" || p["retry_confirmation"] != nil || !strings.Contains(tl.Description, consentNote) {
		t.Fatal("incomplete gate schema")
	}
	if op.InputSchema["properties"].(map[string]any)["preview_id"] != nil {
		t.Fatal("changed input schema")
	}
	for _, modify := range []func(*ExternalOp){
		func(e *ExternalOp) { e.Verb = op.Verb }, func(e *ExternalOp) { e.Module = "ledger" }, func(e *ExternalOp) { e.Name = op.Name }, func(e *ExternalOp) { e.Send = nil }, func(e *ExternalOp) { e.SecretArgs = []string{"id"} },
	} {
		other := sampleMutation("update")
		modify(&other)
		if r, err := NewWithExternal(nil, []ExternalOp{op, other}); err == nil || r != nil {
			t.Fatal("published conflicting operations")
		}
	}
}

func TestExternalMutationPassesGate(t *testing.T) {
	f := sampleFixture(t, "update", "env")
	out := f.call(sampleProject)
	if f.sent != 0 || len(f.pending()) != 0 || out["status"] != "confirmation_required" || !strings.Contains(toJSON(out["_untrusted"]), "preview") {
		t.Fatalf("invalid confirmation: %v", out)
	}
	if !strings.Contains(toJSON(out["preview"]), "***") {
		t.Fatal("no masking")
	}
	if got := f.call(stringArg(out, "preview_id")); got["status"] != "updated" || f.sent != 1 || f.planned != 2 || len(f.pending()) != 0 {
		t.Fatalf("approval: %v", got)
	}
}

func TestExternalMutationUsesInstanceDecl(t *testing.T) {
	f := sampleFixture(t, "action", "profile")
	if _, ok := decls[f.tl.Name]; ok || !f.reg.declOf(f.tl.Name).External {
		t.Fatal("unexpected declaration")
	}
	f.interrupt()
	if f.record.Key == nil || f.record.KeyFingerprint == "" {
		t.Fatal("missing profile attribution")
	}
	if got := f.call(f.preview()); got["status"] != "accepted" || len(f.pending()) != 0 {
		t.Fatalf("repeat: %v", got)
	}
}

func TestExternalIntentKeyless(t *testing.T) {
	for _, source := range []string{"file", "env"} {
		t.Run(source, func(t *testing.T) {
			f := sampleFixture(t, "update", source)
			f.interrupt()
			in := f.pending()[0]
			if !in.External || in.Module != "sample" || in.Version != "1" || in.Operation != f.tl.Name || in.ProjectID != sampleProject || in.TargetID != "a" || in.TokenSource != source || in.Key != nil || in.KeyFingerprint != "" || in.Name != "" || !slices.Contains(in.Args, "value") {
				t.Fatal("incorrect keyless attribution")
			}
			if notes := f.reg.PendingNotes(f.root); len(notes) == 0 || !strings.Contains(strings.Join(notes, " "), f.tl.Name) {
				t.Fatalf("missing note: %v", notes)
			}
		})
	}
}

func TestExternalIntentHasNoSecrets(t *testing.T) {
	f := sampleFixture(t, "update", "env")
	f.interrupt()
	digest := fmt.Sprintf("sha256:%x", sha256.Sum256([]byte(`{"a":1,"z":"nested-sample"}`)))
	var canon map[string]any
	if json.Unmarshal(f.record.Canon, &canon) != nil || canon["settings"] != digest || canon["value"] != nil {
		t.Fatal("unsafe canonical form")
	}
	err := filepath.WalkDir(f.root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if strings.Contains(string(b), "hidden-sample") || strings.Contains(string(b), "nested-sample") {
			t.Error("sensitive data on disk")
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestExternalCutCallAsksAgain(t *testing.T) {
	f := sampleFixture(t, "action", "env")
	f.interrupt()
	for range 2 {
		out := f.call("")
		if out["interrupted"] == nil || len(f.pending()) != 1 || !strings.Contains(toJSON(out["interrupted"]), f.record.ID) {
			t.Fatal("lost evidence on preview")
		}
		f.reg.CutCallAnswered(f.ctx, f.tl.Name, f.args, out["interrupted"])
	}
	if got := f.call(f.preview()); got["status"] != "accepted" || len(f.pending()) != 0 || f.sent != 2 {
		t.Fatalf("repeat %v", got)
	}
}

func TestExternalNameDoesNotSettle(t *testing.T) {
	f := sampleFixture(t, "create", "env")
	f.interrupt()
	f.args["name"] = "two"
	if f.record.Name != "" || f.record.TargetID != "" || f.call("")["interrupted"] == nil {
		t.Fatal("create matched by name")
	}
	f.args["project_id"] = "00000000-0000-0000-0000-000000000002"
	if f.call(f.preview())["status"] != "created" || len(f.pending()) != 1 {
		t.Fatal("unrelated success closed old record")
	}
}

func TestExternalOldPreviewAfterCut(t *testing.T) {
	f := sampleFixture(t, "action", "env")
	old := f.preview()
	f.args["name"] = "two"
	f.interrupt()
	f.args["name"] = "one"
	out := f.call(old)
	if out["status"] != "confirmation_required" || out["interrupted"] == nil || f.sent != 1 || len(f.pending()) != 1 {
		t.Fatal("old approval applied to a new send")
	}
}

func TestExternalDeleteAfterCut(t *testing.T) {
	old := i18n.Lang()
	defer i18n.SetLang(old)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		f := sampleFixture(t, "delete", "file")
		f.interrupt()
		f.missing = true
		out := f.call("")
		if out["reason"] != "NOT_FOUND" || !strings.Contains(strings.ToLower(toJSON(out)), i18n.T("previous deletion may have succeeded", "предыдущее удаление могло пройти")) || len(f.pending()) != 0 {
			t.Fatalf("missing delete: %v", out)
		}
	}
}

func TestExternalPreviewBinding(t *testing.T) {
	for name, change := range map[string]func(*sampleCall){
		"session":   func(f *sampleCall) { f.ctx = WithConsentSession(f.ctx, "mcp:other") },
		"module":    func(f *sampleCall) { f.tl.Decl.Op.Module = "ledger" },
		"version":   func(f *sampleCall) { f.tl.Decl.Op.Version = "2" },
		"manifest":  func(f *sampleCall) { f.tl.Decl.Op.ManifestSHA256 = strings.Repeat("b", 64) },
		"address":   func(f *sampleCall) { f.tl.Decl.Op.Address = "https://api.cloud.ru" },
		"operation": func(f *sampleCall) { f.tl.Decl.Op.Name = "sample_action" },
		"project":   func(f *sampleCall) { f.args["project_id"] = "00000000-0000-0000-0000-000000000002" },
		"secret":    func(f *sampleCall) { f.args["value"] = "other" },
		"wait":      func(f *sampleCall) { f.args["wait"] = true },
		"object":    func(f *sampleCall) { f.args["settings"] = map[string]any{"a": 2} },
		"id":        func(f *sampleCall) { f.current["id"] = "b" },
		"field":     func(f *sampleCall) { f.current["state"] = "closed" },
		"interrupted": func(f *sampleCall) {
			in, err := intent.Open(intent.Dir(f.root), intent.Intent{External: true, Tool: f.tl.Name, Module: "sample", Operation: f.tl.Name, ProjectID: sampleProject, TargetID: "a", Sent: true, Ended: true})
			if err != nil || in.ID == "" {
				t.Fatal(err)
			}
		},
		"expired": func(f *sampleCall) {
			prev := clock.Now
			clock.Now = func() time.Time { return prev().Add(31 * time.Minute) }
			f.t.Cleanup(func() { clock.Now = prev })
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := sampleFixture(t, "update", "env")
			id := f.preview()
			change(f)
			out := f.call(id)
			if out["status"] != "confirmation_required" || stringArg(out, "preview_id") == "" || out["preview_id"] == id || f.sent != 0 {
				t.Fatalf("binding accepted: %v", out)
			}
		})
	}
	f := sampleFixture(t, "update", "env")
	id := f.preview()
	f.args["settings"] = map[string]any{"a": 1, "z": "nested-sample"}
	if f.call(id)["status"] != "updated" || f.call(id)["status"] != "confirmation_required" || f.sent != 1 {
		t.Fatal("order or reuse")
	}
}

func TestExternalHistoryOutcome(t *testing.T) {
	for kind, want := range map[string]string{"create": history.Created, "update": history.Changed, "action": history.Changed, "delete": history.Deleted} {
		f := sampleFixture(t, kind, "file")
		f.interrupt()
		f.call(f.preview())
		j, err := history.ReadAll(history.DirOf(intent.Dir(f.root)), nil)
		if err != nil || len(j.Lines) < 2 {
			t.Fatalf("history %v %v", j, err)
		}
		for i, line := range j.Lines {
			expected := history.Unknown
			if i == len(j.Lines)-1 {
				expected = want
			}
			if line.Kind != "sample/widget" || line.Outcome != expected || line.Name != "" {
				t.Errorf("history line %+v", line)
			}
		}
	}
}

func TestExternalTargetInFlight(t *testing.T) {
	f := sampleFixture(t, "update", "env")
	send := f.tl.Decl.Op.Send
	f.tl.Decl.Op.Send = func(ctx context.Context, args map[string]any) (string, bool) {
		if len(f.reg.callsGoingOn(ctx, f.tl.Name, args)) != 1 || len(f.reg.cutCalls(ctx, f.tl.Name, args)) != 0 {
			t.Error("live operation missing or counted as interrupted")
		}
		if f.call("")["reason"] != "API_RATE_LIMITED" {
			t.Error("concurrent call admitted")
		}
		f.args["id"] = "b"
		if f.call("")["status"] != "confirmation_required" {
			t.Error("unrelated target blocked")
		}
		return send(ctx, args)
	}
	if f.call(f.preview())["status"] != "updated" || f.sent != 1 {
		t.Fatal("wrong send count")
	}
}
