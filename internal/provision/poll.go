// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package provision

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
)

// PollRead checks the outcome of an accepted change without replaying it.
// A pending result (false, nil) and transient read failures share one budget.
// A caller handling token refresh itself gets at most one immediate retry.
func PollRead(ctx context.Context, base time.Duration, refresh func(error) bool, read func(context.Context) (bool, error)) (bool, error) {
	ctx = httpretry.Once(ctx)
	if refresh != nil {
		ctx = httpretry.NoStatusRetries(ctx)
	}
	var done bool
	var err error
	for _, delay := range [...]time.Duration{0, base, 2 * base, 4 * base, 8 * base} {
		if delay > 0 {
			select {
			case <-ctx.Done():
				return false, ctx.Err()
			case <-time.After(delay):
			}
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		done, err = read(ctx)
		if err != nil && refresh != nil && ctx.Err() == nil && refresh(err) {
			refresh = nil
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			done, err = read(ctx)
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if done || err != nil && !TransientReadError(err) {
			return done, err
		}
	}
	return false, err
}

// TransientReadError identifies read failures that may clear on the next poll.
func TransientReadError(err error) bool {
	if httpretry.RouteNotFound(err) || clerrors.TLSUntrusted(err) {
		return false
	}
	status := HTTPStatus(err)
	if status != 0 {
		return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 && status < 600
	}
	// A body read can hit the HTTP client's own timeout while ctx is live.
	var timeout net.Error
	reason := clerrors.Reason(err)
	return reason == clerrors.CodeAPIUnreachable || reason == clerrors.CodeAPIRateLimited ||
		errors.As(err, &timeout) && timeout.Timeout()
}
