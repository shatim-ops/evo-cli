// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"

	"golang.org/x/crypto/ssh"
)

// provisionAccess contains only the access information this call may publish.
type provisionAccess struct {
	password string
	fileID   string
}

// accessFileError carries the proven relative access_file path on an error
// (such as appliedPlan) so errAnswer emits it without copying arbitrary Details.
type accessFileError struct {
	err  error
	path string
}

func (e *accessFileError) Error() string { return e.err.Error() }
func (e *accessFileError) Unwrap() error { return e.err }

func (a provisionAccess) fields(out map[string]any) map[string]any {
	if a.password != "" {
		out["password"] = a.password
	} else if path := config.VMAccessPath(a.fileID); path != "" {
		out["access_file"] = path
		out["access_file_note"] = accessFileNote()
	}
	return out
}

// fileFields publishes only the relative access_file path (never the raw
// password), for answers such as confirmation_required where raw credentials
// must not appear in preview output.
func (a provisionAccess) fileFields(out map[string]any) map[string]any {
	if path := config.VMAccessPath(a.fileID); path != "" {
		out["access_file"] = path
		out["access_file_note"] = accessFileNote()
	}
	return out
}

func (a provisionAccess) note() string {
	if a.password != "" {
		if path := config.VMAccessPath(a.fileID); path != "" {
			return i18n.Tf(
				" The VM password is in this answer (password) and also backed up locally in %s (relative to the evo configuration directory) until setup completes.",
				" Пароль ВМ есть в этом ответе (password) и временно продублирован в локальном файле %s (относительно каталога настроек evo) до завершения настройки.",
				path,
			)
		}
		return i18n.T(" The VM password is in this answer only (password): give it to the user now, evo keeps it nowhere.",
			" Пароль ВМ есть только в этом ответе (password): сохраните его сейчас — evo нигде его не хранит.")
	}
	return ""
}

// needPersonalAccessFile reports whether a personal CLI call creating a VM with
// a public IP must persist a local 0600 vm-access backup before POST /vms so a
// late floating IP collision reconfirmation never leaves the owner locked out.
// When the VM has no SSH key, password-file protection is mandatory on every
// platform (failing closed before POST /vms on platforms without owner-only
// file permissions). When the VM also receives an SSH key, backup is enabled on
// platforms that support vm-access files.
func needPersonalAccessFile(hasPublicIP, isCLI, hasSSHKey bool) bool {
	if !hasPublicIP || !isCLI {
		return false
	}
	return !hasSSHKey || config.VMAccessSupported()
}

func accessFileNote() string {
	return i18n.T("The VM password is saved in the local file named in access_file (relative to the evo configuration directory): give this path to the person and do not read the file contents.",
		"Пароль ВМ сохранён в локальном файле из поля access_file (относительно каталога настроек evo): передайте этот путь человеку и не читайте содержимое файла.")
}

type passwordDelivery int

const (
	noPassword passwordDelivery = iota
	personalPassword
	passwordFile
)

// deliveryFor decides how the owner can reach a new VM from the image's
// declared access fields. The preview can defer the actual key and password.
func deliveryFor(mode VMAccessMode, filled images.Result, localKey, private bool) (passwordDelivery, error) {
	generated := len(filled.PasswordFields) != 0
	if mode == VMAccessPersonal && generated {
		return personalPassword, nil
	}
	// If another access field received an independent generated password,
	// the explicit value alone cannot prove which one the image uses.
	if filled.CallerKey || (filled.CallerPassword && !generated) {
		return noPassword, nil
	}
	if mode == VMAccessHTTP {
		return noPassword, clierrors.New(clierrors.CodeConfigInvalid,
			i18n.T("the owner needs access to the VM from outside the HTTP server", "владельцу нужен доступ к ВМ за пределами HTTP-сервера"),
			i18n.T("Pass your public SSH key in an image_metadata public-key field, or run provision locally.",
				"Передайте свой публичный SSH-ключ в ключевом поле image_metadata или создайте ВМ локально."))
	}
	if localKey && (!private || mode == VMAccessPersonal) {
		return noPassword, nil
	}
	if generated {
		return passwordFile, nil
	}
	return noPassword, clierrors.New(clierrors.CodeConfigInvalid,
		i18n.T("the image has no usable login method for this VM", "для этой ВМ в образе нет пригодного способа входа"),
		i18n.T("Supply your own SSH key in a public-key field or choose an image with an access password.",
			"Передайте свой SSH-ключ в ключевом поле образа или выберите образ с паролем для входа."))
}

