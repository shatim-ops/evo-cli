// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// madeCall is a create the platform took whose operation goes on: the same
// call again reads it instead of sending a second create (Астра #1963, the
// full audit of 14.11, finding 01; release plan 1.9, the line of #1992).
// It is kept beside the intents, not as one: the record of the call closes
// when the call answers, as every record does. One file per call (madeKey).
type madeCall struct {
	Tool           string         `json:"tool"`
	Name           string         `json:"name,omitempty"`
	Target         string         `json:"target,omitempty"`
	ProjectID      string         `json:"project_id,omitempty"`
	KeyFingerprint string         `json:"key_fingerprint,omitempty"`
	Key            *state.Maker   `json:"key,omitempty"`
	ID             string         `json:"id"`
	OperationID    string         `json:"operation_id,omitempty"`
	OperationMAC   []byte         `json:"operation_mac,omitempty"`
	Next           string         `json:"next"`
	NextArgs       map[string]any `json:"next_args,omitempty"`
	StartedAt      time.Time      `json:"started_at"`
}

// madeMaxAge bounds the life of a file of a create going on: older, it is
// not read and goes, and the call is planned as any other («Риск»,
// conclusion 268, 2). The longest wait evo takes for a create of its own is
// 30 minutes (restoreHeldLimit): four times that. A bound of evo, not a
// statement of the platform.
const madeMaxAge = 2 * time.Hour

// madeListGrace is how long a read that lists nothing for the id is taken
// for a list that does not show the resource yet, not for a resource gone
// («Риск», conclusion 268, 1): the list and its lag look the same. A bound
// of evo, not a statement of the platform; past it, the empty read is an
// answer.
const madeListGrace = 10 * time.Minute

// MadeDir is the directory of the creates going on in root (rememberMade):
// a part of the intents' directory, so whatever clears the intents clears
// it too; the reader of the intents skips it (intent.Pending reads *.json).
func MadeDir(root string) string { return filepath.Join(intent.Dir(root), "made") }

// madeName is the form of a name madeKey makes.
var madeName = regexp.MustCompile(`^[0-9a-f]{24}\.json$`)

// madeKey is the file of the call of tool with the canonical arguments
// canon (canonArgs) on the resource name, target: the same call, the same
// file; its project and key are in it. Values are hashed, not written in
// the name.
func madeKey(tool string, canon []byte, name, target string) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(tool), canon, []byte(name), []byte(target)} {
		h.Write(part)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil)[:12]) + ".json"
}

// madeGoesOn tells the answer of a create whose resource the platform took
// (the answer names its id) and whose operation goes on in the read of
// another tool, its next step — or, with no step named, in the declared
// list of the resource while the answer says creating or waiting: what a
// repeat of the call reads instead of creating again. A PostgreSQL backup
// can have a receipt for its operation before its backup ID is known.
func madeGoesOn(tool, answer string) (id, next string, nextArgs map[string]any, ok bool) {
	if _, isCreate := createdOf(tool); !isCreate || answerReason(answer) != "" {
		return "", "", nil, false
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return "", "", nil, false
	}
	next, _ = m["next_tool"].(string)
	nextArgs, _ = m["next_args"].(map[string]any)
	id = createdID(tool, m)
	if id == "" && next != "" && next == receiptOperation(tool) {
		op := stringArg(m, "operation_id")
		return "", next, nextArgs, op != "" && op == stringArg(nextArgs, "operation_id")
	}
	if id == "" || next == tool {
		return "", "", nil, false
	}
	if tool == "snat_create" && next == "" {
		c, _ := createdOf(tool)
		return id, c.list, nil, true
	}
	if next == "" {
		// An answer that says the resource is on its way and names no
		// step: the declared list of the resource is the read, when it
		// needs no parent.
		c, _ := createdOf(tool)
		if st, _ := m["status"].(string); (st != "creating" && st != "waiting") || c.list == "" || len(c.listArgs) > 0 {
			return "", "", nil, false
		}
		next, nextArgs = c.list, nil
	}
	return id, next, nextArgs, true
}

