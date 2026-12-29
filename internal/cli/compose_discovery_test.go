// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func composeUpdateWorld(t *testing.T) (parityWorld, *snapshotCheckingDeployer) {
	t.Helper()
	w := withParityWorld(t)
	t.Setenv("CLOUDRU_COMPOSE_FILE", "")
	_, done := recordDeployment(t, w)
	t.Cleanup(done)
	dep := &snapshotCheckingDeployer{cliDeployConsentDeployer: &cliDeployConsentDeployer{}}
	base := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := base(o)
		if err == nil {
			e.Deployer, e.Stages = dep, dep
		}
		return e, err
	}
	t.Cleanup(func() { toolEngine = base })
	return w, dep
}

func TestComposeDiscovery(t *testing.T) {
	for _, file := range []string{"compose.yml", "compose.yaml", "docker-compose.yaml"} {
		t.Run(file+"/init", func(t *testing.T) {
			withParityWorld(t)
			t.Setenv("CLOUDRU_COMPOSE_FILE", "")
			writeFile(t, file, "services: {}\n")
			newProcess()
			if code, _, stderr := runCLI(t, "", "init", "--non-interactive"); code != 0 {
				t.Fatalf("init: exit %d: %s", code, stderr)
			}
			b, err := os.ReadFile(".evo.yaml")
			if err != nil || !bytes.Contains(b, []byte("\ncompose_file: "+file+"\n")) {
				t.Fatalf("init did not select %s: %v", file, err)
			}
		})
		for _, surface := range []string{"cli", "stdio"} {
			t.Run(file+"/"+surface, func(t *testing.T) {
				checkDiscoveredDeploy(t, file, surface)
			})
		}
	}
}

func checkDiscoveredDeploy(t *testing.T, file, surface string) {
	t.Helper()
	w, dep := composeUpdateWorld(t)
	if err := os.Rename("docker-compose.yml", file); err != nil {
		t.Fatal(err)
	}
	project, err := compose.Parse(file)
	if err != nil {
		t.Fatal(err)
	}
	dep.onUpload = func(files []deploy.FileEntry) {
		if len(files) == 0 || files[0].RemotePath != "/opt/app/docker-compose.yml" || !bytes.Equal(files[0].Content, project.Raw) {
			t.Error("unexpected remote compose path or uploaded bytes")
		}
	}
	if surface == "cli" {
		newProcess()
		code, out, stderr := runCLI(t, "", "deploy", "--dry-run", "--json")
		if prev, ok := dryRunDetails(out); code != 0 || !ok || prev["compose_changed"] != true || dep.connects.Load() != 0 {
			t.Fatalf("dry run: exit %d: %s", code, stderr)
		}
		newProcess()
		if code, _, stderr := runCLI(t, "", "deploy", "--yes", "--compose-hash", project.Hash); code != 0 {
			t.Fatalf("deploy: exit %d: %s", code, stderr)
		}
	} else {
		srv := newParityServer()
		prev := stdioDetails(t, srv, "deploy", map[string]any{})
		if prev["compose_changed"] != true || !isValidDeployPreviewToken(prev["preview_token"]) || dep.connects.Load() != 0 {
			t.Fatalf("missing preview: %v", prev["reason"])
		}
		ans, _, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{
			"confirmed": true, "preview_token": prev["preview_token"], "compose_hash": project.Hash,
		})
		if failed || ans["status"] != "ok" {
			t.Fatalf("deploy: status=%v reason=%v error=%v", ans["status"], ans["reason"], ans["error"])
		}
	}
	sf, err := state.Read(state.DefaultPath(w.dir))
	if err != nil {
		t.Fatal(err)
	}
	rec := sf.ActiveDeployment()
	if dep.uploads.Load() != 1 || rec == nil || filepath.Base(rec.ComposePath) != file || rec.DeployedHash != project.Hash {
		t.Fatalf("expected one deployment of %s, uploads=%d", file, dep.uploads.Load())
	}
}

func TestComposeDiscoveryAmbiguous(t *testing.T) {
	w := withParityWorld(t)
	t.Setenv("CLOUDRU_COMPOSE_FILE", "")
	writeFile(t, "docker-compose.yml", "invalid: [")
	writeFile(t, "compose.yml", "services:\n  web:\n    image: nginx\n")
	for _, args := range [][]string{{"deploy", "--dry-run", "--json"}, {"init", "--non-interactive", "--json"}} {
		newProcess()
		code, out, stderr := runCLI(t, "", args...)
		if env, ok := errorEnvelope(stderr); !ok || code != 1 || env.Reason != clerrors.CodeUsage || out != "" || !strings.Contains(env.Message, "docker-compose.yml, compose.yml") {
			t.Errorf("%v: expected USAGE before preview, got exit %d: %s", args, code, stderr)
		}
	}
	if _, err := os.Stat(".evo.yaml"); !os.IsNotExist(err) {
		t.Fatal("ambiguous init wrote configuration")
	}
	srv := newParityServer()
	ans, _, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{})
	if !failed || ans["reason"] != clerrors.CodeUsage || ans["preview_token"] != nil {
		t.Errorf("ambiguous deploy: status=%v reason=%v", ans["status"], ans["reason"])
	}
	if prev := stdioDetails(t, srv, "deploy", map[string]any{"compose_file": "compose.yml"}); !isValidDeployPreviewToken(prev["preview_token"]) {
		t.Errorf("explicit compose_file: %v", prev["reason"])
	}
	for _, args := range [][]string{{"deploy", "--dry-run", "-f", "compose.yml"}, {"vm", "list"}, {"whoami"}} {
		newProcess()
		if code, _, stderr := runCLI(t, "", args...); code != 0 {
			t.Errorf("%v: exit %d: %s", args, code, stderr)
		}
	}
	if writes := w.rt.takeWrites(); len(writes) != 0 {
		t.Fatalf("unexpected writes: %v", writes)
	}
}

