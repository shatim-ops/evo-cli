// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mk8s"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

const (
	k8sStatusUpgrading = "OBJECT_STATUS_UPGRADING"

	k8sUpgradeReceiptPending  = "pending"
	k8sUpgradeReceiptAccepted = "accepted"
	k8sUpgradeReceiptUnknown  = "unknown"

	// k8sUpgradeLockStripes bounds the number of persistent lock files created
	// in the k8s-upgrade receipt directory across arbitrary target IDs.
	k8sUpgradeLockStripes = 32

	// k8sUpgradeOpClockSkew bounds tolerated clock skew between local receipt
	// StartedAt and cloud operation timestamps when verifying provenance.
	k8sUpgradeOpClockSkew = 30 * time.Second
)

// k8sVersionRe accepts explicit SemVer 2.0.0 Kubernetes versions (with an
// optional leading "v"), rejecting leading zeroes in numeric core/prerelease
// identifiers while allowing hyphens in alphanumeric prerelease/build parts.
var k8sVersionRe = regexp.MustCompile(`^v?(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*)(?:\.(?:0|[1-9][0-9]*|[0-9A-Za-z-]*[A-Za-z-][0-9A-Za-z-]*))*)?(?:\+[0-9A-Za-z-]+(?:\.[0-9A-Za-z-]+)*)?$`)

// upgradeWait bounds how long k8s_upgrade / k8s_nodepool_upgrade waits for its
// operation before returning status=upgrading with k8s_operation as next_tool.
// Package-level hooks exist only so unit tests can inject faults or shorten waits.
var (
	upgradeWait          = opWaitMaxSeconds
	k8sUpgradeSyncFile   = func(f *os.File) error { return f.Sync() }
	k8sUpgradeSyncDir    = config.SyncDir
	k8sUpgradeRemoveHook func(string) error
)

// k8sUpgradeTarget describes either cluster control-plane upgrade or node-pool
// upgrade so both share one planner, one receipt format and one recovery gate.
type k8sUpgradeTarget struct {
	tool      string
	idArg     string
	readTool  string
	whatEN    string
	whatRU    string
	whatRUAcc string
	statusKey string
	resource  string
	isPool    bool
}

var (
	k8sClusterUpgradeTarget = k8sUpgradeTarget{
		tool:      "k8s_upgrade",
		idArg:     "cluster_id",
		readTool:  "k8s_get",
		whatEN:    "Kubernetes cluster",
		whatRU:    "кластер Kubernetes",
		whatRUAcc: "кластер Kubernetes",
		statusKey: "cluster_status",
		resource:  engine.ResourceK8sCluster,
	}
	k8sNodePoolUpgradeTarget = k8sUpgradeTarget{
		tool:      "k8s_nodepool_upgrade",
		idArg:     "nodepool_id",
		readTool:  "k8s_nodepool_get",
		whatEN:    "node pool",
		whatRU:    "группа узлов",
		whatRUAcc: "группу узлов",
		statusKey: "pool_status",
		resource:  engine.ResourceK8sNodePool,
		isPool:    true,
	}
)

func k8sUpgradeTargetOf(tool string) (k8sUpgradeTarget, bool) {
	switch tool {
	case "k8s_upgrade":
		return k8sClusterUpgradeTarget, true
	case "k8s_nodepool_upgrade":
		return k8sNodePoolUpgradeTarget, true
	default:
		return k8sUpgradeTarget{}, false
	}
}

type k8sUpgradeReservationKey struct{}

// k8sUpgradeReservation holds the striped OS file lock serializing receipt
// inspection, exclusive receipt creation, and POST across goroutines and
// processes sharing the state directory.
type k8sUpgradeReservation struct {
	lock *os.File
}

func (g *k8sUpgradeReservation) release() {
	if g == nil || g.lock == nil {
		return
	}
	_ = g.lock.Close()
	g.lock = nil
}

func withK8sUpgradeReservation(ctx context.Context, res *k8sUpgradeReservation) context.Context {
	return context.WithValue(ctx, k8sUpgradeReservationKey{}, res)
}

func k8sUpgradeReservationOf(ctx context.Context) *k8sUpgradeReservation {
	res, _ := ctx.Value(k8sUpgradeReservationKey{}).(*k8sUpgradeReservation)
	return res
}

func k8sUpgradeLockScope(tool, resourceID string) string {
	sum := sha256.Sum256([]byte(tool + "\x00" + projectscope.Canonical(resourceID)))
	stripe := int(sum[0]) % k8sUpgradeLockStripes
	return fmt.Sprintf("k8s-upgrade-stripe-%02d", stripe)
}

func lockK8sUpgradeTarget(ctx context.Context, root, tool, resourceID string) (*os.File, error) {
	if err := ensureK8sUpgradeReceiptDir(root); err != nil {
		return nil, err
	}
	return intent.LockCreate(ctx, k8sUpgradeReceiptDir(root), k8sUpgradeLockScope(tool, resourceID))
}

// k8sUpgradeReserve is the declarative ReserveTarget hook for k8s_upgrade and
// k8s_nodepool_upgrade.
func k8sUpgradeReserve(ctx context.Context, r *Registry, t Tool, args map[string]any) (context.Context, func(), error) {
	res, err := r.reserveK8sUpgrade(ctx, t.Name, args)
	if err != nil || res == nil {
		return ctx, nil, err
	}
	return withK8sUpgradeReservation(ctx, res), res.release, nil
}

func (r *Registry) reserveK8sUpgrade(ctx context.Context, tool string, args map[string]any) (*k8sUpgradeReservation, error) {
	spec, ok := k8sUpgradeTargetOf(tool)
	if !ok {
		return nil, nil
	}
	targetID := stringArg(args, spec.idArg)
	if targetID == "" {
		return nil, nil
	}
	// Reject invalid version syntax before touching the state directory or lock.
	if _, err := validateK8sUpgradeVersionArg(args, spec); err != nil {
		return nil, nil
	}
	root, rooted := r.stateDir()
	if !rooted {
		return nil, nil
	}
	lock, err := lockK8sUpgradeTarget(ctx, root, spec.tool, targetID)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
			return nil, err
		}
		return nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not lock the state directory for this Kubernetes upgrade.",
				"Не удалось заблокировать каталог состояния для обновления Kubernetes."),
			i18n.T("Check access to the state directory before retrying.",
				"Проверьте доступ к каталогу состояния перед повтором."), err)
	}
	return &k8sUpgradeReservation{lock: lock}, nil
}

// k8sUpgradeSnapshot is what a read of a cluster or node pool tells evo about
// its current version, upgrade progress and allowed target versions.
type k8sUpgradeSnapshot struct {
	id                      string
	name                    string
	status                  string
	projectID               string
	currentVersion          string
	desiredVersion          string
	phase                   string
	upgradeAvailable        *bool
	upgradeAvailableInvalid bool
	availableVersions       []string
	clusterID               string
	clusterName             string
	clusterStatus           string
	clusterVersion          string
	clusterDesiredVersion   string
	clusterPhase            string
}

// k8sUpgradeReceipt records an in-flight, accepted or unknown-outcome upgrade
// POST so a retry never sends a duplicate irreversible upgrade without proof.
type k8sUpgradeReceipt struct {
	ID                 string       `json:"id"`
	Tool               string       `json:"tool"`
	ResourceID         string       `json:"resource_id"`
	ProjectID          string       `json:"project_id,omitempty"`
	FromVersion        string       `json:"from_version"`
	TargetVersion      string       `json:"target_version"`
	Key                *state.Maker `json:"key,omitempty"`
	KeyFingerprint     string       `json:"key_fingerprint,omitempty"`
	State              string       `json:"state"`
	ReceiptMAC         []byte       `json:"receipt_mac,omitempty"`
	OperationID        string       `json:"operation_id,omitempty"`
	OperationCreatedAt string       `json:"operation_created_at,omitempty"`
	OperationMAC       []byte       `json:"operation_mac,omitempty"`
	StartedAt          time.Time    `json:"started_at"`
	UpdatedAt          time.Time    `json:"updated_at"`
	LastHTTPStatus     int          `json:"last_http_status,omitempty"`
	LastErrorCode      string       `json:"last_error_code,omitempty"`
}

func (rec k8sUpgradeReceipt) sameMakerWith(cur *state.Maker, fp string) bool {
	return (intent.Intent{
		Key:            rec.Key,
		KeyFingerprint: rec.KeyFingerprint,
	}).SameMaker(cur, fp)
}

func (rec k8sUpgradeReceipt) sameMaker(ctx context.Context, eng *engine.Engine) bool {
	if eng == nil {
		return false
	}
	cur, _ := effectiveMaker(ctx, eng)
	return rec.sameMakerWith(cur, makerFingerprint(eng))
}

