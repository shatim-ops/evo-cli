// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

func asyncReceiptRegistry(t *testing.T, root, defaultProj, keyID, secret string, api http.RoundTripper) *Registry {
	t.Helper()
	old := httpretry.DefaultBase
	httpretry.DefaultBase = api
	t.Cleanup(func() { httpretry.DefaultBase = old })
	r := New(func(over map[string]any) (*engine.Engine, error) {
		pid := defaultProj
		if p, _ := over["ProjectID"].(string); p != "" {
			pid = p
		}
		var buf bytes.Buffer
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
		cloud.SetToken("t")
		return &engine.Engine{
			Config:   config.Config{ProjectID: pid, Region: "ru.AZ-1", KeyID: keyID, Secret: secret},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)
	return r
}

// Two concurrent confirmed ca_deploy calls must atomically reserve
// (project, name) so only one POST is sent while the first response is held.
func TestCaDeploy_ConcurrentConfirmedSendsOnePost(t *testing.T) {
	faultToolsIsolate(t)
	var posts atomic.Int32
	inPost := make(chan struct{})
	releasePost := make(chan struct{})

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
			n := posts.Add(1)
			if n == 1 {
				close(inPost)
				<-releasePost
			}
			fmt.Fprintf(rec, `{"id":"op-ca-%d","done":false}`, n)
		case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
			io.WriteString(rec, `{"data":[]}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := waitingRegistry(t, api)
	args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}

	type callRes struct {
		m     map[string]any
		text  string
		isErr bool
	}
	res1Ch := make(chan callRes, 1)
	go func() {
		m, text, isErr := callNamed(t, r, "ca_deploy", args)
		res1Ch <- callRes{m, text, isErr}
	}()

	<-inPost
	m2, text2, isErr2 := callNamed(t, r, "ca_deploy", args)
	close(releasePost)
	r1 := <-res1Ch

	if r1.isErr {
		t.Fatalf("first ca_deploy failed: %s", r1.text)
	}
	if isErr2 {
		t.Fatalf("second concurrent ca_deploy failed: %s", text2)
	}
	if got := posts.Load(); got != 1 {
		t.Fatalf("concurrent ca_deploy calls sent %d POSTs, want 1\nfirst: %s\nsecond: %s", got, r1.text, text2)
	}
	if m2["status"] != "waiting" || m2["next_tool"] != "ca_get" {
		t.Fatalf("second concurrent ca_deploy returned unexpected response: %s", text2)
	}
}

// Failing to write the made/ receipt must keep the sent intent and
// repeatOfMade must distinguish ENOENT from storage errors (e.g. regular file
// in place of made/). Even across a fresh Registry (new process) and after
// removing the blocker file, total POSTs must stay <= 1.
func TestMadeReceipt_WriteFailureAndNonDirGuardRepeats(t *testing.T) {
	faultToolsIsolate(t)

	t.Run("blocker_file_present_before_first_call", func(t *testing.T) {
		var posts atomic.Int32
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if req.Method == http.MethodPost && req.URL.Path == "/v2/containers" {
				posts.Add(1)
				io.WriteString(rec, `{"id":"op-ca-1","done":false}`)
				return rec.Result(), nil
			}
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			return rec.Result(), nil
		})
		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		if err := os.MkdirAll(intent.Dir(root), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(MadeDir(root), []byte("blocker"), 0o600); err != nil {
			t.Fatal(err)
		}
		args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}
		_, text, isErr := callNamed(t, r, "ca_deploy", args)
		if !isErr || posts.Load() != 0 {
			t.Fatalf("expected error and 0 POSTs when made is a regular file: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
		}
	})

	t.Run("write_fails_after_post_retained_intent_guards_new_process", func(t *testing.T) {
		var posts, gets atomic.Int32
		var root string
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
				posts.Add(1)
				_ = os.RemoveAll(MadeDir(root))
				_ = os.WriteFile(MadeDir(root), []byte("blocker"), 0o600)
				io.WriteString(rec, `{"id":"op-ca-1","done":false}`)
			case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
				io.WriteString(rec, `{"data":[]}`)
			case req.Method == http.MethodGet && strings.HasPrefix(req.URL.Path, "/v2/containers/"):
				gets.Add(1)
				io.WriteString(rec, `{"name":"web-app","status":"DEPLOYING"}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		r1 := waitingRegistry(t, api)
		root, _ = r1.stateDir()
		args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}

		if _, text, isErr := callNamed(t, r1, "ca_deploy", args); isErr || posts.Load() != 1 {
			t.Fatalf("first ca_deploy: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
		}

		// Repeat in a fresh Registry (simulating a new process) while made is still a regular file.
		r2 := waitingRegistry(t, api)
		r2.SetStateDir(root)
		_, text2, isErr2 := callNamed(t, r2, "ca_deploy", args)
		if !isErr2 || posts.Load() != 1 || gets.Load() != 0 {
			t.Fatalf("repeat with blocker file: isErr=%v posts=%d gets=%d\n%s", isErr2, posts.Load(), gets.Load(), text2)
		}

		// Even after removing the blocker file (made/ is now ENOENT), the retained
		// sent intent must still prevent a second POST in a fresh Registry.
		if err := os.Remove(MadeDir(root)); err != nil {
			t.Fatal(err)
		}
		r3 := waitingRegistry(t, api)
		r3.SetStateDir(root)
		m3, text3, isErr3 := callNamed(t, r3, "ca_deploy", args)
		if isErr3 || posts.Load() != 1 || gets.Load() != 0 {
			t.Fatalf("repeat after blocker removed: isErr=%v posts=%d gets=%d\n%s", isErr3, posts.Load(), gets.Load(), text3)
		}
		if m3["status"] != "waiting" {
			t.Fatalf("expected waiting from retained accepted intent, got: %s", text3)
		}
	})
}

// cert_issue_le repeat must verify operation ID matches the saved operation A
// before retiring the receipt. A terminal error for operation B (or empty ID)
// must keep the receipt and send only 1 POST.
func TestCertIssueLE_RepeatRejectsMismatchedOperationID(t *testing.T) {
	faultToolsIsolate(t)
	const (
		opA = "00000000-0000-4000-8000-00000000a001"
		opB = "00000000-0000-4000-8000-00000000b002"
	)
	for _, tc := range []struct {
		name string
		body string
	}{
		{"mismatched_id", fmt.Sprintf(`{"id":%q,"done":true,"error":{"code":9,"message":"other op failed"}}`, opB)},
		{"empty_id", `{"done":true,"error":{"code":9,"message":"missing id"}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts, opPolls atomic.Int32
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
					io.WriteString(rec, `{"data":[]}`)
				case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
					posts.Add(1)
					fmt.Fprintf(rec, `{"id":%q,"done":false}`, opA)
				case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+opA:
					opPolls.Add(1)
					io.WriteString(rec, tc.body)
				default:
					http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			r := waitingRegistry(t, api)
			args := map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true}
			if _, text, isErr := callNamed(t, r, "cert_issue_le", args); isErr || posts.Load() != 1 {
				t.Fatalf("first cert_issue_le: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
			}
			m, text, isErr := callNamed(t, r, "cert_issue_le", args)
			if isErr {
				t.Fatalf("repeat cert_issue_le errored: %s", text)
			}
			if posts.Load() != 1 || opPolls.Load() != 1 {
				t.Fatalf("repeat cert_issue_le: posts=%d opPolls=%d, want 1 and 1\n%s", posts.Load(), opPolls.Load(), text)
			}
			if m["status"] != "waiting" || m["next_tool"] != "cert_operation" {
				t.Fatalf("expected uncertain waiting outcome, got: %s", text)
			}
			if madeFiles(t, r) != 1 {
				t.Fatalf("receipt was wrongly removed on %s: madeFiles=%d", tc.name, madeFiles(t, r))
			}
		})
	}
}

// Standalone vpc_route_delete receipt must bind to the owning project from
// routeDeletionView.parent (not config default), survive default project
// changes with a shared state directory, and refuse to send DELETE when parent
// projectId is missing or the returned parent VPC ID does not match.
func TestVpcRouteDelete_StandaloneOwnerFromParentVPC(t *testing.T) {
	faultToolsIsolate(t)
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	t.Run("uses_parent_project_and_survives_default_project_switch", func(t *testing.T) {
		const (
			ownerProject = "00000000-0000-4000-8000-000000001111"
			cfgProjA     = "00000000-0000-4000-8000-000000002222"
			cfgProjB     = "00000000-0000-4000-8000-000000003333"
			opID         = "00000000-0000-4000-8000-000000004444"
		)
		var deletes atomic.Int32
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, ownerProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes.Add(1)
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, opID, resMine)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+opID:
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, opID, resMine)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		root := t.TempDir()

		// First delete with default project cfgProjA != ownerProject.
		r1 := asyncReceiptRegistry(t, root, cfgProjA, "key-route", "secret-route", api)
		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
		if _, text, isErr := callNamed(t, r1, "vpc_route_delete", delArgs); isErr || deletes.Load() != 1 {
			t.Fatalf("first delete: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
		}
		// Verify the receipt on disk is bound to ownerProject, NOT cfgProjA.
		wantFile := filepath.Join(networkDeleteDir(root), standaloneDeleteKey("vpc_route_create", ownerProject, "vpc_id="+faultVPC, resMine))
		raw, err := os.ReadFile(wantFile)
		if err != nil {
			t.Fatalf("expected receipt bound to parent project %s: %v", ownerProject, err)
		}
		var saved madeCall
		if err := json.Unmarshal(raw, &saved); err != nil || projectscope.Canonical(saved.ProjectID) != ownerProject {
			t.Fatalf("saved receipt project_id = %q, want %q", saved.ProjectID, ownerProject)
		}

		// Switch default project to cfgProjB with same state directory: repeat must still find receipt and send 0 new DELETEs.
		r2 := asyncReceiptRegistry(t, root, cfgProjB, "key-route", "secret-route", api)
		m2, text2, isErr2 := callNamed(t, r2, "vpc_route_delete", delArgs)
		if isErr2 || deletes.Load() != 1 || m2["operation_id"] != opID {
			t.Fatalf("repeat after default project switch: isErr=%v deletes=%d op=%v\n%s", isErr2, deletes.Load(), m2["operation_id"], text2)
		}
	})

	t.Run("missing_parent_project_id_stops_delete", func(t *testing.T) {
		var deletes atomic.Int32
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q}`, faultVPC) // no projectId
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete:
				deletes.Add(1)
				io.WriteString(rec, `{"id":"op-bad","done":false}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := waitingRegistry(t, api)
		_, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
		if !isErr || deletes.Load() != 0 {
			t.Fatalf("missing parent projectId should stop DELETE: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
		}
	})

	t.Run("mismatched_parent_vpc_id_stops_delete", func(t *testing.T) {
		var deletes atomic.Int32
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, resOther, raProject) // wrong VPC ID
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete:
				deletes.Add(1)
				io.WriteString(rec, `{"id":"op-bad","done":false}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := waitingRegistry(t, api)
		_, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
		if !isErr || deletes.Load() != 0 {
			t.Fatalf("mismatched parent VPC ID should stop DELETE: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
		}
	})
}

// Lost response or dead sender after sent-mark on standalone vpc_route_delete
// must retain protection so repeats do not send a second DELETE while the route
// stays listed.
func TestVpcRouteDelete_StandaloneLostResponseAndRestartProtection(t *testing.T) {
	faultToolsIsolate(t)
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	t.Run("lost_response_keeps_signed_receipt", func(t *testing.T) {
		var deletes atomic.Int32
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes.Add(1)
				return nil, io.ErrUnexpectedEOF
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
		if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); !isErr || deletes.Load() != 1 {
			t.Fatalf("first lost DELETE: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
		}
		// Repeat in a fresh Registry must NOT send a second DELETE.
		r2 := waitingRegistry(t, api)
		r2.SetStateDir(root)
		m2, text2, isErr2 := callNamed(t, r2, "vpc_route_delete", delArgs)
		if isErr2 || deletes.Load() != 1 || m2["status"] != "deleting" || m2["next_tool"] != "vpc_routes" {
			t.Fatalf("repeat after lost standalone DELETE: isErr=%v deletes=%d\n%s", isErr2, deletes.Load(), text2)
		}
	})

	t.Run("restart_after_sent_mark_keeps_protection", func(t *testing.T) {
		var deletes atomic.Int32
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				deletes.Add(1)
				io.WriteString(rec, `{"id":"op-should-not-run","done":false}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		eng, err := r.engineFor(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		// Simulate a crashed process that opened an intent, marked it Sent=true,
		// wrote a pending standalone receipt with DeleteSender=in.ID, and exited.
		in, err := intent.Open(intent.Dir(root), intent.Intent{
			Tool: "vpc_route_delete", ProjectID: raProject, Target: "route_id=" + resMine,
			Counts: true, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		})
		if err != nil {
			t.Fatal(err)
		}
		if err := intent.MarkSent(in); err != nil {
			t.Fatal(err)
		}
		intent.End(in, historyOutcome("vpc_route_delete", nil, `{"reason":"INTERRUPTED"}`))

		target := "vpc_id=" + faultVPC
		fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, resMine)
		pending := r.newStandaloneDeleteReceipt(eng, raProject, "vpc_route_create", target, resMine, in.ID, "")
		if _, err := r.writeStandaloneDeleteLocked(root, true, fileKey, pending); err != nil {
			t.Fatal(err)
		}

		// Repeat in a fresh Registry must NOT retire the receipt or send DELETE.
		r2 := waitingRegistry(t, api)
		r2.SetStateDir(root)
		m, text, isErr := callNamed(t, r2, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
		if isErr || deletes.Load() != 0 || m["status"] != "deleting" || m["next_tool"] != "vpc_routes" {
			t.Fatalf("repeat after dead sent-mark: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
		}
	})
}

// Direct repeat after deleteSucceeded must NOT send a second DELETE while the
// route still appears in a lagging list.
func TestVpcRouteDelete_RepeatAfterDeleteSucceededSendsOneDelete(t *testing.T) {
	faultToolsIsolate(t)
	const opID = "00000000-0000-4000-8000-00000000e501"
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	var mu sync.Mutex
	deletes := 0
	opDone := false
	visible := true
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			if visible {
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			} else {
				io.WriteString(rec, `{"routes":[]}`)
			}
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			deletes++
			fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, opID, resMine)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+opID:
			fmt.Fprintf(rec, `{"id":%q,"done":%t,"resourceId":%q}`, opID, opDone, resMine)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	r := waitingRegistry(t, api)
	root, _ := r.stateDir()
	delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
	if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); isErr || deletes != 1 {
		t.Fatalf("first delete: isErr=%v deletes=%d\n%s", isErr, deletes, text)
	}
	mu.Lock()
	opDone = true
	mu.Unlock()
	// Direct repeat while route still in lagging list: op succeeds -> returns deleted, 0 new DELETEs.
	m, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr || deletes != 1 || m["status"] != "deleted" {
		t.Fatalf("direct repeat after deleteSucceeded: isErr=%v deletes=%d status=%v\n%s", isErr, deletes, m["status"], text)
	}
	// Third repeat while list still lags: STILL 1 DELETE.
	m, text, isErr = callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr || deletes != 1 || m["status"] != "deleted" {
		t.Fatalf("third repeat while list lags: isErr=%v deletes=%d status=%v\n%s", isErr, deletes, m["status"], text)
	}
	// Once list becomes empty, vpc_route_delete retires the succeeded receipt and returns already_deleted.
	mu.Lock()
	visible = false
	mu.Unlock()
	m, text, isErr = callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr || deletes != 1 || m["status"] != "already_deleted" {
		t.Fatalf("after list catches up: isErr=%v deletes=%d status=%v\n%s", isErr, deletes, m["status"], text)
	}
	files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
	if len(files) != 0 {
		t.Fatalf("succeeded receipt remained after fresh absence: %v", files)
	}
}

// Empty route list while the first DELETE is still in flight must return
// status=deleting (not premature already_deleted); unreadable receipt must
// report an error (not already_deleted).
func TestVpcRouteDelete_NoPrematureAlreadyDeletedWhileInFlightOrCorrupt(t *testing.T) {
	faultToolsIsolate(t)
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	t.Run("empty_list_while_delete_in_flight_returns_deleting", func(t *testing.T) {
		var mu sync.Mutex
		visible := true
		deletes := 0
		inDelete := make(chan struct{})
		releaseDelete := make(chan struct{})
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				mu.Lock()
				v := visible
				mu.Unlock()
				if v {
					fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
				} else {
					io.WriteString(rec, `{"routes":[]}`)
				}
			case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
				mu.Lock()
				deletes++
				visible = false
				mu.Unlock()
				close(inDelete)
				<-releaseDelete
				io.WriteString(rec, `{"id":"op-inflight","done":false}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := waitingRegistry(t, api)
		delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			_, _, _ = callNamed(t, r, "vpc_route_delete", delArgs)
		}()
		<-inDelete
		m2, text2, isErr2 := callNamed(t, r, "vpc_route_delete", delArgs)
		close(releaseDelete)
		<-done1
		if isErr2 || m2["status"] != "deleting" {
			t.Fatalf("empty list while first DELETE in flight: isErr=%v status=%v, want deleting\n%s", isErr2, m2["status"], text2)
		}
		if deletes != 1 {
			t.Fatalf("expected 1 DELETE, got %d", deletes)
		}
	})

	t.Run("corrupted_receipt_returns_error_not_already_deleted", func(t *testing.T) {
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeList:
				io.WriteString(rec, `{"routes":[]}`)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := waitingRegistry(t, api)
		root, _ := r.stateDir()
		if err := os.MkdirAll(networkDeleteDir(root), 0o700); err != nil {
			t.Fatal(err)
		}
		fileKey := standaloneDeleteKey("vpc_route_create", raProject, "vpc_id="+faultVPC, resMine)
		if err := os.WriteFile(filepath.Join(networkDeleteDir(root), fileKey), []byte("{corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		m, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
		if !isErr || m["status"] == "already_deleted" {
			t.Fatalf("corrupted receipt must return error, not already_deleted: isErr=%v\n%s", isErr, text)
		}
	})
}

// A delayed empty vpc_routes GET started before a new no-op DELETE receipt was
// created must NOT retire that newer receipt.
func TestVpcRoutes_StaleEmptyListDoesNotRetireNewerDeleteReceipt(t *testing.T) {
	faultToolsIsolate(t)
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	inList := make(chan struct{})
	releaseList := make(chan struct{})
	var listCalls atomic.Int32

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet && req.URL.Path == routeList {
			if listCalls.Add(1) == 1 {
				close(inList)
				<-releaseList
			}
			io.WriteString(rec, `{"routes":[]}`)
			return rec.Result(), nil
		}
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		return rec.Result(), nil
	})
	r := waitingRegistry(t, api)
	root, _ := r.stateDir()
	eng, err := r.engineFor(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Start vpc_routes GET #1 before any receipt exists; hold its response.
	doneList := make(chan struct{})
	go func() {
		defer close(doneList)
		_, _, _ = callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC})
	}()
	<-inList

	// While GET #1 is in flight, write a newer accepted no-op DELETE receipt.
	target := "vpc_id=" + faultVPC
	fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, resMine)
	newer := r.newStandaloneDeleteReceipt(eng, raProject, "vpc_route_create", target, resMine, deleteAcceptedNoOp, "")
	if _, err := r.writeStandaloneDeleteLocked(root, true, fileKey, newer); err != nil {
		t.Fatal(err)
	}

	// Let stale GET #1 finish with empty routes[].
	close(releaseList)
	<-doneList

	receiptPath := filepath.Join(networkDeleteDir(root), fileKey)
	if _, err := os.Stat(receiptPath); err != nil {
		t.Fatalf("stale empty vpc_routes wrongly retired newer receipt: %v", err)
	}

	// A fresh vpc_routes GET #2 started AFTER the receipt was written MUST retire it.
	if _, text, isErr := callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC}); isErr {
		t.Fatalf("fresh vpc_routes failed: %s", text)
	}
	if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
		t.Fatalf("fresh empty vpc_routes did not retire receipt: %v", err)
	}
}

