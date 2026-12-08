// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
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

	// k8sUpgradeVisibilityWindow is how long after an ambiguous upgrade POST
	// (5xx, timeout, network drop, missing operation id) a resource that still
	// reads as RUNNING on its original version cannot be assumed rejected:
	// eventual consistency may still lag. Past this window, a full read
	// showing RUNNING at from_version with no upgradeInfo proves the upgrade
	// did not start and unlocks a fresh preview with one-use retry_confirmation.
	k8sUpgradeVisibilityWindow = 10 * time.Minute
)

// upgradeWait bounds how long k8s_upgrade / k8s_nodepool_upgrade waits for its
// operation before returning status=upgrading with k8s_operation as next_tool.
// A variable only so tests can shorten it.
var upgradeWait = opWaitMaxSeconds

// k8sUpgradeTarget describes either cluster control-plane upgrade or node-pool
// upgrade so both share one planner, one receipt format and one recovery gate.
type k8sUpgradeTarget struct {
	tool      string
	idArg     string
	readTool  string
	whatEN    string
	whatRU    string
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
		statusKey: "cluster_status",
		resource:  engine.ResourceK8sCluster,
	}
	k8sNodePoolUpgradeTarget = k8sUpgradeTarget{
		tool:      "k8s_nodepool_upgrade",
		idArg:     "nodepool_id",
		readTool:  "k8s_nodepool_get",
		whatEN:    "node pool",
		whatRU:    "группа узлов",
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

// k8sUpgradeSnapshot is what a read of a cluster or node pool tells evo about
// its current version, upgrade progress and allowed target versions.
type k8sUpgradeSnapshot struct {
	id                string
	name              string
	status            string
	projectID         string
	currentVersion    string
	desiredVersion    string
	phase             string
	availableVersions []string
	clusterID         string
	clusterName       string
	clusterVersion    string
}

// k8sUpgradeReceipt records an in-flight, accepted or unknown-outcome upgrade
// POST so a retry never sends a duplicate irreversible upgrade without proof.
type k8sUpgradeReceipt struct {
	ID             string       `json:"id"`
	Tool           string       `json:"tool"`
	ResourceID     string       `json:"resource_id"`
	ProjectID      string       `json:"project_id,omitempty"`
	FromVersion    string       `json:"from_version"`
	TargetVersion  string       `json:"target_version"`
	Key            *state.Maker `json:"key,omitempty"`
	KeyFingerprint string       `json:"key_fingerprint,omitempty"`
	State          string       `json:"state"`
	OperationID    string       `json:"operation_id,omitempty"`
	StartedAt      time.Time    `json:"started_at"`
	UpdatedAt      time.Time    `json:"updated_at"`
	LastHTTPStatus int          `json:"last_http_status,omitempty"`
	LastError      string       `json:"last_error,omitempty"`
}

func (rec k8sUpgradeReceipt) sameMaker(eng *engine.Engine) bool {
	if eng == nil || rec.Key == nil {
		return false
	}
	fp := makerFingerprint(eng)
	if rec.KeyFingerprint != "" && fp != "" && rec.KeyFingerprint != fp {
		return false
	}
	cur := eng.Maker()
	return cur != nil && !rec.Key.Other(cur)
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

func saveK8sUpgradeReceipt(root string, rec k8sUpgradeReceipt) error {
	dir := k8sUpgradeReceiptDir(root)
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
	data, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(k8sUpgradeReceiptPath(root, rec.Tool, rec.ResourceID), data, 0o600)
}

func removeK8sUpgradeReceipt(root, tool, resourceID string) {
	path := k8sUpgradeReceiptPath(root, tool, resourceID)
	_ = config.YieldingToReaders(func() error { return os.Remove(path) })
}

func isUpgradeRollbackOrCancelled(phase string) bool {
	upper := strings.ToUpper(phase)
	return strings.Contains(upper, "ROLLBACK") || strings.Contains(upper, "CANCELLED") || strings.Contains(upper, "CANCELED")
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
		return parseK8sClusterSnapshot(id, m), nil
	}
	np, err := cli.GetNodePool(ctx, id)
	if err != nil {
		return k8sUpgradeSnapshot{}, err
	}
	snap := parseK8sNodePoolSnapshot(id, np)
	if snap.clusterID != "" {
		if c, err := cli.GetCluster(ctx, snap.clusterID); err == nil {
			snap.clusterName = stringArg(c, "name")
			snap.projectID = stringArg(c, "projectId")
			if cp, ok := c["controlPlane"].(map[string]any); ok {
				snap.clusterVersion = stringArg(cp, "version")
			}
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

func validateK8sUpgradeVersionArg(args map[string]any, spec k8sUpgradeTarget) (string, error) {
	version := strings.TrimSpace(stringArg(args, "version"))
	if version == "" {
		return "", usageErr("version is required", "нужен version")
	}
	if strings.EqualFold(version, "latest") {
		return "", clierrors.New(clierrors.CodeUsage,
			i18n.T("version 'latest' is not accepted: an irreversible Kubernetes upgrade requires an explicit target version",
				"метка версии 'latest' не принимается: для необратимого обновления Kubernetes нужна явная целевая версия"),
			k8sUpgradeReadHint(spec))
	}
	return version, nil
}

func k8sUpgradeReadHint(spec k8sUpgradeTarget) string {
	if spec.isPool {
		return i18n.T("Read available versions with k8s_nodepool_get (upgrade_versions).",
			"Доступные версии показывает evo k8s nodepool-get <ID группы> (upgrade_versions).")
	}
	return i18n.T("Read available versions with k8s_get (versionUpgrade.availableVersions).",
		"Доступные версии показывает evo k8s get <ID кластера> (versionUpgrade.availableVersions).")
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
	if snap.currentVersion != "" && snap.currentVersion != version {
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
			i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id), quoteCloud(version), strings.Join(quoted, ", ")),
		k8sUpgradeReadHint(spec)), fields), true
}

func k8sUpgradeRefusePhase(spec k8sUpgradeTarget, snap k8sUpgradeSnapshot, opID string) (string, bool) {
	fields := map[string]any{
		spec.idArg: snap.id,
		"state":    snap.status,
		"phase":    snap.phase,
	}
	if snap.currentVersion != "" {
		fields["version"] = snap.currentVersion
	}
	if opID != "" {
		fields["operation_id"] = opID
	}
	return errAnswer(clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("the upgrade of %s %s did not succeed (status %s, phase %s)",
			"обновление %s %s не завершилось успехом (состояние %s, фаза %s)",
			i18n.T(spec.whatEN, spec.whatRU), quoteCloud(snap.id), quoteCloud(snap.status), quoteCloud(snap.phase)),
		k8sUpgradeReadHint(spec)), fields), true
}

