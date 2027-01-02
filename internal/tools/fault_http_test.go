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
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// faultAPI is the fault world of the services evo reaches over HTTP, the
// way faultCloud is compute's: a resource made stays made when the answer
// is lost. It keeps the collections of faultCollections — Managed Kafka,
// Redis and PostgreSQL clusters (the dbaas/v1 shape), Artifact Registry
// registries, compute's SNAT gateways, Kubernetes clusters, load balancers
// and the rest of the list below — and answers the reads they need (zones,
// subnets, versions, specifications, mk8s product configuration, a target
// group). failAt arms the nth request
// (1-based, every request counts, compute's included).
type faultAPI struct {
	mu     sync.Mutex
	seq    int
	log    []string
	n      int
	kind   string
	cancel context.CancelFunc

	made []faultResource
	next int
	// slow keeps every operation running and every resource "CREATING":
	// the slow cloud of D69's world (mcp_budget_test.go).
	slow bool
	// lag is how many reads of its collection a resource made is not
	// listed in: the request was taken, the list does not show it yet
	// (unlisted, by the id).
	lag      int
	unlisted map[string]int
}

// faultResource is a billable resource of a collection: host and path of
// the collection, its id and name.
type faultResource struct {
	host, path, ID, Name string
	zone, natType        string
	// Type is a DNS record's type, or an image's (private).
	Type string
	// before: the world held it before the call; not the call's to name.
	before bool
}

// faultCollections are the collections faultAPI keeps, by path: the list
// field of their GET, and whether a POST answers an operation (the async
// services) or the resource itself (compute).
var faultCollections = map[string]struct {
	field string
	async bool
	// unique: the API refuses a second resource of the name, 409. Only
	// where it is known: a name in the path (containers, secrets), the
	// spec's 409 (disks and images, api-contract.md), a domain (DNS zones).
	unique bool
}{
	"/v1/clusters":         {field: "clusters", async: true},
	"/v1/registries":       {field: "registries", async: true},
	"/api/v1/nat-gateways": {field: "items"},
	"/api/v1/subnets":      {field: "items"},
	"/v2/containers":       {field: "data", async: true, unique: true},
	"/v1/publicZones":      {field: "zones", async: true, unique: true},
	"/v1/vpcs":             {field: "vpcs", async: true},
	"/v2/secret":           {field: "secrets", unique: true},
	"/api/v1/disks":        {field: "items", unique: true},
	"/api/v1/images":       {field: "items", unique: true}, // the spec's 409 «образ уже существует»
	// mk8s and NLB: their specs document no refusal of a taken name (D21).
	"/v3/clusters":             {field: "clusters", async: true},
	"/v2/networkLoadBalancers": {field: "balancers", async: true},
	"/v3/nodePools":            {field: "nodePools", async: true},
	"/v2/targetGroups":         {field: "target_groups", async: true},
	"/v1/publicRecordsSole":    {field: "records", async: true},
	"/v1/certificate":          {field: "certificates"},
	// Static routes of the VPC vpc_route_create adds to, known by their
	// destination (subnet).
	"/v1/vpcs/" + faultVPC + "/routes/static": {field: "routes", async: true},
	// Manual backups of the cluster pg_backup_create backs up.
	"/v1/clusters/" + faultPGCluster + "/backups": {field: "backups", async: true},
}

// faultOIDCPath is the path of Cloud.ru IAM's token exchange
// (mk8s.DefaultOIDCTokenURL), the cluster token of kubectl and helm.
const faultOIDCPath = "/auth/system/openid/token"

// faultPGCluster is the PostgreSQL cluster of pg_backup_create, faultVPC
// the VPC of vpc_route_create.
const (
	faultPGCluster = "00000000-0000-4000-8000-0000000000f2"
	faultVPC       = "00000000-0000-4000-8000-0000000000f5"
)

func (a *faultAPI) failAt(n int, kind string) {
	a.mu.Lock()
	a.n, a.kind = n, kind
	a.mu.Unlock()
}

func (a *faultAPI) disarm() { a.failAt(0, "") }

func (a *faultAPI) callLog() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]string(nil), a.log...)
}

func (a *faultAPI) billed() []faultBilled {
	a.mu.Lock()
	defer a.mu.Unlock()
	var out []faultBilled
	for _, c := range a.made {
		if !c.before {
			out = append(out, faultBilled{what: c.host + c.path + " " + c.Name, names: []string{c.ID}})
		}
	}
	return out
}

func (a *faultAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	a.mu.Lock()
	a.seq++
	op := r.Method + " " + r.URL.Host + r.URL.Path
	a.log = append(a.log, op)
	kind := ""
	if a.n > 0 && a.seq == a.n {
		kind = a.kind
	}
	cancel := a.cancel
	a.mu.Unlock()

	reject := func(status int, msg string) (*http.Response, error) {
		rec := httptest.NewRecorder()
		rec.WriteHeader(status)
		_, _ = io.WriteString(rec, `{"message":"`+msg+`"}`)
		return rec.Result(), nil
	}
	switch kind {
	case faultCancel:
		if cancel != nil {
			cancel()
		}
		return nil, context.Canceled
	case faultTransport:
		return nil, errors.New("fault: connection refused")
	case faultAuth:
		return reject(401, "token expired")
	case faultReject:
		return reject(409, "already exists")
	case faultHTTP500:
		return reject(500, "upstream")
	}
	rec := httptest.NewRecorder()
	a.serve(rec, r)
	switch kind {
	case faultLost:
		return nil, errors.New("fault: connection reset after the request was served")
	case faultSlow:
		// http.Client reports its Timeout as the context's deadline.
		return nil, context.DeadlineExceeded
	case faultEmpty:
		if rec.Code >= 200 && rec.Code < 300 {
			rec = httptest.NewRecorder()
			_, _ = io.WriteString(rec, `{}`)
		}
	}
	return rec.Result(), nil
}

