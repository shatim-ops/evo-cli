// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestD119_CloseAndMarkObservedCrossProcessLockOrder(t *testing.T) {
	const (
		roleEnv = "EVO_TEST_CLOSE_RACE_ROLE"
		dirEnv  = "EVO_TEST_CLOSE_RACE_DIR"
		idEnv   = "EVO_TEST_CLOSE_RACE_ID"
	)

	if role := os.Getenv(roleEnv); role != "" {
		dir := os.Getenv(dirEnv)
		id := os.Getenv(idEnv)
		rec, err := readReceipt(recordPath(dir, id), id)
		if err != nil {
			fmt.Fprintf(os.Stderr, "readReceipt: %v\n", err)
			os.Exit(2)
		}
		rec.Dir = dir
		obsTime := time.Date(2026, 2, 1, 10, 5, 0, 0, time.UTC)

		switch role {
		case "mark_observed_hold":
			origWrite := markObservedWrite
			markObservedWrite = func(in Intent) error {
				fmt.Println("BEFORE_WRITE")
				_, _ = io.Copy(io.Discard, os.Stdin)
				return origWrite(in)
			}
			defer func() { markObservedWrite = origWrite }()
			if _, err := MarkObserved(rec, obsTime); err != nil {
				fmt.Fprintf(os.Stderr, "MarkObserved: %v\n", err)
				os.Exit(3)
			}
		case "close_foreign":
			if err := Close(rec, history.Outcome{Result: history.Found}); err != nil {
				fmt.Fprintf(os.Stderr, "Close: %v\n", err)
				os.Exit(5)
			}
		case "close_hold":
			origRemove := removeReceiptFiles
			removeReceiptFiles = func(d, recID string, lockFile *os.File) {
				fmt.Println("LOCKED_FOR_CLOSE")
				_, _ = io.Copy(io.Discard, os.Stdin)
				origRemove(d, recID, lockFile)
			}
			defer func() { removeReceiptFiles = origRemove }()
			if err := Close(rec, history.Outcome{Result: history.Found}); err != nil {
				fmt.Fprintf(os.Stderr, "Close: %v\n", err)
				os.Exit(6)
			}
		case "close_before_json_remove":
			origBefore := beforeRemoveReceipt
			beforeRemoveReceipt = func(d, recID, suffix string) {
				if suffix == ".json" {
					fmt.Println("BEFORE_REMOVE_JSON")
					_, _ = io.Copy(io.Discard, os.Stdin)
				}
				origBefore(d, recID, suffix)
			}
			defer func() { beforeRemoveReceipt = origBefore }()
			if err := Close(rec, history.Outcome{Result: history.Found}); err != nil {
				fmt.Fprintf(os.Stderr, "Close: %v\n", err)
				os.Exit(7)
			}
		case "hold_meta_lock":
			lockPath := filepath.Join(dir, id+".meta.lock")
			f, err := config.OpenNoFollow(lockPath, os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				fmt.Fprintf(os.Stderr, "open meta lock: %v\n", err)
				os.Exit(8)
			}
			if err := config.LockFile(f); err != nil {
				_ = f.Close()
				fmt.Fprintf(os.Stderr, "lock meta lock: %v\n", err)
				os.Exit(9)
			}
			fmt.Println("META_LOCKED")
			_, _ = io.Copy(io.Discard, os.Stdin)
			_ = f.Close()
		default:
			os.Exit(4)
		}
		os.Exit(0)
	}

	writeTerminatedReceipt := func(t *testing.T, dir string) Intent {
		t.Helper()
		if err := config.MkdirPrivate(dir); err != nil {
			t.Fatal(err)
		}
		rec := Intent{
			ID:             "0123456789abcdef",
			Tool:           "vpc_route_create",
			Name:           "192.0.2.0/24",
			Target:         "vpc_id=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			ProjectID:      "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			Key:            &state.Maker{ServiceAccountID: "sa-race"},
			KeyFingerprint: "fp-race",
			Surface:        "cli",
			PID:            99999999,
			Counts:         true,
			Sent:           true,
			Ended:          true,
			OwnerLock:      true,
			StartedAt:      time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC),
			Dir:            dir,
		}
		data, err := json.MarshalIndent(rec, "", "  ")
		if err != nil {
			t.Fatal(err)
		}
		if err := config.WriteFileAtomic(recordPath(dir, rec.ID), data, 0o600); err != nil {
			t.Fatal(err)
		}
		return rec
	}

	startChild := func(t *testing.T, role, dir, id string) (*exec.Cmd, io.WriteCloser, *bufio.Reader, *bytes.Buffer) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestD119_CloseAndMarkObservedCrossProcessLockOrder$")
		cmd.Env = append(os.Environ(),
			roleEnv+"="+role,
			dirEnv+"="+dir,
			idEnv+"="+id,
		)
		stdin, err := cmd.StdinPipe()
		if err != nil {
			t.Fatal(err)
		}
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		return cmd, stdin, bufio.NewReader(stdout), &stderr
	}

	t.Run("close_waits_for_mark_observed_and_deletes_without_resurrection", func(t *testing.T) {
		dir := Dir(t.TempDir())
		rec := writeTerminatedReceipt(t, dir)

		// Process 1 starts MarkObserved and pauses right between readReceipt and write while holding <id>.lock.
		markCmd, markIn, markOut, markErr := startChild(t, "mark_observed_hold", dir, rec.ID)
		line, err := markOut.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "BEFORE_WRITE" {
			_ = markIn.Close()
			_ = markCmd.Wait()
			t.Fatalf("mark child failed to reach BEFORE_WRITE: line=%q err=%v stderr=%s", line, err, markErr.String())
		}

		// Process 2 (simulating doctor) starts Close while Process 1 holds <id>.lock.
		closeCmd, closeIn, _, closeErr := startChild(t, "close_foreign", dir, rec.ID)
		_ = closeIn.Close()

		// Release Process 1 so it finishes write(cur) and releases <id>.lock; Process 2 must then delete <id>.json.
		if err := markIn.Close(); err != nil {
			t.Fatal(err)
		}
		if err := markCmd.Wait(); err != nil {
			t.Fatalf("mark child failed: %v (stderr=%s)", err, markErr.String())
		}
		if err := closeCmd.Wait(); err != nil {
			t.Fatalf("close child failed: %v (stderr=%s)", err, closeErr.String())
		}

		if _, err := os.Lstat(recordPath(dir, rec.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("receipt was resurrected on disk after Close/MarkObserved race: stat err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, rec.ID+".lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lock file left behind after Close/MarkObserved race: stat err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, rec.ID+".meta.lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("meta lock file left behind after Close/MarkObserved race: stat err=%v", err)
		}
		if pending := Pending(dir); len(pending) != 0 {
			t.Fatalf("expected 0 pending intents after Close/MarkObserved race, got %+v", pending)
		}
	})

	t.Run("mark_observed_refused_while_close_holds_lock_and_no_resurrection", func(t *testing.T) {
		dir := Dir(t.TempDir())
		rec := writeTerminatedReceipt(t, dir)

		// Process 1 (simulating doctor) acquires <id>.lock in Close and pauses before unlinking <id>.json.
		closeCmd, closeIn, closeOut, closeErr := startChild(t, "close_hold", dir, rec.ID)
		line, err := closeOut.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "LOCKED_FOR_CLOSE" {
			_ = closeIn.Close()
			_ = closeCmd.Wait()
			t.Fatalf("close child failed to reach LOCKED_FOR_CLOSE: line=%q err=%v stderr=%s", line, err, closeErr.String())
		}

		// While Close holds <id>.lock, MarkObserved must fail with ErrLocked and not write.
		obsTime := time.Date(2026, 2, 1, 10, 5, 0, 0, time.UTC)
		if _, err := MarkObserved(rec, obsTime); !errors.Is(err, config.ErrLocked) {
			_ = closeIn.Close()
			_ = closeCmd.Wait()
			t.Fatalf("MarkObserved while Close holds lock = %v, want config.ErrLocked", err)
		}

		// Let Close finish deleting <id>.json and <id>.lock.
		if err := closeIn.Close(); err != nil {
			t.Fatal(err)
		}
		if err := closeCmd.Wait(); err != nil {
			t.Fatalf("close child failed: %v (stderr=%s)", err, closeErr.String())
		}

		// Subsequent MarkObserved with stale snapshot must see os.ErrNotExist and never resurrect.
		if _, err := MarkObserved(rec, obsTime); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("MarkObserved after Close = %v, want os.ErrNotExist", err)
		}
		if _, err := os.Lstat(recordPath(dir, rec.ID)); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("receipt was resurrected after Close: stat err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, rec.ID+".lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lock file left behind after Close: stat err=%v", err)
		}
		if _, err := os.Lstat(filepath.Join(dir, rec.ID+".meta.lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("meta lock file left behind after Close: stat err=%v", err)
		}
	})

	t.Run("close_holds_lock_until_after_json_removed", func(t *testing.T) {
		dir := Dir(t.TempDir())
		rec := writeTerminatedReceipt(t, dir)

		// Child runs Close and pauses immediately before unlinking <id>.json.
		// If Close released its lock before removing <id>.json, MarkObserved from
		// this process would acquire the lock and succeed instead of ErrLocked.
		closeCmd, closeIn, closeOut, closeErr := startChild(t, "close_before_json_remove", dir, rec.ID)
		line, err := closeOut.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "BEFORE_REMOVE_JSON" {
			_ = closeIn.Close()
			_ = closeCmd.Wait()
			t.Fatalf("close child failed to reach BEFORE_REMOVE_JSON: line=%q err=%v stderr=%s", line, err, closeErr.String())
		}

		obsTime := time.Date(2026, 2, 1, 10, 5, 0, 0, time.UTC)
		if _, err := MarkObserved(rec, obsTime); !errors.Is(err, config.ErrLocked) {
			_ = closeIn.Close()
			_ = closeCmd.Wait()
			t.Fatalf("MarkObserved right before JSON unlink = %v, want config.ErrLocked (lock must be held until after JSON removal)", err)
		}

		if err := closeIn.Close(); err != nil {
			t.Fatal(err)
		}
		if err := closeCmd.Wait(); err != nil {
			t.Fatalf("close child failed: %v (stderr=%s)", err, closeErr.String())
		}

		for _, suffix := range []string{".json", ".lock", ".meta.lock"} {
			if _, err := os.Lstat(filepath.Join(dir, rec.ID+suffix)); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("file %s left behind after Close: stat err=%v", suffix, err)
			}
		}
	})

	t.Run("close_timeout_returns_error_and_preserves_receipt_and_journal", func(t *testing.T) {
		dir := Dir(t.TempDir())
		rec := writeTerminatedReceipt(t, dir)
		before, err := os.ReadFile(recordPath(dir, rec.ID))
		if err != nil {
			t.Fatal(err)
		}

		origWait := receiptCloseWait
		receiptCloseWait = 40 * time.Millisecond
		t.Cleanup(func() { receiptCloseWait = origWait })

		holdCmd, holdIn, holdOut, holdErr := startChild(t, "hold_meta_lock", dir, rec.ID)
		line, err := holdOut.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "META_LOCKED" {
			_ = holdIn.Close()
			_ = holdCmd.Wait()
			t.Fatalf("hold child failed to reach META_LOCKED: line=%q err=%v stderr=%s", line, err, holdErr.String())
		}
		t.Cleanup(func() {
			_ = holdIn.Close()
			_ = holdCmd.Wait()
		})

		err = Close(rec, history.Outcome{Result: history.Found})
		if !errors.Is(err, config.ErrLocked) {
			t.Fatalf("Close while meta lock held past timeout = %v, want config.ErrLocked", err)
		}
		after, err := os.ReadFile(recordPath(dir, rec.ID))
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("receipt must remain intact when Close times out: err=%v", err)
		}
		if lines := journalLines(t, dir); len(lines) != 0 {
			t.Fatalf("Close timeout must not write a completion journal line, got %+v", lines)
		}
	})

	t.Run("close_and_mark_observed_identity_failure_preserves_receipt", func(t *testing.T) {
		dir := Dir(t.TempDir())
		rec := writeTerminatedReceipt(t, dir)
		before, err := os.ReadFile(recordPath(dir, rec.ID))
		if err != nil {
			t.Fatal(err)
		}

		origSame := sameLockFile
		sameLockFile = func(os.FileInfo, os.FileInfo) bool { return false }
		t.Cleanup(func() { sameLockFile = origSame })

		err = Close(rec, history.Outcome{Result: history.Found})
		if !errors.Is(err, ErrLockIdentity) || errors.Is(err, os.ErrNotExist) {
			t.Fatalf("Close on unverified lock identity = %v, want ErrLockIdentity (not ErrNotExist)", err)
		}
		after, err := os.ReadFile(recordPath(dir, rec.ID))
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("receipt must remain intact on lock identity failure: err=%v", err)
		}
		if lines := journalLines(t, dir); len(lines) != 0 {
			t.Fatalf("Close identity failure must not write a completion journal line, got %+v", lines)
		}

		obsTime := time.Date(2026, 2, 1, 10, 5, 0, 0, time.UTC)
		if _, err := MarkObserved(rec, obsTime); !errors.Is(err, ErrLockIdentity) {
			t.Fatalf("MarkObserved on unverified lock identity = %v, want ErrLockIdentity", err)
		}
		after, err = os.ReadFile(recordPath(dir, rec.ID))
		if err != nil || !bytes.Equal(before, after) {
			t.Fatalf("receipt must remain intact after MarkObserved identity failure: err=%v", err)
		}
	})
}

