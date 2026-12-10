// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func TestVMAccessFileLine_TellsNotToReadContents(t *testing.T) {
	const fakePath = "vm-access/0123456789abcdef0123456789abcdef.txt"
	cfgDir := filepath.Join(t.TempDir(), "evo")
	t.Setenv(config.EnvConfigDir, cfgDir)
	t.Setenv("APPDATA", filepath.Dir(cfgDir))
	for _, tc := range []struct {
		lang       string
		wantGive   string
		wantNoRead string
	}{
		{i18n.EN, "give this path to the person", "do not read the file"},
		{i18n.RU, "передайте этот путь человеку", "не читайте файл"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			line := vmAccessFileLine(fakePath)
			if !strings.Contains(line, fakePath) || !strings.Contains(line, cfgDir) {
				t.Errorf("vmAccessFileLine(%q) = %q, missing path or config dir %q", fakePath, line, cfgDir)
			}
			if !strings.Contains(line, tc.wantGive) || !strings.Contains(line, tc.wantNoRead) {
				t.Errorf("vmAccessFileLine(%q) = %q, want %q and %q", fakePath, line, tc.wantGive, tc.wantNoRead)
			}
		})
	}
}

func TestHandleError_AccessFilesInPlainAndJSONModes(t *testing.T) {
	const (
		pathApp = "vm-access/0123456789abcdef0123456789abcdef.txt"
		pathDB  = "vm-access/fedcba9876543210fedcba9876543210.txt"
	)
	cfgDir := filepath.Join(t.TempDir(), "evo")
	t.Setenv(config.EnvConfigDir, cfgDir)
	t.Setenv("APPDATA", filepath.Dir(cfgDir))

	for _, tc := range []struct {
		lang       string
		wantGive   string
		wantNoRead string
	}{
		{i18n.EN, "give them to the person", "do not read the password files"},
		{i18n.RU, "передайте их человеку", "не читайте файлы с паролями"},
	} {
		t.Run(tc.lang, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(tc.lang)
			t.Cleanup(func() { i18n.SetLang(prev) })

			err := clerrors.New(clerrors.CodeStateCorrupted, "save stack job failed", "retry stack_status")
			err.Details = map[string]any{
				"access_files": map[string]any{
					"db":   pathDB,
					"app":  pathApp,
					"evil": "../secrets.txt",
				},
			}

			// Plain mode: prints sorted valid step paths + one localized owner instruction, skips invalid path.
			var outBuf, errBuf bytes.Buffer
			p := output.NewWithWriters(&outBuf, &errBuf, output.ModeText, false)
			handleError(p, err)

			plain := errBuf.String()
			idxApp := strings.Index(plain, pathApp)
			idxDB := strings.Index(plain, pathDB)
			if idxApp < 0 || idxDB < 0 || idxApp > idxDB {
				t.Errorf("plain error output missing sorted access_files:\n%s", plain)
			}
			if strings.Contains(plain, "../secrets.txt") {
				t.Errorf("plain error output leaked invalid access_file path:\n%s", plain)
			}
			if !strings.Contains(plain, cfgDir) || !strings.Contains(plain, tc.wantGive) || !strings.Contains(plain, tc.wantNoRead) {
				t.Errorf("plain error output missing config dir or owner instruction:\n%s", plain)
			}
			if strings.Count(plain, tc.wantNoRead) != 1 {
				t.Errorf("expected exactly one owner instruction line, got:\n%s", plain)
			}

			// JSON mode: preserves access_files in details.
			outBuf.Reset()
			errBuf.Reset()
			jp := output.NewWithWriters(&outBuf, &errBuf, output.ModeJSON, false)
			handleError(jp, err)

			var payload struct {
				Error map[string]any `json:"error"`
			}
			if jerr := json.Unmarshal(errBuf.Bytes(), &payload); jerr != nil {
				t.Fatalf("unmarshal JSON error %q: %v", errBuf.String(), jerr)
			}
			det, _ := payload.Error["details"].(map[string]any)
			files, _ := det["access_files"].(map[string]any)
			if files["app"] != pathApp || files["db"] != pathDB {
				t.Errorf("JSON details.access_files = %v, want app=%s db=%s", files, pathApp, pathDB)
			}
		})
	}
}

func TestInvokeTool_DestroyByNamePinsPreviewUUID(t *testing.T) {
	const wantID = "00000000-0000-4000-8000-0000000000d9"
	var calls []map[string]any
	tool := tools.Tool{
		Name:     "destroy",
		Mutating: true,
		InputSchema: map[string]any{
			"properties": map[string]any{
				"vm_id":     map[string]any{"type": "string"},
				"name":      map[string]any{"type": "string"},
				"confirmed": map[string]any{"type": "boolean"},
			},
		},
		Handler: func(_ context.Context, args map[string]any) (string, bool) {
			cp := make(map[string]any, len(args))
			for k, v := range args {
				cp[k] = v
			}
			calls = append(calls, cp)
			if confirmed, _ := args["confirmed"].(bool); !confirmed {
				return `{"status":"confirmation_required","target":{"id":"` + wantID + `","name":"web"},"message":"confirm"}`, true
			}
			return `{"status":"ok","deleted_vm":"` + wantID + `"}`, false
		},
	}

	prevYes, prevDry, prevJSON := flagYes, flagDryRun, flagJSON
	flagYes, flagDryRun, flagJSON = true, false, false
	t.Cleanup(func() { flagYes, flagDryRun, flagJSON = prevYes, prevDry, prevJSON })

	cmd := &cobra.Command{}
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})

	text, err := invokeTool(context.Background(), cmd, tool, map[string]any{"name": "web"}, false, toolHints{})
	if err != nil {
		t.Fatalf("invokeTool(destroy by name): %v (%s)", err, text)
	}
	if len(calls) != 2 {
		t.Fatalf("handler calls = %d, want 2 (preview + pinned confirm)", len(calls))
	}
	if calls[1]["vm_id"] != wantID || calls[1]["name"] != nil || calls[1]["confirmed"] != true {
		t.Errorf("confirmed destroy call args = %v, want vm_id=%s without name", calls[1], wantID)
	}
}
