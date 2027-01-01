// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"testing"
)

// Keep explicit coverage for code whose purpose cannot be inferred from
// declarations alone. For key entry points, also check where they live.
var sensitiveCode = map[string]string{
	"internal/tools/gate.go":          "func (r *Registry) gated(",
	"internal/tools/registry.go":      "func NeedsConsent(",
	"internal/tools/decl.go":          "Sensitive bool",
	"internal/journal/journal.go":     "func Write(",
	"internal/mcp/http.go":            "func (h *HTTPHandler) authorized(",
	"internal/tools/untrusted.go":     "func markUntrusted(",
	"internal/mcp/http_redact.go":     "func redactSecrets(",
	"internal/tools/tools_secret.go":  "",
	"internal/tools/secret_writes.go": "func secretWriteAnswer(",
	// A 2xx without a receipt is an unknown outcome: the intent stays
	// open (D92) — not found by a sign of code, so by hand.
	"internal/receipt/receipt.go":              "func Decode(",
	"internal/mcp/http_policy.go":              "",
	"internal/mcp/http_kube.go":                "",
	"internal/tools/effect.go":                 "",
	"internal/tools/cli_spec.go":               "",
	"internal/tools/external.go":               "",
	"internal/tools/intent.go":                 "",
	"internal/tools/retry_confirmation.go":     "",
	"internal/tools/intent_targets.go":         "",
	"internal/tools/tools_stack.go":            "",
	"internal/tools/network_retry.go":          "",
	"internal/tools/network_preflight.go":      "",
	"internal/tools/network_delete_receipt.go": "",
	"internal/tools/namecheck.go":              "",
	"internal/tools/provision_receipt.go":      "",
	"internal/tools/provision_access.go":       "",
	"internal/deployplan/apply.go":             "",
	"internal/tools/history.go":                "",
	"internal/tools/tools_history.go":          "",
	"internal/cli/history_view.go":             "",
	"internal/tools/tools_auth.go":             "",
	"internal/login/flow.go":                   "",
	"internal/cli/trees.go":                    "",
	"internal/cli/login.go":                    "",
	"internal/cli/tools.go":                    "",
	"internal/floatingip/floatingip.go":        "",
	"internal/tools/preview_args.go":           "",
	"internal/tools/made_repeat.go":            "",
	"internal/tools/errreason.go":              "",
	"internal/tools/delete_preview.go":         "",
	"internal/tools/tools_backup.go":           "",
	"internal/tools/tools_k8s_upgrade.go":      "",
	"internal/tools/journal.go":                "",
	"internal/tools/card.go":                   "",
	"internal/tools/completion.go":             "",
}

// policyName is the name of a declaration of the code of secrets and of
// the layer of intents: a secret tool, a filter of a secret, a redaction,
// a reveal in plaintext, the record of a write that may be repeated (D92).
var policyName = regexp.MustCompile(`(?i)secret|redact|sensitive|intent`)

// declaredPolicy names a top-level declaration of f whose name is
// policyName's, and returns the unexported types it declares; "" — none.
func declaredPolicy(f *ast.File) (why string, types []string) {
	for _, d := range f.Decls {
		switch x := d.(type) {
		case *ast.FuncDecl:
			if why == "" && policyName.MatchString(x.Name.Name) {
				why = "declares " + x.Name.Name
			}
		case *ast.GenDecl:
			for _, sp := range x.Specs {
				switch y := sp.(type) {
				case *ast.ValueSpec:
					for _, n := range y.Names {
						if why == "" && policyName.MatchString(n.Name) {
							why = "declares " + n.Name
						}
					}
				case *ast.TypeSpec:
					// Only the layer's own types: an exported one
					// (Tool, Handler) is the whole registry's.
					if !ast.IsExported(y.Name.Name) {
						types = append(types, y.Name.Name)
					}
					if why == "" && policyName.MatchString(y.Name.Name) {
						why = "declares " + y.Name.Name
					}
				}
			}
		}
	}
	if why == "" {
		types = nil
	}
	return why, types
}

