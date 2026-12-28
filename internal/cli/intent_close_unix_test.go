// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build linux || darwin

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"golang.org/x/sys/unix"
)

type ptyRunOptions struct {
	terminal      string
	prebuffered   string
	waitForPrompt []string
	afterPrompt   string
}

// Use real Unix terminal descriptors for run(), so the normal Go test
// coverage counters also see the CLI's eligibility and confirmation path.
func runIntentClosePTYWith(t *testing.T, args []string, opts ptyRunOptions) (int, string) {
	t.Helper()
	master, slave := openIntentPTY(t)
	in, out := slave, slave
	if opts.terminal == "split terminals" {
		_, out = openIntentPTY(t)
	}
	if opts.terminal == "pipe" {
		reader, writer, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer reader.Close()
		payload := opts.afterPrompt
		if payload == "" {
			payload = opts.prebuffered
		}
		if payload != "" {
			if _, err := io.WriteString(writer, payload); err != nil {
				writer.Close()
				t.Fatal(err)
			}
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		in = reader
	} else if opts.prebuffered != "" {
		if _, err := io.WriteString(master, opts.prebuffered); err != nil {
			t.Fatal(err)
		}
	}

	type readResult struct {
		raw []byte
		err error
	}
	done := make(chan readResult, 1)
	go func() {
		var buf bytes.Buffer
		chunk := make([]byte, 4096)
		sent := false
		for {
			n, err := master.Read(chunk)
			if n > 0 {
				buf.Write(chunk[:n])
				if !sent && opts.terminal != "pipe" && opts.afterPrompt != "" && len(opts.waitForPrompt) > 0 {
					s := buf.String()
					ready := true
					for _, needle := range opts.waitForPrompt {
						if !strings.Contains(s, needle) {
							ready = false
							break
						}
					}
					if ready {
						sent = true
						_, _ = io.WriteString(master, opts.afterPrompt)
					}
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) || errors.Is(err, unix.EIO) {
					done <- readResult{buf.Bytes(), nil}
					return
				}
				done <- readResult{buf.Bytes(), err}
				return
			}
		}
	}()

	code := func() int {
		oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
		defer func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()
		os.Stdin, os.Stdout, os.Stderr = in, out, slave
		return run(args)
	}()
	drainIntentPTY(slave)
	if err := slave.Close(); err != nil {
		t.Fatal(err)
	}
	res := <-done
	if res.err != nil {
		t.Fatal(res.err)
	}
	return code, string(res.raw)
}

func runIntentClosePTY(t *testing.T, args []string, input string, terminal string) (int, string) {
	t.Helper()
	opts := ptyRunOptions{
		terminal: terminal,
	}
	if input != "" {
		opts.waitForPrompt = []string{"Enter the full receipt ID:"}
		opts.afterPrompt = input + "\n"
	}
	return runIntentClosePTYWith(t, args, opts)
}

func clearCIEnv(t *testing.T) {
	t.Helper()
	for _, name := range []string{"CI", "GITHUB_ACTIONS", "GITLAB_CI", "JENKINS_URL", "TF_BUILD", "BUILDKITE", "CIRCLECI", "TEAMCITY_VERSION"} {
		t.Setenv(name, "")
	}
}

func TestIntentCloseUnixTerminal(t *testing.T) {
	setupCLI(t)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.EN)
	clearCIEnv(t)
	if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret, Login: &config.LoginKey{ServiceAccountID: "receipt-account"}}); err != nil {
		t.Fatal(err)
	}
	key := &state.Maker{ServiceAccountID: "receipt-account", KeyID: config.MaskKeyID(fakeKeyID)}
	rec, err := intent.Open(intent.Dir(root), intent.Intent{Tool: "redis_create", Name: "review-me", StartedAt: time.Now(), Surface: "cli", Counts: true, Ended: true, Sent: true, Key: key, ProjectID: pvProject})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rec.Dir, rec.ID+".json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"intent", "close", rec.ID}
	const prompt = "Enter the full receipt ID:"
	const warning = "This closes local review only. The cloud outcome is unknown."
	const refusal = "Closing a receipt requires a new confirmation in a local terminal."
	const mismatchEN = "The entered ID did not match the full receipt ID. Local review was not closed."
	const mismatchRU = "Введённый ID не совпал с полным ID квитанции. Локальный разбор не закрыт."
	checkReceipt := func(t *testing.T, want int) {
		t.Helper()
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, original) {
			t.Fatalf("D121: receipt changed: %v", err)
		}
		files, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json"))
		if err != nil || len(files) != want {
			t.Fatalf("D121: decision files=%v want %d: %v", files, want, err)
		}
		if want == 1 {
			rawBytes, err := os.ReadFile(files[0])
			if err != nil {
				t.Fatalf("D121: read decision.json: %v", err)
			}
			var raw map[string]any
			if err := json.Unmarshal(rawBytes, &raw); err != nil {
				t.Fatalf("D121: invalid decision.json: %v (%s)", err, rawBytes)
			}
			if got, ok := raw["cloud_outcome"].(string); !ok || got != "unknown" {
				t.Fatalf("D121: decision.json literal key \"cloud_outcome\" = %#v, want \"unknown\"", raw["cloud_outcome"])
			}
		}
		s, err := intent.PreviewManual(root, rec.ID, "default")
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		marked, err := s.Marked()
		if err != nil || marked != (want == 1) {
			t.Fatalf("D121: marked=%v decisions=%d err=%v", marked, want, err)
		}
	}
	for _, tc := range []struct{ name, flag string }{
		{"pipe", ""}, {"split terminals", ""}, {"CI", ""}, {"yes", "--yes"}, {"json", "--json"}, {"dry run", "--dry-run"}, {"non-interactive", "--non-interactive"}, {"wrong ID", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			line := slices.Clone(args)
			if tc.flag != "" {
				line = append(line, tc.flag)
			}
			if tc.name == "CI" {
				t.Setenv("GITHUB_ACTIONS", "true")
			}
			input := rec.ID
			if tc.name == "wrong ID" {
				input = rec.ID[:8]
			}
			code, transcript := runIntentClosePTY(t, line, input, tc.name)
			wantMsg := refusal
			if tc.name == "wrong ID" {
				wantMsg = mismatchEN
			}
			if code != 3 || !strings.Contains(transcript, wantMsg) || strings.Contains(transcript, prompt) != (tc.name == "wrong ID") {
				t.Fatalf("D121: exit %d: %q", code, transcript)
			}
			if tc.name == "wrong ID" && strings.Contains(transcript, refusal) {
				t.Fatalf("D121: wrong ID in TTY must not print terminal-required refusal: %q", transcript)
			}
			checkReceipt(t, 0)
		})
	}
	t.Run("wrong ID localized in real PTY", func(t *testing.T) {
		for _, tc := range []struct {
			lang       string
			promptText string
			want       string
			forbidden  string
		}{
			{i18n.RU, "Введите полный ID квитанции:", mismatchRU, "новое подтверждение в локальном терминале"},
			{i18n.EN, prompt, mismatchEN, refusal},
		} {
			t.Run(tc.lang, func(t *testing.T) {
				t.Setenv("EVO_LANG", tc.lang)
				orig := i18n.Lang()
				i18n.SetLang(tc.lang)
				defer i18n.SetLang(orig)
				code, transcript := runIntentClosePTYWith(t, args, ptyRunOptions{
					terminal:      "same terminal",
					waitForPrompt: []string{tc.promptText},
					afterPrompt:   rec.ID[:8] + "\n",
				})
				if code != clerrors.ExitConfirmationRequired || !strings.Contains(transcript, tc.want) || strings.Contains(transcript, tc.forbidden) {
					t.Fatalf("D121: %s wrong ID exit=%d transcript=%q", tc.lang, code, transcript)
				}
				checkReceipt(t, 0)
			})
		}
	})
	t.Run("cross-mode login receipt refused with exact same env key", func(t *testing.T) {
		loginRec, err := intent.Open(intent.Dir(root), intent.Intent{
			Tool: "redis_create", Name: "login-only-target", StartedAt: time.Now(),
			Surface: "cli", Counts: true, Ended: true, Sent: true,
			Key:            key,
			KeyFingerprint: intent.KeyFingerprint(fakeKeyID),
			KeyAuthDigest:  intent.KeyAuthDigest(fakeKeyID, fakeSecret),
			ProjectID:      pvProject,
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Remove(filepath.Join(loginRec.Dir, loginRec.ID+".json")) })
		t.Setenv("CLOUDRU_KEY_ID", fakeKeyID)
		t.Setenv("CLOUDRU_SECRET", fakeSecret)
		code, transcript := runIntentClosePTY(t, []string{"intent", "close", loginRec.ID}, loginRec.ID, "same terminal")
		if code != 1 || !strings.Contains(transcript, "Cannot verify the owner and project") || strings.Contains(transcript, prompt) {
			t.Fatalf("D121: cross-mode login receipt with env key exit=%d transcript=%q", code, transcript)
		}
		if files, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); err != nil || len(files) != 0 {
			t.Fatalf("D121: decision created for cross-mode refusal: %v (err=%v)", files, err)
		}
	})
	t.Run("pre-buffered full ID before preview rejected", func(t *testing.T) {
		code, transcript := runIntentClosePTYWith(t, args, ptyRunOptions{
			terminal:    "same terminal",
			prebuffered: rec.ID + "\n",
		})
		if code != clerrors.ExitConfirmationRequired || !strings.Contains(transcript, refusal) {
			t.Fatalf("D121: pre-buffered full ID exit=%d, want %d: %q", code, clerrors.ExitConfirmationRequired, transcript)
		}
		checkReceipt(t, 0)
	})
	t.Run("pre-buffered partial ID before preview flushed", func(t *testing.T) {
		code, transcript := runIntentClosePTYWith(t, args, ptyRunOptions{
			terminal:      "same terminal",
			prebuffered:   rec.ID,
			waitForPrompt: []string{prompt},
			afterPrompt:   "\n",
		})
		if code != clerrors.ExitConfirmationRequired || !strings.Contains(transcript, mismatchEN) {
			t.Fatalf("D121: pre-buffered partial ID exit=%d, want %d: %q", code, clerrors.ExitConfirmationRequired, transcript)
		}
		checkReceipt(t, 0)
	})
	t.Run("other project", func(t *testing.T) {
		code, transcript := runIntentClosePTY(t, append(slices.Clone(args), "--project-id", parityVM), rec.ID, "same terminal")
		if code != 1 || !strings.Contains(transcript, "Cannot verify the owner and project") || strings.Contains(transcript, prompt) {
			t.Fatalf("D121: exit %d: %q", code, transcript)
		}
		checkReceipt(t, 0)
	})
	// Wait for the actual preview, warning, and prompt before typing the full ID.
	// A second invocation must report the existing decision without asking again.
	t.Run("full ID after preview and warning, then repeat", func(t *testing.T) {
		code, transcript := runIntentClosePTYWith(t, args, ptyRunOptions{
			terminal:      "same terminal",
			waitForPrompt: []string{rec.Name, "redis_create", warning, prompt},
			afterPrompt:   rec.ID + "\n",
		})
		if code != 0 || !strings.Contains(transcript, rec.Name) || !strings.Contains(transcript, warning) || !strings.Contains(transcript, prompt) || !strings.Contains(transcript, "Local review closed. The cloud outcome is unknown.") {
			t.Fatalf("D121: close exit=%d: %q", code, transcript)
		}
		checkReceipt(t, 1)
		code, transcript = runIntentClosePTY(t, args, "", "same terminal")
		if code != 0 || strings.Contains(transcript, prompt) || !strings.Contains(transcript, "This version was already closed locally. The cloud outcome is unknown.") {
			t.Fatalf("D121: repeat exit=%d: %q", code, transcript)
		}
		checkReceipt(t, 1)
	})
}