func (rec k8sUpgradeReceipt) operationMAC(eng *engine.Engine) []byte {
	if eng == nil || eng.Config.Secret == "" || rec.OperationID == "" {
		return nil
	}
	var saID string
	if rec.Key != nil {
		saID = rec.Key.ServiceAccountID
	}
	var started string
	if !rec.StartedAt.IsZero() {
		started = rec.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	b, err := json.Marshal([]string{
		rec.ID,
		rec.Tool,
		projectscope.Canonical(rec.ProjectID),
		saID,
		rec.KeyFingerprint,
		projectscope.Canonical(rec.ResourceID),
		rec.TargetVersion,
		started,
		rec.OperationID,
		rec.OperationCreatedAt,
	})
	if err != nil {
		return nil
	}
	h := hmac.New(sha256.New, []byte(eng.Config.Secret))
	h.Write([]byte("evo/k8s-upgrade-operation/v2\x00"))
	h.Write(b)
	return h.Sum(nil)
}

func (rec k8sUpgradeReceipt) receiptMAC(eng *engine.Engine) []byte {
	if eng == nil || eng.Config.Secret == "" || rec.ID == "" || rec.KeyFingerprint == "" || rec.TargetVersion == "" {
		return nil
	}
	var saID string
	if rec.Key != nil {
		saID = rec.Key.ServiceAccountID
	}
	var started string
	if !rec.StartedAt.IsZero() {
		started = rec.StartedAt.UTC().Format(time.RFC3339Nano)
	}
	b, err := json.Marshal([]string{
		rec.ID,
		rec.Tool,
		projectscope.Canonical(rec.ProjectID),
		saID,
		rec.KeyFingerprint,
		projectscope.Canonical(rec.ResourceID),
		rec.FromVersion,
		rec.TargetVersion,
		started,
	})
	if err != nil {
		return nil
	}
	h := hmac.New(sha256.New, []byte(eng.Config.Secret))
	h.Write([]byte("evo/k8s-upgrade-receipt/v1\x00"))
	h.Write(b)
	return h.Sum(nil)
}

// hasVerifiedReceiptTarget reports whether rec's target version is
// cryptographically authenticated by a valid ReceiptMAC under the current key
// with a matching non-empty KeyFingerprint.
func (rec k8sUpgradeReceipt) hasVerifiedReceiptTarget(eng *engine.Engine) bool {
	if eng == nil || rec.KeyFingerprint == "" || len(rec.ReceiptMAC) != sha256.Size {
		return false
	}
	curFP := makerFingerprint(eng)
	if curFP == "" || curFP != rec.KeyFingerprint {
		return false
	}
	want := rec.receiptMAC(eng)
	return len(want) == sha256.Size && hmac.Equal(rec.ReceiptMAC, want)
}

// verifiedSameKeyOperationID returns rec.OperationID only when rec carries a
// non-empty KeyFingerprint matching eng and a valid OperationMAC under the
// current key. Unverified, tampered, incomplete, or post-rotation operation
// IDs return "".
func (rec k8sUpgradeReceipt) verifiedSameKeyOperationID(eng *engine.Engine) string {
	if eng == nil || rec.ID == "" || rec.OperationID == "" || rec.ResourceID == "" || rec.ProjectID == "" || len(rec.OperationMAC) != sha256.Size {
		return ""
	}
	curFP := makerFingerprint(eng)
	if rec.KeyFingerprint == "" || curFP == "" || curFP != rec.KeyFingerprint {
		return ""
	}
	want := rec.operationMAC(eng)
	if len(want) != sha256.Size || !hmac.Equal(rec.OperationMAC, want) {
		return ""
	}
	return rec.OperationID
}

func k8sUpgradeCauseCode(err error) string {
	if err == nil {
		return ""
	}
	var ce *clierrors.CLIError
	if errors.As(err, &ce) && ce.Code != "" {
		return ce.Code
	}
	if errors.Is(err, context.DeadlineExceeded) {
		return clierrors.CodeAPIUnreachable
	}
	if errors.Is(err, context.Canceled) {
		return clierrors.ReasonInterrupted
	}
	return clierrors.CodeAPIError
}

func k8sUpgradeReceiptDir(root string) string {
	return filepath.Join(intent.Dir(root), "k8s-upgrade")
}

func k8sUpgradeReceiptPath(root, tool, resourceID string) string {
	sum := sha256.Sum256([]byte(tool + "\x00" + projectscope.Canonical(resourceID)))
	return filepath.Join(k8sUpgradeReceiptDir(root), hex.EncodeToString(sum[:12])+".json")
}

func newK8sUpgradeReceiptID() string {
	var b [12]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func loadK8sUpgradeReceipt(root, tool, resourceID string) (*k8sUpgradeReceipt, bool, error) {
	dir := k8sUpgradeReceiptDir(root)
	if info, err := os.Lstat(dir); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	} else if !info.IsDir() {
		return nil, false, errors.New(i18n.T("k8s upgrade receipt directory is not a directory", "путь каталога квитанций обновления k8s не является каталогом"))
	}
	path := k8sUpgradeReceiptPath(root, tool, resourceID)
	raw, err := config.ReadFileNoFollow(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	var rec k8sUpgradeReceipt
	if err := json.Unmarshal(raw, &rec); err != nil {
		return nil, false, err
	}
	if rec.Tool != tool || projectscope.Canonical(rec.ResourceID) != projectscope.Canonical(resourceID) || rec.ID == "" {
		return nil, false, errors.New(i18n.T("k8s upgrade receipt does not match target", "квитанция обновления k8s не соответствует целевому ресурсу"))
	}
	return &rec, true, nil
}

// hasK8sUpgradeOperationReceipt reports whether any on-disk K8s upgrade
// receipt references operation id.
func (r *Registry) hasK8sUpgradeOperationReceipt(id string) bool {
	root, ok := r.stateDir()
	if !ok || id == "" {
		return false
	}
	dir := k8sUpgradeReceiptDir(root)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || !entry.Type().IsRegular() {
			continue
		}
		raw, rerr := config.ReadFileNoFollow(filepath.Join(dir, name))
		if rerr != nil {
			continue
		}
		var rec k8sUpgradeReceipt
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if _, ok := k8sUpgradeTargetOf(rec.Tool); ok && rec.OperationID == id {
			return true
		}
	}
	return false
}

// verifyK8sUpgradeReceiptResourceProject confirms on the live card that a
// receipt's target resource still belongs to wantProject (used when key
// rotation within the same service account replaced the signing secret).
func (r *Registry) verifyK8sUpgradeReceiptResourceProject(ctx context.Context, rec k8sUpgradeReceipt, wantProject string) bool {
	spec, ok := k8sUpgradeTargetOf(rec.Tool)
	if !ok || rec.ResourceID == "" || wantProject == "" {
		return false
	}
	cli, _, _, err := r.k8sClient(withCallProject(ctx, wantProject))
	if err != nil {
		return false
	}
	snap, err := readK8sUpgradeSnapshotFresh(ctx, cli, spec, rec.ResourceID)
	if err != nil {
		return false
	}
	return projectscope.Canonical(snap.projectID) == wantProject
}

type admittedK8sOperationKey struct{}

// admittedK8sOperation carries the verified resource and attempt provenance of
// an admitted k8s_operation call from kindOperation (project_bound.go) to
// handleK8sOperation so the handler can confirm operation identity, resource,
// and attempt timing before returning any operation fields.
type admittedK8sOperation struct {
	project            string
	resourceID         string
	tool               string
	attemptStartedAt   time.Time
	operationCreatedAt string
	rotatedKey         bool
}

func withAdmittedK8sOperation(ctx context.Context, op admittedK8sOperation) context.Context {
	return context.WithValue(ctx, admittedK8sOperationKey{}, op)
}

func admittedK8sOperationOf(ctx context.Context) (admittedK8sOperation, bool) {
	op, ok := ctx.Value(admittedK8sOperationKey{}).(admittedK8sOperation)
	return op, ok
}

type k8sOpProvenanceError struct {
	err        error
	spec       k8sUpgradeTarget
	hasSpec    bool
	resourceID string
}

func newK8sOpProvenanceError(opID string, expected admittedK8sOperation) *k8sOpProvenanceError {
	spec, hasSpec := k8sUpgradeTargetOf(expected.tool)
	hint := i18n.T("Read the resource itself (k8s_get or k8s_nodepool_get) to check its current status.",
		"Прочитайте сам ресурс (k8s_get или k8s_nodepool_get), чтобы проверить его состояние.")
	if hasSpec {
		if spec.isPool {
			hint = i18n.Tf("Read the verified node pool card with k8s_nodepool_get nodepool_id=%s.",
				"Прочитайте проверенную карточку группы узлов командой evo k8s nodepool-get %s.", quoteCloud(expected.resourceID))
		} else {
			hint = i18n.Tf("Read the verified cluster card with k8s_get cluster_id=%s.",
				"Прочитайте проверенную карточку кластера командой evo k8s get %s.", quoteCloud(expected.resourceID))
		}
	}
	return &k8sOpProvenanceError{
		err: clierrors.New(clierrors.CodeConfigInvalid,
			i18n.Tf("could not verify that operation %s belongs to the expected Kubernetes resource; read the verified resource card instead",
				"не удалось подтвердить, что операция %s относится к ожидаемому ресурсу Kubernetes; прочитайте проверенную карточку ресурса",
				quoteCloud(opID)),
			hint),
		spec:       spec,
		hasSpec:    hasSpec,
		resourceID: expected.resourceID,
	}
}

func k8sOpProvenanceRefusal(opID string, provErr *k8sOpProvenanceError) string {
	fields := map[string]any{
		"operation_id": opID,
	}
	if provErr.hasSpec {
		fields["read_tool"] = provErr.spec.readTool
		if provErr.resourceID != "" {
			fields[provErr.spec.idArg] = provErr.resourceID
			nextStep(fields, provErr.spec.readTool, map[string]any{provErr.spec.idArg: provErr.resourceID})
		}
	}
	return errAnswer(provErr.err, fields)
}

// verifyK8sUpgradeReceiptOpProof verifies that rec's recorded operation is
// bound to the caller's principal, project, resource, and (when using the same
// key) cryptographic OperationMAC. After key rotation within the same verified
// service account, it requires matching verified ServiceAccountID and live
// resource project ownership; it never falls back on a same-key MAC mismatch.
func (r *Registry) verifyK8sUpgradeReceiptOpProof(ctx context.Context, rec k8sUpgradeReceipt, eng *engine.Engine, verifiedCard *k8sUpgradeSnapshot) (rotated bool, ok bool) {
	if eng == nil || rec.ID == "" || rec.OperationID == "" || rec.ResourceID == "" || rec.ProjectID == "" || len(rec.OperationMAC) != sha256.Size {
		return false, false
	}
	wantProject := projectscope.Canonical(rec.ProjectID)
	curMaker, curSA := effectiveMaker(ctx, eng)
	curFP := makerFingerprint(eng)
	if !rec.sameMakerWith(curMaker, curFP) {
		return false, false
	}
	sameKey := rec.KeyFingerprint != "" && curFP != "" && curFP == rec.KeyFingerprint
	if sameKey {
		return false, hmac.Equal(rec.OperationMAC, rec.operationMAC(eng))
	}
	var recSA string
	if rec.Key != nil {
		recSA = rec.Key.ServiceAccountID
	}
	if !sameServiceAccountID(recSA, curSA) {
		return true, false
	}
	if verifiedCard != nil {
		if projectscope.Canonical(verifiedCard.id) != projectscope.Canonical(rec.ResourceID) ||
			projectscope.Canonical(verifiedCard.projectID) != wantProject {
			return true, false
		}
		return true, true
	}
	return true, r.verifyK8sUpgradeReceiptResourceProject(ctx, rec, wantProject)
}

// k8sUpgradeOpTerminalFailure reports whether an MK8s upgrade operation carries
// a consistent terminal failure. When done=false, an operation is still in
// progress regardless of any error payload (such as {"code":0} or contradictory
// fields) and must never clear the upgrade receipt.
func k8sUpgradeOpTerminalFailure(done bool, rawErr any) (msg, code any, failed bool) {
	if !done {
		return nil, nil, false
	}
	return opFailure(rawErr)
}

func sameK8sOpTimestamp(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	if a == "" || b == "" {
		return false
	}
	ta, erra := time.Parse(time.RFC3339Nano, a)
	tb, errb := time.Parse(time.RFC3339Nano, b)
	return erra == nil && errb == nil && ta.Equal(tb)
}

// verifyK8sUpgradeOpForAttempt is the unified provenance check shared by all
// four operation paths: primary POST, primary GET/wait, recovery after restart,
// and k8s_operation. It binds a cloud operation to the expected operation ID,
// resource ID, and attempt timing, and after key rotation requires matching
// operation creation timestamps regardless of whether the operation is still
// running or terminal.
func verifyK8sUpgradeOpForAttempt(op *mk8s.Operation, wantOpID, wantResourceID string, attemptStartedAt time.Time, wantOpCreatedAt string, rotatedKey bool) error {
	if op == nil {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("empty operation response", "пустой ответ операции"),
			i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
	}
	if err := k8sUpgradeOpMatches(op.ID, wantOpID, op.ResourceID, wantResourceID); err != nil {
		return err
	}
	opCreatedStr := strings.TrimSpace(op.CreatedAt)
	opUpdatedStr := strings.TrimSpace(op.UpdatedAt)
	wantCreatedStr := strings.TrimSpace(wantOpCreatedAt)

	var opCreated time.Time
	var hasOpCreated bool
	if opCreatedStr != "" {
		t, err := time.Parse(time.RFC3339Nano, opCreatedStr)
		if err != nil {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("operation has an invalid creation timestamp",
					"у операции некорректная метка времени создания"),
				i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
		}
		opCreated = t
		hasOpCreated = true
	}
	var opUpdated time.Time
	var hasOpUpdated bool
	if opUpdatedStr != "" {
		t, err := time.Parse(time.RFC3339Nano, opUpdatedStr)
		if err != nil {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("operation has an invalid update timestamp",
					"у операции некорректная метка времени обновления"),
				i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
		}
		opUpdated = t
		hasOpUpdated = true
	}
	if hasOpCreated && hasOpUpdated && opUpdated.Before(opCreated) {
		return clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("operation has contradictory timestamps",
				"у операции противоречивые метки времени"),
			i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
	}
	if wantCreatedStr != "" {
		if !hasOpCreated || !sameK8sOpTimestamp(opCreatedStr, wantCreatedStr) {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("operation creation time does not match the recorded upgrade attempt",
					"время создания операции не совпадает с записанной попыткой обновления"),
				i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
		}
	}
	if !attemptStartedAt.IsZero() {
		lowerBound := attemptStartedAt.Add(-k8sUpgradeOpClockSkew)
		if hasOpCreated && opCreated.Before(lowerBound) {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("operation predates the current upgrade attempt",
					"операция создана раньше текущей попытки обновления"),
				i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
		}
		if hasOpUpdated && opUpdated.Before(lowerBound) {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("operation ended before the current upgrade attempt",
					"операция завершилась раньше текущей попытки обновления"),
				i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
		}
	}
	if rotatedKey {
		if wantCreatedStr == "" || !hasOpCreated {
			return clierrors.New(clierrors.CodeConfigInvalid,
				i18n.T("operation cannot be proven to belong to this upgrade attempt after key rotation",
					"после ротации ключа нельзя подтвердить принадлежность операции текущей попытке обновления"),
				i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
		}
	}
	return nil
}

// resolveUnboundK8sUpgradeOp looks up upgrade operation provenance for
// k8s_operation calls on unbound registries (CLI / unbound MCP) so the same
// verifyK8sUpgradeOpForAttempt check applies identically with or without
// --allow-project.
func (r *Registry) resolveUnboundK8sUpgradeOp(ctx context.Context, id string) (expected admittedK8sOperation, hasExpected bool, refusal string) {
	if owner, known := r.ops.lookup("k8s", id); known && owner.resourceID != "" {
		if _, isUpg := k8sUpgradeTargetOf(owner.tool); isUpg {
			if owner.conflict {
				return admittedK8sOperation{}, false, k8sOpProvenanceRefusal(id, newK8sOpProvenanceError(id, admittedK8sOperation{}))
			}
			eng, err := r.pinnedEngineFor(ctx)
			if err != nil || eng == nil || !owner.matchesContext(ctx, eng, true) {
				return admittedK8sOperation{}, false, k8sOpProvenanceRefusal(id, newK8sOpProvenanceError(id, admittedK8sOperation{}))
			}
			rotated := owner.rotatedKey || (owner.fingerprint != "" && makerFingerprint(eng) != owner.fingerprint)
			return admittedK8sOperation{
				project:            owner.project,
				resourceID:         owner.resourceID,
				tool:               owner.tool,
				attemptStartedAt:   owner.attemptStartedAt,
				operationCreatedAt: owner.operationCreatedAt,
				rotatedKey:         rotated,
			}, true, ""
		}
	}
	if !r.hasK8sUpgradeOperationReceipt(id) {
		return admittedK8sOperation{}, false, ""
	}
	saved, ok := r.savedK8sUpgradeOperation(ctx, id)
	if !ok || saved.conflict || saved.resourceID == "" {
		return admittedK8sOperation{}, false, k8sOpProvenanceRefusal(id, newK8sOpProvenanceError(id, admittedK8sOperation{}))
	}
	return admittedK8sOperation{
		project:            saved.project,
		resourceID:         saved.resourceID,
		tool:               saved.tool,
		attemptStartedAt:   saved.attemptStartedAt,
		operationCreatedAt: saved.operationCreatedAt,
		rotatedKey:         saved.rotatedKey,
	}, true, ""
}

// savedK8sUpgradeOperation recovers the verified owner of an accepted K8s
// upgrade operation from a signed on-disk receipt after a server restart in
// --allow-project mode.
func (r *Registry) savedK8sUpgradeOperation(ctx context.Context, id string) (operationOwner, bool) {
	root, ok := r.stateDir()
	if !ok || id == "" {
		return operationOwner{}, false
	}
	dir := k8sUpgradeReceiptDir(root)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return operationOwner{}, false
	}
	var owner operationOwner
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".json") || !entry.Type().IsRegular() {
			continue
		}
		raw, rerr := config.ReadFileNoFollow(filepath.Join(dir, name))
		if rerr != nil {
			continue
		}
		var rec k8sUpgradeReceipt
		if json.Unmarshal(raw, &rec) != nil {
			continue
		}
		if _, ok := k8sUpgradeTargetOf(rec.Tool); !ok || rec.OperationID != id || rec.ProjectID == "" || rec.ResourceID == "" || len(rec.OperationMAC) != sha256.Size {
			continue
		}
		if filepath.Base(k8sUpgradeReceiptPath(root, rec.Tool, rec.ResourceID)) != name {
			continue
		}
		if !r.admitRecordProject(rec.ProjectID) {
			continue
		}
		var saID string
		if rec.Key != nil {
			saID = rec.Key.ServiceAccountID
		}
		candidate := operationOwner{
			project:            projectscope.Canonical(rec.ProjectID),
			fingerprint:        rec.KeyFingerprint,
			saID:               saID,
			resourceID:         projectscope.Canonical(rec.ResourceID),
			tool:               rec.Tool,
			attemptStartedAt:   rec.StartedAt,
			operationCreatedAt: rec.OperationCreatedAt,
		}
		projectCtx := withCallProject(ctx, candidate.project)
		eng, err := r.pinnedEngineFor(projectCtx)
		if err != nil || eng == nil || projectscope.Canonical(eng.Config.ProjectID) != candidate.project ||
			(candidate.fingerprint == "" && candidate.saID == "") {
			continue
		}
		rotated, proven := r.verifyK8sUpgradeReceiptOpProof(projectCtx, rec, eng, nil)
		if !proven {
			continue
		}
		candidate.rotatedKey = rotated
		if owner.project != "" && !owner.samePrincipal(candidate) {
			owner.conflict = true
			continue
		}
		owner = candidate
	}
	return owner, owner.project != ""
}

