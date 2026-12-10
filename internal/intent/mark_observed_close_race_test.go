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
			Close(rec, history.Outcome{Result: history.Found})
		case "close_hold":
			origRemove := removeReceiptFiles
			removeReceiptFiles = func(d, recID string, lockFile *os.File) {
				fmt.Println("LOCKED_FOR_CLOSE")
				_, _ = io.Copy(io.Discard, os.Stdin)
				origRemove(d, recID, lockFile)
			}
			defer func() { removeReceiptFiles = origRemove }()
			Close(rec, history.Outcome{Result: history.Found})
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
	})
}