// faultS3Host is Object Storage's endpoint, path-style: /bucket and
// /bucket/key.
const faultS3Host = "s3.cloud.ru"

// serveS3 keeps buckets and objects: a bucket made stays made, an object
// put again is the same object.
func (a *faultAPI) serveS3(w http.ResponseWriter, r *http.Request) {
	bucket, key, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/"), "/")
	a.mu.Lock()
	defer a.mu.Unlock()
	find := func(path, id string) bool {
		for _, c := range a.made {
			if c.host == faultS3Host && c.path == path && c.ID == id {
				return true
			}
		}
		return false
	}
	switch {
	case bucket == "" && r.Method == http.MethodGet:
		var b strings.Builder
		b.WriteString(`<ListAllMyBucketsResult><Buckets>`)
		for _, c := range a.made {
			if c.host == faultS3Host && c.path == "bucket" {
				b.WriteString(`<Bucket><Name>` + c.ID + `</Name><CreationDate>2026-01-01T00:00:00.000Z</CreationDate></Bucket>`)
			}
		}
		b.WriteString(`</Buckets></ListAllMyBucketsResult>`)
		_, _ = io.WriteString(w, b.String())
	case key == "" && r.Method == http.MethodGet && r.URL.Query().Has("location"):
		_, _ = io.WriteString(w, `<LocationConstraint>ru-central-1</LocationConstraint>`)
	case key == "" && r.Method == http.MethodGet && find("bucket", bucket):
		// ListObjectsV2 by prefix, as s3_rm looks for the key it deletes.
		prefix := r.URL.Query().Get("prefix")
		var b strings.Builder
		b.WriteString(`<ListBucketResult><Name>` + bucket + `</Name><IsTruncated>false</IsTruncated>`)
		for _, c := range a.made {
			if c.host == faultS3Host && c.path == "object "+bucket && strings.HasPrefix(c.ID, prefix) {
				b.WriteString(`<Contents><Key>` + c.ID + `</Key><Size>2</Size><LastModified>2026-01-01T00:00:00.000Z</LastModified></Contents>`)
			}
		}
		b.WriteString(`</ListBucketResult>`)
		_, _ = io.WriteString(w, b.String())
	case key == "" && r.Method == http.MethodHead:
		if !find("bucket", bucket) {
			w.WriteHeader(http.StatusNotFound)
		}
	case key == "" && r.Method == http.MethodPut:
		if find("bucket", bucket) {
			w.WriteHeader(http.StatusConflict)
			_, _ = io.WriteString(w, `<Error><Code>BucketAlreadyOwnedByYou</Code><Message>owned by you</Message></Error>`)
			return
		}
		a.made = append(a.made, faultResource{host: faultS3Host, path: "bucket", ID: bucket, Name: bucket})
	case key != "" && r.Method == http.MethodPut:
		if !find("bucket", bucket) {
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, `<Error><Code>NoSuchBucket</Code><Message>no bucket</Message></Error>`)
			return
		}
		// An object is named by its key; the collection is its bucket.
		if !find("object "+bucket, key) {
			a.made = append(a.made, faultResource{host: faultS3Host, path: "object " + bucket, ID: key, Name: key})
		}
		w.Header().Set("ETag", `"0"`)
	case key != "" && r.Method == http.MethodDelete && !find("bucket", bucket):
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchBucket</Code><Message>no such bucket</Message></Error>`)
	case key != "" && r.Method == http.MethodDelete:
		// S3 answers 204 to a key that is not there as to one that is.
		for k, c := range a.made {
			if c.host == faultS3Host && c.path == "object "+bucket && c.ID == key {
				a.made = append(a.made[:k], a.made[k+1:]...)
				break
			}
		}
		w.WriteHeader(http.StatusNoContent)
	default:
		w.WriteHeader(http.StatusNotFound)
		_, _ = io.WriteString(w, `<Error><Code>NoSuchKey</Code><Message>no such path</Message></Error>`)
	}
}

func (a *faultAPI) serve(w http.ResponseWriter, r *http.Request) {
	host, path := r.URL.Host, r.URL.Path
	switch {
	case host == faultS3Host:
		a.serveS3(w, r)
	case path == "/api/v1/availability-zones":
		_, _ = io.WriteString(w, `{"items":[{"id":"`+zoneAZ1+`","name":"ru.AZ-1"}]}`)
	case strings.HasPrefix(path, "/api/v1/disks/") && strings.HasSuffix(path, "/attach") && r.Method == http.MethodPost:
		// A disk still being created is not attachable yet (CMP-15).
		a.mu.Lock()
		slow := a.slow
		a.mu.Unlock()
		if slow {
			http.Error(w, `{"message":"Disk has no openstack_id"}`, http.StatusUnprocessableEntity)
			return
		}
		_, _ = io.WriteString(w, `{}`)
	case path == "/api/v1/vms" && r.Method == http.MethodGet:
		// The VM a disk is attached to (disk_create attach_to, disk_attach).
		_, _ = io.WriteString(w, `{"items":[{"id":"`+faultTargetVM+`","name":"web","state":"running","availability_zone":{"id":"`+zoneAZ1+`","name":"ru.AZ-1"}}],"total":1}`)
	case path == "/api/v1/vms/"+faultTargetVM:
		// The VM tg_create targets: its preview names it.
		_, _ = io.WriteString(w, `{"id":"`+faultTargetVM+`","name":"web","state":"running","interfaces":[{"id":"`+faultNIC+`","type":"regular"}]}`)
	case path == "/api/v1/subnets" && r.Method == http.MethodGet:
		// The zone's default subnet, and the ones subnet_create made.
		items := []map[string]any{{"id": "sn-1", "name": "Default_ru.AZ-1", "default": true, "vpc_id": "vpc-1", "availability_zone_id": zoneAZ1,
			"availability_zone": map[string]any{"id": zoneAZ1, "name": "ru.AZ-1"}}}
		a.mu.Lock()
		for _, c := range a.made {
			if c.host == host && c.path == path {
				items = append(items, map[string]any{"id": c.ID, "name": c.Name, "state": "created"})
			}
		}
		a.mu.Unlock()
		b, _ := json.Marshal(map[string]any{"items": items, "total": len(items)})
		_, _ = w.Write(b)
	case path == "/v1/versions":
		_, _ = io.WriteString(w, `{"versions":[{"id":"v1","name":"1"}]}`)
	case path == "/v3/productConfiguration":
		_, _ = io.WriteString(w, `{"defaultZone":"ru.AZ-1","zones":[{"zoneId":"mk-az1","name":"ru.AZ-1"}],
			"flavors":[{"flavorId":"fl-1","name":"gen-2-4","cpu":2,"ram":4}],
			"channels":[{"channel":"STABLE","availableVersions":["v1.34.6"]}]}`)
	case strings.HasPrefix(path, "/v3/clusters/") && strings.HasSuffix(path, ":getKubeConfig"):
		// The kubeconfig of a cluster k8s_kubectl and k8s_helm act in:
		// its user exchanges the access key at Cloud.ru IAM (faultOIDCPath).
		_, _ = io.WriteString(w, `{"config":"apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: https://k8s.invalid\ncontexts:\n- name: c\n  context:\n    cluster: c\n    user: u\ncurrent-context: c\nusers:\n- name: u\n  user:\n    exec:\n      command: cloudlogin\n      args: [\"get-token\"]\n"}`)
	case path == faultOIDCPath:
		_, _ = io.WriteString(w, `{"access_token":"fault-kube-token"}`)
	case strings.HasPrefix(path, "/v3/clusters/"):
		_, _ = io.WriteString(w, `{"id":"`+strings.TrimPrefix(path, "/v3/clusters/")+`","controlPlane":{"zones":["mk-az1"]}}`)
	case path == "/api/v1/security-groups":
		_, _ = io.WriteString(w, `{"items":[{"id":"sg-1","name":"SSH-access_ru.AZ-1","availability_zone":{"id":"`+zoneAZ1+`","name":"ru.AZ-1"}}],"total":1}`)
	case path == "/v2/targetGroups/"+faultTG:
		_, _ = io.WriteString(w, `{"id":"`+faultTG+`","name":"tg","vpc_id":"vpc-1","target_vms":[]}`)
	case path == "/v1/specifications":
		_, _ = io.WriteString(w, `{"specifications":[{"id":"s-1","name":"small","cpu":2,"memory":4,"min_storage_gigs":40,"min_brokers":1}]}`)
	case faultCollections[path].field != "" && r.Method == http.MethodGet:
		a.mu.Lock()
		items := []map[string]any{}
		for _, c := range a.made {
			if c.host == host && c.path == path {
				if a.unlisted[c.ID] > 0 {
					a.unlisted[c.ID]--
					continue
				}
				item := map[string]any{"id": c.ID, "name": c.Name, "path": c.Name, "subnet": c.Name, "type": strings.ToUpper(c.Type), "status": a.statusLocked()}
				if path == "/api/v1/nat-gateways" {
					item["availability_zone_id"], item["nat_type"] = c.zone, c.natType
				}
				if path == "/v1/publicZones" {
					item["domain"] = c.Name
				}
				if a.slow {
					item["state"] = "creating" // a disk's field (waitDisk)
				} else if path == "/api/v1/disks" {
					item["state"] = "available"
				} else if path == "/api/v1/subnets" || path == "/api/v1/nat-gateways" {
					// The state the published specification names (made.go).
					item["state"] = "created"
				}
				items = append(items, item)
			}
		}
		a.mu.Unlock()
		b, _ := json.Marshal(map[string]any{faultCollections[path].field: items, "total": len(items)})
		_, _ = w.Write(b)
	case faultCollections[path].field != "" && r.Method == http.MethodPost:
		var body struct {
			Name    string `json:"name"`
			Path    string `json:"path"`   // a secret's name
			Subnet  string `json:"subnet"` // a static route's destination
			Type    string `json:"type"`   // a DNS record's type
			Zone    string `json:"availability_zone_id"`
			NatType string `json:"nat_type"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		if body.Name == "" {
			body.Name = body.Path + body.Subnet
		}
		a.mu.Lock()
		if faultCollections[path].unique {
			for _, c := range a.made {
				if c.host == host && c.path == path && c.Name == body.Name {
					a.mu.Unlock()
					http.Error(w, `{"message":"already exists"}`, http.StatusConflict)
					return
				}
			}
		}
		a.next++
		c := faultResource{host: host, path: path, ID: fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x500+a.next), Name: body.Name, Type: body.Type}
		if path == "/api/v1/nat-gateways" {
			c.zone, c.natType = body.Zone, body.NatType
		}
		if path == "/api/v1/images" {
			c.Type = provision.ImageTypePrivate // an image the project made is its own
		}
		a.made = append(a.made, c)
		if a.lag > 0 {
			if a.unlisted == nil {
				a.unlisted = map[string]int{}
			}
			a.unlisted[c.ID] = a.lag
		}
		op := fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x900+a.next)
		a.mu.Unlock()
		if faultCollections[path].async {
			// resource_id in dbaas/v1, resourceId in Artifact Registry.
			_, _ = io.WriteString(w, `{"id":"`+op+`","resource_id":"`+c.ID+`","resourceId":"`+c.ID+`","done":false}`)
		} else {
			obj := `{"id":"` + c.ID + `","name":"` + c.Name + `","status":"creating"}`
			if path == "/v2/secret" {
				obj = `{"secret":` + obj + `}` // Secret Manager nests it
			}
			_, _ = io.WriteString(w, obj)
		}
	case path == "/v1/certificate:issue_lenc_cert" && r.Method == http.MethodPost:
		// Let's Encrypt: the certificate is in the list at once, the
		// answer is an operation.
		var body struct {
			Name string `json:"name"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		a.mu.Lock()
		a.next++
		a.made = append(a.made, faultResource{host: host, path: "/v1/certificate", ID: fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x500+a.next), Name: body.Name})
		op := fmt.Sprintf("00000000-0000-4000-8000-%012x", 0x900+a.next)
		a.mu.Unlock()
		_, _ = io.WriteString(w, `{"id":"`+op+`","done":false}`)
	case strings.HasPrefix(path, "/v1/operations/"), strings.HasPrefix(path, "/v1/operation/"),
		strings.HasPrefix(path, "/v2/operations/"), strings.HasPrefix(path, "/v3/operations/"), strings.HasPrefix(path, "/v1/vpcs/operations/"):
		a.mu.Lock()
		done := !a.slow
		a.mu.Unlock()
		_, _ = io.WriteString(w, `{"id":"`+path[strings.LastIndex(path, "/")+1:]+`","done":`+strconv.FormatBool(done)+`}`)
	case r.Method == http.MethodDelete && a.remove(host, path):
		_, _ = io.WriteString(w, `{}`)
	case r.Method == http.MethodGet && a.writeItem(w, host, path):
	default:
		http.Error(w, `{"message":"not found"}`, 404)
	}
}

// item is the resource a GET or DELETE of path names: an item of the
// longest collection the path is under, by its id or name — a name may
// hold "/" (a secret's path, app/db); its index in a.made, -1 for none.
// The caller holds a.mu.
func (a *faultAPI) item(host, path string) int {
	coll := ""
	for c := range faultCollections {
		if strings.HasPrefix(path, c+"/") && len(c) > len(coll) {
			coll = c
		}
	}
	if coll == "" {
		return -1
	}
	ref := strings.TrimPrefix(path, coll+"/")
	for k, c := range a.made {
		if c.host == host && c.path == coll && (c.ID == ref || c.Name == ref) {
			return k
		}
	}
	return -1
}

// remove deletes the resource a DELETE of path names (item). It reports
// whether there was one; a DELETE of what is not there is 404.
func (a *faultAPI) remove(host, path string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	k := a.item(host, path)
	if k < 0 {
		return false
	}
	a.made = append(a.made[:k], a.made[k+1:]...)
	return true
}

// writeItem answers a GET of the resource path names (item) as its create
// did, alive, in one look under a.mu: a DELETE in between cannot leave a
// 200 without a body. It reports false when there is none (the GET is 404).
func (a *faultAPI) writeItem(w http.ResponseWriter, host, path string) bool {
	a.mu.Lock()
	k := a.item(host, path)
	if k < 0 {
		a.mu.Unlock()
		return false
	}
	c := a.made[k]
	status, slow := a.statusLocked(), a.slow
	a.mu.Unlock()
	obj := `{"id":"` + c.ID + `","name":"` + c.Name + `","status":"` + status + `"}`
	if slow {
		// A disk's field, as the list has it (waitDisk, settledDisk).
		obj = `{"id":"` + c.ID + `","name":"` + c.Name + `","status":"` + status + `","state":"creating"}`
	}
	if c.path == "/v2/secret" {
		obj = `{"secret":` + obj + `}` // Secret Manager nests it
	}
	_, _ = io.WriteString(w, obj)
	return true
}

// statusLocked is the status every resource of the world reads with. The
// caller holds a.mu.
func (a *faultAPI) statusLocked() string {
	if a.slow {
		return "CREATING"
	}
	return "RUNNING"
}

// faultAPIRegistry is a registry whose every service, compute included,
// is the fault world a.
func faultAPIRegistry(t *testing.T, a *faultAPI) *Registry {
	t.Helper()
	faultToolsIsolate(t)
	old := httpretry.DefaultBase
	httpretry.DefaultBase = a
	t.Cleanup(func() { httpretry.DefaultBase = old })
	cloud := provision.NewCloudRuAdapter(&http.Client{Transport: a}, "")
	cloud.Backoff = time.Millisecond
	r := New(func(map[string]any) (*engine.Engine, error) {
		var buf bytes.Buffer
		return &engine.Engine{
			Config: config.Config{ProjectID: dbaasProject, KeyID: "k", Secret: "fixture-fault-secret",
				S3: config.S3Config{AccessKey: "fault-access", SecretKey: "fault-secret"}},
			Auth:     staticToken{},
			Cloud:    cloud,
			Printer:  output.NewWithWriter(&buf, output.ModeText, false),
			StateDir: t.TempDir(),
			Timings:  faultToolsTimings(),
		}, nil
	})
	r.SetStateDir(t.TempDir())
	return r
}

// A create whose answer was lost while the list fails too (two faults, out
// of the matrix's one): the answer says the cluster may exist, is billed,
// and where to find it — not a bare error (Qwen review of #212). And so
// when the list is read and the cluster is absent from it.
func TestLostCreate_ListFailedSaysWhereToLook(t *testing.T) {
	failed := func(context.Context) ([]map[string]any, error) { return nil, errors.New("list: timeout") }
	text, isErr := lostCreate(context.Background(), "kafka_create", failed, "Kafka cluster", "evo-k", nil, "kafka_get cluster_id", errors.New("create cluster: lost"))
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil || !isErr {
		t.Fatalf("answer %s err=%v isErr=%v", text, err, isErr)
	}
	if w, _ := m["warning"].(string); !strings.Contains(w, "kafka_list") || !strings.Contains(w, "evo-k") || !strings.Contains(w, "billed") {
		t.Errorf("warning %q: want the name, billed and kafka_list", w)
	}
	// A refusal of the platform is not a lost answer: it is answered as
	// it is, with no warning — and before the list is read.
	notRead := func(context.Context) ([]map[string]any, error) {
		t.Error("the list was read for a create the platform refused")
		return nil, nil
	}
	refused := fmt.Errorf("create cluster: %w", &provision.StatusError{Status: http.StatusConflict})
	if text, isErr := lostCreate(context.Background(), "kafka_create", notRead, "Kafka cluster", "evo-k", nil, "kafka_get cluster_id", refused); !isErr || strings.Contains(text, "warning") {
		t.Errorf("a create the platform refused (409): %s; want the create's error only", text)
	}
	// The answer was lost, the list is read and does not show the
	// resource: the request may have been taken all the same. The answer
	// names the resource and the read, and says to check before any
	// repeat — it does not say nothing was made, and does not send to a
	// repeat (release plan 1.9, «Повтор платного создания после
	// потерянного ответа спрашивает заново», (2); «Риск», conclusion 179,
	// У6).
	absent := func(context.Context) ([]map[string]any, error) { return nil, nil }
	text, isErr = lostCreate(context.Background(), "kafka_create", absent, "Kafka cluster", "evo-k", nil, "kafka_get cluster_id", errors.New("create cluster: lost"))
	m = nil
	if err := json.Unmarshal([]byte(text), &m); err != nil || !isErr {
		t.Fatalf("lost and absent: %s err=%v isErr=%v", text, err, isErr)
	}
	if w, _ := m["warning"].(string); !strings.Contains(w, "kafka_list") || !strings.Contains(w, "evo-k") || !strings.Contains(w, "before any repeat") {
		t.Errorf("lost and absent, warning %q: want the name, kafka_list and the check before any repeat", w)
	}
	if low := strings.ToLower(text); strings.Contains(low, "nothing was created") || strings.Contains(low, "try again") {
		t.Errorf("lost and absent: the answer says nothing was made, or sends to a repeat: %s", text)
	}
}

// A create answered with success but no id is the API's fault: its answer
// says API_ERROR, not USAGE (the caller's arguments were fine).
func TestLostCreate_NoIDIsAPIError(t *testing.T) {
	absent := func(context.Context) ([]map[string]any, error) { return nil, nil }
	text, _ := lostCreate(context.Background(), "snat_create", absent, "SNAT gateway", "evo-n", nil, "snat_list", fmt.Errorf("create SNAT gateway: %w", noID("gateway")))
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil || m["reason"] != "API_ERROR" {
		t.Errorf("reason %v, want API_ERROR: %s", m["reason"], text)
	}
}

// A resource found after a lost create may already have failed: the
// warning says its status, not only "creating" (Qwen review of #218).
func TestLostCreate_FoundSaysItsStatus(t *testing.T) {
	failed := func(context.Context) ([]map[string]any, error) {
		return []map[string]any{{"id": "c-1", "name": "evo-k", "status": "FAILED"}}, nil
	}
	text, isErr := lostCreate(context.Background(), "kafka_create", failed, "Kafka cluster", "evo-k", nil, "kafka_get cluster_id", errors.New("create cluster: lost"))
	if isErr || !strings.Contains(text, "c-1") || !strings.Contains(text, `status \"FAILED\"`) {
		t.Errorf("answer %s: want c-1 and its status FAILED", text)
	}
	// A script that reads status alone must not wait for a failed one to
	// come up (Qwen review of #230).
	var m map[string]any
	if err := json.Unmarshal([]byte(text), &m); err != nil || m["status"] != "failed" {
		t.Errorf("status %v, want failed: %s", m["status"], text)
	}
}

