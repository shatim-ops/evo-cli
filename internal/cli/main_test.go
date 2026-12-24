// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/minio/minio-go/v7"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/spf13/pflag"
)

// TestMain runs the tests in English: they assert the English texts.
// Tests of the Russian output (ru_test.go, docs/commands.md) set the
// language themselves.
func TestMain(m *testing.M) {
	// kubetools resolves the binary before exec and filters the environment.
	// A missing fixture must fail the helper, never start another test suite.
	if isFakeKubeArg0(os.Args[0]) {
		runCLIFakeKubeHelper(filepath.Join(filepath.Dir(os.Args[0]), "fake-kube.json"))
		return
	}
	i18n.SetLang("en")
	// S3 retries on cut or 5xx answers do not sleep production backoff in tests.
	minio.DefaultRetryUnit = 0
	// No test opens a browser or signs in to Cloud.ru: evo login of a test
	// that sets no world (setupCLI, the world of B-2) ends at a discovery
	// nothing serves.
	openBrowser = func(string) error { return nil }
	// Port 22 of a VM of a world gets no answer and no connect is made:
	// what the CI's network gives a documentation address, on every
	// network (sshDial, deployplan.DialSSH).
	sshDial = func(context.Context, string) error { return context.DeadlineExceeded }
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return context.DeadlineExceeded }
	deployplan.FIPLookupInterval = time.Millisecond
	deployplan.SSHPortWait = 10 * time.Millisecond
	loginConfig = func(say func(string, string), open func(string) error) login.Config {
		c := login.Default(say, open)
		c.Issuer = "http://127.0.0.1:1/auth/system"
		c.Trusted = func(string) bool { return false }
		c.Ports = []int{0} // no test takes a registered port
		return c
	}
	httpretry.DefaultBackoff = time.Microsecond
	if dir, err := os.MkdirTemp("", "evo-cli-run-*"); err == nil {
		runCLIDir = dir
	}
	// No test goes to the network (noNetwork): a request off this
	// machine is refused, and the run fails naming it.
	guard := &noNetwork{base: httpretry.DefaultBase, seen: map[string]bool{}}
	httpretry.DefaultBase = guard
	code := m.Run()
	if runCLIDir != "" {
		_ = os.RemoveAll(runCLIDir)
	}
	removeFakeEvos()
	if leaks := guard.leaks(); len(leaks) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: %d request(s) of the tests went off this machine; give the world its answer (CLAUDE.md §5):\n  %s\n",
			len(leaks), strings.Join(leaks, "\n  "))
		if code == 0 {
			code = 1
		}
	}
	os.Exit(code)
}

type fakeKubeConfig struct {
	RecordFile   string `json:"record_file"`
	RecordPrefix string `json:"record_prefix"`
	ReadDashF    bool   `json:"read_dash_f"`
	ModeFile     string `json:"mode_file"`
	DefaultMode  string `json:"default_mode"`
	OKPrefix     string `json:"ok_prefix"`
	OKSuffix     string `json:"ok_suffix"`
	FailPrefix   string `json:"fail_prefix"`
	FailSuffix   string `json:"fail_suffix"`
	FailToStderr bool   `json:"fail_to_stderr"`
	FixedOK      string `json:"fixed_ok"`
	FixedFail    string `json:"fixed_fail"`
	IncludeArgs  bool   `json:"include_args"`
}