// If a route appears before vpc_route_create publishes its made/ receipt, the
// first vpc_route_delete writes a standalone receipt; once made/ is published,
// the second vpc_route_delete must STILL see the standalone receipt and send
// strictly 1 DELETE.
func TestVpcRouteDelete_DelayedCreatePublicationAndTwoDeletesSendOne(t *testing.T) {
	faultToolsIsolate(t)
	const (
		createOp = "00000000-0000-4000-8000-00000000c401"
		deleteOp = "00000000-0000-4000-8000-00000000d402"
	)
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	var mu sync.Mutex
	listed := false
	deletes := 0
	inCreate := make(chan struct{})
	releaseCreate := make(chan struct{})

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			mu.Lock()
			l := listed
			mu.Unlock()
			if l {
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
			} else {
				io.WriteString(rec, `{"routes":[]}`)
			}
		case req.Method == http.MethodPost && req.URL.Path == routeList:
			mu.Lock()
			listed = true
			mu.Unlock()
			close(inCreate)
			<-releaseCreate
			fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, createOp, resMine)
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			mu.Lock()
			deletes++
			mu.Unlock()
			fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, deleteOp, resMine)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+deleteOp:
			fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, deleteOp, resMine)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	r := waitingRegistry(t, api)

	createDone := make(chan struct{})
	go func() {
		defer close(createDone)
		_, _, _ = callNamed(t, r, "vpc_route_create", map[string]any{
			"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resOther, "confirmed": true,
		})
	}()
	<-inCreate

	// First delete runs before made/ exists -> writes deleting/<key>.json.
	delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
	m1, text1, isErr1 := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr1 || m1["operation_id"] != deleteOp {
		t.Fatalf("first delete: isErr=%v op=%v\n%s", isErr1, m1["operation_id"], text1)
	}

	// Now create finishes and publishes made/.
	close(releaseCreate)
	<-createDone
	if madeFiles(t, r) != 1 {
		t.Fatalf("expected 1 made/ file after create finished, got %d", madeFiles(t, r))
	}

	// Second delete sees made/ AND must STILL respect deleting/<key>.json -> strictly 1 DELETE.
	m2, text2, isErr2 := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr2 || deletes != 1 || m2["operation_id"] != deleteOp {
		t.Fatalf("second delete after made/ publication: isErr=%v deletes=%d op=%v\n%s", isErr2, deletes, m2["operation_id"], text2)
	}
}

