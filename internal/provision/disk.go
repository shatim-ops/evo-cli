// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// CreateDiskReq mirrors POST /api/v1/disks. Required (confirmed via the live 422
// validator): name, size, project_id (in body), availability_zone_id (UUID v4),
// and exactly one of disk_type_id / disk_type_name.
type CreateDiskReq struct {
	Name               string `json:"name"`
	Size               int    `json:"size"` // GB
	DiskTypeName       string `json:"disk_type_name,omitempty"`
	DiskTypeID         string `json:"disk_type_id,omitempty"`
	AvailabilityZoneID string `json:"availability_zone_id"`
	ProjectID          string `json:"project_id"`
}

// ListDisks lists disks (volumes) in a project. When WithCompleteList(ctx) is
// set, every page must use the paginated {items, total} envelope
// (listCompleteEnvelope) and every row must carry a usable ID.
func (a *CloudRuAdapter) ListDisks(ctx context.Context, projectID string) ([]map[string]any, error) {
	// Every page: the API's default page is 50 disks (release QA, C-api 2).
	shape := listCompatible
	complete := completeListRequested(ctx)
	if complete {
		shape = listCompleteEnvelope
	}
	disks, err := listRaw(a, ctx, "/api/v1/disks", projectID, shape)
	if err != nil {
		return nil, err
	}
	if complete {
		for _, d := range disks {
			id, _ := d["id"].(string)
			if strings.TrimSpace(id) == "" {
				return nil, invalidListPage("/api/v1/disks")
			}
		}
	}
	return disks, nil
}

// GetDisk reads one disk by id (GET /api/v1/disks/{id}); a disk that is
// not there is a 404 error.
func (a *CloudRuAdapter) GetDisk(ctx context.Context, diskID string) (map[string]any, error) {
	path := fmt.Sprintf("/api/v1/disks/%s", seg(diskID))
	resp, err := a.computeRequest(ctx, http.MethodGet, path, nil, verifyDiskMissing(diskID))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, status, err := httpretry.ReadAPIResponse(resp.Request, resp, maxListBody)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK || resp.Request.Response != nil {
		return nil, invalidDiskReply()
	}
	var m map[string]any
	if err := json.Unmarshal(body, &m); err != nil || m == nil {
		return nil, invalidDiskReply()
	}
	return m, nil
}

// A partial or redirected 404/410 does not establish that the recorded disk is gone.
func verifyDiskMissing(diskID string) func(*http.Request, *http.Response) error {
	return func(req *http.Request, resp *http.Response) error {
		defer resp.Body.Close()
		if resp.Header.Get("Content-Range") != "" || resp.Request != nil && resp.Request.URL.String() != req.URL.String() {
			if resp.StatusCode == http.StatusGone {
				return clierrors.Wrap(clierrors.CodeAPIError,
					i18n.T("The service did not confirm this disk is gone.", "Сервис не подтвердил удаление этого диска."),
					hintUnexpectedFormat(), &StatusError{Status: resp.StatusCode})
			}
			return invalidDiskReply()
		}
		body, _, err := httpretry.ReadAPIResponse(req, resp, maxErrorBody)
		if err != nil {
			return err
		}
		if resp.StatusCode == http.StatusGone && !diskGoneReply(body, diskID, expectedProjectFrom(req.Context())) {
			return clierrors.Wrap(clierrors.CodeAPIError,
				i18n.T("The service did not confirm this disk is gone.", "Сервис не подтвердил удаление этого диска."),
				hintUnexpectedFormat(), &StatusError{Status: resp.StatusCode, Body: clierrors.SanitizeCloudBodyWithExtra(hideConsole(body), httpretry.ActiveSecretsFromContext(req.Context())...)})
		}
		return nil
	}
}

// diskGoneReply requires a service-confirmed 410 Gone specifically for the
// requested disk. Routing/gateway errors, missing-parent errors, wrong
// resource codes, generic bare messages without a service code, and replies
// naming a different resource ID or project ID are rejected.
func diskGoneReply(body []byte, wantID, wantProject string) bool {
	fields, code, message, ok := computeRefusalFields(body)
	if !ok || !refusalIdentityMatches(fields, "disk", wantID, wantProject) {
		return false
	}
	if string(code) == "5" {
		switch message {
		case "resource not found", "resource gone", "resource is gone", "disk gone", "disk is gone", "disk deleted":
			return true
		}
		return false
	}
	hasDiskCode := false
	if code != nil {
		var value string
		if json.Unmarshal(code, &value) != nil {
			return false
		}
		switch strings.ToLower(strings.TrimSpace(value)) {
		case "disk_not_found", "disk_gone", "disk_deleted", "volume_not_found", "volume_gone", "volume_deleted":
			hasDiskCode = true
		case "resource_gone":
			// Generic code still requires a disk/volume-specific message below.
		default:
			return false
		}
	}
	switch message {
	case "disk not found", "disk with this id is not found",
		"disk gone", "disk is gone", "disk with this id is gone",
		"disk deleted", "disk is deleted", "disk already deleted", "disk has been deleted", "disk was deleted",
		"volume gone", "volume is gone", "volume deleted", "volume is deleted":
		return true
	case "gone", "resource gone", "resource is gone", "resource deleted", "resource has been deleted":
		return hasDiskCode
	}
	return false
}

