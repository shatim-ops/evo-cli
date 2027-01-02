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
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// madeCall is a create the platform took whose operation goes on: the same
// call again reads it instead of sending a second create (Астра #1963, the
// full audit of 14.11, finding 01; release plan 1.9, the line of #1992).
// It is kept beside the intents, not as one: the record of the call closes
// when the call answers, as every record does. One file per call (madeKey).
type madeCall struct {
	Tool            string         `json:"tool"`
	ArgsVersion     int            `json:"args_version,omitempty"`
	ArgsFingerprint string         `json:"args_fingerprint,omitempty"`
	Name            string         `json:"name,omitempty"`
	Target          string         `json:"target,omitempty"`
	ProjectID       string         `json:"project_id,omitempty"`
	Visibility      string         `json:"visibility,omitempty"`
	LinkedVPCID     string         `json:"linked_vpc_id,omitempty"`
	KeyFingerprint  string         `json:"key_fingerprint,omitempty"`
	Key             *state.Maker   `json:"key,omitempty"`
	ID              string         `json:"id,omitempty"`
	OperationID     string         `json:"operation_id,omitempty"`
	OperationMAC    []byte         `json:"operation_mac,omitempty"`
	DeleteOperation string         `json:"delete_operation,omitempty"`
	DeleteStartedAt int64          `json:"delete_started_at,omitempty"`
	DeleteSender    string         `json:"delete_sender,omitempty"`
	DeleteMAC       []byte         `json:"delete_mac,omitempty"`
	CreateDoneAt    int64          `json:"create_done_at,omitempty"`
	CreateDoneMAC   []byte         `json:"create_done_mac,omitempty"`
	Next            string         `json:"next"`
	NextArgs        map[string]any `json:"next_args,omitempty"`
	StartedAt       time.Time      `json:"started_at"`
}

// madeMaxAge bounds the normal waiting window of a create going on (D113).
// Past madeMaxAge, repeatOfMade still checks the cloud before allowing a new
// create: an operation that is still running (done=false) continues to return
// status=waiting with repeat_of and keeps the file; an unconfirmed outcome
// (read error, operation done/NOT_FOUND without a list confirming absence, or
// a non-read next step) keeps the file and returns confirmation_required
// (reason CONFIRMATION_REQUIRED, CLI exit 3) without sending a second POST;
// only a confirmed failure or confirmed absence retires the file.
// The longest wait evo takes for a create of its own is 30 minutes
// (restoreHeldLimit): four times that. A bound of evo, not a statement of
// the platform.
const madeMaxAge = 2 * time.Hour

// madeListGrace is how long a read that lists nothing for the id is taken
// for a list that does not show the resource yet, not for a resource gone
// («Риск», conclusion 268, 1): the list and its lag look the same. A bound
// of evo, not a statement of the platform; past it, the empty read is an
// answer.
const madeListGrace = 10 * time.Minute

// maxReceiptFileBytes bounds a single local receipt file read from made/,
// observed/, or deleting/ so a large or corrupted file cannot exhaust memory.
const maxReceiptFileBytes = 64 * 1024

// readReceiptDir verifies that dir is an actual directory (not a regular file
// or symlink) and honours ctx cancellation before enumerating entries.
func readReceiptDir(ctx context.Context, dir string) ([]os.DirEntry, error) {
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	info, err := os.Lstat(dir)
	if err != nil {
		return nil, err
	}
	if !info.IsDir() {
		return nil, fmt.Errorf(i18n.T("%s is not a directory", "%s не является каталогом"), dir)
	}
	return os.ReadDir(dir)
}

// reservedMadeCreate reports creates that serialize target inspection,
// intent reservation, and receipt publication under an atomic per-target lock.
func reservedMadeCreate(tool string) bool {
	return tool == "ca_deploy" || tool == "cert_issue_le" || tool == "image_create"
}

func madeCreateLockScope(tool, project, resource string) string {
	return "made-create\x00" + tool + "\x00" + projectscope.Canonical(project) + "\x00" + resource
}

// madeOperationMatches verifies that an operation-read JSON payload matches
// the expected operation ID and, when resource_id is returned, matches one of
// the allowed resource IDs for the create tool's service contract. Standard
// hyphenated UUIDs compare case-insensitively while opaque non-UUID IDs keep
// case sensitivity.
func madeOperationMatches(read, expectedOpID string, allowedResourceIDs ...string) bool {
	var m map[string]any
	if json.Unmarshal([]byte(read), &m) != nil {
		return false
	}
	expectedOpID = strings.TrimSpace(expectedOpID)
	gotID := strings.TrimSpace(stringArg(m, "id"))
	if !projectscope.SameResourceID(gotID, expectedOpID) {
		return false
	}
	var allowed []string
	for _, id := range allowedResourceIDs {
		if id = strings.TrimSpace(id); id != "" {
			allowed = append(allowed, id)
		}
	}
	if len(allowed) > 0 {
		for _, key := range []string{"resource_id", "resourceId"} {
			resID := strings.TrimSpace(stringArg(m, key))
			if resID != "" && !slices.ContainsFunc(allowed, func(a string) bool { return projectscope.SameResourceID(a, resID) }) {
				return false
			}
		}
	}
	return true
}

// madeOperationAllowedResources returns the resource_id values a service's
// *_operation endpoint may legitimately report for a create receipt. For
// pg_backup_create the Managed PostgreSQL operation may identify either the
// backup itself or its parent cluster.
func madeOperationAllowedResources(tool string, mc madeCall, args map[string]any) []string {
	var allowed []string
	if id := strings.TrimSpace(mc.ID); id != "" {
		allowed = append(allowed, id)
	}
	if tool == "pg_backup_create" {
		clusterID, _ := strings.CutPrefix(mc.Target, "cluster_id=")
		clusterID = strings.TrimSpace(firstNonEmptyStr(clusterID, stringArg(args, "cluster_id")))
		if clusterID != "" && !slices.ContainsFunc(allowed, func(a string) bool { return projectscope.SameResourceID(a, clusterID) }) {
			allowed = append(allowed, clusterID)
		}
	}
	return allowed
}

// MadeDir is the directory of the creates going on in root (rememberMade):
// a part of the intents' directory, so whatever clears the intents clears
// it too; the reader of the intents skips it (intent.Pending reads *.json).
func MadeDir(root string) string { return filepath.Join(intent.Dir(root), "made") }

// madeName is the form of a name madeKey makes.
var madeName = regexp.MustCompile(`^[0-9a-f]{24}\.json$`)

// Unversioned receipts kept only the raw argument hash in their filename.
const madeArgsVersion = 1

// madeKey is the file of the call of tool with the canonical arguments
// canon (canonArgs) on the resource name, target: the same call, the same
// file; its project and key are in it. Values are hashed, not written in
// the name.
func madeKey(tool string, canon []byte, name, target string) string {
	return madeFingerprintKey(madeFingerprint(tool, canon, name, target))
}

func madeFingerprint(tool string, canon []byte, name, target string) string {
	if cp := canonicalParent(target); cp != "" {
		target = cp
	}
	return madeFingerprintRaw(tool, canon, name, target)
}

func madeKeyRaw(tool string, canon []byte, name, target string) string {
	return madeFingerprintKey(madeFingerprintRaw(tool, canon, name, target))
}

