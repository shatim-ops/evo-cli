// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package mk8s is a small client for the Cloud.ru Managed Kubernetes (Evolution)
// v3 API (https://mk8s.api.cloud.ru). It is a gRPC-gateway REST API: project_id
// goes in the query string, create/delete return an async Operation to poll.
//
// The request/response shapes were confirmed against the live API + the v3
// OpenAPI spec.
package mk8s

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
	"regexp"
	"strings"
	"time"
	"unicode"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

const defaultBaseURL = "https://mk8s.api.cloud.ru"

// Client talks to the mk8s v3 API with a bearer token.
type Client struct {
	http       *http.Client
	noRedirect *http.Client
	base       string
	token      string
	projectID  string
}

// New builds a client. baseURL empty → default.
func New(token, projectID, baseURL string) *Client {
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	clierrors.RegisterProcessSecret(token)
	noRedir := httpretry.NewClient(60 * time.Second)
	noRedir.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	return &Client{
		http:       httpretry.NewClient(60 * time.Second),
		noRedirect: noRedir,
		base:       baseURL,
		token:      token,
		projectID:  projectID,
	}
}

// do performs an HTTP request and returns the raw body + status code.
func (c *Client) do(ctx context.Context, method, path string, query url.Values, body any) ([]byte, int, error) {
	return c.doWith(ctx, c.http, method, path, query, body)
}

// doOnceNoRedirect performs a non-retried HTTP request without following 3xx
// redirects (such as 307/308), so irreversible POST mutations are never
// replayed automatically by net/http.Client or httpretry.Transport.
func (c *Client) doOnceNoRedirect(ctx context.Context, method, path string, query url.Values, body any) ([]byte, int, error) {
	cl := c.noRedirect
	if cl == nil {
		cl = c.http
	}
	return c.doWith(httpretry.Once(ctx), cl, method, path, query, body)
}

func (c *Client) doWith(ctx context.Context, cl *http.Client, method, path string, query url.Values, body any) ([]byte, int, error) {
	if query == nil {
		query = url.Values{}
	}
	// The addon calls send projectId (camelCase); the others get project_id.
	if query.Get("project_id") == "" && query.Get("projectId") == "" && c.projectID != "" {
		query.Set("project_id", c.projectID)
	}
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
	resp, err := cl.Do(req)
	if err != nil {
		if wrapped := mk8sTransportErr(ctx, path, err); wrapped != nil {
			return nil, 0, wrapped
		}
		return nil, 0, fmt.Errorf(i18n.T("mk8s request failed: %w", "запрос к mk8s не удался: %w"), err)
	}
	defer resp.Body.Close()
	data, status, err := httpretry.ReadAPIResponse(req, resp, 0)
	if err != nil {
		if wrapped := mk8sTransportErr(ctx, path, err); wrapped != nil {
			return nil, status, wrapped
		}
		return nil, status, err
	}
	return data, status, nil
}

// mk8sTransportErr localizes context cancellations and transport timeouts
// (whether from ctx deadline or http.Client.Timeout) without leaking raw Go
// transport text or request URLs, while preserving the underlying cause.
func mk8sTransportErr(ctx context.Context, path string, err error) error {
	if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
		cause := err
		if ctxErr := ctx.Err(); errors.Is(ctxErr, context.Canceled) && !errors.Is(err, context.Canceled) {
			cause = errors.Join(err, ctxErr)
		}
		return clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.T("mk8s request cancelled", "запрос к mk8s отменён"),
			i18n.T("Re-run the command when ready.", "Повторите команду, когда будете готовы."), cause)
	}
	var timeout net.Error
	if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
		cause := err
		if ctxErr := ctx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
			cause = errors.Join(err, ctxErr)
		}
		return clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.Tf("timed out calling mk8s %s", "истекло время ожидания ответа mk8s %s", path),
			i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите"), cause)
	}
	return nil
}

var (
	mk8sANSICSIRe = regexp.MustCompile(`\x1b\[[0-?]*[ -/]*[@-~]`)
	mk8sANSIOSCRe = regexp.MustCompile(`\x1b\][^\x07\x1b]*(?:\x07|\x1b\\)`)
)