// policyUse names why f is the code of secrets or of intents by what it
// does: it repeats the user's text in a preview (EchoedArgs, echoedArg),
// it uses the intent records (any intent.X: the record, its
// directory, the refusal that closes it),
// declares secret inputs (SecretFiles: in a literal) or reads them
// (x.SecretFiles), calls a function of the package whose name is
// policyName's (policyCalls: the filter of secret answers called from the
// journal of calls), or declares a function with a type of the layer
// (layerTypes) in its signature — a helper of the layer, like the targets
// and the settling of intents. "" — none.
func policyUse(f *ast.File, layerTypes, policyCalls map[string]bool) string {
	why := ""
	ast.Inspect(f, func(n ast.Node) bool {
		switch x := n.(type) {
		case *ast.KeyValueExpr:
			if id, ok := x.Key.(*ast.Ident); ok && id.Name == "SecretFiles" {
				why = "declares secret inputs (SecretFiles)"
			}
		case *ast.Ident:
			// The text of the user a preview repeats (Decl.EchoedArgs):
			// a template with a password reached the preview (#2138).
			if x.Name == "echoedArg" || x.Name == "EchoedArgs" {
				why = "repeats the user's text in a preview (" + x.Name + ")"
			}
		case *ast.SelectorExpr:
			if x.Sel.Name == "SecretFiles" {
				why = "reads secret inputs (SecretFiles)"
			}
			if pkg, ok := x.X.(*ast.Ident); ok && pkg.Name == "intent" {
				why = "uses the intent records (intent." + x.Sel.Name + ")"
			}
		case *ast.CallExpr:
			if id, ok := x.Fun.(*ast.Ident); ok && policyCalls[id.Name] {
				why = "calls " + id.Name
			}
		case *ast.FuncDecl:
			ast.Inspect(x.Type, func(m ast.Node) bool {
				if id, ok := m.(*ast.Ident); ok && layerTypes[id.Name] {
					why = "declares " + x.Name.Name + " with " + id.Name + " of the layer"
				}
				return why == ""
			})
		}
		return why == ""
	})
	return why
}

// policyCode names why each non-test file of dir is the code of secrets or
// of intents: the package's name is policyName's; or, in a package that
// holds the policy (internal/tools, internal/mcp), a declaration of such a
// name; or what policyUse finds. Files that are not — not in the map.
func policyCode(t *testing.T, root, dir string, holdsPolicy bool) map[string]string {
	t.Helper()
	paths, err := filepath.Glob(filepath.Join(root, filepath.FromSlash(dir), "*.go"))
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]*ast.File{}
	for _, p := range paths {
		if strings.HasSuffix(p, "_test.go") {
			continue
		}
		f, err := parser.ParseFile(token.NewFileSet(), p, nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		files[dir+"/"+filepath.Base(p)] = f
	}
	found := map[string]string{}
	layerTypes := map[string]bool{}
	policyCalls := map[string]bool{}
	for _, f := range files {
		for _, d := range f.Decls {
			if fd, ok := d.(*ast.FuncDecl); ok && fd.Recv == nil && policyName.MatchString(fd.Name.Name) {
				policyCalls[fd.Name.Name] = true
			}
		}
	}
	for rel, f := range files {
		if policyName.MatchString(f.Name.Name) {
			found[rel] = "is package " + f.Name.Name
			continue
		}
		if !holdsPolicy {
			continue
		}
		if why, types := declaredPolicy(f); why != "" {
			found[rel] = why
			for _, ty := range types {
				layerTypes[ty] = true
			}
		}
	}
	for rel, f := range files {
		if _, ok := found[rel]; ok {
			continue
		}
		lt, pc := layerTypes, policyCalls
		if !holdsPolicy {
			lt, pc = nil, nil
		}
		if why := policyUse(f, lt, pc); why != "" {
			found[rel] = why
		}
	}
	return found
}

