// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package mcp

import (
	"context"
	"fmt"
	"slices"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/kubetools"
	"github.com/shatim-ops/evo-cli/internal/tools"
)

// binaryAvailable reports whether kubectl/helm can be run; tests replace it
// (kubetools also looks in /usr/local/bin, where CI runners have both).
var binaryAvailable = kubetools.Available

// Restriction is one entry of the closed list of ways evo mcp --http
// behaves differently from stdio: docs/mcp.md, «Ограничения HTTP-режима»,
// has a row per ID. H18 also limits the published tool set and cards.
// The server settings an HTTP client meets are listed too (StdioToo:
// --allow-project, --read-only).
type Restriction struct {
	ID string // H1…H18, the row in docs/mcp.md
	// Tools are the tools whose handler restrictForHTTP wraps for the
	// entry. AllTools wraps every tool. Without Tools, AllTools or
	// GatewayTools the restriction is implemented outside the handlers.
	Tools    []string
	AllTools bool
	// GatewayTools applies to every gateway operation in this registry.
	GatewayTools bool
	// UnlessSecretExport: only without --allow-secret-export.
	UnlessSecretExport bool
	// StdioToo: a server setting that holds over stdio as well; listed
	// because an HTTP client meets it. NewHTTPHandler does not apply it.
	StdioToo bool
	// ReadOnlyToo: a --read-only server applies it on either transport,
	// as if without --allow-secret-export, and words its refusals for
	// --read-only (readOnlyWording).
	ReadOnlyToo bool
	// Where is the file (from the repository root) and Symbol a name or
	// text in it that implements the entry.
	Where, Symbol string
	Summary       string // what the client sees
}

