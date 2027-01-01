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
	"sync"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

const (
	defaultBaseURL = "https://compute.api.cloud.ru"
	flavorCacheTTL = 1 * time.Hour
	initialBackoff = 1 * time.Second
)

// CloudRuAdapter implements CloudAPI using the Cloud.ru Compute REST API.
type CloudRuAdapter struct {
	client    *http.Client
	baseURL   string
	token     string
	tokenSrc  func(context.Context) (string, error)
	mu        sync.RWMutex
	flavors   []*Flavor
	flavorExp time.Time

	// Backoff is the delay before the first retry; it doubles on each next
	// attempt. Zero means the production default (1s). Tests set milliseconds.
	Backoff time.Duration
}

// NewCloudRuAdapter creates a new adapter. If client is nil, a client with a
// 60s timeout is used (http.DefaultClient has none); the timeout covers all
// attempts of a request together, as httpretry's does.
// If baseURL is empty, the default Cloud.ru compute endpoint is used.
func NewCloudRuAdapter(client *http.Client, baseURL string) *CloudRuAdapter {
	if client == nil {
		client = &http.Client{Timeout: 60 * time.Second, Transport: httpretry.UserAgent(nil)}
	}
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	return &CloudRuAdapter{
		client:  client,
		baseURL: baseURL,
	}
}

// SetToken updates the bearer token used for API calls.
func (a *CloudRuAdapter) SetToken(token string) {
	clierrors.PinProcessSecret(token)
	a.mu.Lock()
	defer a.mu.Unlock()
	a.token = token
}

// SetTokenSource makes every request ask src for the token, with the token
// from SetToken as the fallback when src fails. A token taken once at the
// start of a command expired during a deploy that waited ten minutes for
// its VM (Fable on r3a); the provider keeps the token and renews it five
// minutes before it expires, so asking it per request costs nothing.
func (a *CloudRuAdapter) SetTokenSource(src func(context.Context) (string, error)) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.tokenSrc = src
}

func (a *CloudRuAdapter) getTokenAndSecrets(ctx context.Context) (string, []string) {
	a.mu.RLock()
	src, fallback := a.tokenSrc, a.token
	a.mu.RUnlock()
	if src != nil {
		if t, err := src(ctx); err == nil && t != "" {
			clierrors.RegisterProcessSecret(t)
			if fallback != "" && fallback != t {
				return t, []string{t, fallback}
			}
			return t, []string{t}
		}
	}
	if fallback != "" {
		clierrors.PinProcessSecret(fallback)
		return fallback, []string{fallback}
	}
	return "", nil
}

// CreateVM creates a new virtual machine via POST /api/v1.1/vms.
// The API expects a JSON array of VM specs and returns an array of created VMs.
func (a *CloudRuAdapter) CreateVM(ctx context.Context, req CreateVMRequest) (*VM, error) {
	// Metadata that carries a password or a value the caller gave: a
	// refusal that echoes the request shows by its class only (secretsent).
	// evo's public key, login and hostname alone leave the platform's
	// words as they are («Риск» to #2419).
	if req.SecretMetadata {
		secretsent.Mark(ctx)
	}
	body, err := json.Marshal([]CreateVMRequest{req})
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to marshal create request", "не удалось сформировать запрос на создание ВМ"), hintCheckRequest(), err)
	}

	resp, err := a.doWithRetry(ctx, http.MethodPost, "/api/v1.1/vms", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	respBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to read create response", "не удалось прочитать ответ на создание ВМ"), hintUnexpectedFormat(), err)
	}

	// Try array first, then single object.
	var vms []VM
	if err := json.Unmarshal(respBody, &vms); err == nil && len(vms) > 0 && vms[0].ID != "" {
		return &vms[0], nil
	}

	var vm VM
	if err := json.Unmarshal(respBody, &vm); err == nil && vm.ID != "" {
		return &vm, nil
	}

	_, activeSecrets := a.getTokenAndSecrets(ctx)
	return nil, clierrors.New(clierrors.CodeAPIError, i18n.Tf("create VM returned unexpected response: %s", "неожиданный ответ API на создание ВМ: %s", clierrors.SanitizeCloudBodyWithExtra(hideConsole(respBody), activeSecrets...)), i18n.T("Check API documentation", "Сверьтесь с документацией API"))
}

// VMIDMismatchError distinguishes a conflicting identity from a transient
// lookup failure, including when a VM read would otherwise be optional.
type VMIDMismatchError struct {
	Requested, Returned string
	err                 *clierrors.CLIError
}

func (e *VMIDMismatchError) Error() string { return e.err.Error() }
func (e *VMIDMismatchError) Unwrap() error { return e.err }

// IsVMIDMismatch marks a read that must not be retried or ignored.
func IsVMIDMismatch(err error) bool {
	_, ok := errors.AsType[*VMIDMismatchError](err)
	return ok
}

// MissingVMID treats an unidentified card as a terminal mismatch, including
// during a polling loop.
func MissingVMID(requested string) error {
	return &VMIDMismatchError{
		Requested: requested,
		err: clierrors.New(clierrors.CodeAPIError,
			i18n.T("The VM card did not identify the requested VM.", "В карточке ВМ нет запрошенного ID."),
			hintUnexpectedFormat()),
	}
}