// If acquiring the interprocess lock times out while a newer receipt
// generation is present, the older sender must NOT delete or overwrite it.
func TestVpcRouteDelete_NoReceiptMutationWithoutLockOrMatchingGeneration(t *testing.T) {
	faultToolsIsolate(t)
	origTimeout := standaloneReceiptUpdateTimeout
	standaloneReceiptUpdateTimeout = 80 * time.Millisecond
	t.Cleanup(func() { standaloneReceiptUpdateTimeout = origTimeout })

	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	var root string
	var heldLock *os.File
	var newerBytes []byte
	var reg *Registry

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
		case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
			// Simulate another process acquiring the lock and writing a newer
			// receipt generation while this DELETE was in flight, holding the
			// lock past updateCtx timeout.
			target := "vpc_id=" + faultVPC
			fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, resMine)
			l, err := intent.LockCreate(context.Background(), intent.Dir(root), standaloneDeleteLockScope(fileKey))
			if err != nil {
				t.Errorf("LockCreate in test: %v", err)
			}
			heldLock = l
			eng, _ := reg.engineFor(context.Background(), nil)
			newer := reg.newStandaloneDeleteReceipt(eng, raProject, "vpc_route_create", target, resMine, "", "00000000-0000-4000-8000-000000009999")
			newerBytes, _ = reg.writeStandaloneDeleteLocked(root, true, fileKey, newer)
			// Return 409 definite refusal so the older sender would normally delete its own reservation.
			http.Error(rec, `{"message":"conflict"}`, http.StatusConflict)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	reg = waitingRegistry(t, api)
	root, _ = reg.stateDir()
	defer func() {
		if heldLock != nil {
			_ = heldLock.Close()
		}
	}()

	_, _, isErr := callNamed(t, reg, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
	if !isErr {
		t.Fatal("expected error from 409 conflict")
	}
	fileKey := standaloneDeleteKey("vpc_route_create", raProject, "vpc_id="+faultVPC, resMine)
	got, err := os.ReadFile(filepath.Join(networkDeleteDir(root), fileKey))
	if err != nil || string(got) != string(newerBytes) {
		t.Fatalf("older sender modified or removed newer receipt without lock: err=%v got=%s want=%s", err, got, newerBytes)
	}
}

