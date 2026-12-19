// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
)

// FB180-1 (full audit of 1.8; R-67): Pending took the id from the record's
// content, and Close and Settle removed dir/<id>.json — a record that came
// with the project (git clone) made evo doctor, a read without consent,
// remove a file outside the intents, .evo/state.json among them. The id
// is the file's name, of evo's own form; a record of any other form is not
// read, and nothing is removed by it.
func TestPending_ARecordNotOfItsOwnFormIsNotReadAndRemovesNothing(t *testing.T) {
	root := t.TempDir()
	dir := Dir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(filepath.Dir(dir), "state.json")
	if err := os.WriteFile(state, []byte(`{"deployments":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	put := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// An id that climbs out of the directory, in a file of evo's name form.
	put("0123456789abcdef.json", `{"id":"../state","tool":"vm_create","name":"x","started_at":"2026-11-11T00:00:00Z"}`)
	// A name not of evo's form.
	put("notanid.json", `{"id":"notanid","tool":"vm_create","name":"x"}`)
	put("aaaaaaaaaaaaaaaa.json", "{")
	wantForeign := []string{"0123456789abcdef.json", "aaaaaaaaaaaaaaaa.json", "notanid.json"}
	if runtime.GOOS != "windows" {
		target := filepath.Join(root, "outside.json")
		if err := os.WriteFile(target, []byte(`{"id":"fedcba9876543210","tool":"vm_create","name":"x"}`), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, filepath.Join(dir, "fedcba9876543210.json")); err != nil {
			t.Fatal(err)
		}
		wantForeign = append(wantForeign, "fedcba9876543210.json")
		if os.Geteuid() != 0 {
			name := "eeeeeeeeeeeeeeee.json"
			put(name, `{"id":"eeeeeeeeeeeeeeee"}`)
			if err := os.Chmod(filepath.Join(dir, name), 0); err != nil {
				t.Fatal(err)
			}
			wantForeign = append(wantForeign, name)
		}
	}
	slices.Sort(wantForeign)
	for i, name := range wantForeign {
		wantForeign[i] = filepath.Join(dir, name)
	}
	if got := Foreign(dir); !slices.Equal(got, wantForeign) {
		t.Errorf("foreign paths = %v, want %v", got, wantForeign)
	}
	if got := Pending(dir); len(got) != 0 {
		t.Errorf("records not of their own form were read: %+v", got)
	}
	if _, err := ReadRecords(dir, nil); err == nil {
		t.Error("reservation accepted a journal containing an unreadable receipt")
	}
	// Even an intent handed in with such an id removes nothing.
	Close(Intent{ID: "../state", Dir: dir}, history.Outcome{Result: history.Found})
	Settle(dir, Intent{Tool: "vm_create", Name: "x"}, history.Outcome{Result: history.Found}, nil)
	if _, err := os.Stat(state); err != nil {
		t.Fatalf("a record removed a file outside the intents: %v", err)
	}
}

// A record evo wrote is read with its id and closed.
func TestPending_EvosRecordIsReadAndClosed(t *testing.T) {
	dir := Dir(t.TempDir())
	if _, err := Begin(dir, Intent{Tool: "vm_create", Name: "web", StartedAt: time.Now(), PID: os.Getpid()}); err != nil {
		t.Fatal(err)
	}
	got := Pending(dir)
	if len(got) != 1 || !validID(got[0].ID) {
		t.Fatalf("evo's record: %+v", got)
	}
	Close(got[0], history.Outcome{Result: history.Found})
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Errorf("closed record left files: %v, %v", left, err)
	}
	if left := Pending(dir); len(left) != 0 {
		t.Errorf("closed record still there: %+v", left)
	}
}

func TestForeignDuringOpenAndClose(t *testing.T) {
	dir := Dir(t.TempDir())
	start := make(chan struct{})
	stop := make(chan struct{})
	var readers sync.WaitGroup
	for range 4 {
		readers.Go(func() {
			<-start
			for {
				if got := Foreign(dir); len(got) != 0 {
					t.Errorf("closing a valid receipt reported foreign paths: %v", got)
					return
				}
				select {
				case <-stop:
					return
				default:
				}
			}
		})
	}
	close(start)
	defer readers.Wait()
	defer close(stop)
	for range 32 {
		in, err := Open(dir, Intent{Tool: "vm_reboot", PID: os.Getpid(), Counts: true})
		if err != nil {
			t.Fatal(err)
		}
		Close(in, history.Outcome{Result: history.Found})
	}
}

func TestScanSkipsReceiptClosedAfterReadDir(t *testing.T) {
	dir := Dir(t.TempDir())
	var receipts []Intent
	for range 2 {
		in, err := Open(dir, Intent{Tool: "vm_reboot", PID: os.Getpid()})
		if err != nil {
			t.Fatal(err)
		}
		receipts = append(receipts, in)
		t.Cleanup(func() { releaseOwner(in) })
	}
	// ReadDir lists both receipts in name order. Close the second while
	// scan is admitting the first.
	second := receipts[0]
	if receipts[1].ID > second.ID {
		second = receipts[1]
	}
	got, foreign := scan(dir, func(string) bool {
		Close(second, history.Outcome{Result: history.Found})
		return true
	}, nil)
	if len(got) != 1 || got[0].ID == second.ID || len(foreign) != 0 {
		t.Fatalf("scan after Close returned records %v, foreign %v", got, foreign)
	}
}

func TestReadRecords_RejectsReceiptWithoutTool(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{name: "missing tool", body: `{"id":"0123456789abcdef","sent":true,"ended":true}`},
		{name: "whitespace tool", body: `{"id":"0123456789abcdef","tool":"   ","sent":true,"ended":true}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := Dir(t.TempDir())
			valid, err := Open(dir, Intent{Tool: "provision", Name: "keep-me", PID: os.Getpid(), Sent: true, Ended: true})
			if err != nil {
				t.Fatal(err)
			}
			badPath := filepath.Join(dir, "0123456789abcdef.json")
			if err := os.WriteFile(badPath, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}

			got, readErr := ReadRecords(dir, nil)
			if readErr == nil {
				t.Fatalf("expected ReadRecords error for receipt without tool, got records=%+v", got)
			}
			if foreign := Foreign(dir); !slices.Contains(foreign, badPath) {
				t.Errorf("expected malformed receipt %s in Foreign, got %v", badPath, foreign)
			}
			if _, statErr := os.Stat(recordPath(dir, valid.ID)); statErr != nil {
				t.Errorf("valid sibling receipt %s was disturbed: %v", valid.ID, statErr)
			}
		})
	}
}

