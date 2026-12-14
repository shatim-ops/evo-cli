// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// User SSH access used to be a manual post-install step ("append their
// public key to authorized_keys") that was routinely forgotten — VMs came up
// reachable only by the agent. deploy_apply now closes that loop itself:
// every public key listed in <state>/.evo/user_authorized_keys is
// appended (deduplicated) to ~/.ssh/authorized_keys on the new VM over the
// agent's own deploy key. The file is one authorized_keys-format line per key;
// '#' comments and blank lines are skipped. Missing/empty file = no-op, and
// any failure is reported in the deploy note rather than failing the deploy —
// the VM is already up, access repair must not destroy it.

const userKeysFile = "user_authorized_keys"

// legacyUserKeysFile is the file's name before v1.0; it is read when the new
// one is absent, until v2.0 (BACKLOG [10]).
const legacyUserKeysFile = "captain_authorized_keys"

// loadUserKeys returns the user public keys configured for auto-append and
// the name of the file they came from. Lines that are not authorized_keys
// entries are left out; deploy_plan shows them (loadUserKeyLines).
func loadUserKeys(stateDir string) ([]string, string) {
	keys, _, name := loadUserKeyLines(stateDir)
	return keys, name
}

// rejectedKeyLine is a line of the keys file that is not sent to the VM.
type rejectedKeyLine struct {
	first, last int    // line numbers, 1-based
	why         string // without the line's text: it may be a private key
}

// loadUserKeyLines reads the keys file and validates every active line with
// images.ValidateUserAuthorizedKeysLine (the same validator used by
// images.ValidateUserAuthorizedKeysContent): valid OpenSSH public keys with
// optional standard sshd(8) authorized_keys options are accepted, and all
// other active lines are returned in rejected with 1-based line numbers and
// without echoing line content.
func loadUserKeyLines(stateDir string) (keys []string, rejected []rejectedKeyLine, name string) {
	dir := config.DataDir(stateDir)
	name = userKeysFile
	// Its lines go to a VM: read as itself, never a link's target (R-67).
	raw, err := config.ReadFileNoFollow(filepath.Join(dir, name))
	if os.IsNotExist(err) {
		name = legacyUserKeysFile
		raw, err = config.ReadFileNoFollow(filepath.Join(dir, name))
	}
	if os.IsNotExist(err) {
		return nil, nil, userKeysFile
	}
	if err != nil {
		// A link or another non-regular file is not read, and said: the
		// person sees why no key of the file goes to the VM (Qwen on #1179).
		return nil, []rejectedKeyLine{{why: i18n.T(
			"the file is not a regular file (a symlink?): no key of it is read; delete it and put the keys in a file of its own",
			"файл не является обычным файлом (символическая ссылка?): ключи из него не читаются; удалите его и поместите ключи в обычный файл",
		)}}, name
	}
	lines := strings.Split(string(raw), "\n")
	for i := 0; i < len(lines); i++ {
		key, status := images.ValidateUserAuthorizedKeysLine(lines[i])
		switch status {
		case images.UserAuthorizedKeyLineSkip:
			continue
		case images.UserAuthorizedKeyLineValid:
			keys = append(keys, key)
			continue
		case images.UserAuthorizedKeyLineUnsupportedDSA:
			rejected = append(rejected, rejectedKeyLine{
				first: i + 1,
				last:  i + 1,
				why: i18n.T(
					"unsupported ssh-dss (DSA) public key; replace with Ed25519, RSA, or ECDSA (ssh-keygen -t ed25519)",
					"неподдерживаемый публичный ключ ssh-dss (DSA); замените на Ed25519, RSA или ECDSA (ssh-keygen -t ed25519)",
				),
			})
			continue
		}
		rawLine := strings.TrimSuffix(lines[i], "\r")
		if strings.ContainsAny(rawLine, "\r\x00") {
			rejected = append(rejected, rejectedKeyLine{first: i + 1, last: i + 1, why: i18n.T("not an authorized_keys entry", "не запись authorized_keys")})
			continue
		}
		line := strings.TrimSpace(rawLine)
		if strings.HasPrefix(line, "-----BEGIN") {
			// A PEM block: one entry for the whole block, up to its END line.
			r := rejectedKeyLine{first: i + 1, last: i + 1, why: i18n.T("not a public key", "не публичный ключ")}
			if strings.Contains(line, "PRIVATE KEY") {
				r.why = i18n.T("a PRIVATE key: remove it from the file and keep it secret", "ПРИВАТНЫЙ ключ: удалите его из файла и храните в тайне")
			}
			for j := i + 1; j < len(lines); j++ {
				if strings.HasPrefix(strings.TrimSpace(lines[j]), "-----END") {
					r.last, i = j+1, j
					break
				}
			}
			rejected = append(rejected, r)
			continue
		}
		why := i18n.T("not an authorized_keys entry", "не запись authorized_keys")
		if fields := strings.Fields(line); len(fields) > 0 {
			if algo, ok := knownKeyType(fields[0]); ok {
				why = i18n.Tf("not a valid %s public key", "некорректный публичный ключ %s", algo)
			}
		}
		rejected = append(rejected, rejectedKeyLine{first: i + 1, last: i + 1, why: why})
	}
	return keys, rejected, name
}

