// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// lostDeleteWorld is a cloud that has the resource named liveID or
// liveName (liveWorld) until the first write: the write is taken — from
// then on the resource is gone, as in goneWorld — and its answer is lost.
// The parent of the resource stays.
type lostDeleteWorld struct {
	tool   string
	mu     sync.Mutex
	taken  bool
	writes []string
}

const (
	lostDeleteParentID   = "22220000-0000-4000-8000-000000000002"
	lostDeleteParentName = "parent-thing"
)

func (w *lostDeleteWorld) RoundTrip(r *http.Request) (*http.Response, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	rec := httptest.NewRecorder()
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		w.writes = append(w.writes, r.Method+" "+r.URL.Host+r.URL.Path)
		if !w.taken {
			w.taken = true
			return nil, errors.New("read tcp: connection reset by peer")
		}
	}
	if r.Method == http.MethodGet {
		switch {
		case r.URL.Path == "/v1/vpcs/"+lostDeleteParentID:
			rec.Header().Set("Content-Type", "application/json")
			_, _ = io.WriteString(rec, `{"id":"`+lostDeleteParentID+`","name":"`+lostDeleteParentName+`","projectId":"`+dbaasProject+`"}`)
			return rec.Result(), nil
		case (w.tool == "sg_rule_delete" || w.tool == "close_ports") && r.URL.Path == "/api/v1/security-groups":
			rec.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(rec, `{"items":[{"id":%q,"name":"fixture-group"}],"total":1}`, lostDeleteParentID)
			return rec.Result(), nil
		case (w.tool == "sg_rule_delete" || w.tool == "close_ports") && r.URL.Path == "/api/v1/security-groups/"+lostDeleteParentID+"/rules":
			rec.Header().Set("Content-Type", "application/json")
			if w.taken {
				fmt.Fprint(rec, `{"items":[],"total":0}`)
			} else {
				fmt.Fprintf(rec, `{"items":[{"id":%q,"direction":"ingress","ether_type":"IPv4","ip_protocol":"tcp","port_range":"80:80","remote_ip_prefix":"0.0.0.0/0","state":"created"}],"total":1}`, liveID)
			}
			return rec.Result(), nil
		case (w.tool == "sg_rule_delete" || w.tool == "close_ports") && r.URL.Path == "/api/v1/interfaces":
			rec.Header().Set("Content-Type", "application/json")
			fmt.Fprint(rec, `{"items":[],"total":0}`)
			return rec.Result(), nil
		case w.tool == "dns_zone_delete" && r.URL.Path == "/v1/publicZones":
			rec.Header().Set("Content-Type", "application/json")
			if w.taken {
				fmt.Fprint(rec, `{"zones":[]}`)
			} else {
				fmt.Fprintf(rec, `{"zones":[{"id":%q,"domain":"fixture.example."}]}`, liveID)
			}
			return rec.Result(), nil
		case w.tool == "dns_zone_delete" && r.URL.Path == "/v1/privateZones":
			rec.Header().Set("Content-Type", "application/json")
			fmt.Fprint(rec, `{"zones":[]}`)
			return rec.Result(), nil
		case w.tool == "k8s_nodepool_delete" && r.URL.Path == "/v3/nodePools/"+liveID && !w.taken:
			rec.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(rec, `{"id":%q,"name":%q,"clusterId":%q,"status":"OBJECT_STATUS_RUNNING"}`, liveID, liveName, lostDeleteParentID)
			return rec.Result(), nil
		case w.tool == "k8s_nodepool_delete" && r.URL.Path == "/v3/nodePools":
			rec.Header().Set("Content-Type", "application/json")
			if w.taken {
				fmt.Fprint(rec, `{"nodePools":[]}`)
			} else {
				fmt.Fprintf(rec, `{"nodePools":[{"id":%q,"name":%q,"clusterId":%q,"status":"OBJECT_STATUS_RUNNING"}]}`, liveID, liveName, lostDeleteParentID)
			}
			return rec.Result(), nil
		}
	}
	if !w.taken {
		if w.tool == "s3_bucket_delete" && r.Method == http.MethodGet && (r.URL.Host == "s3.cloud.ru" || strings.HasSuffix(r.URL.Host, ".s3.cloud.ru")) {
			goneWorld(rec, r)
			return rec.Result(), nil
		}
		liveWorld(rec, r)
		return rec.Result(), nil
	}
	gone := strings.NewReplacer(liveID, goneID, liveName, goneName)
	u := *r.URL
	u.Path, u.RawQuery = gone.Replace(u.Path), gone.Replace(u.RawQuery)
	was := r.Clone(r.Context())
	was.URL = &u
	goneWorld(rec, was)
	return rec.Result(), nil
}

func (w *lostDeleteWorld) sent() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return append([]string(nil), w.writes...)
}

// lostDeleteUnreached are the deletes this world does not bring to their
// request, each with why: the class says nothing of them yet. The list
// only shrinks. Closes by 1.10.
var lostDeleteUnreached = map[string]string{}

