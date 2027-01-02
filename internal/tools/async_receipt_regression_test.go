// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"crypto/sha256"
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

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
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
		cloud.SetToken("fixture-test-token")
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

// Unified deleteReturnedUnknown and restart-after-sent-mark contract across
// both standalone deleting/ receipts and creation made/ receipts:
//   - After a finished lost DELETE (EOF or 5xx, no operation_id, not accepted):
//   - unconfirmed repeat while live returns preview with 0 new DELETEs;
//   - repeat after restart when route is absent retires receipt and returns
//     already_deleted with 0 new DELETEs;
//   - confirmed repeat after restart while route is still live retires the
//     stale deleteReturnedUnknown marker and sends a fresh DELETE (matching
//     network_delete_unknown_test.go).
//   - After a process crash mid-request (Sent=true, DeleteSender=intent.ID,
//     never transitioned to deleteReturnedUnknown): both made/ and deleting/
//     keep protection (status=deleting, 0 DELETEs) while the route stays listed
//     within deletePending, and retire cleanly when absent.
func TestVpcRouteDelete_StandaloneLostResponseAndRestartProtection(t *testing.T) {
	faultToolsIsolate(t)
	routeList := "/v1/vpcs/" + faultVPC + "/routes/static"

	seedMade := func(t *testing.T, r *Registry, root string) *engine.Engine {
		t.Helper()
		eng, err := r.engineFor(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		mc := madeCall{
			Tool:           "vpc_route_create",
			Name:           "192.0.2.0/24",
			Target:         "vpc_id=" + faultVPC,
			ID:             resMine,
			OperationID:    receiptOperationID,
			ProjectID:      raProject,
			StartedAt:      clock.Now(),
			Key:            eng.Maker(),
			KeyFingerprint: makerFingerprint(eng),
			Next:           "vpc_operation",
			NextArgs:       map[string]any{"operation_id": receiptOperationID},
		}
		mc.OperationMAC = mc.operationMAC(eng)
		if !r.saveMade(t.Context(), MadeDir(root), networkMadeKey(mc), mc, eng) {
			t.Fatal("cannot save made/ receipt")
		}
		return eng
	}

	for _, receiptKind := range []string{"deleting", "made"} {
		for _, faultKind := range []string{"eof", "5xx"} {
			t.Run(receiptKind+"/"+faultKind+"/live_unconfirmed_then_confirmed_after_restart", func(t *testing.T) {
				var deletes atomic.Int32
				var live atomic.Bool
				live.Store(true)
				var failFirst atomic.Bool
				failFirst.Store(true)
				api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
					case req.Method == http.MethodGet && req.URL.Path == routeList:
						if live.Load() {
							fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
						} else {
							io.WriteString(rec, `{"routes":[]}`)
						}
					case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
						deletes.Add(1)
						if failFirst.Swap(false) {
							if faultKind == "eof" {
								return nil, io.ErrUnexpectedEOF
							}
							http.Error(rec, `{"message":"temporary gateway error"}`, http.StatusServiceUnavailable)
							return rec.Result(), nil
						}
						live.Store(false)
						fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q}`, resOther, resMine)
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+resOther:
						fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q}`, resOther, resMine)
					default:
						http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
					}
					return rec.Result(), nil
				})
				r := waitingRegistry(t, api)
				root, _ := r.stateDir()
				if receiptKind == "made" {
					seedMade(t, r, root)
				}
				delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
				if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); !isErr || deletes.Load() != 1 {
					t.Fatalf("first lost DELETE: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
				}
				// Verify signed deleteReturnedUnknown receipt was persisted in the expected store.
				if receiptKind == "deleting" {
					files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json"))
					if len(files) != 1 {
						t.Fatalf("expected 1 deleting/ receipt after lost DELETE, got %d", len(files))
					}
				} else if madeFiles(t, r) != 1 {
					t.Fatalf("expected 1 made/ receipt after lost DELETE, got %d", madeFiles(t, r))
				}
				// Unconfirmed repeat in a fresh Registry (after restart) must NOT send DELETE.
				rPreview := waitingRegistry(t, api)
				rPreview.SetStateDir(root)
				mPrev, textPrev, _ := callNamed(t, rPreview, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine})
				if deletes.Load() != 1 || mPrev["status"] != "confirmation_required" {
					t.Fatalf("unconfirmed repeat after lost DELETE: deletes=%d status=%v\n%s", deletes.Load(), mPrev["status"], textPrev)
				}
				// Confirmed repeat in a fresh Registry (after restart) while route stays live sends fresh DELETE.
				r2 := waitingRegistry(t, api)
				r2.SetStateDir(root)
				m2, text2, isErr2 := callNamed(t, r2, "vpc_route_delete", delArgs)
				if isErr2 || deletes.Load() != 2 || live.Load() || m2["status"] != "deleting" || m2["operation_id"] != resOther || m2["next_tool"] != "vpc_operation" {
					t.Fatalf("confirmed repeat after lost DELETE while live: isErr=%v deletes=%d live=%v status=%v\n%s", isErr2, deletes.Load(), live.Load(), m2["status"], text2)
				}
			})

			t.Run(receiptKind+"/"+faultKind+"/absent_after_restart_already_deleted_zero_deletes", func(t *testing.T) {
				var deletes atomic.Int32
				var live atomic.Bool
				live.Store(true)
				api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					switch {
					case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
						fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
					case req.Method == http.MethodGet && req.URL.Path == routeList:
						if live.Load() {
							fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
						} else {
							io.WriteString(rec, `{"routes":[]}`)
						}
					case req.Method == http.MethodDelete && req.URL.Path == routeList+"/"+resMine:
						deletes.Add(1)
						live.Store(false) // Cloud deleted it despite transport/5xx error.
						if faultKind == "eof" {
							return nil, io.ErrUnexpectedEOF
						}
						http.Error(rec, `{"message":"gateway timeout"}`, http.StatusBadGateway)
						return rec.Result(), nil
					default:
						http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
					}
					return rec.Result(), nil
				})
				r := waitingRegistry(t, api)
				root, _ := r.stateDir()
				if receiptKind == "made" {
					seedMade(t, r, root)
				}
				delArgs := map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true}
				if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); !isErr || deletes.Load() != 1 {
					t.Fatalf("first lost DELETE: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
				}
				// Repeat in a fresh Registry once route is absent: already_deleted, 0 new DELETEs, receipt retired.
				r2 := waitingRegistry(t, api)
				r2.SetStateDir(root)
				m2, text2, isErr2 := callNamed(t, r2, "vpc_route_delete", delArgs)
				if isErr2 || deletes.Load() != 1 || m2["status"] != "already_deleted" {
					t.Fatalf("repeat when absent after lost DELETE: isErr=%v deletes=%d status=%v\n%s", isErr2, deletes.Load(), m2["status"], text2)
				}
				if files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json")); len(files) != 0 {
					t.Fatalf("deleting/ receipt remained after absence: %v", files)
				}
				if madeFiles(t, r2) != 0 {
					t.Fatalf("made/ receipt remained after absence: %d", madeFiles(t, r2))
				}
			})
		}

		t.Run(receiptKind+"/restart_after_sent_mark_keeps_protection", func(t *testing.T) {
			var deletes atomic.Int32
			var live atomic.Bool
			live.Store(true)
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
					fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
				case req.Method == http.MethodGet && req.URL.Path == routeList:
					if live.Load() {
						fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"192.0.2.0/24"}]}`, resMine)
					} else {
						io.WriteString(rec, `{"routes":[]}`)
					}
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
			// wrote a pending delete receipt with DeleteSender=in.ID, and exited.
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
			in.Sent = true
			intent.End(in, historyOutcome("vpc_route_delete", nil, `{"reason":"INTERRUPTED"}`))

			target := "vpc_id=" + faultVPC
			if receiptKind == "deleting" {
				fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, resMine)
				pending := r.newStandaloneDeleteReceipt(t.Context(), eng, raProject, "vpc_route_create", target, resMine, in.ID, "")
				if _, err := r.writeStandaloneDeleteLocked(root, true, fileKey, pending); err != nil {
					t.Fatal(err)
				}
			} else {
				mc := madeCall{
					Tool:            "vpc_route_create",
					Name:            "192.0.2.0/24",
					Target:          target,
					ID:              resMine,
					OperationID:     receiptOperationID,
					ProjectID:       raProject,
					StartedAt:       clock.Now(),
					Key:             eng.Maker(),
					KeyFingerprint:  makerFingerprint(eng),
					Next:            "vpc_operation",
					NextArgs:        map[string]any{"operation_id": receiptOperationID},
					DeleteStartedAt: clock.Now().UnixNano(),
					DeleteSender:    in.ID,
				}
				mc.OperationMAC = mc.operationMAC(eng)
				mc.DeleteMAC = mc.deleteMAC(eng)
				if !r.saveMade(t.Context(), MadeDir(root), networkMadeKey(mc), mc, eng) {
					t.Fatal("cannot save made/ receipt with dead sent-mark")
				}
			}

			// Repeat in a fresh Registry while live must NOT send DELETE.
			r2 := waitingRegistry(t, api)
			r2.SetStateDir(root)
			m, text, isErr := callNamed(t, r2, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
			if isErr || deletes.Load() != 0 || m["status"] != "deleting" || m["next_tool"] != "vpc_routes" {
				t.Fatalf("repeat after dead sent-mark (%s): isErr=%v deletes=%d\n%s", receiptKind, isErr, deletes.Load(), text)
			}

			// Once route is gone, repeat retires receipt and returns already_deleted with 0 DELETEs.
			live.Store(false)
			mGone, textGone, isErrGone := callNamed(t, r2, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": resMine, "confirmed": true})
			if isErrGone || deletes.Load() != 0 || mGone["status"] != "already_deleted" {
				t.Fatalf("absent after dead sent-mark (%s): isErr=%v deletes=%d\n%s", receiptKind, isErrGone, deletes.Load(), textGone)
			}
			if files, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json")); len(files) != 0 {
				t.Fatalf("deleting/ receipt remained after dead sent-mark absence: %v", files)
			}
			if madeFiles(t, r2) != 0 {
				t.Fatalf("made/ receipt remained after dead sent-mark absence: %d", madeFiles(t, r2))
			}
		})
	}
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
	newer := r.newStandaloneDeleteReceipt(t.Context(), eng, raProject, "vpc_route_create", target, resMine, deleteAcceptedNoOp, "")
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
			newer := reg.newStandaloneDeleteReceipt(t.Context(), eng, raProject, "vpc_route_create", target, resMine, "", "00000000-0000-4000-8000-000000009999")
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
// (D136) and leave zero made/ files so a valid retry is not blocked.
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
	if !isErr || m["reason"] != "API_ERROR" {
		t.Fatalf("ca_deploy: want terminal API_ERROR, isErr=%v: %s", isErr, text)
	}
	if madeFiles(t, r) != 0 {
		t.Fatalf("D136: ca_deploy terminal op error wrote %d made/ files, want 0", madeFiles(t, r))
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

	// 2. Oversized receipt file in deleting/ fails closed in loadStandaloneDeleteWithPolicy.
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
	if _, _, _, loadErr := r.loadStandaloneDeleteWithPolicy(context.Background(), root, true, eng, raProject, "vpc_route_create", target, resMine, false); !errors.Is(loadErr, config.ErrFileTooLarge) {
		t.Fatalf("loadStandaloneDeleteWithPolicy err = %v, want ErrFileTooLarge", loadErr)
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

// After HTTP 500 + empty ca_list, ca_deploy leaves a sent+ended intent without
// an accepted ID. A fresh Registry (simulating restart) must keep the uncertain
// send protected (POST=1), return an actionable ca_get read step, and direct
// the caller to ca_get and operator review without falsely promising that
// closing local diagnostic review unlocks a retry (both before and after a
// local manual diagnostic decision).
func TestCADeploy_HTTP500EmptyListRestartSendsOnePost(t *testing.T) {
	faultToolsIsolate(t)
	t.Setenv(config.EnvConfigDir, t.TempDir())
	var mu sync.Mutex
	listed := false
	var posts atomic.Int32

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
			posts.Add(1)
			http.Error(rec, `{"message":"internal error"}`, http.StatusInternalServerError)
		case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
			mu.Lock()
			show := listed
			mu.Unlock()
			if show {
				io.WriteString(rec, `{"data":[{"id":"ca-1","name":"web-app","status":"DEPLOYING"}]}`)
			} else {
				io.WriteString(rec, `{"data":[]}`)
			}
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	root := t.TempDir()
	r1 := asyncReceiptRegistry(t, root, raProject, "k-ca", "s-ca", api)
	args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}

	// First call: HTTP 500 + empty list -> leaves sent+ended intent without ID.
	if _, text, isErr := callNamed(t, r1, "ca_deploy", args); !isErr || posts.Load() != 1 {
		t.Fatalf("first ca_deploy: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
	}
	pending := intent.Pending(intent.Dir(root))
	if len(pending) != 1 || !pending[0].Sent || !pending[0].Ended {
		t.Fatalf("expected 1 sent+ended intent, got %+v", pending)
	}

	checkUncertainHint := func(phase string, r *Registry) {
		t.Helper()
		origLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(origLang) })
		for _, tc := range []struct {
			lang      string
			wantParts []string
			forbid    []string
		}{
			{
				lang:      i18n.EN,
				wantParts: []string{"ca_get", "operator", pending[0].ID},
				forbid:    []string{"close intent", "explicitly before retrying"},
			},
			{
				lang:      i18n.RU,
				wantParts: []string{"ca_get", "оператор", pending[0].ID},
				forbid:    []string{"явно закройте намерение", "перед повтором"},
			},
		} {
			i18n.SetLang(tc.lang)
			m, text, isErr := callNamed(t, r, "ca_deploy", args)
			if !isErr || posts.Load() != 1 {
				t.Fatalf("%s (%s): isErr=%v posts=%d\n%s", phase, tc.lang, isErr, posts.Load(), text)
			}
			if m["status"] != "confirmation_required" || m["next_tool"] != "ca_get" {
				t.Fatalf("%s (%s): expected confirmation_required with ca_get read step, got: %s", phase, tc.lang, text)
			}
			if nextArgs, _ := m["next_args"].(map[string]any); nextArgs["name"] != "web-app" {
				t.Fatalf("%s (%s): expected next_args.name=web-app, got: %s", phase, tc.lang, text)
			}
			msg, _ := m["message"].(string)
			for _, want := range tc.wantParts {
				if !strings.Contains(msg, want) {
					t.Fatalf("%s (%s): message missing %q: %q", phase, tc.lang, want, msg)
				}
			}
			for _, bad := range tc.forbid {
				if strings.Contains(msg, bad) {
					t.Fatalf("%s (%s): message must not suggest %q: %q", phase, tc.lang, bad, msg)
				}
			}
		}
		i18n.SetLang(origLang)
	}

	// Restart (new Registry, same state dir) with list still empty: must NOT send a 2nd POST.
	r2 := asyncReceiptRegistry(t, root, raProject, "k-ca", "s-ca", api)
	checkUncertainHint("before manual diagnostic decision", r2)

	// Record a local manual diagnostic decision where supported (Unix): the
	// retry barrier MUST remain active (POST=1) with the same honest guidance.
	if intent.ManualCloseSupported() == nil {
		cfg := config.Config{Profile: "default", ProjectID: raProject, KeyID: "k-ca", Secret: "s-ca"}
		load := func() (*intent.ManualSnapshot, error) {
			return intent.PreviewManual(root, pending[0].ID, cfg.Profile)
		}
		snap, err := load()
		if err != nil {
			t.Fatalf("PreviewManual: %v", err)
		}
		defer snap.Close()
		owner := intent.ManualOwnerFromConfig(cfg)
		if err := snap.Eligible(owner, cfg.ProjectID); err != nil {
			t.Fatalf("Eligible: %v", err)
		}
		if err := CheckManualIntentScope(snap.Record, cfg); err != nil {
			t.Fatalf("CheckManualIntentScope: %v", err)
		}
		if err := snap.Apply(t.Context(), load); err != nil {
			t.Fatalf("Apply manual decision: %v", err)
		}
		if marked, err := snap.Marked(); err != nil || !marked {
			t.Fatalf("expected manual decision to be recorded: marked=%v err=%v", marked, err)
		}
		rAfterClose := asyncReceiptRegistry(t, root, raProject, "k-ca", "s-ca", api)
		checkUncertainHint("after manual diagnostic decision", rAfterClose)
	}

	// Once the app shows up in ca_list, repeat reports it and still keeps POST=1.
	mu.Lock()
	listed = true
	mu.Unlock()
	r3 := asyncReceiptRegistry(t, root, raProject, "k-ca", "s-ca", api)
	m3, text3, isErr3 := callNamed(t, r3, "ca_deploy", args)
	if isErr3 || posts.Load() != 1 || m3["next_tool"] != "ca_get" || m3["existing_id"] != "ca-1" {
		t.Fatalf("repeat after app appears in list: isErr=%v posts=%d\n%s", isErr3, posts.Load(), text3)
	}
}

// Corrupting or making unreadable the exact made/ receipt for ca_deploy must
// stop a second POST instead of treating the file as absent.
func TestCADeploy_CorruptedExactMadeReceiptStopsSecondPost(t *testing.T) {
	faultToolsIsolate(t)
	for _, tc := range []struct {
		name         string
		projectBound bool
		corrupt      func(t *testing.T, path string)
	}{
		{
			name: "invalid_json",
			corrupt: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(`{"tool":`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "truncated_empty_object",
			corrupt: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "started_at_without_payload",
			corrupt: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(`{"started_at":"2026-12-12T00:00:00Z"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "foreign_tool",
			corrupt: func(t *testing.T, path string) {
				if err := os.WriteFile(path, []byte(`{"tool":"vpc_route_create","id":"x","started_at":"2026-12-12T00:00:00Z","next":"ca_list"}`), 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name:         "project_bound_missing_tool",
			projectBound: true,
			corrupt: func(t *testing.T, path string) {
				raw, err := os.ReadFile(path)
				if err != nil {
					t.Fatal(err)
				}
				var m map[string]any
				if err := json.Unmarshal(raw, &m); err != nil {
					t.Fatal(err)
				}
				delete(m, "tool")
				out, err := json.Marshal(m)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, out, 0o600); err != nil {
					t.Fatal(err)
				}
			},
		},
		{
			name: "non_regular_directory",
			corrupt: func(t *testing.T, path string) {
				if err := os.Remove(path); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(path, 0o700); err != nil {
					t.Fatal(err)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var posts atomic.Int32
			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				switch {
				case req.Method == http.MethodPost && req.URL.Path == "/v2/containers":
					n := posts.Add(1)
					fmt.Fprintf(rec, `{"id":"op-ca-%d","done":false}`, n)
				case req.Method == http.MethodGet && req.URL.Path == "/v2/containers":
					io.WriteString(rec, `{"data":[]}`)
				default:
					http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
				}
				return rec.Result(), nil
			})
			root := t.TempDir()
			r := asyncReceiptRegistry(t, root, raProject, "k-ca", "s-ca", api)
			args := map[string]any{"name": "web-app", "image": "nginx:1.27", "confirmed": true}
			ctx := context.Background()
			if tc.projectBound {
				r.SetProjectBound()
				r.projects = projectscope.New([]string{raProject})
				ctx = withCallProject(ctx, raProject)
			}
			tl, _ := r.Lookup("ca_deploy")
			if text, isErr := tl.Handler(ctx, args); isErr || posts.Load() != 1 {
				t.Fatalf("first ca_deploy: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
			}
			files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
			if err != nil || len(files) != 1 {
				t.Fatalf("expected 1 made/ file, got %v (err=%v)", files, err)
			}
			tc.corrupt(t, files[0])

			text2, isErr2 := tl.Handler(ctx, args)
			if !isErr2 || posts.Load() != 1 {
				t.Fatalf("repeat after %s corruption: isErr=%v posts=%d\n%s", tc.name, isErr2, posts.Load(), text2)
			}
		})
	}
}

