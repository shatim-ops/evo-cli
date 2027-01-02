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
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// networkVisibilityWindow is the conservative minimum wait after an
// interrupted network create before an empty list read may issue a one-use
// retry confirmation, pending live platform measurements.
const networkVisibilityWindow = 60 * time.Second

func networkCreate(tool string) bool {
	return decls[tool].NetworkCreate
}

func observedDNSRecord(ctx context.Context, r *Registry, in intent.Intent) (map[string]any, bool) {
	id, ok := strings.CutPrefix(in.Target, "zone_id=")
	if !ok || id == "" || !strings.Contains(in.Name, "\x00") {
		return nil, false
	}
	row, err := r.listedDNSRecord(ctx, id, in.Name)
	return row, err == nil && (row == nil || stringArg(row, "id") != "")
}

type networkListErrKey struct{}

type networkListErrSlot struct {
	reason string
}

func networkListRows(ctx context.Context, r *Registry, tool string, args map[string]any) []map[string]any {
	c := decls[tool].Created
	list, _ := r.Lookup(c.list)
	text, failed := list.Handler(ctx, args)
	if failed {
		if slot, ok := ctx.Value(networkListErrKey{}).(*networkListErrSlot); ok && slot != nil {
			slot.reason = answerReason(text)
		}
		return nil
	}
	var result map[string]json.RawMessage
	var rows []map[string]any
	if json.Unmarshal([]byte(text), &result) != nil || json.Unmarshal(result[c.field], &rows) != nil {
		return nil
	}
	return rows
}

func observedVPCRoute(ctx context.Context, r *Registry, in intent.Intent) (map[string]any, bool) {
	parent, ok := strings.CutPrefix(in.Target, "vpc_id=")
	if !ok || parent == "" || in.Name == "" {
		return nil, false
	}
	rows := networkListRows(ctx, r, in.Tool, map[string]any{"vpc_id": parent})
	var match map[string]any
	for _, row := range rows {
		subnet := stringArg(row, "subnet")
		if statusGone(madeState(row)) {
			continue
		}
		if subnet == "" {
			return nil, false
		}
		if subnet != in.Name {
			continue
		}
		id := stringArg(row, "id")
		if id == "" || match != nil {
			return nil, false
		}
		match = row
	}
	return match, rows != nil
}

func observedGateway(ctx context.Context, r *Registry, in intent.Intent) (map[string]any, bool) {
	zone, ok := strings.CutPrefix(in.Target, "availability_zone_id=")
	if !ok || zone == "" || in.Name == "" {
		return nil, false
	}
	rows := networkListRows(ctx, r, in.Tool, nil)
	matches, err := matchingSNAT(rows, in.Name, zone)
	if err != nil || len(matches) > 1 || rows == nil {
		return nil, false
	}
	if len(matches) == 0 {
		return nil, true
	}
	return matches[0], true
}

// Older records can omit the DNS record type, route destination or gateway
// zone. They can block a new send but cannot prove that the resource exists.
// For SNAT, an old receipt without a zone still guards its own name without
// blocking unrelated gateways in explicit zones.
func networkTargetsOverlap(tool, name, target, oldName, oldTarget string) bool {
	target = canonicalNetworkTarget(target)
	oldTarget = canonicalNetworkTarget(oldTarget)
	if tool == "snat_create" {
		return (name != "" && name == oldName) || (target != "" && oldTarget != "" && target == oldTarget)
	}
	if target != oldTarget {
		return false
	}
	if tool == "dns_record_create" && !strings.Contains(oldName, "\x00") {
		// Only the zone's actual domain can disambiguate an old owner,
		// including the apex of a single-label domain.
		return true
	}
	return name == oldName || oldName == ""
}

