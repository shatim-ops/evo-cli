// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deployplan"
)

// faultWorld is a fake cloud a matrix case runs in: it counts the calls,
// fails the armed one, and keeps what was made when an answer is lost.
type faultWorld interface {
	failAt(n int, kind string)
	disarm()
	callLog() []string
	// billed are the billable objects alive in the world, each with the
	// strings that name it.
	billed() []faultBilled
}

type faultBilled struct {
	what  string
	names []string
}

// computeWorld is faultCloud as a matrix world: VMs by id, floating IPs by
// id or address.
type computeWorld struct{ *faultCloud }

func (w computeWorld) billed() []faultBilled {
	var out []faultBilled
	for _, vm := range w.liveVMs() {
		out = append(out, faultBilled{what: "VM " + vm.ID, names: []string{vm.ID}})
	}
	for _, f := range w.liveFIPs() {
		names := []string{f.ID}
		if f.IP != "" {
			names = append(names, f.IP)
		}
		out = append(out, faultBilled{what: "floating IP " + f.ID, names: names})
	}
	return out
}

// faultMatrixCase is a billable tool whose cloud a fault world models.
type faultMatrixCase struct {
	tool string
	args map[string]any
	// world makes a fresh world and the registry over it; cancel is the
	// call's context cancel, which faultCancel fires. dir is the state
	// directory the call writes, if any.
	world func(t *testing.T, cancel context.CancelFunc) (w faultWorld, r *Registry, dir string)
	// skip leaves out a fault at a call: a reason, or "".
	skip func(call, kind string) string
	// skipLast leaves out the faults of the last call of the happy path:
	// the reason, or "".
	skipLast string
}

// computeCase is a case of the compute world (faultCloud).
func computeCase(tool string, args map[string]any, noDial bool, setup func(t *testing.T, dir string)) faultMatrixCase {
	return faultMatrixCase{tool: tool, args: args, world: func(t *testing.T, cancel context.CancelFunc) (faultWorld, *Registry, string) {
		cloud := &faultCloud{noDial: noDial, cancel: cancel}
		r, dir := faultToolsRegistry(t, cloud)
		if setup != nil {
			setup(t, dir)
		}
		return computeWorld{cloud}, r, dir
	}}
}

// rulesWorld is the compute world read for the rules of its security
// group: what sg_rule_create makes. The rules deploy and provision open
// are theirs to track (sgrules.Open, the record of the deployment), so the
// world of their cases does not count rules.
type rulesWorld struct{ *faultCloud }

func (w rulesWorld) billed() []faultBilled {
	w.mu.Lock()
	defer w.mu.Unlock()
	var out []faultBilled
	for _, r := range w.rules {
		out = append(out, faultBilled{what: "security group rule " + r.ID, names: []string{r.ID}})
	}
	return out
}

// rulesCase is a case of the compute world whose made resource is a rule
// of a security group.
func rulesCase(tool string, args map[string]any) faultMatrixCase {
	return faultMatrixCase{tool: tool, args: args, world: func(t *testing.T, cancel context.CancelFunc) (faultWorld, *Registry, string) {
		cloud := &faultCloud{cancel: cancel}
		r, dir := faultToolsRegistry(t, cloud)
		return rulesWorld{cloud}, r, dir
	}}
}

// apiCase is a case of the HTTP world (faultAPI); made is what the world
// holds before the call (a bucket to put an object in).
func apiCase(tool string, args map[string]any, made ...faultResource) faultMatrixCase {
	return faultMatrixCase{tool: tool, args: args,
		world: func(t *testing.T, cancel context.CancelFunc) (faultWorld, *Registry, string) {
			a := &faultAPI{cancel: cancel, made: append([]faultResource(nil), made...)}
			return a, faultAPIRegistry(t, a), ""
		},
		skip: func(call, kind string) string {
			if (kind == faultTransport || kind == faultLost || kind == faultSlow) && strings.HasPrefix(call, http.MethodGet+" ") {
				return "httpretry repeats a read after its 1 s backoff (internal/httpretry tests)"
			}
			return ""
		}}
}