// A late unconfirmed preview of cert_issue_le that started reading failed
// operation A must not delete the newer receipt B written by a confirmed call
// at the same path; receipt B must remain and total POSTs must stay 2.
func TestAsyncCertIssueLE_LateUnconfirmedPreviewPreservesNewGeneration(t *testing.T) {
	faultToolsIsolate(t)
	const (
		opA = "00000000-0000-4000-8000-00000000c101"
		opB = "00000000-0000-4000-8000-00000000c102"
	)
	var posts atomic.Int32
	var opAPolls atomic.Int32
	previewInPoll := make(chan struct{})
	releasePreview := make(chan struct{})

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
			io.WriteString(rec, `{"data":[]}`)
		case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
			n := posts.Add(1)
			if n == 1 {
				fmt.Fprintf(rec, `{"id":%q,"done":false}`, opA)
			} else {
				fmt.Fprintf(rec, `{"id":%q,"done":false}`, opB)
			}
		case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+opA:
			if opAPolls.Add(1) == 1 {
				close(previewInPoll)
				<-releasePreview
			}
			fmt.Fprintf(rec, `{"id":%q,"done":true,"error":{"code":9,"message":"op A failed"}}`, opA)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+opB:
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, opB)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	root := t.TempDir()
	r := asyncReceiptRegistry(t, root, raProject, "k-cert", "s-cert", api)
	confirmedArgs := map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true}
	previewArgs := map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}}

	// 1. Issue operation A -> receipt A written.
	if _, text, isErr := callNamed(t, r, "cert_issue_le", confirmedArgs); isErr || posts.Load() != 1 {
		t.Fatalf("first cert_issue_le: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
	}

	// 2. Start unconfirmed preview; it reads receipt A and blocks on GET opA.
	previewDone := make(chan struct{})
	go func() {
		defer close(previewDone)
		_, _, _ = callNamed(t, r, "cert_issue_le", previewArgs)
	}()
	<-previewInPoll

	// 3. Confirmed call retires failed opA and issues opB -> receipt B at same path.
	if _, text, isErr := callNamed(t, r, "cert_issue_le", confirmedArgs); isErr || posts.Load() != 2 {
		t.Fatalf("second cert_issue_le (opB): isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
	}

	// 4. Release the late preview; it must NOT delete receipt B.
	close(releasePreview)
	<-previewDone

	files, err := filepath.Glob(filepath.Join(MadeDir(root), "*.json"))
	if err != nil || len(files) != 1 {
		t.Fatalf("expected receipt B to remain (1 file), got %v (err=%v)", files, err)
	}
	raw, err := os.ReadFile(files[0])
	if err != nil {
		t.Fatal(err)
	}
	var mc madeCall
	if err := json.Unmarshal(raw, &mc); err != nil || mc.OperationID != opB {
		t.Fatalf("expected remaining receipt for %s, got %+v (err=%v)", opB, mc, err)
	}

	// 5. Next confirmed call must reuse receipt B (waiting) and keep total POSTs = 2.
	m3, text3, isErr3 := callNamed(t, r, "cert_issue_le", confirmedArgs)
	if isErr3 || posts.Load() != 2 || m3["status"] != "waiting" {
		t.Fatalf("third cert_issue_le: isErr=%v posts=%d\n%s", isErr3, posts.Load(), text3)
	}
}

// When ca_deploy sends env values, a terminal failure inside HTTP 200 must
// redact service error.message and drop platform_code across MCP and CLI Caller
// surfaces in both EN and RU locales.
func TestCADeploy_WithEnvHTTP200TerminalFailureRedactsSecret(t *testing.T) {
	faultToolsIsolate(t)
	const sentinel = "CONTROL-ENV-TOKEN-4829"
	for _, lang := range []string{"en", "ru"} {
		t.Run(lang, func(t *testing.T) {
			i18n.SetLang(lang)
			t.Cleanup(func() { i18n.SetLang("en") })

			api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				rec := httptest.NewRecorder()
				rec.Header().Set("Content-Type", "application/json")
				if req.Method == http.MethodPost && req.URL.Path == "/v2/containers" {
					fmt.Fprintf(rec, `{"id":"op-env-fail","done":true,"error":{"code":"BAD_ENV_%s","message":"invalid env value %s"}}`, sentinel, sentinel)
					return rec.Result(), nil
				}
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
				return rec.Result(), nil
			})

			root := t.TempDir()
			r := asyncReceiptRegistry(t, root, raProject, "k-ca", "s-ca", api)
			tl, ok := r.Lookup("ca_deploy")
			if !ok {
				t.Fatal("ca_deploy tool missing")
			}
			args := map[string]any{
				"name":      "secret-app",
				"image":     "nginx:1.27",
				"env":       map[string]any{"API_TOKEN": sentinel},
				"confirmed": true,
			}

			// MCP surface (no Caller).
			textMCP, isErrMCP := tl.Handler(context.Background(), args)
			if !isErrMCP {
				t.Fatalf("MCP: expected error, got %s", textMCP)
			}
			if strings.Contains(textMCP, sentinel) {
				t.Fatalf("MCP leaked env sentinel in %s: %s", lang, textMCP)
			}
			mMCP := parseAnswer(t, textMCP)
			if mMCP["platform_code"] != nil || mMCP[apiRefusedField] != nil {
				t.Fatalf("MCP leaked platform_code or internal field: %s", textMCP)
			}

			// CLI Caller surface.
			caller := &Caller{}
			textCLI, isErrCLI := tl.Handler(WithCaller(context.Background(), caller), args)
			if !isErrCLI {
				t.Fatalf("CLI: expected error, got %s", textCLI)
			}
			if strings.Contains(textCLI, sentinel) {
				t.Fatalf("CLI text leaked env sentinel in %s: %s", lang, textCLI)
			}
			if caller.Err != nil && strings.Contains(caller.Err.Error(), sentinel) {
				t.Fatalf("CLI Caller.Err leaked env sentinel in %s: %v", lang, caller.Err)
			}
			if mCLI := parseAnswer(t, textCLI); mCLI["platform_code"] != nil {
				t.Fatalf("CLI leaked platform_code: %s", textCLI)
			}

			// No made/ receipts left behind.
			if files, _ := filepath.Glob(filepath.Join(MadeDir(root), "*.json")); len(files) != 0 {
				t.Fatalf("expected 0 made/ files after terminal refusal, got %v", files)
			}
		})
	}
}

