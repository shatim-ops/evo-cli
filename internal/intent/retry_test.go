// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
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
	root := t.TempDir()
	t.Chdir(root)
	t.Setenv(config.EnvConfigDir, t.TempDir())
	cloud := &rebootCloud{}
	eng := &engine.Engine{Config: config.Config{ProjectID: "test-project", ServiceAccountID: "test-account", KeyID: "test-key"}, Cloud: cloud, Auth: cloud, StateDir: root}
	registry := tools.New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	registry.SetStateDir(root)
	// This receipt names a live process that never opened the call.
	_, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "vm_reboot", Target: "vm_id=" + rebootVM, Key: eng.Maker(),
		PID: os.Getppid(), Counts: true, Sent: true, StartedAt: time.Now(),
	})
	if err != nil {
		t.Fatal(err)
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
