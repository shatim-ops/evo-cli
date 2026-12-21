// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"weak"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// All credentials below are fake; the Cloud.ru endpoints are httptest servers.
const (
	fakeKeyID  = "fake0000-key-id-0000-000000000001"
	fakeSecret = "fake-secret-value"
	// manualProject is a project UUID typed in or given with --project-id:
	// configure takes nothing else (v1.0.1).
	manualProject = "33333333-3333-3333-3333-333333333333"
)

type fakeCloud struct {
	iamCalls   atomic.Int32
	orgCalls   atomic.Int32
	iamStatus  int    // 0 = 200
	orgStatus  int    // 0 = 200
	orgProject string // JSON array of projects
	// zones is the JSON array of the Compute zone list; "" answers 404
	// (the list configure cannot read).
	zones     string
	zoneCalls atomic.Int32
	// subnets is the JSON array of the project's subnets; "" answers 404.
	subnets string
	// sub, when set, makes the IAM token a JWT naming this service account,
	// as IAM issues it; "" issues a token that is no JWT (IAM is not asked
	// for the key's roles and term).
	sub string
}

// setupCLI isolates a CLI run: temp config dir, cwd and HOME, no CLOUDRU_*
// variables from the developer's shell, and fake IAM / Organization /
// Compute endpoints.
func setupCLI(t *testing.T) *fakeCloud {
	t.Helper()
	for _, kv := range os.Environ() {
		if k, _, _ := strings.Cut(kv, "="); strings.HasPrefix(k, "CLOUDRU_") {
			t.Setenv(k, "")
		}
	}
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, filepath.Join(root, "config", "evo"))
	t.Setenv("HOME", root)
	t.Setenv("USERPROFILE", root)
	work := filepath.Join(root, "work")
	if err := os.Mkdir(work, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Chdir(work)

	fc := &fakeCloud{orgProject: `[{"id":"11111111-1111-1111-1111-111111111111","name":"only","status":"active"}]`}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/iam/token":
			fc.iamCalls.Add(1)
			var body struct{ KeyID, Secret string }
			_ = json.NewDecoder(r.Body).Decode(&body)
			if fc.iamStatus != 0 {
				http.Error(w, "denied", fc.iamStatus)
				return
			}
			tok := "fixture-iam-token-cli-" + body.KeyID
			if fc.sub != "" {
				tok = "h." + base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf(`{"sub":%q}`, fc.sub))) + ".s"
			}
			fmt.Fprintf(w, `{"access_token":%q,"expires_in":3600}`, tok)
		case "/org/v3/projects":
			fc.orgCalls.Add(1)
			if r.Header.Get("Authorization") == "" {
				http.Error(w, "no token", http.StatusUnauthorized)
				return
			}
			if fc.orgStatus != 0 {
				http.Error(w, "forbidden", fc.orgStatus)
				return
			}
			fmt.Fprintf(w, `{"projects":%s}`, fc.orgProject)
		case "/api/v1/availability-zones":
			fc.zoneCalls.Add(1)
			if fc.zones == "" || r.Header.Get("Authorization") == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, fc.zones)
		case "/api/v1/subnets":
			if fc.subnets == "" {
				http.NotFound(w, r)
				return
			}
			fmt.Fprint(w, fc.subnets)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)

	oldIAM, oldOrg, oldCompute := auth.IAMEndpoint, orgProjectsURL, tools.ComputeBaseURL
	auth.IAMEndpoint, orgProjectsURL, tools.ComputeBaseURL = srv.URL+"/iam/token", srv.URL+"/org/v3/projects", srv.URL
	// evo project list calls org_projects (spec REQ-4): the same endpoint.
	oldToolOrg := tools.OrgProjectsURL
	tools.OrgProjectsURL = orgProjectsURL
	oldTTY, oldPass := stdinIsTerminal, readPassword
	stdinIsTerminal = func() bool { return false }
	// evo login goes to this world too, and opens no browser: the
	// discovery the world does not serve ends it before any wait.
	oldLogin, oldOpen := loginConfig, openBrowser
	loginConfig = func(say func(string, string), open func(string) error) login.Config {
		c := login.Default(say, open)
		c.Issuer, c.OrgBase, c.AdminBase, c.KeyToken = srv.URL+"/auth/system", srv.URL, srv.URL, srv.URL+"/iam/token"
		c.Trusted = func(u string) bool { return strings.HasPrefix(u, srv.URL+"/") }
		c.HTTP = srv.Client()
		c.Ports = []int{0} // no test takes a registered port
		return c
	}
	openBrowser = func(string) error { return nil }
	t.Cleanup(func() {
		auth.IAMEndpoint, orgProjectsURL, tools.ComputeBaseURL = oldIAM, oldOrg, oldCompute
		tools.OrgProjectsURL = oldToolOrg
		stdinIsTerminal, readPassword = oldTTY, oldPass
		loginConfig, openBrowser = oldLogin, oldOpen
	})
	newProcess()
	return fc
}

// newProcess forgets the in-memory state a fresh CLI process would not have.
func newProcess() {
	providersMu.Lock()
	providers = map[string]*auth.IAMProvider{}
	providersMu.Unlock()
	warnedMu.Lock()
	warned = map[string]bool{}
	warnedMu.Unlock()
}

var runCLIDir string

type cliStdio struct {
	dir             string
	in, out, errOut *os.File
}

var (
	cliStdioMu  sync.Mutex
	cliStdioMap = map[*testing.T]*cliStdio{}
)

