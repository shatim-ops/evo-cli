// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package deploy

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestConnectContextTimeout(t *testing.T) {
	for _, tc := range []struct {
		name          string
		timeout, want time.Duration
	}{
		{"zero", 0, 10 * time.Second},
		{"negative", -time.Second, 10 * time.Second},
		{"positive", 150 * time.Millisecond, 150 * time.Millisecond},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				client := &SSHDeployer{connectTimeout: tc.timeout}
				ctx, cancel := client.connectContext(t.Context())
				defer cancel()
				deadline, ok := ctx.Deadline()
				if !ok || time.Until(deadline) != tc.want {
					t.Fatalf("attempt deadline in %v, want %v", time.Until(deadline), tc.want)
				}
			})
		})
	}
}

func TestConnectAlreadyCanceled(t *testing.T) {
	key, pub := clientKeyPair(t)
	host, port := newTestSSHServer(t, pub, okHandler).hostPort(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	client := &SSHDeployer{}
	defer client.Close()
	err := client.Connect(ctx, host, port, "user1", key, "")
	if codeOf(err) != clerrors.CodeSSHTimeout || !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want SSH_TIMEOUT wrapping context.Canceled", err)
	}
}

func TestConnectSilentHandshake_D69(t *testing.T) {
	for _, tc := range []struct {
		name    string
		timeout time.Duration
		want    error
	}{
		{"attempt timeout", 600 * time.Millisecond, ErrHandshakeTimeout},
		{"parent cancellation", -time.Second, context.Canceled},
		{"parent deadline with default timeout", 0, context.DeadlineExceeded},
		{"parent deadline with positive timeout", 5 * time.Second, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("D69 listen: %v", err)
			}
			defer listener.Close()
			key, pub := clientKeyPair(t)
			client := &SSHDeployer{connectTimeout: tc.timeout}
			defer client.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.want == context.DeadlineExceeded {
				var end context.CancelFunc
				ctx, end = context.WithTimeout(ctx, 600*time.Millisecond)
				defer end()
			}
			finished := make(chan error, 1)
			go func() {
				finished <- client.Connect(ctx, "127.0.0.1", listener.Addr().(*net.TCPAddr).Port, "user1", key, "")
			}()
			deadline := time.Now().Add(4 * time.Second)
			if err := listener.(*net.TCPListener).SetDeadline(deadline); err != nil {
				t.Fatalf("D69 accept deadline: %v", err)
			}
			peer, err := listener.Accept()
			if err != nil {
				t.Fatalf("D69 accept: %v", err)
			}
			defer peer.Close()
			if err := peer.SetReadDeadline(deadline); err != nil {
				t.Fatalf("D69 read deadline: %v", err)
			}
			reader := bufio.NewReader(peer)
			if _, err := reader.ReadString('\n'); err != nil {
				t.Fatalf("D69 client SSH banner: %v", err)
			}
			if tc.want == context.Canceled {
				cancel()
			}
			select {
			case err := <-finished:
				if codeOf(err) != clerrors.CodeSSHTimeout || !errors.Is(err, tc.want) {
					t.Fatalf("D69 got %v, want SSH_TIMEOUT wrapping %v", err, tc.want)
				}
			case <-time.After(time.Until(deadline)):
				t.Fatal("D69 handshake did not return")
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("D69 peer read: %v, want EOF", err)
			}
			if tc.want == ErrHandshakeTimeout {
				server := newTestSSHServer(t, pub, okHandler)
				host, port := server.hostPort(t)
				if err := client.Connect(ctx, host, port, "user1", key, ""); err != nil {
					t.Fatalf("D69 retry failed: %v", err)
				}
				if _, err := client.Exec(ctx, "true"); err != nil {
					t.Fatalf("D69 retry session unusable: %v", err)
				}
				time.Sleep(3 * client.connectTimeout)
				if _, err := client.Exec(ctx, "true"); err != nil {
					t.Fatalf("D69 retry session unusable after the attempt deadline: %v", err)
				}
			}
		})
	}
}
