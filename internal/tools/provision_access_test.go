// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
	"github.com/shatim-ops/evo-cli/internal/state"
)

func privateVMConfig(t *testing.T) string {
	t.Helper()
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(config.EnvConfigDir, root)
	return root
}

func TestProvisionRetainsOtherProjectsWhenVMIsGone(t *testing.T) {
	r, dir := faultToolsRegistry(t, &faultCloud{})
	eng, err := r.newEngine(nil)
	if err != nil {
		t.Fatal(err)
	}
	const project = "00000000-0000-4000-8000-0000000000ab"
	eng.Config.ProjectID = project
	row := state.DeploymentRecord{ID: "existing", VMID: "existing", VMName: "web", ProjectID: strings.ToUpper(project), Region: eng.Config.Region, Status: "creating", Source: state.SourceProvision}
	foreign, legacy := row, row
	foreign.ProjectID, legacy.ProjectID = faultProject, ""
	path := state.DefaultPath(dir)
	if err := state.Write(path, &state.File{Deployments: []state.DeploymentRecord{foreign, row, legacy}}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := creatingVM(withCallProject(t.Context(), project), eng, row.VMName, "", true); err != nil {
		t.Fatal(err)
	}
	sf, err := state.Read(path)
	if err != nil || !reflect.DeepEqual(sf.Deployments, []state.DeploymentRecord{foreign, legacy}) {
		t.Fatalf("unexpected records after lookup: %+v, %v", sf, err)
	}
}

func TestProvision_PrivateAccessOnEveryExit(t *testing.T) {
	if !config.VMAccessSupported() {
		t.Skip("local password files require Unix permissions")
	}
	for _, outcome := range []string{"ok", "cancel", "timeout", "creating", "error_creating"} {
		t.Run(outcome, func(t *testing.T) {
			root := privateVMConfig(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			args := map[string]any{"no_public_ip": true}
			timeout := time.Minute
			cloud := &progressCloud{states: []string{"creating"}, fields: keyImageFields, id: faultID(0x41)}
			switch outcome {
			case "ok":
				cloud.states = []string{"active"}
			case "cancel":
				cloud.onPoll = func(int) { cancel() }
			case "timeout":
				timeout = 20 * time.Millisecond
			case "creating":
				args["wait"] = false
			case "error_creating":
				cloud.states = []string{"error_creating"}
			}
			var progress []string
			ctx = WithProgress(ctx, func(line string) { progress = append(progress, line) })
			text, isErr, _, dir := provisionRun(t, ctx, cloud, false, output.ModePlain, timeout, args)
			res := answerOf(t, text)
			if res["vm_id"] != cloud.vmID() || isErr != (outcome != "ok" && outcome != "creating") {
				t.Fatalf("unexpected result: status %v, reason %v, vm_id %v", res["status"], res["reason"], res["vm_id"])
			}
			password := cloud.createReq.ImageMetadata["linux_password"]
			if password == "" || cloud.creates != 1 || len(progress) == 0 {
				t.Fatal("expected a password in the only VM request and progress from that operation")
			}
			for channel, content := range map[string]string{"response": text, "progress": strings.Join(progress, "\n")} {
				if n := strings.Count(content, password); n != 0 {
					t.Errorf("%s contains the password %d times", channel, n)
				}
			}
			if _, has := res["password"]; has {
				t.Error("response contains a password field")
			}
			ref, _ := res["access_file"].(string)
			files, err := os.ReadDir(filepath.Join(root, "vm-access"))
			if err != nil || len(files) != 1 || ref != "vm-access/"+files[0].Name() {
				t.Fatalf("expected one referenced file: count %d, error %v", len(files), err)
			}
			got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref)))
			if err != nil || string(got) != password {
				t.Fatal("the owner's file does not match the VM request")
			}
			if outcome == "creating" {
				next := res["next_args"].(map[string]any)
				cloud.states = []string{"active"}
				repeat, failed, _ := provisionRunIn(t, ctx, dir, cloud, false, output.ModePlain, time.Minute, next)
				if failed || answerOf(t, repeat)["access_file"] != ref || cloud.creates != 1 {
					t.Fatalf("continuation must return the original file and VM: failed %v, status %v, reason %v, creates %d", failed, answerOf(t, repeat)["status"], answerOf(t, repeat)["reason"], cloud.creates)
				}
			}
		})
	}
}

