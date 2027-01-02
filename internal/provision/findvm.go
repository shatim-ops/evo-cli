// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pager"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// createdVMLookupTimeout bounds FindCreatedVM: it runs after a failed or
// cancelled create, often with the caller's context already done.
const createdVMLookupTimeout = 30 * time.Second

// createdVMClockSkew is how much earlier than the create call a VM's
// created_time may read and still count as made by that call.
const createdVMClockSkew = 5 * time.Minute

// FindCreatedVM looks for the VM a CreateVM call may have made although it
// returned an error: the platform can create the VM and the answer be lost
// (timeout, Ctrl-C, a dropped connection). The VM is matched by name and by
// a creation time no earlier than since (less clock skew), so an older VM
// that happens to share the name is not taken for it. It uses its own
// context and returns nil when nothing matches or the lookup fails.
// A nonempty description additionally requires the marker of this request.
func FindCreatedVM(cloud CloudAPI, projectID, name string, since time.Time, description ...string) *VM {
	return FindCreatedVMContext(context.Background(), cloud, projectID, name, since, description...)
}

// FindCreatedVMContext is FindCreatedVM bounded by ctx (and at most
// createdVMLookupTimeout): it respects caller cancellation and shorter
// deadlines.
func FindCreatedVMContext(ctx context.Context, cloud CloudAPI, projectID, name string, since time.Time, description ...string) *VM {
	lctx, cancel := context.WithTimeout(ctx, createdVMLookupTimeout)
	defer cancel()
	vm, _ := findCreatedVM(lctx, cloud, projectID, name, since, description...)
	return vm
}

// FindCreatedVMChecked looks for the VM a CreateVM call may have made and
// reports any list lookup error so callers can distinguish a confirmed
// absence from an inconclusive read.
func FindCreatedVMChecked(ctx context.Context, cloud CloudAPI, projectID, name string, since time.Time, description ...string) (*VM, error) {
	lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), createdVMLookupTimeout)
	defer cancel()
	return findCreatedVM(lookupCtx, cloud, projectID, name, since, description...)
}

func findCreatedVM(ctx context.Context, cloud CloudAPI, projectID, name string, since time.Time, description ...string) (*VM, error) {
	vms, err := cloud.ListVMsInProject(pager.InventoryRead(ctx), projectID)
	if err != nil {
		return nil, err
	}
	return MatchCreatedVM(vms, projectID, name, since, description...), nil
}

func vmRowStatusGone(status string) bool {
	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "DELETED", "ERASED":
		return true
	}
	return false
}

// MatchCreatedVM finds the unique VM in vms matching projectID (when populated
// on the VM row), name, creation time (>= since minus clock skew), and optional
// exact creation description marker. Any malformed live row (nil, missing ID,
// or missing name) or duplicate candidate fails closed by returning nil.
func MatchCreatedVM(vms []*VM, projectID, name string, since time.Time, description ...string) *VM {
	var found *VM
	wantDesc := ""
	if len(description) > 0 {
		wantDesc = description[0]
	}
	seenIDs := make(map[string]bool, len(vms))
	for _, vm := range vms {
		if vm == nil {
			return nil
		}
		if !vm.MatchesProject(projectID) {
			continue
		}
		if vm.Status != "" {
			if _, ok := projectscope.ValidResourceID(vm.Status); !ok {
				return nil
			}
		}
		if vmRowStatusGone(vm.Status) {
			continue
		}
		cleanID, idOK := projectscope.ValidResourceID(vm.ID)
		if !idOK {
			return nil
		}
		if _, nameOK := projectscope.ValidResourceID(vm.Name); !nameOK {
			return nil
		}
		idKey := projectscope.CanonicalResourceIDKey(cleanID)
		if seenIDs[idKey] {
			return nil
		}
		seenIDs[idKey] = true
		if vm.Name != name || !MadeSince(vm, since) {
			continue
		}
		if wantDesc != "" && vm.CreationDescription != wantDesc {
			continue
		}
		if found != nil {
			return nil
		}
		found = vm
	}
	return found
}

