// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/vpc"
)

// Snapshot the receipts before looking up the object to be deleted. At the end
// of the call a replacement receipt for the same key belongs to a later create.
type networkDeletion struct {
	intentDir, file string
	observed        bool
	standalone      bool
	gen             uint64
	before          []byte
	made            madeCall
	eng             *engine.Engine
}

// deleteReceiptDir stores signed delete receipts for standalone async deletes
// (such as deleting an existing VPC route that was not created by evo), kept
// separate from MadeDir so create-repeat accounting never confuses them with
// creation receipts.
func deleteReceiptDir(root string) string { return filepath.Join(intent.Dir(root), "deleting") }

func standaloneDeleteKey(mc madeCall) string {
	return projectMadeKey(madeKey(mc.Tool+":delete", nil, mc.ID, mc.Target), mc.ProjectID)
}

func standaloneDeleteLockScope(tool, project, target, id string) string {
	return tool + ":delete\x00" + project + "\x00" + target + "\x00" + id
}

func standaloneDeleteGenDir(intentDir string) string {
	return filepath.Join(intentDir, "deleting-gen")
}

func standaloneDeleteGenFile(intentDir, key string) string {
	base := strings.TrimSuffix(key, ".json")
	return filepath.Join(standaloneDeleteGenDir(intentDir), base+".gen")
}

func readStandaloneDeleteGen(intentDir, key string) (uint64, bool) {
	data, err := config.ReadFileNoFollow(standaloneDeleteGenFile(intentDir, key))
	if errors.Is(err, os.ErrNotExist) {
		return 0, true
	}
	if err != nil {
		return 0, false
	}
	v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return 0, false
	}
	return v, true
}

// bumpStandaloneDeleteGenLocked advances the monotonic per-route delete
// generation while holding intent.LockCreate for the standalone delete scope.
func bumpStandaloneDeleteGenLocked(intentDir, key string) (uint64, bool) {
	cur, ok := readStandaloneDeleteGen(intentDir, key)
	if !ok {
		return 0, false
	}
	dir := standaloneDeleteGenDir(intentDir)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return 0, false
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return 0, false
	}
	next := cur + 1
	if config.WriteFileAtomic(standaloneDeleteGenFile(intentDir, key), []byte(strconv.FormatUint(next, 10)), 0o600) != nil {
		return 0, false
	}
	return next, true
}

// snapshotStandaloneRouteDeleteGen records the route's standalone delete
// generation before the pre-delete GET runs, so concurrent callers with a
// stale GET observation cannot send a second DELETE after another caller
// reserves, completes, or leaves an unknown DELETE outcome.
func (r *Registry) snapshotStandaloneRouteDeleteGen(ctx context.Context, args map[string]any, routeID string) (uint64, bool) {
	root, ok := r.stateDir()
	if !ok || routeID == "" {
		return 0, false
	}
	vpcID := projectscope.Canonical(stringArg(args, "vpc_id"))
	if vpcID == "" {
		return 0, false
	}
	eng, err := r.engineFor(ctx, nil)
	if err != nil || eng == nil || eng.Config.ProjectID == "" || !r.admitRecordProject(eng.Config.ProjectID) {
		return 0, false
	}
	key := standaloneDeleteKey(madeCall{
		Tool:      "vpc_route_create",
		Target:    "vpc_id=" + vpcID,
		ProjectID: eng.Config.ProjectID,
		ID:        routeID,
	})
	return readStandaloneDeleteGen(intent.Dir(root), key)
}

// An unknown return after a counted DELETE proves an attempt on a live ID.
// The signed sender otherwise names the intent that still owns the request.
const deleteReturnedUnknown = "returned_unknown"

func (r *Registry) deletionReceipts(ctx context.Context, create string) []networkDeletion {
	root, ok := r.stateDir()
	if !ok {
		return nil
	}
	dirs := []string{MadeDir(root)}
	if create == "snat_create" {
		dirs = append(dirs, readyGatewayDir(root))
	}
	if create == "vpc_route_create" {
		dirs = append(dirs, deleteReceiptDir(root))
	}
	var receipts []networkDeletion
	var eng *engine.Engine
	for _, dir := range dirs {
		standalone := dir == deleteReceiptDir(root)
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
				continue
			}
			data, err := config.ReadFileNoFollow(filepath.Join(dir, e.Name()))
			var mc madeCall
			if err != nil || json.Unmarshal(data, &mc) != nil || mc.Tool != create || mc.ProjectID == "" || !r.admitRecordProject(mc.ProjectID) {
				continue
			}
			wantKey := networkMadeKey(mc)
			if standalone {
				wantKey = standaloneDeleteKey(mc)
			}
			if e.Name() != wantKey {
				continue
			}
			if eng == nil {
				eng, err = r.engineFor(ctx, nil)
				if err != nil || eng == nil {
					return nil
				}
			}
			if projectscope.Canonical(mc.ProjectID) != projectscope.Canonical(eng.Config.ProjectID) || mc.KeyFingerprint == "" || !mc.sameNetworkMaker(eng) {
				continue
			}
			if standalone {
				if mc.ID == "" || (mc.DeleteOperation == "" && mc.DeleteStartedAt == 0) || !mc.deleting(eng) {
					continue
				}
			} else {
				if mc.OperationID != "" && (len(mc.OperationMAC) == 0 || !hmac.Equal(mc.OperationMAC, mc.operationMAC(eng))) {
					continue
				}
				if mc.ID == "" && mc.OperationID == "" {
					continue
				}
			}
			receipts = append(receipts, networkDeletion{intentDir: intent.Dir(root), file: filepath.Join(dir, e.Name()), observed: dir == readyGatewayDir(root), standalone: standalone, before: data, made: mc, eng: eng})
		}
	}
	return receipts
}

