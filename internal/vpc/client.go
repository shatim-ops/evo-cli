// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package vpc is a client for the Cloud.ru Evolution VPC API
// (https://vpc.api.cloud.ru, /v1). IAM Bearer auth. VPC list/get is
// project-scoped via a project_id query; VPC & static-route create/delete are
// ASYNC → Operation, poll /v1/vpcs/operations/{id}. Security groups are NOT here
// (they live on the compute API). Route next-hops target a VM interface, a VIP,
// or a Magic Router.
package vpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"strconv"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
)

const defaultBaseURL = "https://vpc.api.cloud.ru"

// Client talks to the Evolution VPC v1 API.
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
	clierrors.RegisterProcessSecret(token)
	return &Client{http: httpretry.NewClient(60 * time.Second), base: baseURL, token: token, projectID: projectID}
}

// ProjectID exposes the configured project (for request bodies).
func (c *Client) ProjectID() string { return c.projectID }

// Operation is the async result of VPC/route create/delete.
type Operation struct {
	ID         string          `json:"id"`
	ResourceID string          `json:"resourceId,omitempty"`
	Done       bool            `json:"done"`
	Error      *OperationError `json:"error,omitempty"`
	// CreatedAt and UpdatedAt are the operation's times, RFC 3339, as the
	// specification names them (tools: elapsed_sec of *_operation).
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// OperationError is the VPC Status message.
type OperationError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) ([]byte, int, error) {
	data, status, _, err := c.doWithRequestID(ctx, method, path, query, body)
	return data, status, err
}

func (c *Client) doWithRequestID(ctx context.Context, method, path string, query url.Values, body any) ([]byte, int, string, error) {
	u := c.base + path
	if enc := query.Encode(); enc != "" {
		u += "?" + enc
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, "", err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, 0, "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := httpretry.Do(c.http, req)
	if err != nil {
		return nil, 0, "", fmt.Errorf(i18n.T("vpc request failed: %w", "запрос к vpc не удался: %w"), err)
	}
	defer resp.Body.Close()
	data, status, err := httpretry.ReadAPIResponse(req, resp, 0)
	var requestID string
	if resp.Request != nil {
		requestID = resp.Request.Header.Get(httpretry.RequestIDHeader)
	}
	return data, status, requestID, err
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
	ce := clierrors.CloudWithExtra("vpc", status, msg, c.token)
	if status == http.StatusNotFound {
		// A VPC, route or operation that does not exist: NOT_FOUND (exit 4),
		// not API_ERROR (release audit, L-15).
		return clierrors.Wrap(clierrors.CodeNotFound, ce.Error(),
			i18n.T("Check the id: vpc_list lists the VPCs, vpc_routes the routes of one.", "Проверьте id: VPC — в выводе vpc_list, маршруты VPC — в выводе vpc_routes."), ce)
	}
	return ce
}

func (c *Client) sanitizeOperation(ctx context.Context, _ []byte, op *Operation) {
	if op == nil || op.Error == nil {
		return
	}
	if op.Error.Code == 0 && strings.TrimSpace(op.Error.Message) == "" {
		return
	}
	extra := append([]string{c.token}, httpretry.ActiveSecretsFromContext(ctx)...)
	if op.Error.Message != "" {
		op.Error.Message = clierrors.SanitizeCloudBodyWithExtra(op.Error.Message, extra...)
	}
	if op.ID != "" {
		op.ID = clierrors.SanitizeCloudIdentifier(op.ID, extra...)
	}
	if op.ResourceID != "" {
		op.ResourceID = clierrors.SanitizeCloudIdentifier(op.ResourceID, extra...)
	}
}

func (c *Client) doOperation(ctx context.Context, method, path string, body any) (*Operation, error) {
	data, status, requestID, err := c.doWithRequestID(ctx, method, path, url.Values{}, body)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, c.apiError(status, data)
	}
	var op Operation
	if (status != http.StatusOK && status != http.StatusAccepted) || json.Unmarshal(data, &op) != nil || strings.TrimSpace(op.ID) == "" {
		return nil, fmt.Errorf(i18n.T("parse operation: %w", "разбор операции: %w"), clierrors.UnknownResponseWithID(status, requestID))
	}
	c.sanitizeOperation(ctx, data, &op)
	return &op, nil
}

// --- VPCs ---

// ListVPCs lists VPCs in the project, every page (vpc/openapi.yaml: the
// answer carries nextPageToken, the next request sends pageToken).
func (c *Client) ListVPCs(ctx context.Context) ([]map[string]any, error) {
	q := url.Values{}
	if c.projectID != "" {
		q.Set("project_id", c.projectID)
	}
	return c.listPages(ctx, "/v1/vpcs", q, "vpcs", nil, nil)
}