// HTTPRestrictions is the closed list. restrictForHTTP wraps a handler only
// through an entry here (restrict panics otherwise), and
// TestHTTPPolicy_ClosedList checks the list against the handlers and
// against docs/mcp.md.
var HTTPRestrictions = []Restriction{
	{ID: "H1", Tools: []string{"k8s_apply", "k8s_helm", "k8s_kubectl"},
		Where: "internal/mcp/http_policy.go", Symbol: "binaryAvailable",
		Summary: "CONFIG_INVALID when kubectl/helm is not installed on the server (the Docker image ships without them)"},
	{ID: "H2", Tools: []string{"deploy"},
		Where: "internal/mcp/http_paths.go", Symbol: "insideWorkDir",
		Summary: "compose_file only inside the server's working directory"},
	{ID: "H3", Tools: []string{"k8s_kubectl"}, ReadOnlyToo: true,
		Where: "internal/mcp/http_kube.go", Symbol: "kubectlCheck",
		Summary: "the kubectl command first; no host files, plugins, editors, verbose logs, other servers; a Secret only as a table or -o name without --allow-secret-export"},
	{ID: "H4", Tools: []string{"k8s_helm"},
		Where: "internal/mcp/http_kube.go", Symbol: "helmHTTPCheck",
		Summary: "remote charts on public https/oci hosts only"},
	{ID: "H5", Tools: []string{"cert_private_key", "secret_value"}, UnlessSecretExport: true,
		Where: "internal/mcp/http_policy.go", Symbol: "is disabled over HTTP: it returns",
		Summary: "disabled: they return a secret in plaintext"},
	{ID: "H6", Tools: []string{"k8s_kubeconfig", "k8s_kubectl"}, UnlessSecretExport: true, ReadOnlyToo: true,
		Where: "internal/mcp/http_policy.go", Symbol: "the token grants access to the cluster",
		Summary: "k8s_kubeconfig with embed_token=true and k8s_kubectl config are disabled: they return the cluster token"},
	{ID: "H7", AllTools: true, UnlessSecretExport: true, ReadOnlyToo: true,
		Where: "internal/mcp/http_redact.go", Symbol: "HTTPSecretFields",
		Summary: "fields with a root of HTTPSecretFields, except HTTPNonSecretFields, are masked; the result lists the masked fields in redacted"},
	{ID: "H8",
		Where: "internal/mcp/http.go", Symbol: "httpMaxToolCalls",
		Summary: "at most 32 tool calls at once; the next one gets SERVER_BUSY"},
	{ID: "H9", StdioToo: true,
		Where: "internal/cli/mcp.go", Symbol: "checkAllowedProject",
		Summary: "--allow-project: a call in another project gets CONFIG_INVALID; a resource named by id that is not in an allowed project gets NOT_FOUND, as one that is gone, naming no project, and an operation the server did not start CONFIG_INVALID (both before the handler); a read wider than a project with no project_id (billing_consumption, billing_finops, org_projects) reads the server's project only, and the balance of the billing agreement is not given: billing_balance gets CONFIG_INVALID, billing_finops reports it unknown (tools.Registry.SetProjectBound)"},
	{ID: "H10", Tools: []string{"doctor"},
		Where: "internal/mcp/http_policy.go", Symbol: "doctor is disabled over HTTP",
		Summary: "disabled: its checks name the server's files and network (paths in the configuration's warnings, addresses in network errors)"},
	{ID: "H11", AllTools: true, StdioToo: true,
		Where: "internal/mcp/readonly.go", Symbol: "tools.NeedsConsent",
		Summary: "--read-only: a call that needs consent (confirmed=true) gets USAGE, confirmed or not, and tools/list leaves out the tools every call of which needs it"},
	{ID: "H12",
		Where: "internal/mcp/http.go", Symbol: "httpMaxBody",
		Summary: "a request body over 4 MiB gets 413 (over stdio a line may hold 16 MiB): s3_put of a file over ~3 MB fails, base64 adds a third"},
	{ID: "H13",
		Where: "internal/mcp/http.go", Symbol: "withNotifier(ctx, notify)",
		Summary: "the progress of a long call (notifications/progress) goes on the SSE stream of its tools/call only: a client that takes the answer as plain JSON gets none"},
	// H14: D69.
	{ID: "H14", StdioToo: true,
		Where: "internal/mcp/server.go", Symbol: "SetCallBudget(tools.MCPCallBudget)",
		Summary: "by default the MCP cloud wait budget is ~45 s (MCPCallBudget). Continue with next_tool and next_args. wait_seconds takes at most 45. For async deletes (including dns_zone_delete and k8s_nodepool_delete), wait=false skips the outcome read and wait=true waits at most 45 s. On deleting, follow the read tool in next_tool with next_args. For ca_delete, use ca_get for the same app. An interrupted wait keeps the started operation ID. The CLI has no MCP budget; evo ca delete --wait waits up to 2 minutes"},
	{ID: "H15", StdioToo: true,
		Where: "internal/tools/tools.go", Symbol: "recordedTarget(eng.StateDir)",
		Summary: "destroy confirmed without vm_id or name, with a deployment recorded in the server's folder, deletes nothing: USAGE with the recorded vm_id; untargeted preview advises fetching a targeted preview by vm_id (UUID) for explicit approval and confirming by that same vm_id; direct confirmed destroy by name without vm_id for an existing VM in MCP returns USAGE (for a missing target, already_deleted or NOT_FOUND with no DELETE); in CLI, evo tools call destroy --yes without vm_id/name also returns USAGE while with name it automatically carries target.id (UUID) from the preview; evo destroy in a terminal is as before"},
	{ID: "H16", StdioToo: true,
		Where: "internal/cli/mcp.go", Symbol: "targets.keep(&eng.Config, named)",
		Summary: "the project and the zone are the server's from its start (or from the first call with a key, when it started without one): a config edited later does not move the session (a call's own project_id or zone does), every answer then carries config_changed, and the key is read anew on each call; a CLI call reads the config it runs with"},
	{ID: "H17", Where: "internal/mcp/http_policy.go", Symbol: "tools.VMAccessHTTP",
		Summary: "VM creation requires an explicit owner SSH key or other caller-supplied login credentials when the server holds the only means of access"},
	{ID: "H18", GatewayTools: true, Where: "internal/mcp/http.go", Symbol: "gatewayTool(t)",
		Summary: "HTTP excludes embedded and external gateway tools from tools/list and agent_skill. Calls get USAGE before contacting the provider"},
}

// wording words the refusals (and the mask of H7) of a restriction a
// server applies for one of two reasons: its client is remote (over HTTP
// without --allow-secret-export) or it runs with --read-only, on either
// transport.
type wording struct {
	where   string // where the call is refused
	restart string // what lifts the restriction, a clause in lower case
	mask    string // what replaces a credential in a result (H7)
	// elsewhere is where else the person gets a masked value, a clause
	// after restart; empty when nowhere — a --read-only server's limit is
	// its operator's, not one to step around.
	elsewhere string
}

