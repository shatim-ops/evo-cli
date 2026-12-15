// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/json"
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
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// Snapshot the receipts before looking up the object to be deleted. At the end
// of the call a replacement receipt for the same key belongs to a later create.
type networkDeletion struct {
	intentDir, file string
	observed        bool
	before          []byte
	made            madeCall
	eng             *engine.Engine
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
	if isDryRun(ctx) {
		return false
	}
	mc := d.made
	lock, err := intent.LockCreate(ctx, d.intentDir, networkLockScope(mc.Tool, projectscope.Canonical(mc.ProjectID), mc.Target))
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

// A completed deletion can release the matching creation. An asynchronous
// acknowledgment binds its operation to the observed ID for a later poll.
func (r *Registry) networkDeletePlan(create string, plan Planner) Planner {
	return func(ctx context.Context, args map[string]any) (*Plan, error) {
		receipts := r.deletionReceipts(ctx, create)
		p, err := plan(ctx, args)
		if err != nil {
			return p, err
		}
		if len(receipts) == 0 {
			return r.wrapSNATIntentSettlement(create, args, p), nil
		}
		tool := decls[create].Created.delete
		id := stringArg(args, decls[tool].Delete.arg)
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
					answer, next, update := r.reconcileAlreadyDeleted(ctx, d)
					if answer != "" {
						return answered(answer, false), nil
					}
					if update && !isDryRun(ctx) {
						d.replace(ctx, next)
					}
				}
			}
			return p, nil
		}
		run := p.Execute
		p.Execute = func(ctx context.Context) (string, bool) {
			d := match(ctx, false)
			if d == nil {
				return run(ctx)
			}
			previous := d.made
			async := receiptOperation(create) != ""
			if async && previous.DeleteOperation == "" && previous.DeleteStartedAt != 0 {
				if !previous.deleting(d.eng) {
					return safeRetryStop(false), true
				}
				if d.senderActive(ctx, r, tool, args) {
					return deleteProgress(previous, id, "deleting"), false
				}
			}
			// A repeated delete keeps the original operation available across
			// restarts, including while its first HTTP response is in flight.
			if async && previous.DeleteOperation != "" {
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
			if op := answerOperationID(answer); async && op != "" && (failed || st == "deleting" && !p.deleteDone) {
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
	if mc.DeleteOperation != "" {
		out["operation_id"] = mc.DeleteOperation
		nextStep(out, receiptOperation(mc.Tool), map[string]any{"operation_id": mc.DeleteOperation, "wait_seconds": opWaitMaxSeconds})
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
		proof = &d
	}
	return proof
}

// reconcileAlreadyDeleted computes the reconciliation outcome for a delete
// whose target is already gone without mutating intents/made on disk.
func (r *Registry) reconcileAlreadyDeleted(ctx context.Context, d *networkDeletion) (answer string, next *madeCall, update bool) {
	if d == nil {
		return "", nil, false
	}
	if d.made.DeleteOperation != "" {
		if !d.made.deleting(d.eng) {
			return "", nil, false
		}
		switch state := r.readDeleteOperation(ctx, d.made); state {
		case deleteRefused:
			previous := d.made.withoutDelete()
			return "", &previous, true
		case deletePending, deleteUnreadable:
			return deleteProgress(d.made, "", "deleting"), nil, false
		case deleteMissing:
			if !d.made.deleteWaitExpired(state) {
				return deleteProgress(d.made, "", "deleting"), nil, false
			}
		}
	}
	return "", nil, true
}

// reconcileNetworkOperation computes the next madeCall state for a completed
// network operation without touching intents/made on disk.
func reconcileNetworkOperation(proof *networkDeletion, id, answer string) (next *madeCall, update bool) {
	var op struct {
		ID              string
		Done            bool
		Error           json.RawMessage
		ResourceID      string `json:"resource_id"`
		ResourceIDCamel string `json:"resourceId"`
	}
	if json.Unmarshal([]byte(answer), &op) != nil || op.ID != id || !op.Done {
		return nil, false
	}
	mc := proof.made
	resource := firstNonEmptyStr(op.ResourceID, op.ResourceIDCamel)
	if mc.DeleteOperation == id && resource != "" && resource != mc.ID {
		return nil, false
	}
	if _, _, denied := opFailure(op.Error); denied {
		if mc.DeleteOperation == id {
			mc = mc.withoutDelete()
			return &mc, true
		}
		return nil, false
	}
	if !isOpOKError(op.Error) {
		return nil, false
	}
	if mc.OperationID == id && resource == "" {
		// The create already signed this resource ID together with the
		// operation. A successful poll may omit the optional resource ID.
		resource = mc.ID
	}
	if mc.DeleteOperation == id {
		return nil, true
	}
	if len(mc.DeleteMAC) == 0 && strings.TrimSpace(resource) != "" && (mc.ID == "" || mc.ID == resource) {
		if len(mc.CreateDoneMAC) > 0 && hmac.Equal(mc.CreateDoneMAC, mc.createDoneMAC(proof.eng)) {
			return nil, false
		}
		mc.CreateDoneAt = clock.Now().UnixNano()
		mc.ID = resource
		mc.OperationMAC = mc.operationMAC(proof.eng)
		mc.CreateDoneMAC = mc.createDoneMAC(proof.eng)
		return &mc, true
	}
	return nil, false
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
	if next, update := reconcileNetworkOperation(proof, id, answer); update && !isDryRun(ctx) {
		proof.replace(ctx, next)
	}
	return answer, failed
}
