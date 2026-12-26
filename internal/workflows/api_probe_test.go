// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package workflows

import (
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/tools"
)

var (
	probeMethod = regexp.MustCompile(`(?:^|\s)(?:-X\s*|--request[=\s]+)["']?([^\s"')]+)`)
	probeGone   = regexp.MustCompile(`^\s*gone\s+\S+\s+(\S+)`)
	probeTry    = regexp.MustCompile(`^\s*try\s+(\S+)\s+(\S+)\s+(\S+)`)
	probeBody   = regexp.MustCompile(`(?:^|\s)(?:--(?:data(?:-\w+)?|json|form(?:-string)?|upload-file)(?:[=\s]|$)|-[dFT])`)
	probeUpload = regexp.MustCompile(`(?:^|\s)(?:--(?:form(?:-string)?|upload-file)(?:[=\s]|$)|-[FT])`)
	probeCurl   = regexp.MustCompile(`\bcurl[ \t]+`)
	probeGet    = regexp.MustCompile(`(?:^|\s)(?:-G|--get)(?:\s|$)`)
	probeHelper = regexp.MustCompile(`(?:\.github/scripts/|\$(?:here|scripts)/)([\w.-]+\.sh)\b`)
	probeAbsent = regexp.MustCompile(`/(?:\$NOID|evo-probe-(?:noid|\$NOID))"?$`)
)

type probeSource struct {
	name string
	run  string
}

// Follow script references transitively, so moving a request into a shared
// helper subjects it to the same checks as a workflow step.
func probeSources(t *testing.T) []probeSource {
	t.Helper()
	j, ok := readWorkflows(t)["api-probe.yml"].Jobs["probe"]
	if !ok {
		t.Fatal("api-probe: no job probe")
	}
	var sources []probeSource
	for _, s := range j.Steps {
		sources = append(sources, probeSource{s.Name, s.Run})
	}
	seen := map[string]bool{}
	for i := 0; i < len(sources); i++ {
		for _, line := range strings.Split(sources[i].run, "\n") {
			if strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			for _, m := range probeHelper.FindAllStringSubmatch(line, -1) {
				if seen[m[1]] {
					continue
				}
				seen[m[1]] = true
				b, err := os.ReadFile(filepath.Join("..", "..", ".github", "scripts", m[1]))
				if err != nil {
					t.Fatal(err)
				}
				sources = append(sources, probeSource{m[1], string(b)})
			}
		}
	}
	return sources
}

// Only the standalone linker invocation in build_evo.sh may use -X
// outside curl. A command prefix would also exempt chained requests.
const probeGoBuild = `go build -trimpath -ldflags "-s -w -X main.version=${ver} -X main.commit=${commit} -X main.date=${date_iso}" -o "$bin/evo-real" ./cmd/evo`

func probeMethodOutsideCurl(prefix string) bool {
	isGoBuild := prefix == probeGoBuild
	return !isGoBuild && probeMethod.MatchString(prefix)
}

func TestAPIProbeGoBuildRejectsShellCommands(t *testing.T) {
	if probeMethodOutsideCurl(probeGoBuild) {
		t.Fatal("standalone linker invocation rejected")
	}
	for _, extra := range []string{
		"; request -X PUT", " | request -X PUT", " & request -X PUT",
		" && request -X PUT", " || request -X PUT", " `request -X PUT`", " $(request -X PUT)",
	} {
		if !probeMethodOutsideCurl(probeGoBuild + extra) {
			t.Errorf("unexpected build exemption for %q", probeGoBuild+extra)
		}
	}
}

