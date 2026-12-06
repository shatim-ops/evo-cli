// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

const rebootVM = "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa"

type rebootCloud struct {
	provision.CloudAPI
	writes int
}

func (*rebootCloud) SetToken(string) {}

func (*rebootCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return []*provision.VM{{ID: rebootVM}}, nil
}

func (*rebootCloud) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: "test", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

func (*rebootCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: id, State: "running"}, nil
}

func (c *rebootCloud) SetVMPower(context.Context, string, string) error {
	c.writes++
	return errors.New("unexpected second power command")
}

func TestForeignPIDAsksBeforeAnotherReboot(t *testing.T) {
	const childFlag = "EVO_TEST_FOREIGN_REBOOT_PID"
	if os.Getenv(childFlag) == "1" {
		_, _ = io.Copy(io.Discard, os.Stdin)
		return
	}
	startedAt := time.Now().Add(-time.Hour)
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestForeignPIDAsksBeforeAnotherReboot$")
	child.Env = append(os.Environ(), childFlag+"=1")
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		input.Close()
		if err := child.Wait(); err != nil {
			t.Error(err)
		}
	}()
	t.Run("with owner lock", func(t *testing.T) {
		checkRebootConsent(t, child.Process.Pid, startedAt, false)
	})
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		t.Run("legacy receipt", func(t *testing.T) {
			checkRebootConsent(t, child.Process.Pid, startedAt, true)
		})
	}
}

func checkRebootConsent(t *testing.T, pid int, startedAt time.Time, legacy bool) {
	t.Helper()
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv(config.EnvConfigDir, t.TempDir())
	cloud := &rebootCloud{}
	eng := &engine.Engine{Config: config.Config{ProjectID: "test-project", ServiceAccountID: "test-account", KeyID: "test-key"}, Cloud: cloud, Auth: cloud, StateDir: root}
	registry := tools.New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	registry.SetStateDir(root)
	// This receipt names a live process that never opened the call.
	in, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "vm_reboot", Target: "vm_id=" + rebootVM, Key: eng.Maker(),
		PID: pid, Counts: true, Sent: true, StartedAt: startedAt,
	})
	if err != nil {
		t.Fatal(err)
	}
	if legacy {
		in.OwnerLock = false
		data, err := json.Marshal(in)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(in.Dir, in.ID+".json"), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	reboot, ok := registry.Lookup("vm_reboot")
	if !ok {
		t.Fatal("vm_reboot unavailable")
	}
	text, _ := reboot.Handler(t.Context(), map[string]any{"vm_id": rebootVM, "confirmed": true})
	var reply struct {
		Status      string          `json:"status"`
		Interrupted json.RawMessage `json:"interrupted"`
		GoingOn     json.RawMessage `json:"going_on"`
	}
	if err := json.Unmarshal([]byte(text), &reply); err != nil {
		t.Fatal(err)
	}
	if reply.Status != "confirmation_required" || reply.Interrupted == nil || reply.GoingOn != nil || cloud.writes != 0 {
		t.Fatalf("repeat with the original consent sent %d power commands: %s", cloud.writes, text)
	}
}
