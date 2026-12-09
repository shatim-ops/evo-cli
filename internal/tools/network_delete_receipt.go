// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// Snapshot the receipts before looking up the object to be deleted. At the end
// of the call a replacement receipt for the same key belongs to a later create.
type networkDeletion struct {
	intentDir, file string
	observed        bool
	standalone      bool
	lockScope       string
	before          []byte
	made            madeCall
	eng             *engine.Engine
}

// An unknown return after a counted DELETE proves an attempt on a live ID.
// An accepted asynchronous DELETE without a usable operation ID records that
// the cloud accepted the deletion so repeats report progress without sending a
// second DELETE. The signed sender otherwise names the intent that still owns
// the request.
const (
	deleteReturnedUnknown = "returned_unknown"
	deleteAcceptedNoOp    = "accepted_no_op"
)

func (r *Registry) deletionReceipts(ctx context.Context, create string) []networkDeletion {
	root, ok := r.stateDir()
	if !ok {
		return nil
	}
	dirs := []string{MadeDir(root)}
	if create == "snat_create" {
		dirs = append(dirs, readyGatewayDir(root))
	}
	var receipts []networkDeletion
	var eng *engine.Engine
	for _, dir := range dirs {
		entries, _ := os.ReadDir(dir)
		for _, e := range entries {
			if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
				continue
			}
			data, err := config.ReadFileNoFollow(filepath.Join(dir, e.Name()))
			var mc madeCall
			if err != nil || json.Unmarshal(data, &mc) != nil || mc.Tool != create || mc.ProjectID == "" || e.Name() != networkMadeKey(mc) || !r.admitRecordProject(mc.ProjectID) {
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
			if mc.OperationID != "" && (len(mc.OperationMAC) == 0 || !hmac.Equal(mc.OperationMAC, mc.operationMAC(eng))) {
				continue
			}
			if mc.ID == "" && mc.OperationID == "" {
				continue
			}
			receipts = append(receipts, networkDeletion{intentDir: intent.Dir(root), file: filepath.Join(dir, e.Name()), observed: dir == readyGatewayDir(root), before: data, made: mc, eng: eng})
		}
	}
	return receipts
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
	case deleteReturnedUnknown, deleteAcceptedNoOp:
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
	mc := d.made
	scope := d.lockScope
	if scope == "" {
		scope = networkLockScope(mc.Tool, projectscope.Canonical(mc.ProjectID), mc.Target)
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
	current, err := config.ReadFileNoFollow(d.file)
	if err != nil || !bytes.Equal(current, d.before) {
		return false
	}
	if next == nil {
		forgetMadeOf(d.intentDir, d.file)
		if _, err := os.Lstat(d.file); !os.IsNotExist(err) {
			return false
		}
		d.before = nil
		return true
	}
	data, err := json.Marshal(next)
	if err != nil || config.WriteFileAtomic(d.file, data, 0600) != nil {
		return false
	}
	d.before, d.made = data, *next
	return true
}

func (mc madeCall) withoutDelete() madeCall {
	mc.DeleteOperation, mc.DeleteStartedAt, mc.DeleteSender, mc.DeleteMAC = "", 0, "", nil
	return mc
}

// Publish the resource seen by the delete before sending it. A concurrent
// create may inspect the resource while the service still handles the DELETE.
func (d *networkDeletion) bindDelete(ctx context.Context, id, op string) bool {
	op = strings.TrimSpace(op)
	mc := d.made
	mc.DeleteSender = ""
	if op == "" {
		mc.DeleteStartedAt = clock.Now().UnixNano()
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
	case deleteReturnedUnknown, deleteAcceptedNoOp:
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

// networkDeleteDir stores signed receipts for standalone asynchronous
// vpc_route_delete calls that had no creation receipt in made/ (whether the
// cloud returned an unfinished operation_id or accepted the delete without
// one). Keeping them in a sibling directory inside the intent journal prevents
// repeats from sending a second DELETE without mixing them into creation
// receipts.
func networkDeleteDir(root string) string { return filepath.Join(intent.Dir(root), "deleting") }

type standaloneInFlight struct {
	token uint64
	mc    madeCall
}

var (
	standaloneSendersMu sync.Mutex
	standaloneSenders   = map[string]struct{}{}
	standaloneSenderSeq atomic.Uint64
)

func standaloneDeleteLockScope(fileKey string) string {
	return "standalone-delete\x00" + fileKey
}

func standaloneSenderActive(intentDir, sender string) bool {
	if sender == "" || sender == deleteReturnedUnknown {
		return false
	}
	if strings.HasPrefix(sender, "standalone-") {
		standaloneSendersMu.Lock()
		_, active := standaloneSenders[sender]
		standaloneSendersMu.Unlock()
		return active
	}
	owner := intent.Intent{Dir: intentDir, ID: sender, OwnerLock: true}
	return owner.InFlight()
}

func standaloneDeleteKey(create, projectID, target, id string) string {
	h := sha256.New()
	for _, part := range []string{create, projectscope.Canonical(projectID), target, id} {
		h.Write([]byte(part))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12]) + ".json"
}

func (r *Registry) standaloneDeleteScope(ctx context.Context, args map[string]any) (*engine.Engine, string, bool) {
	eng, err := r.engineFor(ctx, nil)
	if err != nil || eng == nil {
		return nil, "", false
	}
	projectID := strings.TrimSpace(callProject(ctx))
	if projectID == "" {
		projectID = strings.TrimSpace(eng.Config.ProjectID)
	}
	if projectID == "" {
		if vpcID := stringArg(args, "vpc_id"); vpcID != "" {
			if cli, err := r.vpcClient(ctx); err == nil {
				if view, err := routeDeletionView(ctx, cli, vpcID); err == nil &&
					projectscope.Canonical(stringArg(view.parent, "id")) == projectscope.Canonical(vpcID) {
					projectID = strings.TrimSpace(projectField(view.parent))
				}
			}
		}
	}
	if projectID == "" || !r.admitRecordProject(projectID) {
		return nil, "", false
	}
	return eng, projectID, true
}

func (r *Registry) newStandaloneDeleteReceipt(eng *engine.Engine, projectID, create, target, id, sender, op string) madeCall {
	mc := madeCall{
		Tool:            create,
		Target:          target,
		ProjectID:       projectID,
		Key:             eng.Maker(),
		KeyFingerprint:  makerFingerprint(eng),
		ID:              id,
		DeleteOperation: strings.TrimSpace(op),
		DeleteStartedAt: clock.Now().UnixNano(),
		DeleteSender:    sender,
	}
	mc.DeleteMAC = mc.deleteMAC(eng)
	return mc
}

func (r *Registry) standaloneDeletionReceipts(ctx context.Context, create string) []networkDeletion {
	if create != "vpc_route_create" {
		return nil
	}
	root, ok := r.stateDir()
	if !ok {
		return nil
	}
	dir := networkDeleteDir(root)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	var receipts []networkDeletion
	var eng *engine.Engine
	for _, e := range entries {
		if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		file := filepath.Join(dir, e.Name())
		data, err := config.ReadFileNoFollow(file)
		var mc madeCall
		if err != nil || json.Unmarshal(data, &mc) != nil ||
			mc.Tool != create || mc.ProjectID == "" || mc.ID == "" || mc.Target == "" ||
			strings.TrimSpace(mc.DeleteOperation) == "" ||
			e.Name() != standaloneDeleteKey(mc.Tool, mc.ProjectID, mc.Target, mc.ID) ||
			!r.admitRecordProject(mc.ProjectID) {
			continue
		}
		if eng == nil {
			eng, err = r.engineFor(ctx, nil)
			if err != nil || eng == nil {
				return nil
			}
		}
		cfgProject := projectscope.Canonical(strings.TrimSpace(eng.Config.ProjectID))
		if (cfgProject != "" || r.projectBound) && projectscope.Canonical(mc.ProjectID) != cfgProject {
			continue
		}
		if mc.KeyFingerprint == "" || !mc.sameNetworkMaker(eng) || !mc.deleting(eng) {
			continue
		}
		receipts = append(receipts, networkDeletion{
			intentDir:  intent.Dir(root),
			file:       file,
			standalone: true,
			lockScope:  standaloneDeleteLockScope(e.Name()),
			before:     data,
			made:       mc,
			eng:        eng,
		})
	}
	return receipts
}

func (r *Registry) loadStandaloneDeleteLocked(root string, rooted bool, eng *engine.Engine, projectID, create, target, id string) (madeCall, []byte, bool, error) {
	if !rooted || id == "" || eng == nil || projectID == "" || !r.admitRecordProject(projectID) {
		return madeCall{}, nil, false, nil
	}
	dir := networkDeleteDir(root)
	if info, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return madeCall{}, nil, false, nil
		}
		return madeCall{}, nil, false, err
	} else if !info.IsDir() {
		return madeCall{}, nil, false, fmt.Errorf(i18n.T("%s is not a directory", "%s не является каталогом"), dir)
	}
	file := filepath.Join(dir, standaloneDeleteKey(create, projectID, target, id))
	data, err := config.ReadFileNoFollow(file)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return madeCall{}, nil, false, nil
		}
		return madeCall{}, nil, false, err
	}
	var mc madeCall
	if err := json.Unmarshal(data, &mc); err != nil {
		return madeCall{}, nil, false, fmt.Errorf(i18n.T("decode delete receipt: %w", "чтение квитанции удаления: %w"), err)
	}
	if mc.Tool != create || mc.ID != id || mc.Target != target ||
		projectscope.Canonical(mc.ProjectID) != projectscope.Canonical(projectID) ||
		!mc.sameNetworkMaker(eng) || !mc.deleting(eng) {
		return madeCall{}, nil, false, errors.New(i18n.T("delete receipt does not match this key or route", "квитанция удаления не соответствует этому ключу или маршруту"))
	}
	if strings.TrimSpace(mc.DeleteOperation) != "" {
		return mc, data, true, nil
	}
	switch mc.DeleteSender {
	case deleteAcceptedNoOp:
		if mc.deleteWaitExpired(deletePending) {
			forgetMadeOf(intent.Dir(root), file)
			return madeCall{}, nil, false, nil
		}
	case "", deleteReturnedUnknown:
		return madeCall{}, nil, false, nil
	default:
		if !standaloneSenderActive(intent.Dir(root), mc.DeleteSender) {
			forgetMadeOf(intent.Dir(root), file)
			return madeCall{}, nil, false, nil
		}
	}
	return mc, data, true, nil
}