// settleObservedIntent publishes retry evidence before closing a recovered
// create. A failed publication must leave the original intent open.
func (r *Registry) settleObservedIntent(ctx context.Context, in intent.Intent, id string, row map[string]any, eng *engine.Engine) bool {
	if in.Tool == "snat_create" {
		project := projectscope.Canonical(in.ProjectID)
		if project == "" {
			return false
		}
		if eng != nil && eng.Config.ProjectID != "" && project != projectscope.Canonical(eng.Config.ProjectID) {
			return false
		}
		mc := networkReceipt(in)
		mc.ProjectID = project
		if mc.Key == nil && eng != nil {
			mc.Key = eng.Maker()
		}
		if mc.KeyFingerprint == "" && eng != nil {
			mc.KeyFingerprint = makerFingerprint(eng)
		}
		if mc.StartedAt.IsZero() {
			mc.StartedAt = clock.Now()
		}
		if !r.recordGatewayReady(ctx, mc, row, eng) {
			return false
		}
	}
	out := settledOutcome(in, id)
	if out.Result == history.Found {
		if card := decls[in.Tool].RepeatCard; card != nil && (in.MadeFingerprint != "" || in.Print != "" && in.KeyFingerprint != "") {
			root, ok := r.stateDir()
			mc := madeFromIntent(in, id)
			if !ok || mc.ID == "" || !r.admitRecordProject(in.ProjectID) || eng == nil || !in.SameMaker(eng.Maker(), makerFingerprint(eng)) {
				return false
			}
			mc.Next, mc.NextArgs = card.listTool, listByIDArgs(mc.ID)
			if in.MadeFingerprint == "" {
				// An older intent has only a salted print. Keep it as an
				// unversioned receipt for conservative matching by scope.
				mc.ArgsVersion = 0
				key := madeFingerprintKey(in.Print)
				if key == "" || !r.saveMade(ctx, MadeDir(root), key, mc, eng) {
					return false
				}
			} else if !r.publishMade(ctx, MadeDir(root), mc, eng, false) {
				return false
			}
		}
		return intent.CloseWithDurableJournal(in, out) == nil
	}
	if intent.Close(in, out) != nil {
		return false
	}
	if out.Result == history.Deleted {
		r.forgetObservedDelete(in, eng)
	}
	return true
}

func (r *Registry) observeNetwork(ctx context.Context, in intent.Intent, active string) (id string, row map[string]any, complete bool) {
	if in.ProjectID != "" && active != "" && projectscope.Canonical(in.ProjectID) != projectscope.Canonical(active) {
		return "", nil, false
	}
	observe := everySendIsAChange[in.Tool].observe
	if observe == nil {
		return "", nil, false
	}
	if active != "" {
		ctx = withCallProject(ctx, active)
	}
	row, complete = observe(pager.InventoryRead(ctx), r, in)
	if !complete {
		return "", nil, false
	}
	id = stringArg(row, "id")
	if row != nil && id == "" {
		return "", nil, false
	}
	if in.AcceptedID != "" && id != "" && !sameResourceID(id, in.AcceptedID) {
		return "", nil, false
	}
	return id, row, true
}

func visibilityAnchor(in intent.Intent) time.Time {
	var anchor time.Time
	if in.Ended && !in.EndedAt.IsZero() {
		anchor = in.EndedAt
	}
	if in.ObservedAt.After(anchor) {
		anchor = in.ObservedAt
	}
	if anchor.IsZero() {
		// Without a trustworthy completion timestamp (EndedAt) or a durable
		// post-termination observation (ObservedAt), never fall back to an
		// old StartedAt/SentAt — start a full visibility window from the first
		// safe observation.
		return time.Time{}
	}
	if in.SentAt.After(anchor) {
		anchor = in.SentAt
	}
	if in.StartedAt.After(anchor) {
		anchor = in.StartedAt
	}
	return anchor
}

type legacyVisibilityObservation struct {
	Scope      string    `json:"scope"`
	ObservedAt time.Time `json:"observed_at"`
}

// openVisibilityDir opens <state>/intents/visibility confined to the state
// directory and rejects symlinks or reparse points on the data, intents, or
// visibility directory components (R-67).
func openVisibilityDir(intentsDir string) (*os.Root, error) {
	intentsRoot, err := intent.OpenIntentsRoot(intentsDir)
	if err != nil {
		return nil, err
	}
	defer intentsRoot.Close()
	const visName = "visibility"
	return intent.OpenPrivateSubdir(intentsRoot, filepath.Join(filepath.Clean(intentsDir), visName), visName)
}

