// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	stderrors "errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/compose"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/floatingip"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type countingTokenProvider struct {
	inner auth.TokenProvider
	calls *atomic.Int32
}

func (c *countingTokenProvider) Token(ctx context.Context) (auth.Token, error) {
	c.calls.Add(1)
	return c.inner.Token(ctx)
}

func newCountingMockDeployer() (*mockDeployer, *atomic.Int32, *atomic.Int32) {
	dep := newMockDeployer()
	var connects, uploads atomic.Int32
	dep.hold = func(_ context.Context, op string) error {
		switch op {
		case "connect":
			connects.Add(1)
		case "upload":
			uploads.Add(1)
		}
		return nil
	}
	return dep, &connects, &uploads
}

// When recovering a pending deploy attempt with a held floating IP, any failure
// to positively verify attachment to the approved VM or its interface (GET
// error, unverified in_use without owner, foreign VM, foreign interface,
// transitional attaching state, NAT gateway, or attach failure) must stop
// deploy with 0 Connect and 0 Upload while keeping the record resumable
// (FloatingIPUnconfirmed == true).
func TestDeployRetry_HeldFIPAttachmentUnavailable(t *testing.T) {
	const vmID = "vm-rec-fip-unavail"
	const fipID = "fip-rec-held"

	cases := []struct {
		name     string
		getFIP   func(context.Context, string) (*provision.FloatingIP, error)
		getDet   func(context.Context, string) (*provision.VMDetail, error)
		attachFn func(context.Context, string, string, string, string) (*provision.FloatingIP, error)
	}{
		{
			name: "get_fip_500",
			getFIP: func(context.Context, string) (*provision.FloatingIP, error) {
				return nil, clerrors.Wrap(clerrors.CodeAPIError, "fip api down", "", &provision.StatusError{Status: 500})
			},
		},
		{
			name: "in_use_without_owner_and_detail_without_fip",
			getFIP: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.10", State: "in_use"}, nil
			},
		},
		{
			name: "in_use_foreign_vm",
			getFIP: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: fipID, IPAddress: "203.0.113.10", State: "in_use",
					VM: json.RawMessage(`{"id":"vm-some-other"}`),
				}, nil
			},
		},
		{
			name: "in_use_foreign_interface",
			getFIP: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: fipID, IPAddress: "203.0.113.10", State: "in_use",
					Interface: json.RawMessage(`{"id":"iface-other-vm"}`),
				}, nil
			},
		},
		{
			name: "transitional_attaching",
			getFIP: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.10", State: "attaching"}, nil
			},
		},
		{
			name: "attached_to_nat_gateway",
			getFIP: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: fipID, IPAddress: "203.0.113.10", State: "in_use",
					NATGateway: json.RawMessage(`{"id":"nat-gw-1"}`),
				}, nil
			},
		},
		{
			name: "available_but_attach_fails",
			getFIP: func(context.Context, string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.10", State: "available"}, nil
			},
			getDet: func(context.Context, string) (*provision.VMDetail, error) {
				return nil, clerrors.Wrap(clerrors.CodeAPIError, "vm detail unavailable", "", &provision.StatusError{Status: 503})
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) {
					return []*provision.VM{{
						ID:                  vmID,
						Name:                "evo-app",
						Status:              "active",
						PublicIP:            "203.0.113.10",
						CreatedAt:           time.Now(),
						CreationDescription: "evo-vm-rec-held",
					}}, nil
				},
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.10", CreatedAt: time.Now()}, nil
				},
				getFloatingIPFn: tc.getFIP,
				getVMDetailFn:   tc.getDet,
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			eng.Config.ProjectName = "app"
			opts := newDeployOpts(t, dir)

			sf := &state.File{Version: state.CurrentVersion}
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:       eng.Config.ProjectID,
				VMName:          "evo-app",
				Description:     "evo-vm-rec-held",
				FloatingIPID:    fipID,
				FloatingIP:      "203.0.113.10",
				SSHUser:         "ubuntu",
				Region:          eng.Config.Region,
				SecurityGroupID: "sg-1",
				ComposePath:     composePath(opts.ComposeFile),
				StartedAt:       time.Now().Add(-time.Minute),
			}, eng.Maker())
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), opts)
			if err == nil {
				t.Fatalf("case %s: Deploy succeeded, want error when FIP attachment is not verified", tc.name)
			}
			if connects.Load() != 0 {
				t.Errorf("case %s: Connect count = %d, want 0", tc.name, connects.Load())
			}
			if uploads.Load() != 0 {
				t.Errorf("case %s: Upload count = %d, want 0", tc.name, uploads.Load())
			}
			rec := readActive(t, dir)
			if rec == nil || rec.VMID != vmID || rec.FloatingIPID != fipID || !rec.FloatingIPUnconfirmed {
				t.Fatalf("case %s: resumable state = %+v, want vmID=%s fipID=%s FloatingIPUnconfirmed=true", tc.name, rec, vmID, fipID)
			}
		})
	}
}

// After a pending receipt has already been converted into a deployment record
// and interrupted/failed before FIP verification completed, a resumed deploy
// (fresh Engine where reconciledMatch is nil) must still positively check the
// held FIP before any SSH Connect or Upload, and only proceed once ownership
// by the approved VM or its interface is confirmed.
func TestDeployRetry_ResumeChecksHeldFIP(t *testing.T) {
	const vmID = "vm-rec-resume"
	const fipID = "fip-rec-resume"

	fipPhase := "attaching"
	cloud := &mockCloudAPI{
		listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) {
			return []*provision.VM{{
				ID:                  vmID,
				Name:                "evo-app",
				Status:              "active",
				PublicIP:            "203.0.113.20",
				CreatedAt:           time.Now(),
				CreationDescription: "evo-vm-rec-resume",
			}}, nil
		},
		getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
			return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.20", CreatedAt: time.Now()}, nil
		},
		getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
			return &provision.VMDetail{
				ID: id, Name: "evo-app", State: "active",
				Interfaces: []provision.VMInterface{{ID: "iface-approved", Primary: true, State: "created"}},
			}, nil
		},
		getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
			switch fipPhase {
			case "attaching":
				return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.20", State: "attaching"}, nil
			case "foreign":
				return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.20", State: "in_use", VM: json.RawMessage(`{"id":"vm-foreign"}`)}, nil
			case "owned_iface":
				return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.20", State: "in_use", Interface: json.RawMessage(`{"id":"iface-approved"}`)}, nil
			default:
				return nil, stderrors.New("unexpected phase")
			}
		},
	}

	dep1, connects1, uploads1 := newCountingMockDeployer()
	eng1, dir := newTestEngine(t, cloud, dep1)
	eng1.Config.ProjectName = "app"
	opts := newDeployOpts(t, dir)

	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:       eng1.Config.ProjectID,
		VMName:          "evo-app",
		Description:     "evo-vm-rec-resume",
		FloatingIPID:    fipID,
		FloatingIP:      "203.0.113.20",
		SSHUser:         "ubuntu",
		Region:          eng1.Config.Region,
		SecurityGroupID: "sg-1",
		ComposePath:     composePath(opts.ComposeFile),
		StartedAt:       time.Now().Add(-time.Minute),
	}, eng1.Maker())
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	// Run 1: reconciles receipt into DeploymentRecord, stops on transitional FIP.
	if err := eng1.Deploy(context.Background(), opts); err == nil {
		t.Fatal("run 1 succeeded while FIP was attaching")
	}
	if connects1.Load() != 0 || uploads1.Load() != 0 {
		t.Fatalf("run 1 SSH activity = (connect:%d, upload:%d), want (0, 0)", connects1.Load(), uploads1.Load())
	}
	sfAfter1, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(sfAfter1.AllPendingEngineDeployAttempts()) != 0 {
		t.Fatalf("expected receipt converted to deployment record, still have %d attempts", len(sfAfter1.AllPendingEngineDeployAttempts()))
	}

	// Run 2 (after restart; reconciledMatch is nil): FIP belongs to foreign VM -> MUST STILL STOP with 0 Connect, 0 Upload.
	fipPhase = "foreign"
	dep2, connects2, uploads2 := newCountingMockDeployer()
	eng2 := *eng1
	eng2.Deployer = dep2
	if err := eng2.Deploy(context.Background(), opts); err == nil {
		t.Fatal("run 2 succeeded when resumed held FIP belonged to a foreign VM")
	}
	if connects2.Load() != 0 || uploads2.Load() != 0 {
		t.Fatalf("run 2 SSH activity = (connect:%d, upload:%d), want (0, 0)", connects2.Load(), uploads2.Load())
	}

	// Run 3: FIP is positively confirmed on the approved VM's interface -> deploy succeeds and clears FloatingIPUnconfirmed.
	fipPhase = "owned_iface"
	dep3, connects3, uploads3 := newCountingMockDeployer()
	eng3 := *eng1
	eng3.Deployer = dep3
	if err := eng3.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("run 3 failed after FIP attached to approved interface: %v", err)
	}
	if connects3.Load() == 0 || uploads3.Load() == 0 {
		t.Fatalf("run 3 expected SSH connect & upload, got (connect:%d, upload:%d)", connects3.Load(), uploads3.Load())
	}
	recFinal := readActive(t, dir)
	if recFinal == nil || recFinal.FloatingIPUnconfirmed || recFinal.Status != "running" {
		t.Fatalf("final record = %+v, want running with FloatingIPUnconfirmed=false", recFinal)
	}
}

// Late recovery preserves original ComposePath identity per D62:
// A->A succeeds, A->B refuses with USAGE before consent (receipt kept, 0 uploads),
// A->equivalent path succeeds, and legacy receipts without ComposePath warn explicitly.
func TestDeployRetry_LateRecoveryComposeIdentity_D62(t *testing.T) {
	const vmID = "vm-rec-d62"
	const fipID = "fip-rec-d62"

	makeCloud := func(marker string) *mockCloudAPI {
		return &mockCloudAPI{
			listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) {
				return []*provision.VM{{
					ID:                  vmID,
					Name:                "evo-app",
					Status:              "active",
					PublicIP:            "203.0.113.30",
					CreatedAt:           time.Now(),
					CreationDescription: marker,
				}}, nil
			},
			getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
				return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.30", CreatedAt: time.Now()}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: id, IPAddress: "203.0.113.30", State: "in_use",
					VM: json.RawMessage(`{"id":"` + vmID + `"}`),
				}, nil
			},
		}
	}

	writeCompose := func(t *testing.T, path, svc string) {
		t.Helper()
		content := "services:\n  " + svc + ":\n    image: nginx:latest\n    ports:\n      - \"80:80\"\n"
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	t.Run("A_to_B_refused_before_consent_and_receipt_kept", func(t *testing.T) {
		cloud := makeCloud("evo-vm-d62-ab")
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Config.ProjectName = "app"

		fileA := filepath.Join(dir, "compose-a.yml")
		fileB := filepath.Join(dir, "compose-b.yml")
		writeCompose(t, fileA, "app-a")
		writeCompose(t, fileB, "app-b")

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:       eng.Config.ProjectID,
			VMName:          "evo-app",
			Description:     "evo-vm-d62-ab",
			FloatingIPID:    fipID,
			FloatingIP:      "203.0.113.30",
			SSHUser:         "ubuntu",
			Region:          eng.Config.Region,
			SecurityGroupID: "sg-1",
			ComposePath:     composePath(fileA),
			ComposeHash:     "hash-a",
			StartedAt:       time.Now().Add(-time.Minute),
		}, eng.Maker())
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		gateCalls := 0
		err := eng.Deploy(context.Background(), DeployOptions{
			ComposeFile:    fileB,
			NonInteractive: true,
			Yes:            false,
			Gate: func(context.Context, *confirm.Preview) (bool, error) {
				gateCalls++
				return true, nil
			},
		})
		if err == nil || clerrors.Reason(err) != clerrors.CodeUsage {
			t.Fatalf("A->B err = %v (reason %q), want USAGE", err, clerrors.Reason(err))
		}
		if gateCalls != 0 {
			t.Errorf("consent gate called %d times, want 0 (refusal must precede consent)", gateCalls)
		}
		if connects.Load() != 0 || uploads.Load() != 0 {
			t.Errorf("SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
		}
		sfAfter, rerr := state.Read(state.DefaultPath(dir))
		if rerr != nil {
			t.Fatal(rerr)
		}
		if len(sfAfter.PendingEngineDeployAttempts(eng.Config.ProjectID, "evo-app")) != 1 {
			t.Fatalf("attempt receipt was lost on A->B refusal: %+v", sfAfter.AllPendingEngineDeployAttempts())
		}
	})

	t.Run("A_to_A_and_equivalent_path_succeed", func(t *testing.T) {
		for _, equivalent := range []bool{false, true} {
			name := "exact"
			if equivalent {
				name = "equivalent_path"
			}
			t.Run(name, func(t *testing.T) {
				cloud := makeCloud("evo-vm-d62-aa")
				dep, _, uploads := newCountingMockDeployer()
				eng, dir := newTestEngine(t, cloud, dep)
				eng.Config.ProjectName = "app"

				fileA := filepath.Join(dir, "compose-a.yml")
				writeCompose(t, fileA, "app-a")
				targetPath := fileA
				if equivalent {
					linkPath := filepath.Join(dir, "alias-a.yml")
					if symErr := os.Symlink(fileA, linkPath); symErr == nil {
						targetPath = linkPath
					} else if linkErr := os.Link(fileA, linkPath); linkErr == nil {
						targetPath = linkPath
					} else {
						upperPath := filepath.Join(dir, "COMPOSE-A.YML")
						stA, errA := os.Stat(fileA)
						stU, errU := os.Stat(upperPath)
						if errA == nil && errU == nil && os.SameFile(stA, stU) {
							targetPath = upperPath
						} else {
							t.Fatalf("environment cannot create a distinct equivalent path to %q (symlink: %v; hardlink: %v)", fileA, symErr, linkErr)
						}
					}
					if composePath(targetPath) == composePath(fileA) {
						t.Fatalf("equivalent_path test setup must use two distinct paths, got identical %q", targetPath)
					}
				}

				sf := &state.File{Version: state.CurrentVersion}
				sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
					ProjectID:       eng.Config.ProjectID,
					VMName:          "evo-app",
					Description:     "evo-vm-d62-aa",
					FloatingIPID:    fipID,
					FloatingIP:      "203.0.113.30",
					SSHUser:         "ubuntu",
					Region:          eng.Config.Region,
					SecurityGroupID: "sg-1",
					ComposePath:     composePath(fileA),
					StartedAt:       time.Now().Add(-time.Minute),
				}, eng.Maker())
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				if err := eng.Deploy(context.Background(), DeployOptions{
					ComposeFile:    targetPath,
					NonInteractive: true,
					Yes:            true,
				}); err != nil {
					t.Fatalf("%s deploy err = %v", name, err)
				}
				if uploads.Load() == 0 {
					t.Fatalf("%s expected upload > 0", name)
				}
			})
		}
	})

	t.Run("legacy_receipt_without_compose_path_warns_uncertainty", func(t *testing.T) {
		cloud := makeCloud("evo-vm-d62-legacy")
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.ProjectName = "app"
		fileA := filepath.Join(dir, "compose-a.yml")
		writeCompose(t, fileA, "app-a")
		eng.Config.ComposeFile = fileA

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:       eng.Config.ProjectID,
			VMName:          "evo-app",
			Description:     "evo-vm-d62-legacy",
			FloatingIPID:    fipID,
			FloatingIP:      "203.0.113.30",
			SSHUser:         "ubuntu",
			Region:          eng.Config.Region,
			SecurityGroupID: "sg-1",
			// ComposePath intentionally empty (legacy receipt).
			StartedAt: time.Now().Add(-time.Minute),
		}, eng.Maker())
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		u, err := eng.ResolveDeployUpdate(context.Background(), false)
		if err != nil || u == nil {
			t.Fatalf("ResolveDeployUpdate = (%+v, %v), want reconciled update", u, err)
		}
		warn, cerr := eng.ComposeCheckFor(&u.Deployment, u.AttemptDescription != "")
		if cerr != nil {
			t.Fatalf("ComposeCheckFor unexpected error: %v", cerr)
		}
		if !strings.Contains(strings.ToLower(warn), "does not record its original compose file") {
			t.Fatalf("legacy receipt warning = %q, want explicit uncertainty warning", warn)
		}
	})
}

