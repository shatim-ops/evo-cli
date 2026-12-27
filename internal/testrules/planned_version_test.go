// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"fmt"
	"go/version"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

var plannedVersion = regexp.MustCompile(`(?i)(?:planned for|запланирован[оаы]? на)\s+(\d+\.\d+)\b`)

// With an empty Unreleased section and no numbered candidate, the next
// minor is in preparation. A numbered prerelease already names that minor.
func preparingMinor(changelog string) string {
	m := regexp.MustCompile(`(?m)^## \[(\d+)\.(\d+)\.\d+(-[^\]]+)?\]`).FindStringSubmatch(changelog)
	if m == nil {
		return ""
	}
	minor, _ := strconv.Atoi(m[2])
	if m[3] == "" {
		minor++
	}
	return fmt.Sprintf("go%s.%d", m[1], minor)
}

func stalePlan(text, current string) string {
	for _, m := range plannedVersion.FindAllStringSubmatch(text, -1) {
		if version.Compare("go"+m[1], current) <= 0 {
			return m[0]
		}
	}
	return ""
}

func TestProductMessages_NoStalePlannedVersion(t *testing.T) {
	root := filepath.Join("..", "..")
	data, err := os.ReadFile(filepath.Join(root, "CHANGELOG.md"))
	if err != nil {
		t.Fatal(err)
	}
	current := preparingMinor(string(data))
	if current == "" {
		t.Fatal("no numbered release in CHANGELOG.md")
	}
	for _, dir := range []string{"internal", "cmd"} {
		err := filepath.WalkDir(filepath.Join(root, dir), func(path string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			if stale := stalePlan(string(data), current); stale != "" {
				t.Errorf("%s: stale promise %q for %s", path, stale, current)
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestProductMessages_StalePlanExamples(t *testing.T) {
	for _, heading := range []string{"## [1.10.0]", "## [1.11.0-rc.1]"} {
		current := preparingMinor(heading)
		if current != "go1.11" {
			t.Fatal(current)
		}
		for _, msg := range []string{"planned for 1.11", "запланировано на 1.9", "запланирована на 1.11"} {
			if stalePlan(msg, current) == "" {
				t.Error(msg)
			}
		}
		if stalePlan("planned for 1.12", current) != "" {
			t.Fatal("future version")
		}
	}
}
