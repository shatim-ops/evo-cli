// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package docs_test

import (
	"os"
	"strings"
	"testing"
)

// Keep the migration discoverable after the release folds changelog.d.
func TestDocs_LocalInputMigration(t *testing.T) {
	read := func(path string) string {
		t.Helper()
		data, err := os.ReadFile("../../" + path)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	source := "changelog.d/local-file-input.md"
	if _, err := os.Stat("../../" + source); os.IsNotExist(err) {
		source = "CHANGELOG.md"
	}
	var migration strings.Builder
	inMigration := false
	for line := range strings.SplitSeq(read(source), "\n") {
		if strings.HasPrefix(line, "#") {
			inMigration = line == "### Миграция"
		}
		if inMigration {
			migration.WriteString(line + "\n")
		}
	}
	var items []string
	for item := range strings.SplitSeq(migration.String(), "\n- ") {
		if strings.Contains(item, "(D148)") {
			items = append(items, item)
		}
	}
	for path, body := range map[string]string{
		source:          strings.Join(items, "\n"),
		"docs/guide.md": read("docs/guide.md"),
	} {
		for _, term := range []string{"64 КиБ", "4 МиБ", "--args-file", "<(cmd)", "o+w", "Authenticated Users", "USAGE"} {
			if !strings.Contains(body, term) {
				t.Errorf("%s: missing %q in local input guidance", path, term)
			}
		}
	}
}
