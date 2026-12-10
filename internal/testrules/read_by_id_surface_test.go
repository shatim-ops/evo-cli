// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package testrules

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/cli"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// Each entry identifies one observed failure. Argument cases include the
// reason and HTTP count; output cases name the leaf by its JSON pointer.
// The list only shrinks. Closes by 1.10.
var legacyReadCardGaps = map[string]string{
	"ar_get/arguments/id/blank":                    "NOT_FOUND, HTTP calls=1",
	"ar_get/arguments/id/malformed":                "NOT_FOUND, HTTP calls=1",
	"backup_get/arguments/backup_id/blank":         "NOT_FOUND, HTTP calls=1",
	"ca_get/arguments/name/blank":                  "NOT_FOUND, HTTP calls=1",
	"cert_get/arguments/id/blank":                  "NOT_FOUND, HTTP calls=1",
	"cert_get/arguments/id/malformed":              "NOT_FOUND, HTTP calls=1",
	"dns_record_get/arguments/record_id/blank":     "NOT_FOUND, HTTP calls=2",
	"dns_record_get/arguments/record_id/malformed": "NOT_FOUND, HTTP calls=2",
	"dns_zone_get/arguments/id/blank":              "NOT_FOUND, HTTP calls=1",
	"dns_zone_get/arguments/id/malformed":          "NOT_FOUND, HTTP calls=1",
	"image_get/arguments/image_id/malformed":       "NOT_FOUND, HTTP calls=1",
	"k8s_get/arguments/cluster_id/blank":           "NOT_FOUND, HTTP calls=1",
	"k8s_get/arguments/cluster_id/malformed":       "NOT_FOUND, HTTP calls=1",
	"k8s_nodepool_get/arguments/nodepool_id/blank": "NOT_FOUND, HTTP calls=1",
	"kafka_get/arguments/cluster_id/blank":         "NOT_FOUND, HTTP calls=1",
	"lb_get/arguments/id/blank":                    "NOT_FOUND, HTTP calls=1",
	"lb_get/arguments/id/malformed":                "NOT_FOUND, HTTP calls=1",
	"redis_get/arguments/cluster_id/blank":         "NOT_FOUND, HTTP calls=1",
	"secret_get/arguments/path/blank":              "NOT_FOUND, HTTP calls=1",
	"tg_get/arguments/id/blank":                    "NOT_FOUND, HTTP calls=1",
	"tg_get/arguments/id/malformed":                "NOT_FOUND, HTTP calls=1",
	"vm_get/arguments/vm_id/malformed":             "VM_NOT_FOUND, HTTP calls=1",
	"vpc_get/arguments/id/blank":                   "NOT_FOUND, HTTP calls=1",

	"backup_get/output/untrusted/last_restore_time":        "unmarked cloud text",
	"backup_get/output/untrusted/resource_id":              "unmarked cloud text",
	"backup_get/output/untrusted/resource_type":            "unmarked cloud text",
	"backup_get/output/untrusted/state":                    "unmarked cloud text",
	"k8s_nodepool_get/output/untrusted/disk_type":          "unmarked cloud text",
	"k8s_nodepool_get/output/untrusted/nodes_subnet_id":    "unmarked cloud text",
	"k8s_nodepool_get/output/untrusted/security_group_id":  "unmarked cloud text",
	"k8s_nodepool_get/output/untrusted/status":             "unmarked cloud text",
	"k8s_nodepool_get/output/untrusted/upgrade_versions/0": "unmarked cloud text",
	"vm_get/output/untrusted/private_ip":                   "unmarked cloud text",
	"vm_get/output/untrusted/public_ip":                    "unmarked cloud text",
	"vm_get/output/untrusted/state":                        "unmarked cloud text",

	"image_get/output/human/image/os":           "missing from human output",
	"image_get/output/human/image/status":       "missing from human output",
	"image_get/output/human/image/created_time": "missing from human output",
}

type readCardGaps map[string]string

// Give each discovered subtest its entries before t.Run so a focused -run
// ignores its siblings. Entries for vanished tools or arguments stay in the
// parent, which reports them as stale.
func (g readCardGaps) take(name string) readCardGaps {
	child := readCardGaps{}
	for key, reason := range g {
		if rest, ok := strings.CutPrefix(key, name+"/"); ok {
			child[rest] = reason
			delete(g, key)
		}
	}
	return child
}

func (want readCardGaps) verify(t *testing.T, got readCardGaps) {
	t.Helper()
	for _, key := range slices.Sorted(maps.Keys(got)) {
		if previous, known := want[key]; !known {
			t.Errorf("new gap %s: %s", key, got[key])
		} else if got[key] != previous {
			t.Errorf("changed gap %s: %s, previously %s", key, got[key], previous)
		}
	}
	for _, key := range slices.Sorted(maps.Keys(want)) {
		if _, reproduced := got[key]; !reproduced {
			t.Errorf("stale legacy entry %s (%s): remove it", key, want[key])
		}
	}
}