// reserveStandaloneRouteDelete atomically reserves a standalone route deletion
// under a per-(project, vpc, route_id) lock before the DELETE request leaves,
// preventing concurrent callers from issuing duplicate DELETE requests or
// overwriting a newer receipt generation with a late response.
func (r *Registry) reserveStandaloneRouteDelete(
	ctx context.Context,
	args map[string]any,
	routeID string,
	expectedGen uint64,
	hasExpectedGen bool,
	resolvePending func(context.Context, *networkDeletion, string) (string, bool, bool),
) (reserved *networkDeletion, created bool, answer string, isErr, handled bool) {
	if deleteReceiptModeOf(ctx) == deleteReceiptReadOnly {
		return nil, false, "", false, false
	}
	root, ok := r.stateDir()
	if !ok || routeID == "" {
		return nil, false, "", false, false
	}
	vpcID := projectscope.Canonical(stringArg(args, "vpc_id"))
	if vpcID == "" {
		return nil, false, "", false, false
	}
	eng, err := r.engineFor(ctx, nil)
	if err != nil || eng == nil || eng.Config.ProjectID == "" || !r.admitRecordProject(eng.Config.ProjectID) {
		return nil, false, "", false, false
	}
	fp := makerFingerprint(eng)
	if fp == "" || eng.Config.Secret == "" {
		return nil, false, "", false, false
	}

	target := "vpc_id=" + vpcID
	intentDir := intent.Dir(root)
	dir := deleteReceiptDir(root)
	scope := standaloneDeleteLockScope("vpc_route_create", projectscope.Canonical(eng.Config.ProjectID), target, routeID)

	for attempt := 0; attempt < 2; attempt++ {
		existing, freshlyReserved, stale, stop := r.tryReserveStandaloneRouteDelete(ctx, intentDir, dir, scope, eng, fp, target, routeID, expectedGen, hasExpectedGen)
		if stop {
			return nil, false, safeRetryStop(false), true, true
		}
		if freshlyReserved != nil {
			return freshlyReserved, true, "", false, false
		}
		if existing == nil {
			return nil, false, safeRetryStop(false), true, true
		}
		if ans, errOut, done := resolvePending(ctx, existing, ""); done {
			return nil, false, ans, errOut, true
		}
		if stale {
			// Another caller changed this route's delete state after our GET
			// began (e.g., returned 503/unknown or finished DELETE). Do not
			// issue a second DELETE based on a stale GET observation.
			return nil, false, safeRetryStop(false), true, true
		}
		if len(existing.before) == 0 {
			// resolvePending retired a refused or expired standalone receipt
			// that was already present before our GET.
			expectedGen = existing.gen
			continue
		}
		// Existing receipt has no operation and its sender is no longer active;
		// let the caller atomically supersede its snapshot via bindDelete.
		return existing, false, "", false, false
	}
	return nil, false, safeRetryStop(false), true, true
}

func (r *Registry) tryReserveStandaloneRouteDelete(
	ctx context.Context,
	intentDir, dir, scope string,
	eng *engine.Engine,
	fp, target, routeID string,
	expectedGen uint64,
	hasExpectedGen bool,
) (existing, reserved *networkDeletion, stale, stop bool) {
	lock, err := intent.LockCreate(ctx, intentDir, scope)
	if err != nil {
		return nil, nil, false, true
	}
	defer lock.Close()

	now := clock.Now()
	mc := madeCall{
		Tool:            "vpc_route_create",
		Target:          target,
		ProjectID:       eng.Config.ProjectID,
		Key:             eng.Maker(),
		KeyFingerprint:  fp,
		ID:              routeID,
		DeleteStartedAt: now.UnixNano(),
		StartedAt:       now,
	}
	if own, _ := ctx.Value(callRecordsKey{}).(*callRecords); own != nil && own.hasOpen {
		mc.DeleteSender = own.open.ID
	}
	mc.DeleteMAC = mc.deleteMAC(eng)
	if len(mc.DeleteMAC) == 0 {
		return nil, nil, false, true
	}
	key := standaloneDeleteKey(mc)
	file := filepath.Join(dir, key)
	curGen, genOK := readStandaloneDeleteGen(intentDir, key)
	if !genOK {
		return nil, nil, false, true
	}
	stale = hasExpectedGen && curGen != expectedGen

	if data, err := config.ReadFileNoFollow(file); err == nil {
		var prior madeCall
		if json.Unmarshal(data, &prior) != nil ||
			prior.Tool != mc.Tool ||
			prior.ID != routeID ||
			prior.Target != target ||
			projectscope.Canonical(prior.ProjectID) != projectscope.Canonical(eng.Config.ProjectID) ||
			!prior.sameNetworkMaker(eng) ||
			!prior.deleting(eng) {
			return nil, nil, stale, true
		}
		return &networkDeletion{
			intentDir:  intentDir,
			file:       file,
			standalone: true,
			gen:        curGen,
			before:     data,
			made:       prior,
			eng:        eng,
		}, nil, stale, false
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, nil, stale, true
	}

	if stale {
		// Another caller already reserved and completed/retired a delete of
		// this route after our pre-delete GET started.
		return nil, nil, true, true
	}

	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, nil, false, true
	}
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return nil, nil, false, true
	}
	data, err := json.Marshal(mc)
	if err != nil {
		return nil, nil, false, true
	}
	nextGen, ok := bumpStandaloneDeleteGenLocked(intentDir, key)
	if !ok {
		return nil, nil, false, true
	}
	if config.WriteFileAtomic(file, data, 0600) != nil {
		return nil, nil, false, true
	}
	return nil, &networkDeletion{
		intentDir:  intentDir,
		file:       file,
		standalone: true,
		gen:        nextGen,
		before:     data,
		made:       mc,
		eng:        eng,
	}, false, false
}