// MadeSince reports whether vm was made after since, by its created_time,
// with createdVMClockSkew for the clocks of evo and the cloud: the one rule
// of «this call (or plan) made it» (FindCreatedVM; deploy_apply, D73). A VM
// without a created_time is not taken for one.
func MadeSince(vm *VM, since time.Time) bool {
	return vm != nil && !vm.CreatedAt.IsZero() && !since.IsZero() && vm.CreatedAt.After(since.Add(-createdVMClockSkew))
}

// CreateVMChecked is cloud.CreateVM whose success must name the VM. An
// answer without an id (POST /vms answered [{}], break r3a R3A-1) is taken
// as a lost answer, not a VM: the VM may exist, so the caller looks it up
// by name (FindCreatedVM) instead of recording an empty id that neither
// status nor destroy can follow.
func CreateVMChecked(ctx context.Context, cloud CloudAPI, req CreateVMRequest) (*VM, error) {
	vm, err := cloud.CreateVM(ctx, req)
	if err == nil && (vm == nil || vm.ID == "") {
		return nil, clierrors.New(clierrors.CodeAPIError,
			i18n.T("Cloud.ru accepted the VM create, but the answer has no VM id",
				"Cloud.ru принял создание ВМ, но в ответе нет её id"),
			i18n.T("Check the VM list ('evo vm list'): the VM may have been created.",
				"Проверьте список ВМ ('evo vm list'): ВМ могла быть создана."))
	}
	return vm, err
}

// CreateRejected reports whether a failed create was answered by the API
// with a definite refusal (HTTP 4xx other than 408 Request Timeout: 409
// vm_with_this_data_already_exists, 422, a rate limit, …): then this call
// made nothing, and a VM FindCreatedVM would find by the name is another one.
// HTTP 408, a lost answer, a cancel or a 5xx is not a definite refusal.
func CreateRejected(err error) bool {
	if st := HTTPStatus(err); st != 0 {
		// Same rule as intent.DefiniteRefusal: HTTP 4xx except 408 Request Timeout.
		return st >= 400 && st < 500 && st != http.StatusRequestTimeout
	}
	var ce *clierrors.CLIError
	if errors.As(err, &ce) {
		return ce.Code == clierrors.CodeAPIRateLimited || ce.Code == clierrors.CodeVMNotFound || ce.Code == clierrors.CodeNotFound ||
			ce.Code == clierrors.CodeAuthFailed || ce.Code == clierrors.CodeAuthExpired || ce.Code == clierrors.CodeAuthRequired
	}
	// Only proven HTTP 4xx (except 408) or structured rejection codes prove
	// no VM was created. Arbitrary untyped errors (even if their message
	// contains "quota") are unknown outcomes so boot FIPs stay retained.
	return false
}

// IsNameTaken reports an HTTP 409 conflict from a create call.
func IsNameTaken(err error) bool { return HTTPStatus(err) == http.StatusConflict }

// IsNameConflictBody reports whether an HTTP 409 error explicitly and
// unambiguously identifies a name collision (as opposed to a 409 conflict on
// another property such as duplicate address, quota, port, interface, or
// resource state). When the body is structured JSON, code/reason fields take
// precedence over free-form context or detail text; ambiguous bodies return
// false so callers emit a neutral 409 diagnostic.
func IsNameConflictBody(err error) bool {
	if !IsNameTaken(err) {
		return false
	}
	var se *StatusError
	raw := ""
	if errors.As(err, &se) {
		raw = strings.TrimSpace(se.Body)
	}
	if raw != "" {
		if structured, ok := parseStructured409(raw); ok {
			return structured
		}
	}
	text := strings.ToLower(raw)
	if text == "" {
		text = strings.ToLower(err.Error())
	}
	return textIsUnambiguousNameConflict(text)
}

