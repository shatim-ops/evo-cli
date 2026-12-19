// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mk8s

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"testing"
)

// GET /v3/nodePools: clusterId обязателен (openapi-v3.yaml mk8s,
// NodePoolService_List), список читается по страницам nextPageToken.
func TestListNodePools_ClusterRequiredAndPaged(t *testing.T) {
	const cluster = "00000000-0000-0000-0000-0000000000c1"
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		if r.URL.Path != "/v3/nodePools" || q.Get("clusterId") != cluster || q.Get("pageSize") != "100" {
			http.Error(w, `{"message":"clusterId is required"}`, 400)
			return
		}
		switch q.Get("pageToken") {
		case "":
			_, _ = io.WriteString(w, `{"nodePools":[{"id":"np1","name":"a"}],"nextPageToken":"p2"}`)
		case "p2":
			_, _ = io.WriteString(w, `{"nodePools":[{"id":"np2","name":"b"}],"nextPageToken":""}`)
		default:
			http.Error(w, `{"message":"bad token"}`, 400)
		}
	})
	nps, err := cli.ListNodePools(context.Background(), cluster)
	if err != nil {
		t.Fatal(err)
	}
	if len(nps) != 2 {
		t.Fatalf("node pools %d, want 2 (two pages)", len(nps))
	}
	if got := len(rec.reqs); got != 2 {
		t.Errorf("requests %d, want 2", got)
	}

	if _, err := cli.ListNodePools(context.Background(), ""); err == nil {
		t.Error("an empty cluster ID must be refused before the request")
	}
	if got := len(rec.reqs); got != 2 {
		t.Errorf("an empty cluster ID sent a request (%d total)", got)
	}
}

// Повтор токена — список не полон: ошибка, а не конец списка (break r4,
// R4-6; раньше повтор молча заканчивал список).
func TestListNodePools_RepeatedTokenIsError(t *testing.T) {
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, `{"nodePools":[{"id":"np1"}],"nextPageToken":"p2"}`)
	})
	if nps, err := cli.ListNodePools(context.Background(), "00000000-0000-0000-0000-0000000000c1"); err == nil {
		t.Fatalf("repeated token: %d node pools and no error", len(nps))
	}
	if got := len(rec.reqs); got != 2 {
		t.Errorf("requests %d, want 2", got)
	}
}

func TestUpgradeCluster_RequestAndResponse(t *testing.T) {
	const cluster = "00000000-0000-0000-0000-0000000000c1"
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v3/clusters/"+cluster+":upgrade" {
			http.Error(w, `{"message":"unexpected route"}`, http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"id":"op-upgrade-c1","resourceId":"`+cluster+`","done":false}`)
	})
	op, err := cli.UpgradeCluster(context.Background(), cluster, "v1.32.1")
	if err != nil {
		t.Fatalf("UpgradeCluster: %v", err)
	}
	if op.ID != "op-upgrade-c1" || op.ResourceID != cluster || op.Done {
		t.Errorf("unexpected op: %+v", op)
	}
	var gotBody map[string]any
	if err := json.Unmarshal([]byte(rec.body[0]), &gotBody); err != nil {
		t.Fatalf("decode body %q: %v", rec.body[0], err)
	}
	if gotBody["clusterId"] != cluster || gotBody["version"] != "v1.32.1" || len(gotBody) != 2 {
		t.Errorf("unexpected body: %v", gotBody)
	}
}

func TestUpgradeNodePool_RequestAndResponse(t *testing.T) {
	const pool = "00000000-0000-0000-0000-0000000000d1"
	cli, rec := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v3/nodePools/"+pool+":upgrade" {
			http.Error(w, `{"message":"unexpected route"}`, http.StatusNotFound)
			return
		}
		_, _ = io.WriteString(w, `{"id":"op-upgrade-p1","resourceId":"`+pool+`","done":false}`)
	})
	op, err := cli.UpgradeNodePool(context.Background(), pool, "v1.32.1")
	if err != nil {
		t.Fatalf("UpgradeNodePool: %v", err)
	}
	if op.ID != "op-upgrade-p1" || op.ResourceID != pool || op.Done {
		t.Errorf("unexpected op: %+v", op)
	}
	var gotBody map[string]any
	if err := json.Unmarshal([]byte(rec.body[0]), &gotBody); err != nil {
		t.Fatalf("decode body %q: %v", rec.body[0], err)
	}
	if gotBody["nodePoolId"] != pool || gotBody["version"] != "v1.32.1" || len(gotBody) != 2 {
		t.Errorf("unexpected body: %v", gotBody)
	}
}

func TestCreateOperation_HTTP202StrictDoneAndResourceID(t *testing.T) {
	const (
		validOp  = "00000019-5500-4500-8500-000000000001"
		validRes = "00000019-5500-4500-8500-000000000002"
	)
	cases := []struct {
		name      string
		body      string
		wantErr   bool
		wantOpID  string
		wantResID string
	}{
		{name: "done_missing", body: `{"id":"` + validOp + `"}`, wantErr: true},
		{name: "done_null", body: `{"id":"` + validOp + `","done":null}`, wantErr: true},
		{name: "done_true", body: `{"id":"` + validOp + `","done":true}`, wantErr: true},
		{name: "nil_uuid_op", body: `{"id":"00000000-0000-0000-0000-000000000000","done":false}`, wantErr: true},
		{name: "padded_uuid_op", body: `{"id":" ` + validOp + ` ","done":false}`, wantErr: true},
		{name: "bad_resource_id_stripped", body: `{"id":"` + validOp + `","done":false,"resourceId":"bad id"}`, wantErr: false, wantOpID: validOp, wantResID: ""},
		{name: "slash_resource_id_stripped", body: `{"id":"` + validOp + `","done":false,"resourceId":"bad/id"}`, wantErr: false, wantOpID: validOp, wantResID: ""},
		{name: "nil_uuid_resource_id_stripped", body: `{"id":"` + validOp + `","done":false,"resourceId":"00000000-0000-0000-0000-000000000000"}`, wantErr: false, wantOpID: validOp, wantResID: ""},
		{name: "valid_without_resource_id", body: `{"id":"` + validOp + `","done":false}`, wantErr: false, wantOpID: validOp, wantResID: ""},
		{name: "valid_with_resource_id", body: `{"id":"` + validOp + `","done":false,"resourceId":"` + validRes + `"}`, wantErr: false, wantOpID: validOp, wantResID: validRes},
	}

	for _, kind := range []string{"CreateCluster", "CreateNodePool"} {
		for _, tc := range cases {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				cli, _ := newAddonAPI(t, func(w http.ResponseWriter, r *http.Request) {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusAccepted)
					_, _ = io.WriteString(w, tc.body)
				})
				var (
					op  *Operation
					err error
				)
				if kind == "CreateCluster" {
					op, err = cli.CreateCluster(context.Background(), CreateClusterReq{Name: "c-202"})
				} else {
					op, err = cli.CreateNodePool(context.Background(), CreateNodePoolReq{ClusterID: validRes, Name: "np-202"})
				}
				if tc.wantErr {
					if err == nil {
						t.Fatalf("expected error for %s, got op=%+v", tc.body, op)
					}
					return
				}
				if err != nil {
					t.Fatalf("unexpected error for %s: %v", tc.body, err)
				}
				if op.ID != tc.wantOpID || op.ResourceID != tc.wantResID || op.Done {
					t.Fatalf("got op=%+v, want id=%q resourceId=%q done=false", op, tc.wantOpID, tc.wantResID)
				}
			})
		}
	}
}
