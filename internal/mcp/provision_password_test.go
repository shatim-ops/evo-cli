// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// provisionCloud is what one provision with a boot floating IP reads and
// makes; it records the create request.
type provisionCloud struct {
	provision.CloudAPI
	mu         sync.Mutex
	req        provision.CreateVMRequest
	vmCreates  int
	fipCreates int
}

func (*provisionCloud) SetToken(string) {}

// ListDiskTypes: the plan prices the preview before the question (D35);
// the price is not this fake's concern.
func (*provisionCloud) ListDiskTypes(context.Context, string) ([]*provision.DiskType, error) {
	return nil, errors.New("no disk types in this fake")
}
func (*provisionCloud) ListAvailabilityZones(context.Context) ([]*provision.AvailabilityZone, error) {
	return nil, nil
}
func (*provisionCloud) ListFlavors(context.Context) ([]*provision.Flavor, error) {
	return []*provision.Flavor{{ID: "00000000-0000-4000-8000-0000000000f1", Name: "lowcost10-1-1", VCPUs: 1, RAMGB: 1, Share: "1:10", GPU: new(int), Type: &provision.FlavorType{}}}, nil
}
func (*provisionCloud) GetImage(context.Context, string) (*provision.ImageDetail, error) {
	return &provision.ImageDetail{ID: "00000000-0000-4000-8000-0000000000a1", Name: "Ubuntu-24.04", Public: true, Type: provision.ImageTypePublic, MetadataFields: []provision.ImageMetadataField{
		{Name: "name", FieldType: "linux_login", DefaultValue: "user1", MandatoryGroup: "name"},
		{Name: "public_key", FieldType: "public_key", MandatoryGroup: "authentication"},
		{Name: "linux_password", FieldType: "linux_password", MandatoryGroup: "authentication", Sensitive: true},
	}}, nil
}
func (*provisionCloud) ListImages(context.Context, ...provision.ImageFilter) ([]*provision.Image, error) {
	return []*provision.Image{{ID: "00000000-0000-4000-8000-0000000000a1", Name: "Ubuntu-24.04"}}, nil
}
func (*provisionCloud) ListImagesInProject(context.Context, string) ([]*provision.Image, error) {
	return nil, nil
}
func (*provisionCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return []*provision.Subnet{{ID: "00000000-0000-4000-8000-0000000000b1", Name: "default"}}, nil
}
func (*provisionCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{ID: "00000000-0000-4000-8000-0000000000c1", Name: "default", Default: true}}, nil
}
func (*provisionCloud) ListSecurityGroupRules(context.Context, string) ([]*provision.SGRule, error) {
	return nil, nil
}
func (*provisionCloud) ListVMsInProject(context.Context, string) ([]*provision.VM, error) {
	return nil, nil
}
func (*provisionCloud) GetVMDetail(_ context.Context, id string) (*provision.VMDetail, error) {
	return &provision.VMDetail{ID: id}, nil
}
func (c *provisionCloud) CreateFloatingIP(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	c.mu.Lock()
	c.fipCreates++
	c.mu.Unlock()
	return &provision.FloatingIP{ID: "00000000-0000-4000-8000-0000000000d1", IPAddress: "203.0.113.21", State: "available"}, nil
}
func (*provisionCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return nil, nil
}
func (*provisionCloud) GetFloatingIP(context.Context, string) (*provision.FloatingIP, error) {
	return &provision.FloatingIP{
		ID:        "00000000-0000-4000-8000-0000000000d1",
		IPAddress: "203.0.113.21",
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"00000000-0000-4000-8000-0000000000e1"}`),
	}, nil
}
func (c *provisionCloud) CreateVM(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
	c.mu.Lock()
	c.req = req
	c.vmCreates++
	c.mu.Unlock()
	return &provision.VM{ID: "00000000-0000-4000-8000-0000000000e1", Status: "creating"}, nil
}
func (*provisionCloud) GetVM(_ context.Context, id string) (*provision.VM, error) {
	return &provision.VM{ID: id, Status: "active"}, nil
}

func (c *provisionCloud) password() string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.req.ImageMetadata["linux_password"]
}

// provisionServer is an MCP server whose provision runs on cloud in a
// project directory of its own.
func provisionServer(t *testing.T, cloud provision.CloudAPI) *Server {
	t.Helper()
	return provisionServerAt(t.TempDir(), cloud)
}

func provisionServerAt(dir string, cloud provision.CloudAPI) *Server {
	s := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config:    config.Config{ProjectID: "00000000-0000-4000-8000-000000000001", Region: "00000000-0000-4000-8000-000000000002", ImageID: "00000000-0000-4000-8000-0000000000a1", KeyID: "k", Secret: "s"},
			Auth:      breakToken{},
			Cloud:     cloud,
			Printer:   output.NewWithWriter(&buf, output.ModeText, false),
			StateDir:  dir,
			SSHKeyPEM: []byte("fake-key"),
			SSHPubKey: "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITest test@test",
			Timings:   engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: time.Minute, VMProgressInterval: time.Hour, FIPPollInterval: time.Millisecond},
		}, nil
	}, "test")
	s.SetStateDir(dir)
	return s
}

const provisionOwnerKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAqpH6CquGwydHHTrIDK/mcZXCUnNqEnugLa3ugpoznp"

// H17 requires a usable login for the owner over HTTP, independently of H7.
func TestSec_ProvisionPasswordMaskedOverHTTP(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		http, export, ownerKey, private bool
	}{
		{name: "stdio with local key"},
		{name: "stdio private VM", private: true},
		{name: "HTTP with owner key", http: true, ownerKey: true},
		{name: "HTTP with owner key and export", http: true, export: true, ownerKey: true},
		{name: "HTTP with server key", http: true},
		{name: "HTTP with server key and export", http: true, export: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(config.EnvConfigDir, filepath.Join(t.TempDir(), "evo"))
			cloud := &provisionCloud{}
			s := provisionServer(t, cloud)
			if tc.http {
				s.restrictForHTTP(tc.export)
			}
			args := map[string]any{"name": "web", "confirmed": true, "no_public_ip": tc.private}
			if tc.ownerKey {
				args["image_metadata"] = map[string]any{"public_key": provisionOwnerKey}
			}
			if !tc.http || tc.ownerKey {
				delete(args, "confirmed")
				preview, _, _ := callMCPTool(t, s, "provision", args)
				args["preview_id"] = preview["preview_id"]
				args["confirmed"] = true
			}
			params, err := json.Marshal(map[string]any{"name": "provision", "arguments": args, "_meta": map[string]string{"progressToken": "vm"}})
			if err != nil {
				t.Fatal(err)
			}
			var progress []string
			ctx := withNotifier(context.Background(), func(n any) {
				progress = append(progress, n.(rpcNotification).Params.(map[string]any)["message"].(string))
			})
			// A local caller's context may carry a personal login into the server.
			reply := s.handleToolCall(tools.WithVMAccessMode(ctx, tools.VMAccessPersonal), &rpcRequest{ID: json.RawMessage("1"), Params: params})
			result := reply.Result.(map[string]any)
			text := result["content"].([]map[string]any)[0]["text"].(string)
			var m map[string]any
			if err := json.Unmarshal([]byte(text), &m); err != nil {
				t.Fatal(err)
			}
			refusal := tc.http && !tc.ownerKey || tc.private && runtime.GOOS == "windows"
			files, globErr := filepath.Glob(filepath.Join(config.Dir(), "vm-access", "*.txt"))
			wantFiles := 0
			if tc.private && !refusal {
				wantFiles = 1
			}
			if globErr != nil || len(files) != wantFiles {
				t.Fatalf("access files: got %d, want %d", len(files), wantFiles)
			}
			if refusal {
				if result["isError"] != true || m["reason"] != "CONFIG_INVALID" || cloud.vmCreates != 0 || cloud.fipCreates != 0 {
					t.Fatal("remote or unsupported access did not fail before the first billable write")
				}
				return
			}
			if result["isError"] != false || cloud.vmCreates != 1 || m["vm_id"] != "00000000-0000-4000-8000-0000000000e1" || len(progress) == 0 {
				t.Fatalf("missing VM or progress: reason=%v", m["reason"])
			}
			pw := cloud.password()
			if pw == "" {
				t.Fatal("missing password in VM request")
			}
			if _, ok := m["password"]; ok {
				t.Error("password field in result")
			}
			wire, err := json.Marshal(reply)
			if err != nil {
				t.Fatal(err)
			}
			for name, channel := range map[string]string{"result": text, "wire": string(wire), "progress": strings.Join(progress, "\n")} {
				if strings.Contains(channel, pw) {
					t.Errorf("%s contains the generated password", name)
				}
			}
			if tc.private {
				ref, _ := m["access_file"].(string)
				if filepath.ToSlash(filepath.Join("vm-access", filepath.Base(files[0]))) != ref {
					t.Fatal("access_file does not identify the file created for this VM")
				}
				b, err := os.ReadFile(files[0])
				if err != nil || string(b) != pw {
					t.Fatal("file does not match the VM request")
				}
			} else if _, ok := m["access_file"]; ok {
				t.Error("unexpected access file for SSH access")
			}
			if tc.ownerKey {
				if cloud.req.ImageMetadata["public_key"] != provisionOwnerKey {
					t.Error("VM did not receive owner's key")
				}
				msg, _ := m["message"].(string)
				if !strings.Contains(msg, "SSH: ssh user1@203.0.113.21") || strings.Contains(msg, provisionOwnerKey) {
					t.Error("missing owner SSH command or public key in result")
				}
			} else if !tc.private {
				if ssh, _ := m["ssh"].(string); !strings.HasPrefix(ssh, "ssh -i ") || !strings.HasSuffix(ssh, " user1@203.0.113.21") {
					t.Error("missing SSH command for local key")
				}
			}
		})
	}
}

// Only ordinary HTTP masks a credential returned by the tool handler.
func TestSec_ProvisionTransportPasswordMask(t *testing.T) {
	for _, tc := range []struct {
		name         string
		http, export bool
	}{
		{"stdio", false, false}, {"HTTP", true, false}, {"HTTP export", true, true},
	} {
		t.Run("transport mask "+tc.name, func(t *testing.T) {
			s := newTestServer(t)
			const credential = "generated-transport-fixture"
			fakeResult(s, "provision", `{"password":"`+credential+`","ssh":"ssh example"}`)
			if tc.http {
				s.restrictForHTTP(tc.export)
			}
			text, failed := call(s, "provision", map[string]any{})
			var m map[string]any
			if failed || json.Unmarshal([]byte(text), &m) != nil || m["ssh"] != "ssh example" {
				t.Fatal("missing SSH information or response")
			}
			if tc.http && !tc.export {
				if got := redactedOf(t, text); len(got) != 1 || got[0] != "password" || m["password"] != redacted || strings.Contains(text, credential) {
					t.Fatal("credential was not masked and listed")
				}
			} else if m["password"] != credential || m[redactedField] != nil {
				t.Error("unexpected transport mask")
			}
		})
	}
}