func getCLIStdio(t *testing.T) *cliStdio {
	t.Helper()
	cliStdioMu.Lock()
	s := cliStdioMap[t]
	cliStdioMu.Unlock()
	if s != nil {
		return s
	}
	dir := t.TempDir()
	open := func(name string) *os.File {
		f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		return f
	}
	s = &cliStdio{dir: dir, in: open("stdin"), out: open("stdout"), errOut: open("stderr")}
	cliStdioMu.Lock()
	cliStdioMap[t] = s
	cliStdioMu.Unlock()
	t.Cleanup(func() {
		cliStdioMu.Lock()
		delete(cliStdioMap, t)
		cliStdioMu.Unlock()
		for _, f := range []*os.File{s.in, s.out, s.errOut} {
			if f != nil {
				_ = f.Close()
			}
		}
	})
	return s
}

func resetStdioFile(t *testing.T, dir, name string, fp **os.File, content string) *os.File {
	t.Helper()
	f := *fp
	if f == nil || f.Truncate(0) != nil {
		if f != nil {
			_ = f.Close()
		}
		var err error
		f, err = os.OpenFile(filepath.Join(dir, name), os.O_RDWR|os.O_CREATE|os.O_TRUNC, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		*fp = f
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		t.Fatal(err)
	}
	if content != "" {
		if _, err := f.WriteString(content); err != nil {
			t.Fatal(err)
		}
		if _, err := f.Seek(0, io.SeekStart); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// runCLI runs the CLI with stdin and returns the exit code, stdout, stderr.
func runCLI(t *testing.T, stdin string, args ...string) (int, string, string) {
	t.Helper()
	return runCLIWith(t, run, stdin, args...)
}

func runCLIWith(t *testing.T, execute func([]string) int, stdin string, args ...string) (int, string, string) {
	t.Helper()
	s := getCLIStdio(t)
	in := resetStdioFile(t, s.dir, "stdin", &s.in, stdin)
	out := resetStdioFile(t, s.dir, "stdout", &s.out, "")
	errOut := resetStdioFile(t, s.dir, "stderr", &s.errOut, "")
	oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
	os.Stdin, os.Stdout, os.Stderr = in, out, errOut
	code := execute(args)
	os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr
	readBack := func(f *os.File, name string) string {
		if _, err := f.Seek(0, io.SeekStart); err == nil {
			if b, err := io.ReadAll(f); err == nil {
				return string(b)
			}
		}
		b, _ := os.ReadFile(filepath.Join(s.dir, name))
		return string(b)
	}
	return code, readBack(out, "stdout"), readBack(errOut, "stderr")
}

func saveProfile(t *testing.T, name, projectID string) {
	t.Helper()
	if err := config.SaveProfile(name, config.Profile{ProjectID: projectID},
		config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret}); err != nil {
		t.Fatal(err)
	}
}

func TestConfigure_NonInteractivePicksTheOnlyProject(t *testing.T) {
	fc := setupCLI(t)
	code, stdout, stderr := runCLI(t, fakeSecret+"\n", "configure", "--key-id", fakeKeyID, "--secret-stdin")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, stdout, stderr)
	}
	_, creds, ok, err := config.LoadProfile("default")
	if err != nil || !ok || creds.KeyID != fakeKeyID || creds.Secret != fakeSecret {
		t.Fatalf("credentials not stored: %+v %v %v", creds, ok, err)
	}
	prof, _, _, _ := config.LoadProfile("default")
	if prof.ProjectID != "11111111-1111-1111-1111-111111111111" {
		t.Errorf("project not picked: %q", prof.ProjectID)
	}
	if fc.iamCalls.Load() != 1 || fc.orgCalls.Load() != 1 {
		t.Errorf("iam %d, org %d calls", fc.iamCalls.Load(), fc.orgCalls.Load())
	}
	if strings.Contains(stdout+stderr, fakeSecret) || strings.Contains(stdout+stderr, fakeKeyID) {
		t.Errorf("credentials printed:\n%s%s", stdout, stderr)
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{config.SettingsPath(), config.CredentialsPath()} {
			st, err := os.Stat(p)
			if err != nil || st.Mode().Perm() != 0o600 {
				t.Errorf("%s: mode %v, err %v", p, st.Mode().Perm(), err)
			}
		}
		if st, _ := os.Stat(config.Dir()); st.Mode().Perm() != 0o700 {
			t.Errorf("config dir mode %04o", st.Mode().Perm())
		}
	}
}

func TestConfigure_SeveralProjectsNeedProjectIDWithoutTTY(t *testing.T) {
	fc := setupCLI(t)
	fc.orgProject = `[{"id":"p-1","name":"one"},{"id":"22222222-2222-2222-2222-222222222222","name":"two"}]`
	code, _, stderr := runCLI(t, fakeSecret+"\n", "configure", "--key-id", fakeKeyID, "--secret-stdin")
	if code != clerrors.ExitAuth || !strings.Contains(stderr, "--project-id") || !strings.Contains(stderr, "22222222-2222-2222-2222-222222222222") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if _, err := os.Stat(config.CredentialsPath()); !os.IsNotExist(err) {
		t.Error("credentials written although configure failed")
	}

	before := fc.orgCalls.Load()
	code, _, stderr = runCLI(t, fakeSecret+"\n", "configure", "--key-id", fakeKeyID, "--secret-stdin", "--project-id", "22222222-2222-2222-2222-222222222222")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if fc.orgCalls.Load() != before {
		t.Error("--project-id must skip the project list")
	}
}

