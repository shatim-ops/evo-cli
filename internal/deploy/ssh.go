// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"golang.org/x/crypto/ssh"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

const (
	defaultConnectTimeout = 10 * time.Second

	defaultKeepAlive = 15 * time.Second
	keepAliveMissed  = 3
)

// ErrHandshakeTimeout means TCP connected but the SSH handshake exceeded the attempt deadline.
var ErrHandshakeTimeout = i18n.Err("SSH handshake timed out", "истекло время согласования SSH-соединения")

// SSHDeployer implements Deployer using real SSH connections.
type SSHDeployer struct {
	client          *ssh.Client
	hostFingerprint string
	hostKeyLine     string        // "<type> <base64>" of the key seen on Connect
	connectTimeout  time.Duration // per-attempt timeout, non-positive uses defaultConnectTimeout

	// keepAliveInterval is how often the connection is probed; after
	// keepAliveMissed unanswered probes it is closed. Zero means 15 s.
	keepAliveInterval time.Duration

	// newStreamSession opens the session ExecStream runs in; nil means a real
	// session on client. Tests substitute a fake.
	newStreamSession func(stdout, stderr io.Writer) (streamSession, error)
}

// streamSession is the part of *ssh.Session that ExecStream uses.
type streamSession interface {
	Start(cmd string) error
	Wait() error
	Signal(sig ssh.Signal) error
	Close() error
}

// NewSSHDeployer creates a new SSHDeployer with default settings.
func NewSSHDeployer() *SSHDeployer {
	return &SSHDeployer{
		connectTimeout: defaultConnectTimeout,
	}
}

func (d *SSHDeployer) connectContext(ctx context.Context) (context.Context, context.CancelFunc) {
	timeout := d.connectTimeout
	if timeout <= 0 {
		timeout = defaultConnectTimeout
	}
	return context.WithTimeout(ctx, timeout)
}

// Connect establishes an SSH connection to host:port using Ed25519 key authentication.
// If knownHostKey is empty, the server's key is accepted on first use (TOFU).
// If knownHostKey is set, the server's key must match or the connection is rejected.
func (d *SSHDeployer) Connect(ctx context.Context, host string, port int, user string, keyPEM []byte, knownHostKey string) error {
	signer, err := ssh.ParsePrivateKey(keyPEM)
	if err != nil {
		return clerrors.Wrap(clerrors.CodeSSHAuthFailed, i18n.T("failed to parse SSH private key", "не удалось разобрать закрытый SSH-ключ"), i18n.T("Check that the key is a valid PEM-encoded Ed25519 private key.", "Ключ должен быть закрытым ключом Ed25519 в формате PEM."), err)
	}

	hostKeyCallback := d.buildHostKeyCallback(knownHostKey)

	cfg := &ssh.ClientConfig{
		User: user,
		Auth: []ssh.AuthMethod{
			ssh.PublicKeys(signer),
		},
		HostKeyCallback: hostKeyCallback,
	}

	addr := net.JoinHostPort(host, fmt.Sprintf("%d", port))

	attempt, cancel := d.connectContext(ctx)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(attempt, "tcp", addr)
	if err == nil {
		stop := context.AfterFunc(attempt, func() { _ = conn.Close() })
		transport, channels, requests, handshakeErr := ssh.NewClientConn(conn, addr, cfg)
		stopped := stop()
		if stopped && attempt.Err() == nil && handshakeErr == nil {
			d.client = ssh.NewClient(transport, channels, requests)
			every := d.keepAliveInterval
			if every <= 0 {
				every = defaultKeepAlive
			}
			go keepAlive(d.client, every)
			return nil
		}
		_ = conn.Close()
		err = handshakeErr
		if errors.Is(attempt.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
			return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("SSH handshake timed out", "истекло время согласования SSH-соединения"), i18n.T("TCP connected, but the SSH handshake did not finish.", "TCP-соединение установлено, но согласование SSH не завершилось."), ErrHandshakeTimeout)
		}
	}
	if ctx.Err() != nil {
		return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("SSH connection cancelled", "подключение по SSH отменено"), i18n.T("The operation was cancelled before the connection could be established.", "Операция отменена до установки соединения."), ctx.Err())
	}
	return classifyDialError(err)
}

