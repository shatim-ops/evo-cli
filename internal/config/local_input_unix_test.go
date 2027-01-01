// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config

import (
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
	path := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0602); err != nil {
		t.Fatal(err)
	}
	if f, err := OpenNoFollow(path, os.O_WRONLY|os.O_TRUNC, 0); err == nil {
		f.Close()
		t.Fatal("world-writable file accepted")
	}
	if b, err := os.ReadFile(path); err != nil || string(b) != "original" {
		t.Fatal("changed before permissions check")
	}
}
