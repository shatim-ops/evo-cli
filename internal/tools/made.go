// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	stderrors "errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// madeLimit bounds the wait of a create for its resource to be made
// within the call; an MCP call's budget ends it sooner (D69).
const madeLimit = 2 * time.Minute

// made is a resource a create asked for that the platform makes after it
// answers: the answer carries it on its way (a subnet creating, a SNAT
// gateway CREATING).
type made struct {
	// tool is the create; list the list tool whose «ids» filter reads the
	// resource (the next step).
	tool, list string
	// field is the resource's key in the answer, idField the key of its
	// id.
	field, idField string
	// what names the resource at the start of a sentence.
	what, whatRU string
	// read lists the resources the list tool shows.
	read func(ctx context.Context) ([]map[string]any, error)
	// note is the answer's note of a resource made; pending its note while
	// it may still be made — creating, waiting, cancelled — which does not
	// say it is created (Астра #1921). A failed one has none. Empty: no
	// note.
	note, noteRU, pending, pendingRU string
	// unknown is the note while evo does not know whether it is made — not
	// in the last list read, or in a state of no list (Астра #1920); empty:
	// pending.
	unknown, unknownRU string
}

// madeAnswer is the answer of a create whose resource the platform makes
// after it answers (CLAUDE.md §6, axis 2; Астра #1815: the answer said
// created, its resource being made; release plan 1.9, «Честный ход
// операций», (1)). One made already is created; else the call waits for it
// within its limit, saying its state when it changes — made: created, with
// the resource as read; one the platform failed to make (a state of
// error): its refusal, with the id; still being made at the limit:
// creating, with its state and the list of that id as the next step; in a
// state of none of the closed lists (madeStates), or never listed: waiting,
// with its state and the same next step («Риск · 1.9 (3)», conclusion 236,
// У1); the call cancelled: INTERRUPTED (D69), with the id and the same
// next step. The resource stays in res[m.field] as the platform answered
// it, unless a later read names it. A state of the cloud in a text of evo
// is quoted (quoteCloud; conclusion 236, У2).
func madeAnswer(ctx context.Context, eng *engine.Engine, res map[string]any, m made) (string, bool) {
	res["status"] = "created"
	item, _ := res[m.field].(map[string]any)
	id, _ := item["id"].(string)
	if madeKind(madeState(item)) == stateMade {
		madeNote(res, m, true)
		return toJSON(res), false
	}
	// listed is whether the last read that answered listed the resource:
	// one listed and then gone is not in the state it was in (Астра
	// #1922).
	listed := false
	last, _, _, reads, err := waitState(ctx, eng, madeLimit,
		func(ctx context.Context) (string, bool, error) {
			items, err := m.read(ctx)
			if err != nil {
				// A read that failed is no state: the wait reads again.
				return "", false, nil
			}
			listed = false
			for _, it := range items {
				if iid, _ := it["id"].(string); iid == id {
					item, listed = it, true
					return madeState(it), true, nil
				}
			}
			return "", false, nil
		},
		func(st string) string {
			return i18n.Tf("%s %s: %s, waiting until it is made…", "%s %s: %s, жду завершения создания…",
				i18n.T(m.what, m.whatRU), quoteCloud(id), quoteCloud(st))
		},
		func(st string) (bool, error) { return madeKind(st) != stateMaking, nil })
	word := "unknown"
	if listed {
		word = quoteCloud(last)
	} else {
		last = "unknown"
	}
	res[m.idField] = id
	kind := madeKind(last)
	madeNote(res, m, false)
	switch {
	case err == nil && listed && kind == stateMade:
		if m.tool == "snat_create" {
			reads.put(res)
		}
		res[m.field] = mergedItem(res[m.field], item)
		madeNote(res, m, true)
		return toJSON(res), false
	case err == nil && listed && kind == stateFailed:
		// No note: the refusal says the platform did not make it and asks
		// the person about the delete; «not made yet» would promise it
		// still may be («Риск», conclusion 246, У1).
		delete(res, "note")
		res["status"] = "failed"
		res[m.field] = mergedItem(res[m.field], item)
		return errAnswer(clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("%s %s: Cloud.ru did not finish making it, state %s", "%s %s: Cloud.ru не завершил создание, состояние — %s", i18n.T(m.what, m.whatRU), quoteCloud(id), quoteCloud(last)),
			madeShowsText(m, id)+" "+i18n.Tf("Whether to delete it (%s) — ask the person.",
				"Удалять ли (%s) — спросите человека.", decls[m.tool].Created.delete)), res), true
	}
	res["status"] = "creating"
	if !listed || kind == stateOther {
		res["status"] = "waiting"
	}
	// The state may be old: when evo last read the resource and how many
	// reads failed after it (#2216; Астра #2317).
	reads.put(res)
	res[m.field+"_state"] = last
	if listed {
		// The state is the cloud's text; evo's own «unknown» is not
		// (Астра #1964).
		cloudText(res, m.field+"_state")
		res[m.field] = mergedItem(res[m.field], item)
	} else {
		// No state of the create's answer stands for what evo does not
		// know (Астра #1922).
		res[m.field] = mergedItem(res[m.field], nil)
	}
	if (!listed || kind == stateOther) && m.unknown != "" {
		res["note"] = i18n.T(m.unknown, m.unknownRU)
	}
	res["next"] = i18n.Tf("%s %s is %s: the platform has not finished making it.",
		"%s %s — %s: платформа ещё не завершила создание.", i18n.T(m.what, m.whatRU), quoteCloud(id), word)
	switch {
	case !listed:
		// Not in the last list read: never listed yet, or listed and
		// gone. Neither says it is being made (Астра #1920, #1922).
		res["next"] = i18n.Tf("%s %s is not in the list evo read last: evo does not know its state.",
			"%s %s нет в списке, который evo прочитал последним: evo не знает его состояния.", i18n.T(m.what, m.whatRU), quoteCloud(id))
	case kind == stateOther:
		// A state of no list: evo does not tell whether it is made.
		res["next"] = i18n.Tf("%s %s is %s: evo does not know this state as made or being made.",
			"%s %s — %s: evo не знает, сделан ли ресурс в этом состоянии.", i18n.T(m.what, m.whatRU), quoteCloud(id), word)
	}
	shows, command := madeShows(m, id)
	res["next"] = res["next"].(string) + " " + shows
	if command {
		nextStep(res, m.list, map[string]any{"ids": []any{id}})
	}
	if stderrors.Is(err, context.Canceled) {
		return errAnswer(fmt.Errorf(i18n.T("%s: %w", "%s: %w"), i18n.Tf("%s %s: the wait was cancelled, the platform goes on making it",
			"%s %s: ожидание прервано, платформа продолжает создание", i18n.T(m.what, m.whatRU), quoteCloud(id)), err), res), true
	}
	return toJSON(res), false
}

