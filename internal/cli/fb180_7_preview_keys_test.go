// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/pricing"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// fb180UserKey is the key of .evo/user_authorized_keys in the test: a public
// key made for it, of no one.
const fb180UserKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAqpH6CquGwydHHTrIDK/mcZXCUnNqEnugLa3ugpoznp parity@example.test"

// Audit Fable 1.8, FB180-7 (2): the keys of the user deploy_apply appends
// are in the preview of the tool and in the human preview of the command
// alike (axis 4, С2). The world of parity has no user keys: a consented
// apply there would SSH to its VM to append them, and the world waits for
// no production interval (CLAUDE.md §5); this preview is checked here,
// under --dry-run, which creates nothing.
func TestDeployApply_HumanPreviewShowsTheUserKeys(t *testing.T) {
	w, _ := withJSONWorld(t)
	keys := filepath.Join(config.DataDir(w.dir), "user_authorized_keys")
	if err := os.MkdirAll(filepath.Dir(keys), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keys, []byte(fb180UserKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	plan, _ := newRegistry().Lookup("deploy_plan")
	text, isErr := plan.Handler(context.Background(), map[string]any{})
	id, _ := parseObject(text)["plan_id"].(string)
	if isErr || id == "" {
		t.Fatalf("deploy_plan: %s", text)
	}
	pub, _, _, _, err := ssh.ParseAuthorizedKey([]byte(fb180UserKey))
	if err != nil {
		t.Fatal(err)
	}
	fp := ssh.FingerprintSHA256(pub)
	for _, json := range []bool{true, false} {
		args := []string{"--dry-run", "deploy", "apply", id}
		if json {
			args = append([]string{"--json"}, args...)
		}
		code, out, errOut := runCLI(t, "", args...)
		if code != 0 || !strings.Contains(out+errOut, fp) || !strings.Contains(out+errOut, "parity@example.test") {
			t.Errorf("evo %s: exit %d, want 0 and the user's key %s in the preview\n%.600s\n%.600s", strings.Join(args, " "), code, fp, out, errOut)
		}
	}
}

func makeTestAuthorizedKey(t *testing.T, comment string) (line, fp string) {
	t.Helper()
	pubRaw, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	pub, err := ssh.NewPublicKey(pubRaw)
	if err != nil {
		t.Fatal(err)
	}
	line = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(pub))) + " " + comment
	return line, ssh.FingerprintSHA256(pub)
}

