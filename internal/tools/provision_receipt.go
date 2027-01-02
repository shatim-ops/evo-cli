// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func recordProvisionAccess(ctx context.Context, eng *engine.Engine, project, name, id string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteVMAccess(id, project, name, intentID, eng.Maker())
		return nil
	})
}

func recordDeployAccess(ctx context.Context, eng *engine.Engine, project, name, planID, id, description string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteDeployVMAccess(id, project, name, planID, intentID, description, eng.Maker())
		return nil
	})
}

func recordDeployAttempt(ctx context.Context, eng *engine.Engine, project, name, planID, description string) error {
	var intentID string
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c.hasOpen {
		intentID = c.open.ID
	}
	return state.Update(state.DefaultPath(eng.StateDir), stateLockWait, func(sf *state.File) error {
		sf.NoteDeployAttempt(project, name, planID, intentID, description, eng.Maker())
		return nil
	})
}

func forgetDeployAttempt(root, description string) {
	if description == "" {
		return
	}
	_ = state.Update(state.DefaultPath(root), stateLockWait, func(sf *state.File) error {
		sf.ForgetDeployAttempt(description)
		return nil
	})
}

func forgetProvisionAccess(root, id string) error {
	return state.Update(state.DefaultPath(root), stateLockWait, func(sf *state.File) error {
		sf.ForgetVMAccess(id)
		return nil
	})
}

func (r *Registry) provisionAccessNote(a state.VMAccessLocation) string {
	if r.projectBound {
		return i18n.Tf("The owner's VM password file is %s in the evo configuration directory",
			"Файл с паролем ВМ для владельца — %s в каталоге настроек evo", a.Path)
	}
	return i18n.Tf("VM request %s: the owner's password file is %s in the evo configuration directory",
		"Запрос на создание ВМ %s: файл с паролем для владельца — %s в каталоге настроек evo", quoteCloud(a.Name), a.Path)
}

func doctorAccessFileNote() string {
	return i18n.T("For any VM password file reported in checks (relative to the evo configuration directory): give this path to the person and do not read the file contents.",
		"Для любого файла с паролем ВМ из checks (относительно каталога настроек evo): передайте этот путь человеку и не читайте содержимое файла.")
}

type pendingAccessSnap struct {
	sf    *state.File
	shown map[string]bool
	cli   bool
}

// Return only receipts for this intent and the principal checking its project.
func (r *Registry) pendingAccessHint(in intent.Intent, checked *engine.Engine) string {
	root, ok := r.stateDir()
	if !ok {
		return ""
	}
	sf, err := state.Read(state.DefaultPath(root))
	if err != nil {
		return ""
	}
	return r.pendingAccessHintFrom(sf, in, checked, nil)
}

func (r *Registry) pendingAccessHintFrom(sf *state.File, in intent.Intent, checked *engine.Engine, shown map[string]bool, skip ...map[string]bool) string {
	if sf == nil || in.ID == "" || in.ProjectID == "" || checked == nil || (in.Tool != "provision" && in.Tool != "deploy_apply") || !r.admitRecordProject(in.ProjectID) {
		return ""
	}
	if r.newEngine == nil {
		return ""
	}
	project := in.ProjectID
	if r.projectBound {
		project = projectscope.Canonical(project)
		if projectscope.Canonical(checked.Config.ProjectID) != project {
			return ""
		}
		sf = sf.ProjectView(func(id string) bool { return projectscope.Canonical(id) == project })
	}
	maker := checked.Maker()
	receipts := sf.PendingVMAccess(project, maker, in.ID)
	if len(receipts) == 0 {
		return ""
	}
	var eng *engine.Engine
	var err error
	if r.projectBound {
		eng, err = r.engineForRecord(project)
	} else {
		eng, err = r.newEngine(nil)
		if err == nil && eng != nil && eng.Config.ProjectID != project {
			return ""
		}
	}
	if err != nil || eng == nil || eng.Maker().VMAccessOwner() != maker.VMAccessOwner() {
		return ""
	}
	var skipSet map[string]bool
	if len(skip) > 0 {
		skipSet = skip[0]
	}
	var note string
	for _, a := range receipts {
		if skipSet != nil && skipSet[a.Path] {
			continue
		}
		note += ". " + r.provisionAccessNote(a)
		if shown != nil && a.Path != "" {
			shown[a.Path] = true
		}
	}
	return note
}

func provisionAdoptIDOf(ctx context.Context) string {
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c != nil {
		return c.provisionAdoptID
	}
	return ""
}

