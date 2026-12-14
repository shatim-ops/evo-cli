// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package billing is a client for Cloud.ru billing/consumption (read-only).
// Two different hosts: account balance lives on billing.api.cloud.ru
// (GET /v1/agreement/{agreement_id}); usage/consumption lives on
// organization.api.cloud.ru (GET /v2/consumption?agreement_id=...&start_date=
// ...&end_date=...&page_filter.page_size=1000, paginated via next_page_token).
// Consumption is filtered by the agreement or by a project (project_ids):
// both filters are optional in the spec «Контроль затрат» v2, and a project
// administrator (platform.project.admin) may read the consumption of the
// project («Перед началом работы», api-ref_start) without the agreement id,
// which only organization and cost administrators see. IAM Bearer auth.
package billing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
)

// Documentation pages the hints point to.
const (
	// DocAPIStart lists the roles that may read consumption: organization
	// and cost administrators for every agreement and project, the project
	// administrator for the project.
	DocAPIStart = "https://cloud.ru/docs/billing/ug/topics/api-ref_start"
	// DocAgreementID: where the agreement id is and who can see it.
	DocAgreementID = "https://cloud.ru/docs/billing/ug/topics/faq__api_id_agreement"
)

const (
	defaultBalanceBase     = "https://billing.api.cloud.ru"
	defaultConsumptionBase = "https://organization.api.cloud.ru"
)

// Client talks to the billing + consumption read APIs.
type Client struct {
	http            *http.Client
	balanceBase     string
	consumptionBase string
	token           string
	agreementID     string
	projectID       string
}

// New builds a client. Empty bases fall back to the Cloud.ru defaults.
func New(token, agreementID, balanceBase, consumptionBase string) *Client {
	if balanceBase == "" {
		balanceBase = defaultBalanceBase
	}
	if consumptionBase == "" {
		consumptionBase = defaultConsumptionBase
	}
	return &Client{
		http:            httpretry.NewClient(60 * time.Second),
		balanceBase:     balanceBase,
		consumptionBase: consumptionBase,
		token:           token,
		agreementID:     agreementID,
	}
}

// WithProject filters consumption by the project (project_ids). With an
// agreement too, both filters apply: the project within the agreement.
func (c *Client) WithProject(projectID string) *Client {
	c.projectID = projectID
	return c
}

// AgreementID exposes the configured billing agreement.
func (c *Client) AgreementID() string { return c.agreementID }

// ProjectID is the project consumption is filtered by ("" — none).
func (c *Client) ProjectID() string { return c.projectID }

func (c *Client) get(ctx context.Context, u string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf(i18n.T("billing request failed: %w", "запрос к billing не удался: %w"), err)
	}
	defer resp.Body.Close()
	return httpretry.ReadAPIResponse(req, resp, 0)
}

func (c *Client) apiError(status int, body []byte) error {
	clean := clierrors.SanitizeCloudBodyWithExtra(string(body), c.token)
	msg := clean
	if !clierrors.IsOmittedBody(clean) {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(clean), &e) == nil && e.Message != "" {
			msg = e.Message
		}
	}
	return clierrors.CloudWithExtra("billing", status, msg, c.token)
}

// ErrNoAgreement is the error of a consumption call with neither an
// agreement nor a project: a configuration problem, not an API error —
// CONFIG_INVALID (exit 2) with what to set; it was API_ERROR, exit 5
// (release audit, L-06).
func ErrNoAgreement() error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.T("neither a project nor a billing agreement is set (project_id, CLOUDRU_AGREEMENT_ID)",
			"не задан ни проект, ни договор (project_id, CLOUDRU_AGREEMENT_ID)"),
		i18n.T("Consumption of a project needs the project: 'evo project use <UUID|name>', CLOUDRU_PROJECT_ID or the argument project_id (the key's role: project administrator, platform.project.admin). For the whole agreement set CLOUDRU_AGREEMENT_ID (seen only by organization and cost administrators: "+DocAgreementID+"); see docs/auth.md.",
			"Для расхода проекта задайте проект: 'evo project use <UUID|имя>', CLOUDRU_PROJECT_ID или аргумент project_id (роль ключа — администратор проекта, platform.project.admin). Для всего договора задайте CLOUDRU_AGREEMENT_ID (его видят только администратор организации и администратор затрат: "+DocAgreementID+"); см. docs/auth.md."))
}

// ErrBalanceNoAgreement is the error of a balance call without an agreement
// id: the balance belongs to the agreement, and no published API gives it
// by project — CONFIG_INVALID (exit 2), as ErrNoAgreement.
func ErrBalanceNoAgreement() error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.T("the balance needs the billing agreement (CLOUDRU_AGREEMENT_ID): the API has no balance by project",
			"для баланса нужен договор (CLOUDRU_AGREEMENT_ID): баланса по проекту в API нет"),
		i18n.T("Set CLOUDRU_AGREEMENT_ID in the environment of evo (or of the MCP server); the agreement id is seen only by organization and cost administrators ("+DocAgreementID+"). The spending of the project without it: billing_consumption (role platform.project.admin).",
			"Задайте CLOUDRU_AGREEMENT_ID в окружении evo (или MCP-сервера); ID договора видят только администратор организации и администратор затрат ("+DocAgreementID+"). Расход проекта без договора — billing_consumption (роль platform.project.admin)."))
}

