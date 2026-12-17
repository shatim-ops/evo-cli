// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"strings"
	"time"

	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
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
	transit, err := e.verifyVMForProbe(ctx, active)
	if err != nil {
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

// verifyVMForProbe checks the local binding before even the power-state
// lookup. Only records without a floating IP can be probed offline.
func (e *Engine) verifyVMForProbe(ctx context.Context, rec *state.DeploymentRecord) (string, error) {
	if rec == nil {
		return "", nil
	}
	requireLiveCheck := rec.FloatingIPID != "" || rec.FloatingIPUnconfirmed
	if requireLiveCheck {
		switch {
		case !projectscope.IsUUID(rec.VMID):
			return "", clerrors.New(clerrors.CodeAPIError,
				i18n.T("cannot verify the floating IP binding: missing or invalid VM ID in state.json",
					"невозможно проверить привязку floating IP: в state.json отсутствует или некорректен ID ВМ"),
				i18n.T("Check the VM and its address with 'evo vm list' and 'evo vpc fips'.",
					"Проверьте ВМ и её адрес командами 'evo vm list' и 'evo vpc fips'."))
		case rec.FloatingIPID != "" && strings.TrimSpace(rec.FloatingIPID) == "":
			return "", clerrors.New(clerrors.CodeAPIError,
				i18n.T("cannot verify the floating IP binding: blank floating IP ID in state.json",
					"невозможно проверить привязку floating IP: в state.json указан пустой ID адреса"),
				i18n.T("Check the address with 'evo vpc fips'.", "Проверьте адрес командой 'evo vpc fips'."))
		case e.Cloud == nil:
			return "", clerrors.New(clerrors.CodeAPIError,
				i18n.T("cannot verify the floating IP binding: cloud client unavailable",
					"невозможно проверить привязку floating IP: клиент облака недоступен"),
				i18n.T("Check cloud credentials and retry 'evo verify'.",
					"Проверьте учётные данные облака и повторите 'evo verify'."))
		}
	}
	transit, err := e.vmStopped(ctx, rec, clerrors.CodeUnhealthy)
	if err != nil || rec.VMID == "" || e.Cloud == nil {
		return transit, err
	}
	return transit, e.confirmProbeBinding(ctx, rec, requireLiveCheck)
}

// confirmProbeBinding checks the primary interface and any recorded or
// observed floating IP without modifying the deployment.
func (e *Engine) confirmProbeBinding(ctx context.Context, rec *state.DeploymentRecord, requireLiveCheck bool) error {
	expectedFIPID := strings.TrimSpace(rec.FloatingIPID)
	cctx, cancel := context.WithTimeout(ctx, PreviewLookupTimeout)
	defer cancel()
	if e.Auth != nil {
		tok, err := e.Auth.Token(cctx)
		if err != nil {
			if requireLiveCheck {
				return clerrors.Wrap(clerrors.CodeAPIError,
					i18n.Tf("could not authenticate to verify floating IP %s for VM %s before probing: %v",
						"не удалось получить токен для проверки floating IP %s ВМ %s перед пробой: %v",
						quoteCloud(expectedFIPID), vmDisplay(rec.VMID), err),
					i18n.T("Check cloud credentials and retry 'evo verify'.",
						"Проверьте учётные данные облака и повторите 'evo verify'."),
					err)
			}
			return nil
		}
		e.Cloud.SetToken(tok.Value)
	}
	wantIP := rec.ExpectedPublicIP()
	primaryID := ""
	var primaryIface *provision.VMInterface
	resolvedFIPID := expectedFIPID

	detail, derr := e.Cloud.GetVMDetail(cctx, rec.VMID)
	if derr != nil || detail == nil {
		if requireLiveCheck {
			if derr != nil {
				return clerrors.Wrap(clerrors.CodeAPIError,
					i18n.Tf("could not read VM %s card to confirm floating IP %s before probing: %v",
						"не удалось прочитать карточку ВМ %s для подтверждения floating IP %s перед пробой: %v",
						vmDisplay(rec.VMID), quoteCloud(expectedFIPID), derr),
					i18n.T("Retry 'evo verify' once the cloud API is reachable (or inspect with 'evo vm get' and 'evo vpc fips').",
						"Повторите 'evo verify', когда облако станет доступно (или проверьте 'evo vm get' и 'evo vpc fips')."),
					derr)
			}
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("empty VM %s card response while confirming floating IP %s before probing",
					"пустой ответ карточки ВМ %s при подтверждении floating IP %s перед пробой",
					vmDisplay(rec.VMID), quoteCloud(expectedFIPID)),
				i18n.T("Retry 'evo verify' once the cloud API is reachable (or inspect with 'evo vm get' and 'evo vpc fips').",
					"Повторите 'evo verify', когда облако станет доступно (или проверьте 'evo vm get' и 'evo vpc fips')."))
		}
	} else {
		detailID := projectscope.Canonical(detail.ID)
		wantVMID := projectscope.Canonical(rec.VMID)
		if requireLiveCheck && detailID == "" {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("incomplete VM %s card response (missing VM ID) while confirming floating IP %s before probing",
					"неполный ответ карточки ВМ %s (отсутствует ID ВМ) при подтверждении floating IP %s перед пробой",
					vmDisplay(rec.VMID), quoteCloud(expectedFIPID)),
				i18n.T("Retry 'evo verify' once the cloud API is reachable (or inspect with 'evo vm get' and 'evo vpc fips').",
					"Повторите 'evo verify', когда облако станет доступно (или проверьте 'evo vm get' и 'evo vpc fips')."))
		}
		if detailID != "" && detailID != wantVMID {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("VM detail response returned ID %s instead of %s",
					"ответ карточки ВМ вернул ID %s вместо %s",
					quoteCloud(detail.ID), vmDisplay(rec.VMID)),
				"")
		}
		if requireLiveCheck && (detail.InterfacesUnknown || len(detail.Interfaces) == 0) {
			return noPrimaryInterfaceError(rec.VMID, expectedFIPID)
		}
		if !detail.InterfacesUnknown && len(detail.Interfaces) > 0 {
			if detail.PrimaryInterfaceCount() > 1 {
				return noPrimaryInterfaceError(rec.VMID, expectedFIPID)
			}
			primary := detail.ExplicitPrimaryInterface()
			if primary == nil || strings.TrimSpace(primary.ID) == "" {
				return noPrimaryInterfaceError(rec.VMID, expectedFIPID)
			}
			primaryIface = primary
			primaryID = strings.TrimSpace(primary.ID)
			if ierr := checkVMInterfacesFIP(detail, rec.VMID, expectedFIPID, true); ierr != nil {
				return ierr
			}
			if id := primary.ResolvedFloatingIPID(); id != "" && resolvedFIPID == "" {
				resolvedFIPID = id
			}
			if primary.FloatingIP != nil {
				if st := strings.TrimSpace(primary.FloatingIP.State); st != "" && !isConfirmedFIPState(st) {
					return clerrors.New(clerrors.CodeAPIError,
						i18n.Tf("floating IP %[1]s on VM %[2]s interface %[3]s is in state %[4]s",
							"floating IP %[1]s на интерфейсе %[3]s ВМ %[2]s находится в состоянии %[4]s",
							quoteCloud(resolvedFIPID), vmDisplay(rec.VMID), quoteCloud(primary.ID), quoteCloud(st)),
						"")
				}
				if ifaceIP := strings.TrimSpace(primary.FloatingIP.IPAddress); ifaceIP != "" {
					if _, ok := provision.ConfirmedIPAddress(ifaceIP); !ok {
						return clerrors.New(clerrors.CodeAPIError,
							i18n.Tf("VM %[1]s interface %[2]s reports invalid public IP %[3]s",
								"интерфейс %[2]s ВМ %[1]s сообщает некорректный публичный IP %[3]s",
								vmDisplay(rec.VMID), quoteCloud(primary.ID), quoteCloud(ifaceIP)),
							"")
					}
					if wantIP != "" && ifaceIP != wantIP {
						return clerrors.New(clerrors.CodeAPIError,
							i18n.Tf("VM %[1]s interface %[2]s reports public IP %[3]s instead of recorded %[4]s",
								"интерфейс %[2]s ВМ %[1]s сообщает публичный IP %[3]s вместо записанного %[4]s",
								vmDisplay(rec.VMID), quoteCloud(primary.ID), quoteCloud(ifaceIP), quoteCloud(wantIP)),
							"")
					}
				}
			} else if primary.Type == "direct_ip" {
				if directIP := strings.TrimSpace(primary.IPAddress); directIP != "" && wantIP != "" && directIP != wantIP {
					return clerrors.New(clerrors.CodeAPIError,
						i18n.Tf("VM %[1]s interface %[2]s reports public IP %[3]s instead of recorded %[4]s",
							"интерфейс %[2]s ВМ %[1]s сообщает публичный IP %[3]s вместо записанного %[4]s",
							vmDisplay(rec.VMID), quoteCloud(primary.ID), quoteCloud(directIP), quoteCloud(wantIP)),
						"")
				}
			}
		}
	}

	if resolvedFIPID != "" {
		fip, ferr := e.Cloud.GetFloatingIP(cctx, resolvedFIPID)
		if ferr != nil || fip == nil {
			if ferr != nil && clerrors.Reason(ferr) == clerrors.CodeNotFound {
				return clerrors.New(clerrors.CodeAPIError,
					i18n.Tf("floating IP %s for VM %s was not found in the cloud",
						"floating IP %s для ВМ %s не найден в облаке",
						quoteCloud(resolvedFIPID), vmDisplay(rec.VMID)),
					"")
			}
			if ferr != nil {
				return clerrors.Wrap(clerrors.CodeAPIError,
					i18n.Tf("could not verify floating IP %s for VM %s before probing: %v",
						"не удалось проверить floating IP %s для ВМ %s перед пробой: %v",
						quoteCloud(resolvedFIPID), vmDisplay(rec.VMID), ferr),
					i18n.T("Retry 'evo verify' once the cloud API is reachable (or inspect with 'evo vpc fips').",
						"Повторите 'evo verify', когда облако станет доступно (или проверьте 'evo vpc fips')."),
					ferr)
			}
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("empty floating IP %s response for VM %s before probing",
					"пустой ответ floating IP %s для ВМ %s перед пробой",
					quoteCloud(resolvedFIPID), vmDisplay(rec.VMID)),
				"")
		}
		if fipIDMismatch(fip, resolvedFIPID) {
			return fipIDMismatchError(fip.ID, resolvedFIPID, rec.VMID)
		}
		if !fipOwnerRefsConsistentWithVM(fip, rec.VMID) || fipBoundElsewhere(fip, rec.VMID, primaryID) {
			return fipBoundElsewhereError(fipDisplay(fip), rec.VMID)
		}
		if fip.Available() && !fip.Bound() {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %s is no longer attached to VM %s",
					"floating IP %s больше не привязан к ВМ %s",
					fipDisplay(fip), vmDisplay(rec.VMID)),
				"")
		}
		if !isConfirmedFIPState(fip.EffectiveState()) {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s was not confirmed (state %s)",
					"привязка floating IP %s к ВМ %s не подтверждена (состояние %s)",
					fipDisplay(fip), vmDisplay(rec.VMID), quoteCloud(fip.EffectiveState())),
				"")
		}
		if !fip.ConfirmedOnVM(resolvedFIPID, rec.VMID, primaryID) {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %s attachment to VM %s could not be confirmed",
					"привязка floating IP %s к ВМ %s не подтверждена",
					fipDisplay(fip), vmDisplay(rec.VMID)),
				"")
		}
		gotIP := strings.TrimSpace(fip.IPAddress)
		if gotIP == "" && primaryIface != nil && primaryIface.FloatingIP != nil {
			gotIP = strings.TrimSpace(primaryIface.FloatingIP.IPAddress)
		}
		if gotIP == "" {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %s for VM %s reports no public IP; refusing to probe ports",
					"floating IP %s для ВМ %s не сообщает публичный IP; проверка портов остановлена",
					quoteCloud(resolvedFIPID), vmDisplay(rec.VMID)),
				"")
		}
		if _, ok := provision.ConfirmedIPAddress(gotIP); !ok {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %[1]s reports invalid public IP %[2]s for VM %[3]s",
					"floating IP %[1]s сообщает некорректный публичный IP %[2]s для ВМ %[3]s",
					quoteCloud(resolvedFIPID), quoteCloud(gotIP), vmDisplay(rec.VMID)),
				"")
		}
		if wantIP != "" && gotIP != wantIP {
			return clerrors.New(clerrors.CodeAPIError,
				i18n.Tf("floating IP %[1]s reports public IP %[2]s instead of recorded %[3]s for VM %[4]s",
					"floating IP %[1]s сообщает публичный IP %[2]s вместо записанного %[3]s для ВМ %[4]s",
					quoteCloud(resolvedFIPID), quoteCloud(gotIP), quoteCloud(wantIP), vmDisplay(rec.VMID)),
				"")
		}
	}
	return nil
}