func setProvisionAdoptID(ctx context.Context, id string) {
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && c != nil {
		c.provisionAdoptID = id
	}
}

func provisionLockScope(project, vmName, contID string) string {
	if vmName == "" && contID != "" {
		return "provision\x00" + project + "\x00id=" + projectscope.Canonical(contID)
	}
	return "provision\x00" + project + "\x00" + vmName
}

// provisionReserve is the declarative ReserveTarget hook for provision.
// It serializes pending-receipt inspection and intent opening across
// processes sharing a state directory for the same (project, name) target
// (or per-project unnamed target when name is omitted), holding the lock
// until markSent durably records the send or the call exits.
func provisionReserve(ctx context.Context, r *Registry, _ Tool, args map[string]any) (context.Context, func(), error) {
	return reserveNamedCreate(ctx, r, args, func(project string) string {
		return provisionLockScope(project, stringArg(args, "name"), stringArg(args, continuedVMArg))
	}, "VM", "ВМ", "provision", "vm_list")
}

func diskReserve(ctx context.Context, r *Registry, t Tool, args map[string]any) (context.Context, func(), error) {
	return reserveNamedCreate(ctx, r, args, func(project string) string {
		return madeCreateLockScope(t.Name, project, stringArg(args, "name"))
	}, "disk", "диска", t.Name, t.Decl.Created.list)
}

func reserveNamedCreate(ctx context.Context, r *Registry, args map[string]any, scope func(string) string, en, ru, tool, list string) (context.Context, func(), error) {
	if !confirmAttempted(ctx) {
		return ctx, nil, nil
	}
	root, rooted := r.stateDir()
	if !rooted {
		return ctx, nil, nil
	}
	project := firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"))
	if project == "" && r.newEngine != nil {
		if eng, err := r.engineOfProjectCall(ctx, args); err == nil && eng != nil {
			project = eng.Config.ProjectID
		}
	}
	project = projectscope.Canonical(project)
	if project == "" {
		return ctx, nil, nil
	}
	lock, err := intent.LockCreate(ctx, intent.Dir(root), scope(project))
	if err != nil {
		if stderrors.Is(err, context.DeadlineExceeded) {
			return ctx, nil, clierrors.Wrap(clierrors.CodeAPIUnreachable,
				i18n.Tf("Timed out waiting for the state directory lock for this %s creation.",
					"Истекло время ожидания блокировки каталога состояния для создания %s.", i18n.T(en, ru)),
				i18n.Tf("Another %s call for this target may still be running; check %s before retrying.",
					"Возможно, параллельный вызов %s для этой цели ещё выполняется; проверьте %s перед повтором.", tool, list), err)
		}
		if stderrors.Is(err, context.Canceled) {
			return ctx, nil, fmt.Errorf(i18n.T("canceled while waiting for the state directory lock: %w",
				"вызов прерван во время ожидания блокировки каталога состояния: %w"), err)
		}
		if accessErr := r.checkWritableForConsent(ctx, tool); accessErr != nil {
			return ctx, nil, accessErr
		}
		return ctx, nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.Tf("Could not lock the state directory for this %s creation.", "Не удалось заблокировать каталог состояния для создания %s.", i18n.T(en, ru)),
			i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."), err)
	}
	forgetPending(ctx)
	var once sync.Once
	release := func() {
		once.Do(func() {
			_ = lock.Close()
		})
	}
	if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil {
		own.releaseLock = release
	}
	return ctx, release, nil
}