// These creates may return an operation before the resource has its own ID.
func receiptOperation(tool string) string {
	switch tool {
	case "dns_record_create":
		return "dns_operation"
	case "vpc_route_create":
		return "vpc_operation"
	case "pg_backup_create":
		return "pg_operation"
	}
	return ""
}

// madeEnded tells a read of the step of a create that says nothing goes
// on: the resource is not found by the read (NOT_FOUND), it or its
// operation is in a state of error, its operation is done with an error,
// or — past madeListGrace — a read by id lists none of it, the read of
// the operation (op) does not find it, or the operation is done and the
// list before the step was read (listRead) and does not show it: made,
// then gone (A19-8, #2428). A list that did not answer tells nothing of
// the resource: the file stays («Риск», conclusion 405, У1). An
// operation not found sooner is
// one the platform does not show yet, not a resource gone: it goes on, as
// a list that lags («Риск», conclusion 310, У1). A read that fails
// otherwise tells nothing.
func madeEnded(read string, isErr bool, age time.Duration, op, listRead bool) bool {
	if isErr {
		return madeNotFound(read) && (!op || age > madeListGrace)
	}
	var m map[string]any
	if json.Unmarshal([]byte(read), &m) != nil {
		return false
	}
	for _, k := range []string{"status", "state"} {
		if st, _ := m[k].(string); st != "" && (madeKind(st) == stateFailed || strings.EqualFold(st, "failed")) {
			return true
		}
	}
	// The read of an operation (*_operation): done with an error; done
	// with none past the grace of a list that lags.
	if done, _ := m["done"].(bool); done {
		if _, _, failed := opFailure(m["error"]); failed || (op && listRead && age > madeListGrace) {
			return true
		}
	}
	count, counted := m["count"].(float64)
	return counted && count == 0 && age > madeListGrace
}

// madeNotFound tells a refusal of a read that does not find what it reads.
func madeNotFound(read string) bool {
	reason := answerReason(read)
	return reason == clierrors.CodeNotFound || reason == clierrors.CodeVMNotFound
}

// rememberMade keeps the create of the call of record rec when its answer
// goes on. A false result means that the accepted create has no durable
// receipt. Its sent intent can then continue to guard its target.
func (r *Registry) rememberMade(rec intent.Intent, answer string, eng *engine.Engine) bool {
	id, next, nextArgs, ok := madeGoesOn(rec.Tool, answer)
	root, rooted := r.stateDir()
	if !ok {
		return true
	}
	if !rooted || rec.Key == nil || !r.admitRecordProject(rec.ProjectID) {
		return false
	}
	// The consent of this call is not kept: a later call gives its own,
	// or none (A19-1).
	nextArgs = withoutConsent(nextArgs)
	mc := madeCall{Tool: rec.Tool, Name: rec.Name, Target: rec.Target, ProjectID: rec.ProjectID, Key: rec.Key, KeyFingerprint: rec.KeyFingerprint,
		ID: id, Next: next, NextArgs: nextArgs, StartedAt: clock.Now()}
	if networkCreate(rec.Tool) && next == receiptOperation(rec.Tool) {
		mc.OperationID = stringArg(nextArgs, "operation_id")
		mc.OperationMAC = mc.operationMAC(eng)
		if r.projectBound {
			r.ops.rememberOwner(groupOf(next), mc.OperationID, mc.operationOwner())
		}
	}
	b, err := json.Marshal(mc)
	dir := MadeDir(root)
	if err != nil || os.MkdirAll(dir, 0o700) != nil {
		return false
	}
	key := madeKey(rec.Tool, rec.Canon, rec.Name, rec.Target)
	if networkCreate(rec.Tool) {
		key = networkMadeKey(mc)
	} else if r.projectBound {
		key = projectMadeKey(key, rec.ProjectID)
	}
	if r.projectBound || networkCreate(rec.Tool) {
		previous, err := config.ReadFileNoFollow(filepath.Join(dir, key))
		if !errors.Is(err, os.ErrNotExist) {
			var prior madeCall
			if err != nil || json.Unmarshal(previous, &prior) != nil || projectscope.Canonical(rec.ProjectID) != projectscope.Canonical(prior.ProjectID) {
				return false
			}
			if networkCreate(rec.Tool) {
				if prior.Tool != rec.Tool || !prior.sameNetworkMaker(eng) {
					return false
				}
			} else if !(intent.Intent{Key: prior.Key, KeyFingerprint: prior.KeyFingerprint}).SameMaker(rec.Key, rec.KeyFingerprint) {
				return false
			}
		}
	}
	return config.WriteFileAtomic(filepath.Join(dir, key), b, 0o600) == nil
}

