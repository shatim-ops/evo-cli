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
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
)

func TestConnectSilentHandshake_D69(t *testing.T) {
	for _, scenario := range []string{"attempt timeout", "parent cancellation", "parent deadline"} {
		t.Run(scenario, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatalf("D69 listen: %v", err)
			}
			defer listener.Close()
			key, pub := clientKeyPair(t)
			client := NewSSHDeployer()
			defer client.Close()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			want := ErrHandshakeTimeout
			switch scenario {
			case "attempt timeout":
				client.connectTimeout = 600 * time.Millisecond
			case "parent cancellation":
				want = context.Canceled
			case "parent deadline":
				var end context.CancelFunc
				ctx, end = context.WithTimeout(ctx, 600*time.Millisecond)
				defer end()
				want = context.DeadlineExceeded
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
			if scenario == "parent cancellation" {
				cancel()
			}
			select {
			case err := <-finished:
				if codeOf(err) != clerrors.CodeSSHTimeout || !errors.Is(err, want) {
					t.Fatalf("D69 got %v, want SSH_TIMEOUT wrapping %v", err, want)
				}
			case <-time.After(time.Until(deadline)):
				t.Fatal("D69 handshake did not return")
			}
			if _, err := reader.ReadByte(); err != io.EOF {
				t.Fatalf("D69 peer read: %v, want EOF", err)
			}
			if scenario == "attempt timeout" {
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