func TestConfigure_Interactive(t *testing.T) {
	fc := setupCLI(t)
	fc.orgProject = `[{"id":"p-1","name":"one"},{"id":"p-2","name":"two"}]`
	stdinIsTerminal = func() bool { return true }
	readPassword = func() ([]byte, error) { return []byte(fakeSecret), nil }

	// Key ID, then a wrong choice, then project number 2.
	code, stdout, stderr := runCLI(t, fakeKeyID+"\n9\n2\n", "--profile", "work", "configure")
	if code != 0 {
		t.Fatalf("exit %d: %s%s", code, stdout, stderr)
	}
	prof, creds, _, _ := config.LoadProfile("work")
	if prof.ProjectID != "p-2" || creds.Secret != fakeSecret {
		t.Errorf("got project %q", prof.ProjectID)
	}
	if !strings.Contains(stderr, "Not in the list") || !strings.Contains(stderr, "Secret:") {
		t.Errorf("prompts missing: %q", stderr)
	}

	// Re-running keeps the stored key and secret on empty answers and
	// offers the current project as the default.
	readPassword = func() ([]byte, error) { return nil, nil }
	code, _, stderr = runCLI(t, "\n\n", "--profile", "work", "configure")
	if code != 0 {
		t.Fatalf("rerun exit %d: %s", code, stderr)
	}
	prof, creds, _, _ = config.LoadProfile("work")
	if prof.ProjectID != "p-2" || creds.KeyID != fakeKeyID || creds.Secret != fakeSecret {
		t.Errorf("rerun changed the profile: %q %q", prof.ProjectID, creds.KeyID)
	}
}

// configure trims what is pasted at its prompts — the key ID, the secret,
// the project UUID — and the --secret-stdin line: an access key has no
// spaces, a paste often brings some. The secret flags of the trees keep
// them (B12-6); askSecret leaves the choice to its caller.
func TestConfigure_TrimsPastedKey(t *testing.T) {
	fc := setupCLI(t)
	fc.orgStatus = http.StatusForbidden
	stdinIsTerminal = func() bool { return true }
	readPassword = func() ([]byte, error) { return []byte(" \t" + fakeSecret + "  "), nil }

	code, _, stderr := runCLI(t, "  "+fakeKeyID+"\t\n  "+manualProject+"  \n", "configure")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	prof, creds, _, _ := config.LoadProfile("default")
	if creds.KeyID != fakeKeyID || creds.Secret != fakeSecret || prof.ProjectID != manualProject {
		t.Errorf("stored untrimmed: key ID %q, secret trimmed %v, project %q", creds.KeyID, creds.Secret == fakeSecret, prof.ProjectID)
	}

	stdinIsTerminal = func() bool { return false }
	code, _, stderr = runCLI(t, "  "+fakeSecret+" \r\n", "--profile", "ci", "configure",
		"--key-id", fakeKeyID, "--secret-stdin", "--project-id", manualProject)
	if code != 0 {
		t.Fatalf("--secret-stdin: exit %d: %s", code, stderr)
	}
	if _, creds, _, _ := config.LoadProfile("ci"); creds.Secret != fakeSecret {
		t.Error("--secret-stdin: the secret is stored untrimmed")
	}
}

func TestConfigure_OrgForbiddenFallsBackToManualEntry(t *testing.T) {
	fc := setupCLI(t)
	fc.orgStatus = http.StatusForbidden
	stdinIsTerminal = func() bool { return true }
	readPassword = func() ([]byte, error) { return []byte(fakeSecret), nil }

	// A word is not a project ID: asked again until a UUID comes (a
	// user typed "evo configure" at the prompt and it was saved, v1.0.1).
	code, _, stderr := runCLI(t, fakeKeyID+"\nevo configure\n"+manualProject+"\n", "configure")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if prof, _, _, _ := config.LoadProfile("default"); prof.ProjectID != manualProject {
		t.Errorf("got %q", prof.ProjectID)
	}
	if !strings.Contains(stderr, "This is not a project UUID") {
		t.Errorf("no word on the bad ID:\n%s", stderr)
	}
	// A refused list is said calmly, the raw error only with --verbose.
	if !strings.Contains(stderr, "The project list is not available to this key") || strings.Contains(stderr, "status 403") {
		t.Errorf("project list message:\n%s", stderr)
	}
	newProcess()
	_, _, stderr = runCLI(t, fakeKeyID+"\n"+manualProject+"\n", "--verbose", "configure")
	if !strings.Contains(stderr, "cause: ") || !strings.Contains(stderr, "status 403") {
		t.Errorf("--verbose lacks the cause:\n%s", stderr)
	}
}

func TestConfigure_ServiceAccountCannotListProjects(t *testing.T) {
	// Live behaviour: the Organization API answers 400 for a service account.
	fc := setupCLI(t)
	fc.orgStatus = http.StatusBadRequest
	code, _, stderr := runCLI(t, fakeSecret+"\n", "configure", "--key-id", fakeKeyID, "--secret-stdin")
	if code == 0 || !strings.Contains(stderr, "--project-id") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	// Rotating the key of an existing profile keeps its project.
	saveProfile(t, "default", "p-kept")
	code, _, stderr = runCLI(t, "new-secret\n", "configure", "--key-id", "newkey00-0000", "--secret-stdin")
	if code != 0 || !strings.Contains(stderr, "keeping project p-kept") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	prof, creds, _, _ := config.LoadProfile("default")
	if prof.ProjectID != "p-kept" || creds.KeyID != "newkey00-0000" || creds.Secret != "new-secret" {
		t.Errorf("got %q %q", prof.ProjectID, creds.KeyID)
	}
}

