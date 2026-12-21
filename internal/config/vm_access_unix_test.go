// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package config

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

const sampleAccessID = "0123456789abcdef0123456789abcdef"

func TestVMAccessPrivateExclusive(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(EnvConfigDir, root)
	a, err := CreateVMAccess("generated")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, VMAccessPath(a.ID))
	for fn, mode := range map[string]os.FileMode{path: 0600, filepath.Dir(path): 0700} {
		st, err := os.Stat(fn)
		if err != nil || st.Mode().Perm() != mode {
			t.Fatalf("unexpected access mode, want %o", mode)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || string(data) != "generated" {
		t.Fatal("wrong file contents")
	}
	if _, err := createVMAccess(root, a.ID, "second"); err == nil {
		t.Fatal("existing file replaced")
	}
	if err := a.Finish(false); err != nil {
		t.Fatal(err)
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != "generated" {
		t.Fatal("existing file changed")
	}
	if err := os.Symlink(path, filepath.Join(root, VMAccessPath(sampleAccessID))); err != nil {
		t.Fatal(err)
	}
	if _, err := createVMAccess(root, sampleAccessID, "another"); err == nil {
		t.Fatal("followed a symlink")
	}
	data, err = os.ReadFile(path)
	if err != nil || string(data) != "generated" {
		t.Fatal("link target changed")
	}
}

func TestVMAccessRejectsUnsafeDirectories(t *testing.T) {
	for _, test := range []string{"root mode", "access mode", "root link", "parent link", "access link", "relative", "empty"} {
		t.Run(test, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "evo")
			if err := os.Mkdir(root, 0700); err != nil {
				t.Fatal(err)
			}
			switch test {
			case "root mode":
				if err := os.Chmod(root, 0755); err != nil {
					t.Fatal(err)
				}
			case "access mode":
				if err := os.Mkdir(filepath.Join(root, "vm-access"), 0755); err != nil {
					t.Fatal(err)
				}
			case "root link", "parent link":
				link := filepath.Join(parent, "alias")
				if err := os.Symlink(root, link); err != nil {
					t.Fatal(err)
				}
				root = link
				if test == "parent link" {
					root = filepath.Join(link, "child")
				}
			case "access link":
				if err := os.Symlink(parent, filepath.Join(root, "vm-access")); err != nil {
					t.Fatal(err)
				}
			case "relative":
				root = "relative"
			case "empty":
				root = ""
			}
			if _, err := createVMAccess(root, sampleAccessID, "new"); err == nil {
				t.Fatal("unsafe location accepted")
			}
		})
	}
}

func TestVMAccessCleanupOwnCreation(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	a, err := createVMAccess(root, sampleAccessID, "value")
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(root, VMAccessPath(a.ID))
	if err := a.Finish(true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("file left after refusal")
	}
	a, err = createVMAccess(root, sampleAccessID, "old")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path, path+".saved"); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("replacement"), 0600); err != nil {
		t.Fatal(err)
	}
	_ = a.Finish(true)
	got, err := os.ReadFile(path)
	if err != nil || string(got) != "replacement" {
		t.Fatal("removed a different file")
	}
	for _, id := range []string{"", strings.ToUpper(sampleAccessID), sampleAccessID[1:], "../" + sampleAccessID} {
		if VMAccessPath(id) != "" {
			t.Fatal("invalid receipt accepted")
		}
	}
}

type faultWriter struct {
	failure string
	closed  bool
}

func (f *faultWriter) WriteString(s string) (int, error) {
	switch f.failure {
	case "full":
		return 0, syscall.ENOSPC
	case "short":
		return len(s) - 1, nil
	}
	return len(s), nil
}
func (f *faultWriter) Sync() error {
	if f.failure == "sync" {
		return syscall.EIO
	}
	return nil
}
func (f *faultWriter) Close() error {
	f.closed = true
	if f.failure == "close" {
		return syscall.EIO
	}
	return nil
}

func TestVMAccessDurableWrite(t *testing.T) {
	for _, failure := range []string{"full", "short", "sync", "close", "directory", ""} {
		t.Run(failure, func(t *testing.T) {
			file := &faultWriter{failure: failure}
			directorySynced := false
			err := writeAccessContents(file, "fixture", func() error {
				directorySynced = true
				if failure == "directory" {
					return errors.New("directory sync failed")
				}
				return nil
			})
			if !file.closed || (err != nil) != (failure != "") || directorySynced != (failure == "directory" || failure == "") {
				t.Fatal("incorrect write or publication order")
			}
		})
	}
}

func TestVMAccessConcurrentCreation(t *testing.T) {
	root := t.TempDir()
	if err := os.Chmod(root, 0700); err != nil {
		t.Fatal(err)
	}
	type attempt struct {
		value  string
		access *VMAccess
		err    error
	}
	attempts := make(chan attempt, 2)
	start := make(chan struct{})
	for _, value := range []string{"first", "second"} {
		go func() {
			<-start
			a, err := createVMAccess(root, sampleAccessID, value)
			attempts <- attempt{value, a, err}
		}()
	}
	close(start)
	win, lose := <-attempts, <-attempts
	if win.err != nil {
		win, lose = lose, win
	}
	if win.err != nil || !errors.Is(lose.err, os.ErrExist) {
		t.Fatal("expected exactly one exclusive creator")
	}
	defer win.access.Finish(false)
	bytes, err := os.ReadFile(filepath.Join(root, VMAccessPath(sampleAccessID)))
	if err != nil || string(bytes) != win.value {
		t.Fatal("another invocation changed the winning file")
	}
}

func TestVMAccessUmask(t *testing.T) {
	// umask is process-wide. The helper process isolates it from other tests.
	const helper = "EVO_TEST_VM_ACCESS_UMASK"
	if mask := os.Getenv(helper); mask != "" {
		n := 0
		if mask == "restrictive" {
			n = 0777
		}
		syscall.Umask(n)
		a, err := CreateVMAccess("generated")
		if err != nil {
			t.Fatal(err)
		}
		defer a.Finish(false)
		st, err := os.Stat(filepath.Join(Dir(), VMAccessPath(a.ID)))
		if err != nil || st.Mode().Perm() != 0600 {
			t.Fatal("incorrect file permissions")
		}
		return
	}
	for _, mask := range []string{"restrictive", "permissive"} {
		t.Run(mask, func(t *testing.T) {
			root := t.TempDir()
			if err := os.Chmod(root, 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.Mkdir(filepath.Join(root, "vm-access"), 0700); err != nil {
				t.Fatal(err)
			}
			cmd := exec.Command(os.Args[0], "-test.run=^TestVMAccessUmask$")
			cmd.Env = append(os.Environ(), helper+"="+mask, EnvConfigDir+"="+root)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("umask helper: %v: %s", err, out)
			}
		})
	}
}
