// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/journal"
)

func localTree(t *testing.T, stdin io.Reader, line ...string) (map[string]any, error) {
	t.Helper()
	cmd, c, tl := findLeaf(t, line[0], line[1])
	cmd.SetIn(stdin)
	if err := cmd.ParseFlags(line[2:]); err != nil {
		t.Fatal(err)
	}
	return treeArgs(cmd, c, tl, parsePositionals(c.Args), c.flagArgs(tl), cmd.Flags().Args())
}

func TestLocalInputBounds(t *testing.T) {
	for _, tc := range []struct {
		name  string
		limit int
		read  func(string, io.Reader) error
	}{
		{"meta", 65536, func(path string, in io.Reader) error {
			if path != "-" {
				path = "@" + path
			}
			_, err := localTree(t, in, "vm", "create", "a", "--meta", "x="+path)
			return err
		}},
		{"secret", 65536, func(path string, in io.Reader) error {
			_, err := localTree(t, in, "secret", "create", "a", "--value-file", path)
			return err
		}},
		{"manifest", 4194304, func(path string, in io.Reader) error {
			_, err := localTree(t, in, "stack", "plan", "--manifest", path)
			return err
		}},
		{"args", 4194304, func(path string, in io.Reader) error {
			_, err := buildToolArgs(lookup(t, "list_zones"), path, "", nil, toolFileInput{stdin: in})
			return err
		}},
		{"external", 65536, func(path string, in io.Reader) error { _, err := externalFile(path, in); return err }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "input")
			for _, n := range []int{tc.limit, tc.limit + 1} {
				raw := "{}" + strings.Repeat(" ", n-2)
				if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
					t.Fatal(err)
				}
				for _, src := range []string{path, "-"} {
					in := strings.NewReader(raw)
					err := tc.read(src, in)
					if (err == nil) != (n == tc.limit) || (src == "-" && in.Len() != 0) {
						t.Errorf("n=%d stdin=%v remaining=%d err=%v", n, src == "-", in.Len(), err)
					}
				}
			}
		})
	}
}

func TestLocalInputStdin(t *testing.T) {
	setupCLI(t)
	russian(t)
	for _, line := range [][]string{{"vm", "create", "web", "--meta"}, {"deploy", "plan", "--meta"}, {"ca", "deploy", "app", "--image", "test", "--env"}} {
		in := strings.NewReader("untouched")
		_, err := localTree(t, in, append(line, "x=-", line[len(line)-1], "y=-")...)
		if clerrors.Reason(err) != clerrors.CodeUsage || in.Len() != 9 {
			t.Errorf("%v: read stdin or missing USAGE: %v", line, err)
		}
		if err := os.WriteFile("-", nil, 0600); err != nil {
			t.Fatal(err)
		}
		_, err = localTree(t, in, append(line, "x=@-")...)
		if err == nil || !strings.Contains(err.Error(), "файл пуст") || in.Len() != 9 {
			t.Errorf("%v: @-: %v", line, err)
		}
	}
	if _, err := buildToolArgs(lookup(t, "list_zones"), "-", "", nil); clerrors.Reason(err) != clerrors.CodeUsage {
		t.Errorf("nil stdin: %v", err)
	}
	code, _, diag := runCLI(t, "", "tools", "call", "list_zones", "--args-file=", "--json")
	if e, ok := errorEnvelope(diag); code != 1 || !ok || e.Reason != clerrors.CodeUsage || !strings.Contains(e.Message, "--args-file") {
		t.Errorf("empty flag: %d %s", code, diag)
	}
}

func TestLocalInputTTY(t *testing.T) {
	setupCLI(t)
	old := saveTerminal
	t.Cleanup(func() { saveTerminal = old })
	saveTerminal = func() func() { return func() {} }
	stdinIsTerminal = func() bool { return true }
	var prompt bytes.Buffer
	calls := 0
	size := 65536
	readPassword = func() ([]byte, error) { calls++; return bytes.Repeat([]byte("x"), size), nil }
	cmd := &cobra.Command{}
	cmd.SetErr(&prompt)
	cmd.SetIn(os.Stdin)
	cmd.SetContext(t.Context())
	if _, err := pairsArg(cmd, "meta", []string{"a=-", "b=-"}); clerrors.Reason(err) != clerrors.CodeUsage || calls != 0 || prompt.Len() != 0 {
		t.Error("prompt before checking all readers")
	}
	for _, size = range []int{65536, 65537} {
		v, err := newConsole(os.Stdin, &prompt, true).askSecret(t.Context(), "secret")
		if (size == 65536 && (err != nil || len(v) != size)) || (size > 65536 && (err == nil || v != "")) {
			t.Errorf("tty size %d: %v", size, err)
		}
	}
}

func TestLocalInputArrayUnicode(t *testing.T) {
	p := param{Type: "array", ItemType: "string"}
	for _, raw := range []string{`["\ud800"]`, "[\"\xff\"]"} {
		if _, err := coerceArg(p, raw); clerrors.Reason(err) != clerrors.CodeUsage {
			t.Errorf("invalid array encoding: %v", err)
		}
	}
	if _, err := coerceArg(p, `["\ud83d\ude00"]`); err != nil {
		t.Fatal(err)
	}
}