// ValidateVMID requires both forms of the Compute VM response to identify
// the requested VM before any field on the card can be used.
func ValidateVMID(id, requested string) error {
	if strings.TrimSpace(id) == "" {
		return MissingVMID(requested)
	}
	if projectscope.SameExactID(id, requested) {
		return nil
	}
	return &VMIDMismatchError{
		Requested: requested, Returned: id,
		err: clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("VM detail response returned ID %q instead of requested %q",
				"ответ с данными ВМ вернул ID %q вместо запрошенного %q", id, requested),
			hintUnexpectedFormat()),
	}
}

// GetVM retrieves a virtual machine by ID via GET /api/v1/vms/{id}.
func (a *CloudRuAdapter) GetVM(ctx context.Context, id string) (*VM, error) {
	path := fmt.Sprintf("/api/v1/vms/%s", seg(id))
	resp, err := a.doWithRetry(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var vm VM
	if err := json.NewDecoder(resp.Body).Decode(&vm); err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to decode VM response", "не удалось разобрать ответ с данными ВМ"), hintUnexpectedFormat(), err)
	}
	if err := ValidateVMID(vm.ID, id); err != nil {
		return nil, err
	}
	return &vm, nil
}

// DeleteVM deletes a virtual machine by ID via DELETE /api/v1/vms/{id}.
func (a *CloudRuAdapter) DeleteVM(ctx context.Context, id string) error {
	path := fmt.Sprintf("/api/v1/vms/%s", seg(id))
	resp, err := a.doWithRetry(ctx, http.MethodDelete, path, nil)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// ListFlavors lists available flavors via GET /api/v1/flavors.
// Results are cached for 1 hour.
func (a *CloudRuAdapter) ListFlavors(ctx context.Context) ([]*Flavor, error) {
	a.mu.RLock()
	if a.flavors != nil && time.Now().Before(a.flavorExp) {
		cached := make([]*Flavor, len(a.flavors))
		copy(cached, a.flavors)
		a.mu.RUnlock()
		return cached, nil
	}
	a.mu.RUnlock()

	// Every page: the default page is 50, and a flavor named in .evo.yaml
	// past it was "not found" (api-contract §4.7).
	flavors, err := listAll[Flavor](a, ctx, "/api/v1/flavors", url.Values{}, true)
	if err != nil {
		return nil, err
	}

	a.mu.Lock()
	a.flavors = flavors
	a.flavorExp = time.Now().Add(flavorCacheTTL)
	a.mu.Unlock()

	result := make([]*Flavor, len(flavors))
	copy(result, flavors)
	return result, nil
}

// ListAvailabilityZones lists available zones via GET /api/v1/availability-zones.
func (a *CloudRuAdapter) ListAvailabilityZones(ctx context.Context) ([]*AvailabilityZone, error) {
	return listAll[AvailabilityZone](a, ctx, "/api/v1/availability-zones", nil, false)
}

// ListImages lists boot images via GET /api/v1/images, every page. A bare
// call returns only the shared catalogue — images built inside a project
// are invisible there. ListImagesInProject exists for those. An optional
// filter is sent as the server-side query (name, display_name, type,
// enabled, need_gpu, availability_zone_id); only the first one counts.
func (a *CloudRuAdapter) ListImages(ctx context.Context, filter ...ImageFilter) ([]*Image, error) {
	q := url.Values{}
	if len(filter) > 0 {
		q = filter[0].Query()
	}
	complete, _ := ctx.Value(imageSelectionKey{}).(bool)
	shape := listCompatible
	if complete || completeListRequested(ctx) {
		shape = listComplete
	}
	items, err := listPages[Image](a, ctx, "/api/v1/images", q, true, shape)
	if errors.Is(err, errMissingListPage) {
		return nil, clierrors.New(clierrors.CodeAPIError,
			i18n.T("Could not finish reading the image catalogue.", "Не удалось дочитать каталог образов."),
			i18n.T("Retry reading the catalogue.", "Повторите чтение каталога."))
	}
	return items, err
}

// ListImagesInProject returns the images owned by one project — the ones
// image_create makes.
func (a *CloudRuAdapter) ListImagesInProject(ctx context.Context, projectID string) ([]*Image, error) {
	if projectID == "" {
		return nil, nil
	}
	complete, _ := ctx.Value(imageSelectionKey{}).(bool)
	shape := listCompatible
	if complete || completeListRequested(ctx) {
		shape = listComplete
	}
	items, err := listPages[Image](a, ctx, "/api/v1/images", url.Values{"project_id": {projectID}}, true, shape)
	if errors.Is(err, errMissingListPage) {
		return nil, clierrors.New(clierrors.CodeAPIError,
			i18n.T("Could not finish reading the image catalogue.", "Не удалось дочитать каталог образов."),
			i18n.T("Retry reading the catalogue.", "Повторите чтение каталога."))
	}
	return items, err
}

type imageSelectionKey struct{}

// WithImageSelection marks ctx for complete-page image catalogue reads:
// pages without total or with a missing continuation fail with API_ERROR
// instead of looking like an empty catalogue.
func WithImageSelection(ctx context.Context) context.Context {
	return context.WithValue(ctx, imageSelectionKey{}, true)
}

// ProjectImageLister is the minimal surface needed to read a project's own
// images for selection.
type ProjectImageLister interface {
	ListImagesInProject(ctx context.Context, projectID string) ([]*Image, error)
}

// ProjectImagesForSelection reads a complete list before image selection
// declares an explicitly requested or configured image absent. The context
// carries this requirement through CloudAPI wrappers to the project catalogue
// reader.
func ProjectImagesForSelection(ctx context.Context, cloud ProjectImageLister, projectID string) ([]*Image, error) {
	items, err := cloud.ListImagesInProject(WithImageSelection(ctx), projectID)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(items))
	for _, img := range items {
		if img == nil {
			return nil, invalidListPage("/api/v1/images")
		}
		id := strings.TrimSpace(img.ID)
		if id == "" || seen[id] {
			return nil, invalidListPage("/api/v1/images")
		}
		seen[id] = true
	}
	return items, nil
}