func madeFingerprintRaw(tool string, canon []byte, name, target string) string {
	h := sha256.New()
	for _, part := range [][]byte{[]byte(tool), canon, []byte(name), []byte(target)} {
		h.Write(part)
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// Keep the original file layout. A persisted fingerprint is untrusted.
func madeFingerprintKey(fingerprint string) string {
	if len(fingerprint) != 2*sha256.Size {
		return ""
	}
	if _, err := hex.DecodeString(fingerprint); err != nil {
		return ""
	}
	return strings.ToLower(fingerprint[:24]) + ".json"
}

// legacyMadeKeys returns distinct pre-canonicalization made/ keys (preserving
// raw UUID casing and optional uppercase UUID variants for ID arguments) so
// receipts written before UUID canonicalization remain discoverable after
// upgrade while keeping opaque non-UUID arguments strictly case-sensitive.
func (r *Registry) legacyMadeKeys(tool string, args map[string]any, name, target string, extra ...string) []string {
	t, _ := r.Lookup(tool)
	var keys []string
	addKey := func(k string) {
		if k != "" && !slices.Contains(keys, k) {
			keys = append(keys, k)
		}
	}
	rawCanon := r.canonArgsRawUUIDs(tool, args, extra...)
	addKey(madeKeyRaw(tool, rawCanon, name, target))
	addKey(madeKey(tool, rawCanon, name, target))

	// Collect UUID-valued ID arguments (and UUID parent target) so a receipt
	// written with uppercase UUIDs before upgrade is still found if the caller
	// repeats with lowercase UUIDs (or mixed combinations across up to 4 UUIDs).
	cleanArgs := withoutConsent(args)
	var uuidArgNames []string
	for k, v := range cleanArgs {
		if waitArgs[k] || t.CLI.SecretFiles[k] {
			continue
		}
		if sv, ok := v.(string); ok && isToolIDArg(t.Decl, k) && projectscope.IsUUID(t.Decl.normalizeDeleteSelector(k, sv)) {
			uuidArgNames = append(uuidArgNames, k)
		}
	}
	slices.Sort(uuidArgNames)
	targetArg, targetVal, hasTargetUUID := strings.Cut(target, "=")
	if !hasTargetUUID || !projectscope.IsUUID(strings.TrimSpace(targetVal)) {
		hasTargetUUID = false
	}
	totalBits := len(uuidArgNames)
	if hasTargetUUID {
		totalBits++
	}
	if totalBits > 0 && totalBits <= 4 {
		limit := 1 << totalBits
		for mask := 0; mask < limit; mask++ {
			variantArgs := maps.Clone(cleanArgs)
			for i, k := range uuidArgNames {
				sv := t.Decl.normalizeDeleteSelector(k, cleanArgs[k].(string))
				if (mask & (1 << i)) != 0 {
					variantArgs[k] = strings.ToUpper(sv)
				} else {
					variantArgs[k] = strings.ToLower(sv)
				}
			}
			variantTarget := target
			if hasTargetUUID {
				tv := strings.TrimSpace(targetVal)
				if (mask & (1 << len(uuidArgNames))) != 0 {
					variantTarget = targetArg + "=" + strings.ToUpper(tv)
				} else {
					variantTarget = targetArg + "=" + strings.ToLower(tv)
				}
			}
			vc := r.canonArgsRawUUIDs(tool, variantArgs, extra...)
			addKey(madeKeyRaw(tool, vc, name, variantTarget))
		}
	}
	return keys
}

// hasDisallowedReceiptIDRune reports whether s contains any ASCII/Unicode
// control character or Unicode line/paragraph separator that must never be
// persisted in local create receipts.
func hasDisallowedReceiptIDRune(s string) bool {
	for _, r := range s {
		if r < 0x20 || r == 0x7f || unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return true
		}
	}
	return false
}

// madeReceiptID returns the canonical resource ID permitted in local create
// receipts (made/*.json) and repeat_of metadata, or "" when raw is unsuitable.
// DNS record and VPC route receipts accept only valid UUIDs; snat_create has no
// operation ID and keeps its cloud gateway ID for repeat_of (marked in
// _untrusted); all other create receipts reject empty/placeholder values,
// control characters, and Unicode line/paragraph separators while preserving
// clean opaque cloud IDs.
func madeReceiptID(tool, raw string) string {
	switch tool {
	case "dns_record_create", "vpc_route_create":
		if hasDisallowedReceiptIDRune(raw) {
			return ""
		}
		id, ok := validCloudUUID(raw)
		if !ok {
			return ""
		}
		return id
	case "snat_create":
		return raw
	case "secret_create":
		// Secret Manager secrets are keyed by path (which legitimately contains '/').
		if raw == "" || hasDisallowedReceiptIDRune(raw) {
			return ""
		}
		for _, r := range raw {
			if unicode.IsSpace(r) {
				return ""
			}
		}
		switch strings.ToLower(raw) {
		case "<nil>", "null", "nil", "undefined", "!!":
			return ""
		}
		return raw
	default:
		if hasDisallowedReceiptIDRune(raw) {
			return ""
		}
		id, ok := validCloudID(raw)
		if !ok {
			return ""
		}
		return id
	}
}

// madeGoesOn tells the answer of a create whose resource the platform took
// (the answer names its id) and whose operation goes on in the read of
// another tool, its next step — or, with no step named, in the declared
// list of the resource while the answer says creating or waiting: what a
// repeat of the call reads instead of creating again. A backup or node
// pool can be accepted before its resource ID is known.
func madeGoesOn(tool, answer string) (id, next string, nextArgs map[string]any, ok bool) {
	c, isCreate := createdOf(tool)
	if !isCreate || answerReason(answer) != "" {
		return "", "", nil, false
	}
	var m map[string]any
	if json.Unmarshal([]byte(answer), &m) != nil {
		return "", "", nil, false
	}
	next, _ = m["next_tool"].(string)
	nextArgs, _ = m["next_args"].(map[string]any)
	id = createdID(tool, m)
	if id == "" && c.arg != "" {
		// Resources keyed by an input argument (e.g. ca_deploy by name,
		// secret_create by path) have c.id == "" so createdID returns "".
		// Prefer c.arg (matching Decl.Delete.arg for forgetDeletedMade),
		// falling back to next_args[c.arg] or c.lost (e.g. lostCreate).
		id = firstNonEmptyStr(strings.TrimSpace(stringArg(m, c.arg)), strings.TrimSpace(stringArg(nextArgs, c.arg)), strings.TrimSpace(stringArg(m, c.lost)))
	}
	id = madeReceiptID(tool, id)
	if opTool := receiptOperation(tool); opTool != "" && networkCreate(tool) {
		if op, ok := validCloudUUID(stringArg(m, "operation_id")); next == opTool && ok && projectscope.SameResourceID(op, stringArg(nextArgs, "operation_id")) {
			return id, next, nextArgs, true
		}
		if next == c.list && strings.TrimSpace(stringArg(m, "status")) == "creating" && len(c.listArgs) > 0 {
			for _, arg := range c.listArgs {
				if strings.TrimSpace(stringArg(nextArgs, arg)) == "" {
					return "", "", nil, false
				}
			}
			return id, next, nextArgs, true
		}
		return "", "", nil, false
	}
	if id == "" && next != "" && next == asyncCreateOperation(tool) {
		op, ok := validCloudUUID(stringArg(m, "operation_id"))
		if !ok {
			if opObj, isMap := m["operation"].(map[string]any); isMap {
				op, ok = validCloudUUID(stringArg(opObj, "id"))
			}
		}
		return "", next, nextArgs, ok && projectscope.SameResourceID(op, stringArg(nextArgs, "operation_id"))
	}
	if id == "" && tool == "cert_issue_le" && next == "cert_list" &&
		strings.TrimSpace(stringArg(m, "status")) == "issuing" &&
		strings.TrimSpace(stringArg(nextArgs, "name")) != "" {
		return "", next, nextArgs, true
	}
	if id == "" && next == c.list && strings.TrimSpace(stringArg(nextArgs, "cluster_id")) != "" &&
		(tool == "pg_backup_create" && stringArg(m, "status") == "backing_up" ||
			tool == "k8s_add_nodepool" && stringArg(m, "status") == "creating") {
		return "", next, nextArgs, true
	}
	if id == "" || next == tool {
		return "", "", nil, false
	}
	if tool == "snat_create" && next == "" {
		c, _ := createdOf(tool)
		return id, c.list, nil, true
	}
	if card := decls[tool].RepeatCard; next == "" && card != nil && stringArg(m, "status") == "created" {
		return id, card.listTool, listByIDArgs(id), true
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
	case "cert_issue_le":
		return "cert_operation"
	}
	return ""
}

var asyncCreateOpLookup func(string) string

func init() {
	asyncCreateOpLookup = func(tool string) string {
		return decls[tool].Created.op
	}
}

// asyncCreateOperation returns the *_operation polling tool declared on
// Decl.Created.op for any async create that may return an operation_id
// (including HTTP 202) before a resource_id is assigned.
func asyncCreateOperation(tool string) string {
	if asyncCreateOpLookup == nil {
		return ""
	}
	return asyncCreateOpLookup(tool)
}

// madeEnded tells a read of the step of a create that says nothing goes
// on: the resource is not found by the read (NOT_FOUND), it or its
// operation is in a state of error, its operation is done with an error,
// or — past madeListGrace — a complete read by id lists none of it, the read of
// the operation (op) does not find it, or the operation is done and the
// list before the step was read (listRead) and does not show it: made,
// then gone. A list that did not answer or was incomplete tells
// nothing of the resource: the file stays (D113).
// An operation not found sooner is one the platform does not show yet, not a
// resource gone: it goes on, as a list that lags.
// A read that fails otherwise tells nothing.
func madeEnded(read string, isErr bool, age time.Duration, op, listRead bool) bool {
	if isErr {
		return madeNotFound(read) && (!op || (listRead && age > madeListGrace))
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
	if !counted || count != 0 || age <= madeListGrace || !listRead {
		return false
	}
	// Filtered list reads omit "total" whenever the handler or cloud narrowed
	// the collection; never treat an unconfirmed count=0 without total as
	// confirmed absence.
	if _, hasFilters := m["filters"]; hasFilters {
		if _, hasTotal := m["total"].(float64); !hasTotal {
			return false
		}
	}
	return true
}

// madeNotFound tells a refusal of a read that does not find what it reads.
func madeNotFound(read string) bool {
	reason := answerReason(read)
	return reason == clierrors.CodeNotFound || reason == clierrors.CodeVMNotFound
}

type dnsZoneVisibilityKey struct{}

func withDNSZoneVisibility(ctx context.Context, visibility string) context.Context {
	visibility = strings.ToLower(strings.TrimSpace(visibility))
	if visibility == "" {
		return ctx
	}
	return context.WithValue(ctx, dnsZoneVisibilityKey{}, visibility)
}

func dnsZoneVisibilityOf(ctx context.Context) string {
	v, _ := ctx.Value(dnsZoneVisibilityKey{}).(string)
	return v
}

// listedCheckArgs returns extra list arguments needed to scope a create's list
// check to resources owned by tool (e.g. private images for image_create,
// matching tools_image.go).
func listedCheckArgs(tool string) map[string]any {
	if tool == "image_create" {
		return map[string]any{"type": provision.ImageTypePrivate}
	}
	return nil
}

// listedRowMatchesTool reports whether a list row belongs to the resource scope
// owned by tool (e.g. private images only for image_create).
func listedRowMatchesTool(tool string, row map[string]any) bool {
	if tool == "image_create" {
		if typ := stringArg(row, "type"); typ != "" && !strings.EqualFold(typ, provision.ImageTypePrivate) {
			return false
		}
	}
	return true
}

// listArgsFromCall builds the required parent arguments for c.list from the
// create call's args (with fallback to rec.Target when args is omitted).
func listArgsFromCall(c created, args map[string]any, target string) (map[string]any, bool) {
	if len(c.listArgs) == 0 {
		return nil, true
	}
	targetKey, targetVal, hasTarget := strings.Cut(target, "=")
	out := make(map[string]any, len(c.listArgs))
	for _, k := range c.listArgs {
		v := stringArg(args, k)
		if v == "" && hasTarget && targetKey == k {
			v = targetVal
		}
		if v == "" {
			return nil, false
		}
		out[k] = v
	}
	return out, true
}

// rememberMade keeps the create of the call of record rec when its answer
// goes on. A false result means that the accepted create has no durable
// receipt. Its sent intent can then continue to guard its target.
func (r *Registry) rememberMade(ctx context.Context, rec intent.Intent, args map[string]any, answer string, eng *engine.Engine) bool {
	id, next, nextArgs, ok := madeGoesOn(rec.Tool, answer)
	root, rooted := r.stateDir()
	if !ok {
		return true
	}
	if (acceptedTool(rec.Tool) || networkCreate(rec.Tool)) && eng != nil {
		rec.Key = receiptMaker(ctx, eng)
	}
	if !rooted || rec.Key == nil || !r.admitRecordProject(rec.ProjectID) {
		return false
	}
	// The consent of this call is not kept: a later call gives its own,
	// or none (A19-1).
	nextArgs = withoutConsent(nextArgs)
	// A read next_tool returned for a machine caller (e.g. image_get, cert_get,
	// ca_get, k8s_nodepool_get) may not belong to the closed madeStepReads list.
	// Do not persist an unpermitted read in made/; use the resource's list tool
	// (copying any required c.listArgs from args) instead so a repeat checks the
	// list without contradicting its own step. Mutating next steps (e.g.
	// disk_attach) are preserved and reported without being executed.
	if stepTool, found := r.Lookup(next); found && !stepTool.Mutating && !NeedsConsent(stepTool, nextArgs) && !r.madeStepReads(rec.Tool, stepTool) {
		if c, ok := createdOf(rec.Tool); ok && c.list != "" && !networkCreate(rec.Tool) {
			if listArgs, ok := listArgsFromCall(c, args, rec.Target); ok {
				if rec.Tool == "image_create" {
					listArgs = map[string]any{"type": provision.ImageTypePrivate}
				} else if rec.Tool == "cert_issue_le" && strings.TrimSpace(rec.Name) != "" {
					listArgs = map[string]any{"name": strings.TrimSpace(rec.Name)}
				}
				next, nextArgs = c.list, listArgs
			}
		}
	}
	mc := madeFromIntent(rec, id)
	mc.Next, mc.NextArgs = next, nextArgs
	if rec.Tool == "dns_zone_create" {
		mc.Visibility = firstNonEmptyStr(mc.Visibility, dnsVisibility(args))
		if mc.Visibility == "private" {
			mc.LinkedVPCID = projectscope.CanonicalResourceIDKey(firstNonEmptyStr(mc.LinkedVPCID, strings.TrimSpace(stringArg(args, "vpc_id"))))
		}
	}
	if networkCreate(rec.Tool) && mc.KeyFingerprint == "" && eng != nil {
		mc.KeyFingerprint = makerFingerprint(eng)
	}
	if next != "" && next == asyncCreateOperation(rec.Tool) && rec.Tool != "pg_backup_create" {
		if opID, ok := validCloudUUID(stringArg(nextArgs, "operation_id")); ok {
			mc.OperationID = opID
			nextArgs["operation_id"] = opID
			mc.NextArgs = nextArgs
			if mc.KeyFingerprint == "" && eng != nil {
				mc.KeyFingerprint = makerFingerprint(eng)
			}
			if acceptedCreate(rec.Tool) {
				mc.OperationMAC = mc.operationMAC(eng)
				if r.projectBound {
					r.ops.rememberOwner(groupOf(next), mc.OperationID, mc.operationOwner())
				}
			}
		} else if rec.Tool == "cert_issue_le" {
			mc.Next = "cert_list"
			if strings.TrimSpace(rec.Name) != "" {
				mc.NextArgs = map[string]any{"name": strings.TrimSpace(rec.Name)}
			} else {
				mc.NextArgs = nil
			}
		}
	}
	dir := MadeDir(root)
	if rec.Tool == "snat_create" && answerStatus(answer) == "created" {
		var result struct {
			LastRead string `json:"last_read_at"`
		}
		if json.Unmarshal([]byte(answer), &result) == nil && result.LastRead != "" {
			dir = readyGatewayDir(root)
		}
	}
	canon := rec.Canon
	madeTarget := rec.Target
	if rec.Tool == "dns_zone_create" && mc.Visibility == "private" && mc.LinkedVPCID != "" && stringArg(args, "vpc_id") == "" {
		canon = r.canonArgs(rec.Tool, args, "vpc_id", mc.LinkedVPCID)
		if madeTarget == "" {
			madeTarget = parentRef("vpc_id", mc.LinkedVPCID)
		}
	}
	mc.ArgsFingerprint = madeFingerprint(rec.Tool, canon, rec.Name, madeTarget)
	return r.publishMade(ctx, dir, mc, eng, rec.ProjectID != "" && projectOfCall(eng, rec, args) == "")
}

func listByIDArgs(id string) map[string]any {
	return map[string]any{"ids": []any{id}}
}

func madeFromIntent(rec intent.Intent, id string) madeCall {
	return madeCall{Tool: rec.Tool, Name: rec.Name, Target: rec.Target, ProjectID: rec.ProjectID,
		Visibility: rec.Visibility, LinkedVPCID: projectscope.CanonicalResourceIDKey(rec.LinkedVPCID),
		Key: rec.Key, KeyFingerprint: rec.KeyFingerprint, ID: madeReceiptID(rec.Tool, id),
		StartedAt: clock.Now(), ArgsVersion: madeArgsVersion, ArgsFingerprint: rec.MadeFingerprint}
}

func (r *Registry) publishMade(ctx context.Context, dir string, mc madeCall, eng *engine.Engine, scoped bool) bool {
	key := madeFingerprintKey(mc.ArgsFingerprint)
	if key == "" {
		return false
	}
	if networkCreate(mc.Tool) {
		key = networkMadeKey(mc)
	} else if r.projectBound || scoped {
		key = projectMadeKey(key, mc.ProjectID)
	} else if decls[mc.Tool].RepeatCard != nil && mc.ProjectID != "" && mc.KeyFingerprint != "" {
		key = ownerMadeKey(key, mc.ProjectID, mc.KeyFingerprint)
	}
	return r.saveMade(ctx, dir, key, mc, eng)
}

func (r *Registry) saveMade(ctx context.Context, dir, key string, mc madeCall, eng *engine.Engine) bool {
	b, err := json.Marshal(mc)
	if err != nil {
		return false
	}
	dir = filepath.Clean(dir)
	intentsDir := filepath.Dir(dir)
	subName := filepath.Base(dir)
	intentsRoot, err := intent.OpenIntentsRoot(intentsDir)
	if err != nil {
		return false
	}
	defer intentsRoot.Close()
	subRoot, err := intent.OpenPrivateSubdir(intentsRoot, dir, subName)
	if err != nil {
		return false
	}
	defer subRoot.Close()
	if r.projectBound || networkCreate(mc.Tool) {
		info, err := subRoot.Lstat(key)
		if !errors.Is(err, os.ErrNotExist) {
			if err != nil || !info.Mode().IsRegular() {
				return false
			}
			f, openErr := subRoot.Open(key)
			if openErr != nil {
				return false
			}
			previous, readErr := io.ReadAll(io.LimitReader(f, maxReceiptFileBytes+1))
			_ = f.Close()
			var prior madeCall
			if readErr != nil || len(previous) > maxReceiptFileBytes || json.Unmarshal(previous, &prior) != nil || projectscope.Canonical(mc.ProjectID) != projectscope.Canonical(prior.ProjectID) {
				return false
			}
			if networkCreate(mc.Tool) {
				if prior.Tool != mc.Tool || !prior.sameNetworkMaker(ctx, eng) {
					return false
				}
			} else if !(intent.Intent{Key: prior.Key, KeyFingerprint: prior.KeyFingerprint}).SameMaker(mc.Key, mc.KeyFingerprint) {
				return false
			}
		}
	}
	return writeFileAtomicDurableInRoot(subRoot, dir, key, b) == nil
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
		Name: in.Name, Target: in.Target, ID: in.AcceptedID, OperationID: in.AcceptedOperation, OperationMAC: in.OperationMAC, StartedAt: in.StartedAt}
}

func (mc madeCall) operationOwner() operationOwner {
	owner := operationOwner{project: projectscope.Canonical(mc.ProjectID), fingerprint: mc.KeyFingerprint}
	if mc.Key != nil {
		owner.saID = mc.Key.ServiceAccountID
	}
	return owner
}

// verifySignedOperationReceipt validates that mc is a signed receipt for an
// operation in group (and for expectedTool when non-empty), bound to an
// admitted project and eng's key. Both direct *_operation recovery and repeat
// paths use this single validator so mismatched receipts cannot register an
// owner in another service group.
func (r *Registry) verifySignedOperationReceipt(ctx context.Context, mc madeCall, expectedTool, group, opID string, eng *engine.Engine) (operationOwner, bool) {
	opID = strings.TrimSpace(opID)
	if opID == "" || eng == nil {
		return operationOwner{}, false
	}
	if expectedTool != "" && mc.Tool != expectedTool {
		return operationOwner{}, false
	}
	if !acceptedTool(mc.Tool) || acceptedOperationTool(mc.Tool) != group+"_operation" ||
		!r.admitRecordProject(mc.ProjectID) || projectscope.Canonical(mc.ProjectID) == "" ||
		projectscope.Canonical(eng.Config.ProjectID) != projectscope.Canonical(mc.ProjectID) {
		return operationOwner{}, false
	}
	return r.recoveredOwner(ctx, mc, eng, opID)
}

// An operation GET carries no project. A signed receipt lets its caller read
// the same accepted operation after restarting without a permitted default.
func (r *Registry) savedNetworkOperation(ctx context.Context, group, id string) (operationOwner, bool) {
	id = strings.TrimSpace(id)
	root, ok := r.stateDir()
	if !ok || id == "" || ctx.Err() != nil {
		return operationOwner{}, false
	}
	var owner operationOwner
	verify := func(mc madeCall) {
		if !acceptedTool(mc.Tool) || acceptedOperationTool(mc.Tool) != group+"_operation" ||
			(!sameResourceID(mc.OperationID, id) && !sameResourceID(mc.DeleteOperation, id)) ||
			mc.ProjectID == "" || !r.admitRecordProject(mc.ProjectID) {
			return
		}
		eng, err := r.engineFor(withCallProject(ctx, projectscope.Canonical(mc.ProjectID)), nil)
		if err != nil || eng == nil {
			return
		}
		candidate, ok := r.verifySignedOperationReceipt(ctx, mc, "", group, id, eng)
		if !ok {
			return
		}
		if owner.project != "" && owner != candidate {
			owner.conflict = true
			return
		}
		owner = candidate
	}
	dir := MadeDir(root)
	if entries, err := readReceiptDir(ctx, dir); err == nil {
		for _, entry := range entries {
			if ctx.Err() != nil {
				return operationOwner{}, false
			}
			if !madeName.MatchString(entry.Name()) || !entry.Type().IsRegular() {
				continue
			}
			data, err := config.ReadFileNoFollowLimit(filepath.Join(dir, entry.Name()), maxReceiptFileBytes)
			var mc madeCall
			if err == nil && json.Unmarshal(data, &mc) == nil && (acceptedCreate(mc.Tool) && !networkCreate(mc.Tool) || entry.Name() == networkMadeKey(mc)) {
				verify(mc)
			}
		}
	}
	if group == "vpc" {
		delDir := networkDeleteDir(root)
		if delEntries, err := readReceiptDir(ctx, delDir); err == nil {
			for _, entry := range delEntries {
				if ctx.Err() != nil {
					return operationOwner{}, false
				}
				if !madeName.MatchString(entry.Name()) || !entry.Type().IsRegular() {
					continue
				}
				data, err := config.ReadFileNoFollowLimit(filepath.Join(delDir, entry.Name()), maxReceiptFileBytes)
				var mc madeCall
				if err != nil || json.Unmarshal(data, &mc) != nil ||
					mc.Tool != "vpc_route_create" || mc.DeleteOperation != id ||
					mc.ID == "" || mc.Target == "" || mc.ProjectID == "" ||
					entry.Name() != standaloneDeleteKey(mc.Tool, mc.ProjectID, mc.Target, mc.ID) ||
					!r.admitRecordProject(mc.ProjectID) {
					continue
				}
				candidate := mc.operationOwner()
				eng, err := r.engineFor(withCallProject(ctx, candidate.project), nil)
				if err != nil || eng == nil || projectscope.Canonical(eng.Config.ProjectID) != candidate.project ||
					candidate.fingerprint == "" || len(mc.DeleteMAC) == 0 {
					continue
				}
				candidate, verified := r.recoveredOwner(ctx, mc, eng, id)
				if !verified {
					continue
				}
				if owner.project != "" && owner != candidate {
					owner.conflict = true
					continue
				}
				owner = candidate
			}
		}
	}
	for _, dir := range intent.Dirs(root) {
		if ctx.Err() != nil {
			return operationOwner{}, false
		}
		records, err := intent.ReadRecordsContext(ctx, dir, r.admitRecordProject)
		if err != nil && ctx.Err() != nil {
			return operationOwner{}, false
		}
		for _, in := range records {
			if in.AcceptedOperation == id {
				verify(networkReceipt(in))
			}
		}
	}
	return owner, owner.project != ""
}

// The sent intent and the progress receipt both retain evidence of cloud
// acceptance. A proven live resource settles either record. After a failed
// operation or an expired wait, an empty answer asks the reservation to
// include the evidence in a new one-use decision.
func (r *Registry) acceptedNetworkStop(ctx context.Context, createArgs map[string]any, mc madeCall, eng *engine.Engine, ready bool, receipt *networkDeletion) (answer string, listed map[string]any, absent bool) {
	if !networkCreate(mc.Tool) {
		return safeRetryStop(false), nil, false
	}
	if r.projectBound && (mc.ProjectID == "" || callProject(ctx) != projectscope.Canonical(mc.ProjectID)) {
		return safeRetryStop(false), nil, false
	}
	in := intent.Intent{Tool: mc.Tool, Name: mc.Name, Target: mc.Target, ProjectID: mc.ProjectID}
	listErrSlot := &networkListErrSlot{}
	projectCtx := context.WithValue(pager.InventoryRead(withCallProject(ctx, mc.ProjectID)), networkListErrKey{}, listErrSlot)
	readStarted := clock.Now()
	row, complete := r.declOf(mc.Tool).changeRule().observe(projectCtx, r, in)
	id := stringArg(row, "id")
	if mc.DeleteOperation != "" || mc.DeleteStartedAt != 0 || len(mc.DeleteMAC) != 0 {
		if receipt == nil {
			return safeRetryStop(false), nil, false
		}
		if answer, review := r.pendingNetworkDelete(projectCtx, receipt, createArgs, id, complete); !review {
			return answer, nil, answer == "" && complete && id == ""
		}
		mc = receipt.made
	}
	var verifiedOwner operationOwner
	if (r.projectBound || mc.KeyFingerprint != makerFingerprint(eng)) && mc.OperationID != "" {
		opTool := receiptOperation(mc.Tool)
		if opTool == "" {
			if !mc.sameNetworkMaker(ctx, eng) {
				return safeRetryStop(false), nil, false
			}
		} else {
			var ok bool
			verifiedOwner, ok = r.verifySignedOperationReceipt(ctx, mc, mc.Tool, groupOf(opTool), mc.OperationID, eng)
			if !ok {
				return r.WithResourceRead(ctx, mc.Tool, createArgs, safeRetryStop(false)), nil, false
			}
		}
	}
	if id != "" && (mc.ID == "" || sameResourceID(id, mc.ID)) {
		return "", row, false
	}
	provedAbsent := complete && id == ""
	var age time.Duration
	if !mc.StartedAt.IsZero() {
		age = readStarted.Sub(mc.StartedAt)
	}
	opTool := receiptOperation(mc.Tool)
	next, args := decls[mc.Tool].Created.list, map[string]any{}
	out := map[string]any{}
	switch mc.Tool {
	case "dns_record_create":
		args["zone_id"] = strings.TrimPrefix(mc.Target, "zone_id=")
	case "vpc_route_create":
		args["vpc_id"] = strings.TrimPrefix(mc.Target, "vpc_id=")
	case "snat_create":
		// A gateway already created at POST or during polling has no
		// saved next_args. Use the same read as a recovered create.
		next, args, _ = lostCreateNextStep(mc.Tool, mc.ID, mc.Name, "", decls[mc.Tool].Created)
		if len(args) > 0 {
			cloudText(out, "next_args")
		}
	}
	ref := map[string]any{"tool": mc.Tool, "started_at": mc.StartedAt.UTC().Format(time.RFC3339)}
	if id := madeReceiptID(mc.Tool, mc.ID); id != "" {
		ref["id"] = id
	}
	if opID, ok := validCloudUUID(mc.OperationID); opTool != "" && ok {
		if r.projectBound {
			r.ops.rememberOwner(groupOf(opTool), opID, verifiedOwner)
		}
		ref["operation_id"] = opID
		next, args = opTool, map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds}
		op, _ := r.Lookup(opTool)
		if !r.canReadOperation(ctx, op.Group, opID) {
			return r.WithResourceRead(ctx, mc.Tool, createArgs, safeRetryStop(false)), nil, false
		}
		// One GET under the interprocess reservation. Waiting for the
		// operation remains a separate read step.
		read, bad := op.Handler(context.WithValue(ctx, createReceiptRead{}, true), map[string]any{"operation_id": opID})
		var result map[string]any
		_ = json.Unmarshal([]byte(read), &result)
		switch {
		case bad && madeNotFound(read):
			if age > madeListGrace {
				return "", nil, provedAbsent
			}
		case bad && age <= madeMaxAge:
			if result == nil {
				return read, nil, false
			}
			result["repeat_of"] = ref
			r.verifiedReadStep(ctx, mc.Tool, createArgs, next, args).put(result)
			return toJSON(result), nil, false
		case !bad && stringArg(result, "id") == opID:
			_, _, failed := opFailure(result["error"])
			done, _ := result["done"].(bool)
			if done && (failed || provedAbsent && age > madeListGrace) {
				return "", nil, provedAbsent
			}
			out = result
		}
	}
	if age > madeMaxAge || ready && provedAbsent && age > madeListGrace {
		return "", nil, provedAbsent
	}
	out["status"] = "waiting"
	out["message"] = i18n.T("The cloud accepted the earlier create (see repeat_of). Read its progress before making any change.",
		"Облако приняло предыдущий запрос создания (см. repeat_of). Прежде чем продолжить, проверьте его результат.")
	step := r.verifiedReadStep(ctx, mc.Tool, createArgs, next, args)
	if mc.Tool == "snat_create" && listErrSlot.reason == clierrors.CodeNotFound {
		out["resource_status_error"] = clierrors.CodeNotFound
		if read := step.tool.Name; read != "" {
			out["note"] = i18n.Tf("Reading %s returned not found. Check %s again before creating anew.",
				"Чтение %s вернуло 404 (not found). Проверьте %s снова перед повторным созданием.", read, read)
		}
	}
	out["repeat_of"] = ref
	step.put(out)
	return toJSON(out), nil, false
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

// Standalone profiles can share a state directory. A completed create in
// another profile must not replace the only record of a billable resource.
func ownerMadeKey(key, project, fingerprint string) string {
	return madeKey(key, []byte(projectscope.Canonical(project)), fingerprint, "")
}

// madeStepReads limits a receipt to the declared collection, resource
// read or an operation in the same service.
func (r *Registry) madeStepReads(create string, step Tool) bool {
	ct, ok := r.Lookup(create)
	c := ct.Decl.Created
	if !ok || !c.declared() || step.Decl.Sensitive || step.Decl.SideEffects != "" {
		return false
	}
	if step.Name == c.list || step.Name == c.read {
		return true
	}
	return step.Group == ct.Group && operationRead(step)
}

// Keep the policy for following a saved step with the receipt allowlist.
// Both automatic reads and hints use the same consent and disclosure checks.
func (r *Registry) stepAvailable(ctx context.Context, t Tool, args map[string]any) bool {
	partial := t.Name == "k8s_kubectl" || t.Name == "k8s_helm"
	if !partial && (t.Mutating || !t.MCPAnnotations().ReadOnlyHint) {
		return false
	}
	return r.readStepServed(ctx, t, args)
}

func (r *Registry) readStepServed(ctx context.Context, t Tool, args map[string]any) bool {
	return !NeedsConsent(t, args) && !IsSensitive(t) && !HasSideEffects(t) && r.stepServed(ctx, t, args)
}

func (r *Registry) stepServed(ctx context.Context, t Tool, args map[string]any) bool {
	if t.Handler == nil || r.served != nil && !r.served(t.Name) {
		return false
	}
	available, _ := ctx.Value(stepAvailabilityKey{}).(func(Tool, map[string]any) bool)
	return available == nil || available(t, args)
}

// The declaration of the original call, never a name from a receipt,
// determines which reads can describe this resource.
func (r *Registry) readsResource(source, step Tool) bool {
	d := source.Decl
	if d.Created.declared() && r.madeStepReads(source.Name, step) || step.Name == d.changeRule().read {
		return true
	}
	if operationRead(step) {
		return source.Group == step.Group && (source.Mutating || source.Name == step.Name)
	}
	if d.Delete.arg != "" {
		if base, ok := strings.CutSuffix(source.Name, "_delete"); ok && step.Name == base+"_get" {
			return true
		}
		for _, tool := range r.tools {
			c := tool.Decl.Created
			if c.delete == source.Name && (step.Name == c.list || step.Name == c.read) {
				return true
			}
		}
	}
	if spec, ok := k8sUpgradeTargetOf(source.Name); ok {
		return step.Name == spec.readTool
	}
	if d.Embedded && d.Op != nil && step.Name == d.Op.RecoveryRead() {
		return true
	}
	switch source.Name {
	case "provision", "deploy", "deploy_apply", "fip_attach", "release_floating_ip":
		return step.Name == "list_floating_ips"
	case "logs", "k8s_kubectl", "k8s_helm":
		return step.Name == source.Name
	case "vm_resize":
		return step.Name == "vm_get"
	case "k8s_nodepool_scale":
		return step.Name == "k8s_nodepool_get" || step.Name == "k8s_nodepools"
	case "dns_zone_unlink":
		return step.Name == "dns_zone_get" || step.Name == "dns_zones"
	case "k8s_add_addon":
		return step.Name == "k8s_get"
	case "cert_renew":
		return step.Name == "cert_get"
	}
	return false
}

// Resource selectors are scalars or flat arrays. An object in a mixed
// array could otherwise smuggle arbitrary fields through an array schema.
func readArgument(value any) bool {
	switch v := value.(type) {
	case string, bool, int, int64, float64, json.Number, []string:
		return true
	case []any:
		for _, item := range v {
			if _, ok := item.(string); !ok {
				return false
			}
		}
		return true
	}
	return false
}

func cleanReadArgs(t Tool, raw map[string]any) (map[string]any, bool) {
	args := stepArgs(withoutConsent(raw))
	delete(args, "retry_confirmation")
	for key, value := range args {
		if secretsent.HasRoot(key) && !secretsent.NonSecret(t.Name, key, value) || !readArgument(value) {
			return nil, false
		}
	}
	required, _ := t.InputSchema["required"].([]string)
	for _, key := range required {
		if args[key] == nil || args[key] == "" {
			return nil, false
		}
	}
	for _, group := range t.Decl.RequiredOneOf {
		if !slices.ContainsFunc(group, func(k string) bool { return args[k] != nil && args[k] != "" }) {
			return nil, false
		}
	}
	return args, CheckArgs(t, args) == nil && checkExclusiveStringArgs(t, args) == nil
}

func (r *Registry) verifiedReadStep(ctx context.Context, source string, call map[string]any, next string, raw map[string]any) VerifiedReadStep {
	from, known := r.Lookup(source)
	t, found := r.Lookup(next)
	if !known || !found || !r.readsResource(from, t) {
		return VerifiedReadStep{rejected: next}
	}
	args, ok := cleanReadArgs(t, raw)
	if ok && r.stepAvailable(ctx, t, args) {
		if !operationRead(t) {
			return VerifiedReadStep{tool: t, args: args}
		}
		if id, valid := validCloudID(stringArg(args, "operation_id")); valid && r.canReadOperation(ctx, t.Group, id) {
			args["operation_id"] = id
			return VerifiedReadStep{tool: t, args: args}
		}
	}
	if operationRead(t) {
		fallback := r.resourceReadStep(ctx, source, call)
		fallback.rejected = next
		return fallback
	}
	return VerifiedReadStep{rejected: next}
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

// openExistingMadeSubdir opens an existing subdirectory under intentsDir
// through nested *os.Root handles without creating missing directories,
// rejecting symlinks and non-directory entries on dataDir, intents, or subName.
func openExistingMadeSubdir(intentsDir, subName string) (*os.Root, error) {
	intentsRoot, err := intent.OpenExistingIntentsRoot(intentsDir)
	if err != nil {
		return nil, err
	}
	defer intentsRoot.Close()
	info, err := intentsRoot.Lstat(subName)
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != fs.ModeDir {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(filepath.Clean(intentsDir), subName), Err: os.ErrInvalid}
	}
	return intentsRoot.OpenRoot(subName)
}

// readMadeFileInRoot reads a regular receipt file strictly inside subRoot
// without following symlinks or exceeding maxReceiptFileBytes.
func readMadeFileInRoot(subRoot *os.Root, dir, name string) ([]byte, error) {
	info, err := subRoot.Lstat(name)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(dir, name), Err: os.ErrInvalid}
	}
	f, err := subRoot.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	openedInfo, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(openedInfo, info) {
		return nil, &config.FileReplacedError{Path: filepath.Join(dir, name)}
	}
	data, err := io.ReadAll(io.LimitReader(f, maxReceiptFileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(data) > maxReceiptFileBytes {
		return nil, config.ErrFileTooLarge
	}
	return data, nil
}

// findMade checks both filename formats. A shared directory can contain a
// legacy entry for a different project and a newer project-specific entry
// for the same arguments. Only the newest eligible record can settle a repeat.
// For the expected filename(s) of this call, an unreadable file, invalid JSON,
// or a record whose tool/timestamp/project is damaged stops the write rather
// than falling through as if no receipt existed. Any non-regular *.json entry
// (such as a symlink) fails closed immediately with a storage error. Unscoped
// legacy files at key already bind the tool through the filename hash and may
// omit the JSON tool field when project-bound mode is off.
func (r *Registry) findMade(ctx context.Context, subRoot *os.Root, dir, tool, key, project string, eng *engine.Engine, entries []os.DirEntry) (mc madeCall, file string, raw []byte, uncertain bool, readErr error) {
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return madeCall{}, "", nil, true, nil
		}
		if strings.HasSuffix(entry.Name(), ".json") && !entry.Type().IsRegular() {
			return madeCall{}, "", nil, true, &os.PathError{Op: "open", Path: filepath.Join(dir, entry.Name()), Err: os.ErrInvalid}
		}
	}
	cur, fingerprint := eng.Maker(), makerFingerprint(eng)
	names := []string{key}
	if project != "" {
		names = append(names, projectMadeKey(key, project))
		if decls[tool].RepeatCard != nil && fingerprint != "" {
			names = append(names, ownerMadeKey(key, project, fingerprint))
		}
	} else if !r.projectBound {
		// A resource addressed solely by ID has no caller project in an
		// unrestricted session. Its scoped file still binds the arguments
		// to the stored project through the filename hash.
		for _, entry := range entries {
			if ctx != nil && ctx.Err() != nil {
				return madeCall{}, "", nil, true, nil
			}
			if entry.Name() != key && madeName.MatchString(entry.Name()) {
				names = append(names, entry.Name())
			}
		}
	}
	for _, name := range names {
		if ctx != nil && ctx.Err() != nil {
			return madeCall{}, "", nil, true, nil
		}
		exact := name == key || project != ""
		path := filepath.Join(dir, name)
		b, err := readMadeFileInRoot(subRoot, dir, name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			var replaced *config.FileReplacedError
			if errors.Is(err, os.ErrInvalid) || errors.As(err, &replaced) {
				return madeCall{}, "", nil, true, err
			}
			if exact {
				return madeCall{}, "", nil, true, nil
			}
			if errors.Is(err, config.ErrFileTooLarge) {
				uncertain = true
			}
			continue
		}
		var candidate madeCall
		if json.Unmarshal(b, &candidate) != nil {
			if exact {
				return madeCall{}, "", nil, true, nil
			}
			continue
		}
		p := projectscope.Canonical(candidate.ProjectID)
		scoped := name != key
		if exact {
			if candidate.StartedAt.IsZero() ||
				(candidate.ID == "" && candidate.OperationID == "" && candidate.Next == "") ||
				(tool != "" && candidate.Tool != "" && candidate.Tool != tool) ||
				((scoped || r.projectBound) && candidate.Tool == "") {
				return madeCall{}, "", nil, true, nil
			}
			if scoped && (p == "" || name != projectMadeKey(key, p) && name != ownerMadeKey(key, p, candidate.KeyFingerprint)) {
				return madeCall{}, "", nil, true, nil
			}
		} else {
			if tool != "" && candidate.Tool != tool {
				continue
			}
			if scoped && (p == "" || name != projectMadeKey(key, p)) {
				continue
			}
		}
		if r.projectBound || project != "" || !scoped {
			if p != projectscope.Canonical(project) {
				continue
			}
		}
		identity := intent.Intent{Key: candidate.Key, KeyFingerprint: candidate.KeyFingerprint}
		if acceptedCreate(candidate.Tool) && (scoped || r.projectBound || candidate.KeyFingerprint != "" || candidate.OperationID != "" || len(candidate.OperationMAC) != 0) {
			if !candidate.receiptOwner(ctx, eng, project) {
				uncertain = true
				continue
			}
		} else if scoped || r.projectBound {
			if !identity.SameMaker(cur, fingerprint) {
				// A restricted caller cannot settle another principal's create.
				// Sending again would leave the first record in place and the
				// new create without a recoverable receipt.
				if r.projectBound || !identity.DifferentMaker(cur, fingerprint) {
					uncertain = true
				}
				continue
			}
		} else if !madeByKey(candidate.Key, cur) || identity.DifferentMaker(cur, fingerprint) {
			continue
		}
		if candidate.ArgsVersion != 0 && (candidate.ArgsVersion != madeArgsVersion || madeFingerprintKey(candidate.ArgsFingerprint) != key) {
			return madeCall{}, "", nil, true, nil
		}
		if file != "" && project == "" && mc.ProjectID != candidate.ProjectID {
			return madeCall{}, "", nil, true, nil
		}
		if file == "" || candidate.StartedAt.After(mc.StartedAt) {
			mc, file, raw = candidate, path, b
		}
	}
	return mc, file, raw, uncertain, nil
}