// parsePageTotal extracts an optional non-negative integer total from a VPC
// list page (supporting total, totalCount, and total_count).
func parsePageTotal(data []byte) (int, bool, error) {
	var page map[string]json.RawMessage
	if err := json.Unmarshal(data, &page); err != nil || page == nil {
		return 0, false, nil
	}
	var foundField string
	var raw json.RawMessage
	for _, field := range []string{"total", "totalCount", "total_count"} {
		v, ok := page[field]
		if !ok {
			continue
		}
		if foundField != "" {
			return 0, false, pager.Incomplete(i18n.Tf(
				"the page contains both %s and %s",
				"страница содержит одновременно %s и %s",
				foundField, field,
			))
		}
		foundField, raw = field, v
	}
	if foundField == "" {
		return 0, false, nil
	}
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" {
		return 0, false, pager.Incomplete(i18n.Tf("%s must be a non-negative integer", "%s должно быть неотрицательным целым числом", foundField))
	}
	if trimmed[0] == '"' {
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			return 0, false, pager.Incomplete(i18n.Tf("%s must be a non-negative integer", "%s должно быть неотрицательным целым числом", foundField))
		}
		n, err := strconv.Atoi(strings.TrimSpace(s))
		if err != nil || n < 0 {
			return 0, false, pager.Incomplete(i18n.Tf("%s must be a non-negative integer", "%s должно быть неотрицательным целым числом", foundField))
		}
		return n, true, nil
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var num json.Number
	if err := dec.Decode(&num); err != nil {
		return 0, false, pager.Incomplete(i18n.Tf("%s must be a non-negative integer", "%s должно быть неотрицательным целым числом", foundField))
	}
	n, err := strconv.Atoi(num.String())
	if err != nil || n < 0 {
		return 0, false, pager.Incomplete(i18n.Tf("%s must be a non-negative integer", "%s должно быть неотрицательным целым числом", foundField))
	}
	return n, true, nil
}

// listPages reads every page of a list whose items are in field.
func (c *Client) listPages(
	ctx context.Context,
	path string,
	query url.Values,
	field string,
	normalize func([]map[string]any) error,
	same func(prev, cur map[string]any) bool,
) ([]map[string]any, error) {
	var all []map[string]any
	var progress pager.ItemProgress
	expectedTotal := -1
	err := pager.All("vpc: "+field, func(token string) (string, error) {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		if token != "" {
			q.Set("pageToken", token)
		}
		data, status, err := c.do(ctx, http.MethodGet, path, q, nil)
		if err != nil {
			return "", err
		}
		if err := pager.PageStatus(status, data, token != "", c.apiError); err != nil {
			return "", err
		}
		page, next, err := pager.ObjectPageCtx[map[string]any](ctx, data, field, "nextPageToken", pager.PageFields{Token: "next_page_token"})
		if err != nil {
			return "", err
		}
		pageTotal, hasTotal, err := parsePageTotal(data)
		if err != nil {
			return "", err
		}
		if hasTotal {
			if expectedTotal >= 0 && pageTotal != expectedTotal {
				return "", pager.Incomplete(i18n.Tf(
					"pages report conflicting totals (%d and %d)",
					"страницы сообщают противоречивое общее число объектов (%d и %d)",
					expectedTotal, pageTotal,
				))
			}
			expectedTotal = pageTotal
		}
		if normalize != nil {
			if err := normalize(page); err != nil {
				return "", err
			}
		}
		if same != nil {
			if err := pager.CheckProgressAllowTerminalOverlap(&progress, page, next, pager.ObjectID, same); err != nil {
				return "", err
			}
		} else if err := pager.CheckProgress(&progress, page, next, pager.ObjectID); err != nil {
			return "", err
		}
		if next == "" && expectedTotal >= 0 && progress.UniqueCount() < expectedTotal {
			return "", pager.Incomplete(i18n.Tf(
				"the list ended after %d of %d items without a next page token",
				"список завершился после %d из %d объектов без токена следующей страницы",
				progress.UniqueCount(), expectedTotal,
			))
		}
		all = append(all, page...)
		return next, nil
	})
	if err != nil {
		return nil, err
	}
	return all, nil
}

// GetVPC returns one VPC by id.
func (c *Client) GetVPC(ctx context.Context, id string) (map[string]any, error) {
	data, status, err := c.do(ctx, http.MethodGet, "/v1/vpcs/"+url.PathEscape(id), url.Values{}, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, c.apiError(status, data)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf(i18n.T("parse vpc: %w", "разбор vpc: %w"), err)
	}
	return out, nil
}

// CreateVPC creates a VPC (async). body: {projectId, name, description}.
func (c *Client) CreateVPC(ctx context.Context, body map[string]any) (*Operation, error) {
	return c.doOperation(ctx, http.MethodPost, "/v1/vpcs", body)
}