var (
	// madeSyncFile and madeSyncDir default to fsync on the temp file and
	// directory when persisting made/ create receipts; tests may override them
	// to inject EIO failures deterministically.
	madeSyncFile = func(f *os.File) error { return f.Sync() }
	madeSyncDir  = config.SyncDir
)

func writeFileAtomicInRoot(dir *os.Root, name string, data []byte) error {
	return writeFileAtomicInRootSync(dir, "", name, data, false)
}

func writeFileAtomicDurableInRoot(dir *os.Root, dirPath, name string, data []byte) error {
	return writeFileAtomicInRootSync(dir, dirPath, name, data, true)
}

func writeFileAtomicInRootSync(dir *os.Root, dirPath, name string, data []byte, durable bool) error {
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	tmpName := "." + name + "." + hex.EncodeToString(suffix[:]) + ".tmp"
	f, err := config.CreatePrivateFileInRoot(dir, tmpName)
	if err != nil {
		return err
	}
	defer dir.Remove(tmpName)
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if durable {
		syncFile := madeSyncFile
		if syncFile == nil {
			syncFile = func(f *os.File) error { return f.Sync() }
		}
		if err := syncFile(f); err != nil {
			f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := config.YieldingToReaders(func() error {
		return dir.Rename(tmpName, name)
	}); err != nil {
		return err
	}
	if durable && dirPath != "" {
		syncDir := madeSyncDir
		if syncDir == nil {
			syncDir = config.SyncDir
		}
		if err := syncDir(dirPath); err != nil {
			return err
		}
	}
	return nil
}

// openExistingVisibilityDir opens an existing <state>/intents/visibility
// directory confined to the state directory without creating or modifying any
// directory or file, rejecting symlinks or non-directory components (R-67).
func openExistingVisibilityDir(intentsDir string) (*os.Root, error) {
	intentsRoot, err := intent.OpenExistingIntentsRoot(intentsDir)
	if err != nil {
		return nil, err
	}
	defer intentsRoot.Close()
	const visName = "visibility"
	info, err := intentsRoot.Lstat(visName)
	if err != nil {
		return nil, err
	}
	if info.Mode().Type() != fs.ModeDir {
		return nil, &os.PathError{Op: "open", Path: filepath.Join(filepath.Clean(intentsDir), visName), Err: os.ErrInvalid}
	}
	return intentsRoot.OpenRoot(visName)
}

func (g *networkReservation) legacyVisibilityScope(in intent.Intent, fingerprint string) (scopeHex, fileName string, err error) {
	if len(g.dirs) == 0 || g.dirs[0] == "" {
		return "", "", os.ErrInvalid
	}
	var serviceAccount string
	if g.engine != nil && g.engine.Maker() != nil {
		serviceAccount = g.engine.Maker().ServiceAccountID
	}
	scopeBytes, err := json.Marshal([]string{
		g.project,
		serviceAccount,
		fingerprint,
		g.tool,
		canonicalNetworkTarget(g.target),
		filepath.Clean(in.Dir),
		in.ID,
	})
	if err != nil {
		return "", "", err
	}
	sum := sha256.Sum256(scopeBytes)
	scopeHex = hex.EncodeToString(sum[:])
	return scopeHex, scopeHex[:24] + ".json", nil
}

func readLegacyVisibilityInRoot(visRoot *os.Root, fileName, scopeHex string) (time.Time, bool, error) {
	info, err := visRoot.Lstat(fileName)
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, err
	}
	if !info.Mode().IsRegular() {
		return time.Time{}, false, &os.PathError{Op: "open", Path: fileName, Err: os.ErrInvalid}
	}
	data, err := visRoot.ReadFile(fileName)
	if err != nil {
		return time.Time{}, false, err
	}
	var obs legacyVisibilityObservation
	if json.Unmarshal(data, &obs) == nil && obs.Scope == scopeHex && !obs.ObservedAt.IsZero() {
		return obs.ObservedAt, true, nil
	}
	return time.Time{}, false, nil
}

// readLegacyVisibilityAnchor reads an existing scoped observation for a
// projectless historical receipt from intents/visibility without creating or
// modifying any directory or file.
func (g *networkReservation) readLegacyVisibilityAnchor(in intent.Intent, fingerprint string) (time.Time, error) {
	if anchor := visibilityAnchor(in); !anchor.IsZero() {
		return anchor, nil
	}
	scopeHex, fileName, err := g.legacyVisibilityScope(in, fingerprint)
	if err != nil {
		return time.Time{}, err
	}
	visRoot, err := openExistingVisibilityDir(g.dirs[0])
	if errors.Is(err, os.ErrNotExist) {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, err
	}
	defer visRoot.Close()
	observedAt, ok, err := readLegacyVisibilityInRoot(visRoot, fileName, scopeHex)
	if err != nil || !ok {
		return time.Time{}, err
	}
	in.ObservedAt = observedAt
	return visibilityAnchor(in), nil
}

// ensureLegacyVisibilityAnchor persists the first post-termination observation
// of a projectless historical receipt inside a scoped file under intents/visibility
// so the original receipt remains byte-for-byte untouched while the visibility
// window still progresses across process restarts.
func (g *networkReservation) ensureLegacyVisibilityAnchor(in intent.Intent, fingerprint string, now time.Time) (time.Time, error) {
	if anchor := visibilityAnchor(in); !anchor.IsZero() {
		return anchor, nil
	}
	scopeHex, fileName, err := g.legacyVisibilityScope(in, fingerprint)
	if err != nil {
		return time.Time{}, err
	}
	visRoot, err := openVisibilityDir(g.dirs[0])
	if err != nil {
		return time.Time{}, err
	}
	defer visRoot.Close()
	observedAt, ok, err := readLegacyVisibilityInRoot(visRoot, fileName, scopeHex)
	if err != nil {
		return time.Time{}, err
	}
	if ok {
		in.ObservedAt = observedAt
		return visibilityAnchor(in), nil
	}
	data, err := json.Marshal(legacyVisibilityObservation{Scope: scopeHex, ObservedAt: now})
	if err != nil {
		return time.Time{}, err
	}
	if err := writeFileAtomicInRoot(visRoot, fileName, data); err != nil {
		return time.Time{}, err
	}
	in.ObservedAt = now
	return visibilityAnchor(in), nil
}

func networkReceiptReadError(err error) string {
	return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
		i18n.T("Could not check earlier network requests.", "Не удалось проверить предыдущие сетевые запросы."),
		i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."), err))
}

func networkVisibilityStorageError(err error) string {
	return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
		i18n.T("Could not record local state for an earlier network request.",
			"Не удалось сохранить локальное состояние для предыдущего сетевого запроса."),
		i18n.T("Check access to the state directory before retrying.",
			"Проверьте доступ к каталогу состояния перед повтором."), err))
}