var (
	httpWording = wording{where: "over HTTP", restart: "start the server with --allow-secret-export",
		mask: redacted, elsewhere: "or the person reads them with the evo CLI on the server's machine"}
	readOnlyWording = wording{where: "on this --read-only server", restart: "ask the server's operator to restart it without --read-only",
		mask: "[redacted on this --read-only server]"}
)

// redactedNote says what the mask of H7 means in a result: the values the
// field redacted lists are not in this answer, whatever the rest of it
// says — a tool does not know its transport, and «the VM password is in
// this answer only» was false over HTTP (agent run of 1.7.0, №16) — and
// how to get them. One point: H7 masks, so H7 says it, for every secret.
func (w wording) redactedNote() string {
	how := w.restart
	if w.elsewhere != "" {
		how += ", " + w.elsewhere
	}
	// A value shown once (a new VM's password) no call shows again — the
	// repeat of provision is refused by the name (D73): the note promises
	// no repeat, and names the way («Риск», R-39).
	return "The values of the fields listed in redacted are hidden " + w.where + " and are not in this answer, whatever the rest of it says. To get them, " + how + ". " +
		"A value shown only once, such as the password of a new VM, no call shows again: do not repeat the call for it, reset it in the Cloud.ru console."
}

// restartSentence is restart as a sentence of its own.
func (w wording) restartSentence() string {
	return strings.ToUpper(w.restart[:1]) + w.restart[1:]
}

// restriction returns the entry of HTTPRestrictions with the given ID.
func restriction(id string) Restriction {
	for _, r := range HTTPRestrictions {
		if r.ID == id {
			return r
		}
	}
	panic("mcp: no HTTP restriction " + id)
}

// restrict wraps a tool's handler for an entry of HTTPRestrictions. A wrap
// the entry does not list is a programming error: the list in docs/mcp.md
// would no longer be the whole list.
func (s *Server) restrict(id, tool string, wrap func(next tools.Handler) tools.Handler) {
	r := restriction(id)
	t, _ := s.reg.Lookup(tool)
	if !r.AllTools && !(r.GatewayTools && gatewayTool(t)) && !slices.Contains(r.Tools, tool) {
		panic(fmt.Sprintf("mcp: HTTP restriction %s does not list %s (HTTPRestrictions)", id, tool))
	}
	s.httpApplied = append(s.httpApplied, id+" "+tool)
	s.wrapHandler(tool, wrap)
}

// DisableHTTPModules applies H18 before startup diagnostics and at the HTTP
// boundary. The registry guard also covers calls made inside the process.
func (s *Server) DisableHTTPModules() {
	if s.httpModulesDisabled {
		return
	}
	s.httpModulesDisabled = true
	for _, t := range s.reg.Tools() {
		if gatewayTool(t) {
			delete(s.enabled, t.Name)
			s.restrict("H18", t.Name, func(tools.Handler) tools.Handler {
				return func(context.Context, map[string]any) (string, bool) {
					return httpModuleRefusal(), true
				}
			})
		}
	}
	s.relist()
}

var httpBinaries = map[string]string{
	"k8s_kubectl": "kubectl",
	"k8s_apply":   "kubectl",
	"k8s_helm":    "helm",
}

// stepAvailable checks restrictions that do not remove the entire tool
// from tools/list. It never calls a handler to test availability.
func (s *Server) stepAvailable(t tools.Tool, args map[string]any) bool {
	http := s.vmAccessMode == tools.VMAccessHTTP
	if s.readOnly && tools.NeedsConsent(t, args) || s.httpModulesDisabled && gatewayTool(t) {
		return false
	}
	if http {
		if t.Name == "deploy" || t.Name == "deploy_apply" {
			if p, _ := args["compose_file"].(string); p != "" && insideWorkDir(p) != nil {
				return false
			}
		}
		if t.Name == "doctor" {
			return false
		}
		if bin := httpBinaries[t.Name]; bin != "" && !binaryAvailable(bin) {
			return false
		}
	}
	export := !s.readOnly && (!http || s.httpSecretExport)
	if !export && (t.Name == "secret_value" || t.Name == "cert_private_key" ||
		t.Name == "k8s_kubeconfig" && tools.BoolArg(args, "embed_token", true)) {
		return false
	}
	if t.Name == "k8s_kubectl" && (http || s.readOnly) {
		cmd, _ := args["args"].(string)
		fields := strings.Fields(cmd)
		return (export || !slices.Contains(fields, "config")) && kubectlCheck(fields, export, httpWording) == nil
	}
	return true
}

