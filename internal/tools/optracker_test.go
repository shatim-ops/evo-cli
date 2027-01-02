// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"io"
	"os"
	"os/exec"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/intent"
)

func TestOpReaderStops(t *testing.T) {
	for _, payload := range []any{map[string]any{"code": 0}, map[string]any{"message": ""}, "contradiction"} {
		if opTerminal(map[string]any{"done": false, "error": payload, "phase": "FAILED"}) {
			t.Fatal(payload)
		}
	}
	defer func(d time.Duration) { opWaitFirstDelay = d }(opWaitFirstDelay)
	opWaitFirstDelay = time.Millisecond
	for _, status := range []int{0, 429, 503, 400, 401, 403, 404, 422} {
		calls := 0
		_, err := waitForOpJSON(t.Context(), 2, func(ctx context.Context) (map[string]any, error) {
			calls++
			if status == 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, &clierrors.CloudError{Status: status}
		})
		want := 1
		if status == 0 || status == 429 || status == 503 {
			want = 5
		}
		if calls != want || err == nil {
			t.Fatalf("%d: calls=%d err=%v", status, calls, err)
		}
	}
	calls := 0
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	opWaitFirstDelay = time.Second
	_, err := waitForOpJSON(ctx, 45, func(context.Context) (map[string]any, error) { calls++; return nil, io.EOF })
	if calls != 1 || err == nil {
		t.Fatalf("calls=%d err=%v", calls, err)
	}
}

func TestOpVerification(t *testing.T) {
	defer func(d time.Duration) { opWaitFirstDelay = d }(opWaitFirstDelay)
	opWaitFirstDelay = time.Millisecond
	for _, foreign := range []bool{false, true} {
		reads := 0
		tracker := OpTracker{Read: func(context.Context) (map[string]any, error) {
			reads++
			return map[string]any{"done": true}, nil
		}, Verify: func(_ context.Context, _ map[string]any) (verificationState, error) {
			current := []string{"b", "a", "a"}
			if foreign {
				current = []string{"c"}
			} else if reads == 1 {
				current = []string{"old"}
			}
			return classifySet(current, []string{"a", "b"}, []string{"old"}), nil
		}}
		_, err := waitForOpJSON(t.Context(), 2, tracker.Read, opWaitText{verify: tracker.Verify})
		if foreign && (reads != 1 || err == nil) || !foreign && (reads != 2 || err != nil) {
			t.Fatalf("reads=%d err=%v", reads, err)
		}
	}
}

func TestReceiptOwnerProof(t *testing.T) {
	old := &engine.Engine{Config: config.Config{ProjectID: raProject, ServiceAccountID: resMine, KeyID: "old", Secret: "test"}}
	mc := madeCall{Tool: "vpc_route_create", Key: old.Maker(), ProjectID: raProject, KeyFingerprint: makerFingerprint(old), ID: resOther, OperationID: receiptOperationID}
	mc.OperationMAC = mc.operationMAC(old)
	rotated := &engine.Engine{Config: config.Config{ProjectID: raProject, ServiceAccountID: resMine, KeyID: "new", Secret: "test2"}}
	for _, tc := range []struct {
		sub, project string
		want         bool
	}{{resMine, raProject, true}, {"", raProject, false}, {resOther, raProject, false}, {resMine, ownOther, false}} {
		ctx := context.WithValue(t.Context(), callAuthPinKey{}, &callAuthPin{hasTok: true, sub: tc.sub})
		if got := mc.receiptOwner(ctx, rotated, tc.project); got != tc.want {
			t.Fatalf("%+v: %v", tc, got)
		}
	}
	mc.OperationMAC[0] ^= 1
	if mc.receiptOwner(t.Context(), old, raProject) {
		t.Fatal("bad MAC")
	}
}