// A raw hash cannot prove which UUID letters were capitalized. When none of
// the known spellings matched, an older receipt in this scope can only stop
// a duplicate. It cannot authorize a read or be retired by this call.
func legacyMadeConflict(ctx context.Context, subRoot *os.Root, dir string, entries []os.DirEntry, want intent.Intent, eng *engine.Engine) (madeCall, error) {
	cur, fingerprint := eng.Maker(), makerFingerprint(eng)
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return madeCall{}, err
		}
		if !madeName.MatchString(entry.Name()) {
			continue
		}
		b, err := readMadeFileInRoot(subRoot, dir, entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return madeCall{}, err
		}
		var mc madeCall
		if json.Unmarshal(b, &mc) != nil || mc.ArgsVersion != 0 ||
			mc.Tool != want.Tool || mc.Name != want.Name || !sameOptionalIntentTarget(mc.Target, want.Target) {
			continue
		}
		project := want.ProjectID
		if project == "" && mc.ProjectID != "" {
			project = eng.Config.ProjectID
		}
		owner := intent.Intent{Key: mc.Key, KeyFingerprint: mc.KeyFingerprint}
		same := owner.SameMaker(cur, fingerprint)
		if acceptedCreate(mc.Tool) {
			same = mc.receiptOwner(ctx, eng, project)
		}
		if projectscope.Canonical(mc.ProjectID) == projectscope.Canonical(project) && same {
			return mc, nil
		}
	}
	return madeCall{}, nil
}