// Deploy attempt owner verification must use exact Owner digest rather than
// falling back to masked KeyID comparison in Maker.Other:
// (a) two distinct raw keys in the same project sharing the same mask -> foreign rejected;
// (b) key rotation for the same service account -> allowed.
func TestCleanup_DeployAttemptOwnerExactNotMask(t *testing.T) {
	const (
		rawKey1 = "abcd111111111111wxyz"
		rawKey2 = "abcd222222222222wxyz"
	)
	if config.MaskKeyID(rawKey1) != config.MaskKeyID(rawKey2) {
		t.Fatalf("precondition failed: masks differ (%q vs %q)", config.MaskKeyID(rawKey1), config.MaskKeyID(rawKey2))
	}

	t.Run("same_mask_different_raw_keys_rejected", func(t *testing.T) {
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) { return nil, nil },
			listFloatingIPsFn:  func(context.Context, string) ([]*provision.FloatingIP, error) { return nil, nil },
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				return nil, clerrors.Wrap(clerrors.CodeNotFound, "gone", "", &provision.StatusError{Status: 404})
			},
		}
		eng1, dir := newTestEngine(t, cloud, newMockDeployer())
		eng1.Config.ServiceAccountID = ""
		eng1.Config.KeyID = rawKey1

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:    eng1.Config.ProjectID,
			VMName:       "evo-app",
			Description:  "evo-vm-mask-collide",
			FloatingIPID: "fip-mask-1",
			StartedAt:    time.Now().Add(-time.Minute),
		}, eng1.Maker())
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Owner (rawKey1) sees the receipt.
		r1, err := eng1.PendingFloatingIPReceipts("evo-vm-mask-collide")
		if err != nil || len(r1) != 1 {
			t.Fatalf("owner PendingFloatingIPReceipts = (%+v, %v), want 1 receipt", r1, err)
		}

		// Foreign key with the exact same display mask (rawKey2) is rejected for view and close.
		eng2 := *eng1
		eng2.Config.KeyID = rawKey2
		if list, err := eng2.PendingFloatingIPReceipts(""); err != nil || len(list) != 0 {
			t.Fatalf("foreign key unfiltered receipts = (%+v, %v), want empty", list, err)
		}
		if _, err := eng2.PendingFloatingIPReceipts("evo-vm-mask-collide"); clerrors.Reason(err) != clerrors.CodeConfigInvalid {
			t.Fatalf("foreign key addressed receipt err = %v, want CONFIG_INVALID", err)
		}
		req := FloatingIPReconciliation{
			DeploymentID: "evo-vm-mask-collide",
			ReceiptID:    r1[0].ReceiptID,
			Outcome:      "not_created",
			Evidence:     "ops-case-101",
		}
		if err := eng2.ReconcileFloatingIP(context.Background(), req); clerrors.Reason(err) != clerrors.CodeConfigInvalid {
			t.Fatalf("foreign key ReconcileFloatingIP err = %v, want CONFIG_INVALID", err)
		}
		// Original owner can close it.
		if err := eng1.ReconcileFloatingIP(context.Background(), req); err != nil {
			t.Fatalf("owner ReconcileFloatingIP err = %v", err)
		}
	})

	t.Run("same_service_account_rotated_key_allowed", func(t *testing.T) {
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) { return nil, nil },
			listFloatingIPsFn:  func(context.Context, string) ([]*provision.FloatingIP, error) { return nil, nil },
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				return nil, clerrors.Wrap(clerrors.CodeNotFound, "gone", "", &provision.StatusError{Status: 404})
			},
		}
		engOld, dir := newTestEngine(t, cloud, newMockDeployer())
		engOld.Config.ServiceAccountID = "sa-rotated-owner"
		engOld.Config.KeyID = "old-key-111111111111"

		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:   engOld.Config.ProjectID,
			VMName:      "evo-app",
			Description: "evo-vm-sa-rot",
			StartedAt:   time.Now().Add(-time.Minute),
		}, engOld.Maker())
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		engRotated := *engOld
		engRotated.Config.KeyID = "new-key-999999999999"
		receipts, err := engRotated.PendingFloatingIPReceipts("evo-vm-sa-rot")
		if err != nil || len(receipts) != 1 {
			t.Fatalf("rotated SA key PendingFloatingIPReceipts = (%+v, %v), want 1 receipt", receipts, err)
		}
		req := FloatingIPReconciliation{
			DeploymentID: "evo-vm-sa-rot",
			ReceiptID:    receipts[0].ReceiptID,
			Outcome:      "not_created",
			Evidence:     "ops-case-sa-202",
		}
		if err := engRotated.ReconcileFloatingIP(context.Background(), req); err != nil {
			t.Fatalf("rotated SA key ReconcileFloatingIP err = %v", err)
		}
	})
}

// cleanup resolve for deploy_attempt must reject bound, attaching, NAT-attached
// and incomplete (ID-only, empty state) floating IPs, accept confirmed available
// ones, and persist the closure outcome, held AddressID and evidence in state.json.
func TestCleanupResolve_DeployAttemptFIPStatesAndJournal(t *testing.T) {
	const fipID = "00000000-0000-4000-8000-00000000f123"
	cases := []struct {
		name      string
		fip       *provision.FloatingIP
		wantAllow bool
	}{
		{
			name:      "free_available",
			fip:       &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.50", State: "available"},
			wantAllow: true,
		},
		{
			name:      "incomplete_id_only_empty_state",
			fip:       &provision.FloatingIP{ID: fipID},
			wantAllow: false,
		},
		{
			name: "bound_vm",
			fip: &provision.FloatingIP{
				ID: fipID, IPAddress: "203.0.113.50", State: "in_use",
				VM: json.RawMessage(`{"id":"vm-bound-1"}`),
			},
			wantAllow: false,
		},
		{
			name: "bound_interface",
			fip: &provision.FloatingIP{
				ID: fipID, IPAddress: "203.0.113.50", State: "in_use",
				Interface: json.RawMessage(`{"id":"iface-bound-1"}`),
			},
			wantAllow: false,
		},
		{
			name:      "transitional_attaching",
			fip:       &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.50", State: "attaching"},
			wantAllow: false,
		},
		{
			name: "nat_gateway",
			fip: &provision.FloatingIP{
				ID: fipID, IPAddress: "203.0.113.50", State: "available",
				NATGateway: json.RawMessage(`{"id":"snat-gw-1"}`),
			},
			wantAllow: false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) { return nil, nil },
				listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
					return []*provision.FloatingIP{tc.fip}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) { return tc.fip, nil },
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			sf := &state.File{Version: state.CurrentVersion}
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:    eng.Config.ProjectID,
				VMName:       "evo-app",
				Description:  "evo-vm-fip-" + tc.name,
				FloatingIPID: fipID,
				FloatingIP:   "203.0.113.50",
				StartedAt:    time.Now().Add(-time.Minute),
			}, eng.Maker())
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			receipts, err := eng.PendingFloatingIPReceipts("evo-vm-fip-" + tc.name)
			if err != nil || len(receipts) != 1 {
				t.Fatalf("PendingFloatingIPReceipts = (%+v, %v)", receipts, err)
			}
			req := FloatingIPReconciliation{
				DeploymentID: "evo-vm-fip-" + tc.name,
				ReceiptID:    receipts[0].ReceiptID,
				Outcome:      "not_created",
				Evidence:     "OPS-9001",
			}
			err = eng.ReconcileFloatingIP(context.Background(), req)
			if tc.wantAllow && err != nil {
				t.Fatalf("case %s: ReconcileFloatingIP err = %v, want nil", tc.name, err)
			}
			if !tc.wantAllow && err == nil {
				t.Fatalf("case %s: ReconcileFloatingIP succeeded, want contradictory proof rejection", tc.name)
			}
			sfAfter, rerr := state.Read(state.DefaultPath(dir))
			if rerr != nil {
				t.Fatal(rerr)
			}
			if tc.wantAllow {
				if len(sfAfter.AllPendingEngineDeployAttempts()) != 0 {
					t.Fatalf("case %s: receipt still pending", tc.name)
				}
				if len(sfAfter.DeployAttemptResolutions) != 1 {
					t.Fatalf("case %s: DeployAttemptResolutions = %+v, want 1 persisted resolution", tc.name, sfAfter.DeployAttemptResolutions)
				}
				res := sfAfter.DeployAttemptResolutions[0]
				if res.ReceiptID != receipts[0].ReceiptID || res.Outcome != "not_created" || res.Evidence != "OPS-9001" || res.AddressID != fipID {
					t.Fatalf("case %s: persisted resolution = %+v, want AddressID=%s", tc.name, res, fipID)
				}
			} else {
				if len(sfAfter.AllPendingEngineDeployAttempts()) != 1 {
					t.Fatalf("case %s: rejected resolve removed receipt", tc.name)
				}
				if len(sfAfter.DeployAttemptResolutions) != 0 {
					t.Fatalf("case %s: rejected resolve wrote audit entry: %+v", tc.name, sfAfter.DeployAttemptResolutions)
				}
			}
		})
	}
}

// ResolveDeployUpdate in the preview path must honor parent context
// cancellation, never wait 30s per receipt via WithoutCancel, list VMs at most
// once across multiple receipts, and return local state and list read errors.
func TestDeployPreview_ResolveDeployUpdateCancelAndErrors(t *testing.T) {
	t.Run("already_cancelled_context", func(t *testing.T) {
		var listCalls atomic.Int32
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(ctx context.Context, _ string) ([]*provision.VM, error) {
				listCalls.Add(1)
				return nil, ctx.Err()
			},
		}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.ProjectName = "app"
		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:   eng.Config.ProjectID,
			VMName:      "evo-app",
			Description: "evo-vm-cancel-1",
			StartedAt:   time.Now().Add(-time.Minute),
		}, eng.Maker())
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		u, err := eng.ResolveDeployUpdate(ctx, false)
		if u != nil || !stderrors.Is(err, context.Canceled) {
			t.Fatalf("ResolveDeployUpdate(cancelled) = (%+v, %v), want (nil, context.Canceled)", u, err)
		}
		if listCalls.Load() != 0 {
			t.Errorf("ListVMsInProject calls = %d, want 0 on already-cancelled ctx", listCalls.Load())
		}
	})

	t.Run("slow_list_with_multiple_receipts_respects_cancel", func(t *testing.T) {
		var listCalls atomic.Int32
		entered := make(chan struct{})
		var observedDeadline atomic.Int64
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(listCtx context.Context, _ string) ([]*provision.VM, error) {
				if listCalls.Add(1) == 1 {
					if dl, ok := listCtx.Deadline(); ok {
						observedDeadline.Store(dl.UnixNano())
					}
					close(entered)
				}
				<-listCtx.Done()
				return nil, listCtx.Err()
			},
		}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.ProjectName = "app"
		sf := &state.File{Version: state.CurrentVersion}
		for _, desc := range []string{"evo-vm-slow-1", "evo-vm-slow-2", "evo-vm-slow-3"} {
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				ProjectID:   eng.Config.ProjectID,
				VMName:      "evo-app",
				Description: desc,
				StartedAt:   time.Now().Add(-time.Minute),
			}, eng.Maker())
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		// Start the deadline only after engine, receipts, and state setup are done,
		// and synchronize cancellation with entry into ListVMsInProject.
		ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
		defer cancel()
		parentDeadline, _ := ctx.Deadline()
		go func() {
			select {
			case <-entered:
				cancel()
			case <-ctx.Done():
			}
		}()

		u, err := eng.ResolveDeployUpdate(ctx, false)
		if u != nil || (!stderrors.Is(err, context.Canceled) && !stderrors.Is(err, context.DeadlineExceeded)) {
			t.Fatalf("ResolveDeployUpdate(slow) = (%+v, %v), want (nil, Canceled/DeadlineExceeded)", u, err)
		}
		gotDL := observedDeadline.Load()
		if gotDL == 0 || gotDL > parentDeadline.UnixNano() {
			t.Errorf("list context deadline = %v, want <= parent deadline %v (must not use WithoutCancel)", time.Unix(0, gotDL), parentDeadline)
		}
		if listCalls.Load() != 1 {
			t.Errorf("ListVMsInProject calls = %d, want 1 across 3 receipts", listCalls.Load())
		}
	})

	t.Run("local_state_read_error_not_swallowed", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.ProjectName = "app"
		statePath := state.DefaultPath(dir)
		if err := os.MkdirAll(filepath.Dir(statePath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(statePath, []byte("{corrupt-json"), 0o600); err != nil {
			t.Fatal(err)
		}

		u, err := eng.ResolveDeployUpdate(context.Background(), false)
		if u != nil || err == nil {
			t.Fatalf("ResolveDeployUpdate(corrupt state) = (%+v, %v), want error before create preview", u, err)
		}
		p, perr := eng.DeployPreview(context.Background(), "")
		if p != nil || perr == nil {
			t.Fatalf("DeployPreview(corrupt state) = (%+v, %v), want error before create preview", p, perr)
		}
	})

	t.Run("list_error_not_swallowed", func(t *testing.T) {
		listErr := clerrors.Wrap(clerrors.CodeAPIUnreachable, "backend unavailable", "", &provision.StatusError{Status: 503})
		cloud := &mockCloudAPI{
			listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) {
				return nil, listErr
			},
		}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		eng.Config.ProjectName = "app"
		sf := &state.File{Version: state.CurrentVersion}
		sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
			ProjectID:   eng.Config.ProjectID,
			VMName:      "evo-app",
			Description: "evo-vm-list-err",
			StartedAt:   time.Now().Add(-time.Minute),
		}, eng.Maker())
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		u, err := eng.ResolveDeployUpdate(context.Background(), false)
		if u != nil || err == nil {
			t.Fatalf("ResolveDeployUpdate = (%+v, %v), want error", u, err)
		}
		if clerrors.Reason(err) != clerrors.CodeAPIUnreachable || !stderrors.Is(err, listErr) {
			t.Fatalf("ResolveDeployUpdate err = %v (reason %q), want wrapped list error API_UNREACHABLE", err, clerrors.Reason(err))
		}
	})
}

// An untyped error containing "quota" without an HTTP 4xx status or structured
// CLIError refusal code is not a proven creation refusal: Deploy must retain
// the boot FIP (0 DeleteFloatingIP) and record a deploy attempt.
func TestDeploy_UntypedQuotaError_RetainsBootFIP(t *testing.T) {
	cloud := &mockCloudAPI{
		createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
			return &provision.FloatingIP{ID: "fip-untyped-quota", IPAddress: "203.0.113.77", State: "available"}, nil
		},
		createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
			return nil, stderrors.New("transport interrupted while reading quota response")
		},
		listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) {
			return nil, nil
		},
	}
	eng, dir := newTestEngine(t, cloud, newMockDeployer())
	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil {
		t.Fatal("expected error from CreateVM")
	}
	if len(cloud.deletedFIPs) != 0 {
		t.Fatalf("DeleteFloatingIP called %v on untyped quota error, want 0 deletes", cloud.deletedFIPs)
	}
	sf, rerr := state.Read(state.DefaultPath(dir))
	if rerr != nil {
		t.Fatal(rerr)
	}
	pending := sf.AllPendingEngineDeployAttempts()
	if len(pending) != 1 || pending[0].FloatingIPID != "fip-untyped-quota" {
		t.Fatalf("expected retained pending attempt with fip-untyped-quota, got %+v", pending)
	}
}

type attachHookCloud struct {
	*mockCloudAPI
	attachFn func(ctx context.Context, fipID, projectID, ifaceID, name string) (*provision.FloatingIP, error)
}

func (c *attachHookCloud) AttachFloatingIP(ctx context.Context, fipID, projectID, ifaceID, name string) (*provision.FloatingIP, error) {
	if c.attachFn != nil {
		return c.attachFn(ctx, fipID, projectID, ifaceID, name)
	}
	return c.mockCloudAPI.AttachFloatingIP(ctx, fipID, projectID, ifaceID, name)
}

// When AttachFloatingIP returns HTTP 204 / empty body (yielding an ID-only
// FloatingIP), confirmHeldFIP must perform a confirming GetFloatingIP read and
// positively verify final state and ownership before any SSH connect or upload.
func TestDeployRetry_Attach204RequiresConfirmingGetBeforeSSH(t *testing.T) {
	const (
		vmID    = "vm-attach-204"
		fipID   = "fip-attach-204"
		ifaceID = "iface-attach-204"
	)

	cases := []struct {
		name    string
		postGet func() (*provision.FloatingIP, error)
		wantErr bool
		wantSSH bool
	}{
		{
			name: "confirming_get_error_stops_before_ssh",
			postGet: func() (*provision.FloatingIP, error) {
				return nil, clerrors.Wrap(clerrors.CodeAPIError, "get fip failed", "", &provision.StatusError{Status: 503})
			},
			wantErr: true,
			wantSSH: false,
		},
		{
			name: "confirming_get_foreign_vm_stops_before_ssh",
			postGet: func() (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: fipID, IPAddress: "203.0.113.88", State: "in_use",
					VM: json.RawMessage(`{"id":"vm-foreign-owner"}`),
				}, nil
			},
			wantErr: true,
			wantSSH: false,
		},
		{
			name: "confirming_get_incomplete_id_only_stops_before_ssh",
			postGet: func() (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID}, nil
			},
			wantErr: true,
			wantSSH: false,
		},
		{
			name: "confirming_get_owned_interface_proceeds",
			postGet: func() (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: fipID, IPAddress: "203.0.113.88", State: "in_use",
					Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
				}, nil
			},
			wantErr: false,
			wantSSH: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var putCalls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/api/v1/floating-ips/"+fipID) {
					putCalls.Add(1)
					w.WriteHeader(http.StatusNoContent)
					return
				}
				http.NotFound(w, r)
			}))
			t.Cleanup(srv.Close)

			adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
			adapter.SetToken("test-token")

			var attached atomic.Bool
			var postAttachGets atomic.Int32
			base := &mockCloudAPI{
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.88", CreatedAt: time.Now()}, nil
				},
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					return &provision.VMDetail{
						ID: id, Name: "evo-app", State: "active",
						Interfaces: []provision.VMInterface{{ID: ifaceID, Primary: true, State: "created"}},
					}, nil
				},
				getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
					if !attached.Load() {
						return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.88", State: "available"}, nil
					}
					postAttachGets.Add(1)
					return tc.postGet()
				},
			}
			cloud := &attachHookCloud{
				mockCloudAPI: base,
				attachFn: func(ctx context.Context, id, projectID, ifID, name string) (*provision.FloatingIP, error) {
					res, err := adapter.AttachFloatingIP(ctx, id, projectID, ifID, name)
					attached.Store(true)
					return res, err
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, base, dep)
			eng.Cloud = cloud
			opts := newDeployOpts(t, dir)
			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:                    vmID,
					VMID:                  vmID,
					VMName:                "evo-app",
					VMIP:                  "203.0.113.88",
					FloatingIPID:          fipID,
					FloatingIPUnconfirmed: true,
					ProjectID:             eng.Config.ProjectID,
					Region:                eng.Config.Region,
					SSHUser:               "ubuntu",
					SecurityGroupID:       "sg-1",
					ComposePath:           composePath(opts.ComposeFile),
					Status:                "creating",
					CreatedAt:             time.Now().Add(-time.Minute),
					UpdatedAt:             time.Now().Add(-time.Minute),
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), opts)
			if tc.wantErr && err == nil {
				t.Fatalf("case %s: Deploy succeeded, want error when confirming GET fails or shows foreign binding", tc.name)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("case %s: Deploy err = %v, want nil", tc.name, err)
			}
			if putCalls.Load() != 1 {
				t.Fatalf("case %s: PUT calls = %d, want 1", tc.name, putCalls.Load())
			}
			if postAttachGets.Load() < 1 {
				t.Fatalf("case %s: confirming GetFloatingIP calls after 204 PUT = %d, want >= 1", tc.name, postAttachGets.Load())
			}
			if tc.wantSSH {
				if connects.Load() == 0 || uploads.Load() == 0 {
					t.Fatalf("case %s: expected SSH connect & upload, got (connect:%d, upload:%d)", tc.name, connects.Load(), uploads.Load())
				}
			} else {
				if connects.Load() != 0 || uploads.Load() != 0 {
					t.Fatalf("case %s: SSH activity = (connect:%d, upload:%d), want (0, 0)", tc.name, connects.Load(), uploads.Load())
				}
				rec := readActive(t, dir)
				if rec == nil || !rec.FloatingIPUnconfirmed {
					t.Fatalf("case %s: expected FloatingIPUnconfirmed=true preserved, got %+v", tc.name, rec)
				}
			}
		})
	}
}

