// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package cli

import (
	"time"

	"github.com/spf13/cobra"

	"github.com/shatim-ops/evo-cli/internal/confirm"
	"github.com/shatim-ops/evo-cli/internal/engine"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/output"
)

func newCleanupCmd() *cobra.Command {
	cmd := asGroup(&cobra.Command{
		Use: "cleanup",
		Short: i18n.T("Review and resolve pending floating IP receipts in this directory",
			"Просмотр и сверка незакрытых квитанций плавающих IP в этом каталоге"),
	})
	var deploymentID string
	list := &cobra.Command{
		Use: "receipts", Args: noArgs,
		Short: i18n.T("List the exact floating IP receipts that still need verification",
			"Показать точные квитанции плавающих IP, исход которых нужно проверить"),
		Long: destroyReviewHelp(),
		RunE: func(cmd *cobra.Command, _ []string) error {
			eng, err := toolEngine(map[string]any{})
			if err != nil {
				return err
			}
			items, err := eng.PendingFloatingIPReceipts(deploymentID)
			if err != nil {
				return err
			}
			p := cmdPrinter(cmd)
			var hints []string
			if deploymentID == "" {
				hints = destroyReviewHints(eng)
			}
			if p.IsJSON() {
				if items == nil {
					items = []engine.FloatingIPReceipt{}
				}
				result := map[string]any{"receipts": items, "_untrusted": []string{"receipts"}}
				if len(hints) > 0 {
					result["hints"], result["_untrusted"] = hints, []string{"receipts", "hints"}
				}
				return p.JSON(result)
			}
			for _, hint := range hints {
				p.Hint(hint)
			}
			if len(items) == 0 {
				p.Success(i18n.T("No pending floating IP receipts.", "Незакрытых квитанций плавающих IP нет."))
				return nil
			}
			for _, r := range items {
				rows := [][]string{{"receipt_id", r.ReceiptID}, {"deployment_id", r.DeploymentID}, {"kind", r.Kind}}
				for _, field := range [][]string{{"project_id", r.ProjectID}, {"vm_id", r.VMID}, {"region", r.Region}, {"vm_name", r.VMName}, {"name", r.Name}, {"attempt", r.Attempt}, {"address_id", r.AddressID}, {"address", r.Address}} {
					if field[1] != "" {
						rows = append(rows, field)
					}
				}
				if r.ConflictsWithResolution {
					rows = append(rows, []string{"conflicts_with_resolution", i18n.T("A later binding conflicts with the recorded outcome. Check whether the address is still billed and obtain fresh evidence for this receipt.", "Новая привязка противоречит записанному исходу. Проверьте, оплачивается ли адрес, и получите новое свидетельство для этой квитанции.")})
				}
				if r.NeedsEvidenceProject {
					rows = append(rows, []string{"--evidence-project", i18n.T("Required: identify the project from the independent record.", "Нужен ID проекта из независимого свидетельства.")})
				}
				if !r.RequestedAt.IsZero() {
					rows = append(rows, []string{"requested_at", r.RequestedAt.UTC().Format(time.RFC3339Nano)})
				}
				p.Table([]string{i18n.T("Field", "Поле"), i18n.T("Receipt value", "Значение из квитанции")}, rows)
			}
			p.Hint(i18n.T("Check the original operation independently. Use 'evo cleanup resolve' only after the outcome of this exact request is established.",
				"Сверьте исход именно этого запроса по независимому свидетельству. Подтверждённый исход укажите в «evo cleanup resolve»."))
			return nil
		},
	}
	list.Flags().StringVar(&deploymentID, "deployment-id", "", i18n.T("Local deployment ID (optional for a single pending deployment)", "ID локального развёртывания (при одном незавершённом можно опустить)"))
	cmd.AddCommand(list, newCleanupResolveCmd())
	return cmd
}