// Whitespace-padded operation IDs in cert_issue_le and cert_renew must be
// normalized so cert_operation from next_args works in project-bound MCP, and
// cert_operation owner must be recoverable after restart in a new Registry.
func TestCertOperation_ProjectBoundWhitespaceAndRestartRecovery(t *testing.T) {
	faultToolsIsolate(t)
	const (
		issueOp = "00000000-0000-4000-8000-000000006001"
		renewOp = "00000000-0000-4000-8000-000000006002"
	)
	var posts atomic.Int32
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
			io.WriteString(rec, `{"data":[]}`)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate/"+resMine:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q,"name":"existing-cert"}`, resMine, raProject)
		case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
			posts.Add(1)
			fmt.Fprintf(rec, `{"id":"  %s  ","done":false}`, issueOp)
		case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate/"+resMine+":renew":
			fmt.Fprintf(rec, `{"id":"  %s  ","done":false}`, renewOp)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+issueOp:
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, issueOp)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+renewOp:
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, renewOp)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	root := t.TempDir()
	mkBound := func() *Registry {
		r := asyncReceiptRegistry(t, root, raProject, "key-cert", "secret-cert", api)
		r.SetProjectBound()
		r.projects = projectscope.New([]string{raProject})
		return r
	}

	r1 := mkBound()
	// 1. cert_issue_le with whitespace-padded op ID -> next_args works in project-bound MCP.
	m1, text1, isErr1 := callNamed(t, r1, "cert_issue_le", map[string]any{
		"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
	})
	if isErr1 {
		t.Fatalf("cert_issue_le failed: %s", text1)
	}
	nextArgs1, _ := m1["next_args"].(map[string]any)
	if nextArgs1["operation_id"] != issueOp {
		t.Fatalf("cert_issue_le next_args.operation_id = %v, want %q", nextArgs1["operation_id"], issueOp)
	}
	if opObj, _ := m1["operation"].(map[string]any); opObj["id"] != issueOp {
		t.Fatalf("cert_issue_le operation.id = %v, want trimmed %q", opObj["id"], issueOp)
	}
	if _, text, isErr := callNamed(t, r1, "cert_operation", map[string]any{"operation_id": issueOp}); isErr {
		t.Fatalf("cert_operation after cert_issue_le with padded ID failed: %s", text)
	}

	// 2. cert_renew with whitespace-padded op ID -> next_args works in project-bound MCP.
	m2, text2, isErr2 := callNamed(t, r1, "cert_renew", map[string]any{"certificate_id": resMine, "confirmed": true})
	if isErr2 {
		t.Fatalf("cert_renew failed: %s", text2)
	}
	nextArgs2, _ := m2["next_args"].(map[string]any)
	if nextArgs2["operation_id"] != renewOp {
		t.Fatalf("cert_renew next_args.operation_id = %v, want %q", nextArgs2["operation_id"], renewOp)
	}
	if _, text, isErr := callNamed(t, r1, "cert_operation", map[string]any{"operation_id": renewOp}); isErr {
		t.Fatalf("cert_operation after cert_renew with padded ID failed: %s", text)
	}

	// 3. Restart in a brand-new project-bound Registry with same state directory while cert_list is empty.
	r2 := mkBound()
	if _, text, isErr := callNamed(t, r2, "cert_operation", map[string]any{"operation_id": issueOp}); isErr {
		t.Fatalf("cert_operation after restart in project-bound MCP failed: %s", text)
	}
	mRepeat, textRepeat, isErrRepeat := callNamed(t, r2, "cert_issue_le", map[string]any{
		"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true,
	})
	if isErrRepeat || posts.Load() != 1 || mRepeat["next_tool"] != "cert_operation" {
		t.Fatalf("repeat cert_issue_le after restart: isErr=%v posts=%d next=%v\n%s", isErrRepeat, posts.Load(), mRepeat["next_tool"], textRepeat)
	}
}

