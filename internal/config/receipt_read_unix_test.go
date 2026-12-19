// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config_test

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestReadRecordsDuringMarkSent(t *testing.T) {
	dir := t.TempDir()
	in, err := intent.Open(dir, intent.Intent{Tool: "vm_reboot", Counts: true, PID: os.Getpid()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { intent.Close(in, history.Outcome{Result: history.Found}) })

	// Let the writer complete its atomic rename after Lstat has seen the
	// old inode, before the reader opens the new one. No timing assumptions.
	renames := 1
	config.AfterFileLstat(t, filepath.Join(dir, in.ID+".json"), func() {
		if renames == 0 {
			return
		}
		renames--
		done := make(chan error, 1)
		go func() { done <- intent.MarkSent(in) }()
		if err := <-done; err != nil {
			t.Error(err)
		}
	})
	rows, err := intent.ReadRecords(dir, nil)
	if err != nil || renames != 0 || len(rows) != 1 || rows[0].ID != in.ID || !rows[0].Sent || !rows[0].InFlight() {
		t.Fatalf("read across MarkSent: records=%+v remaining renames=%d err=%v", rows, renames, err)
	}
	for _, n := range []int{1, 2} {
		renames = n
		if foreign := intent.Foreign(dir); len(foreign) != 0 || renames != 0 {
			t.Fatalf("foreign paths after MarkSent: %v (remaining renames=%d)", foreign, renames)
		}
	}
	renames = 2
	_, err = intent.ReadRecords(dir, nil)
	if _, changed := errors.AsType[*config.FileReplacedError](err); !changed || renames != 0 {
		t.Fatalf("replacements through the retry: remaining renames=%d err=%v", renames, err)
	}
}