// Discover the cards independently of their CLI, ownership and output
// declarations. A missing declaration must still reach the corresponding test.
func TestReadByIDSurface(t *testing.T) {
	registry := tools.New(nil)
	remaining := readCardGaps(maps.Clone(legacyReadCardGaps))
	if _, ok := registry.Lookup("vm_get"); !ok {
		t.Fatal("missing VM read from the registry")
	}
	for _, tool := range registry.Tools() {
		if !strings.HasSuffix(tool.Name, "_get") {
			continue
		}
		known := remaining.take(tool.Name)
		t.Run(tool.Name, func(t *testing.T) {
			if tool.Mutating {
				t.Fatal("a resource read must be read-only")
			}
			arguments, project, output := known.take("arguments"), known.take("project"), known.take("output")
			known.verify(t, nil)
			t.Run("cli", func(t *testing.T) { checkReadCardCLI(t, tool) })
			t.Run("arguments", func(t *testing.T) { checkReadCardArguments(t, tool, arguments) })
			t.Run("group", func(t *testing.T) { checkReadCardGroup(t, tool) })
			t.Run("project", func(t *testing.T) {
				t.Parallel()
				checkReadCardProject(t, tool, project)
			})
			t.Run("output", func(t *testing.T) {
				t.Parallel()
				checkReadCardOutput(t, tool, output)
			})
		})
	}
	remaining.verify(t, nil)
}

// Each group contributes one required argument. The registry also declares
// alternatives such as the two spellings of the PostgreSQL cluster ID.
func readCardRequirements(tool tools.Tool) [][]string {
	required, _ := tool.InputSchema["required"].([]string)
	var groups [][]string
	for _, name := range required {
		groups = append(groups, []string{name})
	}
	return append(groups, tool.Decl.RequiredOneOf...)
}

// Keep resource cards in the shared cloud-text tests as well as exercising
// their actual responses below.
func TestReadCardsRemainInCloudTextCoverage(t *testing.T) {
	registry := tools.New(nil)
	for file, tables := range map[string][]string{
		"untrusted_class_test.go":        {"classLocal", "classUnreachedPending", "untrustedClassPending"},
		"untrusted_names_test.go":        {"copiedStatusPending"},
		"untrusted_fields_named_test.go": {"untrustedFieldPending"},
	} {
		f, err := parser.ParseFile(token.NewFileSet(), filepath.Join("..", "tools", file), nil, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		ast.Inspect(f, func(n ast.Node) bool {
			v, ok := n.(*ast.ValueSpec)
			if !ok || len(v.Names) != 1 || !slices.Contains(tables, v.Names[0].Name) {
				return true
			}
			m, ok := v.Values[0].(*ast.CompositeLit)
			if !ok {
				t.Fatalf("cannot inspect %s in %s", v.Names[0], file)
			}
			for _, entry := range m.Elts {
				key, ok := literal(entry.(*ast.KeyValueExpr).Key)
				if !ok {
					t.Fatalf("cannot identify the tool excluded by %s in %s", v.Names[0], file)
				}
				name, _, _ := strings.Cut(key, ":")
				if _, exists := registry.Lookup(name); exists && strings.HasSuffix(name, "_get") {
					t.Errorf("%s excludes %q from cloud-text coverage", v.Names[0], key)
				}
			}
			return false
		})
	}
}

func checkReadCardCLI(t *testing.T, tool tools.Tool) {
	t.Helper()
	spec := tool.CLI
	if spec.Verb == "" || spec.None != "" {
		t.Fatal("read tool has no CLI command")
	}
	groups := readCardRequirements(tool)
	if len(groups) == 0 {
		t.Fatal("read schema has no required resource selector")
	}
	props, _ := tool.InputSchema["properties"].(map[string]any)
	// Any required argument outside the positionals is a flag generated
	// from its schema. Only a genuine alias may disappear from the CLI.
	for i, group := range groups {
		for _, name := range group {
			if props[name] == nil {
				t.Fatalf("required argument %q is absent from the schema", name)
			}
			if spec.Omit[name] {
				if tool.Name != "pg_get" || name != "id" || !slices.Contains(group, "cluster_id") {
					t.Fatalf("CLI omits required argument %q", name)
				}
				groups[i] = slices.DeleteFunc(slices.Clone(group), func(s string) bool { return s == name })
			}
		}
	}
	for _, arg := range spec.Args {
		names := strings.Split(strings.TrimSuffix(strings.TrimSuffix(arg, "?"), "..."), "|")
		required := !strings.HasSuffix(arg, "?") && !strings.HasSuffix(arg, "...")
		for _, name := range names {
			if props[name] == nil || spec.Omit[name] {
				t.Fatalf("CLI positional %q names an unavailable schema argument", arg)
			}
		}
		i := slices.IndexFunc(groups, func(group []string) bool {
			return slices.Contains(group, names[0])
		})
		if !required && i < 0 {
			continue
		}
		if !required || i < 0 || !slices.Equal(sortedCardNames(names), sortedCardNames(groups[i])) {
			t.Fatalf("CLI positional %q disagrees with required argument sets %v", arg, readCardRequirements(tool))
		}
		groups = slices.Delete(groups, i, i+1)
	}
}

func sortedCardNames(names []string) []string {
	out := slices.Clone(names)
	slices.Sort(out)
	return out
}

type readCardToken struct{}

func (readCardToken) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: "fixture"}, nil
}