// ca_deploy receiving HTTP 200 with done=true and error must return an error
// and leave zero made/ files so a valid retry is not blocked.
func TestCaDeploy_TerminalOperationFailureLeavesNoMadeReceipt(t *testing.T) {
	faultToolsIsolate(t)
	var posts atomic.Int32
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodPost && req.URL.Path == "/v2/containers" {
			if posts.Add(1) == 1 {
				io.WriteString(rec, `{"id":"op-fail-1","done":true,"error":{"code":9,"message":"image pull denied"}}`)
			} else {
				io.WriteString(rec, `{"id":"op-ok-2","done":false}`)
			}
			return rec.Result(), nil
		}
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		return rec.Result(), nil
	})
	r := waitingRegistry(t, api)
	args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}
	m, text, isErr := callNamed(t, r, "ca_deploy", args)
	if !isErr {
		t.Fatalf("ca_deploy terminal op error returned isErr=false: %s", text)
	}
	if madeFiles(t, r) != 0 {
		t.Fatalf("ca_deploy terminal op error wrote %d made/ files, want 0", madeFiles(t, r))
	}
	if m[apiRefusedField] != nil {
		t.Fatalf("internal _api_refused leaked into response: %s", text)
	}
	// Subsequent retry must succeed and send POST #2.
	m2, text2, isErr2 := callNamed(t, r, "ca_deploy", args)
	if isErr2 || posts.Load() != 2 || m2["status"] != "deploying" {
		t.Fatalf("retry after terminal op failure: isErr=%v posts=%d\n%s", isErr2, posts.Load(), text2)
	}
}