type vmAccessCloud struct {
	progressCloud
	atFIP        func()
	afterCreate  func()
	rejectFIP    bool
	postStatus   int
	found        bool
	fipOutcome   string
	addressReads int
	readOutcome  string
}

func (c *vmAccessCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	echo := vmResponseMarker + c.createReq.ImageMetadata["linux_password"]
	switch c.readOutcome {
	case "error":
		return nil, &provision.StatusError{Status: 503, Body: echo}
	case "name":
		return &provision.VM{ID: id, Name: echo}, nil
	case "status":
		return &provision.VM{ID: id, Status: echo}, nil
	}
	return c.progressCloud.GetVM(ctx, id)
}

func (c *vmAccessCloud) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	if c.atFIP != nil {
		c.atFIP()
	}
	if c.rejectFIP {
		return nil, &provision.StatusError{Status: 403, Body: "floating IP quota exceeded"}
	}
	if c.fipOutcome == "lost" {
		if c.creates == 0 {
			return nil, &provision.StatusError{Status: 422}
		}
		return nil, &provision.StatusError{Status: 504, Body: vmResponseMarker + c.createReq.ImageMetadata["linux_password"]}
	}
	return c.progressCloud.CreateFloatingIP(ctx, req)
}

func (c *vmAccessCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if c.creates > 0 {
		c.addressReads++
		switch c.fipOutcome {
		case "partial":
			return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.9", State: "available"}, nil
		case "echo":
			if c.addressReads == 1 {
				bad := vmResponseMarker + c.createReq.ImageMetadata["linux_password"]
				return &provision.FloatingIP{ID: bad, IPAddress: bad, State: "in_use"}, nil
			}
		}
	}
	return c.progressCloud.GetFloatingIP(ctx, id)
}

func (c *vmAccessCloud) GetVMDetail(context.Context, string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: c.vmID(), Interfaces: []provision.VMInterface{{ID: "if-1", Primary: true, State: "created"}}}, nil
}

func (c *vmAccessCloud) AttachFloatingIP(context.Context, string, string, string, string) (*provision.FloatingIP, error) {
	return nil, &provision.StatusError{Status: 422, Body: vmResponseMarker + c.createReq.ImageMetadata["linux_password"]}
}

func (c *vmAccessCloud) AddSecurityGroupRule(ctx context.Context, group, project string, rule provision.SGRule) (*provision.SGRule, error) {
	if c.fipOutcome == "echo" {
		rule.ID = vmResponseMarker + c.createReq.ImageMetadata["linux_password"]
		return &rule, nil
	}
	return c.progressCloud.AddSecurityGroupRule(ctx, group, project, rule)
}

const vmResponseMarker = "unexpected response text"

func (c *vmAccessCloud) CreateVM(ctx context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.creates++
	c.createReq = req
	pw := req.ImageMetadata["linux_password"]
	if req.SecretMetadata {
		secretsent.Mark(ctx)
	}
	if c.afterCreate != nil {
		c.afterCreate()
	}
	if c.postStatus != 0 {
		return nil, &provision.StatusError{Status: c.postStatus, Body: vmResponseMarker + pw}
	}
	c.states = []string{vmResponseMarker + pw, "active"}
	return &provision.VM{ID: c.vmID()}, nil
}

func (c *vmAccessCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	if c.found && c.creates > 0 {
		return []*provision.VM{{ID: c.vmID(), Name: c.createReq.Name, CreatedAt: time.Now(), CreationDescription: c.createReq.Description}}, nil
	}
	return nil, nil
}

