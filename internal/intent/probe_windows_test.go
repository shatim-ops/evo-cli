// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"

	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
)

// A protected directory may be private yet read-only. Changing its DACL is
// independent of adding a file or a directory. Exercise all three rights on
// real directories, including an intent opened without a preceding preview.
func TestCheckWritable_DirectoryRightsOnWindows(t *testing.T) {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	const (
		readOnly = windows.FILE_GENERIC_READ | windows.FILE_GENERIC_EXECUTE | windows.WRITE_DAC
		addFile  = windows.FILE_WRITE_DATA
		addDir   = windows.FILE_APPEND_DATA
	)
	for _, tc := range []struct {
		name     string
		exists   bool
		rights   uint32
		writable bool
	}{
		{"existing/read-only", true, readOnly, false},
		{"existing/subdirectory-only", true, readOnly | addDir, false},
		{"existing/file-only", true, readOnly | addFile, true},
		{"missing/read-only", false, readOnly, false},
		{"missing/file-only", false, readOnly | addFile, false},
		{"missing/subdirectory-only", false, readOnly | addDir, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := Dir(t.TempDir())
			target := dir
			if !tc.exists {
				target = filepath.Dir(dir)
			}
			if err := config.MkdirPrivate(target); err != nil {
				t.Fatal(err)
			}
			sd, err := windows.SecurityDescriptorFromString(fmt.Sprintf("D:P(A;;0x%x;;;%s)", tc.rights, user.User.Sid.String()))
			if err != nil {
				t.Fatal(err)
			}
			acl, _, err := sd.DACL()
			if err != nil {
				t.Fatal(err)
			}
			if err := windows.SetNamedSecurityInfo(target, windows.SE_FILE_OBJECT,
				windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
				t.Fatal(err)
			}
			restore := func() {
				t.Helper()
				if err := config.RestrictToOwner(target, true); err != nil {
					t.Fatal(err)
				}
			}
			t.Cleanup(restore)
			dacl := func() string {
				t.Helper()
				got, err := windows.GetNamedSecurityInfo(target, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
				if err != nil {
					t.Fatal(err)
				}
				if got.String() == "" {
					t.Fatal("cannot read directory DACL")
				}
				return got.String()
			}
			before := dacl()
			checkUnchanged := func() {
				t.Helper()
				if dacl() != before {
					t.Error("directory DACL changed")
				}
				if entries, err := os.ReadDir(target); err != nil || len(entries) != 0 {
					t.Fatalf("expected no files or directories left behind, got %v, %v", entries, err)
				}
			}
			refused := func(op string, err error) {
				t.Helper()
				if !errors.Is(err, os.ErrPermission) || clierrors.Reason(err) != clierrors.CodeConfigInvalid {
					t.Fatalf("%s: expected CONFIG_INVALID and permission denied, got %v", op, err)
				}
				checkUnchanged()
			}
			if tc.writable {
				if err := CheckWritable(dir); err != nil {
					t.Fatal(err)
				}
				checkUnchanged()
			} else {
				refused("CheckWritable", CheckWritable(dir))
				lock, err := LockCreate(t.Context(), dir, "copy")
				if lock != nil {
					lock.Close()
				}
				refused("LockCreate", err)
				for _, pid := range []int{0, os.Getpid()} {
					rec, err := Open(dir, Intent{Tool: "backup_create", PID: pid})
					if err == nil {
						Close(rec, history.Outcome{Result: history.Found})
					}
					refused("Open", err)
				}
				restore()
				if err := CheckWritable(dir); err != nil {
					t.Fatalf("probe after restoring permissions: %v", err)
				}
			}
			rec, err := Open(dir, Intent{Tool: "backup_create", PID: os.Getpid()})
			if err != nil {
				t.Fatalf("write with sufficient rights: %v", err)
			}
			defer Close(rec, history.Outcome{Result: history.Found})
			verifyPrivateFileProtection(t, recordPath(dir, rec.ID))
		})
	}
}