func runCLIFakeKubeHelper(cfgPath string) {
	raw, err := os.ReadFile(cfgPath)
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	var cfg fakeKubeConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(2)
	}
	args := os.Args[1:]
	var lines []string
	for i, a := range args {
		lines = append(lines, cfg.RecordPrefix+a)
		if cfg.ReadDashF && i > 0 && args[i-1] == "-f" {
			if b, rerr := os.ReadFile(a); rerr == nil {
				lines = append(lines, string(b))
			}
		}
	}
	if cfg.RecordFile != "" {
		content := strings.Join(lines, "\n")
		if len(lines) > 0 {
			content += "\n"
		}
		_ = os.WriteFile(cfg.RecordFile, []byte(content), 0o600)
	}
	mode := cfg.DefaultMode
	if mode == "" {
		mode = "ok"
	}
	if cfg.ModeFile != "" {
		if b, rerr := os.ReadFile(cfg.ModeFile); rerr == nil {
			if s := strings.TrimSpace(string(b)); s != "" {
				mode = s
			}
		}
	}
	flat := strings.ReplaceAll(strings.Join(lines, " "), "\n", " ")
	if !cfg.IncludeArgs {
		flat = ""
	}
	if mode == "fail" || mode == "1" {
		msg := cfg.FixedFail
		if msg == "" {
			msg = cfg.FailPrefix + flat + cfg.FailSuffix
		}
		if cfg.FailToStderr {
			fmt.Fprintln(os.Stderr, msg)
		} else {
			fmt.Println(msg)
		}
		os.Exit(1)
	}
	msg := cfg.FixedOK
	if msg == "" {
		msg = cfg.OKPrefix + flat + cfg.OKSuffix
	}
	fmt.Println(msg)
	os.Exit(0)
}

func linkFakeKubeExe(src, dst string) error {
	if runtime.GOOS != "windows" {
		return os.Symlink(src, dst)
	}
	// Windows may not allow symlinks. Copy only if a hard link is unavailable.
	dst += ".exe"
	if err := os.Link(src, dst); err == nil {
		return nil
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o755)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, in)
	if cerr := out.Close(); err == nil {
		err = cerr
	}
	return err
}

