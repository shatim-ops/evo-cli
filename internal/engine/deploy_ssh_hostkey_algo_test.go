// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	stderrors "errors"
	"io"
	"math/big"
	"net"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type testEngineDSAPubKey struct{ wire []byte }

func (k testEngineDSAPubKey) Type() string    { return ssh.InsecureKeyAlgoDSA }
func (k testEngineDSAPubKey) Marshal() []byte { return k.wire }
func (k testEngineDSAPubKey) Verify([]byte, *ssh.Signature) error {
	return stderrors.New("unsupported")
}

type testEngineDSASigner struct{ pub testEngineDSAPubKey }

func (s testEngineDSASigner) PublicKey() ssh.PublicKey { return s.pub }
func (s testEngineDSASigner) Sign(io.Reader, []byte) (*ssh.Signature, error) {
	return &ssh.Signature{Format: ssh.InsecureKeyAlgoDSA, Blob: make([]byte, 40)}, nil
}

func newTestEngineDSASigner() ssh.Signer {
	wire := ssh.Marshal(struct {
		Type       string
		P, Q, G, Y *big.Int
	}{
		Type: ssh.InsecureKeyAlgoDSA,
		P:    big.NewInt(0x7fffffff),
		Q:    big.NewInt(0x7fff),
		G:    big.NewInt(2),
		Y:    big.NewInt(0x1234567),
	})
	return testEngineDSASigner{pub: testEngineDSAPubKey{wire: wire}}
}

// loopbackSSHDeployer wraps a real deploy.SSHDeployer, routing port 22 to a
// local test SSH server port and counting Connect attempts.
type loopbackSSHDeployer struct {
	*deploy.SSHDeployer
	port  int
	calls atomic.Int32
}

func (d *loopbackSSHDeployer) Connect(ctx context.Context, host string, _ int, user string, keyPEM []byte, knownHostKey string) error {
	d.calls.Add(1)
	return d.SSHDeployer.Connect(ctx, host, d.port, user, keyPEM, knownHostKey)
}

func startLoopbackSSHServer(t *testing.T, clientPub ssh.PublicKey, hostKeys []ssh.Signer) (host string, port int, accepts *atomic.Int32) {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(k.Marshal(), clientPub.Marshal()) {
				return nil, nil
			}
			return nil, io.EOF
		},
	}
	for _, hk := range hostKeys {
		cfg.AddHostKey(hk)
	}
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ln.Close() })
	var count atomic.Int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			count.Add(1)
			go func(conn net.Conn) {
				sc, chans, reqs, err := ssh.NewServerConn(conn, cfg)
				if err != nil {
					_ = conn.Close()
					return
				}
				go ssh.DiscardRequests(reqs)
				go func() {
					for nc := range chans {
						_ = nc.Reject(ssh.UnknownChannelType, "")
					}
				}()
				_ = sc.Wait()
			}(c)
		}
	}()
	h, portStr, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	var p int
	for _, r := range portStr {
		p = p*10 + int(r-'0')
	}
	return h, p, &count
}

func testEngineClientKey(t *testing.T) ([]byte, ssh.PublicKey) {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	block, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(block), signer.PublicKey()
}

