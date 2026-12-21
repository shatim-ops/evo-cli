// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// listPageSize is the documented maximum of limit on compute lists
// (openapi-v3: default 50, maximum 100); listMaxPages bounds the walk.
const (
	listPageSize = 100
	listMaxPages = 100
)

// listProjectScoped fetches every page of a project-scoped list endpoint.
// listRaw is listProjectScoped for answers kept as raw objects.
func listRaw(a *CloudRuAdapter, ctx context.Context, path, projectID string, shape listShape) ([]map[string]any, error) {
	items, err := listProjectPages[map[string]any](a, ctx, path, projectID, shape)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, len(items))
	for i, it := range items {
		out[i] = *it
	}
	return out, nil
}

// listProjectScoped lists a compute collection of the project. The API
// requires project_id there: without one nothing is sent, and the caller
// gets CONFIG_INVALID instead of the API's 422 (release audit, R-06).
func listProjectScoped[T any](a *CloudRuAdapter, ctx context.Context, path, projectID string) ([]*T, error) {
	shape := listCompatible
	if completeListRequested(ctx) {
		shape = listCompleteEnvelope
	}
	return listProjectPages[T](a, ctx, path, projectID, shape)
}

func listProjectPages[T any](a *CloudRuAdapter, ctx context.Context, path, projectID string, shape listShape) ([]*T, error) {
	if projectID == "" {
		return nil, clierrors.ProjectRequired()
	}
	q := url.Values{"project_id": {projectID}}
	for k, v := range NarrowOf(ctx, path) {
		q.Set(k, v)
	}
	items, err := listPages[T](a, ctx, path, q, true, shape)
	if errors.Is(err, errMissingListPage) {
		return nil, invalidListPage(path)
	}
	return items, projectNotVisible(err, projectID)
}

type narrowKey struct{}

// Narrowed is ctx under which the project's list of path is asked with
// query parameter param=value besides its own: the list of a read that
// selects (tools, listSpecs), narrowed by the API as well. Only the list
// of that path under that ctx — a list read for a write or a cleanup has
// no such ctx and stays whole. The caller still checks the items by its
// own rule: the parameter is a speed-up, not the selection.
func Narrowed(ctx context.Context, path, param, value string) context.Context {
	old, _ := ctx.Value(narrowKey{}).(map[string]map[string]string)
	next := make(map[string]map[string]string, len(old)+1)
	for p, q := range old {
		next[p] = q
	}
	q := make(map[string]string, len(old[path])+1)
	for k, v := range old[path] {
		q[k] = v
	}
	q[param] = value
	next[path] = q
	return context.WithValue(ctx, narrowKey{}, next)
}

// NarrowOf are the query parameters Narrowed put on the list of path under
// ctx; nil without any.
func NarrowOf(ctx context.Context, path string) map[string]string {
	m, _ := ctx.Value(narrowKey{}).(map[string]map[string]string)
	return m[path]
}

// projectNotVisible is a 404 on a list of a project: Cloud.ru answers so
// for a project the key does not see, and «resource not found: GET
// /api/v1/vms» read as if the VMs were gone. The refusal names the
// project; its code stays (release plan 1.8, L3; «Риск», conclusion 43, (3)).
func projectNotVisible(err error, projectID string) error {
	var ce *clierrors.CLIError
	if !errors.As(err, &ce) || (ce.Code != clierrors.CodeVMNotFound && ce.Code != clierrors.CodeNotFound) {
		return err
	}
	return clierrors.Wrap(ce.Code,
		i18n.Tf("project %s is not visible to this key: Cloud.ru answered 404 to its list (%s)", "проект %s не виден этому ключу: Cloud.ru ответил 404 на его список (%s)", projectID, ce.Message),
		i18n.T("Check the project and the key: evo whoami names the key, evo project list the projects it sees.",
			"Проверьте проект и ключ: evo whoami называет ключ, evo project list — видимые ему проекты."), err)
}

// listAll walks a compute list by offset with limit=100 until total
// (sending limit=200, as before, is over the documented maximum and left
// projects with more than a page of subnets, floating IPs or images with a
// partial list — docs/internal/api-contract.md §4.5, §4.7). It decodes the
// documented {items,total} envelope; a bare JSON array is taken as the
// whole list. paged=false sends neither limit nor offset (disk-types has
// no such parameters).
func listAll[T any](a *CloudRuAdapter, ctx context.Context, path string, q url.Values, paged bool) ([]*T, error) {
	items, err := listPages[T](a, ctx, path, q, paged, listCompatible)
	if errors.Is(err, errMissingListPage) {
		return nil, invalidListPage(path)
	}
	return items, err
}

var errMissingListPage = i18n.Err("a promised list page was not found", "обещанная страница списка не найдена")
var errListDrift = i18n.Err("the list changed during pagination", "список изменился при чтении страниц")

type incompleteListError struct{ err error }

func (e incompleteListError) Error() string { return e.err.Error() }
func (e incompleteListError) Unwrap() error { return e.err }

// IsIncompleteList reports whether err came from an incomplete, truncated, or
// malformed list response rather than an initial transport or service refusal.
func IsIncompleteList(err error) bool {
	var inc incompleteListError
	return errors.As(err, &inc) || pager.IsIncomplete(err)
}

func invalidListPage(path string) error {
	return incompleteListError{err: clierrors.New(clierrors.CodeAPIError, i18n.Tf("incomplete or invalid list response for %s", "неполный или некорректный список %s", path), hintUnexpectedFormatVerbose())}
}

// A caller that requires completeness needs whole HTTP 200 pages with
// consistent totals and no overlap. It validates the returned rows itself.
type listShape int

const (
	listCompatible listShape = iota
	listComplete
	listCompleteEnvelope
)