func TestConfigure_RejectedKeyWritesNothing(t *testing.T) {
	fc := setupCLI(t)
	fc.iamStatus = http.StatusUnauthorized
	code, _, stderr := runCLI(t, fakeSecret+"\n", "configure", "--key-id", fakeKeyID, "--secret-stdin", "--project-id", manualProject)
	if code != clerrors.ExitAuth {
		t.Fatalf("exit %d, want %d: %s", code, clerrors.ExitAuth, stderr)
	}
	// Релизный аудит, R-15: код ошибки — в reason, а не внутри текста
	// («проверка ключа доступа: AUTH_FAILED: …»).
	if strings.Contains(stderr, "AUTH_FAILED") || !strings.Contains(stderr, "401") {
		t.Errorf("the message repeats the code or lost the cause: %s", stderr)
	}
	if _, err := os.Stat(config.CredentialsPath()); !os.IsNotExist(err) {
		t.Error("rejected credentials were stored")
	}
	code, _, stderr = runCLI(t, fakeSecret+"\n", "--json", "configure", "--key-id", fakeKeyID, "--secret-stdin", "--project-id", manualProject)
	if code != clerrors.ExitAuth || !strings.Contains(stderr, `"reason":"AUTH_FAILED"`) || strings.Contains(stderr, "AUTH_FAILED:") {
		t.Errorf("--json: exit %d: %s", code, stderr)
	}
}

func TestConfigure_MissingSecretWithoutTTY(t *testing.T) {
	setupCLI(t)
	code, _, stderr := runCLI(t, "", "configure", "--key-id", fakeKeyID)
	if code != clerrors.ExitAuth || !strings.Contains(stderr, "--secret-stdin") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
}

func TestConfigure_ListAndDelete(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-default")
	saveProfile(t, "prod", "p-prod")

	code, stdout, _ := runCLI(t, "", "--profile", "prod", "configure", "list")
	if code != 0 || !strings.Contains(stdout, "prod *") || !strings.Contains(stdout, "p-default") ||
		strings.Contains(stdout, fakeKeyID) {
		t.Errorf("exit %d, list:\n%s", code, stdout)
	}
	if code, _, _ := runCLI(t, "", "configure", "delete", "prod"); code != 0 {
		t.Errorf("delete exit %d", code)
	}
	code, stdout, _ = runCLI(t, "", "--json", "configure", "list")
	if code != 0 || strings.Contains(stdout, `"prod"`) || !strings.Contains(stdout, `"default"`) {
		t.Errorf("after delete: %s", stdout)
	}
	if code, _, _ := runCLI(t, "", "configure", "delete", "prod"); code != clerrors.ExitAuth {
		t.Errorf("deleting a missing profile: exit %d", code)
	}
}

func TestWhoami_ProfileWithoutEnvAndCachedToken(t *testing.T) {
	fc := setupCLI(t)
	saveProfile(t, "default", "p-1")
	// The token names its service account, as IAM's does: a cached token
	// without sub is dropped (findings ledger 1.8, № 98). IAM does not
	// tell the key's roles and term to this world: 403.
	fc.sub = "sa-1"
	base := httpretry.DefaultBase
	t.Cleanup(func() { httpretry.DefaultBase = base })
	httpretry.DefaultBase = iamAdminDenied{base}

	code, stdout, stderr := runCLI(t, "", "whoami")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{"Profile:     default", config.MaskKeyID(fakeKeyID), "(from profile)", "p-1", "issued by IAM now"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("output lacks %q:\n%s", want, stdout)
		}
	}
	if strings.Contains(stdout, fakeKeyID) {
		t.Errorf("key ID not masked:\n%s", stdout)
	}

	// A second process reuses the token from the disk cache.
	newProcess()
	code, stdout, _ = runCLI(t, "", "--json", "whoami")
	if code != 0 {
		t.Fatalf("second whoami exit %d", code)
	}
	if fc.iamCalls.Load() != 1 {
		t.Errorf("second whoami went to IAM: %d calls", fc.iamCalls.Load())
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("not JSON: %q", stdout)
	}
	if got["token_source"] != "cache" || got["project_id"] != "p-1" {
		t.Errorf("unexpected JSON: %v", got)
	}
}

func TestWhoami_UnknownProfileExitsTwoWithHint(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-1")
	code, _, stderr := runCLI(t, "", "whoami", "--profile", "nosuch")
	if code != clerrors.ExitAuth || !strings.Contains(stderr, "configure --profile nosuch") {
		t.Errorf("exit %d, stderr %q", code, stderr)
	}
}

func TestWhoami_FailuresExitTwo(t *testing.T) {
	fc := setupCLI(t)
	if code, _, stderr := runCLI(t, "", "whoami"); code != clerrors.ExitAuth || !strings.Contains(stderr, "configure") {
		t.Errorf("no credentials: exit %d, stderr %q", code, stderr)
	}
	saveProfile(t, "default", "p-1")
	fc.iamStatus = http.StatusForbidden
	if code, _, _ := runCLI(t, "", "whoami"); code != clerrors.ExitAuth {
		t.Errorf("rejected key: exit %d", code)
	}
}

func TestWhoami_EnvOverridesProfile(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-1")
	t.Setenv("CLOUDRU_KEY_ID", "envkey00-0000-0000-0000-000000000002")
	t.Setenv("CLOUDRU_SECRET", "env-secret")
	t.Setenv("CLOUDRU_PROJECT_ID", "p-env")
	code, stdout, _ := runCLI(t, "", "whoami")
	if code != 0 || !strings.Contains(stdout, "(from env)") || !strings.Contains(stdout, "p-env") ||
		!strings.Contains(stdout, config.MaskKeyID("envkey00-0000-0000-0000-000000000002")) {
		t.Errorf("exit %d:\n%s", code, stdout)
	}
}