func networkVisibilityWaitAt(anchor, now time.Time) int {
	if anchor.IsZero() {
		return int((networkVisibilityWindow + time.Second - 1) / time.Second)
	}
	elapsed := now.Sub(anchor)
	if elapsed < 0 {
		elapsed = 0
	}
	if elapsed >= networkVisibilityWindow {
		return 0
	}
	remaining := networkVisibilityWindow - elapsed
	seconds := int((remaining + time.Second - 1) / time.Second)
	if seconds < 1 {
		return 1
	}
	return seconds
}

func networkVisibilityWaitAnswer(read string, waitSeconds int) string {
	return toJSON(map[string]any{
		"status": "confirmation_required",
		"reason": clierrors.CodeConfirmationRequired,
		"message": i18n.Tf(
			"An earlier request may have been accepted and its result may not be listed yet. The cloud visibility window has not elapsed yet: wait %d s and check %s before requesting a new confirmation.",
			"Предыдущий запрос мог быть принят, а ресурс мог ещё не появиться в списке. Окно видимости облака ещё не истекло: подождите %d с и перепроверьте %s перед новым запросом согласия.",
			waitSeconds, read,
		),
		"interrupted": map[string]any{
			"read_tool":    read,
			"wait_seconds": waitSeconds,
		},
	})
}

