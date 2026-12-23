// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package kubetools runs kubectl/helm against a Managed Kubernetes cluster
// using a kubeconfig passed in-memory (written to a private temp file for the
// duration of the call). It is the workload-deploy layer of the engine: cluster
// lifecycle is done via the Cloud.ru API, but deploying products INTO a cluster
// means driving kubectl/helm — the standard, battle-tested tools.
package kubetools

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// resolve finds a kubectl/helm binary even when PATH is minimal (the MCP server
// may be spawned with a sparse PATH; the binaries live in ~/.local/bin on the VM).
func resolve(name string) string {
	if p, err := exec.LookPath(name); err == nil {
		return p
	}
	home, _ := os.UserHomeDir()
	for _, c := range []string{home + "/.local/bin/" + name, "/usr/local/bin/" + name, "/usr/bin/" + name} {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return c
		}
	}
	return name // let exec fail with a clear "not found" error
}

// Available reports whether a binary is resolvable.
func Available(name string) bool {
	if _, err := exec.LookPath(name); err == nil {
		return true
	}
	home, _ := os.UserHomeDir()
	for _, c := range []string{home + "/.local/bin/" + name, "/usr/local/bin/" + name, "/usr/bin/" + name} {
		if fi, err := os.Stat(c); err == nil && !fi.IsDir() {
			return true
		}
	}
	return false
}

// run executes `name args...` with KUBECONFIG pointed at a temp file holding the
// given kubeconfig, optionally feeding stdin. Returns combined stdout+stderr.
func run(ctx context.Context, kubeconfig, stdin string, timeout time.Duration, name string, args ...string) (string, error) {
	if !Available(name) {
		return "", fmt.Errorf(i18n.T("%s not found on the host (install it in ~/.local/bin)", "%s не найден на хосте (установите в ~/.local/bin)"), name)
	}
	f, err := os.CreateTemp("", "kubecfg-*.yaml")
	if err != nil {
		return "", err
	}
	defer os.Remove(f.Name())
	// CreateTemp makes the file 0600; the token goes in only after that.
	_, err = f.WriteString(kubeconfig)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return "", fmt.Errorf(i18n.T("write kubeconfig: %w", "запись kubeconfig: %w"), err)
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(cctx, resolve(name), args...)
	cmd.Env = append(childEnv(os.Environ()), "KUBECONFIG="+f.Name())
	if stdin != "" {
		cmd.Stdin = strings.NewReader(stdin)
	}
	// kubectl and helm talk to the cluster themselves, past evo's HTTP
	// clients: their start is a write of the call (httpretry.CountWrites)
	// — a command that only reads is told too, which keeps a record, never
	// drops one.
	if err := httpretry.NoteWrite(ctx); err != nil {
		return "", err
	}
	out, err := cmd.CombinedOutput()
	if cctx.Err() == context.DeadlineExceeded {
		// Wrapped: the tool answer reads it as the cluster not answering
		// in time (API_UNREACHABLE), not as a refused call.
		return string(out), fmt.Errorf(i18n.T("%s timed out after %s: %w", "%s: тайм-аут после %s: %w"), name, timeout, context.DeadlineExceeded)
	}
	return string(out), err
}

// childEnv only forwards system, proxy and CA settings to kubectl and helm.
// run supplies its own KUBECONFIG with the cluster credentials.
//
// KUBERC=off turns off kubectl's preferences file (~/.kube/kuberc): its
// aliases and flag defaults would change what evo's kubectl commands do,
// after evo checked their arguments (release audit, R-05).
func childEnv(env []string) []string {
	out := make([]string, 0, len(env)+1)
	for _, kv := range env {
		name, _, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		name = strings.ToUpper(name)
		switch name {
		case "PATH", "HOME", "USER", "LOGNAME", "TMPDIR", "TMP", "TEMP",
			"SYSTEMROOT", "WINDIR", "COMSPEC", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "PATHEXT",
			"LANG", "TERM", "TZ", "NO_COLOR", "COLORTERM",
			"HTTPS_PROXY", "HTTP_PROXY", "NO_PROXY", "SSL_CERT_FILE", "SSL_CERT_DIR", "REQUESTS_CA_BUNDLE":
		default:
			if !strings.HasPrefix(name, "LC_") && !strings.HasPrefix(name, "XDG_") {
				continue
			}
		}
		out = append(out, kv)
	}
	return append(out, "KUBERC=off")
}

// Kubectl runs a kubectl command; stdin optional (for `apply -f -`).
func Kubectl(ctx context.Context, kubeconfig, stdin string, timeout time.Duration, args ...string) (string, error) {
	return run(ctx, kubeconfig, stdin, timeout, "kubectl", args...)
}

// Helm runs a helm command.
func Helm(ctx context.Context, kubeconfig string, timeout time.Duration, args ...string) (string, error) {
	return run(ctx, kubeconfig, "", timeout, "helm", args...)
}