// madeNote sets the note of m in res: of a resource made when done, else
// the one that does not say it is created.
func madeNote(res map[string]any, m made, done bool) {
	switch {
	case done && m.note != "":
		res["note"] = i18n.T(m.note, m.noteRU)
	case m.pending != "":
		res["note"] = i18n.T(m.pending, m.pendingRU)
	}
}

// The kinds of the state of a resource a create makes (madeKind).
const (
	stateMade = iota
	stateMaking
	stateFailed
	stateOther
)

// madeStates and makingStates are the closed lists of the states of a
// resource made and being made, by the published specifications of the
// network resources (created, creating, updating, deleting, error…;
// list_filters.go, networkStates). A state of neither, nor of error, is
// another: not made («Риск · 1.9 (3)», conclusion 236, У1).
var (
	madeStates   = []string{"created", "updating"}
	makingStates = []string{"creating"}
)

// madeKind is the kind of the state st, whatever its case.
func madeKind(st string) int {
	l := strings.ToLower(st)
	switch {
	case slices.Contains(madeStates, l):
		return stateMade
	case slices.Contains(makingStates, l):
		return stateMaking
	case strings.HasPrefix(l, "error"):
		return stateFailed
	}
	return stateOther
}

// madeState is the state of a resource as its item names it: state, else
// status (a list item may carry both, a create's answer one).
func madeState(item map[string]any) string {
	if st, _ := item["state"].(string); st != "" {
		return st
	}
	st, _ := item["status"].(string)
	return st
}

// mergedItem is the resource as the create answered it with what a later
// read of it says over it: a list item may carry fewer fields. The state
// is the read's alone — a state or status of the create's answer the read
// does not name would say the resource is still being made (Астра #1854).
func mergedItem(was any, read map[string]any) map[string]any {
	out := map[string]any{}
	if m, ok := was.(map[string]any); ok {
		maps.Copy(out, m)
	}
	delete(out, "state")
	delete(out, "status")
	maps.Copy(out, read)
	return out
}

// madeShows names the list that shows the state of the resource id, and
// whether a command carries the id. The command — in the text and as
// next_tool with next_args — is copied as it is, so the id goes into it
// only when it has the form of an id (isUUID); any other id is named in
// the prose, quoted, and no command carries it, in the text or as the next
// step («Риск», conclusion 327, У1 and У2; as vmLeftNote).
func madeShows(m made, id string) (string, bool) {
	if isUUID(id) {
		return i18n.Tf("%s ids=[%s] shows its state.", "Состояние показывает %s ids=[%s].", m.list, id), true
	}
	return i18n.Tf("%s shows its state; the id %s is not of the form of an id, so no command is named with it.",
		"Состояние показывает %s; id %s не той формы, поэтому команда с ним не названа.", m.list, quoteCloud(id)), false
}

// madeShowsText is the text of madeShows alone: a refusal names no next
// step.
func madeShowsText(m made, id string) string {
	s, _ := madeShows(m, id)
	return s
}