// sanitizeMK8sControlChars strips ANSI escape sequences and control/format
// characters (ESC, BEL, NUL, C0/C1, Cf) and normalizes line breaks and tabs
// (CR, LF, tab, Unicode line/paragraph separators) to single spaces so decoded
// CLI/JSON/MCP error strings never carry raw terminal control bytes.
func sanitizeMK8sControlChars(s string) string {
	if s == "" {
		return s
	}
	s = mk8sANSIOSCRe.ReplaceAllString(s, "")
	s = mk8sANSICSIRe.ReplaceAllString(s, "")
	s = strings.ReplaceAll(s, "\r\n", " ")
	s = strings.Map(func(r rune) rune {
		switch {
		case r == '\r' || r == '\n' || r == '\t' || unicode.In(r, unicode.Zl, unicode.Zp):
			return ' '
		case unicode.IsControl(r) || unicode.Is(unicode.Cf, r):
			return -1
		}
		return r
	}, s)
	return strings.TrimSpace(s)
}

// sanitizeErrorPayload extracts a readable, sanitized diagnostic message from a
// gRPC-gateway Status JSON payload (HTTP error body or Operation.error),
// masking secrets (Bearer, kubeconfig fields, password, secret, token, api_key,
// private_key, access_key, secret_key) and stripping control characters (ESC,
// BEL, CR/LF, etc.) before CLI/JSON/MCP error formatting.
func (c *Client) sanitizeErrorPayload(body []byte) string {
	raw := string(body)
	if clierrors.ContainsActiveSecret(raw, c.token) {
		return clierrors.RedactedBody()
	}
	clean := clierrors.SanitizeCloudBodyWithExtra(raw, c.token)
	msg := clean
	if !clierrors.IsOmittedBody(clean) {
		var e struct {
			Message string          `json:"message"`
			Detail  json.RawMessage `json:"detail"`
			Error   json.RawMessage `json:"error"`
			Details []struct {
				FieldViolations []struct {
					Field       string `json:"field"`
					Description string `json:"description"`
				} `json:"field_violations"`
			} `json:"details"`
		}
		if json.Unmarshal([]byte(clean), &e) == nil {
			extracted := strings.TrimSpace(e.Message)
			if extracted == "" {
				extracted = extractMK8sJSONMessage(e.Detail)
			}
			if extracted == "" {
				extracted = extractMK8sJSONMessage(e.Error)
			}
			if extracted != "" {
				msg = extracted
			} else if strings.Contains(clean, "[REDACTED]") {
				// Valid JSON without a message/detail/error string that
				// contained sensitive fields: omit the raw JSON fail-closed.
				return clierrors.RedactedBody()
			}
			var viol []string
			for _, d := range e.Details {
				for _, v := range d.FieldViolations {
					viol = append(viol, v.Field+": "+v.Description)
				}
			}
			if len(viol) > 0 {
				msg = fmt.Sprintf("%s (%v)", msg, viol)
			}
			// Re-sanitize after JSON unescaping (e.g. \u001b or escaped tokens).
			msg = clierrors.SanitizeCloudBodyWithExtra(msg, c.token)
		}
	}
	msg = sanitizeMK8sControlChars(msg)
	if !clierrors.IsOmittedBody(msg) {
		msg = clierrors.SanitizeCloudBodyWithExtra(msg, c.token)
		msg = sanitizeMK8sControlChars(msg)
	}
	return msg
}

func extractMK8sJSONMessage(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return strings.TrimSpace(s)
	}
	var obj struct {
		Message string `json:"message"`
		Detail  string `json:"detail"`
	}
	if json.Unmarshal(raw, &obj) == nil {
		if m := strings.TrimSpace(obj.Message); m != "" {
			return m
		}
		return strings.TrimSpace(obj.Detail)
	}
	return ""
}

// apiError extracts a readable message from a gRPC-gateway error body.
func (c *Client) apiError(status int, body []byte) error {
	return clierrors.CloudWithExtra("mk8s", status, c.sanitizeErrorPayload(body), c.token)
}

// --- Types ---

// Cluster is a summary of a cluster from the list/get endpoints.
type Cluster struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Status    string `json:"status"`
	CreatedAt string `json:"createdAt,omitempty"`
	ProjectID string `json:"projectId,omitempty"`
}

// Operation is an async operation handle.
type Operation struct {
	ID         string          `json:"id"`
	ResourceID string          `json:"resourceId,omitempty"`
	Done       bool            `json:"done"`
	Error      json.RawMessage `json:"error,omitempty"`
	// CreatedAt and UpdatedAt are the operation's times, RFC 3339, as the
	// specification names them (tools: elapsed_sec of k8s_operation).
	CreatedAt string `json:"createdAt,omitempty"`
	UpdatedAt string `json:"updatedAt,omitempty"`
}