func TestDeprecatedAPIKeyWarnsOnStderr(t *testing.T) {
	setupCLI(t)
	t.Setenv("CLOUDRU_API_KEY", fakeKeyID+":"+fakeSecret)
	code, stdout, stderr := runCLI(t, "", "--json", "whoami")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	// With --json the warning is a JSON line: stderr stays parseable.
	var w struct {
		Warning string `json:"warning"`
	}
	if err := json.Unmarshal([]byte(strings.SplitN(stderr, "\n", 2)[0]), &w); err != nil ||
		!strings.Contains(w.Warning, "CLOUDRU_API_KEY") || !strings.Contains(w.Warning, "deprecated") {
		t.Errorf("no deprecation warning on stderr: %q", stderr)
	}
	if strings.Contains(stdout, "warning") {
		t.Errorf("warning leaked into stdout: %q", stdout)
	}

	newProcess()
	if _, _, stderr := runCLI(t, "", "whoami"); !strings.Contains(stderr, "Warning: CLOUDRU_API_KEY") {
		t.Errorf("no text warning without --json: %q", stderr)
	}
}

func TestDoctor(t *testing.T) {
	setupCLI(t)
	code, stdout, _ := runCLI(t, "", "--json", "doctor")
	if code != clerrors.ExitAuth {
		t.Errorf("no credentials: exit %d, want %d\n%s", code, clerrors.ExitAuth, stdout)
	}
	// Without a key the config line is not "ok": it says the key is missing.
	var noKey struct {
		Checks []tools.DoctorCheck `json:"checks"`
	}
	_ = json.Unmarshal([]byte(stdout), &noKey)
	for _, c := range noKey.Checks {
		if c.Name == "config" && (c.Status != tools.CheckWarn || !strings.Contains(c.Detail, "access key not set")) {
			t.Errorf("no credentials: config check %q %q, want a warning about the key", c.Status, c.Detail)
		}
	}

	saveProfile(t, "default", "p-1")
	newProcess()
	code, stdout, stderr := runCLI(t, "", "--json", "doctor")
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, stdout, stderr)
	}
	var got struct {
		OK     bool                `json:"ok"`
		Checks []tools.DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("not JSON: %q", stdout)
	}
	status := map[string]string{}
	for _, c := range got.Checks {
		status[c.Name] = c.Status
	}
	for _, name := range []string{"version", "config", "credentials", "IAM API", "Compute API", "credentials.yaml"} {
		if status[name] != tools.CheckOK {
			t.Errorf("check %q = %q, want ok (all: %v)", name, status[name], got.Checks)
		}
	}
	if s := status["kubectl"]; s != tools.CheckOK && s != tools.CheckWarn {
		t.Errorf("kubectl check = %q", s)
	}

	if runtime.GOOS != "windows" {
		if err := os.Chmod(config.CredentialsPath(), 0o644); err != nil {
			t.Fatal(err)
		}
		newProcess()
		if code, _, _ := runCLI(t, "", "doctor"); code != clerrors.ExitAuth {
			t.Errorf("world-readable credentials.yaml: exit %d, want %d", code, clerrors.ExitAuth)
		}
	}
}

// Релизный аудит, R-06: без проекта doctor не «ок» с кодом 0 и не пишет
// «project_id из default»: проверка project_id — ошибка, код 2, как у
// команд, которым нужен проект. vm list без проекта — тоже код 2, и в
// облако запрос не уходит.
func TestDoctor_NoProjectIsAConfigError(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "")
	code, stdout, _ := runCLI(t, "", "--json", "doctor")
	if code != clerrors.ExitAuth {
		t.Errorf("no project: exit %d, want %d\n%s", code, clerrors.ExitAuth, stdout)
	}
	var got struct {
		OK     bool                `json:"ok"`
		Checks []tools.DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("not JSON: %q", stdout)
	}
	found := false
	for _, c := range got.Checks {
		switch c.Name {
		case "config":
			if strings.Contains(c.Detail, "project_id from") || !strings.Contains(c.Detail, "project_id not set") {
				t.Errorf("config check: %q", c.Detail)
			}
		case "project_id":
			found = c.Status == tools.CheckFail && strings.Contains(c.Detail, "evo project use")
		}
	}
	if !found || got.OK {
		t.Errorf("no failed project_id check: %+v", got)
	}

	newProcess()
	code, _, stderr := runCLI(t, "", "--json", "vm", "list")
	if code != clerrors.ExitAuth || !strings.Contains(stderr, `"reason":"CONFIG_INVALID"`) || !strings.Contains(stderr, "no project is set") {
		t.Errorf("vm list without a project: exit %d: %s", code, stderr)
	}
}

func TestDoctor_UnreachableAPIIsExitOne(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-1")
	tools.ComputeBaseURL = "http://127.0.0.1:1" // nothing listens on port 1
	code, stdout, _ := runCLI(t, "", "doctor")
	if code != clerrors.ExitGeneral || !strings.Contains(stdout, "unreachable") {
		t.Errorf("exit %d:\n%s", code, stdout)
	}
}