func TestReadRecords_RejectsDirectoryAtReceiptPath(t *testing.T) {
	dir := Dir(t.TempDir())
	valid, err := Open(dir, Intent{Tool: "provision", Name: "keep-me", PID: os.Getpid(), Sent: true, Ended: true})
	if err != nil {
		t.Fatal(err)
	}
	dirReceipt := filepath.Join(dir, "0123456789abcdef.json")
	if err := os.Mkdir(dirReceipt, 0o700); err != nil {
		t.Fatal(err)
	}
	got, readErr := ReadRecords(dir, nil)
	if readErr == nil {
		t.Fatalf("expected ReadRecords error when a directory occupies a receipt filename, got records=%+v", got)
	}
	if foreign := Foreign(dir); !slices.Contains(foreign, dirReceipt) {
		t.Errorf("expected directory receipt %s in Foreign, got %v", dirReceipt, foreign)
	}
	if _, statErr := os.Stat(recordPath(dir, valid.ID)); statErr != nil {
		t.Errorf("valid sibling receipt %s was disturbed: %v", valid.ID, statErr)
	}
}

func TestCheckWritable_DoesNotCreateDirAndCatchesUnwritable(t *testing.T) {
	root := t.TempDir()
	dir := Dir(root)
	if err := CheckWritable(dir); err != nil {
		t.Fatalf("CheckWritable on clean writable root: %v", err)
	}
	if _, err := os.Stat(filepath.Dir(dir)); !os.IsNotExist(err) {
		t.Errorf("CheckWritable must not create .evo on preview, stat err = %v", err)
	}
	// Regular file blocking .evo/intents must fail.
	if err := os.MkdirAll(filepath.Dir(dir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := CheckWritable(dir); err == nil {
		t.Errorf("CheckWritable accepted regular file at %s", dir)
	}
}

func TestFinishProbe_PreservesRemoveErrorAndRetriesCleanup(t *testing.T) {
	errClose := errors.New("close failed")
	errRemove := errors.New("remove failed")

	t.Run("both close and remove fail", func(t *testing.T) {
		removeCalls := 0
		err := finishProbe(
			func() error { return errClose },
			func() error {
				removeCalls++
				return errRemove
			},
		)
		if removeCalls != 2 {
			t.Fatalf("remove calls = %d, want 2 (initial + retry)", removeCalls)
		}
		if !errors.Is(err, errClose) || !errors.Is(err, errRemove) {
			t.Fatalf("finishProbe error = %v, want both %v and %v", err, errClose, errRemove)
		}
		wrapped := notWritten(Dir(t.TempDir()), err)
		if clierrors.Reason(wrapped) != clierrors.CodeConfigInvalid {
			t.Fatalf("notWritten reason = %q, want %q", clierrors.Reason(wrapped), clierrors.CodeConfigInvalid)
		}
		if !errors.Is(wrapped, errClose) || !errors.Is(wrapped, errRemove) {
			t.Fatalf("notWritten lost joined causes: %v", wrapped)
		}
	})

	t.Run("close fails and remove succeeds on retry", func(t *testing.T) {
		removeCalls := 0
		err := finishProbe(
			func() error { return errClose },
			func() error {
				removeCalls++
				if removeCalls == 1 {
					return errRemove
				}
				return nil
			},
		)
		if removeCalls != 2 {
			t.Fatalf("remove calls = %d, want 2", removeCalls)
		}
		if !errors.Is(err, errClose) {
			t.Fatalf("finishProbe error = %v, want %v", err, errClose)
		}
		if errors.Is(err, errRemove) {
			t.Fatalf("finishProbe error = %v, did not expect cleared %v", err, errRemove)
		}
	})

	t.Run("close succeeds and remove fails persistently", func(t *testing.T) {
		removeCalls := 0
		err := finishProbe(
			func() error { return nil },
			func() error {
				removeCalls++
				return errRemove
			},
		)
		if removeCalls != 2 {
			t.Fatalf("remove calls = %d, want 2", removeCalls)
		}
		if !errors.Is(err, errRemove) {
			t.Fatalf("finishProbe error = %v, want %v", err, errRemove)
		}
	})

	t.Run("close succeeds and remove succeeds on retry", func(t *testing.T) {
		removeCalls := 0
		err := finishProbe(
			func() error { return nil },
			func() error {
				removeCalls++
				if removeCalls == 1 {
					return errRemove
				}
				return nil
			},
		)
		if removeCalls != 2 {
			t.Fatalf("remove calls = %d, want 2", removeCalls)
		}
		if err != nil {
			t.Fatalf("finishProbe error = %v, want nil", err)
		}
	})

	t.Run("remove ErrNotExist does not retry", func(t *testing.T) {
		removeCalls := 0
		err := finishProbe(
			func() error { return nil },
			func() error {
				removeCalls++
				return os.ErrNotExist
			},
		)
		if removeCalls != 1 {
			t.Fatalf("remove calls = %d, want 1", removeCalls)
		}
		if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("finishProbe error = %v, want os.ErrNotExist", err)
		}
	})
}

func TestCloseErr_ReturnsRemoveErrorAndRetries(t *testing.T) {
	dir := Dir(t.TempDir())
	rec, err := Open(dir, Intent{Tool: "dns_record_create", Name: "www\x00a", Target: "zone_id=east", StartedAt: time.Now(), Sent: true, Ended: true})
	if err != nil {
		t.Fatal(err)
	}

	fail := true
	prev := removeHook
	removeHook = func(path string) error {
		if fail && strings.HasSuffix(path, ".json") {
			return os.ErrPermission
		}
		return os.Remove(path)
	}
	t.Cleanup(func() { removeHook = prev })

	if err := CloseErr(rec, history.Outcome{Result: history.Deleted, ResourceID: "rec-1"}); !errors.Is(err, os.ErrPermission) {
		t.Fatalf("CloseErr error = %v, want os.ErrPermission", err)
	}
	if pending := Pending(dir); len(pending) != 1 || pending[0].ID != rec.ID {
		t.Fatalf("intent should remain pending after failed removal, got %+v", pending)
	}

	fail = false
	if err := CloseErr(rec, history.Outcome{Result: history.Deleted, ResourceID: "rec-1"}); err != nil {
		t.Fatalf("retry CloseErr error = %v, want nil", err)
	}
	if pending := Pending(dir); len(pending) != 0 {
		t.Fatalf("expected 0 pending after retry CloseErr, got %+v", pending)
	}
}