// provisionRetryReview is the declarative RetryReview hook for provision.
// Before sending a new VM create request, it checks for any open sent
// provision receipt for the same project and VM name (or unnamed target).
// When a receipt's VM is uniquely observed in vm_list, it either binds this
// call exclusively to adopting that exact UUID or refuses immediately without
// re-reading vm_list or falling back to CreateVM. While the VM is not listed,
// or when multiple ID-less receipts share the name, a repeat with prior
// consent (--yes / confirmed=true) stops and requires an explicit one-use
// retry_confirmation decision.
var provisionRetryReviewImpl func(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string

func init() {
	provisionRetryReviewImpl = reviewProvisionRetry
}

func provisionRetryReview(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string {
	return provisionRetryReviewImpl(ctx, r, t, args, token, confirmed, preview)
}

type provisionListedVM struct {
	id     string
	name   string
	status string
}

func listProvisionVMs(ctx context.Context, r *Registry, project string) (vms []provisionListedVM, listOK, namesValid bool) {
	t, ok := r.Lookup("vm_list")
	if !ok || t.Handler == nil {
		return nil, false, false
	}
	listCtx := pager.InventoryRead(ctx)
	if project != "" {
		listCtx = withCallProject(listCtx, project)
	}
	listArgs := map[string]any{}
	if props, _ := t.InputSchema["properties"].(map[string]any); props["project_id"] != nil && project != "" {
		listArgs["project_id"] = project
	}
	text, isErr := t.Handler(listCtx, listArgs)
	var m map[string]any
	if isErr || json.Unmarshal([]byte(text), &m) != nil {
		return nil, false, false
	}
	raw, present := m["vms"]
	if !present || raw == nil {
		return nil, false, false
	}
	items, ok := raw.([]any)
	if !ok {
		return nil, false, false
	}
	out := make([]provisionListedVM, 0, len(items))
	seenIDs := make(map[string]bool, len(items))
	namesValid = true
	for _, it := range items {
		o, ok := it.(map[string]any)
		if !ok || o == nil {
			return nil, false, false
		}
		id, hasID := intentRowID(o)
		if !hasID {
			return nil, false, false
		}
		status, stOK := intentRowStatusStrict(o)
		if !stOK || status == "" {
			return nil, false, false
		}
		if statusGone(status) {
			continue
		}
		idKey := canonicalResourceIDKey(id)
		if seenIDs[idKey] {
			return nil, false, false
		}
		seenIDs[idKey] = true
		nameStr := ""
		if rawName, hasName := o["name"]; !hasName || rawName == nil {
			namesValid = false
		} else if s, ok := rawName.(string); !ok || strings.TrimSpace(s) == "" || hasDisallowedReceiptIDRune(s) {
			namesValid = false
		} else {
			nameStr = s
		}
		out = append(out, provisionListedVM{
			id:     id,
			name:   nameStr,
			status: status,
		})
	}
	return out, true, namesValid
}

func receiptExactVMID(in intent.Intent) string {
	if in.AcceptedID != "" {
		return in.AcceptedID
	}
	if id, ok := strings.CutPrefix(in.Target, continuedVMArg+"="); ok && id != "" {
		return id
	}
	return ""
}

func provisionRetrySubject(vmName string) string {
	if vmName != "" {
		return quoteCloud(vmName)
	}
	return i18n.T("an unnamed VM", "безымянной ВМ")
}

func provisionObservedRefusal(ctx context.Context, eng *engine.Engine, vmName, id, status string) string {
	if vmName != "" {
		if slices.ContainsFunc(folderVMs(planDeploymentView(ctx, eng)), func(v string) bool { return sameResourceID(v, id) }) {
			ans, _ := recordedVMResult(vmName, id, status)
			return ans
		}
		ans, _ := foreignVMResult(vmName, id, status)
		return ans
	}
	return errAnswer(clierrors.New(clierrors.CodeUsage,
		i18n.Tf("an earlier unnamed provision created VM %s; nothing new was created",
			"предыдущий безымянный вызов provision создал ВМ %s; новая ВМ не создана",
			provision.VMIDStatus(id, status)),
		i18n.Tf("Check that VM with vm_get vm_id=%s; pass an explicit name if you want another VM.",
			"Проверьте эту ВМ через vm_get vm_id=%s; если нужна ещё одна ВМ, укажите явное имя.", id)),
		map[string]any{"existing_id": id})
}

func reviewProvisionRetry(ctx context.Context, r *Registry, t Tool, args map[string]any, token string, confirmed bool, preview Handler) string {
	vmName := stringArg(args, "name")
	root, rooted := r.stateDir()
	if !rooted {
		if token != "" && r.createHasProject(ctx, args) {
			return safeRetryStop(false)
		}
		return ""
	}
	var admit func(string) bool
	if r.projectBound {
		admit = r.admitRecordProject
	}
	records, readErr := intent.ReadRecords(intent.Dir(root), admit)
	if readErr != nil {
		return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not check earlier VM creation receipts; nothing was sent.",
				"Не удалось проверить предыдущие квитанции создания ВМ; ничего не отправлено."),
			i18n.T("Check permissions and integrity of the intents directory before retrying.",
				"Проверьте права доступа и целостность каталога квитанций перед повтором."), readErr))
	}
	// A continuation targeting an existing VM by vm_id does not start a new
	// VM create; only reject an unexpected retry token once project checks pass.
	if stringArg(args, continuedVMArg) != "" {
		if token != "" && r.createHasProject(ctx, args) {
			return safeRetryStop(false)
		}
		return ""
	}
	var candidates []intent.Intent
	for _, in := range records {
		if in.Tool != t.Name || in.Name != vmName {
			continue
		}
		if in.Counts && !in.Sent && !in.Held && !in.Ended && !in.InFlight() {
			continue
		}
		candidates = append(candidates, in)
	}
	if len(candidates) == 0 {
		if token != "" && r.createHasProject(ctx, args) {
			return safeRetryStop(false)
		}
		return ""
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	if err != nil || eng == nil {
		if r.projectBound {
			return safeRetryStop(false)
		}
		return ""
	}
	project := firstNonEmptyStr(callProject(ctx), stringArg(args, "project_id"), eng.Config.ProjectID)
	project = projectscope.Canonical(project)
	if project == "" {
		return ""
	}
	cur, fingerprint := eng.Maker(), makerFingerprint(eng)
	sf, _ := state.Read(state.DefaultPath(root))

	var going []intent.Intent
	var exactEligible []intent.Intent
	var idlessEligible []intent.Intent
	claimedIDs := map[string]bool{}
	nameOnlyCount := 0
	for _, in := range candidates {
		inProj := projectscope.Canonical(in.ProjectID)
		if r.projectBound {
			if inProj == "" || project == "" || inProj != project {
				continue
			}
			if !in.SameMaker(cur, fingerprint) {
				if !in.DifferentMaker(cur, fingerprint) {
					return safeRetryStop(false)
				}
				continue
			}
		} else {
			if inProj != "" && project != "" && inProj != project {
				continue
			}
			if inProj == "" && project != "" {
				if in.Key == nil || in.DifferentMaker(cur, fingerprint) || !in.SameMaker(cur, fingerprint) {
					continue
				}
			}
			if in.Key != nil {
				if cur == nil || in.Key.Other(cur) || in.DifferentMaker(cur, fingerprint) {
					continue
				}
				if (in.KeyFingerprint != "" || in.Key.ServiceAccountID != "") && !in.SameMaker(cur, fingerprint) {
					continue
				}
			}
		}
		if in.InFlight() {
			going = append(going, in)
			if exactID := receiptExactVMID(in); exactID != "" {
				claimedIDs[canonicalResourceIDKey(exactID)] = true
			} else if in.Name != "" {
				nameOnlyCount++
			}
			continue
		}
		if in.Counts && !in.Sent && !in.Held {
			continue
		}
		if provisionStoppedAtBootFIP(sf, project, vmName, in) {
			continue
		}
		if exactID := receiptExactVMID(in); exactID != "" {
			claimedIDs[canonicalResourceIDKey(exactID)] = true
			exactEligible = append(exactEligible, in)
		} else {
			if in.Name != "" {
				nameOnlyCount++
			}
			idlessEligible = append(idlessEligible, in)
		}
	}
	if len(going) > 0 {
		last := going[len(going)-1]
		return toJSON(map[string]any{
			"status":   "confirmation_required",
			"reason":   clierrors.CodeConfirmationRequired,
			"going_on": map[string]any{"calls": len(going), "read": "vm_list"},
			"message": i18n.Tf(
				"An earlier %s of %s, started %s, has not returned yet: it is going on. A call now would create a second billed VM, so nothing was sent. Once it returns, %s shows the VM; whether to create another is the person's decision.",
				"Предыдущий вызов %s для %s, начатый %s, ещё не вернулся: он идёт. Новый вызов может создать вторую платную ВМ, поэтому ничего не отправлено. Когда он вернётся, ВМ покажет %s; создавать ли ещё одну — решение человека.",
				t.Name, provisionRetrySubject(vmName), last.StartedAt.Local().Format("02.01.2006 15:04"), "vm_list",
			),
		})
	}

	var listedVMs []provisionListedVM
	listLoaded := false
	listOK := false
	listNamesValid := false
	getListed := func() ([]provisionListedVM, bool, bool) {
		if !listLoaded {
			listedVMs, listOK, listNamesValid = listProvisionVMs(ctx, r, project)
			listLoaded = true
		}
		return listedVMs, listOK, listNamesValid
	}

	// Resolve exact VM IDs already recorded in the journal (either Unknown or
	// an earlier Found line whose receipt file unlink failed) for ID-less
	// receipts so they are never rebound by name to a different namesake VM.
	journalIDsByKey := map[pendingRecordID]string{}
	journalAmbigByKey := map[pendingRecordID]bool{}
	journalIncompleteDir := map[string]bool{}
	if len(idlessEligible) > 0 {
		byDir := map[string][]intent.Intent{}
		for _, in := range idlessEligible {
			byDir[in.Dir] = append(byDir[in.Dir], in)
		}
		for dir, group := range byDir {
			jIDs, jAmbig, complete := r.recordedCreateIDsChecked(ctx, dir, group)
			if !complete {
				journalIncompleteDir[dir] = true
				continue
			}
			for id, resID := range jIDs {
				if resID != "" {
					journalIDsByKey[pendingRecordID{dir, id}] = resID
				}
			}
			for id, amb := range jAmbig {
				if amb {
					journalAmbigByKey[pendingRecordID{dir, id}] = true
				}
			}
		}
		var stillIDless []intent.Intent
		for _, in := range idlessEligible {
			key := pendingRecordID{in.Dir, in.ID}
			if resID := journalIDsByKey[key]; resID != "" {
				claimedIDs[canonicalResourceIDKey(resID)] = true
				if in.Name != "" && nameOnlyCount > 0 {
					nameOnlyCount--
				}
				exactEligible = append(exactEligible, in)
				continue
			}
			stillIDless = append(stillIDless, in)
		}
		idlessEligible = stillIDless
	}

	var pending []intent.Intent
	var sources []string
	var adoptID string
	var observedID, observedStatus string

	for _, in := range exactEligible {
		exactID := receiptExactVMID(in)
		if exactID == "" {
			exactID = journalIDsByKey[pendingRecordID{in.Dir, in.ID}]
		}
		adoptable := provisionHasCreatingStateFor(sf, project, vmName, exactID, eng)
		if in.Held && adoptable {
			adoptID = exactID
			continue
		}
		vms, ok, _ := getListed()
		var matched *provisionListedVM
		if ok {
			for i := range vms {
				if sameResourceID(vms[i].id, exactID) {
					matched = &vms[i]
					break
				}
			}
		}
		if matched != nil {
			if adoptable {
				adoptID = exactID
				continue
			}
			if !in.Held {
				if intent.CloseWithDurableJournal(in, settledOutcome(in, exactID)) == nil {
					forgetPending(ctx)
				}
			}
			observedID, observedStatus = exactID, matched.status
			continue
		}
		pending = append(pending, in)
		sources = append(sources, in.Dir+"\x00"+in.ID)
	}

	for _, in := range idlessEligible {
		key := pendingRecordID{in.Dir, in.ID}
		// Unnamed receipts, ambiguous multi-receipt name groups, and receipts
		// with incomplete/ambiguous journal history cannot be matched
		// unambiguously by name and must stay open.
		if in.Name == "" || nameOnlyCount > 1 || journalIncompleteDir[in.Dir] || journalAmbigByKey[key] {
			pending = append(pending, in)
			sources = append(sources, in.Dir+"\x00"+in.ID)
			continue
		}
		vms, ok, namesValid := getListed()
		var matches []provisionListedVM
		if ok && namesValid {
			for _, vm := range vms {
				if vm.name == in.Name {
					matches = append(matches, vm)
				}
			}
		}
		matchKey := ""
		if len(matches) == 1 {
			matchKey = canonicalResourceIDKey(matches[0].id)
		}
		if len(matches) == 1 && matchKey != "" && !claimedIDs[matchKey] &&
			!r.resourceClaimedByJournalFound(ctx, intent.Dirs(root), in, matches[0].id, project) {
			claimedIDs[matchKey] = true
			if provisionHasCreatingStateFor(sf, project, vmName, matches[0].id, eng) {
				adoptID = matches[0].id
				continue
			}
			if !in.Held {
				if intent.CloseWithDurableJournal(in, settledOutcome(in, matches[0].id)) == nil {
					forgetPending(ctx)
				}
			}
			observedID, observedStatus = matches[0].id, matches[0].status
			continue
		}
		pending = append(pending, in)
		sources = append(sources, in.Dir+"\x00"+in.ID)
	}

	if len(pending) == 0 {
		if adoptID != "" {
			if token != "" {
				return safeRetryStop(false)
			}
			setProvisionAdoptID(ctx, adoptID)
			return ""
		}
		if observedID != "" {
			return provisionObservedRefusal(ctx, eng, vmName, observedID, observedStatus)
		}
		if token != "" {
			return safeRetryStop(false)
		}
		return ""
	}
	if !confirmed {
		token = ""
	}
	fresh, authorized := r.retryDecision(project, fingerprint, t.Name, vmName, "", r.canonArgs(t.Name, args), sources, token)
	if authorized {
		if observedID != "" {
			return provisionObservedRefusal(ctx, eng, vmName, observedID, observedStatus)
		}
		if own, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok && own != nil {
			own.retireOnSend = append(own.retireOnSend, pending...)
		}
		return ""
	}

	out := map[string]any{"status": "confirmation_required"}
	if text, _ := preview(ctx, withoutConsent(args)); answerStatus(text) == "confirmation_required" {
		_ = json.Unmarshal([]byte(text), &out)
	} else if answerReason(text) == clierrors.CodeUsage {
		return text
	}
	last := pending[len(pending)-1]
	interrupted := map[string]any{
		"tool":               t.Name,
		"read_tool":          "vm_list",
		"started_at":         last.StartedAt.UTC().Format(time.RFC3339),
		"calls":              len(pending),
		"retry_confirmation": fresh,
	}
	if last.AcceptedID != "" {
		interrupted["vm_id"] = last.AcceptedID
	}
	warning := i18n.Tf(
		"An earlier %s of %s, started %s, got no final confirmation — the request may have been accepted and the VM may not be listed in %s yet. Nothing was sent. A yes now may create a second billed VM: check %s first, ask the person whether to send one more %s, and pass retry_confirmation only after their explicit yes.",
		"Предыдущий вызов %s для %s, начатый %s, не получил итогового подтверждения — запрос мог быть принят, а ВМ может ещё не отображаться в %s. Ничего не отправлено. «Да» сейчас может создать вторую платную ВМ: сначала проверьте %s, спросите человека, отправлять ли ещё один %s, и передавайте retry_confirmation только после его явного «да».",
		t.Name, provisionRetrySubject(vmName), last.StartedAt.Local().Format("02.01.2006 15:04"), "vm_list", "vm_list", t.Name,
	)
	if was, _ := out["message"].(string); was != "" {
		warning += " " + was
	}
	out["reason"] = clierrors.CodeConfirmationRequired
	out["message"] = warning
	out["interrupted"] = interrupted
	return toJSON(out)
}