func (r *Registry) writeStandaloneDeleteLocked(root string, rooted bool, fileKey string, mc madeCall) error {
	if !rooted {
		return nil
	}
	if mc.ID == "" || mc.ProjectID == "" || mc.Key == nil || len(mc.DeleteMAC) == 0 || !r.admitRecordProject(mc.ProjectID) {
		return errors.New(i18n.T("cannot sign delete receipt", "не удалось подписать квитанцию удаления"))
	}
	dir := networkDeleteDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf(i18n.T("%s is not a directory", "%s не является каталогом"), dir)
	}
	data, err := json.Marshal(mc)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(dir, fileKey), data, 0o600)
}

func (r *Registry) removeStandaloneDeleteLocked(root string, rooted bool, fileKey string) {
	if !rooted || fileKey == "" {
		return
	}
	forgetMadeOf(intent.Dir(root), filepath.Join(networkDeleteDir(root), fileKey))
}

func (r *Registry) removeStandaloneDeleteIfSnapshot(ctx context.Context, root string, rooted bool, fileKey, flightKey, file string, snapshot []byte) {
	if !rooted || fileKey == "" {
		return
	}
	lock, err := intent.LockCreate(ctx, intent.Dir(root), standaloneDeleteLockScope(fileKey))
	if err != nil {
		return
	}
	defer lock.Close()
	r.standaloneDeleteMu.Lock()
	defer r.standaloneDeleteMu.Unlock()
	if _, active := r.standaloneDeletes[flightKey]; active {
		return
	}
	if curData, err := config.ReadFileNoFollow(file); err == nil && bytes.Equal(curData, snapshot) {
		r.removeStandaloneDeleteLocked(root, rooted, fileKey)
	}
}