func legacyMadeStop(mc madeCall) string {
	ref := map[string]any{"tool": mc.Tool, "started_at": mc.StartedAt.UTC().Format(time.RFC3339)}
	if id := madeReceiptID(mc.Tool, mc.ID); id != "" {
		ref["id"] = id
	} else if op, ok := validCloudUUID(firstNonEmptyStr(mc.OperationID, stringArg(mc.NextArgs, "operation_id"))); ok {
		ref["operation_id"] = op
	}
	out := map[string]any{
		"status": "confirmation_required", "reason": clierrors.CodeConfirmationRequired,
		"repeat_of": ref,
		"message": i18n.T("An older create receipt exists for this resource. Its arguments cannot be verified. Check the earlier operation before creating again. No second create was sent.",
			"Для этого ресурса есть старая квитанция создания. Сверить аргументы не удалось. Проверьте исход предыдущей операции. Повторное создание не отправлено."),
	}
	cloudText(out, "repeat_of")
	return toJSON(out)
}

// A gateway confirmed ready by a full-key list read has completed its
// operation. Keep the observation separately: an out-of-band deletion
// must not turn a delayed, previously confirmed call into a new purchase.
func readyGatewayDir(root string) string { return filepath.Join(intent.Dir(root), "observed") }

func gatewayReady(row map[string]any) bool {
	st := madeState(row)
	return madeKind(st) == stateMade || strings.EqualFold(st, "running")
}

func (r *Registry) recordGatewayReady(ctx context.Context, mc madeCall, row map[string]any, eng *engine.Engine) bool {
	root, ok := r.stateDir()
	if !ok || !gatewayReady(row) {
		return false
	}
	mc.Next = "snat_list"
	mc.ID = madeReceiptID(mc.Tool, stringArg(row, "id"))
	return r.saveMade(ctx, readyGatewayDir(root), networkMadeKey(mc), mc, eng)
}

// verifyNetworkReceiptSubdirs checks both made/ and observed/ under intentsDir
// before any early return so a symlinked receipt directory or any non-regular
// *.json entry fails closed immediately for all network create tools.
func verifyNetworkReceiptSubdirs(intentsDir string, dryRun bool) error {
	intentsRoot, err := intent.OpenExistingIntentsRoot(intentsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		if dryRun && !isSymlinkBoundary(intentsDir) {
			return nil
		}
		return err
	}
	defer intentsRoot.Close()
	for _, subName := range []string{"made", "observed"} {
		if err := verifyNetworkReceiptSubdir(intentsRoot, intentsDir, subName); err != nil {
			return err
		}
	}
	return nil
}

func verifyNetworkReceiptSubdir(intentsRoot *os.Root, intentsDir, subName string) error {
	dir := filepath.Join(filepath.Clean(intentsDir), subName)
	info, err := intentsRoot.Lstat(subName)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Mode().Type() != fs.ModeDir {
		if info.Mode().IsRegular() {
			return nil
		}
		return &os.PathError{Op: "open", Path: dir, Err: os.ErrInvalid}
	}
	subRoot, err := intentsRoot.OpenRoot(subName)
	if err != nil {
		return err
	}
	defer subRoot.Close()
	entries, err := fs.ReadDir(subRoot.FS(), ".")
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		if !entry.Type().IsRegular() {
			return &os.PathError{Op: "open", Path: filepath.Join(dir, entry.Name()), Err: os.ErrInvalid}
		}
		fi, err := subRoot.Lstat(entry.Name())
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !fi.Mode().IsRegular() {
			return &os.PathError{Op: "open", Path: filepath.Join(dir, entry.Name()), Err: os.ErrInvalid}
		}
	}
	return nil
}

func (g *networkReservation) reviewMade(ctx context.Context, r *Registry, args map[string]any) (string, []string, bool) {
	root, _ := r.stateDir()
	intentsDir := intent.Dir(root)
	if err := verifyNetworkReceiptSubdirs(intentsDir, g.dryRun); err != nil {
		return networkReceiptReadError(err), nil, false
	}
	intentsRoot, err := intent.OpenExistingIntentsRoot(intentsDir)
	if errors.Is(err, os.ErrNotExist) {
		return "", nil, false
	}
	if err != nil {
		if g.dryRun && !isSymlinkBoundary(intentsDir) {
			return "", nil, false
		}
		return networkReceiptReadError(err), nil, false
	}
	defer intentsRoot.Close()
	subNames := []string{"made"}
	if g.tool == "snat_create" {
		subNames = append(subNames, "observed")
	}
	var sources []string
	var unverified bool
	proven, byID := targetOfCall(ctx, g.tool)
	want := madeCall{Tool: g.tool, Name: g.name, Target: g.target, ProjectID: g.project}
	for _, subName := range subNames {
		dir := filepath.Join(intentsDir, subName)
		info, err := intentsRoot.Lstat(subName)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return networkReceiptReadError(err), nil, false
		}
		if info.Mode().Type() != fs.ModeDir {
			// A regular file cannot hold receipts. An accepted sent intent
			// supplies the durable evidence when its receipt write failed
			// this way. A symlink or unreadable entry fails closed.
			if subName == "made" && info.Mode().IsRegular() && slices.ContainsFunc(g.sources, func(in intent.Intent) bool {
				return in.AcceptedID != "" || in.AcceptedOperation != ""
			}) {
				continue
			}
			if info.Mode()&os.ModeSymlink != 0 {
				return networkReceiptReadError(&os.PathError{Op: "open", Path: dir, Err: os.ErrInvalid}), nil, false
			}
			return safeRetryStop(false), nil, false
		}
		subRoot, err := intentsRoot.OpenRoot(subName)
		if err != nil {
			return networkReceiptReadError(err), nil, false
		}
		entries, err := fs.ReadDir(subRoot.FS(), ".")
		if err != nil {
			_ = subRoot.Close()
			return networkReceiptReadError(err), nil, false
		}
		files, ok, readErr := findNetworkMade(ctx, subRoot, dir, entries, want, g.engine, !r.projectBound || g.tool == "snat_create" || byID && proven.matches(g.target))
		_ = subRoot.Close()
		if readErr != nil {
			return networkReceiptReadError(readErr), nil, false
		}
		if !ok {
			return safeRetryStop(false), nil, false
		}
		for _, file := range files {
			mc := file.call
			if !validNetworkMadeStep(mc) {
				if r.projectBound {
					return safeRetryStop(false), nil, false
				}
				// A planted step does not run; the caller can still see that an
				// earlier call is guarded without following the untrusted file.
				return toJSON(map[string]any{"status": "waiting", "repeat_of": map[string]any{"tool": g.tool},
					"message": i18n.T("Check the original create before continuing.", "Проверьте исходное создание перед продолжением.")}), nil, false
			}
			ready := subName == "observed"
			d := networkDeletion{intentDir: g.dirs[0], file: file.path, before: file.data, made: mc, eng: g.engine}
			stopCtx := ctx
			if g.readOnly {
				stopCtx = context.WithValue(ctx, deleteReceiptModeKey{}, deleteReceiptReadOnly)
			}
			answer, row, absent := r.acceptedNetworkStop(stopCtx, args, mc, g.engine, ready, &d)
			if answer != "" {
				return answer, nil, false
			}
			if d.before == nil {
				continue // The deletion was confirmed and its receipt retired.
			}
			if id := stringArg(row, "id"); id != "" {
				if !g.readOnly && mc.DeleteOperation == "" && !ready && (g.tool != "snat_create" || r.recordGatewayReady(ctx, mc, row, g.engine)) {
					forgetMadeOf(g.dirs[0], file.path)
				}
				return g.observedAnswer(id, mc.Name == g.name && mc.Target == g.target), nil, false
			}
			if !absent {
				unverified = true
			}
			g.receipts = append(g.receipts, file.path)
			sum := sha256.Sum256(d.before)
			sources = append(sources, file.path+"\x00"+hex.EncodeToString(sum[:]))
		}
	}
	return "", sources, unverified
}

type networkMadeFile struct {
	call madeCall
	path string
	data []byte
}

func validNetworkMadeStep(mc madeCall) bool {
	op := receiptOperation(mc.Tool)
	if op == "" {
		return mc.Next == "snat_list"
	}
	if mc.Next == op {
		return mc.OperationID != "" && mc.OperationID == stringArg(mc.NextArgs, "operation_id")
	}
	c, ok := createdOf(mc.Tool)
	if !ok || mc.Next != c.list || mc.OperationID != "" || len(c.listArgs) == 0 {
		return false
	}
	targetKey, targetVal, hasTarget := strings.Cut(canonicalNetworkTarget(mc.Target), "=")
	if !hasTarget || targetVal == "" {
		return false
	}
	for _, arg := range c.listArgs {
		val := projectscope.Canonical(stringArg(mc.NextArgs, arg))
		if val == "" || (arg == targetKey && val != targetVal) {
			return false
		}
	}
	return true
}

// A change of TTL or next hop still addresses the original resource. A
// gateway can also conflict by either its name or its availability zone.
// Receipts without a verified project and key cannot authorize another send.
// Any non-regular *.json entry (such as a symlink) fails closed immediately
// without opening its target.
func findNetworkMade(ctx context.Context, subRoot *os.Root, dir string, entries []os.DirEntry, want madeCall, eng *engine.Engine, includeUnscoped bool) ([]networkMadeFile, bool, error) {
	var files []networkMadeFile
	key := networkMadeKey(want)
	for _, entry := range entries {
		if ctx != nil && ctx.Err() != nil {
			return nil, false, nil
		}
		fileName := entry.Name()
		if !strings.HasSuffix(fileName, ".json") {
			continue
		}
		path := filepath.Join(dir, fileName)
		if !entry.Type().IsRegular() {
			return nil, false, &os.PathError{Op: "open", Path: path, Err: os.ErrInvalid}
		}
		if !madeName.MatchString(fileName) {
			continue
		}
		mayOverlap := fileName == key
		if want.Tool == "snat_create" {
			mayOverlap = fileName[:gatewaySlotDigits] == key[:gatewaySlotDigits] || fileName[gatewaySlotDigits:] == key[gatewaySlotDigits:]
		}
		b, err := readMadeFileInRoot(subRoot, dir, fileName)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			var replaced *config.FileReplacedError
			if errors.Is(err, os.ErrInvalid) || errors.Is(err, os.ErrPermission) || errors.As(err, &replaced) {
				return nil, false, err
			}
			if mayOverlap {
				return nil, false, nil
			}
			continue
		}
		var candidate madeCall
		if json.Unmarshal(b, &candidate) != nil {
			if mayOverlap {
				return nil, false, nil
			}
			continue
		}
		p := projectscope.Canonical(candidate.ProjectID)
		if candidate.Tool != want.Tool || (p == "" && !includeUnscoped) || (p != "" && p != projectscope.Canonical(want.ProjectID)) ||
			!networkTargetsOverlap(want.Tool, want.Name, want.Target, candidate.Name, candidate.Target) {
			if mayOverlap {
				return nil, false, nil
			}
			continue
		}
		if p == "" || entry.Name() != networkMadeKey(candidate) || !candidate.receiptOwner(ctx, eng, want.ProjectID) {
			return nil, false, nil
		}
		files = append(files, networkMadeFile{candidate, path, b})
	}
	return files, true, nil
}

// repeatOfMade answers a call of tool name whose same call before was
// taken by the platform and goes on (rememberMade): it reads the step of
// that operation and sends no second create — the consent given was to one
// resource. What the list shows by the name is made: its file goes, and
// the call goes on as any other — the plan of the tool answers the name
// taken. A call by the same name with other arguments is another create,
// the person's to make: another file. ok false when there is none.
func (r *Registry) repeatOfMade(ctx context.Context, name string, args map[string]any) (text string, isErr, ok bool) {
	text, isErr, ok = r.repeatOfMadeLocked(ctx, name, args, false)
	if !ok {
		return r.resumeAcceptedNetwork(ctx, name, args)
	}
	return text, isErr, ok
}