// lostDeleteSaysNeverExisted are the deletes whose client sends the DELETE
// again after the lost answer and reads the 404 to its own repeat as
// «already deleted»: the call that removed the resource answers that it
// did not exist («deleted earlier, or the id is wrong») though it read it
// alive before the question. The list only shrinks. Closes by 1.10.
var lostDeleteSaysNeverExisted = map[string]string{}

// Release plan 1.9, «Находки промежуточного дельта-аудита», class 1, for
// the deletes: the request is taken and its answer is lost. For every
// delete of Decl.Delete, on one consent:
//
//   - the call sends nothing but the delete of its target (a repeat of the
//     same DELETE is the same request);
//   - the call does not answer that the resource was never there: it read
//     it alive, and what removed it was this call (the misses are
//     lostDeleteSaysNeverExisted);
//   - the same call again ends without an error — the resource is gone,
//     already_deleted or deleted (D26) — and sends no write. An embedded
//     module retains an open receipt and returns NOT_FOUND (D43): a 404
//     can also hide a resource after a permission change.
//
// The world is the registry's, not a list: a new delete is in the class
// or in lostDeleteUnreached with why.
func TestDeleteLostAnswer_TheRepeatConverges(t *testing.T) {
	var names []string
	for name := range allDeletes() {
		names = append(names, name)
	}
	sort.Strings(names)
	reached := 0
	for _, name := range names {
		d := decls[name].Delete
		args := goneArgs(name, d)
		for k, v := range args {
			switch v {
			case goneID:
				args[k] = liveID
			case goneName:
				args[k] = liveName
			}
		}
		if d.parent != "" {
			args[d.parent] = lostDeleteParentID
			if d.parent == "bucket" {
				args[d.parent] = lostDeleteParentName
			}
		}
		args["confirmed"] = true

		w := &lostDeleteWorld{tool: name}
		stackHome(t)
		bare := httpretry.DefaultBase
		httpretry.DefaultBase = w
		dir := t.TempDir()
		cloud := provision.NewCloudRuAdapter(&http.Client{Transport: w}, "")
		cloud.Backoff = time.Millisecond // the repeat of a dropped DELETE (computeRetry)
		r := New(func(map[string]any) (*engine.Engine, error) {
			var buf bytes.Buffer
			return &engine.Engine{
				Config: config.Config{ProjectID: dbaasProject, KeyID: "k", Secret: "s",
					S3: config.S3Config{AccessKey: "a", SecretKey: "fixture-s3-secret"}},
				Auth:     staticToken{},
				Cloud:    cloud,
				Printer:  output.NewWithWriter(&buf, output.ModeText, false),
				StateDir: dir,
			}, nil
		})
		r.SetStateDir(dir)
		if decls[name].Embedded {
			approveEmbeddedDelete(t, r, name, args)
			if len(w.sent()) != 0 {
				t.Fatalf("%s: preview sent a write", name)
			}
		}
		first, firstText, firstErr := callNamed(t, r, name, args)
		sent := w.sent()
		again, againText, againErr := callNamed(t, r, name, args)
		repeated := w.sent()[len(sent):]
		httpretry.DefaultBase = bare

		if len(sent) == 0 {
			if lostDeleteUnreached[name] == "" {
				t.Errorf("%s: the world did not bring the delete to its request, and lostDeleteUnreached does not say why: %s", name, firstText)
			}
			continue
		}
		if lostDeleteUnreached[name] != "" {
			t.Errorf("%s: lostDeleteUnreached names a delete the world reaches now: remove the line (the list only shrinks)", name)
		}
		reached++
		for _, write := range sent {
			if write != sent[0] || !strings.HasPrefix(write, http.MethodDelete+" ") {
				t.Errorf("%s: one consent sent more than the delete of its target: %v", name, sent)
				break
			}
		}
		never := !firstErr && first["status"] == "already_deleted"
		switch {
		case never && lostDeleteSaysNeverExisted[name] == "":
			t.Errorf("%s: the call that removed the resource (%v) answers that it was not there: %s", name, sent, firstText)
		case !never && lostDeleteSaysNeverExisted[name] != "":
			t.Errorf("%s: lostDeleteSaysNeverExisted names a delete that answers its own delete truly now: remove the line (the list only shrinks): %s", name, firstText)
		}
		if decls[name].Embedded {
			pending := intent.Pending(intent.Dir(dir))
			if len(sent) != 1 || !firstErr || !externalOutcomeUnknown(firstText) || len(pending) != 1 ||
				pending[0].Tool != name || !pending[0].Sent || pending[0].TargetID != liveID {
				t.Errorf("%s: lost answer must retain one unknown receipt, got %d after %v: %s", name, len(pending), sent, firstText)
			}
			checkHiddenDelete(t, name, again, againText, againErr)
		} else if againErr || (again["status"] != "already_deleted" && again["status"] != "deleted") {
			t.Errorf("%s: the repeat of a delete whose answer was lost does not end as «the resource is gone»:\nfirst: %s\nagain: %s", name, firstText, againText)
		}
		if len(repeated) != 0 {
			t.Errorf("%s: the repeat wrote to a cloud that has no such resource: %v", name, repeated)
		}
	}
	for name := range lostDeleteSaysNeverExisted {
		if _, ok := deleteOf(name); !ok {
			t.Errorf("lostDeleteSaysNeverExisted names %s, which Decl.Delete does not have", name)
		}
	}
	if want := len(names) - len(lostDeleteUnreached); reached != want || reached < 20 {
		t.Errorf("the world reached %d deletes, want %d of %d (at least 20)", reached, want, len(names))
	}
	t.Logf("deletes: %d, reached: %d, answer their own delete as «was not there»: %d", len(names), reached, len(lostDeleteSaysNeverExisted))
}