// GetImage retrieves image details including metadata fields via GET /api/v1/images/{id}.
// The response contains an SVG icon field that can include raw control
// characters, which are invalid in JSON strings and make the strict decoder
// fail, so the body is sanitized before decoding.
func (a *CloudRuAdapter) GetImage(ctx context.Context, id string) (*ImageDetail, error) {
	path := fmt.Sprintf("/api/v1/images/%s", seg(id))
	resp, err := a.doWithRetry(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to read image response", "не удалось прочитать ответ с данными образа"), hintUnexpectedFormat(), err)
	}

	var img ImageDetail
	if err := json.Unmarshal(sanitizeJSONControlChars(body), &img); err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to decode image response", "не удалось разобрать ответ с данными образа"), hintUnexpectedFormat(), err)
	}
	return &img, nil
}

// sanitizeJSONControlChars replaces raw control characters (U+0000–U+001F,
// except the JSON-legal whitespace \t \n \r) with spaces, so a response whose
// string values contain literal control bytes (e.g. an embedded SVG icon) still
// parses. Structural JSON never contains other raw control bytes, so this is
// safe for decoding.
func sanitizeJSONControlChars(b []byte) []byte {
	out := make([]byte, len(b))
	for i, c := range b {
		if c < 0x20 && c != '\t' && c != '\n' && c != '\r' {
			out[i] = ' '
		} else {
			out[i] = c
		}
	}
	return out
}

// GetVMDetail retrieves full VM info including interfaces via GET /api/v1/vms/{id}.
func (a *CloudRuAdapter) GetVMDetail(ctx context.Context, id string) (*VMDetail, error) {
	path := fmt.Sprintf("/api/v1/vms/%s", seg(id))
	resp, err := a.doWithRetry(ctx, http.MethodGet, path, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var vm VMDetail
	if err := json.NewDecoder(resp.Body).Decode(&vm); err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to decode VM detail response", "не удалось разобрать подробные данные ВМ"), hintUnexpectedFormat(), err)
	}
	if err := ValidateVMID(vm.ID, id); err != nil {
		return nil, err
	}
	return &vm, nil
}

// CreateFloatingIP creates a floating IP and attaches it to a VM interface.
func (a *CloudRuAdapter) CreateFloatingIP(ctx context.Context, req CreateFloatingIPRequest) (*FloatingIP, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to marshal floating IP request", "не удалось сформировать запрос floating IP"), hintCheckRequest(), err)
	}

	resp, err := a.doWithRetry(ctx, http.MethodPost, "/api/v1/floating-ips", body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	var fip FloatingIP
	if err := json.NewDecoder(resp.Body).Decode(&fip); err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to decode floating IP response", "не удалось разобрать ответ с данными floating IP"), hintUnexpectedFormat(), err)
	}
	return &fip, nil
}

type cleanupIPReadKey struct{}

// ReadFloatingIPForCleanup requests proof for retiring a persisted receipt.
// An ordinary lookup can report that a resource was not found without
// establishing that a billed address in local state has been released.
func ReadFloatingIPForCleanup(ctx context.Context, cloud CloudAPI, id string) (*FloatingIP, error) {
	return cloud.GetFloatingIP(context.WithValue(ctx, cleanupIPReadKey{}, true), id)
}

// GetFloatingIP retrieves a floating IP by ID via GET /api/v1/floating-ips/{id}.
func (a *CloudRuAdapter) GetFloatingIP(ctx context.Context, id string) (*FloatingIP, error) {
	path := fmt.Sprintf("/api/v1/floating-ips/%s", seg(id))
	resp, err := a.computeRequest(ctx, http.MethodGet, path, nil, verifyFloatingIPMissing(id))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, status, err := httpretry.ReadAPIResponse(resp.Request, resp, maxListBody)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, clierrors.New(clierrors.CodeAPIError, i18n.T("The service did not return a complete floating IP card.", "Сервис не вернул полную карточку плавающего IP."), hintUnexpectedFormat())
	}
	var fip FloatingIP
	if err := json.Unmarshal(body, &fip); err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to decode floating IP response", "не удалось разобрать ответ с данными floating IP"), hintUnexpectedFormat(), err)
	}
	if fip.ID == "" || fip.ID != id {
		return nil, clierrors.New(clierrors.CodeAPIError, i18n.T("The service did not return the requested floating IP ID. Its release is unconfirmed.", "Сервис не вернул запрошенный ID плавающего IP. Освобождение не подтверждено."), hintUnexpectedFormat())
	}
	return &fip, nil
}