// A DSA-only SSH server fails waitForSSH on the very first attempt
// with SSH_HOST_KEY_UNSUPPORTED (not SSH_TIMEOUT) and zero retries; a mixed
// DSA+Ed25519 server keeps both pinned-fingerprint checks.
func TestWaitForSSH_DSAOnlyStopsOnFirstAttemptAndMixedPreservesFingerprintChecks(t *testing.T) {
	keyPEM, clientPub := testEngineClientKey(t)
	dsaSigner := newTestEngineDSASigner()
	dsaFP := ssh.FingerprintSHA256(dsaSigner.PublicKey())

	_, edPriv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	edSigner, err := ssh.NewSignerFromKey(edPriv)
	if err != nil {
		t.Fatal(err)
	}
	edFP := ssh.FingerprintSHA256(edSigner.PublicKey())

	t.Run("DSA-only server stops after 1 attempt", func(t *testing.T) {
		host, port, accepts := startLoopbackSSHServer(t, clientPub, []ssh.Signer{dsaSigner})
		dep := &loopbackSSHDeployer{SSHDeployer: deploy.NewSSHDeployer(), port: port}
		eng, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
		eng.Deployer = dep
		eng.SSHKeyPEM = keyPEM

		err := eng.waitForSSH(context.Background(), host, "user1", dsaFP, &state.SSHWait{Since: clock.Now(), Limit: 5})
		if err == nil {
			t.Fatal("waitForSSH succeeded on DSA-only server")
		}
		if got := clerrors.Reason(err); got != clerrors.CodeSSHHostKeyUnsupported {
			t.Fatalf("reason = %q, want %q (err: %v)", got, clerrors.CodeSSHHostKeyUnsupported, err)
		}
		if got := dep.calls.Load(); got != 1 {
			t.Errorf("Connect attempts = %d, want 1 (no retries)", got)
		}
		if got := accepts.Load(); got != 1 {
			t.Errorf("server TCP accepts = %d, want 1", got)
		}
	})

	t.Run("mixed DSA+Ed25519 server with pinned DSA fingerprint returns SSH_HOST_KEY_CHANGED in 1 attempt", func(t *testing.T) {
		host, port, accepts := startLoopbackSSHServer(t, clientPub, []ssh.Signer{dsaSigner, edSigner})
		dep := &loopbackSSHDeployer{SSHDeployer: deploy.NewSSHDeployer(), port: port}
		eng, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
		eng.Deployer = dep
		eng.SSHKeyPEM = keyPEM

		err := eng.waitForSSH(context.Background(), host, "user1", dsaFP, &state.SSHWait{Since: clock.Now(), Limit: 5})
		if err == nil {
			t.Fatal("waitForSSH succeeded despite DSA fingerprint mismatch")
		}
		if got := clerrors.Reason(err); got != clerrors.CodeSSHHostKeyChanged {
			t.Fatalf("reason = %q, want %q (err: %v)", got, clerrors.CodeSSHHostKeyChanged, err)
		}
		if got := dep.calls.Load(); got != 1 {
			t.Errorf("Connect attempts = %d, want 1", got)
		}
		if got := accepts.Load(); got != 1 {
			t.Errorf("server TCP accepts = %d, want 1", got)
		}
	})

	t.Run("mixed DSA+Ed25519 server with pinned Ed25519 fingerprint succeeds", func(t *testing.T) {
		host, port, _ := startLoopbackSSHServer(t, clientPub, []ssh.Signer{dsaSigner, edSigner})
		dep := &loopbackSSHDeployer{SSHDeployer: deploy.NewSSHDeployer(), port: port}
		defer dep.Close()
		eng, _ := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
		eng.Deployer = dep
		eng.SSHKeyPEM = keyPEM

		if err := eng.waitForSSH(context.Background(), host, "user1", edFP, &state.SSHWait{Since: clock.Now(), Limit: 5}); err != nil {
			t.Fatalf("waitForSSH with pinned Ed25519 failed: %v", err)
		}
		if got := dep.calls.Load(); got != 1 {
			t.Errorf("Connect attempts = %d, want 1", got)
		}
	})
}

func TestDeployAndLogs_DSAOnlyHostKey_RecordsPermanentStatus(t *testing.T) {
	keyPEM, clientPub := testEngineClientKey(t)
	dsaSigner := newTestEngineDSASigner()
	dsaFP := ssh.FingerprintSHA256(dsaSigner.PublicKey())

	host, port, accepts := startLoopbackSSHServer(t, clientPub, []ssh.Signer{dsaSigner})

	t.Run("Deploy records ssh_host_key_unsupported after 1 attempt", func(t *testing.T) {
		dep := &loopbackSSHDeployer{SSHDeployer: deploy.NewSSHDeployer(), port: port}
		eng, dir := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
		eng.Deployer = dep
		eng.SSHKeyPEM = keyPEM
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: "dep-1", VMID: "vm-1", VMIP: host, SSHUser: "user1", Status: "running",
			SSHHostKeyFingerprint: dsaFP, ComposeHash: "old",
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}

		before := accepts.Load()
		err := eng.Deploy(context.Background(), newDeployOpts(t, dir))
		if got := clerrors.Reason(err); got != clerrors.CodeSSHHostKeyUnsupported {
			t.Fatalf("Deploy reason = %q, want %q (err: %v)", got, clerrors.CodeSSHHostKeyUnsupported, err)
		}
		if got := dep.calls.Load(); got != 1 {
			t.Errorf("Deploy Connect attempts = %d, want 1", got)
		}
		if got := accepts.Load() - before; got != 1 {
			t.Errorf("server accepts = %d, want 1", got)
		}
		rec := readActive(t, dir)
		if rec == nil || rec.Status != "ssh_host_key_unsupported" {
			t.Fatalf("recorded status = %+v, want ssh_host_key_unsupported", rec)
		}
	})

	t.Run("Logs surfaces SSH_HOST_KEY_UNSUPPORTED", func(t *testing.T) {
		dep := &loopbackSSHDeployer{SSHDeployer: deploy.NewSSHDeployer(), port: port}
		eng, dir := newTestEngine(t, &mockCloudAPI{}, newMockDeployer())
		eng.Deployer = dep
		eng.SSHKeyPEM = keyPEM
		sf := &state.File{Version: 1}
		sf.UpsertDeployment(state.DeploymentRecord{
			ID: "dep-1", VMID: "vm-1", VMIP: host, SSHUser: "user1", Status: "running",
			SSHHostKeyFingerprint: dsaFP,
		})
		if err := state.Write(state.DefaultPath(dir), sf); err != nil {
			t.Fatal(err)
		}
		err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
		if got := clerrors.Reason(err); got != clerrors.CodeSSHHostKeyUnsupported {
			t.Fatalf("Logs reason = %q, want %q (err: %v)", got, clerrors.CodeSSHHostKeyUnsupported, err)
		}
	})
}