// Continuation preview of deploy apply with two pre-approved user SSH
// keys must show project_id, vm_id, both concrete user keys (safely formatted),
// created resources, and floating IP price across CLI RU, CLI EN, CLI --json,
// and MCP alike.
func TestDeployApply_ContinuationPreviewParity_ProjectAndUserKeys(t *testing.T) {
	prevLang := i18n.Lang()
	prevWait := deployplan.SSHPortWait
	prevDial := deployplan.DialSSH
	deployplan.SSHPortWait = time.Millisecond
	deployplan.DialSSH = func(context.Context, string, time.Duration) error { return nil }
	t.Cleanup(func() {
		i18n.SetLang(prevLang)
		deployplan.SSHPortWait = prevWait
		deployplan.DialSSH = prevDial
	})

	const (
		vmUUID  = "00000000-0000-4000-8000-00000000f602"
		fipUUID = "00000000-0000-4000-8000-00000000f603"
		ifaceID = "00000000-0000-4000-8000-00000000f604"
	)

	key1Line, fp1 := makeTestAuthorizedKey(t, "alice@example.test")
	key2Line, fp2 := makeTestAuthorizedKey(t, "bob@example.test")
	fipPriceStr := fmt.Sprintf("%.2f", pricing.FloatingIPMonthlyRub())

	for _, tc := range []struct {
		name        string
		recordedFIP string
		wantCreates []any
		wantPrice   bool
	}{
		{
			name:        "may_create_floating_ip",
			recordedFIP: "",
			wantCreates: []any{"floating_ip"},
			wantPrice:   true,
		},
		{
			name:        "recorded_fip_no_new_resource",
			recordedFIP: fipUUID,
			wantCreates: []any{},
			wantPrice:   false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := withJSONWorld(t)
			keysPath := filepath.Join(config.DataDir(w.dir), "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(keysPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keysPath, []byte(key1Line+"\n"+key2Line+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}

			// Plan with the two approved user keys using the fixture world.
			i18n.SetLang(i18n.EN)
			planTool, _ := newRegistry().Lookup("deploy_plan")
			planText, planErr := planTool.Handler(context.Background(), map[string]any{"name": "web-cont"})
			planID, _ := parseObject(planText)["plan_id"].(string)
			if planErr || planID == "" {
				t.Fatalf("deploy_plan failed: isErr=%v %s", planErr, planText)
			}

			unwrapJSONWorldCloud(t)
			var mu sync.Mutex
			created := false
			vmDesc := ""
			world := w.rt.extra
			w.rt.extra = func(r *http.Request) (*http.Response, error) {
				if r.URL.Host == "compute.api.cloud.ru" {
					switch {
					case r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
						body, _ := io.ReadAll(r.Body)
						var req struct {
							Description string `json:"description"`
						}
						_ = json.Unmarshal(body, &req)
						mu.Lock()
						created = true
						vmDesc = req.Description
						mu.Unlock()
						return consentJSON(http.StatusCreated, `[{"id":"`+vmUUID+`","name":"web-cont","state":"creating"}]`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms":
						mu.Lock()
						has := created
						desc := vmDesc
						mu.Unlock()
						if !has {
							return consentJSON(http.StatusOK, `{"total":0,"items":[]}`), nil
						}
						return consentJSON(http.StatusOK, `{"total":1,"items":[{"id":"`+vmUUID+`","name":"web-cont","state":"running","description":`+strconv.Quote(desc)+`,"availability_zone":{"id":"`+pvZone+`"}}]}`), nil
					case r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+vmUUID:
						mu.Lock()
						desc := vmDesc
						mu.Unlock()
						return consentJSON(http.StatusOK, `{"id":"`+vmUUID+`","name":"web-cont","state":"running","description":`+strconv.Quote(desc)+`,"availability_zone":{"id":"`+pvZone+`"},"interfaces":[{"id":"`+ifaceID+`","primary":true,"state":"created"}]}`), nil
					}
				}
				return world(r)
			}

			// Start creation with wait=false so the plan binds to the existing VM.
			srv := parityServers(t).stdio
			step1Raw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": true, "wait": false})
			step1Reply, _ := roDecode(t, step1Raw)
			if step1Reply.isErr || parseObject(step1Reply.text)["status"] != "creating" {
				t.Fatalf("step 1 deploy_apply failed: isErr=%v %s", step1Reply.isErr, step1Reply.text)
			}
			if tc.recordedFIP != "" {
				sf, err := state.Read(state.DefaultPath(w.dir))
				if err != nil {
					t.Fatal(err)
				}
				rec := sf.FindDeployment(vmUUID)
				if rec == nil {
					t.Fatalf("missing deployment record for %s", vmUUID)
				}
				rec.FloatingIPID = tc.recordedFIP
				sf.UpsertDeployment(*rec)
				if err := state.Write(state.DefaultPath(w.dir), sf); err != nil {
					t.Fatal(err)
				}
			}

			// 1. MCP preview.
			mcpRaw := stdioRaw(t, srv, "deploy_apply", map[string]any{"plan_id": planID, "confirmed": false})
			mcpReply, _ := roDecode(t, mcpRaw)
			mcpPrev := parseObject(mcpReply.text)
			if mcpPrev["status"] != "confirmation_required" || mcpPrev["continue_existing_vm"] != true {
				t.Fatalf("MCP continuation preview unexpected: isErr=%v %s", mcpReply.isErr, mcpReply.text)
			}
			if mcpPrev["project_id"] != pvProject || mcpPrev["vm_id"] != vmUUID {
				t.Fatalf("MCP preview project_id/vm_id mismatch: %v", mcpPrev)
			}
			mcpKeys, _ := mcpPrev["user_ssh_public_keys"].([]any)
			if len(mcpKeys) != 2 {
				t.Fatalf("MCP preview user_ssh_public_keys = %v, want 2 keys", mcpPrev["user_ssh_public_keys"])
			}
			mcpKeyStr := fmt.Sprint(mcpKeys)
			for _, want := range []string{fp1, `"alice@example.test"`, fp2, `"bob@example.test"`} {
				if !strings.Contains(mcpKeyStr, want) {
					t.Fatalf("MCP preview user_ssh_public_keys missing %q: %v", want, mcpKeys)
				}
			}
			if !reflect.DeepEqual(mcpPrev["creates"], tc.wantCreates) {
				t.Fatalf("MCP preview creates = %#v, want %#v", mcpPrev["creates"], tc.wantCreates)
			}
			if tc.wantPrice {
				if mcpPrev["floating_ip_monthly_rub"] != pricing.FloatingIPMonthlyRub() {
					t.Fatalf("MCP preview floating_ip_monthly_rub = %v, want %v", mcpPrev["floating_ip_monthly_rub"], pricing.FloatingIPMonthlyRub())
				}
			} else if _, hasPrice := mcpPrev["floating_ip_monthly_rub"]; hasPrice {
				t.Fatalf("MCP preview should not include floating_ip_monthly_rub when creates is empty: %v", mcpPrev)
			}

			// 2. CLI --json preview.
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			newProcess()
			code, outJSON, errJSON := runCLI(t, "", "--json", "--dry-run", "deploy", "apply", planID)
			if code != 0 {
				t.Fatalf("CLI --json --dry-run exit=%d stdout=%q stderr=%q", code, outJSON, errJSON)
			}
			var jsonEnv struct {
				Status  string `json:"status"`
				Preview struct {
					Details map[string]any `json:"details"`
				} `json:"preview"`
			}
			if err := json.Unmarshal([]byte(outJSON), &jsonEnv); err != nil {
				t.Fatalf("invalid CLI --json output: %v\n%s", err, outJSON)
			}
			if jsonEnv.Status != "dry_run" || jsonEnv.Preview.Details["continue_existing_vm"] != true {
				t.Fatalf("CLI --json preview envelope unexpected: %s", outJSON)
			}
			det := jsonEnv.Preview.Details
			for _, field := range []string{"project_id", "vm_id", "user_ssh_public_keys", "creates", "floating_ip_monthly_rub"} {
				if !reflect.DeepEqual(det[field], mcpPrev[field]) {
					t.Fatalf("CLI --json vs MCP mismatch on %s: cli=%#v mcp=%#v", field, det[field], mcpPrev[field])
				}
			}

			// 3. CLI EN human preview.
			t.Setenv("EVO_LANG", i18n.EN)
			i18n.SetLang(i18n.EN)
			newProcess()
			code, outEN, errEN := runCLI(t, "", "--dry-run", "deploy", "apply", planID)
			if code != 0 {
				t.Fatalf("CLI EN --dry-run exit=%d stdout=%q stderr=%q", code, outEN, errEN)
			}
			textEN := outEN + "\n" + errEN
			wantEN := []string{
				"project: " + pvProject,
				"vm_id: " + vmUUID,
				"user SSH keys:",
				fp1, `"alice@example.test"`,
				fp2, `"bob@example.test"`,
				"no new VM is created",
			}
			if tc.wantPrice {
				wantEN = append(wantEN, fipPriceStr)
			} else {
				wantEN = append(wantEN, "floating_ip_id: "+tc.recordedFIP)
			}
			for _, tok := range wantEN {
				if !strings.Contains(textEN, tok) {
					t.Errorf("CLI EN continuation preview missing %q:\n%s", tok, textEN)
				}
			}
			if !tc.wantPrice && strings.Contains(textEN, fipPriceStr) {
				t.Errorf("CLI EN continuation preview unexpectedly mentions FIP price when creates is empty:\n%s", textEN)
			}

			// 4. CLI RU human preview.
			t.Setenv("EVO_LANG", i18n.RU)
			i18n.SetLang(i18n.RU)
			newProcess()
			code, outRU, errRU := runCLI(t, "", "--dry-run", "deploy", "apply", planID)
			if code != 0 {
				t.Fatalf("CLI RU --dry-run exit=%d stdout=%q stderr=%q", code, outRU, errRU)
			}
			textRU := outRU + "\n" + errRU
			wantRU := []string{
				"проект: " + pvProject,
				"vm_id: " + vmUUID,
				"ключи SSH пользователя:",
				fp1, `"alice@example.test"`,
				fp2, `"bob@example.test"`,
				"новая ВМ не создаётся",
			}
			if tc.wantPrice {
				wantRU = append(wantRU, fipPriceStr)
			} else {
				wantRU = append(wantRU, "floating_ip_id: "+tc.recordedFIP)
			}
			for _, tok := range wantRU {
				if !strings.Contains(textRU, tok) {
					t.Errorf("CLI RU continuation preview missing %q:\n%s", tok, textRU)
				}
			}
			if !tc.wantPrice && strings.Contains(textRU, fipPriceStr) {
				t.Errorf("CLI RU continuation preview unexpectedly mentions FIP price when creates is empty:\n%s", textRU)
			}
		})
	}
}
