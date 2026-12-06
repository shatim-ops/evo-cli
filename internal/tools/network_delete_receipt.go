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
	if d.observed || mc.DeleteOperation != "" && mc.deleting(d.eng) {
		return true
	}
	return len(mc.CreateDoneMAC) > 0 && hmac.Equal(mc.CreateDoneMAC, mc.createDoneMAC(d.eng)) && clock.Since(time.Unix(0, mc.CreateDoneAt)) > madeListGrace
}

func (d *networkDeletion) replace(ctx context.Context, next *madeCall) bool {
	mc := d.made
	lock, err := intent.LockCreate(ctx, d.intentDir, networkLockScope(mc.Tool, projectscope.Canonical(mc.ProjectID), mc.Target))
	if err != nil {
		return false
	}
	defer lock.Close()
	current, err := config.ReadFileNoFollow(d.file)
	if err != nil || !bytes.Equal(current, d.before) {
		return false
	}
	if next == nil {
		forgetMadeOf(d.intentDir, d.file)
		return true
	}
	data, err := json.Marshal(next)
	if err != nil || config.WriteFileAtomic(d.file, data, 0600) != nil {
		return false
	}
	d.before, d.made = data, *next
	return true
}

// Publish the resource seen by the delete before sending it. A concurrent
// create may inspect the resource while the service still handles the DELETE.
func (d *networkDeletion) bindDelete(ctx context.Context, id, op string) bool {
	mc := d.made
	if op == "" {
		mc.DeleteStartedAt = clock.Now().UnixNano()
	}
	mc.ID = id
	mc.OperationMAC = mc.operationMAC(d.eng)
	mc.DeleteOperation = op
	mc.DeleteMAC = mc.deleteMAC(d.eng)
	return len(mc.DeleteMAC) > 0 && d.replace(ctx, &mc)
}

// A completed deletion can release the matching creation. An asynchronous
// acknowledgment binds its operation to the observed ID for a later poll.
func (r *Registry) networkDeletePlan(create string, plan Planner) Planner {
	return func(ctx context.Context, args map[string]any) (*Plan, error) {
		receipts := r.deletionReceipts(ctx, create)
		p, err := plan(ctx, args)
		if err != nil || len(receipts) == 0 {
			return p, err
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
					d.replace(ctx, nil)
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
			// A repeated delete keeps the original operation available across
			// restarts, including while its first HTTP response is in flight.
			if async && previous.deleting(d.eng) && !r.staleDeleteOperation(ctx, previous) {
				return deleteProgress(previous, id, "deleting"), false
			}
			if async && !d.bindDelete(ctx, id, "") {
				return safeRetryStop(false), true
			}
			answer, failed := run(ctx)
			if failed {
				if async && !answerOutcomeUnknown(answer) {
					d.replace(ctx, &previous)
				}
				return answer, true
			}
			switch st := answerStatus(answer); {
			case p.deleteDone || st == "deleted" || st == "already_deleted":
				d.replace(ctx, nil)
			case st == "deleting":
				if op := answerOperationID(answer); op != "" {
					d.bindDelete(ctx, id, op)
					if r.projectBound {
						r.ops.rememberOwner(groupOf(tool), op, d.made.operationOwner())
					}
				}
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
		z, e := r.dnsRecordZone(ctx, zone, stringArg(args, "type"))
		if e != nil {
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
		if gone {
			_, err := readDNSRecord(ctx, z.client, z.visibility, id)
			if !dnsRecordGone(err) {
				return false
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

// A live lookup can settle an earlier create but cannot finish its accepted
// delete. Keep the receipt and its operation authorization through list lag.
func (r *Registry) pendingNetworkDelete(ctx context.Context, mc madeCall, eng *engine.Engine, listedID string, complete bool) string {
	if !mc.deleting(eng) || mc.DeleteOperation != "" && mc.DeleteOperation == mc.OperationID {
		return safeRetryStop(false)
	}
	if complete && listedID == "" && r.staleDeleteOperation(ctx, mc) {
		return ""
	}
	return deleteProgress(mc, listedID, "waiting")
}

func (r *Registry) staleDeleteOperation(ctx context.Context, mc madeCall) bool {
	started := mc.StartedAt
	if mc.DeleteStartedAt != 0 {
		started = time.Unix(0, mc.DeleteStartedAt)
	}
	age := clock.Since(started)
	if age > madeMaxAge {
		return true
	}
	if age <= madeListGrace || mc.DeleteOperation == "" {
		return false
	}
	op, _ := r.Lookup(receiptOperation(mc.Tool))
	readCtx, cancel := context.WithTimeout(httpretry.Once(ctx), goingOnLimit)
	defer cancel()
	read, bad := op.Handler(context.WithValue(readCtx, createReceiptRead{}, true), map[string]any{"operation_id": mc.DeleteOperation})
	return bad && madeNotFound(read)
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

func (r *Registry) networkOperation(ctx context.Context, create string, args map[string]any, get func(context.Context) (any, error)) (string, bool) {
	var proof *networkDeletion
	id := stringArg(args, "operation_id")
	if ctx.Value(createReceiptRead{}) == nil {
		for _, d := range r.deletionReceipts(ctx, create) {
			created := d.made.OperationID == id
			deleted := d.made.DeleteOperation == id && d.made.deleting(d.eng)
			if !created && !deleted {
				continue
			}
			if proof != nil || created && deleted {
				proof = nil
				break
			}
			proof = &d
		}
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
			mc.DeleteOperation, mc.DeleteStartedAt, mc.DeleteMAC = "", 0, nil
			proof.replace(ctx, &mc)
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