func verifyFloatingIPMissing(fipID string) func(*http.Request, *http.Response) error {
	return func(req *http.Request, resp *http.Response) error {
		defer resp.Body.Close()
		if resp.Header.Get("Content-Range") != "" || resp.Request != nil && resp.Request.URL.String() != req.URL.String() {
			if resp.StatusCode == http.StatusGone {
				return clierrors.Wrap(clierrors.CodeAPIError, i18n.T("The service did not confirm this floating IP is gone.", "Сервис не подтвердил удаление этого плавающего IP."), hintUnexpectedFormat(), &StatusError{Status: resp.StatusCode})
			}
			return clierrors.New(clierrors.CodeAPIError, i18n.T("The service did not confirm this floating IP is absent.", "Сервис не подтвердил отсутствие этого плавающего IP."), hintUnexpectedFormat())
		}
		body, _, err := httpretry.ReadAPIResponse(req, resp, maxErrorBody)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusGone {
			if !floatingIPGoneReply(body, fipID, expectedProjectFrom(req.Context())) {
				return clierrors.Wrap(clierrors.CodeAPIError,
					i18n.T("The service did not confirm this floating IP is gone.", "Сервис не подтвердил удаление этого плавающего IP."),
					hintUnexpectedFormat(), &StatusError{Status: resp.StatusCode, Body: clierrors.SanitizeCloudBodyWithExtra(hideConsole(body), httpretry.ActiveSecretsFromContext(req.Context())...)})
			}
			return nil
		}
		strict, _ := req.Context().Value(cleanupIPReadKey{}).(bool)
		if strict && !floatingIPMissingReply(body, fipID) {
			return clierrors.New(clierrors.CodeAPIError, i18n.T("The service did not confirm this floating IP is absent.", "Сервис не подтвердил отсутствие этого плавающего IP."), hintUnexpectedFormat())
		}
		return nil
	}
}

// floatingIPGoneReply requires a service-confirmed 410 Gone specifically for
// the requested floating IP. Routing/gateway errors, missing-parent errors,
// wrong resource codes, generic bare messages without a service code, and
// replies naming a different resource ID or project ID are rejected.
func floatingIPGoneReply(body []byte, wantID, wantProject string) bool {
	fields, code, message, ok := computeRefusalFields(body)
	if !ok || !refusalIdentityMatches(fields, "floating_ip", wantID, wantProject) {
		return false
	}
	if string(code) == "5" {
		switch message {
		case "resource not found", "resource gone", "resource is gone", "floating ip gone", "floating ip is gone", "floating ip deleted":
			return true
		}
		return false
	}
	hasFIPCode := false
	if code != nil {
		var value string
		if json.Unmarshal(code, &value) != nil {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "floating_ip_not_found", "floating_ip_gone", "floating_ip_deleted":
			hasFIPCode = true
		case "resource_gone":
			// Generic code still requires a floating-IP-specific message below.
		default:
			return false
		}
	}
	switch message {
	case "floating ip not found", "floating ip with this id is not found", "floatingip with this id is not found",
		"floating ip gone", "floating ip is gone", "floating ip with this id is gone",
		"floating ip deleted", "floating ip is deleted", "floating ip already deleted", "floating ip has been deleted", "floating ip was deleted":
		return true
	case "gone", "resource gone", "resource is gone", "resource deleted", "resource has been deleted":
		return hasFIPCode
	}
	return false
}

// A complete 404 on GET of the recorded address must describe a missing
// resource. A gateway route, a different resource code, another resource ID,
// a dependent object error, or an ambiguous body cannot settle a potentially
// billed address.
func floatingIPMissingReply(body []byte, requestedID string) bool {
	code, message, fromDetail, ok := computeFloatingIPRefusal(body)
	if !ok {
		return false
	}
	// Cloud.ru Compute gRPC-gateway returns numeric code 5 (NOT_FOUND) with
	// "resource not found" for an absent resource, whereas an unmatched route
	// returns code 5 with "Not Found". Only exact numeric 5 with unambiguous
	// "resource not found" (and no conflicting detail) or explicit floating IP
	// not-found text is accepted here.
	if string(code) == "5" {
		return (!fromDetail && message == "resource not found") || isFloatingIPNotFoundText(message, requestedID)
	}
	if code != nil {
		var strCode string
		if json.Unmarshal(code, &strCode) == nil {
			switch strings.ToLower(strings.TrimSpace(strCode)) {
			case "floating_ip_not_found":
				return message == "not found" || message == "resource not found" || message == "gone" || isFloatingIPNotFoundText(message, requestedID)
			case "not_found":
				return isFloatingIPNotFoundText(message, requestedID)
			default:
				return false
			}
		}
		var numCode int
		if json.Unmarshal(code, &numCode) == nil && numCode == http.StatusNotFound {
			return isFloatingIPNotFoundText(message, requestedID)
		}
		return false
	}
	// Preserve legacy unambiguous {"message":"gone"} confirmation without a
	// conflicting code or detail field.
	if !fromDetail && message == "gone" {
		return true
	}
	return isFloatingIPNotFoundText(message, requestedID)
}

