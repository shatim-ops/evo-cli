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
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/s3"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
	"github.com/shatim-ops/evo-cli/internal/vmstage"
)

// In ordinary CLI/MCP (without --allow-project), an already_deleted answer
// from project B must not close a held destroy receipt belonging to project A.
func TestHeldDestroy_OtherProjectAlreadyDeletedKeepsOriginReceipt(t *testing.T) {
	const (
		projA = "00000000-0000-4000-8000-0000000000a1"
		projB = "00000000-0000-4000-8000-0000000000b2"
		vmID  = "00000000-0000-4000-8000-000000000901"
	)
	root := t.TempDir()
	dir := intent.Dir(root)

	activeProject := projA
	r := New(func(over map[string]any) (*engine.Engine, error) {
		p := activeProject
		if v, ok := over["ProjectID"].(string); ok && v != "" {
			p = v
		}
		return &engine.Engine{
			Config:   config.Config{ProjectID: p, KeyID: "k-shared", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    &goneCloud{},
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)

	// Open and hold a destroy in project A.
	end, err := r.beginIntent(context.Background(), "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
	if err != nil {
		t.Fatal(err)
	}
	end(`{"status":"deleting","vm_id":"`+vmID+`","next_tool":"destroy","next_args":{"vm_id":"`+vmID+`"}}`, false)
	pending := intent.Pending(dir)
	if len(pending) != 1 || !pending[0].Held || pending[0].ProjectID != projA {
		t.Fatalf("expected held destroy in %s, got %+v", projA, pending)
	}

	// Switch the same key to project B and run destroy where the VM is absent.
	activeProject = projB
	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if isErr || answerStatus(text) != "already_deleted" {
		t.Fatalf("destroy in project B = (%v) %s, want already_deleted", isErr, text)
	}
	left := intent.Pending(dir)
	if len(left) != 1 || left[0].ID != pending[0].ID {
		t.Fatalf("already_deleted in project B removed held destroy from project A: %+v", left)
	}

	// Switching back to project A settles the held receipt.
	activeProject = projA
	r.settleHeld(context.Background(), "destroy", map[string]any{"vm_id": vmID}, `{"status":"ok","deleted_vm":"`+vmID+`","cleanup_pending":false}`, false)
	if left := intent.Pending(dir); len(left) != 0 {
		t.Fatalf("confirmed destroy in project A kept held receipt: %+v", left)
	}
}

// A read-only consent preview in MCP (compose changed since consent) echoes
// the existing VM ID with status=confirmation_required and isErr=true. It must
// not close an earlier interrupted deploy receipt.
func TestMCPDeploy_ConsentPreviewKeepsInterruptedDeploy(t *testing.T) {
	const (
		proj = "00000000-0000-4000-8000-0000000000a2"
		vmID = "00000000-0000-4000-8000-000000000902"
	)
	root := t.TempDir()
	composePath := filepath.Join(root, "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"80:80\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := config.Config{ProjectID: proj, Region: "z", ImageID: "img-1", KeyID: "k-1", Secret: "s", ComposeFile: composePath}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   cfg,
			Auth:     staticToken{},
			Cloud:    runningVMCloud{&cancelCloud{cancel: func() { t.Fatal("consent preview attempted to create a VM") }}},
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)

	eng, _ := r.newEngine(nil)
	sf := &state.File{Deployments: []state.DeploymentRecord{{
		ID: "dep-1", VMID: vmID, VMName: "evo-web", VMIP: "203.0.113.7",
		ProjectID: proj, Region: "z", Status: "running", ComposeHash: "old-hash-000000000000",
		CreatedBy: eng.Maker(),
	}}}
	if err := state.Write(state.DefaultPath(root), sf); err != nil {
		t.Fatal(err)
	}

	dir := intent.Dir(root)
	args := map[string]any{"confirmed": true, "compose_hash": "old-hash-000000000000"}
	opened, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: proj, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: vmID, PID: exitedPID(t), StartedAt: clock.Now().Add(-time.Minute),
		Ended: true, Sent: true, Canon: r.canonArgs("deploy", args),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Compose file now has a different hash than args["compose_hash"]:
	// handleDeploy returns a read-only confirmation_required preview with vm_id.
	text, isErr := r.handlers["deploy"](context.Background(), args)
	if !isErr || answerStatus(text) != "confirmation_required" {
		t.Fatalf("expected confirmation_required error preview, got isErr=%v text=%s", isErr, text)
	}
	if !strings.Contains(text, vmID) {
		t.Fatalf("expected preview to echo existing vm_id %s: %s", vmID, text)
	}
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == opened.ID }) {
		t.Fatalf("read-only consent preview closed the interrupted deploy receipt")
	}
}

// When destroy deletes a VM whose floating IP ownership cannot be checked
// (ListFloatingIPs fails), the FIP is retained with unconfirmed ownership and
// the open deploy receipt must remain open.
func TestDestroy_UnconfirmedFIPRetainedKeepsCutDeploy(t *testing.T) {
	const vmID = "0000a1a1-0000-4000-8000-000000000009"
	cloud := &fipListFailsCloud{}
	root := t.TempDir()
	r := qaBRegistry(t, cloud, root)
	dir := intent.Dir(root)

	eng, _ := r.newEngine(nil)
	opened, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: eng.Config.ProjectID, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: vmID, PID: exitedPID(t), StartedAt: clock.Now().Add(-time.Minute),
		Ended: true, Sent: true, Canon: r.canonArgs("deploy", map[string]any{"confirmed": true}),
	})
	if err != nil {
		t.Fatal(err)
	}

	text, isErr := r.handlers["destroy"](context.Background(), map[string]any{"vm_id": vmID, "confirmed": true})
	if isErr || cloud.released != "" {
		t.Fatalf("destroy = (%v) released=%q text=%s", isErr, cloud.released, text)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(text), &resp); err != nil {
		t.Fatal(err)
	}
	if cleanup, _ := resp["cleanup_pending"].(bool); !cleanup {
		t.Fatalf("expected cleanup_pending=true when FIP ownership check failed: %s", text)
	}
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == opened.ID }) {
		t.Fatalf("destroy cleared cut deploy despite retained unconfirmed FIP")
	}
}

