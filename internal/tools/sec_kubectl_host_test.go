// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// SEC-4: k8s_kubectl по stdio. Глагол чтения с -f/--filename, -k/--kustomize
// или --output-directory выходит за пределы кластера: «get -f https://…» —
// запрос на любой URL, «get -f <файл>» печатает файл в ошибке, «cluster-info
// dump --output-directory» пишет на хост. Такой вызов требует confirmed.
func TestKubectlReadOnly_HostFlags(t *testing.T) {
	for _, c := range []struct {
		args string
		ro   bool
	}{
		{"get pods -A", true},
		{"get pods -n kube-system -o yaml", true},
		{"logs -f deploy/web", true}, // -f у logs — это --follow
		{"logs deploy/web --follow", true},
		{"rollout status deploy/web", true},
		{"get -f https://example.invalid/x.yaml", false},
		{"get -f /etc/passwd", false},
		{"get -f=/etc/passwd", false},
		{"get -f/etc/passwd", false},
		{"get -fx", false},
		{"get -Af x", false},
		{"get --filename=/etc/passwd", false},
		{"get --filename /etc/passwd", false},
		{"describe -f manifests/", false},
		{"diff -f app.yaml", false},
		{"wait --for=condition=ready -f pod.yaml", false},
		{"rollout status -f deploy.yaml", false},
		{"get -k ./overlay", false},
		{"get -k=./overlay", false},
		{"get --kustomize=./overlay", false},
		{"cluster-info dump --output-directory /tmp/x", false},
		{"cluster-info dump --output-directory=/tmp/x", false},
		{"cluster-info dump --output_directory=/tmp/x", false},
		{"cluster-info", true},
		// После «--» слова — не флаги kubectl.
		{"get pods -- -f", true},
	} {
		if got := kubectlReadOnly(strings.Fields(c.args)); got != c.ro {
			t.Errorf("%q: read-only = %v, want %v", c.args, got, c.ro)
		}
	}
}

// onlyClusterCard: до согласия в облако уходит только чтение карточки
// кластера — превью называет по ней проект записи (namedProject).
// kubeconfig не запрашивается, kubectl не запускается, записи нет.
func onlyClusterCard(t *testing.T, f *apiFake) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, c := range f.calls {
		if c != "GET mk8s.api.cloud.ru/v3/clusters/00000000-0000-0000-0000-000000000001" {
			t.Errorf("before consent: %s", c)
		}
	}
}

// Через инструмент: без confirmed — confirmation_required, кластер не
// трогается: до согласия — только чтение его карточки в Cloud.ru.
func TestK8sKubectl_HostFlagNeedsConfirmed(t *testing.T) {
	f := &apiFake{}
	r := apiFakeRegistry(t, f)
	for _, args := range []string{"get -f https://example.invalid/x.yaml", "cluster-info dump --output-directory=/tmp/x"} {
		m, text, _ := callNamed(t, r, "k8s_kubectl", map[string]any{"cluster_id": "00000000-0000-0000-0000-000000000001", "args": args})
		if m["status"] != "confirmation_required" {
			t.Errorf("%q: %s", args, text)
		}
	}
	onlyClusterCard(t, f)
}

// REL-4: формат вывода из файла хоста (-o go-template-file=…,
// jsonpath-file=…, custom-columns-file=…) читает файл на хосте сервера, а
// --cache-dir пишет туда кэш discovery. По stdio — только с confirmed.
func TestKubectlReadOnly_OutputFileAndCacheDir(t *testing.T) {
	for _, c := range []struct {
		args string
		ro   bool
	}{
		{"get pods -o go-template-file=/etc/passwd", false},
		{"get pods -ogo-template-file=/etc/passwd", false},
		{"get pods -o=jsonpath-file=/etc/passwd", false},
		{"get pods --output=custom-columns-file=/etc/passwd", false},
		{"get pods --output custom-columns-file=/etc/passwd", false},
		{"get pods -Ao jsonpath-file=/x", false},
		{"get pods -o JSONPATH-FILE=/x", false},
		{"get pods --cache-dir=/tmp/c", false},
		{"get pods --cache-dir /tmp/c", false},
		{"get pods --cache_dir=/tmp/c", false},
		{"get pods --profile=cpu --profile-output=/tmp/p", false},
		// Обычные форматы — чтение, как раньше.
		{"get pods -o yaml", true},
		{"get pods -ojson", true},
		{"get pods -o=wide", true},
		{"get pods --output jsonpath={.items[*].metadata.name}", true},
		{"get pods -o custom-columns=NAME:.metadata.name", true},
		{"get pods --field-selector=status.phase=Running", true},
		{"logs -f deploy/web", true},
	} {
		if got := kubectlReadOnly(strings.Fields(c.args)); got != c.ro {
			t.Errorf("%q: read-only = %v, want %v", c.args, got, c.ro)
		}
	}
}