func policyFiles(t *testing.T) map[string]string {
	t.Helper()
	root := filepath.Join("..", "..")
	var dirs []string
	err := filepath.WalkDir(filepath.Join(root, "internal"), func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			rel, _ := filepath.Rel(root, path)
			dirs = append(dirs, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]string{}
	for _, dir := range dirs {
		holds := dir == "internal/tools" || dir == "internal/mcp"
		for rel, why := range policyCode(t, root, dir, holds) {
			found[rel] = why
		}
	}
	if len(found) < 10 {
		t.Errorf("found %d files of secrets and intents: the signs no longer see the code", len(found))
	}
	return found
}

// The signs tell the code of secrets and intents from the rest by code: a
// declaration, secret inputs, the record of an intent, a helper with a type
// of the layer; a word in a comment or a string does not count.
func TestClassifyScope_PolicyCodeIsFoundByCode(t *testing.T) {
	cases := map[string]bool{
		"package p\nfunc filterSecretAnswer() {}":                                      true,
		"package p\nvar redactedKeys = 1":                                              true,
		"package p\nvar specs = map[string]S{\"a\": {SecretFiles: map[string]bool{}}}": true,
		"package p\nfunc f(t T) bool { return t.CLI.SecretFiles[\"k\"] }":              true,
		"package p\nfunc f(e []echoedArg) {}":                                          true,
		"package p\nfunc f(in I) { intent.Close(in) }":                                 true,
		"package p\nfunc settled() (outcome, error) { return 0, nil }":                 true,
		"package p\n// secret in a comment\nfunc f() string { return \"intent\" }":     false,
	}
	for src, want := range cases {
		f, err := parser.ParseFile(token.NewFileSet(), "p.go", src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		why, _ := declaredPolicy(f)
		if why == "" {
			why = policyUse(f, map[string]bool{"outcome": true}, map[string]bool{"secretWriteAnswer": true})
		}
		if got := why != ""; got != want {
			t.Errorf("%q: found %v, want %v", src, got, want)
		}
	}
}

// PowerShell may resolve bash to the WSL launcher. Use the shell shipped
// with Git and put its utilities first for scripts launched by the CI step.
func classifyCommand(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	if runtime.GOOS != "windows" {
		return exec.Command("bash", args...)
	}
	git, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{
		filepath.Dir(filepath.Dir(git)), // Git/cmd/git.exe or Git/bin/git.exe
		filepath.Join(os.Getenv("ProgramFiles"), "Git"),
	} {
		if !filepath.IsAbs(root) {
			continue
		}
		bin := filepath.Join(root, "bin")
		usr := filepath.Join(root, "usr", "bin")
		for _, dir := range []string{bin, usr} {
			bash := filepath.Join(dir, "bash.exe")
			if info, err := os.Stat(bash); err == nil && !info.IsDir() {
				cmd := exec.Command(bash, args...)
				cmd.Env = append(os.Environ(), "PATH="+usr+";"+bin+";"+os.Getenv("PATH"))
				return cmd
			}
		}
	}
	t.Fatalf("Git Bash not found for %s", git)
	return nil
}

type classifyCase struct {
	path, registry string
	want           []string
}

// Source the real script once per input in the same shell. Each run resets
// its state and writes its own stdout record, so one match cannot mask a miss.
func checkClassifyBatch(t *testing.T, cases []classifyCase) {
	t.Helper()
	const batch = `
set -euo pipefail
MIGRATION=
while IFS= read -r -d '' file && IFS= read -r -d '' REGISTRY; do
	. ../../.github/scripts/classify.sh <<<"$file"
	printf '\0'
done`
	var input strings.Builder
	for _, tc := range cases {
		input.WriteString(tc.path)
		input.WriteByte(0)
		input.WriteString(tc.registry)
		input.WriteByte(0)
	}
	cmd := classifyCommand(t, "-c", batch)
	cmd.Stdin = strings.NewReader(input.String())
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("classify.sh: %v", err)
	}
	records := strings.Split(strings.ReplaceAll(string(out), "\r\n", "\n"), "\x00")
	if len(records) != len(cases)+1 || records[len(cases)] != "" {
		t.Fatalf("classify.sh: expected %d complete records, got %d", len(cases), len(records)-1)
	}
	for i, tc := range cases {
		lines := strings.Split(records[i], "\n")
		for _, line := range tc.want {
			if !slices.Contains(lines, line) {
				t.Errorf("%s (REGISTRY=%q): want %q, got %s", tc.path, tc.registry, line, records[i])
			}
		}
	}
}

func TestWorkflows_ClassifyScopeCoversSensitiveCode(t *testing.T) {
	root := filepath.Join("..", "..")
	required := policyFiles(t)
	for file, fn := range sensitiveCode {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file)))
		if err != nil {
			t.Error(err)
		} else if fn != "" && !strings.Contains(string(b), fn) {
			t.Errorf("%s no longer defines %s: update the scope", file, fn)
		}
		if required[file] == "" {
			required[file] = "explicit policy path"
		}
	}
	// Probe new files too, including packages before their first commit.
	for _, dir := range []string{"auth", "confirm", "config", "gateway", "workflows",
		"patch", "pager", "httpretry", "history", "intent", "secret", "secretsent"} {
		base := "internal/" + dir
		required[base+"/new.go"] = "new file"
		path := filepath.Join(root, base)
		if _, err := os.Stat(path); dir == "patch" && os.IsNotExist(err) {
			continue
		}
		err := filepath.WalkDir(path, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if !d.IsDir() && (dir == "workflows" || !strings.HasSuffix(path, "_test.go")) {
				rel, err := filepath.Rel(root, path)
				if err != nil {
					return err
				}
				required[filepath.ToSlash(rel)] = "sensitive directory"
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	var cases []classifyCase
	for _, file := range slices.Sorted(maps.Keys(required)) {
		cases = append(cases, classifyCase{file, "", []string{"sensitive=yes"}})
	}
	checkClassifyBatch(t, cases)
}

func TestWorkflows_ClassifyScopeExceptions(t *testing.T) {
	checkClassifyBatch(t, []classifyCase{
		{".github/README.md", "", []string{"sensitive=yes", "classes=ci"}},
		{".github/scripts/preflight_merge.py", "", []string{"sensitive=yes", "classes=ci"}},
		{".github/check_test.go", "", []string{"sensitive=yes", "classes=ci"}},
		{"internal/workflows/workflows_test.go", "", []string{"sensitive=yes", "classes=ci"}},
		{"internal/workflows/README.md", "", []string{"sensitive=yes", "classes=ci"}},
		{"internal/cli/help_test.go", "", []string{"sensitive=no", "classes=tests"}},
		{"internal/auth/auth_test.go", "", []string{"sensitive=no", "classes=tests"}},
		{"docs/internal/release-plan.md", "", []string{"sensitive=no", "classes=docs", "macos=no"}},
	})
}

// These rules are specific to the classifier, separate from sensitiveCode.
func TestWorkflows_ClassifyProtectedPaths(t *testing.T) {
	var cases []classifyCase
	for class, paths := range map[string][]string{
		"deps":  {"go.mod", "go.sum", "Dockerfile"},
		"ci":    {".goreleaser.yaml", "install.sh"},
		"docs":  {"CLAUDE.md", "docs/RELEASING.md", "docs/internal/standalone/DECISIONS.md", "internal/testrules/README.md"},
		"tests": {"internal/testrules/classify_areas_test.go"},
		"policy": {"internal/mcp/readonly.go", "internal/tools/project_bound.go", "internal/cli/mcp.go",
			"internal/tools/argcheck.go", "internal/tools/argrules.go"},
		"secrets": {"internal/log/logger.go", "internal/tools/creds.go", "internal/cli/credentials.go"},
		"":        {"scripts/check-gateway.py", "internal/projectscope/policy.go", "internal/netguard/public.go", "internal/cli/modules.go"},
	} {
		for _, path := range paths {
			want := []string{"sensitive=yes", "classes=" + class}
			if path == "docs/internal/standalone/DECISIONS.md" {
				want = append(want, "macos=no")
			}
			if path == "internal/mcp/readonly.go" {
				want = append(want, "after=mcp")
			}
			cases = append(cases, classifyCase{path, "", want})
		}
	}
	for _, class := range []string{"policy", "secrets", "breaking"} {
		cases = append(cases, classifyCase{"internal/tools/tools_dns.go", class,
			[]string{"sensitive=yes", "classes=" + class + " tools", "before=dns"}})
	}
	cases = append(cases, classifyCase{"internal/tools/tools_dns.go", "new-tool tool-change",
		[]string{"sensitive=no", "classes=new-tool tool-change tools", "before=dns"}})
	checkClassifyBatch(t, cases)
}

func TestWorkflows_ClassifyGatewayPacks(t *testing.T) {
	checkClassifyBatch(t, []classifyCase{
		{"internal/gateway/packs/new/adapter.json", "", []string{"sensitive=yes"}},
		{"internal/gateway/packs/new/manifest.json", "", []string{"sensitive=yes"}},
	})
	w := readWorkflows(t)["api-contract.yml"]
	for _, event := range []string{"push", "pull_request"} {
		trigger, _ := w.On[event].(map[string]any)
		paths, _ := trigger["paths"].([]any)
		if !slicesContain(paths, "internal/gateway/packs/**") {
			t.Errorf("api-contract: %s misses gateway packs", event)
		}
	}
}

func TestWorkflows_ClassifyRename(t *testing.T) {
	job := readWorkflows(t)["ci.yml"].Jobs["classify"]
	var script string
	for _, step := range job.Steps {
		if strings.Contains(step.Run, "classify.sh") {
			script = step.Run
		}
	}
	if !strings.Contains(script, "git diff --no-renames --name-only -z ") || !strings.Contains(script, "classify.sh -z ") {
		t.Fatal("ci: classify must include both paths of a rename and use NUL delimiters")
	}
	dir := t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	git("init", "-q")
	git("config", "user.name", "test")
	git("config", "user.email", "test@example.com")
	git("config", "commit.gpgsign", "false")
	const old = "internal/tools/gate.go"
	guardFixture(t, dir, old, "package tools\n")
	git("add", old)
	git("commit", "-qm", "base")
	base := git("rev-parse", "HEAD")
	git("mv", old, "help.go")
	git("commit", "-qm", "rename")
	for _, file := range []string{".github/scripts/classify.sh", ".github/scripts/classify_summary.sh"} {
		b, err := os.ReadFile(filepath.Join("../..", file))
		if err != nil {
			t.Fatal(err)
		}
		guardFixture(t, dir, file, string(b))
	}
	guardFixture(t, dir, "step.sh", script)
	cmd := classifyCommand(t, "-eo", "pipefail", "step.sh")
	cmd.Dir = dir
	cmd.Env = append(cmd.Environ(), "BASE="+base, "REGISTRY=", "RUNNER_TEMP=.", "GITHUB_OUTPUT=output", "GITHUB_STEP_SUMMARY=summary")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("classify step: %v: %s", err, out)
	}
	for _, file := range []string{"output", "summary"} {
		out, err := os.ReadFile(filepath.Join(dir, file))
		if err != nil || !strings.Contains(string(out), "sensitive=yes") {
			t.Errorf("rename lost the sensitive source in %s: %v: %s", file, err, out)
		}
	}
}