func (r *Registry) clearStandaloneDelete(ctx context.Context, eng *engine.Engine, projectID, create, target, id string) (*Plan, bool) {
	root, rooted := r.stateDir()
	if !rooted || id == "" || eng == nil || projectID == "" || !r.admitRecordProject(projectID) {
		return nil, false
	}
	fileKey := standaloneDeleteKey(create, projectID, target, id)
	flightKey := fileKey + "\x00" + makerFingerprint(eng)
	lockScope := standaloneDeleteLockScope(fileKey)
	file := filepath.Join(networkDeleteDir(root), fileKey)

	lock, err := intent.LockCreate(ctx, intent.Dir(root), lockScope)
	if err != nil {
		return nil, false
	}
	r.standaloneDeleteMu.Lock()
	if _, active := r.standaloneDeletes[flightKey]; active {
		r.standaloneDeleteMu.Unlock()
		_ = lock.Close()
		return nil, false
	}
	mc, snapshot, active, loadErr := r.loadStandaloneDeleteLocked(root, rooted, eng, projectID, create, target, id)
	if loadErr != nil {
		r.standaloneDeleteMu.Unlock()
		_ = lock.Close()
		return nil, false
	}
	if !active || strings.TrimSpace(mc.DeleteOperation) == "" {
		if !active || mc.DeleteSender == deleteAcceptedNoOp {
			r.removeStandaloneDeleteLocked(root, rooted, fileKey)
		}
		r.standaloneDeleteMu.Unlock()
		_ = lock.Close()
		return nil, false
	}
	r.standaloneDeleteMu.Unlock()
	_ = lock.Close()

	switch state := r.readDeleteOperation(ctx, mc); state {
	case deletePending, deleteUnreadable:
		return answered(deleteProgress(mc, "", "deleting"), false), true
	case deleteMissing:
		if !mc.deleteWaitExpired(state) {
			return answered(deleteProgress(mc, "", "deleting"), false), true
		}
	case deleteSucceeded, deleteRefused:
	}

	r.removeStandaloneDeleteIfSnapshot(ctx, root, rooted, fileKey, flightKey, file, snapshot)
	return nil, false
}