func TestIntentCloseEmbeddedCreates(t *testing.T) {
	setupCLI(t)
	clearCIEnv(t)
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.EN)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret}); err != nil {
		t.Fatal(err)
	}
	proof, err := json.Marshal(map[string]string{"project_id": pvProject})
	if err != nil {
		t.Fatal(err)
	}
	var checked, optional int
	for _, tool := range tools.New(nil).Tools() {
		op := tool.Decl.Op
		if !tool.Decl.Embedded || op.MutationKind != "create" {
			continue
		}
		checked++
		nameRequired := slices.Contains(requiredArgs(tool), "name")
		if !nameRequired {
			optional++
		}
		for _, tc := range []struct {
			name  string
			ended bool
		}{
			{"review-sample", true}, {"review-sample", false},
			{"", true}, {"", false},
		} {
			// A crashed sender left a durable send mark but no live owner lock.
			rec, err := intent.Open(intent.Dir(root), intent.Intent{
				Tool: tool.Name, Operation: tool.Name, Module: op.Module, Version: op.Version,
				External: true, ExternalCanon: proof, ProjectID: pvProject, TokenSource: "profile",
				Name: tc.name, StartedAt: time.Now(), Surface: "cli", PID: 99999999,
				Counts: true, Sent: true, Ended: tc.ended, Key: state.NewMaker("", fakeKeyID),
				KeyFingerprint: intent.KeyFingerprint(fakeKeyID), KeyAuthDigest: intent.KeyAuthDigest(fakeKeyID, fakeSecret),
			})
			if err != nil {
				t.Fatal(err)
			}
			code, text := runIntentClosePTY(t, []string{"intent", "close", rec.ID}, rec.ID, "same terminal")
			wantClosed := tc.name != "" || !nameRequired
			if wantClosed {
				detail := fmt.Sprintf("Tool %q, name %q, target %q,", tool.Name, tc.name, rec.Target)
				if code != 0 || !strings.Contains(text, detail) ||
					!strings.Contains(text, "Local review closed. The cloud outcome is unknown.") {
					t.Fatalf("%s name=%q ended=%t: exit %d: %s", tool.Name, tc.name, tc.ended, code, text)
				}
			} else if code != 1 || !strings.Contains(text, "Cannot verify the project and target") ||
				strings.Contains(text, "Enter the full receipt ID:") {
				t.Fatalf("%s ended=%t: missing required name: exit %d: %s", tool.Name, tc.ended, code, text)
			}
			snap, err := intent.PreviewManual(root, rec.ID, "default")
			if err != nil {
				t.Fatal(err)
			}
			marked, err := snap.Marked()
			snap.Close()
			if err != nil || marked != wantClosed {
				t.Fatalf("%s name=%q ended=%t: marked=%t, want %t: %v", tool.Name, tc.name, tc.ended, marked, wantClosed, err)
			}
			if snap.Record.Name != tc.name || snap.Record.Ended != tc.ended || !snap.Record.Sent {
				t.Fatalf("%s name=%q ended=%t: receipt changed", tool.Name, tc.name, tc.ended)
			}
		}
	}
	if checked != 2 || optional != 1 {
		t.Fatalf("checked %d embedded creates (%d with optional name), want 2 (1 with optional name)", checked, optional)
	}
}

