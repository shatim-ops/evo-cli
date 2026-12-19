// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent_test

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
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestD119_MarkObservedCrossProcessRacePreservesOutcomeAndDeletion(t *testing.T) {
	const (
		childModeEnv = "EVO_TEST_MARK_OBSERVED_MODE"
		childDirEnv  = "EVO_TEST_MARK_OBSERVED_DIR"
	)
	if mode := os.Getenv(childModeEnv); mode != "" {
		dir := os.Getenv(childDirEnv)
		rec, err := intent.Open(dir, intent.Intent{
			Tool:           "vpc_route_create",
			Name:           "192.0.2.0/24",
			Target:         "vpc_id=aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaaa",
			ProjectID:      "bbbbbbbb-bbbb-4bbb-8bbb-bbbbbbbbbbbb",
			Key:            &state.Maker{ServiceAccountID: "sa-race"},
			KeyFingerprint: "fp-race",
			Surface:        "cli",
			PID:            os.Getpid(),
			Counts:         true,
			StartedAt:      time.Date(2026, 2, 1, 10, 0, 0, 0, time.UTC),
		})
		if err != nil {
			fmt.Fprintf(os.Stderr, "open: %v\n", err)
			os.Exit(2)
		}
		if err := intent.MarkSent(rec); err != nil {
			fmt.Fprintf(os.Stderr, "mark sent: %v\n", err)
			os.Exit(3)
		}
		rec.Sent = true
		fmt.Printf("READY %s\n", rec.ID)
		// Wait until the parent has read the in-flight snapshot and signals us.
		_, _ = io.Copy(io.Discard, os.Stdin)
		switch mode {
		case "end_with_op":
			rec.AcceptedID = "route-accepted-1"
			rec.AcceptedOperation = "op-accepted-1"
			rec.OperationMAC = []byte("mac-signature-1")
			intent.End(rec, history.Outcome{Result: history.Unknown, ResourceID: rec.AcceptedID, OperationID: rec.AcceptedOperation})
		case "end_without_ended_at":
			// Simulate writing Ended=true + AcceptedOperation + OperationMAC without EndedAt.
			rec.Ended = true
			rec.AcceptedID = "route-accepted-2"
			rec.AcceptedOperation = "op-accepted-2"
			rec.OperationMAC = []byte("mac-signature-2")
			data, err := json.MarshalIndent(rec, "", "  ")
			if err != nil {
				fmt.Fprintf(os.Stderr, "marshal: %v\n", err)
				os.Exit(4)
			}
			if err := config.WriteFileAtomic(filepath.Join(dir, rec.ID+".json"), data, 0o600); err != nil {
				fmt.Fprintf(os.Stderr, "write: %v\n", err)
				os.Exit(5)
			}
		case "close":
			intent.Close(rec, history.Outcome{Result: history.Created})
		case "crash":
			// Exit without End/Close: kernel releases the owner lock while Sent=true, Ended=false remains.
		default:
			os.Exit(6)
		}
		os.Exit(0)
	}

	startOwner := func(t *testing.T, dir, mode string) (*exec.Cmd, io.WriteCloser, string) {
		t.Helper()
		cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestD119_MarkObservedCrossProcessRacePreservesOutcomeAndDeletion$")
		cmd.Env = append(os.Environ(),
			childModeEnv+"="+mode,
			childDirEnv+"="+dir,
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
		line, err := bufio.NewReader(stdout).ReadString('\n')
		if err != nil {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("child %s failed before READY: %v (stderr=%s)", mode, err, stderr.String())
		}
		id, ok := strings.CutPrefix(strings.TrimSpace(line), "READY ")
		if !ok || id == "" {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("unexpected child line %q (stderr=%s)", line, stderr.String())
		}
		return cmd, stdin, id
	}

	obsTime := time.Date(2026, 2, 1, 10, 5, 0, 0, time.UTC)

	t.Run("preserves_end_and_operation_mac", func(t *testing.T) {
		dir := intent.Dir(t.TempDir())
		cmd, stdin, id := startOwner(t, dir, "end_with_op")

		// Process 2 reads the stale snapshot while Process 1 is still in flight.
		records, err := intent.ReadRecords(dir, nil)
		if err != nil || len(records) != 1 || records[0].ID != id {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("ReadRecords: err=%v records=%+v", err, records)
		}
		stale := records[0]
		if !stale.Sent || stale.Ended || stale.AcceptedOperation != "" || !stale.InFlight() {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("expected in-flight sent snapshot, got %+v", stale)
		}
		// While Process 1 still holds the owner lock, MarkObserved must refuse with ErrLocked.
		if _, err := intent.MarkObserved(stale, obsTime); !errors.Is(err, config.ErrLocked) {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("MarkObserved while owner locked = %v, want ErrLocked", err)
		}

		// Process 1 writes End (AcceptedID, AcceptedOperation, OperationMAC, Ended, EndedAt) and exits.
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child wait: %v", err)
		}

		// Process 2 now calls MarkObserved with its stale snapshot.
		got, err := intent.MarkObserved(stale, obsTime)
		if err != nil {
			t.Fatalf("MarkObserved after End: %v", err)
		}
		if !got.Ended || got.EndedAt.IsZero() || got.AcceptedID != "route-accepted-1" || got.AcceptedOperation != "op-accepted-1" || !bytes.Equal(got.OperationMAC, []byte("mac-signature-1")) {
			t.Fatalf("MarkObserved lost Process 1 outcome: %+v", got)
		}

		// Verify the receipt on disk kept Process 1's outcome intact.
		after, err := intent.ReadRecords(dir, nil)
		if err != nil || len(after) != 1 {
			t.Fatalf("ReadRecords after: err=%v records=%+v", err, after)
		}
		if !after[0].Ended || after[0].EndedAt.IsZero() || after[0].AcceptedID != "route-accepted-1" || after[0].AcceptedOperation != "op-accepted-1" || !bytes.Equal(after[0].OperationMAC, []byte("mac-signature-1")) {
			t.Fatalf("disk receipt was overwritten by stale snapshot: %+v", after[0])
		}
	})

	t.Run("preserves_end_without_ended_at_and_records_observed_at", func(t *testing.T) {
		dir := intent.Dir(t.TempDir())
		cmd, stdin, id := startOwner(t, dir, "end_without_ended_at")

		records, err := intent.ReadRecords(dir, nil)
		if err != nil || len(records) != 1 || records[0].ID != id {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("ReadRecords: err=%v records=%+v", err, records)
		}
		stale := records[0]

		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child wait: %v", err)
		}

		got, err := intent.MarkObserved(stale, obsTime)
		if err != nil {
			t.Fatalf("MarkObserved: %v", err)
		}
		if !got.Ended || !got.ObservedAt.Equal(obsTime) || got.AcceptedID != "route-accepted-2" || got.AcceptedOperation != "op-accepted-2" || !bytes.Equal(got.OperationMAC, []byte("mac-signature-2")) {
			t.Fatalf("MarkObserved did not merge ObservedAt onto current disk receipt: %+v", got)
		}

		after, err := intent.ReadRecords(dir, nil)
		if err != nil || len(after) != 1 {
			t.Fatalf("ReadRecords after: err=%v records=%+v", err, after)
		}
		if !after[0].Ended || !after[0].ObservedAt.Equal(obsTime) || after[0].AcceptedOperation != "op-accepted-2" || !bytes.Equal(after[0].OperationMAC, []byte("mac-signature-2")) {
			t.Fatalf("disk receipt missing merged fields: %+v", after[0])
		}
	})

	t.Run("respects_close_and_does_not_resurrect", func(t *testing.T) {
		dir := intent.Dir(t.TempDir())
		cmd, stdin, id := startOwner(t, dir, "close")

		records, err := intent.ReadRecords(dir, nil)
		if err != nil || len(records) != 1 || records[0].ID != id {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("ReadRecords: err=%v records=%+v", err, records)
		}
		stale := records[0]

		// Process 1 closes (deletes) the receipt and exits.
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child wait: %v", err)
		}

		// Process 2 calls MarkObserved with its stale snapshot -> must fail with ErrNotExist and NOT recreate the file.
		if _, err := intent.MarkObserved(stale, obsTime); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("MarkObserved on closed receipt = %v, want os.ErrNotExist", err)
		}
		if _, err := os.Stat(filepath.Join(dir, id+".json")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("closed receipt was resurrected on disk: stat err=%v", err)
		}
		if _, err := os.Stat(filepath.Join(dir, id+".lock")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lock file left behind for closed receipt: stat err=%v", err)
		}
	})

	t.Run("crashed_owner_records_observed_at_once", func(t *testing.T) {
		dir := intent.Dir(t.TempDir())
		cmd, stdin, id := startOwner(t, dir, "crash")

		records, err := intent.ReadRecords(dir, nil)
		if err != nil || len(records) != 1 || records[0].ID != id {
			_ = stdin.Close()
			_ = cmd.Wait()
			t.Fatalf("ReadRecords: err=%v records=%+v", err, records)
		}
		stale := records[0]

		// Process 1 crashes (exits without End/Close).
		_ = stdin.Close()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("child wait: %v", err)
		}

		first, err := intent.MarkObserved(stale, obsTime)
		if err != nil || !first.ObservedAt.Equal(obsTime) {
			t.Fatalf("first MarkObserved: err=%v got=%+v", err, first)
		}
		later := obsTime.Add(30 * time.Second)
		second, err := intent.MarkObserved(stale, later)
		if err != nil || !second.ObservedAt.Equal(obsTime) {
			t.Fatalf("second MarkObserved overwrote first observation: err=%v got=%+v", err, second)
		}
	})
}