// S3 delete on endpoint beta (or with a different S3 principal, or against
// a legacy receipt lacking S3 metadata) must not close an S3 upload or bucket
// create receipt from endpoint alpha; deleting on the same canonical endpoint
// and principal closes it.
func TestS3_EndpointAndPrincipalIsolation(t *testing.T) {
	makeS3Server := func(t *testing.T, objects map[string]bool) *httptest.Server {
		t.Helper()
		var mu sync.Mutex
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch r.Method {
			case http.MethodGet:
				if r.URL.Query().Get("list-type") == "2" {
					prefix := r.URL.Query().Get("prefix")
					w.Header().Set("Content-Type", "application/xml")
					var body strings.Builder
					body.WriteString(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>bkt</Name><IsTruncated>false</IsTruncated>`)
					for k := range objects {
						if strings.HasPrefix(k, prefix) {
							body.WriteString(`<Contents><Key>` + k + `</Key><Size>5</Size></Contents>`)
						}
					}
					body.WriteString(`</ListBucketResult>`)
					_, _ = w.Write([]byte(body.String()))
					return
				}
				w.Header().Set("Content-Type", "application/xml")
				_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListAllMyBucketsResult><Buckets><Bucket><Name>bkt</Name></Bucket></Buckets></ListAllMyBucketsResult>`))
			case http.MethodDelete:
				key := strings.TrimPrefix(strings.TrimPrefix(r.URL.Path, "/bkt/"), "/")
				delete(objects, key)
				w.WriteHeader(http.StatusNoContent)
			default:
				w.WriteHeader(http.StatusOK)
			}
		}))
	}

	alpha := makeS3Server(t, map[string]bool{"file.txt": true})
	defer alpha.Close()
	beta := makeS3Server(t, map[string]bool{"file.txt": true})
	defer beta.Close()

	root := t.TempDir()
	dir := intent.Dir(root)
	curS3 := config.S3Config{Endpoint: alpha.URL, AccessKey: "ak-alpha", SecretKey: "sk-alpha", Region: "ru-central-1"}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: "p", KeyID: "iam-k", Secret: "iam-s", S3: curS3},
			Auth:     staticToken{},
			Cloud:    &goneCloud{},
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)

	t0 := time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
	now := t0
	oldClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldClock })

	eng, _ := r.newEngine(nil)
	openS3 := func(tool, name, target, endpoint, ak string) intent.Intent {
		t.Helper()
		rec, err := intent.Open(dir, intent.Intent{
			Tool: tool, Name: name, Target: target, ProjectID: "p",
			Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
			S3Endpoint: endpoint, S3Principal: s3PrincipalFingerprint(ak),
			PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		return rec
	}

	objAlpha := openS3("s3_put", "file.txt", "bucket=bkt", s3.CanonicalEndpoint(alpha.URL), "ak-alpha")
	objLegacy := openS3("s3_put", "file.txt", "bucket=bkt", "", "")
	bktAlpha := openS3("s3_bucket_create", "bkt", "", s3.CanonicalEndpoint(alpha.URL), "ak-alpha")

	// Delete on endpoint beta must NOT close alpha's object or bucket receipt.
	now = t0.Add(time.Minute)
	curS3 = config.S3Config{Endpoint: beta.URL, AccessKey: "ak-alpha", SecretKey: "sk-alpha", Region: "ru-central-1"}
	if text, isErr := r.handlers["s3_rm"](context.Background(), map[string]any{"bucket": "bkt", "key": "file.txt", "confirmed": true}); isErr {
		t.Fatalf("s3_rm on beta failed: %s", text)
	}
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == objAlpha.ID }) {
		t.Fatalf("delete in endpoint beta closed uploaded-object receipt for alpha")
	}

	// Delete on endpoint alpha with a DIFFERENT S3 principal must NOT close alpha's receipt.
	now = t0.Add(2 * time.Minute)
	curS3 = config.S3Config{Endpoint: alpha.URL, AccessKey: "ak-other", SecretKey: "sk-other", Region: "ru-central-1"}
	rmTool, _ := r.Lookup("s3_rm")
	r.intended(rmTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"deleted","bucket":"bkt","key":"file.txt"}`, false
	})(context.Background(), map[string]any{"bucket": "bkt", "key": "file.txt", "confirmed": true})
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == objAlpha.ID }) {
		t.Fatalf("delete with another S3 principal closed receipt for ak-alpha")
	}

	// Bucket delete on endpoint beta must NOT close alpha's bucket receipt.
	curS3 = config.S3Config{Endpoint: beta.URL, AccessKey: "ak-alpha", SecretKey: "sk-alpha", Region: "ru-central-1"}
	bktDelTool, _ := r.Lookup("s3_bucket_delete")
	r.intended(bktDelTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"deleted","bucket":"bkt"}`, false
	})(context.Background(), map[string]any{"bucket": "bkt", "confirmed": true})
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == bktAlpha.ID }) {
		t.Fatalf("bucket delete on endpoint beta closed bucket receipt for alpha")
	}

	// Delete on endpoint alpha with matching principal closes objAlpha and bktAlpha,
	// while legacy receipt without S3 metadata stays open.
	now = t0.Add(3 * time.Minute)
	curS3 = config.S3Config{Endpoint: alpha.URL + "/", AccessKey: "ak-alpha", SecretKey: "sk-alpha", Region: "ru-central-1"}
	if text, isErr := r.handlers["s3_rm"](context.Background(), map[string]any{"bucket": "bkt", "key": "file.txt", "confirmed": true}); isErr {
		t.Fatalf("s3_rm on alpha failed: %s", text)
	}
	r.intended(bktDelTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"deleted","bucket":"bkt"}`, false
	})(context.Background(), map[string]any{"bucket": "bkt", "confirmed": true})

	left := intent.Pending(dir)
	if len(left) != 1 || left[0].ID != objLegacy.ID {
		t.Fatalf("pending = %+v, want only legacy receipt %s", left, objLegacy.ID)
	}
}

// Setting a delete marker (204 with X-Amz-Delete-Marker: true) in a
// versioned S3 bucket must not close the receipt for the retained object version.
func TestVersionedS3_DeleteMarkerKeepsReceipt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/xml")
			_, _ = w.Write([]byte(`<?xml version="1.0" encoding="UTF-8"?><ListBucketResult><Name>vbkt</Name><IsTruncated>false</IsTruncated><Contents><Key>doc.txt</Key><Size>5</Size></Contents></ListBucketResult>`))
		case http.MethodDelete:
			w.Header().Set("X-Amz-Delete-Marker", "true")
			w.Header().Set("X-Amz-Version-Id", "dm-1")
			w.WriteHeader(http.StatusNoContent)
		default:
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	root := t.TempDir()
	dir := intent.Dir(root)
	s3Cfg := config.S3Config{Endpoint: srv.URL, AccessKey: "ak-v", SecretKey: "fixture-s3-intent-version-secret", Region: "ru-central-1"}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: "p", KeyID: "iam-k", Secret: "iam-s", S3: s3Cfg},
			Auth:     staticToken{},
			Cloud:    &goneCloud{},
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)

	eng, _ := r.newEngine(nil)
	t0 := clock.Now().Add(-time.Minute)
	cutUpload, err := intent.Open(dir, intent.Intent{
		Tool: "s3_put", Name: "doc.txt", Target: "bucket=vbkt", ProjectID: "p",
		Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		S3Endpoint: s3.CanonicalEndpoint(srv.URL), S3Principal: s3PrincipalFingerprint("ak-v"),
		PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	versionedUpload, err := intent.Open(dir, intent.Intent{
		Tool: "s3_put", Name: "doc.txt", Target: "bucket=vbkt", ProjectID: "p",
		Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		S3Endpoint: s3.CanonicalEndpoint(srv.URL), S3Principal: s3PrincipalFingerprint("ak-v"),
		S3VersionID: "ver-1", PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	text, isErr := r.handlers["s3_rm"](context.Background(), map[string]any{"bucket": "vbkt", "key": "doc.txt", "confirmed": true})
	if isErr {
		t.Fatalf("s3_rm failed: %s", text)
	}
	var resp map[string]any
	if err := json.Unmarshal([]byte(text), &resp); err != nil || resp["delete_marker"] != true {
		t.Fatalf("expected delete_marker=true in answer: %s", text)
	}
	pending := intent.Pending(dir)
	if !slices.ContainsFunc(pending, func(p intent.Intent) bool { return p.ID == cutUpload.ID }) ||
		!slices.ContainsFunc(pending, func(p intent.Intent) bool { return p.ID == versionedUpload.ID }) {
		t.Fatalf("setting a delete marker closed the receipt for the retained object version: %+v", pending)
	}

	// Even a non-delete-marker unversioned s3_rm must not close a receipt pinned to a specific S3VersionID.
	rmTool, _ := r.Lookup("s3_rm")
	r.intended(rmTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"deleted","bucket":"vbkt","key":"doc.txt"}`, false
	})(context.Background(), map[string]any{"bucket": "vbkt", "key": "doc.txt", "confirmed": true})
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == versionedUpload.ID }) {
		t.Fatalf("unversioned s3_rm closed a version-pinned S3 upload receipt")
	}
}

