// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// diskStateRow is what a disk tool answers for a disk in a specification state
// (compute:DiskState, scripts/api-contract-states.json).
type diskStateRow string

const (
	// Name already taken: USAGE with existing_id before the question; 0 writes.
	diskRowTakenUsage diskStateRow = "refused: name taken"
	// Transient state waited until timeout, then USAGE «until the state settles»; 0 writes.
	diskRowSettles diskStateRow = "refused: waits for state to settle"
	// No delete during an image or backup operation, even with consent.
	diskRowBusy diskStateRow = "refused: disk busy"
	// Attached to a VM (in_use): USAGE naming attached_vms before the question; 0 writes.
	diskRowAttachedUsage diskStateRow = "refused: attached to VM"
	// Already detached (available with no VM): already_detached, 0 writes.
	diskRowAlreadyDetached diskStateRow = "already_detached"
	// Platform is already deleting the disk (D61): status deleting, already_deleting=true; 0 writes.
	diskRowAlreadyDeleting diskStateRow = "under way"
	// Preview and question on confirmed=false; 1 write after confirmed=true.
	diskRowAsks diskStateRow = "asks"
)

// diskStateRows is the table «state → answer» of every disk change tool, one
// row per state of compute:DiskState in scripts/api-contract-states.json.
var diskStateRows = map[string]map[string]diskStateRow{
	"disk_create": {
		"available":      diskRowTakenUsage,
		"in_use":         diskRowTakenUsage,
		"reserved":       diskRowTakenUsage,
		"error":          diskRowTakenUsage,
		"error_creating": diskRowTakenUsage,
		"error_deleting": diskRowTakenUsage,
		"creating":       diskRowTakenUsage,
		"updating":       diskRowTakenUsage,
		"deleting":       diskRowTakenUsage,
		"attaching":      diskRowTakenUsage,
		"detaching":      diskRowTakenUsage,
		"reimaging":      diskRowTakenUsage,
		"backing_up":     diskRowTakenUsage,
		"image_creating": diskRowTakenUsage,
	},
	"disk_attach": {
		"available":      diskRowAsks,
		"in_use":         diskRowAttachedUsage,
		"reserved":       diskRowAsks,
		"error":          diskRowAsks,
		"error_creating": diskRowAsks,
		"error_deleting": diskRowAsks,
		"creating":       diskRowSettles,
		"updating":       diskRowAsks,
		"deleting":       diskRowAsks,
		"attaching":      diskRowSettles,
		"detaching":      diskRowSettles,
		"reimaging":      diskRowSettles,
		"backing_up":     diskRowSettles,
		"image_creating": diskRowSettles,
	},
	"disk_detach": {
		"available":      diskRowAlreadyDetached,
		"in_use":         diskRowAsks,
		"reserved":       diskRowAsks,
		"error":          diskRowAsks,
		"error_creating": diskRowAsks,
		"error_deleting": diskRowAsks,
		"creating":       diskRowSettles,
		"updating":       diskRowAsks,
		"deleting":       diskRowAsks,
		"attaching":      diskRowSettles,
		"detaching":      diskRowSettles,
		"reimaging":      diskRowSettles,
		"backing_up":     diskRowSettles,
		"image_creating": diskRowSettles,
	},
	"disk_resize": {
		"available":      diskRowAsks,
		"in_use":         diskRowAsks,
		"reserved":       diskRowAsks,
		"error":          diskRowAsks,
		"error_creating": diskRowAsks,
		"error_deleting": diskRowAsks,
		"creating":       diskRowSettles,
		"updating":       diskRowAsks,
		"deleting":       diskRowAsks,
		"attaching":      diskRowSettles,
		"detaching":      diskRowSettles,
		"reimaging":      diskRowSettles,
		"backing_up":     diskRowSettles,
		"image_creating": diskRowSettles,
	},
	"disk_delete": {
		"available":      diskRowAsks,
		"in_use":         diskRowAttachedUsage,
		"reserved":       diskRowAsks,
		"error":          diskRowAsks,
		"error_creating": diskRowAsks,
		"error_deleting": diskRowAsks,
		"creating":       diskRowAsks,
		"updating":       diskRowAsks,
		"deleting":       diskRowAlreadyDeleting,
		"attaching":      diskRowAsks,
		"detaching":      diskRowAsks,
		"reimaging":      diskRowBusy,
		"backing_up":     diskRowBusy,
		"image_creating": diskRowBusy,
	},
}

func init() { addStateRows(stateRowsOf, diskStateRows) }

