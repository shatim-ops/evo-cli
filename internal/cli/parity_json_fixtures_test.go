// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/deploy"
	"github.com/shatim-ops/evo-cli/internal/deployplan"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/vmstage"
)

// The fake world of TestParity_JSONEqualsTool: the world of the previews
// (withParityWorld) plus what the answers read and write beyond them — one
// fixture per API host, answering every call of the tools with a command
// with the least that makes the call succeed. Every ID is fake
// (00000000-…), every address in 192.0.2.0/24 or 203.0.113.0/24, every
// domain example.com.

// jsonOp is an async operation that is already done, as every API of the
// fake answers a create or a delete.
const jsonOp = `{"id":"` + parityVM + `","resource_id":"` + parityVM + `","resourceId":"` + parityVM + `","done":true}`

// The allocation available for new VMs is distinct from parityRecordedFIP.
const parityFreeIP = "203.0.113.11"

// jsonFake is the state the answers change: a VM deleted is gone after, a
// floating IP attached is in use.
type jsonFake struct {
	mu     sync.Mutex
	vmGone bool
	// vmStarted: the stopped VM (parityStoppedVM) took a power_on.
	vmStarted bool
	// vmStopped: the running VM (parityRunningVM) took a power_off.
	vmStopped bool
	// vmRebooting: the reads of parityRunningVM that still show the reboot
	// it took.
	vmRebooting int
	// vmResized: parityResizeVM took the change to lowcost10-4-8.
	vmResized          bool
	k8sClusterUpgraded bool
	k8sPoolUpgraded    bool
	releasedFIPs       map[string]bool // a successful DELETE makes the GET for that ID return 404
	fipBound           bool            // the floating IP was attached to the VM
	writes             []string        // every request that is not a read, with its body
}

func (f *jsonFake) reset() {
	f.mu.Lock()
	f.vmGone, f.vmStarted, f.vmStopped, f.fipBound, f.writes = false, false, false, false, nil
	f.vmRebooting, f.vmResized, f.k8sClusterUpgraded, f.k8sPoolUpgraded, f.releasedFIPs = 0, false, false, false, nil
	f.mu.Unlock()
}

// takeWrites returns the writes since the last reset, sorted: calls made in
// parallel come in any order.
func (f *jsonFake) takeWrites() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := append([]string(nil), f.writes...)
	sort.Strings(out)
	return out
}

// Only the random description of a floating IP create identifies this
// execution. Keep it in the recorded request and normalize it just when
// comparing two independently confirmed executions of the same intent.
const fipCreateWrite = "POST compute.api.cloud.ru/api/v1/floating-ips?"

var fipReceiptValue = regexp.MustCompile(`^evo-fip-[A-Z2-7]{26}$`)

func sameFIPReceipt(write string) string {
	if !strings.HasPrefix(write, fipCreateWrite) {
		return write
	}
	target, body, ok := strings.Cut(strings.TrimPrefix(write, fipCreateWrite), " ")
	var request struct {
		Description string `json:"description"`
	}
	if !ok || json.Unmarshal([]byte(body), &request) != nil || !fipReceiptValue.MatchString(request.Description) {
		return write
	}
	// The actual POST encodes a flat struct. Leave ambiguous bodies intact.
	field := `"description":"` + request.Description + `"`
	if strings.Count(body, field) != 1 {
		return write
	}
	return fipCreateWrite + target + " " + strings.Replace(body, field, `"description":"<FIP create receipt>"`, 1)
}

const vmCreateWrite = "POST compute.api.cloud.ru/api/v1.1/vms?"

var vmCreateMarker = regexp.MustCompile(`^evo-vm-[A-Z2-7]{26}$`)

// Each independent provision request must send its own valid marker.
// Compare all other bytes of the URL and body, including nested metadata.
type provisionMarkers map[string]bool

func (seen provisionMarkers) comparableWrite(t *testing.T, tool, write string) string {
	t.Helper()
	if (tool != "provision" && tool != "deploy_apply" && tool != "deploy") || !strings.HasPrefix(write, vmCreateWrite) {
		return sameFIPReceipt(write)
	}
	query, body, _ := strings.Cut(strings.TrimPrefix(write, vmCreateWrite), " ")
	var requests []struct {
		Description string `json:"description"`
	}
	if err := json.Unmarshal([]byte(body), &requests); err != nil || len(requests) != 1 || !vmCreateMarker.MatchString(requests[0].Description) {
		t.Fatal("VM create must send one spec with a valid creation marker")
	}
	marker := requests[0].Description
	if seen[marker] {
		t.Fatal("independent VM creates reused a creation marker")
	}
	seen[marker] = true
	field := `"description":"` + marker + `"`
	if strings.Count(body, field) != 1 {
		t.Fatal("ambiguous VM creation marker in the request")
	}
	return vmCreateWrite + query + " " + strings.Replace(body, field, `"description":"<VM create marker>"`, 1)
}