func putFakeKubeHelper(t *testing.T, cfg fakeKubeConfig) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binDir := t.TempDir()
	for _, name := range []string{"kubectl", "helm"} {
		if err := linkFakeKubeExe(exe, filepath.Join(binDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(binDir, "fake-kube.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, name := range []string{"kubectl", "helm"} {
		if p, err := exec.LookPath(name); err != nil || filepath.Dir(p) != binDir {
			t.Fatalf("fake %s is not first on PATH: %q, %v", name, p, err)
		}
	}
}

func TestKubeHelper_MissingConfigFailsWithoutRunningTests(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	helm := filepath.Join(t.TempDir(), "helm")
	if err := linkFakeKubeExe(exe, helm); err != nil {
		t.Fatal(err)
	}
	// If TestMain falls through, select no tests instead of recursing.
	cmd := exec.CommandContext(t.Context(), helm, "-test.run=^$")
	cmd.Env = config.ChildEnv()
	out, err := cmd.CombinedOutput()
	if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 2 || !bytes.Contains(out, []byte("fake-kube.json")) {
		t.Fatalf("want missing helper config (exit 2), got %v, output %q", err, out)
	}
}

func TestHandleError_WrappedCLIErrorKeepsHint(t *testing.T) {
	err := fmt.Errorf("list zones: %w", clerrors.New(clerrors.CodeAuthRequired,
		"Cloud.ru credentials not set", "Set CLOUDRU_KEY_ID and CLOUDRU_SECRET"))

	var buf bytes.Buffer
	handleError(output.NewWithWriter(&buf, output.ModePlain, false), err)

	got := buf.String()
	if !strings.Contains(got, "Error: list zones:") || !strings.Contains(got, "Cloud.ru credentials not set") {
		t.Errorf("message lost: %q", got)
	}
	if !strings.Contains(got, "Set CLOUDRU_KEY_ID and CLOUDRU_SECRET") {
		t.Errorf("hint lost through wrapping: %q", got)
	}
}

func TestHandleError_DirectCLIError(t *testing.T) {
	err := clerrors.New(clerrors.CodeVMNotFound, "vm not found", "check the id")

	var buf bytes.Buffer
	handleError(output.NewWithWriter(&buf, output.ModePlain, false), err)

	if want := "Error: vm not found\ncheck the id\n"; buf.String() != want {
		t.Errorf("got %q, want %q", buf.String(), want)
	}
}

func TestHandleError_JSON(t *testing.T) {
	err := fmt.Errorf("destroy: %w", clerrors.New(clerrors.CodeConfirmationRequired, "no tty", "use --force"))

	var buf bytes.Buffer
	handleError(output.NewWithWriter(&buf, output.ModeJSON, false), err)

	var got struct {
		Error struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
			Hint    string `json:"hint"`
		} `json:"error"`
	}
	if jerr := json.Unmarshal(buf.Bytes(), &got); jerr != nil {
		t.Fatalf("not JSON: %v: %q", jerr, buf.String())
	}
	if got.Error.Code != clerrors.ExitConfirmationRequired || got.Error.Hint != "use --force" ||
		!strings.Contains(got.Error.Message, "no tty") {
		t.Errorf("unexpected payload: %+v", got.Error)
	}
}

func TestHandleError_InterruptedKeepsHint(t *testing.T) {
	// As run() sees a deploy interrupted after the VM was created.
	inner := clerrors.Wrap(clerrors.CodeVMProvisionFailed, "deployment interrupted",
		"VM vm-1 was created and is still running. Use 'evo destroy --yes' to delete it.", context.Canceled)
	err := fmt.Errorf("%w: %w", context.Canceled, inner)

	var buf bytes.Buffer
	handleError(output.NewWithWriter(&buf, output.ModeJSON, false), err)

	if !strings.Contains(buf.String(), `"code":130`) || !strings.Contains(buf.String(), "vm-1") ||
		!strings.Contains(buf.String(), "destroy --yes") {
		t.Errorf("interrupt must keep the VM hint: %q", buf.String())
	}
}

// QA-16: Ctrl-C cuts off a request, which fails as API_UNREACHABLE with a
// hint about the proxy and "interrupt signal received". The error is
// "interrupted" (130, INTERRUPTED) without the network blamed, in both
// languages and both formats.
func TestHandleError_InterruptedNoNetworkHint(t *testing.T) {
	defer i18n.SetLang(i18n.EN)
	for _, lang := range []string{i18n.EN, i18n.RU} {
		i18n.SetLang(lang)
		cut := stderrors.New("interrupt signal received")
		inner := clerrors.Wrap(clerrors.CodeAPIUnreachable, i18n.T("failed to reach IAM endpoint", "IAM недоступен"),
			clerrors.NetworkHint(&net.OpError{Op: "proxyconnect", Net: "tcp", Err: cut}, "check the network"), cut)
		err := fmt.Errorf("%w: %w", context.Canceled, fmt.Errorf("vm_list: %w", inner))
		want := i18n.T("interrupted", "прервано")

		var buf bytes.Buffer
		handleError(output.NewWithWriter(&buf, output.ModeJSON, false), err)
		var got struct {
			Error struct {
				Code    int    `json:"code"`
				Reason  string `json:"reason"`
				Message string `json:"message"`
				Hint    string `json:"hint"`
			} `json:"error"`
		}
		if e := json.Unmarshal(buf.Bytes(), &got); e != nil {
			t.Fatalf("%s: %v: %q", lang, e, buf.String())
		}
		if got.Error.Code != clerrors.ExitInterrupted || got.Error.Reason != clerrors.ReasonInterrupted ||
			got.Error.Message != want || got.Error.Hint != "" {
			t.Errorf("%s: %+v", lang, got.Error)
		}

		buf.Reset()
		handleError(output.NewWithWriter(&buf, output.ModeText, false), err)
		text := buf.String()
		if !strings.Contains(text, want) || strings.Contains(text, "IAM") || strings.Contains(strings.ToLower(text), "proxy") ||
			strings.Contains(text, "прокси") || strings.Contains(text, "interrupt signal") {
			t.Errorf("%s: text %q", lang, text)
		}
	}
}

func TestRun_UsageErrorsExitOne(t *testing.T) {
	for _, args := range [][]string{{"nosuchcmd"}, {"deploy", "--nosuchflag"}, {"mcp", "--toolsets", "vm,nosuch"}} {
		if got := run(args); got != clerrors.ExitGeneral {
			t.Errorf("run(%v) = %d, want %d", args, got, clerrors.ExitGeneral)
		}
	}
}

func TestRun_MissingCredentialsExitTwo(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_CONFIG_DIR", dir)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
	t.Setenv("CLOUDRU_API_KEY", "")

	if got := run([]string{"list-zones"}); got != clerrors.ExitAuth {
		t.Errorf("run(list-zones) = %d, want %d", got, clerrors.ExitAuth)
	}
}

func recordDestroyFlagVM(t *testing.T, dir string) {
	t.Helper()
	const project = "00000000-0000-4000-8000-000000000001"
	t.Setenv("CLOUDRU_PROJECT_ID", project)
	sf := &state.File{Version: 1}
	sf.UpsertDeployment(state.DeploymentRecord{ID: "vm-1", VMID: "vm-1", ProjectID: project, Status: "running"})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	original := httpClient
	t.Cleanup(func() { httpClient = original })
	httpClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/v1/interfaces", "/api/v1/security-groups":
			if r.Method == http.MethodGet && r.URL.Query().Get("project_id") == project {
				return contractRT{status: http.StatusOK, body: `{"items":[],"total":0}`}.RoundTrip(r)
			}
		}
		t.Errorf("unexpected request from flag test: %s %s", r.Method, r.URL)
		return nil, fmt.Errorf("unexpected request")
	})}
}