// Sequence: vpc_route_create (with made/) -> vpc_route_delete -> separate
// successful vpc_operation -> repeat vpc_route_delete while vpc_routes lags.
// Must keep POST=1, DELETE=1, poll=1, made=0, and return status=deleted.
func TestRouteDelete_MadeReceiptSeparatePollThenLaggingListSendsOneDelete(t *testing.T) {
	faultToolsIsolate(t)
	const (
		routeID  = "00000000-0000-4000-8000-00000000a101"
		createOp = "00000000-0000-4000-8000-00000000c201"
		deleteOp = "00000000-0000-4000-8000-00000000d201"
	)
	var mu sync.Mutex
	routeListed := false
	var posts, deletes, delPolls atomic.Int32

	routeListPath := "/v1/vpcs/" + faultVPC + "/routes/static"
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == routeListPath:
			mu.Lock()
			show := routeListed
			mu.Unlock()
			if show {
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"10.99.0.0/24"}]}`, routeID)
			} else {
				io.WriteString(rec, `{"routes":[]}`)
			}
		case req.Method == http.MethodPost && req.URL.Path == routeListPath:
			posts.Add(1)
			fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, createOp, routeID)
		case req.Method == http.MethodDelete && req.URL.Path == routeListPath+"/"+routeID:
			deletes.Add(1)
			fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":%q}`, deleteOp, routeID)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+deleteOp:
			delPolls.Add(1)
			fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q}`, deleteOp, routeID)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	root := t.TempDir()
	r := asyncReceiptRegistry(t, root, raProject, "k-vpc", "s-vpc", api)

	// 1. Create route -> writes made/ receipt.
	createArgs := map[string]any{"vpc_id": faultVPC, "subnet": "10.99.0.0/24", "next_hop_vip_id": resOther, "confirmed": true}
	if _, text, isErr := callNamed(t, r, "vpc_route_create", createArgs); isErr || posts.Load() != 1 {
		t.Fatalf("vpc_route_create: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
	}
	mu.Lock()
	routeListed = true
	mu.Unlock()

	// 2. Delete route -> DELETE=1, binds deleteOp on made/.
	delArgs := map[string]any{"vpc_id": faultVPC, "route_id": routeID, "confirmed": true}
	if _, text, isErr := callNamed(t, r, "vpc_route_delete", delArgs); isErr || deletes.Load() != 1 {
		t.Fatalf("first vpc_route_delete: isErr=%v deletes=%d\n%s", isErr, deletes.Load(), text)
	}

	// 3. Separate vpc_operation poll succeeds -> persists succeeded evidence in deleting/ and retires made/.
	if _, text, isErr := callNamed(t, r, "vpc_operation", map[string]any{"operation_id": deleteOp}); isErr || delPolls.Load() != 1 {
		t.Fatalf("vpc_operation: isErr=%v polls=%d\n%s", isErr, delPolls.Load(), text)
	}
	if madeFiles, _ := filepath.Glob(filepath.Join(MadeDir(root), "*.json")); len(madeFiles) != 0 {
		t.Fatalf("expected made=0 after separate poll, got %v", madeFiles)
	}

	// 4. Repeat vpc_route_delete while vpc_routes still lags (route still listed) -> DELETE must stay 1.
	m2, text2, isErr2 := callNamed(t, r, "vpc_route_delete", delArgs)
	if isErr2 || posts.Load() != 1 || deletes.Load() != 1 || delPolls.Load() != 1 {
		t.Fatalf("repeat delete after separate poll: isErr=%v posts=%d deletes=%d polls=%d\n%s", isErr2, posts.Load(), deletes.Load(), delPolls.Load(), text2)
	}
	if m2["status"] != "deleted" {
		t.Fatalf("expected status=deleted from succeeded evidence, got: %s", text2)
	}

	// 5. Fresh complete route list without the route reconciles deleting/.
	mu.Lock()
	routeListed = false
	mu.Unlock()
	if _, text, isErr := callNamed(t, r, "vpc_routes", map[string]any{"vpc_id": faultVPC}); isErr {
		t.Fatalf("vpc_routes reconcile: %s", text)
	}
	if delFiles, _ := filepath.Glob(filepath.Join(networkDeleteDir(root), "*.json")); len(delFiles) != 0 {
		t.Fatalf("expected deleting=0 after fresh complete list, got %v", delFiles)
	}
}

// For pg_backup_create, the operation's resource_id may name the parent cluster
// while the receipt holds the backup_id learned from the backup list. A
// terminal failure with exact op ID and resource_id=cluster_id must retire the
// receipt and permit retry, while an unrelated resource_id must still be rejected.
func TestPGBackupCreate_OperationParentClusterIDTerminalFailureRetiresReceipt(t *testing.T) {
	faultToolsIsolate(t)
	const (
		clusterID = "00000000-0000-4000-8000-00000000a010"
		backupID  = "00000000-0000-4000-8000-00000000b010"
		op1       = "00000000-0000-4000-8000-00000000c010"
		op2       = "00000000-0000-4000-8000-00000000c020"
	)

	t.Run("parent_cluster_id_allowed", func(t *testing.T) {
		var mu sync.Mutex
		showBackup := false
		var posts, opReads atomic.Int32

		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/clusters/"+clusterID+"/backups":
				mu.Lock()
				show := showBackup
				mu.Unlock()
				if show {
					fmt.Fprintf(rec, `{"backups":[{"id":%q,"name":"nightly","status":"CREATING"}]}`, backupID)
				} else {
					io.WriteString(rec, `{"backups":[]}`)
				}
			case req.Method == http.MethodPost && req.URL.Path == "/v1/clusters/"+clusterID+"/backups":
				n := posts.Add(1)
				if n == 1 {
					mu.Lock()
					showBackup = true
					mu.Unlock()
					fmt.Fprintf(rec, `{"id":%q,"done":false,"resource_id":%q}`, op1, clusterID)
				} else {
					fmt.Fprintf(rec, `{"id":%q,"done":false,"resource_id":%q}`, op2, clusterID)
				}
			case req.Method == http.MethodGet && req.URL.Path == "/v1/operations/"+op1:
				opReads.Add(1)
				fmt.Fprintf(rec, `{"id":%q,"done":true,"resource_id":%q,"error":{"code":13,"message":"backup failed"}}`, op1, clusterID)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		root := t.TempDir()
		r := asyncReceiptRegistry(t, root, raProject, "k-pg", "s-pg", api)
		args := map[string]any{"cluster_id": clusterID, "name": "nightly", "confirmed": true}

		m1, text1, isErr1 := callNamed(t, r, "pg_backup_create", args)
		if isErr1 || posts.Load() != 1 || m1["backup_id"] != backupID {
			t.Fatalf("first pg_backup_create: isErr=%v posts=%d backup_id=%v\n%s", isErr1, posts.Load(), m1["backup_id"], text1)
		}

		// Backup disappears from list; op1 reports terminal failure with resource_id=clusterID.
		mu.Lock()
		showBackup = false
		mu.Unlock()

		m2, text2, isErr2 := callNamed(t, r, "pg_backup_create", args)
		if isErr2 || opReads.Load() != 1 || posts.Load() != 2 || m2["operation_id"] != op2 {
			t.Fatalf("retry pg_backup_create after terminal failure: isErr=%v opReads=%d posts=%d\n%s", isErr2, opReads.Load(), posts.Load(), text2)
		}
	})

	t.Run("unrelated_resource_id_still_rejected", func(t *testing.T) {
		var mu sync.Mutex
		showBackup := false
		var posts, opReads atomic.Int32

		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/clusters/"+clusterID+"/backups":
				mu.Lock()
				show := showBackup
				mu.Unlock()
				if show {
					fmt.Fprintf(rec, `{"backups":[{"id":%q,"name":"nightly","status":"CREATING"}]}`, backupID)
				} else {
					io.WriteString(rec, `{"backups":[]}`)
				}
			case req.Method == http.MethodPost && req.URL.Path == "/v1/clusters/"+clusterID+"/backups":
				posts.Add(1)
				mu.Lock()
				showBackup = true
				mu.Unlock()
				fmt.Fprintf(rec, `{"id":%q,"done":false,"resource_id":%q}`, op1, clusterID)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/operations/"+op1:
				opReads.Add(1)
				fmt.Fprintf(rec, `{"id":%q,"done":true,"resource_id":"00000000-0000-4000-8000-00000000ffff","error":{"code":13,"message":"foreign cluster"}}`, op1)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		root := t.TempDir()
		r := asyncReceiptRegistry(t, root, raProject, "k-pg", "s-pg", api)
		args := map[string]any{"cluster_id": clusterID, "name": "nightly", "confirmed": true}
		if _, text, isErr := callNamed(t, r, "pg_backup_create", args); isErr || posts.Load() != 1 {
			t.Fatalf("first pg_backup_create: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
		}
		mu.Lock()
		showBackup = false
		mu.Unlock()

		m2, text2, isErr2 := callNamed(t, r, "pg_backup_create", args)
		if isErr2 || opReads.Load() != 1 || posts.Load() != 1 || m2["status"] != "waiting" {
			t.Fatalf("unrelated resource_id should stay waiting with POST=1: isErr=%v opReads=%d posts=%d\n%s", isErr2, opReads.Load(), posts.Load(), text2)
		}
	})
}

// In project-bound MCP mode, a signed receipt from another service group
// (e.g. vpc_route_create) must never register an operation owner in group
// "cert" through either direct recovery or the repeat path.
func TestRepeatCertIssueLE_ProjectBoundRejectsForeignServiceReceipt(t *testing.T) {
	faultToolsIsolate(t)
	const opForeign = "00000000-0000-4000-8000-00000000f901"
	var posts, certOpReads atomic.Int32
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
			io.WriteString(rec, `{"data":[]}`)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+opForeign:
			certOpReads.Add(1)
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, opForeign)
		case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
			posts.Add(1)
			fmt.Fprintf(rec, `{"id":"00000000-0000-4000-8000-00000000c999","done":false}`)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	root := t.TempDir()
	r := asyncReceiptRegistry(t, root, raProject, "k-bound", "s-bound", api)
	r.SetProjectBound()
	r.projects = projectscope.New([]string{raProject})
	eng, err := r.engineFor(withCallProject(context.Background(), raProject), nil)
	if err != nil {
		t.Fatal(err)
	}

	// Build a validly signed vpc_route_create receipt whose Next claims cert_operation.
	foreignMC := madeCall{
		Tool:           "vpc_route_create",
		Name:           "site-cert",
		Target:         "vpc_id=" + faultVPC,
		ProjectID:      raProject,
		Key:            eng.Maker(),
		KeyFingerprint: makerFingerprint(eng),
		OperationID:    opForeign,
		Next:           "cert_operation",
		NextArgs:       map[string]any{"operation_id": opForeign},
		StartedAt:      time.Now(),
	}
	foreignMC.OperationMAC = foreignMC.operationMAC(eng)

	// 1. Unified validator rejects mismatched tool/group.
	if _, ok := r.verifySignedOperationReceipt(t.Context(), foreignMC, "cert_issue_le", "cert", opForeign, eng); ok {
		t.Fatal("verifySignedOperationReceipt accepted a vpc_route_create receipt for cert_issue_le/cert")
	}

	// 2. Direct answerMadeRepeat must not register an owner in group "cert" and must fall back to cert_list.
	ctx := withCallProject(context.Background(), raProject)
	args := map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}, "project_id": raProject, "confirmed": true}
	text, _, ok := r.answerMadeRepeat(ctx, "cert_issue_le", "site-cert", args, eng, foreignMC, func() {})
	if !ok {
		t.Fatal("expected answerMadeRepeat to answer without falling through")
	}
	if _, known := r.ops.lookup("cert", opForeign); known {
		t.Fatal("foreign vpc_route_create receipt registered an operation owner in group cert")
	}
	if m := parseAnswer(t, text); m["next_tool"] != "cert_list" {
		t.Fatalf("expected fallback to cert_list, got: %s", text)
	}
	if certOpReads.Load() != 0 {
		t.Fatalf("cert_operation was polled %d times for a foreign receipt", certOpReads.Load())
	}

	// 3. Planting the foreign receipt at cert_issue_le's exact made/ path stops the write
	// and does not recover cert_operation via savedNetworkOperation.
	key := projectMadeKey(madeKey("cert_issue_le", r.canonArgs("cert_issue_le", args), "site-cert", ""), raProject)
	if err := os.MkdirAll(MadeDir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(foreignMC)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(MadeDir(root), key), raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, found := r.savedNetworkOperation(ctx, "cert", opForeign); found {
		t.Fatal("savedNetworkOperation recovered cert operation from a vpc_route_create receipt")
	}
	tl, _ := r.Lookup("cert_issue_le")
	_, isErr := tl.Handler(ctx, args)
	if !isErr || posts.Load() != 0 {
		t.Fatalf("expected stop with 0 POSTs on foreign receipt at exact path: isErr=%v posts=%d", isErr, posts.Load())
	}
}

// clearStandaloneDelete must compare against the pre-plan snapshot in the
// DeleteOperation terminal branch as well, never removing a receipt that
// appeared after planning began.
func TestRouteDelete_ClearStandaloneDeletePreservesNewerOperationReceipt(t *testing.T) {
	faultToolsIsolate(t)
	const (
		routeID  = "00000000-0000-4000-8000-00000000a301"
		deleteOp = "00000000-0000-4000-8000-00000000d301"
	)
	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		if req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+deleteOp {
			fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q}`, deleteOp, routeID)
			return rec.Result(), nil
		}
		http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		return rec.Result(), nil
	})
	root := t.TempDir()
	r := asyncReceiptRegistry(t, root, raProject, "k-vpc", "s-vpc", api)
	eng, err := r.engineFor(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	target := "vpc_id=" + faultVPC
	fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, routeID)
	mc := r.newStandaloneDeleteReceipt(t.Context(), eng, raProject, "vpc_route_create", target, routeID, "", deleteOp)
	raw, err := r.writeStandaloneDeleteLocked(root, true, fileKey, mc)
	if err != nil {
		t.Fatal(err)
	}
	receiptPath := filepath.Join(networkDeleteDir(root), fileKey)

	// Without a matching pre-plan snapshot (receipt appeared after plan started),
	// the receipt MUST survive even when its operation is terminal.
	_, _ = r.clearStandaloneDelete(context.Background(), eng, raProject, "vpc_route_create", target, routeID, nil, nil)
	if _, err := os.Stat(receiptPath); err != nil {
		t.Fatalf("newer DeleteOperation receipt was deleted despite absent pre-plan snapshot: %v", err)
	}

	// With the matching pre-plan snapshot digest, the terminal receipt IS retired.
	prePlan := map[string][32]byte{fileKey: sha256.Sum256(raw)}
	_, _ = r.clearStandaloneDelete(context.Background(), eng, raProject, "vpc_route_create", target, routeID, prePlan, nil)
	if _, err := os.Stat(receiptPath); !os.IsNotExist(err) {
		t.Fatalf("expected pre-plan DeleteOperation receipt to be retired, stat err=%v", err)
	}
}