// CreateClusterReq mirrors the confirmed CreateClusterRequest.
type CreateClusterReq struct {
	Name                      string                    `json:"name"`
	ProjectID                 string                    `json:"projectId"`
	ControlPlaneConfiguration ControlPlaneConfiguration `json:"controlPlaneConfiguration"`
	NetworkConfiguration      NetworkConfiguration      `json:"networkConfiguration"`
	IdentityConfiguration     IdentityConfiguration     `json:"identityConfiguration"`
	ReleaseChannel            string                    `json:"releaseChannel,omitempty"`
}

type ControlPlaneConfiguration struct {
	Version             string              `json:"version"`
	SizingConfiguration SizingConfiguration `json:"sizingConfiguration"`
	Zones               []string            `json:"zones,omitempty"`
}

type SizingConfiguration struct {
	MasterCount int    `json:"masterCount"`
	FlavorID    string `json:"flavorId"`
}

type NetworkConfiguration struct {
	PrivateVipSubnetID string `json:"privateVipSubnetId"`
	KubeApiInternet    bool   `json:"kubeApiInternet,omitempty"`
	ServicesSubnetCidr string `json:"servicesSubnetCidr,omitempty"`
	PodsSubnetCidr     string `json:"podsSubnetCidr,omitempty"`
}

type IdentityConfiguration struct {
	ClusterSaID string `json:"clusterSaId"`
}

// ProductConfig is the reference data for planning.
type ProductConfig struct {
	DefaultZone     string `json:"defaultZone"`
	DefaultChannel  string `json:"defaultChannel"`
	DefaultDiskType string `json:"defaultDiskType"`
	Zones           []struct {
		ZoneID           string   `json:"zoneId"`
		Name             string   `json:"name"`
		AvailableFlavors []string `json:"availableFlavors"`
	} `json:"zones"`
	Flavors  []Flavor `json:"flavors"`
	Channels []struct {
		Channel           string   `json:"channel"`
		AvailableVersions []string `json:"availableVersions"`
	} `json:"channels"`
}

// Flavor is a configuration of the catalogue for a master or a node.
type Flavor struct {
	FlavorID string `json:"flavorId"`
	Name     string `json:"name"`
	CPU      int    `json:"cpu"`
	RAM      int    `json:"ram"`
	GPU      int    `json:"gpu"`
	// Purpose is what the flavor is for: CONTROLPLANE (masters) or
	// DATAPLANE (nodes) (FlavorConfiguration.purpose); "" when the
	// catalogue does not say.
	Purpose string `json:"purpose,omitempty"`
}

// --- Operations ---