// reconcileStandaloneRouteDeletes retires accepted standalone vpc_route_delete
// receipts once vpc_routes proves the route is no longer present in the VPC.
func (r *Registry) reconcileStandaloneRouteDeletes(ctx context.Context, vpcID string, items []map[string]any) {
	if r.readOnly {
		return
	}
	root, rooted := r.stateDir()
	if !rooted {
		return
	}
	live := make(map[string]bool, len(items))
	for _, m := range items {
		if statusGone(madeState(m)) {
			continue
		}
		id := strings.TrimSpace(stringArg(m, "id"))
		if id == "" {
			return // An unnamed/ID-less row cannot prove absence of a route.
		}
		live[id] = true
	}
	dir := networkDeleteDir(root)
	entries, err := os.ReadDir(dir)
	if err != nil || len(entries) == 0 {
		return
	}
	eng, err := r.engineFor(ctx, nil)
	if err != nil || eng == nil {
		return
	}
	target := "vpc_id=" + projectscope.Canonical(vpcID)
	cfgProject := projectscope.Canonical(strings.TrimSpace(eng.Config.ProjectID))
	for _, e := range entries {
		if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		file := filepath.Join(dir, e.Name())
		data, err := config.ReadFileNoFollow(file)
		var mc madeCall
		if err != nil || json.Unmarshal(data, &mc) != nil {
			continue
		}
		if mc.Tool != "vpc_route_create" || mc.Target != target || mc.ID == "" || strings.TrimSpace(mc.DeleteOperation) != "" || mc.DeleteSender != deleteAcceptedNoOp {
			continue
		}
		if live[mc.ID] || !r.admitRecordProject(mc.ProjectID) {
			continue
		}
		if cfgProject != "" && projectscope.Canonical(mc.ProjectID) != cfgProject {
			continue
		}
		if !mc.sameNetworkMaker(eng) || !mc.deleting(eng) {
			continue
		}
		lock, err := intent.LockCreate(ctx, intent.Dir(root), standaloneDeleteLockScope(e.Name()))
		if err != nil {
			continue
		}
		// Re-check under the lock so a concurrent in-flight delete is never retired.
		if curData, err := config.ReadFileNoFollow(file); err == nil {
			var cur madeCall
			if json.Unmarshal(curData, &cur) == nil && cur.ID == mc.ID && strings.TrimSpace(cur.DeleteOperation) == "" && cur.DeleteSender == deleteAcceptedNoOp && cur.deleting(eng) {
				forgetMadeOf(intent.Dir(root), file)
			}
		}
		_ = lock.Close()
	}
}