func listPages[T any](a *CloudRuAdapter, ctx context.Context, path string, q url.Values, paged bool, shape listShape) ([]*T, error) {
	base := a.firstBackoff()
	for attempt, delay := range [...]time.Duration{0, base / 4, base / 2} {
		if attempt > 0 {
			select {
			case <-ctx.Done():
				return nil, incompleteListError{err: listContextError(path, ctx.Err())}
			case <-time.After(delay):
			}
		}
		items, err := listSnapshot[T](a, ctx, path, q, paged, shape, attempt > 0)
		if err == errListDrift {
			if httpretry.IsOnce(ctx) {
				break
			}
			continue
		}
		// Once a page was inconsistent, a failed restart cannot establish
		// absence, even if the new first request gets a service 404.
		if attempt > 0 && err != nil && !IsIncompleteList(err) {
			if clierrors.Reason(err) == clierrors.CodeNotFound || clierrors.Reason(err) == clierrors.CodeVMNotFound {
				return nil, invalidListPage(path)
			}
			return nil, incompleteListError{err: err}
		}
		return items, err
	}
	return nil, invalidListPage(path)
}

func listContextError(path string, err error) error {
	if errors.Is(err, context.DeadlineExceeded) {
		return clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.Tf("timed out reading %s", "истекло время ожидания ответа %s", path),
			i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите"), err)
	}
	return clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.T("request cancelled", "запрос отменён"), hintCancelled(), err)
}

// Each walk owns its rows, offsets and IDs. A replacement snapshot must
// prove completeness with the same {items, total} envelope.
func listSnapshot[T any](a *CloudRuAdapter, ctx context.Context, path string, q url.Values, paged bool, shape listShape, restart bool) ([]*T, error) {
	if restart {
		shape = listCompleteEnvelope
	}
	complete := shape != listCompatible
	interfaces := paged && path == interfacesPath
	interfaceLimit := 0
	var out []*T
	seen := map[string]int{} // last offset at which each ID appeared
	canRetry := true
	offset := 0
	expectedTotal := -1
	for range listMaxPages {
		if err := ctx.Err(); err != nil {
			return nil, listContextError(path, err)
		}
		pq := url.Values{}
		for k, v := range q {
			pq[k] = v
		}
		if paged {
			pq.Set("limit", fmt.Sprint(listPageSize))
			if offset > 0 {
				pq.Set("offset", fmt.Sprint(offset))
			}
		}
		full := path
		if enc := pq.Encode(); enc != "" {
			full += "?" + enc
		}
		resp, err := a.doWithRetry(ctx, http.MethodGet, full, nil)
		if err != nil {
			// A service 404 after a page that promised more rows leaves the
			// list incomplete. A gateway failure already carries API_ERROR.
			if offset > 0 && (clierrors.Reason(err) == clierrors.CodeNotFound || clierrors.Reason(err) == clierrors.CodeVMNotFound) {
				return nil, errMissingListPage
			}
			if offset > 0 {
				return nil, incompleteListError{err: err}
			}
			return nil, err
		}
		body, err := readListPage(resp, path)
		if err != nil {
			return nil, err
		}
		trimmedBody := bytes.TrimSpace(body)
		if len(trimmedBody) > 0 && trimmedBody[0] == '{' {
			if _, ok := decodeUniqueObject(trimmedBody); !ok {
				return nil, invalidListPage(path)
			}
		}
		page, itemsRaw, envStatus, _ := decodeListEnvelope[T](body)
		if envStatus == listEnvelopeAmbiguous {
			return nil, invalidListPage(path)
		}
		if envStatus == listEnvelopeOK && page.Items != nil {
			if err := pager.RejectPageErrorFields(body, "items", "total", "offset", "limit"); err != nil {
				return nil, pager.Named(path, err)
			}
			// Check the entire page before attributing a mismatch to drift.
			totalVal, hasTotal, totalOK := parseOptionalNonNegInt(page.Total)
			offsetVal, hasOffset, offsetOK := parseOptionalNonNegInt(page.Offset)
			if !totalOK || (complete || expectedTotal >= 0) && !hasTotal || !offsetOK || hasOffset && offsetVal != offset {
				return nil, invalidListPage(path)
			}
			limit, hasLimit, ok := parseOptionalNonNegInt(page.Limit)
			if !ok || hasLimit && (limit == 0 || limit > listPageSize || len(page.Items) > limit) {
				return nil, invalidListPage(path)
			}
			if interfaces {
				// Compute can hide service interfaces after applying LIMIT/OFFSET.
				// Only trust raw windows explicitly reported from the first page.
				if offset == 0 && hasOffset && hasLimit && totalVal > 0 {
					interfaceLimit = limit
				}
				if interfaceLimit > 0 && (!hasOffset || limit != interfaceLimit) {
					return nil, invalidListPage(path)
				}
			}
			var rows []json.RawMessage
			if json.Unmarshal(itemsRaw, &rows) != nil || len(rows) != len(page.Items) {
				return nil, invalidListPage(path)
			}
			// Legacy lists can leave ID validation to the caller. Only retry
			// if every page so far had a total and usable IDs.
			canRetry = canRetry && hasTotal
			fresh := 0
			for i, row := range rows {
				id, ok := listRowID(row)
				if !ok || page.Items[i] == nil {
					return nil, invalidListPage(path)
				}
				if _, valid := projectscope.ValidStrictResourceID(id); !valid {
					if restart {
						return nil, invalidListPage(path)
					}
					canRetry = false
				}
				if key := projectscope.CanonicalResourceIDKey(id); key != "" {
					previous, repeated := seen[key]
					if repeated && previous == offset {
						return nil, invalidListPage(path)
					}
					seen[key] = offset
					if repeated {
						continue
					}
				}
				fresh++
				out = append(out, page.Items[i])
			}
			offset += len(page.Items)
			done, err := offsetPageEnd(len(page.Items), fresh, len(out), offset, totalVal, listPageSize)
			if err != nil {
				// An early empty page can reflect a shrinking collection.
				// A page with no new IDs always fails, even if total changed.
				if canRetry && len(page.Items) == 0 && offset < totalVal {
					return nil, errListDrift
				}
				return nil, pager.Named(path, err)
			}
			changed := hasTotal && (offset > totalVal || expectedTotal >= 0 && totalVal != expectedTotal)
			short := hasTotal && interfaceLimit == 0 && (!paged || done) && len(out) != totalVal
			if changed || short || fresh != len(page.Items) {
				if canRetry {
					return nil, errListDrift
				}
				return nil, invalidListPage(path)
			}
			if hasTotal {
				expectedTotal = totalVal
			}
			if interfaceLimit > 0 && len(out) < totalVal {
				// Skip the whole raw window. When fewer rows were visible than
				// counted, confirm the boundary with an empty page at total.
				// offsetPageEnd rejects empty pages before that boundary.
				if len(page.Items) == 0 {
					return out, nil
				}
				offset = min(offsetVal+interfaceLimit, totalVal)
				continue
			}
			if !paged || done {
				return out, nil
			}
			continue
		}
		var arr []*T
		if err := json.Unmarshal(body, &arr); err == nil {
			if shape == listCompleteEnvelope || arr == nil || offset != 0 || (complete && paged && len(arr) >= listPageSize) {
				return nil, invalidListPage(path)
			}
			var ids []struct {
				ID string `json:"id"`
			}
			idsErr := json.Unmarshal(body, &ids)
			if idsErr != nil && complete {
				return nil, invalidListPage(path)
			}
			arrSeen := map[string]bool{}
			for i, item := range arr {
				if item == nil {
					return nil, invalidListPage(path)
				}
				if idsErr == nil && i < len(ids) {
					if key := projectscope.CanonicalResourceIDKey(ids[i].ID); key != "" {
						if arrSeen[key] {
							return nil, invalidListPage(path)
						}
						arrSeen[key] = true
					}
				}
			}
			return arr, nil
		}
		return nil, incompleteListError{err: clierrors.New(clierrors.CodeAPIError, i18n.Tf("failed to decode list response for %s", "не удалось разобрать список %s", path), hintUnexpectedFormatVerbose())}
	}
	// Past listMaxPages the list is cut short: an error, as pager.All
	// gives, not a partial list without a word (QA-9).
	return nil, pager.Named(path, pager.TooManyPages(listMaxPages))
}