// restrictForHTTP adjusts tool handlers for the HTTP transport, as
// HTTPRestrictions lists (H1–H7, H10; H8 and H12 are in the HTTP handler, H9 in the
// CLI). A --read-only server has its H3, H6 and H7 already (SetReadOnly)
// and exports no secret, so H5 would refuse nothing H11 lets through; the
// wraps here go under its H11 gate (wrapHandler).
// H18 hides gateway tools. Without allowSecretExport credential fields are masked.
//
// Wrapping the handlers (not the tools/call dispatch) also covers calls the
// stack orchestrator makes in-process.
func (s *Server) restrictForHTTP(allowSecretExport bool) {
	s.DisableHTTPModules()
	s.vmAccessMode = tools.VMAccessHTTP
	s.httpSecretExport = allowSecretExport
	// H1: kubectl/helm must be installed on the server.
	for _, tool := range restriction("H1").Tools {
		bin := httpBinaries[tool]
		s.restrict("H1", tool, func(next tools.Handler) tools.Handler {
			return func(ctx context.Context, args map[string]any) (string, bool) {
				if !binaryAvailable(bin) {
					return tools.ErrResult(clierrors.New(clierrors.CodeConfigInvalid, fmt.Sprintf(
						"%s is not available in this mode: %s is not installed on the MCP server (the Docker image ships without kubectl/helm)", tool, bin),
						fmt.Sprintf("Use k8s_kubeconfig with embed_token=false and run %s on your machine, or run 'evo mcp' over stdio on a host with %s", bin, bin))), true
				}
				return next(ctx, args)
			}
		})
	}

	// H2–H4: arguments that name files or URLs reach the server's own
	// filesystem and network: confine them (http_paths.go, http_kube.go).
	s.restrict("H2", "deploy", func(next tools.Handler) tools.Handler {
		return func(ctx context.Context, args map[string]any) (string, bool) {
			if p, _ := args["compose_file"].(string); p != "" {
				if err := insideWorkDir(p); err != nil {
					if s.reg.ProjectBound() {
						return refused(fmt.Errorf("compose_file must resolve inside the server's working directory")), true
					}
					return refused(fmt.Errorf(i18n.T("compose_file over HTTP: %w", "compose_file по HTTP: %w"), err)), true
				}
			} else {
				// The server may select a configured path or discover a symlink.
				// Check the actual choice without disclosing a host path.
				ctx = tools.WithComposeFileCheck(ctx, func(path string) error {
					if err := insideWorkDir(path); err != nil {
						return clierrors.New(clierrors.CodeUsage, i18n.T(
							"compose_file must resolve inside the server's working directory",
							"compose_file должен указывать на файл в рабочем каталоге сервера"), "")
					}
					return nil
				})
			}
			return next(ctx, args)
		}
	})
	if !s.readOnly {
		s.restrictKubectl(allowSecretExport, httpWording)
	}
	s.restrict("H4", "k8s_helm", func(next tools.Handler) tools.Handler {
		return func(ctx context.Context, args map[string]any) (string, bool) {
			if err := helmHTTPCheck(ctx, args); err != nil {
				return refused(err), true
			}
			return next(ctx, args)
		}
	})

	// H10: doctor checks the server itself, and its checks name the
	// server's files (the configuration's warnings: credentials.yaml,
	// .evo.yaml) and network (a resolver's or a proxy's address in a
	// network error). whoami names neither.
	s.restrict("H10", "doctor", func(tools.Handler) tools.Handler {
		return func(context.Context, map[string]any) (string, bool) {
			return refused(fmt.Errorf(
				"doctor is disabled over HTTP: its checks name the server's files and network. " +
					"Call whoami for the key and the project; the server's operator runs 'evo doctor' on the server")), true
		}
	})

	if allowSecretExport || s.readOnly {
		return
	}
	s.restrictSecrets(httpWording)
	// H5: tools that return a secret are disabled.
	s.restrict("H5", "secret_value", func(tools.Handler) tools.Handler {
		return func(context.Context, map[string]any) (string, bool) {
			return refused(fmt.Errorf(
				"secret_value is disabled over HTTP: it returns a decrypted secret. " +
					"Start the server with --allow-secret-export to enable it")), true
		}
	})
	s.restrict("H5", "cert_private_key", func(tools.Handler) tools.Handler {
		return func(context.Context, map[string]any) (string, bool) {
			return refused(fmt.Errorf(
				"cert_private_key is disabled over HTTP: it returns a private key in plaintext. " +
					"Start the server with --allow-secret-export to enable it")), true
		}
	})
}

