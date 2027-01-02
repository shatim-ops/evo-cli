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
	"maps"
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
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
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
	lockScope       string
	before          []byte
	made            madeCall
	eng             *engine.Engine
}

func standaloneDeleteGenDir(intentDir string) string {
	return filepath.Join(intentDir, "deleting-gen")
}

func standaloneDeleteGenFile(intentDir, key string) string {
	base := strings.TrimSuffix(key, ".json")
	return filepath.Join(standaloneDeleteGenDir(intentDir), base+".gen")
}

func readStandaloneDeleteGen(intentDir, key string) (uint64, bool) {
	data, err := config.ReadFileNoFollowLimit(standaloneDeleteGenFile(intentDir, key), maxReceiptFileBytes)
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

// snapshotStandaloneDeleteGensBeforePlan records per-key standalone delete
// generations before the pre-delete GET runs, so concurrent callers with a
// stale GET observation cannot send a second DELETE after another caller
// reserves, completes, or leaves an unknown DELETE outcome.
func (r *Registry) snapshotStandaloneDeleteGensBeforePlan(ctx context.Context) (map[string]uint64, bool) {
	if ctx != nil && ctx.Err() != nil {
		return nil, false
	}
	root, ok := r.stateDir()
	if !ok {
		return nil, false
	}
	dir := standaloneDeleteGenDir(intent.Dir(root))
	entries, err := readReceiptDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, true
		}
		return nil, false
	}
	if len(entries) == 0 {
		return nil, true
	}
	gens := make(map[string]uint64, len(entries))
	for _, e := range entries {
		if ctx != nil && ctx.Err() != nil {
			return nil, false
		}
		if !strings.HasSuffix(e.Name(), ".gen") || !e.Type().IsRegular() {
			continue
		}
		fileKey := strings.TrimSuffix(e.Name(), ".gen") + ".json"
		if !madeName.MatchString(fileKey) {
			continue
		}
		data, err := config.ReadFileNoFollowLimit(filepath.Join(dir, e.Name()), maxReceiptFileBytes)
		if err != nil {
			continue
		}
		if v, err := strconv.ParseUint(strings.TrimSpace(string(data)), 10, 64); err == nil {
			gens[fileKey] = v
		}
	}
	return gens, true
}

// standaloneDeleteGensForCall returns the per-key standalone delete generation
// snapshot for this call. For a non-dry-run CLI invocation whose preview and
// confirmed execution phases share a Caller, the snapshot captured before the
// first preview read is reused in the execution phase so a concurrent delete
// during preview cannot be masked by a fresh generation read.
func (r *Registry) standaloneDeleteGensForCall(ctx context.Context) (map[string]uint64, bool) {
	c := callerOf(ctx)
	if c == nil || c.DryRun {
		return r.snapshotStandaloneDeleteGensBeforePlan(ctx)
	}
	c.standaloneDeleteGenMu.Lock()
	if c.standaloneDeleteGenSet {
		gens, ok := c.standaloneDeleteGens, c.standaloneDeleteGenOK
		c.standaloneDeleteGenMu.Unlock()
		return gens, ok
	}
	c.standaloneDeleteGenMu.Unlock()

	gens, ok := r.snapshotStandaloneDeleteGensBeforePlan(ctx)

	c.standaloneDeleteGenMu.Lock()
	if !c.standaloneDeleteGenSet {
		c.standaloneDeleteGenSet = true
		c.standaloneDeleteGenOK = ok
		c.standaloneDeleteGens = gens
	}
	resGens, resOK := c.standaloneDeleteGens, c.standaloneDeleteGenOK
	c.standaloneDeleteGenMu.Unlock()
	return resGens, resOK
}

// An unknown return after a counted DELETE (deleteReturnedUnknown) proves an
// attempt on a live ID whose call finished without an operation ID or cloud
// acceptance (EOF, 5xx, 408, cancellation). Across both made/ and deleting/:
//   - when the resource is absent, repeats retire the receipt and answer
//     already_deleted with 0 DELETEs;
//   - when the resource is still visible and the repeat is unconfirmed, only
//     a preview is returned with 0 DELETEs;
//   - when the resource is still visible and the repeat is confirmed, the
//     stale deleteReturnedUnknown marker is retired and a fresh DELETE is sent
//     (matching the base contract in network_delete_unknown_test.go).
//
// By contrast, an active sender, a crashed sender that died after durably
// marking Sent=true, an accepted asynchronous DELETE without an operation ID
// (deleteAcceptedNoOp), a tracked DeleteOperation, or deleteSucceededMarker
// NEVER sends a second DELETE while active/within its wait window.
const (
	deleteReturnedUnknown = "returned_unknown"
	deleteAcceptedNoOp    = "accepted_no_op"
	deleteSucceededMarker = "succeeded"
)

var standaloneReceiptUpdateTimeout = engine.PreviewLookupTimeout

