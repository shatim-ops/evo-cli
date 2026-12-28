// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/gatewayworld"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func TestEmbeddedOfflineRegistry(t *testing.T) {
	for _, factory := range []EngineFactory{nil, func(map[string]any) (*engine.Engine, error) { t.Fatal("profile read for metadata"); return nil, nil }} {
		r := New(factory)
		if len(r.Tools()) != 205 || len(r.Groups()) != 28 {
			t.Fatalf("offline registry: %d tools, %d groups", len(r.Tools()), len(r.Groups()))
		}
		counts := map[string]int{}
		for name := range gatewayworld.EmbeddedArgs() {
			op, ok := r.Lookup(name)
			if !ok || op.Handler == nil || !op.Decl.Project || !op.UntrustedOutput {
				t.Fatalf("incomplete registration: %s", name)
			}
			counts[op.Group]++
		}
		if counts["wf"] != 13 || counts["cnapp"] != 6 || counts["repo"] != 4 {
			t.Fatal(counts)
		}
	}
}

// The directory and embedded gateway open their receipt inside Send,
// after approval is consumed. Probe that boundary on a private copy of the
// operation. The normal built-in handler path remains unchanged.
func probeIntent(t *testing.T, r *Registry, tool Tool, handler Handler) Handler {
	if !tool.Decl.Embedded || !takesConsent(tool) {
		return r.intended(tool, handler)
	}
	return func(ctx context.Context, _ map[string]any) (string, bool) {
		t.Helper()
		eng, err := r.newEngine(nil)
		if err != nil {
			t.Fatal(err)
		}
		args := gatewayworld.EmbeddedArgs()[tool.Name]
		args["project_id"] = eng.Config.ProjectID
		ctx = withCallProject(withCallAuthPin(ctx), eng.Config.ProjectID)
		callAuthPinOf(ctx).setEngineIfEmpty(eng)
		ctx = context.WithValue(ctx, callRecordsKey{}, &callRecords{})
		op := *tool.Decl.Op
		tool.Decl.Op = &op
		op.Send = func(ctx context.Context, input map[string]any, begin func() error) (string, bool) {
			if err := begin(); err != nil {
				t.Fatal(err)
			}
			return handler(ctx, input)
		}
		return r.executeExternal(ctx, tool, args, nil)
	}
}

func TestEmbeddedConsentScope(t *testing.T) {
	r := contractReg(t, &contractRT{kind: "200"})
	r.SetProjectPolicy(projectscope.New([]string{contractID}))
	defer func(old http.RoundTripper) { httpretry.DefaultBase = old }(httpretry.DefaultBase)
	var reads, writes int
	const foreign = "00000000-0000-4000-8000-000000000999"
	httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.Method != http.MethodGet {
			writes++
		} else {
			reads++
		}
		if req.URL.Host != "repo.cloud.ru" {
			t.Fatalf("unexpected preflight destination %s", req.URL.Host)
		}
		resp, ok := gatewayworld.EmbeddedResponse(req, contractID)
		if !ok {
			t.Fatal("unexpected preflight")
		}
		data, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		resp.Body = io.NopCloser(strings.NewReader(strings.ReplaceAll(string(data), contractID, foreign)))
		return resp, nil
	})
	args := gatewayworld.EmbeddedArgs()["wf_app_create"]
	tool, _ := r.Lookup("wf_app_create")
	for _, tc := range []struct {
		project string
		reads   int
	}{{foreign, 0}, {contractID, 1}} {
		args["project_id"] = tc.project
		out, failed := tool.Handler(t.Context(), args)
		if !failed || strings.Contains(out, "preview_id") || strings.Contains(out, foreign) && tc.reads > 0 || reads != tc.reads || writes != 0 {
			t.Fatalf("foreign project was not refused before consent: %d reads, %d writes: %s", reads, writes, out)
		}
	}
}