func (mc madeCall) sameNetworkMaker(eng *engine.Engine) bool {
	if eng == nil {
		return false
	}
	fingerprint := makerFingerprint(eng)
	if mc.KeyFingerprint != "" && mc.KeyFingerprint != fingerprint {
		return false
	}
	return (intent.Intent{Key: mc.Key, KeyFingerprint: mc.KeyFingerprint}).SameMaker(eng.Maker(), fingerprint)
}

// A bound server can recover an operation after restart only if the
// creating credential attests to this exact operation and admitted target.
// A project ID or display key copied into a local file cannot authorize it.
func (mc madeCall) operationMAC(eng *engine.Engine) []byte {
	if eng == nil || eng.Config.Secret == "" || mc.OperationID == "" {
		return nil
	}
	b, err := json.Marshal([]string{mc.Tool, mc.ProjectID, mc.KeyFingerprint, mc.Name, mc.Target, mc.ID, mc.OperationID})
	if err != nil {
		return nil
	}
	h := hmac.New(sha256.New, []byte(eng.Config.Secret))
	h.Write([]byte("evo/network-operation/v1\x00"))
	h.Write(b)
	return h.Sum(nil)
}

func networkReceipt(in intent.Intent) madeCall {
	return madeCall{Tool: in.Tool, ProjectID: in.ProjectID, Key: in.Key, KeyFingerprint: in.KeyFingerprint,
		Name: in.Name, Target: in.Target, ID: in.AcceptedID, OperationID: in.AcceptedOperation, OperationMAC: in.OperationMAC}
}

func (mc madeCall) operationOwner() operationOwner {
	return operationOwner{project: projectscope.Canonical(mc.ProjectID), fingerprint: mc.KeyFingerprint}
}

// An operation GET carries no project. A signed receipt lets its caller read
// the same accepted operation after restarting without a permitted default.
func (r *Registry) savedNetworkOperation(ctx context.Context, group, id string) (operationOwner, bool) {
	root, ok := r.stateDir()
	if !ok || id == "" {
		return operationOwner{}, false
	}
	var owner operationOwner
	verify := func(mc madeCall) {
		if !networkCreate(mc.Tool) || receiptOperation(mc.Tool) != group+"_operation" || mc.OperationID != id ||
			mc.ProjectID == "" || !r.admitRecordProject(mc.ProjectID) || len(mc.OperationMAC) == 0 {
			return
		}
		candidate := mc.operationOwner()
		eng, err := r.engineFor(withCallProject(ctx, candidate.project), nil)
		if err != nil || eng == nil || projectscope.Canonical(eng.Config.ProjectID) != candidate.project ||
			candidate.fingerprint == "" || !mc.sameNetworkMaker(eng) || !hmac.Equal(mc.OperationMAC, mc.operationMAC(eng)) {
			return
		}
		if owner.project != "" && owner != candidate {
			owner.conflict = true
			return
		}
		owner = candidate
	}
	dir := MadeDir(root)
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !madeName.MatchString(entry.Name()) || !entry.Type().IsRegular() {
			continue
		}
		data, err := config.ReadFileNoFollow(filepath.Join(dir, entry.Name()))
		var mc madeCall
		if err == nil && json.Unmarshal(data, &mc) == nil && entry.Name() == networkMadeKey(mc) {
			verify(mc)
		}
	}
	for _, dir := range intent.Dirs(root) {
		for _, in := range intent.Records(dir, r.admitRecordProject) {
			if in.AcceptedOperation == id {
				verify(networkReceipt(in))
			}
		}
	}
	return owner, owner.project != ""
}

