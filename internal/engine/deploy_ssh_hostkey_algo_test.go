// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/pem"
	stderrors "errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/deploy"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/images"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
)

type testEngineDSAPubKey struct{ wire []byte }

func (k testEngineDSAPubKey) Type() string    { return images.SSHKeyAlgoDSA }
func (k testEngineDSAPubKey) Marshal() []byte { return k.wire }
func (k testEngineDSAPubKey) Verify([]byte, *ssh.Signature) error {
	return stderrors.New("unsupported")
}

type testEngineDSASigner struct{ pub testEngineDSAPubKey }

func (s testEngineDSASigner) PublicKey() ssh.PublicKey { return s.pub }
func (s testEngineDSASigner) Sign(io.Reader, []byte) (*ssh.Signature, error) {
	return &ssh.Signature{Format: images.SSHKeyAlgoDSA, Blob: make([]byte, 40)}, nil
}

const real1024DSAPubBlobB64 = "AAAAB3NzaC1kc3MAAACBAOprjCryDU1XbBmuqBbAURK8RG23hefVgxbGNMnMDZPrRDPW5eqWbfd7Z7xAkn5NIZkj8JnXI0/4wKcCdxx5QoxdeF3kpB4++UU8dAQ5PGMgMMCNYSxONMZpq5jUe8It6QN8D+nZivkMjFklV/qWhnlQ9+miNXljlGoRvtZ2uWwFAAAAFQDS/P2V6R+h/TajKFpCi96nB7+huwAAAIAIl1BaF70n8/u1h0k08emoEphbRxMSBPixohFuhp/CmTtBKXmN7VY9XsLeoG6YBX+5etfF5pA0hGikDQuTrEJULVpopWSoITK+rZDpnjouyjfPAXzrKJLm/SrNC2w8YW6qCV8U7cm79gzSw6CBHkoM/ganoq5kvujeIWJKCf8nBQAAAIEAtvehVirsTqBrToDv+8e+lnJ0FF22b8HOJKcZgRRv/FOoIWB4l1o1KXi9SlBo/9Ov0drc4s2SlgKoNuWxX0WkQRjfYBsUG+NnWkBJ4d1AjCRPQWLUhmKH1w8+KXTIGvsTrVCB+sh7jyXFkGHOc28bF4xELtKEkYwgh8+lePcXzrw="