// A cloud status is visible in both progress and the final result. Preserve
// the failure classification even for an unrecognized error state.
func provisionStatus(status string) string {
	return provision.SafeVMStatus(status)
}

func withAccessCleanupWarning(answer string) string {
	var result map[string]any
	if json.Unmarshal([]byte(answer), &result) != nil {
		return answer
	}
	note := i18n.T("Could not finish closing the VM access file or removing its unused receipt.",
		"Не удалось завершить закрытие файла доступа к ВМ или удалить неиспользованную квитанцию.")
	if previous, _ := result["warning"].(string); previous != "" {
		note = previous + " " + note
	}
	result["warning"] = note
	return toJSON(result)
}

func echoesVMPassword(id string, metadata map[string]string, filled images.Result) bool {
	for _, field := range filled.Sensitive {
		if value := metadata[field]; value != "" && strings.Contains(id, value) {
			return true
		}
	}
	return false
}

func provisionCreateRejected(err error) bool {
	if status := provision.HTTPStatus(err); status != 0 {
		return intent.DefiniteRefusal(status)
	}
	return provision.CreateRejected(err)
}

// An unanswered request retains its receipt and intent even when the VM is
// not yet visible. Only the local diagnostic is safe to show alongside it.
func unknownVMCreateError(err error) error {
	reason, _, _ := errReason(err, nil)
	if !intent.OutcomeUnknown(reason, 0) {
		reason = clierrors.CodeAPIError
	}
	status := provision.HTTPStatus(err)
	if status == 0 {
		status = apiStatus(err)
	}
	if status == http.StatusRequestTimeout {
		return clierrors.Wrap(
			reason,
			i18n.T(
				"request timed out (HTTP 408): the VM creation outcome is unknown",
				"истёк таймаут запроса (HTTP 408): результат создания ВМ неизвестен",
			),
			i18n.T(
				"Request timed out (HTTP 408); the outcome is unknown. Check the VM list in Cloud.ru before retrying.",
				"Истёк таймаут запроса (HTTP 408); исход операции неизвестен. Проверьте список ВМ в Cloud.ru перед повторным вызовом.",
			),
			&provision.StatusError{Status: status},
		)
	}
	hint := i18n.T("Check the VM list before retrying.", "Проверьте список ВМ перед повторным вызовом.")
	if status != 0 {
		hint += fmt.Sprintf(" (HTTP %d)", status)
	}
	return clierrors.New(reason, i18n.T("the VM creation outcome is unknown", "результат создания ВМ неизвестен"), hint)
}

// A rejected or malformed create can include the entire request in its
// response. Keep only the class and HTTP status when the metadata is secret.
func vmCreateError(err error, secret bool) error {
	if !secret {
		return fmt.Errorf(i18n.T("create VM: %w", "создание ВМ: %w"), err)
	}
	reason, _, _ := errReason(err, nil)
	st := apiStatus(err)
	if st == http.StatusRequestTimeout {
		status := &provision.StatusError{Status: st}
		return clierrors.Wrap(
			clierrors.CodeAPIError,
			i18n.T(
				"request timed out (HTTP 408): the VM creation outcome is unknown",
				"истёк таймаут запроса (HTTP 408): результат создания ВМ неизвестен",
			),
			i18n.T(
				"Request timed out (HTTP 408); the outcome is unknown. Check the VM list in Cloud.ru before retrying.",
				"Истёк таймаут запроса (HTTP 408); исход операции неизвестен. Проверьте список ВМ в Cloud.ru перед повторным вызовом.",
			),
			status,
		)
	}
	msg := i18n.T("the VM creation request failed", "не удалось выполнить запрос на создание ВМ")
	if st != 0 {
		status := &provision.StatusError{Status: st, Quota: provision.QuotaCategory(err)}
		return clierrors.Wrap(reason, fmt.Sprintf("%s (HTTP %d)", msg, st), uncodedHint(status, clierrors.CodeAPIError), status)
	}
	return clierrors.New(reason, msg, "")
}

func requiredVMMetadata(filled images.Result) error {
	if len(filled.Missing) == 0 {
		return nil
	}
	return images.MissingError(clierrors.CodeUsage, filled.Missing, i18n.T(
		`image_metadata {"%[1]s": "<value>"} (evo vm create: --meta %[1]s=<value>)`,
		`image_metadata {"%[1]s": "<значение>"} (evo vm create: --meta %[1]s=<значение>)`))
}

func provisionKeyFingerprint(publicKey string) string {
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(publicKey))
	if err != nil {
		return ""
	}
	return ssh.FingerprintSHA256(pub)
}