// Recover a read-only next step from an accepted create whose other
// receipt could not be saved. Known acceptance never grants another send.
func (r *Registry) acceptedNetworkStop(ctx context.Context, in intent.Intent, eng *engine.Engine) string {
	if r.projectBound && (in.ProjectID == "" || callProject(ctx) != projectscope.Canonical(in.ProjectID)) {
		return safeRetryStop(false)
	}
	mc := networkReceipt(in)
	out := map[string]any{"status": "waiting", "message": i18n.T(
		"The cloud accepted the earlier create. Read its progress before making any change.",
		"Облако приняло предыдущий запрос создания. Прежде чем продолжить, проверьте его результат.")}
	next := decls[in.Tool].Created.list
	args := map[string]any{}
	switch in.Tool {
	case "dns_record_create":
		args["zone_id"] = strings.TrimPrefix(in.Target, "zone_id=")
	case "vpc_route_create":
		args["vpc_id"] = strings.TrimPrefix(in.Target, "vpc_id=")
	}
	ref := map[string]any{"tool": in.Tool}
	if in.AcceptedID != "" {
		ref["id"] = in.AcceptedID
	}
	if opTool := receiptOperation(in.Tool); opTool != "" && mc.OperationID != "" &&
		(!r.projectBound || len(mc.OperationMAC) > 0 && hmac.Equal(mc.OperationMAC, mc.operationMAC(eng))) {
		if r.projectBound {
			op, _ := r.Lookup(opTool)
			r.ops.rememberOwner(op.Group, mc.OperationID, mc.operationOwner())
		}
		next = opTool
		args = map[string]any{"operation_id": mc.OperationID, "wait_seconds": opWaitMaxSeconds}
		ref["operation_id"] = mc.OperationID
	}
	out["repeat_of"] = ref
	nextStep(out, next, args)
	return toJSON(out)
}

// A gateway occupies two independent slots. Use half of the 24 hex digits
// for each project-scoped slot, so a damaged receipt can still block an
// overlapping gateway without requiring its unreadable JSON.
const gatewaySlotDigits = 12

func networkMadeKey(mc madeCall) string {
	if mc.Tool == "snat_create" {
		project := []byte(projectscope.Canonical(mc.ProjectID))
		name := madeKey(mc.Tool, project, mc.Name, "")
		zone := madeKey(mc.Tool, project, "", mc.Target)
		return name[:gatewaySlotDigits] + zone[gatewaySlotDigits:]
	}
	return projectMadeKey(madeKey(mc.Tool, nil, mc.Name, mc.Target), mc.ProjectID)
}

// A scoped write has its own file even when an older installation recorded
// the same arguments under another project.
func projectMadeKey(key, project string) string {
	return madeKey(key, []byte(projectscope.Canonical(project)), "", "")
}

// madeStepReads tells that step, a read, is one the repeat of create runs
// from a file of made/: a closed list per create — its declared list, its
// declared read by id (created.read), or an operation of its group — and
// none that holds a secret or does something besides (Sensitive,
// SideEffects: k8s_kubeconfig mints a token). A file of the key of the
// call still names any tool: another is named, not run, and its answer
// does not stand for the repeat's (A19-42, #2470; «Риск», 393).
func (r *Registry) madeStepReads(create string, step Tool) bool {
	c, ok := createdOf(create)
	if !ok || step.Decl.Sensitive || step.Decl.SideEffects != "" {
		return false
	}
	if step.Name == c.list || step.Name == c.read {
		return true
	}
	ct, ok := r.Lookup(create)
	return ok && step.Group == ct.Group && slices.ContainsFunc(step.Decl.IDArgs, func(a idArg) bool { return a.kind == kindOperation })
}

