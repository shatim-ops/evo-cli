// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"errors"
	"io"
	"os"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

func TestConfigureSecretStdinFirstLine(t *testing.T) {
	full := strings.Repeat("x", secretLimit)
	for _, tc := range []struct{ name, secret, tail string }{
		{"LF", full, "\n"},
		{"CRLF", full, "\r\n"},
		{"EOF", full, ""},
		{"second line", fakeSecret, "\n" + strings.Repeat("y", 1<<20)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := setupCLI(t)
			code, _, _ := runCLI(t, tc.secret+tc.tail, "configure", "--key-id", fakeKeyID, "--secret-stdin", "--project-id", manualProject)
			if code != 0 || fc.iamCalls.Load() != 1 {
				t.Fatalf("exit %d, IAM calls %d", code, fc.iamCalls.Load())
			}
			_, creds, ok, err := config.LoadProfile("default")
			if err != nil || !ok || creds.Secret != tc.secret {
				t.Error("profile does not contain the exact first line")
			}
		})
	}
}

func TestConfigureSecretStdinTooLarge(t *testing.T) {
	const marker = "SyntheticConfigureValue42"
	full := marker + strings.Repeat("x", secretLimit-len(marker))
	defer i18n.SetLang(i18n.Lang())
	for _, tc := range []struct{ name, tail, lang, want string }{
		{"LF", "x\n", i18n.RU, "65536 байт"},
		{"CRLF", "x\r\n", i18n.EN, "65536 bytes"},
		{"EOF", "x", i18n.EN, "65536 bytes"},
		{"space", " \n", i18n.RU, "65536 байт"},
		{"bare CR", "\r", i18n.EN, "65536 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fc := setupCLI(t)
			i18n.SetLang(tc.lang)
			args := []string{"configure", "--key-id", fakeKeyID, "--secret-stdin", "--project-id", manualProject, "--verbose"}
			for _, jsonMode := range []bool{false, true} {
				if jsonMode {
					args = append(args, "--json")
				}
				code, out, diag := runCLI(t, full+tc.tail, args...)
				if code != clerrors.ExitAuth || out != "" || strings.Contains(out+diag, marker) {
					t.Errorf("unexpected output or leaked secret, exit %d (JSON %v)", code, jsonMode)
				}
				if jsonMode {
					e, ok := errorEnvelope(diag)
					if !ok || e.Reason != clerrors.CodeConfigInvalid || !strings.Contains(e.Message, "65536 bytes") {
						t.Error("expected CONFIG_INVALID with size limit in JSON")
					}
				} else if !strings.Contains(diag, tc.want) {
					t.Error("missing localized size limit")
				}
			}
			if fc.iamCalls.Load()+fc.orgCalls.Load()+fc.zoneCalls.Load() != 0 {
				t.Error("oversized secret reached the network")
			}
			for _, p := range []string{config.SettingsPath(), config.CredentialsPath(), config.TokenCachePath("default")} {
				if _, err := os.Stat(p); !os.IsNotExist(err) {
					t.Errorf("unexpected file %s", p)
				}
			}
		})
	}
}

func TestConfigureSecretStdinReadError(t *testing.T) {
	setupCLI(t)
	cause := errors.New("SyntheticReadFailure42")
	con := newConsole(iotest.ErrReader(cause), io.Discard, false)
	err := runConfigure(t.Context(), configureOptions{keyID: fakeKeyID, secretStdin: true}, con, output.NewWithWriter(io.Discard, output.ModePlain, false))
	if clerrors.Reason(err) != clerrors.CodeConfigInvalid || errors.Is(err, cause) || strings.Contains(err.Error(), cause.Error()) {
		t.Error("stdin error missing or exposed to --verbose")
	}
}

func TestConfigureSecretStdinOpenPipe(t *testing.T) {
	for _, size := range []int{secretLimit, secretLimit + 1} {
		setupCLI(t)
		r, w := io.Pipe()
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		in := io.MultiReader(strings.NewReader(strings.Repeat("x", size)), r)
		con := newConsole(in, io.Discard, false)
		if size == secretLimit {
			// A full line still needs a terminator. Cancel while it waits.
			go func() {
				_, _ = w.Write([]byte{'\r'})
				cancel()
			}()
		}
		err := runConfigure(ctx, configureOptions{keyID: fakeKeyID, secretStdin: true}, con, output.NewWithWriter(io.Discard, output.ModePlain, false))
		cancel()
		w.Close()
		r.Close()
		if size == secretLimit && !errors.Is(err, context.Canceled) {
			t.Error("did not honor cancellation while waiting for LF")
		}
		if size > secretLimit && clerrors.Reason(err) != clerrors.CodeConfigInvalid {
			t.Error("waited for LF or EOF after an excess byte")
		}
	}
}
