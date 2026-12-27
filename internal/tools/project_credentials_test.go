// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

func projectCredentialRegistry(t *testing.T, cloud *faultAPI) *Registry {
	t.Helper()
	r := faultAPIRegistry(t, cloud)
	factory := r.newEngine
	r.newEngine = func(over map[string]any) (*engine.Engine, error) {
		project := stringArg(over, "ProjectID")
		if project != ownOther && project != ownProject {
			return nil, ErrProjectNotAllowed
		}
		eng, err := factory(over)
		if err != nil {
			return nil, err
		}
		eng.Config.ProjectID = project
		eng.Config.KeyID, eng.Config.Secret = "key-"+project, "secret-"+project
		eng.Config.S3.AccessKey = "bucket-" + project
		eng.Auth = subToken{"account-" + project}
		return eng, nil
	}
	r.SetProjectPolicy(projectscope.New([]string{ownProject, ownOther}))
	return r
}

func TestStackUsesJobProjectCredentials(t *testing.T) {
	for _, resource := range []string{"s3", "k8s"} {
		t.Run(resource, func(t *testing.T) {
			world := &faultAPI{made: []faultResource{{host: faultS3Host, path: "bucket", ID: "site-bucket", before: true}}}
			r := projectCredentialRegistry(t, world)
			created, deleted := false, false
			httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host == faultS3Host {
					if !strings.Contains(req.Header.Get("Authorization"), "Credential=bucket-"+ownOther+"/") {
						t.Errorf("unexpected signing key for %s %s", req.Method, req.URL.Path)
					}
					if req.URL.Path == "/site-bucket/index" {
						created = created || req.Method == http.MethodPut
						deleted = deleted || req.Method == http.MethodDelete
					}
				}
				if req.URL.Host == "mk8s.api.cloud.ru" {
					if req.URL.Query().Get("project_id") != ownOther {
						t.Errorf("unexpected cluster project in %s", req.URL)
					}
					w := httptest.NewRecorder()
					switch {
					case req.URL.Path == "/v3/clusters" && req.Method == http.MethodPost:
						var body struct {
							ProjectID string `json:"projectId"`
						}
						if err := json.NewDecoder(req.Body).Decode(&body); err != nil || body.ProjectID != ownOther {
							t.Fatalf("unexpected create project %q: %v", body.ProjectID, err)
						}
						created = true
						_ = json.NewEncoder(w).Encode(map[string]any{"id": resMine, "resourceId": resOther})
					case req.URL.Path == "/v3/clusters/"+resOther && req.Method == http.MethodGet && created && !deleted:
						cluster := ownerObject(resOther)
						cluster["status"] = "RUNNING"
						_ = json.NewEncoder(w).Encode(cluster)
					case req.URL.Path == "/v3/clusters/"+resOther && req.Method == http.MethodDelete:
						deleted = true
						_ = json.NewEncoder(w).Encode(map[string]any{"id": resMine, "resourceId": resOther, "done": true})
					case req.URL.Path == "/v3/clusters/"+resOther && deleted:
						w.WriteHeader(http.StatusNotFound)
					default:
						return world.RoundTrip(req)
					}
					return w.Result(), nil
				}
				return world.RoundTrip(req)
			})
			manifest := map[string]any{"name": "site"}
			if resource == "s3" {
				manifest["s3"] = []any{map[string]any{"bucket": "site-bucket", "key": "index", "content": "page"}}
			} else {
				manifest["k8s"] = map[string]any{"name": "site-cluster"}
			}
			out, raw, failed := callNamed(t, r, "stack_plan", map[string]any{"manifest": manifest, "project_id": ownOther})
			if failed || out["status"] != "planned" || out["project_id"] != ownOther {
				t.Fatalf("stack_plan: %s", raw)
			}
			id := stringArg(out, "job_id")
			args := map[string]any{"job_id": id, "confirmed": true}
			_, raw, failed = callNamed(t, r, "stack_apply", args)
			if failed || !created {
				t.Fatalf("stack_apply: %s", raw)
			}
			out, raw, failed = callNamed(t, r, "stack_status", map[string]any{"job_id": id})
			if failed || out["status"] != "done" {
				t.Fatalf("stack_status: %s", raw)
			}
			out, raw, failed = callNamed(t, r, "stack_destroy", args)
			if failed || !deleted || out["status"] != "destroyed" {
				t.Fatalf("stack_destroy: %s", raw)
			}
		})
	}
}

func TestKubeconfigUsesAdmittedCredentials(t *testing.T) {
	world := &faultAPI{}
	r := projectCredentialRegistry(t, world)
	exchanges := 0
	httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path == faultOIDCPath {
			if req.FormValue("client_id") != "key-"+ownOther || req.FormValue("client_secret") != "secret-"+ownOther {
				t.Fatal("token exchange used a different project's access key")
			}
			exchanges++
		} else if req.URL.Query().Get("project_id") != ownOther {
			t.Errorf("unexpected kubeconfig project in %s", req.URL)
		}
		return world.RoundTrip(req)
	})
	ctx := withCallProject(t.Context(), ownOther)
	cfg, tok, err := r.kubeconfigForCluster(ctx, resOther)
	if err != nil || tok != "fault-kube-token" || !strings.Contains(cfg, tok) {
		t.Fatalf("kubectl kubeconfig: %v, %s", err, cfg)
	}
	handler := r.gated("k8s_kubeconfig", r.planK8sKubeconfig)
	for _, args := range []map[string]any{{"cluster_id": resOther}, {"cluster_id": resOther, "embed_token": true}} {
		if text, failed := handler(ctx, args); !failed || answerStatus(text) != "confirmation_required" || !strings.Contains(text, "OIDC") || exchanges != 1 {
			t.Fatalf("preview: %s exchanges %d", text, exchanges)
		}
	}
	if text, failed := handler(ctx, map[string]any{"cluster_id": resOther, "embed_token": false}); failed || !strings.Contains(text, "cloudlogin") || exchanges != 1 {
		t.Fatalf("raw: %s exchanges %d", text, exchanges)
	}
	out, failed := handler(ctx, map[string]any{"cluster_id": resOther, "confirmed": true})
	if failed || !strings.Contains(out, "fault-kube-token") || exchanges != 2 {
		t.Fatalf("k8s_kubeconfig: %s, exchanges %d", out, exchanges)
	}
}
