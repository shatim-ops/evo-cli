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
	vms, err := cloud.ListVMsInProject(lctx, projectID)
	if err != nil {
		return nil
	}
	return MatchCreatedVM(vms, name, since, description...)
}

// MatchCreatedVM matches a created VM in an already-fetched VM list using the
// same rules as FindCreatedVM (name, creation time since, and optional unique
// creation description).
func MatchCreatedVM(vms []*VM, name string, since time.Time, description ...string) *VM {
	var found *VM
	for _, vm := range vms {
		if vm == nil || vm.ID == "" || vm.Name != name || !MadeSince(vm, since) {
			continue
		}
		if len(description) == 0 || description[0] == "" {
			return vm
		}
		if vm.CreationDescription == description[0] {
			if found != nil && found.ID != vm.ID {
				return nil
			}
			found = vm
		}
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
// with a refusal (HTTP 4xx: 409 vm_with_this_data_already_exists, 422, a
// rate limit, …): then this call made nothing, and a VM FindCreatedVM
// would find by the name is another one — taking it for the new VM left
// the retry's boot FIP billed and overwrote that VM's record (release
// audit, L-01). A lost answer, a cancel or a 5xx is not a refusal.
func CreateRejected(err error) bool {
	if st := HTTPStatus(err); st >= 400 && st < 500 {
		return true
	}
	var ce *clierrors.CLIError
	return errors.As(err, &ce) && (ce.Code == clierrors.CodeAPIRateLimited || ce.Code == clierrors.CodeVMNotFound || ce.Code == clierrors.CodeNotFound)
}

// IsNameTaken reports an HTTP 409 conflict from a create call.
func IsNameTaken(err error) bool { return HTTPStatus(err) == http.StatusConflict }

// IsNameConflictBody reports whether an HTTP 409 error explicitly identifies a
// name collision (as opposed to an unrecognized 409 conflict on another
// property such as duplicate address, quota, port, interface, or resource state).
func IsNameConflictBody(err error) bool {
	if !IsNameTaken(err) {
		return false
	}
	var se *StatusError
	text := ""
	if errors.As(err, &se) {
		text = strings.ToLower(se.Body)
	}
	if text == "" {
		text = strings.ToLower(err.Error())
	}
	for _, nonName := range []string{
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
			return false
		}
	}
	for _, nonNameRU := range []string{
		"порт",
		"интерфейс",
		"квот",
		"подсет",
		"состояни",
	} {
		if strings.Contains(text, nonNameRU) {
			return false
		}
	}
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
