// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// R7: POST boot-FIP применён сервером, ответ потерян; CreateVM затем
// отказывает — deploy находит FIP по имени и освобождает его.
type lostBootFIPCloud struct {
	interruptCloud
	fips     []*provision.FloatingIP
	released []string
}

func (c *lostBootFIPCloud) CreateFloatingIP(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fips = append(c.fips, &provision.FloatingIP{ID: "fip-lost", Name: req.Name, Description: req.Description, IPAddress: "203.0.113.7", State: "available"})
	return nil, errors.New("cannot reach Cloud.ru API: connection reset")
}
func (c *lostBootFIPCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return c.fips, nil
}
func (c *lostBootFIPCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}
func (c *lostBootFIPCloud) CreateVM(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
	return nil, &provision.StatusError{Status: 422, Body: "quota"}
}
func (c *lostBootFIPCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	c.released = append(c.released, id)
	return nil
}

func TestQAr3_Deploy_LostBootFIPAnswer(t *testing.T) {
	cloud := &lostBootFIPCloud{}
	dir := t.TempDir()
	var out bytes.Buffer
	e := &Engine{Config: config.Config{ProjectID: "p", ImageID: "img"}, Cloud: cloud,
		Printer: output.NewWithWriter(&out, output.ModePlain, false), StateDir: dir, Timings: fastTimings}
	_, err := e.provisionVM(context.Background(), DeployOptions{Flavor: "flavor", NonInteractive: true, Yes: true}, &state.File{Version: 1},
		state.DefaultPath(dir), &compose.Project{Hash: "h"}, testZoneID)
	if err == nil || !strings.Contains(err.Error(), "422") {
		t.Fatalf("provisionVM = %v", err)
	}
	if len(cloud.released) == 0 {
		t.Fatalf("FIP %q создан (ответ потерян), ВМ нет — FIP не освобождён и не записан; вывод:\n%s", cloud.fips[0].Name, out.String())
	}
}

// Ревью Fable 17.10: Ctrl-C во время POST boot-FIP (ctx отменён), а
// платформа адрес создала — поиск по имени идёт мимо отменённого ctx, FIP
// находится и освобождается, а не остаётся платным без записи.
type cancelledBootFIPCloud struct {
	lostBootFIPCloud
	cancel context.CancelFunc
}

func (c *cancelledBootFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fips = append(c.fips, &provision.FloatingIP{ID: "fip-cancelled", Name: req.Name, Description: req.Description, IPAddress: "203.0.113.8", State: "available"})
	c.cancel()
	return nil, ctx.Err()
}
func (c *cancelledBootFIPCloud) ListFloatingIPs(ctx context.Context, _ string) ([]*provision.FloatingIP, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return c.fips, nil
}

func TestDeploy_BootFIPFoundAfterCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cloud := &cancelledBootFIPCloud{cancel: cancel}
	dir := t.TempDir()
	var out bytes.Buffer
	e := &Engine{Config: config.Config{ProjectID: "p", ImageID: "img"}, Cloud: cloud,
		Printer: output.NewWithWriter(&out, output.ModePlain, false), StateDir: dir, Timings: fastTimings}
	_, _ = e.provisionVM(ctx, DeployOptions{Flavor: "flavor", NonInteractive: true, Yes: true}, &state.File{Version: 1},
		state.DefaultPath(dir), &compose.Project{Hash: "h"}, testZoneID)
	if len(cloud.released) != 1 || cloud.released[0] != "fip-cancelled" {
		t.Fatalf("FIP, созданный до Ctrl-C, не освобождён: %v; вывод:\n%s", cloud.released, out.String())
	}
}

// Ревью Grok на #85: при Ctrl-C сервер может создать FIP чуть позже —
// поиск повторяется и находит его со второго раза; если не нашёл —
// предупреждение с именем адреса.
type lateBootFIPCloud struct {
	cancelledBootFIPCloud
	lists   int
	never   bool
	created bool
}

