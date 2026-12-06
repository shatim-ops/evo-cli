// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package kubetools

import (
	"errors"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// valueShorthands are the one-letter kubectl flags that always take a
// value: in a cluster like -Aoyaml the letters after them are the value.
// Any other letter may be a boolean (-A, -w, -i, -t, -R, -q, -p, -f), so the
// letter after it is read as another flag.
const valueShorthands = "nlLcosvk"

// Flag is one flag of a kubectl argument: "--name=val", "-n val",
// or one letter of a shorthand cluster ("-it", "-Aoyaml").
type Flag struct {
	Name, Val string
	HasVal    bool
}

// Label names the flag as kubectl does, without its value: the value may
// be a secret (--token=…, --password=…) and a refusal does not repeat it
// (#2353).
func (fl Flag) Label() string {
	if len(fl.Name) == 1 {
		return "-" + fl.Name
	}
	return "--" + fl.Name
}

// Follows reports whether the flag is -f of logs (log): --follow there, as
// logs has no --filename; elsewhere -f names a file or a URL.
func (fl Flag) Follows(verb string) bool {
	return fl.Name == "f" && (verb == "logs" || verb == "log")
}

// ParseFlags splits a flag argument the way kubectl's flag parser does.
// Names are as kubectl sees them after turning "_" into "-" (kubectl
// accepts --client_key for --client-key).
func ParseFlags(arg string) []Flag {
	if strings.HasPrefix(arg, "--") {
		name, val, hasVal := strings.Cut(strings.TrimLeft(arg, "-"), "=")
		return []Flag{{strings.ReplaceAll(name, "_", "-"), val, hasVal}}
	}
	var out []Flag
	s := arg[1:]
	for j := 0; j < len(s); j++ {
		c := s[j]
		if !('a' <= c && c <= 'z' || 'A' <= c && c <= 'Z') {
			break // "=value" of a boolean, or not a flag: kubectl rejects it
		}
		if strings.IndexByte(valueShorthands, c) >= 0 {
			rest := s[j+1:]
			out = append(out, Flag{string(c), strings.TrimPrefix(rest, "="), rest != ""})
			break
		}
		out = append(out, Flag{Name: string(c)})
	}
	return out
}

// connectionFlags replace the cluster or the credentials of the kubeconfig
// evo writes: with them "get pods --server=https://elsewhere" sends the
// cluster's token to another server, and --kubeconfig reads one from the
// host. evo's kubeconfig always names its cluster, so kubectl through evo
// never needs them (security review S1-app 2).
var connectionFlags = map[string]bool{
	"kubeconfig": true, "server": true, "s": true, "token": true, "username": true,
	"password": true, "client-certificate": true, "client-key": true,
	"certificate-authority": true, "insecure-skip-tls-verify": true,
	"tls-server-name": true,
}

// evoGlobalFlags are evo's own CLI flags that kubectl does not have: in MCP
// (or --arg args=...) they would otherwise reach child kubectl and echo any
// '=value' back in its error (#2410). --dry-run and --profile are kubectl
// flags too and are not listed here.
var evoGlobalFlags = map[string]bool{
	"json": true, "yes": true, "y": true, "verbose": true,
	"no-color": true, "project-id": true, "region": true,
}

// CheckConnectionFlags refuses kubectl arguments that point the call at
// another cluster or credentials than evo's kubeconfig, --kuberc (a
// preferences file may set flag defaults; release audit, R-05), evo's own
// flags (--json, --yes, …), and unknown -o / --output formats (which kubectl
// would otherwise echo back in its error).
// The words after "--" are the command run in a pod (exec, debug, run), not
// kubectl flags.
func CheckConnectionFlags(fields []string) error {
	verb, _ := FirstCommandWord(fields)
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if f == "--" {
			return nil
		}
		if !strings.HasPrefix(f, "-") || f == "-" {
			continue
		}
		for _, fl := range ParseFlags(f) {
			label := fl.Label()
			if evoGlobalFlags[fl.Name] {
				return errors.New(i18n.Tf(
					"evo flag %s (word %d) is not a kubectl flag; omit %s from args (for consent in MCP, pass confirmed=true)",
					"флаг evo %s (аргумент %d) — не флаг kubectl; уберите %s из args (для подтверждения в MCP передайте confirmed=true)",
					label, i+1, label))
			}
			if fl.Name == "kuberc" {
				return errors.New(i18n.Tf(
					"kubectl flag %s (word %d) is not allowed: evo runs kubectl with KUBERC=off, so that a preferences file (aliases, flag defaults) cannot change its commands; omit %s",
					"флаг kubectl %s (аргумент %d) запрещён: evo запускает kubectl с KUBERC=off, чтобы файл настроек (алиасы, значения флагов по умолчанию) не менял команды; уберите %s",
					label, i+1, label))
			}
			if connectionFlags[fl.Name] {
				return errors.New(i18n.Tf(
					"kubectl flag %s (word %d) is not allowed: it replaces the cluster or credentials of the kubeconfig evo writes (the cluster's token would go elsewhere); omit %s — the cluster is chosen by cluster_id",
					"флаг kubectl %s (аргумент %d) запрещён: он подменяет кластер или учётные данные kubeconfig, который создаёт evo (токен кластера ушёл бы на другой адрес); уберите %s — кластер задаётся аргументом кластера",
					label, i+1, label))
			}
			if fl.Name == "o" || fl.Name == "output" {
				word := i + 1
				val := fl.Val
				if !fl.HasVal {
					if i+1 >= len(fields) || fields[i+1] == "--" {
						return errors.New(i18n.Tf(
							"kubectl flag %s (word %d) requires an output format; use -o json, -o yaml, -o wide or -o name",
							"флаг kubectl %s (аргумент %d) требует формат вывода; используйте -o json, -o yaml, -o wide или -o name",
							label, word))
					}
					i++
					word = i + 1
					val = fields[i]
				}
				if verb != "kustomize" && !ValidOutputFormat(val) {
					return errors.New(i18n.Tf(
						"unknown kubectl output format (word %d); use -o json, -o yaml, -o wide or -o name",
						"неизвестный формат вывода kubectl (аргумент %d); используйте -o json, -o yaml, -o wide или -o name",
						word))
				}
			}
		}
	}
	return nil
}