// knownKeyType maps an exact OpenSSH public key algorithm identifier to its
// canonical constant string so error messages never echo arbitrary raw tokens
// from a rejected file line.
func knownKeyType(word string) (string, bool) {
	switch word {
	case images.SSHKeyAlgoDSA:
		return images.SSHKeyAlgoDSA, true
	case "ssh-ed25519":
		return "ssh-ed25519", true
	case "ssh-rsa":
		return "ssh-rsa", true
	case "ecdsa-sha2-nistp256":
		return "ecdsa-sha2-nistp256", true
	case "ecdsa-sha2-nistp384":
		return "ecdsa-sha2-nistp384", true
	case "ecdsa-sha2-nistp521":
		return "ecdsa-sha2-nistp521", true
	case "sk-ssh-ed25519@openssh.com":
		return "sk-ssh-ed25519@openssh.com", true
	case "sk-ecdsa-sha2-nistp256@openssh.com":
		return "sk-ecdsa-sha2-nistp256@openssh.com", true
	default:
		return "", false
	}
}

// userKeysHash is the hash of the keys deploy_apply appends, "" for none:
// the plan keeps it (R-68).
func userKeysHash(keys []string) string {
	if len(keys) == 0 {
		return ""
	}
	sorted := slices.Clone(keys)
	slices.Sort(sorted)
	sum := sha256.Sum256([]byte(strings.Join(sorted, "\n")))
	return hex.EncodeToString(sum[:])
}

// errUserKeysChangedSincePlan: the keys of .evo/user_authorized_keys are
// not the ones the plan showed — CONFIRMATION_REQUIRED, code 3, before
// anything is written; a new plan shows them.
func errUserKeysChangedSincePlan(planID string, cliFlag ...bool) error {
	cli := len(cliFlag) > 0 && cliFlag[0]
	hint := i18n.T("Run deploy_plan again: it shows the keys of the file now; ask the person, then deploy_apply the new plan.",
		"Снова выполните deploy_plan: он покажет ключи файла сейчас; спросите человека и выполните deploy_apply нового плана.")
	if cli {
		hint = i18n.T("Run evo deploy plan again: it shows the keys of the file now; ask the person, then run evo deploy apply on the new plan.",
			"Снова выполните evo deploy plan: команда покажет ключи файла сейчас; спросите человека и выполните evo deploy apply для нового плана.")
	}
	return clierrors.New(clierrors.CodeConfirmationRequired,
		i18n.Tf("the keys of .evo/%s changed since plan %s showed them (user_ssh_keys): a key nobody approved would get an SSH login on the VM; nothing was created",
			"ключи .evo/%s изменились после того, как план %s их показал (user_ssh_keys): SSH на ВМ получил бы ключ, которого никто не одобрял; ничего не создано", userKeysFile, planID),
		hint)
}