// The signed delete operation records that this exact object and key were
// visible before the cloud accepted its deletion. A bare 404 during creation
// cannot establish that the object has ever been visible.
func (mc madeCall) deleteMAC(eng *engine.Engine) []byte {
	if (mc.DeleteOperation == "" && mc.DeleteStartedAt == 0) || mc.ID == "" {
		return nil
	}
	mc.OperationID = "delete\x00" + mc.OperationID + "\x00" + mc.DeleteOperation
	if mc.DeleteStartedAt != 0 {
		mc.OperationID += "\x00" + strconv.FormatInt(mc.DeleteStartedAt, 10)
	}
	if mc.DeleteSender != "" {
		mc.OperationID += "\x00sender=" + mc.DeleteSender
	}
	return mc.operationMAC(eng)
}

func (mc madeCall) deleting(eng *engine.Engine) bool {
	return len(mc.DeleteMAC) != 0 && hmac.Equal(mc.DeleteMAC, mc.deleteMAC(eng))
}

// A create can return a resource ID before it completes. Record when the
// operation itself first reported success for that ID, so a later confirmed
// absence can settle it after the service's lists have had time to catch up.
func (mc madeCall) createDoneMAC(eng *engine.Engine) []byte {
	if mc.ID == "" || mc.OperationID == "" || mc.CreateDoneAt == 0 {
		return nil
	}
	mc.OperationID = "completed-create\x00" + mc.OperationID + "\x00" + strconv.FormatInt(mc.CreateDoneAt, 10)
	return mc.operationMAC(eng)
}

func (d networkDeletion) previouslySeen(id string) bool {
	mc := d.made
	if mc.ID != id || id == "" {
		return false
	}
	if mc.DeleteStartedAt != 0 || mc.DeleteOperation != "" {
		// A completed create can predate an outstanding DELETE. Its old
		// observation must not release the active sender's receipt.
		return mc.deleting(d.eng) && (mc.DeleteOperation != "" || d.finishedDeleteSend())
	}
	if d.observed {
		return true
	}
	return len(mc.CreateDoneMAC) > 0 && hmac.Equal(mc.CreateDoneMAC, mc.createDoneMAC(d.eng)) && clock.Since(time.Unix(0, mc.CreateDoneAt)) > madeListGrace
}

// A signed sender ID is published before the write. If the process died,
// require both its durable sent mark and release of its owner lock.
func (d networkDeletion) finishedDeleteSend() bool {
	mc := d.made
	switch mc.DeleteSender {
	case deleteReturnedUnknown:
		return true
	case "":
		return false
	}
	if d.senderOwnsLock() {
		return false
	}
	records, err := intent.ReadRecords(d.intentDir, func(project string) bool {
		// An unbound delete addressed by ID can have no journal project.
		return project == "" || projectscope.Canonical(project) == projectscope.Canonical(mc.ProjectID)
	})
	if err != nil {
		return false
	}
	for _, in := range records {
		if in.ID == mc.DeleteSender {
			return in.Sent && in.Tool == decls[mc.Tool].Created.delete
		}
	}
	return false
}

func (d networkDeletion) senderOwnsLock() bool {
	owner := intent.Intent{Dir: d.intentDir, ID: d.made.DeleteSender, OwnerLock: true}
	return owner.InFlight()
}

func (d *networkDeletion) replace(ctx context.Context, next *madeCall) bool {
	if deleteReceiptModeOf(ctx) == deleteReceiptReadOnly {
		return false
	}
	mc := d.made
	scope := networkLockScope(mc.Tool, projectscope.Canonical(mc.ProjectID), mc.Target)
	if d.standalone {
		scope = standaloneDeleteLockScope(mc.Tool, projectscope.Canonical(mc.ProjectID), mc.Target, mc.ID)
	}
	lock, err := intent.LockCreate(ctx, d.intentDir, scope)
	if err != nil {
		return false
	}
	defer lock.Close()
	return d.replaceLocked(next)
}

// The create reservation already holds the same target lock. Compare the
// snapshot on both paths so a later receipt can never be retired by this poll.
func (d *networkDeletion) replaceLocked(next *madeCall) bool {
	if len(d.before) == 0 {
		return false
	}
	current, err := config.ReadFileNoFollow(d.file)
	if err != nil || !bytes.Equal(current, d.before) {
		return false
	}
	if next == nil {
		var nextGen uint64
		if d.standalone {
			var ok bool
			if nextGen, ok = bumpStandaloneDeleteGenLocked(d.intentDir, filepath.Base(d.file)); !ok {
				return false
			}
		}
		forgetMadeOf(d.intentDir, d.file)
		if _, err := os.Lstat(d.file); !os.IsNotExist(err) {
			return false
		}
		d.before = nil
		d.made = madeCall{}
		if d.standalone {
			d.gen = nextGen
		}
		return true
	}
	data, err := json.Marshal(next)
	if err != nil {
		return false
	}
	var nextGen uint64
	if d.standalone {
		var ok bool
		if nextGen, ok = bumpStandaloneDeleteGenLocked(d.intentDir, filepath.Base(d.file)); !ok {
			return false
		}
	}
	if config.WriteFileAtomic(d.file, data, 0600) != nil {
		return false
	}
	d.before, d.made = data, *next
	if d.standalone {
		d.gen = nextGen
	}
	return true
}

func (mc madeCall) withoutDelete() madeCall {
	mc.DeleteOperation, mc.DeleteStartedAt, mc.DeleteSender, mc.DeleteMAC = "", 0, "", nil
	return mc
}