func (r *Registry) deletionReceipts(ctx context.Context, create string) []networkDeletion {
	root, ok := r.stateDir()
	if !ok || ctx.Err() != nil {
		return nil
	}
	dirs := []string{MadeDir(root)}
	if create == "snat_create" {
		dirs = append(dirs, readyGatewayDir(root))
	}
	var receipts []networkDeletion
	var eng *engine.Engine
	for _, dir := range dirs {
		entries, err := readReceiptDir(ctx, dir)
		if err != nil {
			continue
		}
		for _, e := range entries {
			if ctx.Err() != nil {
				return nil
			}
			if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
				continue
			}
			data, err := config.ReadFileNoFollowLimit(filepath.Join(dir, e.Name()), maxReceiptFileBytes)
			var mc madeCall
			if err != nil || json.Unmarshal(data, &mc) != nil || mc.Tool != create || mc.ProjectID == "" || !r.admitRecordProject(mc.ProjectID) {
				continue
			}
			if e.Name() != networkMadeKey(mc) {
				continue
			}
			if eng == nil {
				eng, err = r.engineFor(ctx, nil)
				if err != nil || eng == nil {
					return nil
				}
			}
			if projectscope.Canonical(mc.ProjectID) != projectscope.Canonical(eng.Config.ProjectID) || mc.KeyFingerprint == "" || !mc.sameNetworkMaker(ctx, eng) {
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

func (d networkDeletion) previouslySeen(ctx context.Context, id string) bool {
	mc := d.made
	if mc.ID != id || id == "" {
		return false
	}
	if mc.DeleteStartedAt != 0 || mc.DeleteOperation != "" {
		// A completed create can predate an outstanding DELETE. Its old
		// observation must not release the active sender's receipt.
		return mc.ownsDelete(ctx, d.eng) && (mc.DeleteOperation != "" || d.finishedDeleteSend(ctx))
	}
	if d.observed {
		return true
	}
	return len(mc.CreateDoneMAC) > 0 && hmac.Equal(mc.CreateDoneMAC, mc.createDoneMAC(d.eng)) && clock.Since(time.Unix(0, mc.CreateDoneAt)) > madeListGrace
}

// A signed sender ID is published before the write. If the process died,
// require both its durable sent mark and release of its owner lock.
func (d networkDeletion) finishedDeleteSend(ctx context.Context) bool {
	if ctx != nil && ctx.Err() != nil {
		return false
	}
	mc := d.made
	switch mc.DeleteSender {
	case deleteReturnedUnknown, deleteAcceptedNoOp, deleteSucceededMarker:
		return true
	case "":
		return false
	}
	if d.senderOwnsLock() {
		return false
	}
	records, err := intent.ReadRecordsContext(ctx, d.intentDir, func(project string) bool {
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

// deadSentDeletePending reports whether a previous DELETE sender with an
// intent ID exited after durably marking Sent=true without finishing into
// deleteReturnedUnknown, deleteAcceptedNoOp, or deleteSucceededMarker (for
// example, a process crash mid-request), within the deletePending window.
func (d networkDeletion) deadSentDeletePending(ctx context.Context) bool {
	mc := d.made
	switch mc.DeleteSender {
	case "", deleteReturnedUnknown, deleteAcceptedNoOp, deleteSucceededMarker:
		return false
	}
	if mc.deleteWaitExpired(deletePending) {
		return false
	}
	return d.finishedDeleteSend(ctx)
}

func (d *networkDeletion) replace(ctx context.Context, next *madeCall) bool {
	if deleteReceiptModeOf(ctx) == deleteReceiptReadOnly {
		return false
	}
	mc := d.made
	scope := d.lockScope
	if scope == "" {
		if d.standalone {
			scope = standaloneDeleteLockScope(filepath.Base(d.file))
		} else {
			scope = networkLockScope(mc.Tool, projectscope.Canonical(mc.ProjectID), mc.Target)
		}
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
	current, err := config.ReadFileNoFollowLimit(d.file, maxReceiptFileBytes)
	if err != nil || !bytes.Equal(current, d.before) {
		return false
	}
	if next == nil {
		if d.standalone {
			if _, ok := bumpStandaloneDeleteGenLocked(d.intentDir, filepath.Base(d.file)); !ok {
				return false
			}
		}
		forgetMadeOf(d.intentDir, d.file)
		if _, err := os.Lstat(d.file); !os.IsNotExist(err) {
			return false
		}
		d.before = nil
		d.made = madeCall{}
		return true
	}
	data, err := json.Marshal(next)
	if err != nil {
		return false
	}
	if d.standalone {
		if _, ok := bumpStandaloneDeleteGenLocked(d.intentDir, filepath.Base(d.file)); !ok {
			return false
		}
	}
	if config.WriteFileAtomic(d.file, data, 0600) != nil {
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
func (d *networkDeletion) bindDelete(ctx context.Context, r *Registry, id, op string) bool {
	op = strings.TrimSpace(op)
	mc := d.made
	// A fresh DELETE proves only its own operation. Do not sign an
	// inherited create ID with the new key without a live binding.
	if mc.OperationID != "" && mc.KeyFingerprint != makerFingerprint(d.eng) {
		if _, ok := r.recoveredOwner(ctx, mc, d.eng, mc.OperationID); !ok || !sameResourceID(mc.ID, id) {
			mc.OperationID, mc.CreateDoneAt = "", 0
		}
	}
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
	mc.DeleteOperation = op
	mc.signReceipt(ctx, d.eng)
	return len(mc.DeleteMAC) > 0 && d.replace(ctx, &mc)
}

// An intent's owner lock ends with its call or process. Older receipts did
// not record the intent ID, so look for a live delete of the same object.
func (d *networkDeletion) senderActive(ctx context.Context, r *Registry, tool string, args map[string]any) bool {
	mc := d.made
	switch mc.DeleteSender {
	case deleteReturnedUnknown, deleteAcceptedNoOp, deleteSucceededMarker:
		return false
	case "":
		// Check older receipts below.
	default:
		return d.senderOwnsLock()
	}
	inFlight, err := intent.ReadRecordsContext(ctx, d.intentDir, func(project string) bool {
		return project == "" || projectscope.Canonical(project) == projectscope.Canonical(mc.ProjectID)
	})
	if err != nil {
		return true
	}
	own, _ := ctx.Value(callRecordsKey{}).(*callRecords)
	_, target := r.intentResource(tool, args)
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
	switch sender {
	case "", deleteReturnedUnknown, deleteAcceptedNoOp, deleteSucceededMarker:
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

// standaloneDeleteScope proves the route's owning project strictly from the
// already-read routeDeletionView.parent (verifying VPC ID and project
// admission) rather than trusting a mutable default project in config.
func (r *Registry) standaloneDeleteScope(ctx context.Context, args map[string]any) (*engine.Engine, string, error) {
	vpcID := strings.TrimSpace(stringArg(args, "vpc_id"))
	if vpcID == "" {
		return nil, "", clierrors.New(clierrors.CodeAPIError,
			i18n.T("cannot verify VPC owner for route deletion: missing vpc_id", "не удалось подтвердить владельца VPC для удаления маршрута: нет vpc_id"), "")
	}
	cli, err := r.vpcClient(ctx)
	if err != nil {
		return nil, "", err
	}
	view, err := routeDeletionView(ctx, cli, vpcID)
	if err != nil {
		return nil, "", err
	}
	if projectscope.Canonical(stringArg(view.parent, "id")) != projectscope.Canonical(vpcID) {
		return nil, "", clierrors.New(clierrors.CodeAPIError,
			i18n.T("VPC response ID does not match the requested vpc_id; refusing to send DELETE without verified ownership",
				"ID в ответе VPC не совпал с запрошенным vpc_id; отправка DELETE остановлена без подтверждения владельца"), "")
	}
	projectID := projectscope.Canonical(strings.TrimSpace(projectField(view.parent)))
	if projectID == "" {
		return nil, "", clierrors.New(clierrors.CodeAPIError,
			i18n.T("VPC response does not name its owning projectId; refusing to send DELETE without verified ownership",
				"ответ VPC не называет проект-владелец projectId; отправка DELETE остановлена без подтверждения владельца"), "")
	}
	if callerProj := projectscope.Canonical(strings.TrimSpace(callProject(ctx))); callerProj != "" && callerProj != projectID {
		return nil, "", clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("VPC belongs to a different project than the admitted call project",
				"VPC принадлежит другому проекту, нежели допущенный проект вызова"), "")
	}
	if !r.admitRecordProject(projectID) {
		return nil, "", clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("VPC owning project is not admitted by this server",
				"проект-владелец VPC не допущен этим сервером"), "")
	}
	eng, err := r.engineFor(withCallProject(ctx, projectID), nil)
	if err != nil || eng == nil {
		if err == nil {
			err = clierrors.ProjectRequired()
		}
		return nil, "", err
	}
	return eng, projectID, nil
}

func (r *Registry) newStandaloneDeleteReceipt(ctx context.Context, eng *engine.Engine, projectID, create, target, id, sender, op string) madeCall {
	cleanOp, _ := validCloudUUID(op)
	mc := madeCall{
		Tool:            create,
		Target:          target,
		ProjectID:       projectID,
		Key:             receiptMaker(ctx, eng),
		KeyFingerprint:  makerFingerprint(eng),
		ID:              id,
		DeleteOperation: cleanOp,
		DeleteStartedAt: clock.Now().UnixNano(),
		DeleteSender:    sender,
	}
	mc.DeleteMAC = mc.deleteMAC(eng)
	return mc
}

func (r *Registry) standaloneDeletionReceipts(ctx context.Context, create string) []networkDeletion {
	if create != "vpc_route_create" || ctx.Err() != nil {
		return nil
	}
	root, ok := r.stateDir()
	if !ok {
		return nil
	}
	dir := networkDeleteDir(root)
	entries, err := readReceiptDir(ctx, dir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	var receipts []networkDeletion
	for _, e := range entries {
		if ctx.Err() != nil {
			return nil
		}
		if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		file := filepath.Join(dir, e.Name())
		data, err := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
		var mc madeCall
		if err != nil || json.Unmarshal(data, &mc) != nil ||
			mc.Tool != create || mc.ProjectID == "" || mc.ID == "" || mc.Target == "" ||
			strings.TrimSpace(mc.DeleteOperation) == "" ||
			e.Name() != standaloneDeleteKey(mc.Tool, mc.ProjectID, mc.Target, mc.ID) ||
			!r.admitRecordProject(mc.ProjectID) {
			continue
		}
		mcProject := projectscope.Canonical(mc.ProjectID)
		if r.projectBound {
			if cp := projectscope.Canonical(strings.TrimSpace(callProject(ctx))); cp != "" && cp != mcProject {
				continue
			}
		}
		eng, err := r.engineFor(withCallProject(ctx, mcProject), nil)
		if err != nil || eng == nil {
			continue
		}
		if _, ok := r.recoveredOwner(ctx, mc, eng, mc.DeleteOperation); !ok || len(mc.DeleteMAC) == 0 {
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

func (r *Registry) loadStandaloneDeleteReadOnly(ctx context.Context, root string, rooted bool, eng *engine.Engine, projectID, create, target, id string) (madeCall, []byte, bool, error) {
	return r.loadStandaloneDeleteWithPolicy(ctx, root, rooted, eng, projectID, create, target, id, true)
}

func (r *Registry) loadStandaloneDeleteWithPolicy(ctx context.Context, root string, rooted bool, eng *engine.Engine, projectID, create, target, id string, readOnly bool) (madeCall, []byte, bool, error) {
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
	fileKey := standaloneDeleteKey(create, projectID, target, id)
	file := filepath.Join(dir, fileKey)
	data, err := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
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
		!mc.ownsDelete(ctx, eng) {
		return madeCall{}, nil, false, errors.New(i18n.T("delete receipt does not match this key or route", "квитанция удаления не соответствует этому ключу или маршруту"))
	}
	if mc.DeleteSender == deleteSucceededMarker {
		if mc.deleteWaitExpired(deletePending) {
			if !readOnly {
				r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, data)
			}
			return madeCall{}, nil, false, nil
		}
		return mc, data, true, nil
	}
	if strings.TrimSpace(mc.DeleteOperation) != "" {
		return mc, data, true, nil
	}
	switch mc.DeleteSender {
	case deleteAcceptedNoOp, deleteReturnedUnknown:
		if mc.deleteWaitExpired(deletePending) {
			if !readOnly {
				r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, data)
			}
			return madeCall{}, nil, false, nil
		}
		return mc, data, true, nil
	case "":
		return madeCall{}, nil, false, nil
	default:
		if standaloneSenderActive(intent.Dir(root), mc.DeleteSender) {
			return mc, data, true, nil
		}
		if mc.deleteWaitExpired(deletePending) {
			if !readOnly {
				r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, data)
			}
			return madeCall{}, nil, false, nil
		}
		// Only retire an inactive sender's reservation when its intent proves
		// that no write was sent. If the sender sent a write, died after
		// marking sent, or failed to update this file, keep the receipt active.
		if !strings.HasPrefix(mc.DeleteSender, "standalone-") {
			records, readErr := intent.ReadRecordsContext(ctx, intent.Dir(root), func(project string) bool {
				return project == "" || projectscope.Canonical(project) == projectscope.Canonical(mc.ProjectID)
			})
			if readErr != nil {
				return madeCall{}, nil, false, readErr
			}
			for _, in := range records {
				if in.ID == mc.DeleteSender {
					if in.Counts && !in.Sent && !in.InFlight() && !in.Ended {
						if !readOnly {
							r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, data)
						}
						return madeCall{}, nil, false, nil
					}
					break
				}
			}
		}
		return mc, data, true, nil
	}
}

func (r *Registry) writeStandaloneDeleteLocked(root string, rooted bool, fileKey string, mc madeCall) ([]byte, error) {
	if !rooted {
		return nil, nil
	}
	if mc.ID == "" || mc.ProjectID == "" || mc.Key == nil || len(mc.DeleteMAC) == 0 || !r.admitRecordProject(mc.ProjectID) {
		return nil, errors.New(i18n.T("cannot sign delete receipt", "не удалось подписать квитанцию удаления"))
	}
	dir := networkDeleteDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf(i18n.T("%s is not a directory", "%s не является каталогом"), dir)
	}
	data, err := json.Marshal(mc)
	if err != nil {
		return nil, err
	}
	if _, ok := bumpStandaloneDeleteGenLocked(intent.Dir(root), fileKey); !ok {
		return nil, errors.New(i18n.T("cannot update delete receipt generation", "не удалось обновить поколение квитанции удаления"))
	}
	if err := config.WriteFileAtomic(filepath.Join(dir, fileKey), data, 0o600); err != nil {
		return nil, err
	}
	return data, nil
}

func (r *Registry) writeStandaloneDeleteIfMatchLocked(root string, rooted bool, fileKey string, expected []byte, mc madeCall) ([]byte, error) {
	if !rooted {
		return nil, nil
	}
	file := filepath.Join(networkDeleteDir(root), fileKey)
	curData, err := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(curData, expected) {
		return nil, errors.New(i18n.T("delete receipt was replaced concurrently", "квитанция удаления была изменена параллельно"))
	}
	return r.writeStandaloneDeleteLocked(root, rooted, fileKey, mc)
}

func (r *Registry) removeStandaloneDeleteIfMatchLocked(root string, rooted bool, fileKey string, expected []byte) bool {
	if !rooted || fileKey == "" || len(expected) == 0 {
		return false
	}
	file := filepath.Join(networkDeleteDir(root), fileKey)
	curData, err := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
	if err != nil || !bytes.Equal(curData, expected) {
		return false
	}
	if _, ok := bumpStandaloneDeleteGenLocked(intent.Dir(root), fileKey); !ok {
		return false
	}
	forgetMadeOf(intent.Dir(root), file)
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		return false
	}
	return true
}

func (r *Registry) removeStandaloneDeleteIfDigestLocked(root string, rooted bool, fileKey string, expected [32]byte) bool {
	if !rooted || fileKey == "" {
		return false
	}
	file := filepath.Join(networkDeleteDir(root), fileKey)
	curData, err := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
	if err != nil || sha256.Sum256(curData) != expected {
		return false
	}
	if _, ok := bumpStandaloneDeleteGenLocked(intent.Dir(root), fileKey); !ok {
		return false
	}
	forgetMadeOf(intent.Dir(root), file)
	if _, err := os.Lstat(file); !os.IsNotExist(err) {
		return false
	}
	return true
}

// recordStandaloneDeleteSucceeded persists a signed deleteSucceededMarker
// receipt in deleting/ for a completed delete operation without overwriting an
// active in-flight delete or a newer delete generation.
func (r *Registry) recordStandaloneDeleteSucceeded(ctx context.Context, eng *engine.Engine, projectID, create, target, id, opID string) bool {
	root, rooted := r.stateDir()
	if !rooted || eng == nil || id == "" || target == "" || projectID == "" || !r.admitRecordProject(projectID) {
		return false
	}
	fileKey := standaloneDeleteKey(create, projectID, target, id)
	flightKey := fileKey + "\x00" + makerFingerprint(eng)
	lockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), standaloneReceiptUpdateTimeout)
	lock, err := intent.LockCreate(lockCtx, intent.Dir(root), standaloneDeleteLockScope(fileKey))
	cancel()
	if err != nil {
		return false
	}
	defer lock.Close()
	r.standaloneDeleteMu.Lock()
	defer r.standaloneDeleteMu.Unlock()
	if _, active := r.standaloneDeletes[flightKey]; active {
		return false
	}
	file := filepath.Join(networkDeleteDir(root), fileKey)
	curData, readErr := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
	doneMC := r.newStandaloneDeleteReceipt(ctx, eng, projectID, create, target, id, deleteSucceededMarker, opID)
	if errors.Is(readErr, os.ErrNotExist) {
		_, writeErr := r.writeStandaloneDeleteLocked(root, rooted, fileKey, doneMC)
		return writeErr == nil
	}
	if readErr != nil {
		return false
	}
	var cur madeCall
	if json.Unmarshal(curData, &cur) != nil {
		return false
	}
	if cur.Tool != create || cur.ID != id || cur.Target != target ||
		projectscope.Canonical(cur.ProjectID) != projectscope.Canonical(projectID) ||
		!cur.ownsDelete(ctx, eng) {
		return false
	}
	if cur.DeleteSender == deleteSucceededMarker {
		return true
	}
	if strings.TrimSpace(cur.DeleteOperation) == strings.TrimSpace(opID) {
		_, writeErr := r.writeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, curData, doneMC)
		return writeErr == nil
	}
	return false
}

func (r *Registry) removeStandaloneDeleteIfSnapshot(ctx context.Context, root string, rooted bool, fileKey, flightKey string, snapshot []byte) {
	if !rooted || fileKey == "" || len(snapshot) == 0 {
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
	r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, snapshot)
}

func deleteSucceededAnswer(eng *engine.Engine, mc madeCall, id string) string {
	out := map[string]any{
		"status":   "deleted",
		"route_id": id,
		"note": i18n.T(
			"The earlier delete operation for this route already succeeded; the route list may still lag, so no second DELETE was sent.",
			"Предыдущая операция удаления этого маршрута уже завершилась успешно; список маршрутов может ещё отставать, поэтому повторный DELETE не отправлен.",
		),
	}
	// A matching service account after key rotation does not authenticate
	// the operation ID in a local receipt.
	if op, ok := validCloudUUID(mc.DeleteOperation); ok && mc.deleting(eng) {
		out["operation_id"] = op
	}
	return toJSON(out)
}

// snapshotStandaloneTargetBeforePlan captures the SHA-256 digest of any
// standalone deleting/ receipt matching the single target (create, target, id)
// BEFORE plan reads the cloud list. When the call project is already known,
// only that single file is read; otherwise entries are scanned without keeping
// unrelated files' contents in memory.
func (r *Registry) snapshotStandaloneTargetBeforePlan(ctx context.Context, create, target, id string) (map[string][32]byte, error) {
	root, rooted := r.stateDir()
	if !rooted || id == "" || target == "" {
		return nil, nil
	}
	if ctx != nil && ctx.Err() != nil {
		return nil, ctx.Err()
	}
	dir := networkDeleteDir(root)
	if callerProj := projectscope.Canonical(strings.TrimSpace(callProject(ctx))); callerProj != "" {
		info, err := os.Lstat(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, err
		}
		if !info.IsDir() {
			return nil, fmt.Errorf(i18n.T("%s is not a directory", "%s не является каталогом"), dir)
		}
		fileKey := standaloneDeleteKey(create, callerProj, target, id)
		data, err := config.ReadFileNoFollowLimit(filepath.Join(dir, fileKey), maxReceiptFileBytes)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil
			}
			return nil, nil
		}
		return map[string][32]byte{fileKey: sha256.Sum256(data)}, nil
	}
	entries, err := readReceiptDir(ctx, dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, err
	}
	if len(entries) == 0 {
		return nil, nil
	}
	var snaps map[string][32]byte
	for _, e := range entries {
		if ctx != nil && ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		data, err := config.ReadFileNoFollowLimit(filepath.Join(dir, e.Name()), maxReceiptFileBytes)
		if err != nil {
			continue
		}
		var mc madeCall
		if json.Unmarshal(data, &mc) != nil {
			continue
		}
		if mc.Tool != create || mc.Target != target || mc.ID != id ||
			mc.ProjectID == "" || e.Name() != standaloneDeleteKey(mc.Tool, mc.ProjectID, mc.Target, mc.ID) {
			continue
		}
		if snaps == nil {
			snaps = make(map[string][32]byte, 1)
		}
		snaps[e.Name()] = sha256.Sum256(data)
	}
	return snaps, nil
}

func (r *Registry) clearStandaloneDelete(ctx context.Context, eng *engine.Engine, projectID, create, target, id string, prePlanSnapshots map[string][32]byte, prePlanDirErr error) (*Plan, bool) {
	root, rooted := r.stateDir()
	if !rooted || id == "" || eng == nil || projectID == "" || !r.admitRecordProject(projectID) {
		return nil, false
	}
	fileKey := standaloneDeleteKey(create, projectID, target, id)
	flightKey := fileKey + "\x00" + makerFingerprint(eng)
	lockScope := standaloneDeleteLockScope(fileKey)
	file := filepath.Join(networkDeleteDir(root), fileKey)

	// Fast in-memory check before touching the filesystem or creating a lock file.
	r.standaloneDeleteMu.Lock()
	if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, eng) {
		mc := active.mc
		r.standaloneDeleteMu.Unlock()
		return answered(r.deleteProgress(ctx, mc, "", "deleting"), false), true
	}
	r.standaloneDeleteMu.Unlock()

	if prePlanDirErr != nil {
		return answered(errResult(fmt.Errorf(i18n.T("cannot check delete receipt directory: %w", "не удалось проверить каталог квитанций удаления: %w"), prePlanDirErr)), true), true
	}

	// Avoid creating permanent create-*.lock files when no receipt file exists.
	if info, err := os.Lstat(networkDeleteDir(root)); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
		return answered(errResult(fmt.Errorf(i18n.T("cannot check delete receipt directory: %w", "не удалось проверить каталог квитанций удаления: %w"), err)), true), true
	} else if !info.IsDir() {
		return answered(errResult(fmt.Errorf(i18n.T("%s is not a directory", "%s не является каталогом"), networkDeleteDir(root))), true), true
	}
	if _, err := os.Lstat(file); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false
		}
		return answered(errResult(fmt.Errorf(i18n.T("cannot check delete receipt: %w", "не удалось проверить квитанцию удаления: %w"), err)), true), true
	}

	readOnly := deleteReceiptReadOnlyInPreview(ctx, true)
	var lock *os.File
	if !readOnly {
		var err error
		lock, err = intent.LockCreate(ctx, intent.Dir(root), lockScope)
		if err != nil {
			return answered(errResult(fmt.Errorf(i18n.T("cannot lock route deletion receipt: %w", "не удалось заблокировать квитанцию удаления маршрута: %w"), err)), true), true
		}
	}
	unlock := func() {
		r.standaloneDeleteMu.Unlock()
		if lock != nil {
			_ = lock.Close()
			lock = nil
		}
	}
	r.standaloneDeleteMu.Lock()
	if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, eng) {
		mc := active.mc
		unlock()
		return answered(r.deleteProgress(ctx, mc, "", "deleting"), false), true
	}
	mc, snapshot, active, loadErr := r.loadStandaloneDeleteWithPolicy(ctx, root, rooted, eng, projectID, create, target, id, readOnly)
	if loadErr != nil {
		unlock()
		return answered(errResult(fmt.Errorf(i18n.T("cannot read delete receipt: %w", "не удалось прочитать квитанцию удаления: %w"), loadErr)), true), true
	}
	if !active {
		unlock()
		return nil, false
	}
	preDigest, existedBeforePlan := prePlanSnapshots[fileKey]
	matchesPrePlan := existedBeforePlan && sha256.Sum256(snapshot) == preDigest
	if mc.DeleteSender == deleteSucceededMarker {
		if matchesPrePlan && !readOnly {
			r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, snapshot)
		}
		unlock()
		return nil, false
	}
	if _, hasUUIDOp := validCloudUUID(mc.DeleteOperation); !hasUUIDOp {
		if standaloneSenderActive(intent.Dir(root), mc.DeleteSender) {
			unlock()
			return answered(r.deleteProgress(ctx, mc, "", "deleting"), false), true
		}
		if matchesPrePlan {
			if !readOnly {
				r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, snapshot)
			}
			unlock()
			return nil, false
		}
		unlock()
		return answered(r.deleteProgress(ctx, mc, "", "deleting"), false), true
	}
	unlock()

	switch state := r.readDeleteOperation(ctx, mc); state {
	case deletePending, deleteUnreadable:
		return answered(r.deleteProgress(ctx, mc, "", "deleting"), false), true
	case deleteMissing:
		if !mc.deleteWaitExpired(state) {
			return answered(r.deleteProgress(ctx, mc, "", "deleting"), false), true
		}
	case deleteSucceeded, deleteRefused:
	}

	// Only retire a receipt that already existed unchanged before the pre-plan
	// list read began; a newer receipt written concurrently must survive.
	if matchesPrePlan && !readOnly {
		r.removeStandaloneDeleteIfSnapshot(ctx, root, rooted, fileKey, flightKey, snapshot)
	}
	return nil, false
}