func TestBuildEngine_SharesTokenProvider(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-1")
	e1, err := buildEngine(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	e2, err := buildEngine(map[string]any{"Region": "other"})
	if err != nil {
		t.Fatal(err)
	}
	if e1.Auth != e2.Auth {
		t.Error("each Engine got its own token provider: MCP would exchange the key on every call")
	}
	if e1.Config.KeyID != fakeKeyID {
		t.Errorf("engine credentials not from the profile: %q", e1.Config.KeyID)
	}
}

// CLOUDRU_TIMEOUT sets how long deploy waits for the VM to become active.
func TestBuildEngine_TimeoutSetsVMWait(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-1")
	t.Setenv("CLOUDRU_TIMEOUT", "42")
	e, err := buildEngine(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	if e.Timings.VMPollTimeout != 42*time.Second {
		t.Errorf("VMPollTimeout = %v, want 42s", e.Timings.VMPollTimeout)
	}
}

// A key that sees several projects (organization level) is named as such by
// whoami and doctor; the project's source is shown (QA P5).
func TestWhoamiDoctor_KeyScope(t *testing.T) {
	fc := setupCLI(t)
	saveProfile(t, "default", "p-1")
	fc.orgProject = `[{"id":"p-1","name":"one"},{"id":"p-2","name":"two"}]`

	code, stdout, stderr := runCLI(t, "", "whoami")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{"p-1 (from profile)", "Projects:    2 visible to the key"} {
		if !strings.Contains(stdout, want) {
			t.Errorf("whoami lacks %q:\n%s", want, stdout)
		}
	}
	if !strings.Contains(stderr, "sees 2 projects") {
		t.Errorf("no warning about the key scope:\n%s", stderr)
	}

	newProcess()
	code, stdout, _ = runCLI(t, "", "--json", "doctor")
	if code != 0 {
		t.Fatalf("doctor exit %d: %s", code, stdout)
	}
	if !strings.Contains(stdout, `"key scope"`) || !strings.Contains(stdout, "sees 2 projects") {
		t.Errorf("doctor lacks the key scope warning:\n%s", stdout)
	}

	// The Organization API refuses to list: the scope is unknown, not an error.
	fc.orgStatus = http.StatusBadRequest
	newProcess()
	code, stdout, _ = runCLI(t, "", "--json", "whoami")
	if code != 0 {
		t.Fatalf("whoami with no project list: exit %d", code)
	}
	var got map[string]any
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("not JSON: %q", stdout)
	}
	if _, ok := got["visible_projects"]; ok {
		t.Errorf("visible_projects reported without a list: %v", got)
	}
}

// evo project list / use: the active project of the profile, by UUID or by
// name, refused when the key does not see it (az account set, yc config).
func TestProjectListUse(t *testing.T) {
	fc := setupCLI(t)
	saveProfile(t, "default", "p-1")
	fc.orgProject = `[{"id":"p-1","name":"one"},{"id":"p-2","name":"two"}]`

	code, stdout, stderr := runCLI(t, "", "project", "list")
	if code != 0 || !strings.Contains(stdout, "p-1 *") || !strings.Contains(stdout, "two") {
		t.Fatalf("project list: exit %d\n%s\n%s", code, stdout, stderr)
	}

	newProcess()
	if code, _, stderr := runCLI(t, "", "project", "use", "two"); code != 0 {
		t.Fatalf("project use two: exit %d: %s", code, stderr)
	}
	if p, _, _, _ := config.LoadProfile("default"); p.ProjectID != "p-2" {
		t.Errorf("profile project = %q, want p-2", p.ProjectID)
	}

	newProcess()
	if code, _, _ := runCLI(t, "", "project", "use", "p-unknown"); code != clerrors.ExitAuth {
		t.Errorf("unknown project: exit %d, want %d", code, clerrors.ExitAuth)
	}
	if p, _, _, _ := config.LoadProfile("default"); p.ProjectID != "p-2" {
		t.Errorf("a refused project changed the profile: %q", p.ProjectID)
	}

	// No project list for this key (a project-level service account): a
	// UUID is saved with a warning, a name is refused.
	fc.orgStatus = http.StatusBadRequest
	newProcess()
	// project list says so and shows the active project, exit 0 (QA r3 C3).
	code, stdout, stderr = runCLI(t, "", "project", "list")
	if code != 0 || !strings.Contains(stdout+stderr, "p-2") || !strings.Contains(stdout+stderr, "unknown") {
		t.Fatalf("project list without a list: exit %d\n%s\n%s", code, stdout, stderr)
	}
	newProcess()
	code, stdout, _ = runCLI(t, "", "--json", "project", "list")
	if code != 0 || !strings.Contains(stdout, `"active": "p-2"`) || !strings.Contains(stdout, `"note"`) {
		t.Fatalf("project list --json without a list: exit %d\n%s", code, stdout)
	}
	newProcess()
	uuid := "3f2a8c1e-0000-4000-8000-000000000001"
	code, _, stderr = runCLI(t, "", "project", "use", uuid)
	if code != 0 || !strings.Contains(stderr, "unchecked") {
		t.Fatalf("UUID without a list: exit %d: %s", code, stderr)
	}
	if p, _, _, _ := config.LoadProfile("default"); p.ProjectID != uuid {
		t.Errorf("profile project = %q, want %s", p.ProjectID, uuid)
	}
	newProcess()
	if code, _, _ := runCLI(t, "", "project", "use", "one"); code != clerrors.ExitAuth {
		t.Errorf("name without a list: exit %d, want %d", code, clerrors.ExitAuth)
	}
}

// whoami and doctor show the project the next command would use, so
// --project-id counts there too.
func TestWhoamiDoctor_ProjectFlag(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-1")
	code, stdout, stderr := runCLI(t, "", "--project-id", "p-flag", "whoami")
	if code != 0 || !strings.Contains(stdout, "p-flag (from flag)") {
		t.Fatalf("whoami --project-id: exit %d\n%s\n%s", code, stdout, stderr)
	}
	newProcess()
	code, stdout, _ = runCLI(t, "", "--project-id", "p-flag", "--json", "doctor")
	if code != 0 || !strings.Contains(stdout, "project_id from flag") {
		t.Fatalf("doctor --project-id: exit %d\n%s", code, stdout)
	}
}

// QA r4 Q11: без терминала и без флагов при сохранённом профиле configure
// отвечал «Профиль сохранён» с кодом 0, ничего не меняя. Теперь — та же
// ошибка, что без профиля; --project-id и --region по-прежнему меняют
// только своё со старым ключом.
func TestConfigure_NothingGivenWithoutTTYFails(t *testing.T) {
	fc := setupCLI(t)
	saveProfile(t, "default", "p-old")
	code, stdout, stderr := runCLI(t, "", "configure")
	if code != clerrors.ExitAuth || !strings.Contains(stderr, "--secret-stdin") || strings.Contains(stdout+stderr, "saved") {
		t.Fatalf("exit %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if n := fc.iamCalls.Load(); n != 0 {
		t.Errorf("IAM called %d times for a configure with nothing to do", n)
	}

	code, _, stderr = runCLI(t, "", "configure", "--project-id", manualProject)
	if code != 0 {
		t.Fatalf("--project-id alone: exit %d: %s", code, stderr)
	}
	prof, creds, _, _ := config.LoadProfile("default")
	if prof.ProjectID != manualProject || creds.KeyID != fakeKeyID || creds.Secret != fakeSecret {
		t.Errorf("--project-id alone: got project %q key %q", prof.ProjectID, creds.KeyID)
	}

	code, _, stderr = runCLI(t, "", "configure", "--region", zoneAZ1)
	if code != 0 {
		t.Fatalf("--region alone: exit %d: %s", code, stderr)
	}
	if prof, _, _, _ = config.LoadProfile("default"); prof.Region != zoneAZ1 {
		t.Errorf("--region alone: got region %q", prof.Region)
	}
}

// --project-id takes a UUID only: anything else is CONFIG_INVALID (exit 2)
// before the key is checked, and nothing is written (v1.0.1).
func TestConfigure_ProjectIDMustBeUUID(t *testing.T) {
	fc := setupCLI(t)
	code, _, stderr := runCLI(t, fakeSecret+"\n", "--json", "configure", "--key-id", fakeKeyID, "--secret-stdin", "--project-id", "evo configure")
	if code != clerrors.ExitAuth || !strings.Contains(stderr, `"reason":"CONFIG_INVALID"`) || !strings.Contains(stderr, "console") {
		t.Fatalf("exit %d, stderr %q", code, stderr)
	}
	if fc.iamCalls.Load() != 0 {
		t.Error("the key was checked for a bad project ID")
	}
	if _, err := os.Stat(config.CredentialsPath()); !os.IsNotExist(err) {
		t.Error("credentials written although configure failed")
	}
}

// A service answering 401 to the token the MCP server holds makes the next
// call exchange the key again: the process-wide provider drops the token
// from memory and from the file cache (G140-3; 55 calls in a row got 401
// in the Grok run of 1.4.0).
func TestTokenProvider_RejectedTokenIsExchangedAgain(t *testing.T) {
	fc := setupCLI(t)
	cfg := config.Config{Profile: "default", KeyID: fakeKeyID, Secret: fakeSecret}
	p := tokenProvider(cfg)
	tok, err := p.Token(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := p.Token(t.Context()); err != nil || fc.iamCalls.Load() != 1 {
		t.Fatalf("a held token was exchanged again: %d exchanges, %v", fc.iamCalls.Load(), err)
	}

	service := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, `{"message":"Jwt is expired"}`, http.StatusUnauthorized)
	}))
	t.Cleanup(service.Close)
	req, _ := http.NewRequest(http.MethodGet, service.URL, nil)
	req.Header.Set("Authorization", "Bearer "+tok.Value)
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()

	if _, err := tokenProvider(cfg).Token(t.Context()); err != nil {
		t.Fatal(err)
	}
	if fc.iamCalls.Load() != 2 {
		t.Errorf("after a 401 the rejected token was sent again: %d exchanges, want 2", fc.iamCalls.Load())
	}
}