// Decode IDs without letting a repeated JSON key hide a malformed row.
func listRowID(row json.RawMessage) (string, bool) {
	fields, ok := decodeUniqueObject(row)
	if !ok {
		return "", false
	}
	for name, raw := range fields {
		if strings.EqualFold(name, "id") {
			var id string
			err := json.Unmarshal(raw, &id)
			return id, err == nil
		}
	}
	return "", true
}

type listEnvelope[T any] struct {
	Items  []*T            `json:"items"`
	Total  json.RawMessage `json:"total"`
	Offset json.RawMessage `json:"offset"`
	Limit  json.RawMessage `json:"limit"`
}

type listEnvelopeStatus int

const (
	listEnvelopeOK listEnvelopeStatus = iota
	listEnvelopeNotObject
	listEnvelopeAmbiguous
	listEnvelopeInvalid
)

type completeListKey struct{}

// WithCompleteList marks ctx so compute list reads (VMs, images, disks,
// backups, floating IPs) require explicit total pagination metadata on every
// page, failing closed with API_ERROR when a strict inventory response omits
// total or uses an incomplete page shape.
func WithCompleteList(ctx context.Context) context.Context {
	return context.WithValue(ctx, completeListKey{}, true)
}

func completeListRequested(ctx context.Context) bool {
	strict, _ := ctx.Value(completeListKey{}).(bool)
	return strict
}

// decodeListEnvelope parses a top-level JSON list envelope object and rejects
// duplicate or case-conflicting pagination keys (such as "total" and
// "Total" in the same object), which encoding/json would otherwise resolve
// silently to the last value.
func decodeListEnvelope[T any](body []byte) (listEnvelope[T], json.RawMessage, listEnvelopeStatus, error) {
	var env listEnvelope[T]
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 || trimmed[0] != '{' {
		return env, nil, listEnvelopeNotObject, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil {
		return env, nil, listEnvelopeInvalid, err
	}
	if d, ok := tok.(json.Delim); !ok || d != '{' {
		return env, nil, listEnvelopeNotObject, nil
	}
	var (
		itemsRaw   json.RawMessage
		seenItems  bool
		seenTotal  bool
		seenOffset bool
	)
	for dec.More() {
		keyTok, err := dec.Token()
		if err != nil {
			return env, nil, listEnvelopeInvalid, err
		}
		key, ok := keyTok.(string)
		if !ok {
			return env, nil, listEnvelopeInvalid, nil
		}
		var val json.RawMessage
		if err := dec.Decode(&val); err != nil {
			return env, nil, listEnvelopeInvalid, err
		}
		switch {
		case strings.EqualFold(key, "items"):
			if seenItems {
				return env, nil, listEnvelopeAmbiguous, nil
			}
			seenItems = true
			itemsRaw = val
		case strings.EqualFold(key, "total"):
			if seenTotal {
				return env, nil, listEnvelopeAmbiguous, nil
			}
			seenTotal = true
			env.Total = val
		case strings.EqualFold(key, "offset"):
			if seenOffset {
				return env, nil, listEnvelopeAmbiguous, nil
			}
			seenOffset = true
			env.Offset = val
		case strings.EqualFold(key, "limit"):
			if env.Limit != nil {
				return env, nil, listEnvelopeAmbiguous, nil
			}
			env.Limit = val
		}
	}
	if _, err := dec.Token(); err != nil {
		return env, nil, listEnvelopeInvalid, err
	}
	if _, err := dec.Token(); err != io.EOF {
		return env, nil, listEnvelopeInvalid, nil
	}
	if seenItems {
		if err := json.Unmarshal(itemsRaw, &env.Items); err != nil {
			return env, nil, listEnvelopeInvalid, err
		}
	}
	return env, itemsRaw, listEnvelopeOK, nil
}

func parseOptionalNonNegInt(raw json.RawMessage) (val int, present, ok bool) {
	if raw == nil {
		return 0, false, true
	}
	b := bytes.TrimSpace(raw)
	if len(b) == 0 || b[0] < '0' || b[0] > '9' {
		return 0, true, false
	}
	if err := json.Unmarshal(b, &val); err != nil || val < 0 {
		return 0, true, false
	}
	return val, true, true
}

func readListPage(resp *http.Response, path string) ([]byte, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxListBody+1))
	if err != nil {
		if errors.Is(err, context.Canceled) {
			return nil, clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.T("request cancelled", "запрос отменён"), hintCancelled(), err)
		}
		var timeout net.Error
		if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
			return nil, clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.Tf("timed out reading %s", "истекло время ожидания ответа %s", path),
				i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите"), err)
		}
		return nil, incompleteListError{err: clierrors.Wrap(clierrors.CodeAPIError, i18n.Tf("failed to read response for %s", "не удалось прочитать ответ %s", path), hintUnexpectedFormat(), err)}
	}

	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" || len(body) > maxListBody || resp.ContentLength > 0 && int64(len(body)) != resp.ContentLength {
		return nil, invalidListPage(path)
	}
	return body, nil
}

