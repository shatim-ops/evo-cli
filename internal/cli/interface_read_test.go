// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/mcp"
	"github.com/shatim-ops/evo-cli/internal/output"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

func callIfaceMCP(t *testing.T, tool string, args map[string]any) (string, bool) {
	t.Helper()
	s := mcp.New(toolEngine, "test")
	declareStateDir(s)
	raw := stdioRaw(t, s, tool, args)
	ans, _ := roDecode(t, raw)
	if ans.rpcErr != "" {
		t.Fatalf("MCP %s RPC error: %s", tool, ans.rpcErr)
	}
	return ans.text, ans.isErr
}

// TestVPCInterfacesReadOnly_D6_D13_D14 checks bilingual CLI rendering (D6),
// CLI-MCP parity (D13), and machine-readable contract / error / untrusted
// parity (D14) for list_interfaces and interface_get.
func TestVPCInterfacesReadOnly_D6_D13_D14(t *testing.T) {
	_, fake := withJSONWorld(t)
	defer i18n.SetLang(i18n.Lang())

	// D6 EN list: shows both attached and free interfaces.
	i18n.SetLang(i18n.EN)
	fake.reset()
	newProcess()
	code, out, errOut := runCLI(t, "", "vpc", "interfaces")
	if code != 0 {
		t.Fatalf("D6/D13 evo vpc interfaces failed: code=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{parityRunningNIC, "api-nic", "192.0.2.7", "203.0.113.10", "api", parityFreeNIC, "spare-nic", "192.0.2.9", "true", "false"} {
		if !strings.Contains(out, want) {
			t.Errorf("D6 EN list missing %q:\n%s", want, out)
		}
	}

	// D6 RU list: Russian headers and да/нет for free/primary.
	i18n.SetLang(i18n.RU)
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "vpc", "interfaces")
	if code != 0 {
		t.Fatalf("D6 RU evo vpc interfaces failed: code=%d stderr=%s", code, errOut)
	}
	for _, want := range []string{"Свободен", "ВМ", "Подсеть", "Группы безопасности", "да", "нет", "spare-nic", "api-nic"} {
		if !strings.Contains(out, want) {
			t.Errorf("D6 RU list missing %q:\n%s", want, out)
		}
	}

	// D13/D14 CLI --json vs MCP parity for list_interfaces and interface_get.
	i18n.SetLang(i18n.EN)
	fake.reset()
	newProcess()
	code, cliListJSON, errOut := runCLI(t, "", "--json", "vpc", "interfaces")
	if code != 0 {
		t.Fatalf("D13/D14 evo vpc interfaces --json failed: code=%d stderr=%s", code, errOut)
	}
	mcpList, mcpListErr := callIfaceMCP(t, "list_interfaces", map[string]any{})
	if mcpListErr {
		t.Fatalf("D13/D14 MCP list_interfaces failed: %s", mcpList)
	}
	if strings.TrimSpace(cliListJSON) != strings.TrimSpace(mcpList) {
		t.Errorf("D13/D14 CLI --json list_interfaces != MCP:\nCLI: %s\nMCP: %s", cliListJSON, mcpList)
	}

	fake.reset()
	newProcess()
	code, cliCardJSON, errOut := runCLI(t, "", "--json", "vpc", "interface-get", parityRunningNIC)
	if code != 0 {
		t.Fatalf("D13/D14 evo vpc interface-get --json failed: code=%d stderr=%s", code, errOut)
	}
	mcpCard, mcpCardErr := callIfaceMCP(t, "interface_get", map[string]any{"interface_id": parityRunningNIC})
	if mcpCardErr {
		t.Fatalf("D13/D14 MCP interface_get failed: %s", mcpCard)
	}
	if strings.TrimSpace(cliCardJSON) != strings.TrimSpace(mcpCard) {
		t.Errorf("D13/D14 CLI --json interface_get != MCP:\nCLI: %s\nMCP: %s", cliCardJSON, mcpCard)
	}

	// Filter --free returns only the free interface.
	i18n.SetLang(i18n.EN)
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interfaces", "--free")
	if code != 0 {
		t.Fatalf("D13/D14 evo vpc interfaces --free failed: code=%d stderr=%s", code, errOut)
	}
	var filtered map[string]any
	if err := json.Unmarshal([]byte(out), &filtered); err != nil {
		t.Fatalf("D14 invalid JSON: %v\n%s", err, out)
	}
	rows, _ := filtered["interfaces"].([]any)
	if len(rows) != 1 || rows[0].(map[string]any)["id"] != parityFreeNIC {
		t.Fatalf("D13/D14 --free returned %v, want only %s", rows, parityFreeNIC)
	}

	// Card for free interface: no panic, shows free=true and empty pairs.
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interface-get", parityFreeNIC)
	if code != 0 {
		t.Fatalf("D13/D14 evo vpc interface-get free failed: code=%d stderr=%s", code, errOut)
	}
	var freeCard map[string]any
	if err := json.Unmarshal([]byte(out), &freeCard); err != nil {
		t.Fatalf("D14 invalid JSON: %v\n%s", err, out)
	}
	if freeCard["free"] != true || freeCard["vm"] != nil {
		t.Fatalf("D14 free card mismatch: %v", freeCard)
	}

	// Missing UUID -> exit 4 (NOT_FOUND).
	fake.reset()
	newProcess()
	code, _, errOut = runCLI(t, "", "vpc", "interface-get", "00000000-0000-4000-8000-000000000999")
	if code != 4 {
		t.Fatalf("D14 missing interface exit=%d, want 4; stderr=%s", code, errOut)
	}

	// Malformed UUID -> exit 1 (USAGE).
	fake.reset()
	newProcess()
	code, _, errOut = runCLI(t, "", "vpc", "interface-get", "not-a-uuid")
	if code != 1 {
		t.Fatalf("D14 malformed interface exit=%d, want 1; stderr=%s", code, errOut)
	}

	// Uppercase UUID -> matches existing interface.
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interface-get", strings.ToUpper(parityFreeNIC))
	if code != 0 {
		t.Fatalf("D13/D14 uppercase interface-get failed: code=%d stderr=%s", code, errOut)
	}
	var upperCard map[string]any
	if err := json.Unmarshal([]byte(out), &upperCard); err != nil {
		t.Fatalf("D14 invalid JSON: %v\n%s", err, out)
	}
	if upperCard["id"] != parityFreeNIC {
		t.Fatalf("D14 uppercase interface-get id = %v, want %s", upperCard["id"], parityFreeNIC)
	}

	// Filtered JSON includes "filters" in "_untrusted".
	fake.reset()
	newProcess()
	code, out, errOut = runCLI(t, "", "--json", "vpc", "interfaces", "--security-group", "00000000-0000-0000-0000-0000000000c1")
	if code != 0 {
		t.Fatalf("D13/D14 evo vpc interfaces --security-group failed: code=%d stderr=%s", code, errOut)
	}
	var sgFiltered map[string]any
	if err := json.Unmarshal([]byte(out), &sgFiltered); err != nil {
		t.Fatalf("D14 invalid JSON: %v\n%s", err, out)
	}
	untrusted, _ := sgFiltered["_untrusted"].([]any)
	if !slices.Contains(untrusted, any("filters")) || !slices.Contains(untrusted, any("interfaces")) {
		t.Fatalf("D14 filtered interfaces _untrusted = %v, want filters and interfaces", untrusted)
	}
}

