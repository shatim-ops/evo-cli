// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"os"
	"slices"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func networkCreate(tool string) bool {
	return tool == "dns_record_create" || tool == "vpc_route_create" || tool == "snat_create"
}

func observedDNSRecord(ctx context.Context, r *Registry, in intent.Intent) string {
	id, ok := strings.CutPrefix(in.Target, "zone_id=")
	if !ok || id == "" || !strings.Contains(in.Name, "\x00") {
		return ""
	}
	row, err := r.listedDNSRecord(ctx, id, in.Name)
	if err != nil {
		return ""
	}
	return stringArg(row, "id")
}

func networkListRows(ctx context.Context, r *Registry, tool string, args map[string]any) []map[string]any {
	c := decls[tool].Created
	list, _ := r.Lookup(c.list)
	text, failed := list.Handler(ctx, args)
	var result map[string]json.RawMessage
	var rows []map[string]any
	if failed || json.Unmarshal([]byte(text), &result) != nil || json.Unmarshal(result[c.field], &rows) != nil {
		return nil
	}
	return rows
}

func observedVPCRoute(ctx context.Context, r *Registry, in intent.Intent) string {
	parent, ok := strings.CutPrefix(in.Target, "vpc_id=")
	if !ok || parent == "" || in.Name == "" {
		return ""
	}
	rows := networkListRows(ctx, r, in.Tool, map[string]any{"vpc_id": parent})
	var match string
	for _, row := range rows {
		if stringArg(row, "subnet") != in.Name || statusGone(madeState(row)) {
			continue
		}
		id := stringArg(row, "id")
		if id == "" || match != "" {
			return ""
		}
		match = id
	}
	return match
}

func observedGateway(ctx context.Context, r *Registry, in intent.Intent) string {
	zone, ok := strings.CutPrefix(in.Target, "availability_zone_id=")
	if !ok || zone == "" || in.Name == "" {
		return ""
	}
	rows := networkListRows(ctx, r, in.Tool, nil)
	matches, err := matchingSNAT(rows, in.Name, zone)
	if err != nil || len(matches) != 1 {
		return ""
	}
	return stringArg(matches[0], "id")
}