// Immediate discovery after an uncertain CreateVM error (HTTP 408) or a foreign
// boot FIP binding during provisioning must fail before any SSH connect or upload.
func TestDeploy_Immediate408AndForeignBootFIP_StopsBeforeSSH(t *testing.T) {
	t.Run("immediate_408_discovery_and_resume_foreign_binding", func(t *testing.T) {
		const vmID = "vm-408-imm"
		const fipID = "fip-408-imm"
		cloud := &mockCloudAPI{
			createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.92", State: "available"}, nil
			},
			createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
				return nil, clerrors.Wrap(clerrors.CodeAPIError, "request timeout", "", &provision.StatusError{Status: http.StatusRequestTimeout})
			},
			getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
				return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.92", CreatedAt: time.Now()}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: id, IPAddress: "203.0.113.92", State: "in_use",
					VM: json.RawMessage(`{"id":"vm-other-owner"}`),
				}, nil
			},
		}
		cloud.listVMsInProjectFn = func(context.Context, string) ([]*provision.VM, error) {
			return []*provision.VM{{
				ID:                  vmID,
				Name:                cloud.createReq.Name,
				Status:              "active",
				PublicIP:            "203.0.113.92",
				CreatedAt:           time.Now(),
				CreationDescription: cloud.createReq.Description,
			}}, nil
		}

		dep1, c1, u1 := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep1)
		opts := newDeployOpts(t, dir)
		if err := eng.Deploy(context.Background(), opts); err == nil {
			t.Fatal("run 1 after 408 succeeded, want error")
		}
		if c1.Load() != 0 || u1.Load() != 0 {
			t.Fatalf("run 1 SSH = (%d, %d), want (0, 0)", c1.Load(), u1.Load())
		}

		// Run 2 resumes the immediately recorded VM; foreign FIP binding must stop before SSH.
		dep2, c2, u2 := newCountingMockDeployer()
		eng2 := *eng
		eng2.Deployer = dep2
		if err := eng2.Deploy(context.Background(), opts); err == nil {
			t.Fatal("run 2 succeeded with foreign FIP binding, want error before SSH")
		}
		if c2.Load() != 0 || u2.Load() != 0 {
			t.Fatalf("run 2 SSH = (%d, %d), want (0, 0)", c2.Load(), u2.Load())
		}
	})

	t.Run("fresh_provision_foreign_boot_fip_not_downgraded_to_warning", func(t *testing.T) {
		cloud := &mockCloudAPI{
			createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: "fip-boot-foreign", IPAddress: "203.0.113.93", State: "available"}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: id, IPAddress: "203.0.113.93", State: "in_use",
					VM: json.RawMessage(`{"id":"vm-unrelated"}`),
				}, nil
			},
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
			t.Fatal("Deploy succeeded despite foreign boot FIP binding")
		}
		if connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
		}
	})
}

// FloatingIPUnconfirmed must remain set until the first successful SSH
// connection stores SSHHostKeyFingerprint. If a run stops between FIP
// verification and first SSH and the FIP is reassigned to another VM, the
// next run must re-verify ownership and fail with 0 Connect and 0 Upload.
// Legacy unfinished records without a saved HostKey must also verify before SSH.
func TestDeployRetry_RestartBeforeFirstSSHReverifiesFIP(t *testing.T) {
	t.Run("interrupted_before_first_ssh_rechecks_on_restart", func(t *testing.T) {
		const vmID = "vm-pre-ssh"
		const fipID = "fip-pre-ssh"
		ownerID := vmID
		cloud := &mockCloudAPI{
			getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
				return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.94", CreatedAt: time.Now()}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: id, IPAddress: "203.0.113.94", State: "in_use",
					VM: json.RawMessage(`{"id":"` + ownerID + `"}`),
				}, nil
			},
		}

		// Run 1: confirmHeldFIP passes, then SSH Connect is cancelled before host key is saved.
		runCtx, runCancel := context.WithCancel(context.Background())
		dep1 := newMockDeployer()
		dep1.hold = func(_ context.Context, op string) error {
			if op == "connect" {
				runCancel()
				return context.Canceled
			}
			return nil
		}
		eng1, dir := newTestEngine(t, cloud, dep1)
		opts := newDeployOpts(t, dir)
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  "203.0.113.94",
				FloatingIPID:          fipID,
				FloatingIPUnconfirmed: true,
				ProjectID:             eng1.Config.ProjectID,
				Region:                eng1.Config.Region,
				SSHUser:               "ubuntu",
				SecurityGroupID:       "sg-1",
				ComposePath:           composePath(opts.ComposeFile),
				Status:                "provisioned",
				CreatedAt:             time.Now().Add(-time.Minute),
				UpdatedAt:             time.Now().Add(-time.Minute),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		if err := eng1.Deploy(runCtx, opts); err == nil {
			t.Fatal("run 1 expected cancel error before first SSH succeeded")
		}
		mid := readActive(t, dir)
		if mid == nil || !mid.FloatingIPUnconfirmed || mid.SSHHostKeyFingerprint != "" {
			t.Fatalf("after pre-SSH interruption: record = %+v, want FloatingIPUnconfirmed=true and empty HostKey", mid)
		}

		// Between Run 1 and Run 2, FIP moves to a foreign VM.
		ownerID = "vm-foreign-after-restart"
		dep2, c2, u2 := newCountingMockDeployer()
		eng2 := *eng1
		eng2.Deployer = dep2
		if err := eng2.Deploy(context.Background(), opts); err == nil {
			t.Fatal("run 2 succeeded after FIP moved to foreign VM before first SSH")
		}
		if c2.Load() != 0 || u2.Load() != 0 {
			t.Fatalf("run 2 SSH = (%d, %d), want (0, 0)", c2.Load(), u2.Load())
		}
	})

	t.Run("legacy_unfinished_record_without_host_key_verifies_fip", func(t *testing.T) {
		const vmID = "vm-legacy-no-hostkey"
		const fipID = "fip-legacy-no-hostkey"
		cloud := &mockCloudAPI{
			getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
				return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.95", CreatedAt: time.Now()}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{
					ID: id, IPAddress: "203.0.113.95", State: "in_use",
					VM: json.RawMessage(`{"id":"vm-foreign-legacy"}`),
				}, nil
			},
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		opts := newDeployOpts(t, dir)
		// Legacy unfinished record: FloatingIPUnconfirmed=false, SSHHostKeyFingerprint="".
		sf := &state.File{
			Version: state.CurrentVersion,
			Deployments: []state.DeploymentRecord{{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  "203.0.113.95",
				FloatingIPID:          fipID,
				FloatingIPUnconfirmed: false,
				SSHHostKeyFingerprint: "",
				ProjectID:             eng.Config.ProjectID,
				Region:                eng.Config.Region,
				SSHUser:               "ubuntu",
				SecurityGroupID:       "sg-1",
				ComposePath:           composePath(opts.ComposeFile),
				Status:                "provisioned",
				CreatedAt:             time.Now().Add(-time.Minute),
				UpdatedAt:             time.Now().Add(-time.Minute),
			}},
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		if err := eng.Deploy(context.Background(), opts); err == nil {
			t.Fatal("legacy unfinished deploy without HostKey succeeded despite foreign FIP")
		}
		if connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
		}
	})

	// Historical ssh_timeout and ssh_auth_failed records with empty host key,
	// FloatingIPUnconfirmed=false, and non-empty VMIP must verify FIP ownership
	// before SSH Connect.
	for _, status := range []string{"ssh_timeout", "ssh_auth_failed"} {
		t.Run("historical_"+status+"_without_host_key_verifies_fip", func(t *testing.T) {
			const vmID = "vm-hist-no-hostkey"
			const fipID = "fip-hist-no-hostkey"
			cloud := &mockCloudAPI{
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: "203.0.113.96", CreatedAt: time.Now()}, nil
				},
				getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
					return &provision.FloatingIP{
						ID: id, IPAddress: "203.0.113.96", State: "in_use",
						VM: json.RawMessage(`{"id":"vm-foreign-hist"}`),
					}, nil
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)
			sf := &state.File{
				Version: state.CurrentVersion,
				Deployments: []state.DeploymentRecord{{
					ID:                    vmID,
					VMID:                  vmID,
					VMName:                "evo-app",
					VMIP:                  "203.0.113.96",
					FloatingIPID:          fipID,
					FloatingIPUnconfirmed: false,
					SSHHostKeyFingerprint: "",
					ProjectID:             eng.Config.ProjectID,
					Region:                eng.Config.Region,
					SSHUser:               "ubuntu",
					SecurityGroupID:       "sg-1",
					ComposePath:           composePath(opts.ComposeFile),
					Status:                status,
					CreatedAt:             time.Now().Add(-time.Minute),
					UpdatedAt:             time.Now().Add(-time.Minute),
				}},
			}
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			if err := eng.Deploy(context.Background(), opts); err == nil {
				t.Fatalf("historical %s deploy without HostKey succeeded despite foreign FIP", status)
			}
			if connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("%s SSH activity = (connect:%d, upload:%d), want (0, 0)", status, connects.Load(), uploads.Load())
			}
		})
	}
}

// Fresh VM creation must strictly confirm held/boot FIP ownership and terminal
// state before the first SSH connect: ID-only PUT without confirmed GET,
// in_use without owner, and attach/GetVMDetail errors must all fail before
// waitForSSH with Connect=0, Upload=0 while keeping the deployment resumable.
func TestDeploy_FreshProvision_StrictFIPBeforeFirstSSH(t *testing.T) {
	t.Run("id_only_put_unconfirmed_stops_before_ssh", func(t *testing.T) {
		const fipID = "fip-idonly-create"
		var postAttachGets atomic.Int32
		var attached atomic.Bool
		baseCloud := &mockCloudAPI{
			createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID, Name: req.Name, IPAddress: "203.0.113.120", State: "available"}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				if attached.Load() {
					postAttachGets.Add(1)
					return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.120", State: "attaching"}, nil
				}
				return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.120", State: "available"}, nil
			},
		}
		cloud := &attachHookCloud{
			mockCloudAPI: baseCloud,
			attachFn: func(_ context.Context, id, _, _, _ string) (*provision.FloatingIP, error) {
				attached.Store(true)
				return &provision.FloatingIP{ID: id}, nil
			},
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, baseCloud, dep)
		eng.Cloud = cloud
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
			t.Fatal("Deploy succeeded after ID-only PUT with unconfirmed confirming GET")
		}
		if postAttachGets.Load() < 1 {
			t.Fatalf("expected confirming GetFloatingIP after ID-only PUT, got %d", postAttachGets.Load())
		}
		if connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
		}
		rec := readActive(t, dir)
		if rec == nil || rec.VMID == "" || rec.FloatingIPID != fipID || !rec.FloatingIPUnconfirmed {
			t.Fatalf("state after unconfirmed ID-only PUT = %+v, want resumable record with FloatingIPUnconfirmed=true", rec)
		}
	})

	t.Run("in_use_without_owner_stops_before_ssh", func(t *testing.T) {
		const fipID = "fip-no-owner-create"
		cloud := &mockCloudAPI{
			createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID, Name: req.Name, IPAddress: "203.0.113.121", State: "available"}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.121", State: "in_use"}, nil
			},
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
			t.Fatal("Deploy succeeded with in_use FIP that has no confirmed VM/interface owner")
		}
		if connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
		}
		rec := readActive(t, dir)
		if rec == nil || rec.VMID == "" || rec.FloatingIPID != fipID || !rec.FloatingIPUnconfirmed {
			t.Fatalf("state after ownerless in_use FIP = %+v, want resumable record with FloatingIPUnconfirmed=true", rec)
		}
	})

	t.Run("post_boot_assign_in_use_without_owner_stops_before_ssh", func(t *testing.T) {
		const fipID = "fip-no-owner-post-boot"
		var createCalls atomic.Int32
		var sawPostBootIface atomic.Bool
		cloud := &mockCloudAPI{
			createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				if createCalls.Add(1) == 1 {
					return nil, clerrors.Wrap(clerrors.CodeAPIError, "bad request", "", &provision.StatusError{Status: 400, Body: "bad"})
				}
				if req.InterfaceID != "" {
					sawPostBootIface.Store(true)
				}
				return &provision.FloatingIP{ID: fipID, Name: req.Name, IPAddress: "203.0.113.123", State: "in_use"}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.123", State: "in_use"}, nil
			},
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
			t.Fatal("Deploy succeeded with post-boot in_use FIP that has no confirmed VM/interface owner")
		}
		if createCalls.Load() != 2 || !sawPostBootIface.Load() {
			t.Fatalf("CreateFloatingIP calls=%d sawPostBootIface=%t, want 2 calls entering post-boot assignFloatingIP", createCalls.Load(), sawPostBootIface.Load())
		}
		if connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
		}
		rec := readActive(t, dir)
		if rec == nil || rec.VMID == "" || rec.Status != "provisioned" || rec.FloatingIPID != fipID || !rec.FloatingIPUnconfirmed {
			t.Fatalf("state after post-boot ownerless in_use FIP = %+v, want resumable provisioned record with FloatingIPUnconfirmed=true", rec)
		}
	})

	t.Run("attach_error_stops_before_ssh", func(t *testing.T) {
		const fipID = "fip-attach-err-create"
		baseCloud := &mockCloudAPI{
			createFloatingIPFn: func(_ context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: fipID, Name: req.Name, IPAddress: "203.0.113.122", State: "available"}, nil
			},
			getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
				return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.122", State: "available"}, nil
			},
		}
		cloud := &attachHookCloud{
			mockCloudAPI: baseCloud,
			attachFn: func(context.Context, string, string, string, string) (*provision.FloatingIP, error) {
				return nil, stderrors.New("attach rejected by platform")
			},
		}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, baseCloud, dep)
		eng.Cloud = cloud
		if err := eng.Deploy(context.Background(), newDeployOpts(t, dir)); err == nil {
			t.Fatal("Deploy succeeded despite AttachFloatingIP failure")
		}
		if connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
		}
		rec := readActive(t, dir)
		if rec == nil || rec.VMID == "" || rec.FloatingIPID != fipID || !rec.FloatingIPUnconfirmed {
			t.Fatalf("state after attach error = %+v, want resumable record with FloatingIPUnconfirmed=true", rec)
		}
	})
}

// Failing to persist SSHHostKeyFingerprint after the first SSH connect must
// abort immediately before prepareDocker and Upload (Upload=0).
func TestDeploy_HostKeySaveFailure_StopsBeforeUpload(t *testing.T) {
	dep, connects, uploads := newCountingMockDeployer()
	eng, dir := newTestEngine(t, &mockCloudAPI{}, dep)
	statePath := state.DefaultPath(dir)

	var injected atomic.Bool
	prevHold := dep.hold
	dep.hold = func(ctx context.Context, op string) error {
		if err := prevHold(ctx, op); err != nil {
			return err
		}
		if op == "connect" && injected.CompareAndSwap(false, true) {
			// Replace state.json with a non-empty directory so atomic rename
			// in state.Write fails deterministically on Unix and Windows.
			if err := os.Remove(statePath); err != nil {
				return err
			}
			if err := os.Mkdir(statePath, 0o700); err != nil {
				return err
			}
			if err := os.WriteFile(filepath.Join(statePath, "blocker"), []byte("x"), 0o600); err != nil {
				return err
			}
		}
		return nil
	}

	err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
	if err == nil {
		t.Fatal("Deploy succeeded despite failing to persist SSHHostKeyFingerprint")
	}
	if connects.Load() != 1 {
		t.Fatalf("Connect calls = %d, want 1", connects.Load())
	}
	if uploads.Load() != 0 {
		t.Fatalf("Upload calls = %d, want 0 when host-key persistence fails", uploads.Load())
	}
}