// offsetPageEnd decides after a page of an offset walk whether the list is
// read: items is the size of the page, fresh how many of them were not read
// before, read how many the list has now, offset the next offset, total the
// answer's total (0: not given). A list read only in part is an error, not
// a shorter list: evo deletes what is left over and counts from it
// (break r4, R4-2…R4-5).
//
// With a total: a page of items already read is an error (the server
// ignores the offset, QA-9: 300 items, 100 distinct) — checked before the
// offset reaches the total, or such a server with total=2*pageSize would
// give half the list as the whole one (REL-2); offset at the total ends
// the list; an empty page before it is an error. Without one: an empty
// page or a page shorter than pageSize ends it, a page of items already
// read is an error.
func offsetPageEnd(items, fresh, read, offset, total, pageSize int) (bool, error) {
	if total > 0 {
		switch {
		case items > 0 && fresh == 0:
			return false, pager.NoNewItems(read, total)
		case offset >= total:
			return true, nil
		case items == 0:
			return false, pager.EmptyPage(read, total)
		}
		return false, nil
	}
	switch {
	case items == 0:
		return true, nil
	case fresh == 0:
		return false, pager.NoNewItems(read, -1)
	}
	return items < pageSize, nil
}

// ListVMsInProject lists VMs scoped to a project (the /vms endpoint requires
// project_id in this tenant). When WithCompleteList(ctx) is set, every page
// must use the paginated {items, total} envelope (listCompleteEnvelope) and
// every row must carry a usable ID.
func (a *CloudRuAdapter) ListVMsInProject(ctx context.Context, projectID string) ([]*VM, error) {
	const path = "/api/v1/vms"
	shape := listCompatible
	complete := completeListRequested(ctx)
	if complete {
		shape = listCompleteEnvelope
	}
	vms, err := listProjectPages[VM](a, ctx, path, projectID, shape)
	if err != nil {
		return nil, err
	}
	filtered := make([]*VM, 0, len(vms))
	for _, vm := range vms {
		if complete && (vm == nil || strings.TrimSpace(vm.ID) == "") {
			return nil, invalidListPage(path)
		}
		if vm != nil && !vm.MatchesProject(projectID) {
			continue
		}
		filtered = append(filtered, vm)
	}
	return filtered, nil
}

// DeleteVMInProject deletes a VM by ID, passing project_id.
func (a *CloudRuAdapter) DeleteVMInProject(ctx context.Context, id, projectID string) error {
	path := fmt.Sprintf("/api/v1/vms/%s", seg(id))
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	resp, err := a.doWithRetry(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// AddSecurityGroupRule creates one rule via
// POST /api/v1/security-groups/{id}/rules and returns it as created. The
// documented answer is 201 with the rule (id required); a body that does not
// decode yields a rule without an ID rather than an error — the rule exists.
func (a *CloudRuAdapter) AddSecurityGroupRule(ctx context.Context, sgID, projectID string, rule SGRule) (*SGRule, error) {
	body, err := json.Marshal(rule)
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to marshal SG rule", "не удалось сформировать правило группы безопасности"), i18n.T("Check parameters", "Проверьте параметры"), err)
	}
	path := fmt.Sprintf("/api/v1/security-groups/%s/rules", seg(sgID))
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	resp, err := a.doWithRetry(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var created SGRule
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxErrorBody)).Decode(&created); err != nil {
		created = SGRule{}
	}
	return &created, nil
}

const (
	// sgRulesPageSize is the API's maximum limit for the rules list.
	sgRulesPageSize = 100
	// sgRulesMaxPages bounds the walk: a server that keeps answering full
	// pages must not keep the CLI looping.
	sgRulesMaxPages = 100
	maxListBody     = 8 << 20
)

type cleanupRuleReadKey struct{}

// ReadSecurityGroupRulesForCleanup requires a complete listing before using
// the absence of a rule as proof. Forwarding the context keeps the same
// contract through CloudAPI decorators.
// projectID is set only when the caller has established the group's project.
// Without it a 404 cannot confirm that the group and its rules are gone.
func ReadSecurityGroupRulesForCleanup(ctx context.Context, cloud CloudAPI, sgID, projectID string) ([]*SGRule, error) {
	return cloud.ListSecurityGroupRules(context.WithValue(ctx, cleanupRuleReadKey{}, projectID), sgID)
}