func TestCLIAndMCP_OmittedVMReportedUnknownNotFree(t *testing.T) {
	w, _ := withJSONWorld(t)
	defer i18n.SetLang(i18n.Lang())

	const omittedVMNIC = "00000000-0000-4000-8000-0000000000fa"
	origExtra := w.rt.extra
	w.rt.extra = func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "compute.api.cloud.ru" && r.URL.Path == "/api/v1/interfaces" && r.Method == http.MethodGet {
			body := `{"items":[` +
				`{"id":"` + parityRunningNIC + `","name":"api-nic","ip_address":"192.0.2.7","state":"created","type":"regular","vm":{"id":"` + parityRunningVM + `","name":"api","state":"running"},"security_groups":[]},` +
				`{"id":"` + parityFreeNIC + `","name":"spare-nic","ip_address":"192.0.2.9","state":"created","type":"regular","vm":null,"security_groups":[]},` +
				`{"id":"` + omittedVMNIC + `","name":"omitted-vm-nic","ip_address":"192.0.2.11","state":"created","type":"regular","security_groups":[]}` +
				`],"total":3}`
			return contractRT{status: http.StatusOK, body: body}.RoundTrip(r)
		}
		if origExtra != nil {
			return origExtra(r)
		}
		return nil, nil
	}

	// EN CLI table shows "unknown" for omitted vm row.
	i18n.SetLang(i18n.EN)
	newProcess()
	code, enOut, errOut := runCLI(t, "", "vpc", "interfaces")
	if code != 0 {
		t.Fatalf("D6 EN vpc interfaces failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(enOut, "omitted-vm-nic") || !strings.Contains(enOut, "unknown") {
		t.Fatalf("D6 EN vpc interfaces missing unknown status for omitted vm:\n%s", enOut)
	}

	// RU CLI table shows "неизвестно" for omitted vm row.
	i18n.SetLang(i18n.RU)
	newProcess()
	code, ruOut, errOut := runCLI(t, "", "vpc", "interfaces")
	if code != 0 {
		t.Fatalf("D6 RU vpc interfaces failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(ruOut, "omitted-vm-nic") || !strings.Contains(ruOut, "неизвестно") {
		t.Fatalf("D6 RU vpc interfaces missing неизвестно status for omitted vm:\n%s", ruOut)
	}

	// CLI --free --json selects ONLY explicit vm:null, never omitted vm.
	i18n.SetLang(i18n.EN)
	newProcess()
	code, freeOut, errOut := runCLI(t, "", "--json", "vpc", "interfaces", "--free")
	if code != 0 {
		t.Fatalf("D13/D14 vpc interfaces --free failed: code=%d stderr=%s", code, errOut)
	}
	var freePayload map[string]any
	if err := json.Unmarshal([]byte(freeOut), &freePayload); err != nil {
		t.Fatalf("D14 invalid JSON: %v\n%s", err, freeOut)
	}
	freeRows, _ := freePayload["interfaces"].([]any)
	if len(freeRows) != 1 || freeRows[0].(map[string]any)["id"] != parityFreeNIC {
		t.Fatalf("D13/D14 CLI --free returned %v, want only %s", freeRows, parityFreeNIC)
	}

	// CLI --free=false --json selects ONLY attached vm, never omitted vm.
	newProcess()
	code, attachedOut, errOut := runCLI(t, "", "--json", "vpc", "interfaces", "--free=false")
	if code != 0 {
		t.Fatalf("D13/D14 vpc interfaces --free=false failed: code=%d stderr=%s", code, errOut)
	}
	var attachedPayload map[string]any
	if err := json.Unmarshal([]byte(attachedOut), &attachedPayload); err != nil {
		t.Fatalf("D14 invalid JSON: %v\n%s", err, attachedOut)
	}
	attachedRows, _ := attachedPayload["interfaces"].([]any)
	if len(attachedRows) != 1 || attachedRows[0].(map[string]any)["id"] != parityRunningNIC {
		t.Fatalf("D13/D14 CLI --free=false returned %v, want only %s", attachedRows, parityRunningNIC)
	}

	// CLI card (--json, EN, RU) and MCP card for omitted vm match and show unknown + not_checked.
	newProcess()
	code, cardJSON, errOut := runCLI(t, "", "--json", "vpc", "interface-get", omittedVMNIC)
	if code != 0 {
		t.Fatalf("D13/D14 vpc interface-get omitted vm failed: code=%d stderr=%s", code, errOut)
	}
	var card map[string]any
	if err := json.Unmarshal([]byte(cardJSON), &card); err != nil {
		t.Fatalf("D14 invalid JSON: %v\n%s", err, cardJSON)
	}
	if card["free"] != "unknown" || card["vm"] != nil || card["not_checked"] == nil {
		t.Fatalf("D14 CLI card for omitted vm = %v, want free=unknown and not_checked", card)
	}
	mcpCard, mcpErr := callIfaceMCP(t, "interface_get", map[string]any{"interface_id": omittedVMNIC})
	if mcpErr || strings.TrimSpace(mcpCard) != strings.TrimSpace(cardJSON) {
		t.Fatalf("D13/D14 MCP card != CLI --json card (err=%v):\nCLI: %s\nMCP: %s", mcpErr, cardJSON, mcpCard)
	}
	i18n.SetLang(i18n.RU)
	newProcess()
	code, ruCardOut, errOut := runCLI(t, "", "vpc", "interface-get", omittedVMNIC)
	if code != 0 {
		t.Fatalf("D6 RU vpc interface-get omitted vm failed: code=%d stderr=%s", code, errOut)
	}
	if !strings.Contains(ruCardOut, "неизвестно") || !strings.Contains(ruCardOut, "not_checked") {
		t.Fatalf("D6 RU card for omitted vm missing неизвестно/not_checked:\n%s", ruCardOut)
	}
}

func TestRenderAnswer_SelectionLineSanitizesHostileFilterCloudNames(t *testing.T) {
	hostileSG := "shared-sg\nFAKE\rLINE\x1b[31m\u202eBIDI\u2028SEP\u200bZW (" + parityAppSG + ")"
	hostileSubnet := "sub\x1b[2J\u2029PARA (" + paritySubnet + ")"
	payload, err := json.Marshal(map[string]any{
		"interfaces": []map[string]any{
			{"id": parityRunningNIC, "name": "api-nic", "state": "created"},
		},
		"filters": map[string]any{
			"security_group": hostileSG,
			"subnet":         hostileSubnet,
		},
		"count":       1,
		"total":       2,
		"filtered_by": "evo",
		"_untrusted":  []string{"interfaces", "filters"},
	})
	if err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	p := output.NewWithWriter(&buf, output.ModeText, false)
	if err := renderAnswer(p, &buf, string(payload), tableView{Columns: []string{"id", "name", "state"}}); err != nil {
		t.Fatal(err)
	}
	rendered := buf.String()
	if why := unclean(rendered); why != "" {
		t.Fatalf("selection line printed unsanitized cloud text (%s):\n%q", why, rendered)
	}
	firstLine, _, _ := strings.Cut(rendered, "\n")
	if !strings.Contains(firstLine, "security_group") || !strings.Contains(firstLine, "subnet") || strings.Contains(firstLine, "\x1b") || strings.Contains(firstLine, "\r") {
		t.Fatalf("unexpected selection line: %q", firstLine)
	}
}

type hostileIfaceCompletionCloud struct{ previewCloud }

func (hostileIfaceCompletionCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return []*provision.Subnet{
		{ID: paritySubnet, Name: "ops\tblue", SubnetAddress: "192.0.2.0/24", State: "created"},
		{ID: "00000000-0000-0000-0000-0000000000b2", Name: "ops blue", SubnetAddress: "192.0.3.0/24", State: "created"},
	}, nil
}

func (hostileIfaceCompletionCloud) ListInterfaces(context.Context, string) ([]*provision.Interface, error) {
	return []*provision.Interface{
		{
			ID:             parityRunningNIC,
			Name:           "api\x1b[31m-nic\r\nFAKE\tTAB\u202eBIDI\u200b",
			IPAddress:      "192.0.2.7",
			State:          "created",
			Type:           "regular",
			VM:             &provision.InterfaceVM{ID: parityRunningVM, Name: "api", State: "running"},
			SecurityGroups: []provision.InterfaceGroup{},
		},
		{
			ID:             parityFreeNIC,
			Name:           "spare-nic",
			IPAddress:      "192.0.2.9",
			State:          "created",
			Type:           "regular",
			SecurityGroups: []provision.InterfaceGroup{},
		},
	}, nil
}

func TestCLI_InterfaceCompletionSanitizesNoteAndSkipsTgCreate(t *testing.T) {
	withCloud(t, hostileIfaceCompletionCloud{})
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")

	runComplete := func(args ...string) string {
		t.Helper()
		root := newRootCmd()
		root.SetArgs(append([]string{"__complete"}, args...))
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&bytes.Buffer{})
		if err := root.Execute(); err != nil {
			t.Fatalf("__complete %v: %v", args, err)
		}
		return out.String()
	}

	// tg create --interface-id must not offer project-wide interfaces (free or other VM's).
	tgOut := runComplete("tg", "create", "--interface-id", "")
	if strings.Contains(tgOut, parityRunningNIC) || strings.Contains(tgOut, parityFreeNIC) {
		t.Fatalf("tg create --interface-id must not complete project-wide interfaces:\n%s", tgOut)
	}

	// vpc interface-get completes project interfaces and strips ESC/control/bidi chars from Cobra completion output.
	nicOut := runComplete("vpc", "interface-get", "")
	if !strings.Contains(nicOut, parityRunningNIC+"\t") || !strings.Contains(nicOut, parityFreeNIC+"\tspare-nic") {
		t.Fatalf("vpc interface-get completion missing expected interface entries:\n%q", nicOut)
	}
	if why := unclean(strings.ReplaceAll(nicOut, "\t", " ")); why != "" {
		t.Fatalf("completion output contained unsafe characters (%s): %q", why, nicOut)
	}
	if strings.Contains(nicOut, "\x1b") || strings.Contains(nicOut, "\r") || strings.Contains(nicOut, "\u202e") || strings.Contains(nicOut, "\u200b") {
		t.Fatalf("completion output leaked control/format characters: %q", nicOut)
	}

	// vpc interfaces --subnet must not rewrite "ops\tblue" into a duplicate "ops blue" value,
	// while still completing the first subnet by its UUID with a sanitized note.
	subOut := runComplete("vpc", "interfaces", "--subnet", "")
	if !strings.Contains(subOut, paritySubnet+"\tops blue") {
		t.Fatalf("subnet completion missing UUID candidate for TAB-named subnet:\n%q", subOut)
	}
	if strings.Contains(subOut, "ops blue\t"+paritySubnet) {
		t.Fatalf("subnet completion rewrote ops\\tblue into ops blue pointing to the first subnet:\n%q", subOut)
	}
	if count := strings.Count(subOut, "ops blue\t00000000-0000-0000-0000-0000000000b2"); count != 1 {
		t.Fatalf("subnet completion expected exactly one ops blue candidate for second subnet, got %d:\n%q", count, subOut)
	}
	if why := unclean(strings.ReplaceAll(subOut, "\t", " ")); why != "" {
		t.Fatalf("subnet completion output contained unsafe characters (%s): %q", why, subOut)
	}
}

