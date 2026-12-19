// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
)

func TestPostDestroyDiskEvidence(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("the cleanup step runs on Linux")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required to exercise the cleanup step")
	}
	var step string
	for _, s := range readWorkflows(t)["cloud-e2e.yml"].Jobs["e2e"].Steps {
		if strings.HasPrefix(s.Name, "Дисков evo-e2e-app-") {
			step = s.Run
		}
	}
	if step == "" {
		t.Fatal("no disk check after destroy")
	}
	const empty = `{"disks":[]}`
	const own = `{"disks":[{"id":"d","name":"evo-e2e-app-r7a1-boot","state":"created"}]}`
	const another = `{"disks":[{"id":"d","name":"evo-e2e-app-r7a10-boot","state":"created"}]}`
	fake, err := filepath.Abs(filepath.Join("..", "..", ".github", "scripts", "fake_evo.sh"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, first, second, want string
		code                      int
	}{
		{"empty twice", empty, empty, "clean", 0},
		{"different attempt", another, another, "clean", 0},
		{"read failed", empty, empty, "unknown", 5},
		{"no collection", "{}", empty, "unknown", 0},
		{"partial collection", `{"disks":[],"partial":true}`, empty, "unknown", 0},
		{"missing page", empty, `{"disks":[],"total":1}`, "unknown", 0},
		{"lost reread", empty, "null", "unknown", 0},
		{"disk remains", own, own, "remaining", 0},
		{"appeared on reread", empty, own, "remaining", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			setup := `mkdir -p e2e-app
. "$1"
fake_evo_install "$FAKE_DIR/bin"
fake_evo_answer disk_list 0 "$2" "$3"
fake_evo_answer disk_list 1 0 "$4"
export PATH="$FAKE_DIR/bin:$PATH"
sleep() { :; }
`
			cmd := exec.Command("bash", "-eo", "pipefail", "-c", setup+step, "test", fake, strconv.Itoa(tc.code), tc.first, tc.second)
			cmd.Dir = dir
			cmd.Env = append(os.Environ(), "FAKE_DIR="+dir, "RUN=r7a1")
			out, err := cmd.CombinedOutput()
			if (err == nil) != (tc.want == "clean") || !strings.Contains(string(out), "cleanup="+tc.want) {
				t.Fatalf("want %s, got %v, %s", tc.want, err, out)
			}
			if strings.Contains(string(out), "r7a1-boot") {
				t.Fatal("public output contains the disk name")
			}
		})
	}
}
