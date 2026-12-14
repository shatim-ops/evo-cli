// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// VMTask contains only the fields needed to scope and display the history.
type VMTask struct {
	ID         string     `json:"id"`
	EntityID   string     `json:"entity_id"`
	EntityType string     `json:"entity_type"`
	Name       string     `json:"name"`
	Status     string     `json:"status"`
	Created    time.Time  `json:"created_time"`
	Modified   *time.Time `json:"modified_time"`
}

type VMTaskPage struct {
	Items  []VMTask `json:"items"`
	Total  *int     `json:"total"`
	Offset *int     `json:"offset"`
	Limit  *int     `json:"limit"`
}

type VMTaskReader interface {
	VMTasks(ctx context.Context, project, vm string, offset, limit int) (*VMTaskPage, error)
}

func (a *CloudRuAdapter) VMTasks(ctx context.Context, project, vm string, offset, limit int) (*VMTaskPage, error) {
	if project == "" {
		return nil, clierrors.ProjectRequired()
	}
	if vm == "" {
		return nil, clierrors.New(clierrors.CodeUsage, i18n.T("VM UUID is required.", "Нужен UUID ВМ."), "")
	}
	q := url.Values{"project_id": {project}, "entity_id": {vm}, "entity_type": {"vm"}, "offset": {strconv.Itoa(offset)}, "limit": {strconv.Itoa(limit)}}
	resp, err := a.doWithRetry(ctx, http.MethodGet, "/api/v1/tasks?"+q.Encode(), nil)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, vmTasksError(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Range") != "" {
		return nil, clierrors.New(clierrors.CodeAPIError, hintUnexpectedFormat(), "")
	}
	var page VMTaskPage
	const maxBytes = 4 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxBytes+1))
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return nil, clierrors.Wrap(
					clierrors.CodeAPIUnreachable,
					i18n.T("Timed out reading the Compute Tasks page.", "Истекло время ожидания при чтении страницы задач Compute."),
					i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите"),
					ctxErr,
				)
			}
			return nil, ctxErr
		}
		if errors.Is(err, context.Canceled) {
			return nil, context.Canceled
		}
		if errors.Is(err, context.DeadlineExceeded) {
			return nil, clierrors.Wrap(
				clierrors.CodeAPIUnreachable,
				i18n.T("Timed out reading the Compute Tasks page.", "Истекло время ожидания при чтении страницы задач Compute."),
				i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите"),
				err,
			)
		}
		return nil, clierrors.Wrap(
			clierrors.CodeAPIUnreachable,
			i18n.T("Could not read the Compute Tasks response body.", "Не удалось прочитать тело ответа задач Compute."),
			clierrors.NetworkHint(err, i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите")),
			err,
		)
	}
	if len(data) > maxBytes {
		return nil, clierrors.New(
			clierrors.CodeAPIError,
			i18n.T("Compute Tasks page exceeded the 4 MiB response limit.", "Страница задач Compute превысила ограничение размера ответа 4 МиБ."),
			"",
		)
	}
	if err := json.Unmarshal(data, &page); err != nil {
		return nil, clierrors.New(clierrors.CodeAPIError, hintUnexpectedFormat(), "")
	}
	return &page, nil
}

func vmTasksError(err error) error {
	// Compute error bodies can include identities from the task records.
	msg := i18n.T("Could not read the Compute Tasks page.", "Не удалось прочитать страницу задач Compute.")
	reason := clierrors.Reason(err)
	hint := ""
	if reason == clierrors.CodeAPIRateLimited {
		hint = hintRateLimited()
	}
	if status := HTTPStatus(err); status != 0 {
		switch status {
		case http.StatusForbidden:
			hint = i18n.T("Check the selected project and the service account role for reading Compute Tasks.", "Проверьте выбранный проект и роль сервисного аккаунта для чтения задач Compute.")
		case http.StatusUnauthorized:
			hint = clierrors.TokenRejectedHint()
		case http.StatusRequestTimeout:
			msg = i18n.T("Timed out reading the Compute Tasks page (HTTP 408).", "Истёк таймаут при чтении страницы задач Compute (HTTP 408).")
			hint = clierrors.RequestTimeoutHint()
		case http.StatusTooManyRequests:
			hint = hintRateLimited()
		}
		return clierrors.Wrap(reason, msg, hint, &StatusError{Status: status})
	}
	return clierrors.New(reason, msg, hint)
}
