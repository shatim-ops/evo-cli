// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestProjectRecords_SelectBeforeSortAndCleanup(t *testing.T) {
	dir := t.TempDir()
	admit := func(p string) bool { return p == "a" }
	protected := map[string][]byte{}
	var allowed Intent
	for _, p := range []string{"foreign", "", "a"} {
		in, err := Open(dir, Intent{Tool: "disk_create", Name: "data", ProjectID: p, Key: &state.Maker{ServiceAccountID: "sa"}, Counts: p != "a", StartedAt: time.Unix(1, 0)})
		if err != nil {
			t.Fatal(err)
		}
		if p == "a" {
			allowed = in
			continue
		}
		file := filepath.Join(dir, in.ID+".json")
		b, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		protected[file] = b
	}
	// Inspect the validated input to the chronological sort independently of
	// Pending's result, which could look identical after a late filter.
	rows, foreign := scan(dir, admit, nil)
	if len(rows) != 1 || rows[0].ID != allowed.ID || len(foreign) != 0 {
		t.Errorf("input to sort includes a disallowed record: %v, foreign %v", rows, foreign)
	}
	for step, apply := range []func(){
		func() { _ = PendingFor(dir, admit) },
		func() {
			Settle(dir, Intent{Tool: "disk_create", Name: "data", ProjectID: "a", Key: allowed.Key, StartedAt: time.Now()}, history.Outcome{Result: history.Found}, admit)
		},
	} {
		apply()
		for path, b := range protected {
			after, err := os.ReadFile(path)
			if err != nil || !bytes.Equal(b, after) {
				t.Fatalf("step %d changed an excluded unsent file %s: %v", step, path, err)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(dir, allowed.ID+".json")); !os.IsNotExist(err) {
		t.Fatalf("matching allowed record was not settled: %v", err)
	}
}

// Publishing the file and returning from the rename are distinct events.
// A second caller can read the file between them.
func TestProjectRecords_InFlightAtPublication(t *testing.T) {
	dir := t.TempDir()
	published := make(chan Intent, 1)
	release := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		_, err := openRecord(dir, Intent{Tool: "disk_create", ProjectID: "a", PID: os.Getpid(), Counts: true}, func(in Intent) error {
			err := write(in)
			published <- in
			<-release
			return err
		})
		done <- err
	}()
	in := <-published
	pending := PendingFor(dir, func(p string) bool { return p == "a" })
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	defer Close(in, history.Outcome{Result: history.Unknown})
	if len(pending) != 1 || !pending[0].OpenedHere() {
		t.Fatalf("newly published unsent file was treated as abandoned: %+v", pending)
	}
	var failed Intent
	if _, err := openRecord(dir, Intent{Tool: "disk_create", PID: os.Getpid()}, func(in Intent) error { failed = in; return os.ErrPermission }); err == nil || failed.OpenedHere() {
		t.Fatal("failed publication left an active record")
	}
}
