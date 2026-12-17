// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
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
	ctx, cancel := context.WithTimeout(context.Background(), createdVMLookupTimeout)
	defer cancel()
	vm, _ := findCreatedVM(ctx, cloud, projectID, name, since, description...)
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
	vms, err := cloud.ListVMsInProject(WithCompleteList(ctx), projectID)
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

// IsNameTaken reports the 409 of a create whose name is already used in
// the project (vm_with_this_data_already_exists).
func IsNameTaken(err error) bool { return HTTPStatus(err) == http.StatusConflict }