func isFloatingIPNotFoundText(message, requestedID string) bool {
	msg := strings.TrimSpace(strings.ToLower(message))
	msg = strings.TrimRight(msg, ".!")
	msg = strings.TrimSpace(msg)

	var rest string
	for _, prefix := range []string{"floating ip", "floating_ip", "floatingip"} {
		if strings.HasPrefix(msg, prefix) {
			tail := msg[len(prefix):]
			if tail != "" && tail[0] == ' ' {
				rest = strings.TrimSpace(tail)
				break
			}
		}
	}
	if rest == "" {
		return false
	}
	switch rest {
	case "not found", "is not found", "was not found", "does not exist",
		"with this id not found", "with this id is not found", "with this id was not found", "with this id does not exist":
		return true
	}

	// Accept an explicit ID only when it matches the requested floating IP ID
	// and is followed directly by a not-found predicate (rejecting dependent
	// objects such as interfaces, subnets, ports, or attachments).
	for _, idPrefix := range []string{"with id ", "with id=", "with id:", "id ", "id=", "id:"} {
		if strings.HasPrefix(rest, idPrefix) {
			rest = strings.TrimSpace(rest[len(idPrefix):])
			break
		}
	}
	var idPart string
	for _, suffix := range []string{" is not found", " was not found", " not found", " does not exist"} {
		if strings.HasSuffix(rest, suffix) {
			idPart = strings.TrimSpace(strings.TrimSuffix(rest, suffix))
			break
		}
	}
	if idPart == "" {
		return false
	}
	for _, pair := range [][2]string{{"'", "'"}, {`"`, `"`}, {"(", ")"}, {"[", "]"}} {
		if strings.HasPrefix(idPart, pair[0]) && strings.HasSuffix(idPart, pair[1]) && len(idPart) >= 2 {
			idPart = strings.TrimSpace(idPart[len(pair[0]) : len(idPart)-len(pair[1])])
			break
		}
	}
	wantID := strings.ToLower(strings.TrimSpace(requestedID))
	return wantID != "" && idPart == wantID
}

// computeFloatingIPRefusal parses the error object once and extracts an
// unambiguous refusal code and text (from "message" or FastAPI-style "detail")
// while rejecting duplicate keys, gateway error_msg fields, and conflicting
// message/detail texts.
func computeFloatingIPRefusal(body []byte) (code json.RawMessage, message string, fromDetail bool, ok bool) {
	fields, parsed := parseRefusalFields(body)
	if !parsed {
		return nil, "", false, false
	}
	rawMsg, hasMsg := fields["message"]
	rawDet, hasDet := fields["detail"]
	if !hasMsg && !hasDet {
		return nil, "", false, false
	}
	var normMsg, normDet string
	if hasMsg {
		var msg string
		if json.Unmarshal(rawMsg, &msg) != nil {
			return nil, "", false, false
		}
		normMsg = strings.ToLower(strings.TrimSpace(msg))
		if normMsg == "" {
			return nil, "", false, false
		}
	}
	if hasDet {
		var det string
		if json.Unmarshal(rawDet, &det) != nil {
			return nil, "", false, false
		}
		normDet = strings.ToLower(strings.TrimSpace(det))
		if normDet == "" {
			return nil, "", false, false
		}
	}
	if hasMsg && hasDet && normMsg != normDet {
		return nil, "", false, false
	}
	if hasMsg {
		return fields["code"], normMsg, false, true
	}
	return fields["code"], normDet, true, true
}

// maxErrorBody bounds how much of an error response is read into a message.
const maxErrorBody = 64 << 10

// readErrorBody reads and closes the body of a refused call: at most
// maxErrorBody, failing closed on read errors or bodies larger than the cap
// so a reflected secret split across the 64 KiB boundary can never leak.
// Console fields of a VM are hidden (hideConsole) before sanitization.
func readErrorBody(resp *http.Response, extraSecrets ...string) string {
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxErrorBody+1))
	resp.Body.Close()
	if err != nil {
		return clierrors.OmittedBodyIncomplete()
	}
	if len(b) > maxErrorBody {
		return clierrors.OmittedBodyTooLarge()
	}
	if resp.ContentLength > 0 && int64(len(b)) != resp.ContentLength {
		return clierrors.OmittedBodyIncomplete()
	}
	return clierrors.SanitizeCloudBodyWithExtra(hideConsole(b), extraSecrets...)
}

// Texts shared by several errors of the adapter, in the language of the CLI.
func hintUnexpectedFormat() string {
	return i18n.T("API returned unexpected format", "API вернул ответ в неожиданном формате")
}

func hintUnexpectedFormatVerbose() string {
	return i18n.T("API returned unexpected format — the verbose mode of evo shows the answer",
		"API вернул ответ в неожиданном формате — подробный режим evo покажет ответ")
}

func hintCheckRequest() string {
	return i18n.T("Check request parameters", "Проверьте параметры запроса")
}

func hintCancelled() string {
	return i18n.T("The operation was cancelled.", "Операция отменена.")
}

func msgRateLimited() string {
	return i18n.T("API rate limit exceeded after retries", "превышен лимит запросов к API, повторы не помогли")
}

func hintRateLimited() string {
	return i18n.T("Wait a moment and try again", "Подождите немного и повторите")
}

func hintStatusPage() string {
	return i18n.T("Check Cloud.ru status page or try again later", "Проверьте страницу статуса Cloud.ru или повторите позже")
}

// StatusError is the HTTP status of a failed API call; it is the cause
// wrapped in the CLIError the adapter returns.
type StatusError struct {
	Status int
	Body   string
	Quota  bool
}

func (e *StatusError) Error() string {
	return fmt.Sprintf("HTTP %d: %s", e.Status, clierrors.SanitizeCloudBody(e.Body))
}

// HTTPStatus returns the HTTP status behind err, or 0.
func HTTPStatus(err error) int {
	var se *StatusError
	if errors.As(err, &se) {
		return se.Status
	}
	return 0
}

// NotInCurrentState reports the API's 422 for a resource that cannot be
// changed or deleted in its current state (…_from_current_state): one
// still being created, attached or deleted. Waited out, it goes through.
func NotInCurrentState(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == http.StatusUnprocessableEntity && strings.Contains(se.Body, "_from_current_state")
}