func TestPendingNetworkAcceptance(t *testing.T) {
	for _, fault := range []string{"file", "directory", "updating"} {
		t.Run(fault, func(t *testing.T) {
			faultToolsIsolate(t)
			api := &networkOperationAPI{postResourceID: resMine}
			reg := waitingRegistry(t, api)
			root, _ := reg.stateDir()
			args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resOther, "confirmed": true}
			file, dir := intent.DurableSyncFile, intent.DurableSyncDir
			defer func() { intent.DurableSyncFile, intent.DurableSyncDir = file, dir }()
			if fault == "updating" {
				own := &callRecords{}
				ctx := context.WithValue(t.Context(), callRecordsKey{}, own)
				end, err := reg.beginIntent(ctx, "vpc_route_create", args)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := markSent(ctx, nil); err != nil {
					t.Fatal(err)
				}
				if answer := markAccepted(ctx, receiptOperationID, resMine); answer != "" {
					t.Fatal(answer)
				}
				end(`{"status":"updating"}`, false)
			} else {
				api.onPost = func() {
					if fault == "file" {
						intent.DurableSyncFile = func(*os.File) error { return io.ErrShortWrite }
					} else {
						intent.DurableSyncDir = func(string) error { return io.ErrShortWrite }
					}
				}
				m, text, bad := callNamed(t, reg, "vpc_route_create", args)
				if !bad || m["receipt_save_error"] == nil || answerReason(text) != clierrors.CodeConfigInvalid || api.posts != 1 {
					t.Fatal(text)
				}
			}
			intent.DurableSyncFile, intent.DurableSyncDir = file, dir
			pending := intent.Pending(intent.Dir(root))
			if len(pending) != 1 || !pending[0].Sent || pending[0].InFlight() {
				t.Fatal(pending)
			}
			in := pending[0]
			if fault != "updating" {
				log, err := history.ReadAll(history.DirOf(intent.Dir(root)), nil)
				if err != nil || len(log.Lines) != 1 || log.Lines[0].Outcome != history.Unknown || log.Lines[0].OperationID != receiptOperationID {
					t.Fatal(err, log)
				}
			}
			if fault == "file" {
				if in.VerificationPending || in.AcceptedOperation != "" {
					t.Fatal(in)
				}
				return
			}
			if !in.VerificationPending || in.AcceptedOperation != receiptOperationID || in.AcceptedID != resMine || len(in.OperationMAC) != 32 {
				t.Fatal(in)
			}
			fresh := waitingRegistry(t, api)
			fresh.SetStateDir(root)
			posts := api.posts
			args["next_hop_vip_id"] = resMine
			_, answer, _ := callNamed(t, fresh, "vpc_route_create", args)
			if api.posts != posts || api.polls == 0 {
				t.Fatal(answer)
			}
		})
	}
}

func TestNetworkReceiptRotation(t *testing.T) {
	for _, tc := range []struct {
		name, sub, project string
		allow              bool
	}{
		{"verified", resMine, raProject, true}, {"different", resOther, raProject, false}, {"profileOnly", "", raProject, false}, {"foreignProject", resMine, ownOther, false}, {"damaged", resMine, raProject, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			faultToolsIsolate(t)
			api := &networkOperationAPI{visibleRoute: resOther, operation: map[string]any{"id": receiptOperationID, "resourceId": resOther, "done": false}}
			reg := waitingRegistry(t, api)
			root, _ := reg.stateDir()
			old := &engine.Engine{Auth: subToken{sub: resMine}, Config: config.Config{ProjectID: raProject, ServiceAccountID: resMine, KeyID: "old", Secret: "s"}}
			build := reg.newEngine
			reg.newEngine = func(over map[string]any) (*engine.Engine, error) {
				eng, err := build(over)
				eng.Auth = subToken{sub: tc.sub}
				eng.Config.ProjectID = tc.project
				eng.Config.KeyID = "new"
				if tc.name == "damaged" {
					eng.Config.KeyID = "old"
				}
				if tc.sub == "" {
					eng.Config.ServiceAccountID = resMine
				}
				return eng, err
			}
			ctx := withCallAuthPin(t.Context())
			eng, _ := reg.newEngine(nil)
			target := "vpc_id=" + faultVPC
			in := intent.Intent{Tool: "vpc_route_create", Name: "192.0.2.0/24", Target: target, ProjectID: raProject, Key: old.Maker(), KeyFingerprint: makerFingerprint(old), Sent: true, Ended: true, VerificationPending: true, AcceptedID: resOther, AcceptedOperation: receiptOperationID, StartedAt: time.Now()}
			in.OperationMAC = networkReceipt(in).operationMAC(old)
			if tc.name == "damaged" {
				in.OperationMAC[0] ^= 1
			}
			if _, err := intent.Open(intent.Dir(root), in); err != nil {
				t.Fatal(err)
			}
			mc := networkReceipt(in)
			if _, ok := reg.verifySignedOperationReceipt(ctx, mc, in.Tool, "vpc", receiptOperationID, eng); ok != tc.allow {
				t.Fatal("operation proof", ok)
			}
			g := networkReservation{tool: in.Tool, name: in.Name, target: in.Target, project: raProject, engine: eng, dirs: []string{intent.Dir(root)}}
			answer := g.review(ctx, reg, map[string]any{"vpc_id": faultVPC}, "", true, nil)
			if (api.polls > 0) != tc.allow || api.posts != 0 || answer == "" {
				t.Fatalf("review: %s", answer)
			}
			in.Tool = "snat_create"
			in.Name = "test-gateway"
			in.Target = "availability_zone_id=" + zoneAZ1
			in.OperationMAC = networkReceipt(in).operationMAC(old)
			if tc.name == "damaged" {
				in.OperationMAC[0] ^= 1
			}
			if _, err := intent.Open(intent.Dir(root), in); err != nil {
				t.Fatal(err)
			}
			warning := reg.networkPreflightError(ctx, in.Tool, map[string]any{"name": in.Name}, &clierrors.CloudError{Service: "compute", Status: 503})
			if (answerStatus(warning) == "confirmation_required") != tc.allow {
				t.Fatal(warning)
			}
			del := reg.newStandaloneDeleteReceipt(t.Context(), old, raProject, mc.Tool, target, resOther, "", receiptOperationID)
			if tc.name == "damaged" {
				del.DeleteMAC[0] ^= 1
			}
			if _, err := reg.writeStandaloneDeleteLocked(root, true, standaloneDeleteKey(mc.Tool, raProject, target, resOther), del); err != nil {
				t.Fatal(err)
			}
			if _, _, ok, _ := reg.loadStandaloneDeleteReadOnly(ctx, root, true, eng, raProject, mc.Tool, target, resOther); ok != tc.allow {
				t.Fatal("delete proof", ok)
			}
			if got := reg.standaloneDeletionReceipts(ctx, mc.Tool); (len(got) == 1) != tc.allow {
				t.Fatal("delete receipts", len(got))
			}
		})
	}
}

