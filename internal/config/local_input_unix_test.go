// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestOpenNoFollowSwappedFIFO(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	AfterFileLstat(t, path, func() {
		if err := os.Remove(path); err != nil {
			t.Error(err)
			return
		}
		if err := unix.Mkfifo(path, 0600); err != nil {
			t.Error(err)
		}
	})
	done := make(chan error, 1)
	go func() {
		f, err := OpenNoFollow(path, os.O_RDONLY, 0)
		if f != nil {
			f.Close()
		}
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("FIFO accepted")
		}
	case <-time.After(2 * time.Second):
		if fd, err := unix.Open(path, unix.O_WRONLY|unix.O_NONBLOCK, 0); err == nil {
			unix.Close(fd)
			<-done
		}
		t.Fatal("blocked on FIFO after Lstat")
	}
}

func TestOpenNoFollowRefusesBeforeTruncate(t *testing.T) {
	for _, kind := range []string{"symlink", "replacement"} {
		t.Run(kind, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "input")
			target := filepath.Join(dir, "target")
			for _, name := range []string{path, target} {
				if err := os.WriteFile(name, []byte("original"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			AfterFileLstat(t, path, func() {
				if kind == "replacement" {
					if err := os.Rename(target, path); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, path); err != nil {
					t.Fatal(err)
				}
			})
			f, err := OpenNoFollow(path, os.O_WRONLY|os.O_TRUNC, 0)
			if err == nil {
				f.Close()
				t.Fatal("opened a different file")
			}
			var replaced *FileReplacedError
			if kind == "replacement" && !errors.As(err, &replaced) {
				t.Fatalf("expected replacement error: %v", err)
			}
			if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
				t.Fatal("truncated before checking identity")
			}
		})
	}
}

func TestLocalInputNoFollowPermissions(t *testing.T) {
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("value"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0602); err != nil {
		t.Fatal(err)
	}
	if b, _, err := (LocalInput{Path: path, NoFollow: true}).Read(5); !errors.Is(err, ErrUnsafeWrite) || b != nil {
		t.Fatalf("unsafe input: read=%d error=%v", len(b), err)
	}
	// Internal readers must still be able to inspect the file under their own policy.
	if b, err := ReadFileNoFollowLimit(path, 5); err != nil || string(b) != "value" {
		t.Fatalf("internal read: %v", err)
	}
	var large *FileTooLargeError
	if b, err := ReadFileNoFollowLimit(path, 4); b != nil || !errors.As(err, &large) || large.Path != path || large.MaxBytes != 4 {
		t.Fatalf("internal limit: %v", err)
	}
}