// Compose bytes modified on disk while waiting for VM/SSH/Docker must not swap
// the uploaded file or desync DeployedHash: Deploy uploads the single verified
// byte snapshot read before waiting, and DeployedHash matches the uploaded bytes.
func TestDeploy_ComposeTOCTOU_UploadsApprovedSnapshotAndMatchesDeployedHash(t *testing.T) {
	var uploadedBytes []byte
	dep := newMockDeployer()
	eng, dir := newTestEngine(t, &mockCloudAPI{}, dep)
	opts := newDeployOpts(t, dir)

	approvedBytes, err := os.ReadFile(opts.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	approvedParsed, err := compose.Parse(opts.ComposeFile)
	if err != nil {
		t.Fatal(err)
	}
	tamperedBytes := []byte("services:\n  web:\n    image: evil:latest\n    ports:\n      - \"9999:9999\"\n")

	var tampered atomic.Bool
	dep.hold = func(_ context.Context, op string) error {
		if op == "connect" && tampered.CompareAndSwap(false, true) {
			return os.WriteFile(opts.ComposeFile, tamperedBytes, 0o644)
		}
		return nil
	}

	recDep := &recordingUploadDeployer{mockDeployer: dep, onUpload: func(files []deploy.FileEntry) {
		if len(files) > 0 {
			uploadedBytes = append([]byte(nil), files[0].Content...)
		}
	}}
	eng.Deployer = recDep

	if err := eng.Deploy(context.Background(), opts); err != nil {
		t.Fatalf("Deploy: %v", err)
	}
	if !bytes.Equal(uploadedBytes, approvedBytes) {
		t.Fatalf("uploaded bytes differ from approved snapshot:\ngot:  %q\nwant: %q", uploadedBytes, approvedBytes)
	}
	rec := readActive(t, dir)
	if rec == nil || rec.DeployedHash != approvedParsed.Hash {
		t.Fatalf("DeployedHash = %v, want approved hash %s", rec, approvedParsed.Hash)
	}
	gotHash := fmt.Sprintf("%x", sha256.Sum256(uploadedBytes))
	if rec.DeployedHash != gotHash {
		t.Fatalf("DeployedHash %s != sha256(uploaded) %s", rec.DeployedHash, gotHash)
	}
}

type recordingUploadDeployer struct {
	*mockDeployer
	onUpload func([]deploy.FileEntry)
}

func (d *recordingUploadDeployer) Upload(ctx context.Context, files []deploy.FileEntry) error {
	if d.onUpload != nil {
		d.onUpload(files)
	}
	return d.mockDeployer.Upload(ctx, files)
}

// Reconciling a deploy_attempt receipt as not_created must use strict cleanup
// readback (ReadFloatingIPForCleanup) so an ambiguous gateway 404 without a
// service not-found body keeps the receipt open.
func TestCleanupResolve_DeployAttemptNotCreated_AmbiguousGateway404KeepsReceipt(t *testing.T) {
	const fipID = "00000000-0000-4000-8000-00000000c404"
	const marker = "evo-vm-ambiguous-404"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && strings.Contains(r.URL.Path, "/api/v1/vms"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"items":[]}`))
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/floating-ips/"+fipID:
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte("404 page not found"))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
	dir := t.TempDir()
	eng := &Engine{
		Config:   config.Config{ProjectID: "proj-1", KeyID: "k-1"},
		Auth:     &mockTokenProvider{},
		Cloud:    adapter,
		StateDir: dir,
		Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModePlain, false),
		Timings:  fastTimings,
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
		ProjectID:    "proj-1",
		VMName:       "evo-app",
		Description:  marker,
		FloatingIPID: fipID,
		FloatingIP:   "203.0.113.44",
		StartedAt:    time.Now().Add(-time.Minute),
	}, eng.Maker())
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	receipts, err := eng.PendingFloatingIPReceipts("")
	if err != nil || len(receipts) != 1 {
		t.Fatalf("FloatingIPReceipts = (%+v, %v), want 1 receipt", receipts, err)
	}
	req := FloatingIPReconciliation{
		DeploymentID: receipts[0].DeploymentID,
		ReceiptID:    receipts[0].ReceiptID,
		Outcome:      "not_created",
		Evidence:     "checked console: VM never created",
	}
	if err := eng.ReconcileFloatingIP(context.Background(), req); err == nil {
		t.Fatal("ReconcileFloatingIP(not_created) succeeded on ambiguous gateway 404, want error keeping receipt open")
	}
	sfAfter, err := state.Read(state.DefaultPath(dir))
	if err != nil {
		t.Fatal(err)
	}
	if len(sfAfter.AllPendingEngineDeployAttempts()) != 1 {
		t.Fatalf("deploy attempt receipt closed on ambiguous 404: %+v", sfAfter.AllPendingEngineDeployAttempts())
	}
}

// H1-a: a deploy_apply "running" record has a floating IP and an empty
// SSHHostKeyFingerprint (TCP:22 check never stores a host key). Subsequent
// deploy must strictly verify current structural FIP ownership before SSH.
func TestDeploy_DeployApplyRunningWithoutFingerprintVerifiesFIPBeforeSSH(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a101"
	const fipID = "00000000-0000-4000-8000-00000000f101"

	for _, tc := range []struct {
		name    string
		fip     *provision.FloatingIP
		wantOK  bool
		wantSSH int32
		wantUp  int32
	}{
		{
			name:    "foreign_owner_blocks_ssh_and_upload",
			fip:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.210", State: "in_use", VM: json.RawMessage(`{"id":"vm-foreign"}`)},
			wantOK:  false,
			wantSSH: 0,
			wantUp:  0,
		},
		{
			name:    "opaque_in_use_without_owner_blocks_ssh_and_upload",
			fip:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.210", State: "in_use"},
			wantOK:  false,
			wantSSH: 0,
			wantUp:  0,
		},
		{
			name:    "confirmed_owner_succeeds_and_pins_fingerprint",
			fip:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.210", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			wantOK:  true,
			wantSSH: 1,
			wantUp:  1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: "203.0.113.210"}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					cp := *tc.fip
					return &cp, nil
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "evo-app",
				VMIP:         "203.0.113.210",
				FloatingIPID: fipID,
				ProjectID:    eng.Config.ProjectID,
				SSHUser:      "ubuntu",
				Status:       "running",
				Source:       state.SourceDeployApply,
				PlanID:       "plan-h1",
				ComposePath:  composePath(opts.ComposeFile),
				CreatedAt:    now,
				UpdatedAt:    now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), opts)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("Deploy err = %v, want nil", err)
				}
				if connects.Load() < tc.wantSSH || uploads.Load() < tc.wantUp {
					t.Fatalf("connects=%d uploads=%d, want >= %d/%d", connects.Load(), uploads.Load(), tc.wantSSH, tc.wantUp)
				}
				sfAfter, rerr := state.Read(state.DefaultPath(dir))
				if rerr != nil || sfAfter.ActiveDeployment() == nil || sfAfter.ActiveDeployment().SSHHostKeyFingerprint == "" {
					t.Fatalf("expected persisted SSHHostKeyFingerprint after confirmed deploy: %+v (%v)", sfAfter, rerr)
				}
				return
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("Deploy err = %v, want API_ERROR + status=partial", err)
			}
			if connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("unconfirmed deploy_apply FIP connected/uploaded: connects=%d uploads=%d", connects.Load(), uploads.Load())
			}
			sfAfter, rerr := state.Read(state.DefaultPath(dir))
			if rerr != nil || sfAfter.FindDeployment(vmID) == nil {
				t.Fatalf("deployment record lost after refusal: %+v (%v)", sfAfter, rerr)
			}
		})
	}
}

// H1-b: BoundTo and lost-FIP mark recovery must match structural IDs only;
// a foreign VM whose name or interface description contains our VM UUID must
// never be treated as owned by our VM.
func TestDeploy_LostFIPRecoveryRejectsSpoofedBoundToName(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a102"
	const fipID = "00000000-0000-4000-8000-00000000f102"

	spoofedVM := provision.FloatingIP{
		ID:        fipID,
		Name:      "fip-evo-app",
		IPAddress: "203.0.113.211",
		State:     "in_use",
		VM:        json.RawMessage(`{"id":"vm-foreign","name":"` + vmID + `"}`),
	}
	if spoofedVM.BoundTo(vmID) {
		t.Fatalf("BoundTo(%q) = true on foreign VM whose name equals vmID, want false", vmID)
	}
	spoofedIface := provision.FloatingIP{
		ID:        fipID,
		Name:      "fip-evo-app",
		IPAddress: "203.0.113.211",
		State:     "in_use",
		Interface: json.RawMessage(`{"id":"iface-foreign","description":"` + vmID + `"}`),
	}
	if spoofedIface.BoundTo(vmID) {
		t.Fatalf("BoundTo(%q) = true on foreign interface whose description equals vmID, want false", vmID)
	}

	cloud := &mockCloudAPI{
		getVMFn: func(context.Context, string) (*provision.VM, error) {
			return &provision.VM{ID: vmID, Name: "evo-app", Status: "active"}, nil
		},
		listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
			cp := spoofedVM
			return []*provision.FloatingIP{&cp}, nil
		},
		getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
			cp := spoofedVM
			return &cp, nil
		},
	}
	dep, connects, uploads := newCountingMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	opts := newDeployOpts(t, dir)
	sf := &state.File{Version: state.CurrentVersion}
	now := time.Now().Add(-time.Minute)
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:          vmID,
		VMID:        vmID,
		VMName:      "evo-app",
		ProjectID:   eng.Config.ProjectID,
		SSHUser:     "ubuntu",
		Status:      "provisioned",
		ComposePath: composePath(opts.ComposeFile),
		CreatedAt:   now,
		UpdatedAt:   now,
	})
	sf.LostFloatingIPs = []state.LostFloatingIP{{
		Name:        "fip-evo-app",
		ProjectID:   eng.Config.ProjectID,
		VMName:      "evo-app",
		VMID:        vmID,
		RequestedAt: now,
		CreatedBy:   eng.Maker(),
	}}
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	if err := eng.Deploy(context.Background(), opts); err == nil {
		t.Fatal("Deploy succeeded using a foreign FIP whose vm.name matched our vmID")
	}
	if connects.Load() != 0 || uploads.Load() != 0 {
		t.Fatalf("spoofed BoundTo caused SSH/upload: connects=%d uploads=%d", connects.Load(), uploads.Load())
	}
}

// H1-c: waitBootFIP must not accept an earlier "down" + owned card when
// subsequent GET calls fail before the polling loop ends.
func TestDeploy_WaitBootFIPDownThenGETErrorsFailsClosed(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a103"
	const fipID = "00000000-0000-4000-8000-00000000f103"

	var gets atomic.Int32
	cloud := &mockCloudAPI{
		getVMFn: func(context.Context, string) (*provision.VM, error) {
			return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: "203.0.113.212"}, nil
		},
		getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
			if gets.Add(1) == 1 {
				return &provision.FloatingIP{
					ID:        fipID,
					IPAddress: "203.0.113.212",
					State:     "down",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				}, nil
			}
			return nil, clerrors.New(clerrors.CodeAPIError, "transient 502", "")
		},
	}
	dep, connects, uploads := newCountingMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	opts := newDeployOpts(t, dir)
	now := time.Now().Add(-time.Minute)
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:                    vmID,
		VMID:                  vmID,
		VMName:                "evo-app",
		VMIP:                  "203.0.113.212",
		FloatingIPID:          fipID,
		FloatingIPUnconfirmed: true,
		ProjectID:             eng.Config.ProjectID,
		SSHUser:               "ubuntu",
		Status:                "provisioned",
		ComposePath:           composePath(opts.ComposeFile),
		CreatedAt:             now,
		UpdatedAt:             now,
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	err := eng.Deploy(context.Background(), opts)
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
		t.Fatalf("Deploy err = %v, want API_ERROR + status=partial after subsequent GET errors", err)
	}
	if connects.Load() != 0 || uploads.Load() != 0 {
		t.Fatalf("stale down card allowed SSH/upload: connects=%d uploads=%d", connects.Load(), uploads.Load())
	}
}

// H1-d: logs must verify current structural FIP ownership before starting a
// first SSH connection when SSHHostKeyFingerprint is empty (including old
// ssh_timeout, ssh_auth_failed, and deploy_apply running records).
func TestLogs_PreFirstSSHVerifiesFIPOwnershipBeforeConnect(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a104"
	const fipID = "00000000-0000-4000-8000-00000000f104"

	cases := []struct {
		name         string
		status       string
		fipID        string
		fipCard      *provision.FloatingIP
		vmIfaces     []provision.VMInterface
		wantConnects int32
	}{
		{
			name:         "ssh_timeout_with_foreign_fip_blocks_ssh",
			status:       "ssh_timeout",
			fipID:        fipID,
			fipCard:      &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "in_use", VM: json.RawMessage(`{"id":"vm-foreign"}`)},
			wantConnects: 0,
		},
		{
			name:         "ssh_auth_failed_with_opaque_in_use_blocks_ssh",
			status:       "ssh_auth_failed",
			fipID:        fipID,
			fipCard:      &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "in_use"},
			wantConnects: 0,
		},
		{
			name:         "ssh_timeout_without_fip_id_and_missing_vm_iface_blocks_ssh",
			status:       "ssh_timeout",
			fipID:        "",
			vmIfaces:     []provision.VMInterface{{ID: "iface-1", Primary: true, State: "created"}},
			wantConnects: 0,
		},
		{
			name:         "deploy_apply_running_with_foreign_fip_blocks_ssh",
			status:       "running",
			fipID:        fipID,
			fipCard:      &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "in_use", VM: json.RawMessage(`{"id":"vm-foreign"}`)},
			wantConnects: 0,
		},
		{
			name:         "legacy_running_without_fip_id_and_missing_vm_iface_blocks_ssh",
			status:       "running",
			fipID:        "",
			vmIfaces:     []provision.VMInterface{{ID: "iface-1", Primary: true, State: "created"}},
			wantConnects: 0,
		},
		{
			name:   "legacy_running_without_fip_id_and_foreign_fip_on_iface_blocks_ssh",
			status: "running",
			fipID:  "",
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.213",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"vm-foreign"}`),
			},
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "in_use"},
			}},
			wantConnects: 0,
		},
		{
			name:   "legacy_running_without_fip_id_confirmed_on_vm_iface_connects",
			status: "running",
			fipID:  "",
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.213",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			},
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "in_use"},
			}},
			wantConnects: 1,
		},
		{
			name:   "legacy_running_without_fip_id_detaching_iface_blocks_ssh",
			status: "running",
			fipID:  "",
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{IPAddress: "203.0.113.213", State: "detaching"},
			}},
			wantConnects: 0,
		},
		{
			name:   "legacy_running_without_fip_id_detaching_iface_with_id_blocks_ssh",
			status: "running",
			fipID:  "",
			fipCard: &provision.FloatingIP{
				ID:        fipID,
				IPAddress: "203.0.113.213",
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			},
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "detaching"},
			}},
			wantConnects: 0,
		},
		{
			name:    "fip_with_empty_ip_detaching_vm_iface_blocks_ssh",
			status:  "running",
			fipID:   fipID,
			fipCard: &provision.FloatingIP{ID: fipID, IPAddress: "", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "detaching"},
			}},
			wantConnects: 0,
		},
		{
			name:         "fip_with_empty_ip_unconfirmed_by_vm_iface_blocks_ssh",
			status:       "running",
			fipID:        fipID,
			fipCard:      &provision.FloatingIP{ID: fipID, IPAddress: "", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			vmIfaces:     []provision.VMInterface{{ID: "iface-1", Primary: true, State: "created"}},
			wantConnects: 0,
		},
		{
			name:    "fip_with_empty_ip_confirmed_by_vm_iface_connects",
			status:  "running",
			fipID:   fipID,
			fipCard: &provision.FloatingIP{ID: fipID, IPAddress: "", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "in_use"},
			}},
			wantConnects: 1,
		},
		{
			name:         "ssh_timeout_with_confirmed_fip_connects",
			status:       "ssh_timeout",
			fipID:        fipID,
			fipCard:      &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.213", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			wantConnects: 1,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: "203.0.113.213"}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					if tc.fipCard == nil {
						return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
					}
					cp := *tc.fipCard
					return &cp, nil
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					return &provision.VMDetail{ID: vmID, Name: "evo-app", State: "running", Interfaces: tc.vmIfaces}, nil
				},
			}
			dep, connects, _ := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "evo-app",
				VMIP:         "203.0.113.213",
				FloatingIPID: tc.fipID,
				ProjectID:    eng.Config.ProjectID,
				SSHUser:      "ubuntu",
				Status:       tc.status,
				CreatedAt:    now,
				UpdatedAt:    now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
			if tc.wantConnects == 0 {
				if err == nil || clerrors.Reason(err) != clerrors.CodeVMProvisionFailed {
					t.Fatalf("Logs err = %v, want VM_PROVISION_FAILED", err)
				}
				if connects.Load() != 0 {
					t.Fatalf("Logs connected %d times without verified FIP ownership", connects.Load())
				}
			} else {
				if err != nil {
					t.Fatalf("Logs err = %v, want nil", err)
				}
				if connects.Load() != tc.wantConnects {
					t.Fatalf("Logs connects = %d, want %d", connects.Load(), tc.wantConnects)
				}
			}
		})
	}
}

// Local SSH key validation errors (CONFIG_INVALID) must be reported by Logs
// before any auth token exchange, VM state read, or pre-first-SSH floating IP
// verification, while never opening an SSH connection.
func TestLogs_InvalidSSHKeyFailsBeforePreFirstSSHFIPCheck(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a106"
	const fipID = "00000000-0000-4000-8000-00000000f106"

	for _, tc := range []struct {
		name  string
		vmID  string
		fipID string
	}{
		{name: "legacy_record_without_vm_id_or_fip_id"},
		{name: "legacy_record_with_vm_id_without_fip_id", vmID: vmID},
		{name: "record_with_vm_id_and_fip_id", vmID: vmID, fipID: fipID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var tokenCalls, getVMCalls, fipReads, detailReads atomic.Int32
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					getVMCalls.Add(1)
					return &provision.VM{ID: tc.vmID, Name: "evo-app", Status: "running", PublicIP: "203.0.113.213"}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					fipReads.Add(1)
					return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					detailReads.Add(1)
					return &provision.VMDetail{ID: tc.vmID, Name: "evo-app", State: "running"}, nil
				},
			}
			dep, connects, _ := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			eng.Auth = &countingTokenProvider{inner: eng.Auth, calls: &tokenCalls}
			eng.SSHKeyPEM, eng.SSHPubKey = nil, ""
			eng.SSHKeyLoader = func() ([]byte, string, error) {
				return nil, "", clerrors.New(clerrors.CodeConfigInvalid, "unprotected private key", "fix key permissions")
			}
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           "test-vm",
				VMID:         tc.vmID,
				VMName:       "evo-app",
				VMIP:         "203.0.113.213",
				FloatingIPID: tc.fipID,
				ProjectID:    eng.Config.ProjectID,
				SSHUser:      "ubuntu",
				Status:       "running",
				CreatedAt:    now,
				UpdatedAt:    now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
			if err == nil || clerrors.Reason(err) != clerrors.CodeConfigInvalid {
				t.Fatalf("Logs err = %v, want CONFIG_INVALID", err)
			}
			if tokenCalls.Load() != 0 || getVMCalls.Load() != 0 {
				t.Fatalf("unexpected network calls before SSH key check: token=%d getVM=%d", tokenCalls.Load(), getVMCalls.Load())
			}
			if fipReads.Load() != 0 || detailReads.Load() != 0 {
				t.Fatalf("unexpected pre-SSH FIP verification calls before SSH key check: fip=%d detail=%d", fipReads.Load(), detailReads.Load())
			}
			if connects.Load() != 0 {
				t.Fatalf("Logs connected %d times with invalid SSH key", connects.Load())
			}
		})
	}
}