func TestPendingQuestionLeavesReceipt(t *testing.T) {
	faultToolsIsolate(t)
	reg := waitingRegistry(t, new(networkOperationAPI))
	root, _ := reg.stateDir()
	eng, _ := reg.newEngine(nil)
	args := map[string]any{"id": faultVPC}
	name, target := reg.intentResource("vpc_delete", args)
	in, err := intent.Open(intent.Dir(root), intent.Intent{Tool: "vpc_delete", Name: name, Target: target, Sent: true, Ended: true, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng), VerificationPending: true, AcceptedOperation: receiptOperationID})
	if err != nil {
		t.Fatal(err)
	}
	reg.closeAsked(t.Context(), []intent.Intent{in})
	reg.CutCallAnswered(t.Context(), in.Tool, args, nil)
	if left := intent.Pending(in.Dir); len(left) != 1 || !left[0].VerificationPending {
		t.Fatal(left)
	}
}

func TestDeleteVerificationRestart(t *testing.T) {
	faultToolsIsolate(t)
	api := &networkOperationAPI{operation: map[string]any{"id": receiptOperationID, "done": false}}
	r := waitingRegistry(t, api)
	root, _ := r.stateDir()
	args := map[string]any{"id": faultVPC, "confirmed": true}
	own := &callRecords{}
	ctx := context.WithValue(t.Context(), callRecordsKey{}, own)
	end, err := r.beginIntent(ctx, "vpc_delete", args)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := markSent(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if failure := markAccepted(ctx, receiptOperationID, faultVPC); failure != "" {
		t.Fatal(failure)
	}
	end(`{"status":"deleting"}`, false)
	fresh := waitingRegistry(t, api)
	fresh.SetStateDir(root)
	for _, done := range []bool{false, true} {
		api.operation["done"] = done
		answer, bad, handled := fresh.resumeAcceptedNetwork(t.Context(), "vpc_delete", args)
		if !handled || bad || api.posts != 0 || api.polls == 0 {
			t.Fatal(answer)
		}
		left := intent.Pending(intent.Dir(root))
		if done && (len(left) != 0 || answerStatus(answer) != "deleted") || !done && (len(left) != 1 || answerStatus(answer) != "deleting") {
			t.Fatal(answer, left)
		}
	}
}

// Exit with the call still open. Only process termination releases the
// owner lock. Neither branch gets to run the in-process finalizer.
func TestAcceptanceAcrossProcesses(t *testing.T) {
	const directory = "EVO_TEST_ACCEPTANCE_ROOT"
	const checkpoint = "EVO_TEST_AFTER_ACCEPTANCE"
	args := map[string]any{"vpc_id": faultVPC, "subnet": "192.0.2.0/24", "next_hop_vip_id": resOther, "confirmed": true}
	if root := os.Getenv(directory); root != "" {
		r := waitingRegistry(t, new(networkOperationAPI))
		r.SetStateDir(root)
		ctx := context.WithValue(t.Context(), callRecordsKey{}, &callRecords{})
		if _, err := r.beginIntent(ctx, "vpc_route_create", args); err != nil {
			t.Fatal(err)
		}
		if marked, err := markSent(ctx, nil); !marked || err != nil {
			t.Fatal(marked, err)
		}
		if os.Getenv(checkpoint) == "yes" {
			if failure := markAccepted(ctx, receiptOperationID, resMine); failure != "" {
				t.Fatal(failure)
			}
		}
		return
	}
	faultToolsIsolate(t)
	for _, after := range []string{"no", "yes"} {
		t.Run(after, func(t *testing.T) {
			root := t.TempDir()
			cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestAcceptanceAcrossProcesses$")
			cmd.Env = append(os.Environ(), directory+"="+root, checkpoint+"="+after)
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%v: %s", err, out)
			}
			pending := intent.Pending(intent.Dir(root))
			accepted := after == "yes"
			if len(pending) != 1 || pending[0].InFlight() || !pending[0].Sent || pending[0].VerificationPending != accepted ||
				(pending[0].AcceptedOperation == receiptOperationID) != accepted || (len(pending[0].OperationMAC) == 32) != accepted {
				t.Fatal(pending)
			}
			api := new(networkOperationAPI)
			reg := waitingRegistry(t, api)
			reg.SetStateDir(root)
			m, answer, _ := callNamed(t, reg, "vpc_route_create", args)
			if api.posts != 0 || (api.polls > 0) != accepted || !accepted && m["repeat_of"] != nil || retryTokenOf(m) != "" {
				t.Fatal(answer)
			}
		})
	}
}
