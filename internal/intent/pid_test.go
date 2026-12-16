// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func TestReceiptOwner(t *testing.T) {
	const childDir = "EVO_TEST_RECEIPT_OWNER_DIR"
	const tool, name = "disk_create", "data"
	key := &state.Maker{ServiceAccountID: "test-account"}
	if dir := os.Getenv(childDir); dir != "" {
		in, err := Open(dir, Intent{Tool: tool, Name: name, Key: key, Counts: true, PID: os.Getpid(), StartedAt: time.Unix(1, 0)})
		if err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, in.ID)
		input := bufio.NewReader(os.Stdin)
		if _, err := input.ReadByte(); err != nil {
			t.Fatal(err)
		}
		if err := MarkSent(in); err != nil {
			t.Fatal(err)
		}
		fmt.Fprintln(os.Stdout, "sent")
		_, _ = io.Copy(io.Discard, input)
		return // leave the receipt, as after a process exit without Close
	}

	dir := t.TempDir()
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestReceiptOwner$")
	child.Env = append(os.Environ(), childDir+"="+dir)
	child.Stderr = os.Stderr
	input, err := child.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	output, err := child.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := child.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		input.Close()
		if child.ProcessState == nil {
			_ = child.Wait()
		}
	}()
	lines := bufio.NewScanner(output)
	if !lines.Scan() || !validID(lines.Text()) {
		t.Fatalf("child did not publish its receipt: %q, %v", lines.Text(), lines.Err())
	}
	id := lines.Text()
	switch runtime.GOOS {
	case "linux", "darwin", "windows":
		t.Run("legacy receipt predates the live process", func(t *testing.T) {
			legacyDir := t.TempDir()
			in := Intent{Dir: legacyDir, ID: id, Tool: "vm_reboot", Machine: thisMachine(), PID: child.Process.Pid,
				Counts: true, StartedAt: time.Now().Add(-time.Hour)}
			for _, sent := range []bool{false, true} {
				in.Sent = sent
				if err := write(in); err != nil {
					t.Fatal(err)
				}
				rows := Pending(legacyDir)
				if len(rows) != 1 || rows[0].InFlight() || rows[0].Sent != sent || (!sent && rows[0].Counts) {
					t.Fatalf("want an interrupted receipt with sent=%t: %+v", sent, rows)
				}
			}
			in.StartedAt = time.Now()
			if !in.InFlight() {
				t.Fatal("a recent legacy call of a process already running was interrupted")
			}
			in.StartedAt = in.StartedAt.Add(-time.Hour)
			for _, machine := range []string{"", "another-machine"} {
				in.Machine = machine
				if !in.InFlight() {
					t.Fatalf("local process times changed a legacy receipt for machine %q", machine)
				}
			}
		})
	}
	check := func(dir string, active, sent bool) {
		t.Helper()
		rows := Pending(dir)
		if len(rows) != 1 || rows[0].ID != id || rows[0].PID != child.Process.Pid || rows[0].OpenedHere() ||
			rows[0].InFlight() != active || rows[0].Sent != sent {
			t.Fatalf("want receipt %s active=%t sent=%t: %+v", id, active, sent, rows)
		}
	}
	check(dir, true, false)
	beforeSend, err := readReceiptForTest(dir, id)
	if err != nil || beforeSend.Sent {
		t.Fatalf("expected the original unsent receipt: %v", err)
	}
	beforeSend.Dir = dir
	done := Intent{Tool: tool, Name: name, Key: key, StartedAt: time.Now()}
	Settle(dir, done, history.Outcome{Result: history.Found}, nil)
	check(dir, true, false)
	if _, err := input.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if !lines.Scan() || lines.Text() != "sent" {
		t.Fatal("child did not mark its send")
	}
	check(dir, true, true)

	// A restored receipt can name the very same live PID and executable.
	restored := t.TempDir()
	data, err := os.ReadFile(recordPath(dir, id))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(recordPath(restored, id), data, 0o600); err != nil {
		t.Fatal(err)
	}
	check(restored, false, true)
	input.Close()
	if err := child.Wait(); err != nil {
		t.Fatal(err)
	}
	check(dir, false, true)
	final, err := beforeSend.snapshotOwnerForTest()
	if err != nil || !final.Sent {
		t.Fatalf("a reader that observed the owner's exit missed its last send: %v", err)
	}
	Settle(dir, done, history.Outcome{Result: history.Found}, nil)
	if _, err := beforeSend.snapshotOwnerForTest(); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("re-reading a settled receipt returned %v, want os.ErrNotExist", err)
	}
	if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
		t.Fatalf("settled receipt left files: %v, %v", left, err)
	}
}

func TestProcessLookupError(t *testing.T) {
	if !foundProcessAlive(nil, os.NewSyscallError("OpenProcess", os.ErrPermission)) {
		t.Fatal("a process with restricted access was reported as dead")
	}
	if foundProcessAlive(nil, os.NewSyscallError("OpenProcess", os.ErrNotExist)) {
		t.Fatal("a missing process was reported as live")
	}
}

