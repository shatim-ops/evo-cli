// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"crypto/rand"
	"encoding/hex"
	"strings"

	clierr "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// VMAccessPath returns a path relative to the configuration directory for
// an opaque receipt. Never join a component read from state without validation.
func VMAccessPath(id string) string {
	if len(id) != 32 {
		return ""
	}
	for _, c := range id {
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f') {
			return ""
		}
	}
	return "vm-access/" + id + ".txt"
}

// VMAccessID accepts only the relative path produced by VMAccessPath.
func VMAccessID(path string) string {
	id := strings.TrimSuffix(strings.TrimPrefix(path, "vm-access/"), ".txt")
	if path != "" && VMAccessPath(id) == path {
		return id
	}
	return ""
}

// VMAccess owns the directory handle until the outcome of this create is known.
type VMAccess struct {
	ID     string
	finish func(bool) error
}

func (a *VMAccess) Finish(remove bool) error {
	return a.finish(remove)
}

// CreateVMAccess publishes only a fully written and synced file.
func CreateVMAccess(password string) (*VMAccess, error) {
	var id [16]byte
	rand.Read(id[:])
	a, err := createVMAccess(Dir(), hex.EncodeToString(id[:]), password)
	if err != nil {
		return nil, accessError()
	}
	return a, nil
}

// CheckVMAccess checks existing directories before asking for consent.
// Creation repeats the checks on the directory descriptors used for writing.
func CheckVMAccess() error {
	if err := checkVMAccess(Dir()); err != nil {
		return accessError()
	}
	return nil
}

func accessError() error {
	return clierr.New(clierr.CodeConfigInvalid,
		i18n.T("cannot securely store the VM password in the personal evo configuration directory", "не удаётся безопасно сохранить пароль ВМ в личном каталоге настроек evo"),
		i18n.T("Supply your public SSH key for an image that accepts it, or use a private configuration directory on Unix.", "Передайте свой публичный SSH-ключ для образа, который его поддерживает, или укажите личный каталог настроек на Unix."))
}
