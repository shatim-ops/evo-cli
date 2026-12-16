// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build !windows

package intent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestReadRecords_SymlinkReceiptFailsClosedWithoutReadingTarget(t *testing.T) {
	root := t.TempDir()
	dir := Dir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	outsideDir := t.TempDir()
	target := filepath.Join(outsideDir, "outside.json")
	wantBytes := []byte(`{"id":"fedcba9876543210","tool":"dns_record_create","name":"www\u0000a","sent":true}`)
	if err := os.WriteFile(target, wantBytes, 0o600); err != nil {
		t.Fatal(err)
	}
	linkPath := filepath.Join(dir, "fedcba9876543210.json")
	if err := os.Symlink(target, linkPath); err != nil {
		t.Fatal(err)
	}

	recs, err := ReadRecords(dir, nil)
	if !errors.Is(err, ErrReceiptRead) {
		t.Fatalf("ReadRecords with symlink receipt = (%+v, %v), want ErrReceiptRead", recs, err)
	}
	if len(recs) != 0 {
		t.Fatalf("ReadRecords must not decode symlink target, got %+v", recs)
	}

	roRecs, roErr := PendingForCheckedReadOnly(dir, nil)
	if !errors.Is(roErr, ErrReceiptRead) {
		t.Fatalf("PendingForCheckedReadOnly with symlink receipt = (%+v, %v), want ErrReceiptRead", roRecs, roErr)
	}
	if len(roRecs) != 0 {
		t.Fatalf("PendingForCheckedReadOnly must not decode symlink target, got %+v", roRecs)
	}

	if foreign := Foreign(dir); !slices.Equal(foreign, []string{linkPath}) {
		t.Fatalf("Foreign = %v, want [%s]", foreign, linkPath)
	}

	gotBytes, readErr := os.ReadFile(target)
	if readErr != nil || !bytes.Equal(gotBytes, wantBytes) {
		t.Fatalf("external target file changed: err=%v got=%q", readErr, gotBytes)
	}
}