// A backup of the name in the cluster is refused before the consent, with
// its id: a repeat after a lost answer made a second backup (fault matrix,
// process audit 1.2.1).
func TestPgBackupCreate_TakenNameRefusedBeforeConsent(t *testing.T) {
	a := &faultAPI{made: []faultResource{{host: "postgresql.api.cloud.ru", path: "/v1/clusters/" + faultPGCluster + "/backups", ID: "b-7", Name: "nightly"}}}
	r := faultAPIRegistry(t, a)
	for _, confirmed := range []bool{false, true} {
		text, isErr := r.handlers["pg_backup_create"](context.Background(), map[string]any{"cluster_id": faultPGCluster, "name": "nightly", "confirmed": confirmed})
		var m map[string]any
		_ = json.Unmarshal([]byte(text), &m)
		if !isErr || m["reason"] != "USAGE" || m["existing_id"] != "b-7" {
			t.Errorf("confirmed=%v: want USAGE with existing_id b-7: %s", confirmed, text)
		}
	}
	for _, call := range a.callLog() {
		if strings.HasPrefix(call, http.MethodPost) {
			t.Errorf("a create was sent for a taken name: %s", call)
		}
	}
}

// The previews of cert_issue_le and cert_import stay offline (REL-11): the
// check of a taken name is the confirmed call's, so a call without consent
// makes no request at all (Qwen review of #239). dns_record_create looks its
// zone up before the question since W6.
func TestNameCheck_OfflinePreviewsMakeNoRequest(t *testing.T) {
	for tool, args := range map[string]map[string]any{
		"cert_issue_le": {"name": "evo-le", "dns_names": []any{"www.example.com"}},
		"cert_import":   {"name": "evo-crt", "server_certificate": "Y2VydA==", "private_key": "a2V5"},
	} {
		a := &faultAPI{}
		r := faultAPIRegistry(t, a)
		text, _ := r.handlers[tool](context.Background(), args)
		if !strings.Contains(text, "confirmation_required") {
			t.Errorf("%s: no preview: %s", tool, text)
		}
		if calls := a.callLog(); len(calls) > 0 {
			t.Errorf("%s: the preview reached the cloud: %v", tool, calls)
		}
	}
}