// keepAlive probes the connection the way OpenSSH's ServerAliveInterval
// does and closes it when the server stops answering. Without it a link that
// dies without a RST (NAT timeout, lost Wi-Fi) left ExecStream blocked in
// Wait for hours during `docker compose up` or `logs -f`. Ends when the
// client is closed.
func keepAlive(c *ssh.Client, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	missed := 0
	for range t.C {
		reply := make(chan error, 1)
		go func() {
			_, _, err := c.SendRequest("keepalive@openssh.com", true, nil)
			reply <- err
		}()
		select {
		case err := <-reply:
			if err != nil {
				return // closed
			}
			missed = 0
		case <-time.After(every):
			missed++
			if missed >= keepAliveMissed {
				_ = c.Close()
				return
			}
		}
	}
}

// HostKeyFingerprint returns the SSH host key fingerprint from the current connection.
func (d *SSHDeployer) HostKeyFingerprint() string {
	return d.hostFingerprint
}

// HostKeyLine returns the host key seen on the last Connect in
// known_hosts form ("ssh-ed25519 AAAA…"), or "".
func (d *SSHDeployer) HostKeyLine() string {
	return d.hostKeyLine
}

// Upload sends files to the remote host by executing shell commands over SSH.
// Each file is written using a heredoc to avoid requiring an SFTP subsystem.
func (d *SSHDeployer) Upload(ctx context.Context, files []FileEntry) error {
	if d.client == nil {
		return clerrors.New(clerrors.CodeSSHTimeout, i18n.T("not connected", "нет соединения"), i18n.T("Call Connect before Upload.", "Сначала нужно подключение (Connect), затем Upload."))
	}

	for _, f := range files {
		if err := ctx.Err(); err != nil {
			return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("upload cancelled", "загрузка отменена"), i18n.T("The operation was cancelled during file upload.", "Операция отменена во время загрузки файла."), err)
		}

		if err := d.uploadFile(ctx, f); err != nil {
			return err
		}
	}
	return nil
}

// Exec runs a command on the remote host and returns combined output.
func (d *SSHDeployer) Exec(ctx context.Context, cmd string) (string, error) {
	return d.exec(ctx, cmd, nil)
}

// exec is Exec with stdin for the remote command (nil: none).
func (d *SSHDeployer) exec(ctx context.Context, cmd string, stdin []byte) (string, error) {
	if d.client == nil {
		return "", clerrors.New(clerrors.CodeSSHTimeout, i18n.T("not connected", "нет соединения"), i18n.T("Call Connect before Exec.", "Сначала нужно подключение (Connect), затем Exec."))
	}

	session, err := d.client.NewSession()
	if err != nil {
		return "", clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("failed to create SSH session", "не удалось открыть сеанс SSH"), i18n.T("The SSH connection may have been lost.", "Возможно, соединение SSH потеряно."), err)
	}
	defer session.Close()
	if stdin != nil {
		session.Stdin = bytes.NewReader(stdin)
	}

	type execResult struct {
		output []byte
		err    error
	}
	ch := make(chan execResult, 1)
	// The command may change the host: a write of the call
	// (httpretry.CountWrites).
	if err := httpretry.NoteWrite(ctx); err != nil {
		return "", err
	}
	go func() {
		out, execErr := session.CombinedOutput(cmd)
		ch <- execResult{output: out, err: execErr}
	}()

	execTimeout := 120 * time.Second
	timer := time.NewTimer(execTimeout)
	defer timer.Stop()

	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGTERM)
		return "", clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("command execution cancelled", "выполнение команды отменено"), i18n.T("The operation was cancelled during command execution.", "Операция отменена во время выполнения команды."), ctx.Err())
	case <-timer.C:
		_ = session.Signal(ssh.SIGTERM)
		return "", clerrors.New(clerrors.CodeSSHTimeout, i18n.T("command execution timed out", "время выполнения команды истекло"), i18n.Tf("The command did not complete within %s.", "Команда не завершилась за %s.", execTimeout))
	case res := <-ch:
		if res.err != nil {
			return string(res.output), clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("command execution failed", "команда завершилась ошибкой"), i18n.T("Check the command and remote host state.", "Проверьте команду и состояние удалённого хоста."), res.err)
		}
		return string(res.output), nil
	}
}