// existing_id must be marked in _untrusted across early repeat responses;
// image_get.note must escape multiline cloud field names and mark note in
// _untrusted in both EN and RU; image_list and image_get VisibilityErr notes
// must be localized in RU and EN.
func TestImageNotes_UntrustedAndLocalized(t *testing.T) {
	faultToolsIsolate(t)

	t.Run("existing_id_marked_in_untrusted", func(t *testing.T) {
		const imgID = "00000000-0000-4000-8000-000000008001"
		const certID = "00000000-0000-4000-8000-000000008002"
		for _, tc := range []struct {
			name string
			out  map[string]any
		}{
			{"nameTakenResult", func() map[string]any {
				txt, _ := nameTakenResult("certificate", "demo", certID, "ACTIVE", "cert_list")
				txt = withUntrusted(alwaysMarked, txt)
				var m map[string]any
				_ = json.Unmarshal([]byte(txt), &m)
				return m
			}()},
			{"image_taken", func() map[string]any {
				txt, _ := nameTakenResult("image", "demo", imgID, "created", "image_list type=private")
				txt = withUntrusted(alwaysMarked, txt)
				var m map[string]any
				_ = json.Unmarshal([]byte(txt), &m)
				return m
			}()},
		} {
			got := stringList(tc.out["_untrusted"])
			if !slices.Contains(got, "existing_id") {
				t.Errorf("%s: existing_id missing from _untrusted %v", tc.name, got)
			}
		}
	})

	t.Run("image_get_note_escapes_multiline_field_and_marks_untrusted_both_locales", func(t *testing.T) {
		const imgID = "00000000-0000-4000-8000-000000008010"
		multilineField := "db_host\nsecond_line"
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images/"+imgID:
				fmt.Fprintf(rec, `{"id":%q,"name":"custom-app","type":"private","image_metadata":[{"name":%q,"mandatory_group":"1","field_type":"string"}],"availability_zones":[{"availability_zone_id":"az-1","availability_zone_name":"ru.AZ-1","state":"created","enabled":true}]}`, imgID, multilineField)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images":
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"custom-app","type":"private","availability_zones":[{"availability_zone_id":"az-1","availability_zone_name":"ru.AZ-1","state":"created","enabled":true}]}],"total":1}`, imgID)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r := asyncReceiptRegistry(t, t.TempDir(), raProject, "k", "s", api)
		origLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(origLang) })

		for _, lang := range []string{i18n.EN, i18n.RU} {
			i18n.SetLang(lang)
			m, text, isErr := callNamed(t, r, "image_get", map[string]any{"image_id": imgID})
			if isErr {
				t.Fatalf("lang=%v image_get failed: %s", lang, text)
			}
			note, _ := m["note"].(string)
			if strings.Contains(note, "\n") {
				t.Errorf("lang=%v image_get.note contains raw newline: %q", lang, note)
			}
			if !strings.Contains(note, quoteCloud(multilineField)) {
				t.Errorf("lang=%v image_get.note missing escaped field %s: %q", lang, quoteCloud(multilineField), note)
			}
			if !slices.Contains(stringList(m["_untrusted"]), "note") {
				t.Errorf("lang=%v image_get.note not in _untrusted: %v", lang, m["_untrusted"])
			}
		}
	})

	t.Run("image_list_and_image_get_visibility_err_localized_in_ru_and_en", func(t *testing.T) {
		const imgID = "00000000-0000-4000-8000-000000008020"
		origLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(origLang) })

		// 1. Real image_list call with an image hidden from project view.
		listAPI := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if req.Method == http.MethodGet && req.URL.Path == "/api/v1/images" {
				if req.URL.Query().Get("project_id") != "" {
					io.WriteString(rec, `{"items":[],"total":0}`)
				} else {
					fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"mp-img","type":"marketplace","public":true,"availability_zones":[{"availability_zone_id":"az-1","availability_zone_name":"ru.AZ-1","state":"created","enabled":true}]}],"total":1}`, imgID)
				}
				return rec.Result(), nil
			}
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			return rec.Result(), nil
		})
		rList := asyncReceiptRegistry(t, t.TempDir(), raProject, "k", "s", listAPI)
		i18n.SetLang(i18n.RU)
		mRU, textRU, isErrRU := callNamed(t, rList, "image_list", map[string]any{})
		if isErrRU || !strings.Contains(stringArg(mRU, "note"), "Часть образов") {
			t.Fatalf("RU image_list note not localized: isErr=%v\n%s", isErrRU, textRU)
		}
		i18n.SetLang(i18n.EN)
		mEN, textEN, isErrEN := callNamed(t, rList, "image_list", map[string]any{})
		if isErrEN || !strings.Contains(stringArg(mEN, "note"), "Some images") {
			t.Fatalf("EN image_list note unexpected: isErr=%v\n%s", isErrEN, textEN)
		}

		// 2. Real image_get call when project-scoped catalogue fails (VisibilityErr).
		visAPI := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images/"+imgID:
				fmt.Fprintf(rec, `{"id":%q,"name":"mp-img","type":"marketplace","public":true,"availability_zones":[{"availability_zone_id":"az-1","availability_zone_name":"ru.AZ-1","state":"created","enabled":true}]}`, imgID)
			case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images":
				http.Error(rec, `{"message":"temporary failure"}`, http.StatusServiceUnavailable)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		rVis := asyncReceiptRegistry(t, t.TempDir(), raProject, "k", "s", visAPI)
		i18n.SetLang(i18n.RU)
		mvRU, tvRU, evRU := callNamed(t, rVis, "image_get", map[string]any{"image_id": imgID})
		if evRU || !strings.Contains(stringArg(mvRU, "note"), "Не удалось проверить") {
			t.Fatalf("RU image_get VisibilityErr note not localized: isErr=%v\n%s", evRU, tvRU)
		}
		i18n.SetLang(i18n.EN)
		mvEN, tvEN, evEN := callNamed(t, rVis, "image_get", map[string]any{"image_id": imgID})
		if evEN || !strings.Contains(stringArg(mvEN, "note"), "Could not verify") {
			t.Fatalf("EN image_get VisibilityErr note unexpected: isErr=%v\n%s", evEN, tvEN)
		}
	})
}

