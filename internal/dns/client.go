// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package dns is a client for the Cloud.ru Evolution DNS API
// (https://dns.api.cloud.ru, /v1). IAM Bearer auth. Zones are split into
// publicZones/privateZones; records are TOP-LEVEL resources keyed by zone id:
// publicRecordsSole (?publicZoneId=) / privateRecordsSole (?privateZoneId=).
// Zone & record create/delete are ASYNC → dnsv1Operation, poll /v1/operations/{id}.
// NB: the REAL service API is dns.api.cloud.ru — the console-internal
// console.cloud.ru/api/clouddns rejects service-account tokens ("invalid scopes").
package dns

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
)

const defaultBaseURL = "https://dns.api.cloud.ru"

// Client talks to the Evolution DNS v1 API.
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

// Operation is the async result of zone/record create/delete.
type Operation struct {
	ID         string          `json:"id"`
	ResourceID string          `json:"resource_id,omitempty"`
	Done       bool            `json:"done"`
	Error      *OperationError `json:"error,omitempty"`
	// CreatedAt and UpdatedAt are the operation's times, RFC 3339, as the
	// specification names them (tools: elapsed_sec of *_operation).
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// UnmarshalJSON also reads resourceId, the name in the spec: with only
// resource_id, dns_zone_create could not return the new zone's id
// (api-contract §4.10).
func (o *Operation) UnmarshalJSON(b []byte) error {
	type plain Operation
	var r struct {
		plain
		ResourceIDCamel string `json:"resourceId"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return err
	}
	*o = Operation(r.plain)
	if o.ResourceID == "" {
		o.ResourceID = r.ResourceIDCamel
	}
	return nil
}

// OperationError is rpcStatus.
type OperationError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

// zoneResource maps visibility → zone path segment.
func zoneResource(visibility string) string {
	if visibility == "private" {
		return "privateZones"
	}
	return "publicZones"
}

// recordResource maps visibility → record path segment + zone-id field name.
// snake_case is used because this grpc-gateway is proven to accept it (zone list
// with project_id returns 200; field violations are reported in snake_case).
func recordResource(visibility string) (path, zoneParam string) {
	if visibility == "private" {
		return "privateRecordsSole", "private_zone_id"
	}
	return "publicRecordsSole", "public_zone_id"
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
		return nil, 0, fmt.Errorf(i18n.T("dns request failed: %w", "запрос к dns не удался: %w"), err)
	}
	defer resp.Body.Close()
	return httpretry.ReadAPIResponse(req, resp, 0)
}

// APIError is a non-2xx answer of the DNS API: its HTTP status and message.
type APIError struct {
	Status  int
	Message string
	cause   *clierrors.CloudError
}

func (e *APIError) cloud() error {
	// A response can be inspected many times through errors.As. Reuse its
	// sanitized body, but render and classify it in the current language.
	if c := e.cause; c != nil && c.Service == "dns" && c.Status == e.Status && c.Body == e.Message {
		return c.Classified()
	}
	return clierrors.Cloud("dns", e.Status, e.Message)
}
func (e *APIError) Error() string { return e.cloud().Error() }
func (e *APIError) Unwrap() error { return e.cloud() }

func (c *Client) apiError(status int, body []byte) error {
	clean := clierrors.SanitizeCloudBodyWithExtra(string(body), c.token)

	if !clierrors.IsOmittedBody(clean) {
		var e struct {
			Message string `json:"message"`
		}
		if json.Unmarshal([]byte(clean), &e) == nil && e.Message != "" {
			clean = clierrors.SanitizeCloudBodyWithExtra(e.Message, c.token)
		}
	}
	return &APIError{Status: status, Message: clean, cause: &clierrors.CloudError{Service: "dns", Status: status, Body: clean}}
}

// getList reads every page of a list: the answer carries nextPageToken
// (dns/openapi.yaml), the next request sends it back as pageToken. A list
// without that field is one page.
func (c *Client) getList(ctx context.Context, path string, query url.Values, field string) ([]map[string]any, error) {
	var progress pager.ItemProgress
	fetch := func(ctx context.Context, token string) ([]map[string]any, string, error) {
		q := url.Values{}
		for k, v := range query {
			q[k] = v
		}
		if token != "" {
			q.Set("pageToken", token)
		}
		data, status, err := c.do(ctx, http.MethodGet, path, q, nil)
		if err != nil {
			return nil, "", err
		}
		if err := pager.PageStatus(status, data, token != "", c.apiError); err != nil {
			return nil, "", err
		}
		page, next, err := pager.ObjectPageCtx[map[string]any](ctx, data, field, "nextPageToken", pager.PageFields{Token: "next_page_token"})
		if err != nil {
			return nil, "", err
		}
		if err := pager.CheckProgress(&progress, page, next, pager.ObjectID); err != nil {
			return nil, "", err
		}
		return page, next, nil
	}
	if pager.IsInventoryRead(ctx) {
		list, err := pager.CollectInventory(ctx, pager.MaxPages, fetch)
		if err != nil {
			return nil, pager.Named("dns: "+field, err)
		}
		return list.Items, nil
	}
	// A user list can follow a continuation through an empty page.
	var items []map[string]any
	err := pager.All("dns: "+field, func(token string) (string, error) {
		page, next, err := fetch(ctx, token)
		items = append(items, page...)
		return next, err
	})
	if err != nil {
		return nil, err
	}
	return items, nil
}

func (c *Client) getObject(ctx context.Context, path string) (map[string]any, error) {
	data, status, err := c.do(ctx, http.MethodGet, path, url.Values{}, nil)
	if err != nil {
		return nil, err
	}
	if status < 200 || status >= 300 {
		return nil, c.apiError(status, data)
	}
	var out map[string]any
	if err := json.Unmarshal(data, &out); err != nil {
		return nil, fmt.Errorf(i18n.T("parse response: %w", "разбор ответа: %w"), err)
	}
	return out, nil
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

// --- Zones ---

func (c *Client) ListZones(ctx context.Context, visibility string) ([]map[string]any, error) {
	q := url.Values{}
	if c.projectID != "" {
		q.Set("project_id", c.projectID)
	}
	return c.getList(ctx, "/v1/"+zoneResource(visibility), q, "zones")
}

func (c *Client) GetZone(ctx context.Context, visibility, id string) (map[string]any, error) {
	return c.getObject(ctx, "/v1/"+zoneResource(visibility)+"/"+url.PathEscape(id))
}

// CreateZone creates a zone (async). body must include projectId + domain.
func (c *Client) CreateZone(ctx context.Context, visibility string, body map[string]any) (*Operation, error) {
	return c.doOperation(ctx, http.MethodPost, "/v1/"+zoneResource(visibility), body)
}

// DeleteZone deletes a zone by id (async).
func (c *Client) DeleteZone(ctx context.Context, visibility, id string) (*Operation, error) {
	return c.doOperation(ctx, http.MethodDelete, "/v1/"+zoneResource(visibility)+"/"+url.PathEscape(id), nil)
}

// SetPrivateZoneVPCs replaces only the VPC links. An empty array removes the last link.
func (c *Client) SetPrivateZoneVPCs(ctx context.Context, zoneID string, vpcIDs []string) (*Operation, error) {
	return c.doOperation(ctx, http.MethodPatch, "/v1/privateZones/"+url.PathEscape(zoneID), map[string]any{"linkedVpcIds": vpcIDs})
}

// ListServers lists the project's DNS servers of Evolution DNS: a private
// zone resolves in a VPC only through one of them (dns/openapi.yaml,
// v1DnsServer.vpcId).
func (c *Client) ListServers(ctx context.Context) ([]map[string]any, error) {
	q := url.Values{}
	if c.projectID != "" {
		q.Set("project_id", c.projectID)
	}
	return c.getList(ctx, "/v1/dnsServers", q, "servers")
}

// --- Records ---

func (c *Client) ListRecords(ctx context.Context, visibility, zoneID string) ([]map[string]any, error) {
	path, zoneParam := recordResource(visibility)
	q := url.Values{}
	q.Set(zoneParam, zoneID)
	return c.getList(ctx, "/v1/"+path, q, "records")
}

func (c *Client) GetRecord(ctx context.Context, visibility, recordID string) (map[string]any, error) {
	path, _ := recordResource(visibility)
	return c.getObject(ctx, "/v1/"+path+"/"+url.PathEscape(recordID))
}

// CreateRecord creates a record (async). body must include the zone-id field,
// name, type, values, ttl.
func (c *Client) CreateRecord(ctx context.Context, visibility string, body map[string]any) (*Operation, error) {
	path, _ := recordResource(visibility)
	return c.doOperation(ctx, http.MethodPost, "/v1/"+path, body)
}

// DeleteRecord deletes a record by id (async).
func (c *Client) DeleteRecord(ctx context.Context, visibility, recordID string) (*Operation, error) {
	path, _ := recordResource(visibility)
	return c.doOperation(ctx, http.MethodDelete, "/v1/"+path+"/"+url.PathEscape(recordID), nil)
}

// ZoneIDParam returns the zone-id body/query field name for a visibility.
func ZoneIDParam(visibility string) string {
	_, p := recordResource(visibility)
	return p
}

// --- Operations ---

func (c *Client) GetOperation(ctx context.Context, id string) (*Operation, error) {
	data, status, err := c.do(ctx, http.MethodGet, "/v1/operations/"+url.PathEscape(id), url.Values{}, nil)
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
