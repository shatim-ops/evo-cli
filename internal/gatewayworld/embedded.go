// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package gatewayworld

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
)

// Different IDs make it possible to catch a parent ID used as a child ID.
const (
	embeddedID = "00000000-0000-4000-8000-000000000001"
	pipelineID = "00000000-0000-4000-8000-000000000002"
	runID      = "00000000-0000-4000-8000-000000000003"
	repoID     = "00000000-0000-4000-8000-000000000004"
	spaceID    = "00000000-0000-4000-8000-000000000005"
)

// EmbeddedArgs gives each built-in module operation a positive parity case.
// The project comes from the caller's configuration.
func EmbeddedArgs() map[string]map[string]any {
	return map[string]map[string]any{
		"cnapp_finding_list":   {},
		"cnapp_finding_get":    {"id": embeddedID},
		"cnapp_resource_list":  {},
		"cnapp_resource_get":   {"id": embeddedID},
		"cnapp_exception_list": {},
		"cnapp_exception_get":  {"id": embeddedID},
		"wf_app_list":          {},
		"wf_app_get":           {"id": embeddedID},
		"wf_app_create":        {"branch": "main", "name": "site", "port": 8080, "space_id": spaceID, "repository_id": repoID},
		"wf_app_update":        {"id": embeddedID, "branch": "main", "port": 8081},
		"wf_app_delete":        {"id": embeddedID},
		"wf_app_deploy":        {"id": embeddedID},
		"wf_app_deployments":   {"app_id": embeddedID},
		"wf_pipeline_list":     {},
		"wf_pipeline_get":      {"id": pipelineID},
		"wf_pipeline_run":      {"id": pipelineID, "branch": "main"},
		"wf_run_list":          {"pipeline_id": pipelineID},
		"wf_run_get":           {"id": runID},
		"wf_run_stop":          {"id": runID},
		"repo_git_list":        {},
		"repo_git_get":         {"id": repoID},
		"repo_git_create":      {"name": "project", "visibility": "private"},
		"repo_git_delete":      {"id": repoID},
	}
}

// EmbeddedResponse serves only the concrete API requests of EmbeddedArgs.
// An unknown path, method or project is left to the caller's unknown-request guard.
func EmbeddedResponse(r *http.Request, project string) (*http.Response, bool) {
	return EmbeddedTakenResponse(r, project, "")
}

// EmbeddedTakenResponse also puts a pre-existing object named web in each
// create's list when taken is its ID. Parent reads still use the real fixture.
func EmbeddedTakenResponse(r *http.Request, project, taken string) (*http.Response, bool) {
	type object = map[string]any
	page := func(key string, item object) object {
		return object{key: []object{item}, "total": 1}
	}
	var body object
	switch r.URL.Host {
	case "cnapp.api.cloud.ru":
		if ids := r.URL.Query()["projectId"]; len(ids) != 1 || ids[0] != project || r.Method != http.MethodGet {
			return nil, false
		}
		resource := object{"id": embeddedID, "projectId": project, "service": "compute", "resourceType": "vm", "name": "web", "state": "RESOURCE_STATE_PRESENT"}
		finding := object{"id": embeddedID, "resource": resource, "ruleId": "rule", "status": "FINDING_STATUS_OPEN", "severity": "SEVERITY_LOW",
			"category": "RULE_CATEGORY_SECURITY", "name": "finding", "openedAt": "2026-10-01T00:00:00Z", "lastSeenAt": "2026-10-02T00:00:00Z"}
		exception := object{"id": embeddedID, "resource": resource, "ruleId": "rule", "ruleName": "network", "status": "FINDING_EXCEPTION_STATUS_ENABLED"}
		for key, item := range map[string]object{"resources": resource, "findings": finding, "findingExceptions": exception} {
			switch r.URL.Path {
			case "/v1/" + key:
				body = object{key: []object{item}}
			case "/v1/" + key + "/" + embeddedID:
				body = item
			}
		}
		if body == nil {
			return nil, false
		}
	case "pipeline.cloud.ru":
		base := "/public-api/v1/project/" + project
		app := object{"id": embeddedID, "project_id": project, "name": "site", "branch": "main", "port": 8080, "status": "ready", "space_id": spaceID, "pipeline_id": pipelineID}
		pipeline := object{"id": pipelineID, "project_id": project, "name": "build", "type": "application"}
		run := object{"id": runID, "pipeline_id": pipelineID, "status": "running", "branch": "main", "pipeline": pipeline}
		deployment := object{"id": embeddedID, "application_id": embeddedID, "run_id": runID}
		switch r.Method + " " + r.URL.Path {
		case "GET " + base + "/application/list":
			if taken != "" {
				app["id"], app["name"] = taken, "web"
			}
			body = page("applications", app)
			if r.URL.Query().Get("search") == "site" {
				body = object{"applications": []object{}, "total": 0}
			}
		case "GET " + base + "/application/" + embeddedID, "POST " + base + "/application":
			body = app
		case "PATCH " + base + "/application/" + embeddedID:
			app["port"] = 8081
			body = app
		case "DELETE " + base + "/application/" + embeddedID, "POST " + base + "/run/" + runID + "/stop":
		case "POST " + base + "/application/" + embeddedID + "/deployment":
			body = object{"deployment": deployment}
		case "GET " + base + "/application/" + embeddedID + "/deployment/list":
			body = page("deployments", deployment)
		case "GET " + base + "/pipeline/list":
			body = page("pipelines", pipeline)
		case "GET " + base + "/pipeline/" + pipelineID:
			body = pipeline
		case "POST " + base + "/pipeline/" + pipelineID + "/run":
			body = object{"id": runID}
		case "GET " + base + "/run/list":
			if r.URL.Query().Get("pipeline_id") != pipelineID {
				return nil, false
			}
			pipeline["project_id"] = "00000000-0000-0000-0000-000000000000"
			body = page("runs", run)
		case "GET " + base + "/run/" + runID:
			body = run
		default:
			return nil, false
		}
	case "repo.cloud.ru":
		base := "/api/v1/project/" + project
		const repoName = "project"
		repository := func(id, name string) object {
			return object{"id": id, "type": "git", "name": name, "default_branch": "", "uri": project + "/" + name}
		}
		switch r.Method + " " + r.URL.Path {
		case "GET " + base + "/repositories":
			switch {
			case r.URL.Query().Get("search") == repoName:
				body = object{"repositories": []object{}, "total": 0}
			case taken != "":
				body = page("repositories", repository(taken, "web"))
			default:
				body = page("repositories", repository(repoID, repoName))
			}
		case "GET " + base + "/repository/" + repoID:
			body = object{"id": repoID, "type": "git", "name": repoName, "default_branch": "", "size": 0, "commits_count": 0, "branches_count": 0,
				"clone": object{"repo_path": project + "/" + repoName}}
		case "POST " + base + "/repository":
			body = repository(repoID, repoName)
		case "DELETE " + base + "/repository/" + repoID:
		default:
			return nil, false
		}
	default:
		return nil, false
	}
	w := httptest.NewRecorder()
	if body == nil {
		w.WriteHeader(http.StatusNoContent)
	} else {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(body)
	}
	resp := w.Result()
	resp.Request = r
	return resp, true
}