// verifiedRotatedTargetVersion returns the independently confirmed target
// version for rec after key rotation, or ("", false) when the old receipt's
// HMAC can no longer be checked and this process has no verified in-memory
// record of the original attempt's target version.
func (r *Registry) verifiedRotatedTargetVersion(ctx context.Context, rec k8sUpgradeReceipt, eng *engine.Engine) (string, bool) {
	if eng == nil || rec.ID == "" || rec.OperationID == "" {
		return "", false
	}
	owner, ok := r.ops.lookup("k8s", rec.OperationID)
	if !ok || owner.conflict || !owner.verifiedTarget || owner.targetVersion == "" {
		return "", false
	}
	if owner.receiptID != rec.ID ||
		owner.tool != rec.Tool ||
		owner.resourceID != projectscope.Canonical(rec.ResourceID) ||
		owner.project != projectscope.Canonical(rec.ProjectID) {
		return "", false
	}
	_, curSA := effectiveMaker(ctx, eng)
	if !sameServiceAccountID(owner.saID, curSA) {
		return "", false
	}
	if !sameK8sVersion(rec.TargetVersion, owner.targetVersion) {
		return "", false
	}
	return owner.targetVersion, true
}

// verifiedK8sUpgradeReceiptOpID returns rec.OperationID only when rec's
// provenance is cryptographically verified (same key + valid OperationMAC) or
// independently confirmed by this process's verified in-memory attempt record
// after key rotation. Unverified or tampered operation IDs return "".
func (r *Registry) verifiedK8sUpgradeReceiptOpID(ctx context.Context, rec k8sUpgradeReceipt, eng *engine.Engine, verifiedCard *k8sUpgradeSnapshot) string {
	if rec.OperationID == "" {
		return ""
	}
	rotated, proven := r.verifyK8sUpgradeReceiptOpProof(ctx, rec, eng, verifiedCard)
	if !proven {
		return ""
	}
	if !rotated {
		return rec.OperationID
	}
	if _, ok := r.verifiedRotatedTargetVersion(ctx, rec, eng); ok {
		return rec.OperationID
	}
	return ""
}

func (r *Registry) rememberK8sUpgradeOpOwner(ctx context.Context, rec *k8sUpgradeReceipt, eng *engine.Engine, snapProject, opID string, verifiedTarget bool) {
	if opID == "" {
		return
	}
	var project, fp, saID, resID, tool, opCreatedAt, receiptID, targetVersion string
	var startedAt time.Time
	if rec != nil {
		project = projectscope.Canonical(rec.ProjectID)
		fp = rec.KeyFingerprint
		resID = projectscope.Canonical(rec.ResourceID)
		tool = rec.Tool
		startedAt = rec.StartedAt
		opCreatedAt = rec.OperationCreatedAt
		if verifiedTarget {
			receiptID = rec.ID
			targetVersion = rec.TargetVersion
		}
		if rec.Key != nil {
			saID = rec.Key.ServiceAccountID
		}
	}
	if project == "" {
		project = projectscope.Canonical(snapProject)
	}
	if eng != nil {
		if project == "" {
			project = projectscope.Canonical(eng.Config.ProjectID)
		}
		if fp == "" {
			fp = makerFingerprint(eng)
		}
		if saID == "" {
			_, saID = effectiveMaker(ctx, eng)
		}
	}
	if project != "" && (fp != "" || saID != "") {
		r.ops.rememberOwner("k8s", opID, operationOwner{
			project:            project,
			fingerprint:        fp,
			saID:               saID,
			resourceID:         resID,
			tool:               tool,
			receiptID:          receiptID,
			targetVersion:      targetVersion,
			verifiedTarget:     verifiedTarget && receiptID != "" && targetVersion != "",
			attemptStartedAt:   startedAt,
			operationCreatedAt: opCreatedAt,
		})
	}
}

type k8sUpgradeReceiptPublishError struct {
	primary error
	cleanup error
}

func (e *k8sUpgradeReceiptPublishError) Error() string { return e.primary.Error() }
func (e *k8sUpgradeReceiptPublishError) Unwrap() error { return e.primary }

func k8sUpgradeReceiptErrorReason(err error) string {
	switch {
	case err == nil:
		return ""
	case errors.Is(err, context.DeadlineExceeded):
		return "deadline_exceeded"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, os.ErrPermission):
		return "permission_denied"
	case errors.Is(err, os.ErrNotExist):
		return "not_found"
	case errors.Is(err, os.ErrExist):
		return "already_exists"
	default:
		return "state_io_error"
	}
}

// k8sUpgradeDirSyncState records receipt directories whose full ancestor chain
// has been durably synced in this process. Any failed parent fsync leaves the
// directory out of synced (and retains any extra ancestors created above root)
// so every retry enforces the durability barrier until it succeeds.
var k8sUpgradeDirSyncState = struct {
	mu      sync.Mutex
	synced  map[string]bool
	pending map[string][]string
}{
	synced:  map[string]bool{},
	pending: map[string][]string{},
}