// ExecStream runs cmd on the remote host, copying its stdout and stderr to
// the given writers as output arrives. Unlike Exec it has no timeout of its
// own: it runs until the command exits or ctx is cancelled (e.g. `logs -f`
// until Ctrl-C). On cancellation the remote command gets SIGTERM, the session
// is closed and the returned error wraps ctx.Err().
func (d *SSHDeployer) ExecStream(ctx context.Context, cmd string, stdout, stderr io.Writer) error {
	open := d.newStreamSession
	if open == nil {
		if d.client == nil {
			return clerrors.New(clerrors.CodeSSHTimeout, i18n.T("not connected", "нет соединения"), i18n.T("Call Connect before ExecStream.", "Сначала нужно подключение (Connect), затем ExecStream."))
		}
		open = d.openStreamSession
	}

	session, err := open(stdout, stderr)
	if err != nil {
		return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("failed to create SSH session", "не удалось открыть сеанс SSH"), i18n.T("The SSH connection may have been lost.", "Возможно, соединение SSH потеряно."), err)
	}
	defer session.Close()

	// The command may change the host: a write of the call
	// (httpretry.CountWrites).
	if err := httpretry.NoteWrite(ctx); err != nil {
		return err
	}
	if err := session.Start(cmd); err != nil {
		return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("failed to start remote command", "не удалось запустить команду на удалённом хосте"), i18n.T("Check the remote host state.", "Проверьте состояние удалённого хоста."), err)
	}

	done := make(chan error, 1)
	go func() { done <- session.Wait() }()

	select {
	case <-ctx.Done():
		_ = session.Signal(ssh.SIGTERM)
		_ = session.Close() // unblocks Wait; without a pty the server may ignore the signal
		<-done
		return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("command execution cancelled", "выполнение команды отменено"), i18n.T("The operation was cancelled during command execution.", "Операция отменена во время выполнения команды."), ctx.Err())
	case err := <-done:
		if err != nil {
			return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("command execution failed", "команда завершилась ошибкой"), i18n.T("Check the command and remote host state.", "Проверьте команду и состояние удалённого хоста."), err)
		}
		return nil
	}
}

func (d *SSHDeployer) openStreamSession(stdout, stderr io.Writer) (streamSession, error) {
	session, err := d.client.NewSession()
	if err != nil {
		return nil, err
	}
	session.Stdout = stdout
	session.Stderr = stderr
	return session, nil
}

// Close terminates the SSH connection.
func (d *SSHDeployer) Close() error {
	if d.client != nil {
		err := d.client.Close()
		d.client = nil
		return err
	}
	return nil
}

// buildHostKeyCallback creates an ssh.HostKeyCallback implementing TOFU or strict checking.
func (d *SSHDeployer) buildHostKeyCallback(knownHostKey string) ssh.HostKeyCallback {
	return func(hostname string, remote net.Addr, key ssh.PublicKey) error {
		fingerprint := fingerprintKey(key)
		d.hostFingerprint = fingerprint
		d.hostKeyLine = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))

		if knownHostKey == "" {
			// TOFU: accept and store the fingerprint.
			return nil
		}

		if fingerprint != knownHostKey {
			return clerrors.New(
				clerrors.CodeSSHHostKeyChanged,
				i18n.Tf("host key mismatch for %s: expected %s, got %s", "ключ хоста %s не совпадает: ожидался %s, получен %s", hostname, knownHostKey, fingerprint),
				i18n.T("The remote host key has changed. This could indicate a MITM attack, a server reinstall, or a switch from a legacy host key algorithm (such as DSA). Verify the new host key fingerprint through an independent channel (for example, the Cloud.ru serial console) before updating the stored host key.", "Ключ удалённого хоста изменился. Это может быть атака «человек посередине», переустановка сервера или переход с устаревшего алгоритма ключа хоста (например, DSA). Если смена ожидаема, сначала сверьте новый отпечаток по независимому каналу (например, через серийную консоль Cloud.ru) и только затем обновите сохранённый ключ хоста."),
			)
		}
		return nil
	}
}

// uploadFile writes one file on the remote host. The content goes on stdin,
// not in the command: a command argument is capped by the remote execve
// (128 KiB per argument on Linux) and by the SSH packet size, and is visible
// to every user in ps — compose files carry passwords in environment:.
func (d *SSHDeployer) uploadFile(ctx context.Context, f FileEntry) error {
	dir := parentDir(f.RemotePath)
	cmd := fmt.Sprintf("mkdir -p %s && cat > %s", shellQuote(dir), shellQuote(f.RemotePath))

	_, err := d.exec(ctx, cmd, f.Content)
	if err != nil {
		return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.Tf("failed to upload %s", "не удалось загрузить %s", f.RemotePath), i18n.T("Check remote path permissions and disk space.", "Проверьте права на удалённый путь и свободное место на диске."), err)
	}
	return nil
}