// madeByKey tells that the key cur wrote the file of made/ whose key is m:
// a field both name — the account, else the Key ID — is the same. A file
// whose key names nothing cur knows too — empty, or another account the
// key of the call does not name — is not evo's own: what a cloned
// directory of the state, or anyone who writes in it, may bring. Unlike
// Maker.Other, «unknown» is not «the same» here: the file names a step to
// run (A19-1, #2418).
func madeByKey(m, cur *state.Maker) bool {
	switch {
	case m == nil || cur == nil:
		return false
	case m.ServiceAccountID != "" && cur.ServiceAccountID != "":
		return m.ServiceAccountID == cur.ServiceAccountID
	case m.KeyID != "" && cur.KeyID != "":
		return m.KeyID == cur.KeyID
	}
	return false
}

// findMade checks both filename formats. A shared directory can contain a
// legacy entry for a different project and a newer project-specific entry
// for the same arguments. Only the newest eligible record can settle a repeat.
func (r *Registry) findMade(dir, key, project string, eng *engine.Engine, entries []os.DirEntry) (mc madeCall, file string, uncertain bool) {
	names := []string{key}
	if project != "" {
		names = append(names, projectMadeKey(key, project))
	} else if !r.projectBound {
		// A resource addressed solely by ID has no caller project in an
		// unrestricted session. Its scoped file still binds the arguments
		// to the stored project through the filename hash.
		for _, entry := range entries {
			if entry.Name() != key && madeName.MatchString(entry.Name()) {
				names = append(names, entry.Name())
			}
		}
	}
	cur, fingerprint := eng.Maker(), makerFingerprint(eng)
	for _, name := range names {
		path := filepath.Join(dir, name)
		b, err := config.ReadFileNoFollow(path)
		var candidate madeCall
		if err != nil || json.Unmarshal(b, &candidate) != nil {
			continue
		}
		p := projectscope.Canonical(candidate.ProjectID)
		scoped := name != key
		if scoped && (p == "" || name != projectMadeKey(key, p)) {
			continue
		}
		if r.projectBound || project != "" || !scoped {
			if p != projectscope.Canonical(project) {
				continue
			}
		}
		if scoped || r.projectBound {
			identity := intent.Intent{Key: candidate.Key, KeyFingerprint: candidate.KeyFingerprint}
			if !identity.SameMaker(cur, fingerprint) {
				// A restricted caller cannot settle another principal's create.
				// Sending again would leave the first record in place and the
				// new create without a recoverable receipt.
				if r.projectBound || !identity.DifferentMaker(cur, fingerprint) {
					uncertain = true
				}
				continue
			}
		} else if !madeByKey(candidate.Key, cur) {
			continue
		}
		if file != "" && project == "" && mc.ProjectID != candidate.ProjectID {
			return madeCall{}, "", true
		}
		if file == "" || candidate.StartedAt.After(mc.StartedAt) {
			mc, file = candidate, path
		}
	}
	return mc, file, uncertain
}

// A change of TTL or next hop still addresses the original resource. A
// gateway can also conflict by either its name or its availability zone.
// Earlier receipts may lack a complete target or a verified project/key.
// Keep such a receipt local without disclosing or following its next step.
func findNetworkMade(dir string, entries []os.DirEntry, want madeCall, eng *engine.Engine, includeUnscoped bool) (mc madeCall, file string, uncertain bool) {
	key := networkMadeKey(want)
	for _, entry := range entries {
		if !madeName.MatchString(entry.Name()) {
			continue
		}
		fileName := entry.Name()
		mayOverlap := fileName == key
		if want.Tool == "snat_create" {
			mayOverlap = fileName[:gatewaySlotDigits] == key[:gatewaySlotDigits] || fileName[gatewaySlotDigits:] == key[gatewaySlotDigits:]
		}
		path := filepath.Join(dir, fileName)
		b, err := config.ReadFileNoFollow(path)
		var candidate madeCall
		if err != nil || json.Unmarshal(b, &candidate) != nil {
			if mayOverlap {
				return madeCall{}, "", true
			}
			continue
		}
		p := projectscope.Canonical(candidate.ProjectID)
		if candidate.Tool != want.Tool || (p == "" && !includeUnscoped) || (p != "" && p != projectscope.Canonical(want.ProjectID)) ||
			!networkTargetsOverlap(want.Tool, want.Name, want.Target, candidate.Name, candidate.Target) {
			if mayOverlap {
				return madeCall{}, "", true
			}
			continue
		}
		if p == "" || file != "" || entry.Name() != networkMadeKey(candidate) || !candidate.sameNetworkMaker(eng) {
			return madeCall{}, "", true
		}
		mc, file = candidate, path
	}
	return mc, file, false
}