func (r *Registry) repeatOfMadeLocked(ctx context.Context, name string, args map[string]any, lockHeld bool) (text string, isErr, ok bool) {
	if _, isCreate := createdOf(name); !isCreate || networkCreate(name) {
		return "", false, false
	}
	root, rooted := r.stateDir()
	if !rooted {
		return "", false, false
	}
	// Distinguish missing made/ (ENOENT: no creates going on yet) from local
	// storage errors (symlink, non-directory, unreadable dir, cancelled context).
	if ctx != nil {
		if err := ctx.Err(); err != nil {
			if r.projectBound {
				return errResult(r.intentWriteError(name, err)), true, true
			}
			return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
				i18n.T("Could not read create receipts.", "Не удалось прочитать квитанции создания."),
				i18n.Tf("Check directory and write access to %s, then retry.", "Проверьте доступ и тип каталога %s и повторите вызов.", MadeDir(root)), err)), true, true
		}
	}
	subRoot, err := openExistingMadeSubdir(intent.Dir(root), "made")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, false
		}
		if r.projectBound {
			return errResult(r.intentWriteError(name, err)), true, true
		}
		return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not read create receipts.", "Не удалось прочитать квитанции создания."),
			i18n.Tf("Check directory and write access to %s, then retry.", "Проверьте доступ и тип каталога %s и повторите вызов.", MadeDir(root)), err)), true, true
	}
	defer subRoot.Close()
	entries, err := fs.ReadDir(subRoot.FS(), ".")
	if err != nil {
		if r.projectBound {
			return errResult(r.intentWriteError(name, err)), true, true
		}
		return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not read create receipts.", "Не удалось прочитать квитанции создания."),
			i18n.Tf("Check directory and write access to %s, then retry.", "Проверьте доступ и тип каталога %s и повторите вызов.", MadeDir(root)), err)), true, true
	}
	if len(entries) == 0 {
		return "", false, false
	}
	for _, entry := range entries {
		if strings.HasSuffix(entry.Name(), ".json") && !entry.Type().IsRegular() {
			pathErr := &os.PathError{Op: "open", Path: filepath.Join(MadeDir(root), entry.Name()), Err: os.ErrInvalid}
			if r.projectBound {
				return errResult(r.intentWriteError(name, pathErr)), true, true
			}
			return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
				i18n.T("Could not read create receipts.", "Не удалось прочитать квитанции создания."),
				i18n.Tf("Check directory and write access to %s, then retry.", "Проверьте доступ и тип каталога %s и повторите вызов.", MadeDir(root)), pathErr)), true, true
		}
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
	canon := r.canonArgs(name, args)
	madeTarget := target
	resolvedDefaultVPC := false
	if name == "dns_zone_create" && dnsVisibility(args) == "private" && stringArg(args, "vpc_id") == "" {
		if vpcID, _, vpcErr := r.projectVPC(ctx, ""); vpcErr == nil && strings.TrimSpace(vpcID) != "" {
			canonVPC := projectscope.CanonicalResourceIDKey(vpcID)
			canon = r.canonArgs(name, args, "vpc_id", canonVPC)
			if madeTarget == "" {
				madeTarget = parentRef("vpc_id", canonVPC)
			}
			resolvedDefaultVPC = true
		}
	}
	key := madeKey(name, canon, resource, madeTarget)
	mc, file, raw, uncertain, readErr := r.findMade(ctx, subRoot, MadeDir(root), name, key, project, eng, entries)
	if file == "" && !uncertain && readErr == nil {
		present := make(map[string]struct{}, len(entries))
		for _, entry := range entries {
			present[entry.Name()] = struct{}{}
		}
		var fallbackKeys []string
		addFallback := func(k string) {
			if k != "" && k != key && !slices.Contains(fallbackKeys, k) {
				fallbackKeys = append(fallbackKeys, k)
			}
		}
		if resolvedDefaultVPC {
			addFallback(madeKey(name, r.canonArgs(name, args), resource, target))
		}
		for _, k := range r.legacyMadeKeys(name, args, resource, target) {
			addFallback(k)
		}
		for _, candKey := range fallbackKeys {
			_, hasDirect := present[candKey]
			hasScoped := false
			if project != "" {
				_, hasScoped = present[projectMadeKey(candKey, project)]
			}
			if !hasDirect && !hasScoped && (project != "" || r.projectBound) {
				continue
			}
			mc, file, raw, uncertain, readErr = r.findMade(ctx, subRoot, MadeDir(root), name, candKey, project, eng, entries)
			if file != "" || uncertain || readErr != nil {
				break
			}
		}
	}
	if file == "" && !uncertain && readErr == nil {
		want := intent.Intent{Tool: name, Name: resource, Target: target, ProjectID: project}
		mc, readErr = legacyMadeConflict(ctx, subRoot, MadeDir(root), entries, want, eng)
		if mc.Tool != "" {
			return legacyMadeStop(mc), true, true
		}
	}
	if readErr != nil {
		if r.projectBound {
			return errResult(r.intentWriteError(name, readErr)), true, true
		}
		return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not read create receipts.", "Не удалось прочитать квитанции создания."),
			i18n.Tf("Check directory and write access to %s, then retry.", "Проверьте доступ и тип каталога %s и повторите вызов.", MadeDir(root)), readErr)), true, true
	}
	if file == "" {
		if uncertain {
			return safeRetryStop(false), true, true
		}
		return "", false, false
	}
	lockProject := firstNonEmptyStr(project, mc.ProjectID)
	scope := ""
	if lockProject != "" && resource != "" {
		scope = madeCreateLockScope(name, lockProject, resource)
	}
	// forget removes only the exact generation read in raw, serialized under
	// the shared target lock so a late unconfirmed preview cannot retire a
	// newer receipt published at the same path.
	forget := func() {
		if !lockHeld && scope != "" {
			lockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), engine.PreviewLookupTimeout)
			l, lockErr := intent.LockCreate(lockCtx, intent.Dir(root), scope)
			cancel()
			if lockErr != nil {
				return
			}
			defer l.Close()
		}
		cur, readErr := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
		if readErr != nil || !bytes.Equal(cur, raw) {
			return
		}
		forgetMadeOf(intent.Dir(root), file)
	}
	return r.answerMadeRepeat(ctx, name, resource, args, eng, mc, forget)
}

func listedMadeRepeatAnswer(name, resource string, args map[string]any, mc madeCall, listedID, listedStatus string) (string, bool, bool) {
	switch name {
	case "ca_deploy":
		// Keep the receipt while the app appears in ca_list and answer
		// directly without falling through to Create.
		topStatus := "waiting"
		switch strings.ToUpper(strings.TrimSpace(listedStatus)) {
		case "RUNNING", "ACTIVE", "READY", "STARTED":
			topStatus = "already_exists"
		default:
			if resourceFailed(listedStatus) {
				topStatus = "failed"
			}
		}
		rep := map[string]any{"tool": name, "started_at": mc.StartedAt.UTC().Format(time.RFC3339)}
		if id := madeReceiptID(name, mc.ID); id != "" {
			rep["id"] = id
		}
		out := map[string]any{
			"status": topStatus,
			"name":   mc.Name,
			"message": i18n.Tf(
				"An earlier %s of %s is already listed (status %s): no second create was sent.",
				"Предыдущий вызов %s для %s уже есть в списке (статус %s): второе создание не отправлено.",
				name, quoteCloud(resource), quoteCloud(firstNonEmptyStr(listedStatus, "unknown"))),
			"repeat_of": rep,
		}
		cloudText(out, "message")
		if listedID != "" {
			out["id"] = listedID
			out["existing_id"] = listedID
			cloudText(out, "id", "existing_id")
		}
		if listedStatus != "" {
			out["resource_status"] = listedStatus
			cloudText(out, "resource_status")
		}
		nextStep(out, "ca_get", map[string]any{"name": mc.Name})
		return toJSON(out), false, true
	case "k8s_add_nodepool":
		// The receipt already matched a live node pool in the first list read.
		// Answer directly and keep the receipt so a stale second list read
		// cannot allow another Create.
		clusterID := firstNonEmptyStr(strings.TrimPrefix(mc.Target, "cluster_id="), stringArg(args, "cluster_id"))
		text, isErr := nameTakenResult(i18n.T("node pool", "группа узлов"), mc.Name, listedID, listedStatus, "k8s_nodepools cluster_id="+quoteCloud(clusterID))
		return text, isErr, true
	case "image_create":
		if strings.TrimSpace(mc.ID) == "" || projectscope.SameResourceID(listedID, mc.ID) {
			// Answer directly from the first list read and keep the receipt so
			// a stale second list read cannot allow another Create.
			text, isErr := nameTakenResult(i18n.T("image", "образ"), mc.Name, listedID, listedStatus, "image_list type=private")
			return text, isErr, true
		}
	case "cert_issue_le":
		// Answer directly from the first list read and keep the receipt so
		// a stale second list read cannot allow another Create.
		text, isErr := nameTakenResult(i18n.T("certificate", "сертификат"), mc.Name, listedID, listedStatus, "cert_list")
		return text, isErr, true
	case "pg_backup_create":
		clusterID := stringArg(args, "cluster_id")
		if id, ok := strings.CutPrefix(mc.Target, "cluster_id="); ok && strings.TrimSpace(id) != "" {
			clusterID = id
		}
		clusterID = strings.TrimSpace(clusterID)
		opID := firstNonEmptyStr(mc.OperationID, stringArg(mc.NextArgs, "operation_id"))
		if pgBackupID(listedID, clusterID, opID) && (!pgBackupID(mc.ID, clusterID, opID) || projectscope.SameResourceID(listedID, mc.ID)) {
			// Answer directly from the first list read and keep the receipt so
			// a stale second list read cannot allow another Create.
			text, isErr := nameTakenResult(i18n.T("backup", "резервная копия"), mc.Name, listedID, listedStatus, "pg_backups cluster_id="+quoteCloud(clusterID))
			return text, isErr, true
		}
	}
	return "", false, false
}

func (r *Registry) answerMadeRepeat(ctx context.Context, name, resource string, args map[string]any, eng *engine.Engine, mc madeCall, forget func()) (text string, isErr, ok bool) {
	age := clock.Since(mc.StartedAt)
	expired := age > madeMaxAge
	listCtx := ctx
	wantVis := mc.Visibility
	wantVPC := mc.LinkedVPCID
	if name == "dns_zone_create" {
		wantVis = firstNonEmptyStr(mc.Visibility, dnsVisibility(args))
		if wantVis == "private" {
			wantVPC = firstNonEmptyStr(mc.LinkedVPCID, strings.TrimSpace(stringArg(args, "vpc_id")))
		}
		listCtx = withDNSZoneVisibility(listCtx, wantVis)
	}
	var acceptedID string
	if c, isCreate := createdOf(name); isCreate && c.arg == "" && c.id != "" && name != "pg_backup_create" {
		acceptedID = madeReceiptID(name, mc.ID)
	}
	// A lagging list alone cannot retire a completed create. Use the same
	// owner and project checks as recovery of a delete by ID.
	card := decls[name].RepeatCard
	var cardGone bool
	if card != nil && acceptedID != "" {
		_, cardGone, _, _ = r.readByID(ctx, card, acceptedID, mc.Key, mc.KeyFingerprint, eng)
	}
	_, listed, listedID, listedStatus, row, listConfirmedAbsent, nameMatchedUnusable := r.checkListedResourceDetailExt(listCtx, intent.Intent{
		Tool:        name,
		Name:        mc.Name,
		Target:      mc.Target,
		ProjectID:   mc.ProjectID,
		Visibility:  wantVis,
		LinkedVPCID: wantVPC,
		AcceptedID:  acceptedID,
	}, mc.ProjectID, "")
	if card != nil {
		listConfirmedAbsent = listConfirmedAbsent && cardGone
		if listed && mc.Next == card.listTool {
			text, isErr := nameTakenResult(card.what, mc.Name, listedID, listedStatus, card.listTool)
			return text, isErr, true
		}
	}
	if listed {
		if text, isErr, handled := listedMadeRepeatAnswer(name, resource, args, mc, listedID, listedStatus); handled {
			return text, isErr, true
		}
		// Once the first list identifies the accepted resource by ID and
		// original name, a later stale page must not authorize another POST.
		if sameResourceID(acceptedID, listedID) && itemMatchesIntentName(name, row, mc.Name) {
			cn := decls[name].CreateName
			kind, hint := i18n.T(cn.what, cn.whRU), decls[name].Created.list
			switch name {
			case "pg_create":
				hint = "pg_get id=" + quoteCloud(listedID)
			case "redis_create", "kafka_create":
				hint = groupOf(name) + "_get cluster_id=" + quoteCloud(listedID)
			case "k8s_create":
				kind, hint = i18n.T("Kubernetes cluster", "кластер Kubernetes"), "k8s_get cluster_id="+quoteCloud(listedID)
			case "vpc_create":
				hint = "vpc_get id=" + quoteCloud(listedID)
			case "subnet_create":
				// For a synchronous subnet the list completes the wait. Retire
				// its temporary record, but answer from this same read.
				forget()
				kind = i18n.T("subnet", "подсеть")
			case "disk_create":
				kind = i18n.T("disk", "диск")
			}
			if kind != "" && hint != "" {
				text, isErr := nameTakenResult(kind, mc.Name, listedID, listedStatus, hint)
				return text, isErr, true
			}
		}
		if name != "image_create" && name != "pg_backup_create" && (acceptedID == "" || intentRowHasValidName(name, row)) {
			forget()
			return "", false, false
		}
	}
	if name == "pg_backup_create" && !listed && nameMatchedUnusable && mc.Name != "" {
		clusterID := stringArg(args, "cluster_id")
		if id, ok := strings.CutPrefix(mc.Target, "cluster_id="); ok && strings.TrimSpace(id) != "" {
			clusterID = id
		}
		clusterID = strings.TrimSpace(clusterID)
		if clusterID != "" {
			text, isErr := nameTakenResult(i18n.T("backup", "резервная копия"), mc.Name, "", listedStatus, "pg_backups cluster_id="+quoteCloud(clusterID))
			return text, isErr, true
		}
	}
	ref, refField := madeReceiptID(name, mc.ID), "id"
	if (name == "pg_backup_create" && mc.Next == "pg_operation") || (strings.HasSuffix(mc.Next, "_operation") && ref == "") {
		op, ok := validCloudUUID(firstNonEmptyStr(mc.OperationID, stringArg(mc.NextArgs, "operation_id")))
		// Older pg_backup_create records may have saved the cluster ID as the backup ID.
		if ok && (name != "pg_backup_create" || !pgBackupID(mc.ID, stringArg(args, "cluster_id"), op)) {
			ref, refField = op, "operation_id"
		}
	}
	if name == "pg_backup_create" && refField == "id" && !pgBackupID(ref, stringArg(args, "cluster_id"), stringArg(mc.NextArgs, "operation_id")) {
		ref = ""
	}
	if ref == "" && (name == "cert_issue_le" || name == "pg_backup_create" || name == "k8s_add_nodepool") && strings.TrimSpace(resource) != "" {
		ref, refField = strings.TrimSpace(resource), "name"
	}
	said := i18n.Tf("An earlier %s of %s was taken by the platform (see repeat_of) and its outcome is not known yet: no second create was sent; this is its progress.",
		"Предыдущий вызов %s для %s принят платформой (см. repeat_of), его исход ещё неизвестен: второе создание не отправлено; ниже — его ход.",
		name, quoteCloud(resource))
	out := map[string]any{"message": said}
	// Use exactly the same verified step for the one progress read and
	// the answer. A local file cannot supply a write or an unrelated read.
	nextTool := mc.Next
	step := withoutConsent(mc.NextArgs)
	if nextTool == "pg_backups" && name == "pg_backup_create" {
		step = map[string]any{"cluster_id": stringArg(args, "cluster_id")}
	}
	if name == "cert_issue_le" && nextTool == "cert_list" && strings.TrimSpace(stringArg(step, "name")) == "" {
		step = map[string]any{"name": strings.TrimSpace(resource)}
	}
	if strings.HasSuffix(nextTool, "_operation") {
		opID, _ := validCloudUUID(firstNonEmptyStr(stringArg(step, "operation_id"), mc.OperationID))
		if step == nil {
			step = map[string]any{}
		}
		step["operation_id"] = opID
		// Outside a bound registry a rotated key still needs the signed
		// receipt before polling an operation recorded under its predecessor.
		if !r.projectBound && acceptedCreate(name) && nextTool == asyncCreateOperation(name) && mc.KeyFingerprint != makerFingerprint(eng) {
			if _, valid := r.verifySignedOperationReceipt(ctx, mc, name, groupOf(nextTool), opID, eng); !valid || !sameResourceID(mc.OperationID, opID) {
				delete(step, "operation_id")
			}
		}
	}
	verified := r.verifiedReadStep(ctx, name, args, nextTool, step)
	t := verified.tool
	reads := t.Name != ""
	nextTool, step = t.Name, verified.args
	// A backup receipt can identify the original request by UUID even when
	// only the cluster's backup list is readable. Keep it in repeat_of alone.
	backupRef := name == "pg_backup_create" && mc.Next == "pg_operation" && nextTool == "pg_backups" &&
		ref == stringArg(mc.NextArgs, "operation_id")
	if refField == "operation_id" && !operationRead(t) && !backupRef {
		ref = ""
	}
	expiredUnknown := expired && !reads
	if reads {
		readArgs := maps.Clone(step)
		isOp := strings.HasSuffix(nextTool, "_operation")
		c, _ := createdOf(name)
		isList := c.list != "" && nextTool == c.list
		isBackupList := name == "pg_backup_create" && nextTool == "pg_backups"
		expectedOpID := strings.TrimSpace(stringArg(step, "operation_id"))
		if isOp {
			// Poll the operation once on repeat rather than blocking for wait_seconds.
			delete(readArgs, "wait_seconds")
		}
		readCtx := ctx
		if !isOp {
			// A list read used to decide whether an accepted create ended
			// must enforce complete paginated envelopes (D113).
			readCtx = pager.InventoryRead(readCtx)
		}
		if name == "dns_zone_create" {
			readCtx = withDNSZoneVisibility(readCtx, wantVis)
		}
		read, readErr := t.Handler(readCtx, readArgs)
		// Verify operation identity before allowing a terminal operation answer
		// to retire this receipt (a response for another operation or empty ID
		// must keep the receipt and report an uncertain outcome).
		if !readErr && isOp && !madeOperationMatches(read, expectedOpID, madeOperationAllowedResources(name, mc, args)...) {
			out["note"] = i18n.T(
				"The operation response did not match the expected operation ID; its outcome is unknown — read it again before creating anew.",
				"Ответ операции не совпал с ожидаемым ID операции; исход неизвестен — прочитайте её снова перед повторным созданием.",
			)
			if expired {
				expiredUnknown = true
			}
		} else if !(isBackupList && readErr) && !(isList && readErr) && madeEnded(read, readErr, age, isOp, listConfirmedAbsent) {
			// The read says the resource is not there, or its operation
			// failed: nothing goes on, the file goes, and the call is planned
			// as any other — a new create («Риск», conclusion 268, 1).
			// listConfirmedAbsent: the complete, unambiguous list confirmed
			// the resource is absent.
			forget()
			return "", false, false
		} else {
			var m map[string]any
			switch {
			case isBackupList && readErr:
				// Any error from reading the cluster backup collection (404, 403,
				// 5xx, transport failure, etc.) does not prove the earlier backup
				// is gone or failed: keep the receipt and answer waiting with an
				// uncertain-state note and a callable pg_backups next step.
				out["note"] = pgBackupListRepeatNote(true, madeNotFound(read), listed)
				code := clierrors.CodeAPIError
				if json.Unmarshal([]byte(read), &m) == nil {
					if r := strings.TrimSpace(stringArg(m, "reason")); r != "" {
						code = r
					}
				}
				out["resource_status_error"] = code
				if expired {
					expiredUnknown = true
				}
			case isList && readErr && madeNotFound(read):
				out["note"] = i18n.Tf("Reading %s returned not found; whether the earlier resource exists is uncertain — check %s again before creating anew.",
					"Чтение %s вернуло 404 (not found); существование ранее созданного ресурса не подтверждено — проверьте %s снова перед повторным созданием.",
					nextTool, nextTool)
				out["resource_status_error"] = clierrors.CodeNotFound
				if expired {
					expiredUnknown = true
				}
			case readErr && madeNotFound(read):
				// An operation the platform does not show yet (madeEnded):
				// its NOT_FOUND would read as the resource gone — the answer
				// is waiting, the read the next step («Риск», conclusion 310).
				out["note"] = i18n.T("The platform does not show the operation yet; read it again in a minute.",
					"Платформа ещё не показывает операцию; прочитайте её снова через минуту.")
				if expired {
					expiredUnknown = true
				}
			case json.Unmarshal([]byte(read), &m) == nil:
				out = m
				if done, _ := m["done"].(bool); done {
					// Done with no error (madeEnded): the outcome is known,
					// the list does not show it yet — or it is gone.
					said = i18n.Tf("An earlier %s of %s was taken by the platform (see repeat_of), and its operation is done; the list does not show it yet: no second create was sent. The list may lag for up to %d minutes: read it again; if it is still not there after that, it may have been deleted — whether to create it anew is the person's decision.",
						"Предыдущий вызов %s для %s принят платформой (см. repeat_of), и его операция завершена; список его пока не показывает: второе создание не отправлено. Список может отставать до %d минут: прочитайте его снова; если его там и после этого нет, он, возможно, удалён — создавать ли заново, решает человек.",
						name, quoteCloud(resource), int(madeListGrace/time.Minute))
					if expired {
						expiredUnknown = true
					}
				}
				if was, _ := m["message"].(string); was != "" {
					said += " " + was
				}
				out["message"] = said
				if isBackupList {
					if note := pgBackupListRepeatNote(false, false, listed); note != "" {
						out["note"] = note
					}
				}
				isErr = readErr
				if expired && (readErr || (!isOp && !listConfirmedAbsent)) {
					expiredUnknown = true
				}
				if expired && !isOp && !readErr {
					if cnt, counted := m["count"].(float64); counted && cnt == 0 {
						expiredUnknown = true
					}
				}
			default:
				if isBackupList {
					if note := pgBackupListRepeatNote(false, false, listed); note != "" {
						out["note"] = note
					}
				}
				isErr = readErr
				if expired && (readErr || (!isOp && !listConfirmedAbsent)) {
					expiredUnknown = true
				}
				if expired && !isOp && !readErr {
					if cnt, counted := m["count"].(float64); counted && cnt == 0 {
						expiredUnknown = true
					}
				}
			}
		}
	}
	if expiredUnknown {
		out["status"] = "confirmation_required"
		out["reason"] = clierrors.CodeConfirmationRequired
		out["message"] = i18n.Tf("An earlier %s of %s was taken by the platform (see repeat_of) and exceeded the wait window, but its outcome is still unknown: no second create was sent. Check %s and ask the person whether to create anew.",
			"Предыдущий вызов %s для %s принят платформой (см. repeat_of) и превысил окно ожидания, но его исход всё ещё неизвестен: второе создание не отправлено. Проверьте %s и спросите человека, создавать ли заново.",
			name, quoteCloud(resource), nextTool)
		if !reads {
			out["message"] = said + " " + i18n.T("No verified read is available. Do not retry the change.", "Нет доступного чтения для проверки. Не повторяйте изменение.")
		}
		isErr = true
	} else if out["status"] == nil {
		out["status"] = "waiting"
	}
	repeatOf := map[string]any{"tool": name, "started_at": mc.StartedAt.UTC().Format(time.RFC3339)}
	if ref != "" {
		repeatOf[refField] = ref
	}
	out["repeat_of"] = repeatOf
	verified.put(out)
	return toJSON(out), isErr, true
}

