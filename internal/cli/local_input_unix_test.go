// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

//go:build unix

package cli

import (
	"bytes"
	"encoding/json"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestLocalInputUnix(t *testing.T) {
	setupCLI(t)
	path := "CanaryFileName"
	if err := os.WriteFile(path, []byte("{}"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(path, "link"); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo("fifo", 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("fifo", "linked-fifo"); err != nil {
		t.Fatal(err)
	}
	sock, err := net.Listen("unix", "socket")
	if err != nil {
		t.Fatal(err)
	}
	defer sock.Close()
	prev := flagJSON
	t.Cleanup(func() { flagJSON = prev })
	for _, tc := range []struct {
		group, verb, flag string
		secret            bool
	}{
		{"vm", "create", "meta", true}, {"secret", "create", "value-file", true}, {"stack", "plan", "manifest", false}, {"", "", "args-file", false}, {"", "", "external", false},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			check := func(src string, accept, warn bool) {
				t.Helper()
				var diag bytes.Buffer
				var read func() error
				switch tc.flag {
				case "args-file":
					tl := lookup(t, "list_zones")
					read = func() error { _, err := buildToolArgs(tl, src, "", nil); return err }
				case "external":
					read = func() error { _, err := externalFile(src, nil); return err }
				default:
					cmd, c, tl := findLeaf(t, tc.group, tc.verb)
					cmd.SetErr(&diag)
					arg := src
					if tc.flag == "meta" {
						arg = "x=@" + src
					}
					if err := cmd.ParseFlags([]string{"--json", "--" + tc.flag, arg}); err != nil {
						t.Fatal(err)
					}
					read = func() error {
						_, err := treeArgs(cmd, c, tl, parsePositionals(c.Args), c.flagArgs(tl), []string{"app"})
						return err
					}
				}
				done := make(chan error, 1)
				go func() { done <- read() }()
				select {
				case err := <-done:
					if (err == nil) != accept {
						t.Errorf("%s: accept=%v, got %v", src, accept, err)
					}
				case <-time.After(2 * time.Second):
					t.Fatal("blocked reading " + src)
				}
				if warn {
					if !json.Valid(diag.Bytes()) || !strings.Contains(diag.String(), `"warning"`) || strings.Contains(diag.String(), path) {
						t.Errorf("warning: %q", diag.String())
					}
				} else if diag.Len() != 0 {
					t.Errorf("unexpected warning: %q", diag.String())
				}
			}
			for _, src := range []string{"fifo", "linked-fifo", "socket", ".", os.DevNull} {
				check(src, false, false)
			}
			for _, mode := range []os.FileMode{0600, 0644, 0664, 0666, 0602} {
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				accept := mode&2 == 0
				warn := accept && tc.secret && mode&044 != 0
				check(path, accept, warn)
				check("link", accept && tc.flag != "external", warn)
			}
		})
	}
}