var exactOutputFormats = map[string]bool{
	"json": true, "yaml": true, "wide": true, "name": true, "kyaml": true,
	"plaintext": true, "plaintext-openapiv2": true,
	"template": true, "go-template": true, "templatefile": true, "go-template-file": true,
	"jsonpath": true, "jsonpath-as-json": true, "jsonpath-file": true,
	"custom-columns": true, "custom-columns-file": true,
}

var prefixOutputFormats = []string{
	"jsonpath=", "jsonpath-as-json=", "jsonpath-file=",
	"go-template=", "go-template-file=", "template=", "templatefile=",
	"custom-columns=", "custom-columns-file=",
}

// ValidOutputFormat reports whether val is a printer format recognized by
// kubectl (-o / --output). Unknown values are refused by argument position so
// child kubectl never echoes a mistyped or secret value back.
func ValidOutputFormat(val string) bool {
	low := strings.ToLower(strings.TrimSpace(val))
	if low == "" {
		return false
	}
	if exactOutputFormats[low] {
		return true
	}
	for _, p := range prefixOutputFormats {
		if strings.HasPrefix(low, p) && len(low) > len(p) {
			return true
		}
	}
	return false
}

// valueLongFlags are long kubectl flags that consume the next word when given
// without '='.
var valueLongFlags = map[string]bool{
	"as": true, "as-group": true, "as-uid": true, "cache-dir": true,
	"certificate-authority": true, "client-certificate": true, "client-key": true,
	"cluster": true, "container": true, "context": true, "docker-email": true,
	"docker-password": true, "docker-server": true, "docker-username": true,
	"env": true, "field-selector": true, "filename": true, "for": true,
	"from": true, "from-env-file": true, "from-file": true, "from-literal": true,
	"grace-period": true, "image": true, "kubeconfig": true, "kuberc": true,
	"kustomize": true, "log-dir": true, "log-file": true, "namespace": true,
	"output": true, "output-directory": true, "overrides": true, "password": true,
	"prefix": true, "profile": true, "profile-output": true, "request-timeout": true,
	"selector": true, "server": true, "serviceaccount": true, "set": true,
	"set-string": true, "template": true, "timeout": true, "tls-server-name": true,
	"token": true, "user": true, "username": true, "v": true, "vmodule": true,
}

// FirstCommandWord returns the first positional word of fields (skipping
// kubectl flags and their values) and its 1-based word index, or ("", 0).
func FirstCommandWord(fields []string) (string, int) {
	for i := 0; i < len(fields); i++ {
		f := fields[i]
		if f == "--" {
			if i+1 < len(fields) {
				return fields[i+1], i + 2
			}
			return "", 0
		}
		if !strings.HasPrefix(f, "-") || f == "-" {
			return f, i + 1
		}
		fls := ParseFlags(f)
		if len(fls) == 0 {
			continue
		}
		last := fls[len(fls)-1]
		if !last.HasVal && i+1 < len(fields) && fields[i+1] != "--" {
			if len(last.Name) == 1 && (strings.IndexByte(valueShorthands, last.Name[0]) >= 0 || last.Name == "f") {
				i++
			} else if len(last.Name) > 1 && valueLongFlags[last.Name] {
				i++
			}
		}
	}
	return "", 0
}

// UnknownVerbError refuses an unknown kubectl command by its 1-based argument
// position without echoing the word (#2353, #2410).
func UnknownVerbError(word int) error {
	return errors.New(i18n.Tf(
		"word %d is not a known kubectl command; put a kubectl command first, flags after it",
		"аргумент %d — неизвестная команда kubectl; поставьте команду kubectl первой, флаги после неё",
		word))
}

// Verbs are kubectl's own commands: a word of a command line that is one
// of them may be named back; any other word may be a value, a secret
// included (#2353).
var Verbs = map[string]bool{
	"get": true, "describe": true, "logs": true, "log": true, "top": true,
	"version": true, "api-resources": true, "api-versions": true, "explain": true, "options": true, "help": true,
	"events": true, "cluster-info": true, "config": true, "auth": true,
	"rollout": true, "diff": true, "wait": true,
	"create": true, "expose": true, "run": true, "set": true, "delete": true,
	"scale": true, "autoscale": true, "certificate": true, "cordon": true,
	"uncordon": true, "drain": true, "taint": true, "exec": true, "debug": true,
	"apply": true, "patch": true, "replace": true, "label": true, "annotate": true,
	"edit": true, "cp": true, "port-forward": true, "proxy": true, "attach": true,
	"kustomize": true, "completion": true, "plugin": true, "kuberc": true,
}