const (
	stateDiskID  = "00000000-0000-4000-8000-0000000000d1"
	stateVMID    = "00000000-0000-4000-8000-0000000000a1"
	stateOtherVM = "00000000-0000-4000-8000-0000000000a2"
)

func TestStates_Disks_EveryStateOfTheSpecHasAWorld(t *testing.T) {
	for toolName, rows := range diskStateRows {
		for state, row := range rows {
			for _, confirmed := range []bool{false, true} {
				rt := diskStateWorld(toolName, state)
				r := stateWorldReg(t, rt)
				tl, ok := r.Lookup(toolName)
				if !ok {
					t.Fatalf("diskStateRows names %s, which is no tool", toolName)
				}
				args := diskStateArgs(toolName, confirmed)
				text, isErr, pan := contractCall(tl, args, 5*time.Second)
				if pan != "" {
					t.Fatalf("%s in %s confirmed=%v panicked: %s", toolName, state, confirmed, pan)
				}
				var m map[string]any
				_ = json.Unmarshal([]byte(text), &m)
				writes := rt.writes()
				wantWrites := 0
				var problem string
				switch row {
				case diskRowTakenUsage:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["existing_id"] != stateDiskID || !strings.Contains(text, state) {
						problem = "not USAGE naming existing_id and state"
					}
				case diskRowSettles:
					if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, state) || !strings.Contains(text, "until the state settles") {
						problem = "not USAGE naming state and settle message"
					}
				case diskRowBusy:
					if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, state) {
						problem = "not USAGE naming the busy state"
					}
				case diskRowAttachedUsage:
					if !isErr || m["reason"] != clerrors.CodeUsage || m["attached_vms"] == nil {
						problem = "not USAGE naming attached_vms"
					}
				case diskRowAlreadyDetached:
					if isErr || m["status"] != "already_detached" {
						problem = "not already_detached"
					}
				case diskRowAlreadyDeleting:
					if isErr || m["status"] != "deleting" || m["already_deleting"] != true || m["resource_status"] != state {
						problem = "not deleting with already_deleting and resource_status"
					}
				case diskRowAsks:
					if confirmed {
						wantWrites = 1
						if isErr {
							problem = "write after consent returned error"
						}
					} else if m["status"] != "confirmation_required" {
						problem = "no question"
					}
				}
				if problem != "" {
					t.Errorf("%s in %s (%s), confirmed=%v: %s: %s", toolName, state, row, confirmed, problem, text)
				}
				if writes != wantWrites {
					t.Errorf("%s in %s (%s), confirmed=%v: %d writes, want %d: %v", toolName, state, row, confirmed, writes, wantWrites, rt.snapshot())
				}
			}
		}
	}
}

func TestDiskResize_BusyCardOverridesAvailableList(t *testing.T) {
	rt := diskStateWorld("disk_resize", "backing_up")
	card := rt.handle
	available := diskStateWorld("disk_resize", "available")
	rt.handle = func(r *http.Request) (int, string) {
		if r.URL.Path == "/api/v1/disks" {
			return available.handle(r)
		}
		return card(r)
	}
	m, text, isErr := callNamed(t, stateWorldReg(t, rt), "disk_resize", diskStateArgs("disk_resize", true))
	if !isErr || m["reason"] != clerrors.CodeUsage || !strings.Contains(text, "backing_up") || rt.writes() != 0 {
		t.Errorf("resize with a busy disk card: %s, calls %v", text, rt.snapshot())
	}
}

func diskStateArgs(toolName string, confirmed bool) map[string]any {
	switch toolName {
	case "disk_create":
		return map[string]any{"name": "data", "size_gb": 20, "disk_type": "SSD", "confirmed": confirmed}
	case "disk_attach":
		return map[string]any{"disk_id": stateDiskID, "vm": stateVMID, "confirmed": confirmed}
	case "disk_detach":
		return map[string]any{"disk_id": stateDiskID, "vm": stateVMID, "confirmed": confirmed}
	case "disk_resize":
		return map[string]any{"disk_id": stateDiskID, "size_gb": 30, "confirmed": confirmed}
	case "disk_delete":
		return map[string]any{"disk_id": stateDiskID, "confirmed": confirmed}
	}
	return map[string]any{"confirmed": confirmed}
}

