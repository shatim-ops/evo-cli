// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"golang.org/x/sys/windows"
)

func testInputDACL(t *testing.T, sddl string) *windows.ACL {
	t.Helper()
	sd, err := windows.SecurityDescriptorFromString(sddl)
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	return dacl
}

func TestLocalInputWindowsVolumeACLs(t *testing.T) {
	for _, tc := range []struct {
		flags uint32
		want  bool
	}{
		{0, false}, {windows.FILE_UNICODE_ON_DISK, false},
		{windows.FILE_PERSISTENT_ACLS, true},
		{windows.FILE_UNICODE_ON_DISK | windows.FILE_PERSISTENT_ACLS, true},
	} {
		if hasPersistentACLs(tc.flags) != tc.want {
			t.Errorf("volume flags %#x: expected persistent ACLs=%t", tc.flags, tc.want)
		}
	}
}

func TestLocalInputWindowsUnknownACE(t *testing.T) {
	acl := testInputDACL(t, "D:P(A;;FR;;;AU)")
	var ace *windows.ACCESS_ALLOWED_ACE
	if err := windows.GetAce(acl, 0, &ace); err != nil {
		t.Fatal(err)
	}
	ace.Header.AceType = 0xff
	if _, err := inputACL(acl); !errors.Is(err, ErrUnsafeWrite) {
		t.Fatalf("unknown ACE: %v", err)
	}
}

func TestLocalInputWindowsACL(t *testing.T) {
	if _, err := inputACL(nil); !errors.Is(err, ErrUnsafeWrite) {
		t.Fatal("NULL DACL accepted")
	}
	for _, tc := range []struct {
		aces         string
		warn, refuse bool
	}{
		{"(A;;FW;;;WD)", false, true},
		{"(A;;FA;;;AU)", false, true},
		{"(A;;0x2;;;BU)", false, true},
		{"(A;;FW;;;AN)", false, true},
		{"(A;;FW;;;IU)", false, true},
		{"(A;;FW;;;NU)", false, true},
		{"(A;;FW;;;BG)", false, true},
		{"(A;;FR;;;BU)", true, false},
		{"(A;OICIIO;FA;;;WD)", false, false},
		{"(D;;FW;;;BU)(A;;FW;;;BU)", false, false},
		{"(D;;FR;;;WD)(A;;FR;;;AU)", false, false},
		{"(D;;0x2;;;AU)(A;;0x6;;;AU)", false, true},
		{"(D;;FW;;;BU)(A;;FW;;;WD)", false, true},
		{"(A;;FW;;;AU)(D;;FW;;;AU)", false, true},
	} {
		warn, err := inputACL(testInputDACL(t, "D:P"+tc.aces))
		if warn != tc.warn || errors.Is(err, ErrUnsafeWrite) != tc.refuse || (!tc.refuse && err != nil) {
			t.Errorf("%s: warn=%v err=%v", tc.aces, warn, err)
		}
	}
}

func TestLocalInputWindowsProfile(t *testing.T) {
	home := os.Getenv("USERPROFILE")
	if home == "" {
		t.Fatal("missing USERPROFILE")
	}
	dir, err := os.MkdirTemp(home, "evo-input-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	path := filepath.Join(dir, "input")
	if err := os.WriteFile(path, []byte("value"), 0600); err != nil {
		t.Fatal(err)
	}
	src := LocalInput{Path: path}
	if b, _, err := src.Read(5); err != nil || string(b) != "value" {
		t.Fatalf("profile: %v", err)
	}
	private, err := privateSDDL(false)
	if err != nil {
		t.Fatal(err)
	}
	for _, ace := range []string{"(A;;FA;;;WD)", "(A;;FW;;;AU)", "(A;;FW;;;BU)", "(A;;FR;;;AU)", ""} {
		dacl := testInputDACL(t, private+ace)
		if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
			t.Fatal(err)
		}
		for _, src.NoFollow = range []bool{false, true} {
			b, warn, err := src.Read(5)
			switch ace {
			case "", "(A;;FR;;;AU)":
				if err != nil || string(b) != "value" || warn != (ace != "") {
					t.Errorf("%s: read=%d warn=%v err=%v", ace, len(b), warn, err)
				}
			default:
				if !errors.Is(err, ErrUnsafeWrite) || b != nil {
					t.Errorf("%s: got %d bytes, %v", ace, len(b), err)
				}
			}
		}
	}
}

func TestLocalInputWindowsDevices(t *testing.T) {
	pipe := fmt.Sprintf(`\\.\pipe\evo-input-%d`, os.Getpid())
	name, err := windows.UTF16PtrFromString(pipe)
	if err != nil {
		t.Fatal(err)
	}
	h, err := windows.CreateNamedPipe(name, windows.PIPE_ACCESS_OUTBOUND, windows.PIPE_TYPE_BYTE, 1, 4096, 4096, 0, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(h)
	for _, path := range []string{"CON", "NUL", pipe} {
		done := make(chan error, 1)
		go func() { _, _, err := (LocalInput{Path: path}).Read(32); done <- err }()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s accepted", path)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("blocked on %s", path)
		}
	}
}