// ReadSecurityGroupRulesComplete requires a complete, non-overlapping listing
// of a security group's rules before planning or verifying port changes. A 404
// stays an error because no project is supplied for absence confirmation.
func ReadSecurityGroupRulesComplete(ctx context.Context, cloud CloudAPI, sgID string) ([]*SGRule, error) {
	return ReadSecurityGroupRulesForCleanup(ctx, cloud, sgID, "")
}

// ListSecurityGroupRules lists a group's rules via
// GET /api/v1/security-groups/{id}/rules, following offset pages. The group
// list (GET /api/v1/security-groups) carries only rule counts. The walk
// ends as listAll's does (offsetPageEnd); past sgRulesMaxPages, on an empty
// page before the total or on a page of rules already read the list is not
// complete — an error: deploy and destroy decide from it which rule to add
// or delete (break r4, R4-4, R4-5).
func (a *CloudRuAdapter) ListSecurityGroupRules(ctx context.Context, sgID string) ([]*SGRule, error) {
	projectID, strict := ctx.Value(cleanupRuleReadKey{}).(string)
	expectedTotal := -1
	var out []*SGRule
	seen := map[string]bool{}
	offset := 0
	base := fmt.Sprintf("/api/v1/security-groups/%s/rules", seg(sgID))
	for range sgRulesMaxPages {
		path := fmt.Sprintf("%s?offset=%d&limit=%d", base, offset, sgRulesPageSize)
		resp, err := a.doWithRetry(ctx, http.MethodGet, path, nil)
		if err != nil {
			// A missing later page contradicts a previously visible group.
			// A first-page service 404 can also mean the group is hidden.
			if offset > 0 && clierrors.Reason(err) == clierrors.CodeNotFound {
				return nil, invalidListPage(base)
			}
			if offset == 0 && projectID != "" && errors.Is(err, errRuleGroupMissing) {
				absent, checkErr := a.groupAbsentInProject(ctx, projectID, sgID)
				if checkErr != nil {
					return nil, checkErr
				}
				if absent {
					return nil, nil
				}
			}
			return nil, err
		}
		body, err := readListPage(resp, base)
		if err != nil {
			return nil, err
		}
		page, _, envStatus, err := decodeListEnvelope[SGRule](body)
		if envStatus == listEnvelopeAmbiguous || envStatus == listEnvelopeNotObject {
			return nil, invalidListPage(base)
		}
		if err != nil {
			return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to decode security group rules", "не удалось разобрать правила группы безопасности"), hintUnexpectedFormatVerbose(), err)
		}
		if envStatus != listEnvelopeOK || page.Items == nil {
			return nil, invalidListPage(base)
		}
		total, hasTotal, totalOK := parseOptionalNonNegInt(page.Total)
		pageOffset, hasOffset, offsetOK := parseOptionalNonNegInt(page.Offset)
		if !totalOK || !offsetOK || (hasOffset && pageOffset != offset) {
			return nil, invalidListPage(base)
		}
		if strict || hasTotal {
			if !hasTotal || total < offset+len(page.Items) || (expectedTotal >= 0 && total != expectedTotal) {
				return nil, invalidListPage(base)
			}
			expectedTotal = total
		} else if expectedTotal >= 0 {
			return nil, invalidListPage(base)
		}
		fresh := 0
		for i := range page.Items {
			if page.Items[i] == nil {
				return nil, invalidListPage(base)
			}
			id := page.Items[i].ID
			if id == "" || strings.TrimSpace(id) != id {
				return nil, invalidListPage(base)
			}
			key := strings.ToLower(id)
			if strict && seen[key] {
				return nil, invalidListPage(base)
			}
			if seen[key] {
				continue
			}
			seen[key] = true
			fresh++
			out = append(out, page.Items[i])
		}
		if fresh != len(page.Items) && fresh != 0 {
			return nil, invalidListPage(base)
		}
		offset += len(page.Items)
		done, err := offsetPageEnd(len(page.Items), fresh, len(out), offset, total, sgRulesPageSize)
		if err != nil {
			return nil, pager.Named(base, err)
		}
		if done {
			if expectedTotal >= 0 && len(out) != expectedTotal {
				return nil, invalidListPage(base)
			}
			return out, nil
		}
	}
	return nil, pager.Named(base, pager.TooManyPages(sgRulesMaxPages))
}

var errRuleGroupMissing = i18n.Err("compute reported a missing security group", "сервис вычислений сообщил об отсутствующей группе безопасности")

// Compute uses both JSON objects and arrays for resource errors. Only an
// explicit not-found message can trigger the independent inventory read.
func ruleGroupMissingReply(resp *http.Response) bool {
	defer resp.Body.Close()
	if resp.Header.Get("Content-Range") != "" {
		return false
	}
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	if err != nil || len(body) > maxErrorBody || (resp.ContentLength > 0 && int64(len(body)) != resp.ContentLength) {
		return false
	}
	code, message, ok := computeRefusal(body)
	if !ok {
		return false
	}
	if code != nil {
		var value string
		if json.Unmarshal(code, &value) != nil || value != "security_group_not_found" {
			return false
		}
	}
	switch message {
	case "security group not found", "security group with this id is not found":
		return true
	}
	return false
}

type expectedProjectKey struct{}

// WithExpectedProject attaches the operation's established project ID to ctx so
// strict absence checks (such as HTTP 410 Gone) reject replies naming another
// project.
func WithExpectedProject(ctx context.Context, projectID string) context.Context {
	projectID = strings.TrimSpace(projectID)
	if projectID == "" {
		return ctx
	}
	return context.WithValue(ctx, expectedProjectKey{}, projectID)
}

func expectedProjectFrom(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	p, _ := ctx.Value(expectedProjectKey{}).(string)
	return strings.TrimSpace(p)
}