func pgBackupListRepeatNote(readErr, notFound, listedMismatch bool) string {
	switch {
	case readErr && notFound && listedMismatch:
		return i18n.T(
			"A backup with the same name had a different ID, and reading the backup list returned not found; whether the earlier backup exists is uncertain — check pg_backups again before creating anew.",
			"В списке найдена резервная копия с тем же именем, но другим ID, а чтение списка резервных копий вернуло «не найдено»; исход предыдущей копии не определён — проверьте pg_backups снова перед повторным созданием.",
		)
	case readErr && notFound:
		return i18n.T(
			"Reading the backup list returned not found; the outcome of the earlier backup is uncertain — check pg_backups again before creating anew.",
			"Чтение списка резервных копий вернуло «не найдено»; исход предыдущей копии не определён — проверьте pg_backups снова перед повторным созданием.",
		)
	case readErr && listedMismatch:
		return i18n.T(
			"A backup with the same name had a different ID, and reading the backup list failed; whether the earlier backup exists is uncertain — check pg_backups again before creating anew.",
			"В списке найдена резервная копия с тем же именем, но другим ID, а чтение списка резервных копий завершилось ошибкой; исход предыдущей копии не определён — проверьте pg_backups снова перед повторным созданием.",
		)
	case readErr:
		return i18n.T(
			"Reading the backup list failed; the outcome of the earlier backup is uncertain — check pg_backups again before creating anew.",
			"Не удалось прочитать список резервных копий; исход предыдущей копии не определён — проверьте pg_backups снова перед повторным созданием.",
		)
	case listedMismatch:
		return i18n.T(
			"A backup with the same name is listed under a different ID; whether it belongs to the earlier create is uncertain — check pg_backups again before creating anew.",
			"В списке есть резервная копия с тем же именем, но другим ID; её принадлежность предыдущему созданию не определена — проверьте pg_backups снова перед повторным созданием.",
		)
	default:
		return ""
	}
}

type reservedIntentAction uint8

const (
	reservedIntentNone reservedIntentAction = iota
	reservedIntentStop
	reservedIntentAccepted
	reservedIntentUncertain
)

// reserveMadeCreate atomically locks (tool, project, resource) across
// goroutines and processes before repeat inspection and beginIntent.
// When stop is false and lock != nil, the caller holds lock while opening
// its intent and releases it immediately afterward.
func (r *Registry) reserveMadeCreate(ctx context.Context, name string, args map[string]any) (lock *os.File, scope, earlyText string, earlyErr, stop bool) {
	root, rooted := r.stateDir()
	if !rooted {
		return nil, "", "", false, false
	}
	resource, target, err := r.resourceOf(ctx, name, args)
	if err != nil {
		return nil, "", errResult(err), true, true
	}
	if resource == "" {
		return nil, "", "", false, false
	}
	eng, _ := r.engineOfProjectCall(ctx, args)
	if eng == nil {
		return nil, "", "", false, false
	}
	project := firstNonEmptyStr(callProject(ctx), projectOfCall(eng, intent.Intent{Tool: name, Name: resource, Target: target}, args))
	if project == "" || !r.admitRecordProject(project) {
		return nil, "", "", false, false
	}
	scope = madeCreateLockScope(name, project, resource)
	for range 2 {
		l, err := intent.LockCreate(ctx, intent.Dir(root), scope)
		if err != nil {
			if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
				return nil, "", errResult(fmt.Errorf(i18n.T("lock create target: %w", "блокировка цели создания: %w"), err)), true, true
			}
			return nil, "", errResult(r.intentWriteError(name, err)), true, true
		}
		if text, isErr, ok := r.repeatOfMadeLocked(ctx, name, args, true); ok {
			_ = l.Close()
			return nil, "", text, isErr, true
		}
		in, stopText, stopErr, action := r.inspectReservedMadeIntent(ctx, root, name, project, resource, eng)
		switch action {
		case reservedIntentStop:
			_ = l.Close()
			return nil, "", stopText, stopErr, true
		case reservedIntentAccepted:
			_ = l.Close()
			if text, isErr, ok := r.resolveAcceptedMadeIntent(ctx, name, resource, args, eng, in); ok {
				return nil, "", text, isErr, true
			}
			continue
		case reservedIntentUncertain:
			_ = l.Close()
			text, isErr := r.resolveUncertainMadeIntent(ctx, name, resource, args, in)
			return nil, "", text, isErr, true
		default:
			return l, scope, "", false, false
		}
	}
	return nil, "", safeRetryStop(false), true, true
}

func (r *Registry) inspectReservedMadeIntent(ctx context.Context, root, tool, project, resource string, eng *engine.Engine) (intent.Intent, string, bool, reservedIntentAction) {
	cur, fingerprint := eng.Maker(), makerFingerprint(eng)
	wantProject := projectscope.Canonical(project)
	for _, dir := range intent.Dirs(root) {
		if ctx.Err() != nil {
			return intent.Intent{}, errResult(ctx.Err()), true, reservedIntentStop
		}
		records, err := intent.ReadRecordsContext(ctx, dir, func(p string) bool {
			return projectscope.Canonical(p) == wantProject
		})
		if err != nil {
			return intent.Intent{}, errResult(r.intentWriteError(tool, err)), true, reservedIntentStop
		}
		for _, in := range records {
			if in.Tool != tool || in.Name != resource || projectscope.Canonical(in.ProjectID) != wantProject {
				continue
			}
			active := in.InFlight()
			if in.Counts && !in.Sent && !in.Held && !active && !in.Ended {
				continue
			}
			same := in.SameMaker(cur, fingerprint)
			if acceptedCreate(tool) {
				same = networkReceipt(in).receiptOwner(ctx, eng, wantProject)
			} else if !same && !r.projectBound {
				same = madeByKey(in.Key, cur)
			}
			if !same {
				if active || in.AcceptedID != "" || in.AcceptedOperation != "" || in.Sent || !in.Counts {
					return intent.Intent{}, safeRetryStop(false), true, reservedIntentStop
				}
				continue
			}
			if active {
				return intent.Intent{}, inFlightMadeAnswer(tool, resource, in), false, reservedIntentStop
			}
			if in.Sent && (in.AcceptedID != "" || in.AcceptedOperation != "") {
				return in, "", false, reservedIntentAccepted
			}
			if in.Sent || !in.Counts {
				return in, "", false, reservedIntentUncertain
			}
		}
	}
	return intent.Intent{}, "", false, reservedIntentNone
}

func madeReadStep(tool, resource string) (string, map[string]any) {
	switch tool {
	case "ca_deploy":
		return "ca_get", map[string]any{"name": resource}
	case "cert_issue_le":
		return "cert_list", map[string]any{"name": resource}
	case "image_create":
		return "image_list", map[string]any{"type": provision.ImageTypePrivate}
	default:
		return "", nil
	}
}

func inFlightMadeAnswer(tool, resource string, in intent.Intent) string {
	out := map[string]any{
		"status": "waiting",
		"name":   resource,
		"message": i18n.Tf(
			"An earlier %s of %s is already in progress: no second create was sent. Wait for it to finish and check its status.",
			"Предыдущий вызов %s для %s уже выполняется: второе создание не отправлено. Дождитесь его завершения и проверьте состояние.",
			tool, quoteCloud(resource)),
		"repeat_of": map[string]any{"tool": tool, "started_at": in.StartedAt.UTC().Format(time.RFC3339)},
	}
	cloudText(out, "message")
	if readTool, readArgs := madeReadStep(tool, resource); readTool != "" {
		nextStep(out, readTool, readArgs)
	}
	return toJSON(out)
}

func uncertainMadeAnswer(tool, resource string, in intent.Intent) string {
	readTool, readArgs := madeReadStep(tool, resource)
	var msg string
	if readTool != "" {
		msg = i18n.Tf(
			"An earlier %s of %s was sent and its outcome is still unknown: no second create was sent. Check %s to verify whether the resource exists; if uncertainty remains, ask the operator to review intent %s and verify the cloud state before taking further action (local manual diagnostic review does not unlock a retry).",
			"Предыдущий вызов %s для %s был отправлен, но его исход ещё неизвестен: второе создание не отправлено. Проверьте %s, появился ли ресурс; если неопределённость сохраняется, обратитесь к оператору для проверки намерения %s и состояния ресурса в облаке перед дальнейшими действиями (ручное диагностическое закрытие не открывает повторную отправку).",
			tool, quoteCloud(resource), readTool, quoteCloud(in.ID))
	} else {
		msg = i18n.Tf(
			"An earlier %s of %s was sent and its outcome is still unknown: no second create was sent. Ask the operator to review intent %s and verify the cloud state before taking further action (local manual diagnostic review does not unlock a retry).",
			"Предыдущий вызов %s для %s был отправлен, но его исход ещё неизвестен: второе создание не отправлено. Обратитесь к оператору для проверки намерения %s и состояния ресурса в облаке перед дальнейшими действиями (ручное диагностическое закрытие не открывает повторную отправку).",
			tool, quoteCloud(resource), quoteCloud(in.ID))
	}
	out := map[string]any{
		"status": "confirmation_required",
		"reason": clierrors.CodeConfirmationRequired,
		"name":   resource,
		"interrupted": map[string]any{
			"id":         in.ID,
			"tool":       tool,
			"read_tool":  readTool,
			"started_at": in.StartedAt.UTC().Format(time.RFC3339),
		},
		"repeat_of": map[string]any{"tool": tool, "started_at": in.StartedAt.UTC().Format(time.RFC3339)},
		"message":   msg,
	}
	cloudText(out, "message")
	if readTool != "" {
		nextStep(out, readTool, readArgs)
	}
	return toJSON(out)
}

