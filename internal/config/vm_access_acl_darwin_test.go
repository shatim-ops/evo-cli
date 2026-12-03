// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func addAccessEntry(t *testing.T, path, entry string) {
	t.Helper()
	if out, err := exec.Command("/bin/chmod", "+a", entry, path).CombinedOutput(); err != nil {
		t.Fatalf("add fixture ACL: %v: %s", err, out)
	}
	t.Cleanup(func() {
		if out, err := exec.Command("/bin/chmod", "-N", path).CombinedOutput(); err != nil {
			t.Errorf("remove fixture ACL: %v: %s", err, out)
		}
	})
}

func TestVMAccessDirectoryACLDarwin(t *testing.T) {
	for _, test := range []string{"parent", "config", "access", "deny only"} {
		t.Run(test, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "evo")
			dir := filepath.Join(root, "vm-access")
			if err := os.MkdirAll(dir, 0700); err != nil {
				t.Fatal(err)
			}
			t.Setenv(EnvConfigDir, root)
			switch test {
			case "parent":
				addAccessEntry(t, parent, "everyone allow add_file,delete_child")
			case "config":
				addAccessEntry(t, root, "everyone allow list,search")
			case "access":
				addAccessEntry(t, dir, "everyone allow read,file_inherit,only_inherit")
			case "deny only":
				addAccessEntry(t, dir, "everyone deny delete")
			}
			readErr := CheckVMAccess()
			file, err := CreateVMAccess("generated")
			if test == "deny only" {
				if err != nil || readErr != nil {
					t.Fatal("deny-only ACL refused", err, readErr)
				}
				if err := file.Finish(true); err != nil {
					t.Fatal(err)
				}
				return
			}
			if err == nil || readErr == nil {
				t.Fatal("a granting ACL passed access checks")
			}
			entries, err := os.ReadDir(dir)
			if err != nil || len(entries) != 0 {
				t.Fatal("password file written under a granting ACL")
			}
		})
	}
}

func TestVMAccessInheritedFileACLDarwin(t *testing.T) {
	dir := t.TempDir()
	addAccessEntry(t, dir, "everyone allow read,file_inherit,only_inherit")
	file, err := os.OpenFile(filepath.Join(dir, "fixture"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	st, err := file.Stat()
	if err != nil || st.Mode().Perm() != 0600 {
		t.Fatal("fixture must have owner-only POSIX permissions")
	}
	if err := checkVMAccessACL(int(file.Fd())); err == nil {
		t.Fatal("inherited read permission outside the POSIX mode accepted")
	}
}