// MEDIUM: when FloatingIPUnconfirmed is true on a first destroy (status !=
// "destroying", attempt == 0), releaseFloatingIP must verify ownership before
// sending DELETE; on foreign/opaque/unreadable cards it must send 0 FIP DELETEs
// and keep the receipt on disk.
func TestDestroy_FirstDeleteOfUnconfirmedFIPVerifiesOwnershipBeforeDelete(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a105"
	const fipID = "00000000-0000-4000-8000-00000000f105"

	for _, tc := range []struct {
		name        string
		fipCard     *provision.FloatingIP
		getErr      error
		wantDeletes int
		wantKept    bool
	}{
		{
			name:        "foreign_owner_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "in_use", VM: json.RawMessage(`{"id":"vm-foreign"}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "opaque_in_use_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "in_use"},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "read_error_zero_fip_deletes_and_keeps_receipt",
			getErr:      clerrors.New(clerrors.CodeAPIError, "502 bad gateway", ""),
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "id_only_card_without_state_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "available_with_foreign_vm_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "available", VM: json.RawMessage(`{"id":"vm-foreign"}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "available_with_foreign_interface_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "available", Interface: json.RawMessage(`{"id":"iface-foreign"}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "available_with_nat_gateway_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "available", NATGateway: json.RawMessage(`{"id":"nat-1"}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "available_fip_deletes_cleanly",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "available"},
			wantDeletes: 1,
			wantKept:    false,
		},
		{
			name:        "conflicting_iface_vm_id_ours_and_vm_foreign_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "in_use", Interface: json.RawMessage(`{"id":"iface-1","vm_id":"` + vmID + `","vm":{"id":"vm-foreign"}}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "conflicting_iface_vm_id_foreign_and_vm_ours_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "in_use", Interface: json.RawMessage(`{"id":"iface-1","vm_id":"vm-foreign","vm":{"id":"` + vmID + `"}}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "consistent_iface_vm_id_and_vm_ours_deletes_cleanly",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "in_use", Interface: json.RawMessage(`{"id":"iface-1","vm_id":"` + vmID + `","vm":{"id":"` + vmID + `"}}`)},
			wantDeletes: 1,
			wantKept:    false,
		},
		{
			name:        "bound_to_our_vm_in_use_deletes_cleanly",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			wantDeletes: 1,
			wantKept:    false,
		},
		{
			name:        "detaching_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "detaching", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
		{
			name:        "matching_vm_mismatched_interface_id_zero_fip_deletes_and_keeps_receipt",
			fipCard:     &provision.FloatingIP{ID: fipID, IPAddress: "203.0.113.214", State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"iface-other"}`)},
			wantDeletes: 0,
			wantKept:    true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deleted atomic.Bool
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					if deleted.Load() {
						return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
					}
					return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: "203.0.113.214"}, nil
				},
				deleteVMFn: func(context.Context, string) error {
					deleted.Store(true)
					return nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					if tc.getErr != nil {
						return nil, tc.getErr
					}
					if cloud := tc.fipCard; cloud != nil {
						cp := *cloud
						return &cp, nil
					}
					return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
				},
			}
			// Simulate FIP already gone after DeleteFloatingIP in the positive case.
			var fipDeleted atomic.Bool
			cloud.deleteFloatingIPFn = func(context.Context, string, string) error {
				fipDeleted.Store(true)
				return nil
			}
			origGet := cloud.getFloatingIPFn
			cloud.getFloatingIPFn = func(ctx context.Context, id string) (*provision.FloatingIP, error) {
				if fipDeleted.Load() {
					return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
				}
				return origGet(ctx, id)
			}

			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  "203.0.113.214",
				FloatingIPID:          fipID,
				FloatingIPOwned:       true,
				FloatingIPUnconfirmed: true,
				ProjectID:             eng.Config.ProjectID,
				SSHUser:               "ubuntu",
				Status:                "provisioned",
				CreatedAt:             now,
				UpdatedAt:             now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			var res DestroyResult
			destroyErr := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &res})
			if destroyErr != nil {
				t.Fatalf("Destroy returned unexpected error: %v", destroyErr)
			}
			if tc.wantKept && (res.Status != "partial" || !res.CleanupPending) {
				t.Fatalf("Destroy result = %+v, want partial with CleanupPending=true", res)
			}
			if !tc.wantKept && (res.Status != "destroyed" || res.CleanupPending) {
				t.Fatalf("Destroy result = %+v, want destroyed with CleanupPending=false", res)
			}
			cloud.mu.Lock()
			gotDeletes := len(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if gotDeletes != tc.wantDeletes {
				t.Fatalf("DeleteFloatingIP calls = %d, want %d", gotDeletes, tc.wantDeletes)
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			hasRec := sfAfter.FindDeployment(vmID) != nil
			if hasRec != tc.wantKept {
				t.Fatalf("receipt kept = %t, want %t (deployments=%+v)", hasRec, tc.wantKept, sfAfter.Deployments)
			}
		})
	}
}

// H3 engine boundary: ExpectedTarget must never accept an empty ComposeHash
// and must verify the planned VMName on create; ExpectedComposeHash must be
// compared against the single parsed snapshot used for upload.
func TestDeploy_ExpectedTargetRejectsEmptyHashAndChangedVMName(t *testing.T) {
	t.Run("empty_expected_compose_hash_rejected", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		opts := newDeployOpts(t, dir)
		opts.ExpectedTarget = &DeployTarget{
			ProjectID:   eng.Config.ProjectID,
			Action:      "create",
			VMName:      eng.PlannedVMName(),
			ComposeHash: "",
			Flavor:      opts.Flavor,
			Region:      opts.Region,
			Image:       eng.Config.Image,
			ImageID:     eng.Config.ImageID,
			DiskSize:    eng.Config.DiskSize,
		}
		err := eng.Deploy(context.Background(), opts)
		if !stderrors.Is(err, ErrDeployTargetChanged) {
			t.Fatalf("Deploy(empty ExpectedTarget.ComposeHash) = %v, want ErrDeployTargetChanged", err)
		}
		if cloud.createCalled || connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("mutated on empty expected hash: create=%t connects=%d uploads=%d", cloud.createCalled, connects.Load(), uploads.Load())
		}
	})

	t.Run("changed_planned_vm_name_on_create_rejected", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		eng.Config.ProjectName = "app-new"
		opts := newDeployOpts(t, dir)
		snap, err := compose.Parse(opts.ComposeFile)
		if err != nil {
			t.Fatal(err)
		}
		opts.ExpectedTarget = &DeployTarget{
			ProjectID:   eng.Config.ProjectID,
			Action:      "create",
			VMName:      "evo-app-old",
			ComposeHash: snap.Hash,
			Flavor:      opts.Flavor,
			Region:      opts.Region,
			Image:       eng.Config.Image,
			ImageID:     eng.Config.ImageID,
			DiskSize:    eng.Config.DiskSize,
		}
		err = eng.Deploy(context.Background(), opts)
		if !stderrors.Is(err, ErrDeployTargetChanged) {
			t.Fatalf("Deploy(changed planned VMName) = %v, want ErrDeployTargetChanged", err)
		}
		if cloud.createCalled || connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("mutated on changed planned VMName: create=%t connects=%d uploads=%d", cloud.createCalled, connects.Load(), uploads.Load())
		}
	})

	t.Run("expected_compose_hash_checked_against_single_parsed_snapshot", func(t *testing.T) {
		cloud := &mockCloudAPI{}
		dep, connects, uploads := newCountingMockDeployer()
		eng, dir := newTestEngine(t, cloud, dep)
		opts := newDeployOpts(t, dir)
		opts.ExpectedComposeHash = strings.Repeat("a", 64)
		err := eng.Deploy(context.Background(), opts)
		if !stderrors.Is(err, ErrComposeHashMismatch) || clerrors.Reason(err) != clerrors.CodeConfirmationRequired {
			t.Fatalf("Deploy(mismatched ExpectedComposeHash) = %v, want CONFIRMATION_REQUIRED wrapping ErrComposeHashMismatch", err)
		}
		if cloud.createCalled || connects.Load() != 0 || uploads.Load() != 0 {
			t.Fatalf("mutated on mismatched ExpectedComposeHash: create=%t connects=%d uploads=%d", cloud.createCalled, connects.Load(), uploads.Load())
		}
	})
}

// Legacy state records with a populated VMIP but empty FloatingIPID and empty
// SSHHostKeyFingerprint (both running and ssh_timeout) must confirm that VMIP
// is still attached to our exact VM's interfaces before the first SSH connect.
func TestDeploy_LegacyRecordWithoutFIPIDOrFingerprintVerifiesVMIPBeforeSSH(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a106"
	const fipID = "00000000-0000-4000-8000-00000000f106"
	const ip = "203.0.113.220"

	for _, status := range []string{"running", "ssh_timeout"} {
		for _, tc := range []struct {
			name         string
			vmDetailErr  error
			vmIfaces     []provision.VMInterface
			fipCard      *provision.FloatingIP
			fipSeq       []*provision.FloatingIP
			wantOK       bool
			wantMinReads int
		}{
			{
				name:     "unproven_ip_missing_from_vm_interfaces_blocks_ssh",
				vmIfaces: []provision.VMInterface{{ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created"}},
				wantOK:   false,
			},
			{
				name: "foreign_fip_owner_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
				}},
				fipCard: &provision.FloatingIP{ID: fipID, IPAddress: ip, State: "in_use", VM: json.RawMessage(`{"id":"vm-foreign"}`)},
				wantOK:  false,
			},
			{
				name: "ownerless_fip_card_in_get_fip_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
				}},
				fipCard: &provision.FloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
				wantOK:  false,
			},
			{
				name: "matching_vm_different_interface_id_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
				}},
				fipCard: &provision.FloatingIP{
					ID:        fipID,
					IPAddress: ip,
					State:     "in_use",
					VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					Interface: json.RawMessage(`{"id":"iface-other"}`),
				},
				wantOK: false,
			},
			{
				name:        "vm_detail_read_error_blocks_ssh",
				vmDetailErr: clerrors.New(clerrors.CodeAPIError, "502 bad gateway", ""),
				wantOK:      false,
			},
			{
				name: "detaching_on_vm_interface_without_fip_id_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{IPAddress: ip, State: "detaching"},
				}},
				wantOK: false,
			},
			{
				name: "detaching_on_vm_interface_with_fip_id_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "detaching"},
				}},
				fipCard: &provision.FloatingIP{ID: fipID, IPAddress: ip, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				wantOK:  false,
			},
			{
				name: "single_down_then_error_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "down"},
				}},
				fipSeq: []*provision.FloatingIP{
					{ID: fipID, IPAddress: ip, State: "down", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"iface-1"}`)},
					{ID: fipID, IPAddress: ip, State: "error", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"iface-1"}`)},
				},
				wantOK: false,
			},
			{
				name: "single_down_then_foreign_owner_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "down"},
				}},
				fipSeq: []*provision.FloatingIP{
					{ID: fipID, IPAddress: ip, State: "down", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"iface-1"}`)},
					{ID: fipID, IPAddress: ip, State: "down", VM: json.RawMessage(`{"id":"vm-foreign"}`), Interface: json.RawMessage(`{"id":"iface-foreign"}`)},
				},
				wantOK: false,
			},
			{
				name: "embedded_down_without_fip_id_blocks_ssh",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{IPAddress: ip, State: "down"},
				}},
				wantOK: false,
			},
			{
				name: "sustained_confirmed_down_with_unambiguous_primary_succeeds",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "down"},
				}},
				fipCard:      &provision.FloatingIP{ID: fipID, IPAddress: ip, State: "down", VM: json.RawMessage(`{"id":"` + vmID + `"}`), Interface: json.RawMessage(`{"id":"iface-1"}`)},
				wantOK:       true,
				wantMinReads: confirmedDownPolls,
			},
			{
				name: "confirmed_on_vm_interface_with_fip_id_succeeds",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
				}},
				fipCard: &provision.FloatingIP{ID: fipID, IPAddress: ip, State: "in_use", VM: json.RawMessage(`{"id":"` + vmID + `"}`)},
				wantOK:  true,
			},
			{
				name: "confirmed_on_vm_interface_without_fip_id_succeeds",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
					FloatingIP: &provision.IfaceFloatingIP{IPAddress: ip, State: "in_use"},
				}},
				wantOK: true,
			},
			{
				name: "confirmed_direct_ip_interface_succeeds",
				vmIfaces: []provision.VMInterface{{
					ID: "iface-direct", Type: "direct_ip", IPAddress: ip, Primary: true, State: "created",
				}},
				wantOK: true,
			},
		} {
			t.Run(status+"/"+tc.name, func(t *testing.T) {
				var fipReads atomic.Int32
				cloud := &mockCloudAPI{
					getVMFn: func(context.Context, string) (*provision.VM, error) {
						return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: ip}, nil
					},
					getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
						if tc.vmDetailErr != nil {
							return nil, tc.vmDetailErr
						}
						return &provision.VMDetail{ID: vmID, Name: "evo-app", State: "running", Interfaces: tc.vmIfaces}, nil
					},
					getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
						idx := int(fipReads.Add(1)) - 1
						if len(tc.fipSeq) > 0 {
							if idx >= len(tc.fipSeq) {
								idx = len(tc.fipSeq) - 1
							}
							cp := *tc.fipSeq[idx]
							return &cp, nil
						}
						if tc.fipCard == nil {
							return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
						}
						cp := *tc.fipCard
						return &cp, nil
					},
				}
				dep, connects, uploads := newCountingMockDeployer()
				eng, dir := newTestEngine(t, cloud, dep)
				var tcpProbes atomic.Int32
				eng.SSHDial = func(context.Context, string) error {
					tcpProbes.Add(1)
					return nil
				}
				opts := newDeployOpts(t, dir)
				now := time.Now().Add(-time.Minute)
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:          vmID,
					VMID:        vmID,
					VMName:      "evo-app",
					VMIP:        ip,
					ProjectID:   eng.Config.ProjectID,
					SSHUser:     "ubuntu",
					Status:      status,
					ComposeHash: "old-hash-forcing-update",
					ComposePath: composePath(opts.ComposeFile),
					CreatedAt:   now,
					UpdatedAt:   now,
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				// Preview (--dry-run) must verify ownership before ReachSSH (0 TCP 22 on unconfirmed).
				dryOpts := opts
				dryOpts.DryRun = true
				dryOpts.Yes = false
				dryErr := eng.Deploy(context.Background(), dryOpts)
				if tc.wantOK {
					if dryErr != nil {
						t.Fatalf("dry-run Deploy err = %v, want nil", dryErr)
					}
					if tc.wantMinReads > 0 && int(fipReads.Load()) < tc.wantMinReads {
						t.Fatalf("dry-run GetFloatingIP calls = %d, want >= %d", fipReads.Load(), tc.wantMinReads)
					}
					if tcpProbes.Load() != 1 {
						t.Fatalf("dry-run confirmed record tcpProbes = %d, want 1", tcpProbes.Load())
					}
					tcpProbes.Store(0)
				} else {
					var dryCE *clerrors.CLIError
					if !stderrors.As(dryErr, &dryCE) || dryCE.Code != clerrors.CodeAPIError || dryCE.Details["status"] != "partial" {
						t.Fatalf("dry-run Deploy err = %v, want API_ERROR + status=partial", dryErr)
					}
					if tcpProbes.Load() != 0 || connects.Load() != 0 || uploads.Load() != 0 {
						t.Fatalf("dry-run unproven legacy VMIP caused TCP/SSH: tcpProbes=%d connects=%d uploads=%d", tcpProbes.Load(), connects.Load(), uploads.Load())
					}
				}

				// Reset read sequence for confirmed deploy run.
				fipReads.Store(0)

				// Confirmed deploy must also have 0 TCP 22 on failure and clear rec.VMIP with FloatingIPUnconfirmed=true.
				err := eng.Deploy(context.Background(), opts)
				if tc.wantOK {
					if err != nil {
						t.Fatalf("Deploy err = %v, want nil", err)
					}
					if tc.wantMinReads > 0 && int(fipReads.Load()) < tc.wantMinReads {
						t.Fatalf("confirmed Deploy GetFloatingIP calls = %d, want >= %d", fipReads.Load(), tc.wantMinReads)
					}
					if connects.Load() == 0 || uploads.Load() == 0 {
						t.Fatalf("confirmed legacy record did not deploy: connects=%d uploads=%d", connects.Load(), uploads.Load())
					}
				} else {
					var ce *clerrors.CLIError
					if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
						t.Fatalf("Deploy err = %v, want API_ERROR + status=partial", err)
					}
					if tcpProbes.Load() != 0 || connects.Load() != 0 || uploads.Load() != 0 {
						t.Fatalf("unproven legacy VMIP caused TCP/SSH/upload: tcpProbes=%d connects=%d uploads=%d", tcpProbes.Load(), connects.Load(), uploads.Load())
					}
					rec := readActive(t, dir)
					if rec == nil || !rec.FloatingIPUnconfirmed || rec.VMIP != "" {
						t.Fatalf("state after failed legacy Deploy = %+v, want FloatingIPUnconfirmed=true and VMIP=\"\"", rec)
					}
				}
			})
		}
	}
}

// When GetFloatingIP returns a card owned by our VM but with an empty IPAddress,
// deploy must independently confirm the destination IP from the VM's interfaces
// before the first SSH connect, failing closed with Connect=0/Upload=0 if absent.
func TestDeploy_HeldFIPWithEmptyIPAddressRequiresIndependentConfirmation(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a107"
	const fipID = "00000000-0000-4000-8000-00000000f107"
	const ip = "203.0.113.221"

	for _, tc := range []struct {
		name     string
		vmIfaces []provision.VMInterface
		wantOK   bool
	}{
		{
			name:     "empty_fip_ip_without_vm_interface_proof_blocks_ssh",
			vmIfaces: []provision.VMInterface{{ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created"}},
			wantOK:   false,
		},
		{
			name: "empty_fip_ip_detaching_vm_interface_blocks_ssh",
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "detaching"},
			}},
			wantOK: false,
		},
		{
			name: "empty_fip_ip_confirmed_by_vm_interface_succeeds",
			vmIfaces: []provision.VMInterface{{
				ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
				FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
			}},
			wantOK: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: ip}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					return &provision.FloatingIP{
						ID:        fipID,
						IPAddress: "",
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					}, nil
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					return &provision.VMDetail{ID: vmID, Name: "evo-app", State: "running", Interfaces: tc.vmIfaces}, nil
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "evo-app",
				VMIP:         ip,
				FloatingIPID: fipID,
				ProjectID:    eng.Config.ProjectID,
				SSHUser:      "ubuntu",
				Status:       "running",
				ComposeHash:  "old-hash-forcing-update",
				ComposePath:  composePath(opts.ComposeFile),
				CreatedAt:    now,
				UpdatedAt:    now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			err := eng.Deploy(context.Background(), opts)
			if tc.wantOK {
				if err != nil {
					t.Fatalf("Deploy err = %v, want nil", err)
				}
				if connects.Load() == 0 || uploads.Load() == 0 {
					t.Fatalf("confirmed empty-IP FIP did not deploy: connects=%d uploads=%d", connects.Load(), uploads.Load())
				}
			} else {
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
					t.Fatalf("Deploy err = %v, want API_ERROR + status=partial", err)
				}
				if connects.Load() != 0 || uploads.Load() != 0 {
					t.Fatalf("unconfirmed empty-IP FIP caused SSH/upload: connects=%d uploads=%d", connects.Load(), uploads.Load())
				}
			}
		})
	}
}

// On a legacy "running" record with empty DeployedHash, failing pre-SSH FIP
// verification must not overwrite ComposeHash with the new un-uploaded compose
// hash: once the FIP binding is restored, a plain retry (without --force) must
// upload and apply the new Compose instead of falsely reporting "unchanged".
func TestDeploy_RetryAfterPreSSHFIPFailureOnLegacyRunningRecordUploadsCompose(t *testing.T) {
	const vmID = "00000000-0000-4000-8000-00000000a108"
	const fipID = "00000000-0000-4000-8000-00000000f108"
	const ip = "203.0.113.222"

	for _, tc := range []struct {
		name        string
		fipID       string
		initialHash string
	}{
		{name: "without_fip_id_old_hash", fipID: "", initialHash: "old-hash-forcing-update"},
		{name: "without_fip_id_empty_hash", fipID: "", initialHash: ""},
		{name: "with_fip_id_old_hash", fipID: fipID, initialHash: "old-hash-forcing-update"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var restored atomic.Bool
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: ip}, nil
				},
				getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
					st := "detaching"
					if restored.Load() {
						st = "in_use"
					}
					return &provision.VMDetail{
						ID:    vmID,
						Name:  "evo-app",
						State: "running",
						Interfaces: []provision.VMInterface{{
							ID: "iface-1", IPAddress: "10.0.0.8", Primary: true, State: "created",
							FloatingIP: &provision.IfaceFloatingIP{ID: tc.fipID, IPAddress: ip, State: st},
						}},
					}, nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					if !restored.Load() {
						return &provision.FloatingIP{
							ID:        fipID,
							IPAddress: ip,
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"vm-foreign"}`),
						}, nil
					}
					return &provision.FloatingIP{
						ID:        fipID,
						IPAddress: ip,
						State:     "in_use",
						VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
					}, nil
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)
			parsed, err := compose.Parse(opts.ComposeFile)
			if err != nil {
				t.Fatal(err)
			}
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:           vmID,
				VMID:         vmID,
				VMName:       "evo-app",
				VMIP:         ip,
				FloatingIPID: tc.fipID,
				ProjectID:    eng.Config.ProjectID,
				SSHUser:      "ubuntu",
				Status:       "running",
				ComposeHash:  tc.initialHash,
				DeployedHash: "",
				ComposePath:  composePath(opts.ComposeFile),
				CreatedAt:    now,
				UpdatedAt:    now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			// First Deploy: FIP verification fails before SSH.
			err = eng.Deploy(context.Background(), opts)
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("first Deploy err = %v, want API_ERROR + status=partial", err)
			}
			if connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("first Deploy touched SSH/upload on FIP failure: connects=%d uploads=%d", connects.Load(), uploads.Load())
			}
			mid := readActive(t, dir)
			if mid == nil {
				t.Fatal("expected state record preserved after FIP failure")
			}
			if mid.ComposeHash != tc.initialHash || mid.DeployedHash != "" {
				t.Fatalf("state after pre-SSH FIP failure overwrote deployed identity: ComposeHash=%q (want %q), DeployedHash=%q",
					mid.ComposeHash, tc.initialHash, mid.DeployedHash)
			}

			// Restore FIP binding and retry Deploy without --force.
			restored.Store(true)
			var res DeployResult
			retryOpts := opts
			retryOpts.Force = false
			retryOpts.Result = &res
			if err := eng.Deploy(context.Background(), retryOpts); err != nil {
				t.Fatalf("retry Deploy err = %v, want nil", err)
			}
			if res.Action == "unchanged" || res.Action != "updated" {
				t.Fatalf("retry Deploy action = %q, want %q (not unchanged)", res.Action, "updated")
			}
			if connects.Load() == 0 || uploads.Load() == 0 {
				t.Fatalf("retry Deploy did not connect/upload: connects=%d uploads=%d", connects.Load(), uploads.Load())
			}
			after := readActive(t, dir)
			if after == nil || after.DeployedHash != parsed.Hash || after.ComposeHash != parsed.Hash || after.FloatingIPUnconfirmed {
				t.Fatalf("final state after retry = %+v, want DeployedHash=ComposeHash=%s and FloatingIPUnconfirmed=false", after, parsed.Hash)
			}
		})
	}
}

