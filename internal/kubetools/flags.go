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

// CheckConnectionFlags refuses kubectl arguments that point the call at
// another cluster or credentials than evo's kubeconfig, and --kuberc: a
// preferences file may set flag defaults (release audit, R-05). The words
// after "--" are the command run in a pod (exec, debug, run), not kubectl
// flags.
func CheckConnectionFlags(fields []string) error {
	for i, f := range fields {
		if f == "--" {
			return nil
		}
		if !strings.HasPrefix(f, "-") || f == "-" {
			continue
		}
		for _, fl := range ParseFlags(f) {
			label := fl.Label()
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
		}
	}
	return nil
}

// Verbs are kubectl's own commands: a word of a command line that is one
// of them may be named back; any other word may be a value, a secret
// included (#2353).
var Verbs = map[string]bool{
	"get": true, "describe": true, "logs": true, "log": true, "top": true,
	"version": true, "api-resources": true, "api-versions": true, "explain": true,
	"events": true, "cluster-info": true, "config": true, "auth": true,
	"rollout": true, "diff": true, "wait": true,
	"create": true, "expose": true, "run": true, "set": true, "delete": true,
	"scale": true, "autoscale": true, "certificate": true, "cordon": true,
	"uncordon": true, "drain": true, "taint": true, "exec": true, "debug": true,
	"apply": true, "patch": true, "replace": true, "label": true, "annotate": true,
	"edit": true, "cp": true, "port-forward": true, "proxy": true, "attach": true,
	"kustomize": true, "completion": true, "plugin": true,
}