func (r *Registry) resolveUncertainMadeIntent(ctx context.Context, tool, resource string, args map[string]any, in intent.Intent) (string, bool) {
	_, listed, listedID, listedStatus := r.checkByListWithStatus(ctx, intent.Intent{Tool: tool, Name: in.Name, Target: in.Target, ProjectID: in.ProjectID}, in.ProjectID)
	if listed {
		mc := madeCall{
			Tool:      in.Tool,
			Name:      in.Name,
			Target:    in.Target,
			ProjectID: in.ProjectID,
			ID:        listedID,
			StartedAt: in.StartedAt,
		}
		if text, isErr, handled := listedMadeRepeatAnswer(tool, resource, args, mc, listedID, listedStatus); handled {
			return text, isErr
		}
	}
	return uncertainMadeAnswer(tool, resource, in), true
}

func (r *Registry) resolveAcceptedMadeIntent(ctx context.Context, tool, resource string, args map[string]any, eng *engine.Engine, in intent.Intent) (string, bool, bool) {
	mc := madeCall{
		Tool:           in.Tool,
		Name:           in.Name,
		Target:         in.Target,
		ProjectID:      in.ProjectID,
		Key:            in.Key,
		KeyFingerprint: in.KeyFingerprint,
		ID:             in.AcceptedID,
		OperationID:    in.AcceptedOperation,
		OperationMAC:   in.OperationMAC,
		StartedAt:      in.StartedAt,
	}
	switch tool {
	case "ca_deploy":
		mc.Next = "ca_list"
		if mc.ID == "" {
			mc.ID = resource
		}
	case "cert_issue_le":
		if opID, ok := validCloudUUID(mc.OperationID); ok {
			mc.OperationID = opID
			mc.Next = "cert_operation"
			mc.NextArgs = map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds}
		} else {
			mc.OperationID = ""
			mc.Next = "cert_list"
			mc.NextArgs = map[string]any{"name": resource}
		}
	case "image_create":
		mc.Next = "image_list"
		mc.NextArgs = map[string]any{"type": provision.ImageTypePrivate}
	}
	forget := func() {
		intent.Close(in, history.Outcome{Result: history.Unknown})
	}
	return r.answerMadeRepeat(ctx, tool, resource, args, eng, mc, forget)
}

// forgetDeletedMadeFor takes away the files of creates going on whose resource the
// delete tool done.Tool, called with args, confirmed deleted: the repeat of such a
// create would wait on what is no more (A19-8, #2428). A file names its
// resource by the id the platform gave (madeCall.ID). «deleted» is the
// platform's word that it took the delete: the file goes at once.
// «already_deleted» is only a read that found nothing, which does not prove
// that an ongoing create operation has finished even past madeListGrace: the
// receipt stays and repeatOfMade checks the operation or read on the next
// repeat so no second billable create is sent while creation is still running.
func forgetDeletedMadeFor(root string, done intent.Intent, args map[string]any, answer string, owned func(string) bool, eng *engine.Engine) {
	name := done.Tool
	d := decls[name].Delete
	id := stringArg(args, d.arg)
	if d.arg == "" || id == "" || answerStatus(answer) != "deleted" {
		return
	}
	forgetDeletedMadeID(root, done, id, owned, eng)
}

// A sent delete closed by a card read retires the same receipt as a
// synchronous delete. Neither a list miss nor a bare already_deleted can.
func (r *Registry) forgetObservedDelete(in intent.Intent, eng *engine.Engine) {
	_, kind, id, byID := deleteByID(in)
	if !in.Sent || !byID || kind != kindDisk || eng == nil || readSkipOf(kind, in.Key, in.KeyFingerprint, eng) != readSent {
		return
	}
	if root, ok := r.stateDir(); ok {
		forgetDeletedMadeID(root, in, id, r.sameRecordProject(in.ProjectID), eng)
	}
}