type missingReadCard struct{ requests int }

func (c *missingReadCard) RoundTrip(req *http.Request) (*http.Response, error) {
	c.requests++
	return &http.Response{StatusCode: http.StatusNotFound, Header: make(http.Header),
		Body: io.NopCloser(strings.NewReader(`{"error":"missing resource"}`)), Request: req}, nil
}

func checkReadCardArguments(t *testing.T, tool tools.Tool, known readCardGaps) {
	t.Helper()
	root := t.TempDir()
	t.Setenv(config.EnvConfigDir, root)
	cloud := &missingReadCard{}
	original := httpretry.DefaultBase
	httpretry.DefaultBase = cloud
	t.Cleanup(func() { httpretry.DefaultBase = original })
	eng := &engine.Engine{
		Config: config.Config{ProjectID: readCardProjectID, KeyID: "test", Secret: "test",
			S3: config.S3Config{Endpoint: "https://fixture.invalid", AccessKey: "test", SecretKey: "test", Region: "test"}},
		Auth: readCardToken{}, StateDir: root,
		Cloud:   provision.NewCloudRuAdapter(&http.Client{Transport: cloud}, "https://fixture.invalid"),
		Printer: output.NewWithWriter(io.Discard, output.ModeJSON, false),
	}
	reg := tools.New(func(map[string]any) (*engine.Engine, error) { return eng, nil })
	reg.SetStateDir(root)
	card, ok := reg.Lookup(tool.Name)
	if !ok || card.Handler == nil {
		t.Fatalf("missing handler for %s", tool.Name)
	}

	groups := readCardRequirements(card)
	props := card.InputSchema["properties"].(map[string]any)
	base := map[string]any{}
	for _, group := range groups {
		base[group[0]] = readCardID
	}
	for _, group := range groups {
		for _, arg := range group {
			want := known.take(arg)
			t.Run(arg, func(t *testing.T) {
				got := readCardGaps{}
				args := maps.Clone(base)
				delete(args, group[0])
				args[arg] = readCardID
				cloud.requests = 0
				text, failed := card.Handler(t.Context(), args)
				if !failed || cloud.requests == 0 {
					t.Fatalf("absent resource selected by valid %s: isError=%v HTTP calls=%d, answer %s", arg, failed, cloud.requests, text)
				}

				property := props[arg].(map[string]any)
				check := func(label string) {
					t.Helper()
					cloud.requests = 0
					text, isError := card.Handler(t.Context(), args)
					var answer struct {
						Reason, Error, Hint string
						Untrusted           []string `json:"_untrusted"`
					}
					if err := json.Unmarshal([]byte(text), &answer); err != nil {
						t.Fatal(err)
					}
					if !isError {
						t.Errorf("%s %s: invalid selector returned success", arg, label)
					}
					if answer.Reason != "USAGE" || cloud.requests != 0 {
						got[label] = fmt.Sprintf("%s, HTTP calls=%d", answer.Reason, cloud.requests)
					}
					if answer.Error == "" || !slices.Contains(answer.Untrusted, "error") || (answer.Hint != "" && !slices.Contains(answer.Untrusted, "hint")) {
						t.Errorf("%s %s: refusal fields missing from _untrusted: %v", arg, label, answer.Untrusted)
					}
				}
				delete(args, arg)
				check("missing")
				args[arg] = ""
				check("empty")
				args[arg] = 123
				check("non-string")
				// A name, path or object key can contain punctuation. A new ID
				// selector and any declared UUID must refuse a malformed ID.
				id := arg == "id" || strings.HasSuffix(arg, "_id")
				if property["format"] == "uuid" || id || (card.Name == "s3_get" && arg == "bucket") {
					args[arg] = "not-a-valid-id!@#"
					check("malformed")
				}
				// Spaces can be the entire S3 object key.
				if property["type"] == "string" && !(card.Name == "s3_get" && arg == "key") {
					args[arg] = "   "
					check("blank")
				}
				want.verify(t, got)
			})
		}
	}
	known.verify(t, nil)
}

func readCardRow(card, name string) string {
	prefix := "| `" + name + "` |"
	for line := range strings.SplitSeq(card, "\n") {
		if strings.HasPrefix(line, prefix) {
			return strings.TrimSuffix(line, "\r")
		}
	}
	return ""
}