// parseRefusalFields decodes a single JSON error object once, normalizing keys
// to lowercase and rejecting duplicate keys (case-insensitive) and gateway
// error_msg fields.
func parseRefusalFields(body []byte) (map[string]json.RawMessage, bool) {
	object := singleRefusalObject(body)
	if object == nil {
		return nil, false
	}
	rawFields, ok := decodeUniqueObject(object)
	if !ok {
		return nil, false
	}
	fields := make(map[string]json.RawMessage, len(rawFields))
	for name, val := range rawFields {
		lower := strings.ToLower(strings.TrimSpace(name))
		if lower == "error_msg" {
			return nil, false
		}
		fields[lower] = val
	}
	return fields, true
}

// A gateway field or repeated key makes the source or meaning of the
// error ambiguous. Unmarshal alone would accept the last value.
func computeRefusal(body []byte) (code json.RawMessage, message string, ok bool) {
	_, code, message, ok = computeRefusalFields(body)
	return code, message, ok
}

func computeRefusalFields(body []byte) (fields map[string]json.RawMessage, code json.RawMessage, message string, ok bool) {
	fields, ok = parseRefusalFields(body)
	if !ok {
		return nil, nil, "", false
	}
	if json.Unmarshal(fields["message"], &message) != nil {
		return nil, nil, "", false
	}
	normMsg := strings.ToLower(strings.TrimSpace(message))
	if rawDetail, hasDetail := fields["detail"]; hasDetail {
		var detail string
		if json.Unmarshal(rawDetail, &detail) != nil || strings.ToLower(strings.TrimSpace(detail)) != normMsg {
			return nil, nil, "", false
		}
	}
	return fields, fields["code"], normMsg, true
}

func decodeUniqueObject(raw []byte) (map[string]json.RawMessage, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return nil, false
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, false
	}
	fields := map[string]json.RawMessage{}
	seenLower := map[string]bool{}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, false
		}
		name, ok := key.(string)
		if !ok {
			return nil, false
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		if _, duplicate := fields[name]; duplicate || seenLower[lower] {
			return nil, false
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return nil, false
		}
		fields[name] = value
		seenLower[lower] = true
	}
	return fields, true
}

const maxRefusalWalkDepth = 8

func isProjectIDKey(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "project_id", "projectid", "project_uuid", "projectuuid":
		return true
	}
	return false
}

func isProjectObjectIDKey(name string) bool {
	switch strings.ToLower(strings.TrimSpace(name)) {
	case "id", "uuid", "project_id", "projectid", "project_uuid", "projectuuid":
		return true
	}
	return false
}

// extractObjectProjectID inspects top-level project identity fields (including
// project_id, projectId, projectID, project_uuid, and nested project.* objects)
// on a raw JSON object. It returns ok=false when any project field is invalid
// (non-string), contains duplicate keys, or carries conflicting project IDs.
func extractObjectProjectID(fields map[string]json.RawMessage) (string, bool) {
	var resolvedRaw, resolvedCanon string
	record := func(trimmed []byte) bool {
		var got string
		if json.Unmarshal(trimmed, &got) != nil {
			return false
		}
		got = strings.TrimSpace(got)
		if got == "" {
			return true
		}
		canon := projectscope.Canonical(got)
		if resolvedCanon == "" {
			resolvedCanon = canon
			resolvedRaw = got
			return true
		}
		return resolvedCanon == canon
	}
	for name, raw := range fields {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		switch {
		case isProjectIDKey(name):
			if !record(trimmed) {
				return "", false
			}
		case strings.ToLower(strings.TrimSpace(name)) == "project":
			if !walkProjectValue(trimmed, 0, record) {
				return "", false
			}
		}
	}
	return resolvedRaw, true
}

func walkProjectValue(trimmed []byte, depth int, visit func([]byte) bool) bool {
	if depth > maxRefusalWalkDepth {
		return false
	}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	if trimmed[0] == '{' {
		sub, ok := decodeUniqueObject(trimmed)
		if !ok {
			return false
		}
		for k, raw := range sub {
			vt := bytes.TrimSpace(raw)
			if len(vt) == 0 || bytes.Equal(vt, []byte("null")) {
				continue
			}
			switch {
			case isProjectObjectIDKey(k):
				if !visit(vt) {
					return false
				}
			case strings.ToLower(strings.TrimSpace(k)) == "project":
				if !walkProjectValue(vt, depth+1, visit) {
					return false
				}
			default:
				if !walkProjectNested(vt, depth+1, visit) {
					return false
				}
			}
		}
		return true
	}
	return visit(trimmed)
}

func walkProjectNested(trimmed []byte, depth int, visit func([]byte) bool) bool {
	if depth > maxRefusalWalkDepth {
		return false
	}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	switch trimmed[0] {
	case '{':
		sub, ok := decodeUniqueObject(trimmed)
		if !ok {
			return false
		}
		for k, raw := range sub {
			vt := bytes.TrimSpace(raw)
			if len(vt) == 0 || bytes.Equal(vt, []byte("null")) {
				continue
			}
			switch {
			case isProjectIDKey(k):
				if !visit(vt) {
					return false
				}
			case strings.ToLower(strings.TrimSpace(k)) == "project":
				if !walkProjectValue(vt, depth+1, visit) {
					return false
				}
			default:
				if !walkProjectNested(vt, depth+1, visit) {
					return false
				}
			}
		}
	case '[':
		var elems []json.RawMessage
		if json.Unmarshal(trimmed, &elems) != nil {
			return false
		}
		for _, el := range elems {
			if !walkProjectNested(bytes.TrimSpace(el), depth+1, visit) {
				return false
			}
		}
	}
	return true
}

// refusalIdentityMatches verifies that any resource ID or project ID carried in
// a refusal body agrees with the requested target and established project.
func refusalIdentityMatches(fields map[string]json.RawMessage, resourceKind, wantID, wantProject string) bool {
	seenProject := projectscope.Canonical(wantProject)
	return checkRefusalObject(fields, resourceKind, projectscope.Canonical(wantID), &seenProject, 0)
}