func TestOpenIntentsRoot_PropagatesRestrictToOwnerError(t *testing.T) {
	wantErr := errors.New("restrict ACL failed")
	for _, target := range []string{"dataDir", "intents", "visibility"} {
		t.Run(target, func(t *testing.T) {
			root := t.TempDir()
			intentsDir := Dir(root)
			dataDir := filepath.Dir(intentsDir)
			visDir := filepath.Join(intentsDir, "visibility")

			var failPath string
			switch target {
			case "dataDir":
				failPath = filepath.Clean(dataDir)
			case "intents":
				failPath = filepath.Clean(intentsDir)
			case "visibility":
				failPath = filepath.Clean(visDir)
			}

			origRestrict := restrictDirToOwner
			restrictDirToOwner = func(path string, dir bool) error {
				if filepath.Clean(path) == failPath && dir {
					return wantErr
				}
				return origRestrict(path, dir)
			}
			t.Cleanup(func() { restrictDirToOwner = origRestrict })

			if target == "visibility" {
				intentsRoot, err := OpenIntentsRoot(intentsDir)
				if err != nil {
					t.Fatalf("OpenIntentsRoot unexpected error: %v", err)
				}
				defer intentsRoot.Close()
				visRoot, err := OpenPrivateSubdir(intentsRoot, visDir, "visibility")
				if visRoot != nil {
					_ = visRoot.Close()
				}
				if !errors.Is(err, wantErr) {
					t.Fatalf("OpenPrivateSubdir(visibility) = %v, want %v", err, wantErr)
				}
				return
			}

			r, err := OpenIntentsRoot(intentsDir)
			if r != nil {
				_ = r.Close()
			}
			if !errors.Is(err, wantErr) {
				t.Fatalf("OpenIntentsRoot(%s) = %v, want %v", target, err, wantErr)
			}
		})
	}
}
