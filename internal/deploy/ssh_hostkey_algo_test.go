// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"sync/atomic"
	"testing"

	"golang.org/x/crypto/ssh"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
)

// dsaTestPubKey implements ssh.PublicKey with algorithm "ssh-dss" so tests can
// configure a loopback ssh.ServerConfig advertising a legacy DSA host key even
// after x/crypto v0.59.0 removed DSA from ssh.NewSignerFromKey.
type dsaTestPubKey struct {
	wire []byte
}

const real1024DSAPubBlobB64 = "AAAAB3NzaC1kc3MAAACBAOprjCryDU1XbBmuqBbAURK8RG23hefVgxbGNMnMDZPrRDPW5eqWbfd7Z7xAkn5NIZkj8JnXI0/4wKcCdxx5QoxdeF3kpB4++UU8dAQ5PGMgMMCNYSxONMZpq5jUe8It6QN8D+nZivkMjFklV/qWhnlQ9+miNXljlGoRvtZ2uWwFAAAAFQDS/P2V6R+h/TajKFpCi96nB7+huwAAAIAIl1BaF70n8/u1h0k08emoEphbRxMSBPixohFuhp/CmTtBKXmN7VY9XsLeoG6YBX+5etfF5pA0hGikDQuTrEJULVpopWSoITK+rZDpnjouyjfPAXzrKJLm/SrNC2w8YW6qCV8U7cm79gzSw6CBHkoM/ganoq5kvujeIWJKCf8nBQAAAIEAtvehVirsTqBrToDv+8e+lnJ0FF22b8HOJKcZgRRv/FOoIWB4l1o1KXi9SlBo/9Ov0drc4s2SlgKoNuWxX0WkQRjfYBsUG+NnWkBJ4d1AjCRPQWLUhmKH1w8+KXTIGvsTrVCB+sh7jyXFkGHOc28bF4xELtKEkYwgh8+lePcXzrw="

func newDSATestSigner() ssh.Signer {
	wire, err := base64.StdEncoding.DecodeString(real1024DSAPubBlobB64)
	if err != nil {
		panic(err)
	}
	return dsaTestSigner{pub: dsaTestPubKey{wire: wire}}
}

func (k dsaTestPubKey) Type() string    { return images.SSHKeyAlgoDSA }
func (k dsaTestPubKey) Marshal() []byte { return k.wire }
func (k dsaTestPubKey) Verify(_ []byte, _ *ssh.Signature) error {
	return errors.New("unsupported DSA verify")
}

type dsaTestSigner struct {
	pub dsaTestPubKey
}

func (s dsaTestSigner) PublicKey() ssh.PublicKey { return s.pub }
func (s dsaTestSigner) Sign(_ io.Reader, _ []byte) (*ssh.Signature, error) {
	return &ssh.Signature{Format: images.SSHKeyAlgoDSA, Blob: make([]byte, 40)}, nil
}