func TestEmbeddedPreviewAndManualReview(t *testing.T) {
	r := contractReg(t, &contractRT{kind: "200"})
	for name, args := range gatewayworld.EmbeddedArgs() {
		tool, _ := r.Lookup(name)
		op := tool.Decl.Op
		if !tool.Mutating {
			continue
		}
		args["project_id"] = contractID
		out, failed := tool.Handler(t.Context(), args)
		var reply struct {
			Status    string
			Marked    []string `json:"_untrusted"`
			Preview   struct{ Effects string }
			PreviewID string `json:"preview_id"`
		}
		if !failed || json.Unmarshal([]byte(out), &reply) != nil || reply.Status != "confirmation_required" || reply.PreviewID == "" || reply.Preview.Effects == "" {
			t.Fatalf("%s: missing preview: %s", name, out)
		}
		if !slices.Contains(reply.Marked, "preview") || !slices.Contains(reply.Marked, "message") {
			t.Errorf("%s: missing untrusted preview marker", name)
		}
		if name == "wf_app_update" && !strings.Contains(reply.Preview.Effects, args["branch"].(string)) {
			t.Errorf("%s: missing branch in effects: %s", name, reply.Preview.Effects)
		}
		in := intent.Intent{Tool: name, Operation: name, External: true, Module: op.Module, Version: op.Version, TokenSource: "profile",
			ProjectID: contractID, Counts: true, Sent: true, Ended: true}
		proof := map[string]any{"project_id": contractID}
		if op.MutationKind == "create" {
			in.Name = args["name"].(string)
		} else {
			in.TargetID = args[op.TargetArg].(string)
			in.Target = op.TargetArg + "=" + in.TargetID
			proof[op.TargetArg] = in.TargetID
		}
		in.ExternalCanon = marshalArgs(proof)
		cfg := config.Config{ProjectID: contractID}
		if err := CheckManualIntentScope(in, cfg); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if op.MutationKind == "create" {
			checkEmbeddedCreateScope(t, tool, in, cfg)
		} else {
			bad := in
			bad.Target, bad.TargetID = "", ""
			if CheckManualIntentScope(bad, cfg) == nil {
				t.Errorf("%s accepted a missing target", name)
			}
			bad.Name = "sample"
			bad.ExternalCanon = marshalArgs(map[string]any{"project_id": contractID})
			if CheckManualIntentScope(bad, cfg) == nil {
				t.Errorf("%s accepted a create receipt without a target", name)
			}
		}
		for _, mutate := range []func(*intent.Intent){
			func(in *intent.Intent) { in.TokenSource = "env" },
			func(in *intent.Intent) { in.Module = "foreign" },
			func(in *intent.Intent) { in.External = false },
			func(in *intent.Intent) { in.ExternalCanon = nil },
			func(in *intent.Intent) { in.TargetID = "other" },
			func(in *intent.Intent) { in.Version = "other" },
			func(in *intent.Intent) { in.Target = "other=" + in.TargetID },
			func(in *intent.Intent) { in.Operation = "other" },
			func(in *intent.Intent) { in.ProjectID = "" },
		} {
			bad := in
			mutate(&bad)
			if CheckManualIntentScope(bad, cfg) == nil {
				t.Errorf("%s accepted changed receipt", name)
			}
		}
	}
}

func checkEmbeddedCreateScope(t *testing.T, tool Tool, in intent.Intent, cfg config.Config) {
	t.Helper()
	in.Ended = false
	if err := CheckManualIntentScope(in, cfg); err != nil {
		t.Errorf("%s: interrupted create: %v", in.Tool, err)
	}
	checkEmbeddedCreateNames(t, tool, in, cfg)
	const foreign = "00000000-0000-4000-8000-000000000999"
	for label, mutate := range map[string]func(*intent.Intent){
		"target":          func(in *intent.Intent) { in.Target = "id=" + contractID },
		"foreign project": func(in *intent.Intent) { in.ProjectID = foreign },
		"foreign proof":   func(in *intent.Intent) { in.ExternalCanon = marshalArgs(map[string]any{"project_id": foreign}) },
		"unsupported data": func(in *intent.Intent) {
			in.ExternalCanon = marshalArgs(map[string]any{"project_id": contractID, "id": contractID})
		},
		"extra field alongside name": func(in *intent.Intent) {
			in.ExternalCanon = marshalArgs(map[string]any{"project_id": contractID, "name": in.Name, "id": contractID})
		},
		"mismatched name": func(in *intent.Intent) {
			in.ExternalCanon = marshalArgs(map[string]any{"project_id": contractID, "name": strings.ToUpper(in.Name)})
		},
		"duplicate key": func(in *intent.Intent) {
			in.ExternalCanon = []byte(`{"project_id":"` + foreign + `","project_id":"` + contractID + `"}`)
		},
	} {
		bad := in
		mutate(&bad)
		if CheckManualIntentScope(bad, cfg) == nil {
			t.Errorf("%s accepted %s", in.Tool, label)
		}
	}
	if CheckManualIntentScope(in, config.Config{ProjectID: foreign}) == nil {
		t.Errorf("%s accepted a different profile project", in.Tool)
	}
}