func newTestEngineDSASigner() ssh.Signer {
	wire, err := base64.StdEncoding.DecodeString(real1024DSAPubBlobB64)
	if err != nil {
		panic(err)
	}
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

// D134: compose deploy with an explicit DSA key (with or without
// authorized_keys options such as no-pty) in .evo.yaml image_metadata must fail
// with CONFIG_INVALID before consent (0 Gate/FIP/VM calls), while supported
// Ed25519 keys — including with standard authorized_keys options like no-pty —
// succeed and preserve their exact metadata value in CreateVM.
func TestDeploy_ComposeImageMetadata_DSAKeyRefusedBeforeConsent(t *testing.T) {
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " legacy@host"
	dsaWithNoPty := "no-pty " + dsaKey
	_, clientPub := testEngineClientKey(t)
	edKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(clientPub))) + " owner@host"
	edWithNoPty := "no-pty " + edKey
	dsaMultilineComment := "# legacy key\n" + dsaKey
	dsaMultilineMixed := edKey + "\n" + dsaKey
	dsaMultilineNoPty := "# restricted legacy key\n" + dsaWithNoPty
	edMultiline := "# team keys\n" + edKey + "\n" + edWithNoPty

	for _, tc := range []struct {
		name string
		key  string
	}{
		{"explicit DSA key in .evo.yaml refused before consent with 0 FIP and VM calls", dsaKey},
		{"explicit DSA key with no-pty option in .evo.yaml refused before consent with 0 FIP and VM calls", dsaWithNoPty},
		{"multiline comment plus DSA key in .evo.yaml refused before consent with 0 FIP and VM calls", dsaMultilineComment},
		{"multiline Ed25519 plus DSA key in .evo.yaml refused before consent with 0 FIP and VM calls", dsaMultilineMixed},
		{"multiline comment plus no-pty DSA key in .evo.yaml refused before consent with 0 FIP and VM calls", dsaMultilineNoPty},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := catalogForDeploy()
			var fipCalls, vmCalls, gateCalls int
			cloud.createFloatingIPFn = func(_ context.Context, _ provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
				fipCalls++
				return &provision.FloatingIP{ID: "fip-1", IPAddress: "127.0.0.1"}, nil
			}
			cloud.createVMFn = func(_ context.Context, req provision.CreateVMRequest) (*provision.VM, error) {
				vmCalls++
				return &provision.VM{ID: "vm-1", Name: req.Name, Status: "active"}, nil
			}
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			eng.Config.ImageID = imgUbuntu
			eng.Config.ImageMetadata = map[string]string{"public_key": tc.key}

			opts := newDeployOpts(t, dir)
			opts.Gate = func(_ context.Context, _ *confirm.Preview) (bool, error) {
				gateCalls++
				return true, nil
			}
			err := eng.Deploy(context.Background(), opts)
			if err == nil {
				t.Fatal("Deploy accepted explicit DSA key in .evo.yaml")
			}
			if got := clerrors.Reason(err); got != clerrors.CodeConfigInvalid {
				t.Fatalf("reason = %q, want %q (err: %v)", got, clerrors.CodeConfigInvalid, err)
			}
			if got := clerrors.ExitCode(err); got != clerrors.ExitAuth {
				t.Fatalf("exit code = %d, want %d", got, clerrors.ExitAuth)
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("expected *CLIError, got %T", err)
			}
			if !strings.Contains(ce.Message, "ssh-dss") || !strings.Contains(ce.Message, "DSA") {
				t.Errorf("message = %q, want ssh-dss (DSA)", ce.Message)
			}
			if !strings.Contains(ce.Hint, "ssh-keygen -t ed25519") {
				t.Errorf("hint = %q, want Ed25519 guidance", ce.Hint)
			}
			if gateCalls != 0 || fipCalls != 0 || vmCalls != 0 || cloud.createCalled {
				t.Errorf("side effects before refusal: gate=%d fip=%d vm=%d createCalled=%v", gateCalls, fipCalls, vmCalls, cloud.createCalled)
			}
		})
	}

	for _, tc := range []struct {
		name string
		key  string
	}{
		{"explicit Ed25519 key in .evo.yaml succeeds and stays in request metadata", edKey},
		{"explicit Ed25519 key with no-pty in .evo.yaml succeeds and stays verbatim in CreateVM", edWithNoPty},
		{"multiline Ed25519 keys with comment and no-pty stay verbatim byte-for-byte in CreateVM", edMultiline},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cloud := catalogForDeploy()
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			eng.Config.ImageID = imgUbuntu
			eng.Config.ImageMetadata = map[string]string{"public_key": tc.key}

			var res DeployResult
			opts := newDeployOpts(t, dir)
			opts.Result = &res
			if err := eng.Deploy(context.Background(), opts); err != nil {
				t.Fatalf("Deploy with %s failed: %v", tc.name, err)
			}
			if !cloud.createCalled {
				t.Fatal("CreateVM was not called")
			}
			if res.Record.Status != "running" || res.Record.VMID == "" {
				t.Errorf("DeployResult record = %+v, want running with non-empty VMID", res.Record)
			}
			if got := cloud.createReq.ImageMetadata["public_key"]; got != tc.key {
				t.Errorf("CreateVM ImageMetadata[public_key] = %q, want verbatim %q", got, tc.key)
			}
		})
	}
}