func (c *lateBootFIPCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.fips = append(c.fips, &provision.FloatingIP{ID: "fip-late", Name: req.Name, Description: req.Description, IPAddress: "203.0.113.9", State: "available"})
	c.created = true
	c.cancel()
	return nil, ctx.Err()
}
func (c *lateBootFIPCloud) ListFloatingIPs(ctx context.Context, _ string) ([]*provision.FloatingIP, error) {
	if !c.created {
		return nil, nil // the look for an address left by an earlier run
	}
	c.lists++
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if c.never || c.lists < 2 {
		return nil, nil
	}
	return c.fips, nil
}

func TestDeploy_BootFIPLateAfterCancel(t *testing.T) {
	for _, never := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		cloud := &lateBootFIPCloud{cancelledBootFIPCloud: cancelledBootFIPCloud{cancel: cancel}, never: never}
		dir := t.TempDir()
		var out bytes.Buffer
		e := &Engine{Config: config.Config{ProjectID: "p", ImageID: "img"}, Cloud: cloud,
			Printer: output.NewWithWriter(&out, output.ModePlain, false), StateDir: dir, Timings: fastTimings}
		sf := &state.File{Version: 1}
		_, err := e.provisionVM(ctx, DeployOptions{Flavor: "flavor", NonInteractive: true, Yes: true}, sf,
			state.DefaultPath(dir), &compose.Project{Hash: "h"}, testZoneID)
		cancel()
		switch {
		case !never && (len(cloud.released) != 1 || cloud.released[0] != "fip-late"):
			t.Errorf("FIP, появившийся со второго поиска, не освобождён: %v (поисков %d)", cloud.released, cloud.lists)
		case never && (cloud.lists != 3 || !hintNames(err, "list_floating_ips") || len(sf.LostFloatingIPs) != 1):
			// Не найден: ответ называет адрес и где его искать, state
			// хранит отметку (D107, заключение 180, У3).
			t.Errorf("не найден: поисков %d, ошибка %v, отметки %+v", cloud.lists, err, sf.LostFloatingIPs)
		}
	}
}

// Релизный QA (C-api 1): FIP, не привязанный при создании, привязывается
// PUT с его собственным именем — пустое имя API отвергает (minLength 1), и
// ВМ осталась бы без внешнего IP при платном адресе.
type attachNameCloud struct {
	*mockCloudAPI
	names []string
}

// GET не отвечает: остаётся FIP из создания, с его именем.
func (c *attachNameCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return nil, errors.New("timeout")
}
func (c *attachNameCloud) AttachFloatingIP(_ context.Context, _, _, ifaceID, name string) (*provision.FloatingIP, error) {
	c.names = append(c.names, name)
	return &provision.FloatingIP{
		ID:        "fip-1",
		IPAddress: "203.0.113.7",
		State:     "in_use",
		Interface: json.RawMessage(`{"id":` + strconv.Quote(ifaceID) + `}`),
	}, nil
}

func TestWaitBootFIP_AttachKeepsName(t *testing.T) {
	cloud := &attachNameCloud{mockCloudAPI: &mockCloudAPI{}}
	e := &Engine{Cloud: cloud, Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModePlain, false), Timings: fastTimings}
	for _, tc := range []struct{ fip, want string }{{"fip-evo-web-abc", "fip-evo-web-abc"}, {"", "fip-vm-1"}} {
		cloud.names = nil
		if _, _, err := e.waitBootFIP(context.Background(), &provision.FloatingIP{ID: "fip-1", Name: tc.fip}, "vm-1", "p"); err != nil {
			t.Fatal(err)
		}
		if len(cloud.names) != 1 || cloud.names[0] != tc.want {
			t.Errorf("FIP %q: attach names %q, want %q", tc.fip, cloud.names, tc.want)
		}
	}
}

// hintNames reports whether the hint of err names s.
func hintNames(err error, s string) bool {
	var ce *clerrors.CLIError
	return errors.As(err, &ce) && strings.Contains(ce.Hint, s)
}