// When a floating IP card references an interface ID (without a top-level VM
// ID), pre-SSH ownership verification in both Logs and Deploy must reject a
// mismatched VM detail ID as well as any embedded interface floating_ip that
// is transitional (detaching) or disagrees on ID/address, while accepting a
// consistent in_use binding.
func TestPreSSH_FIPInterfaceOwnershipRejectsDetachingAndForeignVMDetail(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000a109"
		fipID   = "00000000-0000-4000-8000-00000000f109"
		ifaceID = "iface-owner-check"
		ip      = "203.0.113.225"
	)

	cases := []struct {
		name     string
		detailID string
		ifaceFIP *provision.IfaceFloatingIP
		wantOK   bool
	}{
		{
			name:     "detaching",
			detailID: vmID,
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "detaching"},
			wantOK:   false,
		},
		{
			name:     "foreign_detail",
			detailID: "00000000-0000-4000-8000-00000000f999",
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
			wantOK:   false,
		},
		{
			name:     "mismatched_nested_fip_id",
			detailID: vmID,
			ifaceFIP: &provision.IfaceFloatingIP{ID: "fip-other", IPAddress: ip, State: "in_use"},
			wantOK:   false,
		},
		{
			name:     "mismatched_nested_fip_ip",
			detailID: vmID,
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: "203.0.113.250", State: "in_use"},
			wantOK:   false,
		},
		{
			name:     "consistent_in_use",
			detailID: vmID,
			ifaceFIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
			wantOK:   true,
		},
	}

	for _, op := range []string{"logs", "deploy"} {
		for _, tc := range cases {
			t.Run(op+"/"+tc.name, func(t *testing.T) {
				cloud := &mockCloudAPI{
					getVMFn: func(context.Context, string) (*provision.VM, error) {
						return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: ip}, nil
					},
					getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
						return &provision.FloatingIP{
							ID:        fipID,
							IPAddress: ip,
							State:     "in_use",
							Interface: json.RawMessage(`{"id":"` + ifaceID + `"}`),
						}, nil
					},
					getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
						return &provision.VMDetail{
							ID:    tc.detailID,
							Name:  "evo-app",
							State: "running",
							Interfaces: []provision.VMInterface{{
								ID:         ifaceID,
								IPAddress:  "10.0.0.9",
								Primary:    true,
								State:      "created",
								FloatingIP: tc.ifaceFIP,
							}},
						}, nil
					},
				}
				dep, connects, uploads := newCountingMockDeployer()
				eng, dir := newTestEngine(t, cloud, dep)
				opts := newDeployOpts(t, dir)
				now := time.Now().Add(-time.Minute)
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:                    vmID,
					VMID:                  vmID,
					VMName:                "evo-app",
					VMIP:                  ip,
					FloatingIPID:          fipID,
					FloatingIPUnconfirmed: true,
					ProjectID:             eng.Config.ProjectID,
					Region:                eng.Config.Region,
					SSHUser:               "ubuntu",
					Status:                "running",
					ComposeHash:           "old-hash-forcing-update",
					ComposePath:           composePath(opts.ComposeFile),
					CreatedAt:             now,
					UpdatedAt:             now,
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				var err error
				if op == "logs" {
					err = eng.Logs(context.Background(), LogsOptions{Tail: 10})
				} else {
					err = eng.Deploy(context.Background(), opts)
				}

				if !tc.wantOK {
					if op == "deploy" {
						var ce *clerrors.CLIError
						if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
							t.Fatalf("%s err = %v, want API_ERROR + status=partial", op, err)
						}
					} else {
						want := clerrors.CodeVMProvisionFailed
						if tc.detailID != vmID {
							want = clerrors.CodeAPIError
						}
						if clerrors.Reason(err) != want {
							t.Fatalf("%s err = %v, want %s", op, err, want)
						}
					}
					if connects.Load() != 0 || uploads.Load() != 0 {
						t.Fatalf("%s SSH activity = (connect:%d, upload:%d), want (0, 0)", op, connects.Load(), uploads.Load())
					}
					return
				}

				if err != nil {
					t.Fatalf("%s err = %v, want nil", op, err)
				}
				if op == "logs" {
					if connects.Load() != 1 || uploads.Load() != 0 {
						t.Fatalf("logs SSH activity = (connect:%d, upload:%d), want (1, 0)", connects.Load(), uploads.Load())
					}
				} else {
					if connects.Load() == 0 || uploads.Load() == 0 {
						t.Fatalf("deploy SSH activity = (connect:%d, upload:%d), want > 0", connects.Load(), uploads.Load())
					}
					rec := readActive(t, dir)
					if rec == nil || rec.FloatingIPUnconfirmed || rec.Status != "running" {
						t.Fatalf("deploy final record = %+v, want running with FloatingIPUnconfirmed=false", rec)
					}
				}
			})
		}
	}
}

// Both AttachFloatingIP direct responses and confirming GET responses after
// HTTP 204 must reject cards with conflicting interface.vm_id / interface.vm
// owner references: Deploy must stop before SSH/Upload keeping
// FloatingIPUnconfirmed=true and the state receipt, and a subsequent Destroy
// must perform 0 FIP DELETEs returning partial + CleanupPending=true. A
// consistent owner card must deploy and destroy cleanly.
func TestDeployThenDestroy_AttachConflictingOwnerRefsBlocksSSHAndFIPDelete(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000a110"
		fipID   = "00000000-0000-4000-8000-00000000f110"
		ifaceID = "iface-attach-owner-consistency"
		ip      = "203.0.113.226"
	)

	sources := []string{"attach_body", "confirming_get_after_204"}
	ownerCases := []struct {
		name      string
		ifaceJSON string
		wantOK    bool
	}{
		{
			name:      "conflict_vm_id_ours_vm_foreign",
			ifaceJSON: `{"id":"` + ifaceID + `","vm_id":"` + vmID + `","vm":{"id":"vm-foreign-owner"}}`,
			wantOK:    false,
		},
		{
			name:      "conflict_vm_id_foreign_vm_ours",
			ifaceJSON: `{"id":"` + ifaceID + `","vm_id":"vm-foreign-owner","vm":{"id":"` + vmID + `"}}`,
			wantOK:    false,
		},
		{
			name:      "consistent_owner",
			ifaceJSON: `{"id":"` + ifaceID + `","vm_id":"` + vmID + `","vm":{"id":"` + vmID + `"}}`,
			wantOK:    true,
		},
	}

	for _, source := range sources {
		for _, tc := range ownerCases {
			t.Run(source+"/"+tc.name, func(t *testing.T) {
				card := provision.FloatingIP{
					ID:        fipID,
					IPAddress: ip,
					State:     "in_use",
					Interface: json.RawMessage(tc.ifaceJSON),
				}

				var put204Calls atomic.Int32
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method == http.MethodPut && strings.Contains(r.URL.Path, "/api/v1/floating-ips/"+fipID) {
						put204Calls.Add(1)
						w.WriteHeader(http.StatusNoContent)
						return
					}
					http.NotFound(w, r)
				}))
				t.Cleanup(srv.Close)

				adapter := provision.NewCloudRuAdapter(srv.Client(), srv.URL)
				adapter.SetToken("test-token")

				var attached atomic.Bool
				var vmDeleted atomic.Bool
				var fipDeleted atomic.Bool
				var postAttachGets atomic.Int32
				var destroyGets atomic.Int32
				var inDestroy atomic.Bool

				base := &mockCloudAPI{
					getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
						if vmDeleted.Load() {
							return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
						}
						return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: ip, CreatedAt: time.Now()}, nil
					},
					deleteVMFn: func(context.Context, string) error {
						vmDeleted.Store(true)
						return nil
					},
					getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
						return &provision.VMDetail{
							ID: id, Name: "evo-app", State: "active",
							Interfaces: []provision.VMInterface{{ID: ifaceID, Primary: true, State: "created"}},
						}, nil
					},
					getFloatingIPFn: func(_ context.Context, id string) (*provision.FloatingIP, error) {
						if fipDeleted.Load() {
							return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
						}
						if inDestroy.Load() {
							destroyGets.Add(1)
						}
						if !attached.Load() {
							return &provision.FloatingIP{ID: id, IPAddress: ip, State: "available"}, nil
						}
						postAttachGets.Add(1)
						cp := card
						return &cp, nil
					},
					deleteFloatingIPFn: func(context.Context, string, string) error {
						fipDeleted.Store(true)
						return nil
					},
				}
				cloud := &attachHookCloud{
					mockCloudAPI: base,
					attachFn: func(ctx context.Context, id, projectID, ifID, name string) (*provision.FloatingIP, error) {
						if source == "confirming_get_after_204" {
							res, err := adapter.AttachFloatingIP(ctx, id, projectID, ifID, name)
							attached.Store(true)
							return res, err
						}
						attached.Store(true)
						cp := card
						return &cp, nil
					},
				}

				dep, connects, uploads := newCountingMockDeployer()
				eng, dir := newTestEngine(t, base, dep)
				eng.Cloud = cloud
				opts := newDeployOpts(t, dir)
				now := time.Now().Add(-time.Minute)
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:                    vmID,
					VMID:                  vmID,
					VMName:                "evo-app",
					VMIP:                  ip,
					FloatingIPID:          fipID,
					FloatingIPOwned:       true,
					FloatingIPUnconfirmed: true,
					ProjectID:             eng.Config.ProjectID,
					Region:                eng.Config.Region,
					SSHUser:               "ubuntu",
					SecurityGroupID:       "sg-1",
					ComposePath:           composePath(opts.ComposeFile),
					Status:                "creating",
					CreatedAt:             now,
					UpdatedAt:             now,
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}

				deployErr := eng.Deploy(context.Background(), opts)
				if source == "confirming_get_after_204" {
					if put204Calls.Load() != 1 || postAttachGets.Load() < 1 {
						t.Fatalf("204 attach path expected PUT=1 and confirming GET>=1, got PUT=%d GET=%d", put204Calls.Load(), postAttachGets.Load())
					}
				}

				if !tc.wantOK {
					var ce *clerrors.CLIError
					if !stderrors.As(deployErr, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
						t.Fatalf("Deploy err = %v, want API_ERROR + status=partial", deployErr)
					}
					if connects.Load() != 0 || uploads.Load() != 0 {
						t.Fatalf("Deploy SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
					}
					rec := readActive(t, dir)
					if rec == nil || rec.FloatingIPID != fipID || !rec.FloatingIPUnconfirmed {
						t.Fatalf("state after failed Deploy = %+v, want receipt with FloatingIPID=%s and FloatingIPUnconfirmed=true", rec, fipID)
					}

					inDestroy.Store(true)
					var dres DestroyResult
					if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &dres}); err != nil {
						t.Fatalf("Destroy returned unexpected error: %v", err)
					}
					if dres.Status != "partial" || !dres.CleanupPending {
						t.Fatalf("Destroy result = %+v, want Status=partial and CleanupPending=true", dres)
					}
					if destroyGets.Load() < 1 {
						t.Fatalf("Destroy expected pre-delete FIP GET >= 1, got %d", destroyGets.Load())
					}
					base.mu.Lock()
					gotDeletes := len(base.deletedFIPs)
					base.mu.Unlock()
					if gotDeletes != 0 {
						t.Fatalf("Destroy DeleteFloatingIP calls = %d, want 0", gotDeletes)
					}
					sfAfter, err := state.Read(state.DefaultPath(dir))
					if err != nil {
						t.Fatal(err)
					}
					if sfAfter.FindDeployment(vmID) == nil {
						t.Fatalf("expected receipt kept on disk after partial Destroy, got %+v", sfAfter.Deployments)
					}
					return
				}

				if deployErr != nil {
					t.Fatalf("Deploy err = %v, want nil", deployErr)
				}
				if connects.Load() == 0 || uploads.Load() == 0 {
					t.Fatalf("Deploy SSH activity = (connect:%d, upload:%d), want > 0", connects.Load(), uploads.Load())
				}
				rec := readActive(t, dir)
				if rec == nil || rec.FloatingIPUnconfirmed || rec.Status != "running" {
					t.Fatalf("state after Deploy = %+v, want running with FloatingIPUnconfirmed=false", rec)
				}

				inDestroy.Store(true)
				var dres DestroyResult
				if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &dres}); err != nil {
					t.Fatalf("Destroy returned unexpected error: %v", err)
				}
				if dres.Status != "destroyed" || dres.CleanupPending {
					t.Fatalf("Destroy result = %+v, want Status=destroyed and CleanupPending=false", dres)
				}
				base.mu.Lock()
				gotDeletes := len(base.deletedFIPs)
				base.mu.Unlock()
				if gotDeletes != 1 {
					t.Fatalf("Destroy DeleteFloatingIP calls = %d, want 1", gotDeletes)
				}
			})
		}
	}

	// Existing provisioned record with populated VMIP and FloatingIPUnconfirmed=false:
	// read-only preview must not mutate state, while a confirmed deploy failure on
	// conflicting owner refs or detaching must clear VMIP, keep FloatingIPID, set
	// FloatingIPUnconfirmed=true, and force subsequent destroy to run control GET
	// with 0 DELETE FIP and cleanup_pending=true.
	for _, tc := range []struct {
		name      string
		fipState  string
		ifaceJSON string
	}{
		{
			name:      "conflicting_owner_refs",
			fipState:  "in_use",
			ifaceJSON: `{"id":"` + ifaceID + `","vm_id":"` + vmID + `","vm":{"id":"vm-foreign-owner"}}`,
		},
		{
			name:      "detaching",
			fipState:  "detaching",
			ifaceJSON: `{"id":"` + ifaceID + `","vm_id":"` + vmID + `","vm":{"id":"` + vmID + `"}}`,
		},
	} {
		t.Run("existing_provisioned_trusted/"+tc.name, func(t *testing.T) {
			card := provision.FloatingIP{
				ID:        fipID,
				IPAddress: ip,
				State:     tc.fipState,
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(tc.ifaceJSON),
			}
			var vmDeleted atomic.Bool
			var destroyGets atomic.Int32
			var inDestroy atomic.Bool
			cloud := &mockCloudAPI{
				getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
					if vmDeleted.Load() {
						return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
					}
					return &provision.VM{ID: id, Name: "evo-app", Status: "active", PublicIP: ip, CreatedAt: time.Now()}, nil
				},
				deleteVMFn: func(context.Context, string) error {
					vmDeleted.Store(true)
					return nil
				},
				getVMDetailFn: func(_ context.Context, id string) (*provision.VMDetail, error) {
					return &provision.VMDetail{
						ID: id, Name: "evo-app", State: "active",
						Interfaces: []provision.VMInterface{{
							ID:           ifaceID,
							Primary:      true,
							State:        "created",
							FloatingIPID: fipID,
							FloatingIP:   &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: tc.fipState},
						}},
					}, nil
				},
				getFloatingIPFn: func(_ context.Context, _ string) (*provision.FloatingIP, error) {
					if inDestroy.Load() {
						destroyGets.Add(1)
					}
					cp := card
					return &cp, nil
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			opts := newDeployOpts(t, dir)
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  ip,
				FloatingIPID:          fipID,
				FloatingIPUnconfirmed: false,
				ProjectID:             eng.Config.ProjectID,
				Region:                eng.Config.Region,
				SSHUser:               "ubuntu",
				SecurityGroupID:       "sg-1",
				ComposePath:           composePath(opts.ComposeFile),
				ComposeHash:           "old-hash",
				Status:                "provisioned",
				CreatedAt:             now,
				UpdatedAt:             now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			// 1. Read-only preview (--dry-run) must not touch state.
			dryOpts := opts
			dryOpts.DryRun = true
			dryOpts.Yes = false
			dryErr := eng.Deploy(context.Background(), dryOpts)
			var dryCE *clerrors.CLIError
			if !stderrors.As(dryErr, &dryCE) || dryCE.Code != clerrors.CodeAPIError || dryCE.Details["status"] != "partial" {
				t.Fatalf("dry-run Deploy err = %v, want API_ERROR + status=partial", dryErr)
			}
			beforeConfirm := readActive(t, dir)
			if beforeConfirm == nil || beforeConfirm.VMIP != ip || beforeConfirm.FloatingIPUnconfirmed || beforeConfirm.FloatingIPID != fipID {
				t.Fatalf("dry-run altered state: %+v", beforeConfirm)
			}

			// 2. Confirmed deploy must persist VMIP="" and FloatingIPUnconfirmed=true before returning error.
			deployErr := eng.Deploy(context.Background(), opts)
			var ce *clerrors.CLIError
			if !stderrors.As(deployErr, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
				t.Fatalf("confirmed Deploy err = %v, want API_ERROR + status=partial", deployErr)
			}
			if connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("Deploy SSH activity = (connect:%d, upload:%d), want (0, 0)", connects.Load(), uploads.Load())
			}
			afterDeploy := readActive(t, dir)
			if afterDeploy == nil || afterDeploy.VMIP != "" || afterDeploy.FloatingIPID != fipID || !afterDeploy.FloatingIPUnconfirmed {
				t.Fatalf("state after confirmed Deploy failure = %+v, want VMIP=\"\", FloatingIPID=%s, FloatingIPUnconfirmed=true", afterDeploy, fipID)
			}

			// 3. Subsequent destroy must do control GET, 0 DELETE FIP, and report cleanup_pending=true.
			inDestroy.Store(true)
			var dres DestroyResult
			if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &dres}); err != nil {
				t.Fatalf("Destroy returned unexpected error: %v", err)
			}
			if dres.Status != "partial" || !dres.CleanupPending {
				t.Fatalf("Destroy result = %+v, want Status=partial and CleanupPending=true", dres)
			}
			if destroyGets.Load() < 1 {
				t.Fatalf("Destroy expected control GET >= 1, got %d", destroyGets.Load())
			}
			cloud.mu.Lock()
			gotDeletes := len(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if gotDeletes != 0 {
				t.Fatalf("Destroy DeleteFloatingIP calls = %d, want 0", gotDeletes)
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if sfAfter.FindDeployment(vmID) == nil {
				t.Fatalf("expected receipt preserved on disk after partial Destroy, got %+v", sfAfter.Deployments)
			}
		})
	}
}