type collidingSubnetCompletionCloud struct{ previewCloud }

func (collidingSubnetCompletionCloud) ListSubnets(context.Context, string) ([]*provision.Subnet, error) {
	return []*provision.Subnet{
		{ID: paritySubnet, Name: "00000000-0000-0000-0000-0000000000b2", SubnetAddress: "192.0.2.0/24", State: "created"},
		{ID: "00000000-0000-0000-0000-0000000000b2", Name: "db-sub", SubnetAddress: "192.0.3.0/24", State: "created"},
	}, nil
}

func TestCLI_InterfaceCompletionCollisionAndLeadingSpace(t *testing.T) {
	withCloud(t, collidingSubnetCompletionCloud{})
	t.Setenv("CLOUDRU_CONFIG_DIR", t.TempDir())
	t.Setenv("CLOUDRU_KEY_ID", "00000000000000000000000000000000")
	t.Setenv("CLOUDRU_SECRET", "00000000000000000000000000000000")

	runComplete := func(verb string, args ...string) string {
		t.Helper()
		root := newRootCmd()
		root.SetArgs(append([]string{verb}, args...))
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(&bytes.Buffer{})
		if err := root.Execute(); err != nil {
			t.Fatalf("%s %v: %v", verb, args, err)
		}
		return out.String()
	}

	const secondSubnet = "00000000-0000-0000-0000-0000000000b2"
	subOut := runComplete("__complete", "vpc", "interfaces", "--subnet", "")
	if count := strings.Count(subOut, secondSubnet+"\t"); count != 1 {
		t.Fatalf("expected exactly one candidate for %s, got %d:\n%q", secondSubnet, count, subOut)
	}
	if !strings.Contains(subOut, secondSubnet+"\tdb-sub") {
		t.Fatalf("expected %s to point to db-sub:\n%q", secondSubnet, subOut)
	}
	if strings.Contains(subOut, secondSubnet+"\t"+paritySubnet) {
		t.Fatalf("ambiguous name-vs-UUID candidate leaked:\n%q", subOut)
	}
	if !strings.Contains(subOut, paritySubnet+"\t"+secondSubnet) {
		t.Fatalf("first subnet UUID candidate missing:\n%q", subOut)
	}

	// Cobra strips leading whitespace on completion values, so a leading-space
	// candidate must never be emitted by __complete or __completeNoDesc.
	var secretListCalls int
	origBase := httpretry.DefaultBase
	t.Cleanup(func() { httpretry.DefaultBase = origBase })
	httpretry.DefaultBase = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host == "secretmanager.api.cloud.ru" && r.URL.Path == "/v2/secret" {
			secretListCalls++
			body := `{"secrets":[{"id":"00000000-0000-4000-8000-00000000c001","name":"leading","path":" team/db"},{"id":"00000000-0000-4000-8000-00000000c002","name":"plain","path":"team/db"}]}`
			return contractRT{status: http.StatusOK, body: body}.RoundTrip(r)
		}
		return origBase.RoundTrip(r)
	})
	// Positive control: empty prefix offers the safe "team/db" candidate only.
	allSecretsOut := runComplete("__complete", "secret", "get", "")
	if secretListCalls == 0 {
		t.Fatal("secret completion did not query /v2/secret")
	}
	if !strings.Contains(allSecretsOut, "team/db\tplain") || strings.Contains(allSecretsOut, "leading") {
		t.Fatalf("__complete secret get \"\" = %q, want only team/db\\tplain", allSecretsOut)
	}
	for _, verb := range []string{"__complete", "__completeNoDesc"} {
		out := runComplete(verb, "secret", "get", " ")
		if strings.Contains(out, "team/db") {
			t.Fatalf("%s secret get \" \" leaked trimmed team/db candidate:\n%q", verb, out)
		}
	}
}