// A completed deletion can release the matching creation. An asynchronous
// acknowledgment binds its operation to the observed ID for a later poll.
func (r *Registry) networkDeletePlan(create string, plan Planner) Planner {
	return func(ctx context.Context, args map[string]any) (*Plan, error) {
		receipts := r.deletionReceipts(ctx, create)
		p, err := plan(ctx, args)
		tool := decls[create].Created.delete
		standalone := tool == "vpc_route_delete"
		if err != nil || (len(receipts) == 0 && !standalone) {
			return p, err
		}
		id := stringArg(args, decls[tool].Delete.arg)
		standaloneTarget := ""
		var standaloneEng *engine.Engine
		var standaloneProject string
		var standaloneScoped bool
		if standalone {
			standaloneTarget = "vpc_id=" + projectscope.Canonical(stringArg(args, "vpc_id"))
			standaloneEng, standaloneProject, standaloneScoped = r.standaloneDeleteScope(ctx, args)
		}
		match := func(ctx context.Context, gone bool) *networkDeletion {
			var found *networkDeletion
			for i := range receipts {
				d := &receipts[i]
				if d.made.ID != "" && d.made.ID != id || gone && !d.previouslySeen(id) {
					continue
				}
				if r.deleteResourceMatches(ctx, d, args, id, gone) {
					if found != nil {
						return nil
					}
					found = d
				}
			}
			return found
		}
		if p.Execute == nil {
			if !p.answerErr && answerStatus(p.answer) == "already_deleted" {
				if d := match(ctx, true); d != nil {
					if strings.TrimSpace(d.made.DeleteOperation) != "" {
						if !d.made.deleting(d.eng) {
							return p, nil
						}
						switch state := r.readDeleteOperation(ctx, d.made); state {
						case deleteRefused:
							previous := d.made.withoutDelete()
							d.replace(ctx, &previous)
							return p, nil
						case deletePending, deleteUnreadable:
							return answered(deleteProgress(d.made, "", "deleting"), false), nil
						case deleteMissing:
							if !d.made.deleteWaitExpired(state) {
								return answered(deleteProgress(d.made, "", "deleting"), false), nil
							}
						}
					}
					d.replace(ctx, nil)
				}
				if standalone && standaloneScoped {
					if pending, ok := r.clearStandaloneDelete(ctx, standaloneEng, standaloneProject, create, standaloneTarget, id); ok {
						return pending, nil
					}
				}
			}
			return p, nil
		}
		run := p.Execute
		p.Execute = func(ctx context.Context) (string, bool) {
			d := match(ctx, false)
			if d == nil {
				if !standalone || !standaloneScoped {
					return run(ctx)
				}
				fileKey := standaloneDeleteKey(create, standaloneProject, standaloneTarget, id)
				flightKey := fileKey + "\x00" + makerFingerprint(standaloneEng)
				root, rooted := r.stateDir()
				lockScope := standaloneDeleteLockScope(fileKey)

				var fileLock *os.File
				lockAcquire := func() error {
					if rooted {
						var err error
						fileLock, err = intent.LockCreate(ctx, intent.Dir(root), lockScope)
						if err != nil {
							return err
						}
					}
					r.standaloneDeleteMu.Lock()
					return nil
				}
				unlockAcquire := func() {
					r.standaloneDeleteMu.Unlock()
					if fileLock != nil {
						_ = fileLock.Close()
						fileLock = nil
					}
				}
				if err := lockAcquire(); err != nil {
					return errResult(fmt.Errorf(i18n.T("cannot lock route deletion receipt: %w", "не удалось заблокировать квитанцию удаления маршрута: %w"), err)), true
				}
				if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.sameNetworkMaker(standaloneEng) {
					unlockAcquire()
					return deleteProgress(active.mc, id, "deleting"), false
				}
				mc, snapshot, active, loadErr := r.loadStandaloneDeleteLocked(root, rooted, standaloneEng, standaloneProject, create, standaloneTarget, id)
				if loadErr != nil {
					unlockAcquire()
					return errResult(fmt.Errorf(i18n.T("cannot read delete receipt before sending DELETE: %w", "не удалось прочитать квитанцию удаления до отправки DELETE: %w"), loadErr)), true
				}
				if active {
					if strings.TrimSpace(mc.DeleteOperation) == "" {
						unlockAcquire()
						return deleteProgress(mc, id, "deleting"), false
					}
					unlockAcquire()
					state := r.readDeleteOperation(ctx, mc)
					if state != deleteRefused && state != deleteSucceeded && !(state == deleteMissing && mc.deleteWaitExpired(state)) {
						return deleteProgress(mc, id, "deleting"), false
					}
					if err := lockAcquire(); err != nil {
						return errResult(fmt.Errorf(i18n.T("cannot lock route deletion receipt: %w", "не удалось заблокировать квитанцию удаления маршрута: %w"), err)), true
					}
					if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.sameNetworkMaker(standaloneEng) {
						unlockAcquire()
						return deleteProgress(active.mc, id, "deleting"), false
					}
					file := filepath.Join(networkDeleteDir(root), fileKey)
					curData, readErr := config.ReadFileNoFollow(file)
					switch {
					case readErr == nil && bytes.Equal(curData, snapshot):
						r.removeStandaloneDeleteLocked(root, rooted, fileKey)
					case errors.Is(readErr, os.ErrNotExist):
					case readErr != nil:
						unlockAcquire()
						return errResult(fmt.Errorf(i18n.T("cannot read delete receipt before sending DELETE: %w", "не удалось прочитать квитанцию удаления до отправки DELETE: %w"), readErr)), true
					default:
						curMC, _, curActive, curErr := r.loadStandaloneDeleteLocked(root, rooted, standaloneEng, standaloneProject, create, standaloneTarget, id)
						if curErr != nil {
							unlockAcquire()
							return errResult(fmt.Errorf(i18n.T("cannot read delete receipt before sending DELETE: %w", "не удалось прочитать квитанцию удаления до отправки DELETE: %w"), curErr)), true
						}
						if curActive {
							unlockAcquire()
							return deleteProgress(curMC, id, "deleting"), false
						}
					}
				}
				r.standaloneDeleteSeq++
				token := r.standaloneDeleteSeq
				sender := ""
				ownSender := false
				if own, _ := ctx.Value(callRecordsKey{}).(*callRecords); own != nil && own.hasOpen {
					sender = own.open.ID
				}
				if sender == "" {
					sender = fmt.Sprintf("standalone-%d-%d", os.Getpid(), standaloneSenderSeq.Add(1))
					ownSender = true
					standaloneSendersMu.Lock()
					standaloneSenders[sender] = struct{}{}
					standaloneSendersMu.Unlock()
				}
				pendingMC := r.newStandaloneDeleteReceipt(standaloneEng, standaloneProject, create, standaloneTarget, id, sender, "")
				if rooted {
					if err := r.writeStandaloneDeleteLocked(root, rooted, fileKey, pendingMC); err != nil {
						if ownSender {
							standaloneSendersMu.Lock()
							delete(standaloneSenders, sender)
							standaloneSendersMu.Unlock()
						}
						unlockAcquire()
						return errResult(fmt.Errorf(i18n.T("cannot save delete receipt before sending DELETE: %w", "не удалось сохранить квитанцию удаления до отправки DELETE: %w"), err)), true
					}
				}
				if r.standaloneDeletes == nil {
					r.standaloneDeletes = map[string]standaloneInFlight{}
				}
				r.standaloneDeletes[flightKey] = standaloneInFlight{token: token, mc: pendingMC}
				unlockAcquire()

				finished := false
				defer func() {
					if finished {
						return
					}
					if ownSender {
						standaloneSendersMu.Lock()
						delete(standaloneSenders, sender)
						standaloneSendersMu.Unlock()
					}
					var l *os.File
					if rooted {
						cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engine.PreviewLookupTimeout)
						l, _ = intent.LockCreate(cleanupCtx, intent.Dir(root), lockScope)
						cancel()
					}
					r.standaloneDeleteMu.Lock()
					if cur, ok := r.standaloneDeletes[flightKey]; ok && cur.token == token {
						delete(r.standaloneDeletes, flightKey)
					}
					if rooted {
						r.removeStandaloneDeleteLocked(root, rooted, fileKey)
					}
					r.standaloneDeleteMu.Unlock()
					if l != nil {
						_ = l.Close()
					}
				}()

				answer, failed := run(ctx)

				updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engine.PreviewLookupTimeout)
				defer cancel()
				var updateLock *os.File
				var updateLockErr error
				if rooted {
					updateLock, updateLockErr = intent.LockCreate(updateCtx, intent.Dir(root), lockScope)
				}
				r.standaloneDeleteMu.Lock()
				if cur, ok := r.standaloneDeletes[flightKey]; ok && cur.token == token {
					delete(r.standaloneDeletes, flightKey)
				}
				if ownSender {
					standaloneSendersMu.Lock()
					delete(standaloneSenders, sender)
					standaloneSendersMu.Unlock()
				}
				st := answerStatus(answer)
				op := strings.TrimSpace(answerOperationID(answer))
				var receiptErr error
				var savedOp string
				var ownerMC madeCall
				if op != "" && (failed || st == "deleting" && !p.deleteDone) {
					acceptedMC := r.newStandaloneDeleteReceipt(standaloneEng, standaloneProject, create, standaloneTarget, id, "", op)
					savedOp = op
					ownerMC = acceptedMC
					if rooted {
						if updateLockErr != nil {
							receiptErr = updateLockErr
						} else {
							receiptErr = r.writeStandaloneDeleteLocked(root, rooted, fileKey, acceptedMC)
						}
					}
				} else if rooted {
					if !failed {
						switch {
						case p.deleteDone || st == "deleted" || st == "already_deleted":
							r.removeStandaloneDeleteLocked(root, rooted, fileKey)
						case st == "deleting" && op == "":
							if updateLockErr != nil {
								receiptErr = updateLockErr
							} else {
								acceptedMC := r.newStandaloneDeleteReceipt(standaloneEng, standaloneProject, create, standaloneTarget, id, deleteAcceptedNoOp, "")
								receiptErr = r.writeStandaloneDeleteLocked(root, rooted, fileKey, acceptedMC)
							}
						default:
							r.removeStandaloneDeleteLocked(root, rooted, fileKey)
						}
					} else {
						r.removeStandaloneDeleteLocked(root, rooted, fileKey)
					}
				}
				r.standaloneDeleteMu.Unlock()
				if updateLock != nil {
					_ = updateLock.Close()
				}
				finished = true
				if savedOp != "" && r.projectBound {
					r.ops.rememberOwner(groupOf(tool), savedOp, ownerMC.operationOwner())
				}
				if receiptErr != nil {
					vpcID := strings.TrimPrefix(standaloneTarget, "vpc_id=")
					if savedOp != "" {
						extra := map[string]any{
							"status":       "deleting",
							"route_id":     id,
							"operation_id": savedOp,
							"warning": i18n.T(
								"The deletion was accepted with operation_id, but the local delete receipt could not be updated. Poll vpc_operation to confirm its outcome.",
								"Удаление принято с operation_id, но обновить локальную квитанцию удаления не удалось. Опрашивайте vpc_operation, чтобы узнать исход."),
						}
						nextStep(extra, receiptOperation(create), map[string]any{"operation_id": savedOp, "wait_seconds": opWaitMaxSeconds})
						return errAnswer(fmt.Errorf(i18n.T("save delete receipt after DELETE: %w", "сохранение квитанции удаления после DELETE: %w"), receiptErr), extra), true
					}
					extra := map[string]any{
						"status":   "deleting",
						"route_id": id,
						"warning": i18n.T(
							"The deletion was accepted without an operation_id, but the local delete receipt could not be updated. Check vpc_routes to confirm its outcome.",
							"Удаление принято без operation_id, но обновить локальную квитанцию удаления не удалось. Проверьте vpc_routes, чтобы узнать исход."),
					}
					nextStep(extra, "vpc_routes", map[string]any{"vpc_id": vpcID})
					return errAnswer(fmt.Errorf(i18n.T("save delete receipt after DELETE: %w", "сохранение квитанции удаления после DELETE: %w"), receiptErr), extra), true
				}
				return answer, failed
			}
			previous := d.made
			async := receiptOperation(create) != ""
			if async && strings.TrimSpace(previous.DeleteOperation) == "" && previous.DeleteStartedAt != 0 {
				if !previous.deleting(d.eng) {
					return safeRetryStop(false), true
				}
				if d.senderActive(ctx, r, tool, args) || previous.DeleteSender == deleteAcceptedNoOp && !previous.deleteWaitExpired(deletePending) {
					return deleteProgress(previous, id, "deleting"), false
				}
			}
			// A repeated delete keeps the original operation available across
			// restarts, including while its first HTTP response is in flight.
			if async && strings.TrimSpace(previous.DeleteOperation) != "" {
				if !previous.deleting(d.eng) {
					return safeRetryStop(false), true
				}
				state := r.readDeleteOperation(ctx, previous)
				if state != deleteRefused && !(state == deleteMissing && previous.deleteWaitExpired(state)) {
					return deleteProgress(previous, id, "deleting"), false
				}
				previous = previous.withoutDelete()
				if !d.replace(ctx, &previous) {
					return safeRetryStop(false), true
				}
			}
			if async && !d.bindDelete(ctx, id, "") {
				return safeRetryStop(false), true
			}
			writesBefore, _ := httpretry.Writes(ctx)
			answer, failed := run(ctx)
			// A cancelled wait can still return the operation started by DELETE.
			// Finish the local journal update even when the caller has left.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engine.PreviewLookupTimeout)
			defer cancel()
			st := answerStatus(answer)
			if op := strings.TrimSpace(answerOperationID(answer)); async && op != "" && (failed || st == "deleting" && !p.deleteDone) {
				d.bindDelete(ctx, id, op)
				if r.projectBound {
					r.ops.rememberOwner(groupOf(tool), op, d.made.operationOwner())
				}
				return answer, failed
			}
			if failed {
				if async {
					n, counted := httpretry.Writes(ctx)
					next := previous
					if counted && n > writesBefore && answerOutcomeUnknown(answer) {
						next = d.made
						next.DeleteSender = deleteReturnedUnknown
						next.DeleteMAC = next.deleteMAC(d.eng)
					}
					d.replace(ctx, &next)
				}
				return answer, true
			}
			if p.deleteDone || st == "deleted" || st == "already_deleted" {
				d.replace(ctx, nil)
			} else if async && st == "deleting" {
				next := d.made
				next.DeleteSender = deleteAcceptedNoOp
				next.DeleteMAC = next.deleteMAC(d.eng)
				d.replace(ctx, &next)
			}
			return answer, failed
		}
		return p, nil
	}
}