func TestLegacyReceiptWithLivePID(t *testing.T) {
	dir := t.TempDir()
	in := Intent{Dir: dir, ID: "0123456789abcdef", Tool: "vm_reboot", PID: os.Getppid(), Machine: thisMachine(), Counts: true}
	for _, tt := range []struct {
		name   string
		start  time.Time
		active bool
	}{
		{"recent", time.Now(), true},
		{"future", time.Now().Add(time.Hour), false},
		{"expired", time.Now().Add(-25 * time.Hour), false},
		{"missing time", time.Time{}, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			in.StartedAt = tt.start
			if err := write(in); err != nil {
				t.Fatal(err)
			}
			rows := Pending(dir)
			if len(rows) != 1 || rows[0].InFlight() != tt.active || (!tt.active && rows[0].Counts) {
				t.Fatalf("want legacy receipt kept, active=%t: %+v", tt.active, rows)
			}
		})
	}
}

func TestPendingWithConcurrentReadersOfAbandonedLock(t *testing.T) {
	pid := deadPID(t)
	for _, tc := range []struct {
		name, machine string
		sent, removed bool
	}{
		{name: "sent", sent: true},
		{name: "unsent on another machine", machine: "another-machine"},
		{name: "unsent on this machine", removed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := Dir(t.TempDir())
			in, err := Open(dir, Intent{Tool: "vm_reboot", PID: pid, Machine: tc.machine, Counts: true, Sent: tc.sent})
			if err != nil {
				t.Fatal(err)
			}
			reader, err := os.Create(filepath.Join(dir, in.ID+".lock"))
			if err != nil {
				t.Fatal(err)
			}
			if tc.removed {
				if err := reader.Close(); err != nil {
					t.Fatal(err)
				}
			} else {
				// Keep one reader inside the probe while the others scan.
				defer reader.Close()
				if err := config.LockFileShared(reader); err != nil {
					t.Fatal(err)
				}
			}
			var readers sync.WaitGroup
			start := make(chan struct{})
			for range 8 {
				readers.Go(func() {
					<-start
					for range 16 {
						rows := Pending(dir)
						if tc.removed {
							if len(rows) != 0 {
								t.Errorf("abandoned local receipt still pending: %+v", rows)
								return
							}
							continue
						}
						if len(rows) != 1 || rows[0].ID != in.ID || rows[0].Sent != tc.sent || rows[0].InFlight() {
							t.Errorf("want one interrupted receipt with sent=%t, got %+v", tc.sent, rows)
							return
						}
					}
				})
			}
			close(start)
			readers.Wait()
			if tc.removed {
				if left, err := os.ReadDir(dir); err != nil || len(left) != 0 {
					t.Errorf("abandoned local receipt left files: %v, %v", left, err)
				}
			}
		})
	}
}

func TestOwnerBusyWithUnreadableLock(t *testing.T) {
	dir := t.TempDir()
	const id = "0123456789abcdef"
	if ownerBusy(dir, id) {
		t.Fatal("missing lock reported as busy")
	}
	if err := os.Mkdir(filepath.Join(dir, id+".lock"), 0o700); err != nil {
		t.Fatal(err)
	}
	if !ownerBusy(dir, id) {
		t.Fatal("could not inspect the lock, but the owner was reported as inactive")
	}
}

func readReceiptForTest(dir, id string) (Intent, error) {
	root, err := OpenExistingIntentsRoot(dir)
	if err != nil {
		return Intent{}, err
	}
	defer root.Close()
	return readReceiptInRoot(root, dir, id+".json", id)
}

func (in Intent) snapshotOwnerForTest() (Intent, error) {
	root, err := OpenExistingIntentsRoot(in.Dir)
	if err != nil {
		return Intent{}, err
	}
	defer root.Close()
	return in.snapshotOwnerInRoot(root, in.ID+".json")
}

func TestContainerSamePIDReceiptNotInFlight(t *testing.T) {
	for _, ownerLock := range []bool{false, true} {
		for _, sent := range []bool{false, true} {
			dir := t.TempDir()
			in := Intent{
				Dir:       dir,
				ID:        "fedcba9876543210",
				Tool:      "vm_reboot",
				Target:    "vm_id=v1",
				Machine:   thisMachine(),
				PID:       os.Getpid(),
				OwnerLock: ownerLock,
				Counts:    true,
				Sent:      sent,
				StartedAt: time.Now().Add(-time.Minute),
			}
			if err := write(in); err != nil {
				t.Fatal(err)
			}
			if ownerLock {
				if err := os.WriteFile(filepath.Join(dir, in.ID+".lock"), nil, 0o600); err != nil {
					t.Fatal(err)
				}
			}
			rows := Pending(dir)
			want := 0
			if sent {
				want = 1
			}
			if len(rows) != want {
				t.Fatalf("ownerLock=%t sent=%t: Pending = %d, want %d", ownerLock, sent, len(rows), want)
			}
			if sent && rows[0].InFlight() {
				t.Errorf("ownerLock=%t sent=%t: restarted process with same PID reported InFlight=true", ownerLock, sent)
			}
		}
	}
}