func TestSameFIPReceipt_OnlyGeneratedDescription(t *testing.T) {
	const first = "evo-fip-ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	const second = "evo-fip-BCDEFGHIJKLMNOPQRSTUVWXYZA"
	write := fipCreateWrite + ` {"name":"address","description":"` + first + `","interface_id":"nic-a"}`
	if sameFIPReceipt(write) != sameFIPReceipt(strings.Replace(write, first, second, 1)) {
		t.Fatal("two receipts of the same requested change compare differently")
	}
	for _, changed := range []string{
		strings.Replace(write, "nic-a", "nic-b", 1),
		strings.Replace(write, "address", "another", 1),
		strings.Replace(write, first, "operator description", 1),
		strings.Replace(write, first, first+"-extra", 1),
		strings.Replace(write, "?", "?project_id=other", 1),
	} {
		if sameFIPReceipt(write) == sameFIPReceipt(changed) {
			t.Fatalf("lost a change to the request: %s", changed)
		}
	}
	for _, other := range []string{
		strings.Replace(write, "POST ", "PUT ", 1),
		strings.Replace(write, "floating-ips?", "security-groups?", 1),
		strings.Replace(write, `"description":`, `"name_of_other_field":`, 1),
		fipCreateWrite + ` {"nested":{"description":"` + first + `"}}`,
	} {
		if sameFIPReceipt(other) != other {
			t.Fatalf("normalized outside the receipt field: %s", other)
		}
	}
}

// record notes a write: method, URL and body (put back for the fixture).
func (f *jsonFake) record(r *http.Request) {
	if r.Method == http.MethodGet || r.Method == http.MethodHead {
		return
	}
	var body []byte
	if r.Body != nil {
		body, _ = io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
	}
	f.mu.Lock()
	f.writes = append(f.writes, r.Method+" "+r.URL.Host+r.URL.Path+"?"+r.URL.RawQuery+" "+string(body))
	f.mu.Unlock()
}

func (f *jsonFake) gone() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.vmGone
}

