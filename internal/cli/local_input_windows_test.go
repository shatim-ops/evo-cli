// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/windows"
)

func TestLocalInputWindowsWarning(t *testing.T) {
	path := filepath.Join(t.TempDir(), "CanaryName")
	if err := os.WriteFile(path, []byte("CanaryValue"), 0600); err != nil {
		t.Fatal(err)
	}
	token, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + token.User.Sid.String() + ")(A;;FR;;;AU)")
	if err != nil {
		t.Fatal(err)
	}
	dacl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err := windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, dacl, nil); err != nil {
		t.Fatal(err)
	}
	prev := flagJSON
	t.Cleanup(func() { flagJSON = prev })
	cmd, c, tl := findLeaf(t, "secret", "create")
	var diag bytes.Buffer
	cmd.SetErr(&diag)
	if err := cmd.ParseFlags([]string{"--json", "--value-file", path}); err != nil {
		t.Fatal(err)
	}
	args, err := treeArgs(cmd, c, tl, parsePositionals(c.Args), c.flagArgs(tl), []string{"app"})
	if err != nil || args["value"] != "CanaryValue" || !json.Valid(diag.Bytes()) || !strings.Contains(diag.String(), `"warning"`) || strings.Contains(diag.String(), "Canary") {
		t.Errorf("foreign read access: %v, %q", err, diag.String())
	}
}