// DeleteVPC deletes a VPC by id (async).
func (c *Client) DeleteVPC(ctx context.Context, id string) (*Operation, error) {
	return c.doOperation(ctx, http.MethodDelete, "/v1/vpcs/"+url.PathEscape(id), nil)
}

// GetOperation polls a VPC async operation.
func (c *Client) GetOperation(ctx context.Context, id string) (*Operation, error) {
	data, status, err := c.do(ctx, http.MethodGet, "/v1/vpcs/operations/"+url.PathEscape(id), url.Values{}, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, c.apiError(status, data)
	}
	var op Operation
	if err := json.Unmarshal(data, &op); err != nil {
		return nil, fmt.Errorf(i18n.T("parse operation: %w", "разбор операции: %w"), err)
	}
	c.sanitizeOperation(ctx, data, &op)
	return &op, nil
}

// --- Static routes ---

const routeStatusPrefix = "ROUTE_STATUS_"

func optionalStringField(row map[string]any, key string) (string, bool) {
	v, exists := row[key]
	if !exists || v == nil {
		return "", true
	}
	s, ok := v.(string)
	return s, ok
}

func stripRouteStatusPrefix(status string) string {
	s := strings.ToUpper(strings.TrimSpace(status))
	return strings.TrimPrefix(s, routeStatusPrefix)
}

// RouteState extracts the trimmed raw status and canonical prefix-stripped
// state of a VPC static route row. It rejects non-string status/state values
// and rows whose status and state fields disagree.
func RouteState(row map[string]any) (raw, state string, ok bool) {
	rawStatus, okStatus := optionalStringField(row, "status")
	rawState, okState := optionalStringField(row, "state")
	if !okStatus || !okState {
		return "", "", false
	}
	rawStatus = strings.TrimSpace(rawStatus)
	rawState = strings.TrimSpace(rawState)
	st := stripRouteStatusPrefix(rawStatus)
	alt := stripRouteStatusPrefix(rawState)
	if st != "" && alt != "" && st != alt {
		return "", "", false
	}
	if rawStatus != "" {
		return rawStatus, st, true
	}
	return rawState, alt, true
}

// RoutesEquivalent reports whether two list entries for the same route ID agree
// on normalized state, destination CIDR, next hop, and all other attributes.
func RoutesEquivalent(a, b map[string]any) bool {
	_, stateA, okA := RouteState(a)
	_, stateB, okB := RouteState(b)
	if !okA || !okB || stateA != stateB {
		return false
	}
	stripState := func(row map[string]any) map[string]any {
		cp := make(map[string]any, len(row))
		for k, v := range row {
			if k == "status" || k == "state" {
				continue
			}
			cp[k] = v
		}
		return cp
	}
	return reflect.DeepEqual(stripState(a), stripState(b))
}

func normalizeRoutePage(page []map[string]any) error {
	for _, row := range page {
		id, _ := row["id"].(string)
		subnet, _ := row["subnet"].(string)
		prefix, err := netip.ParsePrefix(subnet)
		if strings.TrimSpace(id) == "" || err != nil {
			return pager.Incomplete(i18n.T("a static route has no ID or valid destination CIDR", "у статического маршрута нет ID или корректного CIDR назначения"))
		}
		if _, _, ok := RouteState(row); !ok {
			return pager.Incomplete(i18n.Tf(
				"route %q has conflicting state fields",
				"маршрут %q содержит противоречивые поля состояния",
				id,
			))
		}
		row["subnet"] = prefix.Masked().String()
	}
	return nil
}

// ListRoutes lists static routes of a VPC, every page.
func (c *Client) ListRoutes(ctx context.Context, vpcID string) ([]map[string]any, error) {
	return c.listPages(ctx, "/v1/vpcs/"+url.PathEscape(vpcID)+"/routes/static", url.Values{}, "routes", normalizeRoutePage, RoutesEquivalent)
}

// CreateRoute creates a static route (async). body: {vpcId, projectId, subnet, nextHop}.
func (c *Client) CreateRoute(ctx context.Context, vpcID string, body map[string]any) (*Operation, error) {
	return c.doOperation(httpretry.Once(ctx), http.MethodPost, "/v1/vpcs/"+url.PathEscape(vpcID)+"/routes/static", body)
}

// DeleteRoute deletes a static route by id (async).
func (c *Client) DeleteRoute(ctx context.Context, vpcID, routeID string) (*Operation, error) {
	return c.doOperation(ctx, http.MethodDelete, "/v1/vpcs/"+url.PathEscape(vpcID)+"/routes/static/"+url.PathEscape(routeID), nil)
}