func checkReadCardGroup(t *testing.T, tool tools.Tool) {
	t.Helper()
	card, ok := tools.GroupCard(tool.Group)
	if !ok {
		t.Fatalf("%s has unknown toolset %q", tool.Name, tool.Group)
	}
	server := mcp.New(nil, "test")
	if err := server.SetToolsets([]string{tool.Group}); err != nil {
		t.Fatal(err)
	}
	if !slices.ContainsFunc(server.ListTools(), func(listed mcp.Tool) bool { return listed.Name == tool.Name }) {
		t.Errorf("--toolsets %s does not advertise %s", tool.Group, tool.Name)
	}
	path := filepath.Join("..", "..", "docs", "agent-cards", tool.Group+".md")
	doc, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	want := readCardRow(card, tool.Name)
	if got := readCardRow(string(doc), tool.Name); want == "" || got != want {
		t.Errorf("group card %s has row %q for %s, want %q", path, got, tool.Name, want)
	}
}

func checkReadCardProject(t *testing.T, tool tools.Tool, known readCardGaps) {
	t.Helper()
	var selectors [][]string
	var idArgs int
	props := tool.InputSchema["properties"].(map[string]any)
	for _, group := range readCardRequirements(tool) {
		resource := len(group) > 1
		for _, arg := range group {
			schema, _ := props[arg].(map[string]any)
			if arg != "project_id" && (arg == "id" || arg == "image" || strings.HasSuffix(arg, "_id") || schema["format"] == "uuid") {
				resource = true
				idArgs++
			}
		}
		if resource {
			selectors = append(selectors, group)
		}
	}
	owners := len(tool.Decl.IDArgs)
	if owners < idArgs || (len(selectors) > 0 && owners == 0 && !tool.Decl.Project) {
		t.Errorf("--allow-project: missing resource owner declaration for %v", selectors)
	}
	got := readCardGaps{}
	defer known.verify(t, got)
	// Tools with Decl.ProjectScopedIDs() scope their single ID lookup to the
	// profile's project directly (either via projectId in the request or by
	// reading the project's list) rather than performing a separate owner lookup.
	projectScopedID := tool.Decl.ProjectScopedIDs()
	if len(selectors) != 0 && !projectScopedID {
		dir := t.TempDir()
		for _, group := range selectors {
			for _, selector := range group {
				_, args := readCardArguments(tool)
				for _, alias := range group {
					delete(args, alias)
				}
				args[selector] = readOtherID
				if tool.Name == "dns_zone_get" {
					args["type"] = "public"
				}
				answer, failed := callReadCardMCP(t, dir, tool, args)
				if failed || !strings.Contains(fmt.Sprint(answer), "foreign-card-name") {
					t.Fatalf("%s: the unrestricted read did not return the foreign card: %v", selector, answer)
				}
				denied, failed := callReadCardMCP(t, dir, tool, args, "--allow-project", readCardProjectID)
				switch {
				case !failed && reflect.DeepEqual(denied, answer):
					got[selector] = "restricted read returned the entire foreign fixture"
				case !failed || denied["reason"] != "NOT_FOUND" || strings.Contains(fmt.Sprint(denied), "foreign-card-name") || strings.Contains(fmt.Sprint(denied), readOtherProject):
					t.Errorf("--allow-project: foreign %s was not concealed: %v", selector, denied)
				}
			}
		}
		return
	}
	// Artifact Registry includes the project in its request by ID. Container
	// Apps and Secret Management select by name or path inside the project.
	// S3 downloads a bucket/key using credentials from the admitted profile.
	if tool.Name != "s3_get" && !tool.Decl.Project {
		t.Fatalf("--allow-project: %s has no declared project check for its selector", tool.Name)
	}
	_, args := readCardArguments(tool)
	dir := t.TempDir()
	denied, failed := callReadCardMCP(t, dir, tool, args, "--allow-project", readOtherProject)
	message, _ := denied["error"].(string)
	if !failed || denied["reason"] != "CONFIG_INVALID" || !strings.Contains(message, "not allowed on this server") {
		t.Fatalf("--allow-project accepted the denied profile or returned an unrelated failure: %v", denied)
	}
	if answer, failed := callReadCardMCP(t, dir, tool, args, "--allow-project", readCardProjectID); failed {
		t.Errorf("--allow-project refused the scoped read in the admitted project: %v", answer)
	}
	if projectScopedID {
		for _, group := range selectors {
			for _, selector := range group {
				_, foreignArgs := readCardArguments(tool)
				for _, alias := range group {
					delete(foreignArgs, alias)
				}
				foreignArgs[selector] = readOtherID
				denied, failed := callReadCardMCP(t, dir, tool, foreignArgs, "--allow-project", readCardProjectID)
				if !failed || denied["reason"] != "NOT_FOUND" || strings.Contains(fmt.Sprint(denied), "foreign-card-name") || strings.Contains(fmt.Sprint(denied), readOtherProject) {
					t.Errorf("--allow-project: foreign %s was not concealed on project-scoped read: %v", selector, denied)
				}
			}
		}
	}
}