// describeUserKeys is what deploy_plan shows of the keys deploy_apply will
// append: type, SHA256 fingerprint, comment and options (command="…" runs
// instead of the login shell) of each, then the lines it will not send, with
// error. The file may have come with a repository someone else wrote (a
// template with .evo/ in it): the user approving the plan sees whose keys
// get a login on the VM (security audit 19.10, follow-up of SEC-2).
func describeUserKeys(keys []string, rejected []rejectedKeyLine) []map[string]any {
	out := make([]map[string]any, 0, len(keys)+len(rejected))
	for _, k := range keys {
		pub, comment, options, _, err := ssh.ParseAuthorizedKey([]byte(k))
		if err != nil { // loadUserKeyLines parsed it already
			out = append(out, map[string]any{"error": i18n.T("not an authorized_keys entry; not sent to the VM", "не запись authorized_keys; на ВМ не отправляется")})
			continue
		}
		e := map[string]any{"type": pub.Type(), "fingerprint": ssh.FingerprintSHA256(pub), "comment": comment}
		if len(options) > 0 {
			e["options"] = options
		}
		out = append(out, e)
	}
	for _, r := range rejected {
		where := i18n.Tf("line %d", "строка %d", r.first)
		if r.first == 0 {
			where = i18n.T("the file", "файл")
		} else if r.last > r.first {
			where = i18n.Tf("lines %d-%d", "строки %d-%d", r.first, r.last)
		}
		out = append(out, map[string]any{"error": where + ": " + r.why + i18n.T("; not sent to the VM", "; на ВМ не отправляется")})
	}
	return out
}

type userKeysSSHClient interface {
	Connect(ctx context.Context, host string, port int, user string, keyPEM []byte, knownHostKey string) error
	Exec(ctx context.Context, command string) (string, error)
	Close() error
	HostKeyLine() string
}

var (
	newUserKeysSSH    = func() userKeysSSHClient { return deploy.NewSSHDeployer() }
	userKeysRetryWait = 10 * time.Second
)

// appendKeys is appendUserKeys; a test sees the keys deploy_apply appends
// without an SSH server.
var appendKeys = appendUserKeys

// appendUserKeys SSHes into the freshly created VM with the agent's deploy
// key and appends each user key to authorized_keys (idempotent). The VM's
// sshd may lag VM-active by a few seconds, so connection is retried briefly.
// It returns the VM's host key (known_hosts form) seen on that first,
// trust-on-first-use connection, for the project's known_hosts.
func appendUserKeys(ctx context.Context, host, login string, agentKeyPEM []byte, keys []string) (hostKey string, err error) {
	if len(keys) == 0 {
		return "", nil
	}

	script := userKeysScript(keys)

	// Each retry says why the last attempt failed and which one comes, in
	// the CLI and over MCP alike (CLAUDE.md §6, axis 2).
	pp, _ := progressOf(ctx)
	var lastErr error
	for attempt := 0; attempt < 4; attempt++ {
		if attempt > 0 {
			pp.Step(0, 0, i18n.Tf("SSH to %s for the keys: %v; retry %d of 3 in 10 s…",
				"SSH на %s для ключей: %v; повтор %d из 3 через 10 с…", host, lastErr, attempt))
			select {
			case <-ctx.Done():
				return "", ctx.Err()
			case <-time.After(userKeysRetryWait):
			}
		}
		d := newUserKeysSSH()
		if err := d.Connect(ctx, host, 22, login, agentKeyPEM, ""); err != nil {
			lastErr = err
			if clierrors.IsPermanentSSHHostKeyError(err) {
				return "", err
			}
			continue
		}
		_, err := d.Exec(ctx, script)
		_ = d.Close()
		if err != nil {
			lastErr = err
			continue
		}
		return d.HostKeyLine(), nil
	}
	return "", lastErr
}

// userKeysScript is the shell command that appends keys to
// ~/.ssh/authorized_keys, each once.
func userKeysScript(keys []string) string {
	var script strings.Builder
	script.WriteString("mkdir -p ~/.ssh && chmod 700 ~/.ssh && touch ~/.ssh/authorized_keys && chmod 600 ~/.ssh/authorized_keys")
	for _, k := range keys {
		// "--" and printf: an entry with options may start with any word,
		// even one that looks like a flag of grep or echo.
		q := shellQuoteMCP(k)
		script.WriteString(fmt.Sprintf(" && { grep -qxF -- %s ~/.ssh/authorized_keys || printf '%%s\\n' %s >> ~/.ssh/authorized_keys; }", q, q))
	}
	return script.String()
}