// api-probe runs without the owner's approval on the observer's key: it
// changes nothing by what it sends, not only by the key's rights. No PUT or
// PATCH; a POST is the exchange of the key for a token or a price
// calculation (Compute price-calculation, Managed Kubernetes
// calculate-price: both only count); a DELETE (404 of the products, D63, and the rights of the
// key) goes to an id that does not exist ($NOID) or a path that does not
// exist (evo-probe-…), and a write the key's rights must refuse is only in
// try of the rights step.
func TestWorkflows_APIProbeChangesNothing(t *testing.T) {
	gones := 0
	for _, src := range probeSources(t) {
		fn := ""
		for _, l := range strings.Split(strings.ReplaceAll(src.run, "\\\n", " "), "\n") {
			l = strings.TrimSpace(l)
			if strings.HasPrefix(l, "#") {
				continue
			}
			if name, _, ok := strings.Cut(l, "() {"); ok {
				fn = name
			} else if l == "}" {
				fn = ""
			}
			if strings.HasPrefix(l, "NOID=") && l != "NOID=00000000-0000-4000-8000-000000000000" {
				t.Errorf("%s: unexpected missing-resource fixture: %s", src.name, l)
			}
			if m := probeGone.FindStringSubmatch(l); m != nil {
				gones++
				path, _, _ := strings.Cut(m[1], "?")
				if !probeAbsent.MatchString(path) {
					t.Errorf("%s: DELETE of an id that may exist: %s", src.name, l)
				}
			}
			if m := probeTry.FindStringSubmatch(l); m != nil {
				path, _, _ := strings.Cut(m[3], "?")
				postURL := map[string]string{
					"vm_create_fake_refs":   "https://compute.api.cloud.ru/api/v1/vms",
					"k8s_create_incomplete": "https://mk8s.api.cloud.ru/v3/clusters",
					"dp_cluster_incomplete": "https://dataplatform.api.cloud.ru/v1/clusters",
				}
				knownPost := m[2] == "POST" && postURL[m[1]] == strings.Trim(m[3], `"`)
				if !strings.HasPrefix(src.name, "Права ключа") || !(knownPost || m[2] == "DELETE" && probeAbsent.MatchString(path)) {
					t.Errorf("%s: unexpected rights probe: %s", src.name, l)
				}
			}
			if strings.HasPrefix(l, "oidc ") {
				f := strings.Fields(l)
				if len(f) < 3 || !slices.Contains([]string{"https://id.cloud.ru/auth/system/openid/token", "https://auth.iam.cloud.ru/auth/system/openid/token"}, f[2]) {
					t.Errorf("%s: unexpected token endpoint: %s", src.name, l)
				}
			}
			// Isolate each curl (including command substitutions). In
			// particular a later pipe to base64 -d is not a request body.
			parts := probeCurl.Split(l, -1)
			if probeMethodOutsideCurl(parts[0]) {
				t.Errorf("%s: request method outside an explicit curl: %s", src.name, l)
			}
			for _, tail := range parts[1:] {
				args, _, _ := strings.Cut(tail, "|")
				args, _, _ = strings.Cut(args, ";")
				if !strings.Contains(tail, "--connect-timeout ") || !strings.Contains(tail, "--max-time ") {
					t.Errorf("%s: curl must set both time limits: %s", src.name, l)
				}
				if probeUpload.MatchString(args) {
					t.Errorf("%s: upload in a read-only probe: %s", src.name, l)
				}
				methods := probeMethod.FindAllStringSubmatch(args, -1)
				if len(methods) > 1 {
					t.Errorf("%s: multiple request methods: %s", src.name, l)
				}
				if len(methods) == 0 {
					if probeBody.MatchString(args) && !probeGet.MatchString(args) {
						t.Errorf("%s: implicit write: %s", src.name, l)
					}
					continue
				}
				switch methods[0][1] {
				case "GET":
				case "POST":
					if !strings.Contains(args, "https://iam.api.cloud.ru/api/v1/auth/token") &&
						!strings.Contains(args, "$C/projects/$PROJECT/price-calculation") &&
						!strings.Contains(args, "https://mk8s.api.cloud.ru/v2/billing/calculate-price") &&
						!(fn == "oidc" && strings.Contains(args, "x-www-form-urlencoded") && strings.Contains(args, `"$url"`)) {
						t.Errorf("%s: unexpected POST: %s", src.name, l)
					}
				case "DELETE":
					if fn != "gone" || src.name != "404 продуктов (D63)" || !strings.Contains(args, `"$url"`) {
						t.Errorf("%s: DELETE outside gone: %s", src.name, l)
					}
				case "$method":
					if fn != "try" || !strings.HasPrefix(src.name, "Права ключа") {
						t.Errorf("%s: variable method outside the rights step: %s", src.name, l)
					}
				default:
					t.Errorf("%s: unexpected method: %s", src.name, l)
				}
			}
		}
	}
	if gones == 0 {
		t.Error("api-probe: no gone call — the 404 of the products (D63) left the workflow, update the test")
	}
}

// A strict contract must still run when an exploratory step fails. It is
// the last command of its step so its exit status reaches the job.
func TestWorkflows_APIProbeRequiresContracts(t *testing.T) {
	w := readWorkflows(t)["api-probe.yml"]
	for _, s := range w.Jobs["probe"].Steps {
		if !strings.HasSuffix(strings.TrimSpace(s.Run), "\nrelease_contracts") {
			continue
		}
		if s.ContinueOnError || s.If != "${{ !cancelled() }}" ||
			!strings.Contains(s.Run, ". .github/scripts/api_probe_contracts.sh") ||
			!strings.Contains(s.Run, "set -euo pipefail") ||
			s.Env["REQUIRE_NONEMPTY"] != "${{ inputs.require_nonempty }}" {
			t.Errorf("release_contracts: unexpected gate or invocation in %s", s.Name)
		}
		return
	}
	t.Fatal("api-probe does not run release_contracts as a required check")
}

var (
	probeEvoCall = regexp.MustCompile(`\bevo\s+(?:--\S+\s+)*tools\s+call\s+("?\$?[A-Za-z_]+"?)(?:\s|$)`)
	probeForList = regexp.MustCompile(`^\s*for\s+([a-z_]+)\s+in\s+([a-z_ ]+);`)
)