type standaloneRouteSnapshot struct {
	fileKey string
	digest  [32]byte
	mc      madeCall
	eng     *engine.Engine
}

// snapshotStandaloneRouteDeletes captures candidate standalone vpc_route_delete
// receipts BEFORE vpc_routes reads the list so an older empty list can never
// retire a newer receipt written while the GET was in flight.
func (r *Registry) snapshotStandaloneRouteDeletes(ctx context.Context, vpcID string) []standaloneRouteSnapshot {
	if r.readOnly || ctx.Err() != nil {
		return nil
	}
	root, rooted := r.stateDir()
	if !rooted {
		return nil
	}
	dir := networkDeleteDir(root)
	entries, err := readReceiptDir(ctx, dir)
	if err != nil || len(entries) == 0 {
		return nil
	}
	target := "vpc_id=" + projectscope.Canonical(vpcID)
	callerProj := projectscope.Canonical(strings.TrimSpace(callProject(ctx)))
	var candidates []standaloneRouteSnapshot
	for _, e := range entries {
		if ctx.Err() != nil {
			return nil
		}
		if !madeName.MatchString(e.Name()) || !e.Type().IsRegular() {
			continue
		}
		file := filepath.Join(dir, e.Name())
		data, err := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
		var mc madeCall
		if err != nil || json.Unmarshal(data, &mc) != nil {
			continue
		}
		if mc.Tool != "vpc_route_create" || mc.Target != target || mc.ID == "" ||
			e.Name() != standaloneDeleteKey(mc.Tool, mc.ProjectID, mc.Target, mc.ID) ||
			!r.admitRecordProject(mc.ProjectID) {
			continue
		}
		if r.projectBound && callerProj != "" && projectscope.Canonical(mc.ProjectID) != callerProj {
			continue
		}
		// Never retire an active in-flight sender or an operation-tracked
		// receipt whose operation has not succeeded yet.
		_, hasUUIDOp := validCloudUUID(mc.DeleteOperation)
		retireable := mc.DeleteSender == deleteSucceededMarker ||
			(!hasUUIDOp &&
				(mc.DeleteSender != "" || strings.TrimSpace(mc.DeleteOperation) != "") &&
				!standaloneSenderActive(intent.Dir(root), mc.DeleteSender))
		if !retireable {
			continue
		}
		eng, err := r.engineFor(withCallProject(ctx, projectscope.Canonical(mc.ProjectID)), nil)
		if err != nil || eng == nil {
			continue
		}
		// A local marker can have no operation at all. The fresh routes
		// inventory is its proof of absence, not permission to poll an ID.
		if !mc.ownsDelete(ctx, eng) {
			continue
		}
		candidates = append(candidates, standaloneRouteSnapshot{
			fileKey: e.Name(),
			digest:  sha256.Sum256(data),
			mc:      mc,
			eng:     eng,
		})
	}
	return candidates
}