// firstBackoff returns the delay before the first retry.
func (a *CloudRuAdapter) firstBackoff() time.Duration {
	if a.Backoff > 0 {
		return a.Backoff
	}
	if httpretry.DefaultBackoff > 0 {
		return httpretry.DefaultBackoff
	}
	return initialBackoff
}

// computeRetry is what the compute API repeats beyond httpretry's own: a
// DELETE after a dropped connection (tracked via httpretry.WriteRetry so a
// repeat answering 404 reports API_UNREACHABLE rather than NOT_FOUND) and a
// read after a 500 (the API 500s under bursts of concurrent reads; a couple of
// retries clear it).
// Its Retry-After is not waited out: a 429 is retried after the backoff
// (TestFault_HTTP_CreateVM429UsesBackoffNotRetryAfter). POST and PUT are
// never repeated after a dropped connection: the server may have applied
// them.
var computeRetry = httpretry.Policy{DropMethods: []string{http.MethodDelete}, ReadStatuses: []int{http.StatusInternalServerError}, BackoffOnly: true}

// doWithRetry sends one request through httpretry with computeRetry — the
// one retry loop of evo (process audit 1.2.1, 6.1) — and turns the final
// answer into evo's errors.
func (a *CloudRuAdapter) doWithRetry(ctx context.Context, method, path string, body []byte) (*http.Response, error) {
	return a.computeRequest(ctx, method, path, body, nil)
}

// verifyMissing is set by callers that use a 404 as proof of absence.
func (a *CloudRuAdapter) computeRequest(ctx context.Context, method, path string, body []byte, verifyMissing func(*http.Request, *http.Response) error) (*http.Response, error) {
	return a.computeRequestWithPolicy(ctx, method, path, body, verifyMissing, computeRetry)
}