func parseStructured409(raw string) (isNameConflict bool, structured bool) {
	trimmed := bytes.TrimSpace([]byte(raw))
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return false, false
	}
	var items []map[string]json.RawMessage
	switch trimmed[0] {
	case '{':
		var obj map[string]json.RawMessage
		if json.Unmarshal(trimmed, &obj) != nil {
			return false, false
		}
		items = []map[string]json.RawMessage{obj}
	case '[':
		if json.Unmarshal(trimmed, &items) != nil || len(items) == 0 {
			return false, false
		}
	}
	var codes []string
	var messages []string
	for _, obj := range items {
		collect409Fields(obj, &codes, &messages)
	}
	if len(codes) == 0 && len(messages) == 0 {
		return false, true
	}
	sawNameCode := false
	for _, code := range codes {
		c := strings.ToLower(strings.TrimSpace(code))
		if c == "" {
			continue
		}
		if hasNonNameConflictToken(c) {
			return false, true
		}
		if hasNameConflictNeedle(c) {
			sawNameCode = true
			continue
		}
		if isGenericConflictCode(c) {
			continue
		}
		// Any other specific structured error code (e.g. duplicate_address,
		// resource_busy, invalid_operation) rules out a name conflict.
		return false, true
	}
	for _, msg := range messages {
		if hasNonNameConflictToken(strings.ToLower(msg)) {
			return false, true
		}
	}
	if sawNameCode {
		return true, true
	}
	sawNameMsg := false
	for _, msg := range messages {
		if hasNameConflictNeedle(strings.ToLower(msg)) {
			sawNameMsg = true
		}
	}
	return sawNameMsg, true
}

func collect409Fields(obj map[string]json.RawMessage, codes, messages *[]string) {
	extractString := func(raw json.RawMessage) (string, bool) {
		var s string
		if json.Unmarshal(raw, &s) == nil {
			return strings.TrimSpace(s), true
		}
		return "", false
	}
	for _, key := range []string{"code", "error_code", "reason", "type"} {
		if raw, ok := obj[key]; ok {
			if s, ok := extractString(raw); ok && s != "" {
				*codes = append(*codes, s)
			}
		}
	}
	if raw, ok := obj["error"]; ok {
		if s, ok := extractString(raw); ok && s != "" {
			*codes = append(*codes, s)
		} else {
			var nested map[string]json.RawMessage
			if json.Unmarshal(raw, &nested) == nil {
				collect409Fields(nested, codes, messages)
			}
		}
	}
	for _, key := range []string{"message", "detail", "error_description"} {
		if raw, ok := obj[key]; ok {
			if s, ok := extractString(raw); ok && s != "" {
				*messages = append(*messages, s)
			}
		}
	}
}

func isGenericConflictCode(code string) bool {
	switch code {
	case "conflict", "409", "http_409", "already_exists", "already exists", "resource_already_exists", "duplicate":
		return true
	}
	return false
}

func textIsUnambiguousNameConflict(text string) bool {
	if hasNonNameConflictToken(text) {
		return false
	}
	return hasNameConflictNeedle(text)
}

func hasNonNameConflictToken(text string) bool {
	for _, nonName := range []string{
		"address",
		"duplicate_address",
		"duplicate address",
		"ip_address",
		"ip address",
		"port",
		"ports",
		"interface",
		"quota",
		"subnet",
		"state",
		"deleting",
		"attaching",
		"detaching",
		"nat_gateway",
		"nat gateway",
	} {
		if containsToken(text, nonName) {
			return true
		}
	}
	for _, nonNameRU := range []string{
		"адрес",
		"порт",
		"интерфейс",
		"квот",
		"подсет",
		"состояни",
	} {
		if strings.Contains(text, nonNameRU) {
			return true
		}
	}
	return false
}

func hasNameConflictNeedle(text string) bool {
	for _, needle := range []string{
		"name_taken",
		"name taken",
		"name_already",
		"name already",
		"name_exists",
		"name exists",
		"name_conflict",
		"name conflict",
		"duplicate_name",
		"duplicate name",
		"with this name already exists",
		"with_this_name_already_exists",
		"with the same name already exists",
		"with_the_same_name_already_exists",
		"имя уже занято",
		"имя занято",
		"с таким именем уже существует",
	} {
		if strings.Contains(text, needle) {
			return true
		}
	}
	return false
}

func containsToken(text, token string) bool {
	isWordByte := func(b byte) bool {
		return (b >= 'a' && b <= 'z') || (b >= '0' && b <= '9')
	}
	start := 0
	for {
		idx := strings.Index(text[start:], token)
		if idx < 0 {
			return false
		}
		abs := start + idx
		leftOK := abs == 0 || !isWordByte(text[abs-1])
		right := abs + len(token)
		rightOK := right == len(text) || !isWordByte(text[right])
		if leftOK && rightOK {
			return true
		}
		start = abs + 1
	}
}