func TestProvision_AccessFileFollowsTheCreateOutcome(t *testing.T) {
	if !config.VMAccessSupported() {
		t.Skip("local password files require Unix permissions")
	}
	for _, tc := range []struct {
		name                            string
		postStatus                      int
		visible, fipRefused, saveFailed bool
		wantFiles                       int
	}{
		{name: "active", wantFiles: 1},
		{name: "state write failed", saveFailed: true, wantFiles: 1},
		{name: "address refused", fipRefused: true},
		{name: "name conflict", postStatus: 409, visible: true},
		{name: "invalid request", postStatus: 422},
		{name: "timeout before visible", postStatus: 408, wantFiles: 1},
		{name: "gateway failure before visible", postStatus: 504, wantFiles: 1},
		{name: "gateway failure with VM", postStatus: 504, visible: true, wantFiles: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := privateVMConfig(t)
			cloud := &vmAccessCloud{progressCloud: progressCloud{fields: keyImageFields[2:3], id: faultID(0x41)}, postStatus: tc.postStatus, found: tc.visible, rejectFIP: tc.fipRefused}
			r, dir := fastRegistry(t, cloud, provisionCfg)
			fileDir := filepath.Join(root, "vm-access")
			fipCalls := 0
			cloud.atFIP = func() {
				fipCalls++
				files, err := os.ReadDir(fileDir)
				if err != nil || len(files) != 1 {
					t.Fatal("access file missing before first billable request")
				}
			}
			if tc.saveFailed {
				cloud.afterCreate = func() {
					if err := os.WriteFile(state.DefaultPath(dir), []byte("{"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			var progress []string
			ctx := WithProgress(context.Background(), func(line string) { progress = append(progress, line) })
			text, isErr := withTestApproval(r.handlers["provision"])(ctx, map[string]any{"name": "web", "confirmed": true})
			res := answerOf(t, text)
			if fipCalls != 1 || (cloud.creates == 1) != !tc.fipRefused || isErr != (tc.name != "active") {
				t.Fatalf("unexpected exit: FIP requests %d, VM requests %d, status %v, reason %v", fipCalls, cloud.creates, res["status"], res["reason"])
			}
			files, err := os.ReadDir(fileDir)
			if err != nil || len(files) != tc.wantFiles {
				t.Fatalf("files %d, expected %d, error %v", len(files), tc.wantFiles, err)
			}
			knownVM := tc.name == "active" || tc.saveFailed || tc.postStatus == 504 && tc.visible
			if knownVM != (res["vm_id"] == cloud.vmID()) {
				t.Fatal("incorrect VM ID")
			}
			if path, ok := res["access_file"]; ok != (tc.wantFiles == 1) || ok && path != "vm-access/"+files[0].Name() {
				t.Fatal("the access reference must name the file this request retained")
			}
			if tc.wantFiles == 1 {
				note, _ := res["access_file_note"].(string)
				if !strings.Contains(note, "give this path to the person") || !strings.Contains(note, "do not read") {
					t.Errorf("outcome %q returned access_file without handling instruction in access_file_note: %s", tc.name, text)
				}
				if slices.Contains(stringList(res["_untrusted"]), "access_file_note") {
					t.Errorf("outcome %q tainted access_file_note in _untrusted: %s", tc.name, text)
				}
			}
			if tc.fipRefused {
				return
			}
			password := cloud.createReq.ImageMetadata["linux_password"]
			if password == "" || len(progress) == 0 {
				t.Fatal("missing VM request password or progress")
			}
			for channel, content := range map[string]string{"response": text, "progress": strings.Join(progress, "\n")} {
				if strings.Contains(content, password) || strings.Contains(content, vmResponseMarker) {
					t.Errorf("cloud response or password in %s", channel)
				}
			}
			if tc.wantFiles == 1 {
				data, err := os.ReadFile(filepath.Join(fileDir, files[0].Name()))
				if err != nil || string(data) != password {
					t.Fatal("file is not the VM request's password")
				}
			}
		})
	}
}

func TestProvision_PersonalPasswordWaitsForProofOfCreation(t *testing.T) {
	privateVMConfig(t)
	cloud := &vmAccessCloud{progressCloud: progressCloud{fields: keyImageFields[2:3], id: faultID(0x41)}, postStatus: 504}
	r, _ := fastRegistry(t, cloud, provisionCfg)
	ctx := WithVMAccessMode(context.Background(), VMAccessPersonal)
	text, failed := withTestApproval(r.handlers["provision"])(ctx, map[string]any{"name": "web", "confirmed": true, "no_public_ip": true})
	res := answerOf(t, text)
	pw := cloud.createReq.ImageMetadata["linux_password"]
	if !failed || pw == "" || strings.Contains(text, pw) || res["vm_id"] != nil || res["access_file"] != nil || res["password"] != nil {
		t.Fatal("an unconfirmed VM must not publish the one-time password")
	}
}

func TestProvision_ContinuationDiscardsCloudEcho(t *testing.T) {
	if !config.VMAccessSupported() {
		t.Skip("local password files require Unix permissions")
	}
	for _, read := range []string{"error", "error by name", "name", "status"} {
		t.Run(read, func(t *testing.T) {
			privateVMConfig(t)
			cloud := &vmAccessCloud{progressCloud: progressCloud{fields: keyImageFields[2:3], id: faultID(0x41)}}
			r, _ := fastRegistry(t, cloud, provisionCfg)
			args := map[string]any{"name": "web", "confirmed": true, "no_public_ip": true, "wait": false}
			first, failed := withTestApproval(r.handlers["provision"])(context.Background(), args)
			m := answerOf(t, first)
			pw := cloud.createReq.ImageMetadata["linux_password"]
			if failed || pw == "" || m["access_file"] == nil {
				t.Fatal("expected a pending VM with a generated password")
			}
			next := m["next_args"].(map[string]any)
			next["wait"] = false
			cloud.readOutcome = read
			if read == "error by name" {
				cloud.readOutcome = "error"
				delete(next, "vm_id")
			}
			var progress []string
			ctx := WithProgress(context.Background(), func(line string) { progress = append(progress, line) })
			response, failed := withTestApproval(r.handlers["provision"])(ctx, next)
			m = answerOf(t, response)
			for _, content := range []string{response, strings.Join(progress, "\n")} {
				if strings.Contains(content, pw) || strings.Contains(content, vmResponseMarker) {
					t.Fatal("VM lookup exposed prior request metadata")
				}
			}
			switch read {
			case "error", "error by name":
				if !failed || m["reason"] != "API_ERROR" || !strings.Contains(response, cloud.vmID()) || !strings.Contains(response, "503") {
					t.Fatal("VM lookup lost its safe error class, status or VM ID")
				}
			case "name":
				if !failed || m["reason"] != "USAGE" {
					t.Fatal("continued a different VM")
				}
			case "status":
				if failed || m["vm_status"] != "unknown" || m["vm_id"] != cloud.vmID() || len(progress) == 0 {
					t.Fatal("lost the pending VM or progress")
				}
			}
		})
	}
}

const provisionOwnerKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAqpH6CquGwydHHTrIDK/mcZXCUnNqEnugLa3ugpoznp"

func TestProvision_RejectsInvalidOwnerKeyBeforeConsent(t *testing.T) {
	const marker = "invalid-owner-key-fixture"
	for _, mode := range []VMAccessMode{VMAccessHTTP, VMAccessLocal, VMAccessPersonal} {
		for name, key := range map[string]string{
			"malformed":             "ssh-ed25519 " + marker,
			"two lines":             provisionOwnerKey + "\n" + marker,
			"unclosed option quote": `"unclosed ` + provisionOwnerKey + " " + marker,
			"dsa with options":      "restrict " + testValidDSAKey(marker),
		} {
			for _, confirmed := range []bool{false, true} {
				t.Run(fmt.Sprintf("%v/%s/confirmed=%t", mode, name, confirmed), func(t *testing.T) {
					privateVMConfig(t)
					cloud := &vmAccessCloud{progressCloud: progressCloud{fields: keyImageFields}}
					cloud.atFIP = func() { t.Fatal("invalid key reached a floating IP reservation") }
					r, _ := fastRegistry(t, cloud, provisionCfg)
					args := map[string]any{"name": "web", "confirmed": confirmed, "image_metadata": map[string]any{"public_key": key}}
					text, failed := withTestApproval(r.handlers["provision"])(WithVMAccessMode(context.Background(), mode), args)
					res := answerOf(t, text)
					hint, _ := res["hint"].(string)
					if !failed || res["reason"] != "CONFIG_INVALID" || !strings.Contains(hint, "OpenSSH") || cloud.creates != 0 || strings.Contains(text, marker) {
						t.Fatalf("invalid key: refused %t, reason %v, creates %d", failed, res["reason"], cloud.creates)
					}
				})
			}
		}
		t.Run(fmt.Sprintf("%v/modern_with_restrict_option", mode), func(t *testing.T) {
			privateVMConfig(t)
			cloud := &vmAccessCloud{progressCloud: progressCloud{fields: keyImageFields}}
			r, _ := fastRegistry(t, cloud, provisionCfg)
			key := "restrict " + provisionOwnerKey + " " + marker
			args := map[string]any{"name": "web", "confirmed": false, "image_metadata": map[string]any{"public_key": key}}
			text, failed := withTestApproval(r.handlers["provision"])(WithVMAccessMode(context.Background(), mode), args)
			res := answerOf(t, text)
			if !failed || res["status"] != "confirmation_required" || cloud.creates != 0 {
				t.Fatalf("modern key with restrict option: refused %t, status %v, reason %v, creates %d", failed, res["status"], res["reason"], cloud.creates)
			}
		})
	}
}

func TestProvision_AccessMethodsBeforeConsent(t *testing.T) {
	for _, tc := range []struct {
		mode                                     VMAccessMode
		private, key, password, noFields, reject bool
	}{
		{mode: VMAccessHTTP, reject: true},
		{mode: VMAccessHTTP, private: true, key: true},
		{mode: VMAccessHTTP, password: true},
		{mode: VMAccessLocal},
		{mode: VMAccessLocal, private: true, key: true},
		{mode: VMAccessLocal, noFields: true, reject: true},
	} {
		for _, confirmed := range []bool{false, true} {
			t.Run(fmt.Sprintf("%+v/confirmed=%t", tc, confirmed), func(t *testing.T) {
				root := privateVMConfig(t)
				fields := keyImageFields
				if tc.noFields {
					fields = []provision.ImageMetadataField{}
				}
				cloud := &vmAccessCloud{progressCloud: progressCloud{fields: fields, id: faultID(0x41)}}
				fipCalls := 0
				cloud.atFIP = func() { fipCalls++ }
				r, _ := fastRegistry(t, cloud, provisionCfg)
				meta := map[string]any{}
				if tc.key {
					meta["public_key"] = provisionOwnerKey + " caller\n"
				}
				if tc.password {
					meta["linux_password"] = "custom-fixture-password"
				}
				args := map[string]any{"name": "web", "confirmed": confirmed, "no_public_ip": tc.private, "image_metadata": meta}
				text, failed := withTestApproval(r.handlers["provision"])(WithVMAccessMode(context.Background(), tc.mode), args)
				res := answerOf(t, text)
				if tc.reject {
					if !failed || res["reason"] != "CONFIG_INVALID" || fipCalls != 0 || cloud.creates != 0 {
						t.Fatal("unusable image login must refuse before consent or a charge")
					}
				} else if !confirmed {
					if res["status"] != "confirmation_required" || fipCalls != 0 || cloud.creates != 0 {
						t.Fatal("preview changed the cloud or skipped consent")
					}
				} else if failed || res["status"] != "ok" || cloud.creates != 1 {
					t.Fatalf("expected a new VM, reason %v", res["reason"])
				}
				if confirmed && !tc.reject {
					pw := cloud.createReq.ImageMetadata["linux_password"]
					if pw == "" || strings.Contains(text, pw) || res["password"] != nil || res["access_file"] != nil {
						t.Fatal("SSH or the supplied password did not protect the boot password")
					}
					if tc.key && cloud.createReq.ImageMetadata["public_key"] != provisionOwnerKey+" caller" {
						t.Fatal("caller key missing from request")
					}
				}
				if _, err := os.Stat(filepath.Join(root, "vm-access")); !errors.Is(err, os.ErrNotExist) {
					t.Fatal("unexpected access directory")
				}
			})
		}
	}
}

func TestProvision_NetworkResponsesKeepTheOwnerFile(t *testing.T) {
	if !config.VMAccessSupported() {
		t.Skip("local password files require Unix permissions")
	}
	for _, outcome := range []string{"partial", "lost", "echo"} {
		t.Run(outcome, func(t *testing.T) {
			root := privateVMConfig(t)
			cloud := &vmAccessCloud{progressCloud: progressCloud{fields: keyImageFields[2:3], id: faultID(0x41)}, fipOutcome: outcome}
			r, dir := fastRegistry(t, cloud, provisionCfg)
			var progress []string
			ctx := WithProgress(context.Background(), func(line string) { progress = append(progress, line) })
			text, failed := withTestApproval(r.handlers["provision"])(ctx, map[string]any{"name": "web", "confirmed": true, "ports": []any{"80"}})
			res := answerOf(t, text)
			if cloud.creates != 1 || failed != (outcome != "echo") || res["vm_id"] != cloud.vmID() || len(progress) == 0 {
				t.Fatalf("unexpected result on %s: reason %v, status %v", outcome, res["reason"], res["status"])
			}
			ref, _ := res["access_file"].(string)
			data, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(ref)))
			pw := cloud.createReq.ImageMetadata["linux_password"]
			if pw == "" || err != nil || string(data) != pw {
				t.Fatal("incorrect owner file")
			}
			disk, err := os.ReadFile(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			for ch, content := range map[string]string{"response": text, "progress": strings.Join(progress, "\n"), "state": string(disk)} {
				if strings.Contains(content, pw) || strings.Contains(content, vmResponseMarker) {
					t.Errorf("network response echoed sensitive input into %s", ch)
				}
			}
		})
	}
}
