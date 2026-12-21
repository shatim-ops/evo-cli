// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"

	"github.com/shatim-ops/evo-cli/internal/config"
)

// VMAccessMode describes how the owner can receive credentials for a new VM.
type VMAccessMode uint8

const (
	VMAccessLocal VMAccessMode = iota
	VMAccessPersonal
	VMAccessHTTP
)

type vmAccessContextKey struct{}
type vmAccessContext struct {
	mode    VMAccessMode
	binding string
}

// WithVMAccessMode sets the delivery mode at the boundary of a tool call.
func WithVMAccessMode(ctx context.Context, mode VMAccessMode) context.Context {
	return context.WithValue(ctx, vmAccessContextKey{}, vmAccessContext{mode: mode})
}

// WithPersonalVMAccess binds a direct CLI call to the credentials confirmed
// in the browser. The binding is checked again against the VM's actual engine.
func WithPersonalVMAccess(ctx context.Context, binding string) context.Context {
	if binding == "" {
		return WithVMAccessMode(ctx, VMAccessLocal)
	}
	return context.WithValue(ctx, vmAccessContextKey{}, vmAccessContext{mode: VMAccessPersonal, binding: binding})
}

func vmAccessModeOf(ctx context.Context) VMAccessMode {
	a, _ := ctx.Value(vmAccessContextKey{}).(vmAccessContext)
	return a.mode
}

func vmAccessModeForConfig(ctx context.Context, cfg config.Config) VMAccessMode {
	a, _ := ctx.Value(vmAccessContextKey{}).(vmAccessContext)
	if a.binding != "" && a.binding != cfg.PersonalLoginBinding() {
		return VMAccessLocal
	}
	return a.mode
}