// Publish the resource seen by the delete before sending it. A concurrent
// create may inspect the resource while the service still handles the DELETE.
func (d *networkDeletion) bindDelete(ctx context.Context, id, op string) bool {
	mc := d.made
	mc.DeleteSender = ""
	if op == "" {
		started := clock.Now().UnixNano()
		if started <= mc.DeleteStartedAt {
			started = mc.DeleteStartedAt + 1
		}
		mc.DeleteStartedAt = started
		if own, _ := ctx.Value(callRecordsKey{}).(*callRecords); own != nil && own.hasOpen {
			mc.DeleteSender = own.open.ID
		}
	}
	mc.ID = id
	mc.OperationMAC = mc.operationMAC(d.eng)
	mc.DeleteOperation = op
	mc.DeleteMAC = mc.deleteMAC(d.eng)
	return len(mc.DeleteMAC) > 0 && d.replace(ctx, &mc)
}

// An intent's owner lock ends with its call or process. Older receipts did
// not record the intent ID, so look for a live delete of the same object.
func (d *networkDeletion) senderActive(ctx context.Context, r *Registry, tool string, args map[string]any) bool {
	mc := d.made
	switch mc.DeleteSender {
	case deleteReturnedUnknown:
		return false
	case "":
		// Check older receipts below.
	default:
		return d.senderOwnsLock()
	}
	inFlight, err := intent.ReadRecords(d.intentDir, func(project string) bool {
		return project == "" || projectscope.Canonical(project) == projectscope.Canonical(mc.ProjectID)
	})
	if err != nil {
		return true
	}
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	_, target := intentResource(tool, args)
	canon := r.canonArgs(tool, args)
	for _, in := range inFlight {
		if in.Tool != tool || in.Target != target || in.StartedAt.After(time.Unix(0, mc.DeleteStartedAt)) || own != nil && in.ID == own.open.ID {
			continue
		}
		if in.Key == nil || in.DifferentMaker(d.eng.Maker(), makerFingerprint(d.eng)) || tool == "vpc_route_delete" && !in.SameCall(canon) {
			continue
		}
		if in.InFlight() {
			return true
		}
	}
	return false
}

type deleteMatchKind uint8

const (
	deleteMatchNone deleteMatchKind = iota
	deleteMatchUnique
	deleteMatchAmbiguous
)

func isPendingDeleteReceipt(d *networkDeletion) bool {
	return d != nil && len(d.before) > 0 && (d.made.DeleteOperation != "" || d.made.DeleteStartedAt != 0)
}

func hasPendingDelete(receipts []networkDeletion) bool {
	for i := range receipts {
		if isPendingDeleteReceipt(&receipts[i]) {
			return true
		}
	}
	return false
}

func pendingDeleteAmbiguousErr() error {
	return pager.Incomplete(i18n.T(
		"cannot verify the pending deletion because multiple live resources share this target",
		"не удалось проверить незавершённое удаление: несколько действующих ресурсов используют эту цель",
	))
}

func containsRowID(rows []map[string]any, id string) bool {
	for _, row := range rows {
		if stringArg(row, "id") == id {
			return true
		}
	}
	return false
}

func hasLiveNamedRowID(rows []map[string]any, name, id string) bool {
	for _, row := range rows {
		if stringArg(row, "name") == name && !statusGone(madeState(row)) && stringArg(row, "id") == id {
			return true
		}
	}
	return false
}