// answer is the fixture of request r, nil for parityRT to answer.
func (f *jsonFake) answer(r *http.Request) *http.Response {
	w := httptest.NewRecorder()
	get := r.Method == http.MethodGet
	write := func(body string) *http.Response {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, body)
		return w.Result()
	}
	p := r.URL.Path
	if r.Method == http.MethodPost && strings.HasPrefix(r.Header.Get("Content-Type"), "application/x-www-form-urlencoded") {
		// The OIDC token of a kubeconfig (k8s kubectl, apply, helm).
		return write(`{"access_token":"fake-kube-token"}`)
	}
	switch r.URL.Host {
	case "compute.api.cloud.ru":
		fipID := strings.TrimPrefix(p, "/api/v1/floating-ips/")
		knownFIP := fipID == parityVM || fipID == parityRecordedFIP
		switch {
		case p == "/api/v1/vms/"+parityVM && get && !f.gone():
			// The VM of parityVM with its primary interface, ready: the
			// floating IP of provision and deploy goes there.
			return write(`{"id":"` + parityVM + `","name":"web","state":"running","flavor":{"id":"` + pvFlavor + `","name":"gen-2-4"},"interfaces":[{"id":"` + parityNIC +
				`","name":"eth0","type":"regular","ip_address":"192.0.2.5","primary":true,"state":"created"}]}`)
		case p == "/api/v1/vms/"+parityStoppedVM && get:
			// Stopped until a power command starts it; the world ends the
			// transition at once.
			f.mu.Lock()
			state := "stopped"
			if f.vmStarted {
				state = "running"
			}
			f.mu.Unlock()
			return write(stoppedVMJSON(state))
		case p == "/api/v1/vms/"+parityStoppedVM+"/set-power" && r.Method == http.MethodPost:
			f.mu.Lock()
			f.vmStarted = true
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return w.Result()
		case p == "/api/v1/vms/"+parityRunningVM && get:
			// Running until a power command stops it; the world ends the
			// transition at once.
			f.mu.Lock()
			state := "running"
			switch {
			case f.vmStopped:
				state = "stopped"
			case f.vmRebooting > 0:
				// A reboot is seen for two reads, then over: the call
				// sees the transition (vm_reboot answers rebooted).
				f.vmRebooting--
				state = "rebooting"
			}
			f.mu.Unlock()
			return write(runningVMJSON(state))
		case p == "/api/v1/vms/"+parityRunningVM+"/set-power" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			f.mu.Lock()
			if strings.Contains(string(body), `"reboot"`) {
				f.vmRebooting = 2
			} else {
				f.vmStopped = true
			}
			f.mu.Unlock()
			w.WriteHeader(http.StatusNoContent)
			return w.Result()
		case p == "/api/v1/vms/"+parityResizeVM && get:
			// On its flavor until a change takes it to the other one; the
			// world ends the change at once.
			f.mu.Lock()
			flavor := "lowcost10-2-4"
			if f.vmResized {
				flavor = "lowcost10-4-8"
			}
			f.mu.Unlock()
			return write(resizeVMJSON("running", flavor))
		case p == "/api/v1/vms/"+parityResizeVM && r.Method == http.MethodPut:
			f.mu.Lock()
			f.vmResized = true
			f.mu.Unlock()
			return write(resizeVMJSON("updating", "lowcost10-4-8"))
		case p == "/api/v1/vms/"+parityVM && r.Method == http.MethodDelete:
			f.mu.Lock()
			f.vmGone = true
			f.mu.Unlock()
			return write(`{}`)
		case p == "/api/v1/vms/"+parityVM && get && f.gone():
			w.WriteHeader(404)
			return write(`{"message":"not found"}`)
		case p == "/api/v1.1/vms" && r.Method == http.MethodPost:
			return write(`[{"id":"` + parityVM + `","name":"web","state":"running"}]`)
		case p == "/api/v1/images" && r.Method == http.MethodPost:
			return write(`{"id":"` + parityVM + `","name":"golden"}`)
		case p == "/api/v1/floating-ips" && r.Method == http.MethodPost:
			var req struct {
				InterfaceID string `json:"interface_id"`
			}
			if r.Body != nil {
				body, _ := io.ReadAll(r.Body)
				_ = json.Unmarshal(body, &req)
			}
			f.mu.Lock()
			delete(f.releasedFIPs, parityVM)
			if req.InterfaceID != "" {
				f.fipBound = true
			}
			f.mu.Unlock()
			if req.InterfaceID != "" {
				return write(`{"id":"` + parityVM + `","ip_address":"` + parityFreeIP + `","state":"in_use","vm":{"id":"` + parityVM + `"},"interface":{"id":"` + req.InterfaceID + `"}}`)
			}
			return write(`{"id":"` + parityVM + `","ip_address":"` + parityFreeIP + `","state":"available"}`)
		case p == "/api/v1/floating-ips/"+parityVM && r.Method == http.MethodPut:
			f.mu.Lock()
			f.fipBound = true
			f.mu.Unlock()
			return write(`{"id":"` + parityVM + `","ip_address":"` + parityFreeIP + `","state":"in_use","vm":{"id":"` + parityVM + `"},"interface":{"id":"` + parityNIC + `"}}`)
		case knownFIP && r.Method == http.MethodDelete:
			f.mu.Lock()
			if f.releasedFIPs == nil {
				f.releasedFIPs = make(map[string]bool)
			}
			f.releasedFIPs[fipID] = true
			f.mu.Unlock()
			return write(`{}`)
		case knownFIP && get:
			f.mu.Lock()
			bound, released := f.fipBound, f.releasedFIPs[fipID]
			f.mu.Unlock()
			if released {
				w.WriteHeader(http.StatusNotFound)
				return write(`{"message":"floating IP not found"}`)
			}
			if fipID == parityRecordedFIP {
				return write(`{"id":"` + fipID + `","name":"fip-` + parityVM + `","ip_address":"203.0.113.10","state":"in_use","vm":{"id":"` + parityVM + `"}}`)
			}
			if bound {
				return write(`{"id":"` + fipID + `","ip_address":"` + parityFreeIP + `","state":"in_use","vm":{"id":"` + parityVM + `"}}`)
			}
			return write(`{"id":"` + fipID + `","ip_address":"` + parityFreeIP + `","state":"available"}`)
		case strings.HasPrefix(p, "/api/v1/security-groups/") && strings.HasSuffix(p, "/rules") && r.Method == http.MethodPost:
			return write(`{"id":"` + parityVM + `","direction":"ingress","ip_protocol":"tcp","state":"created"}`)
		}
	case "s3.cloud.ru":
		return s3Parity(r)
	case "dns.api.cloud.ru":
		switch {
		case p == "/v1/publicZones" && get:
			return write(`{"zones":[{"id":"` + parityVM + `","name":"example","domain":"example.com.","state":"ok"}]}`)
		case p == "/v1/publicZones/"+parityVM && get:
			return write(`{"id":"` + parityVM + `","name":"example","domain":"example.com.","state":"ok"}`)
		case strings.HasSuffix(p, "RecordsSole") && get:
			return write(`{"records":[{"id":"` + parityVM + `","name":"api","type":"A","ttl":300,"values":["192.0.2.20"]}]}`)
		case strings.Contains(p, "RecordsSole/") && get:
			return write(`{"id":"` + parityVM + `","name":"www","type":"A","values":["192.0.2.10"]}`)
		case strings.HasPrefix(p, "/v1/operations/") || !get:
			return write(jsonOp)
		}
	case "mk8s.api.cloud.ru":
		switch {
		case p == "/v3/clusters" && get:
			return write(`{"clusters":[{"id":"` + addonClusterID + `","name":"k8s-old","state":"READY","kubeVersion":"v1.31.4"}]}`)
		case p == "/v3/clusters/"+addonClusterID && get:
			f.mu.Lock()
			upgraded := f.k8sClusterUpgraded
			f.mu.Unlock()
			if upgraded {
				return write(`{"id":"` + addonClusterID + `","name":"k8s-dev","status":"OBJECT_STATUS_RUNNING","version":"v1.32.1","projectId":"` + pvProject + `","controlPlane":{"version":"v1.32.1"},"versionUpgrade":{"upgradeAvailable":false,"availableVersions":[]}}`)
			}
		case p == "/v3/clusters/"+addonClusterID+":upgrade" && r.Method == http.MethodPost:
			f.mu.Lock()
			f.k8sClusterUpgraded = true
			f.mu.Unlock()
			return write(`{"id":"` + addonClusterID + `","resourceId":"` + addonClusterID + `","done":true}`)
		case p == "/v3/operations/"+addonClusterID && get:
			return write(`{"id":"` + addonClusterID + `","resourceId":"` + addonClusterID + `","done":true}`)
		case p == "/v3/nodePools/"+parityVM && get:
			f.mu.Lock()
			upgraded := f.k8sPoolUpgraded
			f.mu.Unlock()
			if upgraded {
				return write(strings.Replace(addonNodePool, `"version":"v1.31.4"`, `"version":"v1.32.1"`, 1))
			}
		case p == "/v3/nodePools/"+parityVM+":upgrade" && r.Method == http.MethodPost:
			f.mu.Lock()
			f.k8sPoolUpgraded = true
			f.mu.Unlock()
			return write(jsonOp)
		case strings.HasSuffix(p, ":getKubeConfig"):
			kc := "apiVersion: v1\nkind: Config\nclusters:\n- name: c\n  cluster:\n    server: https://192.0.2.1:6443\ncontexts:\n- name: c\n  context:\n    cluster: c\n    user: u\ncurrent-context: c\nusers:\n- name: u\n  user:\n    token: fake\n"
			return write(`{"config":"` + base64.StdEncoding.EncodeToString([]byte(kc)) + `"}`)
		case strings.HasPrefix(p, "/v3/operations/") || !get:
			return write(jsonOp)
		}
	case "postgresql.api.cloud.ru", "kafka.api.cloud.ru", "redis.api.cloud.ru":
		switch {
		case strings.HasSuffix(p, "/databases") && get:
			return write(`{"databases":[{"name":"old"}]}`)
		case strings.HasSuffix(p, "/users") && get:
			return write(`{"users":[{"name":"old"}]}`)
		case strings.HasSuffix(p, "/backups") && get:
			return write(`{"backups":[]}`)
		// A database and a user of PostgreSQL are made and deleted with no
		// operation: the create answers the resource (Database, User), the
		// delete an empty object (openapi-postgresql).
		case r.URL.Host == "postgresql.api.cloud.ru" && r.Method == http.MethodPost && strings.HasSuffix(p, "/databases"):
			return write(`{"name":"app","owner":"app"}`)
		case r.URL.Host == "postgresql.api.cloud.ru" && r.Method == http.MethodPost && strings.HasSuffix(p, "/users"):
			return write(`{"name":"app"}`)
		case r.URL.Host == "postgresql.api.cloud.ru" && r.Method == http.MethodDelete &&
			(strings.Contains(p, "/databases/") || strings.Contains(p, "/users/")):
			return write(`{}`)
		case strings.HasPrefix(p, "/v1/operations/") || !get:
			return write(jsonOp)
		}
	case "vpc.api.cloud.ru", "ar.api.cloud.ru", "containers.api.cloud.ru", "nlb.api.cloud.ru":
		if strings.Contains(p, "/operations/") || !get {
			return write(jsonOp)
		}
	case "secretmanager.api.cloud.ru":
		if p == "/v2/secret" && r.Method == http.MethodPost {
			return write(`{"secret":{"id":"` + parityVM + `","path":"app/db"}}`)
		}
	case "certificatemanager.api.cloud.ru":
		switch {
		case p == "/v1/certificate" && r.Method == http.MethodPost:
			return write(`{"id":"` + parityVM + `","name":"byo"}`)
		case p == "/v1/certificate:issue_lenc_cert":
			return write(`{"id":"` + parityVM + `","done":false}`)
		}
	}
	return nil
}