// Receipt reading must bound file size (ReadFileNoFollowLimit), verify
// directory type before listing, and respect context cancellation.
func TestReceiptRead_SizeLimitAndContextCancel(t *testing.T) {
	faultToolsIsolate(t)

	// 1. ReadFileNoFollowLimit rejects oversized files with ErrFileTooLarge.
	bigPath := filepath.Join(t.TempDir(), "oversized.json")
	if err := os.WriteFile(bigPath, make([]byte, maxReceiptFileBytes+64), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := config.ReadFileNoFollowLimit(bigPath, maxReceiptFileBytes); !errors.Is(err, config.ErrFileTooLarge) {
		t.Fatalf("ReadFileNoFollowLimit err = %v, want ErrFileTooLarge", err)
	}

	// 2. Oversized receipt file in deleting/ fails closed in loadStandaloneDeleteLocked.
	r := waitingRegistry(t, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		io.WriteString(rec, `{}`)
		return rec.Result(), nil
	}))
	root, _ := r.stateDir()
	eng, err := r.engineFor(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	target := "vpc_id=" + faultVPC
	fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, resMine)
	if err := os.MkdirAll(networkDeleteDir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(networkDeleteDir(root), fileKey), make([]byte, maxReceiptFileBytes+128), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, _, loadErr := r.loadStandaloneDeleteLocked(root, true, eng, raProject, "vpc_route_create", target, resMine); !errors.Is(loadErr, config.ErrFileTooLarge) {
		t.Fatalf("loadStandaloneDeleteLocked err = %v, want ErrFileTooLarge", loadErr)
	}

	// 3. Cancelled context stops directory scanning immediately.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readReceiptDir(cancelled, networkDeleteDir(root)); !errors.Is(err, context.Canceled) {
		t.Fatalf("readReceiptDir on cancelled ctx = %v, want context.Canceled", err)
	}
	if got := r.snapshotStandaloneRouteDeletes(cancelled, faultVPC); len(got) != 0 {
		t.Fatalf("snapshotStandaloneRouteDeletes did not honor cancelled ctx: %d", len(got))
	}
	if got := r.standaloneDeletionReceipts(cancelled, "vpc_route_create"); len(got) != 0 {
		t.Fatalf("standaloneDeletionReceipts did not honor cancelled ctx: %d", len(got))
	}
}