func networkVisibilityRecheckAnswer(read string) string {
	return toJSON(map[string]any{
		"status": "confirmation_required",
		"reason": clierrors.CodeConfirmationRequired,
		"message": i18n.Tf(
			"An earlier request may have been accepted and its result may not be listed yet. The list check started before the cloud visibility window elapsed: check %s again before requesting a new confirmation.",
			"Предыдущий запрос мог быть принят, а ресурс мог ещё не появиться в списке. Проверка списка началась до истечения окна видимости облака: перепроверьте %s перед новым запросом согласия.",
			read,
		),
		"interrupted": map[string]any{
			"read_tool": read,
		},
	})
}

func networkListUnverifiedAnswer(read string) string {
	return toJSON(map[string]any{
		"status": "confirmation_required",
		"reason": clierrors.CodeConfirmationRequired,
		"message": i18n.Tf(
			"An earlier request may have been accepted, and the resource list could not be read completely to verify that it is absent. Check %s when it is available before requesting a new confirmation.",
			"Предыдущий запрос мог быть принят, но не удалось полностью прочитать список ресурсов и убедиться в отсутствии ресурса. Проверьте %s, когда список станет доступен, перед новым запросом согласия.",
			read,
		),
		"interrupted": map[string]any{
			"read_tool": read,
		},
	})
}

func canonicalNetworkTarget(target string) string {
	arg, id, ok := strings.Cut(target, "=")
	if !ok {
		return target
	}
	return arg + "=" + projectscope.Canonical(id)
}

type networkReservation struct {
	lock                        *os.File
	readOnly                    bool
	dryRun                      bool
	dirs                        []string
	project, tool, name, target string
	engine                      *engine.Engine
	sources                     []intent.Intent
	receipts                    []string
	retries                     *retryDecisions
	claimedBinding              [32]byte
	claimedToken                string
}

func isSymlinkBoundary(intentsDir string) bool {
	intentsDir = filepath.Clean(intentsDir)
	for _, p := range []string{filepath.Dir(intentsDir), intentsDir} {
		if info, err := os.Lstat(p); err == nil && info.Mode()&os.ModeSymlink != 0 {
			return true
		}
	}
	return false
}

// verifyNetworkStateBoundary rejects symlinks, reparse points, or non-directory
// entries on existing dataDir, intents, or visibility components before
// LockCreate creates any create-*.lock file inside intents.
func verifyNetworkStateBoundary(intentsDir string) error {
	visRoot, err := openExistingVisibilityDir(intentsDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	return visRoot.Close()
}

func (r *Registry) reserveNetwork(ctx context.Context, tool string, args map[string]any) (*networkReservation, error) {
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil {
		return nil, err
	}
	if eng == nil || decls[tool].Project && eng.Config.ProjectID == "" {
		return nil, clierrors.ProjectRequired()
	}
	name, target, err := r.resourceOf(ctx, tool, args)
	if err != nil {
		return nil, err
	}
	root, ok := r.stateDir()
	if !ok {
		return nil, errNoStateDir()
	}
	project := projectscope.Canonical(eng.Config.ProjectID)
	intentsDir := intent.Dir(root)
	if err := verifyNetworkStateBoundary(intentsDir); err != nil {
		return nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not lock the state directory for this creation.", "Не удалось заблокировать каталог состояния для создания ресурса."),
			i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."), err)
	}
	// A gateway occupies both a name and a zone. Even renamed retries
	// share the project's lock through the durable sent mark.
	lock, err := intent.LockCreate(ctx, intentsDir, networkLockScope(tool, project, target))
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not lock the state directory for this creation.", "Не удалось заблокировать каталог состояния для создания ресурса."),
			i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."), err)
	}
	forgetPending(ctx)
	return &networkReservation{lock: lock, dirs: intent.Dirs(root), project: project, tool: tool, name: name, target: target, engine: eng}, nil
}