func k8sUpgradeRefuseOperationFailed(spec k8sUpgradeTarget, id, opID, state string, msg any, code any) (string, bool) {
	details := map[string]any{"cause": "operation", "platform_message": msg}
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
	return errAnswer(clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("the upgrade of %s %s failed: operation %s ended with error %s",
			"обновление %s %s не удалось: операция %s завершилась ошибкой %s",
			i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(opID), quoteCloud(fmt.Sprint(msg))),
		k8sUpgradeReadHint(spec)), fields), true
}

func k8sUpgradeBlockedUnknown(t Tool, spec k8sUpgradeTarget, id string, rec *k8sUpgradeReceipt, snap *k8sUpgradeSnapshot, readErr error) string {
	interrupted := map[string]any{
		"read_tool":      spec.readTool,
		"started_at":     rec.StartedAt.UTC().Format(time.RFC3339),
		"target_version": rec.TargetVersion,
		"state":          rec.State,
	}
	if rec.OperationID != "" {
		interrupted["operation_id"] = rec.OperationID
	}
	out := map[string]any{
		"status":      "confirmation_required",
		"reason":      clierrors.CodeConfirmationRequired,
		spec.idArg:    id,
		"interrupted": interrupted,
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
	}
	if readErr != nil {
		out["cause_reason"] = clierrors.CodeAPIError
		out["message"] = i18n.Tf(
			"An earlier %s of %s to %s (started %s) has an unknown outcome, and reading the resource now failed: nothing was sent. Check %s before retrying.",
			"Исход предыдущего %s для %s до %s (начато %s) неизвестен, а чтение ресурса сейчас не удалось: ничего не отправлено. Проверьте %s перед повтором.",
			spec.tool, id, quoteCloud(rec.TargetVersion), rec.StartedAt.Local().Format("02.01.2006 15:04"), spec.readTool,
		)
	} else {
		out["message"] = i18n.Tf(
			"An earlier %s of %s to %s (started %s) has an unknown outcome: the cloud may have accepted the request and may not show the upgrade yet. Nothing was sent. Check %s; a fresh confirmation is only unlocked after the visibility window if the resource stays running on %s.",
			"Исход предыдущего %s для %s до %s (начато %s) неизвестен: облако могло принять запрос и ещё не отразить обновление. Ничего не отправлено. Проверьте %s; новое подтверждение откроется после окна видимости, только если ресурс останется в работе на версии %s.",
			spec.tool, id, quoteCloud(rec.TargetVersion), rec.StartedAt.Local().Format("02.01.2006 15:04"), spec.readTool, quoteCloud(firstNonEmptyStr(rec.FromVersion, "unknown")),
		)
	}
	return withUntrusted(t.Decl.Untrusted, toJSON(out))
}