// Глобальные --yes/--dry-run доходят до destroy: без терминала и без --yes —
// код 3, --dry-run — 0 и ВМ на месте, --yes проходит гейт (и упирается в
// отсутствие кредов, то есть в облако, а не в подтверждение).
func TestRun_DestroyConfirmationFlags(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_CONFIG_DIR", dir)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
	t.Setenv("CLOUDRU_API_KEY", "")
	oldTTY := confirm.StdinIsTTY
	confirm.StdinIsTTY = func() bool { return false }
	t.Cleanup(func() { confirm.StdinIsTTY = oldTTY })

	recordDestroyFlagVM(t, dir)

	for _, c := range []struct {
		args []string
		want int
	}{
		{[]string{"destroy"}, clerrors.ExitConfirmationRequired},
		{[]string{"destroy", "--json"}, clerrors.ExitConfirmationRequired},
		{[]string{"destroy", "--dry-run"}, clerrors.ExitOK},
		{[]string{"destroy", "--dry-run", "--yes"}, clerrors.ExitOK},
		{[]string{"destroy", "-y"}, clerrors.ExitAuth},
	} {
		if got := run(c.args); got != c.want {
			t.Errorf("run(%v) = %d, want %d", c.args, got, c.want)
		}
	}
	after, _ := state.Read(state.DefaultPath(dir))
	if a := after.ActiveDeployment(); a == nil || a.VMID != "vm-1" {
		t.Fatalf("deployment changed: %+v", a)
	}
}

// destroy --force still agrees in advance, like --yes, but is hidden from
// help and warns: deploy --force means something else.
func TestRun_DestroyForceIsDeprecatedYes(t *testing.T) {
	setupCLI(t)
	recordDestroyFlagVM(t, ".")
	code, _, stderr := runCLI(t, "", "destroy", "--force")
	if code != clerrors.ExitAuth { // past the gate, no credentials
		t.Errorf("destroy --force: exit %d, want %d\n%s", code, clerrors.ExitAuth, stderr)
	}
	if !strings.Contains(stderr, "destroy --force is deprecated: use --yes") {
		t.Errorf("no deprecation warning:\n%s", stderr)
	}
	newProcess()
	_, stdout, _ := runCLI(t, "", "destroy", "--help")
	if strings.Contains(stdout, "--force") {
		t.Errorf("--force still in destroy --help:\n%s", stdout)
	}
	newProcess()
	if _, stdout, _ := runCLI(t, "", "deploy", "--help"); !strings.Contains(stdout, "--force") {
		t.Errorf("deploy --force must stay:\n%s", stdout)
	}
}