// Compute delete tools must keep the lost-answer uncertainty even when the
// retry after a dropped DELETE receives 401 and succeeds in renewing the token
// before the third attempt gets a service 404.
func TestDeleteLostAnswer_TokenRenewalAfterDropNeverClaimsNeverExisted(t *testing.T) {
	computeDeletes := []string{
		"backup_delete", "destroy", "disk_delete", "image_delete",
		"release_floating_ip", "sg_rule_delete", "snat_delete", "subnet_delete",
	}
	prev := httpretry.OnTokenRenewed(func(_ context.Context, tok string) (string, bool) {
		if tok != "renewed-token" {
			return "renewed-token", true
		}
		return "", false
	})
	t.Cleanup(func() { httpretry.OnTokenRenewed(prev) })
	for _, name := range computeDeletes {
		t.Run(name, func(t *testing.T) {
			d := decls[name].Delete
			args := goneArgs(name, d)
			for k, v := range args {
				switch v {
				case goneID:
					args[k] = liveID
				case goneName:
					args[k] = liveName
				}
			}
			if d.parent != "" {
				args[d.parent] = lostDeleteParentID
			}
			args["confirmed"] = true

			base := &lostDeleteWorld{tool: name}
			var mu sync.Mutex
			writeCalls := 0
			tr := roundTripFunc(func(r *http.Request) (*http.Response, error) {
				if r.Method != http.MethodGet && r.Method != http.MethodHead {
					mu.Lock()
					writeCalls++
					n := writeCalls
					mu.Unlock()
					if n == 2 {
						rec := httptest.NewRecorder()
						rec.Header().Set("Content-Type", "application/json")
						rec.WriteHeader(http.StatusUnauthorized)
						_, _ = rec.WriteString(`{"message":"token expired"}`)
						return rec.Result(), nil
					}
				}
				return base.RoundTrip(r)
			})

			stackHome(t)
			bare := httpretry.DefaultBase
			httpretry.DefaultBase = tr
			t.Cleanup(func() { httpretry.DefaultBase = bare })
			dir := t.TempDir()
			cloud := provision.NewCloudRuAdapter(&http.Client{Transport: tr}, "")
			cloud.Backoff = time.Millisecond
			r := New(func(map[string]any) (*engine.Engine, error) {
				var buf bytes.Buffer
				return &engine.Engine{
					Config:   config.Config{ProjectID: dbaasProject, KeyID: "k", Secret: "s"},
					Auth:     staticToken{},
					Cloud:    cloud,
					Printer:  output.NewWithWriter(&buf, output.ModeText, false),
					StateDir: dir,
				}, nil
			})
			r.SetStateDir(dir)

			first, firstText, firstErr := callNamed(t, r, name, args)
			mu.Lock()
			firstWrites := writeCalls
			mu.Unlock()
			// A subnet DELETE cannot be replayed after a lost response. The
			// other Compute services still exercise drop, renewal and 404.
			if name == "subnet_delete" {
				if firstWrites != 1 {
					t.Fatalf("subnet DELETE after a lost response: got %d attempts, want 1", firstWrites)
				}
			} else if firstWrites != 3 {
				t.Fatalf("%s: expected 3 DELETE attempts (drop, 401, renewed 404), got %d: %s", name, firstWrites, firstText)
			}
			if !firstErr || first["status"] == "already_deleted" {
				t.Fatalf("%s: drop + 401 + renew + 404 falsely succeeded as %v: %s", name, first["status"], firstText)
			}

			again, againText, againErr := callNamed(t, r, name, args)
			mu.Lock()
			afterWrites := writeCalls - firstWrites
			mu.Unlock()
			if againErr || (again["status"] != "already_deleted" && again["status"] != "deleted") {
				t.Fatalf("%s: repeat did not converge after lost answer + token renewal: %s", name, againText)
			}
			if afterWrites != 0 {
				t.Fatalf("%s: repeat sent %d write(s), want 0", name, afterWrites)
			}
		})
	}
}