// A completed deletion can release the matching creation. An asynchronous
// acknowledgment binds its operation to the observed ID for a later poll.
func (r *Registry) networkDeletePlan(create string, plan Planner) Planner {
	return func(ctx context.Context, args map[string]any) (*Plan, error) {
		standaloneAsync := create == "vpc_route_create"
		tool := decls[create].Created.delete
		id := stringArg(args, decls[tool].Delete.arg)
		var preGen uint64
		var hasPreGen bool
		if standaloneAsync {
			preGen, hasPreGen = r.snapshotStandaloneRouteDeleteGen(ctx, args, id)
		}
		receipts := r.deletionReceipts(ctx, create)
		p, err := plan(ctx, args)
		if err != nil {
			return p, err
		}
		if len(receipts) == 0 && !standaloneAsync {
			return r.wrapSNATIntentSettlement(create, args, p), nil
		}
		async := receiptOperation(create) != ""
		retireReceipt := func(target *networkDeletion) {
			for i := range receipts {
				if &receipts[i] == target {
					receipts = append(receipts[:i], receipts[i+1:]...)
					return
				}
			}
		}
		match := func(ctx context.Context, gone bool) (*networkDeletion, bool) {
			var found *networkDeletion
			ambiguous := false
			for i := range receipts {
				d := &receipts[i]
				if len(d.before) == 0 || d.made.ID != "" && d.made.ID != id || gone && !d.previouslySeen(id) {
					continue
				}
				switch r.deleteResourceMatches(ctx, d, args, id, gone) {
				case deleteMatchUnique:
					if found != nil {
						if isPendingDeleteReceipt(found) || isPendingDeleteReceipt(d) {
							ambiguous = true
						}
						found = nil
						continue
					}
					if !ambiguous {
						found = d
					}
				case deleteMatchAmbiguous:
					if isPendingDeleteReceipt(d) {
						ambiguous = true
						found = nil
					}
				}
			}
			if ambiguous {
				return nil, true
			}
			return found, false
		}
		resolvePending := func(ctx context.Context, d *networkDeletion, priorAnswer string) (string, bool, bool) {
			previous := d.made
			if previous.DeleteOperation == "" && previous.DeleteStartedAt != 0 {
				if !previous.deleting(d.eng) {
					if priorAnswer != "" {
						return "", false, false
					}
					return safeRetryStop(false), true, true
				}
				if d.senderActive(ctx, r, tool, args) {
					if priorAnswer != "" {
						return deleteProgressWithAnswer(previous, id, "deleting", priorAnswer), false, true
					}
					return deleteProgress(previous, id, "deleting"), false, true
				}
				return "", false, false
			}
			// A repeated delete keeps the original operation available across
			// restarts, including while its first HTTP response is in flight.
			if previous.DeleteOperation != "" {
				if !previous.deleting(d.eng) {
					if priorAnswer != "" {
						return "", false, false
					}
					return safeRetryStop(false), true, true
				}
				state := r.readDeleteOperation(ctx, previous)
				if state != deleteRefused && !(state == deleteMissing && previous.deleteWaitExpired(state)) {
					if priorAnswer != "" {
						return deleteProgressWithAnswer(previous, id, "deleting", priorAnswer), false, true
					}
					return deleteProgress(previous, id, "deleting"), false, true
				}
				if deleteReceiptReadOnlyInPreview(ctx, priorAnswer != "") {
					if d.standalone {
						retireReceipt(d)
					} else {
						d.made = previous.withoutDelete()
					}
					return "", false, false
				}
				if d.standalone {
					if !d.replace(ctx, nil) {
						if priorAnswer == "" {
							return safeRetryStop(false), true, true
						}
						return "", false, false
					}
					if hasPreGen {
						preGen = d.gen
					}
					retireReceipt(d)
				} else {
					previous = previous.withoutDelete()
					if !d.replace(ctx, &previous) && priorAnswer == "" {
						return safeRetryStop(false), true, true
					}
				}
			}
			return "", false, false
		}
		if p.Execute == nil {
			if !p.answerErr {
				switch answerStatus(p.answer) {
				case "already_deleted":
					if d, _ := match(ctx, true); d != nil {
						if d.made.DeleteOperation != "" {
							if !d.made.deleting(d.eng) {
								return p, nil
							}
							switch state := r.readDeleteOperation(ctx, d.made); state {
							case deleteRefused:
								if !deleteReceiptReadOnlyInPreview(ctx, true) {
									if d.standalone {
										if d.replace(ctx, nil) {
											retireReceipt(d)
										}
									} else {
										previous := d.made.withoutDelete()
										d.replace(ctx, &previous)
									}
								}
								return p, nil
							case deletePending, deleteUnreadable:
								return answered(deleteProgress(d.made, "", "deleting"), false), nil
							case deleteMissing:
								if !d.made.deleteWaitExpired(state) {
									return answered(deleteProgress(d.made, "", "deleting"), false), nil
								}
							}
						}
						if !deleteReceiptReadOnlyInPreview(ctx, true) && d.replace(ctx, nil) {
							retireReceipt(d)
						}
					}
				case "deleting":
					if async {
						if d, _ := match(ctx, false); d != nil {
							if ans, isErr, handled := resolvePending(ctx, d, p.answer); handled {
								return answered(ans, isErr), nil
							}
						}
					}
				}
			}
			return p, nil
		}
		if async && hasPendingDelete(receipts) {
			d, ambiguous := match(ctx, false)
			if ambiguous {
				return nil, pendingDeleteAmbiguousErr()
			}
			if d != nil {
				if ans, isErr, handled := resolvePending(ctx, d, ""); handled {
					return answered(ans, isErr), nil
				}
			}
		}
		run := p.Execute
		p.Execute = func(ctx context.Context) (string, bool) {
			d, ambiguous := match(ctx, false)
			if ambiguous {
				return errResult(pendingDeleteAmbiguousErr()), true
			}
			if d != nil && async {
				standalone := d.standalone
				if ans, isErr, handled := resolvePending(ctx, d, ""); handled {
					return ans, isErr
				}
				if standalone {
					d, ambiguous = match(ctx, false)
					if ambiguous {
						return errResult(pendingDeleteAmbiguousErr()), true
					}
				}
			}
			createdStandalone := false
			if d == nil {
				if !standaloneAsync {
					return run(ctx)
				}
				var ans string
				var isErr, handled bool
				d, createdStandalone, ans, isErr, handled = r.reserveStandaloneRouteDelete(ctx, args, id, preGen, hasPreGen, resolvePending)
				if handled {
					return ans, isErr
				}
				if d == nil {
					return run(ctx)
				}
			}
			previous := d.made
			if async && !createdStandalone && !d.bindDelete(ctx, id, "") {
				return safeRetryStop(false), true
			}
			writesBefore, _ := httpretry.Writes(ctx)
			answer, failed := run(ctx)
			// A cancelled wait can still return the operation started by DELETE.
			// Finish the local journal update even when the caller has left.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engine.PreviewLookupTimeout)
			defer cancel()
			st := answerStatus(answer)
			if op := answerOperationID(answer); async && op != "" && (failed || st == "deleting" && !p.deleteDone) {
				if d.bindDelete(ctx, id, op) && r.projectBound {
					r.ops.rememberOwner(groupOf(tool), op, d.made.operationOwner())
				}
				return answer, failed
			}
			if failed {
				if async {
					n, counted := httpretry.Writes(ctx)
					if counted && n > writesBefore && answerOutcomeUnknown(answer) {
						next := d.made
						next.DeleteSender = deleteReturnedUnknown
						next.DeleteMAC = next.deleteMAC(d.eng)
						d.replace(ctx, &next)
					} else if createdStandalone {
						d.replace(ctx, nil)
					} else {
						d.replace(ctx, &previous)
					}
				}
				return answer, true
			}
			if p.deleteDone || st == "deleted" || st == "already_deleted" {
				if d.replace(ctx, nil) {
					retireReceipt(d)
				}
			}
			return answer, failed
		}
		return r.wrapSNATIntentSettlement(create, args, p), nil
	}
}

func (r *Registry) wrapSNATIntentSettlement(create string, args map[string]any, p *Plan) *Plan {
	if create != "snat_create" || p == nil || p.Execute == nil {
		return p
	}
	id := stringArg(args, decls["snat_delete"].Delete.arg)
	if id == "" {
		return p
	}
	orig := p.Execute
	p.Execute = func(ctx context.Context) (string, bool) {
		var eng *engine.Engine
		var listed []map[string]any
		if depth, _ := ctx.Value(journalDepthKey{}).(int); depth <= 1 {
			if e, err := r.authedEngine(ctx, nil); err == nil && e != nil {
				eng = e
				listed, _ = gatewaysForDelete(ctx, eng)
			}
		}
		answer, failed := orig(ctx)
		if !failed && answerStatus(answer) == "deleted" {
			r.settleDeletedSNATIntent(ctx, eng, id, listed)
		}
		return answer, failed
	}
	return p
}

