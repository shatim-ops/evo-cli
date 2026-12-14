// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package audit is a client for the Cloud.ru Audit Logging API
// (https://audit.api.cloud.ru). IAM Bearer auth. Project is in the PATH
// (/events/list/{projectId}). Contract confirmed live — the API validated our
// request and returned "timestamps must end with 'Z' or a valid timezone
// offset" for start/end, i.e. RFC3339 (protobuf Timestamp), NOT Unix ms.
//
//	GET /events/list/{projectId}?start=&end=&limit=&nextPageToken=
//
// The page size is "limit" (spec, at most 500): an unknown parameter such
// as pageSize is answered 415 before the access check (register AUD-2).
//
// Recommended window: ≤30min for chatty projects, 1-3h for quiet ones.
package audit

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
)

const defaultBaseURL = "https://audit.api.cloud.ru"

// Client talks to the Audit Logging API.
type Client struct {
	http      *http.Client
	base      string
	token     string
	projectID string
}

// New builds a client. baseURL empty → defaultBaseURL.
func New(token, projectID, baseURL string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &Client{http: httpretry.NewClient(60 * time.Second), base: strings.TrimRight(baseURL, "/"), token: token, projectID: projectID}
}

// ProjectID exposes the configured project.
func (c *Client) ProjectID() string { return c.projectID }

func (c *Client) do(ctx context.Context, path string, q url.Values) ([]byte, int, error) {
	u := c.base + path
	if len(q) > 0 {
		u += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Accept", "application/json")
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf(i18n.T("audit request failed: %w", "запрос к audit не удался: %w"), err)
	}
	defer resp.Body.Close()
	return httpretry.ReadAPIResponse(req, resp, 0)
}

// MaxPageSize is the largest limit the API takes.
const MaxPageSize = 500

func (c *Client) apiError(status int, body []byte) error {
	// Access to audit logs is opened by Cloud.ru support («Доступ к
	// функциональности ограничен. Чтобы получать аудит-логи, обратитесь в
	// техническую поддержку» — docs, «Получить аудит-логи»). The API then
	// answers 401 to a valid token (register AUD-1): not a reason to log in
	// again. A 403 may as well be a role without access to the logs.
	if status == http.StatusForbidden {
		return clierrors.CloudNote(clierrors.CodeAPIError, "audit", status,
			i18n.T("no access to audit logs: the key's role lacks it, or audit logging is not enabled for the project",
				"нет доступа к аудит-логам: у роли ключа нет прав на них или аудит не включён для проекта"),
			i18n.T("Check the role of the service account in the Cloud.ru console; if it has access, audit logs are enabled by Cloud.ru support.",
				"Проверьте роль сервисного аккаунта в консоли Cloud.ru; если права есть — доступ к аудит-логам включает поддержка Cloud.ru."))
	}
	if status == http.StatusTooManyRequests {
		return clierrors.CloudNote(clierrors.CodeAPIRateLimited, "audit", status,
			i18n.T("audit API rate limit", "превышена частота запросов к аудиту"),
			i18n.T("Retry in a minute.", "Повторите через минуту."))
	}
	if status == http.StatusUnauthorized {
		return clierrors.CloudNote(clierrors.CodeAPIError, "audit", status,
			i18n.T("audit logging is not enabled for the project", "аудит не включён для проекта"),
			i18n.T("Access to audit logs is enabled by Cloud.ru support: contact it (the key itself is valid if other commands work).",
				"Доступ к аудит-логам включает поддержка Cloud.ru — обратитесь в неё (сам ключ в порядке, если другие команды работают)."))
	}
	clean := clierrors.SanitizeCloudBodyWithExtra(string(body), c.token)
	msg := clean
	if !clierrors.IsOmittedBody(clean) {
		var e struct {
			Message string `json:"message"`
			Error   string `json:"error"`
		}
		if json.Unmarshal([]byte(clean), &e) == nil {
			msg = e.Message
			if msg == "" {
				msg = e.Error
			}
		} else {
			msg = ""
		}
		if msg == "" {
			msg = strings.TrimSpace(clean)
		}
		if msg == "" {
			msg = http.StatusText(status)
		}
	}
	return clierrors.CloudWithExtra("audit", status, msg, c.token)
}

// EventPage is one page of audit events plus the continuation token.
type EventPage struct {
	Events        []map[string]any `json:"events"`
	NextPageToken string           `json:"nextPageToken"`
	// Logs is the array the spec (audit openapi-v3) names; Events is what
	// evo read so far. List accepts either spelling (api-contract §4.2).
	Logs []map[string]any `json:"logs,omitempty"`
}

// ListOptions filter an audit-events query. Start/End are RFC3339 (required by
// the API); if zero, the caller-provided defaults apply.
type ListOptions struct {
	Start    time.Time
	End      time.Time
	PageSize int
	// PageToken continues a previous page (from NextPageToken).
	PageToken string
}

// List returns one page of audit events for the project. The API paginates via
// nextPageToken; callers loop until it is empty. Response field names vary
// slightly by gateway version, so events are returned as raw maps.
func (c *Client) List(ctx context.Context, opts ListOptions) (*EventPage, error) {
	q := url.Values{}
	if !opts.Start.IsZero() {
		q.Set("start", opts.Start.UTC().Format(time.RFC3339))
	}
	if !opts.End.IsZero() {
		q.Set("end", opts.End.UTC().Format(time.RFC3339))
	}
	if opts.PageSize > 0 {
		q.Set("limit", fmt.Sprintf("%d", min(opts.PageSize, MaxPageSize)))
	}
	if opts.PageToken != "" {
		q.Set("nextPageToken", opts.PageToken)
	}
	data, status, err := c.do(ctx, "/events/list/"+url.PathEscape(c.projectID), q)
	if err != nil {
		return nil, err
	}
	if err := pager.PageStatus(status, data, opts.PageToken != "", c.apiError); err != nil {
		return nil, err
	}
	page := &EventPage{}
	if bytes.HasPrefix(bytes.TrimSpace(data), []byte("[")) {
		page.Events, err = pager.ObjectRows[map[string]any](data, "events")
	} else {
		page.Events, page.NextPageToken, err = pager.ObjectPage[map[string]any](data, "logs", "nextPageToken", pager.PageFields{Items: "events"})
		if err == nil && page.Events == nil {
			err = pager.Incomplete(i18n.T("audit page has no logs or events array", "на странице аудита нет массива logs или events"))
		}
	}
	if err != nil {
		return nil, fmt.Errorf(i18n.T("parse audit events: %w", "разбор событий аудита: %w"), err)
	}
	if page.NextPageToken != "" && page.NextPageToken == opts.PageToken {
		return nil, pager.RepeatedToken(page.NextPageToken)
	}
	return page, nil
}