// Preview (--dry-run and non-interactive confirmation_required) for a reconciled
// PendingEngineDeployAttempt with a populated IP must perform 0 TCP 22 probes,
// 0 SSH connects, 0 creates/deletes, and leave state.json and its pending
// receipt byte-identical.
func TestDeploy_ReconciledPendingAttemptPreviewSkipsTCP22AndMutatesNothing(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-00000000a303"
		fipID = "00000000-0000-4000-8000-00000000f303"
		ip    = "203.0.113.233"
	)

	for _, dryRun := range []bool{true, false} {
		mode := "confirmation_required"
		if dryRun {
			mode = "dry_run"
		}
		t.Run(mode, func(t *testing.T) {
			var fipCreates, fipDeletes, vmDeletes atomic.Int32
			var vmName string
			cloud := &mockCloudAPI{
				listVMsInProjectFn: func(context.Context, string) ([]*provision.VM, error) {
					return []*provision.VM{{
						ID:                  vmID,
						Name:                vmName,
						CreationDescription: "attempt-fip-guard",
						Status:              "running",
						PublicIP:            ip,
						CreatedAt:           time.Now(),
					}}, nil
				},
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					return &provision.VM{ID: vmID, Name: vmName, Status: "running", PublicIP: ip}, nil
				},
				createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
					fipCreates.Add(1)
					return nil, stderrors.New("unexpected createFloatingIP")
				},
				deleteFloatingIPFn: func(context.Context, string, string) error {
					fipDeletes.Add(1)
					return stderrors.New("unexpected deleteFloatingIP")
				},
				deleteVMFn: func(context.Context, string) error {
					vmDeletes.Add(1)
					return stderrors.New("unexpected deleteVM")
				},
			}
			dep, connects, uploads := newCountingMockDeployer()
			eng, dir := newTestEngine(t, cloud, dep)
			vmName = eng.deployVMName()
			var tcpProbes atomic.Int32
			eng.SSHDial = func(context.Context, string) error {
				tcpProbes.Add(1)
				return nil
			}
			opts := newDeployOpts(t, dir)
			opts.DryRun = dryRun
			opts.Yes = false
			opts.NonInteractive = true

			sf := &state.File{Version: state.CurrentVersion}
			sf.NoteEngineDeployAttempt(state.EngineDeployAttempt{
				Description:  "attempt-fip-guard",
				ProjectID:    eng.Config.ProjectID,
				VMName:       vmName,
				FloatingIPID: fipID,
				FloatingIP:   ip,
				Region:       testZoneID,
				SSHUser:      "ubuntu",
				ComposePath:  composePath(opts.ComposeFile),
				ComposeHash:  "old-hash",
				StartedAt:    time.Now().Add(-time.Minute),
			}, eng.Maker())
			statePath := state.DefaultPath(dir)
			if err := state.Write(statePath, sf); err != nil {
				t.Fatal(err)
			}
			beforeBytes, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}

			err = eng.Deploy(context.Background(), opts)
			if dryRun {
				if err != nil {
					t.Fatalf("dry-run Deploy err = %v, want nil", err)
				}
			} else if clerrors.Reason(err) != clerrors.CodeConfirmationRequired {
				t.Fatalf("preview Deploy err = %v, want CONFIRMATION_REQUIRED", err)
			}
			if tcpProbes.Load() != 0 || connects.Load() != 0 || uploads.Load() != 0 {
				t.Fatalf("preview dialed/connected: tcpProbes=%d connects=%d uploads=%d, want 0/0/0",
					tcpProbes.Load(), connects.Load(), uploads.Load())
			}
			if cloud.createCalled || vmDeletes.Load() != 0 || fipCreates.Load() != 0 || fipDeletes.Load() != 0 {
				t.Fatalf("preview mutated cloud: createVM=%v deleteVM=%d fipCreates=%d fipDeletes=%d",
					cloud.createCalled, vmDeletes.Load(), fipCreates.Load(), fipDeletes.Load())
			}
			afterBytes, err := os.ReadFile(statePath)
			if err != nil {
				t.Fatal(err)
			}
			if string(afterBytes) != string(beforeBytes) {
				t.Fatalf("state.json changed on preview:\nbefore=%s\nafter=%s", beforeBytes, afterBytes)
			}
		})
	}
}

// Numeric interface.id on a floating IP card (even with matching vm.id) must be
// rejected by OwnerRefsConsistentWithVM, ConfirmedOnVM, and unconfirmedFIPDeletable:
// legacy Deploy stops with API_ERROR/partial and 0 TCP/SSH/Upload, and first
// Destroy runs a control GET with 0 DELETE FIP while keeping the receipt.
func TestDeployThenDestroy_NumericInterfaceIDRejectedBeforeSSHAndDelete(t *testing.T) {
	const (
		vmID    = "00000000-0000-4000-8000-00000000a981"
		fipID   = "00000000-0000-4000-8000-00000000f981"
		ifaceID = "00000000-0000-4000-8000-00000000c981"
		ip      = "203.0.113.198"
	)

	var vmDeleted atomic.Bool
	var inDestroy atomic.Bool
	var destroyGets atomic.Int32
	var fipDeletes atomic.Int32
	cloud := &mockCloudAPI{
		getVMFn: func(context.Context, string) (*provision.VM, error) {
			if vmDeleted.Load() {
				return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
			}
			return &provision.VM{ID: vmID, Name: "evo-app", Status: "running", PublicIP: ip}, nil
		},
		getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
			if vmDeleted.Load() {
				return nil, clerrors.New(clerrors.CodeVMNotFound, "not found", "")
			}
			return &provision.VMDetail{
				ID:    vmID,
				Name:  "evo-app",
				State: "running",
				Interfaces: []provision.VMInterface{{
					ID:         ifaceID,
					IPAddress:  "10.0.0.18",
					Primary:    true,
					State:      "created",
					FloatingIP: &provision.IfaceFloatingIP{ID: fipID, IPAddress: ip, State: "in_use"},
				}},
			}, nil
		},
		getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
			if inDestroy.Load() {
				destroyGets.Add(1)
			}
			return &provision.FloatingIP{
				ID:        fipID,
				IPAddress: ip,
				State:     "in_use",
				VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
				Interface: json.RawMessage(`{"id":12345}`),
			}, nil
		},
		deleteVMFn: func(context.Context, string) error {
			vmDeleted.Store(true)
			return nil
		},
		deleteFloatingIPFn: func(context.Context, string, string) error {
			fipDeletes.Add(1)
			return nil
		},
	}

	dep, connects, uploads := newCountingMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	var tcpProbes atomic.Int32
	eng.SSHDial = func(context.Context, string) error {
		tcpProbes.Add(1)
		return nil
	}
	opts := newDeployOpts(t, dir)
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID:                    vmID,
		VMID:                  vmID,
		VMName:                "evo-app",
		VMIP:                  ip,
		FloatingIPID:          fipID,
		FloatingIPUnconfirmed: false,
		ProjectID:             eng.Config.ProjectID,
		Region:                testZoneID,
		SSHUser:               "ubuntu",
		Status:                "provisioned",
		ComposePath:           composePath(opts.ComposeFile),
		CreatedAt:             time.Now().Add(-time.Minute),
		UpdatedAt:             time.Now().Add(-time.Minute),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}

	err := eng.Deploy(context.Background(), opts)
	var ce *clerrors.CLIError
	if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || ce.Details["status"] != "partial" {
		t.Fatalf("Deploy err = %v, want API_ERROR + status=partial", err)
	}
	if tcpProbes.Load() != 0 || connects.Load() != 0 || uploads.Load() != 0 {
		t.Fatalf("numeric interface.id allowed SSH activity: tcp=%d connects=%d uploads=%d, want 0/0/0",
			tcpProbes.Load(), connects.Load(), uploads.Load())
	}
	afterDeploy := readActive(t, dir)
	if afterDeploy == nil || !afterDeploy.FloatingIPUnconfirmed || afterDeploy.VMIP != "" || afterDeploy.FloatingIPID != fipID {
		t.Fatalf("state after Deploy = %+v, want FloatingIPUnconfirmed=true VMIP=\"\" FloatingIPID=%s", afterDeploy, fipID)
	}

	inDestroy.Store(true)
	var res DestroyResult
	_ = eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &res})
	if destroyGets.Load() < 1 {
		t.Fatalf("Destroy control GETs = %d, want >= 1", destroyGets.Load())
	}
	if fipDeletes.Load() != 0 {
		t.Fatalf("Destroy sent %d DELETE FIP calls on numeric interface.id, want 0", fipDeletes.Load())
	}
	afterDestroy := readActive(t, dir)
	if afterDestroy == nil || !afterDestroy.FloatingIPUnconfirmed || afterDestroy.FloatingIPID != fipID {
		t.Fatalf("state after Destroy = %+v, want preserved receipt with FloatingIPUnconfirmed=true FloatingIPID=%s", afterDestroy, fipID)
	}
}

