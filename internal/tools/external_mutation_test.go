// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bufio"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/gateway"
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
	op.CallerFingerprint = func(context.Context) (string, error) { return "fixture", nil }
	op.Cost, op.EffectsEN, op.EffectsRU = "unknown", "Changes immediately", "Меняется сразу"
	op.SecretArgs, op.ObjectArgs = []string{"value"}, []string{"settings"}
	props := op.InputSchema["properties"].(map[string]any)
	props["name"], props["value"], props["settings"], props["active"] = strProp("Name"), strProp("Value"), map[string]any{"type": "object"}, boolProp("Active")
	if kind == "create" {
		op.IDArgName = ""
		delete(props, "id")
		delete(op.InputSchema, "required")
	} else {
		op.TargetArg = "id"
	}
	op.Plan = func(context.Context, map[string]any) (map[string]any, error) { return nil, nil }
	op.Send = func(context.Context, map[string]any, func() error) (string, bool) { panic("unexpected send") }
	return op
}

func sampleFixture(t *testing.T, kind, source string) *sampleCall {
	t.Helper()
	root := t.TempDir()
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	f := &sampleCall{t: t, root: root, ctx: WithConsentSession(t.Context(), "mcp:sample"),
		args:    map[string]any{"project_id": sampleProject, "name": "one", "value": "hidden-sample", "settings": map[string]any{"z": "nested-sample", "a": 1}, "active": false},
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
	op.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
		if err := begin(); err != nil {
			return errResult(err), true
		}
		if args["confirmed"] != nil || args["preview_id"] != nil || !secretsent.Sent(ctx) {
			t.Fatal("unsafe send")
		}
		if err := httpretry.NoteWriteStrict(ctx); err != nil {
			t.Fatal(err)
		}
		// Previous interrupted receipts remain visible until Send returns.
		records := slices.DeleteFunc(f.pending(), func(in intent.Intent) bool {
			return in.ProjectID != args["project_id"] || !in.InFlight()
		})
		if len(records) != 1 || !records[0].Sent {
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
			e.Config.Profile = "default"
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
		func(e *ExternalOp) { e.Verb = op.Verb }, func(e *ExternalOp) { e.Module = "ledger" }, func(e *ExternalOp) { e.Name = op.Name }, func(e *ExternalOp) { e.Send = nil }, func(e *ExternalOp) { e.CallerFingerprint = nil }, func(e *ExternalOp) { e.SecretArgs = []string{"id"} },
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
	const fp = "caller-fingerprint-canary"
	f.tl.Decl.Op.CallerFingerprint = func(context.Context) (string, error) { return fp, nil }
	if strings.Contains(toJSON(f.call("")), fp) {
		t.Fatal("caller fingerprint in preview")
	}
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
		if strings.Contains(string(b), fp) || strings.Contains(string(b), "hidden-sample") || strings.Contains(string(b), "nested-sample") {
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
		if out["reason"] != "NOT_FOUND" || !strings.Contains(strings.ToLower(toJSON(out)), i18n.T("remain open", "остаются открытыми")) || !strings.Contains(toJSON(out), "evo intent close") || len(f.pending()) != 1 {
			t.Fatalf("missing delete: %v", out)
		}
	}
}

func TestExternalPreviewBinding(t *testing.T) {
	for name, change := range map[string]func(*sampleCall){
		"caller": func(f *sampleCall) {
			f.tl.Decl.Op.CallerFingerprint = func(context.Context) (string, error) { return "other-caller", nil }
		},
		"source":    func(f *sampleCall) { f.tl.Decl.Op.TokenSource = "file" },
		"session":   func(f *sampleCall) { f.ctx = WithConsentSession(f.ctx, "mcp:other") },
		"module":    func(f *sampleCall) { f.tl.Decl.Op.Module = "ledger" },
		"version":   func(f *sampleCall) { f.tl.Decl.Op.Version = "2" },
		"manifest":  func(f *sampleCall) { f.tl.Decl.Op.ManifestSHA256 = strings.Repeat("b", 64) },
		"address":   func(f *sampleCall) { f.tl.Decl.Op.Address = "https://api.cloud.ru" },
		"operation": func(f *sampleCall) { f.tl.Decl.Op.Name = "sample_action" },
		"project":   func(f *sampleCall) { f.args["project_id"] = "00000000-0000-0000-0000-000000000002" },
		"secret":    func(f *sampleCall) { f.args["value"] = "other" },
		"active":    func(f *sampleCall) { f.args["active"] = true },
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
			if name == "caller" {
				records, err := intent.ReadRecords(intent.Dir(f.root), nil)
				if err != nil || len(records) != 0 || strings.Contains(toJSON(out), "other-caller") {
					t.Fatalf("caller change: %d receipts, read error %v, or leaked fingerprint", len(records), err)
				}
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

// Override the reply only after the fixture has sent a counted write.
func (f *sampleCall) replyAfterSend(reply func() (string, bool)) {
	send := f.tl.Decl.Op.Send
	f.tl.Decl.Op.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
		if text, failed := send(ctx, args, begin); failed {
			return text, true
		}
		return reply()
	}
}

func TestExternalRejectedRetryAtCancellation(t *testing.T) {
	for _, reason := range []string{clierrors.CodeNotFound, clierrors.CodeAuthFailed, clierrors.CodeAPIRateLimited, clierrors.CodeAPIError} {
		t.Run(reason, func(t *testing.T) {
			f := sampleFixture(t, "update", "env")
			f.interrupt()
			old := f.record.ID
			ctx, cancel := context.WithCancel(f.ctx)
			defer cancel()
			f.ctx = ctx
			f.replyAfterSend(func() (string, bool) {
				cancel()
				if reason == clierrors.CodeAPIError {
					return gateway.ExternalRefusal("refused"), true
				}
				return errResult(clierrors.New(reason, "rejected", "")), true
			})
			f.call(f.preview())
			if left := f.pending(); f.sent != 2 || len(left) != 1 || left[0].ID != old {
				t.Fatal("a concurrent cancellation must not replace the earlier receipt on rejection")
			}
		})
	}
}

func TestExternalSuccessWithoutEvidence(t *testing.T) {
	for kind, answer := range map[string]string{"create": `{"status":"created"}`, "delete": `{"status":"deletion_requested","id":"a"}`} {
		t.Run(kind, func(t *testing.T) {
			f := sampleFixture(t, kind, "profile")
			f.replyAfterSend(func() (string, bool) { return answer, false })
			f.call(f.preview())
			if left := f.pending(); len(left) != 1 || left[0].ID != f.record.ID || !left[0].Ended || left[0].InFlight() {
				t.Fatal("unknown outcome must leave an ended, open receipt")
			}
		})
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
	f.tl.Decl.Op.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
		if err := begin(); err != nil {
			return errResult(err), true
		}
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
		return send(ctx, args, func() error { return nil })
	}
	if f.call(f.preview())["status"] != "updated" || f.sent != 1 {
		t.Fatal("wrong send count")
	}
}

func TestExternalCutSurvivesUnsentRetry(t *testing.T) {
	for _, failure := range []string{"discovery", "budget", "deadline"} {
		t.Run(failure, func(t *testing.T) {
			f := sampleFixture(t, "action", "env")
			f.interrupt()
			old := f.record.ID
			id := f.preview()
			original := f.ctx
			switch failure {
			case "budget":
				f.reg.SetCallBudget(29 * time.Second)
			case "deadline":
				var cancel context.CancelFunc
				f.ctx, cancel = context.WithTimeout(f.ctx, 29*time.Second)
				defer cancel()
			}
			syncs := 0
			syncFile := intent.DurableSyncFile
			t.Cleanup(func() { intent.DurableSyncFile = syncFile })
			intent.DurableSyncFile = func(file *os.File) error {
				syncs++
				return syncFile(file)
			}
			discovered := false
			f.tl.Decl.Op.Send = func(_ context.Context, _ map[string]any, begin func() error) (string, bool) {
				if err := begin(); err != nil {
					return errResult(err), true
				}
				discovered = true
				if len(f.pending()) != 2 {
					t.Error("previous receipt must remain open during discovery")
				}
				return `{"reason":"API_UNREACHABLE","error":"discovery failed"}`, true
			}
			if out := f.call(id); out["reason"] == nil || discovered != (failure == "discovery") {
				t.Fatalf("retry result %v, discovery %v", out, discovered)
			}
			if failure != "discovery" && syncs != 0 {
				t.Errorf("wrote a receipt with insufficient time: %d syncs", syncs)
			}
			f.ctx = original
			f.reg.SetCallBudget(0)
			if rows := f.pending(); len(rows) != 1 || rows[0].ID != old || !strings.Contains(toJSON(f.call("")["interrupted"]), old) {
				t.Fatal("lost the original interruption or kept an unsent intent")
			}
		})
	}
}

func TestExternalPreviewResolvedProject(t *testing.T) {
	f := sampleFixture(t, "update", "profile")
	delete(f.args, "project_id")
	preview := f.call("")
	shown := preview["preview"].(map[string]any)["arguments"].(map[string]any)
	f.args["project_id"] = shown["project_id"]
	if f.args["project_id"] != sampleProject || f.call(stringArg(preview, "preview_id"))["status"] != "updated" || f.sent != 1 {
		t.Fatal("explicitly repeating the resolved project invalidated approval")
	}
}

func TestExternalSecretRefusal(t *testing.T) {
	for _, arg := range []string{"secret", "object"} {
		t.Run(arg, func(t *testing.T) {
			f := sampleFixture(t, "update", "file")
			if arg == "object" {
				f.tl.Decl.Op.SecretArgs = nil
				delete(f.args, "value")
			} else {
				f.tl.Decl.Op.ObjectArgs = nil
				delete(f.args, "settings")
			}
			f.tl.Decl.Op.Send = func(ctx context.Context, _ map[string]any, begin func() error) (string, bool) {
				if err := begin(); err != nil {
					return errResult(err), true
				}
				if err := httpretry.NoteWriteStrict(ctx); err != nil {
					t.Fatal(err)
				}
				return `{"reason":"API_ERROR","_api_refused":true,"error":"never-print"}`, true
			}
			out := f.call(f.preview())
			text := toJSON(out)
			if out["reason"] != "API_ERROR" || !strings.Contains(text, "refused") || strings.Contains(text, "unknown") ||
				strings.Contains(text, "never-print") || out[apiRefusedField] != nil || stringArg(out, "hint") == "" || len(f.pending()) != 0 {
				t.Errorf("definite refusal lost or exposed provider data: %v", out)
			}
		})
	}
}

func TestExternalHistoryWithoutModules(t *testing.T) {
	f := sampleFixture(t, "update", "env")
	f.interrupt()
	if f.call(f.preview())["status"] != "updated" {
		t.Fatal("retry failed")
	}
	root := f.root
	dir := history.DirOf(intent.Dir(root))
	created := history.Line{
		Tool: "redis_create", Kind: resourceKind("redis_create"), Outcome: history.Created,
		Time: clock.Now().UTC().Format(time.RFC3339), ProjectID: sampleProject, StateDir: root,
		ResourceID: "a", OperationID: "op", IntentID: "0100000000000001",
	}
	subnet := created
	subnet.Tool, subnet.Kind = "subnet_create", resourceKind("subnet_create")
	subnet.OperationID, subnet.CreateReceipt, subnet.IntentID = "", true, "0100000000000002"
	for _, line := range []history.Line{created, subnet} {
		if err := history.Append(dir, line); err != nil {
			t.Fatal(err)
		}
	}
	r := New(nil)
	r.SetStateDir(root)
	a, _ := callHistory(t, r, nil)
	seenUnknown, seenChanged := false, false
	for _, l := range a.Lines {
		if l.Tool == f.tl.Name {
			if l.Check != "" || l.Kind != "sample/widget" {
				t.Errorf("unsafe check or wrong kind: %+v", l)
			}
			seenUnknown = seenUnknown || l.Outcome == history.Unknown
			seenChanged = seenChanged || l.Outcome == history.Changed
		}
	}
	if a.Skipped != 0 || !seenUnknown || !seenChanged {
		t.Errorf("missing external history, skipped=%d", a.Skipped)
	}
	for _, name := range []string{"redis_delete", "subnet_delete"} {
		if p := r.journalProvenance(name, sampleProject, "a"); p.CreatedByEvo != engine.ProvenanceYes {
			t.Errorf("%s lost creation evidence: %+v", name, p)
		}
	}
	pruned, err := history.Prune(dir, clock.Now().AddDate(1, 0, 0), r.historyCheck)
	if err != nil || len(pruned.Retired) == 0 {
		t.Fatalf("pruning %+v, %v", pruned, err)
	}
	live, err := os.ReadFile(filepath.Join(dir, history.LiveName))
	if err != nil || strings.Contains(string(live), f.record.ID) || !strings.Contains(string(live), created.IntentID) {
		t.Fatalf("incorrect retained receipts: %v", err)
	}
}

func TestExternalHistoryNamespace(t *testing.T) {
	f := sampleFixture(t, "action", "env")
	plain := New(nil)
	line := history.Line{Tool: f.tl.Name, Kind: "sample/widget"}
	if !plain.historyCheck(line) || !f.reg.historyCheck(line) {
		t.Error("valid external history rejected")
	}
	if f.reg.historyCheck(history.Line{Tool: f.tl.Name, Kind: "sample/other"}) || f.reg.historyCheck(history.Line{Tool: "sample_other", Kind: "sample/widget"}) {
		t.Error("unknown operation or mismatched kind accepted in mounted group")
	}
	for _, l := range []history.Line{
		{Tool: "disk_create", Kind: "sample/widget"}, {Tool: "login", Kind: "sample/widget"},
		{Tool: f.tl.Name, Kind: "disk"}, {Tool: "disk_other", Kind: "disk/widget"},
		{Tool: "tools_other", Kind: "tools/widget"}, {Tool: "sample_other", Kind: "ledger/widget"},
		{Tool: "sample_", Kind: "sample/widget"}, {Tool: "sample_bad-name", Kind: "sample/widget"},
		{Tool: "sample_action", Kind: "sample/widget/other"}, {Tool: "sample_action", Kind: "sample/"},
		{Tool: "sample_action", Kind: "sample/widget", Reason: "BAD_REASON"},
	} {
		if plain.historyCheck(l) || f.reg.historyCheck(l) {
			t.Errorf("accepted mismatched history: %+v", l)
		}
	}
	in, err := intent.Open(intent.Dir(f.root), intent.Intent{
		External: true, Module: "ledger", Tool: f.tl.Name, ProjectID: sampleProject,
		StartedAt: clock.Now(), Sent: true, Ended: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer intent.Discard(in)
	for _, tc := range []struct {
		reg         *Registry
		kind, check string
	}{{f.reg, "sample/widget", "sample_get"}, {plain, "ledger", ""}} {
		tc.reg.SetStateDir(f.root)
		a, _ := callHistory(t, tc.reg, nil)
		if len(a.Live) != 1 || a.Live[0].Kind != tc.kind || a.Live[0].Check != tc.check {
			t.Errorf("open receipt: %+v", a.Live)
		}
	}
}

func TestExternalUUIDCaseCutAndLock(t *testing.T) {
	const lowerUUID = "11111111-1111-4111-8111-11111111111a"
	const upperUUID = "11111111-1111-4111-8111-11111111111A"

	f := sampleFixture(t, "update", "env")
	f.args["id"] = lowerUUID
	f.interrupt()

	// Switching UUID case on retry must still match the interrupted intent.
	f.args["id"] = upperUUID
	cut := f.reg.cutCalls(f.ctx, f.tl.Name, f.args)
	if len(cut) != 1 {
		t.Fatalf("expected 1 interrupted call for uppercase UUID, got %d", len(cut))
	}
	res := f.call("")
	if res["interrupted"] == nil {
		t.Fatalf("expected interrupted warning in preview for uppercase UUID, got %#v", res)
	}

	// Parallel in-flight call with uppercase UUID must be blocked as concurrent.
	f2 := sampleFixture(t, "update", "env")
	f2.args["id"] = lowerUUID
	send := f2.tl.Decl.Op.Send
	f2.tl.Decl.Op.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
		if err := begin(); err != nil {
			return errResult(err), true
		}
		f2.args["id"] = upperUUID
		if len(f2.reg.callsGoingOn(ctx, f2.tl.Name, f2.args)) != 1 {
			t.Error("in-flight operation not matched for uppercase UUID")
		}
		if got := f2.call(""); got["reason"] != "API_RATE_LIMITED" {
			t.Errorf("concurrent uppercase UUID call admitted: %#v", got)
		}
		return send(ctx, args, func() error { return nil })
	}
	if f2.call(f2.preview())["status"] != "updated" || f2.sent != 1 {
		t.Fatal("wrong send count")
	}
}

func TestExternalObjectRejectsSecretsAndEmptyKeys(t *testing.T) {
	for _, raw := range []string{
		`{"": "x"}`,
		`{"settings": {"": "x"}}`,
		`{"settings": {"   ": "x"}}`,
		`{"settings": {"pass": "s"}}`,
		`{"settings": {"auth": "s"}}`,
		`{"settings": {"dsn": "postgres://user:MySecret@db/app"}}`,
		`{"settings": {"db_dsn": "s"}}`,
		`{"settings": {"DBDSN": "s"}}`,
		`{"settings": {"basic_auth": "s"}}`,
		`{"settings": {"API_AUTH": "s"}}`,
		`{"settings": {"DBPass": "s"}}`,
		`{"settings": {"APIToken": "s"}}`,
		`{"settings": {"AWSKey": "s"}}`,
		`{"settings": {"endpoint": "postgres://user:MySecret@db/app"}}`,
		`{"settings": {"endpoint": "123https://user:MySecret@db/app"}}`,
		`{"settings": {"endpoint": "[https://user:MySecret@db.internal]"}}`,
		`{"settings": {"endpoint": "error https://user:MySecret@db.internal: fail"}}`,
		`{"settings": {"endpoint": "use https://user:MySecret@db.internal!"}}`,
		`{"settings": {"endpoint": "https://user:pa[ss@db.internal fail"}}`,
		`{"settings": {"nested": ["postgres://user:MySecret@db/app"]}}`,
		`{"settings": {"пароль": "s"}}`,
	} {
		err := CheckExternalJSON([]byte(raw), "secret_dsn")
		if err == nil {
			t.Fatalf("expected CheckExternalJSON(%s) to fail", raw)
		}
		if strings.Contains(err.Error(), "MySecret") {
			t.Fatalf("secret leaked in error: %v", err)
		}
	}
	// Legitimate declared secret:true argument carrying a URL with password must remain accepted.
	if err := CheckExternalJSON([]byte(`{"secret_dsn": "postgres://user:MySecret@db/app"}`), "secret_dsn"); err != nil {
		t.Fatalf("declared secret arg rejected: %v", err)
	}
}

func TestExternalJSONNumericBoundaries(t *testing.T) {
	// Out-of-range float (1e400) must fail early with USAGE before consent.
	if err := CheckExternalJSON([]byte(`{"settings": {"n": 1e400}}`)); err == nil {
		t.Fatal("accepted non-finite JSON number 1e400")
	}
	// Large int64 (> 2^53) must pass CheckExternalJSON and remain exact through preview->confirmed.
	const bigInt = `9007199254740993`
	if err := CheckExternalJSON([]byte(`{"settings": {"big": ` + bigInt + `}}`)); err != nil {
		t.Fatalf("rejected exact int64 > 2^53: %v", err)
	}
	f := sampleFixture(t, "update", "env")
	var parsed map[string]any
	dec := json.NewDecoder(strings.NewReader(`{"big":` + bigInt + `}`))
	dec.UseNumber()
	if err := dec.Decode(&parsed); err != nil {
		t.Fatal(err)
	}
	f.args["settings"] = parsed
	var sentBig string
	origSend := f.tl.Decl.Op.Send
	f.tl.Decl.Op.Send = func(ctx context.Context, args map[string]any, begin func() error) (string, bool) {
		m := args["settings"].(map[string]any)
		sentBig = fmt.Sprint(m["big"])
		return origSend(ctx, args, begin)
	}
	if got := f.call(f.preview()); got["status"] != "updated" || f.sent != 1 {
		t.Fatalf("bigInt preview->confirmed failed: %#v", got)
	}
	if sentBig != bigInt {
		t.Fatalf("bigInt rounded during preview->confirmed: got %q, want %q", sentBig, bigInt)
	}
}

// After preflight, LockCreate polls Done only on contention. With the
// reservation held, executeExternal checks Deadline just before beginIntent.
// Observe the first of those checks without changing either result.
type externalReservationContext struct {
	context.Context
	once    sync.Once
	reached func(waiting bool)
}

func (c *externalReservationContext) Done() <-chan struct{} {
	c.once.Do(func() { c.reached(true) })
	return c.Context.Done()
}

func (c *externalReservationContext) Deadline() (time.Time, bool) {
	c.once.Do(func() { c.reached(false) })
	return c.Context.Deadline()
}

func (f *sampleCall) confirmAtReservation(id string, reached func(waiting bool)) map[string]any {
	f.t.Helper()
	// Instrument only Execute. Preflight creates and cancels its own context.
	r, tool := f.reg, f.tl
	plan := r.externalPlanner(tool)
	gate := r.gated(tool.Name, func(ctx context.Context, args map[string]any) (*Plan, error) {
		p, err := plan(ctx, args)
		if err != nil {
			return nil, err
		}
		execute := p.Execute
		p.Execute = func(ctx context.Context) (string, bool) {
			return execute(&externalReservationContext{Context: ctx, reached: reached})
		}
		return p, nil
	})
	defer func() { f.tl = tool }()
	f.tl.Handler = r.budgeted(tool.Name, r.buildUncheckedTool(tool, gate))
	return f.call(id)
}

const sampleLockTarget = "11111111-1111-4111-8111-11111111111a"

func TestHelperExternalLockProcess(t *testing.T) {
	root := os.Getenv("EVO_TEST_EXT_LOCK_ROOT")
	if root == "" {
		return
	}
	kind := os.Getenv("EVO_TEST_EXT_LOCK_KIND")
	f := sampleFixture(t, kind, "env")
	f.root = root
	f.reg.SetStateDir(root)
	if kind == "update" {
		f.args["id"], f.current["id"] = sampleLockTarget, sampleLockTarget
	}
	// Each event must be acknowledged by the other process. In particular,
	// no timeout or scheduler delay can silently release the reservation.
	pause := func(event string) {
		t.Helper()
		fmt.Println(event)
		var signal [1]byte
		if _, err := os.Stdin.Read(signal[:]); err != nil || signal[0] != '+' {
			t.Fatalf("missing acknowledgement for %s: %v", event, err)
		}
	}
	f.tl.Decl.Op.Send = func(ctx context.Context, _ map[string]any, begin func() error) (string, bool) {
		if err := begin(); err != nil {
			return errResult(err), true
		}
		if err := httpretry.NoteWriteStrict(ctx); err != nil {
			t.Fatal(err)
		}
		f.sent++
		pause("sent")
		return toJSON(map[string]any{"id": sampleLockTarget, "status": "updated"}), false
	}
	out := f.confirmAtReservation(f.preview(), func(waiting bool) {
		if waiting {
			t.Fatal("first process waited on an uncontested reservation")
		}
		pause("reserved")
	})
	if f.sent != 1 || out["status"] != "updated" {
		t.Fatalf("unexpected first result: sent=%d status=%v", f.sent, out["status"])
	}
}

func TestExternalLockCreateTwoProcesses(t *testing.T) {
	for _, kind := range []string{"update", "create"} {
		t.Run(kind, func(t *testing.T) {
			// The test process is the contender. Keep a separate, unused
			// approval in the recovery session for the same operation.
			t.Setenv("EVO_TEST_EXT_LOCK_ROLE", "second")
			f := sampleFixture(t, kind, "env")
			if kind == "update" {
				f.args["id"], f.current["id"] = strings.ToUpper(sampleLockTarget), sampleLockTarget
			}
			recovery := f.ctx
			old := f.preview()
			f.ctx = WithConsentSession(f.ctx, "mcp:second")
			approval := f.preview()

			exe, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestHelperExternalLockProcess$")
			cmd.Env = []string{
				"EVO_TEST_EXT_LOCK_ROLE=first", "EVO_TEST_EXT_LOCK_ROOT=" + f.root, "EVO_TEST_EXT_LOCK_KIND=" + kind,
				"TMPDIR=" + f.root, "TEMP=" + f.root, "TMP=" + f.root, "GORACE=atexit_sleep_ms=0",
			}
			cmd.Stderr = os.Stderr
			stdout, err := cmd.StdoutPipe()
			if err != nil {
				t.Fatal(err)
			}
			stdin, err := cmd.StdinPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() {
				if cmd.ProcessState == nil {
					_ = cmd.Process.Kill()
					_ = cmd.Wait()
				}
			}()
			events := bufio.NewScanner(stdout)
			expect := func(event string) {
				t.Helper()
				if !events.Scan() || events.Text() != event {
					t.Fatalf("expected %s, got %q (%v)", event, events.Text(), events.Err())
				}
			}
			resume := func() {
				t.Helper()
				if _, err := stdin.Write([]byte("+")); err != nil {
					t.Fatal(err)
				}
			}
			expect("reserved")
			waited := false
			out := f.confirmAtReservation(approval, func(waiting bool) {
				if !waiting {
					t.Fatal("second process acquired a separate reservation before Open")
				}
				waited = true
				dir := intent.Dir(f.root)
				if records, err := intent.ReadRecords(dir, nil); err != nil || len(records) != 0 {
					t.Fatalf("receipt published before contention: count=%d err=%v", len(records), err)
				}
				// A cancelled probe can acquire a free lock but cannot wait.
				target := strings.ToLower(stringArg(f.args, "id"))
				scope, err := json.Marshal([]string{"external", "sample", f.tl.Name, sampleProject, target})
				if err != nil {
					t.Fatal(err)
				}
				probe, stop := context.WithCancel(t.Context())
				stop()
				lock, err := intent.LockCreate(probe, dir, string(scope))
				if lock != nil {
					lock.Close()
				}
				if err != context.Canceled {
					t.Fatalf("expected the shared reservation to be held, got %v", err)
				}
				resume()
			})
			if !waited || out["reason"] != "API_RATE_LIMITED" || f.sent != 0 {
				t.Fatalf("contender: waited=%t reason=%v sent=%d", waited, out["reason"], f.sent)
			}
			expect("sent")
			live := f.pending()
			if len(live) != 1 || !live[0].Sent || !live[0].InFlight() || live[0].PID != cmd.Process.Pid {
				t.Fatal("expected one live sent receipt owned by the first process")
			}
			if kind == "update" {
				resume()
				if err := cmd.Wait(); err != nil || len(f.pending()) != 0 {
					t.Fatalf("first process did not complete cleanly: %v", err)
				}
				return
			}
			if err := cmd.Process.Kill(); err != nil {
				t.Fatal(err)
			}
			if err := cmd.Wait(); err == nil || ctx.Err() != nil {
				t.Fatalf("expected abrupt exit before the reply: %v", err)
			}
			f.ctx = recovery
			for _, id := range []string{old, ""} {
				reply := f.call(id)
				cut, _ := reply["interrupted"].(map[string]any)
				fresh := stringArg(reply, "preview_id")
				if reply["status"] != "confirmation_required" || fresh == "" || fresh == old ||
					toJSON(cut["ids"]) != toJSON([]string{live[0].ID}) || f.sent != 0 {
					t.Fatalf("expected renewed approval for the interrupted create, sent=%d", f.sent)
				}
				pending := f.pending()
				if len(pending) != 1 || pending[0].ID != live[0].ID || !pending[0].Sent || pending[0].InFlight() {
					t.Fatal("interrupted receipt lost or still owned after the crash")
				}
			}
		})
	}
}

func TestExternalOpReservedCLIArgs(t *testing.T) {
	for _, name := range []string{
		"dry_run", "yes", "json", "verbose", "no_color", "help", "version",
		"modules", "module_token_source", "module_tokens_dir",
		"arg", "args", "args_json", "args_file", "confirm_preview",
		"wait", "wait_seconds", "dry-run", "args-file",
	} {
		t.Run(name, func(t *testing.T) {
			op := sampleMutation("create")
			props := op.InputSchema["properties"].(map[string]any)
			props[name] = strProp("Input")
			if name == "args" {
				op.SecretArgs = append(op.SecretArgs, name)
			}
			if r, err := NewWithExternal(nil, []ExternalOp{op}); err == nil || r != nil {
				t.Fatal("reserved argument registered")
			}
		})
	}
}

func TestExternalCutMissingTarget(t *testing.T) {
	for _, kind := range []string{"update", "delete", "action"} {
		t.Run(kind, func(t *testing.T) {
			f := sampleFixture(t, kind, "env")
			f.interrupt()
			f.missing = true
			got := f.call("")
			if left := f.pending(); got["reason"] != "NOT_FOUND" || f.sent != 1 || len(left) != 1 || left[0].ID != f.record.ID {
				t.Fatal("wrong settlement for missing target")
			}
			if kind != "action" && !strings.Contains(toJSON(got), "evo intent close") {
				t.Fatalf("missing review instructions: %v", got)
			}
			f.missing = false
			if !strings.Contains(toJSON(f.call("")["interrupted"]), f.record.ID) {
				t.Fatal("lost warning after access was restored")
			}
		})
	}
}