func checkRefusalObject(fields map[string]json.RawMessage, resourceKind, wantID string, seenProject *string, depth int) bool {
	if depth > maxRefusalWalkDepth {
		return false
	}
	for name, raw := range fields {
		trimmed := bytes.TrimSpace(raw)
		if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
			continue
		}
		lower := strings.ToLower(strings.TrimSpace(name))
		switch {
		case isProjectIDKey(lower):
			if !matchRefusalProjectValue(trimmed, seenProject) {
				return false
			}
		case lower == "project":
			if !checkRefusalProjectValue(trimmed, resourceKind, wantID, seenProject, depth+1) {
				return false
			}
		case lower == "id" || lower == "resource_id" || lower == "resourceid" || lower == "uuid":
			if !matchRefusalResourceID(trimmed, wantID) {
				return false
			}
		case lower == "disk_id" || lower == "diskid" || lower == "volume_id" || lower == "volumeid":
			if resourceKind != "disk" {
				var got string
				if json.Unmarshal(trimmed, &got) != nil || strings.TrimSpace(got) != "" {
					return false
				}
				continue
			}
			if !matchRefusalResourceID(trimmed, wantID) {
				return false
			}
		case lower == "floating_ip_id" || lower == "floatingipid":
			if resourceKind != "floating_ip" {
				var got string
				if json.Unmarshal(trimmed, &got) != nil || strings.TrimSpace(got) != "" {
					return false
				}
				continue
			}
			if !matchRefusalResourceID(trimmed, wantID) {
				return false
			}
		default:
			if !checkRefusalNested(trimmed, resourceKind, wantID, seenProject, depth+1) {
				return false
			}
		}
	}
	return true
}

func checkRefusalProjectValue(trimmed []byte, resourceKind, wantID string, seenProject *string, depth int) bool {
	if depth > maxRefusalWalkDepth {
		return false
	}
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return true
	}
	if trimmed[0] == '{' {
		sub, ok := decodeUniqueObject(trimmed)
		if !ok {
			return false
		}
		for k, raw := range sub {
			vt := bytes.TrimSpace(raw)
			if len(vt) == 0 || bytes.Equal(vt, []byte("null")) {
				continue
			}
			lower := strings.ToLower(strings.TrimSpace(k))
			switch {
			case isProjectObjectIDKey(lower):
				if !matchRefusalProjectValue(vt, seenProject) {
					return false
				}
			case lower == "project":
				if !checkRefusalProjectValue(vt, resourceKind, wantID, seenProject, depth+1) {
					return false
				}
			case lower == "resource_id" || lower == "resourceid":
				if !matchRefusalResourceID(vt, wantID) {
					return false
				}
			case lower == "disk_id" || lower == "diskid" || lower == "volume_id" || lower == "volumeid":
				if resourceKind != "disk" {
					var got string
					if json.Unmarshal(vt, &got) != nil || strings.TrimSpace(got) != "" {
						return false
					}
					continue
				}
				if !matchRefusalResourceID(vt, wantID) {
					return false
				}
			case lower == "floating_ip_id" || lower == "floatingipid":
				if resourceKind != "floating_ip" {
					var got string
					if json.Unmarshal(vt, &got) != nil || strings.TrimSpace(got) != "" {
						return false
					}
					continue
				}
				if !matchRefusalResourceID(vt, wantID) {
					return false
				}
			default:
				if !checkRefusalNested(vt, resourceKind, wantID, seenProject, depth+1) {
					return false
				}
			}
		}
		return true
	}
	return matchRefusalProjectValue(trimmed, seenProject)
}

func checkRefusalNested(trimmed []byte, resourceKind, wantID string, seenProject *string, depth int) bool {
	if len(trimmed) == 0 {
		return true
	}
	switch trimmed[0] {
	case '{':
		sub, ok := decodeUniqueObject(trimmed)
		if !ok {
			return false
		}
		return checkRefusalObject(sub, resourceKind, wantID, seenProject, depth)
	case '[':
		if depth > maxRefusalWalkDepth {
			return false
		}
		var elems []json.RawMessage
		if json.Unmarshal(trimmed, &elems) != nil {
			return false
		}
		for _, el := range elems {
			if !checkRefusalNested(bytes.TrimSpace(el), resourceKind, wantID, seenProject, depth+1) {
				return false
			}
		}
	}
	return true
}

func matchRefusalResourceID(trimmed []byte, wantID string) bool {
	var got string
	if json.Unmarshal(trimmed, &got) != nil {
		return false
	}
	got = projectscope.Canonical(got)
	if got == "" {
		return true
	}
	return wantID != "" && got == wantID
}

func matchRefusalProjectValue(trimmed []byte, seenProject *string) bool {
	var got string
	if json.Unmarshal(trimmed, &got) != nil {
		return false
	}
	got = projectscope.Canonical(got)
	if got == "" {
		return true
	}
	if *seenProject == "" {
		*seenProject = got
		return true
	}
	return got == *seenProject
}

// Compute wraps some resource errors in a one-element array.
func singleRefusalObject(body []byte) []byte {
	body = bytes.TrimSpace(body)
	if len(body) > 0 && body[0] == '[' {
		var entries []json.RawMessage
		if json.Unmarshal(body, &entries) != nil || len(entries) != 1 {
			return nil
		}
		body = bytes.TrimSpace(entries[0])
	}
	if len(body) == 0 || body[0] != '{' || !json.Valid(body) {
		return nil
	}
	return body
}

// groupAbsentInProject requires an unfiltered, complete list of the recorded
// project, distinct IDs, and a matching project on every row that supplies it.
func (a *CloudRuAdapter) groupAbsentInProject(ctx context.Context, projectID, sgID string) (bool, error) {
	groups, err := a.completeSecurityGroups(ctx, projectID)
	if err != nil {
		return false, err
	}
	for _, group := range groups {
		if projectscope.SameResourceID(group.ID, sgID) {
			return false, nil
		}
	}
	return true, nil
}