var faultMatrixCases = append([]faultMatrixCase{
	// The backup of a disk in the world that carries the backups
	// (backupCloud, fault_backup_world_test.go).
	backupCase("backup_create", map[string]any{"disk_id": faultDisk, "name": "before-change", "confirmed": true}),
	backupRestoreCase(map[string]any{"backup_id": faultBackupID, "name": "restored", "confirmed": true}),
	computeCase("provision", map[string]any{"name": "web", "confirmed": true}, false, nil),
	computeCase("deploy_apply", map[string]any{"plan_id": "plan-0123456789ab", "confirmed": true}, true,
		func(t *testing.T, dir string) {
			if err := deployplan.Save(dir, withOwnerSSHKey(faultPlan())); err != nil {
				t.Fatal(err)
			}
		}),
	rulesCase("sg_rule_create", map[string]any{"security_group": "SSH-access_ru.AZ-1", "direction": "ingress", "protocol": "tcp",
		"ports": "8080", "cidr": "10.0.0.0/8", "confirmed": true}),
	apiCase("kafka_create", map[string]any{"name": "evo-k", "cpu": 2, "ram": 4, "confirmed": true}),
	apiCase("redis_create", map[string]any{"name": "evo-r", "cpu": 2, "ram": 4, "confirmed": true}),
	apiCase("pg_create", map[string]any{"name": "evo-p", "cpu": 2, "ram": 4, "confirmed": true}),
	apiCase("ar_create", map[string]any{"name": "evo-a", "confirmed": true}),
	apiCase("snat_create", map[string]any{"name": "evo-n", "zone": "ru.AZ-1", "confirmed": true}),
	apiCase("ca_deploy", map[string]any{"name": "evo-c", "image": "nginx:1.27", "confirmed": true}),
	apiCase("dns_zone_create", map[string]any{"name": "evo-z", "domain": "example.com.", "confirmed": true}),
	apiCase("vpc_create", map[string]any{"name": "evo-v", "confirmed": true}),
	// The subnet goes into the VPC of the world (vpc_route_create's).
	apiCase("subnet_create", map[string]any{"name": "evo-sn", "cidr": "10.10.0.0/24", "zone": "ru.AZ-1", "vpc_id": faultVPC, "confirmed": true},
		faultResource{host: "vpc.api.cloud.ru", path: "/v1/vpcs", ID: faultVPC, Name: "net", before: true}),
	apiCase("secret_create", map[string]any{"path": "evo-s", "value": "x", "confirmed": true}),
	apiCase("disk_create", map[string]any{"name": "evo-d", "size_gb": 10, "zone": "ru.AZ-1", "confirmed": true}),
	apiCase("k8s_create", map[string]any{"name": "evo-kc", "zone": "ru.AZ-1", "cluster_sa_id": faultClusterSA, "confirmed": true}),
	apiCase("lb_create", map[string]any{"name": "evo-lb", "target_group_id": faultTG, "port": 80, "zone": "ru.AZ-1", "confirmed": true}),
	apiCase("s3_bucket_create", map[string]any{"bucket": "evo-bucket", "confirmed": true}),
	apiCase("s3_put", map[string]any{"bucket": "evo-bucket", "key": "site/index.html", "content": "ok", "confirmed": true},
		faultResource{host: faultS3Host, path: "bucket", ID: "evo-bucket", Name: "evo-bucket", before: true}),
	apiCase("pg_backup_create", map[string]any{"cluster_id": faultPGCluster, "name": "evo-b", "confirmed": true}),
	apiCase("tg_create", map[string]any{"name": "evo-tg", "targets": []any{map[string]any{"id": faultTargetVM, "interface_id": faultNIC}}, "confirmed": true}),
	apiCase("vpc_route_create", map[string]any{"vpc_id": faultVPC, "subnet": "192.168.10.0/24", "next_hop_vip_id": faultVIP, "confirmed": true}),
	apiCase("dns_record_create", map[string]any{"zone_id": faultDNSZone, "type": "public", "name": "www", "record_type": "a", "value": "203.0.113.7", "confirmed": true},
		faultResource{host: "dns.api.cloud.ru", path: "/v1/publicZones", ID: faultDNSZone, Name: "example.test.", before: true}),
	func() faultMatrixCase {
		c := apiCase("cert_issue_le", map[string]any{"name": "evo-le", "dns_names": []any{"www.example.com"}, "confirmed": true})
		// The issue's operation names no certificate (api-contract.json);
		// the read after it adds the id when it can, the operation id and
		// the name are the answer's either way.
		c.skipLast = "the read that adds certificate_id after the issue"
		return c
	}(),
	apiCase("cert_import", map[string]any{"name": "evo-crt", "server_certificate": "Y2VydA==", "private_key": "a2V5", "confirmed": true}),
	apiCase("image_create", map[string]any{"name": "evo-img", "disk_id": faultDisk, "zone": "ru.AZ-1", "confirmed": true}),
	apiCase("k8s_add_nodepool", map[string]any{"cluster_id": faultK8sCluster, "name": "evo-np", "confirmed": true}),
}, embeddedFaultCases()...)