// reconcileStandaloneRouteDeletes retires pre-GET candidate standalone
// vpc_route_delete receipts once vpc_routes proves the route is absent and
// the file under lock still matches the exact pre-GET snapshot.
func (r *Registry) reconcileStandaloneRouteDeletes(ctx context.Context, vpcID string, items []map[string]any, candidates []standaloneRouteSnapshot) {
	if r.readOnly || len(candidates) == 0 || ctx.Err() != nil {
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
	for _, cand := range candidates {
		if ctx.Err() != nil {
			return
		}
		if live[cand.mc.ID] {
			continue
		}
		flightKey := cand.fileKey + "\x00" + makerFingerprint(cand.eng)
		lock, err := intent.LockCreate(ctx, intent.Dir(root), standaloneDeleteLockScope(cand.fileKey))
		if err != nil {
			continue
		}
		r.standaloneDeleteMu.Lock()
		if _, active := r.standaloneDeletes[flightKey]; !active {
			r.removeStandaloneDeleteIfDigestLocked(root, rooted, cand.fileKey, cand.digest)
		}
		r.standaloneDeleteMu.Unlock()
		_ = lock.Close()
	}
}

// A completed deletion can release the matching creation. An asynchronous
// acknowledgment binds its operation to the observed ID for a later poll.
func (r *Registry) networkDeletePlan(create string, plan Planner) Planner {
	return func(ctx context.Context, args map[string]any) (*Plan, error) {
		receipts := r.deletionReceipts(ctx, create)
		tool := decls[create].Created.delete
		standalone := tool == "vpc_route_delete"
		id := stringArg(args, decls[tool].Delete.arg)
		standaloneTarget := ""
		var prePlanSnapshots map[string][32]byte
		var prePlanDirErr error
		var prePlanGens map[string]uint64
		var hasPrePlanGens bool
		if standalone {
			standaloneTarget = "vpc_id=" + projectscope.Canonical(stringArg(args, "vpc_id"))
			prePlanSnapshots, prePlanDirErr = r.snapshotStandaloneTargetBeforePlan(ctx, create, standaloneTarget, id)
			prePlanGens, hasPrePlanGens = r.standaloneDeleteGensForCall(ctx)
		}
		p, err := plan(ctx, args)
		if err != nil {
			return p, err
		}
		if len(receipts) == 0 && !standalone {
			return r.wrapSNATIntentSettlement(create, args, p), nil
		}
		async := receiptOperation(create) != ""
		var standaloneEng *engine.Engine
		var standaloneProject string
		var standaloneScopeErr error
		if standalone {
			standaloneEng, standaloneProject, standaloneScopeErr = r.standaloneDeleteScope(ctx, args)
		}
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
				if len(d.before) == 0 || d.made.ID != "" && d.made.ID != id || gone && !d.previouslySeen(ctx, id) {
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
			if strings.TrimSpace(previous.DeleteOperation) == "" && previous.DeleteStartedAt != 0 {
				if !previous.ownsDelete(ctx, d.eng) {
					if priorAnswer != "" {
						return "", false, false
					}
					return safeRetryStop(false), true, true
				}
				if d.senderActive(ctx, r, tool, args) ||
					(previous.DeleteSender == deleteAcceptedNoOp && !previous.deleteWaitExpired(deletePending)) ||
					d.deadSentDeletePending(ctx) {
					if priorAnswer != "" {
						return r.deleteProgressWithAnswer(ctx, previous, id, "deleting", priorAnswer), false, true
					}
					return r.deleteProgress(ctx, previous, id, "deleting"), false, true
				}
				return "", false, false
			}
			// A repeated delete keeps the original operation available across
			// restarts, including while its first HTTP response is in flight.
			if strings.TrimSpace(previous.DeleteOperation) != "" {
				if !previous.ownsDelete(ctx, d.eng) {
					if priorAnswer != "" {
						return "", false, false
					}
					return safeRetryStop(false), true, true
				}
				state := r.readDeleteOperation(ctx, previous)
				if state != deleteRefused && !(state == deleteMissing && previous.deleteWaitExpired(state)) {
					if priorAnswer != "" {
						return r.deleteProgressWithAnswer(ctx, previous, id, "deleting", priorAnswer), false, true
					}
					return r.deleteProgress(ctx, previous, id, "deleting"), false, true
				}
				if deleteReceiptReadOnlyInPreview(ctx, priorAnswer != "") {
					d.made = previous.withoutDelete()
					return "", false, false
				}
				previous = previous.withoutDelete()
				if !d.replace(ctx, &previous) && priorAnswer == "" {
					return safeRetryStop(false), true, true
				}
			}
			return "", false, false
		}
		resolveStandalonePending := func(ctx context.Context, priorAnswer string, readOnly bool) (string, bool, bool) {
			if !standalone || standaloneScopeErr != nil || standaloneEng == nil {
				return "", false, false
			}
			root, rooted := r.stateDir()
			fileKey := standaloneDeleteKey(create, standaloneProject, standaloneTarget, id)
			flightKey := fileKey + "\x00" + makerFingerprint(standaloneEng)
			r.standaloneDeleteMu.Lock()
			if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, standaloneEng) {
				mc := active.mc
				r.standaloneDeleteMu.Unlock()
				if priorAnswer != "" {
					return r.deleteProgressWithAnswer(ctx, mc, id, "deleting", priorAnswer), false, true
				}
				return r.deleteProgress(ctx, mc, id, "deleting"), false, true
			}
			r.standaloneDeleteMu.Unlock()
			if !rooted {
				return "", false, false
			}
			mc, snapshot, active, loadErr := r.loadStandaloneDeleteReadOnly(ctx, root, rooted, standaloneEng, standaloneProject, create, standaloneTarget, id)
			if loadErr != nil || !active {
				return "", false, false
			}
			if mc.DeleteSender == deleteSucceededMarker {
				if priorAnswer != "" {
					return "", false, false
				}
				return deleteSucceededAnswer(standaloneEng, mc, id), false, true
			}
			if strings.TrimSpace(mc.DeleteOperation) == "" && mc.DeleteSender == deleteReturnedUnknown {
				return "", false, false
			}
			if _, hasUUIDOp := validCloudUUID(mc.DeleteOperation); !hasUUIDOp {
				if priorAnswer != "" {
					return r.deleteProgressWithAnswer(ctx, mc, id, "deleting", priorAnswer), false, true
				}
				return r.deleteProgress(ctx, mc, id, "deleting"), false, true
			}
			state := r.readDeleteOperation(ctx, mc)
			if state != deleteRefused && !(state == deleteMissing && mc.deleteWaitExpired(state)) {
				if state == deleteSucceeded && priorAnswer == "" {
					return deleteSucceededAnswer(standaloneEng, mc, id), false, true
				}
				if priorAnswer != "" {
					return r.deleteProgressWithAnswer(ctx, mc, id, "deleting", priorAnswer), false, true
				}
				return r.deleteProgress(ctx, mc, id, "deleting"), false, true
			}
			if !readOnly {
				r.removeStandaloneDeleteIfSnapshot(ctx, root, rooted, fileKey, flightKey, snapshot)
			}
			return "", false, false
		}
		if p.Execute == nil {
			if !p.answerErr {
				switch answerStatus(p.answer) {
				case "already_deleted":
					for i := range receipts {
						d := &receipts[i]
						if d.made.ID == id && d.made.DeleteStartedAt != 0 && d.made.ownsDelete(ctx, d.eng) && d.senderActive(ctx, r, tool, args) {
							return answered(r.deleteProgress(ctx, d.made, "", "deleting"), false), nil
						}
					}
					if d, _ := match(ctx, true); d != nil {
						if _, hasUUIDOp := validCloudUUID(d.made.DeleteOperation); hasUUIDOp {
							if !d.made.ownsDelete(ctx, d.eng) {
								return p, nil
							}
							switch state := r.readDeleteOperation(ctx, d.made); state {
							case deleteRefused:
								if !deleteReceiptReadOnlyInPreview(ctx, true) {
									previous := d.made.withoutDelete()
									d.replace(ctx, &previous)
								}
								return p, nil
							case deletePending, deleteUnreadable:
								return answered(r.deleteProgress(ctx, d.made, "", "deleting"), false), nil
							case deleteMissing:
								if !d.made.deleteWaitExpired(state) {
									return answered(r.deleteProgress(ctx, d.made, "", "deleting"), false), nil
								}
							}
						}
						if !deleteReceiptReadOnlyInPreview(ctx, true) && d.replace(ctx, nil) {
							retireReceipt(d)
						}
					}
					if standalone {
						if standaloneScopeErr == nil {
							if pending, ok := r.clearStandaloneDelete(ctx, standaloneEng, standaloneProject, create, standaloneTarget, id, prePlanSnapshots, prePlanDirErr); ok {
								return pending, nil
							}
						} else if prePlanDirErr != nil {
							return answered(errResult(fmt.Errorf(i18n.T("cannot check delete receipt directory: %w", "не удалось проверить каталог квитанций удаления: %w"), prePlanDirErr)), true), nil
						} else if len(prePlanSnapshots) > 0 {
							return answered(errResult(standaloneScopeErr), true), nil
						}
					}
				case "deleting":
					if async {
						if d, _ := match(ctx, false); d != nil {
							if ans, isErr, handled := resolvePending(ctx, d, p.answer); handled {
								return answered(ans, isErr), nil
							}
						}
						if ans, isErr, handled := resolveStandalonePending(ctx, p.answer, deleteReceiptReadOnlyInPreview(ctx, true)); handled {
							return answered(ans, isErr), nil
						}
					}
				}
			}
			return p, nil
		}
		if async {
			if hasPendingDelete(receipts) {
				d, ambiguous := match(ctx, false)
				if ambiguous {
					return nil, pendingDeleteAmbiguousErr()
				}
				if d != nil && deleteReceiptModeOf(ctx) != deleteReceiptWritable {
					if ans, isErr, handled := resolvePending(ctx, d, ""); handled {
						return answered(ans, isErr), nil
					}
				}
			}
			if standalone && deleteReceiptModeOf(ctx) != deleteReceiptWritable {
				if ans, isErr, handled := resolveStandalonePending(ctx, "", true); handled {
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
			if standalone {
				if standaloneScopeErr != nil {
					return errResult(standaloneScopeErr), true
				}
				fileKey := standaloneDeleteKey(create, standaloneProject, standaloneTarget, id)
				flightKey := fileKey + "\x00" + makerFingerprint(standaloneEng)
				root, rooted := r.stateDir()
				lockScope := standaloneDeleteLockScope(fileKey)
				expectedGen := uint64(0)
				hasExpectedGen := hasPrePlanGens
				if hasPrePlanGens && prePlanGens != nil {
					expectedGen = prePlanGens[fileKey]
				}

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
				readGenLocked := func() (uint64, bool) {
					if !rooted {
						return 0, true
					}
					return readStandaloneDeleteGen(intent.Dir(root), fileKey)
				}
				// Unified route-delete reservation: inspect deleting/<fileKey>
				// BEFORE consulting or falling through to made/, so delayed
				// create publication cannot bypass an already-recorded delete.
				for {
					if err := lockAcquire(); err != nil {
						return errResult(fmt.Errorf(i18n.T("cannot lock route deletion receipt: %w", "не удалось заблокировать квитанцию удаления маршрута: %w"), err)), true
					}
					if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, standaloneEng) {
						mc := active.mc
						unlockAcquire()
						return r.deleteProgress(ctx, mc, id, "deleting"), false
					}
					prePollGen, prePollGenOK := readGenLocked()
					stale := rooted && (!hasExpectedGen || !prePollGenOK || prePollGen != expectedGen)
					mc, snapshot, active, loadErr := r.loadStandaloneDeleteWithPolicy(ctx, root, rooted, standaloneEng, standaloneProject, create, standaloneTarget, id, stale)
					if loadErr != nil {
						unlockAcquire()
						return errResult(fmt.Errorf(i18n.T("cannot read delete receipt before sending DELETE: %w", "не удалось прочитать квитанцию удаления до отправки DELETE: %w"), loadErr)), true
					}
					if !stale && !active && rooted {
						if nextGen, ok := readStandaloneDeleteGen(intent.Dir(root), fileKey); ok {
							expectedGen = nextGen
							prePollGen = nextGen
						}
					}
					if active && strings.TrimSpace(mc.DeleteOperation) == "" && mc.DeleteSender == deleteReturnedUnknown {
						if stale {
							// Another caller sent a DELETE that ended with an unknown
							// outcome after our pre-delete GET started. Never issue a
							// second DELETE based on a stale GET observation.
							unlockAcquire()
							return safeRetryStop(false), true
						}
						// Unified with made/: the previous DELETE already
						// finished with an unknown outcome (EOF/5xx/canceled)
						// without an operation_id or cloud acceptance. On a
						// confirmed repeat while the route is still live,
						// retire the unknown marker and send a fresh DELETE.
						if !r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, snapshot) {
							unlockAcquire()
							return safeRetryStop(false), true
						}
						if rooted {
							nextGen, ok := readStandaloneDeleteGen(intent.Dir(root), fileKey)
							if !ok {
								unlockAcquire()
								return safeRetryStop(false), true
							}
							expectedGen = nextGen
							prePollGen = nextGen
						}
						active = false
					}
					if active {
						if mc.DeleteSender == deleteSucceededMarker {
							unlockAcquire()
							if stale {
								return safeRetryStop(false), true
							}
							return deleteSucceededAnswer(standaloneEng, mc, id), false
						}
						if _, hasUUIDOp := validCloudUUID(mc.DeleteOperation); !hasUUIDOp {
							unlockAcquire()
							return r.deleteProgress(ctx, mc, id, "deleting"), false
						}
						unlockAcquire()
						state := r.readDeleteOperation(ctx, mc)
						if state == deleteSucceeded {
							if err := lockAcquire(); err != nil {
								return r.deleteReadProgress(ctx, create, standaloneTarget, id), false
							}
							if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, standaloneEng) {
								cur := active.mc
								unlockAcquire()
								return r.deleteProgress(ctx, cur, id, "deleting"), false
							}
							curGen, curGenOK := readGenLocked()
							genUnchanged := !rooted || (hasExpectedGen && prePollGenOK && curGenOK && curGen == expectedGen && curGen == prePollGen)
							if genUnchanged {
								doneMC := mc
								doneMC.DeleteSender = deleteSucceededMarker
								doneMC.signReceipt(ctx, standaloneEng)
								if _, writeErr := r.writeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, snapshot, doneMC); writeErr == nil {
									unlockAcquire()
									return deleteSucceededAnswer(standaloneEng, mc, id), false
								}
							}
							if rooted && (!hasExpectedGen || !curGenOK || curGen != expectedGen) {
								unlockAcquire()
								return safeRetryStop(false), true
							}
							curMC, _, curActive, curErr := r.loadStandaloneDeleteReadOnly(ctx, root, rooted, standaloneEng, standaloneProject, create, standaloneTarget, id)
							unlockAcquire()
							if curErr == nil && curActive && curMC.DeleteSender != deleteReturnedUnknown {
								if curMC.DeleteSender == deleteSucceededMarker {
									return deleteSucceededAnswer(standaloneEng, curMC, id), false
								}
								return r.deleteProgress(ctx, curMC, id, "deleting"), false
							}
							return r.deleteReadProgress(ctx, create, standaloneTarget, id), false
						}
						if state != deleteRefused && !(state == deleteMissing && mc.deleteWaitExpired(state)) {
							return r.deleteProgress(ctx, mc, id, "deleting"), false
						}
						if err := lockAcquire(); err != nil {
							return errResult(fmt.Errorf(i18n.T("cannot lock route deletion receipt: %w", "не удалось заблокировать квитанцию удаления маршрута: %w"), err)), true
						}
						if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, standaloneEng) {
							mc := active.mc
							unlockAcquire()
							return r.deleteProgress(ctx, mc, id, "deleting"), false
						}
						// Re-read the generation after re-acquiring the lock (which was
						// released during readDeleteOperation) so a concurrent replacement
						// or removal can never allow a stale caller to send a new DELETE.
						curGen, curGenOK := readGenLocked()
						stale = rooted && (!hasExpectedGen || !curGenOK || curGen != expectedGen)
						samePrePollGen := !rooted || (prePollGenOK && curGenOK && curGen == prePollGen)
						file := filepath.Join(networkDeleteDir(root), fileKey)
						curData, readErr := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
						switch {
						case readErr == nil && bytes.Equal(curData, snapshot):
							if stale || !samePrePollGen {
								unlockAcquire()
								return safeRetryStop(false), true
							}
							if !r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, snapshot) {
								unlockAcquire()
								return safeRetryStop(false), true
							}
							if rooted {
								nextGen, ok := readStandaloneDeleteGen(intent.Dir(root), fileKey)
								if !ok {
									unlockAcquire()
									return safeRetryStop(false), true
								}
								expectedGen = nextGen
								prePollGen = nextGen
							}
						case errors.Is(readErr, os.ErrNotExist):
							// The receipt existed at snapshot time before unlocking for
							// readDeleteOperation; its disappearance now means another
							// caller retired or replaced-and-removed it (or it vanished
							// externally). Never send a new DELETE on a stale GET.
							if stale || !samePrePollGen || rooted {
								unlockAcquire()
								return safeRetryStop(false), true
							}
						case readErr != nil:
							unlockAcquire()
							return errResult(fmt.Errorf(i18n.T("cannot read delete receipt before sending DELETE: %w", "не удалось прочитать квитанцию удаления до отправки DELETE: %w"), readErr)), true
						default:
							unlockAcquire()
							return safeRetryStop(false), true
						}
					} else if stale {
						// Another caller already reserved and completed/retired a
						// delete of this route after our pre-delete GET started.
						unlockAcquire()
						return safeRetryStop(false), true
					}
					// If a made/ creation receipt also exists, check its delete
					// state before reserving a fresh DELETE.
					if d != nil {
						previous := d.made
						if strings.TrimSpace(previous.DeleteOperation) == "" && previous.DeleteStartedAt != 0 {
							if !previous.ownsDelete(ctx, d.eng) {
								unlockAcquire()
								return safeRetryStop(false), true
							}
							if d.senderActive(ctx, r, tool, args) ||
								(previous.DeleteSender == deleteAcceptedNoOp && !previous.deleteWaitExpired(deletePending)) ||
								d.deadSentDeletePending(ctx) {
								unlockAcquire()
								return r.deleteProgress(ctx, previous, id, "deleting"), false
							}
						}
						if strings.TrimSpace(previous.DeleteOperation) != "" {
							if !previous.ownsDelete(ctx, d.eng) {
								unlockAcquire()
								return safeRetryStop(false), true
							}
							// Capture the current generation of deleting/<fileKey> and made/
							// before releasing the lock for the poll so we never clobber a
							// new generation created while the poll is in flight.
							delFile := filepath.Join(networkDeleteDir(root), fileKey)
							var prePollDelData []byte
							var prePollDelErr error
							if rooted {
								prePollDelData, prePollDelErr = config.ReadFileNoFollowLimit(delFile, maxReceiptFileBytes)
							}
							madePrePollGen, madePrePollGenOK := readGenLocked()
							prePollMadeBefore := d.before
							unlockAcquire()
							state := r.readDeleteOperation(ctx, previous)
							if state == deleteSucceeded {
								if err := lockAcquire(); err != nil {
									return r.deleteReadProgress(ctx, create, standaloneTarget, id), false
								}
								if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, standaloneEng) {
									cur := active.mc
									unlockAcquire()
									return r.deleteProgress(ctx, cur, id, "deleting"), false
								}
								curGen, curGenOK := readGenLocked()
								genUnchanged := !rooted || (hasExpectedGen && madePrePollGenOK && curGenOK && curGen == expectedGen && curGen == madePrePollGen)
								curMade, madeErr := config.ReadFileNoFollowLimit(d.file, maxReceiptFileBytes)
								madeUnchanged := madeErr == nil && bytes.Equal(curMade, prePollMadeBefore)
								delUnchanged := !rooted
								if rooted {
									curDel, delErr := config.ReadFileNoFollowLimit(delFile, maxReceiptFileBytes)
									delUnchanged = (errors.Is(prePollDelErr, os.ErrNotExist) && errors.Is(delErr, os.ErrNotExist)) ||
										(prePollDelErr == nil && delErr == nil && bytes.Equal(curDel, prePollDelData))
								}
								if madeUnchanged && delUnchanged && genUnchanged {
									doneMC := r.newStandaloneDeleteReceipt(ctx, standaloneEng, standaloneProject, create, standaloneTarget, id, deleteSucceededMarker, previous.DeleteOperation)
									if _, writeErr := r.writeStandaloneDeleteLocked(root, rooted, fileKey, doneMC); writeErr == nil {
										unlockAcquire()
										d.replace(ctx, nil)
										return deleteSucceededAnswer(standaloneEng, previous, id), false
									}
									unlockAcquire()
									return r.deleteReadProgress(ctx, create, standaloneTarget, id), false
								}
								// Generation changed while the poll was in flight: re-read the
								// current receipt under the lock instead of returning a stale
								// deleted status for the older operation.
								curMC, _, curActive, curErr := r.loadStandaloneDeleteReadOnly(ctx, root, rooted, standaloneEng, standaloneProject, create, standaloneTarget, id)
								if curErr == nil && curActive && curMC.DeleteSender != deleteReturnedUnknown {
									unlockAcquire()
									if curMC.DeleteSender == deleteSucceededMarker {
										if rooted && (!hasExpectedGen || !curGenOK || curGen != expectedGen) {
											return safeRetryStop(false), true
										}
										return deleteSucceededAnswer(standaloneEng, curMC, id), false
									}
									return r.deleteProgress(ctx, curMC, id, "deleting"), false
								}
								if curErr == nil && madeErr == nil {
									var nextMade madeCall
									if json.Unmarshal(curMade, &nextMade) == nil &&
										nextMade.Tool == create && nextMade.ID == id && nextMade.Target == standaloneTarget &&
										projectscope.Canonical(nextMade.ProjectID) == projectscope.Canonical(standaloneProject) &&
										nextMade.ownsDelete(ctx, standaloneEng) &&
										nextMade.DeleteSender != deleteReturnedUnknown {
										if nextMade.DeleteSender == deleteSucceededMarker {
											unlockAcquire()
											if rooted && (!hasExpectedGen || !curGenOK || curGen != expectedGen) {
												return safeRetryStop(false), true
											}
											return deleteSucceededAnswer(standaloneEng, nextMade, id), false
										}
										if !madeUnchanged && strings.TrimSpace(nextMade.DeleteOperation) != strings.TrimSpace(previous.DeleteOperation) {
											unlockAcquire()
											return r.deleteProgress(ctx, nextMade, id, "deleting"), false
										}
									}
								}
								unlockAcquire()
								if curErr == nil && rooted && (!hasExpectedGen || !curGenOK || curGen != expectedGen) {
									return safeRetryStop(false), true
								}
								return r.deleteReadProgress(ctx, create, standaloneTarget, id), false
							}
							if state != deleteRefused && !(state == deleteMissing && previous.deleteWaitExpired(state)) {
								return r.deleteProgress(ctx, previous, id, "deleting"), false
							}
							if err := lockAcquire(); err != nil {
								return errResult(fmt.Errorf(i18n.T("cannot lock route deletion receipt: %w", "не удалось заблокировать квитанцию удаления маршрута: %w"), err)), true
							}
							if active, ok := r.standaloneDeletes[flightKey]; ok && active.mc.ownsDelete(ctx, standaloneEng) {
								cur := active.mc
								unlockAcquire()
								return r.deleteProgress(ctx, cur, id, "deleting"), false
							}
							curGen, curGenOK := readGenLocked()
							genUnchanged := !rooted || (hasExpectedGen && madePrePollGenOK && curGenOK && curGen == expectedGen && curGen == madePrePollGen)
							curMade, madeErr := config.ReadFileNoFollowLimit(d.file, maxReceiptFileBytes)
							madeUnchanged := madeErr == nil && bytes.Equal(curMade, prePollMadeBefore)
							delUnchanged := !rooted
							if rooted {
								curDel, delErr := config.ReadFileNoFollowLimit(delFile, maxReceiptFileBytes)
								delUnchanged = (errors.Is(prePollDelErr, os.ErrNotExist) && errors.Is(delErr, os.ErrNotExist)) ||
									(prePollDelErr == nil && delErr == nil && bytes.Equal(curDel, prePollDelData))
							}
							unlockAcquire()
							if !genUnchanged || !madeUnchanged || !delUnchanged {
								return safeRetryStop(false), true
							}
							rolledBack := previous.withoutDelete()
							if !d.replace(ctx, &rolledBack) {
								return safeRetryStop(false), true
							}
							continue
						}
					}
					break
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
				pendingMC := r.newStandaloneDeleteReceipt(ctx, standaloneEng, standaloneProject, create, standaloneTarget, id, sender, "")
				var pendingSnapshot []byte
				if rooted {
					var err error
					pendingSnapshot, err = r.writeStandaloneDeleteLocked(root, rooted, fileKey, pendingMC)
					if err != nil {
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

				var madePrevious madeCall
				if d != nil {
					madePrevious = d.made
					if !d.bindDelete(ctx, r, id, "") {
						if err := lockAcquire(); err == nil {
							if cur, ok := r.standaloneDeletes[flightKey]; ok && cur.token == token {
								delete(r.standaloneDeletes, flightKey)
							}
							if rooted {
								r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot)
							}
							unlockAcquire()
						} else {
							r.standaloneDeleteMu.Lock()
							if cur, ok := r.standaloneDeletes[flightKey]; ok && cur.token == token {
								delete(r.standaloneDeletes, flightKey)
							}
							r.standaloneDeleteMu.Unlock()
						}
						if ownSender {
							standaloneSendersMu.Lock()
							delete(standaloneSenders, sender)
							standaloneSendersMu.Unlock()
						}
						return safeRetryStop(false), true
					}
				}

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
					var lockErr error
					if rooted {
						cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), standaloneReceiptUpdateTimeout)
						l, lockErr = intent.LockCreate(cleanupCtx, intent.Dir(root), lockScope)
						cancel()
					}
					r.standaloneDeleteMu.Lock()
					if cur, ok := r.standaloneDeletes[flightKey]; ok && cur.token == token {
						delete(r.standaloneDeletes, flightKey)
					}
					// Only modify the receipt file if the interprocess lock was
					// acquired and the file still matches our exact reservation.
					if rooted && lockErr == nil {
						if callSent(ctx) {
							unknownMC := pendingMC
							unknownMC.DeleteSender = deleteReturnedUnknown
							unknownMC.DeleteMAC = unknownMC.deleteMAC(standaloneEng)
							_, _ = r.writeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot, unknownMC)
						} else {
							r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot)
						}
					}
					r.standaloneDeleteMu.Unlock()
					if l != nil {
						_ = l.Close()
					}
				}()

				writesBefore, _ := httpretry.Writes(ctx)
				answer, failed := run(ctx)

				updateCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), standaloneReceiptUpdateTimeout)
				defer cancel()
				st := answerStatus(answer)
				op, _ := validCloudUUID(answerOperationID(answer))
				n, counted := httpretry.Writes(ctx)
				definitelyUnsent := counted && n == writesBefore
				var receiptErr error
				var savedOp string
				var ownerMC madeCall
				hasOpAccepted := op != "" && (failed || st == "deleting" && !p.deleteDone)
				// A 2xx without an operation ID still needs the existing wait
				// window against a second DELETE. The call itself failed and its
				// sent intent stays open until the route can be checked.
				unknownSender := deleteReturnedUnknown
				if status := answerHTTPStatus(answer); failed && (status == 200 || status == 202) {
					unknownSender = deleteAcceptedNoOp
				}

				// Write new state into made/ BEFORE retiring the temporary standalone
				// reservation so a failure writing made/ keeps standalone protection.
				madeBoundOp := false
				madeUpdatedUnknown := false
				if d != nil {
					switch {
					case hasOpAccepted:
						madeBoundOp = d.bindDelete(updateCtx, r, id, op)
					case failed && !definitelyUnsent && answerOutcomeUnknown(answer):
						next := d.made
						next.DeleteSender = unknownSender
						next.DeleteMAC = next.deleteMAC(d.eng)
						madeUpdatedUnknown = d.replace(updateCtx, &next)
					case !failed && st == "deleting" && op == "":
						next := d.made
						next.DeleteSender = deleteAcceptedNoOp
						next.DeleteMAC = next.deleteMAC(d.eng)
						d.replace(updateCtx, &next)
					}
				}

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
				succeededPersisted := !rooted
				switch {
				case hasOpAccepted:
					acceptedMC := r.newStandaloneDeleteReceipt(ctx, standaloneEng, standaloneProject, create, standaloneTarget, id, "", op)
					savedOp = op
					ownerMC = acceptedMC
					if rooted {
						if d != nil && madeBoundOp {
							// The made/ creation receipt has durably recorded
							// DeleteOperation; retire only our temporary
							// standalone reservation so a repeat polls once.
							if updateLockErr == nil {
								r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot)
							}
						} else if updateLockErr != nil {
							receiptErr = updateLockErr
						} else {
							_, receiptErr = r.writeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot, acceptedMC)
						}
					}
				case !failed && (p.deleteDone || st == "deleted"):
					// Retain succeeded evidence until reconciled with a fresh complete list.
					if rooted && updateLockErr == nil {
						doneMC := r.newStandaloneDeleteReceipt(ctx, standaloneEng, standaloneProject, create, standaloneTarget, id, deleteSucceededMarker, op)
						if _, writeErr := r.writeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot, doneMC); writeErr == nil {
							succeededPersisted = true
						}
					}
				case !failed && st == "already_deleted":
					if rooted && updateLockErr == nil {
						r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot)
					}
				case !failed && st == "deleting" && op == "":
					if rooted {
						if updateLockErr != nil {
							receiptErr = updateLockErr
						} else {
							acceptedMC := r.newStandaloneDeleteReceipt(ctx, standaloneEng, standaloneProject, create, standaloneTarget, id, deleteAcceptedNoOp, "")
							_, receiptErr = r.writeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot, acceptedMC)
						}
					}
				case failed:
					if definitelyUnsent || !answerOutcomeUnknown(answer) || (d != nil && madeUpdatedUnknown) {
						// Proven unsent, definite 4xx refusal, or a made/ receipt that
						// durably recorded its own pending state: remove
						// only our own standalone reservation under lock.
						if rooted && updateLockErr == nil {
							r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot)
						}
					} else if rooted && updateLockErr != nil {
						receiptErr = updateLockErr
					} else if rooted {
						// Unknown outcome after a sent (or uncounted) DELETE without a
						// durable made/ update: sign the pending marker so
						// absence reconciles cleanly with 0 DELETEs, unconfirmed repeats
						// only preview, and confirmed repeats follow the
						// same contract as made/ (network_delete_unknown_test.go).
						unknownMC := pendingMC
						unknownMC.DeleteSender = unknownSender
						unknownMC.DeleteMAC = unknownMC.deleteMAC(standaloneEng)
						_, receiptErr = r.writeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot, unknownMC)
					}
				default:
					if rooted && updateLockErr == nil {
						r.removeStandaloneDeleteIfMatchLocked(root, rooted, fileKey, pendingSnapshot)
					}
				}
				r.standaloneDeleteMu.Unlock()
				if updateLock != nil {
					_ = updateLock.Close()
				}
				finished = true
				if d != nil {
					switch {
					case failed && (definitelyUnsent || !answerOutcomeUnknown(answer)):
						next := madePrevious
						d.replace(updateCtx, &next)
					case !failed && (p.deleteDone || st == "deleted"):
						// Only retire made/ after deleting/ holds durable succeeded evidence.
						if succeededPersisted {
							d.replace(updateCtx, nil)
						}
					case !failed && st == "already_deleted":
						d.replace(updateCtx, nil)
					}
				}
				if savedOp != "" && r.projectBound {
					r.ops.rememberOwner(groupOf(tool), savedOp, ownerMC.operationOwner())
				}
				if receiptErr != nil {
					if failed && !hasOpAccepted {
						// Preserve the unknown outcome and its read-only next step.
						var out map[string]any
						if json.Unmarshal([]byte(answer), &out) == nil && out != nil {
							out["warning"] = i18n.T("Could not update the local deletion receipt.", "Не удалось обновить локальную квитанцию удаления.")
							answer = toJSON(out)
						}
						return answer, true
					}
					vpcID := strings.TrimPrefix(standaloneTarget, "vpc_id=")
					if opID, ok := validCloudUUID(savedOp); ok {
						extra := map[string]any{
							"status":       "deleting",
							"route_id":     id,
							"operation_id": opID,
							"warning": i18n.T(
								"The deletion was accepted with operation_id, but the local delete receipt could not be updated.",
								"Удаление принято с operation_id, но обновить локальную квитанцию удаления не удалось."),
						}
						r.verifiedReadStep(ctx, tool, args, receiptOperation(create), map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds}).put(extra)
						return errAnswer(fmt.Errorf(i18n.T("save delete receipt after DELETE: %w", "сохранение квитанции удаления после DELETE: %w"), receiptErr), extra), true
					}
					extra := map[string]any{
						"status":   "deleting",
						"route_id": id,
						"warning": i18n.T(
							"The deletion was accepted without an operation_id, but the local delete receipt could not be updated.",
							"Удаление принято без operation_id, но обновить локальную квитанцию удаления не удалось."),
					}
					r.verifiedReadStep(ctx, tool, args, "vpc_routes", map[string]any{"vpc_id": vpcID}).put(extra)
					return errAnswer(fmt.Errorf(i18n.T("save delete receipt after DELETE: %w", "сохранение квитанции удаления после DELETE: %w"), receiptErr), extra), true
				}
				if !failed && st == "deleting" && (p.deleteDone || rooted) {
					handOffDelete(ctx, tool, id, p.deleteDone)
				}
				return answer, failed
			}
			if d == nil {
				return run(ctx)
			}
			previous := d.made
			if async && strings.TrimSpace(previous.DeleteOperation) == "" && previous.DeleteStartedAt != 0 {
				if !previous.ownsDelete(ctx, d.eng) {
					return safeRetryStop(false), true
				}
				if d.senderActive(ctx, r, tool, args) ||
					(previous.DeleteSender == deleteAcceptedNoOp && !previous.deleteWaitExpired(deletePending)) ||
					d.deadSentDeletePending(ctx) {
					return r.deleteProgress(ctx, previous, id, "deleting"), false
				}
			}
			// A repeated delete keeps the original operation available across
			// restarts, including while its first HTTP response is in flight.
			if async && strings.TrimSpace(previous.DeleteOperation) != "" {
				if !previous.ownsDelete(ctx, d.eng) {
					return safeRetryStop(false), true
				}
				state := r.readDeleteOperation(ctx, previous)
				if state != deleteRefused && !(state == deleteMissing && previous.deleteWaitExpired(state)) {
					return r.deleteProgress(ctx, previous, id, "deleting"), false
				}
				previous = previous.withoutDelete()
				if !d.replace(ctx, &previous) {
					return safeRetryStop(false), true
				}
			}
			if async && !d.bindDelete(ctx, r, id, "") {
				return safeRetryStop(false), true
			}
			writesBefore, _ := httpretry.Writes(ctx)
			answer, failed := run(ctx)
			// A cancelled wait can still return the operation started by DELETE.
			// Finish the local journal update even when the caller has left.
			ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engine.PreviewLookupTimeout)
			defer cancel()
			st := answerStatus(answer)
			if op, ok := validCloudUUID(answerOperationID(answer)); async && ok && (failed || st == "deleting" && !p.deleteDone) {
				if d.bindDelete(ctx, r, id, op) {
					handOffDelete(ctx, tool, id, p.deleteDone)
					if r.projectBound {
						r.ops.rememberOwner(groupOf(tool), op, d.made.operationOwner())
					}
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
					} else {
						d.replace(ctx, &previous)
					}
				}
				return answer, true
			}
			if p.deleteDone || st == "deleted" || st == "already_deleted" {
				if p.deleteDone {
					handOffDelete(ctx, tool, id, true)
				}
				if d.replace(ctx, nil) {
					retireReceipt(d)
				}
			} else if async && st == "deleting" {
				next := d.made
				next.DeleteSender = deleteAcceptedNoOp
				next.DeleteMAC = next.deleteMAC(d.eng)
				if d.replace(ctx, &next) {
					handOffDelete(ctx, tool, id, false)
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
			if r.projectBound || in.KeyFingerprint != "" {
				if !networkReceipt(in).receiptOwner(ctx, eng, project) {
					continue
				}
			} else if in.Key == nil || in.Key.Other(eng.Maker()) {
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

// A rotated key can settle a child deletion privately after the child
// disappears. The parent must still belong to the admitted project.
func (r *Registry) deleteParentMatches(ctx context.Context, mc madeCall, eng *engine.Engine) bool {
	project := projectscope.Canonical(mc.ProjectID)
	key, parent, ok := strings.Cut(mc.Target, "=")
	if !ok || !isUUID(parent) || project == "" || projectscope.Canonical(eng.Config.ProjectID) != project {
		return false
	}
	switch {
	case mc.Tool == "vpc_route_create" && key == "vpc_id":
		cli, err := r.vpcClient(ctx)
		if err != nil {
			return false
		}
		card, err := cli.GetVPC(ctx, parent)
		return err == nil && sameResourceID(stringArg(card, "id"), parent) && projectscope.Canonical(projectField(card)) == project
	case mc.Tool == "dns_record_create" && key == "zone_id":
		cli, err := dnsClientForEngine(ctx, eng)
		if err != nil {
			return false
		}
		_, zone, err := dnsZoneLookup(ctx, cli, nil, parent)
		return err == nil && sameResourceID(stringArg(zone, "id"), parent) && (projectField(zone) == "" || projectscope.Canonical(projectField(zone)) == project)
	}
	return false
}

func (r *Registry) readDeleteOperation(ctx context.Context, mc madeCall) deleteOperationState {
	opID, ok := validCloudUUID(mc.DeleteOperation)
	if !ok || opID == strings.TrimSpace(mc.OperationID) {
		return deleteUnreadable
	}
	ctx, cancel := context.WithTimeout(httpretry.Once(withCallProject(ctx, mc.ProjectID)), goingOnLimit)
	defer cancel()
	if !r.admitRecordProject(mc.ProjectID) {
		return deleteUnreadable
	}
	eng, err := r.engineFor(ctx, nil)
	if err != nil || eng == nil {
		return deleteUnreadable
	}
	if mc.KeyFingerprint != makerFingerprint(eng) {
		if !mc.ownsDelete(ctx, eng) {
			return deleteUnreadable
		}
		ctx = pager.InventoryRead(ctx)
		result := r.boundOperation(ctx, groupOf(mc.Tool), opID, mc.ID)
		if result == nil || !r.deleteParentMatches(ctx, mc, eng) {
			return deleteUnreadable
		}
		return deleteStateFromOperation(result)
	}
	proofs := r.networkOperationProofs(ctx, mc.Tool, mc.DeleteOperation)
	matched := false
	for _, proof := range proofs {
		if hmac.Equal(mc.DeleteMAC, proof.made.DeleteMAC) {
			matched = true
			break
		}
	}
	if !matched {
		return deleteUnreadable
	}
	op, ok := r.Lookup(receiptOperation(mc.Tool))
	if !ok {
		return deleteUnreadable
	}
	read, bad := op.Handler(context.WithValue(ctx, deleteReceiptRead{}, true), map[string]any{"operation_id": opID})
	if bad {
		if madeNotFound(read) {
			return deleteMissing
		}
		return deleteUnreadable
	}
	var result map[string]any
	if json.Unmarshal([]byte(read), &result) != nil || stringArg(result, "id") != opID {
		return deleteUnreadable
	}
	resource := firstNonEmptyStr(stringArg(result, "resource_id"), stringArg(result, "resourceId"))
	if resource != "" && resource != mc.ID {
		return deleteUnreadable
	}
	return deleteStateFromOperation(result)
}

func deleteStateFromOperation(result map[string]any) deleteOperationState {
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
	if !mc.ownsDelete(ctx, d.eng) || mc.DeleteOperation != "" && mc.DeleteOperation == mc.OperationID {
		return safeRetryStop(false), false
	}
	state := r.readDeleteOperation(ctx, mc)
	if state == deleteRefused {
		previous := mc.withoutDelete()
		if deleteReceiptModeOf(ctx) == deleteReceiptReadOnly {
			d.made = previous
			return "", true
		}
		if !d.replaceLocked(&previous) {
			return safeRetryStop(false), false
		}
		return "", true
	}
	if complete && listedID == "" {
		gone := state == deleteSucceeded
		if _, hasUUIDOp := validCloudUUID(mc.DeleteOperation); !hasUUIDOp && d.finishedDeleteSend(ctx) {
			// A list miss by name is insufficient. Verify the signed ID
			// and parent while the create still holds the target lock.
			read, cancel := context.WithTimeout(httpretry.Once(ctx), goingOnLimit)
			gone = r.deleteResourceMatches(read, d, args, mc.ID, true) == deleteMatchUnique
			cancel()
		}
		if ctx != nil && ctx.Err() != nil {
			return r.deleteProgress(ctx, mc, listedID, "waiting"), false
		}
		if gone {
			if deleteReceiptModeOf(ctx) == deleteReceiptReadOnly {
				d.before = nil
				d.made = madeCall{}
				return "", false
			}
			if !d.replaceLocked(nil) {
				return safeRetryStop(false), false
			}
			return "", false
		}
		if mc.deleteWaitExpired(state) {
			return "", false
		}
	}
	return r.deleteProgress(ctx, mc, listedID, "waiting"), false
}

func (r *Registry) deleteReadProgress(ctx context.Context, create, target, id string) string {
	return r.deleteProgress(ctx, madeCall{Tool: create, Target: target, ID: id}, id, "deleting")
}

func (r *Registry) deleteProgressBody(ctx context.Context, mc madeCall, listedID, status string) map[string]any {
	out := map[string]any{"status": status, "message": i18n.T("The deletion is still unresolved. Check its progress before creating this resource again.", "Исход удаления ещё не известен. Проверьте его перед повторным созданием ресурса.")}
	if status == "deleting" {
		out["already_deleting"] = true
	}
	if listedID != "" && listedID == mc.ID {
		out["existing_id"] = listedID
	}
	parent, _ := listArgsFromCall(decls[mc.Tool].Created, nil, mc.Target)
	if op, ok := validCloudUUID(mc.DeleteOperation); ok {
		out["operation_id"] = op
		r.verifiedReadStep(ctx, mc.Tool, parent, receiptOperation(mc.Tool), map[string]any{"operation_id": op, "wait_seconds": opWaitMaxSeconds}).put(out)
	} else {
		r.resourceReadStep(ctx, mc.Tool, parent).put(out)
	}
	return out
}

func (r *Registry) deleteProgress(ctx context.Context, mc madeCall, listedID, status string) string {
	return toJSON(r.deleteProgressBody(ctx, mc, listedID, status))
}

func (r *Registry) deleteProgressWithAnswer(ctx context.Context, mc madeCall, listedID, status, priorAnswer string) string {
	out := r.deleteProgressBody(ctx, mc, listedID, status)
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

// A service operation may omit its resource ID. Matching signed receipts in
// made/ and deleting/ can identify the same creation or deletion when they
// agree on project, target, and resource ID.
func (r *Registry) networkOperationProofs(ctx context.Context, create, id string) []networkDeletion {
	var proofs []networkDeletion
	agree := func(a, b madeCall) bool {
		return projectscope.Canonical(a.ProjectID) == projectscope.Canonical(b.ProjectID) &&
			a.Target == b.Target &&
			a.ID == b.ID &&
			a.DeleteOperation == id &&
			b.DeleteOperation == id
	}
	for _, d := range r.deletionReceipts(ctx, create) {
		created := d.made.OperationID == id
		deleted := d.made.DeleteOperation == id && d.made.ownsDelete(ctx, d.eng)
		if !created && !deleted {
			continue
		}
		if created && deleted {
			return nil
		}
		if d.made.KeyFingerprint != makerFingerprint(d.eng) {
			if _, ok := r.recoveredOwner(ctx, d.made, d.eng, id); !ok {
				continue
			}
		}
		if len(proofs) > 0 {
			return nil
		}
		proofs = append(proofs, d)
	}
	for _, d := range r.standaloneDeletionReceipts(ctx, create) {
		if d.made.DeleteOperation != id || !d.made.ownsDelete(ctx, d.eng) {
			continue
		}
		if len(proofs) > 0 && !agree(proofs[0].made, d.made) {
			return nil
		}
		proofs = append(proofs, d)
	}
	return proofs
}

func (r *Registry) networkOperation(ctx context.Context, create string, args map[string]any, get func(context.Context) (any, error)) (string, bool) {
	if ctx.Value(deleteReceiptRead{}) != nil {
		op, err := get(ctx)
		if err != nil {
			return errResult(err), true
		}
		return toJSON(op), false
	}
	var proofs []networkDeletion
	id := stringArg(args, "operation_id")
	if ctx.Value(createReceiptRead{}) == nil {
		proofs = r.networkOperationProofs(ctx, create, id)
	}
	answer, failed := r.operation(ctx, receiptOperation(create), args, get)
	if len(proofs) == 0 || failed || isDryRun(ctx) {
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
	resource := firstNonEmptyStr(op.ResourceID, op.ResourceIDCamel)
	for _, proof := range proofs {
		if proof.made.DeleteOperation == id && resource != "" && resource != proof.made.ID {
			return answer, failed
		}
	}
	if _, _, denied := opFailure(op.Error); denied {
		for i := range proofs {
			proof := &proofs[i]
			if proof.made.DeleteOperation != id {
				continue
			}
			if proof.standalone {
				proof.replace(ctx, nil)
			} else {
				mc := proof.made.withoutDelete()
				proof.replace(ctx, &mc)
			}
		}
		return answer, failed
	}
	if !isOpOKError(op.Error) {
		return answer, failed
	}
	for i := range proofs {
		proof := &proofs[i]
		mc := proof.made
		res := resource
		if mc.OperationID == id && res == "" {
			// The create already signed this resource ID together with the
			// operation. A successful poll may omit the optional resource ID.
			res = mc.ID
		}
		if mc.DeleteOperation == id {
			if proof.standalone {
				// Keep succeeded standalone evidence until reconciled with a
				// fresh complete route list so lagging lists cannot trigger a
				// second DELETE.
				if mc.DeleteSender != deleteSucceededMarker {
					mc.DeleteSender = deleteSucceededMarker
					mc.signReceipt(ctx, proof.eng)
					proof.replace(ctx, &mc)
				}
			} else {
				// For vpc_route_create, persist succeeded evidence in deleting/
				// BEFORE retiring made/ so a lagging route list after a separate
				// vpc_operation poll cannot allow a second DELETE.
				if create == "vpc_route_create" {
					if !r.recordStandaloneDeleteSucceeded(ctx, proof.eng, mc.ProjectID, create, mc.Target, mc.ID, id) {
						continue
					}
				}
				proof.replace(ctx, nil)
			}
		} else if len(mc.DeleteMAC) == 0 && strings.TrimSpace(res) != "" && (mc.ID == "" || mc.ID == res) {
			if len(mc.CreateDoneMAC) > 0 && hmac.Equal(mc.CreateDoneMAC, mc.createDoneMAC(proof.eng)) {
				continue
			}
			mc.CreateDoneAt = clock.Now().UnixNano()
			mc.ID = res
			mc.signReceipt(ctx, proof.eng)
			proof.replace(ctx, &mc)
		}
	}
	return answer, failed
}