func ensureK8sUpgradeReceiptDir(root string) error {
	cleanRoot := filepath.Clean(root)
	dir := filepath.Clean(k8sUpgradeReceiptDir(root))
	var created []string
	cur := dir
	for {
		_, err := os.Lstat(cur)
		if err == nil {
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		created = append(created, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	if err := config.MkdirPrivate(dir); err != nil {
		return err
	}
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() {
		if err == nil {
			err = errors.New(i18n.T("k8s upgrade receipt path is not a directory", "путь каталога квитанций обновления k8s не является каталогом"))
		}
		return err
	}
	k8sUpgradeDirSyncState.mu.Lock()
	alreadySynced := k8sUpgradeDirSyncState.synced[dir]
	prevPending := slices.Clone(k8sUpgradeDirSyncState.pending[dir])
	if len(created) > 0 {
		delete(k8sUpgradeDirSyncState.synced, dir)
		alreadySynced = false
	}
	k8sUpgradeDirSyncState.mu.Unlock()

	if alreadySynced && len(prevPending) == 0 {
		return nil
	}
	seen := make(map[string]bool, 8)
	var toSync []string
	addSync := func(d string) {
		d = filepath.Clean(d)
		if d == "" || seen[d] {
			return
		}
		seen[d] = true
		toSync = append(toSync, d)
	}
	// Always include the full state-tree chain from the receipt dir up to root,
	// plus any newly created or previously failed ancestors above root.
	for p := dir; ; {
		addSync(p)
		if p == cleanRoot {
			break
		}
		parent := filepath.Dir(p)
		if parent == p {
			break
		}
		p = parent
	}
	if len(created) > 0 {
		for _, d := range created {
			addSync(d)
		}
		if cur != "" && cur != created[len(created)-1] {
			addSync(cur)
		}
	}
	for _, d := range prevPending {
		addSync(d)
	}
	for _, d := range toSync {
		if serr := k8sUpgradeSyncDir(d); serr != nil {
			k8sUpgradeDirSyncState.mu.Lock()
			delete(k8sUpgradeDirSyncState.synced, dir)
			k8sUpgradeDirSyncState.pending[dir] = toSync
			k8sUpgradeDirSyncState.mu.Unlock()
			return serr
		}
	}
	k8sUpgradeDirSyncState.mu.Lock()
	k8sUpgradeDirSyncState.synced[dir] = true
	delete(k8sUpgradeDirSyncState.pending, dir)
	k8sUpgradeDirSyncState.mu.Unlock()
	return nil
}

func createK8sUpgradeReceiptExclusive(root string, rec k8sUpgradeReceipt) error {
	if err := ensureK8sUpgradeReceiptDir(root); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	path := k8sUpgradeReceiptPath(root, rec.Tool, rec.ResourceID)
	f, err := config.OpenNoFollow(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, werr := f.Write(data)
	var serr error
	if werr == nil {
		serr = k8sUpgradeSyncFile(f)
	}
	cerr := f.Close()
	if werr != nil {
		if rmErr := removeK8sUpgradeReceipt(root, rec.Tool, rec.ResourceID); rmErr != nil {
			return &k8sUpgradeReceiptPublishError{primary: werr, cleanup: rmErr}
		}
		return werr
	}
	if serr != nil {
		if rmErr := removeK8sUpgradeReceipt(root, rec.Tool, rec.ResourceID); rmErr != nil {
			return &k8sUpgradeReceiptPublishError{primary: serr, cleanup: rmErr}
		}
		return serr
	}
	if cerr != nil {
		if rmErr := removeK8sUpgradeReceipt(root, rec.Tool, rec.ResourceID); rmErr != nil {
			return &k8sUpgradeReceiptPublishError{primary: cerr, cleanup: rmErr}
		}
		return cerr
	}
	if derr := k8sUpgradeSyncDir(k8sUpgradeReceiptDir(root)); derr != nil {
		if rmErr := removeK8sUpgradeReceipt(root, rec.Tool, rec.ResourceID); rmErr != nil {
			return &k8sUpgradeReceiptPublishError{primary: derr, cleanup: rmErr}
		}
		return derr
	}
	return nil
}

func saveK8sUpgradeReceipt(root string, rec k8sUpgradeReceipt) error {
	if err := ensureK8sUpgradeReceiptDir(root); err != nil {
		return err
	}
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(
		k8sUpgradeReceiptPath(root, rec.Tool, rec.ResourceID),
		data,
		0o600,
		config.WithDurableSync(),
		config.WithSyncHooks(k8sUpgradeSyncFile, k8sUpgradeSyncDir),
	)
}

func removeK8sUpgradeReceipt(root, tool, resourceID string) error {
	path := k8sUpgradeReceiptPath(root, tool, resourceID)
	err := config.YieldingToReaders(func() error {
		if k8sUpgradeRemoveHook != nil {
			return k8sUpgradeRemoveHook(path)
		}
		return os.Remove(path)
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return k8sUpgradeSyncDir(k8sUpgradeReceiptDir(root))
}

// removeK8sUpgradeReceiptIfMatch removes the receipt for (tool, resourceID)
// only if its on-disk generation ID still equals expectedID. When locked is
// false, it re-acquires the striped target lock first so a slow finisher from
// an older call can never delete the receipt of a subsequent upgrade.
func removeK8sUpgradeReceiptIfMatch(ctx context.Context, root, tool, resourceID, expectedID string, locked bool) error {
	if !locked {
		lock, err := lockK8sUpgradeTarget(ctx, root, tool, resourceID)
		if err != nil {
			return err
		}
		defer func() { _ = lock.Close() }()
	}
	cur, found, err := loadK8sUpgradeReceipt(root, tool, resourceID)
	if err != nil {
		return err
	}
	if !found || (expectedID != "" && cur.ID != expectedID) {
		return nil
	}
	return removeK8sUpgradeReceipt(root, tool, resourceID)
}

func isUpgradeTerminalErrorPhase(phase string) bool {
	upper := strings.ToUpper(strings.TrimSpace(phase))
	return strings.Contains(upper, "ROLLBACK") ||
		strings.Contains(upper, "CANCELLED") ||
		strings.Contains(upper, "CANCELED") ||
		strings.Contains(upper, "ERROR") ||
		strings.Contains(upper, "FAILED")
}

func isUpgradeFinishedPhase(phase string) bool {
	upper := strings.ToUpper(strings.TrimSpace(phase))
	if upper == "" {
		return true
	}
	for _, suf := range []string{"UNSPECIFIED", "COMPLETED", "COMPLETE", "DONE", "SUCCEEDED", "SUCCESS", "FINISHED"} {
		if upper == suf || strings.HasSuffix(upper, "_"+suf) {
			return true
		}
	}
	return false
}

func isUpgradeActivePhase(phase string) bool {
	if strings.TrimSpace(phase) == "" {
		return false
	}
	return !isUpgradeTerminalErrorPhase(phase) && !isUpgradeFinishedPhase(phase)
}

func k8sSnapHasActiveUpgrade(snap k8sUpgradeSnapshot) bool {
	return snap.status == k8sStatusUpgrading || isUpgradeActivePhase(snap.phase)
}

func k8sSnapContradictory(snap k8sUpgradeSnapshot) bool {
	if isUpgradeTerminalErrorPhase(snap.phase) || k8sSnapHasActiveUpgrade(snap) {
		return false
	}
	return snap.desiredVersion != "" && !sameK8sVersion(snap.desiredVersion, snap.currentVersion)
}

func k8sSnapCompletedVersion(snap k8sUpgradeSnapshot, targetVersion string) bool {
	return snap.status == poolRunning &&
		!isUpgradeActivePhase(snap.phase) &&
		!isUpgradeTerminalErrorPhase(snap.phase) &&
		sameK8sVersion(snap.currentVersion, targetVersion) &&
		(snap.desiredVersion == "" || sameK8sVersion(snap.desiredVersion, targetVersion))
}

func k8sUpgradeOpMatches(gotOpID, wantOpID, gotResID, wantResID string) error {
	if gotOpID == "" || gotOpID != wantOpID {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.T("operation response does not match the requested upgrade operation",
				"ответ операции не совпадает с запрошенной операцией обновления"),
			i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
	}
	if gotResID == "" || projectscope.Canonical(gotResID) != projectscope.Canonical(wantResID) {
		return clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("upgrade operation does not belong to the requested resource %s",
				"операция обновления не относится к запрошенному ресурсу %s",
				wantResID),
			i18n.T("Read the verified resource card directly.", "Прочитайте проверенную карточку ресурса напрямую."))
	}
	return nil
}

func isValidK8sVersion(v string) bool {
	return k8sVersionRe.MatchString(v)
}

// sameK8sVersion checks exact installed build identity (ignoring only an
// optional leading "v"). Unlike SemVer precedence (mk8s.CompareVersions), two
// versions with distinct build metadata such as v1.32.1+build.1 and
// v1.32.1+build.2 are distinct builds and are NOT considered equal.
func sameK8sVersion(a, b string) bool {
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	if !isValidK8sVersion(a) || !isValidK8sVersion(b) {
		return false
	}
	return strings.TrimPrefix(a, "v") == strings.TrimPrefix(b, "v")
}

func parseUpgradeAvailable(vu map[string]any) (val *bool, invalid bool) {
	raw, exists := vu["upgradeAvailable"]
	if !exists {
		return nil, false
	}
	b, ok := raw.(bool)
	if !ok {
		return nil, true
	}
	return &b, false
}

func parseK8sClusterSnapshot(id string, m map[string]any) k8sUpgradeSnapshot {
	snap := k8sUpgradeSnapshot{
		id:        id,
		name:      stringArg(m, "name"),
		status:    stringArg(m, "status"),
		projectID: stringArg(m, "projectId"),
	}
	if cp, ok := m["controlPlane"].(map[string]any); ok {
		snap.currentVersion = stringArg(cp, "version")
		if ui, ok := cp["upgradeInfo"].(map[string]any); ok {
			snap.desiredVersion = stringArg(ui, "desiredVersion")
			snap.phase = stringArg(ui, "phase")
		}
	}
	if vu, ok := m["versionUpgrade"].(map[string]any); ok {
		snap.upgradeAvailable, snap.upgradeAvailableInvalid = parseUpgradeAvailable(vu)
		snap.availableVersions = stringList(vu["availableVersions"])
	}
	return snap
}

func parseK8sNodePoolSnapshot(id string, np map[string]any) k8sUpgradeSnapshot {
	snap := k8sUpgradeSnapshot{
		id:             id,
		name:           stringArg(np, "name"),
		status:         stringArg(np, "status"),
		clusterID:      stringArg(np, "clusterId"),
		currentVersion: stringArg(np, "version"),
	}
	if ui, ok := np["upgradeInfo"].(map[string]any); ok {
		snap.desiredVersion = stringArg(ui, "desiredVersion")
		snap.phase = stringArg(ui, "phase")
	}
	if vu, ok := np["versionUpgrade"].(map[string]any); ok {
		snap.upgradeAvailable, snap.upgradeAvailableInvalid = parseUpgradeAvailable(vu)
		snap.availableVersions = stringList(vu["availableVersions"])
	}
	return snap
}

func readK8sUpgradeSnapshotFresh(ctx context.Context, cli *mk8s.Client, spec k8sUpgradeTarget, id string) (k8sUpgradeSnapshot, error) {
	if !spec.isPool {
		m, err := cli.GetCluster(ctx, id)
		if err != nil {
			return k8sUpgradeSnapshot{}, err
		}
		gotID := stringArg(m, "id")
		if gotID == "" || projectscope.Canonical(gotID) != projectscope.Canonical(id) {
			return k8sUpgradeSnapshot{}, clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("cluster response id %s does not match requested cluster %s; nothing was sent",
					"идентификатор кластера в ответе %s не совпадает с запрошенным кластером %s; ничего не отправлено",
					quoteCloud(firstNonEmptyStr(gotID, "empty")), id),
				k8sUpgradeReadHint(spec))
		}
		return parseK8sClusterSnapshot(id, m), nil
	}
	np, err := cli.GetNodePool(ctx, id)
	if err != nil {
		return k8sUpgradeSnapshot{}, err
	}
	gotID := stringArg(np, "id")
	if gotID == "" || projectscope.Canonical(gotID) != projectscope.Canonical(id) {
		return k8sUpgradeSnapshot{}, clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("node pool response id %s does not match requested node pool %s; nothing was sent",
				"идентификатор группы узлов в ответе %s не совпадает с запрошенной группой узлов %s; ничего не отправлено",
				quoteCloud(firstNonEmptyStr(gotID, "empty")), id),
			k8sUpgradeReadHint(spec))
	}
	snap := parseK8sNodePoolSnapshot(id, np)
	if snap.clusterID == "" {
		return k8sUpgradeSnapshot{}, clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("node pool %s card is incomplete (missing parent clusterId); nothing was sent",
				"карточка группы узлов %s неполная (отсутствует clusterId родительского кластера); ничего не отправлено",
				id),
			k8sUpgradeReadHint(spec))
	}
	c, err := cli.GetCluster(ctx, snap.clusterID)
	if err != nil {
		return k8sUpgradeSnapshot{}, err
	}
	gotClusterID := stringArg(c, "id")
	if gotClusterID == "" || projectscope.Canonical(gotClusterID) != projectscope.Canonical(snap.clusterID) {
		return k8sUpgradeSnapshot{}, clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("parent cluster response id %s does not match requested cluster %s; nothing was sent",
				"идентификатор родительского кластера в ответе %s не совпадает с запрошенным кластером %s; ничего не отправлено",
				quoteCloud(firstNonEmptyStr(gotClusterID, "empty")), quoteCloud(snap.clusterID)),
			k8sUpgradeReadHint(spec))
	}
	snap.clusterName = stringArg(c, "name")
	snap.clusterStatus = stringArg(c, "status")
	snap.projectID = stringArg(c, "projectId")
	if cp, ok := c["controlPlane"].(map[string]any); ok {
		snap.clusterVersion = stringArg(cp, "version")
		if ui, ok := cp["upgradeInfo"].(map[string]any); ok {
			snap.clusterDesiredVersion = stringArg(ui, "desiredVersion")
			snap.clusterPhase = stringArg(ui, "phase")
		}
	}
	return snap, nil
}

func readK8sUpgradeSnapshot(ctx context.Context, cli *mk8s.Client, spec k8sUpgradeTarget, id string) (k8sUpgradeSnapshot, error) {
	return onceACall(ctx, "k8s-upgrade-snap\x00"+spec.tool+"\x00"+id, func() (k8sUpgradeSnapshot, error) {
		return readK8sUpgradeSnapshotFresh(ctx, cli, spec, id)
	})
}

func readK8sUpgradeOp(ctx context.Context, cli *mk8s.Client, opID string) (*mk8s.Operation, error) {
	return onceACall(ctx, "k8s-upgrade-op\x00"+opID, func() (*mk8s.Operation, error) {
		return cli.GetOperation(ctx, opID)
	})
}

func validateK8sUpgradeVersionValue(version string, spec k8sUpgradeTarget) (string, error) {
	if strings.EqualFold(version, "latest") {
		return "", clierrors.New(clierrors.CodeUsage,
			i18n.T("version 'latest' is not accepted: an irreversible Kubernetes upgrade requires an explicit target version",
				"метка версии 'latest' не принимается: для необратимого обновления Kubernetes нужна явная целевая версия"),
			k8sUpgradeReadHint(spec))
	}
	if !isValidK8sVersion(version) {
		return "", clierrors.New(clierrors.CodeUsage,
			i18n.T("invalid Kubernetes version format: expected an explicit semantic version such as v1.32.1; nothing was sent",
				"некорректный формат версии Kubernetes: ожидается явная семантическая версия вида v1.32.1; ничего не отправлено"),
			k8sUpgradeReadHint(spec))
	}
	return version, nil
}

func validateK8sUpgradeVersionArg(args map[string]any, spec k8sUpgradeTarget) (string, error) {
	version := strings.TrimSpace(stringArg(args, "version"))
	if version == "" {
		return "", usageErr("version is required", "нужен version")
	}
	return validateK8sUpgradeVersionValue(version, spec)
}

func validateK8sUpgradeArgs(args map[string]any, spec k8sUpgradeTarget) error {
	rawID, hasID := args[spec.idArg]
	if !hasID || rawID == nil {
		return usageErr(spec.idArg+" is required", "нужен "+spec.idArg)
	}
	if idStr, ok := rawID.(string); !ok || strings.TrimSpace(idStr) == "" {
		return usageErr(spec.idArg+" is required", "нужен "+spec.idArg)
	}
	rawVer, hasVer := args["version"]
	if !hasVer || rawVer == nil {
		return usageErr("version is required", "нужен version")
	}
	verStr, ok := rawVer.(string)
	if !ok {
		return usageErr("version must be a string", "version должен быть строкой")
	}
	version := strings.TrimSpace(verStr)
	if version == "" {
		return usageErr("version is required", "нужен version")
	}
	_, err := validateK8sUpgradeVersionValue(version, spec)
	return err
}

func validateK8sClusterUpgradeArgs(args map[string]any) error {
	return validateK8sUpgradeArgs(args, k8sClusterUpgradeTarget)
}

func validateK8sNodePoolUpgradeArgs(args map[string]any) error {
	return validateK8sUpgradeArgs(args, k8sNodePoolUpgradeTarget)
}

func validateK8sUpgradeTransition(spec k8sUpgradeTarget, snap k8sUpgradeSnapshot, version string) (string, bool, error) {
	if snap.currentVersion == "" || !isValidK8sVersion(snap.currentVersion) {
		return "", false, clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("%s %s card is incomplete (current version %s is missing or invalid); nothing was sent",
				"карточка %s %s неполная (текущая версия %s отсутствует или некорректна); ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id), quoteCloud(firstNonEmptyStr(snap.currentVersion, "empty"))),
			k8sUpgradeReadHint(spec))
	}
	if mk8s.CompareVersions(version, snap.currentVersion) < 0 {
		return "", false, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("cannot downgrade %s %s from %s to %s: Kubernetes versions can only be upgraded; nothing was sent",
				"нельзя понизить версию %s %s с %s до %s: версию Kubernetes можно только повышать; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id), quoteCloud(snap.currentVersion), quoteCloud(version)),
			k8sUpgradeReadHint(spec))
	}
	if spec.isPool {
		if snap.clusterID == "" || snap.clusterStatus == "" || snap.clusterVersion == "" || !isValidK8sVersion(snap.clusterVersion) {
			return "", false, clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("parent cluster card for node pool %s is incomplete (status %s, control plane version %s); nothing was sent",
					"карточка родительского кластера для группы узлов %s неполная (состояние %s, версия плоскости управления %s); ничего не отправлено",
					quoteCloud(snap.id), quoteCloud(firstNonEmptyStr(snap.clusterStatus, "empty")), quoteCloud(firstNonEmptyStr(snap.clusterVersion, "empty"))),
				k8sUpgradeReadHint(spec))
		}
		if snap.clusterStatus != poolRunning || isUpgradeActivePhase(snap.clusterPhase) || isUpgradeTerminalErrorPhase(snap.clusterPhase) ||
			(snap.clusterDesiredVersion != "" && !sameK8sVersion(snap.clusterDesiredVersion, snap.clusterVersion)) {
			return "", false, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("parent cluster %s is in status %s, not running: wait until the cluster control plane settles before upgrading node pool %s; nothing was sent",
					"родительский кластер %s в состоянии %s, а не работает: дождитесь OBJECT_STATUS_RUNNING плоскости управления перед обновлением группы узлов %s; ничего не отправлено",
					quoteCloud(snap.clusterID), quoteCloud(firstNonEmptyStr(snap.clusterPhase, snap.clusterStatus)), quoteCloud(snap.id)),
				k8sUpgradeReadHint(spec))
		}
		if mk8s.CompareVersions(version, snap.clusterVersion) > 0 {
			return "", false, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("cannot upgrade node pool %s to %s while parent cluster %s control plane is on %s: upgrade the cluster control plane first; nothing was sent",
					"нельзя обновить группу узлов %s до %s, пока плоскость управления кластера %s на версии %s: сначала обновите плоскость управления кластера; ничего не отправлено",
					quoteCloud(snap.id), quoteCloud(version), quoteCloud(snap.clusterID), quoteCloud(snap.clusterVersion)),
				i18n.T("Upgrade the cluster first with k8s_upgrade, then upgrade its node pools.",
					"Сначала обновите плоскость управления кластера (k8s_upgrade), затем обновите группы узлов."))
		}
	}
	if snap.upgradeAvailableInvalid {
		return "", false, clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("%s %s card has invalid versionUpgrade.upgradeAvailable (expected boolean); nothing was sent",
				"карточка %s %s содержит некорректное поле versionUpgrade.upgradeAvailable (ожидается логическое значение); ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id)),
			k8sUpgradeReadHint(spec))
	}
	if snap.upgradeAvailable != nil && !*snap.upgradeAvailable {
		fields := map[string]any{
			spec.idArg:           snap.id,
			"available_versions": snap.availableVersions,
		}
		if snap.currentVersion != "" {
			fields["from_version"] = snap.currentVersion
		}
		return errAnswer(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s reports versionUpgrade.upgradeAvailable=false: upgrade is not available; nothing was sent",
				"%s %s сообщает versionUpgrade.upgradeAvailable=false: обновление сейчас недоступно; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id)),
			k8sUpgradeReadHint(spec)), fields), true, nil
	}
	if !slices.Contains(snap.availableVersions, version) {
		txt, isErr := k8sUpgradeRefuseVersionNotAvailable(spec, snap, version)
		return txt, isErr, nil
	}
	return "", false, nil
}

func k8sUpgradeSubject(ctx context.Context, eng *engine.Engine) (string, string) {
	if eng == nil {
		return "", ""
	}
	_, saID := effectiveMaker(ctx, eng)
	return makerFingerprint(eng), saID
}

func (r *Registry) checkK8sUpgradeProjectOwner(ctx context.Context, spec k8sUpgradeTarget, id string, snap k8sUpgradeSnapshot) error {
	if !r.projectBound {
		return nil
	}
	kind := kindK8s
	if spec.isPool {
		kind = kindK8sNodePool
	}
	freshOwner := projectscope.Canonical(snap.projectID)
	if err := (&ownerCall{r: r, pin: callAuthPinOf(ctx)}).admit(kind, id, freshOwner); err != nil {
		return err
	}
	admitted := callProject(ctx)
	if admitted == "" || freshOwner != admitted {
		return notInProject(kind, id)
	}
	return nil
}

// k8sUpgradeFreshCardMatchesOwner verifies that a freshly read card (after
// POST or during recovery) still belongs to the original project recorded for
// this upgrade and, under --allow-project, to the admitted call project. An
// empty or foreign projectId fails closed so the receipt stays intact and no
// fields of the foreign card are leaked.
func (r *Registry) k8sUpgradeFreshCardMatchesOwner(ctx context.Context, spec k8sUpgradeTarget, id, originalProject string, card k8sUpgradeSnapshot) bool {
	if r.projectBound {
		if err := r.checkK8sUpgradeProjectOwner(ctx, spec, id, card); err != nil {
			return false
		}
	}
	want := projectscope.Canonical(originalProject)
	if want == "" {
		return true
	}
	got := projectscope.Canonical(card.projectID)
	return got != "" && got == want
}

func k8sUpgradeOwnerDriftError(spec k8sUpgradeTarget, id string) error {
	return clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("could not verify project ownership of %s %s after the upgrade request; check the resource directly",
			"не удалось подтвердить принадлежность %s %s исходному проекту после запроса на обновление; проверьте ресурс напрямую",
			i18n.T(spec.whatEN, spec.whatRU), id),
		k8sUpgradeReadHint(spec))
}