// When the made/ delete-poll success branch releases the lock during the HTTP
// poll, a new generation written to deleting/ during that poll must NOT be
// overwritten when the poll completes, AND the public response must reflect
// the current generation (or a safe read step on uncertainty) rather than a
// stale status=deleted for the older operation.
func TestRouteDelete_MadeSuccessPollPreservesConcurrentNewGeneration(t *testing.T) {
	faultToolsIsolate(t)
	const (
		routeID  = "00000000-0000-4000-8000-00000000a401"
		createOp = "00000000-0000-4000-8000-00000000c401"
		oldDelOp = "00000000-0000-4000-8000-00000000d401"
		newDelOp = "00000000-0000-4000-8000-00000000d402"
	)
	routeListPath := "/v1/vpcs/" + faultVPC + "/routes/static"

	runCase := func(t *testing.T, injectConcurrent func(t *testing.T, r *Registry, eng *engine.Engine, root, target, fileKey string) []byte, wantOp, wantNextTool string) {
		t.Helper()
		inPoll := make(chan struct{})
		releasePoll := make(chan struct{})

		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == routeListPath:
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"10.88.0.0/24"}]}`, routeID)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/operations/"+oldDelOp:
				close(inPoll)
				<-releasePoll
				fmt.Fprintf(rec, `{"id":%q,"done":true,"resourceId":%q}`, oldDelOp, routeID)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})

		root := t.TempDir()
		r := asyncReceiptRegistry(t, root, raProject, "k-vpc", "s-vpc", api)
		eng, err := r.engineFor(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		target := "vpc_id=" + faultVPC

		// Seed a signed made/ receipt with oldDelOp already bound.
		mc := madeCall{
			Tool:            "vpc_route_create",
			Name:            "10.88.0.0/24",
			Target:          target,
			ProjectID:       raProject,
			Key:             eng.Maker(),
			KeyFingerprint:  makerFingerprint(eng),
			ID:              routeID,
			OperationID:     createOp,
			DeleteOperation: oldDelOp,
			DeleteStartedAt: time.Now().UnixNano(),
			Next:            "vpc_operation",
			NextArgs:        map[string]any{"operation_id": createOp},
			StartedAt:       time.Now(),
		}
		mc.OperationMAC = mc.operationMAC(eng)
		mc.DeleteMAC = mc.deleteMAC(eng)
		if !r.saveMade(t.Context(), MadeDir(root), networkMadeKey(mc), mc, eng) {
			t.Fatal("failed to save seeded made/ receipt")
		}

		var (
			gotMap  map[string]any
			gotText string
			gotErr  bool
		)
		doneCh := make(chan struct{})
		go func() {
			defer close(doneCh)
			gotMap, gotText, gotErr = callNamed(t, r, "vpc_route_delete", map[string]any{"vpc_id": faultVPC, "route_id": routeID, "confirmed": true})
		}()
		<-inPoll

		// While oldDelOp is polling with lock released, write a newer generation to deleting/.
		fileKey := standaloneDeleteKey("vpc_route_create", raProject, target, routeID)
		newerBytes := injectConcurrent(t, r, eng, root, target, fileKey)

		close(releasePoll)
		<-doneCh

		gotBytes, err := os.ReadFile(filepath.Join(networkDeleteDir(root), fileKey))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(gotBytes, newerBytes) {
			t.Fatalf("new generation in deleting/ was overwritten during made/ poll:\ngot:  %s\nwant: %s", gotBytes, newerBytes)
		}
		if gotErr {
			t.Fatalf("expected non-error progress response, got error: %s", gotText)
		}
		if gotMap["status"] != "deleting" {
			t.Fatalf("expected status=deleting for concurrent generation (never stale deleted), got: %s", gotText)
		}
		if gotMap["next_tool"] != wantNextTool {
			t.Fatalf("expected next_tool=%q, got: %s", wantNextTool, gotText)
		}
		if wantOp != "" {
			if gotMap["operation_id"] != wantOp {
				t.Fatalf("expected operation_id=%q, got: %s", wantOp, gotText)
			}
			if nextArgs, _ := gotMap["next_args"].(map[string]any); nextArgs["operation_id"] != wantOp {
				t.Fatalf("expected next_args.operation_id=%q, got: %s", wantOp, gotText)
			}
		} else {
			if _, hasOp := gotMap["operation_id"]; hasOp {
				t.Fatalf("expected no stale operation_id on uncertain read step, got: %s", gotText)
			}
			if nextArgs, _ := gotMap["next_args"].(map[string]any); nextArgs["vpc_id"] != faultVPC {
				t.Fatalf("expected next_args.vpc_id=%q, got: %s", faultVPC, gotText)
			}
		}
	}

	t.Run("pending_generation_B", func(t *testing.T) {
		runCase(t, func(t *testing.T, r *Registry, eng *engine.Engine, root, target, fileKey string) []byte {
			newerMC := r.newStandaloneDeleteReceipt(t.Context(), eng, raProject, "vpc_route_create", target, routeID, "", newDelOp)
			b, err := r.writeStandaloneDeleteLocked(root, true, fileKey, newerMC)
			if err != nil {
				t.Fatal(err)
			}
			return b
		}, newDelOp, "vpc_operation")
	})

	t.Run("uncertain_corrupted_generation_B", func(t *testing.T) {
		runCase(t, func(t *testing.T, _ *Registry, _ *engine.Engine, root, _, fileKey string) []byte {
			dir := networkDeleteDir(root)
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			raw := []byte(`{"tool":"vpc_route_create"`)
			if err := os.WriteFile(filepath.Join(dir, fileKey), raw, 0o600); err != nil {
				t.Fatal(err)
			}
			return raw
		}, "", "vpc_routes")
	})
}

// intent.ReadRecordsContext bounds single file size and honors cancellation,
// and snapshotStandaloneTargetBeforePlan retains only the requested target's
// digest instead of holding all deleting/ files in memory.
func TestAsyncReceiptRead_IntentSizeLimitContextCancelAndTargetScopedSnapshot(t *testing.T) {
	faultToolsIsolate(t)
	root := t.TempDir()
	r := asyncReceiptRegistry(t, root, raProject, "k-lim", "s-lim", roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		io.WriteString(rec, `{}`)
		return rec.Result(), nil
	}))
	eng, err := r.engineFor(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}

	// 1. Oversized intent file (>64 KiB) returns ErrFileTooLarge from ReadRecordsContext.
	if err := os.MkdirAll(intent.Dir(root), 0o700); err != nil {
		t.Fatal(err)
	}
	bigIntent := filepath.Join(intent.Dir(root), "aabbccddeeff0011.json")
	if err := os.WriteFile(bigIntent, bytes.Repeat([]byte("a"), 70*1024), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := intent.ReadRecordsContext(context.Background(), intent.Dir(root), nil); !errors.Is(err, config.ErrFileTooLarge) {
		t.Fatalf("ReadRecordsContext oversized err = %v, want ErrFileTooLarge", err)
	}

	// 2. Cancelled context stops ReadRecordsContext immediately.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := intent.ReadRecordsContext(cancelled, intent.Dir(root), nil); !errors.Is(err, context.Canceled) {
		t.Fatalf("ReadRecordsContext cancelled err = %v, want context.Canceled", err)
	}

	// 3. snapshotStandaloneTargetBeforePlan retains only the single target route,
	// even when deleting/ contains receipts for several other routes.
	target := "vpc_id=" + faultVPC
	wantRoute := "00000000-0000-4000-8000-00000000a501"
	var wantKey string
	var wantDigest [32]byte
	for i := 1; i <= 5; i++ {
		rid := fmt.Sprintf("00000000-0000-4000-8000-00000000a50%d", i)
		fk := standaloneDeleteKey("vpc_route_create", raProject, target, rid)
		mc := r.newStandaloneDeleteReceipt(t.Context(), eng, raProject, "vpc_route_create", target, rid, deleteSucceededMarker, fmt.Sprintf("op-%d", i))
		data, err := r.writeStandaloneDeleteLocked(root, true, fk, mc)
		if err != nil {
			t.Fatal(err)
		}
		if rid == wantRoute {
			wantKey = fk
			wantDigest = sha256.Sum256(data)
		}
	}
	snaps, err := r.snapshotStandaloneTargetBeforePlan(context.Background(), "vpc_route_create", target, wantRoute)
	if err != nil {
		t.Fatalf("snapshotStandaloneTargetBeforePlan: %v", err)
	}
	if len(snaps) != 1 || snaps[wantKey] != wantDigest {
		t.Fatalf("expected only target route digest (%d entries), got %d entries", 1, len(snaps))
	}
	// With callProject set, fast-path returns the same single target digest.
	snapsScoped, err := r.snapshotStandaloneTargetBeforePlan(withCallProject(context.Background(), raProject), "vpc_route_create", target, wantRoute)
	if err != nil || len(snapsScoped) != 1 || snapsScoped[wantKey] != wantDigest {
		t.Fatalf("scoped snapshotStandaloneTargetBeforePlan: err=%v len=%d", err, len(snapsScoped))
	}
}

// When acquiring LockCreate fails on completion, made/ must NOT be published
// without the lock; instead the sent intent is kept with accepted identifiers
// so the next call stays protected against sending a second POST.
func TestAsyncCertIssueLE_PublishLockFailureKeepsSentIntentAndPreventsSecondPost(t *testing.T) {
	faultToolsIsolate(t)
	oldTimeout := madePublishLockTimeout
	madePublishLockTimeout = 80 * time.Millisecond
	t.Cleanup(func() { madePublishLockTimeout = oldTimeout })

	const opID = "00000000-0000-4000-8000-00000000c501"
	var posts atomic.Int32
	var opPolls atomic.Int32
	root := t.TempDir()
	scope := madeCreateLockScope("cert_issue_le", raProject, "site-cert")
	var heldLock *os.File
	var heldLockMu sync.Mutex

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/certificate":
			io.WriteString(rec, `{"data":[]}`)
		case req.Method == http.MethodPost && req.URL.Path == "/v1/certificate:issue_lenc_cert":
			posts.Add(1)
			// Hold the target create lock across completion so end() cannot
			// acquire LockCreate when attempting to publish made/.
			l, err := intent.LockCreate(context.Background(), intent.Dir(root), scope)
			if err != nil {
				t.Errorf("LockCreate during POST: %v", err)
			} else {
				heldLockMu.Lock()
				heldLock = l
				heldLockMu.Unlock()
			}
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
		case req.Method == http.MethodGet && req.URL.Path == "/v1/operation/"+opID:
			opPolls.Add(1)
			fmt.Fprintf(rec, `{"id":%q,"done":false}`, opID)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})
	t.Cleanup(func() {
		heldLockMu.Lock()
		if heldLock != nil {
			_ = heldLock.Close()
			heldLock = nil
		}
		heldLockMu.Unlock()
	})

	r1 := asyncReceiptRegistry(t, root, raProject, "k-cert-lock", "s-cert-lock", api)
	args := map[string]any{"name": "site-cert", "dns_names": []any{"site.example.com"}, "confirmed": true}

	// 1. First confirmed call sends POST=1, but LockCreate times out during completion.
	if _, text, isErr := callNamed(t, r1, "cert_issue_le", args); isErr || posts.Load() != 1 {
		t.Fatalf("first cert_issue_le: isErr=%v posts=%d\n%s", isErr, posts.Load(), text)
	}

	// 2. made/ must NOT have been published without holding the lock.
	if entries, err := os.ReadDir(MadeDir(root)); err == nil && len(entries) > 0 {
		t.Fatalf("expected no unlocked made/ receipt after LockCreate failure, got %d entries", len(entries))
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("reading MadeDir: %v", err)
	}

	// 3. The sent intent MUST remain on disk with the accepted operation ID and MAC.
	pending := intent.Pending(intent.Dir(root))
	if len(pending) != 1 {
		t.Fatalf("expected 1 preserved sent intent, got %d: %+v", len(pending), pending)
	}
	in := pending[0]
	if !in.Sent || !in.Ended || in.AcceptedOperation != opID || len(in.OperationMAC) == 0 {
		t.Fatalf("expected sent+ended intent with AcceptedOperation=%q and MAC, got %+v", opID, in)
	}

	// 4. Release the lock; a subsequent confirmed call (fresh Registry) must
	// resolve the accepted operation from the preserved intent with POST=1.
	heldLockMu.Lock()
	if heldLock != nil {
		_ = heldLock.Close()
		heldLock = nil
	}
	heldLockMu.Unlock()

	r2 := asyncReceiptRegistry(t, root, raProject, "k-cert-lock", "s-cert-lock", api)
	m2, text2, isErr2 := callNamed(t, r2, "cert_issue_le", args)
	if isErr2 || posts.Load() != 1 || opPolls.Load() < 1 {
		t.Fatalf("repeat cert_issue_le after lock release: isErr=%v posts=%d opPolls=%d\n%s", isErr2, posts.Load(), opPolls.Load(), text2)
	}
	if m2["status"] != "waiting" || m2["next_tool"] != "cert_operation" {
		t.Fatalf("expected waiting with cert_operation next_tool, got: %s", text2)
	}
	if nextArgs, _ := m2["next_args"].(map[string]any); nextArgs["operation_id"] != opID {
		t.Fatalf("expected next_args.operation_id=%q, got: %s", opID, text2)
	}
}

type cancelAfterChecksCtx struct {
	context.Context
	remaining atomic.Int32
}

func (c *cancelAfterChecksCtx) Err() error {
	if c.remaining.Add(-1) < 0 {
		return context.Canceled
	}
	return c.Context.Err()
}

// finishedDeleteSend propagates ctx into intent.ReadRecordsContext so a
// cancelled caller stops traversing intent records and releases the target lock
// for subsequent callers.
func TestRouteDelete_FinishedDeleteSendHonorsContextCancelAndReleasesLock(t *testing.T) {
	faultToolsIsolate(t)
	const (
		routeID  = "00000000-0000-4000-8000-00000000a601"
		createOp = "00000000-0000-4000-8000-00000000c601"
		nextOp   = "00000000-0000-4000-8000-00000000c602"
		subnet   = "10.99.0.0/24"
	)
	root := t.TempDir()
	var posts atomic.Int32
	var listCalls atomic.Int32
	var cancelFirstCall context.CancelFunc
	routeListPath := "/v1/vpcs/" + faultVPC + "/routes/static"

	api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		switch {
		case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
			fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
		case req.Method == http.MethodGet && req.URL.Path == routeListPath:
			if listCalls.Add(1) == 1 && cancelFirstCall != nil {
				// Cancel right as the empty route list returns, before
				// pendingNetworkDelete calls finishedDeleteSend(ctx).
				cancelFirstCall()
			}
			io.WriteString(rec, `{"routes":[]}`)
		case req.Method == http.MethodPost && req.URL.Path == routeListPath:
			posts.Add(1)
			fmt.Fprintf(rec, `{"id":%q,"done":false,"resourceId":"00000000-0000-4000-8000-00000000a602"}`, nextOp)
		default:
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
		}
		return rec.Result(), nil
	})

	r := asyncReceiptRegistry(t, root, raProject, "k-fin", "s-fin", api)
	eng, err := r.engineFor(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	target := "vpc_id=" + faultVPC

	// Seed extra intent files plus the matching sent vpc_route_delete intent.
	for i := range 6 {
		filler, err := intent.Open(intent.Dir(root), intent.Intent{
			Tool: "disk_create", Name: fmt.Sprintf("filler-%d", i), ProjectID: raProject,
			StartedAt: time.Now(), Counts: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		filler.Sent = true
		intent.End(filler, history.Outcome{Result: history.Unknown})
	}
	delRec, err := intent.Open(intent.Dir(root), intent.Intent{
		Tool: "vpc_route_delete", Name: routeID, Target: target, ProjectID: raProject,
		Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), StartedAt: time.Now(), Counts: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	delRec.Sent = true
	intent.End(delRec, history.Outcome{Result: history.Unknown})

	// Seed a signed made/ receipt with an unresolved delete (no DeleteOperation,
	// DeleteSender pointing to the finished delete intent).
	mc := madeCall{
		Tool:            "vpc_route_create",
		Name:            subnet,
		Target:          target,
		ProjectID:       raProject,
		Key:             eng.Maker(),
		KeyFingerprint:  makerFingerprint(eng),
		ID:              routeID,
		OperationID:     createOp,
		DeleteStartedAt: time.Now().UnixNano(),
		DeleteSender:    delRec.ID,
		Next:            "vpc_operation",
		NextArgs:        map[string]any{"operation_id": createOp},
		StartedAt:       time.Now(),
	}
	mc.OperationMAC = mc.operationMAC(eng)
	mc.DeleteMAC = mc.deleteMAC(eng)
	if !r.saveMade(t.Context(), MadeDir(root), networkMadeKey(mc), mc, eng) {
		t.Fatal("failed to save seeded made/ receipt")
	}

	// 1. Direct unit check: finishedDeleteSend honors both pre-cancelled and
	// mid-traversal cancelled contexts, and succeeds with an active context.
	d := networkDeletion{intentDir: intent.Dir(root), made: mc, eng: eng}
	if !d.finishedDeleteSend(context.Background()) {
		t.Fatal("finishedDeleteSend(Background) = false, want true")
	}
	preCancelled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	if d.finishedDeleteSend(preCancelled) {
		t.Fatal("finishedDeleteSend(preCancelled) = true, want false")
	}
	midCancel := &cancelAfterChecksCtx{Context: context.Background()}
	midCancel.remaining.Store(3) // passes initial check + dir open, cancels mid-entry scan
	if d.finishedDeleteSend(midCancel) {
		t.Fatal("finishedDeleteSend(midCancel) = true, want false")
	}

	// 2. End-to-end under target lock: first vpc_route_create gets cancelled
	// before finishedDeleteSend, leaves receipt intact with POST=0, and releases
	// the target lock so a second call proceeds cleanly.
	createArgs := map[string]any{
		"vpc_id":          faultVPC,
		"subnet":          subnet,
		"next_hop_vip_id": resOther,
		"confirmed":       true,
	}
	tl, ok := r.Lookup("vpc_route_create")
	if !ok {
		t.Fatal("vpc_route_create not found")
	}
	ctx1, cancel1 := context.WithCancel(context.Background())
	cancelFirstCall = cancel1
	text1, _ := tl.Handler(ctx1, createArgs)
	cancel1()
	if posts.Load() != 0 {
		t.Fatalf("cancelled first vpc_route_create sent POST (%d): %s", posts.Load(), text1)
	}
	var m1 map[string]any
	if err := json.Unmarshal([]byte(text1), &m1); err != nil || m1["status"] != "waiting" {
		t.Fatalf("expected waiting response on cancelled finishedDeleteSend, got: %s", text1)
	}
	receiptPath := filepath.Join(MadeDir(root), networkMadeKey(mc))
	if _, err := os.Stat(receiptPath); err != nil {
		t.Fatalf("expected made/ receipt to remain after cancelled traversal, err=%v", err)
	}

	// 3. Next caller with live context acquires the released target lock, sees
	// finishedDeleteSend == true, retires the stale receipt, and sends POST=1.
	m2, text2, isErr2 := callNamed(t, r, "vpc_route_create", createArgs)
	if isErr2 || posts.Load() != 1 || m2["operation_id"] != nextOp {
		t.Fatalf("second vpc_route_create after lock release: isErr=%v posts=%d\n%s", isErr2, posts.Load(), text2)
	}
}

type staticBearerProvider string

func (p staticBearerProvider) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: string(p), ExpiresAt: clock.Now().Add(time.Hour)}, nil
}

// Regression tests for HTTP 200 op.Error handling: ca_deploy must omit
// untrusted op.Error.Message/Details (including secrets, tokens, passwords, and
// nested JSON), avoid "<nil>" and empty operation clauses, and drop unsafe
// codes/IDs; vpc_route_delete must mask reflected secrets in HTTP 200 op.Error.
func TestCaDeployAndVpcRouteDelete_HTTP200OpErrorMaskingAndDiagnostics(t *testing.T) {
	faultToolsIsolate(t)
	const (
		bearerTok = "TOOLS-SYNTH-BEARER-2909-9988"
		envSecret = "TOOLS-SYNTH-SECRET-2909-7766"
		opUUID    = "00000009-aaaa-4bbb-8ccc-123456789012"
	)
	t.Setenv("CLOUDRU_SECRET", envSecret)

	newReg := func(t *testing.T, api http.RoundTripper) (*Registry, string) {
		t.Helper()
		old := httpretry.DefaultBase
		httpretry.DefaultBase = api
		t.Cleanup(func() { httpretry.DefaultBase = old })
		root := t.TempDir()
		r := New(func(over map[string]any) (*engine.Engine, error) {
			pid := raProject
			if p, _ := over["ProjectID"].(string); p != "" {
				pid = p
			}
			var buf bytes.Buffer
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: api}, "")
			cloud.SetToken(bearerTok)
			return &engine.Engine{
				Config:   config.Config{ProjectID: pid, Region: "ru.AZ-1", KeyID: "k-ca-operr", Secret: envSecret},
				Auth:     staticBearerProvider(bearerTok),
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&buf, output.ModeText, false),
				StateDir: root,
			}, nil
		})
		r.SetStateDir(root)
		return r, root
	}

	t.Run("ca_deploy_http200_op_error_omits_untrusted_message_and_secrets", func(t *testing.T) {
		oldLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(oldLang) })
		const (
			msgMarker    = "untrusted-platform-prose-marker"
			secretMarker = "synth-secret-pair-1111"
			tokenMarker  = "synth-token-pair-2222"
			passMarker   = "synth-pass-pair-3333"
			jsonPass     = "synth-nested-json-pass-4444"
			jsonSecret   = "synth-nested-json-secret-5555"
			jsonToken    = "synth-nested-json-token-6666"
			detailSecret = "synth-details-secret-7777"
		)
		payloads := []struct {
			name         string
			body         string
			wantCode13   bool
			wantOpUUID   bool
			wantNoOpID   bool
			wantNoCode   bool
			forbiddenStr []string
		}{
			{
				name:       "with_id_code_and_reflected_secrets",
				body:       fmt.Sprintf(`{"id":%q,"error":{"code":13,"message":"%s Authorization: Bearer %s secret=%s token=%s password=%s %s","details":[{"secret":%q}]}}`, opUUID, msgMarker, bearerTok, secretMarker, tokenMarker, passMarker, envSecret, detailSecret),
				wantCode13: true,
				wantOpUUID: true,
				forbiddenStr: []string{
					msgMarker, bearerTok, envSecret, secretMarker, tokenMarker, passMarker, detailSecret,
				},
			},
			{
				name:       "without_id_nested_json_in_message",
				body:       fmt.Sprintf(`{"error":{"code":13,"message":"upstream error: {\"password\":\"%s\",\"secret\":\"%s\",\"token\":\"%s\"}"}}`, jsonPass, jsonSecret, jsonToken),
				wantCode13: true,
				wantNoOpID: true,
				forbiddenStr: []string{
					jsonPass, jsonSecret, jsonToken, "upstream error", "password", "secret", "token",
				},
			},
			{
				name:       "message_only_no_id_no_code",
				body:       fmt.Sprintf(`{"error":{"message":"secret=%s token=%s password=%s {\"password\":\"%s\",\"secret\":\"%s\",\"token\":\"%s\"}"}}`, secretMarker, tokenMarker, passMarker, jsonPass, jsonSecret, jsonToken),
				wantNoOpID: true,
				wantNoCode: true,
				forbiddenStr: []string{
					secretMarker, tokenMarker, passMarker, jsonPass, jsonSecret, jsonToken, "password", "secret", "token",
				},
			},
		}

		for _, tc := range payloads {
			for _, lang := range []string{i18n.EN, i18n.RU} {
				t.Run(tc.name+"/"+lang, func(t *testing.T) {
					i18n.SetLang(lang)
					api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if req.Method == http.MethodPost && req.URL.Path == "/v2/containers" {
							io.WriteString(rec, tc.body)
							return rec.Result(), nil
						}
						http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
						return rec.Result(), nil
					})
					r, root := newReg(t, api)
					tl, ok := r.Lookup("ca_deploy")
					if !ok {
						t.Fatal("ca_deploy missing")
					}
					args := map[string]any{"name": "qa-demo", "image": "nginx:1.27", "confirmed": true}

					// MCP surface.
					textMCP, isErrMCP := tl.Handler(context.Background(), args)
					if !isErrMCP {
						t.Fatalf("MCP expected error, got: %s", textMCP)
					}
					for _, bad := range append([]string{bearerTok, envSecret, `"status":"deploying"`, "<nil>"}, tc.forbiddenStr...) {
						if strings.Contains(textMCP, bad) {
							t.Fatalf("MCP (%s) contained forbidden %q:\n%s", lang, bad, textMCP)
						}
					}
					mMCP := parseAnswer(t, textMCP)
					if mMCP["reason"] != clierrors.CodeAPIError {
						t.Fatalf("MCP (%s) reason = %v, want API_ERROR: %s", lang, mMCP["reason"], textMCP)
					}
					if tc.wantCode13 && mMCP["platform_code"] != float64(13) {
						t.Fatalf("MCP (%s) platform_code = %v, want 13: %s", lang, mMCP["platform_code"], textMCP)
					}
					if tc.wantNoCode && mMCP["platform_code"] != nil {
						t.Fatalf("MCP (%s) unexpected platform_code = %v: %s", lang, mMCP["platform_code"], textMCP)
					}
					if tc.wantOpUUID && mMCP["operation_id"] != opUUID {
						t.Fatalf("MCP (%s) operation_id = %v, want %q: %s", lang, mMCP["operation_id"], opUUID, textMCP)
					}
					if tc.wantNoOpID && mMCP["operation_id"] != nil {
						t.Fatalf("MCP (%s) unexpected operation_id = %v: %s", lang, mMCP["operation_id"], textMCP)
					}
					untrustedStr := fmt.Sprint(mMCP["_untrusted"])
					for _, f := range []string{"error", "hint"} {
						if !strings.Contains(untrustedStr, f) {
							t.Fatalf("MCP (%s) _untrusted missing %q: %s", lang, f, textMCP)
						}
					}
					if tc.wantOpUUID && !strings.Contains(untrustedStr, "operation_id") {
						t.Fatalf("MCP (%s) _untrusted missing operation_id: %s", lang, textMCP)
					}

					// CLI Caller surface.
					caller := &Caller{}
					textCLI, isErrCLI := tl.Handler(WithCaller(context.Background(), caller), args)
					if !isErrCLI {
						t.Fatalf("CLI expected error, got text=%s", textCLI)
					}
					for _, bad := range append([]string{bearerTok, envSecret, "<nil>"}, tc.forbiddenStr...) {
						if strings.Contains(textCLI, bad) || (caller.Err != nil && strings.Contains(caller.Err.Error(), bad)) {
							t.Fatalf("CLI (%s) leaked %q: text=%s err=%v", lang, bad, textCLI, caller.Err)
						}
					}
					if files, _ := filepath.Glob(filepath.Join(MadeDir(root), "*.json")); len(files) != 0 {
						t.Fatalf("expected 0 made/ files, got %v", files)
					}
				})
			}
		}
	})

	t.Run("ca_deploy_http200_op_error_drops_secret_in_op_id_and_code", func(t *testing.T) {
		oldLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(oldLang) })
		i18n.SetLang(i18n.EN)
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			if req.Method == http.MethodPost && req.URL.Path == "/v2/containers" {
				fmt.Fprintf(rec, `{"id":"op-%s","error":{"code":"ERR_%s","message":"untrusted detail"}}`, envSecret, bearerTok)
				return rec.Result(), nil
			}
			http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			return rec.Result(), nil
		})
		r, _ := newReg(t, api)
		m, text, isErr := callNamed(t, r, "ca_deploy", map[string]any{"name": "qa-demo", "image": "nginx:1.27", "confirmed": true})
		if !isErr || m["reason"] != clierrors.CodeAPIError {
			t.Fatalf("expected API_ERROR, got isErr=%v text=%s", isErr, text)
		}
		for _, bad := range []string{bearerTok, envSecret, "untrusted detail", "ERR_"} {
			if strings.Contains(text, bad) {
				t.Fatalf("leaked %q in op_id/code error:\n%s", bad, text)
			}
		}
		if m["operation_id"] != nil || m["platform_code"] != nil {
			t.Fatalf("unsafe operation_id/platform_code must be omitted, got: %s", text)
		}
	})

	t.Run("ca_deploy_http200_op_error_without_message_has_no_nil", func(t *testing.T) {
		oldLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(oldLang) })
		for _, lang := range []string{i18n.EN, i18n.RU} {
			t.Run(lang, func(t *testing.T) {
				i18n.SetLang(lang)
				api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
					rec := httptest.NewRecorder()
					rec.Header().Set("Content-Type", "application/json")
					if req.Method == http.MethodPost && req.URL.Path == "/v2/containers" {
						fmt.Fprintf(rec, `{"id":%q,"error":{"code":13}}`, opUUID)
						return rec.Result(), nil
					}
					http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
					return rec.Result(), nil
				})
				r, _ := newReg(t, api)
				m, text, isErr := callNamed(t, r, "ca_deploy", map[string]any{"name": "qa-demo", "image": "nginx:1.27", "confirmed": true})
				if !isErr || m["reason"] != clierrors.CodeAPIError {
					t.Fatalf("(%s) expected API_ERROR, got isErr=%v text=%s", lang, isErr, text)
				}
				if strings.Contains(text, "<nil>") {
					t.Fatalf("(%s) output contains <nil>:\n%s", lang, text)
				}
				if !strings.Contains(stringArg(m, "error"), "13") || m["platform_code"] != float64(13) {
					t.Fatalf("(%s) expected platform code 13 in error and platform_code:\n%s", lang, text)
				}
			})
		}
	})

	t.Run("ca_deploy_http200_op_error_without_id_omits_empty_operation_clause", func(t *testing.T) {
		oldLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(oldLang) })
		for _, rawID := range []string{"", "   "} {
			for _, lang := range []string{i18n.EN, i18n.RU} {
				t.Run(fmt.Sprintf("%s_id_%q", lang, rawID), func(t *testing.T) {
					i18n.SetLang(lang)
					api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						if req.Method == http.MethodPost && req.URL.Path == "/v2/containers" {
							if rawID == "" {
								io.WriteString(rec, `{"error":{"code":13,"message":"not accepted"}}`)
							} else {
								fmt.Fprintf(rec, `{"id":%q,"error":{"code":13,"message":"not accepted"}}`, rawID)
							}
							return rec.Result(), nil
						}
						http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
						return rec.Result(), nil
					})
					r, _ := newReg(t, api)
					m, text, isErr := callNamed(t, r, "ca_deploy", map[string]any{"name": "qa-demo", "image": "nginx:1.27", "confirmed": true})
					if !isErr || m["reason"] != clierrors.CodeAPIError {
						t.Fatalf("expected API_ERROR, got isErr=%v text=%s", isErr, text)
					}
					for _, bad := range []string{`(operation "")`, `(операция "")`, `(operation \"\")`, `(операция \"\")`} {
						if strings.Contains(text, bad) {
							t.Fatalf("output contains empty operation clause %q:\n%s", bad, text)
						}
					}
					if m["operation_id"] != nil {
						t.Fatalf("expected no operation_id field, got %v in %s", m["operation_id"], text)
					}
				})
			}
		}
	})

	t.Run("vpc_route_delete_http200_op_error_masks_reflected_secrets", func(t *testing.T) {
		oldLang := i18n.Lang()
		t.Cleanup(func() { i18n.SetLang(oldLang) })
		i18n.SetLang(i18n.EN)
		const routeID = "00000000-0000-4000-8000-00000000a555"
		api := roundTripFunc(func(req *http.Request) (*http.Response, error) {
			rec := httptest.NewRecorder()
			rec.Header().Set("Content-Type", "application/json")
			switch {
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC:
				fmt.Fprintf(rec, `{"id":%q,"projectId":%q}`, faultVPC, raProject)
			case req.Method == http.MethodGet && req.URL.Path == "/v1/vpcs/"+faultVPC+"/routes/static":
				fmt.Fprintf(rec, `{"routes":[{"id":%q,"subnet":"10.88.0.0/24"}]}`, routeID)
			case req.Method == http.MethodDelete && req.URL.Path == "/v1/vpcs/"+faultVPC+"/routes/static/"+routeID:
				fmt.Fprintf(rec, `{"id":%q,"done":true,"error":{"code":13,"message":"route delete refused Authorization: Bearer %s secret %s"}}`, opUUID, bearerTok, envSecret)
			default:
				http.Error(rec, `{"message":"not found"}`, http.StatusNotFound)
			}
			return rec.Result(), nil
		})
		r, _ := newReg(t, api)
		m, text, isErr := callNamed(t, r, "vpc_route_delete", map[string]any{
			"vpc_id":    faultVPC,
			"route_id":  routeID,
			"confirmed": true,
		})
		if !isErr || m["reason"] != clierrors.CodeAPIError {
			t.Fatalf("vpc_route_delete expected API_ERROR, got isErr=%v text=%s", isErr, text)
		}
		for _, bad := range []string{bearerTok, envSecret} {
			if strings.Contains(text, bad) {
				t.Fatalf("vpc_route_delete leaked %q:\n%s", bad, text)
			}
		}
		if !strings.Contains(text, "[REDACTED]") {
			t.Fatalf("vpc_route_delete missing [REDACTED]:\n%s", text)
		}
	})
}