func newCustomHostKeysSSHServer(t *testing.T, clientKey ssh.PublicKey, hostKeys []ssh.Signer) (host string, port int, accepts *atomic.Int32) {
	t.Helper()
	cfg := &ssh.ServerConfig{
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if bytes.Equal(k.Marshal(), clientKey.Marshal()) {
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

func TestConnect_DSAOnlyHostKey_IsPermanentUnsupported(t *testing.T) {
	keyPEM, clientPub := clientKeyPair(t)
	dsaSigner := newDSATestSigner()
	dsaFP := ssh.FingerprintSHA256(dsaSigner.PublicKey())
	host, port, accepts := newCustomHostKeysSSHServer(t, clientPub, []ssh.Signer{dsaSigner})

	for _, lang := range []struct {
		code       string
		wantMsg    string
		wantHint1  string
		wantHint2  string
		wantVerify string
	}{
		{
			code:       i18n.EN,
			wantMsg:    "no supported host key algorithm",
			wantHint1:  "Ed25519",
			wantHint2:  "DSA/ssh-dss",
			wantVerify: "independent channel",
		},
		{
			code:       i18n.RU,
			wantMsg:    "не предлагает поддерживаемый алгоритм ключа хоста",
			wantHint1:  "Ed25519",
			wantHint2:  "DSA/ssh-dss",
			wantVerify: "независимому каналу",
		},
	} {
		t.Run(lang.code, func(t *testing.T) {
			prev := i18n.Lang()
			i18n.SetLang(lang.code)
			t.Cleanup(func() { i18n.SetLang(prev) })

			before := accepts.Load()
			d := NewSSHDeployer()
			err := d.Connect(context.Background(), host, port, "user1", keyPEM, dsaFP)
			if err == nil {
				t.Fatal("connect to DSA-only server succeeded")
			}
			if got := codeOf(err); got != clerrors.CodeSSHHostKeyUnsupported {
				t.Fatalf("code = %q, want %q (err: %v)", got, clerrors.CodeSSHHostKeyUnsupported, err)
			}
			if got := accepts.Load() - before; got != 1 {
				t.Errorf("server accepts = %d, want 1", got)
			}
			var ce *clerrors.CLIError
			if !errors.As(err, &ce) {
				t.Fatalf("expected *CLIError, got %T", err)
			}
			if !strings.Contains(ce.Message, lang.wantMsg) {
				t.Errorf("message = %q, want %q", ce.Message, lang.wantMsg)
			}
			for _, want := range []string{lang.wantHint1, lang.wantHint2, lang.wantVerify} {
				if !strings.Contains(ce.Hint, want) {
					t.Errorf("hint = %q, missing %q", ce.Hint, want)
				}
			}
		})
	}
}

func TestConnect_MixedDSAAndEd25519Server_PreservesFingerprintChecks(t *testing.T) {
	keyPEM, clientPub := clientKeyPair(t)
	dsaSigner := newDSATestSigner()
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

	host, port, _ := newCustomHostKeysSSHServer(t, clientPub, []ssh.Signer{dsaSigner, edSigner})

	t.Run("pinned DSA fingerprint rejected as SSH_HOST_KEY_CHANGED", func(t *testing.T) {
		d := NewSSHDeployer()
		err := d.Connect(context.Background(), host, port, "user1", keyPEM, dsaFP)
		if err == nil {
			t.Fatal("connect with pinned DSA fingerprint succeeded on Ed25519 host key")
		}
		if got := codeOf(err); got != clerrors.CodeSSHHostKeyChanged {
			t.Fatalf("code = %q, want %q (err: %v)", got, clerrors.CodeSSHHostKeyChanged, err)
		}
		var ce *clerrors.CLIError
		if errors.As(err, &ce) && !strings.Contains(ce.Hint, "independent channel") {
			t.Errorf("hint = %q, want independent channel verification guidance", ce.Hint)
		}
	})

	t.Run("pinned Ed25519 fingerprint succeeds", func(t *testing.T) {
		d := NewSSHDeployer()
		if err := d.Connect(context.Background(), host, port, "user1", keyPEM, edFP); err != nil {
			t.Fatalf("connect with pinned Ed25519 fingerprint failed: %v", err)
		}
		defer d.Close()
		if got := d.HostKeyFingerprint(); got != edFP {
			t.Errorf("HostKeyFingerprint() = %q, want %q", got, edFP)
		}
	})
}

func TestClassifyDialError_HostKeyAlgorithmNegotiation(t *testing.T) {
	algHostKey := fmt.Errorf("ssh: handshake failed: %w", &ssh.AlgorithmNegotiationError{
		What:                "host key",
		SupportedAlgorithms: []string{ssh.KeyAlgoED25519},
		RequestedAlgorithms: []string{images.SSHKeyAlgoDSA},
	})
	if got := codeOf(classifyDialError(algHostKey)); got != clerrors.CodeSSHHostKeyUnsupported {
		t.Errorf("AlgorithmNegotiationError(host key): code = %q, want %q", got, clerrors.CodeSSHHostKeyUnsupported)
	}

	plainHostKey := errors.New(`ssh: disconnect, reason 11: no common algorithm for host key; we offered: ["ssh-ed25519"], peer offered: ["ssh-dss"]`)
	if got := codeOf(classifyDialError(plainHostKey)); got != clerrors.CodeSSHTimeout {
		t.Errorf("untyped error with matching substring: code = %q, want %q (must not spoof SSH_HOST_KEY_UNSUPPORTED)", got, clerrors.CodeSSHTimeout)
	}

	algCipher := fmt.Errorf("ssh: handshake failed: %w", &ssh.AlgorithmNegotiationError{
		What:                "client to server cipher",
		SupportedAlgorithms: []string{"aes128-gcm@openssh.com"},
		RequestedAlgorithms: []string{"none"},
	})
	if got := codeOf(classifyDialError(algCipher)); got != clerrors.CodeSSHTimeout {
		t.Errorf("non-host-key negotiation error: code = %q, want %q", got, clerrors.CodeSSHTimeout)
	}
}