func TestIntentCloseUnixSIGINT(t *testing.T) {
	if os.Getenv("EVO_TEST_INTENT_CLOSE_CHILD") == "1" {
		i18n.SetLang(i18n.EN)
		// Terminal echo is not evidence that Go delivered SIGINT. If the ID
		// wins the read, hold the final recheck until the actual signal arrives.
		applyManualDecision = func(s *intent.ManualSnapshot, ctx context.Context, load func() (*intent.ManualSnapshot, error)) error {
			checks := 0
			return s.Apply(ctx, func() (*intent.ManualSnapshot, error) {
				fresh, err := load()
				checks++
				if checks == 2 && err == nil {
					<-ctx.Done()
				}
				return fresh, err
			})
		}
		os.Exit(run([]string{"intent", "close", os.Getenv("EVO_TEST_INTENT_CLOSE_ID")}))
	}

	const prompt = "Enter the full receipt ID:"
	for _, tc := range []struct {
		name      string
		ctrlC     bool
		sendAfter bool
	}{
		{"single SIGINT without extra input", false, false},
		{"single Ctrl-C without extra input", true, false},
		{"SIGINT then receipt ID does not publish", false, true},
		{"Ctrl-C then receipt ID does not publish", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			cfgDir := t.TempDir()
			t.Setenv(config.EnvConfigDir, cfgDir)
			clearCIEnv(t)
			if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret, Login: &config.LoginKey{ServiceAccountID: "receipt-account"}}); err != nil {
				t.Fatal(err)
			}
			key := &state.Maker{ServiceAccountID: "receipt-account", KeyID: config.MaskKeyID(fakeKeyID)}
			rec, err := intent.Open(intent.Dir(root), intent.Intent{
				Tool: "redis_create", Name: "sigint-target", StartedAt: time.Now(),
				Surface: "cli", Counts: true, Ended: true, Sent: true, Key: key, ProjectID: pvProject,
			})
			if err != nil {
				t.Fatal(err)
			}
			path := filepath.Join(rec.Dir, rec.ID+".json")
			original, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}

			master, slave := openIntentPTY(t)
			cmd := exec.Command(os.Args[0], "-test.run=^TestIntentCloseUnixSIGINT$")
			cmd.Dir = root
			cmd.Stdin = slave
			cmd.Stdout = slave
			cmd.Stderr = slave
			cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true, Setctty: true, Ctty: 0}
			env := make([]string, 0, len(os.Environ())+6)
			for _, kv := range os.Environ() {
				k, _, _ := strings.Cut(kv, "=")
				switch k {
				case "CI", "GITHUB_ACTIONS", "GITLAB_CI", "JENKINS_URL", "TF_BUILD", "BUILDKITE", "CIRCLECI", "TEAMCITY_VERSION", config.EnvConfigDir, "EVO_LANG":
					continue
				}
				env = append(env, kv)
			}
			env = append(env,
				"EVO_TEST_INTENT_CLOSE_CHILD=1",
				"EVO_TEST_INTENT_CLOSE_ID="+rec.ID,
				config.EnvConfigDir+"="+cfgDir,
				"EVO_LANG=en",
			)
			cmd.Env = env
			if err := cmd.Start(); err != nil {
				t.Fatal(err)
			}
			_ = slave.Close()

			var mu sync.Mutex
			var buf bytes.Buffer
			promptReady := make(chan struct{})

			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				chunk := make([]byte, 4096)
				promptClosed := false
				for {
					n, rerr := master.Read(chunk)
					if n > 0 {
						mu.Lock()
						buf.Write(chunk[:n])
						s := buf.String()
						mu.Unlock()
						if !promptClosed && strings.Contains(s, prompt) {
							promptClosed = true
							close(promptReady)
						}

					}
					if rerr != nil {
						return
					}
				}
			}()

			select {
			case <-promptReady:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				mu.Lock()
				out := buf.String()
				mu.Unlock()
				t.Fatalf("D121: timed out waiting for prompt; output=%q", out)
			}

			if tc.ctrlC {
				if _, err := master.Write([]byte{0x03}); err != nil {
					t.Fatal(err)
				}
				if tc.sendAfter {
					_, _ = io.WriteString(master, rec.ID+"\n")
				}
			} else {
				if err := cmd.Process.Signal(os.Interrupt); err != nil {
					t.Fatal(err)
				}
				if tc.sendAfter {
					_, _ = io.WriteString(master, rec.ID+"\n")
				}
			}

			waitCh := make(chan error, 1)
			go func() { waitCh <- cmd.Wait() }()
			var waitErr error
			select {
			case waitErr = <-waitCh:
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-waitCh
				mu.Lock()
				out := buf.String()
				mu.Unlock()
				t.Fatalf("D121: single SIGINT did not cancel prompt; output=%q", out)
			}
			_ = master.Close()
			<-readDone

			var exitErr *exec.ExitError
			if !errors.As(waitErr, &exitErr) {
				t.Fatalf("D121: expected exit %d, got err=%v", clerrors.ExitInterrupted, waitErr)
			}
			if got := exitErr.ExitCode(); got != clerrors.ExitInterrupted {
				mu.Lock()
				out := buf.String()
				mu.Unlock()
				t.Fatalf("D121: exit code = %d, want %d (output=%q)", got, clerrors.ExitInterrupted, out)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, original) {
				t.Fatalf("D121: receipt modified after SIGINT: %v", err)
			}
			if files, err := filepath.Glob(filepath.Join(cfgDir, "intent-decisions", "*", "decision-*", "decision.json")); err != nil || len(files) != 0 {
				t.Fatalf("D121: decision published after SIGINT: %v (err=%v)", files, err)
			}
		})
	}
}

