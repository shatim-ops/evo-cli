// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func TestDoctorRecoversVMCreation(t *testing.T) {
	if os.Getenv(creatingChildEnv) == "1" {
		runVMCreateWaitingChild(t)
		return
	}
	const name = "test\nvm"
	const first = "other\nid"
	const second = "my-id"
	for _, tc := range []struct {
		test, lang, target, recorded string
		json, killDuringWait         bool
		list                         []string
		wantID, message              string
	}{
		{test: "ambiguous in Russian", lang: "ru", list: []string{first, second}, message: "неоднозначно"},
		{test: "ambiguous in English", lang: "en", list: []string{first, second}, message: "ambiguous"},
		{test: "ambiguous in JSON", lang: "ru", json: true, list: []string{first, second}, message: "ambiguous"},
		{test: "unique name with image target", lang: "en", target: "image_id=boot", list: []string{second}, wantID: second},
		{test: "newline ID rejected on name-only", lang: "en", target: "image_id=boot", list: []string{first}, wantID: "", message: strconv.Quote(name)},
		{test: "continued by VM ID", lang: "en", target: "vm_id=" + second, list: []string{first, second}, wantID: second},
		{test: "interrupted after VM ID", lang: "en", recorded: second, list: []string{first, second}, wantID: second},
		{test: "killed during create", lang: "ru", json: true, killDuringWait: true, recorded: killedVMID,
			list: []string{"dddddddd-4444-4444-8444-444444444444"}, message: strconv.Quote(killedVMID)},
		{test: "missing recorded VM", lang: "en", recorded: second, list: []string{first}, message: second},
	} {
		t.Run(tc.test, func(t *testing.T) {
			setupCLI(t)
			saveProfile(t, "default", pvProject)
			t.Setenv("EVO_NO_UPDATE_CHECK", "1")
			t.Setenv("EVO_LANG", tc.lang)
			defer i18n.SetLang(i18n.Lang())
			i18n.SetLang(tc.lang)

			cloudName := name
			if tc.killDuringWait {
				cloudName = "qa-known"
			}
			reads := 0
			base := httpretry.DefaultBase
			httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.URL.Hostname() == "127.0.0.1" {
					return base.RoundTrip(r)
				}
				if r.Method != http.MethodGet || r.URL.Hostname() != "compute.api.cloud.ru" ||
					r.URL.Path != "/api/v1/vms" || r.URL.Query().Get("project_id") != pvProject {
					t.Errorf("unexpected cloud request: %s %s", r.Method, r.URL)
					return nil, fmt.Errorf("unexpected cloud request")
				}
				// Return one VM per page, including a namesake on the next page.
				offset := r.URL.Query().Get("offset")
				if reads >= len(tc.list) || reads > 0 && offset != strconv.Itoa(reads) {
					return nil, fmt.Errorf("unexpected VM list offset %q on read %d", offset, reads+1)
				}
				items := []map[string]string{{"id": tc.list[reads], "name": cloudName, "state": "running"}}
				body, err := json.Marshal(map[string]any{"items": items, "total": len(tc.list)})
				if err != nil {
					return nil, err
				}
				reads++
				return contractRT{status: http.StatusOK, body: string(body)}.RoundTrip(r)
			})
			t.Cleanup(func() { httpretry.DefaultBase = base })

			dir := intent.Dir(".")
			var in intent.Intent
			if tc.killDuringWait {
				in = killVMCreateWhilePolling(t, dir)
			} else {
				var err error
				in, err = intent.Open(dir, intent.Intent{Tool: "provision", Name: name, Target: tc.target, ProjectID: pvProject})
				if err != nil {
					t.Fatal(err)
				}
				intent.End(in, history.Outcome{Kind: "VM", ResourceID: tc.recorded})
			}
			args := []string{"doctor"}
			if tc.json {
				args = append(args, "--json")
			}
			code, out, stderr := runCLI(t, "", args...)
			if code != 0 || reads != len(tc.list) {
				t.Fatalf("doctor exit %d, VM list reads %d\n%s%s", code, reads, out, stderr)
			}
			var detail string
			if tc.json {
				var answer struct {
					Checks []struct {
						Name, Status, Detail string
						Untrusted            []string `json:"_untrusted"`
					}
				}
				if err := json.Unmarshal([]byte(out), &answer); err != nil {
					t.Fatal(err)
				}
				for _, c := range answer.Checks {
					if c.Name == "pending operation" {
						if c.Status != "warn" || !slices.Contains(c.Untrusted, "detail") {
							t.Errorf("pending check: status %q, _untrusted %v", c.Status, c.Untrusted)
						}
						detail = c.Detail
					}
				}
			} else {
				for line := range strings.SplitSeq(out, "\n") {
					if strings.Contains(line, i18n.T("pending operation", "незавершённая операция")) {
						detail = line
						break
					}
				}
			}
			if detail == "" || !strings.Contains(detail, tc.message) || strings.Contains(out, name) || strings.Contains(detail, first) {
				t.Errorf("unexpected recovery message: %q", detail)
			}
			if tc.wantID == "" && tc.recorded == "" && len(tc.list) > 1 {
				for _, value := range []string{name, first, second} {
					if !strings.Contains(detail, strconv.Quote(value)) {
						t.Errorf("missing quoted %q in %q", value, detail)
					}
				}
				for _, closed := range []string{"found", "the record is closed", "запись закрыта"} {
					if strings.Contains(detail, closed) {
						t.Errorf("ambiguous create reported as closed: %q", detail)
					}
				}
			}
			left := intent.Pending(dir)
			if tc.wantID == "" {
				if len(left) != 1 || left[0].ID != in.ID {
					t.Errorf("expected open intent %s, got %+v", in.ID, left)
				}
			} else if len(left) != 0 || !strings.Contains(detail, strconv.Quote(tc.wantID)) {
				t.Errorf("expected recovery of %q, pending %+v, output %q", tc.wantID, left, detail)
			}
			j, err := history.ReadAll(history.DirOf(dir), nil)
			if err != nil {
				t.Fatal(err)
			}
			var found []string
			for _, l := range j.Lines {
				if l.IntentID == in.ID && l.Outcome == history.Found {
					found = append(found, l.ResourceID)
				}
			}
			if tc.wantID == "" && len(found) != 0 || tc.wantID != "" && !slices.Equal(found, []string{tc.wantID}) {
				t.Errorf("found IDs in journal: %q, expected %q", found, tc.wantID)
			}
		})
	}
}

