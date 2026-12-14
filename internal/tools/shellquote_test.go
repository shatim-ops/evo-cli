// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

func TestShellQuoteCLI(t *testing.T) {
	cases := []struct {
		in     string
		want   string
		wantOK bool
	}{
		{"00000000-0000-4000-8000-000000000001", "'00000000-0000-4000-8000-000000000001'", true},
		{"cl-1", "'cl-1'", true},
		{"id;seg", "'id;seg'", true},
		{"$(token)", "'$(token)'", true},
		{"`token`", "'`token`'", true},
		{"кластер 1", "'кластер 1'", true},
		{"a'$(token);b", "", false},
		{"a\u2018b", "", false},
		{"a\u2019b", "", false},
		{"a\u201ab", "", false},
		{"a\u201bb", "", false},
		{"cl-1\nline-2", "", false},
		{"cl-1\rline-2", "", false},
		{"cl-1\x1b[31m", "", false},
		{"cl-1\u202e", "", false},
		{"", "", false},
		{"cl-\xff", "", false},
	}
	for _, tc := range cases {
		got, ok := shellQuoteCLI(tc.in)
		if ok != tc.wantOK || got != tc.want {
			t.Errorf("shellQuoteCLI(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.wantOK)
		}
	}
}

func TestProvision_RU_CLIHintsSingleQuoteShellMetacharacters(t *testing.T) {
	const (
		validUUID  = "00000000-0000-4000-8000-000000000001"
		specialID  = "id;$(token)"
		quoteID    = "a'$(token);b"
		nonPrintID = "vm-1\nline-2\r\x1b[31m"
	)

	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })

	for _, phase := range []struct {
		name    string
		state   string
		timeout time.Duration
	}{
		{"timeout", "creating", 15 * time.Millisecond},
		{"failed_state", "error", time.Second},
	} {
		for _, id := range []string{validUUID, specialID, quoteID, nonPrintID} {
			t.Run(phase.name+"/"+id, func(t *testing.T) {
				cloud := &progressCloud{states: []string{phase.state}, id: id}
				text, isErr, _, _ := provisionRun(t, context.Background(), cloud, false, output.ModeText, phase.timeout,
					map[string]any{"name": "web", "confirmed": true})
				if !isErr {
					t.Fatalf("expected error, got: %s", text)
				}
				var m map[string]any
				if err := json.Unmarshal([]byte(text), &m); err != nil {
					t.Fatalf("unmarshal: %v (%s)", err, text)
				}
				msg, _ := m["error"].(string)
				for _, raw := range []string{"\n", "\r", "\x1b"} {
					if strings.Contains(msg, raw) {
						t.Errorf("error contains raw %q: %q", raw, msg)
					}
				}
				if !strings.Contains(msg, "ВМ "+quoteCloud(id)) {
					t.Errorf("prose VM id should remain quoteCloud: %q", msg)
				}
				if q, ok := shellQuoteCLI(id); ok {
					if !strings.Contains(msg, "evo vm delete "+q) {
						t.Errorf("CLI command should single-quote id: %q", msg)
					}
					if strings.Contains(msg, "evo vm delete "+quoteCloud(id)) {
						t.Errorf("CLI command must not double-quote id: %q", msg)
					}
				} else {
					if strings.Contains(msg, "evo vm delete") {
						t.Errorf("non-printable ID must not emit broken delete command: %q", msg)
					}
					if !strings.Contains(msg, "evo vm list") {
						t.Errorf("non-printable ID should guide to evo vm list: %q", msg)
					}
				}
			})
		}
	}
}

type k8sCustomIDAPI struct {
	raAPI
	resourceID string
}

func (f *k8sCustomIDAPI) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == http.MethodPost && r.URL.Path == "/v3/clusters" {
		body, _ := json.Marshal(map[string]any{
			"id":         "op-1",
			"resourceId": f.resourceID,
			"done":       false,
		})
		rec := httptest.NewRecorder()
		rec.Header().Set("Content-Type", "application/json")
		_, _ = rec.Write(body)
		return rec.Result(), nil
	}
	return f.raAPI.RoundTrip(r)
}

