// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// DiffPreview keeps the full values for consent. Only Lines crosses the
// display boundary, so truncation never makes two changes interchangeable.
type DiffPreview struct {
	Fields       []DiffField
	Price, Delta string
}

type DiffField struct{ Name, Before, After string }

func diffText(s string) string {
	const limit = 256
	s = engine.PreviewText(s)
	if len(s) > limit {
		if r := []rune(s); len(r) > limit {
			return string(r[:limit-1]) + "…"
		}
	}
	return s
}

func (d DiffPreview) Lines(mode Concurrency) []string {
	var lines []string
	for _, f := range d.Fields {
		lines = append(lines, diffText(f.Name)+": "+diffText(f.Before)+" → "+diffText(f.After))
	}
	if d.Price != "" {
		lines = append(lines, i18n.T("Price: ", "Цена: ")+diffText(d.Price))
	}
	if d.Delta != "" {
		lines = append(lines, i18n.T("Price change: ", "Изменение цены: ")+diffText(d.Delta))
	}
	if mode == ConcurrencySnapshotGuard {
		lines = append(lines, i18n.T("The local lock does not protect against changes from the Cloud.ru console or another host.", "Локальная блокировка не защищает от изменений из консоли Cloud.ru или с другого хоста."))
	}
	return lines
}

// TransitionBinding belongs to the planner's authenticated engine. Body is
// the exact JSON sent by Send. Only the request and its acceptance belong
// in Send, any longer operation polling belongs in AfterSend.
type TransitionBinding struct {
	Engine            *engine.Engine
	Kind, CanonicalID string
	TargetProject     string // Request scope, not necessarily proof of ownership.
	Revision          string
	Snapshot          map[string]any
	SnapshotHint      string
	ReadSnapshot      func(context.Context) (map[string]any, error)
	Patch             any
	Body              []byte
	Diff              DiffPreview
	Send              func(context.Context, []byte) (string, bool)
	AfterSend         func(context.Context, string) (string, bool)
}

func invalidTransition() error {
	return clierrors.New(clierrors.CodeConfigInvalid, i18n.T("Incomplete change preview.", "Неполное превью изменения."), "")
}

func transitionHash(parts ...string) []byte {
	h := sha256.New()
	for _, part := range parts {
		h.Write(binary.BigEndian.AppendUint64(nil, uint64(len(part))))
		h.Write([]byte(part))
	}
	return h.Sum(nil)
}

// bindTransition freezes both the proof of the current state and the
// outbound bytes before comparing consent. Never fetch a replacement revision.
func (p *Plan) bindTransition(ctx context.Context, r *Registry, t Tool) ([]byte, error) {
	x := p.Transition
	project := projectscope.Canonical(p.provenProject)
	// diskOwnerKind uses list membership because the global disk GET can
	// omit the owner. Only a legacy unbound resize may use the PUT scope
	// for locking without claiming that the profile proves ownership.
	if x != nil && x.TargetProject != "" {
		target := projectscope.Canonical(x.TargetProject)
		if project == "" && !t.Decl.RequiresConfirmPreview() && !t.Decl.BindsPreview() && t.Decl.Concurrency == ConcurrencySnapshotGuard {
			project = target
		}
		if project != target {
			return nil, invalidTransition()
		}
	}
	if x == nil || x.Engine == nil || x.Kind == "" || project == "" || projectscope.Canonical(x.CanonicalID) == "" || x.Send == nil || len(x.Diff.Fields) == 0 || p.PreviewOf != nil {
		return nil, invalidTransition()
	}
	body := bytes.Clone(x.Body)
	var obj map[string]json.RawMessage
	if json.Unmarshal(body, &obj) != nil || len(obj) == 0 {
		return nil, invalidTransition()
	}
	var proof string
	switch t.Decl.Concurrency {
	case ConcurrencyServerCAS:
		rev := obj["revision"]
		if len(rev) == 0 {
			return nil, invalidTransition()
		}
		if rev[0] == '"' {
			if err := json.Unmarshal(rev, &proof); err != nil {
				return nil, invalidTransition()
			}
		} else {
			if rev[0] < '0' || rev[0] > '9' {
				return nil, invalidTransition()
			}
			proof = string(rev)
		}
		if strings.TrimSpace(x.Revision) == "" || proof != x.Revision || !t.Decl.BindsPreview() {
			return nil, invalidTransition()
		}
	case ConcurrencySnapshotGuard:
		snapshot, err := json.Marshal(x.Snapshot)
		if err != nil || len(x.Snapshot) == 0 || x.ReadSnapshot == nil {
			return nil, invalidTransition()
		}
		proof = string(snapshot)
		p.snapshotHash = sha256.Sum256(snapshot)
	default:
		return nil, invalidTransition()
	}
	patch, err := json.Marshal(x.Patch)
	if err != nil || string(patch) == "null" {
		return nil, invalidTransition()
	}
	diff, err := json.Marshal(x.Diff)
	if err != nil {
		return nil, invalidTransition()
	}
	if p.Preview == nil {
		p.Preview = make(map[string]any)
	}
	p.Preview["diff"] = x.Diff.Lines(t.Decl.Concurrency)
	fp := makerFingerprint(x.Engine)
	if t.Decl.BindsPreview() && (fp == "" || x.Engine.Config.Secret == "") {
		return nil, clierrors.New(clierrors.CodeAuthRequired, i18n.T("A configured key is required to confirm a change.", "Для подтверждения изменения нужен настроенный ключ."), "")
	}
	sa, err := resolveIAMSubjectChecked(ctx, x.Engine)
	if err != nil {
		return nil, err
	}
	if sa == "" {
		sa = x.Engine.Config.ServiceAccountID
	}
	id := projectscope.Canonical(x.CanonicalID)
	digest := transitionHash("transition", t.Name, fp, sa, project, x.Kind, id, string([]byte{byte(t.Decl.Concurrency)}), proof, string(patch), string(body), string(diff))
	if t.Decl.BindsPreview() {
		p.PreviewSession = consentSession(ctx)
		p.PreviewBinding = string(transitionHash(p.PreviewSession, string(digest)))
	}
	p.Execute = func(ctx context.Context) (string, bool) {
		text, failed := x.send(ctx, r, t.Decl.Concurrency, project, id, proof, body)
		if !failed && x.AfterSend != nil {
			return x.AfterSend(ctx, text)
		}
		return text, failed
	}
	return digest, nil
}