// The renewal of a refused token reaches only the providers someone holds
// (auth keeps weak references): the engines of the CLI and of evo mcp, over
// stdio and HTTP alike, take theirs from tokenProvider, which holds it for
// the process. Dropped by the engine, the provider is still there for the
// next wait, and the same one (one exchange per token's life).
func TestTokenProvider_LivesForTheProcess(t *testing.T) {
	setupCLI(t)
	eng, err := buildEngine(map[string]any{})
	if err != nil {
		t.Fatal(err)
	}
	cfg := eng.Config
	p, ok := eng.Auth.(*auth.IAMProvider)
	if !ok {
		t.Fatalf("the engine of the CLI and evo mcp signs in with %T, not the provider of the process", eng.Auth)
	}
	w := weak.Make(p)
	eng, p = nil, nil
	for range 3 {
		runtime.GC()
	}
	held := w.Value()
	if held == nil {
		t.Fatal("the provider was collected once the engine was dropped: a wait would lose the renewal of its token")
	}
	if tokenProvider(cfg) != held {
		t.Error("the next engine gets another provider")
	}
	_ = eng
}

// A0-2: 'evo whoami' names each field of the tool's answer — the key's
// roles, or why they are unknown. The world's token is no JWT: the token
// names no service account, IAM is not asked.
func TestWhoami_RolesLine(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", "p-1")
	code, stdout, stderr := runCLI(t, "", "whoami")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if !strings.Contains(stdout, "Roles:       unknown: the IAM token names no service account") {
		t.Errorf("no roles line:\n%s", stdout)
	}
	for in, want := range map[string]string{
		`{"profile":"d","roles":[{"name":"platform.project.admin","expires_at":"2026-12-05T00:00:00Z"},{"name":"x\ny"}],"_untrusted":["roles"]}`: `Roles:       "platform.project.admin" until 2026-12-05T00:00:00Z, "x\ny"`,
		`{"profile":"d","roles":[],"roles_note":"no role of the key on the project"}`:                                                            "Roles:       none — no role of the key on the project",
	} {
		var buf bytes.Buffer
		if err := showWhoami(output.NewWithWriter(&buf, output.ModePlain, false), in); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), want) {
			t.Errorf("%s:\n%s\nwant %q", in, buf.String(), want)
		}
	}
}