// knownHostsFile is the project's own known_hosts, next to the deploy key:
// the ssh command deploy_apply and provision hand back checks the VM's host
// key against it instead of turning the check off.
const knownHostsFile = "known_hosts"

// deployKeySSH finishes SSH access to a new VM at ip made with the agent's
// deploy key (deploy_apply, provision): it returns the ssh command that logs
// in as login with that key, checking the host key against the project's
// known_hosts (accept-new records it on the first connection), and makes
// that file trust hostKey for ip and nothing else for it (pinHostKey; an
// empty hostKey only drops an earlier VM's entry). warning is the sentence
// for the answer when the file could not be updated; the command works
// without it. A plain "ssh user@IP" tries ~/.ssh/id_* and is refused
// (dogfood 1.2.1).
func deployKeySSH(stateDir, login, ip, hostKey string) (command, warning string) {
	dataDir := config.DataDir(stateDir)
	keyPath := filepath.Join(dataDir, "id_ed25519")
	knownHosts := filepath.Join(dataDir, knownHostsFile)
	command = fmt.Sprintf("ssh -i %s -o UserKnownHostsFile=%s -o StrictHostKeyChecking=accept-new %s@%s", keyPath, knownHosts, login, ip)
	if err := pinHostKey(knownHosts, ip, hostKey); err != nil {
		// Without the file the ssh command still works (accept-new
		// creates it); a stale entry would make it refuse the new VM.
		warning = i18n.Tf(
			" WARNING: could not update %s (%v); if ssh reports a changed host key, remove the line for %s from it.",
			" ПРЕДУПРЕЖДЕНИЕ: не удалось обновить %s (%v); если ssh сообщит об изменённом ключе хоста, удалите строку для %s из этого файла.",
			knownHosts, err, ip)
	}
	return command, warning
}

func operatorDeployKeyHint() string {
	return i18n.T("Ask the server operator for SSH access.", "Обратитесь к оператору сервера за доступом по SSH.")
}

// deploymentSSH maintains host key pinning even when the caller cannot see local paths.
func (r *Registry) deploymentSSH(stateDir, login, ip, hostKey string) (string, string) {
	command, warning := deployKeySSH(stateDir, login, ip, hostKey)
	if !r.projectBound {
		return command, warning
	}
	if warning != "" {
		warning = i18n.T(" Ask the operator to check the saved SSH host key.", " Попросите оператора проверить сохранённый ключ хоста SSH.")
	}
	return "", warning
}

// pinHostKey makes the project's known_hosts trust key for host and nothing
// else for it: Cloud.ru reuses public IPs, so an entry for an earlier VM on
// the same address is dropped. An empty key only drops the old entries (the
// first ssh then records the new one: StrictHostKeyChecking=accept-new).
func pinHostKey(path, host, key string) error {
	// Two deploy_apply in one project (stdio and HTTP servers) would
	// otherwise read the same file and the last write drop the other's line.
	unlock, err := state.FileLock(path+".lock", 30*time.Second)
	if err != nil {
		return err
	}
	defer unlock()
	// Read as itself: what is read is written back as a file of the
	// project, so a link's target — a private key — must never be it
	// («Риск», conclusion 66).
	var keep []string
	if data, err := config.ReadFileNoFollow(path); err == nil {
		for _, line := range strings.Split(strings.TrimRight(string(data), "\n"), "\n") {
			if line == "" || knownHostsLineFor(line, host) {
				continue
			}
			keep = append(keep, line)
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	if key != "" {
		keep = append(keep, host+" "+key)
	}
	out := ""
	if len(keep) > 0 {
		out = strings.Join(keep, "\n") + "\n"
	}
	// Rewritten whole: the rename replaces a link committed in a cloned
	// .evo/ instead of writing its target (R-67).
	return config.WriteFileAtomic(path, []byte(out), 0o600)
}

// knownHostsLineFor reports whether a known_hosts line names host (plain or
// "[host]:22", alone or in a comma list).
func knownHostsLineFor(line, host string) bool {
	hosts, _, _ := strings.Cut(line, " ")
	for _, h := range strings.Split(hosts, ",") {
		if h == host || h == "["+host+"]:22" {
			return true
		}
	}
	return false
}

// shellQuoteMCP single-quotes s for safe interpolation into a shell command.
func shellQuoteMCP(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}