func k8sUpgradePreviewBinding(ctx context.Context, spec k8sUpgradeTarget, eng *engine.Engine, snap k8sUpgradeSnapshot, version string) (session, key string) {
	session = consentSession(ctx)
	var engProject string
	if eng != nil {
		engProject = eng.Config.ProjectID
	}
	// Prefer the fresh resource owner over callProject so any drift between
	// the admitted project and the fresh card invalidates prior consent.
	freshProject := projectscope.Canonical(firstNonEmptyStr(snap.projectID, callProject(ctx), engProject))
	admittedProject := callProject(ctx)
	fp, saID := k8sUpgradeSubject(ctx, eng)
	payload, _ := json.Marshal([]string{
		session,
		freshProject,
		admittedProject,
		fp,
		saID,
		spec.tool,
		projectscope.Canonical(snap.id),
		snap.currentVersion,
		version,
		projectscope.Canonical(snap.clusterID),
		snap.clusterVersion,
	})
	sum := sha256.Sum256(payload)
	return session, hex.EncodeToString(sum[:])
}

func k8sUpgradeReadHint(spec k8sUpgradeTarget) string {
	if spec.isPool {
		return i18n.T("Read available versions with k8s_nodepool_get (upgrade_versions).",
			"Доступные версии показывает evo k8s nodepool-get <ID группы> (upgrade_versions).")
	}
	return i18n.T("Read available versions with k8s_get (versionUpgrade.availableVersions).",
		"Доступные версии показывает evo k8s get <ID кластера> (versionUpgrade.availableVersions).")
}

func k8sUpgradeOpNext(opID string) string {
	return i18n.Tf(
		"k8s_operation operation_id=%s shows when the upgrade ends",
		"ход операции обновления показывает evo k8s operation %s",
		quoteCloud(opID),
	)
}

func k8sUpgradeProgressNext(spec k8sUpgradeTarget, id, status string) string {
	if spec.isPool {
		return i18n.Tf(
			"k8s_nodepool_get nodepool_id=%s shows the upgrade progress (%s).",
			"ход обновления показывает evo k8s nodepool-get %s (%s).",
			id, quoteCloud(status),
		)
	}
	return i18n.Tf(
		"k8s_get cluster_id=%s shows the upgrade progress (%s).",
		"ход обновления показывает evo k8s get %s (%s).",
		id, quoteCloud(status),
	)
}

func k8sUpgradeDoneConfirmNext(spec k8sUpgradeTarget, opID, id string) string {
	if spec.isPool {
		return i18n.Tf(
			"Upgrade operation %s reported done; confirm version with k8s_nodepool_get nodepool_id=%s.",
			"Операция обновления %s сообщила о завершении; проверьте версию командой evo k8s nodepool-get %s.",
			quoteCloud(opID), id,
		)
	}
	return i18n.Tf(
		"Upgrade operation %s reported done; confirm version with k8s_get cluster_id=%s.",
		"Операция обновления %s сообщила о завершении; проверьте версию командой evo k8s get %s.",
		quoteCloud(opID), id,
	)
}

func k8sUpgradeAnswer(spec k8sUpgradeTarget, snap k8sUpgradeSnapshot, status, version string) map[string]any {
	ans := map[string]any{
		"status":   status,
		spec.idArg: snap.id,
		"version":  version,
	}
	if snap.name != "" {
		ans["name"] = snap.name
	}
	if snap.status != "" {
		ans["state"] = snap.status
	}
	if snap.currentVersion != "" && !sameK8sVersion(snap.currentVersion, version) {
		ans["from_version"] = snap.currentVersion
	}
	if snap.phase != "" {
		ans["phase"] = snap.phase
	}
	if spec.isPool && snap.clusterID != "" {
		ans["cluster_id"] = snap.clusterID
		if snap.clusterName != "" {
			ans["cluster_name"] = snap.clusterName
		}
	}
	return ans
}

func k8sUpgradeRefuseVersionNotAvailable(spec k8sUpgradeTarget, snap k8sUpgradeSnapshot, version string) (string, bool) {
	fields := map[string]any{
		spec.idArg:           snap.id,
		"available_versions": snap.availableVersions,
	}
	if snap.currentVersion != "" {
		fields["from_version"] = snap.currentVersion
	}
	if len(snap.availableVersions) == 0 {
		return errAnswer(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s (version %s) has no available upgrade versions; nothing was sent",
				"%s %s (версия %s): доступных версий для обновления нет; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id), quoteCloud(firstNonEmptyStr(snap.currentVersion, "unknown"))),
			k8sUpgradeReadHint(spec)), fields), true
	}
	quoted := make([]string, len(snap.availableVersions))
	for i, v := range snap.availableVersions {
		quoted[i] = quoteCloud(v)
	}
	return errAnswer(clierrors.New(clierrors.CodeUsage,
		i18n.Tf("%s %s cannot be upgraded to %s: available versions are %s; nothing was sent",
			"%s %s нельзя обновить до %s: доступные версии — %s; ничего не отправлено",
			i18n.T(spec.whatEN, spec.whatRUAcc), quoteCloud(snap.id), quoteCloud(version), strings.Join(quoted, ", ")),
		k8sUpgradeReadHint(spec)), fields), true
}

func k8sUpgradeRefusePhase(spec k8sUpgradeTarget, snap k8sUpgradeSnapshot, opID string) (string, bool) {
	fields := map[string]any{
		spec.idArg:  snap.id,
		"state":     snap.status,
		"phase":     snap.phase,
		"read_tool": spec.readTool,
	}
	if snap.currentVersion != "" {
		fields["version"] = snap.currentVersion
	}
	if opID != "" {
		fields["operation_id"] = opID
	}
	if spec.isPool && snap.clusterID != "" {
		fields["cluster_id"] = snap.clusterID
	}
	if snap.id != "" {
		nextStep(fields, spec.readTool, map[string]any{spec.idArg: snap.id})
	}
	return errAnswer(clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("the upgrade of %s %s did not succeed (status %s, phase %s)",
			"обновление %s %s не завершилось успехом (состояние %s, фаза %s)",
			i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id), quoteCloud(snap.status), quoteCloud(snap.phase)),
		k8sUpgradeReadHint(spec)), fields), true
}

func k8sUpgradeRefuseOperationFailed(spec k8sUpgradeTarget, id, opID, state string, msg any, code any, rmErr error) (string, bool) {
	displayMsg := msg
	if displayMsg == nil {
		if code != nil {
			displayMsg = code
		} else {
			displayMsg = "unknown error"
		}
	}
	details := map[string]any{"cause": "operation", "platform_message": displayMsg}
	if code != nil {
		details["platform_code"] = code
	}
	fields := map[string]any{
		spec.idArg:     id,
		"operation_id": opID,
		"details":      details,
	}
	if state != "" {
		fields["state"] = state
	}
	if rmErr != nil {
		fields["receipt_remove_error"] = k8sUpgradeReceiptErrorReason(rmErr)
	}
	return errAnswer(clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("the upgrade of %s %s failed: operation %s ended with error %s",
			"обновление %s %s не удалось: операция %s завершилась ошибкой %s",
			i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(opID), quoteCloud(fmt.Sprint(displayMsg))),
		k8sUpgradeReadHint(spec)), fields), true
}

func k8sUpgradeReceiptWriteError(err error) error {
	return clierrors.Wrap(clierrors.CodeConfigInvalid,
		i18n.T("Could not record this Kubernetes upgrade. Nothing was sent to the cloud.",
			"Не удалось записать квитанцию обновления Kubernetes. В облако ничего не отправлено."),
		i18n.T("Check write access to the state directory and retry.",
			"Проверьте права записи в каталог состояния и повторите вызов."), err)
}

func k8sUpgradeObservedAcceptanceWriteError(spec k8sUpgradeTarget, id string, err error) error {
	return clierrors.Wrap(clierrors.CodeConfigInvalid,
		i18n.Tf("The cloud already accepted the earlier upgrade of %s %s (no new request was sent), but updating the local upgrade receipt failed: monitor the resource with %s.",
			"Облако уже приняло прежнее обновление %s %s (новый запрос не отправлялся), но обновить локальную квитанцию не удалось: отслеживайте ресурс через %s.",
			i18n.T(spec.whatEN, spec.whatRU), id, spec.readTool),
		i18n.Tf("Check write access to the state directory and monitor the resource with %s.",
			"Проверьте права записи в каталог состояния и отслеживайте ресурс через %s.", spec.readTool), err)
}

func k8sUpgradeReceiptRemoveFailureAnswer(spec k8sUpgradeTarget, snap k8sUpgradeSnapshot, version, opID string, rmErr error) (string, bool) {
	fields := k8sUpgradeAnswer(spec, snap, "upgraded", version)
	fields["outcome"] = "upgraded"
	if opID != "" {
		fields["operation_id"] = opID
	}
	fields["receipt_remove_error"] = k8sUpgradeReceiptErrorReason(rmErr)
	return errAnswer(clierrors.Wrap(clierrors.CodeConfigInvalid,
		i18n.Tf("%s %s reached version %s, but removing the local upgrade receipt failed: check state directory permissions before the next upgrade",
			"%s %s достиг версии %s, но удалить локальную квитанцию обновления не удалось: проверьте права на каталог состояния перед следующим обновлением",
			i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id), quoteCloud(version)),
		i18n.T("Check write permissions on the state directory and verify the resource with "+spec.readTool+".",
			"Проверьте права записи в каталог состояния и проверьте ресурс."),
		rmErr), fields), true
}

func k8sUpgradeUnattributedStop(spec k8sUpgradeTarget, id string) string {
	out := map[string]any{
		"status":      "confirmation_required",
		"reason":      clierrors.CodeConfirmationRequired,
		"interrupted": true,
		"read_tool":   spec.readTool,
		"message": i18n.T(
			"The previous operation cannot be attributed to this key. Check the verified resource card or ask the server operator to check its outcome before requesting another change.",
			"Не удалось связать предыдущую операцию с этим ключом. Проверьте проверенную карточку ресурса или попросите оператора проверить её исход перед новым изменением.",
		),
	}
	if id != "" {
		out[spec.idArg] = id
		nextStep(out, spec.readTool, map[string]any{spec.idArg: id})
	}
	return toJSON(out)
}

func k8sUpgradeProvenanceBlocked(t Tool, spec k8sUpgradeTarget, id string, rec *k8sUpgradeReceipt, snap *k8sUpgradeSnapshot, preserveOpID bool) string {
	interrupted := map[string]any{
		"read_tool":      spec.readTool,
		"started_at":     rec.StartedAt.UTC().Format(time.RFC3339),
		"target_version": rec.TargetVersion,
		"state":          rec.State,
		"blocked":        true,
	}
	if preserveOpID && rec.OperationID != "" {
		interrupted["operation_id"] = rec.OperationID
	}
	out := map[string]any{
		"status":       "confirmation_required",
		"reason":       clierrors.CodeConfirmationRequired,
		spec.idArg:     id,
		"read_tool":    spec.readTool,
		"cause_reason": clierrors.CodeConfigInvalid,
		"interrupted":  interrupted,
		"message": i18n.Tf(
			"Could not verify that the recorded operation belongs to this %s attempt for %s: the local receipt was preserved and nothing was sent. Read the verified resource card with %s.",
			"Не удалось подтвердить принадлежность записанной операции текущей попытке %s для %s: локальная квитанция сохранена, ничего не отправлено. Прочитайте проверенную карточку ресурса через %s.",
			spec.tool, id, spec.readTool,
		),
	}
	if snap != nil {
		if snap.status != "" {
			out["state"] = snap.status
		}
		if snap.currentVersion != "" {
			out["from_version"] = snap.currentVersion
		}
		if snap.name != "" {
			out["name"] = snap.name
		}
		if spec.isPool && snap.clusterID != "" {
			out["cluster_id"] = snap.clusterID
		}
	}
	nextStep(out, spec.readTool, map[string]any{spec.idArg: id})
	return withUntrusted(t.Decl.Untrusted, toJSON(out))
}

func k8sUpgradeBlockedUnknown(t Tool, spec k8sUpgradeTarget, id string, rec *k8sUpgradeReceipt, verifiedOpID string, snap *k8sUpgradeSnapshot, readErr error) string {
	interrupted := map[string]any{
		"read_tool":      spec.readTool,
		"started_at":     rec.StartedAt.UTC().Format(time.RFC3339),
		"target_version": rec.TargetVersion,
		"state":          rec.State,
		"blocked":        true,
	}
	if verifiedOpID != "" {
		interrupted["operation_id"] = verifiedOpID
	}
	out := map[string]any{
		"status":      "confirmation_required",
		"reason":      clierrors.CodeConfirmationRequired,
		spec.idArg:    id,
		"read_tool":   spec.readTool,
		"interrupted": interrupted,
	}
	if id != "" {
		nextStep(out, spec.readTool, map[string]any{spec.idArg: id})
	}
	if verifiedOpID != "" {
		out["operation_id"] = verifiedOpID
	}
	if snap != nil {
		if snap.status != "" {
			out["state"] = snap.status
		}
		if snap.currentVersion != "" {
			out["from_version"] = snap.currentVersion
		}
		if snap.name != "" {
			out["name"] = snap.name
		}
		if spec.isPool && snap.clusterID != "" {
			out["cluster_id"] = snap.clusterID
		}
	}
	if readErr != nil {
		out["cause_reason"] = clierrors.CodeAPIError
		out["message"] = i18n.Tf(
			"An earlier %s of %s to %s (started %s) has an unknown outcome, and reading the current status could not complete: nothing was sent. Check %s before retrying. The duplicate-send guard applies within the current state directory (.evo/intents).",
			"Исход предыдущего %s для %s до %s (начато %s) неизвестен, а чтение текущего состояния не удалось: ничего не отправлено. Проверьте %s перед повтором. Барьер повторной отправки действует в текущем каталоге состояния (.evo/intents).",
			spec.tool, id, quoteCloud(rec.TargetVersion), rec.StartedAt.Local().Format("02.01.2006 15:04"), spec.readTool,
		)
	} else {
		out["message"] = i18n.Tf(
			"An earlier %s of %s to %s (started %s) has an unknown outcome: the cloud may have accepted the request and may not show the upgrade yet. Nothing was sent. Check %s; evo will not send a second irreversible upgrade from the current state directory (.evo/intents) until the platform reports an authoritative outcome (active upgrade, target version reached, or terminal failure).",
			"Исход предыдущего %s для %s до %s (начато %s) неизвестен: облако могло принять запрос и ещё не отразить обновление. Ничего не отправлено. Проверьте %s; evo не отправит повторное необратимое обновление в текущем каталоге состояния (.evo/intents), пока платформа не сообщит авторитетный результат (активное обновление, достижение целевой версии или терминальную ошибку).",
			spec.tool, id, quoteCloud(rec.TargetVersion), rec.StartedAt.Local().Format("02.01.2006 15:04"), spec.readTool,
		)
	}
	return withUntrusted(t.Decl.Untrusted, toJSON(out))
}