func newCleanupResolveCmd() *cobra.Command {
	var req engine.FloatingIPReconciliation
	cmd := &cobra.Command{
		Use: "resolve <receipt-id>", Args: cobra.ExactArgs(1),
		Short: i18n.T("Record an independently verified outcome for one floating IP receipt",
			"Записать независимо проверенный исход одной квитанции плавающего IP"),
		Long: i18n.T("For --evidence, supply an independent operation or audit reference, including for --dry-run. A receipt that reopens after a conflicting address binding needs fresh evidence. Use not_created when it confirms that no resource was created (for a deploy_attempt receipt with a held floating IP, not_created verifies that the address is not bound, attaching, or on a NAT gateway and does not release the address automatically: inspect with 'evo vpc fips' and release with 'evo vpc fip-release' if no longer needed), or released with the independently identified address ID. For released, evo reads that ID and requires the service to confirm its absence. This action records the outcome and evidence locally. It only reads cloud resources. Run evo destroy again for cleanup receipts, or evo deploy after closing a deploy_attempt receipt.",
			"Для --evidence укажите ссылку или номер независимой записи о результате исходной операции. Это нужно и для --dry-run. Если квитанция вновь открылась из-за противоречия в привязке адреса, получите новое свидетельство. Выберите not_created, если операция подтверждает, что ресурс не создавался (для квитанции deploy_attempt с удерживаемым floating IP исход not_created проверяет, что адрес не привязан, не в переходном состоянии attaching и не на NAT-шлюзе, и не освобождает адрес автоматически: проверьте 'evo vpc fips' и при необходимости освободите его через 'evo vpc fip-release'). Для released укажите независимо установленный ID освобождённого адреса: evo проверит отсутствие адреса по ответу сервиса на чтение этого ID. Команда записывает результат и свидетельство локально. К облачным ресурсам она обращается только для чтения. Затем повторите evo destroy для квитанций уборки либо evo deploy после закрытия квитанции deploy_attempt.") + "\n\n" + destroyReviewHelp(),
		RunE: func(cmd *cobra.Command, args []string) error {
			req.ReceiptID = args[0]
			if err := req.Validate(); err != nil {
				return err
			}
			eng, err := toolEngine(map[string]any{})
			if err != nil {
				return err
			}
			item, err := eng.PreviewFloatingIPReconciliation(cmd.Context(), req)
			if err != nil {
				return err
			}
			summary := i18n.Tf("Record %s for receipt %q in deployment %q.", "Записать исход %s для квитанции %q развёртывания %q.", req.Outcome, output.SanitizeCell(item.ReceiptID), output.SanitizeCell(item.DeploymentID))
			details := map[string]any{"receipt": item, "outcome": req.Outcome, "evidence": req.Evidence, "_untrusted": []string{"receipt", "evidence", "address_id", "evidence_project"}}
			lines := []string{i18n.Tf("Evidence: %q", "Свидетельство: %q", output.SanitizeCell(req.Evidence))}
			if req.EvidenceProjectID != "" {
				details["evidence_project"] = req.EvidenceProjectID
				lines = append(lines, i18n.Tf("Independently identified project: %q", "Проект из независимого свидетельства: %q", output.SanitizeCell(req.EvidenceProjectID)))
			}
			if req.AddressID != "" {
				details["address_id"] = req.AddressID
				lines = append(lines, i18n.Tf("The service confirms that address %q is absent. It will be checked again before recording the outcome.", "Сервис подтвердил отсутствие адреса %q. Перед записью исхода evo повторит проверку.", output.SanitizeCell(req.AddressID)))
			}
			heldFIPWarning := ""
			if item.Kind == "deploy_attempt" && item.AddressID != "" && req.Outcome == "not_created" {
				heldFIPWarning = i18n.Tf("The held floating IP %s is not released automatically and may still be billed: check 'evo vpc fips' and release it with 'evo vpc fip-release %s' if no longer needed, or run 'evo deploy' when ready.",
					"Удерживаемый floating IP %s не освобождается автоматически и может тарифицироваться: проверьте 'evo vpc fips' и при необходимости освободите его ('evo vpc fip-release %s') или повторите 'evo deploy'.",
					output.SanitizeCell(item.AddressID), output.SanitizeCell(item.AddressID))
				details["held_floating_ip_id"] = item.AddressID
				details["floating_ip_released"] = false
				details["warning"] = heldFIPWarning
				details["_untrusted"] = append(details["_untrusted"].([]string), "held_floating_ip_id", "warning")
				lines = append(lines, heldFIPWarning)
			}
			ok, err := confirm.Ask(cmd.Context(), confirm.Preview{Action: "cleanup resolve", Summary: summary, Lines: lines, Details: details}, confirm.Options{
				Yes: flagYes, DryRun: flagDryRun, JSON: flagJSON, Out: cmd.OutOrStdout(), Err: cmd.ErrOrStderr(),
			})
			if err != nil || !ok {
				return err
			}
			if err := eng.ReconcileFloatingIP(cmd.Context(), req); err != nil {
				return err
			}
			p := cmdPrinter(cmd)
			if p.IsJSON() {
				out := map[string]any{
					"status":        "reconciled",
					"kind":          item.Kind,
					"deployment_id": req.DeploymentID,
					"receipt_id":    req.ReceiptID,
					"outcome":       req.Outcome,
				}
				untrusted := []string{"deployment_id"}
				if heldFIPWarning != "" {
					out["warning"] = heldFIPWarning
					out["held_floating_ip_id"] = item.AddressID
					out["floating_ip_released"] = false
					untrusted = append(untrusted, "held_floating_ip_id", "warning")
				} else if item.Kind == "deploy_attempt" {
					out["hint"] = i18n.T("The pending deploy attempt receipt is closed. Run 'evo deploy' when ready.",
						"Квитанция незавершённой попытки deploy закрыта. При необходимости запустите 'evo deploy'.")
				}
				out["_untrusted"] = untrusted
				return p.JSON(out)
			}
			p.Success(i18n.Tf("Recorded %s for receipt %q.", "Записан исход %s для квитанции %q.", req.Outcome, output.SanitizeCell(req.ReceiptID)))
			if item.Kind == "deploy_attempt" {
				if heldFIPWarning != "" {
					p.Warning(heldFIPWarning)
				} else {
					p.Hint(i18n.T("The pending deploy attempt receipt is closed. Run 'evo deploy' when ready.",
						"Квитанция незавершённой попытки deploy закрыта. При необходимости запустите 'evo deploy'."))
				}
				return nil
			}
			p.Hint(i18n.T("Run 'evo destroy' again to finish cleanup.", "Повторите «evo destroy» для завершения уборки."))
			return nil
		},
	}
	cmd.Flags().StringVar(&req.DeploymentID, "deployment-id", "", i18n.T("Deployment ID shown by cleanup receipts", "ID развёртывания из cleanup receipts"))
	cmd.Flags().StringVar(&req.Outcome, "outcome", "", i18n.T("Verified outcome: not_created or released", "Подтверждённый исход: not_created или released"))
	cmd.Flags().StringVar(&req.AddressID, "address-id", "", i18n.T("Independently identified floating IP ID for released", "Независимо установленный ID плавающего IP для released"))
	cmd.Flags().StringVar(&req.EvidenceProjectID, "evidence-project", "", i18n.T("Project ID from independent evidence when the receipt has no recorded project", "ID проекта из независимого свидетельства, если в квитанции проект не записан"))
	cmd.Flags().StringVar(&req.Evidence, "evidence", "", i18n.T("Non-secret operation or audit reference proving this receipt's outcome", "Номер или ссылка на операцию либо аудит, подтверждающие исход этой квитанции, без секретов"))
	return cmd
}
