// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/tools"
	"github.com/spf13/cobra"
)

func TestUpdateCLIConsent(t *testing.T) {
	stdin, tty := confirm.Stdin, confirm.StdinIsTTY
	yes, dry, js, stamp := flagYes, flagDryRun, flagJSON, flagConfirmPreview
	defer func() {
		confirm.Stdin, confirm.StdinIsTTY = stdin, tty
		flagYes, flagDryRun, flagJSON, flagConfirmPreview = yes, dry, js, stamp
	}()
	for _, human := range []bool{false, true} {
		for _, tc := range []struct {
			name          string
			tty, yes, dry bool
			token, answer string
			code, writes  int
		}{
			{"unattended", false, true, false, "", "", 3, 0},
			{"inspect", false, false, true, "", "", 0, 0},
			{"person", true, false, false, "", "y\n", 0, 1},
			{"yes still asks", true, true, false, "", "n\n", 3, 0},
			{"approved", false, true, false, "signed", "", 0, 1},
		} {
			t.Run(tc.name, func(t *testing.T) {
				flagYes, flagDryRun, flagJSON, flagConfirmPreview = tc.yes, tc.dry, false, tc.token
				confirm.Stdin = strings.NewReader(tc.answer)
				confirm.StdinIsTTY = func() bool { return tc.tty }
				var stream bytes.Buffer
				cmd := &cobra.Command{Use: "update"}
				cmd.SetOut(&stream)
				cmd.SetErr(&stream)
				tl, _ := tools.New(nil).Lookup("disk_resize")
				tl.Decl.BindTransitionPreview = true
				writes := 0
				tl.Handler = func(_ context.Context, a map[string]any) (string, bool) {
					if a["preview_token"] != nil || a["confirm_preview"] != nil {
						t.Fatalf("CLI metadata leaked into arguments: %v", a)
					}
					if a["confirmed"] == true {
						writes++
						return `{"status":"updated"}`, false
					}
					return `{"status":"confirmation_required","diff":["name: old → new"],"confirm_preview":"signed"}`, true
				}
				_, err := invokeTool(t.Context(), cmd, tl, map[string]any{}, human, toolHints{})
				if clierrors.ExitCode(err) != tc.code || writes != tc.writes {
					t.Fatalf("%v: writes %d, output %s", err, writes, stream.String())
				}
				if tc.token == "" && (!strings.Contains(stream.String(), "old → new") || !strings.Contains(stream.String(), "--confirm-preview signed")) {
					t.Fatal(stream.String())
				}
				if tc.tty && !strings.Contains(stream.String(), "[y/N]") {
					t.Fatal(stream.String())
				}
			})
		}
	}
}

func TestInventoryConfirmPreviewCommands(t *testing.T) {
	reg := tools.New(nil)
	for _, item := range inventoryCommands() {
		cmd := item.cmd
		tl, _ := reg.Lookup(item.tool)
		path := cmd.CommandPath()
		want := path == "evo tools call" || path == "evo deploy" || path == "evo deploy apply" || tl.Decl.RequiresConfirmPreview()
		got := cmd.LocalFlags().Lookup("confirm-preview") != nil || cmd.InheritedFlags().Lookup("confirm-preview") != nil
		if got != want {
			t.Errorf("%s flag=%t want %t", path, got, want)
		}
	}
}

func TestUpdateCLIConsentUnsupportedBeforeCloud(t *testing.T) {
	withJSONWorld(t)
	saved := toolEngine
	defer func() { toolEngine = saved }()
	calls := 0
	toolEngine = func(map[string]any) (*engine.Engine, error) { calls++; return nil, fmt.Errorf("unexpected engine") }
	for _, line := range [][]string{
		{"disk", "create", "data", "--size-gb", "20", "--confirm-preview", "invalid"},
		{"vm", "create", "web", "--confirm-preview", "invalid"},
		{"tools", "call", "disk_create", "--confirm-preview", "invalid", "--arg", "name=data", "--arg", "size_gb=20"},
		{"tools", "call", "provision", "--confirm-preview", "invalid"},
		{"tools", "call", "disk_create", "--confirm-preview", "", "--arg", "name=data", "--arg", "size_gb=20"},
	} {
		newProcess()
		code, out, errOut := runCLI(t, "", append([]string{"--json", "--yes"}, line...)...)
		if code != 1 || calls != 0 || !strings.Contains(errOut+out, "USAGE") || strings.Contains(errOut, "preview_token") {
			t.Errorf("%v code %d, engines %d: %s %s", line, code, calls, out, errOut)
		}
		calls = 0
	}
}

type updateDiskCloud struct {
	previewCloud
	size, writes, reads int
	drift               bool
}

func (c *updateDiskCloud) GetDisk(context.Context, string) (map[string]any, error) {
	c.reads++
	size := c.size
	if c.drift && c.reads > 1 {
		size++
	}
	return map[string]any{"id": pvImage, "project_id": pvProject, "size": size}, nil
}
func (c *updateDiskCloud) ListDisks(context.Context, string) ([]map[string]any, error) {
	return []map[string]any{{"id": pvImage}}, nil
}
func (c *updateDiskCloud) ResizeDisk(ctx context.Context, id string, size int, _ string) (map[string]any, error) {
	if err := httpretry.NoteWriteStrict(ctx); err != nil {
		return nil, err
	}
	c.writes++
	return map[string]any{"id": id, "size": size}, nil
}