// repeatOfMade answers a call of tool name whose same call before was
// taken by the platform and goes on (rememberMade): it reads the step of
// that operation and sends no second create — the consent given was to one
// resource. What the list shows by the name is made: its file goes, and
// the call goes on as any other — the plan of the tool answers the name
// taken. A call by the same name with other arguments is another create,
// the person's to make: another file. ok false when there is none.
func (r *Registry) repeatOfMade(ctx context.Context, name string, args map[string]any) (text string, isErr, ok bool) {
	if _, isCreate := createdOf(name); !isCreate {
		return "", false, false
	}
	root, rooted := r.stateDir()
	if !rooted {
		return "", false, false
	}
	// No create goes on here: nothing is read and no engine is built — the
	// call is planned as any other.
	entries, err := os.ReadDir(MadeDir(root))
	if err != nil && !errors.Is(err, os.ErrNotExist) && networkCreate(name) {
		return safeRetryStop(false), true, true
	}
	if len(entries) == 0 {
		return "", false, false
	}
	resource, target, err := r.resourceOf(ctx, name, args)
	if err != nil || (resource == "" && target == "") {
		return "", false, false
	}
	eng, _ := r.engineOfProjectCall(ctx, args)
	if eng == nil {
		return "", false, false
	}
	project := projectOfCall(eng, intent.Intent{Tool: name, Name: resource, Target: target}, args)
	if proved := callProject(ctx); proved != "" {
		project = proved
	}
	if !r.admitRecordProject(project) {
		return "", false, false
	}
	network := networkCreate(name)
	var mc madeCall
	var file string
	var uncertain bool
	if network {
		want := madeCall{Tool: name, Name: resource, Target: target, ProjectID: project}
		admitted, byID := targetOfCall(ctx, name)
		mc, file, uncertain = findNetworkMade(MadeDir(root), entries, want, eng, !r.projectBound || byID && admitted.matches(target))
	} else {
		key := madeKey(name, r.canonArgs(name, args), resource, target)
		mc, file, uncertain = r.findMade(MadeDir(root), key, project, eng, entries)
	}
	if file == "" {
		if uncertain {
			return safeRetryStop(false), true, true
		}
		return "", false, false
	}
	if network && r.projectBound && receiptOperation(name) != "" {
		if mc.Next != receiptOperation(name) || mc.OperationID == "" || mc.OperationID != stringArg(mc.NextArgs, "operation_id") ||
			len(mc.OperationMAC) == 0 || !hmac.Equal(mc.OperationMAC, mc.operationMAC(eng)) {
			return safeRetryStop(false), true, true
		}
	}
	// forget drops the file: nothing goes on, or nothing is known.
	forget := func() { _ = os.Remove(file) }
	if !network && clock.Since(mc.StartedAt) > madeMaxAge {
		forget()
		return "", false, false
	}
	in := intent.Intent{Tool: name, Name: mc.Name, Target: mc.Target, ProjectID: mc.ProjectID}
	listSaid, listed, listedID := r.checkByList(ctx, in, mc.ProjectID)
	if listed && (!network || listedID != "" && (mc.ID == "" || mc.ID == listedID)) {
		forget()
		if network {
			fields := map[string]any{"existing_id": listedID}
			if mc.Name == resource && mc.Target == target {
				fields[decls[name].Created.lostField()] = listedID
			}
			return errAnswer(clierrors.New(clierrors.CodeUsage, i18n.T("The network resource already exists.", "Сетевой ресурс уже существует."), listSaid), fields), true, true
		}
		return "", false, false
	}
	ref, refField := mc.ID, "id"
	if network && mc.ID == "" && mc.Next == receiptOperation(name) {
		ref, refField = stringArg(mc.NextArgs, "operation_id"), "operation_id"
	}
	if name == "pg_backup_create" && mc.Next == "pg_operation" {
		op := stringArg(mc.NextArgs, "operation_id")
		// Older records may have saved the cluster ID as the backup ID.
		if op != "" && !pgBackupID(mc.ID, stringArg(args, "cluster_id"), op) {
			ref, refField = op, "operation_id"
		}
	}
	display := resource
	if network {
		display = mc.Name
	}
	if name == "dns_record_create" {
		display = strings.ReplaceAll(display, "\x00", " ")
	}
	said := i18n.Tf("An earlier %s of %s was taken by the platform as %s and its outcome is not known yet: no second create was sent; this is its progress.",
		"Предыдущий вызов %s для %s принят платформой как %s, его исход ещё неизвестен: второе создание не отправлено; ниже — его ход.",
		name, quoteCloud(display), quoteCloud(ref))
	out := map[string]any{"message": said}
	// The step runs only as a read: the call that repeats has not
	// consented to anything, whatever the file holds. A step that changes
	// the resource (disk_attach of disk_create with attach_to) is named,
	// with no consent, for the caller to take (A19-1, #2418).
	step := withoutConsent(mc.NextArgs)
	if network && receiptOperation(name) != "" && mc.OperationID != "" && mc.Next == receiptOperation(name) {
		step = map[string]any{"operation_id": mc.OperationID, "wait_seconds": opWaitMaxSeconds}
	}
	t, found := r.Lookup(mc.Next)
	writes := found && (t.Mutating || NeedsConsent(t, step))
	reads := found && t.Handler != nil && !writes && r.madeStepReads(name, t)
	switch {
	case writes:
		// No consent is told here: the step asks for it with its own
		// preview («Риск», conclusion 379).
		out["message"] = said + " " + i18n.Tf("Its next step, %s, needs its own consent: it was not run.",
			"Его следующему шагу, %s, нужно своё согласие: он не выполнен.", mc.Next)
	case found && !reads:
		out["message"] = said + " " + i18n.Tf("Its next step, %s, does not read this resource: it was not run.",
			"Его следующий шаг, %s, не читает этот ресурс: он не выполнен.", mc.Next)
	}
	// The full gateway list has already been checked against its name,
	// zone and ID. A second read filtered by ID alone cannot establish
	// more about the accepted gateway.
	if reads && name != "snat_create" {
		if network && r.projectBound && mc.Next == receiptOperation(name) {
			r.ops.rememberOwner(t.Group, mc.OperationID, mc.operationOwner())
		}
		read, readErr := t.Handler(ctx, maps.Clone(step))
		// The read says the resource is not there, or its operation
		// failed: nothing goes on, the file goes, and the call is planned
		// as any other — a new create («Риск», conclusion 268, 1).
		// listSaid: the list answered (checkByList says "" of a list not
		// read).
		if !network && madeEnded(read, readErr, clock.Since(mc.StartedAt), strings.HasSuffix(mc.Next, "_operation"), listSaid != "") {
			forget()
			return "", false, false
		}
		var m map[string]any
		switch {
		case readErr && madeNotFound(read):
			// An operation the platform does not show yet (madeEnded):
			// its NOT_FOUND would read as the resource gone — the answer
			// is waiting, the read the next step («Риск», conclusion 310).
			out["note"] = i18n.T("The platform does not show the operation yet; read it again in a minute.",
				"Платформа ещё не показывает операцию; прочитайте её снова через минуту.")
		case json.Unmarshal([]byte(read), &m) == nil:
			out = m
			if done, _ := m["done"].(bool); done {
				switch {
				case !network:
					said = i18n.Tf("An earlier %s of %s was taken by the platform as %s, and its operation is done; the list does not show it yet: no second create was sent. The list may lag for up to %d minutes: read it again; if it is still not there after that, it may have been deleted — whether to create it anew is the person's decision.",
						"Предыдущий вызов %s для %s принят платформой как %s, и его операция завершена; список его пока не показывает: второе создание не отправлено. Список может отставать до %d минут: прочитайте его снова; если его там и после этого нет, он, возможно, удалён — создавать ли заново, решает человек.",
						name, quoteCloud(display), quoteCloud(ref), int(madeListGrace/time.Minute))
				case !readErr && mc.OperationID == stringArg(m, "id"):
					said = i18n.Tf("Operation %s has finished. The list has not confirmed the network resource yet. No second create was sent.",
						"Операция %s завершена. Список ещё не подтвердил сетевой ресурс. Второй запрос создания не отправлен.", quoteCloud(mc.OperationID))
					if _, _, failed := opFailure(m["error"]); failed {
						forget()
						out["status"] = "failed"
					}
				}
			}
			if was, _ := m["message"].(string); was != "" {
				said += " " + was
			}
			out["message"] = said
			isErr = readErr
		default:
			isErr = readErr
		}
	}
	if out["status"] == nil {
		out["status"] = "waiting"
	}
	out["repeat_of"] = map[string]any{"tool": name, refField: ref, "started_at": mc.StartedAt.UTC().Format(time.RFC3339)}
	nextStep(out, mc.Next, step)
	return toJSON(out), isErr, true
}

