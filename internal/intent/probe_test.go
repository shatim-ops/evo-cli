// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFinishProbe_PreservesBothRemoveErrors(t *testing.T) {
	firstErr := errors.New("first remove failed")
	retryErr := errors.New("retry remove failed")
	closeErr := errors.New("close failed")

	t.Run("two distinct remove errors keep both", func(t *testing.T) {
		calls := 0
		err := finishProbe(
			func() error { return nil },
			func() error {
				calls++
				if calls == 1 {
					return firstErr
				}
				return retryErr
			},
		)
		if calls != 2 {
			t.Fatalf("remove calls = %d, want 2", calls)
		}
		if !errors.Is(err, firstErr) || !errors.Is(err, retryErr) {
			t.Errorf("finishProbe error = %v, want both firstErr and retryErr", err)
		}
	})

	t.Run("close error plus two remove errors keep all three", func(t *testing.T) {
		calls := 0
		err := finishProbe(
			func() error { return closeErr },
			func() error {
				calls++
				if calls == 1 {
					return firstErr
				}
				return retryErr
			},
		)
		if calls != 2 {
			t.Fatalf("remove calls = %d, want 2", calls)
		}
		if !errors.Is(err, closeErr) || !errors.Is(err, firstErr) || !errors.Is(err, retryErr) {
			t.Errorf("finishProbe error = %v, want closeErr, firstErr, and retryErr", err)
		}
	})

	t.Run("successful retry clears transient first remove error", func(t *testing.T) {
		calls := 0
		err := finishProbe(
			func() error { return nil },
			func() error {
				calls++
				if calls == 1 {
					return firstErr
				}
				return nil
			},
		)
		if calls != 2 {
			t.Fatalf("remove calls = %d, want 2", calls)
		}
		if err != nil {
			t.Errorf("finishProbe error = %v, want nil after successful retry", err)
		}
	})
}

func TestProbeWritable_SeparateFileAndSubdirPermissions(t *testing.T) {
	t.Run("existing dir probes file creation only", func(t *testing.T) {
		var mkdirCalls, fileCalls, removeCalls int
		ops := probeOps{
			createFile: func(string) (func() error, error) {
				fileCalls++
				return func() error { return nil }, nil
			},
			removeEntry: func(string) error {
				removeCalls++
				return nil
			},
			mkdir: func(string) error {
				mkdirCalls++
				return errors.New("unexpected mkdir")
			},
		}
		if err := probeWritable(true, ".evo-probe-1", ops); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if mkdirCalls != 0 || fileCalls != 1 || removeCalls != 1 {
			t.Errorf("calls mkdir=%d file=%d remove=%d, want 0/1/1", mkdirCalls, fileCalls, removeCalls)
		}
	})

	t.Run("missing dir with FILE_ADD_FILE only (mkdir denied) refuses", func(t *testing.T) {
		mkdirDenied := errors.New("FILE_ADD_SUBDIRECTORY denied")
		fileCalls := 0
		ops := probeOps{
			createFile: func(string) (func() error, error) {
				fileCalls++
				return func() error { return nil }, nil
			},
			removeEntry: func(string) error { return nil },
			mkdir:       func(string) error { return mkdirDenied },
		}
		err := probeWritable(false, ".evo-probe-2", ops)
		if !errors.Is(err, mkdirDenied) {
			t.Fatalf("err = %v, want %v", err, mkdirDenied)
		}
		if fileCalls != 0 {
			t.Errorf("ancestor createFile called %d times, want 0", fileCalls)
		}
	})

	t.Run("missing dir with FILE_ADD_SUBDIRECTORY only (ancestor file denied) succeeds", func(t *testing.T) {
		ancestorFileDenied := errors.New("FILE_ADD_FILE denied on ancestor")
		var createdDir, removedDir, createdInner, removedInner string
		ops := probeOps{
			createFile: func(string) (func() error, error) {
				return nil, ancestorFileDenied
			},
			mkdir: func(name string) error {
				createdDir = name
				return nil
			},
			removeEntry: func(name string) error {
				removedDir = name
				return nil
			},
			openSubdir: func(name string) (probeOps, func() error, error) {
				sub := probeOps{
					createFile: func(fn string) (func() error, error) {
						createdInner = fn
						return func() error { return nil }, nil
					},
					removeEntry: func(fn string) error {
						removedInner = fn
						return nil
					},
				}
				return sub, func() error { return nil }, nil
			},
		}
		if err := probeWritable(false, ".evo-probe-3", ops); err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if createdDir != ".evo-probe-3" || removedDir != ".evo-probe-3" {
			t.Errorf("dir created=%q removed=%q, want .evo-probe-3", createdDir, removedDir)
		}
		if createdInner == "" || createdInner != removedInner {
			t.Errorf("inner file created=%q removed=%q, want matching non-empty name", createdInner, removedInner)
		}
	})

	t.Run("missing dir inner file failure still cleans up probe subdir", func(t *testing.T) {
		innerFail := errors.New("inner file denied")
		removedDir := ""
		ops := probeOps{
			mkdir: func(string) error { return nil },
			removeEntry: func(name string) error {
				removedDir = name
				return nil
			},
			openSubdir: func(string) (probeOps, func() error, error) {
				sub := probeOps{
					createFile: func(string) (func() error, error) { return nil, innerFail },
				}
				return sub, func() error { return nil }, nil
			},
		}
		err := probeWritable(false, ".evo-probe-4", ops)
		if !errors.Is(err, innerFail) {
			t.Fatalf("err = %v, want %v", err, innerFail)
		}
		if removedDir != ".evo-probe-4" {
			t.Errorf("probe subdir was not removed after inner file failure: removedDir=%q", removedDir)
		}
	})
}

func TestCheckWritable_MissingDirLeavesNoTraceInAncestor(t *testing.T) {
	ancestor := t.TempDir()
	target := filepath.Join(ancestor, "nested", "intents")
	if err := CheckWritable(target); err != nil {
		t.Fatalf("CheckWritable(%s) = %v", target, err)
	}
	if _, err := os.Stat(filepath.Join(ancestor, "nested")); !os.IsNotExist(err) {
		t.Errorf("CheckWritable must not create missing target dirs: err=%v", err)
	}
	entries, err := os.ReadDir(ancestor)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".evo-probe-") {
			t.Errorf("leftover probe entry in ancestor: %s", e.Name())
		}
	}
}