func (a *CloudRuAdapter) computeRequestWithPolicy(ctx context.Context, method, path string, body []byte, verifyMissing func(*http.Request, *http.Response) error, policy httpretry.Policy) (*http.Response, error) {
	var bodyReader io.Reader
	if body != nil {
		bodyReader = bytes.NewReader(body)
	}
	var writeRetry *httpretry.WriteRetry
	if method != http.MethodGet && method != http.MethodHead {
		ctx, writeRetry = httpretry.WithWriteRetry(ctx)
	}
	tok, activeSecrets := a.getTokenAndSecrets(ctx)
	req, err := http.NewRequestWithContext(httpretry.WithActiveSecrets(ctx, activeSecrets...), method, a.baseURL+path, bodyReader)
	if err != nil {
		return nil, clierrors.Wrap(clierrors.CodeAPIError, i18n.T("failed to create HTTP request", "не удалось сформировать HTTP-запрос"), i18n.T("Check API configuration", "Проверьте настройки адреса API"), err)
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}

	client := *a.client
	client.Transport = &httpretry.Transport{Base: a.client.Transport, Backoff: a.firstBackoff(), Policy: policy}
	resp, err := httpretry.Do(&client, req)
	if err != nil {
		var unknown *clierrors.UnknownResponseError
		if errors.As(err, &unknown) {
			return nil, clierrors.UnknownResponse(unknown.Status)
		}
		if errors.Is(ctx.Err(), context.Canceled) || errors.Is(err, context.Canceled) {
			cause := err
			if ctxErr := ctx.Err(); errors.Is(ctxErr, context.Canceled) && !errors.Is(err, context.Canceled) {
				cause = errors.Join(err, ctxErr)
			}
			return nil, clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.T("request cancelled", "запрос отменён"), hintCancelled(), cause)
		}
		var timeout net.Error
		if errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &timeout) && timeout.Timeout()) {
			cause := err
			if ctxErr := ctx.Err(); errors.Is(ctxErr, context.DeadlineExceeded) && !errors.Is(err, context.DeadlineExceeded) {
				cause = errors.Join(err, ctxErr)
			}
			cleanPath, _, _ := strings.Cut(path, "?")
			msg := i18n.Tf("timed out reading %s", "истекло время ожидания ответа %s", cleanPath)
			hint := i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите")
			if method == http.MethodDelete {
				msg = i18n.T("delete request timed out locally waiting for Cloud.ru API response", "истекло локальное время ожидания ответа API Cloud.ru на запрос удаления")
				hint = i18n.T("The delete request was sent and timed out locally before a response arrived; it may have already removed the resource. Check its state before retrying.",
					"Запрос удаления был отправлен, но истекло локальное время ожидания ответа; ресурс уже мог быть удалён. Проверьте его состояние перед повтором.")
			} else if method != http.MethodGet {
				msg = i18n.Tf("timed out calling %s", "истекло время ожидания ответа %s", cleanPath)
				if method != http.MethodHead {
					hint = i18n.T("The request may have reached Cloud.ru before the connection broke: check the Cloud.ru console for a resource it created before retrying.",
						"Запрос мог дойти до Cloud.ru до обрыва соединения: прежде чем повторять, проверьте в консоли Cloud.ru, не создан ли ресурс.")
				}
			}
			return nil, clierrors.Wrap(clierrors.CodeAPIUnreachable, msg, hint, cause)
		}
		// An untrusted certificate stays untrusted; the request never left.
		untrusted := clierrors.TLSUntrusted(err)
		hint := clierrors.NetworkHint(err, i18n.T("Check your network connection and try again", "Проверьте подключение к сети и повторите"))
		if method == http.MethodDelete && !untrusted {
			hint = i18n.T("The delete request was sent and may have already removed the resource before the connection broke. Check its state before retrying.",
				"Запрос удаления был отправлен и мог уже удалить ресурс до обрыва соединения. Проверьте его состояние перед повтором.")
		} else if method != http.MethodGet && method != http.MethodHead && !untrusted {
			hint = i18n.T("The request may have reached Cloud.ru before the connection broke: check the Cloud.ru console for a resource it created before retrying.",
				"Запрос мог дойти до Cloud.ru до обрыва соединения: прежде чем повторять, проверьте в консоли Cloud.ru, не создан ли ресурс.")
		}
		return nil, clierrors.Wrap(clierrors.CodeAPIUnreachable, i18n.T("cannot reach Cloud.ru API", "API Cloud.ru недоступен"), hint, err)
	}

	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 300:
		if resp.Request == nil {
			resp.Request = req
		}
		return resp, nil

	case resp.StatusCode >= 300 && resp.StatusCode < 400:
		resp.Body.Close()
		return nil, clierrors.UnknownResponse(resp.StatusCode)
	case resp.StatusCode == http.StatusTooManyRequests:
		resp.Body.Close()
		if httpretry.IsOnce(ctx) || httpretry.IsSingleSend(req) {
			return nil, clierrors.Wrap(clierrors.CodeAPIRateLimited, i18n.T("API rate limit exceeded", "превышен лимит запросов к API"), hintRateLimited(), &StatusError{Status: resp.StatusCode})
		}
		return nil, clierrors.Wrap(clierrors.CodeAPIRateLimited, msgRateLimited(), hintRateLimited(), &StatusError{Status: resp.StatusCode})

	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		respBody := readErrorBody(resp, activeSecrets...)
		cause := &StatusError{Status: resp.StatusCode, Body: respBody}
		if resp.StatusCode == http.StatusUnauthorized {
			return nil, clierrors.Wrap(clierrors.CodeAuthExpired, i18n.T("Cloud.ru API rejected the token (401)", "API Cloud.ru отклонил токен (401)"),
				clierrors.TokenRejectedHint(), cause)
		}
		return nil, clierrors.Wrap(clierrors.CodeAuthFailed, i18n.Tf("access denied (403) for %s %s: %s", "доступ запрещён (403): %s %s: %s", method, path, respBody),
			clierrors.NoRoleHint(), cause)

	case resp.StatusCode == http.StatusNotFound:
		if method != http.MethodGet && method != http.MethodHead && writeRetry.RetriedAfterDrop() {
			resp.Body.Close()
			return nil, clierrors.New(clierrors.CodeAPIUnreachable,
				i18n.Tf("delete response was lost and the retry returned 404: %s %s", "ответ на удаление потерян, повтор вернул 404: %s %s", method, path),
				i18n.T("The first delete request may have already removed the resource. Check it or repeat the delete to confirm it is gone.",
					"Первый запрос уже мог удалить ресурс. Проверьте его состояние или повторите удаление, чтобы подтвердить отсутствие."))
		}
		var evidence error
		if verifyMissing != nil {
			if err := verifyMissing(req, resp); err != nil {
				return nil, err
			}
		} else if projectID, _ := ctx.Value(cleanupRuleReadKey{}).(string); projectID != "" && strings.HasSuffix(req.URL.Path, "/rules") {
			if ruleGroupMissingReply(resp) {
				evidence = errRuleGroupMissing
			}
		} else {
			resp.Body.Close()
		}
		cause := error(&StatusError{Status: resp.StatusCode})
		if evidence != nil {
			cause = errors.Join(evidence, cause)
		}
		return nil, clierrors.Wrap(notFoundCode(path), i18n.Tf("resource not found: %s %s", "ресурс не найден — %s %s", method, path),
			i18n.T("Verify the resource ID and API endpoint", "Проверьте ID ресурса и адрес API"), cause)

	case resp.StatusCode == http.StatusGone && method == http.MethodGet && verifyMissing != nil:
		if err := verifyMissing(req, resp); err != nil {
			return nil, err
		}
		return nil, clierrors.Wrap(notFoundCode(path), i18n.Tf("resource is gone (410): %s %s", "ресурс удалён (410): %s %s", method, path),
			i18n.T("The resource is no longer present.", "Ресурс больше не существует."), &StatusError{Status: http.StatusGone})

	case resp.StatusCode >= 500 && resp.StatusCode < 600 && method == http.MethodGet && resp.Header.Get(httpretry.Replaced) == "":
		// A read the transport repeated (computeRetry) and still failed.
		respBody := readErrorBody(resp, activeSecrets...)
		msg := i18n.Tf("API returned status %d after %d retries: %s", "API вернул статус %d после %d повторов: %s", resp.StatusCode, httpretry.MaxRetries, respBody)
		return nil, clierrors.Wrap(clierrors.CodeAPIError, msg, hintStatusPage(), &StatusError{Status: resp.StatusCode, Body: respBody})

	default:
		respBody := readErrorBody(resp, activeSecrets...)
		msg := i18n.Tf("API returned status %d: %s", "API вернул статус %d: %s", resp.StatusCode, respBody)
		hint := hintStatusPage()
		switch {
		case resp.StatusCode == http.StatusRequestTimeout:
			// 408 Request Timeout has an unknown outcome (intent.OutcomeUnknown):
			// a write such as CreateVM may have succeeded on the server, so tell
			// the caller to verify the actual result before retrying rather than
			// advising a blind retry or framing it as a parameter rejection.
			if strings.TrimSpace(respBody) == "" {
				msg = i18n.Tf("API request timed out (HTTP %d) with no details", "Истёк таймаут запроса к API (HTTP %d) без деталей", resp.StatusCode)
			} else {
				msg = i18n.Tf("API request timed out (HTTP %d): %s", "Истёк таймаут запроса к API (HTTP %d): %s", resp.StatusCode, respBody)
			}
			hint = clierrors.RequestTimeoutHint()
		case resp.StatusCode >= 400 && resp.StatusCode < 500:
			// 400/409/422: this request is refused; waiting will not help.
			if strings.TrimSpace(respBody) == "" {
				msg = i18n.Tf("API returned status %d with no details", "API вернул статус %d без деталей", resp.StatusCode)
				hint = i18n.T("Cloud.ru rejected the request without details. Do not repeat the same call unchanged: check the request parameters and resource state.",
					"Cloud.ru отклонил запрос без деталей. Не повторяйте тот же вызов без изменений: проверьте параметры запроса и состояние ресурсов.")
			} else {
				hint = i18n.T("Cloud.ru rejected the request; the message above says why.", "Cloud.ru отклонил запрос; причина — в сообщении выше.")
			}
		case method == http.MethodDelete && resp.Header.Get(httpretry.Replaced) == "" &&
			(resp.StatusCode == http.StatusBadGateway || resp.StatusCode == http.StatusServiceUnavailable || resp.StatusCode == http.StatusGatewayTimeout):
			hint = i18n.Tf("The delete request was sent (HTTP %d) and may have already removed the resource. Check its state before retrying.",
				"Запрос удаления был отправлен (HTTP %d) и мог уже удалить ресурс. Проверьте его состояние перед повтором.", resp.StatusCode)
		}
		return nil, clierrors.Wrap(clierrors.CodeAPIError, msg, hint, &StatusError{Status: resp.StatusCode, Body: respBody})
	}
}