func TestK8sCreate_RU_NoteSingleQuotesShellMetacharacters(t *testing.T) {
	i18n.SetLang(i18n.RU)
	t.Cleanup(func() { i18n.SetLang(i18n.EN) })

	for _, tc := range []struct {
		name string
		id   string
	}{
		{"uuid", "00000000-0000-4000-8000-000000000001"},
		{"metachar", "id;$(token)"},
		{"apostrophe", "a'$(token);b"},
		{"non_printable", "cl-1\nline-2\r\x1b[31m"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &k8sCustomIDAPI{resourceID: tc.id}
			r := raRegistry(t, f, raCloud{subnets: raSubnets()}, nil)
			m, text, isErr := callNamed(t, r, "k8s_create", map[string]any{"zone": "ru.AZ-1", "cluster_sa_id": raClusterSA, "confirmed": true})
			if isErr {
				t.Fatalf("k8s_create failed: %s", text)
			}
			note, _ := m["note"].(string)
			for _, raw := range []string{"\n", "\r", "\x1b"} {
				if strings.Contains(note, raw) {
					t.Errorf("note contains raw %q: %q", raw, note)
				}
			}
			if q, ok := shellQuoteCLI(tc.id); ok {
				for _, want := range []string{"evo k8s get " + q, "evo k8s kubeconfig " + q} {
					if !strings.Contains(note, want) {
						t.Errorf("note = %q, want %q", note, want)
					}
				}
				for _, bad := range []string{"evo k8s get " + quoteCloud(tc.id), "evo k8s kubeconfig " + quoteCloud(tc.id)} {
					if strings.Contains(note, bad) {
						t.Errorf("note = %q, must not contain %q", note, bad)
					}
				}
			} else {
				if strings.Contains(note, "evo k8s get ") || strings.Contains(note, "evo k8s kubeconfig ") {
					t.Errorf("non-printable ID must not emit broken k8s commands: %q", note)
				}
				if !strings.Contains(note, quoteCloud(tc.id)) || !strings.Contains(note, "evo k8s list") {
					t.Errorf("note should show diagnostic ID and evo k8s list: %q", note)
				}
			}
		})
	}
}

func TestDBaaSCreate_RU_HintsSingleQuoteAndRejectNonPrintable(t *testing.T) {
	const (
		validUUID  = "00000000-0000-4000-8000-000000000001"
		specialID  = "id;$(token)"
		quoteID    = "a'$(token);b"
		nonPrintID = "op-1\nline-2\r\x1b[31m"
	)
	for _, svc := range []string{"kafka", "redis", "pg"} {
		if got := cliOpHintRU(svc, validUUID); got != "Ход: evo "+svc+" operation '"+validUUID+"'" {
			t.Errorf("cliOpHintRU(%s, uuid) = %q", svc, got)
		}
		if got := cliOpHintRU(svc, specialID); got != "Ход: evo "+svc+" operation 'id;$(token)'" {
			t.Errorf("cliOpHintRU(%s, special) = %q", svc, got)
		}
		for _, badID := range []string{quoteID, nonPrintID} {
			got := cliOpHintRU(svc, badID)
			if strings.Contains(got, "evo "+svc+" operation") || !strings.Contains(got, quoteCloud(badID)) || !strings.Contains(got, "evo "+svc+" list") {
				t.Errorf("cliOpHintRU(%s, %q) = %q", svc, badID, got)
			}
		}
	}
	for _, svc := range []string{"kafka", "redis"} {
		if got := clusterReadRU(svc, validUUID); got != "затем evo "+svc+" get '"+validUUID+"'" {
			t.Errorf("clusterReadRU(%s, uuid) = %q", svc, got)
		}
		if got := clusterReadRU(svc, specialID); got != "затем evo "+svc+" get 'id;$(token)'" {
			t.Errorf("clusterReadRU(%s, special) = %q", svc, got)
		}
		for _, badID := range []string{quoteID, nonPrintID} {
			got := clusterReadRU(svc, badID)
			if strings.Contains(got, "evo "+svc+" get") || !strings.Contains(got, quoteCloud(badID)) || !strings.Contains(got, "evo "+svc+" list") {
				t.Errorf("clusterReadRU(%s, %q) = %q", svc, badID, got)
			}
		}
	}
}

func TestShellQuoteCLI_RecoveryListCommandsRegistered(t *testing.T) {
	registered := make(map[string]bool, len(cliSpecs))
	for _, sp := range cliSpecs {
		registered[sp.Group+" "+sp.Verb] = true
	}
	for _, cmd := range []string{"vm list", "vpc fips", "k8s list", "kafka list", "redis list", "pg list"} {
		if !registered[cmd] {
			t.Errorf("recovery fallback command %q is not registered in cliSpecs", cmd)
		}
	}
	if registered["vpc fip-list"] {
		t.Errorf("unexpected unregistered command vpc fip-list in cliSpecs")
	}
}
