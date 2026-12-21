// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	stderrors "errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/kubetools"
	"github.com/shatim-ops/evo-cli/internal/secretsent"
)

// kubectl and helm run on the MCP server's host. Over HTTP their arguments
// come from a remote client, so the policy below keeps them on the cluster:
// no host files, no listeners on the host, no plugins from the host's PATH,
// no other API server for the cluster token, no internal URLs.

// kubectlHTTPVerbs are the built-in kubectl commands allowed over HTTP.
// Left out: plugin lookups (any other word), cp (host files), port-forward
// and proxy (listeners on the host), edit (runs an editor on the host;
// so do "apply edit-last-applied" and "create --edit", refused below),
// kustomize (host directory), attach (needs a terminal), completion, plugin,
// kuberc (local preferences file).
var kubectlHTTPVerbs = map[string]bool{
	"get": true, "describe": true, "logs": true, "log": true, "top": true,
	"version": true, "api-resources": true, "api-versions": true, "explain": true, "options": true, "help": true,
	"events": true, "cluster-info": true, "config": true, "auth": true,
	"rollout": true, "diff": true, "wait": true,
	"create": true, "expose": true, "run": true, "set": true, "delete": true,
	"scale": true, "autoscale": true, "certificate": true, "cordon": true,
	"uncordon": true, "drain": true, "taint": true, "exec": true, "debug": true,
	"apply": true, "patch": true, "replace": true, "label": true, "annotate": true,
}

// kubectlHTTPDeniedFlags read or write host files, or send the cluster token
// to another server. Names are as kubectl sees them after turning "_" into
// "-" (kubectl accepts --client_key for --client-key).
var kubectlHTTPDeniedFlags = map[string]bool{
	"kubeconfig": true, "server": true, "s": true, "token": true, "username": true,
	"password": true, "client-certificate": true, "client-key": true,
	"certificate-authority": true, "insecure-skip-tls-verify": true,
	"tls-server-name": true, "cache-dir": true, "filename": true, "f": true,
	"kustomize": true, "k": true, "profile": true, "profile-output": true,
	"log-file": true, "log-dir": true, "output-directory": true,
	// create secret tls --cert/--key read a PEM pair from the host;
	// debug --custom reads a container spec from a host file.
	"cert": true, "key": true, "ca-cert": true, "custom": true,
	// --kuberc reads a preferences file of the host: its errors tell
	// whether a path exists, and its aliases and flag defaults would act
	// on the call after this check (release audit, R-05).
	"kuberc": true,
}

// kubectlHTTPVerbosityFlags raise client-go's log level: from -v=6 kubectl
// logs API requests, from -v=8 whole response bodies (Secret data included)
// to stderr, which reaches the caller with the output.
var kubectlHTTPVerbosityFlags = map[string]bool{"v": true, "vmodule": true}

var kubectlHTTPEvoFlags = map[string]bool{
	"json": true, "yes": true, "y": true, "verbose": true,
	"no-color": true, "project-id": true, "region": true,
}

// outputArg is an -o / --output value and the 1-based word it came from.
type outputArg struct {
	val  string
	word int
}