// settleDeletedSNATIntent closes a unique open snat_create intent in the same
// project whose full (name, zone, public_snat) key uniquely matched the just
// deleted gateway ID, recording that ID in the journal so a stack job that
// originated the create can finish teardown.
func (r *Registry) settleDeletedSNATIntent(ctx context.Context, eng *engine.Engine, id string, listed []map[string]any) {
	if depth, _ := ctx.Value(journalDepthKey{}).(int); depth > 1 {
		return
	}
	root, ok := r.stateDir()
	if !ok || eng == nil || id == "" || len(listed) == 0 {
		return
	}
	project := projectscope.Canonical(eng.Config.ProjectID)
	if project == "" || (r.projectBound && !r.admitRecordProject(project)) {
		return
	}
	fingerprint := makerFingerprint(eng)
	var matched []intent.Intent
	for _, dir := range intent.Dirs(root) {
		records, err := intent.ReadRecords(dir, func(p string) bool {
			return projectscope.Canonical(p) == project
		})
		if err != nil {
			return
		}
		for _, in := range records {
			if in.Tool != "snat_create" || in.InFlight() || in.Held {
				continue
			}
			if in.Counts && !in.Sent && !in.Ended {
				continue
			}
			if in.Key == nil || in.Key.Other(eng.Maker()) {
				continue
			}
			if (r.projectBound || in.KeyFingerprint != "") && !in.SameMaker(eng.Maker(), fingerprint) {
				continue
			}
			if in.AcceptedID != "" && in.AcceptedID != id {
				continue
			}
			zone, ok := strings.CutPrefix(canonicalNetworkTarget(in.Target), "availability_zone_id=")
			if !ok || zone == "" || in.Name == "" {
				continue
			}
			matches, err := matchingSNAT(listed, in.Name, zone)
			if err != nil || len(matches) != 1 || stringArg(matches[0], "id") != id {
				continue
			}
			matched = append(matched, in)
		}
	}
	if len(matched) != 1 {
		return
	}
	out := settledOutcome(matched[0], id)
	out.Result = history.Deleted
	intent.Close(matched[0], out)
	forgetPending(ctx)
}

// Only the delete's own project is consulted. For a route or gateway the
// complete collection establishes the parent, canonical key and resource ID.
func (r *Registry) deleteResourceMatches(ctx context.Context, d *networkDeletion, args map[string]any, id string, gone bool) deleteMatchKind {
	mc := d.made
	var rows []map[string]any
	var err error
	switch mc.Tool {
	case "dns_record_create":
		zone, ok := strings.CutPrefix(mc.Target, "zone_id=")
		if !ok {
			return deleteMatchNone
		}
		z, ok := r.dnsRecordZoneForDeletion(ctx, args, id, zone, gone)
		if !ok {
			return deleteMatchNone
		}
		// Record GET is authoritative for the object by ID even when its
		// zone's list still lags. A row without its parent needs the list.
		if !gone {
			row, err := dnsGetRecord(ctx, z.client, z.visibility, id)
			if err == nil && stringArg(row, "id") == id && !statusGone(madeState(row)) {
				parent := firstNonEmptyStr(stringArg(row, z.visibility+"ZoneId"), stringArg(row, z.visibility+"_zone_id"))
				if parent != "" {
					if projectscope.Canonical(parent) != z.id {
						return deleteMatchNone
					}
					wantName, wantType, ok := strings.Cut(mc.Name, "\x00")
					if !ok {
						return deleteMatchNone
					}
					raw, typ := stringArg(row, "name"), asciiLower(stringArg(row, "type"))
					if raw != "" {
						name, err := listedDNSName(raw, z.domain)
						if err != nil || name != wantName {
							return deleteMatchNone
						}
					}
					if typ != "" && typ != wantType {
						return deleteMatchNone
					}
					if raw != "" && typ != "" || mc.ID == id && mc.OperationID != "" {
						return deleteMatchUnique
					}
					return deleteMatchNone
				}
			}
		}
		rows, err = onceACall(ctx, "delete-record-list\x00"+z.client.ProjectID()+"\x00"+z.visibility+"\x00"+z.id, func() ([]map[string]any, error) { return z.records(ctx) })
	case "vpc_route_create":
		vpcID := projectscope.Canonical(stringArg(args, "vpc_id"))
		if mc.Target != "vpc_id="+vpcID {
			return deleteMatchNone
		}
		cli, e := r.vpcClient(ctx)
		if e != nil {
			return deleteMatchNone
		}
		view, e := routeDeletionView(ctx, cli, vpcID)
		parent := view.parent
		if e != nil || projectscope.Canonical(stringArg(parent, "id")) != vpcID {
			return deleteMatchNone
		}
		parentProj := projectscope.Canonical(projectField(parent))
		if d.standalone {
			if parentProj != "" && parentProj != projectscope.Canonical(mc.ProjectID) {
				return deleteMatchNone
			}
			if parentProj == "" && r.projectBound {
				return deleteMatchNone
			}
			if mc.ID == "" || mc.ID != id {
				return deleteMatchNone
			}
			prefix := decls[decls[mc.Tool].Created.delete].Delete.statePrefix
			if gone {
				for _, row := range view.routes {
					rawStatus, _, _ := vpc.RouteState(row)
					if !statusGoneWithPrefix(rawStatus, prefix) && (stringArg(row, "id") == id || strings.TrimSpace(stringArg(row, "id")) == "") {
						return deleteMatchNone
					}
				}
				return deleteMatchUnique
			}
			for _, row := range view.routes {
				if stringArg(row, "id") != id {
					continue
				}
				rawStatus, _, _ := vpc.RouteState(row)
				if !statusGoneWithPrefix(rawStatus, prefix) {
					return deleteMatchUnique
				}
			}
			return deleteMatchNone
		}
		if parentProj != projectscope.Canonical(mc.ProjectID) {
			return deleteMatchNone
		}
		rows = make([]map[string]any, 0, len(view.routes))
		for _, row := range view.routes {
			cp := maps.Clone(row)
			cp["name"] = row["subnet"]
			rawStatus, _, _ := vpc.RouteState(row)
			cp["status"] = rawStatus
			delete(cp, "state")
			rows = append(rows, cp)
		}
	case "snat_create":
		rows, err = gatewaysForDelete(ctx, d.eng)
		if err != nil || rows == nil {
			return deleteMatchNone
		}
		zone, ok := strings.CutPrefix(mc.Target, "availability_zone_id=")
		if !ok {
			return deleteMatchNone
		}
		matches, err := matchingSNAT(rows, mc.Name, zone)
		if err != nil {
			return deleteMatchNone
		}
		if len(matches) > 1 {
			if !gone && (mc.ID == id || containsRowID(matches, id)) {
				return deleteMatchAmbiguous
			}
			return deleteMatchNone
		}
		if !gone {
			if len(matches) == 1 && stringArg(matches[0], "id") == id {
				return deleteMatchUnique
			}
			return deleteMatchNone
		}
	default:
		return deleteMatchNone
	}
	if err != nil {
		return deleteMatchNone
	}
	prefix := decls[decls[mc.Tool].Created.delete].Delete.statePrefix
	if gone {
		for _, row := range rows {
			if !statusGoneWithPrefix(madeState(row), prefix) && (stringArg(row, "id") == id || strings.TrimSpace(stringArg(row, "id")) == "") {
				return deleteMatchNone
			}
		}
		return deleteMatchUnique
	}
	if prefix != "" {
		live := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			if !statusGoneWithPrefix(madeState(row), prefix) {
				live = append(live, row)
			}
		}
		rows = live
	}
	row, err := uniqueLiveName(rows, mc.Name)
	if err != nil {
		if mc.ID == id || hasLiveNamedRowID(rows, mc.Name, id) {
			return deleteMatchAmbiguous
		}
		return deleteMatchNone
	}
	if stringArg(row, "id") == id {
		return deleteMatchUnique
	}
	return deleteMatchNone
}