// s3Parity is Object Storage with one bucket, bucket-web, holding k.txt.
func s3Parity(r *http.Request) *http.Response {
	w := httptest.NewRecorder()
	xml := func(body string) *http.Response {
		w.Header().Set("Content-Type", "application/xml")
		_, _ = io.WriteString(w, `<?xml version="1.0" encoding="UTF-8"?>`+body)
		return w.Result()
	}
	const created = "2026-10-20T10:00:00.000Z"
	switch p := strings.Trim(r.URL.Path, "/"); {
	case r.Method == http.MethodGet && p == "":
		return xml(`<ListAllMyBucketsResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Owner><ID>o</ID></Owner><Buckets>` +
			`<Bucket><Name>bucket-web</Name><CreationDate>` + created + `</CreationDate></Bucket>` +
			`<Bucket><Name>bucket-empty</Name><CreationDate>` + created + `</CreationDate></Bucket></Buckets></ListAllMyBucketsResult>`)
	case r.Method == http.MethodGet && p == "bucket-empty":
		// The bucket s3_bucket_delete deletes: S3 deletes only an empty one
		// (W6), and the plan refuses a bucket with objects before the
		// question.
		return xml(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>bucket-empty</Name><Prefix></Prefix><KeyCount>0</KeyCount>` +
			`<MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated></ListBucketResult>`)
	case r.Method == http.MethodGet && p == "bucket-web":
		return xml(`<ListBucketResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>bucket-web</Name><Prefix></Prefix><KeyCount>1</KeyCount>` +
			`<MaxKeys>1000</MaxKeys><IsTruncated>false</IsTruncated><Contents><Key>k.txt</Key><LastModified>` + created + `</LastModified>` +
			`<ETag>"5d41402abc4b2a76b9719d911017c592"</ETag><Size>5</Size><StorageClass>STANDARD</StorageClass></Contents></ListBucketResult>`)
	case (r.Method == http.MethodGet || r.Method == http.MethodHead) && p == "bucket-web/k.txt":
		w.Header().Set("Content-Type", "text/plain")
		w.Header().Set("Content-Length", "5")
		w.Header().Set("ETag", `"5d41402abc4b2a76b9719d911017c592"`)
		w.Header().Set("Last-Modified", "Tue, 20 Oct 2026 10:00:00 GMT")
		if r.Method == http.MethodGet {
			_, _ = io.WriteString(w, "hello")
		}
		return w.Result()
	case r.Method == http.MethodPut:
		w.Header().Set("ETag", `"5d41402abc4b2a76b9719d911017c592"`)
		return w.Result()
	case r.Method == http.MethodDelete:
		w.WriteHeader(http.StatusNoContent)
		return w.Result()
	}
	w.WriteHeader(404)
	return xml(`<Error><Code>NoSuchKey</Code><Message>no such path</Message></Error>`)
}

// jsonCloud is the compute fake of the previews with what the answers
// need: a free floating IP to attach, the security group web, and the VM
// gone after its deletion.
type jsonCloud struct {
	parityCloud
	fake *jsonFake
}

func (c jsonCloud) ListVMsInProject(ctx context.Context, project string) ([]*provision.VM, error) {
	if c.fake.gone() {
		return nil, nil
	}
	return c.parityCloud.ListVMsInProject(ctx, project)
}

func (c jsonCloud) ListSecurityGroups(ctx context.Context, project string) ([]*provision.SecurityGroup, error) {
	groups, err := c.parityCloud.ListSecurityGroups(ctx, project)
	return append(groups, &provision.SecurityGroup{ID: parityVM, Name: "web", AvailabilityZoneID: pvZone, AvailabilityZoneName: "ru.AZ-1"}), err
}

func (jsonCloud) ListFloatingIPs(context.Context, string) ([]*provision.FloatingIP, error) {
	return []*provision.FloatingIP{{ID: parityVM, IPAddress: parityFreeIP, State: "available"}}, nil
}

// parityDeployer is the SSH of the VM: every command succeeds, the log is
// one line.
type parityDeployer struct{}

func (parityDeployer) Connect(context.Context, string, int, string, []byte, string) error { return nil }
func (parityDeployer) HostKeyFingerprint() string                                         { return "SHA256:fake" }
func (parityDeployer) Upload(context.Context, []deploy.FileEntry) error                   { return nil }
func (parityDeployer) Exec(context.Context, string) (string, error)                       { return "", nil }
func (parityDeployer) ExecStream(_ context.Context, _ string, stdout, _ io.Writer) error {
	_, err := io.WriteString(stdout, "web-1  | ready\n")
	return err
}
func (parityDeployer) Close() error { return nil }

// parityStages are the inputs the stages of parityDeployer last ran for.
var parityStages sync.Map

// Start and Read: a stage of the VM (vmstage) is done at once, as every
// command of this VM succeeds.
func (parityDeployer) Start(_ context.Context, name, input, _ string) (bool, error) {
	parityStages.Store(name, input)
	return true, nil
}
func (parityDeployer) Read(_ context.Context, name string) (vmstage.Stage, error) {
	input, ok := parityStages.Load(name)
	if !ok {
		return vmstage.Stage{State: "none"}, nil
	}
	return vmstage.Stage{State: "done", Input: input.(string), LogTail: "web-1  | ready"}, nil
}

// withJSONWorld is withParityWorld with the fixtures of the answers, the
// keys of Object Storage and the billing agreement, kubectl and helm that
// print a line; SSH, the health checks of deploy and the waits are
// withParityWorld's.
func withJSONWorld(t *testing.T) (parityWorld, *jsonFake) {
	t.Helper()
	w := withParityWorld(t)
	fake := &jsonFake{}
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		fake.record(r)
		return fake.answer(r), nil
	}
	t.Setenv("CLOUDRU_S3_ACCESS_KEY", "parity-access")
	t.Setenv("CLOUDRU_S3_SECRET_KEY", "parity-secret")
	t.Setenv("CLOUDRU_AGREEMENT_ID", parityVM)
	// kubectl and helm get a kubeconfig whose token evo mints from the key.
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")
	putFakeKube(t, "echo ok")
	oldWait := deployplan.SSHPortWait
	deployplan.SSHPortWait = 0 // no TCP to the fake address
	t.Cleanup(func() { deployplan.SSHPortWait = oldWait })
	world := toolEngine
	toolEngine = func(o map[string]any) (*engine.Engine, error) {
		e, err := world(o)
		if err != nil {
			return nil, err
		}
		pc := e.Cloud.(parityCloud)
		e.Cloud = jsonCloud{parityCloud: pc, fake: fake}
		return e, nil
	}
	t.Cleanup(func() { toolEngine = world })
	return w, fake
}

// forgetRun takes away what a run of a case left in the directory of the
// world: the state of the deployment, and the records of the calls (D92)
// — a call whose outcome is not known keeps its record, and the next case
// of the same world would be told of an interrupted call of another case
// and asked again. A case that reads the records of its own call reads
// them before this.
func forgetRun(w parityWorld) {
	_ = os.Remove(state.DefaultPath(w.dir))
	for _, dir := range intent.Dirs(w.dir) {
		_ = os.RemoveAll(dir)
	}
}

// recordUnchanged is deploy's third state: the deployment of the directory
// runs the compose file as it is, and deploy has nothing to do.
func recordUnchanged(t *testing.T, w parityWorld) (map[string]any, func()) {
	t.Helper()
	args, done := recordDeployment(t, w)
	compose, err := os.ReadFile(filepath.Join(w.dir, "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	path := state.DefaultPath(w.dir)
	f, err := state.Read(path)
	if err != nil {
		t.Fatal(err)
	}
	f.Deployments[0].ComposeHash = fmt.Sprintf("%x", sha256.Sum256(compose))
	if err := state.Write(path, f); err != nil {
		t.Fatal(err)
	}
	return args, done
}