// Compare the full input with the reduced proof saved before dispatch.
func checkEmbeddedCreateNames(t *testing.T, tool Tool, in intent.Intent, cfg config.Config) {
	t.Helper()
	limit := schemaProps(tool)["name"].(map[string]any)["maxLength"].(int)
	optional := !slices.Contains(schemaRequired(tool), "name")
	for _, tc := range []struct {
		label, name string
		valid       bool
	}{
		{"empty receipt name", "", optional},
		{"leading space", " my-app", true},
		{"trailing space", "my-app ", true},
		{"at limit", strings.Repeat("я", limit), true},
		{"over limit", strings.Repeat("a", limit+1), false},
		{"blank", " ", false},
		{"invisible", "my\u200bapp", false},
		{"control", "my\napp", false},
	} {
		t.Run(tool.Name+"/"+tc.label, func(t *testing.T) {
			for _, repeated := range []bool{false, true} {
				rec := in
				rec.Name = tc.name
				args := contractArgs(tool)
				args["name"] = tc.name
				want := tc.valid
				if repeated {
					rec.ExternalCanon = marshalArgs(map[string]any{"project_id": in.ProjectID, "name": tc.name})
					want = tc.valid && tc.name != "" // Explicit "" is never omission.
				} else if tc.name == "" {
					delete(args, "name")
				}
				inputErr := tool.Decl.Op.ValidateArgs(args)
				reviewErr := CheckManualIntentScope(rec, cfg)
				if (inputErr == nil) != want || (reviewErr == nil) != want {
					t.Errorf("repeated=%t, want valid=%t: input=%v, review=%v", repeated, want, inputErr, reviewErr)
				}
			}
		})
	}
}

