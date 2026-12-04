// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/login"
	"github.com/shatim-ops/evo-cli/internal/loginworld"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// Dogfood 1.2.1, feedback 3: after evo vm create the user could not log in
// — "ssh user1@IP" without evo's key, the generated password lost, and no
// word that the key and the state are in the directory evo ran in. The
// command now shows the ssh command with the key, the password once and the
// directory; --json is the tool's answer. Addresses are made up.
func TestVMCreate_ShowsSSHPasswordAndDirectory(t *testing.T) {
	russian(t)
	setupCLI(t)
	grantingWorld(t, loginworld.Variant{}, login.ForMe)
	if code, _, _ := runCLI(t, "", "login", "--for", "me", "--key-ttl", "7d"); code != 0 {
		t.Fatalf("personal login: exit %d", code)
	}
	work, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	cloud := withVMCreateCloud(t)
	cloud.fip = &provision.FloatingIP{ID: "00000000-0000-0000-0000-00000000b004", IPAddress: "203.0.113.7", State: "available"}
	args := []string{"vm", "create", "web", "--image", "astralinuxsmolensk1.8.3kes"}

	code, out, errOut := runCLI(t, "", append([]string{"--yes"}, args...)...)
	if code != 0 {
		t.Fatalf("vm create: exit %d", code)
	}
	evo := filepath.Join(work, ".evo")
	ssh := "ssh -i " + filepath.Join(evo, "id_ed25519") + " -o UserKnownHostsFile=" + filepath.Join(evo, "known_hosts") +
		" -o StrictHostKeyChecking=accept-new user1@203.0.113.7"
	pw := cloud.creates[0].ImageMetadata["linux_password"]
	if pw == "" {
		t.Fatal("no password generated")
	}
	for line, want := range []string{
		"\nSSH: " + ssh + "\n",
		"\nПароль ВМ: " + pw + " (записан только здесь — сохраните: evo его не хранит)\n",
		"\nКлюч SSH и state — в " + evo + ": evo status и evo vm delete запускайте из " + work + ".\n",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("expected line %d missing from stdout", line)
		}
	}
	// The password once: on its line, not in the table too.
	if n := strings.Count(out, pw); n != 1 {
		t.Errorf("generated password occurs %d times on stdout", n)
	}
	if strings.Contains(errOut, pw) {
		t.Error("generated password on stderr")
	}
	// The summary on stderr gives the same command.
	if !strings.Contains(errOut, ". SSH: "+ssh+"\n") {
		t.Error("missing SSH command on stderr")
	}
	// The key the command names is the one the VM got.
	pub, err := os.ReadFile(filepath.Join(evo, "id_ed25519.pub"))
	if err != nil || strings.TrimSpace(string(pub)) != cloud.creates[0].ImageMetadata["public_key"] {
		t.Errorf("the VM's key is not .evo/id_ed25519.pub (%v): %q", err, cloud.creates[0].ImageMetadata["public_key"])
	}

	// --json: the tool's answer, with the same fields.
	code, out, errOut = runCLI(t, "", append([]string{"--json", "--yes"}, append(args[:2:2], "web-2", "--image", "astralinuxsmolensk1.8.3kes")...)...)
	if code != 0 {
		t.Fatalf("--json: exit %d", code)
	}
	var res map[string]any
	if err := json.Unmarshal([]byte(out), &res); err != nil {
		t.Fatal("invalid JSON result")
	}
	jsonPassword := cloud.creates[1].ImageMetadata["linux_password"]
	if jsonPassword == "" || strings.Contains(errOut, jsonPassword) {
		t.Error("missing VM credential or credential on JSON stderr")
	}
	if res["ssh"] != ssh || res["password"] != jsonPassword || res["state_dir"] != evo {
		t.Error("wrong SSH command, generated password, or state directory in JSON")
	}
}

func TestVMAccessUsesTheOuterCommandAndLogin(t *testing.T) {
	for _, test := range []struct {
		name, profile, envProfile   string
		audience                    login.Audience
		toolsCall, envKey, personal bool
	}{
		{name: "older profile", profile: "work"},
		{name: "older default", profile: config.DefaultProfile},
		{name: "explicit personal", profile: "work", envProfile: "shared", audience: login.ForMe, personal: true},
		{name: "reserved profile", profile: agentProfile, audience: login.ForMe},
		{name: "shared default", profile: config.DefaultProfile, audience: login.ForAgent},
		{name: "generic tool call", profile: config.DefaultProfile, audience: login.ForMe, toolsCall: true},
		{name: "environment credentials", profile: config.DefaultProfile, audience: login.ForMe, envKey: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			setupCLI(t)
			cloud := withVMCreateCloud(t)
			if test.audience != "" {
				if err := (loginStore{name: test.profile}).Save(test.audience, login.Saved{KeyID: fakeKeyID, Secret: fakeSecret}); err != nil {
					t.Fatal(err)
				}
			} else if err := config.SaveProfile(test.profile, config.Profile{}, config.Credentials{KeyID: fakeKeyID, Secret: fakeSecret}); err != nil {
				t.Fatal(err)
			}
			if test.envProfile != "" {
				t.Setenv("CLOUDRU_PROFILE", test.envProfile)
			}
			if test.envKey {
				t.Setenv("CLOUDRU_KEY_ID", "replacement-fixture-id")
				t.Setenv("CLOUDRU_SECRET", "replacement-fixture-secret")
			}
			args := []string{"--profile", test.profile, "--json", "--yes", "--verbose"}
			if test.toolsCall {
				args = append(args, "tools", "call", "provision", "--arg", "name=web", "--arg", "image=astralinuxsmolensk1.8.3kes", "--arg", "no_public_ip=true")
			} else {
				args = append(args, "vm", "create", "web", "--image", "astralinuxsmolensk1.8.3kes", "--no-public-ip")
			}
			code, out, errOut := runCLI(t, "", args...)
			if runtime.GOOS == "windows" && !test.personal {
				if code != 2 || len(cloud.creates) != 0 || !strings.Contains(errOut, "CONFIG_INVALID") {
					t.Errorf("private access: exit %d, VM requests %d", code, len(cloud.creates))
				}
				return
			}
			if code != 0 || len(cloud.creates) != 1 {
				t.Fatalf("exit %d, VM requests %d", code, len(cloud.creates))
			}
			pw := cloud.creates[0].ImageMetadata["linux_password"]
			if pw == "" || strings.Contains(errOut, pw) {
				t.Fatal("missing VM credential or credential on stderr")
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(out), &m); err != nil {
				t.Fatal(err)
			}
			if test.personal {
				if m["password"] != pw || m["access_file"] != nil {
					t.Error("wrong credentials for personal login")
				}
				return
			}
			ref, _ := m["access_file"].(string)
			if strings.Contains(out, pw) || m["password"] != nil || !strings.HasPrefix(ref, "vm-access/") || strings.Contains(ref, "..") {
				t.Fatal("wrong protected result")
			}
			stored, err := os.ReadFile(filepath.Join(config.Dir(), ref))
			if err != nil || string(stored) != pw {
				t.Error("access file differs from VM credential")
			}
		})
	}
}