const (
	readCardProjectID = "00000000-0000-4000-8000-000000000080"
	readCardID        = "00000000-0000-4000-8000-000000000081"
	readCloudID       = "00000000-0000-4000-8000-000000000089"
	readOtherProject  = "ffffffff-ffff-4fff-8fff-ffffffffffff"
	readOtherID       = "00000000-0000-4000-8000-000000000084"
	readFlavorID      = "00000000-0000-4000-8000-000000000082"
	readPartialDiskID = "00000000-0000-4000-8000-000000000088"
	readInterfaceID   = "00000000-0000-4000-8000-00000000008a"
)

type readCardTransport struct{ responses io.Writer }

// The same card is served on both runs of the CLI. Distinct leaf values let
// the test follow cloud text through nested fields and into the human view.
func (f readCardTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	p := req.URL.Path
	if slices.Contains([]string{"ar.api.cloud.ru", "containers.api.cloud.ru", "secretmanager.api.cloud.ru"}, req.URL.Host) && req.URL.Query().Get("projectId") != readCardProjectID {
		return nil, fmt.Errorf("card request omitted the selected project: %s", req.URL)
	}
	if p == "/api/v1/interfaces" && req.URL.Query().Get("project_id") != readCardProjectID {
		return nil, fmt.Errorf("interface request omitted the selected project: %s", req.URL)
	}
	// Use different IDs for the lookup and the card so a local argument
	// echoed by a tool is distinguishable from an ID copied from the body.
	card := `{"id":"` + readCloudID + `","name":"card-probe-name","description":"card-probe-description","details":{"label":"card-probe-label"},"size":259,"enabled":false}`
	body := ""
	headers := make(http.Header)
	switch {
	case req.Method == http.MethodPost && p == "/api/v1/auth/token":
		body = `{"access_token":"fixture","expires_in":3600}`
	case p == "/card-bucket/card-key" && (req.Method == http.MethodHead || req.Method == http.MethodGet):
		body = "card-probe-content"
		headers.Set("Content-Length", strconv.Itoa(len(body)))
		headers.Set("Last-Modified", "Tue, 20 Oct 2026 10:00:00 GMT")
		headers.Set("ETag", `"fixture"`)
		if req.Method == http.MethodHead {
			body = ""
		}
	case req.Method != http.MethodGet:
		return nil, fmt.Errorf("unexpected card request: %s %s", req.Method, p)
	case req.URL.Host == "ar.api.cloud.ru" && strings.HasSuffix(p, "/"+readOtherID) && req.URL.Query().Get("projectId") == readCardProjectID:
		return &http.Response{StatusCode: http.StatusNotFound, Header: headers, Body: io.NopCloser(strings.NewReader(`{"message":"not found"}`)), Request: req}, nil
	case strings.HasSuffix(p, "/"+readOtherID):
		// A foreign card is readable by ID, but absent from the project's
		// lists. Node pools and DNS records inherit their parent's project.
		body = fmt.Sprintf(`{"id":%[1]q,"name":"foreign-card-name","type":"private","project_id":%[2]q,"projectId":%[2]q,"project":{"id":%[2]q},"clusterId":%[1]q,"publicZoneId":%[1]q}`, readOtherID, readOtherProject)
	case p == "/api/v1/vms", p == "/api/v1/disks":
		body = `{"items":[],"total":0}`
	case p == "/v1/clusters":
		body = `{"clusters":[]}`
	case p == "/v1/privateZones":
		body = `{"zones":[]}`
	case p == "/api/v1/vms/"+readCardID:
		body = `{"id":"` + readCloudID + `","name":"card-probe-name","state":"running","image":{"name":"card-probe-image","id":"00000000-0000-4000-8000-000000000084"},` +
			`"interfaces":[{"id":"00000000-0000-4000-8000-000000000085","name":"card-probe-nic","type":"regular","primary":true,"ip_address":"192.0.2.41","floating_ip":{"ip_address":"198.51.100.91"}}],` +
			`"flavor":{"name":"card-probe-flavor","id":"` + readFlavorID + `","cpu":13,"ram":37}}`
	case p == "/api/v1/images/"+readCardID:
		body = `{"id":"` + readCloudID + `","name":"card-probe-name","display_name":"card-probe-display","description":"card-probe-description","type":"private","os":"linux","status":"created","created_time":"2026-01-21T11:23:52Z","min_cpu":13,"min_ram":37,"min_disk":59}`
	case p == "/api/v1/images":
		body = "[" + card + "]"
	case p == "/api/v1/interfaces":
		body = `[{"id":"00000000-0000-4000-8000-000000000085","name":"card-probe-nic","ip_address":"192.0.2.41","state":"created","type":"regular","vm":{"id":"` + readCloudID + `"},"subnet":{"id":"00000000-0000-4000-8000-000000000087","name":"card-probe-subnet"},"security_groups":[{"id":"00000000-0000-4000-8000-000000000088","name":"card-probe-group","state":"created"}]},` +
			`{"id":"` + readInterfaceID + `","name":"card-probe-name","description":"card-probe-description","ip_address":"192.0.2.42","state":"created","type":"regular","primary":true,` +
			`"created_time":"2026-01-21T11:23:52Z","modified_time":"2026-01-22T12:00:00Z",` +
			`"vm":{"id":"00000000-0000-4000-8000-000000000083","name":"card-probe-vm","state":"running"},` +
			`"subnet":{"id":"00000000-0000-4000-8000-000000000087","name":"card-probe-subnet","subnet_address":"192.0.2.0/24","state":"created","routed_network":true},` +
			`"floating_ip":{"id":"00000000-0000-4000-8000-000000000086","name":"card-probe-fip","ip_address":"198.51.100.92","state":"in_use"},` +
			`"security_groups":[{"id":"00000000-0000-4000-8000-000000000088","name":"card-probe-group","state":"created"}],` +
			`"allowed_address_pairs":[{"ip_address":"192.0.2.99","mac_address":"02:00:00:00:00:99"}]}]`
	case p == "/api/v1/availability-zones":
		body = "[]"
	case p == "/v1/publicZones":
		body = `{"zones":[` + card + `]}`
	case p == "/api/v1/backups/"+readCardID:
		body = `{"id":"` + readCloudID + `","name":"card-probe-name","description":"card-probe-description","size":259,"tags":[{"name":"card-probe-tag"}],` +
			`"state":"created","type":"full","created_at":"2026-11-12T10:00:00Z","last_restore_time":"2026-11-13T10:00:00Z",` +
			`"resource":{"resource_type":"disk","resource_id":"00000000-0000-4000-8000-000000000086","resource_exists":true,"resource_state":{"name":"card-probe-source","size":37}}}`
	case p == "/v3/nodePools/"+readCardID:
		body = `{"id":"` + readCloudID + `","name":"card-probe-name","zone":"ru.AZ-1","version":"v1.31.4","status":"OBJECT_STATUS_RUNNING",` +
			`"networkConfiguration":{"nodesSubnetId":"00000000-0000-4000-8000-000000000087","securityGroupId":"00000000-0000-4000-8000-000000000088"},` +
			`"versionUpgrade":{"availableVersions":["v1.32.1"]},"machineConfiguration":{"disk":{"typeName":"SSD","size":97},"flavor":{"name":"card-probe-flavor","cpu":13,"ram":37}}}`
	case p == "/v2/secret/card/path":
		body = `{"secret":` + card + `}`
	case p == "/v2/containers/card-app":
		body = card
	case p == "/api/v1/disks/"+readCloudID, p == "/api/v1/disks/"+readCardID:
		body = `{"id":"` + readCloudID + `","name":"card-probe-name","size":259,"state":"in_use","description":"card-probe-description",` +
			`"serial_id":"card-probe-serial","bootable":false,"readonly":true,"shared":false,"encrypted":true,` +
			`"disk_type":{"name":"card-probe-type"},"availability_zone":{"name":"card-probe-zone"},"tags":[{"name":"card-probe-tag"}],` +
			`"project":{"id":"` + readCardProjectID + `"},"vms":[{"id":"00000000-0000-4000-8000-000000000083","name":"card-probe-vm","primary":false,"state":"running"}]}`
	case p == "/api/v1/disks/"+readPartialDiskID:
		body = `{"id":"` + readPartialDiskID + `","name":"data\nline","serial_id":"serial\u001b[0m","encrypted":false,"vms":[]}`
	case strings.HasSuffix(p, "/"+readCardID):
		body = card
	default:
		return nil, fmt.Errorf("missing card fixture: %s", req.URL)
	}
	// Keep the cloud's actual string values as an independent oracle. A
	// new field from the same response then needs no extra marker case.
	if f.responses != nil && req.Method == http.MethodGet {
		if err := json.NewEncoder(f.responses).Encode(body); err != nil {
			return nil, err
		}
	}
	return &http.Response{StatusCode: http.StatusOK, Header: headers, Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
}

// cli.Main can call os.Exit. Run each invocation with an isolated profile
// and replace the common transport before the CLI constructs its clients.
func TestReadCardCLIHelper(t *testing.T) {
	if len(os.Args) >= 4 && os.Args[2] == "--" && os.Getenv("EVO_TEST_READ_CARD") == "1" {
		transport := readCardTransport{}
		if slices.Contains(os.Args[3:], "--json") {
			record, err := os.Create("card-responses.jsonl")
			if err != nil {
				t.Fatal(err)
			}
			defer record.Close()
			transport.responses = record
		}
		httpretry.DefaultBase = transport
		os.Args = append([]string{"evo"}, os.Args[3:]...)
		cli.Main("test", "", "")
	}
}

func readCardArguments(tool tools.Tool) ([]string, map[string]any) {
	line := []string{tool.CLI.Group, tool.CLI.Verb}
	args := map[string]any{}
	for _, spec := range tool.CLI.Args {
		if strings.HasSuffix(spec, "?") {
			continue
		}
		name, _, _ := strings.Cut(spec, "|")
		value := readCardID
		switch name {
		case "disk_id":
			// A disk card must confirm the requested ID. The other selector
			// still returns this body to exercise rejection of a swapped card.
			value = readCloudID
		case "interface_id":
			// Interface cards filter the project's list by exact ID, so keep
			// its fixture ID distinct from readCardID.
			value = readInterfaceID
		case "bucket":
			value = "card-bucket"
		case "key":
			value = "card-key"
		case "name":
			value = "card-app"
		case "path":
			value = "card/path"
		}
		line = append(line, value)
		args[name] = value
	}
	for _, group := range readCardRequirements(tool) {
		if slices.ContainsFunc(group, func(name string) bool { return args[name] != nil }) {
			continue
		}
		name := group[0]
		flag := tool.CLI.Rename[name]
		if flag == "" {
			flag = strings.ReplaceAll(name, "_", "-")
		}
		line = append(line, "--"+flag, readCardID)
		args[name] = readCardID
	}
	return line, args
}

func runReadCardCLI(t *testing.T, dir, stdin string, args ...string) string {
	t.Helper()
	return runReadCardCLIIn(t, "en", dir, stdin, args...)
}

func runReadCardCLIIn(t *testing.T, lang, dir, stdin string, args ...string) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestReadCardCLIHelper$", "--"}, args...)...)
	cmd.Dir = dir
	cmd.Env = []string{"EVO_TEST_READ_CARD=1", "EVO_LANG=" + lang, "COLUMNS=240", "GORACE=atexit_sleep_ms=0",
		"HOME=" + dir, "CLOUDRU_CONFIG_DIR=" + filepath.Join(dir, "config"),
		"CLOUDRU_PROJECT_ID=" + readCardProjectID, "CLOUDRU_KEY_ID=test", "CLOUDRU_SECRET=test",
		"CLOUDRU_S3_ACCESS_KEY=test", "CLOUDRU_S3_SECRET_KEY=test"}
	cmd.Stdin = strings.NewReader(stdin)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		t.Fatalf("%v: %v, stdout %s, stderr %s", args, err, out, stderr.String())
	}
	return string(out)
}