func TestIntentCloseUnixSkipsLegacyMigration(t *testing.T) {
	setupCLI(t)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	clearCIEnv(t)
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.EN)

	home := t.TempDir()
	t.Setenv(config.EnvConfigDir, "")
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "xdg"))

	base, err := os.UserConfigDir()
	if err != nil {
		t.Fatal(err)
	}
	legacy := filepath.Join(base, config.LegacyAppName)
	if err := os.MkdirAll(legacy, 0o700); err != nil {
		t.Fatal(err)
	}
	cfgBytes := []byte("profiles:\n  default:\n    project_id: " + pvProject + "\n")
	credBytes := []byte("profiles:\n  default:\n    key_id: " + fakeKeyID + "\n    secret: " + fakeSecret + "\n")
	legacyCfg := filepath.Join(legacy, "config.yaml")
	if err := os.WriteFile(legacyCfg, cfgBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(legacy, "credentials.yaml"), credBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	modern := filepath.Join(base, config.AppName)

	rec, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "redis_create", Name: "unix-legacy-migration-target", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true, ProjectID: pvProject,
	})
	if err != nil {
		t.Fatal(err)
	}

	assertLegacyUntouched := func(t *testing.T) {
		t.Helper()
		if _, err := os.Stat(modern); !os.IsNotExist(err) {
			t.Fatalf("D121: legacy config migrated to %s unexpectedly: %v", modern, err)
		}
		entries, err := os.ReadDir(base)
		if err != nil || len(entries) != 1 || entries[0].Name() != config.LegacyAppName {
			t.Fatalf("D121: unexpected config base entries in %s: %v (err=%v)", base, entries, err)
		}
		got, err := os.ReadFile(legacyCfg)
		if err != nil || !bytes.Equal(got, cfgBytes) {
			t.Fatalf("D121: legacy config.yaml changed: %v", err)
		}
	}

	for _, tc := range []struct {
		name string
		args []string
		env  map[string]string
		pty  bool
	}{
		{"dry-run trailing", []string{"intent", "close", rec.ID, "--dry-run"}, nil, false},
		{"dry-run leading", []string{"--dry-run", "intent", "close", rec.ID}, nil, false},
		{"non-tty", []string{"intent", "close", rec.ID}, nil, false},
		{"non-interactive", []string{"intent", "close", rec.ID, "--non-interactive"}, nil, false},
		{"yes", []string{"intent", "close", rec.ID, "--yes"}, nil, false},
		{"json", []string{"intent", "close", rec.ID, "--json"}, nil, false},
		{"ci-env", []string{"intent", "close", rec.ID}, map[string]string{"CI": "1"}, false},
		{"pty dry-run", []string{"intent", "close", rec.ID, "--dry-run"}, nil, true},
		{"pty cancel before consent", []string{"intent", "close", rec.ID}, nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			var code int
			if tc.pty {
				code, _ = runIntentClosePTY(t, tc.args, "", "same terminal")
			} else {
				code, _, _ = runCLI(t, "", tc.args...)
			}
			if code == 0 {
				t.Fatalf("D121: %s unexpectedly succeeded with exit 0", tc.name)
			}
			assertLegacyUntouched(t)
		})
	}

	// Normal migration for other commands still works as expected.
	code, _, stderr := runCLI(t, "", "configure", "list")
	if code != 0 {
		t.Fatalf("D121: configure list failed: code=%d stderr=%q", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(modern, "config.yaml")); err != nil {
		t.Fatalf("D121: normal command did not migrate legacy config.yaml to %s: %v", modern, err)
	}
}