func TestComposeDiscoveryHTTP(t *testing.T) {
	withParityWorld(t)
	t.Setenv("CLOUDRU_COMPOSE_FILE", "")
	const content = "services:\n  web:\n    image: nginx\n"
	writeFile(t, "compose.yml", content)
	server := parityServers(t).http
	if prev := httpDetails(t, server, "deploy", map[string]any{}); !isValidDeployPreviewToken(prev["preview_token"]) {
		t.Fatalf("local compose.yml: %v", prev["reason"])
	}
	if err := os.Remove("compose.yml"); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(t.TempDir(), "outside.yml")
	writeFile(t, outside, content)
	symlinkOrSkip(t, outside, "compose.yml")
	checkRefusal := func(args map[string]any) {
		t.Helper()
		ans := httpDetails(t, server, "deploy", args)
		msg, _ := ans["error"].(string)
		if ans["reason"] != clerrors.CodeUsage || ans["preview_token"] != nil ||
			!strings.Contains(msg, "compose_file") || strings.Contains(msg, "outside.yml") {
			t.Errorf("outside file via %v: status=%v reason=%v", args, ans["status"], ans["reason"])
		}
	}
	checkRefusal(map[string]any{})
	checkRefusal(map[string]any{"compose_file": "compose.yml"})
	t.Setenv("CLOUDRU_COMPOSE_FILE", outside)
	checkRefusal(map[string]any{})
}

// A different discovered path needs its own approval even with identical bytes.
// A new hash at the same path also invalidates the consent of a resumed deploy.
func TestComposeDiscoveryConsent(t *testing.T) {
	w, dep := composeUpdateWorld(t)
	project, err := compose.Parse("docker-compose.yml")
	if err != nil {
		t.Fatal(err)
	}
	srv := newParityServer()
	prev := stdioDetails(t, srv, "deploy", map[string]any{})
	if !isValidDeployPreviewToken(prev["preview_token"]) {
		t.Fatalf("missing preview: %v", prev["reason"])
	}
	if err := os.Rename("docker-compose.yml", "compose.yml"); err != nil {
		t.Fatal(err)
	}
	confirm := func(token any, changed string) any {
		t.Helper()
		ans, _, failed := callStdioMCPTool(t, srv, "deploy", map[string]any{
			"confirmed": true, "preview_token": token, "compose_hash": project.Hash,
		})
		if !failed || ans["status"] != "confirmation_required" || ans[changed] != true ||
			!isValidDeployPreviewToken(ans["preview_token"]) || ans["preview_token"] == token {
			t.Fatalf("expected fresh preview with %s, got status=%v reason=%v", changed, ans["status"], ans["reason"])
		}
		return ans["preview_token"]
	}
	next := confirm(prev["preview_token"], "target_changed_since_consent")
	writeFile(t, "compose.yml", "services:\n  web:\n    image: nginx:alpine\n")
	confirm(next, "compose_changed_since_consent")
	if writes := w.rt.takeWrites(); len(writes) != 0 || dep.connects.Load() != 0 {
		t.Fatalf("stale consent: writes=%v connections=%d", writes, dep.connects.Load())
	}
}

func TestComposeDiscoveryOtherDeployment(t *testing.T) {
	w, dep := composeUpdateWorld(t)
	path := state.DefaultPath(w.dir)
	sf, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	sf.ActiveDeployment().ComposePath = filepath.Join(w.dir, "docker-compose.yml")
	if err := state.Write(path, sf); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename("docker-compose.yml", "compose.yaml"); err != nil {
		t.Fatal(err)
	}
	ans, raw, failed := callStdioMCPTool(t, newParityServer(), "deploy", map[string]any{})
	if !failed || ans["reason"] != clerrors.CodeUsage || ans["preview_token"] != nil ||
		dep.connects.Load() != 0 || !strings.Contains(raw, "docker-compose.yml") || !strings.Contains(raw, "compose.yaml") {
		t.Errorf("expected a refusal naming both paths, got status=%v reason=%v error=%v", ans["status"], ans["reason"], ans["error"])
	}
}