// IsRejectedSeeMessageHint reports whether hint points the caller to the
// service's own refusal text above. Callers that hide the service's text
// replace it so the hint stays consistent with what is visible.
func IsRejectedSeeMessageHint(hint string) bool {
	return hint == "Cloud.ru rejected the request; the message above says why." ||
		hint == "Cloud.ru отклонил запрос; причина — в сообщении выше."
}

// notFoundCode is the code of a 404 on path: VM_NOT_FOUND for a VM
// (/api/v1/vms, /api/v1.1/vms/{id}/…), NOT_FOUND for anything else — a
// disk, a floating IP, a rule (QA-10: "delete disk: VM_NOT_FOUND"). Both
// exit with 4.
func notFoundCode(path string) string {
	if i := strings.IndexAny(path, "?#"); i >= 0 {
		path = path[:i]
	}
	// "/api/<version>/<collection>/…"
	parts := strings.SplitN(strings.TrimPrefix(path, "/"), "/", 4)
	if len(parts) >= 3 && parts[0] == "api" && parts[2] == "vms" {
		return clierrors.CodeVMNotFound
	}
	return clierrors.CodeNotFound
}

// The power commands of POST /api/v1/vms/{id}/set-power (VmPowerEnum of
// the Compute specification).
const (
	PowerOn     = "power_on"
	PowerOff    = "power_off"
	PowerReboot = "reboot"
)

// SetVMPower sends a power command to a VM via POST
// /api/v1/vms/{id}/set-power {state}. The answer is 204 with no body: the
// platform gives no operation to follow, the state of the VM is the only
// progress. A VM it does not find and a state the command is not accepted
// in are both 422 (the specification declares no 404 here).
func (a *CloudRuAdapter) SetVMPower(ctx context.Context, id, command string) error {
	body, err := json.Marshal(map[string]string{"state": command})
	if err != nil {
		return err
	}
	resp, err := a.doWithRetry(ctx, http.MethodPost, fmt.Sprintf("/api/v1/vms/%s/set-power", seg(id)), body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

// SetVMFlavor changes the flavor of a VM via PUT /api/v1/vms/{id}
// {flavor_id}. The answer is 200 with the card of the VM and no operation
// to follow: the state of the VM (updating) is the progress. A VM it does
// not find, a flavor it does not find or does not give the VM, and a state
// it does not take the change in are all 422 (the specification).
func (a *CloudRuAdapter) SetVMFlavor(ctx context.Context, id, flavorID string) error {
	body, err := json.Marshal(map[string]string{"flavor_id": flavorID})
	if err != nil {
		return err
	}
	resp, err := a.doWithRetry(ctx, http.MethodPut, fmt.Sprintf("/api/v1/vms/%s", seg(id)), body)
	if err != nil {
		return err
	}
	resp.Body.Close()
	return nil
}

const interfacesPath = "/api/v1/interfaces"

// ListInterfaces lists the project's network interfaces via
// GET /api/v1/interfaces?project_id=….
func (a *CloudRuAdapter) ListInterfaces(ctx context.Context, projectID string) ([]*Interface, error) {
	items, err := listProjectPages[Interface](a, ctx, interfacesPath, projectID, listComplete)
	if err != nil {
		return nil, err
	}
	seen := make(map[string]bool, len(items))
	for _, in := range items {
		if in == nil {
			return nil, invalidListPage(interfacesPath)
		}
		id := strings.TrimSpace(in.ID)
		key := strings.ToLower(id)
		if !isUUID(id) || seen[key] {
			return nil, invalidListPage(interfacesPath)
		}
		in.ID = id
		seen[key] = true
	}
	return items, nil
}
