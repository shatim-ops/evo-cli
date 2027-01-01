// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"errors"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/config"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

const (
	secretLimit   = 64 << 10
	manifestLimit = 4 << 20
)

// A literal @- never calls this helper with allowStdin set.
func localSource(path string, stdin io.Reader, allowStdin bool) config.LocalInput {
	if allowStdin && path == "-" {
		return config.LocalInput{Stdin: stdin}
	}
	return config.LocalInput{Path: path}
}

// The cause may carry a file name or input bytes, even on an interrupted
// read. Do not retain it in CLIError.Err (printed by --verbose).
func inputError(label, hint string, err error) error {
	var replaced *config.FileReplacedError
	var reason string
	switch {
	case errors.Is(err, config.ErrFileTooLarge):
		reason = i18n.T("file too large", "файл слишком большой")
	case errors.Is(err, config.ErrUnsafeWrite):
		reason = i18n.T("unsafe write permissions (o+w or broad write ACL)", "небезопасные права записи (o+w или запись для широкой группы)")
	case errors.Is(err, config.ErrNotRegular):
		reason = i18n.T("not a regular file", "не обычный файл")
	case errors.As(err, &replaced):
		reason = i18n.T("file replaced while opening", "файл заменён при открытии")
	case errors.Is(err, os.ErrNotExist):
		reason = i18n.T("file not found", "файл не найден")
	case errors.Is(err, os.ErrPermission):
		reason = i18n.T("permission denied", "нет прав на чтение")
	default:
		reason = i18n.T("cannot read input", "не удалось прочитать данные")
	}
	return clerrors.New(clerrors.CodeUsage, label+": "+reason, hint)
}

func warnSecretAccess(cmd *cobra.Command, label string) {
	cmdPrinter(cmd).Warning(label + ": " + i18n.T("Others can read this secret file. Restrict access to the owner.", "Файл с секретом доступен для чтения другим пользователям. Оставьте доступ только владельцу."))
}

// Count sources across all flags before any read or terminal prompt.
// Include every occurrence of a repeated flag, even before other files.
func checkTreeStdin(cmd *cobra.Command, c treeCmd, params []param) error {
	readers := 0
	for _, p := range params {
		name := c.flagName(p.Name)
		switch {
		case c.Pairs[p.Name]:
			vals, _ := cmd.Flags().GetStringArray(name)
			first := ""
			for _, v := range vals {
				if key, val, ok := strings.Cut(v, "="); ok && val == "-" {
					readers++
					if first != "" {
						return pairStdinConflict(name, first, strings.TrimSpace(key))
					}
					first = strings.TrimSpace(key)
				}
			}
			continue
		case c.SecretFiles[p.Name]:
			name = secretFileFlag(name)
		case !c.Files[p.Name]:
			continue
		}
		if f := cmd.Flags().Lookup(name); f != nil && f.Changed && f.Value.String() == "-" {
			readers++
		}
	}
	if readers > 1 {
		return stdinConflict()
	}
	return nil
}

func stdinConflict() error {
	return clerrors.New(clerrors.CodeUsage, i18n.T("Only one file flag can read from stdin", "Только один файловый флаг может читать из stdin"), "")
}

func pairStdinConflict(flag, fromStdin, k string) error {
	return clerrors.New(clerrors.CodeUsage,
		i18n.Tf("--%s: %s and %s both read stdin", "--%s: %s и %s оба читают stdin", flag, fromStdin, k),
		i18n.Tf("Only one field may read stdin; give the others from files: --%s %s=@<file>.",
			"stdin читает только одно поле; остальные — из файлов: --%s %s=@<файл>.", flag, k))
}
