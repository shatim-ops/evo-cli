// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package floatingip

import (
	"context"
	"errors"
	"net"
	"net/http"
	"strings"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// NotFound accepts an unclassified DELETE 404 to proceed to a verifying GET.
func NotFound(err error) bool {
	var cliErr *clerrors.CLIError
	return provision.HTTPStatus(err) == http.StatusNotFound ||
		(errors.As(err, &cliErr) && (cliErr.Code == clerrors.CodeNotFound || cliErr.Code == clerrors.CodeVMNotFound))
}

// ServiceNotFound requires the adapter's classified resource-not-found.
// A generic API error carrying 404 may refer to a missing gateway route.
func ServiceNotFound(err error) bool {
	reason := clerrors.Reason(err)
	status := provision.HTTPStatus(err)
	return (reason == clerrors.CodeNotFound || reason == clerrors.CodeVMNotFound) && (status == 0 || status == http.StatusNotFound)
}

// Gone confirms that the address in a receipt is gone by reading its own
// card. A successful DELETE, an incomplete response or a failed read do
// not settle a billed resource.
func Gone(ctx context.Context, cloud provision.CloudAPI, id string) (bool, error) {
	id = strings.TrimSpace(id)
	if id == "" {
		return false, clerrors.New(clerrors.CodeAPIError, i18n.T("The floating IP ID is missing. Its release is unconfirmed.", "Не указан ID плавающего IP. Освобождение не подтверждено."), "")
	}
	fip, err := provision.ReadFloatingIPForCleanup(ctx, cloud, id)
	if ServiceNotFound(err) {
		return true, nil
	}
	if err != nil {
		return false, err
	}
	if fip == nil || !projectscope.SameResourceID(fip.ID, id) {
		return false, clerrors.New(clerrors.CodeAPIError, i18n.T("The service did not return the requested floating IP ID. Its release is unconfirmed.", "Сервис не вернул запрошенный ID плавающего IP. Освобождение не подтверждено."), "")
	}
	return false, nil
}

// WaitGone polls only after DELETE. A visible card or a transient read failure
// can outlast the request. Keep the retry budget here, including at most one
// immediate retry if the caller refreshes a refused token.
func WaitGone(ctx context.Context, cloud provision.CloudAPI, id string, base time.Duration, refresh func(error) bool) (bool, error) {
	ctx = httpretry.Once(ctx)
	if refresh != nil {
		ctx = httpretry.NoStatusRetries(ctx)
	}
	var gone bool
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
		gone, err = Gone(ctx, cloud, id)
		if err != nil && refresh != nil && ctx.Err() == nil && refresh(err) {
			refresh = nil
			if ctx.Err() != nil {
				return false, ctx.Err()
			}
			gone, err = Gone(ctx, cloud, id)
		}
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		if gone || err != nil && !retryReleaseRead(err) {
			return gone, err
		}
	}
	return false, err
}

func retryReleaseRead(err error) bool {
	if httpretry.RouteNotFound(err) || clerrors.TLSUntrusted(err) {
		return false
	}
	status := provision.HTTPStatus(err)
	if status != 0 {
		return status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500 && status < 600
	}
	// A body read can hit the HTTP client's own timeout while ctx is live.
	var timeout net.Error
	reason := clerrors.Reason(err)
	return reason == clerrors.CodeAPIUnreachable || reason == clerrors.CodeAPIRateLimited ||
		errors.As(err, &timeout) && timeout.Timeout()
}