func TestDiskAndVMCardValuesInRussianCLI(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		args []string
		want []string
	}{
		{[]string{"disk", "get", readCloudID}, []string{readCloudID, "card-probe-name", "259", "in_use", "нет", "да", "card-probe-type", "card-probe-zone", "card-probe-serial", "00000000-0000-4000-8000-000000000083", "card-probe-vm", "running"}},
		{[]string{"disk", "get", readPartialDiskID}, []string{readPartialDiskID, "data line", "serial", "нет", "shared", "в неожиданном формате"}},
		{[]string{"vm", "get", readCardID}, []string{readFlavorID, "card-probe-flavor", "card-probe-group", "card-probe-subnet"}},
		{[]string{"vm", "get", readCardID, "--light"}, []string{readFlavorID, "card-probe-flavor", "not_checked"}},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			got := runReadCardCLIIn(t, "ru", dir, "", tc.args...)
			if strings.ContainsAny(got, "\033\r") || strings.Contains(got, "data\nline") {
				t.Errorf("cloud text changed the terminal layout: %q", got)
			}
			for _, value := range tc.want {
				if !strings.Contains(got, value) {
					t.Errorf("missing %q in %s", value, got)
				}
			}
		})
	}
}

func TestDiskCardRejectsSwappedIdentity(t *testing.T) {
	tool, ok := tools.New(nil).Lookup("disk_get")
	if !ok {
		t.Fatal("disk_get missing from registry")
	}
	answer, failed := callReadCardMCP(t, t.TempDir(), tool, map[string]any{"disk_id": readCardID})
	if !failed || strings.Contains(fmt.Sprint(answer), "card-probe-") {
		t.Fatalf("disk read returned details for another ID: %v", answer)
	}
}