// Commands that never reach a VM must not leave an SSH key in the project.
func TestRun_CommandsWithoutVMCreateNoSSHKey(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("CLOUDRU_CONFIG_DIR", dir)
	t.Setenv("CLOUDRU_KEY_ID", "")
	t.Setenv("CLOUDRU_SECRET", "")
	t.Setenv("CLOUDRU_API_KEY", "")

	for _, args := range [][]string{{"list-zones"}, {"list-images"}, {"status"}, {"verify"}, {"init", "--non-interactive"}} {
		_ = run(args)
		if _, err := os.Stat(filepath.Join(dir, ".evo", "id_ed25519")); err == nil {
			t.Fatalf("run(%v) created an SSH key", args)
		}
	}
}

// The global flags live for one run: --profile ci of one CLI run made the
// next test that builds an engine without run() read a profile it never
// saved (TestContract_EveryPreviewPricedOrListed on main under -shuffle);
// --project-id and --region, missing from a hand-written list of this
// test, did the same with the project (#322). Every persistent flag of the
// root is given a value, and every one is back at its default after the
// run: a new global flag is in the test without a line here.
func TestRun_GlobalFlagsDoNotOutliveTheRun(t *testing.T) {
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	flags := newRootCmd().PersistentFlags()
	var args []string
	flags.VisitAll(func(f *pflag.Flag) {
		switch f.Value.Type() {
		case "bool":
			args = append(args, "--"+f.Name)
		case "string":
			args = append(args, "--"+f.Name, "x-"+f.Name)
		default:
			t.Errorf("--%s: a global flag of type %s; give it a value here", f.Name, f.Value.Type())
		}
	})
	if len(args) == 0 {
		t.Fatal("the root has no persistent flags: the test checks nothing")
	}
	runCLI(t, "", append(args, "version")...)
	flags.VisitAll(func(f *pflag.Flag) {
		if got := f.Value.String(); got != f.DefValue {
			t.Errorf("after the run: --%s is %q, not its default %q", f.Name, got, f.DefValue)
		}
	})
}

func isFakeKubeArg0(arg0 string) bool {
	name := strings.TrimSuffix(strings.ToLower(filepath.Base(arg0)), ".exe")
	return name == "helm" || name == "kubectl"
}

func TestTestMain_IgnoresFakeKubeEnvWhenInvokedAsTestBinary(t *testing.T) {
	if os.Getenv("EVO_TEST_D10_CHILD") == "1" {
		fmt.Println("D10_CLI_CHILD_EXECUTED")
		return
	}
	for _, tc := range []struct {
		arg0 string
		want bool
	}{
		{"helm", true},
		{"kubectl", true},
		{filepath.Join("bin", "HELM.EXE"), true},
		{filepath.Join("bin", "kubectl.exe"), true},
		{filepath.Join("bin", "cli.test"), false},
		{filepath.Join("bin", "cli.test.exe"), false},
		{"mcp.test", false},
		{"", false},
	} {
		if got := isFakeKubeArg0(tc.arg0); got != tc.want {
			t.Errorf("isFakeKubeArg0(%q) = %v, want %v", tc.arg0, got, tc.want)
		}
	}

	cmd := exec.Command(os.Args[0], "-test.run=^TestTestMain_IgnoresFakeKubeEnvWhenInvokedAsTestBinary$", "-test.v", "-test.count=1")
	cmd.Env = append(os.Environ(),
		"EVO_TEST_D10_CHILD=1",
		"EVO_TEST_FAKE_KUBE=1",
		"EVO_TEST_FAKE_KUBE_CFG=nonexistent-should-not-hijack",
	)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child cli test binary failed when fake kube env was set: %v\n%s", err, out)
	}
	if !strings.Contains(string(out), "D10_CLI_CHILD_EXECUTED") || !strings.Contains(string(out), "--- PASS: TestTestMain_IgnoresFakeKubeEnvWhenInvokedAsTestBinary") {
		t.Fatalf("child cli test binary did not execute requested -run test:\n%s", out)
	}
}