// D134: when image metadata details are temporarily unavailable in DeployPreview
// (BootImage == nil after resolving the image by name), an explicit DSA key
// (plain, with authorized_keys options, or multiline) in ImageMetadata must
// still be refused with CONFIG_INVALID and got_preview=false (nil preview).
func TestDeployPreview_UnavailableCatalog_DSARefusedBeforePreview(t *testing.T) {
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " legacy@host"
	dsaWithNoPty := "no-pty " + dsaKey
	_, clientPub := testEngineClientKey(t)
	edKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(clientPub))) + " owner@host"
	edMultiline := "# team keys\n" + edKey + "\nno-pty " + edKey

	newUnavailableCatalogEngine := func(t *testing.T, meta map[string]string) *Engine {
		t.Helper()
		cloud := catalogForDeploy()
		cloud.getImageFn = func(context.Context, string) (*provision.ImageDetail, error) {
			return nil, stderrors.New("image details temporarily unavailable")
		}
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		opts := newDeployOpts(t, dir)
		eng.Config.ComposeFile = opts.ComposeFile
		eng.Config.ImageID = ""
		eng.Config.Image = "Ubuntu-24.04"
		eng.Config.ImageMetadata = meta
		return eng
	}

	for _, tc := range []struct {
		name string
		key  string
	}{
		{"plain_dsa", dsaKey},
		{"no_pty_dsa", dsaWithNoPty},
		{"multiline_comment_dsa", "# legacy\n" + dsaKey},
		{"multiline_ed25519_plus_no_pty_dsa", edKey + "\n" + dsaWithNoPty},
	} {
		t.Run("refuse_"+tc.name, func(t *testing.T) {
			eng := newUnavailableCatalogEngine(t, map[string]string{"public_key": tc.key})
			p, err := eng.DeployPreview(context.Background(), "")
			if p != nil {
				t.Fatalf("DeployPreview returned non-nil preview (got_preview=true) for DSA with BootImage==nil: %+v", p)
			}
			if err == nil {
				t.Fatal("DeployPreview accepted DSA key when BootImage==nil")
			}
			if got := clerrors.Reason(err); got != clerrors.CodeConfigInvalid {
				t.Fatalf("reason = %q, want %q (err: %v)", got, clerrors.CodeConfigInvalid, err)
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("expected *CLIError, got %T", err)
			}
			if !strings.Contains(ce.Message, "ssh-dss") || !strings.Contains(ce.Message, "DSA") {
				t.Errorf("message = %q, want ssh-dss (DSA)", ce.Message)
			}
			if !strings.Contains(ce.Hint, "ssh-keygen -t ed25519") {
				t.Errorf("hint = %q, want Ed25519 guidance", ce.Hint)
			}
		})
	}

	for _, tc := range []struct {
		name string
		val  string
	}{
		{"empty_string", ""},
		{"whitespace_only", "   "},
	} {
		t.Run("refuse_empty_metadata_"+tc.name, func(t *testing.T) {
			eng := newUnavailableCatalogEngine(t, map[string]string{"public_key": tc.val})
			p, err := eng.DeployPreview(context.Background(), "")
			if p != nil {
				t.Fatalf("DeployPreview returned non-nil preview (got_preview=true) for empty value %q with BootImage==nil: %+v", tc.val, p)
			}
			if err == nil {
				t.Fatalf("DeployPreview accepted empty value %q when BootImage==nil", tc.val)
			}
			if got := clerrors.Reason(err); got != clerrors.CodeConfigInvalid {
				t.Fatalf("reason = %q, want %q (err: %v)", got, clerrors.CodeConfigInvalid, err)
			}
			var ce *clerrors.CLIError
			if !stderrors.As(err, &ce) {
				t.Fatalf("expected *CLIError, got %T", err)
			}
			if !strings.Contains(ce.Message, "image_metadata (.evo.yaml)") || !strings.Contains(ce.Message, "public_key") {
				t.Errorf("message = %q, want image_metadata (.evo.yaml) and public_key", ce.Message)
			}
		})
	}

	t.Run("positive_control_ed25519_when_catalog_unavailable", func(t *testing.T) {
		eng := newUnavailableCatalogEngine(t, map[string]string{"public_key": edMultiline})
		p, err := eng.DeployPreview(context.Background(), "")
		if err != nil {
			t.Fatalf("DeployPreview unexpectedly refused Ed25519 with BootImage==nil: %v", err)
		}
		if p == nil {
			t.Fatal("DeployPreview returned nil preview for Ed25519")
		}
		if p.BootImage != nil {
			t.Fatalf("test setup error: expected BootImage==nil, got %+v", p.BootImage)
		}
	})
}