// Older records can omit the DNS record type, route destination or gateway
// zone. They can block a new send but cannot prove that the resource exists.
func networkTargetsOverlap(tool, name, target, oldName, oldTarget string) bool {
	oldTarget = canonicalNetworkTarget(oldTarget)
	if tool == "snat_create" {
		return name == oldName || target == oldTarget || oldTarget == "" || target == ""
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

func canonicalNetworkTarget(target string) string {
	arg, id, ok := strings.Cut(target, "=")
	if !ok {
		return target
	}
	return arg + "=" + projectscope.Canonical(id)
}

type networkReservation struct {
	lock                        *os.File
	dirs                        []string
	project, tool, name, target string
	engine                      *engine.Engine
	sources                     []intent.Intent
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
	// A gateway occupies both a name and a zone. All reservations in that
	// project share the short check-and-open section, including renamed retries.
	scope := tool + "\x00" + project
	if tool != "snat_create" {
		scope += "\x00" + target
	}
	lock, err := intent.LockCreate(ctx, intent.Dir(root), scope)
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.T("Could not lock the state directory for this creation.", "Не удалось заблокировать каталог состояния для создания ресурса."),
			i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."), err)
	}
	forgetPending(ctx)
	return &networkReservation{lock: lock, dirs: intent.Dirs(root), project: project, tool: tool, name: name, target: target, engine: eng}, nil
}

func (g *networkReservation) release() {
	if g.lock != nil {
		g.lock.Close()
		g.lock = nil
	}
}

// A fresh decision replaces earlier sends only when its own durable sent
// mark exists. A refused plan, failed mark or process exit preserves them.
func (g *networkReservation) sent() {
	for _, in := range g.sources {
		intent.Close(in, history.Outcome{Result: history.Unknown})
	}
	g.sources = nil
	g.release()
}

func (g *networkReservation) review(ctx context.Context, r *Registry, args map[string]any, token string, confirmed bool, preview Handler) string {
	canon := r.canonArgs(g.tool, args)
	fingerprint := makerFingerprint(g.engine)
	proven, byID := targetOfCall(ctx, g.tool)
	var ids []string
	var observed, exactID string
	for _, dir := range g.dirs {
		// Projectless receipts are consulted locally only for the parent ID
		// supplied by this call. They never supply arguments for a cloud read.
		records, err := intent.ReadRecords(dir, func(p string) bool {
			return projectscope.Canonical(p) == g.project || p == "" && (!r.projectBound || byID && proven.matches(g.target))
		})
		if err != nil {
			return errResult(clierrors.Wrap(clierrors.CodeConfigInvalid,
				i18n.T("Could not check earlier network requests.", "Не удалось проверить предыдущие сетевые запросы."),
				i18n.T("Check access to the state directory before retrying.", "Проверьте доступ к каталогу состояния перед повтором."), err))
		}
		for _, in := range records {
			if in.Tool != g.tool || !networkTargetsOverlap(g.tool, g.name, g.target, in.Name, in.Target) {
				continue
			}
			if g.tool == "dns_record_create" && in.Name != "" && !strings.Contains(in.Name, "\x00") && !r.legacyDNSNameMatches(ctx, args, in.Name, g.name) {
				continue
			}
			active := in.InFlight()
			if in.Counts && !in.Sent && !in.Held && !active && !in.Ended {
				continue
			}
			legacy := in.ProjectID == ""
			if in.KeyFingerprint != "" && in.KeyFingerprint != fingerprint || !in.SameMaker(g.engine.Maker(), fingerprint) {
				return safeRetryStop(false)
			}
			if active || in.Held {
				return safeRetryStop(true)
			}
			full := in.Target != "" && in.Name != "" && (g.tool != "dns_record_create" || strings.Contains(in.Name, "\x00"))
			if !full && !in.SameCall(canon) {
				return safeRetryStop(false)
			}
			in.Target = canonicalNetworkTarget(in.Target)
			if legacy && (full && (in.Name != g.name || in.Target != g.target) ||
				!slices.Equal(in.Parties, r.partiesOf(ctx, g.tool, args))) {
				return safeRetryStop(false)
			}
			ids = append(ids, in.Dir+"\x00"+in.ID)
			if legacy {
				continue
			}
			if !full {
				in.Name, in.Target = g.name, g.target
			}
			if _, settled, id := r.checkByList(ctx, in, g.project); settled {
				intent.Close(in, settledOutcome(in, id))
				forgetPending(ctx)
				observed = id
				if in.Name == g.name && in.Target == g.target {
					exactID = id
				}
				continue
			}
			if in.AcceptedID != "" || in.AcceptedOperation != "" {
				return r.acceptedNetworkStop(ctx, in, g.engine)
			}
			g.sources = append(g.sources, in)
		}
	}
	if observed != "" {
		fields := map[string]any{"existing_id": observed}
		if exactID != "" {
			fields["existing_id"] = exactID
			fields[decls[g.tool].Created.lostField()] = exactID
		}
		return errAnswer(clierrors.New(clierrors.CodeUsage,
			i18n.T("The network resource already exists.", "Сетевой ресурс уже существует."),
			i18n.T("Check the existing resource before making another change.", "Проверьте существующий ресурс перед новым изменением.")),
			fields)
	}
	if len(ids) == 0 {
		if token != "" {
			return safeRetryStop(false)
		}
		return ""
	}
	if !confirmed {
		token = ""
	}
	fresh, authorized := r.retryDecision(g.project, fingerprint, g.tool, g.name, g.target, canon, ids, token)
	if authorized {
		return ""
	}
	out := map[string]any{"status": "confirmation_required"}
	if text, _ := preview(ctx, withoutConsent(args)); answerStatus(text) == "confirmation_required" {
		_ = json.Unmarshal([]byte(text), &out)
	}
	read := everySendIsAChange[g.tool].read
	warning := i18n.Tf("The request may have been accepted and its result may not be listed yet. An empty list immediately after an interruption does not prove that the cloud rejected the request. Check %s. Never pass retry_confirmation without the person's new explicit approval for a second send.", "Запрос мог быть принят, а ресурс мог ещё не появиться в списке. Пустой список сразу после обрыва не доказывает, что облако отклонило запрос. Проверьте %s. Передавайте retry_confirmation только с новым явным согласием человека на повторную отправку.", read)
	if !everySendIsAChange[g.tool].notBilled {
		warning += i18n.T(" A second resource may be billed.", " Второй ресурс может быть платным.")
	}
	out["message"] = warning
	out["interrupted"] = map[string]any{"read_tool": read, "retry_confirmation": fresh}
	return toJSON(out)
}