func forgetDeletedMadeID(root string, done intent.Intent, id string, owned func(string) bool, eng *engine.Engine) {
	name := done.Tool
	dir := MadeDir(root)
	if info, err := os.Lstat(dir); err != nil || !info.IsDir() {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	deleteProject := done.ProjectID
	if deleteProject == "" && eng != nil {
		deleteProject = eng.Config.ProjectID
	}
	deleteProject = projectscope.Canonical(deleteProject)
	checkOwner := done.Key != nil || done.KeyFingerprint != "" || eng != nil
	cur, fp := done.Key, done.KeyFingerprint
	if eng != nil {
		if cur == nil {
			cur = eng.Maker()
		}
		if fp == "" {
			fp = makerFingerprint(eng)
		}
	}
	for _, e := range entries {
		// Only a name of the form madeKey makes: the directory is read, and
		// what it lists is not a path to remove (FB180-1).
		if !madeName.MatchString(e.Name()) {
			continue
		}
		file := filepath.Join(dir, e.Name())
		b, err := config.ReadFileNoFollowLimit(file, maxReceiptFileBytes)
		var mc madeCall
		if err != nil || json.Unmarshal(b, &mc) != nil || !sameResourceID(mc.ID, id) || networkCreate(mc.Tool) || (owned != nil && !owned(mc.ProjectID)) {
			continue
		}
		if decls[mc.Tool].Created.delete != name {
			continue
		}
		if owned == nil && mc.ProjectID != "" {
			if (deleteProject == "" && checkOwner) || (deleteProject != "" && projectscope.Canonical(mc.ProjectID) != deleteProject) {
				continue
			}
		}
		if checkOwner {
			identity := intent.Intent{Key: mc.Key, KeyFingerprint: mc.KeyFingerprint}
			if !identity.SameMaker(cur, fp) || identity.DifferentMaker(cur, fp) || mc.Key.Other(cur) {
				continue
			}
		}
		forgetMadeOf(intent.Dir(root), file)
	}
}

// Remove only a regular receipt in one of this journal's receipt directories.
// The file name comes from a directory entry or a key generated by evo.
func forgetMadeOf(journal, file string) {
	dir := filepath.Dir(file)
	name := filepath.Base(file)
	subName := filepath.Base(dir)
	if (dir != filepath.Join(journal, "made") && dir != filepath.Join(journal, "observed") && dir != filepath.Join(journal, "deleting")) || !madeName.MatchString(name) {
		return
	}
	intentsRoot, err := intent.OpenExistingIntentsRoot(journal)
	if err != nil {
		return
	}
	defer intentsRoot.Close()
	dirInfo, err := intentsRoot.Lstat(subName)
	if err != nil || dirInfo.Mode().Type() != os.ModeDir {
		return
	}
	subRoot, err := intentsRoot.OpenRoot(subName)
	if err != nil {
		return
	}
	defer subRoot.Close()
	if info, err := subRoot.Lstat(name); err == nil && info.Mode().IsRegular() {
		_ = config.YieldingToReaders(func() error { return subRoot.Remove(name) })
	}
}

// receiptOwner checks a receipt against an independently scoped call.
// An old secret cannot be used after rotation. effectiveMaker may fall
// back to profile data, so also require the subject of the pinned IAM token.
func (mc madeCall) receiptOwner(ctx context.Context, eng *engine.Engine, project string) bool {
	if eng == nil || mc.Key == nil {
		return false
	}
	want := projectscope.Canonical(mc.ProjectID)
	if want != "" && want != projectscope.Canonical(project) {
		return false
	}
	fp := makerFingerprint(eng)
	signed := mc.OperationID != "" || len(mc.OperationMAC) > 0
	deleting := mc.DeleteOperation != "" || mc.DeleteStartedAt != 0 || len(mc.DeleteMAC) > 0
	if signed && (mc.OperationID == "" || len(mc.OperationMAC) != sha256.Size) || deleting && len(mc.DeleteMAC) != sha256.Size {
		return false
	}
	if mc.KeyFingerprint == fp || mc.KeyFingerprint == "" {
		if (signed || deleting) && (fp == "" || mc.KeyFingerprint == "") {
			return false
		}
		identity := intent.Intent{Key: mc.Key, KeyFingerprint: mc.KeyFingerprint}
		return identity.SameMaker(pinnedMaker(ctx, eng), fp) &&
			(!signed || hmac.Equal(mc.OperationMAC, mc.operationMAC(eng))) &&
			(!deleting || mc.deleting(eng))
	}
	if fp == "" || want == "" || (eng.Config.ProjectID != "" && want != projectscope.Canonical(eng.Config.ProjectID)) || mc.Key.ServiceAccountID == "" {
		return false
	}
	ctx = withCallAuthPin(ctx)
	_, sa := effectiveMaker(ctx, eng)
	sub, pinned := callAuthPinOf(ctx).pinnedSub()
	return pinned && sameServiceAccountID(sub, sa) && sameServiceAccountID(mc.Key.ServiceAccountID, sub)
}

func (mc madeCall) sameNetworkMaker(ctx context.Context, eng *engine.Engine) bool {
	return eng != nil && mc.receiptOwner(ctx, eng, eng.Config.ProjectID)
}

func (mc madeCall) ownsDelete(ctx context.Context, eng *engine.Engine) bool {
	// Standalone deletion may be scoped by a verified parent even when
	// the profile has no default project. The signed project is checked
	// against that parent by the loader.
	return len(mc.DeleteMAC) > 0 && mc.receiptOwner(ctx, eng, mc.ProjectID)
}

// Only receipts produced by these handlers can authorize an operation read.
func acceptedCreate(tool string) bool {
	switch tool {
	case "vpc_create", "vpc_route_create", "dns_zone_create", "dns_record_create", "cert_issue_le":
		return true
	}
	return false
}

func acceptedDelete(tool string) bool {
	switch tool {
	case "vpc_delete", "vpc_route_delete", "dns_zone_delete", "dns_record_delete":
		return true
	}
	return false
}

func acceptedTool(tool string) bool { return acceptedCreate(tool) || acceptedDelete(tool) }

func acceptedOperationTool(tool string) string {
	if acceptedDelete(tool) {
		return groupOf(tool) + "_operation"
	}
	return asyncCreateOperation(tool)
}

// A profile may carry a display identity without a token subject. Such a
// credential can still use its own signature, but cannot authorize rotation.
func receiptMaker(ctx context.Context, eng *engine.Engine) *state.Maker {
	if eng == nil {
		return nil
	}
	ctx = withCallAuthPin(ctx)
	maker, sa := effectiveMaker(ctx, eng)
	if maker == nil {
		return nil
	}
	if sub, pinned := callAuthPinOf(ctx).pinnedSub(); pinned && sameServiceAccountID(sub, sa) {
		return maker
	}
	return state.NewMaker("", eng.Config.KeyID)
}

func (mc *madeCall) signReceipt(ctx context.Context, eng *engine.Engine) {
	mc.Key = receiptMaker(ctx, eng)
	mc.KeyFingerprint = makerFingerprint(eng)
	mc.OperationMAC = mc.operationMAC(eng)
	mc.DeleteMAC = mc.deleteMAC(eng)
	mc.CreateDoneMAC = mc.createDoneMAC(eng)
}

// Read privately through the service client. Going through a public handler
// here would require admitting the operation before proving its provenance.
func (r *Registry) boundOperation(ctx context.Context, group, opID, id string) map[string]any {
	if !isUUID(id) || !isUUID(opID) {
		return nil
	}
	key := "receipt-operation/" + callProject(ctx) + "/" + group + "/" + opID + "/" + id
	result, _ := onceACall(ctx, key, func() (map[string]any, error) {
		var op any
		var err error
		switch group {
		case "vpc":
			cli, e := r.vpcClient(ctx)
			if e != nil {
				return nil, nil
			}
			op, err = cli.GetOperation(ctx, opID)
		case "dns":
			cli, e := r.dnsClient(ctx)
			if e != nil {
				return nil, nil
			}
			op, err = cli.GetOperation(ctx, opID)
		case "cert":
			cli, e := r.certClient(ctx)
			if e != nil {
				return nil, nil
			}
			op, err = cli.GetOperation(ctx, opID)
		default:
			return nil, nil
		}
		if err != nil {
			return nil, nil
		}
		m := opToMap(op)
		if !operationBindsResource(m, opID, id) {
			return nil, nil
		}
		return m, nil
	})
	return result
}

func operationBindsResource(m map[string]any, opID, id string) bool {
	return isUUID(id) && isUUID(opID) && !clierrors.HasCloudErrors(m["errors"]) && madeOperationMatches(toJSON(m), opID, id) &&
		sameResourceID(firstNonEmptyStr(stringArg(m, "resource_id"), stringArg(m, "resourceId")), id)
}

// The old signature cannot be checked with a new secret. A token subject
// alone never establishes which operation belongs to the project.
func (r *Registry) recoveredOwner(ctx context.Context, mc madeCall, eng *engine.Engine, opID string) (operationOwner, bool) {
	created := opID != "" && sameResourceID(mc.OperationID, opID)
	deleted := opID != "" && sameResourceID(mc.DeleteOperation, opID)
	if created == deleted || created && len(mc.OperationMAC) == 0 || deleted && len(mc.DeleteMAC) == 0 ||
		!mc.receiptOwner(ctx, eng, mc.ProjectID) {
		return operationOwner{}, false
	}
	owner := mc.operationOwner()
	if owner.fingerprint == makerFingerprint(eng) {
		return owner, true
	}
	ctx = pager.InventoryRead(withCallProject(ctx, owner.project))
	if r.boundOperation(ctx, groupOf(mc.Tool), opID, mc.ID) == nil {
		return operationOwner{}, false
	}
	id := mc.ID
	var kind *ownerKind
	switch mc.Tool {
	case "vpc_route_create", "vpc_route_delete":
		parent, ok := strings.CutPrefix(mc.Target, "vpc_id=")
		if !ok || !isUUID(parent) {
			return operationOwner{}, false
		}
		cli, err := r.vpcClient(ctx)
		if err != nil {
			return operationOwner{}, false
		}
		view, err := routeDeletionView(ctx, cli, parent)
		if err != nil || !sameResourceID(stringArg(view.parent, "id"), parent) ||
			projectscope.Canonical(projectField(view.parent)) != owner.project ||
			!slices.ContainsFunc(view.routes, func(row map[string]any) bool { return sameResourceID(stringArg(row, "id"), mc.ID) }) {
			return operationOwner{}, false
		}
	case "dns_record_create", "dns_record_delete":
		project, err := kindDNSRecord.project(ctx, &ownerCall{r: r, eng: eng}, id)
		if err != nil || projectscope.Canonical(project) != owner.project {
			return operationOwner{}, false
		}
	case "vpc_create", "vpc_delete":
		kind = kindVPC
	case "dns_zone_create", "dns_zone_delete":
		kind = kindDNSZone
	case "cert_issue_le":
		kind = kindCert
	default:
		return operationOwner{}, false
	}
	if kind != nil {
		if !isUUID(id) {
			return operationOwner{}, false
		}
		card, err := kind.card(ctx, &ownerCall{r: r, eng: eng}, id)
		if err != nil || !sameResourceID(stringArg(card, "id"), id) || projectscope.Canonical(projectField(card)) != owner.project {
			return operationOwner{}, false
		}
	}
	owner.fingerprint = makerFingerprint(eng)
	return owner, true
}

// Compare IDs in their resource namespace. Only the parent itself
// conflicts with an outstanding child, not each of its siblings.
func (r *Registry) pendingMutationConflict(ctx context.Context, tool string, args map[string]any, p *Plan) error {
	if decls[tool].Sensitive {
		return nil
	}
	root, ok := r.stateDir()
	if !ok {
		return nil
	}
	project := projectscope.Canonical(firstNonEmptyStr(p.provenProject, p.createProject, callProject(ctx), stringArg(args, "project_id")))
	matches := func(kind *ownerKind, id string) bool {
		if id == "" {
			return false
		}
		for _, arg := range decls[tool].IDArgs {
			if arg.kind == kind && slices.ContainsFunc(arg.values(args), func(value string) bool { return sameResourceID(id, value) }) {
				return true
			}
		}
		return false
	}
	for _, in := range r.pendingIn(ctx, root) {
		if !in.VerificationPending || in.Tool == tool || project != "" && in.ProjectID != "" && projectscope.Canonical(in.ProjectID) != project {
			continue
		}
		id := in.AcceptedID
		if id == "" {
			continue
		}
		var conflict bool
		switch in.Tool {
		case "vpc_create", "vpc_delete":
			conflict = matches(kindVPC, id) || sameResourceID(id, stringArg(args, "vpc_id")) ||
				sameCanonicalIntentTarget(parentRef("vpc_id", id), p.provenParent) ||
				slices.ContainsFunc(p.provenVPCIDs, func(v string) bool { return sameResourceID(id, v) })
		case "dns_zone_create", "dns_zone_delete":
			conflict = matches(kindDNSZone, id) || sameResourceID(id, stringArg(args, "zone_id")) ||
				sameCanonicalIntentTarget(parentRef("zone_id", id), p.provenParent)
		case "cert_issue_le":
			conflict = matches(kindCert, id)
		case "vpc_route_create", "vpc_route_delete":
			parent, _ := strings.CutPrefix(in.Target, "vpc_id=")
			conflict = sameResourceID(id, stringArg(args, "route_id")) || tool == "vpc_delete" && matches(kindVPC, parent)
		case "dns_record_create", "dns_record_delete":
			parent, _ := strings.CutPrefix(firstNonEmptyStr(in.AcceptedParent, in.Target), "zone_id=")
			conflict = matches(kindDNSRecord, id) || tool == "dns_zone_delete" && matches(kindDNSZone, parent)
		}
		if conflict {
			return clierrors.New(clierrors.CodeConfigInvalid, i18n.T("An earlier operation on this resource is still awaiting verification.", "Предыдущая операция с этим ресурсом ещё ожидает проверки."), i18n.T("Check the operation before making another change.", "Проверьте операцию перед следующим изменением."))
		}
	}
	return nil
}

// A direct operation read and a resumed mutation use identical settlement
// criteria. Pending, inconsistent and unrecognised answers are never final.
func finishAccepted(ctx context.Context, in intent.Intent, m map[string]any) (history.Outcome, bool) {
	opID := in.AcceptedOperation
	out := history.Outcome{OperationID: opID, ResourceID: in.AcceptedID}
	if !opTerminal(m) || m["still_running"] == true || !madeOperationMatches(toJSON(m), opID, in.AcceptedID) {
		return out, false
	}
	if _, _, failed := opFailure(m["error"]); failed {
		out.Result, out.Reason = history.Error, clierrors.CodeAPIError
	} else if done, _ := m["done"].(bool); !done || !isOpOKError(m["error"]) {
		return out, false
	} else if acceptedDelete(in.Tool) {
		out.Result = history.Deleted
	} else {
		out.Result = history.Created
		out.ResourceID = madeReceiptID(in.Tool, firstNonEmptyStr(in.AcceptedID, stringArg(m, "resource_id"), stringArg(m, "resourceId")))
	}
	if intent.Close(in, out) == nil {
		forgetPending(ctx)
	}
	return out, true
}

func (r *Registry) settleAcceptedOperation(ctx context.Context, opTool, opID string, m map[string]any) {
	if opTool != "vpc_operation" && opTool != "dns_operation" && opTool != "cert_operation" {
		return
	}
	root, ok := r.stateDir()
	if !ok || !isUUID(opID) {
		return
	}
	for _, in := range r.pendingIn(ctx, root) {
		if !in.VerificationPending || in.InFlight() || !acceptedTool(in.Tool) || acceptedOperationTool(in.Tool) != opTool || !sameResourceID(in.AcceptedOperation, opID) {
			continue
		}
		if project := callProject(ctx); project != "" && projectscope.Canonical(in.ProjectID) != project {
			continue
		}
		eng, err := r.engineOfProjectCall(ctx, nil)
		if err != nil || eng == nil || !networkReceipt(in).sameNetworkMaker(ctx, eng) {
			continue
		}
		if in.KeyFingerprint != makerFingerprint(eng) {
			if !r.projectBound && acceptedDelete(in.Tool) {
				if !operationBindsResource(m, opID, in.AcceptedID) {
					continue
				}
			} else if _, ok := r.recoveredOwner(ctx, networkReceipt(in), eng, opID); !ok {
				continue
			}
		}
		// Record and route creates also guard against an empty, lagging
		// list. If the original publication failed, transfer that guard
		// under the same reservation before closing its only receipt.
		if networkCreate(in.Tool) && m["done"] == true && isOpOKError(m["error"]) {
			if !madeOperationMatches(toJSON(m), opID, in.AcceptedID) || !r.publishRecoveredCreate(ctx, root, in, m, eng) {
				continue
			}
		}
		finishAccepted(ctx, in, m)
	}
}

func (r *Registry) publishRecoveredCreate(ctx context.Context, root string, in intent.Intent, m map[string]any, eng *engine.Engine) bool {
	lock, err := intent.LockCreate(ctx, in.Dir, networkLockScope(in.Tool, projectscope.Canonical(in.ProjectID), in.Target))
	if err != nil {
		return false
	}
	defer lock.Close()
	mc := networkReceipt(in)
	if mc.ID == "" {
		mc.ID = madeReceiptID(in.Tool, firstNonEmptyStr(stringArg(m, "resource_id"), stringArg(m, "resourceId")))
	}
	mc.Next = receiptOperation(in.Tool)
	mc.NextArgs = map[string]any{"operation_id": mc.OperationID, "wait_seconds": opWaitMaxSeconds}
	mc.signReceipt(ctx, eng)
	key := networkMadeKey(mc)
	dir := MadeDir(root)
	if _, err := os.Lstat(filepath.Join(dir, key)); !errors.Is(err, os.ErrNotExist) {
		return false
	}
	return r.saveMade(ctx, dir, key, mc, eng)
}

func (r *Registry) checkAcceptedDelete(ctx context.Context, in intent.Intent, eng *engine.Engine, private bool) (string, bool, bool) {
	ctx = pager.InventoryRead(ctx)
	id := in.AcceptedID
	arg := decls[in.Tool].Delete.arg
	var card map[string]any
	var err error
	var vpcID string
	switch in.Tool {
	case "vpc_route_delete":
		var ok bool
		vpcID, ok = strings.CutPrefix(in.Target, "vpc_id=")
		if !ok || !isUUID(vpcID) || !isUUID(id) {
			return safeRetryStop(false), true, true
		}
		cli, e := r.vpcClient(ctx)
		if e != nil {
			return errResult(e), true, true
		}
		view, e := routeDeletionView(ctx, cli, vpcID)
		if e != nil {
			return errResult(e), true, true
		}
		if !sameResourceID(stringArg(view.parent, "id"), vpcID) || in.ProjectID == "" || projectscope.Canonical(projectField(view.parent)) != projectscope.Canonical(in.ProjectID) {
			return safeRetryStop(false), true, true
		}
		for _, row := range view.routes {
			if sameResourceID(stringArg(row, "id"), id) {
				card = row
				break
			}
		}
		if card == nil {
			err = clierrors.New(clierrors.CodeNotFound, i18n.T("Route not found in the VPC.", "Маршрут не найден в VPC."), "")
		}
	case "vpc_delete":
		card, err = kindVPC.card(ctx, &ownerCall{r: r, eng: eng}, id)
	case "dns_zone_delete", "dns_record_delete":
		cli, e := dnsClientForEngine(ctx, eng)
		if e != nil {
			return errResult(e), true, true
		}
		if in.Tool == "dns_zone_delete" {
			card, err = cli.GetZone(ctx, in.Visibility, id)
		} else {
			card, err = dnsGetRecord(ctx, cli, in.Visibility, id)
		}
	default:
		return safeRetryStop(false), true, true
	}
	if text, bad, gone := r.alreadyDeleted(in.Tool, arg, id, err); gone {
		if private || in.AcceptedOperation == "" {
			intent.Close(in, history.Outcome{Result: history.Deleted, ResourceID: id, OperationID: in.AcceptedOperation})
			forgetPending(ctx)
		}
		return text, bad, true
	}
	if private {
		return safeRetryStop(false), true, true
	}
	if in.AcceptedOperation != "" {
		if card != nil && !confirmAttempted(ctx) {
			status := stringArg(card, "status")
			target := map[string]any{"id": id, "name": stringArg(card, "name"), "status": status}
			if p := passingRefusal(id, id, status, target); p != nil {
				return withUntrusted(decls[in.Tool].Untrusted, p.answer), p.answerErr, true
			}
			if p := alreadyDeleting(id, status, target); p != nil {
				return withUntrusted(decls[in.Tool].Untrusted, p.answer), p.answerErr, true
			}
		}
		return "", false, false
	}
	if err != nil {
		return errResult(err), true, true
	}
	if !sameResourceID(stringArg(card, "id"), id) || projectField(card) != "" && in.ProjectID != "" && projectscope.Canonical(projectField(card)) != projectscope.Canonical(in.ProjectID) {
		return safeRetryStop(false), true, true
	}
	args := map[string]any{arg: id}
	if in.Visibility != "" {
		args["type"] = in.Visibility
	}
	out := map[string]any{arg: id, "status": "deleting", "already_deleting": true, "note": i18n.T("The cloud accepted deletion without an operation ID. Check the resource before trying again.", "Облако приняло удаление без идентификатора операции. Проверьте ресурс перед повторной попыткой.")}
	if vpcID != "" {
		r.verifiedReadStep(ctx, in.Tool, args, "vpc_routes", map[string]any{"vpc_id": vpcID}).put(out)
	} else {
		r.verifiedReadStep(ctx, in.Tool, args, strings.TrimSuffix(in.Tool, "_delete")+"_get", args).put(out)
	}
	cloudText(out, arg)
	if out["next_args"] != nil {
		cloudText(out, "next_args")
	}
	return toJSON(out), false, true
}

// A bound call may fail ownership lookup before reaching the repeat
// handler because its target has already disappeared. Preserve the denial
// verbatim. Only a separate, private read may settle the local receipt.
func (r *Registry) reconcileBoundDelete(t Tool, next Handler) Handler {
	if !acceptedDelete(t.Name) {
		return next
	}
	return func(ctx context.Context, args map[string]any) (string, bool) {
		answer, failed := next(ctx, args)
		if failed && madeNotFound(answer) && !isReadOnlyPreview(ctx) {
			r.reconcileAcceptedNetwork(ctx, t.Name, args, true)
		}
		return answer, failed
	}
}

func (r *Registry) resumeAcceptedNetwork(ctx context.Context, tool string, args map[string]any) (string, bool, bool) {
	return r.reconcileAcceptedNetwork(ctx, tool, args, false)
}

func (r *Registry) reconcileAcceptedNetwork(ctx context.Context, tool string, args map[string]any, privateOnly bool) (string, bool, bool) {
	if !acceptedTool(tool) || networkCreate(tool) || reservedMadeCreate(tool) || isDryRun(ctx) {
		return "", false, false
	}
	root, ok := r.stateDir()
	if !ok {
		return "", false, false
	}
	name, target := r.intentResource(tool, args)
	deletion := decls[tool].Delete.arg
	opTool := acceptedOperationTool(tool)
	for _, in := range r.pendingIn(ctx, root) {
		if in.Tool != tool || !in.VerificationPending {
			continue
		}
		if deletion != "" {
			if tool == "vpc_route_delete" && !sameCanonicalIntentTarget(in.Target, parentRef("vpc_id", stringArg(args, "vpc_id"))) {
				continue
			}
			if !sameResourceID(in.AcceptedID, stringArg(args, deletion)) {
				continue
			}
		} else if in.Name != name || !sameOptionalIntentTarget(in.Target, target) {
			continue
		}
		project := projectscope.Canonical(in.ProjectID)
		if p := callProject(ctx); p != "" && project != "" && p != project {
			continue
		}
		eng, err := r.engineOfProjectCall(ctx, args)
		if err != nil || eng == nil {
			return safeRetryStop(false), true, true
		}
		if project != "" && eng.Config.ProjectID != "" && projectscope.Canonical(eng.Config.ProjectID) != project {
			continue
		}
		if in.InFlight() {
			return safeRetryStop(true), true, true
		}
		if tool == "vpc_create" && !in.SameCall(r.canonArgs(tool, args)) || tool == "dns_zone_create" && in.Visibility != "" && in.Visibility != dnsVisibility(args) {
			return safeRetryStop(false), true, true
		}
		mc := networkReceipt(in)
		if !mc.receiptOwner(ctx, eng, project) {
			return safeRetryStop(false), true, true
		}
		opID, valid := validCloudUUID(in.AcceptedOperation)
		if !valid {
			if deletion != "" {
				return r.checkAcceptedDelete(ctx, in, eng, privateOnly)
			}
			return safeRetryStop(false), true, true
		}
		if privateOnly || r.projectBound || in.KeyFingerprint != makerFingerprint(eng) {
			var owner operationOwner
			var verified bool
			if !privateOnly {
				owner, verified = r.verifySignedOperationReceipt(ctx, mc, tool, groupOf(opTool), opID, eng)
			}
			if !verified {
				// A deleted object can no longer prove its project for a
				// public operation read. Only reconcile its absence locally.
				if deletion != "" && (privateOnly || in.KeyFingerprint != makerFingerprint(eng)) && project != "" && r.admitRecordProject(project) {
					readCtx := pager.InventoryRead(withCallProject(ctx, project))
					m := r.boundOperation(readCtx, groupOf(tool), opID, in.AcceptedID)
					if m["done"] == true && isOpOKError(m["error"]) {
						return r.checkAcceptedDelete(readCtx, in, eng, true)
					}
				}
				if !privateOnly {
					return r.WithResourceRead(ctx, tool, args, safeRetryStop(false)), true, true
				}
				return safeRetryStop(false), true, true
			}
			if r.projectBound {
				r.ops.rememberOwner(groupOf(opTool), opID, owner)
			}
		}
		op, found := r.Lookup(opTool)
		if !found || !r.canReadOperation(ctx, op.Group, opID) {
			return r.WithResourceRead(ctx, tool, args, safeRetryStop(false)), true, true
		}
		answer, bad := op.Handler(context.WithValue(ctx, createReceiptRead{}, true), map[string]any{"operation_id": opID})
		if bad {
			return answer, true, true
		}
		if !madeOperationMatches(answer, opID, in.AcceptedID) {
			return safeRetryStop(false), true, true
		}
		var result map[string]any
		if json.Unmarshal([]byte(answer), &result) != nil {
			return safeRetryStop(false), true, true
		}
		if out, terminal := finishAccepted(ctx, in, result); terminal {
			if out.Result == history.Error {
				if deletion != "" {
					msg, code, _ := opFailure(result["error"])
					text, bad := deleteOperationRefused(ctx, deleteWatch{tool: tool, ref: in.AcceptedID, opID: opID}, msg, code)
					return text, bad, true
				}
				return errAnswer(clierrors.New(clierrors.CodeAPIError, i18n.T("The earlier creation failed.", "Предыдущее создание завершилось ошибкой."), ""), map[string]any{"operation_id": opID}), true, true
			}
			fields := map[string]any{"operation_id": opID}
			key := decls[tool].Created.id
			if deletion != "" {
				if text, bad, handled := r.checkAcceptedDelete(ctx, in, eng, false); handled {
					return text, bad, true
				}
				key = deletion
				fields["status"] = "deleted"
			} else {
				fields["status"] = "created"
			}
			if out.ResourceID != "" {
				fields[key] = out.ResourceID
				cloudText(fields, key)
			} else {
				r.resourceReadStep(ctx, tool, args).put(fields)
			}
			cloudText(fields, "operation_id")
			return toJSON(fields), false, true
		}
		progress := map[string]any{"status": "waiting", "operation_id": opID}
		if deletion != "" {
			progress["status"] = "deleting"
			progress["already_deleting"] = true
		}
		r.verifiedReadStep(ctx, tool, args, opTool, map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds}).put(progress)
		return toJSON(progress), false, true
	}
	return "", false, false
}