func TestDocsExamples_InterfacesDirectIPPublic(t *testing.T) {
	doc := string(mustReadRepo(t, "docs/mcp.md"))
	const heading = "## Сетевые интерфейсы"
	_, rest, ok := strings.Cut(doc, heading)
	if !ok {
		t.Fatalf("docs/mcp.md missing section %q", heading)
	}
	section, _, _ := strings.Cut(rest, "\n## ")
	if !strings.Contains(section, "приватный для `regular`") {
		t.Errorf("docs/mcp.md interfaces section must state private IP for regular:\n%s", section)
	}
	if !strings.Contains(section, "публичный для `direct_ip`") {
		t.Errorf("docs/mcp.md interfaces section must state public IP for direct_ip:\n%s", section)
	}
	if strings.Contains(section, "приватный для `direct_ip`") {
		t.Errorf("docs/mcp.md interfaces section falsely calls direct_ip private:\n%s", section)
	}

	r := tools.New(nil)
	listTool, ok := r.Lookup("list_interfaces")
	if !ok {
		t.Fatal("list_interfaces not registered")
	}
	for _, f := range tools.ListFilters(listTool) {
		if !strings.Contains(section, "`"+f+"`") {
			t.Errorf("docs/mcp.md interfaces section missing filter `%s`:\n%s", f, section)
		}
	}
	for _, name := range []string{"list_interfaces", "interface_get"} {
		tl, ok := r.Lookup(name)
		if !ok {
			t.Fatalf("tool %s not registered", name)
		}
		if !strings.Contains(tl.Description, "private for regular") || !strings.Contains(tl.Description, "public for direct_ip") {
			t.Errorf("%s EN description must distinguish private regular and public direct_ip: %q", name, tl.Description)
		}
		if !strings.Contains(tl.DescriptionRU, "приватный для regular") || !strings.Contains(tl.DescriptionRU, "публичный для direct_ip") {
			t.Errorf("%s RU description must distinguish private regular and public direct_ip: %q", name, tl.DescriptionRU)
		}
	}
}