// The world reads and deletes what a GET or a DELETE names and lists
// objects by prefix, as the stack tests that run stack_apply and
// stack_destroy on real handlers need (G13-14), and a planned delete (W4)
// that reads before it deletes: a delete that removed nothing answers 404,
// which is «already deleted» since D26 and would pass as silently as a
// removal.
func TestFaultAPI_DeletesWhatItKeeps(t *testing.T) {
	const sm, vpc = "secretmanager.api.cloud.ru", "vpc.api.cloud.ru"
	routes := "/v1/vpcs/" + faultVPC + "/routes/static"
	a := &faultAPI{made: []faultResource{
		{host: sm, path: "/v2/secret", ID: "s-1", Name: "app/db"},
		{host: vpc, path: "/v1/vpcs", ID: faultVPC, Name: "net"},
		{host: vpc, path: routes, ID: "r-1", Name: "198.51.100.0/24"},
		{host: faultS3Host, path: "bucket", ID: "b", Name: "b"},
		{host: faultS3Host, path: "object b", ID: "logs/a", Name: "logs/a"},
		{host: faultS3Host, path: "object b", ID: "x", Name: "x"},
	}}
	c := &http.Client{Transport: a}
	do := func(method, url string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, url, nil)
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	kept := func() []string {
		a.mu.Lock()
		defer a.mu.Unlock()
		var out []string
		for _, r := range a.made {
			out = append(out, r.ID)
		}
		return out
	}

	// A delete is planned (W4): it reads the resource, the confirmed call
	// too, before it deletes it — the world answers it as made.
	if code, body := do(http.MethodGet, "https://"+sm+"/v2/secret/app/db"); code != 200 ||
		!strings.Contains(body, `"secret":{"id":"s-1","name":"app/db","status":"RUNNING"}`) {
		t.Errorf("GET of the secret app/db: %d %s", code, body)
	}
	if code, body := do(http.MethodGet, "https://"+vpc+routes+"/r-1"); code != 200 || !strings.Contains(body, `"id":"r-1"`) {
		t.Errorf("GET of the route r-1: %d %s", code, body)
	}
	if code, _ := do(http.MethodGet, "https://"+vpc+routes+"/r-none"); code != http.StatusNotFound {
		t.Errorf("GET of a route that is not there: %d, want 404", code)
	}
	if code, body := do(http.MethodGet, "https://"+faultS3Host+"/b?list-type=2&prefix=logs/"); code != 200 ||
		!strings.Contains(body, "<Key>logs/a</Key>") || strings.Contains(body, "<Key>x</Key>") {
		t.Errorf("list by prefix logs/: %d %s", code, body)
	}
	for _, d := range []struct{ url, gone string }{
		{"https://" + sm + "/v2/secret/app/db", "s-1"}, // by name, with a folder
		{"https://" + vpc + routes + "/r-1", "r-1"},    // the longest collection, not /v1/vpcs
		{"https://" + faultS3Host + "/b/logs/a", "logs/a"},
	} {
		if code, body := do(http.MethodDelete, d.url); code >= 300 {
			t.Errorf("DELETE %s: %d %s", d.url, code, body)
		}
		if slices.Contains(kept(), d.gone) {
			t.Errorf("DELETE %s left %s: %v", d.url, d.gone, kept())
		}
	}
	if code, _ := do(http.MethodDelete, "https://"+sm+"/v2/secret/app/db"); code != http.StatusNotFound {
		t.Errorf("a second DELETE of the secret: %d, want 404", code)
	}
	if code, _ := do(http.MethodGet, "https://"+sm+"/v2/secret/app/db"); code != http.StatusNotFound {
		t.Errorf("GET of the secret deleted: %d, want 404", code)
	}
	if code, _ := do(http.MethodDelete, "https://"+faultS3Host+"/b/logs/a"); code != http.StatusNoContent {
		t.Errorf("a second DELETE of the object: %d, want 204 as S3 answers", code)
	}
	if code, _ := do(http.MethodDelete, "https://"+faultS3Host+"/nobucket/x"); code != http.StatusNotFound {
		t.Errorf("DELETE of an object in a bucket that is not there: %d, want 404 NoSuchBucket", code)
	}
	if got := kept(); !slices.Equal(got, []string{faultVPC, "b", "x"}) {
		t.Errorf("kept %v, want the VPC, the bucket and x", got)
	}
}

