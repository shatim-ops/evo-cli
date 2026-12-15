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
	u := c.base + path
	if enc := query.Encode(); enc != "" {
		u += "?" + enc
	}
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, u, rdr)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf(i18n.T("vpc request failed: %w", "запрос к vpc не удался: %w"), err)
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
	data, status, err := c.do(ctx, method, path, url.Values{}, body)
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

// --- VPCs ---

// ListVPCs lists VPCs in the project, every page (vpc/openapi.yaml: the
// answer carries nextPageToken, the next request sends pageToken).
func (c *Client) ListVPCs(ctx context.Context) ([]map[string]any, error) {
	q := url.Values{}
	if c.projectID != "" {
		q.Set("project_id", c.projectID)
	}
	return c.listPages(ctx, "/v1/vpcs", q, "vpcs")
}

// listPages reads every page of a list whose items are in field.
func (c *Client) listPages(ctx context.Context, path string, query url.Values, field string) ([]map[string]any, error) {
	var all []map[string]any
	var progress pager.ItemProgress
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
		page, next, err := pager.ObjectPage[map[string]any](data, field, "nextPageToken", pager.PageFields{Token: "next_page_token"})
		if err != nil {
			return "", err
		}
		if err := pager.CheckProgress(&progress, page, next, pager.ObjectID); err != nil {
			return "", err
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

// ListRoutes lists static routes of a VPC, every page.
func (c *Client) ListRoutes(ctx context.Context, vpcID string) ([]map[string]any, error) {
	rows, err := c.listPages(ctx, "/v1/vpcs/"+url.PathEscape(vpcID)+"/routes/static", url.Values{}, "routes")
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		id, _ := row["id"].(string)
		subnet, _ := row["subnet"].(string)
		prefix, err := netip.ParsePrefix(subnet)
		if strings.TrimSpace(id) == "" || err != nil {
			return nil, pager.Incomplete(i18n.T("a static route has no ID or valid destination CIDR", "у статического маршрута нет ID или корректного CIDR назначения"))
		}
		row["subnet"] = prefix.Masked().String()
	}
	return rows, nil
}

// CreateRoute creates a static route (async). body: {vpcId, projectId, subnet, nextHop}.
func (c *Client) CreateRoute(ctx context.Context, vpcID string, body map[string]any) (*Operation, error) {
	return c.doOperation(httpretry.Once(ctx), http.MethodPost, "/v1/vpcs/"+url.PathEscape(vpcID)+"/routes/static", body)
}

// DeleteRoute deletes a static route by id (async).
func (c *Client) DeleteRoute(ctx context.Context, vpcID, routeID string) (*Operation, error) {
	return c.doOperation(ctx, http.MethodDelete, "/v1/vpcs/"+url.PathEscape(vpcID)+"/routes/static/"+url.PathEscape(routeID), nil)
}