func callReadCardMCP(t *testing.T, dir string, tool tools.Tool, args map[string]any, flags ...string) (map[string]any, bool) {
	t.Helper()
	call, err := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": tool.Name, "arguments": args}})
	if err != nil {
		t.Fatal(err)
	}
	lines := `{"jsonrpc":"2.0","id":0,"method":"initialize","params":{}}` + "\n" + string(call) + "\n"
	out := runReadCardCLI(t, dir, lines, append([]string{"mcp", "--toolsets", tool.Group}, flags...)...)
	for line := range strings.SplitSeq(strings.TrimSpace(out), "\n") {
		var reply struct {
			ID     int
			Result struct {
				IsError bool
				Content []struct{ Text string }
			}
		}
		if err := json.Unmarshal([]byte(line), &reply); err != nil {
			t.Fatal(err)
		}
		if reply.ID != 1 {
			continue
		}
		var result map[string]any
		if len(reply.Result.Content) != 1 || json.Unmarshal([]byte(reply.Result.Content[0].Text), &result) != nil {
			t.Fatalf("%s: malformed tool reply: %s", tool.Name, line)
		}
		return result, reply.Result.IsError
	}
	t.Fatalf("%s: no tools/call reply", tool.Name)
	return nil, false
}

func checkReadCardOutput(t *testing.T, tool tools.Tool, known readCardGaps) {
	t.Helper()
	line, args := readCardArguments(tool)
	if tool.Name == "dns_zone_get" {
		// Read the card directly; the DNS visibility lookup joins on its ID.
		line = append(line, "--type", "public")
		args["type"] = "public"
	}
	dir := t.TempDir()
	mcp, isError := callReadCardMCP(t, dir, tool, args)
	if isError {
		t.Fatalf("%s: expected a successful card, got %v", tool.Name, mcp)
	}
	var answer map[string]any
	if err := json.Unmarshal([]byte(runReadCardCLI(t, dir, "", append(line, "--json")...)), &answer); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(answer, mcp) {
		t.Fatalf("%s: CLI JSON %v differs from MCP %v", tool.Name, answer, mcp)
	}
	human := runReadCardCLI(t, dir, "", line...)
	if json.Valid([]byte(human)) {
		t.Fatalf("%s printed raw JSON as its human view", tool.Name)
	}

	marked, _ := answer["_untrusted"].([]any)
	cloud := readCardCloudStrings(t, dir)
	rows := map[string]string{}
	for line := range strings.SplitSeq(human, "\n") {
		label, value, _ := strings.Cut(strings.TrimSpace(line), " ")
		rows[label] = strings.TrimSpace(value)
	}
	seen := false
	got := readCardGaps{}
	for field, v := range answer {
		if field == "_untrusted" {
			continue
		}
		// The image card translates readiness and gives the equivalent CLI
		// creation command in place of its agent-only tool name.
		where := human
		if tool.Name == "image_get" {
			switch field {
			case "ready":
				if v != false || !strings.Contains(human, "ready in no zone") {
					t.Error("expected an image ready in no zone")
				}
				continue
			case "create":
				create, ok := v.(map[string]any)
				if !ok || create["tool"] != "provision" || create["cli"] == nil {
					t.Fatalf("image has no matching VM creation commands: %v", v)
				}
				delete(create, "tool")
			}
		} else {
			var ok bool
			where, ok = rows[field]
			if !ok {
				// A reference name and its ID can share the ID's row.
				base := strings.TrimSuffix(field, "_name")
				where, ok = rows[base+"_id"]
				if !ok && base != field {
					where, ok = rows[base]
				}
			}
			if !ok {
				t.Errorf("%s: JSON field %s has no human row", tool.Name, field)
			}
		}
		for _, value := range readCardValues(readCardPointer("", field), v) {
			leaf := fmt.Sprint(value.value)
			if strings.Contains(leaf, "card-probe-") {
				seen = true
			}
			if s, ok := value.value.(string); ok && (cloud[s] || strings.Contains(s, "card-probe-")) && !slices.Contains(marked, any(field)) {
				got["untrusted"+value.path] = "unmarked cloud text"
			}
			if !strings.Contains(where, leaf) {
				got["human"+value.path] = "missing from human output"
			}
		}
	}
	if !seen {
		t.Fatalf("%s: successful card did not return a fixture value: %+v", tool.Name, answer)
	}
	known.verify(t, got)
}