func (r *Registry) requireK8sUpgradePreview(ctx context.Context, spec k8sUpgradeTarget, args map[string]any, eng *engine.Engine, snap k8sUpgradeSnapshot, requestedVersion string, preview Handler) string {
	_, binding := k8sUpgradePreviewBinding(ctx, spec, eng, snap, requestedVersion)
	if r.hasPreviewBinding(binding, stringArg(args, "preview_id")) {
		return ""
	}
	text, isErr := preview(ctx, withoutConsent(args))
	if isErr {
		if text != "" {
			return text
		}
		return errResult(clierrors.New(clierrors.CodeAPIError,
			i18n.T("building upgrade preview failed; nothing was sent",
				"не удалось сформировать превью обновления; ничего не отправлено"),
			k8sUpgradeReadHint(spec)))
	}
	return ""
}

// k8sUpgradeReview is the declarative RetryReview hook for k8s_upgrade and
// k8s_nodepool_upgrade. All Kubernetes upgrade receipt and preview-binding
// review logic lives here, serialized under the striped target lock.
func k8sUpgradeReview(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string {
	spec, ok := k8sUpgradeTargetOf(t.Name)
	if !ok {
		return ""
	}
	targetID := stringArg(args, spec.idArg)
	if targetID == "" {
		if token != "" {
			return safeRetryStop(false)
		}
		return ""
	}
	requestedVersion, verErr := validateK8sUpgradeVersionArg(args, spec)
	if verErr != nil {
		return errResult(verErr)
	}
	root, rooted := r.stateDir()
	if !rooted {
		return ""
	}
	rec, found, err := loadK8sUpgradeReceipt(root, t.Name, targetID)
	if err != nil {
		return safeRetryStop(false)
	}
	if !found {
		if token != "" {
			return safeRetryStop(false)
		}
		if !confirmed {
			return ""
		}
		cli, eng, _, _, cliErr := r.k8sClientAndEngine(ctx)
		if cliErr != nil {
			if errors.Is(cliErr, errProfileSubjectMismatch) {
				return errResult(cliErr)
			}
			return ""
		}
		if eng == nil {
			return ""
		}
		snap, snapErr := readK8sUpgradeSnapshot(ctx, cli, spec, targetID)
		if snapErr != nil {
			return ""
		}
		if ownerErr := r.checkK8sUpgradeProjectOwner(ctx, spec, targetID, snap); ownerErr != nil {
			return errResult(ownerErr)
		}
		return r.requireK8sUpgradePreview(ctx, spec, args, eng, snap, requestedVersion, preview)
	}
	eng, err := r.pinnedEngineFor(ctx)
	if err != nil || eng == nil {
		return k8sUpgradeUnattributedStop(spec, targetID)
	}
	if _, subErr := resolveIAMSubjectChecked(ctx, eng); errors.Is(subErr, errProfileSubjectMismatch) {
		return errResult(subErr)
	}
	if !rec.sameMaker(ctx, eng) {
		return k8sUpgradeUnattributedStop(spec, targetID)
	}
	if rec.ProjectID != "" && callProject(ctx) != "" && projectscope.Canonical(rec.ProjectID) != callProject(ctx) {
		return k8sUpgradeUnattributedStop(spec, targetID)
	}
	cli, _, _, _, err := r.k8sClientAndEngine(ctx)
	if err != nil {
		return errResult(err)
	}
	snap, err := readK8sUpgradeSnapshot(ctx, cli, spec, targetID)
	if err != nil {
		// Never delete the receipt on 404 or any read error, never pass an
		// unverified partial snapshot (e.g. a node pool whose parent cluster
		// could not be read or matched), and never echo an unverified
		// OperationID into the response.
		return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, rec.verifiedSameKeyOperationID(eng), nil, err)
	}
	if ownerErr := r.checkK8sUpgradeProjectOwner(ctx, spec, targetID, snap); ownerErr != nil {
		return errResult(ownerErr)
	}
	if !r.k8sUpgradeFreshCardMatchesOwner(ctx, spec, targetID, rec.ProjectID, snap) {
		return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, rec.verifiedSameKeyOperationID(eng), nil, k8sUpgradeOwnerDriftError(spec, targetID))
	}
	// Terminal failure phase always takes precedence over version checks, and
	// preserves the receipt while only echoing an operation_id whose provenance
	// is verified so contradictory reads never turn a rollback/cancellation
	// into a false upgraded, blind retry, or leaked foreign operation ID.
	if isUpgradeTerminalErrorPhase(snap.phase) {
		opID := r.verifiedK8sUpgradeReceiptOpID(ctx, *rec, eng, &snap)
		txt, _ := k8sUpgradeRefusePhase(spec, snap, opID)
		return withUntrusted(t.Decl.Untrusted, txt)
	}
	// Known operation id from an accepted request: always verify receipt
	// provenance (MAC / rotated same-SA proof), operation ID, target resource,
	// and attempt timing before treating the upgrade as completed or failed.
	if rec.OperationID != "" {
		rotated, proven := r.verifyK8sUpgradeReceiptOpProof(ctx, *rec, eng, &snap)
		if !proven {
			return k8sUpgradeProvenanceBlocked(t, spec, targetID, rec, &snap, false)
		}
		op, opErr := readK8sUpgradeOp(ctx, cli, rec.OperationID)
		if opErr != nil || op == nil {
			if k8sSnapHasActiveUpgrade(snap) && (sameK8sVersion(snap.desiredVersion, requestedVersion) || (snap.desiredVersion == "" && sameK8sVersion(rec.TargetVersion, requestedVersion))) {
				return ""
			}
			if opErr == nil {
				opErr = errors.New(i18n.T("empty operation response", "пустой ответ операции"))
			}
			return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, rec.verifiedSameKeyOperationID(eng), &snap, opErr)
		}
		if provErr := verifyK8sUpgradeOpForAttempt(op, rec.OperationID, targetID, rec.StartedAt, rec.OperationCreatedAt, rotated); provErr != nil {
			return k8sUpgradeProvenanceBlocked(t, spec, targetID, rec, &snap, !rotated)
		}
		if !op.Done {
			if sameK8sVersion(requestedVersion, rec.TargetVersion) {
				return ""
			}
			return errResult(clierrors.New(clierrors.CodeUsage,
				i18n.Tf("%s %s has an upgrade operation %s in progress for %s: wait until it finishes; nothing was sent",
					"у %s %s выполняется операция обновления %s до %s: дождитесь её завершения; ничего не отправлено",
					i18n.T(spec.whatEN, spec.whatRU), targetID, quoteCloud(rec.OperationID), quoteCloud(rec.TargetVersion)),
				i18n.T("Check the operation with k8s_operation.", "Ход операции показывает evo k8s operation <ID операции>.")))
		}
		if msg, code, failed := k8sUpgradeOpTerminalFailure(op.Done, op.Error); failed {
			if rotated {
				// After key rotation, the previous HMAC on the receipt cannot be
				// verified with the current key, so an unverified (operation_id,
				// createdAt) pair must not clear the receipt barrier on a
				// terminal operation failure.
				return k8sUpgradeProvenanceBlocked(t, spec, targetID, rec, &snap, false)
			}
			rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, t.Name, targetID, rec.ID, true)
			txt, _ := k8sUpgradeRefuseOperationFailed(spec, targetID, rec.OperationID, snap.status, msg, code, rmErr)
			return withUntrusted(t.Decl.Untrusted, txt)
		}
		// Operation reported done without error: only clear the receipt once the
		// resource card itself confirms RUNNING at the verified target build
		// with no active or error phase. After key rotation, the previous HMAC
		// cannot authenticate rec.TargetVersion, so clearing requires an
		// independently confirmed target of the original attempt.
		completedTarget := rec.TargetVersion
		canVerifyCompleted := !rotated
		if rotated {
			completedTarget, canVerifyCompleted = r.verifiedRotatedTargetVersion(ctx, *rec, eng)
		}
		if canVerifyCompleted && k8sSnapCompletedVersion(snap, completedTarget) {
			if rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, t.Name, targetID, rec.ID, true); rmErr != nil {
				txt, _ := k8sUpgradeReceiptRemoveFailureAnswer(spec, snap, completedTarget, rec.OperationID, rmErr)
				return withUntrusted(t.Decl.Untrusted, txt)
			}
			if confirmed {
				return r.requireK8sUpgradePreview(ctx, spec, args, eng, snap, requestedVersion, preview)
			}
			return ""
		}
		if k8sSnapHasActiveUpgrade(snap) {
			if sameK8sVersion(snap.desiredVersion, requestedVersion) || (snap.desiredVersion == "" && canVerifyCompleted && sameK8sVersion(completedTarget, requestedVersion)) {
				return ""
			}
			other := snap.desiredVersion
			if other == "" && canVerifyCompleted {
				other = completedTarget
			}
			if other != "" {
				return errResult(clierrors.New(clierrors.CodeUsage,
					i18n.Tf("%s %s is already upgrading to %s: wait until it finishes before requesting %s; nothing was sent",
						"%s %s уже обновляется до %s: дождитесь завершения, прежде чем запрашивать %s; ничего не отправлено",
						i18n.T(spec.whatEN, spec.whatRU), targetID, quoteCloud(other), quoteCloud(requestedVersion)),
					k8sUpgradeReadHint(spec)))
			}
		}
		if rotated {
			return k8sUpgradeProvenanceBlocked(t, spec, targetID, rec, &snap, false)
		}
		return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, rec.verifiedSameKeyOperationID(eng), &snap, errors.New(i18n.Tf(
			"operation %s reported done, but %s is %s at %s instead of %s",
			"операция %s сообщила о завершении, но %s в состоянии %s на версии %s вместо %s",
			quoteCloud(rec.OperationID), i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.status), quoteCloud(firstNonEmptyStr(snap.currentVersion, "unknown")), quoteCloud(rec.TargetVersion))))
	}
	// Proven completed (no stored operation_id): resource is running on the
	// receipt's exact target build with no active or error phase. Clearing the
	// barrier requires a valid cryptographic ReceiptMAC under the current key
	// (with a matching non-empty KeyFingerprint) so an incomplete, tampered, or
	// post-rotation receipt never drops the barrier on a matching card version.
	if !rec.hasVerifiedReceiptTarget(eng) {
		return k8sUpgradeProvenanceBlocked(t, spec, targetID, rec, &snap, false)
	}
	if k8sSnapCompletedVersion(snap, rec.TargetVersion) {
		if rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, t.Name, targetID, rec.ID, true); rmErr != nil {
			txt, _ := k8sUpgradeReceiptRemoveFailureAnswer(spec, snap, rec.TargetVersion, "", rmErr)
			return withUntrusted(t.Decl.Untrusted, txt)
		}
		if confirmed {
			return r.requireK8sUpgradePreview(ctx, spec, args, eng, snap, requestedVersion, preview)
		}
		return ""
	}
	// Active upgrade observed on the resource card without a stored operation_id:
	// only an explicit matching desiredVersion proves acceptance of our request.
	// Persist observed acceptance BEFORE checking whether the current reader
	// requested a different target version so the receipt never stays unknown.
	if k8sSnapHasActiveUpgrade(snap) {
		if snap.desiredVersion != "" {
			if sameK8sVersion(snap.desiredVersion, rec.TargetVersion) {
				if rec.State != k8sUpgradeReceiptAccepted {
					rec.State = k8sUpgradeReceiptAccepted
					rec.UpdatedAt = clock.Now()
					if saveErr := saveK8sUpgradeReceipt(root, *rec); saveErr != nil {
						fields := map[string]any{
							spec.idArg:           targetID,
							"read_tool":          spec.readTool,
							"receipt_save_error": k8sUpgradeReceiptErrorReason(saveErr),
						}
						nextStep(fields, spec.readTool, map[string]any{spec.idArg: targetID})
						return errAnswer(k8sUpgradeObservedAcceptanceWriteError(spec, targetID, saveErr), fields)
					}
				}
				if sameK8sVersion(requestedVersion, rec.TargetVersion) {
					return ""
				}
			}
			return errResult(clierrors.New(clierrors.CodeUsage,
				i18n.Tf("%s %s is already upgrading to %s: wait until it finishes before requesting %s; nothing was sent",
					"%s %s уже обновляется до %s: дождитесь завершения, прежде чем запрашивать %s; ничего не отправлено",
					i18n.T(spec.whatEN, spec.whatRU), targetID, quoteCloud(snap.desiredVersion), quoteCloud(requestedVersion)),
				k8sUpgradeReadHint(spec)))
		}
		// Unknown target version without an operation_id: never mark accepted or
		// flip between upgrading and USAGE across repeated reads.
		return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, "", &snap, nil)
	}
	// Without an authoritative platform outcome (active upgrade, target version
	// reached, or terminal failure), an ambiguous upgrade stays unknown forever:
	// wall-clock elapsed time alone never authorizes a second irreversible POST.
	return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, "", &snap, nil)
}

// planK8sUpgrade plans a Kubernetes cluster control-plane upgrade (gated).
func (s *Registry) planK8sUpgrade(ctx context.Context, args map[string]any) (*Plan, error) {
	return s.planK8sResourceUpgrade(ctx, args, k8sClusterUpgradeTarget)
}

// planK8sNodePoolUpgrade plans a Kubernetes node-pool upgrade (gated).
func (s *Registry) planK8sNodePoolUpgrade(ctx context.Context, args map[string]any) (*Plan, error) {
	return s.planK8sResourceUpgrade(ctx, args, k8sNodePoolUpgradeTarget)
}