// api-probe runs evo itself too (P23; the cause of the refusal of
// image_get in the probe CMP-7, 10.11): on the observer's key, with no
// approval, a call of evo changes nothing — each tool it calls is one of
// reading (not Mutating in the registry), named or listed in the for loop
// it runs in, and no call carries --yes.
func TestWorkflows_APIProbeEvoCallsOnlyRead(t *testing.T) {
	reg := tools.New(nil)
	calls := 0
	for _, s := range probeSources(t) {
		loops := map[string][]string{}
		for _, l := range strings.Split(s.run, "\n") {
			if m := probeForList.FindStringSubmatch(l); m != nil {
				loops[m[1]] = strings.Fields(m[2])
			}
			m := probeEvoCall.FindStringSubmatch(l)
			if m == nil {
				continue
			}
			if strings.Contains(l, "--yes") || strings.Contains(l, " -y ") {
				t.Errorf("api-probe, %s: evo with --yes: %s", s.name, strings.TrimSpace(l))
			}
			name := strings.Trim(m[1], `"`)
			names := []string{name}
			if v, isVar := strings.CutPrefix(name, "$"); isVar {
				if names = loops[v]; names == nil {
					t.Errorf("api-probe, %s: evo tools call of $%s, which no for loop of the step lists: %s", s.name, v, strings.TrimSpace(l))
				}
			}
			for _, n := range names {
				calls++
				tool, ok := reg.Lookup(n)
				switch {
				case !ok:
					t.Errorf("api-probe, %s: evo tools call %s — no such tool", s.name, n)
				case tool.Mutating || tool.Decl.Sensitive || tool.Decl.SideEffects != "":
					t.Errorf("api-probe, %s: evo tools call %s — a tool that changes the cloud", s.name, n)
				}
			}
		}
	}
	if calls == 0 {
		t.Error("api-probe: no evo tools call — P23 left the workflow, update the test")
	}
}

// The reads of the schedule of live probes 1.9 (docs/internal/phase-0/1.9.md,
// Г-05, Г-06, Г-22) are in api-probe: the operations of the second day are
// written from what the platform answers to a read — backups and protection
// plans, the tag service, the Kubernetes versions to upgrade to, the flavors
// to resize to, the project in the cards, the request id in the answers,
// TLS by host, the price before and after. A read dropped from the workflow
// leaves its operation's preview a guess; the second reading on 21.11
// compares with the first by these names.
func TestWorkflows_APIProbeReadsTheSecondDay(t *testing.T) {
	j, ok := readWorkflows(t)["api-probe.yml"].Jobs["probe"]
	if !ok {
		t.Fatal("api-probe: no job probe")
	}
	var run strings.Builder
	for _, s := range j.Steps {
		run.WriteString(s.Run)
	}
	for _, name := range []string{
		"bk19_list", "bk19_card_keys", "pp19_list", "tags19_service", "k8s19_product_config",
		"k8s19_versions_v2", "flavor19_params", "proj19_", "rid19", "tls19", "price19_flavor_next",
		"price19_k8s", "price19_k8s_detail", "price19_k8s_ratio",
	} {
		if !strings.Contains(run.String(), name) {
			t.Errorf("api-probe: no read %s of the schedule of probes 1.9 (Г-05, Г-06, Г-22)", name)
		}
	}
}

// The price of a Kubernetes cluster is asked with the values of the
// published specification (mk8s, CalculatePriceRequest): the type of a disk
// is DISK_TYPE_SSD_NVME, the type of a node pool is one of FLAVOR_TYPE_*.
// The first run of the probe sent "SSD", got 400 on its own request and
// learned nothing about the price (api-probe run 52).
func TestWorkflows_APIProbeAsksThePriceOfKubernetesBySpec(t *testing.T) {
	j, ok := readWorkflows(t)["api-probe.yml"].Jobs["probe"]
	if !ok {
		t.Fatal("api-probe: no job probe")
	}
	var body string
	for _, s := range j.Steps {
		for _, l := range strings.Split(s.Run, "\n") {
			if strings.Contains(l, "nodePools: [") {
				body = l
			}
		}
	}
	if body == "" {
		t.Fatal("api-probe: no request of the price of Kubernetes (nodePools)")
	}
	for _, want := range []string{`type: "MASTER_TYPE_SMALL"`, `type: "DISK_TYPE_SSD_NVME"`, `type: "FLAVOR_TYPE_GENERAL"`} {
		if !strings.Contains(body, want) {
			t.Errorf("api-probe: the price of Kubernetes is asked without %s: %s", want, strings.TrimSpace(body))
		}
	}
	// Run 52 got 400 «one or more fields have invalid values» on every
	// body: the deprecated master.type may be the field the service
	// refuses. So the probe also asks with the flavours of the catalogue
	// (productConfiguration) and prints the details of a refusal — a
	// request that only says 400 teaches nothing about the price (Г-51:
	// the stand's Kubernetes has no rate of its own in any tariff).
	var run strings.Builder
	for _, s := range j.Steps {
		run.WriteString(s.Run)
	}
	for _, want := range []string{"$mflavor", "$nflavor"} {
		if !strings.Contains(run.String(), want) {
			t.Errorf("api-probe: the price of Kubernetes is never asked with %s of the catalogue", want)
		}
	}
}