func TestIntentCloseUnixMissingReceiptLocalized(t *testing.T) {
	setupCLI(t)
	clearCIEnv(t)
	if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret, Login: &config.LoginKey{ServiceAccountID: "receipt-account"}}); err != nil {
		t.Fatal(err)
	}
	const missingID = "0123456789abcdef"
	for _, tc := range []struct {
		lang      string
		want      string
		forbidden []string
	}{
		{i18n.RU, "не найдена", []string{"open ", "no such file", "file does not exist", "was not found"}},
		{i18n.EN, "was not found", []string{"open ", "no such file", "file does not exist"}},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			t.Setenv("EVO_LANG", tc.lang)
			orig := i18n.Lang()
			i18n.SetLang(tc.lang)
			defer i18n.SetLang(orig)

			code, transcript := runIntentClosePTY(t, []string{"intent", "close", missingID}, "", "same terminal")
			if code != clerrors.ExitGeneral {
				t.Fatalf("D121: %s missing receipt exit = %d, want %d (transcript=%q)", tc.lang, code, clerrors.ExitGeneral, transcript)
			}
			if !strings.Contains(transcript, tc.want) || !strings.Contains(transcript, missingID) {
				t.Fatalf("D121: %s transcript = %q, want %q and %q", tc.lang, transcript, tc.want, missingID)
			}
			for _, bad := range tc.forbidden {
				if strings.Contains(strings.ToLower(transcript), bad) {
					t.Fatalf("D121: %s transcript %q leaked raw OS/other-language phrase %q", tc.lang, transcript, bad)
				}
			}
		})
	}
}