func TestLocalInputObjects(t *testing.T) {
	for _, raw := range []string{"{\"x\":\"\\ud800\"}", "{\"x\":\"\xff\"}"} {
		_, err := localTree(t, strings.NewReader(raw), "k8s", "add-addon", addonClusterID, "test", "--config", "-")
		if clerrors.Reason(err) != clerrors.CodeUsage {
			t.Errorf("invalid Unicode accepted: %v", err)
		}
	}
	yaml := parityArgs["k8s_apply"]["manifest"].(string)
	got, err := localTree(t, nil, "k8s", "apply", addonClusterID, "--manifest", yaml)
	if err != nil || got["manifest"] != yaml {
		t.Fatalf("literal manifest changed: %v", err)
	}
}

func TestLocalInputRedaction(t *testing.T) {
	setupCLI(t)
	saveProfile(t, "default", pvProject)
	if code, _, _ := runCLI(t, "", "diag", "on"); code != 0 || !journal.Active() {
		t.Fatal("journal disabled")
	}
	rt := &countingFailRT{}
	base := httpretry.DefaultBase
	httpretry.DefaultBase = rt
	t.Cleanup(func() { httpretry.DefaultBase = base })
	const name = "SyntheticLocalName87"
	const value = "SyntheticLocalValue42"
	path := filepath.Join(t.TempDir(), name)
	for _, tc := range []struct {
		line   []string
		secret bool
	}{
		{[]string{"vm", "create", "web", "--meta"}, true},
		{[]string{"deploy", "plan", "--meta"}, true},
		{[]string{"ca", "deploy", "app", "--image", "test", "--env"}, true},
		{[]string{"secret", "create", "app", "--value-file"}, true},
		{[]string{"secret", "add-version", "app", "--value-file"}, true},
		{[]string{"pg", "user-create", parityVM, "app", "--password-file"}, true},
		{[]string{"cert", "import", "app", "--private-key-file"}, true},
		{[]string{"k8s", "add-addon", addonClusterID, "test", "--config"}, false},
		{[]string{"stack", "plan", "--manifest"}, false},
		{[]string{"tools", "call", "list_zones", "--args-file"}, false},
	} {
		raw := value
		if tc.secret {
			raw += strings.Repeat("x", 65536)
		}
		if err := os.WriteFile(path, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		for _, src := range []string{path + "-missing", path, "-"} {
			if flag := tc.line[len(tc.line)-1]; flag == "--meta" || flag == "--env" {
				if src != "-" {
					src = "@" + src
				}
				src = "key=" + src
			}
			for _, opts := range [][]string{{"--verbose"}, {"--json"}, {"--verbose", "--json"}} {
				newProcess()
				code, out, diag := runCLI(t, raw, append(append(tc.line, src), opts...)...)
				if code != 1 || out != "" || diag == "" || rt.calls.Load() != 0 {
					t.Errorf("%v: exit %d, HTTP %d", tc.line, code, rt.calls.Load())
				}
				if opts[len(opts)-1] == "--json" {
					for line := range strings.Lines(diag) {
						if e, ok := errorEnvelope(line); !json.Valid([]byte(line)) || !ok || e.Reason != clerrors.CodeUsage {
							t.Errorf("%v: invalid NDJSON", tc.line)
						}
					}
				}
				for _, s := range []string{name, value} {
					if leaks(out+diag, s) != "" {
						t.Errorf("%v %v: leaked canary", tc.line, opts)
					}
					secretOnlyIn(t, tc.line[0], os.Getenv("HOME"), s)
				}
			}
		}
	}
}

func TestLocalInputReadErrors(t *testing.T) {
	const canary = "SyntheticReadError71"
	for _, cause := range []error{
		&os.PathError{Op: "read", Path: canary, Err: os.ErrPermission},
		&config.FileTooLargeError{Path: canary, MaxBytes: 1},
		&config.FileReplacedError{Path: canary},
		errors.New(canary),
	} {
		in := iotest.ErrReader(cause)
		_, pairs := localTree(t, in, "vm", "create", "a", "--meta", "x=-")
		_, secret := localTree(t, in, "secret", "create", "a", "--value-file", "-")
		_, manifest := localTree(t, in, "stack", "plan", "--manifest", "-")
		_, args := buildToolArgs(lookup(t, "list_zones"), "-", "", nil, toolFileInput{stdin: in})
		_, ext := externalFile("-", in)
		for _, err := range []error{pairs, secret, manifest, args, ext} {
			var ce *clerrors.CLIError
			if !errors.As(err, &ce) || ce.Err != nil || ce.Code != clerrors.CodeUsage || strings.Contains(ce.Message+ce.Hint, canary) {
				t.Errorf("unsafe diagnostic for %T", cause)
			}
		}
	}
}

func TestLocalInputFilesOrder(t *testing.T) {
	_, tl, r := sampleLeaf(t, func(context.Context, map[string]any) (string, bool) { panic("unexpected request") })
	cmd := newToolsCallCmd(r)
	cmd.SetContext(withRegistry(t.Context(), r))
	path := filepath.Join(t.TempDir(), "SyntheticMissingInput")
	if err := cmd.ParseFlags([]string{"--settings-file", path, "--code-file", path}); err != nil {
		t.Fatal(err)
	}
	for range 32 {
		err := cmd.RunE(cmd, []string{tl.Name})
		if clerrors.Reason(err) != clerrors.CodeUsage || !strings.Contains(err.Error(), "--code-file") || strings.Contains(err.Error(), path) {
			t.Fatalf("first invalid flag: %v", err)
		}
	}
}