// A checklist/preview GET can deliver valid JSON before its HTTP body ends.
// Exercise the confirmed entry points: only a complete name check permits
// the write. A cut after a POST belongs to recovery, never another POST.
func TestCreatesRequireCompleteServiceResponses(t *testing.T) {
	lists := map[string]string{
		"vpc_create": "/v1/vpcs", "lb_create": "/v2/networkLoadBalancers",
		"tg_create": "/v2/targetGroups", "k8s_create": "/v3/clusters",
		"dns_zone_create": "/v1/publicZones", "ar_create": "/v1/registries",
		"cert_issue_le": "/v1/certificate", "cert_import": "/v1/certificate",
		"dns_record_create": "/v1/publicRecordsSole", "k8s_add_nodepool": "/v3/nodePools",
		"vpc_route_create": "/v1/vpcs/" + faultVPC + "/routes/static",
		"secret_create":    "/v2/secret", "pg_backup_create": "/v1/clusters/" + faultPGCluster + "/backups",
	}
	for _, c := range faultMatrixCases {
		path, ok := lists[c.tool]
		if !ok {
			continue
		}
		delete(lists, c.tool)
		endings := []string{"complete", "incomplete list"}
		// DBaaS has its own page-shape controls. Certificates and secrets
		// have no cursor on their name-list endpoints.
		paged := c.tool != "cert_issue_le" && c.tool != "cert_import" && c.tool != "secret_create" && c.tool != "pg_backup_create"
		if c.tool != "pg_backup_create" {
			endings = append(endings, "204", "empty body", "null root", "null collection", "wrong collection type", "null entry", "missing name", "missing ID", "omitted collection", "null cursor", "wrong cursor type")
		}
		if paged {
			endings = append(endings, "late 404", "repeated objects")
		} else if c.tool != "pg_backup_create" {
			endings = append(endings, "unexpected continuation")
		}
		if c.tool == "dns_record_create" {
			endings = append(endings, "missing record type")
		}
		if c.tool == "vpc_create" {
			endings = append(endings, "incomplete create and recovery", "definite refusal")
		}
		for _, ending := range endings {
			t.Run(c.tool+"/"+ending, func(t *testing.T) {
				w, r, _ := c.world(t, func() {})
				base := w.(*faultAPI)
				posts, reads := 0, 0
				httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
					post := req.Method == http.MethodPost
					if post {
						posts++
					}
					if post && ending == "definite refusal" {
						// Only the diagnostic was lost; the service refused the POST.
						return &http.Response{StatusCode: 403, ContentLength: 7,
							Body: io.NopCloser(strings.NewReader("{}")), Header: http.Header{}, Request: req}, nil
					}
					resp, err := base.RoundTrip(req)
					if err != nil {
						return nil, err
					}
					list := req.Method == http.MethodGet && req.URL.Path == path
					if list {
						reads++
						page := faultCollections[path].field
						cursor := "nextPageToken"
						if c.tool == "lb_create" || c.tool == "tg_create" {
							cursor = "next_page_token"
						}
						body := ""
						switch ending {
						case "204":
							resp.StatusCode = http.StatusNoContent
						case "empty body":
							body = " "
						case "null root":
							body = "null"
						case "null collection":
							body = fmt.Sprintf(`{%q:null}`, page)
						case "wrong collection type":
							body = fmt.Sprintf(`{%q:{}}`, page)
						case "null entry":
							body = fmt.Sprintf(`{%q:[null]}`, page)
						case "missing name":
							body = fmt.Sprintf(`{%q:[{"id":"earlier"}]}`, page)
						case "missing record type":
							body = fmt.Sprintf(`{%q:[{"name":"www"}]}`, page)
						case "missing ID":
							body = fmt.Sprintf(`{%q:[{"name":"taken","path":"taken","type":"a","subnet":"192.0.2.0/24"}]}`, page)
						case "omitted collection":
							body = "{}"
						case "null cursor":
							body = fmt.Sprintf(`{%q:[],%q:null}`, page, cursor)
						case "unexpected continuation":
							body = fmt.Sprintf(`{%q:[],%q:"more"}`, page, cursor)
						case "wrong cursor type":
							body = fmt.Sprintf(`{%q:[],%q:5}`, page, cursor)
						case "repeated objects":
							if reads < 2 {
								body = fmt.Sprintf(`{%q:[{"id":"old","name":"other"}],%q:"first-token"}`, page, cursor)
							} else {
								body = fmt.Sprintf(`{%q:[{"id":"old","name":"other"}],%q:"second-token"}`, page, cursor)
							}
						case "late 404":
							if reads == 1 {
								body = fmt.Sprintf(`{%q:[{"id":"old","name":"other"}],%q:"more"}`, page, cursor)
							} else {
								resp.StatusCode, body = http.StatusNotFound, `{"message":"not found"}`
							}
						}
						if body != "" {
							resp.Body.Close()
							resp.Body = io.NopCloser(strings.NewReader(body))
							resp.ContentLength = int64(len(body))
						}
					}
					if (list && ending == "incomplete list") || (posts > 0 && ending == "incomplete create and recovery" && (list || post)) {
						// The fixture body fits in memory. A larger declared size
						// leaves the JSON untouched but invalidates the response.
						resp.ContentLength = 1 << 22
					}
					return resp, nil
				})
				text, failed := testToolHandler(r, c.tool)(context.Background(), c.args)
				var answer struct{ Reason, Warning string }
				if err := json.Unmarshal([]byte(text), &answer); err != nil || reads == 0 {
					t.Fatalf("reads=%d, result=%s", reads, text)
				}
				made := len(base.billed())
				if c.tool == "ar_create" && ending == "repeated objects" {
					// Artifact legitimately ends on a repeated last page with a fresh token.
					if failed || posts != 1 || made != 1 {
						t.Fatalf("POST=%d, created=%d: %s", posts, made, text)
					}
					return
				}
				if c.tool == "vpc_route_create" && ending == "missing ID" {
					if !failed || answer.Reason != "API_ERROR" || posts != 0 || made != 0 {
						t.Fatalf("unidentified route: POST=%d, created=%d: %s", posts, made, text)
					}
					return
				}
				switch ending {
				case "complete", "omitted collection", "missing ID":
					// A known, different name remains different even without an ID.
					if failed || posts != 1 || made != 1 {
						t.Fatalf("POST=%d, created=%d: %s", posts, made, text)
					}
				case "incomplete create and recovery":
					if !failed || answer.Reason != "API_ERROR" || answer.Warning == "" || posts != 1 || made != 1 || reads != 2 {
						t.Fatalf("POST=%d, created=%d, reads=%d: %s", posts, made, reads, text)
					}
				case "definite refusal":
					if !failed || answer.Reason != "API_ERROR" || answer.Warning != "" || posts != 1 || made != 0 || reads != 1 {
						t.Fatalf("POST=%d, created=%d, reads=%d: %s", posts, made, reads, text)
					}
				default:
					if !failed || answer.Reason != "API_ERROR" || posts != 0 || made != 0 {
						t.Fatalf("POST=%d, created=%d: %s", posts, made, text)
					}
				}
			})
		}
	}
	if len(lists) != 0 {
		t.Fatal("missing confirmed tool cases", lists)
	}
}