type failingManualPromptWriter struct {
	failAt int
	writes int
	onCall func(call int)
}

func (w *failingManualPromptWriter) Write(p []byte) (int, error) {
	w.writes++
	if w.onCall != nil {
		w.onCall(w.writes)
	}
	if w.writes == w.failAt {
		return 0, errors.New("simulated terminal write failure")
	}
	return len(p), nil
}

func TestIntentCloseUnixPromptWriteError(t *testing.T) {
	setupCLI(t)
	root, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.EN)
	clearCIEnv(t)
	if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret, Login: &config.LoginKey{ServiceAccountID: "receipt-account"}}); err != nil {
		t.Fatal(err)
	}
	key := &state.Maker{ServiceAccountID: "receipt-account", KeyID: config.MaskKeyID(fakeKeyID)}
	rec, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "redis_create", Name: "write-fail-target", StartedAt: time.Now(),
		Surface: "cli", Counts: true, Ended: true, Sent: true, Key: key, ProjectID: pvProject,
	})
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(rec.Dir, rec.ID+".json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name        string
		failAt      int
		prebuffered bool
	}{
		{"preview write fails", 1, false},
		{"preview write fails with prebuffered valid ID", 1, true},
		{"warning write fails", 2, false},
		{"prompt write fails with valid ID ready on stdin", 3, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			master, slave := openIntentPTY(t)
			if tc.prebuffered {
				if _, err := io.WriteString(master, rec.ID+"\n"); err != nil {
					t.Fatal(err)
				}
			}

			done := make(chan error, 1)
			go func() {
				chunk := make([]byte, 4096)
				for {
					_, rerr := master.Read(chunk)
					if rerr != nil {
						if errors.Is(rerr, io.EOF) || errors.Is(rerr, unix.EIO) {
							done <- nil
							return
						}
						done <- rerr
						return
					}
				}
			}()

			fw := &failingManualPromptWriter{
				failAt: tc.failAt,
				onCall: func(call int) {
					// Put the valid full receipt ID onto stdin at the prompt write
					// (after prepareManualTerminalInput has passed), so ignoring any
					// write error in preview, warning, or prompt would read the valid
					// ID and publish decision.json.
					if call == 3 {
						_, _ = io.WriteString(master, rec.ID+"\n")
					}
				},
			}
			oldWriter := manualPromptWriter
			manualPromptWriter = func() io.Writer { return fw }
			t.Cleanup(func() { manualPromptWriter = oldWriter })

			code := func() int {
				oldIn, oldOut, oldErr := os.Stdin, os.Stdout, os.Stderr
				defer func() { os.Stdin, os.Stdout, os.Stderr = oldIn, oldOut, oldErr }()
				os.Stdin, os.Stdout, os.Stderr = slave, slave, slave
				return run([]string{"intent", "close", rec.ID})
			}()

			drainIntentPTY(slave)
			if err := slave.Close(); err != nil {
				t.Fatal(err)
			}
			if rerr := <-done; rerr != nil {
				t.Fatal(rerr)
			}

			if code != clerrors.ExitConfirmationRequired {
				t.Fatalf("D121: exit = %d, want %d", code, clerrors.ExitConfirmationRequired)
			}
			if fw.writes != tc.failAt {
				t.Fatalf("D121: writer calls = %d, want %d (must abort immediately on write error)", fw.writes, tc.failAt)
			}
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(after, original) {
				t.Fatalf("D121: original receipt changed after write failure: %v", err)
			}
			if files, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json")); err != nil || len(files) != 0 {
				t.Fatalf("D121: decision.json published after write failure: %v (err=%v)", files, err)
			}
			s, err := intent.PreviewManual(root, rec.ID, "default")
			if err != nil {
				t.Fatal(err)
			}
			defer s.Close()
			if marked, err := s.Marked(); err != nil || marked {
				t.Fatalf("D121: receipt unexpectedly marked closed after write failure: marked=%v err=%v", marked, err)
			}
		})
	}
}