// fingerprintKey returns a base64-encoded SHA-256 fingerprint of the public key.
func fingerprintKey(key ssh.PublicKey) string {
	return ssh.FingerprintSHA256(key)
}

// classifyDialError converts an SSH dial error into an appropriate CLIError.
func classifyDialError(err error) *clerrors.CLIError {
	msg := err.Error()

	// A host key mismatch is a CLIError from our callback, wrapped by
	// "ssh: handshake failed: %w": check it before the message patterns.
	var cliErr *clerrors.CLIError
	if ok := errorAs(err, &cliErr); ok && cliErr.Code == clerrors.CodeSSHHostKeyChanged {
		return cliErr
	}

	if isTimeoutError(err) {
		return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("SSH connection timed out", "истекло время подключения по SSH"), i18n.T("Check that the host is reachable and the port is open.", "Проверьте, что хост доступен и порт открыт."), err)
	}

	if isHostKeyAlgorithmError(err) {
		return clerrors.Wrap(
			clerrors.CodeSSHHostKeyUnsupported,
			i18n.T("SSH server offers no supported host key algorithm", "сервер SSH не предлагает поддерживаемый алгоритм ключа хоста"),
			i18n.T("Configure the server with a supported host key (Ed25519, RSA, or ECDSA; legacy DSA/ssh-dss is no longer supported). If this VM already had a pinned host key fingerprint in .evo/state.json or .evo/known_hosts, verify the new fingerprint through an independent channel (for example, the Cloud.ru serial console) before updating the stored entry.", "Настройте на сервере поддерживаемый ключ хоста (Ed25519, RSA или ECDSA; устаревший алгоритм DSA/ssh-dss больше не поддерживается). Если для этой ВМ уже был закреплён отпечаток ключа хоста в .evo/state.json или .evo/known_hosts, сначала сверьте новый отпечаток по независимому каналу (например, через серийную консоль Cloud.ru) и только затем обновите сохранённую запись."),
			err,
		)
	}

	// Only a rejected key is an auth failure. Any other "handshake failed"
	// (EOF, connection reset from an sshd that is still starting) is
	// retryable: deploy stops retrying on SSH_AUTH_FAILED.
	if strings.Contains(msg, "unable to authenticate") || strings.Contains(msg, "no supported methods remain") {
		return clerrors.Wrap(clerrors.CodeSSHAuthFailed, i18n.T("SSH authentication failed", "аутентификация SSH не прошла"), i18n.T("Check your SSH key and username.", "Проверьте SSH-ключ и имя пользователя."), err)
	}

	return clerrors.Wrap(clerrors.CodeSSHTimeout, i18n.T("SSH connection failed", "не удалось подключиться по SSH"), i18n.T("Check host, port, and network connectivity.", "Проверьте хост, порт и сеть."), err)
}

// isHostKeyAlgorithmError reports a permanent SSH handshake failure where the
// server offers no host key algorithm supported by the client (for example,
// only legacy ssh-dss/DSA). Only the typed ssh.AlgorithmNegotiationError is
// trusted so remote disconnect/banner text cannot spoof the classification.
func isHostKeyAlgorithmError(err error) bool {
	var algErr *ssh.AlgorithmNegotiationError
	return errors.As(err, &algErr) && algErr.What == "host key"
}

// isTimeoutError checks whether err is a network timeout.
func isTimeoutError(err error) bool {
	netErr, ok := err.(net.Error)
	return ok && netErr.Timeout()
}

// errorAs is a thin helper wrapping errors.As to avoid importing errors
// (since the package name conflicts with our clerrors alias).
func errorAs(err error, target interface{}) bool {
	// We implement a manual type walk to avoid the import name collision.
	for err != nil {
		if cliErr, ok := err.(*clerrors.CLIError); ok {
			if t, ok2 := target.(**clerrors.CLIError); ok2 {
				*t = cliErr
				return true
			}
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

// ShellQuote quotes s as one word for the remote POSIX shell.
func ShellQuote(s string) string { return shellQuote(s) }

// shellQuote wraps a string in single quotes, escaping internal single quotes.
func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\"'\"'") + "'"
}

// parentDir returns the parent directory of a path.
func parentDir(path string) string {
	idx := strings.LastIndex(path, "/")
	if idx <= 0 {
		return "/"
	}
	return path[:idx]
}

// Compile-time check that SSHDeployer implements Deployer.
var _ Deployer = (*SSHDeployer)(nil)