// Checking absent routes on an empty journal must NOT create permanent
// create-*.lock files.
func TestVpcRouteDelete_AbsentRoutesCreateNoLockFiles(t *testing.T) {
	faultToolsIsolate(t)
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == routeList:
			io.WriteString(rec, `{"routes":[]}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	r := waitingRegistry(t, api)
	root, _ := r.stateDir()

	for i := 1; i <= 5; i++ {
		id := fmt.Sprintf("00000000-0000-4000-8000-00000000f0%02d", i)
		m, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": id, "confirmed": true})
		if isErr || m["status"] != "already_deleted" {
			t.Fatalf("absent route %s: isErr=%v\n%s", id, isErr, text)
		}
	}
	locks, _ := filepath.Glob(filepath.Join(intent.Dir(root), "create-*.lock"))
	if len(locks) != 0 {
		t.Fatalf("checking absent routes created %d permanent lock files: %v", len(locks), locks)
	}
}

// Image ID with surrounding whitespace must be normalized upon receipt so
// image.id, next_args.image_id, the made/ receipt, and repeat list matching
// all use the same canonical ID.
func TestImageCreate_NormalizedID(t *testing.T) {
	faultToolsIsolate(t)
	const canonicalID = "00000000-0000-4000-8000-000000000509"
	var mu sync.Mutex
	listed := false
	creates := 0
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		mu.Lock()
		defer mu.Unlock()
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/availability-zones":
			io.WriteString(rec, `[{"id":"az-1","name":"ru.AZ-1","enabled":true}]`)
		case req.Method == http.MethodGet && req.URL.Path == "/api/v1/images":
			if listed {
				fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"app-img","type":"private","status":"creating"}],"total":1}`, canonicalID)
			} else {
				io.WriteString(rec, `{"items":[],"total":0}`)
			}
		case req.Method == http.MethodPost && req.URL.Path == "/api/v1/images":
			creates++
			fmt.Fprintf(rec, `{"id":"  %s  ","name":"app-img","status":"queued"}`, canonicalID)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	root := t.TempDir()
	r := asyncReceiptRegistry(t, root, raProject, "k-img", "s-img", api)

	args := map[string]any{"name": "app-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true}
	m, text, isErr := callNamed(t, r, "image_create", args)
	if isErr || creates != 1 {
		t.Fatalf("first image_create: isErr=%v creates=%d\n%s", isErr, creates, text)
	}
	imgObj, _ := m["image"].(map[string]any)
	nextArgs, _ := m["next_args"].(map[string]any)
	if imgObj["id"] != canonicalID {
		t.Errorf("image.id = %q, want trimmed %q", imgObj["id"], canonicalID)
	}
	if nextArgs["image_id"] != canonicalID {
		t.Errorf("next_args.image_id = %q, want trimmed %q", nextArgs["image_id"], canonicalID)
	}

	// Verify receipt stored trimmed ID.
	files, _ := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if len(files) != 1 {
		t.Fatalf("expected 1 made/ receipt, got %v", files)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var mc madeCall
	if err := json.Unmarshal(raw, &mc); err != nil || mc.ID != canonicalID {
		t.Fatalf("made/ receipt ID = %q, want %q (err=%v)", mc.ID, canonicalID, err)
	}

	// Repeat while project image list returns the canonical ID: matches directly without a second create.
	mu.Lock()
	listed = true
	mu.Unlock()
	m2, text2, isErr2 := callNamed(t, r, "image_create", args)
	if !isErr2 || creates != 1 || m2["existing_id"] != canonicalID {
		t.Fatalf("repeat image_create with canonical list ID: isErr=%v creates=%d existing_id=%v\n%s", isErr2, creates, m2["existing_id"], text2)
	}
	if !slices.Contains(stringList(m2["_untrusted"]), "existing_id") {
		t.Errorf("repeat image_create missing existing_id in _untrusted: %v", m2["_untrusted"])
	}
}