const (
	faultClusterSA = "00000000-0000-4000-8000-00000000f001"
	faultTG        = "00000000-0000-4000-8000-00000000f002"
	faultVIP       = "00000000-0000-4000-8000-00000000f003"
	faultDNSZone   = "00000000-0000-4000-8000-00000000f004"
)

// faultTargetVM and faultNIC are the VM and its interface tg_create
// targets.
const (
	faultTargetVM = "00000000-0000-4000-8000-0000000000f3"
	faultNIC      = "00000000-0000-4000-8000-0000000000f4"
)

// faultK8sCluster is the cluster k8s_add_nodepool adds a pool to; the world
// answers any cluster it is asked of.
const faultK8sCluster = "00000000-0000-4000-8000-0000000000f1"

// The fault kinds a call can meet at any step. faultSlow is a lost answer
// whose error is the client's deadline (http.Client.Timeout, #224): a
// create that reads a timeout as "nothing was made" leaves its resource
// named nowhere. faultLostNameless is not one:
// it is an answer the API cannot give (a floating IP's name is required,
// minLength 1), weighed and left in BACKLOG.md (break-r3a).
var faultMatrixKinds = []string{faultCancel, faultTransport, faultLost, faultSlow, faultEmpty, faultAuth, faultReject, faultHTTP500}

// fipPollWait is the production poll of a floating IP (engine
// fipPollInterval): a fault run that waits one has missed the world's
// Timings.
const fipPollWait = 5 * time.Second

// faultRun is one call of a case on a fresh world, failing at call k with
// kind (k == 0: no failure). It returns the world, the answer, the state
// directory and the registry.
func faultRun(t *testing.T, c faultMatrixCase, k int, kind string) (faultWorld, string, string, *Registry) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	w, r, dir := c.world(t, cancel)
	if k > 0 {
		w.failAt(k, kind)
	}
	start := time.Now()
	var text string
	if module, ok := w.(*faultEmbedded); ok {
		text = module.run(t, ctx, c, r, dir)
	} else {
		text, _ = testToolHandler(r, c.tool)(ctx, c.args)
	}
	checkNoTerminalCodes(t, c.tool, text)
	// The world's Timings are milliseconds.
	// wall-clock: half the production floating IP poll (fipPollWait).
	if d := time.Since(start); d > fipPollWait/2 {
		t.Errorf("%s waited %s: a production interval, not the world's Timings", c.tool, d)
	}
	return w, text, dir, r
}

// stateText is every file the call wrote under its state directory: the
// deployment state, plans, journals.
func stateText(t *testing.T, dir string) string {
	t.Helper()
	var b strings.Builder
	_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			data, _ := os.ReadFile(path)
			b.Write(data)
		}
		return nil
	})
	return b.String()
}