// Another key with access to the same project can make its own changes,
// but it cannot consume a previous caller's interrupted write.
func TestEmbeddedReceiptOwner(t *testing.T) {
	rt := &contractRT{kind: "200", writeBody: `{"truncated":`}
	secret := "first-fixture-key"
	r, dir := newContractWorld(t, rt).newReg(t, func(cfg *config.Config) { cfg.Secret = secret })
	const name = "wf_app_update"
	tool, _ := r.Lookup(name)
	call := func(id string) map[string]any {
		t.Helper()
		args := gatewayworld.EmbeddedArgs()[name]
		if id != "" {
			args["confirmed"], args["preview_id"] = true, id
		}
		text, _ := tool.Handler(t.Context(), args)
		var out map[string]any
		if err := json.Unmarshal([]byte(text), &out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	preview := func(interrupted bool) string {
		t.Helper()
		out := call("")
		id := stringArg(out, "preview_id")
		if id == "" || (out["interrupted"] != nil) != interrupted {
			t.Fatalf("invalid preview: %v", out)
		}
		return id
	}
	if out := call(preview(false)); out["reason"] != "API_ERROR" {
		t.Fatal(out)
	}
	first := intent.Pending(dir)
	if len(first) != 1 || !first[0].Sent {
		t.Fatal("missing interrupted write")
	}
	previous := preview(true)
	secret = "second-fixture-key"
	rt.writeBody = ""
	if out := call(previous); out["status"] == "updated" {
		t.Fatal("approval carried across keys")
	}
	if out := call(preview(false)); out["status"] != "updated" {
		t.Fatal(out)
	}
	if left := intent.Pending(dir); len(left) != 1 || left[0].ID != first[0].ID {
		t.Fatal("foreign receipt was closed")
	}
}

// Lose the provider's answer after a real preview and a single dispatch.
func interruptedEmbeddedWrite(t *testing.T, name, createName string) (*Registry, *contractRT, intent.Intent) {
	t.Helper()
	t.Setenv(config.EnvConfigDir, t.TempDir())
	rt := &contractRT{kind: "200", writeBody: `{"id":`}
	r, dir := newContractWorld(t, rt).newReg(t, nil)
	tool, _ := r.Lookup(name)
	args := contractArgs(tool)
	if tool.Decl.Op.MutationKind == "create" {
		if createName == "" {
			delete(args, "name")
		} else {
			args["name"] = createName
		}
	}
	preview, _ := tool.Handler(t.Context(), args)
	args["confirmed"], args["preview_id"] = true, previewIDOf(t, preview)
	out, failed := tool.Handler(t.Context(), args)
	records := intent.Pending(dir)
	if !failed || contractWrites(rt.take()) != 1 || len(records) != 1 || !records[0].External ||
		!records[0].Sent || !records[0].Ended || records[0].Tool != name {
		t.Fatalf("expected one interrupted %s receipt: %s", name, out)
	}
	if tool.Decl.Op.MutationKind == "create" {
		var proof map[string]string
		if records[0].Name != createName || json.Unmarshal(records[0].ExternalCanon, &proof) != nil ||
			len(proof) != 1 || proof["project_id"] != contractID {
			t.Fatal("create receipt did not preserve the name and project-only proof")
		}
	}
	return r, rt, records[0]
}

func TestDoctor_EmbeddedReceiptsNeedManualReview(t *testing.T) {
	for _, tc := range []struct{ tool, name string }{
		{"wf_app_create", "review-sample"},
		{"wf_app_create", ""},
		{"repo_git_create", "review-sample"},
		{"wf_app_delete", ""},
		{"repo_git_delete", ""},
	} {
		label := tc.tool
		if tc.name != "" {
			label += "/named"
		}
		t.Run(label, func(t *testing.T) {
			r, rt, in := interruptedEmbeddedWrite(t, tc.tool, tc.name)
			eng, err := r.newEngine(nil)
			if err != nil {
				t.Fatal(err)
			}
			checks, _ := r.doctorRecords(t.Context(), eng.StateDir, eng, eng.Config.ProjectID)
			note, _ := r.pendingNote(in, eng)
			i := slices.IndexFunc(checks, func(c DoctorCheck) bool { return c.Name == "pending operation" })
			if i < 0 || checks[i].Status != CheckWarn || checks[i].Detail != note ||
				strings.Contains(toJSON(checks), "returned an incomplete list") {
				t.Errorf("unexpected pending operation warning: %+v", checks)
			}
			if requests := rt.take(); len(requests) != 0 {
				t.Errorf("doctor queried the provider: %v", requests)
			}
			if left := intent.Pending(in.Dir); len(left) != 1 || left[0].ID != in.ID {
				t.Fatal("doctor did not preserve the interrupted receipt")
			}
			if err := CheckManualIntentScope(in, eng.Config); err != nil {
				t.Fatalf("cannot review the actual receipt: %v", err)
			}
			if detail, settled, id := r.checkByList(t.Context(), in, in.ProjectID); detail != "" || settled || id != "" || len(rt.take()) != 0 {
				t.Fatalf("list fallback attempted to settle a gateway receipt: %s", detail)
			}
		})
	}
}

func TestEmbeddedCreate_RepeatNameCase(t *testing.T) {
	for name := range repeatViaGateway {
		t.Run(name, func(t *testing.T) {
			r, rt, in := interruptedEmbeddedWrite(t, name, "review-sample")
			tool, _ := r.Lookup(name)
			args := contractArgs(tool)
			args["name"] = strings.ToUpper(in.Name)
			out, failed := tool.Handler(t.Context(), args)
			var reply struct {
				Status      string
				Interrupted struct{ IDs []string }
			}
			if !failed || json.Unmarshal([]byte(out), &reply) != nil || reply.Status != "confirmation_required" ||
				!slices.Equal(reply.Interrupted.IDs, []string{in.ID}) || contractWrites(rt.take()) != 0 {
				t.Fatalf("case-only repeat lost its receipt or sent a write: %s", out)
			}
		})
	}
}
