// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"path/filepath"
	"sort"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

// renderVMCreated shows the answer of evo vm create: the answer's table,
// then, each on a line of its own, how to log in and where the VM is
// recorded — the ssh command, the password evo generated (this is its only
// copy) and the directory to run evo status and evo vm delete from.
// Dogfood 1.2.1: "ssh user1@IP" was refused, the password was lost, and
// nothing said that the key and the state are in the directory evo ran in.
// --json prints the answer as it is.
func renderVMCreated(p *output.Printer, w io.Writer, text string) error {
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil {
		return renderAnswer(p, w, text, tableView{})
	}
	ssh, _ := m["ssh"].(string)
	password, _ := m["password"].(string)
	accessFile, _ := m["access_file"].(string)
	stateDir, _ := m["state_dir"].(string)
	for k, v := range map[string]string{"ssh": ssh, "password": password, "access_file": accessFile, "state_dir": stateDir} {
		if v != "" {
			delete(m, k) // shown below the table
		}
	}
	if accessFile != "" {
		delete(m, "access_file_note") // included in vmAccessFileLine below the table
	}
	rest, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := renderAnswer(p, w, string(rest), tableView{}); err != nil {
		return err
	}
	if ssh != "" {
		fmt.Fprintln(w, "SSH: "+ssh)
	}
	if password != "" {
		fmt.Fprintln(w, vmPasswordLine(password))
	}
	if accessFile != "" {
		fmt.Fprintln(w, vmAccessFileLine(accessFile))
	}
	if stateDir != "" {
		fmt.Fprintln(w, i18n.Tf("The SSH key and the state are in %s: run evo status and evo vm delete from %s.",
			"Ключ SSH и state — в %s: evo status и evo vm delete запускайте из %s.", stateDir, filepath.Dir(stateDir)))
	}
	return nil
}

// vmPasswordLine shows the password evo generated for a VM: in the answer
// of evo vm create, and in its error when the call left the VM coming up
// (Ctrl-C, the timeout).
func vmPasswordLine(password string) string {
	return i18n.Tf("VM password: %s (shown only here — save it: evo keeps no copy)",
		"Пароль ВМ: %s (записан только здесь — сохраните: evo его не хранит)", password)
}

func vmAccessFileLine(path string) string {
	return i18n.Tf("VM owner's password file: %s (relative to the evo configuration directory %s; give this path to the person and do not read the file)",
		"Файл с паролем для владельца ВМ: %s (относительно каталога настроек evo %s; передайте этот путь человеку и не читайте файл)", path, config.Dir())
}

func validVMAccessPath(path string) bool {
	if !strings.HasPrefix(path, "vm-access/") || !strings.HasSuffix(path, ".txt") {
		return false
	}
	id := strings.TrimSuffix(strings.TrimPrefix(path, "vm-access/"), ".txt")
	return config.VMAccessPath(id) == path
}

func vmAccessFilesLines(v any) []string {
	files := map[string]string{}
	switch m := v.(type) {
	case map[string]string:
		for step, path := range m {
			if validVMAccessPath(path) {
				files[step] = path
			}
		}
	case map[string]any:
		for step, raw := range m {
			if path, ok := raw.(string); ok && validVMAccessPath(path) {
				files[step] = path
			}
		}
	default:
		return nil
	}
	if len(files) == 0 {
		return nil
	}
	steps := make([]string, 0, len(files))
	for step := range files {
		steps = append(steps, step)
	}
	sort.Strings(steps)
	lines := make([]string, 0, len(steps)+1)
	for _, step := range steps {
		lines = append(lines, i18n.Tf("VM owner's password file (%s): %s",
			"Файл с паролем для владельца ВМ (%s): %s", step, files[step]))
	}
	lines = append(lines, i18n.Tf("Paths are relative to the evo configuration directory %s; give them to the person and do not read the password files.",
		"Пути указаны относительно каталога настроек evo %s; передайте их человеку и не читайте файлы с паролями.", config.Dir()))
	return lines
}
