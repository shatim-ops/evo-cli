// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package intent

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/shatim-ops/evo-cli/internal/history"
)

func TestAcceptedCheckpoints(t *testing.T) {
	for _, finish := range []struct {
		name string
		end  func(Intent, history.Outcome)
	}{{"end", End}, {"keep", Keep}, {"hold", Hold}} {
		t.Run(finish.name, func(t *testing.T) {
			dir := Dir(t.TempDir())
			in, err := Open(dir, Intent{Tool: "vpc_route_create", Name: "net", PID: os.Getpid(), Counts: true, StartedAt: time.Now()})
			if err != nil {
				t.Fatal(err)
			}
			if err := MarkSent(in); err != nil {
				t.Fatal(err)
			}
			before := Pending(dir)
			if len(before) != 1 || !before[0].Sent || before[0].VerificationPending || before[0].AcceptedOperation != "" {
				t.Fatal(before)
			}
			accepted := before[0]
			accepted.AcceptedParent = "vpc_id=parent"
			accepted.AcceptedID, accepted.AcceptedOperation, accepted.OperationMAC = "target", "op", []byte("proof")
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			if err := MarkAccepted(ctx, accepted); err != nil {
				t.Fatal(err)
			}
			finish.end(in, history.Outcome{})
			done := in
			done.ID = "another"
			done.StartedAt = time.Now().Add(time.Hour)
			SettleRecordsWithIDs(dir, done, history.Outcome{Result: history.Created}, nil, false, nil)
			left := Pending(dir)
			if len(left) != 1 || !left[0].VerificationPending || !left[0].Sent || left[0].SentAt.IsZero() || left[0].AcceptedParent != accepted.AcceptedParent || left[0].AcceptedID != "target" || left[0].AcceptedOperation != "op" || string(left[0].OperationMAC) != "proof" {
				t.Fatal(left)
			}
		})
	}
	for _, in := range []Intent{{VerificationPending: true}, {AcceptedID: "resource"}, {AcceptedOperation: "op"}} {
		in.Counts = true
		in.Machine = thisMachine()
		in.PID = os.Getpid()
		if !needsDurableSync(in) || isAbandonedUnsent(in) {
			t.Fatal(in)
		}
	}
}