// k8sUpgradeReview is the declarative RetryReview hook for k8s_upgrade and
// k8s_nodepool_upgrade. All Kubernetes upgrade receipt logic lives here,
// outside gate.go:
//   - No receipt on disk → ordinary call (stale retry_confirmation refused).
//   - Receipt on disk → always read the cloud resource first:
//   - RUNNING at target_version → clear receipt, let planner answer already_upgraded (0 POST).
//   - UPGRADING to target_version (or active OperationID) → let planner answer upgrading (0 POST).
//   - ROLLBACK / CANCELLED / failed OperationID → clear receipt, answer API_ERROR (0 POST).
//   - Unproven (within visibility window, read failed, foreign key, non-running) →
//     block strictly with 0 POST and no retry_confirmation token.
//   - Proven not started after visibility window (RUNNING at from_version, no upgradeInfo) →
//     require fresh preview + one-use retry_confirmation bound to this call;
//     0 POST until explicitly redeemed, then exactly 1 POST.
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
		return ""
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil || eng == nil || !rec.sameMaker(eng) {
		return safeRetryStop(false)
	}
	if r.projectBound && rec.ProjectID != "" && callProject(ctx) != "" && projectscope.Canonical(rec.ProjectID) != callProject(ctx) {
		return safeRetryStop(false)
	}
	requestedVersion, verErr := validateK8sUpgradeVersionArg(args, spec)
	if verErr != nil {
		return errResult(verErr)
	}
	cli, _, _, err := r.k8sClient(ctx)
	if err != nil {
		return errResult(err)
	}
	snap, err := readK8sUpgradeSnapshot(ctx, cli, spec, targetID)
	if err != nil {
		if apiStatus(err) == http.StatusNotFound {
			removeK8sUpgradeReceipt(root, t.Name, targetID)
			return errResult(err)
		}
		return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, nil, err)
	}
	// Proven completed: resource is running on the receipt's target version.
	if snap.status == poolRunning && snap.currentVersion != "" && snap.currentVersion == rec.TargetVersion {
		removeK8sUpgradeReceipt(root, t.Name, targetID)
		return ""
	}
	// Proven upgrading: check phase and desired version.
	if snap.status == k8sStatusUpgrading {
		if isUpgradeRollbackOrCancelled(snap.phase) {
			txt, _ := k8sUpgradeRefusePhase(spec, snap, rec.OperationID)
			return withUntrusted(t.Decl.Untrusted, txt)
		}
		if snap.desiredVersion == requestedVersion || (snap.desiredVersion == "" && rec.TargetVersion == requestedVersion) {
			if rec.State != k8sUpgradeReceiptAccepted {
				rec.State = k8sUpgradeReceiptAccepted
				rec.UpdatedAt = clock.Now()
				_ = saveK8sUpgradeReceipt(root, *rec)
			}
			return ""
		}
		other := firstNonEmptyStr(snap.desiredVersion, rec.TargetVersion)
		return errResult(clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s is already upgrading to %s: wait until it finishes before requesting %s; nothing was sent",
				"%s %s уже обновляется до %s: дождитесь завершения, прежде чем запрашивать %s; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), targetID, quoteCloud(other), quoteCloud(requestedVersion)),
			k8sUpgradeReadHint(spec)))
	}
	// Known operation id from an accepted request: check its state.
	if rec.OperationID != "" {
		op, opErr := readK8sUpgradeOp(ctx, cli, rec.OperationID)
		if opErr == nil && op != nil {
			if !op.Done {
				if requestedVersion == rec.TargetVersion {
					return ""
				}
				return errResult(clierrors.New(clierrors.CodeUsage,
					i18n.Tf("%s %s has an upgrade operation %s in progress for %s: wait until it finishes; nothing was sent",
						"у %s %s выполняется операция обновления %s до %s: дождитесь её завершения; ничего не отправлено",
						i18n.T(spec.whatEN, spec.whatRU), targetID, quoteCloud(rec.OperationID), quoteCloud(rec.TargetVersion)),
					i18n.T("Check the operation with k8s_operation.", "Ход операции показывает evo k8s operation <ID операции>.")))
			}
			if msg, code, failed := opFailure(op.Error); failed {
				removeK8sUpgradeReceipt(root, t.Name, targetID)
				txt, _ := k8sUpgradeRefuseOperationFailed(spec, targetID, rec.OperationID, snap.status, msg, code)
				return withUntrusted(t.Decl.Untrusted, txt)
			}
		}
	}
	// Rollback or cancelled reported in upgradeInfo after returning from UPGRADING.
	if isUpgradeRollbackOrCancelled(snap.phase) {
		removeK8sUpgradeReceipt(root, t.Name, targetID)
		txt, _ := k8sUpgradeRefusePhase(spec, snap, rec.OperationID)
		return withUntrusted(t.Decl.Untrusted, txt)
	}
	age := clock.Now().Sub(rec.StartedAt)
	provenNotStarted := age >= k8sUpgradeVisibilityWindow &&
		snap.status == poolRunning &&
		snap.currentVersion != "" &&
		snap.currentVersion == rec.FromVersion &&
		snap.desiredVersion == "" &&
		snap.phase == ""
	if !provenNotStarted {
		return k8sUpgradeBlockedUnknown(t, spec, targetID, rec, &snap, nil)
	}
	// Proven not started after visibility window: validate the requested version
	// before asking for a fresh confirmation.
	if requestedVersion == snap.currentVersion {
		removeK8sUpgradeReceipt(root, t.Name, targetID)
		return ""
	}
	if !slices.Contains(snap.availableVersions, requestedVersion) {
		txt, _ := k8sUpgradeRefuseVersionNotAvailable(spec, snap, requestedVersion)
		return withUntrusted(t.Decl.Untrusted, txt)
	}
	if !confirmed {
		token = ""
	}
	project := projectscope.Canonical(firstNonEmptyStr(callProject(ctx), rec.ProjectID, eng.Config.ProjectID))
	fresh, authorized := r.retryDecision(project, makerFingerprint(eng), t.Name, "", spec.idArg+"="+targetID, r.canonArgs(t.Name, args), []string{rec.ID}, token)
	if authorized {
		return ""
	}
	out := map[string]any{"status": "confirmation_required"}
	if text, _ := preview(ctx, withoutConsent(args)); answerStatus(text) == "confirmation_required" {
		_ = json.Unmarshal([]byte(text), &out)
	}
	warning := i18n.Tf(
		"An earlier %s of %s to %s (started %s) had an unknown outcome. After the visibility window, %s still shows status %s at version %s with no active upgrade. Check %s before approving one more irreversible send. Only after the person explicitly approves, repeat with confirmed=true and the supplied retry_confirmation.",
		"У предыдущего %s для %s до %s (начато %s) исход был неизвестен. После окна видимости %s по-прежнему показывает состояние %s на версии %s без активного обновления. Проверьте %s перед новым необратимым запуском. Повторяйте с confirmed=true и retry_confirmation только после нового явного согласия человека.",
		spec.tool, targetID, quoteCloud(rec.TargetVersion), rec.StartedAt.Local().Format("02.01.2006 15:04"),
		spec.readTool, quoteCloud(snap.status), quoteCloud(snap.currentVersion), spec.readTool,
	)
	out["reason"] = clierrors.CodeConfirmationRequired
	if prevMsg, _ := out["message"].(string); prevMsg != "" {
		out["message"] = warning + " " + prevMsg
	} else {
		out["message"] = warning
	}
	out["interrupted"] = map[string]any{
		"read_tool":          spec.readTool,
		"started_at":         rec.StartedAt.UTC().Format(time.RFC3339),
		"retry_confirmation": fresh,
	}
	return withUntrusted(t.Decl.Untrusted, toJSON(out))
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
	cli, _, _, err := s.k8sClient(ctx)
	if err != nil {
		return nil, err
	}
	snap, err := readK8sUpgradeSnapshot(ctx, cli, spec, id)
	if err != nil {
		return nil, err
	}
	// Check active upgrade / rollback before checking availableVersions.
	if snap.status == k8sStatusUpgrading {
		if isUpgradeRollbackOrCancelled(snap.phase) {
			txt, isErr := k8sUpgradeRefusePhase(spec, snap, "")
			return answered(txt, isErr), nil
		}
		var savedOpID string
		if root, ok := s.stateDir(); ok {
			if rec, found, rerr := loadK8sUpgradeReceipt(root, spec.tool, id); rerr == nil && found && rec.OperationID != "" && rec.TargetVersion == version {
				savedOpID = rec.OperationID
			}
		}
		if snap.desiredVersion == version || (snap.desiredVersion == "" && savedOpID != "") {
			ans := k8sUpgradeAnswer(spec, snap, "upgrading", version)
			if savedOpID != "" {
				ans["operation_id"] = savedOpID
				ans["next"] = fmt.Sprintf("k8s_operation operation_id=%s shows when the upgrade ends", quoteCloud(savedOpID))
				nextStep(ans, "k8s_operation", map[string]any{"operation_id": savedOpID, "wait_seconds": opWaitMaxSeconds})
			} else {
				ans["next"] = fmt.Sprintf("%s %s=%s shows the upgrade progress (%s).", spec.readTool, spec.idArg, id, quoteCloud(snap.status))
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
				i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(snap.status)),
			k8sUpgradeReadHint(spec))
	}
	// Accepted receipt whose operation is still running while resource status
	// has not switched to UPGRADING yet: return progress with 0 POST.
	if root, ok := s.stateDir(); ok {
		if rec, found, rerr := loadK8sUpgradeReceipt(root, spec.tool, id); rerr == nil && found && rec.OperationID != "" && rec.TargetVersion == version {
			if op, opErr := readK8sUpgradeOp(ctx, cli, rec.OperationID); opErr == nil && op != nil && !op.Done {
				ans := k8sUpgradeAnswer(spec, snap, "upgrading", version)
				ans["operation_id"] = rec.OperationID
				ans["next"] = fmt.Sprintf("k8s_operation operation_id=%s shows when the upgrade ends", quoteCloud(rec.OperationID))
				nextStep(ans, "k8s_operation", map[string]any{"operation_id": rec.OperationID, "wait_seconds": opWaitMaxSeconds})
				return answered(toJSON(ans), false), nil
			}
		}
	}
	if isUpgradeRollbackOrCancelled(snap.phase) {
		txt, isErr := k8sUpgradeRefusePhase(spec, snap, "")
		return answered(txt, isErr), nil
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
	case snap.status == poolRunning && snap.currentVersion != "" && snap.currentVersion == version:
		return answered(toJSON(k8sUpgradeAnswer(spec, snap, "already_upgraded", version)), false), nil
	case snap.status != poolRunning:
		return nil, clierrors.New(clierrors.CodeUsage,
			i18n.Tf("%s %s is in status %s, not running: cannot upgrade; nothing was sent",
				"%s %s в состоянии %s, а не работает: обновление недоступно; ничего не отправлено",
				i18n.T(spec.whatEN, spec.whatRU), id, quoteCloud(snap.status)),
			k8sUpgradeReadHint(spec))
	}
	if !slices.Contains(snap.availableVersions, version) {
		txt, isErr := k8sUpgradeRefuseVersionNotAvailable(spec, snap, version)
		return answered(txt, isErr), nil
	}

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
	var impactEN, impactRU string
	if spec.isPool {
		impactEN = "nodes will be recreated or restarted by the platform; order and downtime are unknown to evo"
		impactRU = "узлы будут пересозданы или перезапущены платформой; порядок и простой evo не знает"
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
	}
	will["workload_impact"] = i18n.T(impactEN, impactRU)

	warnings := []string{
		i18n.T("upgrade is irreversible: the API has no rollback or cancel request",
			"обновление необратимо: запроса отката или отмены в API нет"),
	}
	if spec.isPool && snap.clusterVersion != "" && snap.clusterVersion != version {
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
			spec.tool, i18n.T(spec.whatEN, spec.whatRU), label, quoteCloud(snap.currentVersion), quoteCloud(version), i18n.T(impactEN, impactRU),
		),
		"warning": strings.Join(warnings, "; "),
		"preview": will,
	}

	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		root, rooted := s.stateDir()
		if !rooted {
			return errResult(errNoStateDir()), true
		}
		eng, engErr := s.engineOfProjectCall(ctx, args)
		if engErr != nil || eng == nil {
			if engErr == nil {
				engErr = clierrors.ProjectRequired()
			}
			return errResult(engErr), true
		}
		now := clock.Now()
		rec := k8sUpgradeReceipt{
			ID:             newK8sUpgradeReceiptID(),
			Tool:           spec.tool,
			ResourceID:     id,
			ProjectID:      firstNonEmptyStr(callProject(ctx), snap.projectID, eng.Config.ProjectID),
			FromVersion:    snap.currentVersion,
			TargetVersion:  version,
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			State:          k8sUpgradeReceiptPending,
			StartedAt:      now,
			UpdatedAt:      now,
		}
		if err := saveK8sUpgradeReceipt(root, rec); err != nil {
			return errResult(s.intentWriteError(spec.tool, err)), true
		}

		var op *mk8s.Operation
		var callErr error
		if spec.isPool {
			op, callErr = cli.UpgradeNodePool(ctx, id, version)
		} else {
			op, callErr = cli.UpgradeCluster(ctx, id, version)
		}
		if callErr != nil || op == nil || op.ID == "" {
			if callErr != nil && definiteRefusal(callErr) {
				removeK8sUpgradeReceipt(root, spec.tool, id)
				return errResult(callErr), true
			}
			cause := callErr
			if cause == nil {
				cause = noID("operation")
			}
			return s.k8sUpgradeAmbiguous(ctx, cli, root, spec, id, version, rec, cause)
		}

		rec.State = k8sUpgradeReceiptAccepted
		rec.OperationID = op.ID
		rec.UpdatedAt = clock.Now()
		_ = saveK8sUpgradeReceipt(root, rec)

		ans := k8sUpgradeAnswer(spec, snap, "upgrading", version)
		ans["operation_id"] = op.ID
		m, werr := waitForOpJSON(ctx, upgradeWait, func(ctx context.Context) (map[string]any, error) {
			o, err := cli.GetOperation(ctx, op.ID)
			if err != nil {
				return nil, err
			}
			return opToMap(o), nil
		})
		if errors.Is(werr, context.Canceled) {
			return errAnswer(werr, ans), true
		}
		if werr == nil && m != nil {
			if msg, code, failed := opFailure(m["error"]); failed {
				removeK8sUpgradeReceipt(root, spec.tool, id)
				return k8sUpgradeRefuseOperationFailed(spec, id, op.ID, snap.status, msg, code)
			}
			if done, _ := m["done"].(bool); done {
				after, aerr := readK8sUpgradeSnapshotFresh(ctx, cli, spec, id)
				if aerr == nil {
					if after.status == poolRunning && after.currentVersion == version {
						removeK8sUpgradeReceipt(root, spec.tool, id)
						doneAns := k8sUpgradeAnswer(spec, after, "upgraded", version)
						doneAns["operation_id"] = op.ID
						return toJSON(doneAns), false
					}
					if isUpgradeRollbackOrCancelled(after.phase) || after.status == poolError || (after.status == poolRunning && after.currentVersion != "" && after.currentVersion != version) {
						removeK8sUpgradeReceipt(root, spec.tool, id)
						if isUpgradeRollbackOrCancelled(after.phase) {
							return k8sUpgradeRefusePhase(spec, after, op.ID)
						}
						afterLabel := id
						if after.name != "" {
							afterLabel = fmt.Sprintf("%s (%s)", quoteCloud(after.name), id)
						}
						return errAnswer(clierrors.New(clierrors.CodeAPIError,
							i18n.Tf("upgrade operation %s finished, but %s %s is in status %s at version %s instead of %s",
								"операция обновления %s завершилась, но %s %s в состоянии %s на версии %s вместо %s",
								quoteCloud(op.ID), i18n.T(spec.whatEN, spec.whatRU), afterLabel, quoteCloud(after.status), quoteCloud(after.currentVersion), quoteCloud(version)),
							k8sUpgradeReadHint(spec)), map[string]any{
							spec.idArg:     id,
							"operation_id": op.ID,
							"state":        after.status,
							"version":      after.currentVersion,
						}), true
					}
				}
				ans["next"] = fmt.Sprintf("Upgrade operation %s reported done; confirm version with %s %s=%s.", quoteCloud(op.ID), spec.readTool, spec.idArg, id)
				nextStep(ans, spec.readTool, map[string]any{spec.idArg: id})
				return toJSON(ans), false
			}
		}
		ans["next"] = fmt.Sprintf("k8s_operation operation_id=%s shows when the upgrade ends", quoteCloud(op.ID))
		nextStep(ans, "k8s_operation", map[string]any{"operation_id": op.ID, "wait_seconds": opWaitMaxSeconds})
		return toJSON(ans), false
	}}, nil
}