const killedVMID = "cccccccc-3333-4333-8333-333333333333"
const creatingChildEnv = "EVO_TEST_VM_CREATE_WAIT_CHILD"

func runVMCreateWaitingChild(t *testing.T) {
	t.Helper()
	const creating = `{"id":"` + killedVMID + `","name":"qa-known","state":"creating"}`
	created, polled := false, false
	transport := roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case !created && r.Method == http.MethodPost && r.URL.Path == "/api/v1.1/vms":
			var specs []provision.CreateVMRequest
			if err := json.NewDecoder(r.Body).Decode(&specs); err != nil || len(specs) != 1 || specs[0].Name != "qa-known" {
				return nil, fmt.Errorf("unexpected VM create request")
			}
			created = true
			return contractRT{status: http.StatusCreated, body: "[" + creating + "]"}.RoundTrip(r)
		case created && r.Method == http.MethodGet && r.URL.Path == "/api/v1/vms/"+killedVMID:
			if polled {
				fmt.Fprintln(os.Stdout, "polling")
				<-r.Context().Done()
				return nil, r.Context().Err()
			}
			polled = true
			return contractRT{status: http.StatusOK, body: creating}.RoundTrip(r)
		default:
			return nil, fmt.Errorf("unexpected mock request: %s %s", r.Method, r.URL.Path)
		}
	})
	adapter := provision.NewCloudRuAdapter(&http.Client{Transport: transport}, "")
	withCloud(t, parityCloud{previewCloud{CloudAPI: adapter}})
	cloud := toolEngine
	toolEngine = func(args map[string]any) (*engine.Engine, error) {
		e, err := cloud(args)
		if err == nil {
			e.Timings.VMPollInterval = time.Millisecond
		}
		return e, err
	}
	code := run([]string{"vm", "create", "qa-known", "--meta", "public_key=" + vmCreateOwnerKey, "--no-public-ip", "--yes", "--json"})
	t.Fatalf("create returned before the parent killed it, exit %d", code)
}

func killVMCreateWhilePolling(t *testing.T, dir string) intent.Intent {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestDoctorRecoversVMCreation$")
	cmd.Env = append(os.Environ(), creatingChildEnv+"=1")
	var stderr strings.Builder
	cmd.Stderr = &stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || strings.TrimSpace(line) != "polling" {
		cancel()
		_ = cmd.Wait()
		t.Fatalf("create did not reach its second VM status poll: %q, %v\n%s", line, err, stderr.String())
	}
	// Read both stores before the kill: a graceful return could journal the ID later.
	left := intent.Pending(dir)
	j, err := history.ReadAll(history.DirOf(dir), nil)
	if killErr := cmd.Process.Kill(); killErr != nil {
		cancel()
		_ = cmd.Wait()
		t.Fatal(killErr)
	}
	if waitErr := cmd.Wait(); waitErr == nil {
		t.Fatal("VM create exited successfully during its status poll")
	}
	if err != nil || len(left) != 1 || left[0].Tool != "provision" || left[0].Surface != "cli" || left[0].Name != "qa-known" {
		t.Fatalf("expected one open VM create while polling, got %+v, journal error %v", left, err)
	}
	in := left[0]
	journaled := slices.ContainsFunc(j.Lines, func(line history.Line) bool {
		return line.IntentID == in.ID && line.ResourceID == killedVMID && line.Outcome == history.Unknown
	})
	if in.Target != "vm_id="+killedVMID && !journaled {
		t.Errorf("VM ID %q was missing from the intent and journal during polling", killedVMID)
	}
	return in
}
