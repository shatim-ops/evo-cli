// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"io"
	"net"
	"net/url"
	"slices"
	"strings"
	"syscall"

	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// OpReader performs one GET. OpTracker owns the retry budget, including
// transport retries, so a failed poll never replays the original mutation.
type OpReader func(context.Context) (map[string]any, error)

type verificationState uint8

const (
	Desired verificationState = iota
	Previous
	ForeignEdit
)

// classifySet compares snapshots without modifying the inputs (which can
// also be part of a signed receipt or the arguments of a preview).
func classifySet(current, desired, previous []string) verificationState {
	canonical := func(values []string) []string {
		copyOf := slices.Clone(values)
		slices.Sort(copyOf)
		return slices.Compact(copyOf)
	}
	got := canonical(current)
	switch {
	case slices.Equal(got, canonical(desired)):
		return Desired
	case slices.Equal(got, canonical(previous)):
		return Previous
	default:
		return ForeignEdit
	}
}

var errVerificationConflict = i18n.Err("The resource changed during verification. Check the conflicting change before continuing.", "Ресурс изменился во время проверки. Проверьте конфликтующее изменение перед продолжением.")

type opVerify func(context.Context, map[string]any) (verificationState, error)

// OpTracker follows an accepted operation. Verify, when present, reads the
// resource after a terminal success. A stale snapshot needs another read,
// while a different edit must never restart the write.
type OpTracker struct {
	Read   OpReader
	Verify opVerify
}

// readOperation recovers the wire presence of done before classifying a
// typed result. An omitted done is not an explicit running state.
func (read OpReader) readOperation(ctx context.Context) (map[string]any, httpretry.PollResponse, error) {
	ctx, meta := httpretry.ObservePoll(ctx)
	m, err := read(ctx)
	if meta.DoneAbsent && m["done"] == false {
		delete(m, "done")
	}
	return m, *meta, err
}

func (tracker OpTracker) poll(ctx context.Context, resourceRead bool) (map[string]any, verificationState, httpretry.PollResponse, error) {
	var m map[string]any
	var err error
	var retryAfter httpretry.PollResponse
	if resourceRead {
		m, err = tracker.Read(ctx)
	} else {
		m, retryAfter, err = tracker.Read.readOperation(ctx)
	}
	if err != nil || !opTerminal(m) {
		return m, Previous, retryAfter, err
	}
	if tracker.Verify == nil {
		return m, Desired, retryAfter, nil
	}
	if _, _, failed := opFailure(m["error"]); failed {
		return m, Desired, retryAfter, nil
	}
	state, err := tracker.Verify(ctx, m)
	if err == nil && state == ForeignEdit {
		err = errVerificationConflict
	}
	return m, state, retryAfter, err
}

func temporaryOpRead(err error) bool {
	if status := apiStatus(err); status != 0 {
		return status == 429 || status >= 500 && status < 600
	}
	if !httpretry.RetryableTransport(err) {
		return false
	}
	var transport *url.Error
	if errors.As(err, &transport) {
		return true
	}
	var ne net.Error
	var errno syscall.Errno
	if errors.As(err, &errno) {
		switch errno {
		case syscall.ENETUNREACH, syscall.EHOSTUNREACH, syscall.ECONNABORTED, syscall.ECONNRESET, syscall.ECONNREFUSED, syscall.EPIPE, 10054:
			return true
		}
	}
	// The standard library's HTTP/2 stream errors have no exported type.
	if strings.Contains(err.Error(), "GOAWAY") || strings.Contains(err.Error(), "INTERNAL_ERROR") {
		return true
	}
	return isTypedLocalTimeout(err) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.As(err, &ne) && ne.Temporary()
}