// Only the delete's own project is consulted. For a route or gateway the
// complete collection establishes the parent, canonical key and resource ID.
func (r *Registry) deleteResourceMatches(ctx context.Context, d *networkDeletion, args map[string]any, id string, gone bool) bool {
	mc := d.made
	var rows []map[string]any
	var err error
	switch mc.Tool {
	case "dns_record_create":
		zone, ok := strings.CutPrefix(mc.Target, "zone_id=")
		if !ok {
			return false
		}
		z, ok := r.dnsRecordZoneForDeletion(ctx, args, id, zone, gone)
		if !ok {
			return false
		}
		// Record GET is authoritative for the object by ID even when its
		// zone's list still lags. A row without its parent needs the list.
		if !gone {
			row, err := dnsGetRecord(ctx, z.client, z.visibility, id)
			if err == nil && stringArg(row, "id") == id && !statusGone(madeState(row)) {
				parent := firstNonEmptyStr(stringArg(row, z.visibility+"ZoneId"), stringArg(row, z.visibility+"_zone_id"))
				if parent != "" {
					if projectscope.Canonical(parent) != z.id {
						return false
					}
					wantName, wantType, ok := strings.Cut(mc.Name, "\x00")
					if !ok {
						return false
					}
					raw, typ := stringArg(row, "name"), asciiLower(stringArg(row, "type"))
					if raw != "" {
						name, err := listedDNSName(raw, z.domain)
						if err != nil || name != wantName {
							return false
						}
					}
					if typ != "" && typ != wantType {
						return false
					}
					return raw != "" && typ != "" || mc.ID == id && mc.OperationID != ""
				}
			}
		}
		rows, err = onceACall(ctx, "delete-record-list\x00"+z.client.ProjectID()+"\x00"+z.visibility+"\x00"+z.id, func() ([]map[string]any, error) { return z.records(ctx) })
	case "vpc_route_create":
		vpcID := projectscope.Canonical(stringArg(args, "vpc_id"))
		if mc.Target != "vpc_id="+vpcID {
			return false
		}
		cli, e := r.vpcClient(ctx)
		if e != nil {
			return false
		}
		view, e := routeDeletionView(ctx, cli, vpcID)
		parent := view.parent
		if e != nil || projectscope.Canonical(stringArg(parent, "id")) != vpcID || projectscope.Canonical(projectField(parent)) != projectscope.Canonical(mc.ProjectID) {
			return false
		}
		rows = view.routes
		for _, row := range rows {
			row["name"] = row["subnet"]
		}
	case "snat_create":
		rows, err = gatewaysForDelete(ctx, d.eng)
		if err != nil || rows == nil {
			return false
		}
		zone, ok := strings.CutPrefix(mc.Target, "availability_zone_id=")
		if !ok {
			return false
		}
		matches, err := matchingSNAT(rows, mc.Name, zone)
		if err != nil || len(matches) > 1 {
			return false
		}
		if !gone {
			return len(matches) == 1 && stringArg(matches[0], "id") == id
		}
	default:
		return false
	}
	if err != nil {
		return false
	}
	if gone {
		for _, row := range rows {
			if !statusGone(madeState(row)) && (stringArg(row, "id") == id || strings.TrimSpace(stringArg(row, "id")) == "") {
				return false
			}
		}
		return true
	}
	row, err := uniqueLiveName(rows, mc.Name)
	return err == nil && stringArg(row, "id") == id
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
	if result["error"] != nil {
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
			gone = r.deleteResourceMatches(read, d, args, mc.ID, true)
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

func deleteProgress(mc madeCall, listedID, status string) string {
	out := map[string]any{"status": status, "message": i18n.T("The deletion is still unresolved. Check its progress before creating this resource again.", "Исход удаления ещё не известен. Проверьте его перед повторным созданием ресурса.")}
	if listedID != "" && listedID == mc.ID {
		out["existing_id"] = listedID
	}
	if op := strings.TrimSpace(mc.DeleteOperation); op != "" {
		out["operation_id"] = op
		nextStep(out, receiptOperation(mc.Tool), map[string]any{"operation_id": op, "wait_seconds": opWaitMaxSeconds})
	} else if mc.Tool == "dns_record_create" {
		nextStep(out, "dns_records", map[string]any{"zone_id": strings.TrimPrefix(mc.Target, "zone_id=")})
	} else {
		nextStep(out, "vpc_routes", map[string]any{"vpc_id": strings.TrimPrefix(mc.Target, "vpc_id=")})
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
		copyD := d
		proof = &copyD
	}
	for _, d := range r.standaloneDeletionReceipts(ctx, create) {
		if d.made.DeleteOperation != id || !d.made.deleting(d.eng) {
			continue
		}
		if proof != nil {
			return nil
		}
		copyD := d
		proof = &copyD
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
	if proof == nil || failed {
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
	if len(op.Error) > 0 && string(op.Error) != "null" {
		var refusal any
		_ = json.Unmarshal(op.Error, &refusal)
		if _, _, denied := opFailure(refusal); denied && mc.DeleteOperation == id {
			if proof.standalone {
				proof.replace(ctx, nil)
			} else {
				mc = mc.withoutDelete()
				proof.replace(ctx, &mc)
			}
		}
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