func (s *Registry) planK8sResourceUpgrade(ctx context.Context, args map[string]any, spec k8sUpgradeTarget) (*Plan, error) {
	id := stringArg(args, spec.idArg)
	if id == "" {
		return nil, usageErr(spec.idArg+" is required", "нужен "+spec.idArg)
	}
	version, err := validateK8sUpgradeVersionArg(args, spec)
	if err != nil {
		return nil, err
	}
	cli, eng, _, _, err := s.k8sClientAndEngine(ctx)
	if err != nil {
		return nil, err
	}
	snap, err := readK8sUpgradeSnapshot(ctx, cli, spec, id)
	if err != nil {
		return nil, err
	}
	if ownerErr := s.checkK8sUpgradeProjectOwner(ctx, spec, id, snap); ownerErr != nil {
		return nil, ownerErr
	}
	var savedRec *k8sUpgradeReceipt
	if root, ok := s.stateDir(); ok {
		if rec, found, rerr := loadK8sUpgradeReceipt(root, spec.tool, id); rerr == nil && found {
			if (eng == nil || rec.sameMaker(ctx, eng)) && s.k8sUpgradeFreshCardMatchesOwner(ctx, spec, id, rec.ProjectID, snap) {
				savedRec = rec
			}
		}
	}
	// Terminal error phase always takes precedence over upgrading/already_upgraded.
	// Only echo an operation_id whose provenance is verified; never fall back to
	// an unverified savedRec.OperationID.
	if isUpgradeTerminalErrorPhase(snap.phase) {
		var opID string
		if savedRec != nil {
			opID = s.verifiedK8sUpgradeReceiptOpID(ctx, *savedRec, eng, &snap)
		}
		txt, isErr := k8sUpgradeRefusePhase(spec, snap, opID)
		return answered(txt, isErr), nil
	}
	var savedOpID string
	var savedRotated bool
	var savedOpDone bool
	if savedRec != nil && savedRec.OperationID != "" && sameK8sVersion(savedRec.TargetVersion, version) {
		if rotated, proven := s.verifyK8sUpgradeReceiptOpProof(ctx, *savedRec, eng, &snap); proven {
			savedRotated = rotated
			if op, opErr := readK8sUpgradeOp(ctx, cli, savedRec.OperationID); opErr == nil && op != nil && verifyK8sUpgradeOpForAttempt(op, savedRec.OperationID, id, savedRec.StartedAt, savedRec.OperationCreatedAt, rotated) == nil {
				savedOpID = savedRec.OperationID
				savedOpDone = op.Done
			} else if !rotated && opErr != nil {
				savedOpID = savedRec.OperationID
			}
		}
	}
	// Jointly evaluate status, upgradeInfo.phase, and desiredVersion before
	// already_upgraded or availableVersions so a lagging RUNNING status never
	// opens a preview for a different target version.
	if k8sSnapHasActiveUpgrade(snap) {
		if sameK8sVersion(snap.desiredVersion, version) || (snap.desiredVersion == "" && savedOpID != "") {
			ans := k8sUpgradeAnswer(spec, snap, "upgrading", version)
			if savedOpID != "" {
				s.rememberK8sUpgradeOpOwner(ctx, savedRec, eng, snap.projectID, savedOpID, !savedRotated)
				ans["operation_id"] = savedOpID
				if savedOpDone {
					ans["read_tool"] = spec.readTool
					ans["next"] = k8sUpgradeDoneConfirmNext(spec, savedOpID, id)
					nextStep(ans, spec.readTool, map[string]any{spec.idArg: id})
				} else {
					ans["next"] = k8sUpgradeOpNext(savedOpID)
					nextStep(ans, "k8s_operation", map[string]any{"operation_id": savedOpID, "wait_seconds": opWaitMaxSeconds})
				}
			} else {
				ans["next"] = k8sUpgradeProgressNext(spec, id, firstNonEmptyStr(snap.phase, snap.status))
				nextStep(ans, spec.readTool, map[string]any{spec.idArg: id})
			}
			return answered(toJSON(ans), false), nil
		}
		if snap.desiredVersion != "" {
			return nil, clierrors.New(clierrors.CodeUsage,
				i18n.Tf("%s %s is already upgrading to %s: wait until it finishes before requesting %s; nothing was sent",
					"%s %s уже обновляется до %s: дождитесь завершения, прежде чем запрашивать %s; ничего не отправлено",
					i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(snap.desiredVersion), quoteCloud(version)),
				k8sUpgradeReadHint(spec))
		}
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s is in status %s: wait until the current upgrade settles; nothing was sent",
				"%s %s в состоянии %s: дождитесь завершения текущего обновления; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(firstNonEmptyStr(snap.phase, snap.status))),
			k8sUpgradeReadHint(spec))
	}
	if k8sSnapContradictory(snap) {
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s reports contradictory upgrade state (status %s, current %s, desired %s): wait until it settles; nothing was sent",
				"%s %s сообщает противоречивое состояние обновления (состояние %s, текущая %s, желаемая %s): дождитесь стабилизации; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(snap.status), quoteCloud(firstNonEmptyStr(snap.currentVersion, "unknown")), quoteCloud(snap.desiredVersion)),
			k8sUpgradeReadHint(spec))
	}
	// Accepted receipt whose operation is still running while resource status
	// has not switched to UPGRADING yet: return progress with 0 POST.
	if savedOpID != "" && savedRec != nil {
		if op, opErr := readK8sUpgradeOp(ctx, cli, savedOpID); opErr == nil && op != nil && !op.Done && verifyK8sUpgradeOpForAttempt(op, savedOpID, id, savedRec.StartedAt, savedRec.OperationCreatedAt, savedRotated) == nil {
			s.rememberK8sUpgradeOpOwner(ctx, savedRec, eng, snap.projectID, savedOpID, !savedRotated)
			ans := k8sUpgradeAnswer(spec, snap, "upgrading", version)
			ans["operation_id"] = savedOpID
			ans["next"] = k8sUpgradeOpNext(savedOpID)
			nextStep(ans, "k8s_operation", map[string]any{"operation_id": savedOpID, "wait_seconds": opWaitMaxSeconds})
			return answered(toJSON(ans), false), nil
		}
	}
	switch {
	case poolGoing[snap.status]:
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s is in status %s: there is nothing to upgrade; nothing was sent",
				"%s %s в состоянии %s: обновлять нечего; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(snap.status)),
			k8sUpgradeReadHint(spec))
	case poolSettling[snap.status]:
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s is in transitional status %s: wait until it settles to OBJECT_STATUS_RUNNING before upgrading; nothing was sent",
				"%s %s в переходном состоянии %s: дождитесь OBJECT_STATUS_RUNNING перед обновлением; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(snap.status)),
			k8sUpgradeReadHint(spec))
	case k8sSnapCompletedVersion(snap, version):
		return answered(toJSON(k8sUpgradeAnswer(spec, snap, "already_upgraded", version)), false), nil
	case snap.status != poolRunning:
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s is in status %s, not running: cannot upgrade; nothing was sent",
				"%s %s в состоянии %s, а не работает: обновление недоступно; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(snap.status)),
			k8sUpgradeReadHint(spec))
	}
	if refuseTxt, isErr, transErr := validateK8sUpgradeTransition(spec, snap, version); transErr != nil {
		return nil, transErr
	} else if refuseTxt != "" {
		return answered(refuseTxt, isErr), nil
	}

	if eng == nil {
		return nil, clierrors.ProjectRequired()
	}
	previewSession, previewBinding := k8sUpgradePreviewBinding(ctx, spec, eng, snap, version)

	label := fmt.Sprintf("%s (%s)", quoteCloud(snap.name), id)
	will := map[string]any{
		spec.idArg:     id,
		"name":         snap.name,
		spec.statusKey: snap.status,
		"from_version": snap.currentVersion,
		"version":      version,
		"irreversible": true,
		"price_classes": []engine.ResourcePrice{{
			Resource: spec.resource,
			Class:    engine.PricePaidUnpriced,
			Note: i18n.T(
				"price unknown, the resource is billable: see tariff_url for Managed Kubernetes rates",
				"цена неизвестна, ресурс платный: тарифы Managed Kubernetes — по tariff_url",
			),
		}},
		"tariff_url": engine.TariffURL(spec.resource),
	}
	if isUUID(snap.projectID) {
		will["project_id"] = snap.projectID
		will["project_from"] = engine.OriginResource
		if !s.projectBound && !sameCallProject(ctx, snap.projectID, eng.Config.ProjectID) {
			will["project_note"] = i18n.Tf("%s %s is in another project, not the call's; the change goes there. Confirm only if that is the project you mean; if the task names no project, ask the person",
				"ресурс «%s» %s — в другом проекте, не в проекте вызова; изменение уйдёт туда. Подтверждайте, только если это нужный проект; если проект не назван в задаче — спросите человека",
				i18n.T(spec.whatEN, spec.whatRU), quoteCloud(id))
		}
	}
	var impactEN, impactRU, impactMsgEN, impactMsgRU string
	if spec.isPool {
		impactEN = "nodes will be recreated or restarted by the platform; order and downtime are unknown to evo"
		impactRU = "узлы будут пересозданы или перезапущены платформой; порядок и простой evo не знает"
		impactMsgEN = "Nodes will be recreated or restarted by the platform; order and downtime are unknown to evo"
		impactMsgRU = "Узлы будут пересозданы или перезапущены платформой; порядок и простой evo не знает"
		if snap.clusterID != "" {
			will["cluster_id"] = snap.clusterID
		}
		if snap.clusterName != "" {
			will["cluster_name"] = snap.clusterName
		}
		if snap.clusterVersion != "" {
			will["cluster_version"] = snap.clusterVersion
		}
	} else {
		impactEN = "control plane components will be upgraded and restarted by the platform; order and API downtime are unknown to evo"
		impactRU = "компоненты плоскости управления будут обновлены и перезапущены платформой; порядок и простой API evo не знает"
		impactMsgEN = "Control plane components will be upgraded and restarted by the platform; order and API downtime are unknown to evo"
		impactMsgRU = "Компоненты плоскости управления будут обновлены и перезапущены платформой; порядок и простой API evo не знает"
	}
	will["workload_impact"] = i18n.T(impactEN, impactRU)

	warnings := []string{
		i18n.T("upgrade is irreversible: the API has no rollback or cancel request",
			"обновление необратимо: запроса отката или отмены в API нет"),
	}
	if spec.isPool && snap.clusterVersion != "" && !sameK8sVersion(snap.clusterVersion, version) {
		warnings = append(warnings, i18n.Tf(
			"cluster control plane is on %s while node pool target is %s: verify cluster/node pool version compatibility",
			"плоскость управления кластера на версии %s, а целевая версия группы — %s: проверьте совместимость версий кластера и группы",
			quoteCloud(snap.clusterVersion), quoteCloud(version),
		))
	}
	preview := map[string]any{
		"message": i18n.Tf(
			"%s irreversibly upgrades %s %s: %s → %s. %s.",
			"%s необратимо обновляет %s %s: %s → %s. %s.",
			spec.tool, i18n.T(spec.whatEN, spec.whatRUAcc), label, quoteCloud(snap.currentVersion), quoteCloud(version), i18n.T(impactMsgEN, impactMsgRU),
		),
		"warning": strings.Join(warnings, "; "),
		"preview": will,
	}

	expectedProject := projectscope.Canonical(snap.projectID)
	previewVerify := func(finalPreview map[string]any) bool {
		if expectedProject == "" {
			return !s.projectBound
		}
		at := finalPreview
		if p, ok := finalPreview["preview"].(map[string]any); ok {
			at = p
		}
		shown, _ := at["project_id"].(string)
		return projectscope.Canonical(shown) == expectedProject
	}

	return &Plan{
		Preview:        preview,
		PreviewBinding: previewBinding,
		PreviewSession: previewSession,
		PreviewVerify:  previewVerify,
		Execute: func(ctx context.Context) (string, bool) {
			if ctx.Err() != nil {
				return errResult(ctx.Err()), true
			}
			if ownerErr := s.checkK8sUpgradeProjectOwner(ctx, spec, id, snap); ownerErr != nil {
				return errResult(ownerErr), true
			}
			res := k8sUpgradeReservationOf(ctx)
			root, rooted := s.stateDir()
			if !rooted {
				return errResult(errNoStateDir()), true
			}
			now := clock.Now()
			maker, _ := effectiveMaker(ctx, eng)
			rec := k8sUpgradeReceipt{
				ID:             newK8sUpgradeReceiptID(),
				Tool:           spec.tool,
				ResourceID:     id,
				ProjectID:      firstNonEmptyStr(snap.projectID, callProject(ctx), eng.Config.ProjectID),
				FromVersion:    snap.currentVersion,
				TargetVersion:  version,
				Key:            maker,
				KeyFingerprint: makerFingerprint(eng),
				State:          k8sUpgradeReceiptPending,
				StartedAt:      now,
				UpdatedAt:      now,
			}
			rec.ReceiptMAC = rec.receiptMAC(eng)
			writeErr := createK8sUpgradeReceiptExclusive(root, rec)
			if writeErr != nil {
				if errors.Is(writeErr, os.ErrExist) {
					return errResult(clierrors.New(clierrors.CodeUsage,
						i18n.Tf("%s %s already has an upgrade request in progress; nothing was sent",
							"для %s %s уже выполняется запрос на обновление; ничего не отправлено",
							i18n.T(spec.whatEN, spec.whatRU), id),
						k8sUpgradeReadHint(spec))), true
				}
				var pubErr *k8sUpgradeReceiptPublishError
				if errors.As(writeErr, &pubErr) {
					return errAnswer(k8sUpgradeReceiptWriteError(pubErr.primary), map[string]any{
						spec.idArg:             id,
						"version":              version,
						"receipt_save_error":   k8sUpgradeReceiptErrorReason(pubErr.primary),
						"receipt_remove_error": k8sUpgradeReceiptErrorReason(pubErr.cleanup),
						"warning": i18n.T(
							"creating the local upgrade receipt failed and cleaning up the partial receipt also failed; nothing was sent to the cloud; check state directory permissions before retrying",
							"создать локальную квитанцию обновления не удалось, и удалить неполную квитанцию тоже не удалось; в облако ничего не отправлено; проверьте права на каталог состояния перед повтором"),
					}), true
				}
				return errAnswer(k8sUpgradeReceiptWriteError(writeErr), map[string]any{
					spec.idArg:           id,
					"version":            version,
					"receipt_save_error": k8sUpgradeReceiptErrorReason(writeErr),
				}), true
			}
			if ctx.Err() != nil {
				cancelErr := ctx.Err()
				rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, spec.tool, id, rec.ID, true)
				res.release()
				if rmErr != nil {
					return errAnswer(cancelErr, map[string]any{
						spec.idArg:             id,
						"version":              version,
						"receipt_remove_error": k8sUpgradeReceiptErrorReason(rmErr),
						"warning": i18n.T(
							"the call was cancelled before sending the upgrade, but removing the local receipt failed; check state directory permissions before retrying",
							"вызов отменён до отправки обновления, но удалить локальную квитанцию не удалось; проверьте права на каталог состояния перед повтором"),
					}), true
				}
				return errResult(cancelErr), true
			}

			var op *mk8s.Operation
			var callErr error
			if spec.isPool {
				op, callErr = cli.UpgradeNodePool(ctx, id, version)
			} else {
				op, callErr = cli.UpgradeCluster(ctx, id, version)
			}
			var postProvErr error
			if callErr == nil && op != nil && op.ID != "" {
				postProvErr = verifyK8sUpgradeOpForAttempt(op, op.ID, id, rec.StartedAt, "", false)
				if postProvErr == nil {
					if _, _, failed := k8sUpgradeOpTerminalFailure(op.Done, op.Error); failed &&
						strings.TrimSpace(op.CreatedAt) == "" && strings.TrimSpace(op.UpdatedAt) == "" {
						postProvErr = clierrors.New(clierrors.CodeConfigInvalid,
							i18n.T("upgrade request returned a terminal error without operation timestamps; cannot prove it belongs to this attempt",
								"запрос на обновление вернул терминальную ошибку без временных меток операции; нельзя подтвердить, что она относится к текущей попытке"),
							k8sUpgradeReadHint(spec))
					}
				}
			}
			if callErr != nil || op == nil || op.ID == "" || postProvErr != nil {
				if callErr != nil && definiteRefusal(callErr) {
					rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, spec.tool, id, rec.ID, true)
					res.release()
					if rmErr != nil {
						return errAnswer(callErr, map[string]any{
							spec.idArg:             id,
							"version":              version,
							"receipt_remove_error": k8sUpgradeReceiptErrorReason(rmErr),
							"warning": i18n.T(
								"the cloud refused the upgrade, but removing the local receipt failed; check state directory permissions before retrying",
								"облако отклонило обновление, но удалить локальную квитанцию не удалось; проверьте права на каталог состояния перед повтором"),
						}), true
					}
					return errResult(callErr), true
				}
				cause := callErr
				if cause == nil {
					if postProvErr != nil {
						cause = postProvErr
					} else {
						cause = noID("operation")
					}
				}
				text, isErr := s.k8sUpgradeAmbiguous(ctx, cli, root, spec, id, version, rec, cause)
				res.release()
				return text, isErr
			}

			rec.OperationCreatedAt = strings.TrimSpace(op.CreatedAt)

			// Immediately remember the accepted operation owner for --allow-project
			// so follow-up k8s_operation calls succeed even if receipt saving fails
			// or the wait is cancelled.
			s.rememberK8sUpgradeOpOwner(ctx, &rec, eng, snap.projectID, op.ID, true)

			// If POST already returned a consistent terminal operation failure
			// (done=true + non-OK error), handle it identically to a polled
			// terminal error without an extra GET. When done=false, keep the
			// receipt even if error is present (for example {"code":0}).
			if msg, code, failed := k8sUpgradeOpTerminalFailure(op.Done, op.Error); failed {
				rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, spec.tool, id, rec.ID, true)
				res.release()
				return k8sUpgradeRefuseOperationFailed(spec, id, op.ID, snap.status, msg, code, rmErr)
			}

			rec.State = k8sUpgradeReceiptAccepted
			rec.OperationID = op.ID
			rec.OperationMAC = rec.operationMAC(eng)
			rec.UpdatedAt = clock.Now()
			saveErr := saveK8sUpgradeReceipt(root, rec)
			// Release the target lock once the POST has been accepted and the
			// durable receipt is persisted so concurrent callers read op.ID
			// instead of blocking for the whole wait window.
			res.release()

			ans := k8sUpgradeAnswer(spec, snap, "upgrading", version)
			ans["operation_id"] = op.ID
			ans["next"] = k8sUpgradeOpNext(op.ID)
			nextStep(ans, "k8s_operation", map[string]any{"operation_id": op.ID, "wait_seconds": opWaitMaxSeconds})
			if saveErr != nil {
				ans["receipt_save_error"] = k8sUpgradeReceiptErrorReason(saveErr)
				ans["read_tool"] = spec.readTool
				// Without a durable on-disk receipt, k8s_operation cannot recover
				// across a server restart in --allow-project mode: point next_tool
				// at the verified resource card for machine-readable observation.
				nextStep(ans, spec.readTool, map[string]any{spec.idArg: id})
				return errAnswer(clierrors.Wrap(clierrors.CodeConfigInvalid,
					i18n.Tf("upgrade request %s was accepted by the cloud, but saving its local receipt did not succeed: track it with k8s_operation in this server session or with %s after a restart, and do not retry blindly",
						"запрос на обновление %s принят облаком, но сохранить локальную квитанцию не удалось: отслеживайте его через evo k8s operation в текущей сессии или через %s после перезапуска и не повторяйте запуск вслепую",
						quoteCloud(op.ID), spec.readTool),
					i18n.Tf("Check write access to the state directory; monitor the operation with k8s_operation in this process or read the resource with %s after a restart.",
						"Проверьте права записи в каталог состояния; отслеживайте операцию командой evo k8s operation в этом процессе или читайте ресурс через %s после перезапуска.", spec.readTool),
					saveErr), ans), true
			}

			var polledOp *mk8s.Operation
			var pollProvErr error
			var werr error
			if op.Done {
				polledOp = op
			} else {
				_, werr = waitForOpJSON(ctx, upgradeWait, func(ctx context.Context) (map[string]any, error) {
					o, err := cli.GetOperation(ctx, op.ID)
					if err != nil {
						return nil, err
					}
					if perr := verifyK8sUpgradeOpForAttempt(o, op.ID, id, rec.StartedAt, rec.OperationCreatedAt, false); perr != nil {
						pollProvErr = perr
						return nil, perr
					}
					polledOp = o
					om := opToMap(o)
					if !o.Done {
						delete(om, "error")
					}
					return om, nil
				})
			}
			if pollProvErr != nil {
				fields := map[string]any{
					spec.idArg:     id,
					"operation_id": op.ID,
					"version":      version,
					"read_tool":    spec.readTool,
				}
				nextStep(fields, spec.readTool, map[string]any{spec.idArg: id})
				return errAnswer(pollProvErr, fields), true
			}
			if errors.Is(werr, context.Canceled) {
				return errAnswer(werr, ans), true
			}
			if werr == nil && polledOp != nil {
				return s.k8sUpgradeHandleOpOutcome(ctx, cli, root, spec, id, version, rec, snap, op.ID, polledOp, ans)
			}
			return toJSON(ans), false
		},
	}, nil
}

