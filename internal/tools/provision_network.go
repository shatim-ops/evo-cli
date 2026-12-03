// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"strings"

	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
)

// The address and port helpers consume their own cloud responses: they show
// progress, build SSH commands and store IDs for cleanup. Reject an echo
// before handing any such response to them.
type provisionNetwork struct {
	provision.CloudAPI
	password string
}

func (n provisionNetwork) check(value any, err error) error {
	if err != nil {
		if !strings.Contains(err.Error(), n.password) {
			return err
		}
	} else {
		// All characters in a generated password are literal in JSON. Marshal
		// the decoded response so that wire escapes cannot conceal a match.
		b, marshalErr := json.Marshal(value)
		if marshalErr == nil && !bytes.Contains(b, []byte(n.password)) {
			return nil
		}
	}
	msg := i18n.T("the network response contains invalid resource data", "в ответе сети получены недопустимые сведения о ресурсе")
	if st := provision.HTTPStatus(err); st != 0 {
		return clierrors.Wrap(clierrors.CodeAPIError, msg, "", &provision.StatusError{Status: st})
	}
	return clierrors.New(clierrors.CodeAPIError, msg, "")
}

func checkedNetworkValue[T any](n provisionNetwork, value T, err error) (T, error) {
	if check := n.check(value, err); check != nil {
		var zero T
		return zero, check
	}
	return value, nil
}

func (n provisionNetwork) GetFloatingIP(ctx context.Context, id string) (*provision.FloatingIP, error) {
	value, err := n.CloudAPI.GetFloatingIP(ctx, id)
	return checkedNetworkValue(n, value, err)
}

func (n provisionNetwork) CreateFloatingIP(ctx context.Context, req provision.CreateFloatingIPRequest) (*provision.FloatingIP, error) {
	value, err := n.CloudAPI.CreateFloatingIP(ctx, req)
	return checkedNetworkValue(n, value, err)
}

func (n provisionNetwork) ListFloatingIPs(ctx context.Context, project string) ([]*provision.FloatingIP, error) {
	value, err := n.CloudAPI.ListFloatingIPs(ctx, project)
	return checkedNetworkValue(n, value, err)
}

func (n provisionNetwork) AttachFloatingIP(ctx context.Context, id, project, iface, name string) (*provision.FloatingIP, error) {
	value, err := n.CloudAPI.AttachFloatingIP(ctx, id, project, iface, name)
	return checkedNetworkValue(n, value, err)
}

func (n provisionNetwork) DeleteFloatingIP(ctx context.Context, id, project string) error {
	return n.check(nil, n.CloudAPI.DeleteFloatingIP(ctx, id, project))
}

func (n provisionNetwork) GetVMDetail(ctx context.Context, id string) (*provision.VMDetail, error) {
	value, err := n.CloudAPI.GetVMDetail(ctx, id)
	return checkedNetworkValue(n, value, err)
}

func (n provisionNetwork) AddSecurityGroupRule(ctx context.Context, group, project string, rule provision.SGRule) (*provision.SGRule, error) {
	value, err := n.CloudAPI.AddSecurityGroupRule(ctx, group, project, rule)
	return checkedNetworkValue(n, value, err)
}

func (n provisionNetwork) ListSecurityGroupRules(ctx context.Context, group string) ([]*provision.SGRule, error) {
	value, err := n.CloudAPI.ListSecurityGroupRules(ctx, group)
	return checkedNetworkValue(n, value, err)
}