// kubectlCheck validates k8s_kubectl arguments for the HTTP transport, and
// on a --read-only server for either transport (H3); w words the refusals.
// allowSecrets also permits commands that print credentials.
func kubectlCheck(fields []string, allowSecrets bool, w wording) error {
	// The command comes first. This check does not know which flags take a
	// value, kubectl does: in "-n get cp …" it reads "get" as the namespace
	// and runs cp (security audit 19.10, SEC-1).
	if len(fields) > 0 && strings.HasPrefix(fields[0], "-") {
		// The word is not repeated: it may be a flag with a secret value.
		return fmt.Errorf("k8s_kubectl %s: put the kubectl command first, flags after it (word 1 is a flag)", w.where)
	}
	verb := ""
	verbWord := 0
	var resources []string
	var outputs []outputArg
	template, list := false, false
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if f == "--" {
			if verb == "exec" || verb == "debug" || verb == "run" {
				break // the rest is the command run in the pod
			}
			// After "--" every word is positional: "get -o yaml -- secret x"
			// names the resources there.
			for j, p := range fields[i+1:] {
				if verb == "" {
					verb = p
					verbWord = i + j + 2
				} else {
					resources = append(resources, p)
				}
			}
			break
		}
		if !strings.HasPrefix(f, "-") || f == "-" {
			if verb == "" {
				verb = f
				verbWord = i + 1
			} else {
				resources = append(resources, f)
			}
			continue
		}
		for _, fl := range kubetools.ParseFlags(f) {
			name, val := fl.Name, fl.Val
			if fl.Follows(verb) {
				continue // logs -f is --follow, not a file
			}
			if kubectlHTTPEvoFlags[name] {
				return fmt.Errorf("k8s_kubectl %s: evo flag %s (word %d) is not a kubectl flag; omit %s from args", w.where, fl.Label(), i+1, fl.Label())
			}
			if kubectlHTTPDeniedFlags[name] || strings.Contains(name, "file") || strings.HasSuffix(name, "-dir") {
				// A name of the closed list is named; one refused by its
				// shape ("…file", "…-dir") is any text typed, so the flag
				// is named by its place (Астра, #2369).
				if !kubectlHTTPDeniedFlags[name] {
					return fmt.Errorf("k8s_kubectl %s: flag in word %d is not allowed: it reaches the MCP server's own files or credentials (use k8s_apply for manifests)", w.where, i+1)
				}
				return fmt.Errorf("k8s_kubectl %s: flag %s is not allowed (word %d): it reaches the MCP server's own files or credentials (use k8s_apply for manifests)", w.where, fl.Label(), i+1)
			}
			if name == "edit" {
				// create --edit opens the object in an editor on the host
				// before creating it (REL-5).
				return fmt.Errorf("k8s_kubectl %s: flag %s is not allowed (word %d): it runs an editor on the MCP server's host; omit %s", w.where, fl.Label(), i+1, fl.Label())
			}
			if kubectlHTTPVerbosityFlags[name] {
				return fmt.Errorf("k8s_kubectl %s: flag %s is not allowed (word %d): at higher verbosity kubectl logs API responses, Secret data included, into the output; omit %s", w.where, fl.Label(), i+1, fl.Label())
			}
			switch name {
			case "o", "output":
				word := i + 1
				if !fl.HasVal {
					if i+1 >= len(fields) || fields[i+1] == "--" {
						return fmt.Errorf("k8s_kubectl %s: flag %s in word %d requires an output format; use -o json, -o yaml, -o wide or -o name", w.where, fl.Label(), word)
					}
					i++
					word = i + 1
					val = fields[i]
				}
				if strings.Contains(strings.ToLower(val), "file") {
					return fmt.Errorf("k8s_kubectl %s: output format in word %d reads a file on the MCP server; use -o json, -o yaml, -o wide or -o name", w.where, word)
				}
				if verb != "kustomize" && !kubetools.ValidOutputFormat(val) {
					return fmt.Errorf("k8s_kubectl %s: unknown output format in word %d; use -o json, -o yaml, -o wide or -o name", w.where, word)
				}
				outputs = append(outputs, outputArg{val: val, word: word})
			case "template", "go-template":
				template = true // without -o it means -o go-template
			case "list":
				list = true
			case "raw":
				if !allowSecrets {
					return fmt.Errorf("k8s_kubectl %s: --raw is disabled (word %d, it can read Secret objects); %s to enable it", w.where, i+1, w.restart)
				}
			case "resolve":
				if !allowSecrets {
					return fmt.Errorf("k8s_kubectl %s: --resolve is disabled (word %d, set env --list --resolve prints values from Secrets); %s to enable it", w.where, i+1, w.restart)
				}
			}
		}
	}
	if verb == "" {
		return nil // the handler itself asks for args
	}
	if !kubectlHTTPVerbs[verb] {
		if kubetools.Verbs[verb] {
			return fmt.Errorf("k8s_kubectl %s: %q (word %d) is not a built-in kubectl command allowed in this mode (plugins, cp, port-forward, proxy, edit and kustomize run on the MCP server's host); put an allowed command first, flags after it", w.where, verb, verbWord)
		}
		return fmt.Errorf("k8s_kubectl %s: word %d is not a built-in kubectl command allowed in this mode (plugins, cp, port-forward, proxy, edit and kustomize run on the MCP server's host); put the command first, flags after it", w.where, verbWord)
	}
	// "apply edit-last-applied" opens an editor on the host, as edit does
	// (release audit, REL-5). Any position: a flag value before it lands
	// in resources too.
	if verb == "apply" && slices.Contains(resources, "edit-last-applied") {
		return fmt.Errorf("k8s_kubectl apply edit-last-applied is not allowed %s: it runs an editor on the MCP server's host, as edit does; use apply set-last-applied or k8s_apply", w.where)
	}
	if allowSecrets {
		return nil
	}
	// Not resources[0]: a flag value before the subcommand ("create -n
	// default token sa") lands in resources too (SEC-1).
	if verb == "create" && slices.Contains(resources, "token") {
		return fmt.Errorf("k8s_kubectl create token is disabled %s: it mints a credential; %s to enable it", w.where, w.restart)
	}
	if !namesSecrets(resources) {
		return nil
	}
	// Any verb that names a Secret may print it: get, but also
	// "label/patch/apply … secret x -o yaml --dry-run=server". Only the
	// table (no -o, -o wide) and -o name leave the data out, and describe
	// does not (see below).
	hint := "it prints the secret data; " + w.restart + " to enable it"
	for _, o := range outputs {
		if o.val != "" && o.val != "name" && o.val != "wide" {
			if o.val == "yaml" || o.val == "json" {
				return fmt.Errorf("k8s_kubectl %s secret with -o %s is disabled %s: %s", verb, o.val, w.where, hint)
			}
			return fmt.Errorf("k8s_kubectl %s secret with output format in word %d is disabled %s: use -o name or -o wide, or %s", verb, o.word, w.where, hint)
		}
	}
	switch {
	case template:
		return fmt.Errorf("k8s_kubectl %s secret with --template is disabled %s: %s", verb, w.where, hint)
	case list:
		// annotate --list shows the last-applied-configuration annotation,
		// which holds the data of a Secret created with apply.
		return fmt.Errorf("k8s_kubectl %s secret with --list is disabled %s: %s", verb, w.where, hint)
	case verb == "apply" && slices.Contains(resources, "view-last-applied"):
		// Prints the same annotation, as YAML by default.
		return fmt.Errorf("k8s_kubectl apply view-last-applied secret is disabled %s: %s", w.where, hint)
	case verb == "describe":
		// describe leaves the values out of Data but prints every
		// annotation in full, last-applied-configuration included (break
		// r4, R4-1). The table of get does not print annotations.
		return fmt.Errorf("k8s_kubectl describe secret is disabled %s: it prints the annotations, and last-applied-configuration holds the secret data; use get secret (the table or -o name), or %s to enable it", w.where, w.restart)
	}
	return nil
}