// ReadSecurityGroupsForCleanup ignores narrowed list filters. A JSON null,
// a truncated response or a row of another project cannot settle a receipt.
func ReadSecurityGroupsForCleanup(ctx context.Context, cloud CloudAPI, projectID string) ([]*SecurityGroup, error) {
	return cloud.ListSecurityGroups(context.WithValue(ctx, cleanupGroupsKey{}, true), projectID)
}

type cleanupGroupsKey struct{}

func (a *CloudRuAdapter) completeSecurityGroups(ctx context.Context, projectID string) ([]*SecurityGroup, error) {
	const path = "/api/v1/security-groups"
	if projectID == "" {
		return nil, clierrors.ProjectRequired()
	}
	groups, err := listPages[SecurityGroup](a, ctx, path, url.Values{"project_id": {projectID}}, true, listCompleteEnvelope)
	if errors.Is(err, errMissingListPage) {
		return nil, invalidListPage(path)
	}
	if err != nil {
		return nil, err
	}
	for _, group := range groups {
		if group == nil || group.ID == "" || strings.TrimSpace(group.ID) != group.ID {
			return nil, invalidListPage(path)
		}
		if group.projectID != nil {
			var owner string
			if json.Unmarshal(group.projectID, &owner) != nil || owner != projectID {
				return nil, invalidListPage(path)
			}
		}
	}
	return groups, nil
}

// DeleteSecurityGroupRule deletes one rule via
// DELETE /api/v1/security-groups/{id}/rules/{rule_id} (204; 404 when the
// rule is gone, which the adapter reports as CodeNotFound).
func (a *CloudRuAdapter) DeleteSecurityGroupRule(ctx context.Context, sgID, ruleID string) error {
	path := fmt.Sprintf("/api/v1/security-groups/%s/rules/%s", seg(sgID), seg(ruleID))
	resp, err := a.doWithRetry(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// ListDiskTypes lists disk types via GET /api/v1/disk-types.
func (a *CloudRuAdapter) ListDiskTypes(ctx context.Context, projectID string) ([]*DiskType, error) {
	q := url.Values{}
	if projectID != "" {
		q.Set("project_id", projectID)
	}
	return listAll[DiskType](a, ctx, "/api/v1/disk-types", q, false)
}

// ListSubnets lists subnets via GET /api/v1/subnets.
// When WithCompleteList(ctx) is set, every page must use the paginated
// {items, total} envelope (listCompleteEnvelope) and every row must carry a
// usable ID.
func (a *CloudRuAdapter) ListSubnets(ctx context.Context, projectID string) ([]*Subnet, error) {
	const path = "/api/v1/subnets"
	subnets, err := listProjectScoped[Subnet](a, ctx, path, projectID)
	if err != nil {
		return nil, err
	}
	if completeListRequested(ctx) {
		for _, sn := range subnets {
			if sn == nil || strings.TrimSpace(sn.ID) == "" {
				return nil, invalidListPage(path)
			}
		}
	}
	return subnets, nil
}

// ListSecurityGroups lists security groups via GET /api/v1/security-groups.
func (a *CloudRuAdapter) ListSecurityGroups(ctx context.Context, projectID string) ([]*SecurityGroup, error) {
	if strict, _ := ctx.Value(cleanupGroupsKey{}).(bool); strict {
		return a.completeSecurityGroups(ctx, projectID)
	}
	return listProjectPages[SecurityGroup](a, ctx, "/api/v1/security-groups", projectID, listComplete)
}

// ListFloatingIPs lists floating IPs via GET /api/v1/floating-ips.
// When WithCompleteList(ctx) is set, every page must use the paginated
// {items, total} envelope (listCompleteEnvelope) and every row must carry a
// usable ID so an unidentifiable row cannot hide ambiguity in strict inventory.
func (a *CloudRuAdapter) ListFloatingIPs(ctx context.Context, projectID string) ([]*FloatingIP, error) {
	const path = "/api/v1/floating-ips"
	shape := listCompatible
	complete := completeListRequested(ctx)
	if complete {
		shape = listCompleteEnvelope
	}
	fips, err := listProjectPages[FloatingIP](a, ctx, path, projectID, shape)
	if err != nil {
		return nil, err
	}
	if complete {
		for _, fip := range fips {
			if fip == nil || strings.TrimSpace(fip.ID) == "" {
				return nil, invalidListPage(path)
			}
		}
	}
	return fips, nil
}

// AttachFloatingIP binds an existing floating IP to a VM interface via
// PUT /api/v1/floating-ips/{id} (floating-IP "variant B": attach after the VM
// is running). Returns the updated floating IP.
func (a *CloudRuAdapter) AttachFloatingIP(ctx context.Context, fipID, projectID, interfaceID, name string) (*FloatingIP, error) {
	path := fmt.Sprintf("/api/v1/floating-ips/%s", seg(fipID))
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	body, err := json.Marshal(map[string]string{"interface_id": interfaceID, "name": name})
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to marshal attach request", "не удалось сформировать запрос на привязку floating IP"), i18n.T("Check parameters", "Проверьте параметры"), err)
	}
	resp, err := a.doWithRetry(ctx, http.MethodPut, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var fip FloatingIP
	if err := json.NewDecoder(resp.Body).Decode(&fip); err != nil {
		// PUT may return 204/empty; leave ID empty so callers verify binding via control read.
		return &FloatingIP{}, nil
	}
	return &fip, nil
}

// DeleteFloatingIP releases a floating IP via DELETE /api/v1/floating-ips/{id}.
func (a *CloudRuAdapter) DeleteFloatingIP(ctx context.Context, fipID, projectID string) error {
	path := fmt.Sprintf("/api/v1/floating-ips/%s", seg(fipID))
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	resp, err := a.doWithRetry(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}