// reserveNetworkReadOnly builds a lock-free reservation for read-only previews
// (CLI --dry-run, CLI without --yes, and MCP without confirmed=true) so
// interrupted network creates, active create receipts, and visibility windows
// are reported without creating lock files or mutating local receipts on disk.
func (r *Registry) reserveNetworkReadOnly(ctx context.Context, tool string, args map[string]any, dryRun bool) (*networkReservation, error) {
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil {
		if dryRun {
			return nil, nil
		}
		return nil, err
	}
	if eng == nil || decls[tool].Project && eng.Config.ProjectID == "" {
		if dryRun {
			return nil, nil
		}
		return nil, clierrors.ProjectRequired()
	}
	name, target, err := r.resourceOf(ctx, tool, args)
	if err != nil {
		if dryRun {
			return nil, nil
		}
		return nil, err
	}
	root, ok := r.stateDir()
	if !ok {
		if dryRun {
			return nil, nil
		}
		return nil, errNoStateDir()
	}
	intentsDir := intent.Dir(root)
	if !dryRun {
		if err := verifyNetworkStateBoundary(intentsDir); err != nil {
			return nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
				i18n.T("Could not lock the state directory for this creation.", "Не удалось заблокировать каталог состояния для создания ресурса."),
				i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."), err)
		}
	}
	project := projectscope.Canonical(eng.Config.ProjectID)
	return &networkReservation{
		readOnly: true,
		dryRun:   dryRun,
		dirs:     intent.Dirs(root),
		project:  project,
		tool:     tool,
		name:     name,
		target:   target,
		engine:   eng,
	}, nil
}

func networkLockScope(tool, project, target string) string {
	scope := tool + "\x00" + project
	if tool != "snat_create" {
		scope += "\x00" + target
	}
	return scope
}

func (g *networkReservation) release() {
	if g.retries != nil && g.claimedToken != "" {
		g.retries.unclaim(g.claimedBinding, g.claimedToken)
		g.claimedToken = ""
	}
	if g.lock != nil {
		g.lock.Close()
		g.lock = nil
	}
}

// A fresh decision replaces earlier sends only when its own durable sent
// mark exists. A refused plan, failed mark or process exit preserves them.
func (g *networkReservation) sent() {
	if g.retries != nil && g.claimedToken != "" {
		g.retries.commit(g.claimedBinding, g.claimedToken)
		g.claimedToken = ""
	}
	for _, in := range g.sources {
		intent.Close(in, history.Outcome{Result: history.Unknown})
	}
	g.sources = nil
	for _, file := range g.receipts {
		forgetMadeOf(g.dirs[0], file)
	}
	g.receipts = nil
	g.release()
}