// A0-3: 'evo whoami' names the key's term, and warns when it is within 5
// days: a person issues the next key.
func TestWhoami_KeyTermLine(t *testing.T) {
	for in, want := range map[string][]string{
		`{"profile":"d","key_expires_at":"2026-12-05T00:00:00Z"}`:                         {"Key term:    valid until 2026-12-05T00:00:00Z"},
		`{"profile":"d","key_expires_at":"2026-11-09T00:00:00Z","key_expires_soon":true}`: {"Key term:    valid until 2026-11-09T00:00:00Z", "Warning: the access key expires 2026-11-09T00:00:00Z", "evo login"},
		`{"profile":"d","key_term_note":"unknown: IAM did not tell it (403)"}`:            {"Key term:    unknown: IAM did not tell it (403)"},
	} {
		var out, errOut bytes.Buffer
		if err := showWhoami(output.NewWithWriters(&out, &errOut, output.ModePlain, false), in); err != nil {
			t.Fatal(err)
		}
		for _, w := range want {
			if !strings.Contains(out.String()+errOut.String(), w) {
				t.Errorf("%s:\n%s%s\nwant %q", in, out.String(), errOut.String(), w)
			}
		}
	}
}

// No key at all: the project is set by evo login together with the key, so
// doctor does not fail project_id on its own, and both the check and the
// verdict name evo login (findings ledger 1.8, № 86).
func TestDoctor_NoKeyNamesEvoLogin(t *testing.T) {
	setupCLI(t)
	code, stdout, stderr := runCLI(t, "", "--json", "doctor")
	if code != clerrors.ExitAuth {
		t.Errorf("no key: exit %d, want %d", code, clerrors.ExitAuth)
	}
	var got struct {
		Checks []tools.DoctorCheck `json:"checks"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("not JSON: %q", stdout)
	}
	for _, c := range got.Checks {
		if c.Name == "project_id" && (c.Status == tools.CheckFail || !strings.Contains(c.Detail, "evo login")) {
			t.Errorf("without a key the project check: %+v", c)
		}
	}
	if !strings.Contains(stderr, "evo login") {
		t.Errorf("the verdict does not name evo login: %s", stderr)
	}
}

// A half of the key pair in the environment: the key comes from the
// environment only as a pair, else from the profile — the error says so,
// not «no key»; a missing profile names evo login (№ 130).
func TestWhoami_HalfAnEnvKeyAndAMissingProfileSayWhy(t *testing.T) {
	setupCLI(t)
	t.Setenv("CLOUDRU_KEY_ID", "kid-only")
	code, stdout, stderr := runCLI(t, "", "--json", "whoami")
	if code == 0 || !strings.Contains(stdout+stderr, "CLOUDRU_KEY_ID is set without CLOUDRU_SECRET") {
		t.Errorf("CLOUDRU_KEY_ID alone: exit %d\n%s%s", code, stdout, stderr)
	}
	// The other half, and the pair of AI Agents (Qwen on #1116).
	for _, c := range []struct{ set, want string }{
		{"CLOUDRU_SECRET", "CLOUDRU_SECRET is set without CLOUDRU_KEY_ID"},
		{"EVOLUTION_SERVICE_ACCOUNT_KEY_ID", "EVOLUTION_SERVICE_ACCOUNT_KEY_ID is set without EVOLUTION_SERVICE_ACCOUNT_KEY_SECRET"},
	} {
		newProcess()
		t.Setenv("CLOUDRU_KEY_ID", "")
		t.Setenv(c.set, "half-only")
		code, stdout, stderr = runCLI(t, "", "--json", "whoami")
		if code == 0 || !strings.Contains(stdout+stderr, c.want) || strings.Contains(stdout+stderr, "half-only") {
			t.Errorf("%s alone: exit %d\n%s%s", c.set, code, stdout, stderr)
		}
		t.Setenv(c.set, "")
	}
	newProcess()
	t.Setenv("CLOUDRU_KEY_ID", "")
	code, stdout, stderr = runCLI(t, "", "--json", "--profile", "nope", "whoami")
	if code == 0 || !strings.Contains(stdout+stderr, "evo login --profile nope") {
		t.Errorf("a missing profile: exit %d\n%s%s", code, stdout, stderr)
	}
}

// iamAdminDenied answers 403 to the IAM API of service accounts and
// permissions; the rest goes to the transport installed before.
type iamAdminDenied struct{ base http.RoundTripper }

func (d iamAdminDenied) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Hostname() != "iam.api.cloud.ru" {
		return d.base.RoundTrip(r)
	}
	rec := httptest.NewRecorder()
	http.Error(rec, `{"message":"forbidden"}`, http.StatusForbidden)
	return rec.Result(), nil
}