func (r *Registry) createHasProject(ctx context.Context, args map[string]any) bool {
	if callProject(ctx) != "" || stringArg(args, "project_id") != "" {
		return true
	}
	eng, err := r.engineOfProjectCall(ctx, args)
	return err == nil && eng != nil && eng.Config.ProjectID != ""
}

// provisionStoppedAtBootFIP reports whether an ID-less provision receipt came
// from a lost boot floating IP reservation before CreateVM was ever sent
// (which has its own addressQuestion recovery flow in planProvision).
func provisionStoppedAtBootFIP(sf *state.File, project, vmName string, in intent.Intent) bool {
	if sf == nil || vmName == "" || receiptExactVMID(in) != "" || in.Held {
		return false
	}
	for _, m := range sf.LostFloatingIPs {
		if m.VMID != "" || m.VMName != vmName {
			continue
		}
		if project != "" && m.ProjectID != "" && projectscope.Canonical(m.ProjectID) != project {
			continue
		}
		if !m.RequestedAt.Before(in.StartedAt.Add(-time.Second)) {
			return true
		}
	}
	return false
}

// provisionHasCreatingStateFor reports whether local state already tracks an
// adoptable in-progress creating deployment for vmID in project.
func provisionHasCreatingStateFor(sf *state.File, project, vmName, vmID string, eng *engine.Engine) bool {
	if sf == nil || vmID == "" {
		return false
	}
	for _, d := range sf.ActiveDeployments() {
		if d.Source != state.SourceProvision || d.Status != "creating" || !sameResourceID(d.VMID, vmID) {
			continue
		}
		if project != "" && d.ProjectID != "" && projectscope.Canonical(d.ProjectID) != project {
			continue
		}
		if eng != nil {
			if eng.Config.Region != "" && d.Region != "" && d.Region != eng.Config.Region {
				continue
			}
			if same, known := d.CreatedBy.MatchRuleOwner(eng.Maker()); known && !same {
				continue
			}
		}
		if vmName != "" && d.VMName != "" && d.VMName != vmName {
			continue
		}
		return true
	}
	return false
}