func diskStateWorld(toolName, state string) *stateWorldRT {
	vmsJSON := `[]`
	if state == "in_use" {
		switch toolName {
		case "disk_attach":
			vmsJSON = `[{"id":"` + stateOtherVM + `","name":"other","primary":false}]`
		case "disk_detach", "disk_delete":
			vmsJSON = `[{"id":"` + stateVMID + `","name":"web","primary":false}]`
		}
	}
	diskJSON := `{"id":"` + stateDiskID + `","name":"data","size":20,"state":"` + state + `","bootable":false,"vms":` + vmsJSON + `}`
	return &stateWorldRT{handle: func(r *http.Request) (int, string) {
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/disks"):
			return 200, `{"items":[` + diskJSON + `],"total":1}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/disks/"+stateDiskID):
			return 200, diskJSON
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/vms"):
			return 200, `{"items":[{"id":"` + stateVMID + `","name":"web","state":"running"}],"total":1}`
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/api/v1/vms/"+stateVMID):
			return 200, `{"id":"` + stateVMID + `","name":"web","state":"running"}`
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/availability-zones"):
			return 200, `{"items":[{"id":"` + contractID + `","name":"ru.AZ-1"}],"total":1}`
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/disk-types"):
			return 200, `{"items":[{"id":"` + contractID + `","name":"SSD"}],"total":1}`
		case r.Method == http.MethodPost || r.Method == http.MethodPut:
			return 200, diskJSON
		case r.Method == http.MethodDelete:
			return 204, ``
		}
		return 200, `{"items":[],"total":0}`
	}}
}

// portStateRow is what open_ports or close_ports answers for a port whose
// existing rule is in a specification state (compute:SecurityGroupRuleState).
type portStateRow string

const (
	// Asks for confirmation; confirmed=true sends 1 write to open/close the port.
	portRowAsksWrites portStateRow = "asks and writes"
	// Asks for confirmation noting nothing to change (already_open / already being deleted);
	// confirmed=true sends 0 writes and succeeds.
	portRowAsksNoop portStateRow = "asks, 0 writes"
)

// portStateRows is the table «state of the rule → answer» of open_ports and
// close_ports, one row per state of compute:SecurityGroupRuleState.
var portStateRows = map[string]map[string]portStateRow{
	"open_ports": {
		"created":        portRowAsksNoop,
		"updating":       portRowAsksNoop,
		"creating":       portRowAsksNoop,
		"deleting":       portRowAsksWrites,
		"error":          portRowAsksWrites,
		"error_creating": portRowAsksWrites,
		"error_deleting": portRowAsksWrites,
	},
	"close_ports": {
		"created":        portRowAsksWrites,
		"updating":       portRowAsksWrites,
		"creating":       portRowAsksWrites,
		"deleting":       portRowAsksNoop,
		"error":          portRowAsksWrites,
		"error_creating": portRowAsksWrites,
		"error_deleting": portRowAsksWrites,
	},
}

func init() { addStateRows(stateRowsOf, portStateRows) }

func TestStates_Ports_EveryStateOfTheSpecHasAWorld(t *testing.T) {
	for toolName, rows := range portStateRows {
		for state, row := range rows {
			for _, confirmed := range []bool{false, true} {
				w := newSGMakeWorld()
				w.stuck = true // a rule being deleted stays in the group
				w.setRule(sgZoneGroup, sgRuleWeb, func(r *provision.SGRule) { r.State = state })
				args := map[string]any{
					"security_group": sgZoneGroup,
					"ports":          []any{443},
					"cidr":           "0.0.0.0/0",
					"confirmed":      confirmed,
				}
				if toolName == "open_ports" {
					args[allowInternetArg] = true
				}
				m, text, isErr := callNamed(t, sgMakeRegistry(t, w), toolName, args)
				writes := w.added() + w.deleted()
				wantWrites := 0
				var problem string
				switch row {
				case portRowAsksWrites:
					if confirmed {
						wantWrites = 1
						if isErr || m["status"] != "ok" {
							problem = "write after consent did not succeed"
						}
					} else if m["status"] != "confirmation_required" {
						problem = "no question"
					}
				case portRowAsksNoop:
					if confirmed {
						wantWrites = 0
						if isErr || m["status"] != "ok" {
							problem = "confirmed no-op did not succeed"
						}
					} else if m["status"] != "confirmation_required" {
						problem = "no question"
					}
				}
				if problem != "" {
					t.Errorf("%s of a rule in %s (%s), confirmed=%v: %s: %s", toolName, state, row, confirmed, problem, text)
				}
				if writes != wantWrites {
					t.Errorf("%s of a rule in %s (%s), confirmed=%v: %d writes, want %d: %s", toolName, state, row, confirmed, writes, wantWrites, text)
				}
			}
		}
	}
}