type countingAuth struct {
	calls int
}

func (a *countingAuth) Token(context.Context) (auth.Token, error) {
	a.calls++
	return auth.Token{Value: "test-token", ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// D134: DeployPreview and Deploy refuse an active ssh-dss key in
// .evo/user_authorized_keys (or .evo.yaml image_metadata.public_key) before
// any IAM/cloud HTTP call, while accepting modern keys with standard
// authorized_keys options (no-pty, no-port-forwarding, restrict).
func TestDeployPreview_UserAuthorizedKeys_DSARefusedZeroCallsAndModernOptionsAccepted(t *testing.T) {
	dsaKey := images.SSHKeyAlgoDSA + " " + real1024DSAPubBlobB64 + " legacy@host"
	_, clientPub := testEngineClientKey(t)
	edKey := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(clientPub))) + " owner@host"

	for _, tc := range []struct {
		name    string
		content string
	}{
		{"bare_dsa", dsaKey + "\n"},
		{"no_pty_dsa", "no-pty " + dsaKey + "\n"},
		{"command_no_pty_dsa", `command="echo hi",no-pty ` + dsaKey + "\n"},
		{"mixed_ed25519_and_dsa", "no-pty " + edKey + "\n" + dsaKey + "\n"},
	} {
		t.Run("refuse_user_authorized_keys_"+tc.name, func(t *testing.T) {
			cloud := catalogForDeploy()
			eng, dir := newTestEngine(t, cloud, newMockDeployer())
			authCount := &countingAuth{}
			eng.Auth = authCount
			opts := newDeployOpts(t, dir)
			eng.Config.ComposeFile = opts.ComposeFile
			eng.Config.ImageID = imgUbuntu

			keyPath := filepath.Join(dir, ".evo", "user_authorized_keys")
			if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(keyPath, []byte(tc.content), 0o600); err != nil {
				t.Fatal(err)
			}

			p, err := eng.DeployPreview(context.Background(), "")
			if p != nil || clerrors.Reason(err) != clerrors.CodeConfigInvalid {
				t.Fatalf("DeployPreview = (%v, %v), want nil + CONFIG_INVALID", p, err)
			}
			if !strings.Contains(err.Error(), "ssh-dss") || !strings.Contains(err.Error(), "user_authorized_keys") {
				t.Errorf("DeployPreview error = %q, want ssh-dss and user_authorized_keys", err.Error())
			}
			if authCount.calls != 0 {
				t.Errorf("DeployPreview made %d auth calls before refusing DSA user_authorized_keys, want 0", authCount.calls)
			}

			if err := eng.Deploy(context.Background(), opts); clerrors.Reason(err) != clerrors.CodeConfigInvalid {
				t.Fatalf("Deploy reason = %q, want CONFIG_INVALID (err=%v)", clerrors.Reason(err), err)
			}
			if authCount.calls != 0 {
				t.Errorf("Deploy made %d auth calls before refusing DSA user_authorized_keys, want 0", authCount.calls)
			}
		})
	}

	t.Run("accept_modern_keys_with_options_in_user_authorized_keys", func(t *testing.T) {
		cloud := catalogForDeploy()
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		opts := newDeployOpts(t, dir)
		eng.Config.ComposeFile = opts.ComposeFile
		eng.Config.ImageID = imgUbuntu

		keyPath := filepath.Join(dir, ".evo", "user_authorized_keys")
		if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
			t.Fatal(err)
		}
		content := "no-pty " + edKey + "\nno-port-forwarding,no-pty " + edKey + "\n"
		if err := os.WriteFile(keyPath, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}

		p, err := eng.DeployPreview(context.Background(), "")
		if err != nil || p == nil {
			t.Fatalf("DeployPreview refused modern keys with options in user_authorized_keys: p=%v err=%v", p, err)
		}
	})

	t.Run("legacy_data_dir_reports_actual_path", func(t *testing.T) {
		cloud := catalogForDeploy()
		eng, dir := newTestEngine(t, cloud, newMockDeployer())
		authCount := &countingAuth{}
		eng.Auth = authCount
		opts := newDeployOpts(t, dir)
		eng.Config.ComposeFile = opts.ComposeFile
		eng.Config.ImageID = imgUbuntu

		// Use legacy data directory (.cloudru-vm) and legacy filename without .evo
		// so config.DataDir resolves .cloudru-vm and reports the actual read path.
		_ = os.RemoveAll(filepath.Join(dir, config.DataDirName))
		keyPath := filepath.Join(dir, config.LegacyDataDirName, "captain_authorized_keys")
		if err := os.MkdirAll(filepath.Dir(keyPath), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(keyPath, []byte(dsaKey+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}

		p, err := eng.DeployPreview(context.Background(), "")
		if p != nil || clerrors.Reason(err) != clerrors.CodeConfigInvalid {
			t.Fatalf("DeployPreview = (%v, %v), want nil + CONFIG_INVALID", p, err)
		}
		wantPath := config.LegacyDataDirName + "/captain_authorized_keys"
		if !strings.Contains(err.Error(), wantPath) {
			t.Errorf("error = %q, want actual path %s", err.Error(), wantPath)
		}
		if authCount.calls != 0 {
			t.Errorf("DeployPreview made %d auth calls, want 0", authCount.calls)
		}
	})

	t.Run("compose_multiline_validates_every_line_for_garbage_options_and_cr", func(t *testing.T) {
		for _, bad := range []struct {
			name string
			val  string
		}{
			{"garbage_second_line", edKey + "\nnot-a-valid-key"},
			{"unknown_option", "unknown-opt " + edKey},
			{"flag_with_value", `no-pty="x" ` + edKey},
			{"internal_cr_in_comment", edKey + "\rinjected"},
		} {
			t.Run(bad.name, func(t *testing.T) {
				cloud := catalogForDeploy()
				eng, dir := newTestEngine(t, cloud, newMockDeployer())
				opts := newDeployOpts(t, dir)
				eng.Config.ComposeFile = opts.ComposeFile
				eng.Config.ImageID = imgUbuntu
				eng.Config.ImageMetadata = map[string]string{"public_key": bad.val}

				p, err := eng.DeployPreview(context.Background(), "")
				if p != nil || clerrors.Reason(err) != clerrors.CodeConfigInvalid {
					t.Fatalf("DeployPreview(%s) = (%v, %v), want nil + CONFIG_INVALID", bad.name, p, err)
				}
				var gateCalls int
				opts.Gate = func(_ context.Context, _ *confirm.Preview) (bool, error) {
					gateCalls++
					return true, nil
				}
				if err := eng.Deploy(context.Background(), opts); clerrors.Reason(err) != clerrors.CodeConfigInvalid || gateCalls != 0 || cloud.createCalled {
					t.Fatalf("Deploy(%s): err=%v gateCalls=%d createCalled=%v", bad.name, err, gateCalls, cloud.createCalled)
				}
			})
		}
	})
}

// LOW 3: Logs on a VM in transitional states ("starting", "rebooting") must NOT
// overwrite permanent host-key failure hints (SSH_HOST_KEY_UNSUPPORTED,
// SSH_HOST_KEY_CHANGED) with a "wait until running / vm_get" suggestion.
func TestLogs_TransitionalVMStates_PreserveHostKeyHints(t *testing.T) {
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

	dsaHost, dsaPort, _ := startLoopbackSSHServer(t, clientPub, []ssh.Signer{dsaSigner})
	mixedHost, mixedPort, _ := startLoopbackSSHServer(t, clientPub, []ssh.Signer{dsaSigner, edSigner})

	for _, lang := range []struct {
		code       string
		wantVerify string
		wantAlgo   string
	}{
		{code: i18n.EN, wantVerify: "independent channel", wantAlgo: "Ed25519"},
		{code: i18n.RU, wantVerify: "независимому каналу", wantAlgo: "Ed25519"},
	} {
		for _, vmStatus := range []string{"starting", "rebooting"} {
			for _, tc := range []struct {
				name       string
				host       string
				port       int
				wantReason string
				checkAlgo  bool
			}{
				{name: "SSH_HOST_KEY_UNSUPPORTED", host: dsaHost, port: dsaPort, wantReason: clerrors.CodeSSHHostKeyUnsupported, checkAlgo: true},
				{name: "SSH_HOST_KEY_CHANGED", host: mixedHost, port: mixedPort, wantReason: clerrors.CodeSSHHostKeyChanged, checkAlgo: false},
			} {
				t.Run(lang.code+"/"+vmStatus+"/"+tc.name, func(t *testing.T) {
					prev := i18n.Lang()
					i18n.SetLang(lang.code)
					t.Cleanup(func() { i18n.SetLang(prev) })

					cloud := &mockCloudAPI{
						getVMFn: func(_ context.Context, id string) (*provision.VM, error) {
							return &provision.VM{ID: id, Name: "web", Status: vmStatus}, nil
						},
					}
					dep := &loopbackSSHDeployer{SSHDeployer: deploy.NewSSHDeployer(), port: tc.port}
					eng, dir := newTestEngine(t, cloud, newMockDeployer())
					eng.Deployer = dep
					eng.SSHKeyPEM = keyPEM

					sf := &state.File{Version: 1}
					sf.UpsertDeployment(state.DeploymentRecord{
						ID: "dep-1", VMID: "vm-1", VMIP: tc.host, SSHUser: "user1", Status: "running",
						SSHHostKeyFingerprint: dsaFP,
					})
					if err := state.Write(state.DefaultPath(dir), sf); err != nil {
						t.Fatal(err)
					}

					err := eng.Logs(context.Background(), LogsOptions{Tail: 10})
					if err == nil {
						t.Fatalf("Logs unexpectedly succeeded")
					}
					if got := clerrors.Reason(err); got != tc.wantReason {
						t.Fatalf("reason = %q, want %q (err: %v)", got, tc.wantReason, err)
					}
					var transitErr *VMInTransitError
					if stderrors.As(err, &transitErr) {
						t.Errorf("permanent host-key error was wrapped in VMInTransitError: %v", err)
					}
					var ce *clerrors.CLIError
					if !stderrors.As(err, &ce) {
						t.Fatalf("expected *CLIError, got %T", err)
					}
					if ce.Details["next_tool"] == "vm_get" || ce.Details["cause"] == "vm_in_transition" {
						t.Errorf("Details overwritten with transit metadata: %v", ce.Details)
					}
					if !strings.Contains(ce.Hint, lang.wantVerify) {
						t.Errorf("Hint lost independent-channel verification guidance: %q", ce.Hint)
					}
					if tc.checkAlgo && !strings.Contains(ce.Hint, lang.wantAlgo) {
						t.Errorf("Hint lost host-key algorithm guidance: %q", ce.Hint)
					}
				})
			}
		}
	}
}