func TestIntentCloseUnix_VPCCreateEnvKeyEndToEnd(t *testing.T) {
	w, _ := withJSONWorld(t)
	clearCIEnv(t)
	t.Setenv("EVO_NO_UPDATE_CHECK", "1")
	defer i18n.SetLang(i18n.Lang())
	i18n.SetLang(i18n.EN)

	const (
		envKeyID        = "qakey1111abcd"
		envSecret       = "qa-secret-1111"
		sameMaskKeyID   = "qakey2222abcd" // different key ID with the exact same display mask qake****abcd
		otherKeyID      = "other9999zzzz"
		otherSecret     = "other-secret-9999"
		vpcName         = "qa-net"
		prompt          = "Enter the full receipt ID:"
		warning         = "This closes local review only. The cloud outcome is unknown."
		ownerVerifyFail = "Cannot verify the owner and project"
	)
	if config.MaskKeyID(envKeyID) != config.MaskKeyID(sameMaskKeyID) {
		t.Fatalf("expected colliding display masks for test keys, got %q vs %q", config.MaskKeyID(envKeyID), config.MaskKeyID(sameMaskKeyID))
	}

	// Profile has project only (no evo login ServiceAccountID); credentials come from CLOUDRU_KEY_ID/CLOUDRU_SECRET.
	if err := config.SaveProfile("default", config.Profile{ProjectID: pvProject}, config.Credentials{}); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLOUDRU_KEY_ID", envKeyID)
	t.Setenv("CLOUDRU_SECRET", envSecret)

	// Interrupt real `evo vpc create qa-net --yes` with SIGINT right after POST /v1/vpcs is sent with no answer.
	prevExtra := w.rt.extra
	postSeen := false
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Host == "vpc.api.cloud.ru" && r.URL.Path == "/v1/vpcs" {
			postSeen = true
			proc, err := os.FindProcess(os.Getpid())
			if err != nil {
				return nil, err
			}
			_ = proc.Signal(os.Interrupt)
			<-r.Context().Done()
			return nil, r.Context().Err()
		}
		return prevExtra(r)
	}
	code, _, stderr := runCLI(t, "", "vpc", "create", vpcName, "--yes")
	w.rt.extra = prevExtra
	if !postSeen {
		t.Fatalf("expected POST /v1/vpcs before interruption (code=%d stderr=%q)", code, stderr)
	}
	if code != clerrors.ExitInterrupted {
		t.Fatalf("evo vpc create interrupted exit = %d, want %d (stderr=%q)", code, clerrors.ExitInterrupted, stderr)
	}

	pending := intent.Pending(intent.Dir(w.dir))
	if len(pending) != 1 {
		t.Fatalf("expected 1 recorded receipt, got %+v", pending)
	}
	rec := pending[0]
	if rec.Tool != "vpc_create" || rec.Name != vpcName || !rec.Sent || !rec.Ended {
		t.Fatalf("unexpected recorded receipt: %+v", rec)
	}
	if rec.Key == nil || rec.Key.ServiceAccountID != "" || rec.Key.KeyID != config.MaskKeyID(envKeyID) {
		t.Fatalf("expected static env key maker without ServiceAccountID, got %+v", rec.Key)
	}
	if rec.KeyFingerprint != intent.KeyFingerprint(envKeyID) {
		t.Fatalf("KeyFingerprint = %q, want %q", rec.KeyFingerprint, intent.KeyFingerprint(envKeyID))
	}
	if rec.KeyAuthDigest != intent.KeyAuthDigest(envKeyID, envSecret) {
		t.Fatalf("KeyAuthDigest = %q, want %q", rec.KeyAuthDigest, intent.KeyAuthDigest(envKeyID, envSecret))
	}

	path := filepath.Join(rec.Dir, rec.ID+".json")
	original, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	assertNoRawCredentials := func(t *testing.T, label, text string) {
		t.Helper()
		for _, raw := range []string{envKeyID, envSecret, sameMaskKeyID, otherKeyID, otherSecret} {
			if strings.Contains(text, raw) {
				t.Fatalf("%s leaked raw credential %q", label, raw)
			}
		}
	}
	assertNoRawCredentials(t, "receipt file", string(original))
	checkDecisions := func(t *testing.T, want int) {
		t.Helper()
		after, err := os.ReadFile(path)
		if err != nil || !bytes.Equal(after, original) {
			t.Fatalf("receipt file changed: %v", err)
		}
		files, err := filepath.Glob(filepath.Join(config.Dir(), "intent-decisions", "*", "decision-*", "decision.json"))
		if err != nil || len(files) != want {
			t.Fatalf("decision files = %v, want %d (err=%v)", files, want, err)
		}
		for _, f := range files {
			rawDecision, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			assertNoRawCredentials(t, "decision.json", string(rawDecision))
			rawAnchor, err := os.ReadFile(filepath.Join(filepath.Dir(f), "receipt"))
			if err != nil {
				t.Fatal(err)
			}
			assertNoRawCredentials(t, "decision receipt anchor", string(rawAnchor))
		}
	}

	// Negative checks before closing: another key (including colliding mask), same key ID with a
	// different secret, half key, or another project must be refused before preview with 0 changes.
	for _, tc := range []struct {
		name      string
		keyID     string
		secret    string
		extraArgs []string
	}{
		{"same key ID with different secret", envKeyID, otherSecret, nil},
		{"different key", otherKeyID, otherSecret, nil},
		{"different key with same display mask", sameMaskKeyID, otherSecret, nil},
		{"half env key without secret", envKeyID, "", nil},
		{"half env key without key ID", "", envSecret, nil},
		{"different project", envKeyID, envSecret, []string{"--project-id", parityVM}},
	} {
		t.Run("refuse "+tc.name, func(t *testing.T) {
			t.Setenv("CLOUDRU_KEY_ID", tc.keyID)
			t.Setenv("CLOUDRU_SECRET", tc.secret)
			args := append([]string{"intent", "close", rec.ID}, tc.extraArgs...)
			code, transcript := runIntentClosePTY(t, args, rec.ID, "same terminal")
			if code != 1 || !strings.Contains(transcript, ownerVerifyFail) || strings.Contains(transcript, prompt) {
				t.Fatalf("%s: exit=%d transcript=%q", tc.name, code, transcript)
			}
			assertNoRawCredentials(t, "refusal transcript ("+tc.name+")", transcript)
			checkDecisions(t, 0)
		})
	}
	// After the wrong-secret close refusal, evo doctor with the original credentials still keeps the receipt open.
	code, out, stderr := runCLI(t, "", "doctor", "--json")
	if code != 0 || !strings.Contains(out, vpcName) || strings.Contains(out, "closed manually:") {
		t.Fatalf("doctor before close must show pending receipt: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// Positive path: same profile and CLOUDRU_KEY_ID/CLOUDRU_SECRET closes the receipt in a real Unix PTY.
	args := []string{"intent", "close", rec.ID}
	code, transcript := runIntentClosePTYWith(t, args, ptyRunOptions{
		terminal:      "same terminal",
		waitForPrompt: []string{"vpc_create", vpcName, config.MaskKeyID(envKeyID), warning, prompt},
		afterPrompt:   rec.ID + "\n",
	})
	if code != 0 || !strings.Contains(transcript, "Local review closed. The cloud outcome is unknown.") {
		t.Fatalf("close exit=%d transcript=%q", code, transcript)
	}
	if strings.Contains(transcript, `owner ""`) {
		t.Fatalf("preview printed empty owner placeholder: %q", transcript)
	}
	assertNoRawCredentials(t, "close transcript", transcript)
	checkDecisions(t, 1)

	// Repeat close must report that this version is already closed locally without prompting again.
	code, transcript = runIntentClosePTY(t, args, "", "same terminal")
	if code != 0 || strings.Contains(transcript, prompt) || !strings.Contains(transcript, "This version was already closed locally. The cloud outcome is unknown.") {
		t.Fatalf("repeat close exit=%d transcript=%q", code, transcript)
	}
	checkDecisions(t, 1)

	// evo doctor with the same key and secret hides the closed receipt and prints only the manual summary counter.
	code, out, stderr = runCLI(t, "", "doctor", "--json")
	if code != 0 || strings.Contains(out+stderr, vpcName) || !strings.Contains(out, "closed manually: 1 (cloud outcome unknown)") {
		t.Fatalf("doctor with same key: code=%d out=%q stderr=%q", code, out, stderr)
	}

	// evo doctor with the same key ID and a different secret must NOT hide the receipt behind the original decision.
	t.Run("doctor with wrong secret keeps receipt visible", func(t *testing.T) {
		t.Setenv("CLOUDRU_KEY_ID", envKeyID)
		t.Setenv("CLOUDRU_SECRET", otherSecret)
		code, out, stderr := runCLI(t, "", "doctor", "--json")
		if code != 0 || !strings.Contains(out, vpcName) || strings.Contains(out, "closed manually:") {
			t.Fatalf("doctor with wrong secret must still show pending receipt: code=%d out=%q stderr=%q", code, out, stderr)
		}
	})

	// evo doctor with an incomplete env pair (key ID without secret) must NOT hide the receipt behind the manual decision.
	t.Run("doctor with half key keeps receipt visible", func(t *testing.T) {
		t.Setenv("CLOUDRU_KEY_ID", envKeyID)
		t.Setenv("CLOUDRU_SECRET", "")
		_, out, stderr := runCLI(t, "", "doctor", "--json")
		if !strings.Contains(out, vpcName) || strings.Contains(out, "closed manually:") {
			t.Fatalf("doctor with half key must still show pending receipt: out=%q stderr=%q", out, stderr)
		}
	})

	// evo doctor with a different key sharing the same mask must NOT hide the receipt behind the original key's manual decision.
	t.Setenv("CLOUDRU_KEY_ID", sameMaskKeyID)
	t.Setenv("CLOUDRU_SECRET", otherSecret)
	code, out, stderr = runCLI(t, "", "doctor", "--json")
	if code != 0 || !strings.Contains(out, vpcName) || strings.Contains(out, "closed manually:") {
		t.Fatalf("doctor with different key must still show pending receipt: code=%d out=%q stderr=%q", code, out, stderr)
	}
}