// Past madeMaxAge (2h+), repeating a create checks the original operation
// first and sends no second POST while the operation is still running (done=false)
// or unreadable (asks confirmation_required instead of silently sending).
func TestMadeReceipt_PastMaxAgeChecksOperationBeforeSecondPOST(t *testing.T) {
	api := &dnsWaitAPI{}
	r := waitingRegistry(t, api)
	now := time.Date(2026, 11, 18, 12, 0, 0, 0, time.UTC)
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = time.Now })

	args := map[string]any{"name": "evo-z", "domain": "example.com.", "confirmed": true}
	del := map[string]any{"id": "00000000-0000-4000-8000-0000000000f1", "confirmed": true}
	callNamed(t, r, "dns_zone_create", args)
	if api.posts != 1 || madeFiles(t, r) != 1 {
		t.Fatalf("first create: posts=%d files=%d", api.posts, madeFiles(t, r))
	}

	// Advance past madeMaxAge (2h1m) while the create operation is still done=false.
	now = now.Add(madeMaxAge + time.Minute)
	if m, text, _ := callNamed(t, r, "dns_zone_delete", del); m["status"] != "already_deleted" {
		t.Fatalf("delete = %s, want already_deleted", text)
	}
	if madeFiles(t, r) != 1 {
		t.Fatalf("already_deleted past maxAge dropped receipt: %d files", madeFiles(t, r))
	}
	m, text, _ := callNamed(t, r, "dns_zone_create", args)
	if api.posts != 1 || m["repeat_of"] == nil || m["status"] != "waiting" || madeFiles(t, r) != 1 {
		t.Fatalf("operation done=false past maxAge: posts=%d files=%d text=%s", api.posts, madeFiles(t, r), text)
	}

	// If the operation is done=true but the list fails past maxAge (unknown outcome),
	// require an explicit decision rather than silently sending a second POST.
	api.mu.Lock()
	api.done = true
	api.listFails = true
	api.mu.Unlock()
	m, text, isErr := callNamed(t, r, "dns_zone_create", args)
	if api.posts != 1 || !isErr || m["status"] != "confirmation_required" || madeFiles(t, r) != 1 {
		t.Fatalf("unknown outcome past maxAge: posts=%d isErr=%v files=%d text=%s", api.posts, isErr, madeFiles(t, r), text)
	}

	// Once the list answers and confirms the zone is absent after done=true,
	// the receipt is retired and a new create proceeds.
	api.mu.Lock()
	api.listFails = false
	api.mu.Unlock()
	m, text, _ = callNamed(t, r, "dns_zone_create", args)
	if api.posts != 2 || m["repeat_of"] != nil {
		t.Fatalf("after done=true and confirmed absent list: posts=%d text=%s", api.posts, text)
	}
}