func statusWithoutPrefix(status, prefix string) string {
	s := strings.ToUpper(strings.TrimSpace(status))
	if prefix != "" {
		s = strings.TrimPrefix(s, strings.ToUpper(prefix))
	}
	return s
}

func statusGoneWithPrefix(status, prefix string) bool {
	return statusGone(statusWithoutPrefix(status, prefix))
}

// A terminal delete is trusted only for its signed operation and resource.
// One short GET under the create reservation never waits for the operation.
type deleteOperationState uint8

const (
	deleteUnreadable deleteOperationState = iota
	deletePending
	deleteMissing
	deleteSucceeded
	deleteRefused
)

func (r *Registry) readDeleteOperation(ctx context.Context, mc madeCall) deleteOperationState {
	if mc.DeleteOperation == "" || mc.DeleteOperation == mc.OperationID {
		return deleteUnreadable
	}
	ctx, cancel := context.WithTimeout(httpretry.Once(withCallProject(ctx, mc.ProjectID)), goingOnLimit)
	defer cancel()
	proof := r.networkOperationProof(ctx, mc.Tool, mc.DeleteOperation)
	if proof == nil || !hmac.Equal(mc.DeleteMAC, proof.made.DeleteMAC) {
		return deleteUnreadable
	}
	op, ok := r.Lookup(receiptOperation(mc.Tool))
	if !ok {
		return deleteUnreadable
	}
	read, bad := op.Handler(context.WithValue(ctx, deleteReceiptRead{}, true), map[string]any{"operation_id": mc.DeleteOperation})
	if bad {
		if madeNotFound(read) {
			return deleteMissing
		}
		return deleteUnreadable
	}
	var result map[string]any
	if json.Unmarshal([]byte(read), &result) != nil || stringArg(result, "id") != mc.DeleteOperation {
		return deleteUnreadable
	}
	resource := firstNonEmptyStr(stringArg(result, "resource_id"), stringArg(result, "resourceId"))
	if resource != "" && resource != mc.ID {
		return deleteUnreadable
	}
	done, ok := result["done"].(bool)
	if !ok {
		return deleteUnreadable
	}
	if !done {
		return deletePending
	}
	if _, _, refused := opFailure(result["error"]); refused {
		return deleteRefused
	}
	if !isOpOKError(result["error"]) {
		return deleteUnreadable
	}
	return deleteSucceeded
}

func (mc madeCall) deleteWaitExpired(state deleteOperationState) bool {
	started := mc.StartedAt
	if mc.DeleteStartedAt != 0 {
		started = time.Unix(0, mc.DeleteStartedAt)
	}
	age := clock.Since(started)
	return age > madeMaxAge || state == deleteMissing && age > madeListGrace
}