// A matching zone on page one does not establish ownership until the whole
// project list, including the ID of every zone, has been read.
func TestProjectBound_IncompleteDNSListRefusesConfirmedDelete(t *testing.T) {
	stackHome(t)
	for _, last := range []string{`{"zones":[{}]}`, `{"zones":[{"id":false}]}`, `{"zones":null}`} {
		t.Run(last, func(t *testing.T) {
			world := &ownerFake{}
			r := ownerRegistry(t, world, true, ownProject)
			reads, writes := 0, 0
			httpretry.DefaultBase = roundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.Method != http.MethodGet {
					writes++
				}
				if req.Method == http.MethodGet && req.URL.Path == "/v1/publicZones" {
					reads++
					body := last
					if reads == 1 {
						body = fmt.Sprintf(`{"zones":[{"id":%q}],"nextPageToken":"next"}`, zoneMine)
					}
					rec := httptest.NewRecorder()
					fmt.Fprint(rec, body)
					return rec.Result(), nil
				}
				return world.RoundTrip(req)
			})
			answer, text, failed := callOwned(t, r, "dns_zone_delete", map[string]any{"id": zoneMine}, true)
			if !failed || answer["reason"] != "API_ERROR" || reads != 2 || writes != 0 || strings.Contains(text, ownProject) {
				t.Fatalf("reads=%d writes=%d answer=%s", reads, writes, text)
			}
		})
	}
}