func (s *Registry) k8sUpgradeHandleOpOutcome(
	ctx context.Context,
	cli *mk8s.Client,
	root string,
	spec k8sUpgradeTarget,
	id, version string,
	rec k8sUpgradeReceipt,
	snap k8sUpgradeSnapshot,
	opID string,
	polledOp *mk8s.Operation,
	ans map[string]any,
) (string, bool) {
	if provErr := verifyK8sUpgradeOpForAttempt(polledOp, opID, id, rec.StartedAt, rec.OperationCreatedAt, false); provErr != nil {
		fields := map[string]any{
			spec.idArg:     id,
			"operation_id": opID,
			"version":      version,
			"read_tool":    spec.readTool,
		}
		nextStep(fields, spec.readTool, map[string]any{spec.idArg: id})
		return errAnswer(provErr, fields), true
	}
	if !polledOp.Done {
		return toJSON(ans), false
	}
	if msg, code, failed := k8sUpgradeOpTerminalFailure(polledOp.Done, polledOp.Error); failed {
		rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, spec.tool, id, rec.ID, false)
		return k8sUpgradeRefuseOperationFailed(spec, id, opID, snap.status, msg, code, rmErr)
	}
	after, aerr := readK8sUpgradeSnapshotFresh(ctx, cli, spec, id)
	if aerr == nil {
		if !s.k8sUpgradeFreshCardMatchesOwner(ctx, spec, id, rec.ProjectID, after) {
			fields := map[string]any{
				spec.idArg:     id,
				"operation_id": opID,
				"version":      version,
				"outcome":      "unknown",
				"read_tool":    spec.readTool,
			}
			nextStep(fields, spec.readTool, map[string]any{spec.idArg: id})
			return errAnswer(k8sUpgradeOwnerDriftError(spec, id), fields), true
		}
		// Terminal error phase takes priority over version checks, and
		// keeps the receipt & operation_id on contradictory reads.
		if isUpgradeTerminalErrorPhase(after.phase) {
			return k8sUpgradeRefusePhase(spec, after, opID)
		}
		if k8sSnapCompletedVersion(after, version) {
			if rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, spec.tool, id, rec.ID, false); rmErr != nil {
				return k8sUpgradeReceiptRemoveFailureAnswer(spec, after, version, opID, rmErr)
			}
			doneAns := k8sUpgradeAnswer(spec, after, "upgraded", version)
			doneAns["operation_id"] = opID
			return toJSON(doneAns), false
		}
		if after.status == poolError || (after.status == poolRunning && after.currentVersion != "" && !sameK8sVersion(after.currentVersion, version)) {
			// Keep the receipt & operation_id: a single read after done
			// showing error or the old version must not erase the known
			// operation handle or unlock a blind resend.
			afterLabel := id
			if after.name != "" {
				afterLabel = fmt.Sprintf("%s (%s)", quoteCloud(after.name), id)
			}
			fields := map[string]any{
				spec.idArg:     id,
				"operation_id": opID,
				"state":        after.status,
				"version":      after.currentVersion,
			}
			if spec.isPool && after.clusterID != "" {
				fields["cluster_id"] = after.clusterID
			}
			return errAnswer(clierrors.New(clierrors.CodeAPIError,
				i18n.Tf("upgrade operation %s finished, but %s %s is in status %s at version %s instead of %s",
					"операция обновления %s завершилась, но %s %s в состоянии %s на версии %s вместо %s",
					quoteCloud(opID), i18n.T(spec.whatEN, spec.whatRU), afterLabel, quoteCloud(after.status), quoteCloud(after.currentVersion), quoteCloud(version)),
				k8sUpgradeReadHint(spec)), fields), true
		}
	}
	ans["next"] = k8sUpgradeDoneConfirmNext(spec, opID, id)
	nextStep(ans, spec.readTool, map[string]any{spec.idArg: id})
	return toJSON(ans), false
}

func (s *Registry) k8sUpgradeAmbiguous(ctx context.Context, cli *mk8s.Client, root string, spec k8sUpgradeTarget, id, version string, rec k8sUpgradeReceipt, cause error) (string, bool) {
	returnCause := cause
	if ctx.Err() == nil {
		if nowSnap, err := readK8sUpgradeSnapshotFresh(ctx, cli, spec, id); err == nil {
			if !s.k8sUpgradeFreshCardMatchesOwner(ctx, spec, id, rec.ProjectID, nowSnap) {
				// Owner drifted or disappeared after POST: preserve the receipt
				// as unknown, return a neutral diagnostic, and leak no fields
				// of the foreign card.
				returnCause = k8sUpgradeOwnerDriftError(spec, id)
			} else {
				if isUpgradeTerminalErrorPhase(nowSnap.phase) {
					rec.State = k8sUpgradeReceiptUnknown
					rec.UpdatedAt = clock.Now()
					rec.LastHTTPStatus = apiStatus(cause)
					rec.LastErrorCode = k8sUpgradeCauseCode(cause)
					if saveErr := saveK8sUpgradeReceipt(root, rec); saveErr != nil {
						txt, _ := k8sUpgradeRefusePhase(spec, nowSnap, "")
						var m map[string]any
						if json.Unmarshal([]byte(txt), &m) == nil {
							m["receipt_save_error"] = k8sUpgradeReceiptErrorReason(saveErr)
							return toJSON(m), true
						}
						return txt, true
					}
					return k8sUpgradeRefusePhase(spec, nowSnap, "")
				}
				if k8sSnapCompletedVersion(nowSnap, version) {
					if rmErr := removeK8sUpgradeReceiptIfMatch(ctx, root, spec.tool, id, rec.ID, true); rmErr != nil {
						return k8sUpgradeReceiptRemoveFailureAnswer(spec, nowSnap, version, "", rmErr)
					}
					return toJSON(k8sUpgradeAnswer(spec, nowSnap, "upgraded", version)), false
				}
				// Only promote to accepted when the resource explicitly names our
				// target version as desiredVersion; an empty desiredVersion without
				// operation_id stays unknown so repeated reads stay consistent.
				if k8sSnapHasActiveUpgrade(nowSnap) && nowSnap.desiredVersion != "" && sameK8sVersion(nowSnap.desiredVersion, version) {
					rec.State = k8sUpgradeReceiptAccepted
					rec.UpdatedAt = clock.Now()
					saveErr := saveK8sUpgradeReceipt(root, rec)
					ans := k8sUpgradeAnswer(spec, nowSnap, "upgrading", version)
					ans["next"] = k8sUpgradeProgressNext(spec, id, firstNonEmptyStr(nowSnap.phase, nowSnap.status))
					nextStep(ans, spec.readTool, map[string]any{spec.idArg: id})
					if saveErr != nil {
						ans["receipt_save_error"] = k8sUpgradeReceiptErrorReason(saveErr)
						return errAnswer(clierrors.Wrap(clierrors.CodeConfigInvalid,
							i18n.T("upgrade is in progress in the cloud, but updating the local receipt failed",
								"обновление идёт в облаке, но обновить локальную квитанцию не удалось"),
							k8sUpgradeReadHint(spec), saveErr), ans), true
					}
					return toJSON(ans), false
				}
			}
		}
	}
	rec.State = k8sUpgradeReceiptUnknown
	rec.UpdatedAt = clock.Now()
	rec.LastHTTPStatus = apiStatus(cause)
	rec.LastErrorCode = k8sUpgradeCauseCode(cause)
	fields := map[string]any{
		spec.idArg:  id,
		"version":   version,
		"outcome":   "unknown",
		"read_tool": spec.readTool,
	}
	nextStep(fields, spec.readTool, map[string]any{spec.idArg: id})
	if saveErr := saveK8sUpgradeReceipt(root, rec); saveErr != nil {
		fields["receipt_save_error"] = k8sUpgradeReceiptErrorReason(saveErr)
		fields["warning"] = i18n.T(
			"local upgrade receipt could not be updated after the ambiguous response; check the cloud resource before retrying",
			"не удалось обновить локальную квитанцию обновления после неоднозначного ответа; проверьте ресурс в облаке перед повтором",
		)
	}
	return errAnswer(returnCause, fields), true
}