// A legacy nameless deploy receipt without KeyFingerprint or
// ServiceAccountID must not be closed by a different raw key that happens to
// share the same display mask, even when the journal links the VM ID.
func TestDeploy_LegacyMaskedKeyNotClosedByDifferentRawKeyWithSameMask(t *testing.T) {
	const vmA = "00000000-0000-4000-8000-000000000911"
	// Two distinct raw keys with identical mask ("abcd…wxyz").
	keyA := "abcd-secret-alpha-wxyz"
	keyB := "abcd-secret-bravo-wxyz"
	cfg := config.Config{ProjectID: "p", KeyID: keyB, Secret: "s"}
	r, root := targetRegistryWith(t, &goneCloud{}, cfg)
	dir := intent.Dir(root)

	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	now := t0
	oldClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldClock })

	engA := &engine.Engine{Config: config.Config{ProjectID: "p", KeyID: keyA, Secret: "s"}}
	engB, _ := r.newEngine(nil)
	if engA.Maker().KeyID != engB.Maker().KeyID {
		t.Fatalf("test setup error: masks differ (%q vs %q)", engA.Maker().KeyID, engB.Maker().KeyID)
	}

	opened, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: "p", Key: engA.Maker(), // legacy: no KeyFingerprint, no ServiceAccountID
		PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
		Canon: r.canonArgs("deploy", map[string]any{"confirmed": true}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := history.Append(history.DirOf(dir), history.Line{
		Time: t0.Format(time.RFC3339), Tool: "deploy", ProjectID: "p",
		Key: engA.Maker(), IntentID: opened.ID, Kind: "VM", Outcome: history.Unknown, ResourceID: vmA,
	}); err != nil {
		t.Fatal(err)
	}

	now = t0.Add(time.Minute)
	deployTool, _ := r.Lookup("deploy")
	r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"ok","deploy_action":"updated","vm_id":"` + vmA + `"}`, false
	})(context.Background(), map[string]any{"confirmed": true})

	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == opened.ID }) {
		t.Fatalf("legacy receipt from another masked key was removed")
	}
}

// An intermediate deploying response (next_tool=deploy, phase=compose-up)
// holds the current call and must not close an earlier cut deploy receipt;
// the subsequent terminal completion closes both.
func TestDeploy_IntermediateDeployingKeepsEarlierCutDeploy(t *testing.T) {
	const vmA = "00000000-0000-4000-8000-000000000912"
	cfg := config.Config{ProjectID: "p", KeyID: "k-1", Secret: "s"}
	r, root := targetRegistryWith(t, &goneCloud{}, cfg)
	dir := intent.Dir(root)

	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	now := t0
	oldClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldClock })

	eng, _ := r.newEngine(nil)
	cut, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: "p", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: vmA, PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
		Canon: r.canonArgs("deploy", map[string]any{"confirmed": true}),
	})
	if err != nil {
		t.Fatal(err)
	}

	now = t0.Add(time.Minute)
	deployTool, _ := r.Lookup("deploy")
	r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"deploying","phase":"compose-up","deploy_action":"updated","vm_id":"` + vmA + `","next_tool":"deploy","next_args":{"confirmed":true}}`, false
	})(context.Background(), map[string]any{"confirmed": true})

	pending := intent.Pending(dir)
	var hasCut, hasHeld bool
	for _, p := range pending {
		if p.ID == cut.ID {
			hasCut = true
		}
		if p.Held {
			hasHeld = true
		}
	}
	if !hasCut || !hasHeld {
		t.Fatalf("intermediate deploying closed earlier cut deploy: hasCut=%v hasHeld=%v pending=%+v", hasCut, hasHeld, pending)
	}

	// Terminal completion closes both the held record and the earlier cut deploy.
	now = t0.Add(2 * time.Minute)
	r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"ok","deploy_action":"updated","vm_id":"` + vmA + `"}`, false
	})(context.Background(), map[string]any{"confirmed": true})

	if left := intent.Pending(dir); len(left) != 0 {
		t.Fatalf("terminal deploy left receipts open: %+v", left)
	}
}

// deploy --image-id sets an input image Target; COMPOSE_FAILED with vm_id
// must NOT close an earlier cut deploy --image-id, whereas a terminal success
// for the same VM closes it (and leaves another VM's deploy open).
func TestDeploy_WithImageIDRequiresTerminalSuccessAndMatchingVM(t *testing.T) {
	const (
		imgID = "00000000-0000-4000-8000-000000000913"
		vmA   = "00000000-0000-4000-8000-000000000914"
		vmB   = "00000000-0000-4000-8000-000000000915"
	)
	cfg := config.Config{ProjectID: "p", KeyID: "k-1", Secret: "s"}
	r, root := targetRegistryWith(t, &goneCloud{}, cfg)
	dir := intent.Dir(root)

	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	now := t0
	oldClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldClock })

	args := map[string]any{"image_id": imgID, "confirmed": true}
	eng, _ := r.newEngine(nil)
	cutA, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", Target: "image_id=" + imgID, ProjectID: "p",
		Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: vmA, PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
		Canon: r.canonArgs("deploy", args),
	})
	if err != nil {
		t.Fatal(err)
	}
	cutB, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", Target: "image_id=" + imgID, ProjectID: "p",
		Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: vmB, PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
		Canon: r.canonArgs("deploy", args),
	})
	if err != nil {
		t.Fatal(err)
	}

	deployTool, _ := r.Lookup("deploy")
	// COMPOSE_FAILED with vm_id must keep cutA open.
	now = t0.Add(time.Minute)
	r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"error","reason":"COMPOSE_FAILED","error":"compose failed","vm_id":"` + vmA + `"}`, true
	})(context.Background(), args)
	if len(intent.Pending(dir)) != 2 {
		t.Fatalf("failed deploy closed cut deploy with image_id: %+v", intent.Pending(dir))
	}

	// Terminal success for vmA closes only cutA and keeps cutB open.
	now = t0.Add(2 * time.Minute)
	r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"ok","deploy_action":"updated","vm_id":"` + vmA + `"}`, false
	})(context.Background(), args)
	left := intent.Pending(dir)
	if len(left) != 1 || left[0].ID != cutB.ID {
		t.Fatalf("pending = %+v, want only %s (closed %s)", left, cutB.ID, cutA.ID)
	}
}

// okDeployer completes SSH + vmstage steps instantly without network I/O.
type okDeployer struct {
	mu     sync.Mutex
	inputs map[string]string
}

func (d *okDeployer) Connect(context.Context, string, int, string, []byte, string) error { return nil }
func (d *okDeployer) HostKeyFingerprint() string                                         { return "SHA256:test" }
func (d *okDeployer) Upload(context.Context, []deploy.FileEntry) error                   { return nil }
func (d *okDeployer) Exec(context.Context, string) (string, error)                       { return "ok", nil }
func (d *okDeployer) ExecStream(context.Context, string, io.Writer, io.Writer) error     { return nil }
func (d *okDeployer) Close() error                                                       { return nil }
func (d *okDeployer) Start(_ context.Context, name, input, _ string) (bool, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inputs == nil {
		d.inputs = map[string]string{}
	}
	d.inputs[name] = input
	return true, nil
}
func (d *okDeployer) Read(_ context.Context, name string) (vmstage.Stage, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	return vmstage.Stage{State: "done", Input: d.inputs[name]}, nil
}

type cliDeployCloud struct {
	*listingCancelCloud
	onGetVM     func(id string)
	deletedFIPs map[string]bool
	bootFIP     *provision.FloatingIP
}

func (c *cliDeployCloud) GetVM(ctx context.Context, id string) (*provision.VM, error) {
	if c.onGetVM != nil {
		c.onGetVM(id)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	for _, vm := range c.made {
		if vm.ID == id {
			return &provision.VM{ID: vm.ID, Name: vm.Name, Status: "running", PublicIP: "203.0.113.9"}, nil
		}
	}
	return nil, clerrors.New(clerrors.CodeVMNotFound, "vm not found", "")
}

func (c *cliDeployCloud) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	if c.deletedFIPs[id] {
		return nil, clerrors.New(clerrors.CodeNotFound, "fip not found", "")
	}
	if c.bootFIP != nil && c.bootFIP.ID == id {
		return c.bootFIP, ctx.Err()
	}
	if len(c.made) == 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return &provision.FloatingIP{ID: id, IPAddress: "203.0.113.9", State: "available"}, nil
	}
	return c.listingCancelCloud.GetFloatingIP(ctx, id)
}

func (c *cliDeployCloud) DeleteFloatingIP(_ context.Context, id, _ string) error {
	if c.deletedFIPs == nil {
		c.deletedFIPs = map[string]bool{}
	}
	c.deletedFIPs[id] = true
	return nil
}

func (c *cliDeployCloud) ListSecurityGroups(context.Context, string) ([]*provision.SecurityGroup, error) {
	return []*provision.SecurityGroup{{ID: "sg-1", Name: "default", AvailabilityZoneID: "z", AvailabilityZoneName: "z"}}, nil
}

func (c *cliDeployCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return []*provision.Subnet{{ID: "sub-1", Name: "default", AvailabilityZoneID: "z", AvailabilityZoneName: "z", Default: true}}, nil
}

func (c *cliDeployCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	if c.bootFIP != nil && !c.deletedFIPs[c.bootFIP.ID] {
		return []*provision.FloatingIP{c.bootFIP}, nil
	}
	return nil, nil
}

func (c *cliDeployCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return nil, nil
}

func (c *cliDeployCloud) DeleteVMInProject(_ context.Context, id, _ string) error {
	for i, vm := range c.made {
		if vm.ID == id {
			c.made = append(c.made[:i], c.made[i+1:]...)
			return nil
		}
	}
	return clerrors.New(clerrors.CodeVMNotFound, "not found", "")
}

// On the ordinary CLI path (deployLive + engineGated), a Ctrl-C during
// health verification can leave DeployedHash saved while leaving an open deploy
// receipt. A subsequent plain CLI `evo deploy --yes` returns unchanged before
// the consent gate and must settle that earlier receipt (and keep another VM's).
func TestCLI_UnchangedDeploySettlesEarlierCutDeploy(t *testing.T) {
	const (
		proj    = "00000000-0000-4000-8000-0000000000c4"
		vmOther = "00000000-0000-4000-8000-000000000949"
	)
	root := t.TempDir()
	composePath := filepath.Join(root, "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n    ports:\n      - \"8080:80\"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ctx1, cancel1 := context.WithCancel(context.Background())
	defer cancel1()

	cloud := &cliDeployCloud{listingCancelCloud: &listingCancelCloud{cancelCloud: &cancelCloud{cancel: func() {}}}}
	var cancelOnProbe bool
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:    config.Config{ProjectID: proj, Region: "z", ImageID: "img-1", KeyID: "k-1", Secret: "s", ComposeFile: composePath},
			Auth:      staticToken{},
			Cloud:     cloud,
			Deployer:  &okDeployer{},
			Printer:   output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir:  root,
			SSHKeyPEM: []byte("key"),
			SSHPubKey: "ssh-ed25519 AAAA test",
			Timings:   engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: time.Second, SettleDelay: time.Millisecond, VerifyTimeout: time.Second},
			Probe: func(ctx context.Context, _ string, _ []int, _ time.Duration) []verify.ProbeResult {
				if cancelOnProbe {
					cancel1()
				}
				return nil
			},
		}, nil
	})
	r.SetStateDir(root)

	dir := intent.Dir(root)
	eng, _ := r.newEngine(nil)
	otherRec, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: proj, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: vmOther, PID: exitedPID(t), StartedAt: clock.Now().Add(-time.Hour),
		Ended: true, Sent: true, Canon: r.canonArgs("deploy", map[string]any{}),
	})
	if err != nil {
		t.Fatal(err)
	}

	// Run 1: CLI deploy --yes completes compose up (saving DeployedHash), then
	// gets interrupted during Step 5 (Verify), leaving an open deploy receipt.
	cancelOnProbe = true
	caller1 := &Caller{
		Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
		Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
		Yes:     true,
	}
	_, _ = r.handlers["deploy"](WithCaller(ctx1, caller1), map[string]any{})
	pendingAfterCut := intent.Pending(dir)
	if len(pendingAfterCut) != 2 {
		t.Fatalf("expected 2 open receipts (cut deploy + other VM), got %+v", pendingAfterCut)
	}

	// Run 2: Plain CLI deploy --yes hits unchanged BEFORE reaching the consent gate.
	cancelOnProbe = false
	caller2 := &Caller{
		Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
		Gate: func(context.Context, string, *confirm.Preview) (bool, error) {
			t.Fatal("unchanged deploy should return before reaching the consent gate")
			return false, nil
		},
		Yes: true,
	}
	text, isErr := r.handlers["deploy"](WithCaller(context.Background(), caller2), map[string]any{})
	var second map[string]any
	if isErr || json.Unmarshal([]byte(text), &second) != nil || second["deploy_action"] != "unchanged" {
		t.Fatalf("second CLI deploy = (%v) %s, want unchanged ok", isErr, text)
	}
	left := intent.Pending(dir)
	if len(left) != 1 || left[0].ID != otherRec.ID {
		t.Fatalf("successful unchanged CLI deploy left its earlier receipt open (or closed wrong VM): %+v", left)
	}
}

// Hard-killing (Process.Kill / SIGKILL) a deploy process right after the VM
// is accepted and written to state.json must still leave an intent receipt with
// the VM ID link, so a subsequent confirmed destroy closes that receipt.
func TestDeploy_SIGKILLAfterStateWriteSettledByDestroy(t *testing.T) {
	if os.Getenv("EVO_TEST_DEPLOY_KILL_HELPER") == "1" {
		root := os.Getenv("EVO_TEST_DEPLOY_ROOT")
		marker := os.Getenv("EVO_TEST_DEPLOY_MARKER")
		composePath := filepath.Join(root, "docker-compose.yml")
		cloud := &cliDeployCloud{
			listingCancelCloud: &listingCancelCloud{cancelCloud: &cancelCloud{cancel: func() {}}},
			onGetVM: func(string) {
				// Signal parent right after state.Write has persisted the VM, then wait to be killed.
				_ = os.WriteFile(marker, []byte("ready"), 0o600)
				select {}
			},
		}
		r := New(func(map[string]any) (*engine.Engine, error) {
			return &engine.Engine{
				Config:    config.Config{ProjectID: "p-kill", Region: "z", ImageID: "img-1", KeyID: "k-kill", Secret: "s", ComposeFile: composePath},
				Auth:      staticToken{},
				Cloud:     cloud,
				Deployer:  &okDeployer{},
				Printer:   output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
				StateDir:  root,
				SSHKeyPEM: []byte("key"),
				SSHPubKey: "ssh-ed25519 AAAA test",
				Timings:   engine.Timings{VMPollInterval: time.Millisecond, VMPollTimeout: time.Minute},
			}, nil
		})
		r.SetStateDir(root)
		caller := &Caller{
			Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
			Yes:     true,
		}
		_, _ = r.handlers["deploy"](WithCaller(context.Background(), caller), map[string]any{})
		return
	}

	root := t.TempDir()
	composePath := filepath.Join(root, "docker-compose.yml")
	if err := os.WriteFile(composePath, []byte("services:\n  web:\n    image: nginx:alpine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	marker := filepath.Join(root, "state-written.marker")

	cmd := exec.Command(os.Args[0], "-test.run=^TestDeploy_SIGKILLAfterStateWriteSettledByDestroy$")
	cmd.Env = append(os.Environ(),
		"EVO_TEST_DEPLOY_KILL_HELPER=1",
		"EVO_TEST_DEPLOY_ROOT="+root,
		"EVO_TEST_DEPLOY_MARKER="+marker,
	)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(15 * time.Second)
	for {
		if _, err := os.Stat(marker); err == nil {
			break
		}
		if time.Now().After(deadline) {
			_ = cmd.Process.Kill()
			t.Fatal("timed out waiting for deploy child to persist state before SIGKILL")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := cmd.Process.Kill(); err != nil {
		t.Fatal(err)
	}
	_ = cmd.Wait()

	sf, err := state.Read(state.DefaultPath(root))
	if err != nil || sf.ActiveDeployment() == nil || sf.ActiveDeployment().VMID == "" {
		t.Fatalf("expected deployment state with VMID after SIGKILL, got err=%v sf=%+v", err, sf)
	}
	vmID := sf.ActiveDeployment().VMID
	dir := intent.Dir(root)
	pending := intent.Pending(dir)
	if len(pending) != 1 || pending[0].AcceptedID != vmID {
		t.Fatalf("expected open deploy intent with AcceptedID=%s after SIGKILL, got %+v", vmID, pending)
	}

	// The boot address still identifies this VM in both the project list
	// and the card until the separate FIP release completes.
	owner, err := json.Marshal(vmID)
	if err != nil {
		t.Fatal(err)
	}
	cloud := &cliDeployCloud{
		bootFIP: &provision.FloatingIP{ID: "fip-boot", IPAddress: "203.0.113.9", State: "in_use", VM: owner},
		listingCancelCloud: &listingCancelCloud{
			cancelCloud: &cancelCloud{cancel: func() {}},
			made:        []*provision.VM{{ID: vmID, Name: "evo-web", Status: "running"}},
		},
	}
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: "p-kill", Region: "z", ImageID: "img-1", KeyID: "k-kill", Secret: "s", ComposeFile: composePath},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
			Timings:  engine.Timings{DestroyPollInterval: time.Millisecond, DestroyPollTimeout: time.Second},
		}, nil
	})
	r.SetStateDir(root)
	caller := &Caller{
		Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
		Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
		Yes:     true,
	}
	text, isErr := r.handlers["destroy"](WithCaller(context.Background(), caller), map[string]any{})
	if isErr {
		t.Fatalf("destroy failed: %s", text)
	}
	if !cloud.deletedFIPs[sf.ActiveDeployment().FloatingIPID] {
		t.Fatal("destroy did not release the verified boot floating IP")
	}
	if left := intent.Pending(dir); len(left) != 0 {
		t.Fatalf("confirmed destroy did not close SIGKILLed deploy receipt: %+v", left)
	}
}

// backup_restore records the proven project from the backup API; confirmed
// disk_delete closes it in the same project and keeps it open when deleted in
// another project.
func TestBackupRestore_ProvenProjectSettledOnlyInSameProject(t *testing.T) {
	const (
		projA  = "00000000-0000-4000-8000-0000000000a6"
		projB  = "00000000-0000-4000-8000-0000000000b6"
		diskID = "00000000-0000-4000-8000-000000000961"
	)
	for _, tc := range []struct {
		name        string
		delProject  string
		diskProject string
		wantClosed  bool
	}{
		{"same project closes backup_restore receipt", projA, projA, true},
		{"other project keeps backup_restore receipt", projB, projB, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := &restoreWorld{proj: projA, lost: true, never: true}
			root := t.TempDir()
			dir := intent.Dir(root)

			activeProj := projA
			var diskMu sync.Mutex
			diskDeleted := false
			rt := roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method == http.MethodGet && req.URL.Path == "/api/v1/disks/"+diskID {
					diskMu.Lock()
					gone := diskDeleted
					diskMu.Unlock()
					rec := httptest.NewRecorder()
					if gone {
						rec.WriteHeader(http.StatusNotFound)
						return rec.Result(), nil
					}
					_, _ = rec.WriteString(fmt.Sprintf(`{"id":%q,"name":"restored","project_id":%q,"state":"available","vms":[]}`, diskID, tc.diskProject))
					return rec.Result(), nil
				}
				if req.Method == http.MethodDelete && req.URL.Path == "/api/v1/disks/"+diskID {
					diskMu.Lock()
					diskDeleted = true
					diskMu.Unlock()
					rec := httptest.NewRecorder()
					rec.WriteHeader(http.StatusNoContent)
					return rec.Result(), nil
				}
				return w.RoundTrip(req)
			})
			prev := http.DefaultTransport
			http.DefaultTransport = rt
			t.Cleanup(func() { http.DefaultTransport = prev })

			r := New(func(over map[string]any) (*engine.Engine, error) {
				p := activeProj
				if v, ok := over["ProjectID"].(string); ok && v != "" {
					p = v
				}
				return &engine.Engine{
					Config:   config.Config{ProjectID: p, KeyID: "k-br", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    provision.NewCloudRuAdapter(&http.Client{Transport: rt}, "https://compute.example"),
					Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
					StateDir: root,
				}, nil
			})
			r.SetStateDir(root)

			// Cut backup_restore: API returns 502 after accepting; noteIntentProject saved projA.
			_, _ = withTestApproval(r.handlers["backup_restore"])(context.Background(), map[string]any{
				"backup_id": brBackup, "name": "restored", "wait": false, "confirmed": true,
			})
			pending := intent.Pending(dir)
			if len(pending) != 1 || projectscope.Canonical(pending[0].ProjectID) != projA {
				t.Fatalf("expected backup_restore receipt with proven project %s, got %+v", projA, pending)
			}
			// Simulate accepted disk ID recorded in the journal (e.g., before interruption).
			if err := history.Append(history.DirOf(dir), history.Line{
				Time: clock.Now().UTC().Format(time.RFC3339), Tool: "backup_restore",
				ProjectID: pending[0].ProjectID, Key: pending[0].Key, KeyFingerprint: pending[0].KeyFingerprint,
				IntentID: pending[0].ID, Kind: "disk", Outcome: history.Unknown, ResourceID: diskID,
			}); err != nil {
				t.Fatal(err)
			}

			// Now run real disk_delete in tc.delProject.
			activeProj = tc.delProject
			text, isErr := r.handlers["disk_delete"](context.Background(), map[string]any{"disk_id": diskID, "confirmed": true})
			if isErr {
				t.Fatalf("disk_delete failed: %s", text)
			}
			closed := !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == pending[0].ID })
			if closed != tc.wantClosed {
				t.Fatalf("closed = %v, want %v; pending = %+v", closed, tc.wantClosed, intent.Pending(dir))
			}
		})
	}
}

// Canonical parent ID must be verified for AcceptedID-based settlement too
// (e.g., vpc_route_create/vpc_route_delete and sg_rule_create/sg_rule_delete).
func TestSettleCreatedByDelete_ParentIDCheckedForAcceptedID(t *testing.T) {
	const (
		vpcA    = "00000000-0000-4000-8000-000000000a71"
		vpcB    = "00000000-0000-4000-8000-000000000b72"
		routeID = "00000000-0000-4000-8000-000000000c73"
	)
	cfg := config.Config{ProjectID: "p", KeyID: "k-1", Secret: "s"}
	r, root := targetRegistryWith(t, &goneCloud{}, cfg)
	dir := intent.Dir(root)

	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	now := t0
	oldClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldClock })

	eng, _ := r.newEngine(nil)
	recA, err := intent.Open(dir, intent.Intent{
		Tool: "vpc_route_create", Target: "vpc_id=" + vpcA, ProjectID: "p",
		Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: routeID, PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
	})
	if err != nil {
		t.Fatal(err)
	}

	// Deleting (vpcB, routeID) must NOT close receipt for (vpcA, routeID).
	now = t0.Add(time.Minute)
	delTool, _ := r.Lookup("vpc_route_delete")
	r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"deleted","route_id":"` + routeID + `"}`, false
	})(context.Background(), map[string]any{"vpc_id": vpcB, "route_id": routeID, "confirmed": true})
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == recA.ID }) {
		t.Fatalf("deleting (vpc-b, route) closed receipt for (vpc-a, route)")
	}

	// Deleting (vpcA with uppercase UUID, routeID) matches canonical parent and closes recA.
	now = t0.Add(2 * time.Minute)
	r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"deleted","route_id":"` + routeID + `"}`, false
	})(context.Background(), map[string]any{"vpc_id": strings.ToUpper(vpcA), "route_id": routeID, "confirmed": true})
	if len(intent.Pending(dir)) != 0 {
		t.Fatalf("deleting (vpc-a, route) left receipt open: %+v", intent.Pending(dir))
	}
}

// When reading the journal reports Skipped > 0 (corrupted line in the same
// project), recordedCreateIDs must refuse to infer a unique VM ID and keep the
// open receipt intact.
func TestRecordedCreateIDs_PartialJournalWithSkippedRefusesToSettle(t *testing.T) {
	const vmA = "00000000-0000-4000-8000-000000000981"
	cfg := config.Config{ProjectID: "p", KeyID: "k-1", Secret: "s"}
	r, root := targetRegistryWith(t, &goneCloud{}, cfg)
	dir := intent.Dir(root)

	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	now := t0
	oldClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldClock })

	eng, _ := r.newEngine(nil)
	opened, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: "p", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
		Canon: r.canonArgs("deploy", map[string]any{"confirmed": true}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := history.Append(history.DirOf(dir), history.Line{
		Time: t0.Format(time.RFC3339), Tool: "deploy", ProjectID: "p",
		Key: eng.Maker(), IntentID: opened.ID, Kind: "VM", Outcome: history.Unknown, ResourceID: vmA,
	}); err != nil {
		t.Fatal(err)
	}
	// Inject a corrupted line into the same day's journal file (Skipped=1).
	dayFile := filepath.Join(history.DirOf(dir), t0.Format(time.DateOnly)+".jsonl")
	f, err := os.OpenFile(dayFile, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("{broken json line\n"); err != nil {
		_ = f.Close()
		t.Fatal(err)
	}
	_ = f.Close()

	if ids := r.recordedCreateIDs(context.Background(), dir, []intent.Intent{opened}); len(ids) != 0 {
		t.Fatalf("partial journal with skipped=1 identified a unique VM: %v", ids)
	}

	now = t0.Add(time.Minute)
	deployTool, _ := r.Lookup("deploy")
	r.intended(deployTool, func(ctx context.Context, _ map[string]any) (string, bool) {
		_ = httpretry.NoteWrite(ctx)
		return `{"status":"ok","deploy_action":"updated","vm_id":"` + vmA + `"}`, false
	})(context.Background(), map[string]any{"confirmed": true})
	if !slices.ContainsFunc(intent.Pending(dir), func(p intent.Intent) bool { return p.ID == opened.ID }) {
		t.Fatalf("partial journal with skipped=1 allowed closing open deploy receipt")
	}
}

// Rules-only CLI destroy must not record outcome=deleted for the VM in the
// journal, so history.Live continues to treat an earlier Unknown line for that
// VM as live.
func TestDestroyLive_RulesOnlyDoesNotRecordVMDeletionInJournal(t *testing.T) {
	const (
		proj = "00000000-0000-4000-8000-0000000000c9"
		vmID = "00000000-0000-4000-8000-000000000991"
	)
	cfg := config.Config{ProjectID: proj, KeyID: "k-1", Secret: "s"}
	cloud := &destroyLiveTestCloud{}
	r, root := targetRegistryWith(t, cloud, cfg)
	dir := intent.Dir(root)

	t0 := time.Date(2026, 11, 20, 16, 0, 0, 0, time.UTC)
	now := t0
	oldClock := clock.Now
	clock.Now = func() time.Time { return now }
	t.Cleanup(func() { clock.Now = oldClock })

	eng, _ := r.newEngine(nil)
	sf := &state.File{Deployments: []state.DeploymentRecord{{
		ID: "dep-1", VMID: vmID, VMName: "evo-web", ProjectID: proj, Status: "destroyed",
		SecurityGroupID: "sg-1", OpenedRules: []state.SGRule{{ID: "rule-1", SecurityGroupID: "sg-1", Port: "80/tcp"}},
		CreatedBy: eng.Maker(),
	}}}
	if err := state.Write(state.DefaultPath(root), sf); err != nil {
		t.Fatal(err)
	}
	cutDeploy, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: proj, Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		AcceptedID: vmID, PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
		Canon: r.canonArgs("deploy", map[string]any{"confirmed": true}),
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := history.Append(history.DirOf(dir), history.Line{
		Time: t0.Format(time.RFC3339), Tool: "deploy", ProjectID: proj,
		Key: eng.Maker(), IntentID: cutDeploy.ID, Kind: "VM", Outcome: history.Unknown, ResourceID: vmID,
	}); err != nil {
		t.Fatal(err)
	}

	now = t0.Add(time.Minute)
	caller := &Caller{
		Printer: output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
		Gate:    func(context.Context, string, *confirm.Preview) (bool, error) { return true, nil },
		Yes:     true,
	}
	text, isErr := r.handlers["destroy"](WithCaller(context.Background(), caller), map[string]any{})
	if isErr {
		t.Fatalf("rules-only destroyLive failed: %s", text)
	}
	j, err := history.ReadAll(history.DirOf(dir), r.historyCheck)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range j.Lines {
		if line.Tool == "destroy" && line.Outcome == history.Deleted {
			t.Fatalf("rules-only cleanup recorded VM deletion: tool=%s outcome=%s resource_id=%s", line.Tool, line.Outcome, line.ResourceID)
		}
	}
	liveLines := history.Live(j.Lines)
	foundLiveUnknown := false
	for _, line := range liveLines {
		if line.IntentID == cutDeploy.ID && line.Outcome == history.Unknown {
			foundLiveUnknown = true
		}
	}
	if !foundLiveUnknown {
		t.Fatalf("rules-only destroy hid earlier Unknown VM line in history.Live: lines=%+v live=%+v", j.Lines, liveLines)
	}
}

// Every tool declaring Decl.Created.delete settles its own target on a
// confirmed delete and leaves another target's open create receipt untouched.
// Embedded modules cannot prove settlement from a paired delete (D43).
// Their accepted DELETE must retain both creates and its own open receipt.
func TestSettleCreatedByDelete_AllDeclaredCreatedDeletePairs(t *testing.T) {
	const (
		proj  = "00000000-0000-4000-8000-000000000a11"
		idA   = "00000000-0000-4000-8000-000000001101"
		idB   = "00000000-0000-4000-8000-000000001102"
		parA  = "00000000-0000-4000-8000-000000002201"
		parB  = "00000000-0000-4000-8000-000000002202"
		nameA = "res-alpha"
		nameB = "res-beta"
	)

	tested := 0
	gone := exitedPID(t)
	var createTools []string
	for tool, c := range allCreated() {
		if c.delete != "" {
			createTools = append(createTools, tool)
		}
	}
	slices.Sort(createTools)

	for _, createTool := range createTools {
		c, _ := createdOf(createTool)
		d, hasDel := deleteOf(c.delete)
		if !hasDel {
			t.Fatalf("%s declares delete %q not found in Decl.Delete", createTool, c.delete)
		}
		tested++
		t.Run(createTool+"->"+c.delete, func(t *testing.T) {
			s3Cfg := config.S3Config{Endpoint: "https://s3.cloud.ru", AccessKey: "ak-matrix", SecretKey: "sk-matrix", Region: "ru-central-1"}
			cfg := config.Config{ProjectID: proj, KeyID: "k-matrix", Secret: "s", S3: s3Cfg}
			r, root := targetRegistryWith(t, &goneCloud{}, cfg)
			dir := intent.Dir(root)

			t0 := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)
			now := t0
			oldClock := clock.Now
			clock.Now = func() time.Time { return now }
			t.Cleanup(func() { clock.Now = oldClock })

			eng, _ := r.newEngine(nil)
			isS3 := groupOf(createTool) == "s3"

			makeIntent := func(own bool) intent.Intent {
				id := idA
				nm := nameA
				par := parA
				if !own {
					id = idB
					nm = nameB
					par = parB
				}
				in := intent.Intent{
					Tool: createTool, ProjectID: proj,
					Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
					PID: gone, StartedAt: t0, Ended: true, Sent: true,
				}
				if decls[createTool].Embedded {
					op := decls[createTool].Op
					in.External, in.Module, in.Version, in.Operation = true, op.Module, op.Version, op.Name
					in.TokenSource, in.AcceptedID = op.TokenSource, id
				}
				if isS3 {
					in.S3Endpoint = s3.CanonicalEndpoint(s3Cfg.Endpoint)
					in.S3Principal = s3PrincipalFingerprint(s3Cfg.AccessKey)
				}
				if d.parent != "" {
					if d.parent == "bucket" {
						if own {
							par = "bucket-a"
						} else {
							par = "bucket-b"
						}
					}
					in.Target = d.parent + "=" + par
				}
				if c.arg != "" {
					in.Name = nm
				} else {
					in.AcceptedID = id
					if c.arg == "" && in.Name == "" {
						in.Name = nm
					}
				}
				opened, err := intent.Open(dir, in)
				if err != nil {
					t.Fatal(err)
				}
				return opened
			}

			ownRec := makeIntent(true)
			otherRec := makeIntent(false)

			delArgs := map[string]any{"confirmed": true}
			var delID string
			if c.arg != "" {
				delID = nameA
			} else {
				delID = idA
			}
			delArgs[d.arg] = delID
			if d.parent != "" {
				if d.parent == "bucket" {
					delArgs[d.parent] = "bucket-a"
				} else {
					delArgs[d.parent] = parA
				}
			}

			delAnswer := `{"status":"deleted"}`
			if c.delete == "destroy" {
				delAnswer = `{"status":"ok","deleted_vm":"` + idA + `","cleanup_pending":false}`
			}

			now = t0.Add(time.Minute)
			delTool, ok := r.Lookup(c.delete)
			if !ok {
				t.Fatalf("delete tool %q not registered", c.delete)
			}
			if delTool.Decl.Embedded {
				// Exercise the actual gate: module receipts open only in the
				// execute step after a bound preview and a final guard read.
				fake := &apiFake{own: func(w http.ResponseWriter, req *http.Request) bool {
					if !strings.HasSuffix(req.URL.Path, "/"+idA) {
						t.Errorf("wrong target: %s", req.URL.Path)
					}
					switch req.Method {
					case http.MethodGet:
						embeddedDeleteCard(w, idA, proj, "deployed", delTool.Decl.Op.ObjectKind == "git")
					case http.MethodDelete:
						w.WriteHeader(http.StatusNoContent)
					default:
						t.Errorf("unexpected method %s", req.Method)
					}
					return true
				}}
				old := httpretry.DefaultBase
				httpretry.DefaultBase = fake
				t.Cleanup(func() { httpretry.DefaultBase = old })
				approveEmbeddedDelete(t, r, c.delete, delArgs)
				answer, text, failed := callNamed(t, r, c.delete, delArgs)
				if failed || answer["status"] != "deletion_requested" || contractWrites(fake.calls) != 1 {
					t.Fatalf("expected exactly one accepted DELETE: %v %s", fake.calls, text)
				}
				left := intent.Pending(dir)
				creates := map[string]bool{}
				seenDelete := false
				for _, rec := range left {
					if rec.Tool == createTool {
						creates[rec.ID] = true
					}
					if rec.Tool == c.delete && rec.TargetID == idA && rec.Sent && rec.External {
						seenDelete = true
					}
				}
				if len(left) != 3 || !creates[ownRec.ID] || !creates[otherRec.ID] || !seenDelete {
					t.Fatalf("expected both creates and the open DELETE, got %d intents", len(left))
				}
				return
			}
			r.intended(delTool, func(ctx context.Context, _ map[string]any) (string, bool) {
				_ = httpretry.NoteWrite(ctx)
				return delAnswer, false
			})(context.Background(), delArgs)

			left := intent.Pending(dir)
			if len(left) != 1 || left[0].ID != otherRec.ID {
				t.Fatalf("%s -> %s: pending = %+v, want only other target %s (closed %s)",
					createTool, c.delete, left, otherRec.ID, ownRec.ID)
			}
		})
	}
	if tested < 25 {
		t.Fatalf("expected all declared Created.delete pairs to be tested, got only %d", tested)
	}
}

// recordedCreateIDs respects call context cancellation and call budget,
// refusing to settle when the budget is exhausted.
func TestRecordedCreateIDs_HonorsCancelledContextAndExhaustedBudget(t *testing.T) {
	const vmA = "00000000-0000-4000-8000-000000000e01"
	cfg := config.Config{ProjectID: "p", KeyID: "k-1", Secret: "s"}
	r, root := targetRegistryWith(t, &goneCloud{}, cfg)
	dir := intent.Dir(root)

	t0 := time.Date(2026, 11, 20, 14, 0, 0, 0, time.UTC)
	eng, _ := r.newEngine(nil)
	opened, err := intent.Open(dir, intent.Intent{
		Tool: "deploy", ProjectID: "p", Key: eng.Maker(), KeyFingerprint: makerFingerprint(eng),
		PID: exitedPID(t), StartedAt: t0, Ended: true, Sent: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := history.Append(history.DirOf(dir), history.Line{
		Time: t0.Format(time.RFC3339), Tool: "deploy", ProjectID: "p",
		Key: eng.Maker(), IntentID: opened.ID, Kind: "VM", Outcome: history.Unknown, ResourceID: vmA,
	}); err != nil {
		t.Fatal(err)
	}

	// Normal context finds vmA.
	if ids := r.recordedCreateIDs(context.Background(), dir, []intent.Intent{opened}); ids[opened.ID] != vmA {
		t.Fatalf("expected %s with active context, got %v", vmA, ids)
	}

	// Cancelled context refuses to read/settle.
	cctx, cancel := context.WithCancel(context.Background())
	cancel()
	if ids := r.recordedCreateIDs(cctx, dir, []intent.Intent{opened}); len(ids) != 0 {
		t.Fatalf("cancelled context returned IDs: %v", ids)
	}

	// Expired call deadline refuses to read/settle.
	dctx, dcancel := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer dcancel()
	if ids := r.recordedCreateIDs(dctx, dir, []intent.Intent{opened}); len(ids) != 0 {
		t.Fatalf("expired deadline returned IDs: %v", ids)
	}
}

// forgetDeletedMadeFor requires a positive owner match (SameMaker) and
// project match before removing a made receipt: two receipts for the same ID
// owned by different principals (even with identical display masks) or in
// different projects stay isolated.
func TestForgetDeletedMade_RequiresPositiveOwnerAndProjectMatch(t *testing.T) {
	const zoneID = "00000000-0000-4000-8000-000000000e02"
	root := t.TempDir()
	dir := MadeDir(root)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}

	engA := &engine.Engine{Config: config.Config{ProjectID: "proj-a", KeyID: "abcd-alpha-wxyz", Secret: "s"}}
	engB := &engine.Engine{Config: config.Config{ProjectID: "proj-a", KeyID: "abcd-bravo-wxyz", Secret: "s"}}
	engOtherProj := &engine.Engine{Config: config.Config{ProjectID: "proj-b", KeyID: "abcd-alpha-wxyz", Secret: "s"}}

	writeMade := func(name string, mc madeCall) string {
		t.Helper()
		file := filepath.Join(dir, madeKey("dns_zone_create", nil, name, ""))
		b, err := json.Marshal(mc)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return file
	}

	mineFile := writeMade("mine", madeCall{
		Tool: "dns_zone_create", ID: zoneID, ProjectID: "proj-a",
		Key: engA.Maker(), KeyFingerprint: makerFingerprint(engA), Next: "dns_operation",
	})
	otherOwnerFile := writeMade("other-owner", madeCall{
		Tool: "dns_zone_create", ID: zoneID, ProjectID: "proj-a",
		Key: engB.Maker(), KeyFingerprint: makerFingerprint(engB), Next: "dns_operation",
	})
	otherProjFile := writeMade("other-proj", madeCall{
		Tool: "dns_zone_create", ID: zoneID, ProjectID: "proj-b",
		Key: engOtherProj.Maker(), KeyFingerprint: makerFingerprint(engOtherProj), Next: "dns_operation",
	})
	legacyMaskedFile := writeMade("legacy-masked", madeCall{
		Tool: "dns_zone_create", ID: zoneID, ProjectID: "proj-a",
		Key: engA.Maker(), Next: "dns_operation", // no KeyFingerprint, no ServiceAccountID
	})

	done := intent.Intent{
		Tool: "dns_zone_delete", ProjectID: "proj-a",
		Key: engA.Maker(), KeyFingerprint: makerFingerprint(engA),
	}
	forgetDeletedMadeFor(root, done, map[string]any{"id": zoneID, "confirmed": true}, `{"status":"deleted"}`, nil, engA)

	if _, err := os.Stat(mineFile); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("owner A's own receipt was not removed: err=%v", err)
	}
	for label, path := range map[string]string{
		"other owner with same mask": otherOwnerFile,
		"other project":              otherProjFile,
		"legacy masked without fp":   legacyMaskedFile,
	} {
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s receipt was wrongly removed: %v", label, err)
		}
	}
}

// When a delete call's context does not carry a write counter (counted == false),
// beginIntent must not assume zero mutations occurred and must not silently
// discard the intent on a state-read error.
func TestBeginIntent_UncountedContextNotTreatedAsNoMutation(t *testing.T) {
	const (
		proj = "00000000-0000-4000-8000-0000000000aa"
		vmID = "00000019-1111-4111-8111-000000000801"
	)
	root := t.TempDir()
	dir := intent.Dir(root)
	r := New(func(map[string]any) (*engine.Engine, error) {
		return &engine.Engine{
			Config:   config.Config{ProjectID: proj, KeyID: "k-shared", Secret: "s"},
			Auth:     staticToken{},
			Cloud:    &goneCloud{},
			Printer:  output.NewWithWriter(&bytes.Buffer{}, output.ModeText, false),
			StateDir: root,
		}, nil
	})
	r.SetStateDir(root)

	// Open and hold an earlier destroy receipt for vmID.
	countedCtx := httpretry.CountWrites(context.Background(), nil)
	endOrig, err := r.beginIntent(countedCtx, "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
	if err != nil {
		t.Fatal(err)
	}
	endOrig(`{"status":"deleting","vm_id":"`+vmID+`","next_tool":"destroy","next_args":{"vm_id":"`+vmID+`"}}`, false)

	jBefore, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(jBefore.Lines) != 1 {
		t.Fatalf("expected 1 journal line before retry, got %+v", jBefore.Lines)
	}

	// Retry with a counted context and 0 writes: state-read error discards the temporary intent.
	endCounted, err := r.beginIntent(httpretry.CountWrites(context.Background(), nil), "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
	if err != nil {
		t.Fatal(err)
	}
	endCounted(`{"error":"list failed","reason":"API_ERROR","`+stateReadErrorField+`":true}`, true)
	jAfterCounted, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(jAfterCounted.Lines) != 1 {
		t.Fatalf("counted zero-write retry must discard temporary intent, got %+v", jAfterCounted.Lines)
	}

	// Retry with an UNCOUNTED context (no httpretry.CountWrites): must NOT be treated as noMutation.
	endUncounted, err := r.beginIntent(context.Background(), "destroy", map[string]any{"vm_id": vmID, "confirmed": true})
	if err != nil {
		t.Fatal(err)
	}
	endUncounted(`{"error":"list failed","reason":"API_ERROR","`+stateReadErrorField+`":true}`, true)
	jAfterUncounted, err := history.ReadAll(history.DirOf(dir), nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(jAfterUncounted.Lines) != 2 {
		t.Fatalf("uncounted context must not silently discard intent (expected closed error entry), got %+v", jAfterUncounted.Lines)
	}
}