func invalidDiskReply() error {
	return clierrors.New(clierrors.CodeAPIError, i18n.T("The service did not return a complete response for this disk.", "Сервис не вернул полный ответ о диске."), hintUnexpectedFormat())
}

// CreateDisk creates a disk and returns the raw API object.
func (a *CloudRuAdapter) CreateDisk(ctx context.Context, req CreateDiskReq) (map[string]any, error) {
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	path := "/api/v1/disks"
	if req.ProjectID != "" {
		path += "?project_id=" + url.QueryEscape(req.ProjectID)
	}
	resp, err := a.doWithRetry(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var m map[string]any
	if err := json.NewDecoder(resp.Body).Decode(&m); err != nil {
		return nil, err
	}
	return m, nil
}

// AttachDisk attaches a disk to a VM via POST /api/v1/disks/{id}/attach {vm_id}.
func (a *CloudRuAdapter) AttachDisk(ctx context.Context, diskID, vmID, projectID string) (map[string]any, error) {
	return a.diskAction(ctx, "attach", diskID, vmID, projectID)
}

// DetachDisk detaches a disk from a VM via POST /api/v1/disks/{id}/detach {vm_id}.
func (a *CloudRuAdapter) DetachDisk(ctx context.Context, diskID, vmID, projectID string) (map[string]any, error) {
	return a.diskAction(ctx, "detach", diskID, vmID, projectID)
}

func (a *CloudRuAdapter) diskAction(ctx context.Context, action, diskID, vmID, projectID string) (map[string]any, error) {
	body, err := json.Marshal(map[string]string{"vm_id": vmID})
	if err != nil {
		return nil, err
	}
	path := fmt.Sprintf("/api/v1/disks/%s/%s", seg(diskID), action)
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	resp, err := a.doWithRetry(ctx, http.MethodPost, path, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var m map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&m)
	return m, nil
}

// MaxDiskGB is the largest disk: 16 TB (docs, «Диски», ограничения;
// maximum 16384 of size in PublicDiskCreateRequest/UpdateRequest).
const MaxDiskGB = 16384

// ResizeDisk grows a disk to sizeGB via PUT /api/v1/disks/{id} {size}. The API
// caps size at MaxDiskGB and forbids SHRINK and free-tier resize (returns 422).
func (a *CloudRuAdapter) ResizeDisk(ctx context.Context, diskID string, sizeGB int, projectID string) (map[string]any, error) {
	body, err := json.Marshal(map[string]int{"size": sizeGB})
	if err != nil {
		return nil, err
	}
	return a.ResizeDiskBody(ctx, diskID, body, projectID)
}

// ResizeDiskBody sends the exact JSON frozen by the consent gate.
func (a *CloudRuAdapter) ResizeDiskBody(ctx context.Context, diskID string, body []byte, projectID string) (map[string]any, error) {
	path := fmt.Sprintf("/api/v1/disks/%s", seg(diskID))
	if projectID != "" {
		path += "?project_id=" + url.QueryEscape(projectID)
	}
	resp, err := a.computeRequest(httpretry.SingleSend(ctx), http.MethodPut, path, body, nil)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	data, status, err := httpretry.ReadAPIResponse(resp.Request, resp, maxListBody)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if status != http.StatusOK || json.Unmarshal(data, &m) != nil || !validResizeReply(m, diskID) {
		return nil, clierrors.UnknownResponseWithID(status, resp.Request.Header.Get(httpretry.RequestIDHeader))
	}
	return m, nil
}

// A resize can return the disk ID, its size, or both. An unrelated
// object or an error envelope cannot confirm the write.
func validResizeReply(m map[string]any, diskID string) bool {
	id, hasID := m["id"]
	_, hasSize := m["size"]
	if !hasID && !hasSize || hasID && id != diskID {
		return false
	}
	if s, ok := m["size"].(float64); hasSize && !(ok && s > 0) {
		return false
	}
	switch e := m["error"].(type) {
	case nil:
		return true
	case string:
		return strings.TrimSpace(e) == ""
	case map[string]any:
		return len(e) == 0
	case []any:
		return len(e) == 0
	default:
		return false
	}
}

// DeleteDisk deletes a disk by id.
func (a *CloudRuAdapter) DeleteDisk(ctx context.Context, diskID, projectID string) error {
	path := fmt.Sprintf("/api/v1/disks/%s", seg(diskID))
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