func (g *networkReservation) review(ctx context.Context, r *Registry, args map[string]any, token string, confirmed bool, preview Handler) string {
	root, _ := r.stateDir()
	if err := verifyNetworkReceiptSubdirs(intent.Dir(root), g.dryRun); err != nil {
		return networkReceiptReadError(err)
	}
	canon := r.canonArgs(g.tool, args)
	fingerprint := makerFingerprint(g.engine)
	proven, byID := targetOfCall(ctx, g.tool)
	var ids []string
	var observed, exactID string
	var waitAnchors []time.Time
	var unverified bool
	var receiptReadErr error
	for _, dir := range g.dirs {
		// Projectless receipts are consulted locally only for the parent ID
		// supplied by this call, and for SNAT whose availability zone is a
		// shared catalogue rather than a project-owned target. They never
		// supply arguments for a cloud read.
		records, err := intent.ReadRecordsContext(ctx, dir, func(p string) bool {
			return projectscope.Canonical(p) == g.project || p == "" && (!r.projectBound || g.tool == "snat_create" || byID && proven.matches(g.target))
		})
		if err != nil {
			if !errors.Is(err, intent.ErrReceiptRead) {
				if g.dryRun && !isSymlinkBoundary(dir) {
					continue
				}
				return networkReceiptReadError(err)
			}
			if receiptReadErr == nil {
				receiptReadErr = err
			}
		}
		for _, in := range records {
			if in.Tool != g.tool || !networkTargetsOverlap(g.tool, g.name, g.target, in.Name, in.Target) {
				continue
			}
			if g.tool == "dns_record_create" && in.Name != "" && !strings.Contains(in.Name, "\x00") && !r.legacyDNSNameMatches(ctx, args, in.Name, g.name) {
				continue
			}
			active := in.InFlight()
			if in.Counts && !in.Sent && !in.Held && !active && !in.Ended && !in.VerificationPending && in.AcceptedID == "" && in.AcceptedOperation == "" {
				continue
			}
			legacy := in.ProjectID == ""
			if !networkReceipt(in).receiptOwner(ctx, g.engine, g.project) {
				return safeRetryStop(false)
			}
			if active || in.Held {
				return safeRetryStop(true)
			}
			if r.projectBound && g.tool == "snat_create" && legacy {
				return safeRetryStop(false)
			}
			full := in.Target != "" && in.Name != "" && (g.tool != "dns_record_create" || strings.Contains(in.Name, "\x00"))
			if !full && !in.SameCall(canon) {
				return safeRetryStop(false)
			}
			in.Target = canonicalNetworkTarget(in.Target)
			if legacy && (full && (in.Name != g.name || in.Target != g.target) ||
				classifySet(in.Parties, r.partiesOf(ctx, g.tool, args), nil) != Desired) {
				return safeRetryStop(false)
			}
			if legacy {
				ids = append(ids, in.Dir+"\x00"+in.ID)
				readStarted := clock.Now()
				var anchor time.Time
				var err error
				if g.readOnly {
					anchor, err = g.readLegacyVisibilityAnchor(in, fingerprint)
				} else {
					anchor, err = g.ensureLegacyVisibilityAnchor(in, fingerprint, readStarted)
				}
				if err != nil {
					return networkVisibilityStorageError(err)
				}
				// Read strictly using the verified scope of this call; never supply
				// cloud read arguments from a projectless historical receipt.
				probe := intent.Intent{Tool: g.tool, Name: g.name, Target: g.target, ProjectID: g.project}
				id, _, complete := r.observeNetwork(ctx, probe, g.project)
				if id != "" {
					observed = id
					exactID = id
					continue
				}
				if !complete {
					unverified = true
				}
				if networkVisibilityWaitAt(anchor, readStarted) > 0 {
					waitAnchors = append(waitAnchors, anchor)
				}
				continue
			}
			var readStarted time.Time
			var anchor time.Time
			if in.AcceptedID == "" && in.AcceptedOperation == "" {
				readStarted = clock.Now()
				anchor = visibilityAnchor(in)
				if anchor.IsZero() && !g.readOnly {
					updated, err := intent.MarkObserved(in, readStarted)
					if errors.Is(err, config.ErrLocked) {
						return safeRetryStop(true)
					}
					if errors.Is(err, os.ErrNotExist) {
						continue
					}
					if err != nil {
						return networkVisibilityStorageError(err)
					}
					in = updated
					in.Target = canonicalNetworkTarget(in.Target)
					if in.Held {
						return safeRetryStop(true)
					}
					full = in.Target != "" && in.Name != "" && (g.tool != "dns_record_create" || strings.Contains(in.Name, "\x00"))
					anchor = visibilityAnchor(in)
				}
			}
			ids = append(ids, in.Dir+"\x00"+in.ID)
			if !full {
				in.Name, in.Target = g.name, g.target
			}
			var id string
			var row map[string]any
			if in.AcceptedID != "" || in.AcceptedOperation != "" {
				mc := networkReceipt(in)
				var progress string
				var absent bool
				progress, row, absent = r.acceptedNetworkStop(ctx, args, mc, g.engine, false, nil)
				if progress != "" {
					return progress
				}
				id = stringArg(row, "id")
				if id == "" && !absent {
					unverified = true
				}
			} else {
				var complete bool
				id, row, complete = r.observeNetwork(ctx, in, g.project)
				if id == "" {
					if !complete {
						unverified = true
					}
					if networkVisibilityWaitAt(anchor, readStarted) > 0 {
						waitAnchors = append(waitAnchors, anchor)
					}
				}
			}
			if id != "" {
				if !g.readOnly {
					if !r.settleObservedIntent(ctx, in, id, row, g.engine) {
						return g.observedAnswer(id, in.Name == g.name && in.Target == g.target)
					}
					forgetPending(ctx)
				}
				observed = id
				if in.Name == g.name && in.Target == g.target {
					exactID = id
				}
				continue
			}
			g.sources = append(g.sources, in)
		}
	}
	if observed != "" {
		return g.observedAnswer(firstNonEmptyStr(exactID, observed), exactID != "")
	}
	answer, receipts, madeUnverified := g.reviewMade(ctx, r, args)
	if answer != "" {
		return answer
	}
	if madeUnverified {
		unverified = true
	}
	ids = append(ids, receipts...)
	if len(ids) == 0 {
		if receiptReadErr != nil {
			return networkReceiptReadError(receiptReadErr)
		}
		if token != "" {
			return safeRetryStop(false)
		}
		return ""
	}
	read := everySendIsAChange[g.tool].read
	if len(waitAnchors) > 0 {
		// The decision that this list read started too early stays anchored to
		// readStarted above; the reported remaining wait reflects the current
		// time once the list read finishes.
		now := clock.Now()
		waitSeconds := 0
		for _, anchor := range waitAnchors {
			waitSeconds = max(waitSeconds, networkVisibilityWaitAt(anchor, now))
		}
		if waitSeconds > 0 {
			return networkVisibilityWaitAnswer(read, waitSeconds)
		}
		if receiptReadErr != nil {
			return networkReceiptReadError(receiptReadErr)
		}
		if unverified {
			return networkListUnverifiedAnswer(read)
		}
		return networkVisibilityRecheckAnswer(read)
	}
	if receiptReadErr != nil {
		return networkReceiptReadError(receiptReadErr)
	}
	if unverified {
		return networkListUnverifiedAnswer(read)
	}
	binding := retryDecisionBinding(g.project, fingerprint, g.tool, g.name, g.target, canon, ids)
	if confirmed && token != "" && r.retries.claim(binding, token) {
		g.retries = &r.retries
		g.claimedBinding = binding
		g.claimedToken = token
		return ""
	}
	if err := r.checkWritableForConsent(ctx, g.tool); err != nil {
		return errResult(err)
	}
	text, _ := preview(ctx, withoutConsent(args))
	if answerStatus(text) != "confirmation_required" {
		return text
	}
	out := map[string]any{}
	if json.Unmarshal([]byte(text), &out) != nil || out == nil {
		return text
	}
	if out["preview"] == nil && out["will_create"] == nil {
		return text
	}
	fresh := r.retries.issue(binding)
	check := networkReadHint(ctx, read, args)
	warning := i18n.Tf("The request may have been accepted and its result may not be listed yet. An empty list immediately after an interruption does not prove that the cloud rejected the request. Check %s. Never pass retry_confirmation without the person's new explicit approval for a second send.", "Запрос мог быть принят, а ресурс мог ещё не появиться в списке. Пустой список сразу после обрыва не доказывает, что облако отклонило запрос. Проверьте %s. Передавайте retry_confirmation только с новым явным согласием человека на повторную отправку.", check)
	if !everySendIsAChange[g.tool].notBilled {
		warning += i18n.T(" A second resource may be billed.", " Второй ресурс может быть платным.")
	}
	out["reason"] = clierrors.CodeConfirmationRequired
	out["message"] = warning
	out["interrupted"] = map[string]any{"read_tool": read, "retry_confirmation": fresh}
	return toJSON(out)
}

func (g *networkReservation) observedAnswer(id string, exact bool) string {
	fields := map[string]any{"existing_id": id}
	if exact {
		fields[decls[g.tool].Created.lostField()] = id
	}
	return errAnswer(clierrors.New(clierrors.CodeUsage,
		i18n.T("The network resource already exists.", "Сетевой ресурс уже существует."),
		i18n.T("Check the existing resource before making another change.", "Проверьте существующий ресурс перед новым изменением.")), fields)
}

// Link to the exact parent used for the list read, on the caller's surface.
func networkReadHint(ctx context.Context, read string, args map[string]any) string {
	var key string
	switch read {
	case "dns_records":
		key = "zone_id"
	case "vpc_routes":
		key = "vpc_id"
	default:
		return read
	}
	id := stringArg(args, key)
	if !isUUID(id) {
		return read
	}
	if callerOf(ctx) != nil {
		return cliCommand(read) + " " + id
	}
	return read + " " + key + "=" + id
}