func TestUpdateCLIConsentThroughGate(t *testing.T) {
	oldIn, oldTTY, oldNow := confirm.Stdin, confirm.StdinIsTTY, clock.Now
	yes, dry, js, stamp := flagYes, flagDryRun, flagJSON, flagConfirmPreview
	defer func() {
		confirm.Stdin, confirm.StdinIsTTY, clock.Now = oldIn, oldTTY, oldNow
		flagYes, flagDryRun, flagJSON, flagConfirmPreview = yes, dry, js, stamp
	}()
	now := time.Now()
	clock.Now = func() time.Time { return now }
	flagYes, flagJSON = true, false
	run := func(root string, c *updateDiskCloud, tty, dry bool, token, answer string) (string, error) {
		reg := tools.New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{Config: config.Config{KeyID: "fixture", Secret: "test-only", ProjectID: pvProject}, Auth: previewToken{}, Cloud: c, StateDir: root}, nil
		})
		reg.SetStateDir(root)
		// Use the real disk planner and gate in a private registry with the future update policy.
		for i, spec := range reg.Tools() {
			if spec.Name == "disk_resize" {
				reg.Tools()[i].Decl.BindTransitionPreview = true
			}
		}
		tl, _ := reg.Lookup("disk_resize")
		flagDryRun, flagConfirmPreview = dry, token
		confirm.StdinIsTTY = func() bool { return tty }
		confirm.Stdin = strings.NewReader(answer)
		var stream bytes.Buffer
		cmd := &cobra.Command{Use: "resize"}
		cmd.SetOut(&stream)
		cmd.SetErr(&stream)
		_, err := invokeTool(t.Context(), cmd, tl, map[string]any{"disk_id": pvImage, "size_gb": 20}, true, toolHints{})
		return stream.String(), err
	}
	root := t.TempDir()
	for _, dry := range []bool{false, true} {
		c := &updateDiskCloud{size: 10}
		out, err := run(root, c, false, dry, "", "")
		if (dry && err != nil) || (!dry && clierrors.ExitCode(err) != 3) || c.writes != 0 || !strings.Contains(out, "--confirm-preview ") {
			t.Fatalf("%v %s", err, out)
		}
		if files, e := os.ReadDir(root); e != nil || len(files) != 0 {
			t.Fatalf("preview files %v %v", files, e)
		}
	}
	t.Run("read-only intents", func(t *testing.T) {
		root := t.TempDir()
		dir := intent.Dir(root)
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Fatal(err)
		}
		readOnlyIntentDir(t, dir)
		for _, dry := range []bool{false, true} {
			c := &updateDiskCloud{size: 10}
			out, err := run(root, c, true, dry, "", "y\n")
			if (dry && err != nil) || (!dry && (err == nil || clierrors.Reason(err) != clierrors.CodeConfigInvalid)) || c.writes != 0 || strings.Contains(out, "[y/N]") {
				t.Fatalf("dry run %v, writes %d: %v %s", dry, c.writes, err, out)
			}
			if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
				t.Fatalf("intent files %v %v", files, err)
			}
		}
	})
	for _, answer := range []string{"y\n", "n\n"} {
		c := &updateDiskCloud{size: 10}
		out, err := run(t.TempDir(), c, true, false, "", answer)
		if strings.Count(out, "[y/N]") != 1 || (answer == "y\n" && (err != nil || c.writes != 1)) || (answer == "n\n" && (clierrors.ExitCode(err) != 3 || c.writes != 0)) {
			t.Errorf("answer %q: writes %d, %v %s", answer, c.writes, err, out)
		}
	}
	for _, kind := range []string{"tampered", "expired", "drifted", "second read", "valid"} {
		for _, tty := range []bool{false, true} {
			c := &updateDiskCloud{size: 10}
			shown, _ := run(root, c, false, true, "", "")
			_, rest, ok := strings.Cut(shown, "--confirm-preview ")
			if !ok {
				t.Fatal(shown)
			}
			token := strings.Fields(rest)[0]
			c.reads = 0
			switch kind {
			case "tampered":
				token = "!" + token[1:]
			case "expired":
				now = now.Add(16 * time.Minute)
			case "drifted":
				c.size++
			case "second read":
				c.drift = true
			}
			out, err := run(t.TempDir(), c, tty, false, token, "y\n")
			if kind == "valid" {
				if err != nil || c.writes != 1 {
					t.Errorf("%v %s", err, out)
				}
				continue
			}
			if clierrors.ExitCode(err) != 3 || c.writes != 0 || strings.Contains(out, "[y/N]") || !strings.Contains(out, "--confirm-preview ") || !strings.Contains(err.Error(), "evo disk resize") {
				t.Errorf("%s tty=%t: writes %d, %v %s", kind, tty, c.writes, err, out)
			}
		}
	}
}