// The fault matrix (process audit 1.2.1, second wave, П4): every billable
// tool of the fault world, failed at each step k of its happy path with
// each kind of fault. Two invariants instead of a hand-picked expectation
// per point:
//
//	(a) every billable object left in the cloud is named — by its id in
//	    the answer or in the state the call wrote — so nothing is billed
//	    that the user cannot find;
//	(b) the same call again, the fault gone, converges: it leaves no more
//	    billable objects than one clean call does;
//	(c) an answer that is not an error gives the id of what the call made
//	    where Decl.Created says (checkCreatedID): stack steps and lostCreate
//	    read it there (G13-14).
func TestFault_Matrix(t *testing.T) {
	prev := deployplan.SSHPortWait
	deployplan.SSHPortWait = time.Millisecond
	t.Cleanup(func() { deployplan.SSHPortWait = prev })
	for _, c := range faultMatrixCases {
		t.Run(c.tool, func(t *testing.T) {
			happy, text, _, _ := faultRun(t, c, 0, "")
			checkCreatedID(t, c.tool, text, happy)
			calls := happy.callLog()
			clean := len(happy.billed())
			if clean == 0 {
				t.Fatalf("the happy path made nothing billable: %s", text)
			}
			for k := 1; k <= len(calls); k++ {
				for _, kind := range faultMatrixKinds {
					if c.skip != nil && c.skip(calls[k-1], kind) != "" || k == len(calls) && c.skipLast != "" {
						continue
					}
					t.Run(fmt.Sprintf("%d-%s-%s", k, calls[k-1], kind), func(t *testing.T) {
						w, text, dir, r := faultRun(t, c, k, kind)
						named := text
						if dir != "" {
							named += stateText(t, dir)
						}
						for _, b := range w.billed() {
							if !namedBy(named, b.names) {
								t.Errorf("(a) %s is billed and named nowhere: %s", b.what, text)
							}
						}
						checkCreatedID(t, c.tool, text, w)
						w.disarm()
						before := contractWrites(w.callLog())
						again, _ := r.handlers[c.tool](WithConsentSession(t.Context(), "retry"), c.args)
						if module, ok := w.(*faultEmbedded); ok {
							if contractWrites(w.callLog()) != before {
								t.Fatal("repeat sent another write")
							}
							module.checkRepeat(t, c, r, dir, again)
						}
						if n := len(w.billed()); n > clean {
							t.Errorf("(b) the repeat left %d billable objects; one clean call leaves %d\nfirst: %s\nagain: %s", n, clean, text, again)
						}
					})
				}
			}
		})
	}
}

func namedBy(text string, names []string) bool {
	for _, n := range names {
		if strings.Contains(text, n) {
			return true
		}
	}
	return false
}

// Why a tool that asks for consent is not a case of the fault matrix.
const (
	faultOutRemoves = "removes or stops what exists: no new object to name; a repeat is the delete's own idempotency"
	faultOutChanges = "changes an object that exists (attach, resize, start, renew, rules): no new object to name"
	faultOutCluster = "acts inside a Kubernetes cluster through kubectl or helm, not through the cloud's API"
	faultOutEngine  = "the engine's own fault tests (internal/engine fault_test.go, TestFault_Deploy_*, TestFault_Destroy_*)"
	faultOutStack   = "runs the create tools of its steps, each in the matrix; its own fault tests (TestFault_Stack_*)"
	faultOutPGNamed = "a database or a user inside a cluster, known by the name the call gives (the delete takes it); that PostgreSQL refuses a second of the name is a hypothesis — no run, and the specification declares no refusal (release plan 1.9, «Повтор pg_db_create и pg_user_create после потерянного ответа»); nothing billed of its own"
	faultOutAddon   = "an addon of a cluster, known by its name: a repeat finds it installed (a warning) and resolve_mode decides; nothing billed of its own"
	faultOutVersion = "a version of a secret that exists: a repeat adds a version of the same value, the secret reads the same; nothing named anew"
)