// restrictKubectl confines the arguments of k8s_kubectl (H3): over HTTP,
// and on a --read-only server, where secrets are not exported
// (allowSecretExport false). w words the refusals.
func (s *Server) restrictKubectl(allowSecretExport bool, w wording) {
	s.restrict("H3", "k8s_kubectl", func(next tools.Handler) tools.Handler {
		return func(ctx context.Context, args map[string]any) (string, bool) {
			kargs, _ := args["args"].(string)
			if err := kubectlCheck(strings.Fields(kargs), allowSecretExport, w); err != nil {
				return refused(err), true
			}
			return next(ctx, args)
		}
	})
}

// restrictSecrets keeps credentials on the server (H7, H6): over HTTP
// without --allow-secret-export, and on a --read-only server. w words the
// refusals and the mask.
func (s *Server) restrictSecrets(w wording) {
	// H7: any tool may echo a cloud object that carries a credential (a
	// cluster's password, a generated VM password in deploy_apply): the
	// credential fields (http_redact.go) are masked in every result. Wrapped before
	// H5/H6, so their refusals sit on top.
	for _, t := range s.reg.Tools() {
		s.restrict("H7", t.Name, func(next tools.Handler) tools.Handler {
			return func(ctx context.Context, args map[string]any) (string, bool) {
				text, isErr := next(ctx, args)
				return redactSecrets(t.Name, text, w), isErr
			}
		})
	}
	// H6: the cluster token stays on the server.
	s.restrict("H6", "k8s_kubeconfig", func(next tools.Handler) tools.Handler {
		return func(ctx context.Context, args map[string]any) (string, bool) {
			if tools.BoolArg(args, "embed_token", true) {
				return refused(fmt.Errorf(
					"k8s_kubeconfig with an embedded token is disabled %s: the token grants access to the cluster. "+
						"Call it with embed_token=false (kubeconfig with the cloudlogin exec plugin, no credentials inside), "+
						"or %s", w.where, w.restart)), true
			}
			return next(ctx, args)
		}
	})
	// k8s_kubectl runs on a kubeconfig with the same embedded token, and
	// "kubectl config view --raw" prints it.
	s.restrict("H6", "k8s_kubectl", func(next tools.Handler) tools.Handler {
		return func(ctx context.Context, args map[string]any) (string, bool) {
			kargs, _ := args["args"].(string)
			if slices.Contains(strings.Fields(kargs), "config") {
				return refused(fmt.Errorf(
					"k8s_kubectl config is disabled %s: the kubeconfig holds the cluster token. "+
						"%s to enable it", w.where, w.restartSentence())), true
			}
			return next(ctx, args)
		}
	})
}

// refused is the answer to a call the HTTP policy or --read-only refuses:
// USAGE, as a call refused for its arguments, since nothing reached the
// cloud and the same call over stdio without --read-only (or with another
// argument) would run.
func refused(err error) string {
	return tools.ErrResult(clierrors.Wrap(clierrors.CodeUsage, err.Error(), "", err))
}

// wrapHandler wraps a tool's handler in the registry, so the policy also
// holds for in-process calls (stack_apply drives other tools), and mirrors
// the result into the tools/call dispatch table. Under the H11 gate of a
// --read-only server (Server.gated) it wraps the handler the gate calls,
// and the gate stays the outermost layer.
func (s *Server) wrapHandler(name string, wrap func(next tools.Handler) tools.Handler) {
	if inner, ok := s.gated[name]; ok {
		*inner = wrap(*inner)
		return
	}
	if !s.reg.Wrap(name, wrap) {
		return
	}
	if t, ok := s.reg.Lookup(name); ok {
		s.handlers[name] = toolHandler(t.Handler)
	}
}
