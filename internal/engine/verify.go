// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/provision"
	"github.com/shatim-ops/evo-cli/internal/state"
	"github.com/shatim-ops/evo-cli/internal/verify"
)

// Verify probes the exposed ports of the active deployment and prints the
// results. An unhealthy service is an error (exit 1): scripts and CI must be
// able to tell a broken deployment from a working one.
func (e *Engine) Verify(ctx context.Context) error {
	stateFile, err := state.Read(state.DefaultPath(e.StateDir))
	if err != nil {
		return err
	}

	// Nothing deployed is not "healthy": verify, like logs, inspects a
	// running deployment and exits 4 without one (DECISIONS D11), so a
	// script's "deploy && verify" cannot pass on an empty directory.
	active := stateFile.PrimaryDeployment()
	if active == nil {
		return clerrors.New(clerrors.CodeVMNotFound,
			i18n.T("no active deployment to verify", "активного развёртывания нет, проверять нечего"),
			deployFirst())
	}
	// The service of a deployment deploy has not finished is not up by
	// design: said as such, not as unhealthy (D76).
	if err := deployUnfinished(active); err != nil {
		return err
	}
	// A stopped VM answers no probe: the cause, not «unhealthy».
	transit, err := e.vmStopped(ctx, active, clerrors.CodeUnhealthy)
	if err != nil {
		return err
	}
	if err := e.verifyVMPrimaryInterface(ctx, active, true); err != nil {
		return err
	}
	if active.FloatingIPUnconfirmed {
		return clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("floating IP for VM %s is not confirmed; refusing to probe ports",
				"привязка floating IP для ВМ %s не подтверждена; проверка портов остановлена", vmDisplay(active.VMID)),
			i18n.T("Re-run 'evo deploy' once the floating IP binding is confirmed (or inspect with 'evo vpc fips').",
				"Повторите 'evo deploy', когда привязка floating IP подтвердится (или проверьте 'evo vpc fips')."))
	}
	targetIP, ok := provision.ConfirmedIPAddress(active.VMIP)
	if !ok {
		return clerrors.New(clerrors.CodeAPIError,
			i18n.Tf("deployment %s has no valid confirmed public IP (%q); refusing to probe ports",
				"у развёртывания %s нет валидного подтверждённого публичного IP (%q); проверка портов остановлена", quoteCloud(active.ID), active.VMIP),
			i18n.T("Re-run 'evo deploy' to confirm or restore the VM's public IP before verifying.",
				"Повторите 'evo deploy', чтобы подтвердить или восстановить публичный IP ВМ перед проверкой."))
	}
	if len(active.ExposedPorts) == 0 {
		if e.Printer.IsJSON() {
			return e.Printer.JSON([]verify.ProbeResult{})
		}
		e.Printer.Success(i18n.T("No exposed ports to verify.", "Открытых портов нет, проверять нечего."))
		return nil
	}

	probe := e.Probe
	if probe == nil {
		probe = verify.Check
	}
	results := probe(ctx, targetIP, active.ExposedPorts, e.timings().VerifyTimeout)

	unhealthy := 0
	for _, r := range results {
		if !r.Healthy {
			unhealthy++
		}
	}

	if e.Printer.IsJSON() {
		if err := e.Printer.JSON(results); err != nil {
			return err
		}
	} else {
		headers := []string{i18n.T("Port", "Порт"), i18n.T("Status", "Ответ"), i18n.T("Healthy", "Работает"), i18n.T("Latency", "Задержка")}
		var rows [][]string
		for _, r := range results {
			healthy := i18n.T("yes", "да")
			status := fmt.Sprintf("%d", r.StatusCode)
			if r.Protocol == "tcp" {
				status = i18n.T("tcp open", "tcp открыт")
			}
			if !r.Healthy {
				healthy = i18n.T("no", "нет")
				if r.Error != "" {
					status = r.Error
				}
			}
			rows = append(rows, []string{
				fmt.Sprintf("%d", r.Port),
				status,
				healthy,
				r.Latency.Round(time.Millisecond).String(),
			})
		}
		e.Printer.Table(headers, rows)
	}

	if unhealthy > 0 {
		return inTransit(clerrors.New(clerrors.CodeUnhealthy,
			i18n.Tf("%d of %d health check(s) failed on %s", "не прошли проверки: %d из %d на %s", unhealthy, len(results), active.VMIP),
			i18n.T("Check the service logs with 'evo logs'.", "Посмотрите журналы сервисов: 'evo logs'.")), active, transit)
	}
	return nil
}