func TestK8sKubectl_OutputFileNeedsConfirmed(t *testing.T) {
	f := &apiFake{}
	r := apiFakeRegistry(t, f)
	for _, args := range []string{"get pods -o go-template-file=/etc/passwd", "get pods --cache-dir=/tmp/c"} {
		m, text, _ := callNamed(t, r, "k8s_kubectl", map[string]any{"cluster_id": "00000000-0000-0000-0000-000000000001", "args": args})
		if m["status"] != "confirmation_required" {
			t.Errorf("%q: %s", args, text)
		}
	}
	onlyClusterCard(t, f)
}

func TestKubectlReadOnly_Config(t *testing.T) {
	for _, args := range []string{
		"config view", "config current-context", "config get-contexts", "config get-clusters", "config get-users",
		"config view --minify", "config view -o json", "config view -o yaml", "config view -o jsonpath={.clusters}",
	} {
		if !kubectlReadOnly(strings.Fields(args)) {
			t.Errorf("expected read: %s", args)
		}
	}
	for _, args := range []string{
		"config", "config set", "config set-cluster", "config set-context", "config set-credentials",
		"config delete-cluster", "config delete-context", "config delete-user", "config use-context",
		"config unset", "config rename-context", "config unknown", "config -o yaml view",
		"config view --raw", "config view --raw=true", "config view --flatten", "config view --flatten=1",
		"get --raw /api/v1/secrets",
	} {
		if kubectlReadOnly(strings.Fields(args)) {
			t.Errorf("expected consent: %s", args)
		}
	}
}

func TestK8sKubectl_MintedTokenNeverReturned(t *testing.T) {
	const token = "fault-kube-token"
	origKubectl, origHelm := runKubectl, runHelm
	t.Cleanup(func() { runKubectl, runHelm = origKubectl, origHelm })
	for _, tc := range []struct {
		tool string
		args map[string]any
	}{
		{"k8s_kubectl", map[string]any{"args": "config view --raw -v=9"}},
		{"k8s_apply", map[string]any{"manifest": "kind: ConfigMap"}},
		{"k8s_helm", map[string]any{"action": "install", "release": "test", "chart": "demo/app"}},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			r := faultAPIRegistry(t, &faultAPI{})
			var calls int
			var failure error
			echo := func(kc string) (string, error) {
				calls++
				if !strings.Contains(kc, token) {
					t.Fatal("missing embedded token")
				}
				return "output " + token, failure
			}
			runKubectl = func(_ context.Context, kc, _ string, _ time.Duration, _ ...string) (string, error) { return echo(kc) }
			runHelm = func(_ context.Context, kc string, _ time.Duration, _ ...string) (string, error) { return echo(kc) }
			tc.args["cluster_id"] = faultCluster
			m, text, _ := callNamed(t, r, tc.tool, tc.args)
			if m["status"] != "confirmation_required" || calls != 0 || strings.Contains(text, token) {
				t.Fatal(text)
			}
			tc.args["confirmed"] = true
			for i, err := range []error{nil, errors.New("failure " + token)} {
				failure = err
				_, text, failed := callNamed(t, r, tc.tool, tc.args)
				if calls != i+1 || failed != (err != nil) || strings.Contains(text, token) || !strings.Contains(text, "output [redacted]") || (failed && !strings.Contains(text, "failure [redacted]")) {
					t.Fatal(text)
				}
			}
		})
	}
}
