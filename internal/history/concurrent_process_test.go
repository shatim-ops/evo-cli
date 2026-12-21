// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package history

import (
	"bufio"
	"fmt"
	"os"
	"os/exec"
	"sync/atomic"
	"testing"
	"time"
)

// Two-process concurrency test: one process appends settlement receipts
// (Append) for 64 original intent IDs of one project while the other reads the
// journal (ReadAll) during and after the writes. Every snapshot must cover all
// 64 original IDs in the union of lines and live, with each outcome either
// proven (created with expected resource ID) or unknown; initially 64 unknown,
// at the end 64 created.
func TestHistory_ConcurrentAppendReadAllAcrossProcesses(t *testing.T) {
	const (
		childEnv  = "EVO_TEST_HISTORY_CONCURRENT_DIR"
		totalIDs  = 64
		midPoint  = 32
		projectID = "00000000-0000-4000-8000-0000000000aa"
	)
	intentID := func(i int) string { return fmt.Sprintf("a00000000000%04x", i+1) }
	resourceID := func(i int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1) }
	base := time.Date(2026, 11, 17, 10, 0, 0, 0, time.UTC)

	if dir := os.Getenv(childEnv); dir != "" {
		appendSettlement := func(i int) {
			l := Line{
				Time:       base.Add(time.Minute + time.Duration(i)*time.Second).Format(time.RFC3339),
				Tool:       "pg_create",
				ProjectID:  projectID,
				Kind:       "PostgreSQL cluster",
				ResourceID: resourceID(i),
				Outcome:    Created,
				IntentID:   intentID(i),
			}
			if err := Append(dir, l); err != nil {
				t.Fatalf("child append %d: %v", i, err)
			}
		}
		for i := 0; i < midPoint; i++ {
			appendSettlement(i)
		}
		fmt.Fprintln(os.Stdout, "mid")
		in := bufio.NewScanner(os.Stdin)
		if !in.Scan() || in.Text() != "go" {
			t.Fatalf("child did not receive continue signal: %q (%v)", in.Text(), in.Err())
		}
		for i := midPoint; i < totalIDs; i++ {
			appendSettlement(i)
		}
		return
	}

	dir := t.TempDir()
	wantRes := make(map[string]string, totalIDs)
	for i := 0; i < totalIDs; i++ {
		id := intentID(i)
		wantRes[id] = resourceID(i)
		if err := Append(dir, Line{
			Time:      base.Format(time.RFC3339),
			Tool:      "pg_create",
			ProjectID: projectID,
			Kind:      "PostgreSQL cluster",
			Outcome:   Unknown,
			IntentID:  id,
		}); err != nil {
			t.Fatalf("seed unknown %d: %v", i, err)
		}
	}

	verifySnapshot := func() (createdCount, unknownCount, skipped int, err error) {
		j, err := ReadAll(dir, nil)
		if err != nil {
			return 0, 0, 0, fmt.Errorf("ReadAll: %w", err)
		}
		live := Live(j.Lines)
		liveByProj := LiveByProject(j.Lines)
		if len(live) != len(liveByProj) {
			return 0, 0, j.Skipped, fmt.Errorf("Live (%d) and LiveByProject (%d) diverged", len(live), len(liveByProj))
		}
		union := make(map[string]bool, totalIDs)
		for _, l := range j.Lines {
			expected, ok := wantRes[l.IntentID]
			if !ok {
				return 0, 0, j.Skipped, fmt.Errorf("unexpected intent ID %q in lines", l.IntentID)
			}
			if l.ProjectID != projectID {
				return 0, 0, j.Skipped, fmt.Errorf("intent %s has project %q, want %q", l.IntentID, l.ProjectID, projectID)
			}
			switch l.Outcome {
			case Unknown:
			case Created:
				if l.ResourceID != expected {
					return 0, 0, j.Skipped, fmt.Errorf("intent %s created with resource %q, want %q", l.IntentID, l.ResourceID, expected)
				}
			default:
				return 0, 0, j.Skipped, fmt.Errorf("intent %s has unproven outcome %q in lines", l.IntentID, l.Outcome)
			}
			union[l.IntentID] = true
		}
		seenLive := make(map[string]string, totalIDs)
		for _, l := range live {
			expected, ok := wantRes[l.IntentID]
			if !ok {
				return 0, 0, j.Skipped, fmt.Errorf("unexpected intent ID %q in live", l.IntentID)
			}
			if prev, dup := seenLive[l.IntentID]; dup {
				return 0, 0, j.Skipped, fmt.Errorf("duplicate live entry for %s (%s and %s)", l.IntentID, prev, l.Outcome)
			}
			switch l.Outcome {
			case Unknown:
				unknownCount++
			case Created:
				if l.ResourceID != expected {
					return 0, 0, j.Skipped, fmt.Errorf("live intent %s has resource %q, want %q", l.IntentID, l.ResourceID, expected)
				}
				createdCount++
			default:
				return 0, 0, j.Skipped, fmt.Errorf("live intent %s has unproven outcome %q", l.IntentID, l.Outcome)
			}
			seenLive[l.IntentID] = l.Outcome
			union[l.IntentID] = true
		}
		if len(union) != totalIDs || len(seenLive) != totalIDs {
			return createdCount, unknownCount, j.Skipped, fmt.Errorf("covered %d union / %d live IDs, want %d", len(union), len(seenLive), totalIDs)
		}
		return createdCount, unknownCount, j.Skipped, nil
	}

	c0, u0, s0, err := verifySnapshot()
	if err != nil || c0 != 0 || u0 != totalIDs || s0 != 0 {
		t.Fatalf("initial snapshot: created=%d unknown=%d skipped=%d err=%v; want 0/%d/0", c0, u0, s0, err, totalIDs)
	}

	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestHistory_ConcurrentAppendReadAllAcrossProcesses$", "-test.count=1")
	child.Env = append(os.Environ(), childEnv+"="+dir)
	child.Stderr = os.Stderr
	stdin, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		_ = stdin.Close()
		if child.ProcessState == nil {
			_ = child.Wait()
		}
	}()

	var stop atomic.Bool
	var snapshots atomic.Int64
	readerErr := make(chan error, 1)
	go func() {
		for !stop.Load() {
			if _, _, _, err := verifySnapshot(); err != nil {
				readerErr <- err
				return
			}
			snapshots.Add(1)
		}
		readerErr <- nil
	}()

	out := bufio.NewScanner(stdout)
	if !out.Scan() || out.Text() != "mid" {
		stop.Store(true)
		<-readerErr
		t.Fatalf("child did not reach midpoint: %q (%v)", out.Text(), out.Err())
	}
	cm, um, sm, err := verifySnapshot()
	if err != nil || cm != midPoint || um != totalIDs-midPoint || sm != 0 {
		stop.Store(true)
		<-readerErr
		t.Fatalf("midpoint snapshot: created=%d unknown=%d skipped=%d err=%v; want %d/%d/0", cm, um, sm, err, midPoint, totalIDs-midPoint)
	}
	if _, err := fmt.Fprintln(stdin, "go"); err != nil {
		stop.Store(true)
		<-readerErr
		t.Fatal(err)
	}
	_ = stdin.Close()

	waitErr := child.Wait()
	stop.Store(true)
	if rerr := <-readerErr; rerr != nil {
		t.Fatalf("concurrent reader failed: %v", rerr)
	}
	if waitErr != nil {
		t.Fatalf("child writer failed: %v", waitErr)
	}
	if snapshots.Load() == 0 {
		t.Fatal("concurrent reader took zero snapshots during child writes")
	}

	cf, uf, sf, err := verifySnapshot()
	if err != nil || cf != totalIDs || uf != 0 || sf != 0 {
		t.Fatalf("final snapshot: created=%d unknown=%d skipped=%d err=%v; want %d/0/0", cf, uf, sf, err, totalIDs)
	}
}