// consumptionError is a non-2xx answer of /v2/consumption. A 403 is the
// role of the key (the spec: «Доступ запрещен»): API_ERROR, exit 5, with the
// role that may read this filter, as the audit client does for its 403.
func (c *Client) consumptionError(status int, body []byte) error {
	if status != http.StatusForbidden {
		return c.apiError(status, body)
	}
	if c.agreementID == "" {
		return clierrors.CloudNote(clierrors.CodeAPIError, "billing", status,
			i18n.Tf("no access to the consumption of project %s: the key's role lacks it",
				"нет доступа к потреблению проекта %s: у роли ключа нет прав", c.projectID),
			i18n.T("Consumption of a project is read by its project administrator (platform.project.admin): give the service account this role in the project, "+DocAPIStart+".",
				"Потребление проекта доступно администратору проекта (platform.project.admin): дайте сервисному аккаунту эту роль в проекте, "+DocAPIStart+"."))
	}
	return clierrors.CloudNote(clierrors.CodeAPIError, "billing", status,
		i18n.Tf("no access to the consumption of agreement %s: the key's role lacks it",
			"нет доступа к потреблению договора %s: у роли ключа нет прав", strconv.Quote(c.agreementID)),
		i18n.T("Consumption of an agreement is read by the organization administrator (platform.customer.admin) or the cost administrator (platform.customer.expense-admin); a project administrator reads its project: unset CLOUDRU_AGREEMENT_ID, "+DocAPIStart+".",
			"Потребление договора доступно администратору организации (platform.customer.admin) и администратору затрат (platform.customer.expense-admin); администратору проекта — потребление проекта: уберите CLOUDRU_AGREEMENT_ID, "+DocAPIStart+"."))
}

// Balance returns the raw agreement/balance object.
func (c *Client) Balance(ctx context.Context) (map[string]any, error) {
	if c.agreementID == "" {
		return nil, ErrBalanceNoAgreement()
	}
	u := c.balanceBase + "/v1/agreement/" + url.PathEscape(c.agreementID)
	data, status, err := c.get(ctx, u)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, c.apiError(status, data)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf(i18n.T("parse balance: %w", "разбор баланса: %w"), err)
	}
	return out, nil
}

// Consumption returns all consumption line items in [startISO, endISO],
// following next_page_token pagination. startISO/endISO are full RFC3339
// timestamps (e.g. 2026-07-01T00:00:00Z). The filter is the agreement, the
// project (WithProject) or both; with neither it is ErrNoAgreement, before
// any request.
func (c *Client) Consumption(ctx context.Context, startISO, endISO string) ([]map[string]any, error) {
	if c.agreementID == "" && c.projectID == "" {
		return nil, ErrNoAgreement()
	}
	var all []map[string]any
	// Every page through internal/pager, with a bound: a server that sent
	// the same next_page_token again looped forever and grew the list until
	// the process ran out of memory (QA 20.10, QA-2). A repeated token is an
	// error (pager.RepeatedToken), not the end of the list: the sum of a
	// list read twice or cut short is a wrong amount of money.
	more, err := pager.Upto(pager.MaxPages, func(pageToken string) (string, error) {
		q := url.Values{}
		if c.agreementID != "" {
			q.Set("agreement_id", c.agreementID)
		}
		if c.projectID != "" {
			q.Set("project_ids", c.projectID)
		}
		q.Set("start_date", startISO)
		q.Set("end_date", endISO)
		q.Set("page_filter.page_size", "1000")
		if pageToken != "" {
			q.Set("page_filter.page_token", pageToken)
		}
		u := c.consumptionBase + "/v2/consumption?" + q.Encode()
		data, status, err := c.get(ctx, u)
		if err != nil {
			return "", err
		}
		if err := pager.PageStatus(status, data, pageToken != "", c.consumptionError); err != nil {
			return "", err
		}
		items, next, err := pager.ObjectPage[map[string]any](data, "consumptions", "next_page_token")
		if err != nil {
			return "", fmt.Errorf(i18n.T("parse consumption: %w", "разбор потребления: %w"), err)
		}
		all = append(all, items...)
		return next, nil
	})
	what := i18n.T("billing API: consumption", "billing API: потребление")
	if err != nil {
		return nil, pager.Named(what, err)
	}
	if more {
		e := pager.TooManyPages(pager.MaxPages)
		e.Hint = i18n.T("Read a shorter period (start, end).", "Запросите период короче (start, end).")
		return nil, pager.Named(what, e)
	}
	return all, nil
}
