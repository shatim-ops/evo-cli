// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestPendingForCheckedReadOnly_PreservesFilesAndErrors(t *testing.T) {
	snapshotTree := func(t *testing.T, root string) map[string][]byte {
		t.Helper()
		out := map[string][]byte{}
		err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if path == root {
				return nil
			}
			rel, err := filepath.Rel(root, path)
			if err != nil {
				return err
			}
			if d.IsDir() {
				out[rel+"/"] = nil
				return nil
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			out[rel] = data
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
		return out
	}

	t.Run("abandoned_unsent_untouched_and_receipt_read_error_preserved", func(t *testing.T) {
		dir := Dir(t.TempDir())
		sent, err := Open(dir, Intent{
			Tool:      "dns_record_create",
			Name:      "www\x00a",
			Target:    "zone_id=00000000-0000-4000-8000-0000000000a1",
			Counts:    true,
			Sent:      true,
			Ended:     true,
			PID:       99999999,
			StartedAt: time.Now().UTC().Add(-2 * time.Minute),
		})
		if err != nil {
			t.Fatalf("open sent: %v", err)
		}
		abandoned, err := Open(dir, Intent{
			Tool:      "dns_record_create",
			Name:      "abandoned\x00a",
			Target:    "zone_id=00000000-0000-4000-8000-0000000000a1",
			Counts:    true,
			Sent:      false,
			Ended:     false,
			Held:      false,
			PID:       99999999,
			StartedAt: time.Now().UTC().Add(-1 * time.Minute),
		})
		if err != nil {
			t.Fatalf("open abandoned: %v", err)
		}
		corruptPath := filepath.Join(dir, "0123456789abcdef.json")
		if err := os.WriteFile(corruptPath, []byte("{corrupt"), 0o600); err != nil {
			t.Fatalf("write corrupt: %v", err)
		}
		before := snapshotTree(t, dir)

		recs, err := PendingForCheckedReadOnly(dir, nil)
		if !errors.Is(err, ErrReceiptRead) {
			t.Fatalf("PendingForCheckedReadOnly err = %v, want ErrReceiptRead", err)
		}
		if len(recs) != 1 || recs[0].ID != sent.ID {
			t.Fatalf("PendingForCheckedReadOnly recs = %+v, want only %s (filtered %s)", recs, sent.ID, abandoned.ID)
		}

		after := snapshotTree(t, dir)
		var beforeKeys, afterKeys []string
		for k := range before {
			beforeKeys = append(beforeKeys, k)
		}
		for k := range after {
			afterKeys = append(afterKeys, k)
		}
		slices.Sort(beforeKeys)
		slices.Sort(afterKeys)
		if !slices.Equal(beforeKeys, afterKeys) {
			t.Fatalf("PendingForCheckedReadOnly changed dir entries: before=%v after=%v", beforeKeys, afterKeys)
		}
		for _, k := range afterKeys {
			if strings.HasSuffix(k, ".meta.lock") || strings.HasPrefix(k, "create-") {
				t.Errorf("PendingForCheckedReadOnly created unexpected lock %q", k)
			}
			if !bytes.Equal(before[k], after[k]) {
				t.Errorf("PendingForCheckedReadOnly modified %q", k)
			}
		}
	})

	t.Run("symlink_boundary_error_preserved", func(t *testing.T) {
		root := t.TempDir()
		target := t.TempDir()
		dir := Dir(root)
		if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, dir); err != nil {
			t.Fatalf("os.Symlink: %v", err)
		}

		recs, err := PendingForCheckedReadOnly(dir, nil)
		if err == nil || errors.Is(err, ErrReceiptRead) {
			t.Fatalf("PendingForCheckedReadOnly on symlink = (%+v, %v), want boundary error (not nil, not ErrReceiptRead)", recs, err)
		}
	})
}