// A delete may clear only a network receipt whose project and maker are
// established by this call. A gateway delete includes the engine project
// in the request, even without a project-bound server.
func (r *Registry) madeDeleteOwner(in intent.Intent, eng *engine.Engine) func(madeCall) bool {
	same := r.sameRecordProject(in.ProjectID)
	return func(mc madeCall) bool {
		if !networkCreate(mc.Tool) {
			return same == nil || same(mc.ProjectID)
		}
		project := in.ProjectID
		if project == "" && in.Tool == "snat_delete" && eng != nil {
			project = eng.Config.ProjectID
		}
		return project != "" && projectscope.Canonical(project) == projectscope.Canonical(mc.ProjectID) &&
			r.admitRecordProject(project) && mc.sameNetworkMaker(eng)
	}
}

// forgetMadeOf takes away the files of creates going on whose resource the
// delete tool name, called with args, answered gone: the repeat of such a
// create would wait on what is no more (A19-8, #2428). A file names its
// resource by the id the platform gave (madeCall.ID). «deleted» is the
// platform's word that it took the delete: the file goes at once.
// «already_deleted» is a read that found nothing, and within madeListGrace
// of the create that is the list's lag as much as a resource gone — the
// file stays, or the repeat of the create would send a second, paid one
// (A19-47; madeGone keeps the same bound for the repeat's own read).
func forgetMadeOf(root, name string, args map[string]any, answer string, owned func(madeCall) bool) {
	d := decls[name].Delete
	id := stringArg(args, d.arg)
	st := answerStatus(answer)
	if d.arg == "" || id == "" || (st != "deleted" && st != "already_deleted") {
		return
	}
	dir := MadeDir(root)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		// Only a name of the form madeKey makes: the directory is read, and
		// what it lists is not a path to remove (FB180-1).
		if !madeName.MatchString(e.Name()) {
			continue
		}
		file := filepath.Join(dir, e.Name())
		b, err := config.ReadFileNoFollow(file)
		var mc madeCall
		if err != nil || json.Unmarshal(b, &mc) != nil || mc.ID != id || (owned != nil && !owned(mc)) {
			continue
		}
		if decls[mc.Tool].Created.delete != name {
			continue
		}
		if networkCreate(mc.Tool) {
			if owned == nil || st == "already_deleted" {
				continue
			}
			if name == "vpc_route_delete" && mc.Target != "vpc_id="+stringArg(args, "vpc_id") {
				continue
			}
		}
		if st == "already_deleted" && clock.Now().Sub(mc.StartedAt) <= madeListGrace {
			continue
		}
		_ = os.Remove(file)
	}
}
