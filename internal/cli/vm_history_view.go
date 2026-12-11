// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"fmt"
	"io"
	"strconv"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

type vmHistoryTask struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	Action       string `json:"action"`
	CreatedTime  string `json:"created_time"`
	ModifiedTime string `json:"modified_time"`
}

type vmHistoryAnswer struct {
	Source  string          `json:"source"`
	Tasks   []vmHistoryTask `json:"tasks"`
	Count   int             `json:"count"`
	Partial bool            `json:"partial"`
}

func isPartialVMHistory(text string) bool {
	var a vmHistoryAnswer
	return json.Unmarshal([]byte(text), &a) == nil && a.Partial && len(a.Tasks) > 0
}

// renderVMHistory prints the human-readable Compute Tasks history for a VM,
// including verified prefix rows and an incomplete-result warning when partial.
func renderVMHistory(p *output.Printer, w io.Writer, text string) error {
	var a vmHistoryAnswer
	if err := json.Unmarshal([]byte(text), &a); err != nil {
		return err
	}
	view := tableView{Headers: treeHeadersRU("vm")}
	summary := [][]string{
		{i18n.T("Count", "Записей"), strconv.Itoa(a.Count)},
		{i18n.T("Partial", "Неполная выборка"), view.cell(a.Partial, 0)},
		{i18n.T("Source", "Источник"), a.Source},
	}
	if len(a.Tasks) == 0 {
		summary = append(summary, []string{i18n.T("Tasks", "Задачи"), i18n.T("none", "нет")})
	}
	p.Table([]string{i18n.T("FIELD", "ПОЛЕ"), i18n.T("VALUE", "ЗНАЧЕНИЕ")}, summary)
	if a.Partial {
		fmt.Fprintln(w)
		fmt.Fprintln(w, i18n.Tf(
			"Warning: partial result — showing verified tasks only (%d); the full history could not be verified.",
			"Предупреждение: неполная выборка — показаны только проверенные записи (%d); полную историю не удалось проверить.",
			len(a.Tasks),
		))
	}
	if len(a.Tasks) == 0 {
		return nil
	}
	hasModified := false
	for _, task := range a.Tasks {
		if task.ModifiedTime != "" {
			hasModified = true
			break
		}
	}
	cols := []string{"id", "state", "action", "created_time"}
	if hasModified {
		cols = append(cols, "modified_time")
	}
	headers := make([]string, len(cols))
	for i, col := range cols {
		headers[i] = view.header(col)
	}
	rows := make([][]string, len(a.Tasks))
	for i, task := range a.Tasks {
		row := []string{
			view.cell(task.ID, 40),
			view.cell(task.State, 40),
			view.cell(task.Action, 40),
			view.cell(task.CreatedTime, 40),
		}
		if hasModified {
			row = append(row, view.cell(task.ModifiedTime, 40))
		}
		rows[i] = row
	}
	fmt.Fprintln(w)
	fmt.Fprintf(w, "%s:\n", i18n.T("TASKS", "ЗАДАЧИ"))
	p.Table(headers, rows)
	return nil
}