// The caller holds the creation lock. Roll back only the failed deletion;
// the original creation remains subject to its own observation and operation.
func (r *Registry) pendingNetworkDelete(ctx context.Context, d *networkDeletion, args map[string]any, listedID string, complete bool) (answer string, reviewCreation bool) {
	mc := d.made
	if !mc.deleting(d.eng) || mc.DeleteOperation != "" && mc.DeleteOperation == mc.OperationID {
		return safeRetryStop(false), false
	}
	state := r.readDeleteOperation(ctx, mc)
	if state == deleteRefused {
		previous := mc.withoutDelete()
		if !d.replaceLocked(&previous) {
			return safeRetryStop(false), false
		}
		return "", true
	}
	if complete && listedID == "" {
		gone := state == deleteSucceeded
		if mc.DeleteOperation == "" && d.finishedDeleteSend() {
			// A list miss by name is insufficient. Verify the signed ID
			// and parent while the create still holds the target lock.
			read, cancel := context.WithTimeout(httpretry.Once(ctx), goingOnLimit)
			gone = r.deleteResourceMatches(read, d, args, mc.ID, true) == deleteMatchUnique
			cancel()
		}
		if gone {
			if !d.replaceLocked(nil) {
				return safeRetryStop(false), false
			}
			return "", false
		}
		if mc.deleteWaitExpired(state) {
			return "", false
		}
	}
	return deleteProgress(mc, listedID, "waiting"), false
}

func deleteProgressBody(mc madeCall, listedID, status string) map[string]any {
	out := map[string]any{"status": status, "message": i18n.T("The deletion is still unresolved. Check its progress before creating this resource again.", "Исход удаления ещё не известен. Проверьте его перед повторным созданием ресурса.")}
	if status == "deleting" {
		out["already_deleting"] = true
	}
	if listedID != "" && listedID == mc.ID {
		out["existing_id"] = listedID
	}
	if mc.DeleteOperation != "" {
		out["operation_id"] = mc.DeleteOperation
		nextStep(out, receiptOperation(mc.Tool), map[string]any{"operation_id": mc.DeleteOperation, "wait_seconds": opWaitMaxSeconds})
	} else if mc.Tool == "dns_record_create" {
		nextStep(out, "dns_records", map[string]any{"zone_id": strings.TrimPrefix(mc.Target, "zone_id=")})
	} else {
		nextStep(out, "vpc_routes", map[string]any{"vpc_id": strings.TrimPrefix(mc.Target, "vpc_id=")})
	}
	return out
}

func deleteProgress(mc madeCall, listedID, status string) string {
	return toJSON(deleteProgressBody(mc, listedID, status))
}

func deleteProgressWithAnswer(mc madeCall, listedID, status, priorAnswer string) string {
	out := deleteProgressBody(mc, listedID, status)
	if priorAnswer != "" {
		var prior map[string]any
		if json.Unmarshal([]byte(priorAnswer), &prior) == nil {
			if rs := stringArg(prior, "resource_status"); rs != "" {
				out["resource_status"] = rs
				cloudText(out, "resource_status")
			}
			if target, ok := prior["target"].(map[string]any); ok && len(target) > 0 {
				out["target"] = target
				cloudText(out, "target")
			}
		}
	}
	return toJSON(out)
}

type createReceiptRead struct{}
type deleteReceiptRead struct{}

// A service operation may omit its resource ID. Only a single matching
// signed receipt can then identify the creation or deletion it belongs to.
func (r *Registry) networkOperationProof(ctx context.Context, create, id string) *networkDeletion {
	var proof *networkDeletion
	for _, d := range r.deletionReceipts(ctx, create) {
		created := d.made.OperationID == id
		deleted := d.made.DeleteOperation == id && d.made.deleting(d.eng)
		if !created && !deleted {
			continue
		}
		if proof != nil || created && deleted {
			return nil
		}
		proof = &d
	}
	return proof
}

func (r *Registry) networkOperation(ctx context.Context, create string, args map[string]any, get func(context.Context) (any, error)) (string, bool) {
	if ctx.Value(deleteReceiptRead{}) != nil {
		op, err := get(ctx)
		if err != nil {
			return errResult(err), true
		}
		return toJSON(op), false
	}
	var proof *networkDeletion
	id := stringArg(args, "operation_id")
	if ctx.Value(createReceiptRead{}) == nil {
		proof = r.networkOperationProof(ctx, create, id)
	}
	answer, failed := r.operation(ctx, receiptOperation(create), args, get)
	if proof == nil || failed || isDryRun(ctx) {
		return answer, failed
	}
	var op struct {
		ID              string
		Done            bool
		Error           json.RawMessage
		ResourceID      string `json:"resource_id"`
		ResourceIDCamel string `json:"resourceId"`
	}
	if json.Unmarshal([]byte(answer), &op) != nil || op.ID != id || !op.Done {
		return answer, failed
	}
	mc := proof.made
	resource := firstNonEmptyStr(op.ResourceID, op.ResourceIDCamel)
	if mc.DeleteOperation == id && resource != "" && resource != mc.ID {
		return answer, failed
	}
	if _, _, denied := opFailure(op.Error); denied {
		if mc.DeleteOperation == id {
			if proof.standalone {
				proof.replace(ctx, nil)
			} else {
				mc = mc.withoutDelete()
				proof.replace(ctx, &mc)
			}
		}
		return answer, failed
	}
	if !isOpOKError(op.Error) {
		return answer, failed
	}
	if mc.OperationID == id && resource == "" {
		// The create already signed this resource ID together with the
		// operation. A successful poll may omit the optional resource ID.
		resource = mc.ID
	}
	if mc.DeleteOperation == id {
		proof.replace(ctx, nil)
	} else if len(mc.DeleteMAC) == 0 && strings.TrimSpace(resource) != "" && (mc.ID == "" || mc.ID == resource) {
		if len(mc.CreateDoneMAC) > 0 && hmac.Equal(mc.CreateDoneMAC, mc.createDoneMAC(proof.eng)) {
			return answer, failed
		}
		mc.CreateDoneAt = clock.Now().UnixNano()
		mc.ID = resource
		mc.OperationMAC = mc.operationMAC(proof.eng)
		mc.CreateDoneMAC = mc.createDoneMAC(proof.eng)
		proof.replace(ctx, &mc)
	}
	return answer, failed
}