// Read only strings supplied by successful resource reads. A number or a
// boolean has no text to interpret; a string that looks like either still does.
func readCardCloudStrings(t *testing.T, dir string) map[string]bool {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, "card-responses.jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	records := strings.TrimSpace(string(data))
	if records == "" {
		t.Fatal("no cloud GET responses recorded for the successful resource card in card-responses.jsonl")
	}
	out := map[string]bool{}
	for line := range strings.SplitSeq(records, "\n") {
		var body string
		if err := json.Unmarshal([]byte(line), &body); err != nil {
			t.Fatal(err)
		}
		if body == "" {
			t.Fatal("empty cloud GET response in card-responses.jsonl")
		}
		var value any
		if json.Unmarshal([]byte(body), &value) != nil {
			value = body
		}
		for _, leaf := range readCardValues("", value) {
			if s, ok := leaf.value.(string); ok {
				out[s] = true
			}
		}
	}
	if out[readCardID] {
		t.Fatal("cloud GET fixture reused the input selector as response data")
	}
	return out
}

type readCardLeaf struct {
	path  string
	value any
}

func readCardPointer(parent, key string) string {
	return parent + "/" + strings.ReplaceAll(strings.ReplaceAll(key, "~", "~0"), "/", "~1")
}

// Keep the full path so one missing nested field cannot excuse a sibling.
func readCardValues(path string, v any) []readCardLeaf {
	var values []readCardLeaf
	switch x := v.(type) {
	case map[string]any:
		for key, item := range x {
			values = append(values, readCardValues(readCardPointer(path, key), item)...)
		}
	case []any:
		for i, item := range x {
			values = append(values, readCardValues(path+"/"+strconv.Itoa(i), item)...)
		}
	case string:
		if x != "" {
			values = append(values, readCardLeaf{path, x})
		}
	case float64, bool:
		values = append(values, readCardLeaf{path, x})
	}
	return values
}