func (s *Registry) k8sUpgradeAmbiguous(ctx context.Context, cli *mk8s.Client, root string, spec k8sUpgradeTarget, id, version string, rec k8sUpgradeReceipt, cause error) (string, bool) {
	if ctx.Err() == nil {
		if nowSnap, err := readK8sUpgradeSnapshotFresh(ctx, cli, spec, id); err == nil {
			if nowSnap.status == poolRunning && nowSnap.currentVersion == version {
				removeK8sUpgradeReceipt(root, spec.tool, id)
				return toJSON(k8sUpgradeAnswer(spec, nowSnap, "upgraded", version)), false
			}
			if nowSnap.status == k8sStatusUpgrading {
				if isUpgradeRollbackOrCancelled(nowSnap.phase) {
					removeK8sUpgradeReceipt(root, spec.tool, id)
					return k8sUpgradeRefusePhase(spec, nowSnap, "")
				}
				if nowSnap.desiredVersion == "" || nowSnap.desiredVersion == version {
					rec.State = k8sUpgradeReceiptAccepted
					rec.UpdatedAt = clock.Now()
					_ = saveK8sUpgradeReceipt(root, rec)
					ans := k8sUpgradeAnswer(spec, nowSnap, "upgrading", version)
					ans["next"] = fmt.Sprintf("%s %s=%s shows the upgrade progress (%s).", spec.readTool, spec.idArg, id, quoteCloud(nowSnap.status))
					nextStep(ans, spec.readTool, map[string]any{spec.idArg: id})
					return toJSON(ans), false
				}
			}
			if isUpgradeRollbackOrCancelled(nowSnap.phase) {
				removeK8sUpgradeReceipt(root, spec.tool, id)
				return k8sUpgradeRefusePhase(spec, nowSnap, "")
			}
		}
	}
	rec.State = k8sUpgradeReceiptUnknown
	rec.UpdatedAt = clock.Now()
	rec.LastHTTPStatus = apiStatus(cause)
	rec.LastError = cause.Error()
	_ = saveK8sUpgradeReceipt(root, rec)
	return errAnswer(cause, map[string]any{
		spec.idArg:  id,
		"version":   version,
		"outcome":   "unknown",
		"read_tool": spec.readTool,
	}), true
}