// faultMatrixOut is the closed list of the tools that ask for consent and
// are not in faultMatrixCases, with the reason.
var faultMatrixOut = map[string]string{
	"ar_delete": faultOutRemoves, "ca_delete": faultOutRemoves, "close_ports": faultOutRemoves, "sg_rule_delete": faultOutRemoves, "ca_stop": faultOutRemoves,
	"cert_delete": faultOutRemoves, "disk_delete": faultOutRemoves, "disk_detach": faultOutRemoves,
	"dns_record_delete": faultOutRemoves, "dns_zone_delete": faultOutRemoves, "image_delete": faultOutRemoves,
	"dns_zone_unlink": faultOutRemoves,
	"k8s_delete":      faultOutRemoves, "k8s_nodepool_delete": faultOutRemoves, "backup_delete": faultOutRemoves, "kafka_delete": faultOutRemoves, "lb_delete": faultOutRemoves,
	"pg_db_delete": faultOutRemoves, "pg_delete": faultOutRemoves, "pg_user_delete": faultOutRemoves,
	"redis_delete": faultOutRemoves, "release_floating_ip": faultOutRemoves, "s3_bucket_delete": faultOutRemoves,
	"s3_rm": faultOutRemoves, "secret_delete": faultOutRemoves, "snat_delete": faultOutRemoves,
	"subnet_delete": faultOutRemoves,
	"stack_destroy": faultOutRemoves, "tg_delete": faultOutRemoves, "vpc_delete": faultOutRemoves,
	"vpc_route_delete": faultOutRemoves,

	"ca_start": faultOutChanges, "cert_renew": faultOutChanges, "disk_attach": faultOutChanges, "vm_start": faultOutChanges, "vm_stop": faultOutChanges, "vm_reboot": faultOutChanges,
	// Its faults — a lost answer taken and not, a refusal, a failed
	// operation — are the worlds of k8s_nodepool_scale_test.go.
	"k8s_nodepool_scale": faultOutChanges,
	// Their faults — 503, network drop, old receipt, rollback, 400 refusal —
	// are the worlds of k8s_upgrade_test.go.
	"k8s_upgrade":          faultOutChanges,
	"k8s_nodepool_upgrade": faultOutChanges,
	// Its faults — a lost answer taken, a refusal with its cause, a change
	// that did not take place — are the worlds of vm_resize_test.go.
	"vm_resize":   faultOutChanges,
	"disk_resize": faultOutChanges, "fip_attach": faultOutChanges, "open_ports": faultOutChanges,

	"k8s_apply": faultOutCluster, "k8s_helm": faultOutCluster, "k8s_kubectl": faultOutCluster,

	"deploy": faultOutEngine, "destroy": faultOutEngine,

	"stack_apply": faultOutStack,

	"pg_db_create": faultOutPGNamed, "pg_user_create": faultOutPGNamed,

	"k8s_add_addon": faultOutAddon,

	"secret_add_version": faultOutVersion,
}

// Every tool that asks for consent and makes something is a case of the
// fault matrix; the rest are in faultMatrixOut with the reason. A new tool
// cannot skip the matrix silently (process audit 1.2.1, 6.1: the matrix
// from the registry).
func TestFault_MatrixCoversTheRegistry(t *testing.T) {
	cases := map[string]bool{}
	for _, c := range faultMatrixCases {
		cases[c.tool] = true
	}
	var bad []string
	mutating := map[string]bool{}
	for _, tl := range New(nil).Tools() {
		if !tl.Mutating {
			continue
		}
		mutating[tl.Name] = true
		why, out := faultMatrixOut[tl.Name]
		switch {
		case cases[tl.Name] && out:
			bad = append(bad, tl.Name+": a case of the matrix and in faultMatrixOut ("+why+"); take it out of the list")
		case !cases[tl.Name] && !out:
			bad = append(bad, tl.Name+": asks for consent, not in the fault matrix; add a case (faultMatrixCases) or list it in faultMatrixOut with the reason")
		}
	}
	for name := range faultMatrixOut {
		if !mutating[name] {
			bad = append(bad, name+": in faultMatrixOut, but no tool that asks for consent")
		}
	}
	for name := range cases {
		if !mutating[name] {
			bad = append(bad, name+": a case of the matrix, but no tool that asks for consent")
		}
	}
	sort.Strings(bad)
	if len(bad) > 0 {
		t.Fatal(strings.Join(bad, "\n"))
	}
}