// Empty fip.IPAddress resolution must inspect strictly the single explicit
// primary interface and match ResolvedFloatingIPID(). A secondary interface
// carrying another floating IP (flat floating_ip_id=B, empty nested
// floating_ip.id, non-empty IP) must never be borrowed for FIP A; positive
// confirmation on the primary interface continues to succeed.
func TestConfirmFIPAddress_EmptyFIPAddressStrictPrimaryOnly(t *testing.T) {
	const (
		vmID           = "00000000-0000-4000-8000-00000000a985"
		fipA           = "00000000-0000-4000-8000-00000000f985"
		fipB           = "00000000-0000-4000-8000-00000000f986"
		ifacePrimary   = "00000000-0000-4000-8000-00000000c985"
		ifaceSecondary = "00000000-0000-4000-8000-00000000c986"
		goodIP         = "203.0.113.185"
		wrongIP        = "198.51.100.186"
	)

	twoIfaceNegativeDetail := func() *provision.VMDetail {
		return &provision.VMDetail{
			ID:    vmID,
			Name:  "evo-app",
			State: "running",
			Interfaces: []provision.VMInterface{
				{
					ID:           ifacePrimary,
					IPAddress:    "10.0.0.10",
					Primary:      true,
					State:        "created",
					FloatingIPID: fipA,
					FloatingIP:   &provision.IfaceFloatingIP{ID: fipA, IPAddress: "", State: "in_use"},
				},
				{
					ID:           ifaceSecondary,
					IPAddress:    "10.0.0.11",
					Primary:      false,
					State:        "created",
					FloatingIPID: fipB,
					FloatingIP:   &provision.IfaceFloatingIP{ID: "", IPAddress: wrongIP, State: "in_use"},
				},
			},
		}
	}

	t.Run("negative_two_interfaces_never_borrows_secondary_ip", func(t *testing.T) {
		if ip, err := confirmFIPAddressInDetail(twoIfaceNegativeDetail(), vmID, fipA, "", false); err == nil || clerrors.Reason(err) != clerrors.CodeAPIError || ip != "" {
			t.Fatalf("confirmFIPAddressInDetail = (%q, %v), want empty IP + API_ERROR", ip, err)
		}

		// Mismatched flat floating_ip_id on primary (with empty nested floating_ip.id) must also fail.
		mismatchedFlatPrimary := &provision.VMDetail{
			ID:    vmID,
			Name:  "evo-app",
			State: "running",
			Interfaces: []provision.VMInterface{{
				ID:           ifacePrimary,
				IPAddress:    "10.0.0.10",
				Primary:      true,
				State:        "created",
				FloatingIPID: fipB,
				FloatingIP:   &provision.IfaceFloatingIP{ID: "", IPAddress: wrongIP, State: "in_use"},
			}},
		}
		if ip, err := confirmFIPAddressInDetail(mismatchedFlatPrimary, vmID, fipA, "", false); err == nil || clerrors.Reason(err) != clerrors.CodeAPIError || ip != "" {
			t.Fatalf("confirmFIPAddressInDetail(mismatched flat primary) = (%q, %v), want empty IP + API_ERROR", ip, err)
		}

		for _, mode := range []string{"fresh_deploy_waitBootFIP", "recover_existing_vm"} {
			t.Run(mode, func(t *testing.T) {
				cloud := &mockCloudAPI{
					createFloatingIPFn: func(context.Context, provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
						return &provision.FloatingIP{ID: fipA, Name: "fip-" + vmID, IPAddress: "", State: "available"}, nil
					},
					createVMFn: func(context.Context, provision.CreateVMRequest) (*provision.VM, error) {
						return &provision.VM{ID: vmID, Name: "evo-app", Status: "creating"}, nil
					},
					getVMFn: func(context.Context, string) (*provision.VM, error) {
						return &provision.VM{ID: vmID, Name: "evo-app", Status: "active"}, nil
					},
					getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
						return twoIfaceNegativeDetail(), nil
					},
					getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
						return &provision.FloatingIP{
							ID:        fipA,
							IPAddress: "",
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
							Interface: json.RawMessage(`{"id":"` + ifacePrimary + `"}`),
						}, nil
					},
				}
				dep, connects, uploads := newCountingMockDeployer()
				eng, dir := newTestEngine(t, cloud, dep)
				var tcpProbes atomic.Int32
				eng.SSHDial = func(context.Context, string) error {
					tcpProbes.Add(1)
					return nil
				}
				opts := newDeployOpts(t, dir)
				if mode == "recover_existing_vm" {
					sf := &state.File{Version: state.CurrentVersion}
					sf.UpsertDeployment(state.DeploymentRecord{
						ID:                    vmID,
						VMID:                  vmID,
						VMName:                "evo-app",
						VMIP:                  "",
						FloatingIPID:          fipA,
						FloatingIPUnconfirmed: true,
						ProjectID:             eng.Config.ProjectID,
						Region:                testZoneID,
						SSHUser:               "ubuntu",
						Status:                "provisioned",
						ComposePath:           composePath(opts.ComposeFile),
						CreatedAt:             time.Now().Add(-time.Minute),
						UpdatedAt:             time.Now().Add(-time.Minute),
					})
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}
				}

				err := eng.Deploy(context.Background(), opts)
				var ce *clerrors.CLIError
				if !stderrors.As(err, &ce) || ce.Code != clerrors.CodeAPIError || clerrors.ExitCode(err) != clerrors.ExitAPI || ce.Details["status"] != "partial" {
					t.Fatalf("Deploy err = %v (exit %d), want API_ERROR (exit 5) + status=partial", err, clerrors.ExitCode(err))
				}
				if tcpProbes.Load() != 0 || connects.Load() != 0 || uploads.Load() != 0 {
					t.Fatalf("SSH activity = (tcp:%d connect:%d upload:%d), want 0/0/0", tcpProbes.Load(), connects.Load(), uploads.Load())
				}
				rec := readActive(t, dir)
				if rec == nil || rec.VMIP != "" || rec.FloatingIPID != fipA || !rec.FloatingIPUnconfirmed {
					t.Fatalf("state after Deploy = %+v, want VMIP=\"\" FloatingIPID=%s FloatingIPUnconfirmed=true", rec, fipA)
				}
			})
		}
	})

	t.Run("positive_primary_confirms_expected_fip_address", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			flatID   string
			nestedID string
		}{
			{"nested_id", fipA, fipA},
			{"flat_id_only", fipA, ""},
		} {
			t.Run(tc.name, func(t *testing.T) {
				detail := &provision.VMDetail{
					ID:    vmID,
					Name:  "evo-app",
					State: "running",
					Interfaces: []provision.VMInterface{
						{
							ID:           ifaceSecondary,
							IPAddress:    "10.0.0.11",
							Primary:      false,
							State:        "created",
							FloatingIPID: fipB,
							FloatingIP:   &provision.IfaceFloatingIP{ID: "", IPAddress: wrongIP, State: "in_use"},
						},
						{
							ID:           ifacePrimary,
							IPAddress:    "10.0.0.10",
							Primary:      true,
							State:        "created",
							FloatingIPID: tc.flatID,
							FloatingIP:   &provision.IfaceFloatingIP{ID: tc.nestedID, IPAddress: goodIP, State: "in_use"},
						},
					},
				}
				cloud := &mockCloudAPI{
					getVMFn: func(context.Context, string) (*provision.VM, error) {
						return &provision.VM{ID: vmID, Name: "evo-app", Status: "active"}, nil
					},
					getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
						return detail, nil
					},
					getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
						return &provision.FloatingIP{
							ID:        fipA,
							IPAddress: "",
							State:     "in_use",
							VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
							Interface: json.RawMessage(`{"id":"` + ifacePrimary + `"}`),
						}, nil
					},
				}
				dep, connects, uploads := newCountingMockDeployer()
				eng, dir := newTestEngine(t, cloud, dep)
				opts := newDeployOpts(t, dir)
				sf := &state.File{Version: state.CurrentVersion}
				sf.UpsertDeployment(state.DeploymentRecord{
					ID:                    vmID,
					VMID:                  vmID,
					VMName:                "evo-app",
					VMIP:                  "",
					FloatingIPID:          fipA,
					FloatingIPUnconfirmed: true,
					ProjectID:             eng.Config.ProjectID,
					Region:                testZoneID,
					SSHUser:               "ubuntu",
					Status:                "provisioned",
					ComposePath:           composePath(opts.ComposeFile),
					CreatedAt:             time.Now().Add(-time.Minute),
					UpdatedAt:             time.Now().Add(-time.Minute),
				})
				if err := state.Write(state.DefaultPath(dir), sf); err != nil {
					t.Fatal(err)
				}
				if err := eng.Deploy(context.Background(), opts); err != nil {
					t.Fatalf("Deploy err = %v, want nil", err)
				}
				if connects.Load() == 0 || uploads.Load() == 0 {
					t.Fatalf("expected SSH deploy activity, got connect=%d upload=%d", connects.Load(), uploads.Load())
				}
				rec := readActive(t, dir)
				if rec == nil || rec.VMIP != goodIP || rec.FloatingIPID != fipA || rec.FloatingIPUnconfirmed {
					t.Fatalf("state after positive Deploy = %+v, want VMIP=%s FloatingIPID=%s FloatingIPUnconfirmed=false", rec, goodIP, fipA)
				}
			})
		}
	})
}

// When FloatingIPUnconfirmed=true and the cloud card has an empty
// IPAddress="" (even if state=in_use and VM matches) or an IPAddress that
// disagrees with rec.VMIP, unconfirmedFIPDeletable must refuse auto-delete
// (0 DELETE FIP) and keep the receipt on disk.
func TestDestroy_UnconfirmedFIP_EmptyOrMismatchedIPBlocksDelete(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-00000000e511"
		fipID = "00000000-0000-4000-8000-00000000f511"
	)
	for _, tc := range []struct {
		name          string
		recIP         string
		recExpectedIP string
		cardIP        string
		cardState     string
		cardBoundToVM bool
	}{
		{"in_use_our_vm_empty_ip_and_empty_rec_vmip", "", "", "", "in_use", true},
		{"in_use_our_vm_empty_ip_with_rec_vmip", "203.0.113.214", "", "", "in_use", true},
		{"in_use_our_vm_mismatched_ip", "203.0.113.214", "", "203.0.113.215", "in_use", true},
		{"in_use_our_vm_mismatched_expected_vmip", "", "203.0.113.214", "203.0.113.215", "in_use", true},
		{"available_mismatched_expected_vmip", "", "203.0.113.214", "203.0.113.215", "available", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var deleted atomic.Bool
			cloud := &mockCloudAPI{
				getVMFn: func(context.Context, string) (*provision.VM, error) {
					if deleted.Load() {
						return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
					}
					return &provision.VM{ID: vmID, Name: "evo-app", Status: "active"}, nil
				},
				deleteVMFn: func(context.Context, string) error {
					deleted.Store(true)
					return nil
				},
				getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
					f := &provision.FloatingIP{
						ID:        fipID,
						IPAddress: tc.cardIP,
						State:     tc.cardState,
					}
					if tc.cardBoundToVM {
						f.VM = json.RawMessage(`{"id":"` + vmID + `"}`)
					}
					return f, nil
				},
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			now := time.Now().Add(-time.Minute)
			sf := &state.File{Version: state.CurrentVersion}
			sf.UpsertDeployment(state.DeploymentRecord{
				ID:                    vmID,
				VMID:                  vmID,
				VMName:                "evo-app",
				VMIP:                  tc.recIP,
				ExpectedVMIP:          tc.recExpectedIP,
				FloatingIPID:          fipID,
				FloatingIPUnconfirmed: true,
				ProjectID:             eng.Config.ProjectID,
				SSHUser:               "ubuntu",
				Status:                "provisioned",
				CreatedAt:             now,
				UpdatedAt:             now,
			})
			if err := state.Write(state.DefaultPath(dir), sf); err != nil {
				t.Fatal(err)
			}

			var res DestroyResult
			if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &res}); err != nil {
				t.Fatalf("Destroy returned unexpected error: %v", err)
			}
			if res.Status != "partial" || !res.CleanupPending {
				t.Fatalf("Destroy result = %+v, want partial with CleanupPending=true", res)
			}
			cloud.mu.Lock()
			gotDeletes := len(cloud.deletedFIPs)
			cloud.mu.Unlock()
			if gotDeletes != 0 {
				t.Fatalf("DeleteFloatingIP calls = %d, want 0", gotDeletes)
			}
			sfAfter, err := state.Read(state.DefaultPath(dir))
			if err != nil {
				t.Fatal(err)
			}
			if sfAfter.FindDeployment(vmID) == nil {
				t.Fatalf("receipt was removed despite unconfirmed empty/mismatched IP")
			}
		})
	}
}

// FloatingIPUnconfirmed means the binding was not yet confirmed before SSH; it
// is NOT proof of evo ownership. Default destroy must keep a foreign FIP with
// FloatingIPUnconfirmed=true and FloatingIPOwned=false (0 DELETE FIP), SSH
// success must never promote an unproven FIP to FloatingIPOwned=true, while
// proven evo ownership (FloatingIPOwned=true or a matching LostFloatingIP
// receipt) still cleans up normally (1 DELETE FIP).
func TestDestroy_UnconfirmedFIPRequiresOwnershipProvenance(t *testing.T) {
	const (
		vmID  = "00000000-0000-4000-8000-00000000a120"
		fipID = "00000000-0000-4000-8000-00000000f120"
		ip    = "203.0.113.230"
	)

	newFixture := func(t *testing.T, fipName string, fipOwned bool, receipt *state.LostFloatingIP) (*Engine, *mockCloudAPI, string, *atomic.Int32) {
		t.Helper()
		var vmDeleted atomic.Bool
		var fipDeleted atomic.Bool
		var vmDeletes atomic.Int32
		card := &provision.FloatingIP{
			ID:        fipID,
			Name:      fipName,
			IPAddress: ip,
			State:     "in_use",
			VM:        json.RawMessage(`{"id":"` + vmID + `"}`),
			Interface: json.RawMessage(`{"id":"iface-1","vm_id":"` + vmID + `"}`),
		}
		cloud := &mockCloudAPI{
			getVMFn: func(context.Context, string) (*provision.VM, error) {
				if vmDeleted.Load() {
					return nil, clerrors.New(clerrors.CodeVMNotFound, "gone", "")
				}
				return &provision.VM{ID: vmID, Name: "evo-app", Status: "active", PublicIP: ip}, nil
			},
			getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
				return &provision.VMDetail{
					ID:    vmID,
					Name:  "evo-app",
					State: "active",
					Interfaces: []provision.VMInterface{{
						ID:        "iface-1",
						Primary:   true,
						IPAddress: "10.0.0.10",
						FloatingIP: &provision.IfaceFloatingIP{
							ID:        fipID,
							IPAddress: ip,
							State:     "in_use",
						},
					}},
				}, nil
			},
			deleteVMFn: func(context.Context, string) error {
				vmDeletes.Add(1)
				vmDeleted.Store(true)
				return nil
			},
			getFloatingIPFn: func(context.Context, string) (*provision.FloatingIP, error) {
				if fipDeleted.Load() {
					return nil, clerrors.New(clerrors.CodeNotFound, "not found", "")
				}
				cp := *card
				return &cp, nil
			},
			listFloatingIPsFn: func(context.Context, string) ([]*provision.FloatingIP, error) {
				if fipDeleted.Load() {
					return nil, nil
				}
				cp := *card
				return []*provision.FloatingIP{&cp}, nil
			},
			deleteFloatingIPFn: func(context.Context, string, string) error {
				fipDeleted.Store(true)
				return nil
			},
		}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		opts := newDeployOpts(t, dir)
		now := time.Now().Add(-time.Minute)
		sf := &state.File{Version: state.CurrentVersion}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID:                    vmID,
			VMID:                  vmID,
			VMName:                "evo-app",
			VMIP:                  ip,
			FloatingIPID:          fipID,
			FloatingIPOwned:       fipOwned,
			FloatingIPUnconfirmed: true,
			ProjectID:             eng.Config.ProjectID,
			Region:                eng.Config.Region,
			SSHUser:               "ubuntu",
			SecurityGroupID:       "sg-1",
			ComposePath:           composePath(opts.ComposeFile),
			Status:                "provisioned",
			CreatedAt:             now,
			UpdatedAt:             now,
		})
		if receipt != nil {
			r := *receipt
			r.ProjectID = eng.Config.ProjectID
			floatingip.Note(sf, r)
		}
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		return eng, cloud, dir, &vmDeletes
	}

	t.Run("unconfirmed_without_ownership_keeps_foreign_fip", func(t *testing.T) {
		eng, cloud, _, vmDeletes := newFixture(t, "corp-prod-ip", false, nil)
		var res DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &res}); err != nil {
			t.Fatalf("Destroy returned error: %v", err)
		}
		if vmDeletes.Load() != 1 {
			t.Fatalf("DeleteVM calls = %d, want 1", vmDeletes.Load())
		}
		cloud.mu.Lock()
		gotDeletes := len(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if gotDeletes != 0 {
			t.Fatalf("DeleteFloatingIP calls = %d, want 0 for foreign unconfirmed FIP", gotDeletes)
		}
	})

	t.Run("ssh_success_does_not_promote_unproven_fip_to_owned", func(t *testing.T) {
		eng, cloud, dir, vmDeletes := newFixture(t, "corp-prod-ip", false, nil)
		opts := newDeployOpts(t, dir)
		if err := eng.Deploy(context.Background(), opts); err != nil {
			t.Fatalf("Deploy returned error: %v", err)
		}
		after := readActive(t, dir)
		if after == nil || after.FloatingIPUnconfirmed || after.FloatingIPOwned {
			t.Fatalf("record after SSH = %+v, want FloatingIPUnconfirmed=false and FloatingIPOwned=false", after)
		}
		var res DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &res}); err != nil {
			t.Fatalf("Destroy returned error: %v", err)
		}
		if vmDeletes.Load() != 1 {
			t.Fatalf("DeleteVM calls = %d, want 1", vmDeletes.Load())
		}
		cloud.mu.Lock()
		gotDeletes := len(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if gotDeletes != 0 {
			t.Fatalf("DeleteFloatingIP calls after SSH = %d, want 0 for foreign FIP", gotDeletes)
		}
	})

	t.Run("unconfirmed_with_proven_evo_ownership_deletes_fip", func(t *testing.T) {
		eng, cloud, _, vmDeletes := newFixture(t, "evo-fip-evo-app", true, nil)
		var res DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &res}); err != nil {
			t.Fatalf("Destroy returned error: %v", err)
		}
		if vmDeletes.Load() != 1 || res.Status != "destroyed" || res.CleanupPending {
			t.Fatalf("Destroy result = %+v (vmDeletes=%d), want destroyed with 1 VM delete", res, vmDeletes.Load())
		}
		cloud.mu.Lock()
		gotDeletes := len(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if gotDeletes != 1 {
			t.Fatalf("DeleteFloatingIP calls = %d, want 1 for proven evo-owned FIP", gotDeletes)
		}
	})

	t.Run("unconfirmed_confirmed_by_receipt_deletes_fip", func(t *testing.T) {
		eng, cloud, _, vmDeletes := newFixture(t, "evo-fip-custom-receipt", false, &state.LostFloatingIP{
			ID:          fipID,
			Name:        "evo-fip-custom-receipt",
			VMID:        vmID,
			VMName:      "evo-app",
			RequestedAt: time.Now().Add(-time.Minute),
		})
		var res DestroyResult
		if err := eng.Destroy(context.Background(), DestroyOptions{Force: true, Result: &res}); err != nil {
			t.Fatalf("Destroy returned error: %v", err)
		}
		if vmDeletes.Load() != 1 || res.Status != "destroyed" || res.CleanupPending {
			t.Fatalf("Destroy result = %+v (vmDeletes=%d), want destroyed with 1 VM delete", res, vmDeletes.Load())
		}
		cloud.mu.Lock()
		gotDeletes := len(cloud.deletedFIPs)
		cloud.mu.Unlock()
		if gotDeletes != 1 {
			t.Fatalf("DeleteFloatingIP calls = %d, want 1 for receipt-confirmed FIP", gotDeletes)
		}
	})
}

func TestDeploy_WrappedVMIdentityErrorRetainsAPICode(t *testing.T) {
	cause := provision.ValidateVMID("other", "target")
	for _, code := range []string{clerrors.CodeVMProvisionFailed, clerrors.CodeConfirmationRequired} {
		err, fatal := AsAmbiguousFIPBinding(clerrors.Wrap(code, "VM lookup", "", cause))
		if !fatal || err.VMID != "target" || err.Detail != "other" || clerrors.Reason(err) != clerrors.CodeAPIError {
			t.Errorf("wrapped in %s: fatal=%v, error=%v", code, fatal, err)
		}
	}
}

// A conflicting VM card is a definitive refusal even when the call budget
// expires as the response arrives.
func TestDeploy_WrongVMAtCallBound(t *testing.T) {
	var received bool
	cloud := &mockCloudAPI{getVMDetailFn: func(context.Context, string) (*provision.VMDetail, error) {
		received = true
		return &provision.VMDetail{ID: "another-vm"}, nil
	}}
	dep, connects, uploads := newCountingMockDeployer()
	eng, dir := newTestEngine(t, cloud, dep)
	opts := newDeployOpts(t, dir)
	opts.Until = time.Now().Add(time.Hour)
	eng.now = func() time.Time {
		if received {
			return opts.Until
		}
		return opts.Until.Add(-time.Hour)
	}
	sf := &state.File{Version: state.CurrentVersion}
	sf.UpsertDeployment(state.DeploymentRecord{
		ID: "target", VMID: "target", VMName: "evo-web", Status: "provisioned",
		ProjectID: eng.Config.ProjectID, ComposePath: composePath(opts.ComposeFile),
	})
	if err := state.Write(state.DefaultPath(dir), sf); err != nil {
		t.Fatal(err)
	}
	if err := eng.Deploy(context.Background(), opts); !received || clerrors.Reason(err) != clerrors.CodeAPIError {
		t.Fatalf("received=%v, deploy error=%v, want API_ERROR", received, err)
	}
	if connects.Load() != 0 || uploads.Load() != 0 {
		t.Fatal("SSH reached after VM identity mismatch")
	}
}