// ListClusters returns all clusters in the project, every page
// (openapi-v3.yaml of mk8s: nextPageToken in the answer, pageToken in the
// next request).
func (c *Client) ListClusters(ctx context.Context) ([]Cluster, error) {
	var all []Cluster
	var progress pager.ItemProgress
	err := pager.All("mk8s: clusters", func(token string) (string, error) {
		var q url.Values
		if token != "" {
			q = url.Values{"pageToken": {token}}
		}
		data, st, err := c.do(ctx, http.MethodGet, "/v3/clusters", q, nil)
		if err != nil {
			return "", err
		}
		if err := pager.PageStatus(st, data, token != "", c.apiError); err != nil {
			return "", err
		}
		page, next, err := pager.ObjectPage[Cluster](data, "clusters", "nextPageToken")
		if err != nil {
			return "", err
		}
		if err := pager.CheckProgress(&progress, page, next, func(cluster Cluster) string { return cluster.ID }); err != nil {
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

// GetCluster returns the raw cluster object by id.
func (c *Client) GetCluster(ctx context.Context, id string) (map[string]any, error) {
	data, st, err := c.do(ctx, http.MethodGet, "/v3/clusters/"+seg(id), nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, c.apiError(st, data)
	}
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, fmt.Errorf(i18n.T("parse cluster: %w", "разбор кластера: %w"), err)
	}
	SanitizeClusterObject(m, c.token)
	return m, nil
}

// parseCreateOperation decodes an async create operation response. Both HTTP
// 200 and HTTP 202 are accepted; HTTP 202 requires a valid non-zero UUID
// operation ID, an explicit JSON "done": false boolean (never omitted or null),
// and no error payload. resourceId is validated separately from the operation
// ID: an invalid resourceId is never persisted as a created resource ID, while
// a valid UUID resourceId or omitted resourceId continues to be accepted.
func (c *Client) parseCreateOperation(st int, data []byte) (*Operation, error) {
	if st != http.StatusOK && st != http.StatusAccepted {
		return nil, c.apiError(st, data)
	}
	var wire struct {
		Operation
		Done *bool `json:"done"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		if st == http.StatusAccepted {
			return nil, c.apiError(st, data)
		}
		return nil, fmt.Errorf(i18n.T("parse operation: %w", "разбор операции: %w"), err)
	}
	op := wire.Operation
	if wire.Done != nil {
		op.Done = *wire.Done
	}
	if st == http.StatusAccepted {
		errPayload := bytes.TrimSpace(op.Error)
		hasErr := len(errPayload) > 0 && string(errPayload) != "null"
		if !projectscope.IsNonZeroUUID(op.ID) || wire.Done == nil || *wire.Done || hasErr {
			return nil, c.apiError(st, data)
		}
		if op.ResourceID != "" && !projectscope.IsNonZeroUUID(op.ResourceID) {
			op.ResourceID = ""
		}
	}
	return &op, nil
}

// CreateCluster submits a create and returns the async operation.
func (c *Client) CreateCluster(ctx context.Context, req CreateClusterReq) (*Operation, error) {
	if req.ProjectID == "" {
		req.ProjectID = c.projectID
	}
	data, st, err := c.do(ctx, http.MethodPost, "/v3/clusters", nil, req)
	if err != nil {
		return nil, err
	}
	return c.parseCreateOperation(st, data)
}

// DeleteCluster deletes a cluster by id and returns the async operation.
func (c *Client) DeleteCluster(ctx context.Context, id string) (*Operation, error) {
	data, st, err := c.do(ctx, http.MethodDelete, "/v3/clusters/"+seg(id), nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, c.apiError(st, data)
	}
	var op Operation
	_ = json.Unmarshal(data, &op)
	return &op, nil
}

type upgradeClusterReq struct {
	ClusterID string `json:"clusterId"`
	Version   string `json:"version"`
}

// UpgradeCluster upgrades the control plane of a cluster to an explicit version
// (ClusterService_Upgrade, POST /v3/clusters/{clusterId}:upgrade) and returns
// the async operation. Sent once so transport retry never repeats an
// irreversible upgrade on HTTP 429.
func (c *Client) UpgradeCluster(ctx context.Context, id, version string) (*Operation, error) {
	req := upgradeClusterReq{ClusterID: id, Version: version}
	data, st, err := c.doOnceNoRedirect(ctx, http.MethodPost, "/v3/clusters/"+seg(id)+":upgrade", nil, req)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, c.apiError(st, data)
	}
	var op Operation
	if err := json.Unmarshal(data, &op); err != nil {
		return nil, fmt.Errorf(i18n.T("parse operation: %w", "разбор операции: %w"), err)
	}
	return &op, nil
}

// GetKubeConfig fetches the kubeconfig (base64) for a cluster. network is
// "NETWORK_TYPE_PUBLIC" or "NETWORK_TYPE_PRIVATE" (empty → default).
func (c *Client) GetKubeConfig(ctx context.Context, id, network string) (string, error) {
	body := map[string]any{}
	if network != "" {
		body["network"] = network
	}
	data, st, err := c.do(ctx, http.MethodPost, "/v3/clusters/"+seg(id)+":getKubeConfig", nil, body)
	if err != nil {
		return "", err
	}
	if st != 200 {
		return "", c.apiError(st, data)
	}
	var r struct {
		Config string `json:"config"`
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return "", fmt.Errorf(i18n.T("parse kubeconfig: %w", "разбор kubeconfig: %w"), err)
	}
	return r.Config, nil
}

// ProductConfiguration returns the reference data (versions, flavors, zones).
func (c *Client) ProductConfiguration(ctx context.Context) (*ProductConfig, error) {
	data, st, err := c.do(ctx, http.MethodGet, "/v3/productConfiguration", nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, c.apiError(st, data)
	}
	var pc ProductConfig
	if err := json.Unmarshal(data, &pc); err != nil {
		return nil, fmt.Errorf(i18n.T("parse product configuration: %w", "разбор конфигурации продукта: %w"), err)
	}
	return &pc, nil
}

// GetOperation polls an async operation by id.
func (c *Client) GetOperation(ctx context.Context, id string) (*Operation, error) {
	data, st, err := c.do(ctx, http.MethodGet, "/v3/operations/"+seg(id), nil, nil)
	if err != nil {
		return nil, err
	}
	if st != 200 {
		return nil, c.apiError(st, data)
	}
	var op Operation
	if err := json.Unmarshal(data, &op); err != nil {
		return nil, fmt.Errorf(i18n.T("parse operation: %w", "разбор операции: %w"), err)
	}
	return &op, nil
}