func (x *TransitionBinding) send(ctx context.Context, r *Registry, mode Concurrency, project, id, proof string, body []byte) (string, bool) {
	if !confirmAttempted(ctx) || isDryRun(ctx) {
		return errResult(invalidTransition()), true
	}
	if mode == ConcurrencySnapshotGuard {
		release, err := x.ReserveTarget(ctx, r, project, id)
		if err != nil {
			return errResult(err), true
		}
		defer release()
		fresh, err := x.ReadSnapshot(ctx)
		if err != nil {
			return errResult(err), true
		}
		b, err := json.Marshal(fresh)
		if err != nil || string(b) != proof {
			return changedSnapshot(x.SnapshotHint)
		}
	}
	return x.Send(ctx, body)
}

// A rejection keeps the public confirmation code. The more specific
// preview_reason tells clients which part of the approval needs review.
type previewIssue string

const (
	previewOK       previewIssue = ""
	changedRequest  previewIssue = "changed_request"
	changedResource previewIssue = "changed_resource"
	expiredPreview  previewIssue = "expired"
	invalidStamp    previewIssue = "invalid_stamp"
)

func (issue previewIssue) message() string {
	switch issue {
	case changedRequest:
		return i18n.T("The request does not match the previous preview. Review the new preview and confirm again.", "Запрос не совпадает с предыдущим превью. Проверьте новое превью и подтвердите ещё раз.")
	case changedResource:
		return i18n.T("The resource changed. Review a new preview before confirming.", "Ресурс изменился. Перед подтверждением проверьте новое превью.")
	case expiredPreview:
		return i18n.T("The previous preview expired. Review the new preview and confirm again.", "Срок действия превью истёк. Проверьте новое превью и подтвердите ещё раз.")
	case invalidStamp:
		return i18n.T("The preview fingerprint is invalid. Use the fingerprint from the new preview.", "Отпечаток превью недействителен. Используйте отпечаток из нового превью.")
	}
	return ""
}

func changedSnapshot(hint string) (string, bool) {
	// Only the read under lock is current. Do not return the older plan as
	// a fresh preview or run planning again while holding the resource lock.
	if hint == "" {
		hint = i18n.T("Request a new preview without confirmation and review it before retrying.", "Запросите новое превью без подтверждения и проверьте его перед повтором.")
	}
	err := clierrors.New(clierrors.CodeConfirmationRequired, changedResource.message(), hint)
	return errAnswer(err, map[string]any{"preview_reason": changedResource}), true
}