// namesSecrets reports whether kubectl resource arguments include Secret
// objects ("secret", "secrets/x", "secret.v1", "cm,secret").
func namesSecrets(resources []string) bool {
	for _, r := range resources {
		for _, part := range strings.Split(r, ",") {
			kind, _, _ := strings.Cut(part, "/")
			kind, _, _ = strings.Cut(strings.ToLower(kind), ".")
			if kind == "secret" || kind == "secrets" {
				return true
			}
		}
	}
	return false
}

// lookupIP resolves a host name; tests replace it.
var lookupIP = func(ctx context.Context, host string) ([]net.IP, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	return net.DefaultResolver.LookupIP(ctx, "ip", host)
}

// helmHTTPCheck validates k8s_helm arguments for the HTTP transport: the
// chart is remote (not a path on the MCP server), and every URL helm will
// fetch is https/oci on a public address — not the container's loopback,
// the cloud metadata service or a private network.
func helmHTTPCheck(ctx context.Context, args map[string]any) error {
	chart, _ := args["chart"].(string)
	repoURL, _ := args["repo_url"].(string)
	if repoURL != "" {
		if err := publicURL(ctx, repoURL); err != nil {
			return fmt.Errorf(i18n.T("k8s_helm over HTTP: repo_url: %w", "k8s_helm по HTTP: repo_url: %w"), err)
		}
	}
	if chart == "" {
		return nil
	}
	if strings.Contains(chart, "://") {
		if err := publicURL(ctx, chart); err != nil {
			return fmt.Errorf(i18n.T("k8s_helm over HTTP: chart: %w", "k8s_helm по HTTP: chart: %w"), err)
		}
		return nil
	}
	// "repo/name" or "name": helm tries a local path of that name first.
	local := strings.HasPrefix(chart, "/") || strings.HasPrefix(chart, ".") ||
		strings.HasPrefix(chart, "~") || strings.Contains(chart, `\`) || strings.Contains(chart, ":")
	if _, err := os.Stat(chart); err == nil {
		local = true
	}
	if local {
		// The chart is not repeated: a value with ":" may be
		// user:pass@host (#2356).
		return fmt.Errorf("k8s_helm over HTTP: chart is a path on the MCP server; use repo/name with repo_url, or an oci:// / https:// chart")
	}
	return nil
}

// publicURL accepts an https or oci URL whose host resolves only to public
// unicast addresses. A refusal names the host at most, never the URL: it
// may carry user:pass, and "user:pass@host" parses with "user" as its
// scheme (#2356).
func publicURL(ctx context.Context, raw string) error {
	u, err := url.Parse(raw)
	if err != nil {
		return stderrors.New("not a valid URL")
	}
	if u.User == nil && secretsent.HasURLUserinfo(raw) {
		return stderrors.New("not a valid URL")
	}
	if u.Scheme != "https" && u.Scheme != "oci" {
		return stderrors.New("only https:// and oci:// URLs are allowed in this mode")
	}
	host := u.Hostname()
	if host == "" {
		return stderrors.New("the URL has no host")
	}
	ips := []net.IP{net.ParseIP(host)}
	if ips[0] == nil {
		if ips, err = lookupIP(ctx, host); err != nil {
			return fmt.Errorf(i18n.T("resolve %s: %w", "разрешение адреса %s: %w"), host, err)
		}
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			return fmt.Errorf("%s resolves to %s, a loopback, private or link-local address", host, ip)
		}
	}
	return nil
}

// publicIP reports whether ip is a global unicast address outside private,
// shared (100.64/10, CGNAT) and link-local ranges.
func publicIP(ip net.IP) bool {
	if ip == nil || ip.IsLoopback() || ip.IsPrivate() || ip.IsUnspecified() ||
		ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsMulticast() || !ip.IsGlobalUnicast() {
		return false
	}
	if v4 := ip.To4(); v4 != nil && v4[0] == 100 && v4[1]&0xc0 == 64 {
		return false
	}
	return true
}
