// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package engine

import (
	"context"
	"fmt"
	"time"

	"github.com/shatim-ops/evo-cli/internal/deploy"
	clerrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
)

// LogsOptions holds parameters for the logs command.
type LogsOptions struct {
	Service string    // specific service name (empty = all)
	Tail    int       // number of lines (0 = all)
	Follow  bool      // live tail
	Until   time.Time // D69 call budget deadline for MCP (zero = unbounded)
}

// Logs retrieves container logs from the deployed VM.
func (e *Engine) Logs(ctx context.Context, opts LogsOptions) (err error) {
	// Surface an identity conflict even if the cloud adapter wrapped it
	// in a provisioning error while reading the VM or its floating IP.
	defer func() {
		if binding, fatal := AsAmbiguousFIPBinding(err); fatal {
			err = binding
		}
	}()
	e.until = opts.Until
	defer func() { e.until = time.Time{} }()
	// --tail -5 printed the whole log, as 0 does (QA 20.10, QA-14).
	if opts.Tail < 0 {
		return clerrors.New(clerrors.CodeUsage,
			i18n.T("tail must be 0 or more", "tail должен быть 0 или больше"),
			i18n.T("tail is the number of last lines; 0 shows the whole log.",
				"tail — число последних строк; 0 — весь журнал."))
	}
	stateFile, err := e.ReadDeploymentView()
	if err != nil {
		return err
	}

	active := stateFile.PrimaryDeployment()
	if active == nil {
		return clerrors.New(clerrors.CodeVMNotFound,
			i18n.T("no active deployment", "активного развёртывания нет"),
			deployFirst())
	}
	// A deployment deploy has not finished has no logs yet, and SSH may
	// not take the key yet: said as such, not as a failure of SSH (D76).
	if err := deployUnfinished(active); err != nil {
		return err
	}

	// Validate the local SSH key before any auth token exchange or cloud reads.
	if err := e.EnsureSSHKey(); err != nil {
		return err
	}

	// Auth.
	tok, err := e.Auth.Token(ctx)
	if err != nil {
		return err
	}
	if ts, ok := e.Cloud.(interface{ SetToken(string) }); ok {
		ts.SetToken(tok.Value)
	}

	// A stopped VM takes no SSH: the cause, not a timeout of it. One on
	// its way up is tried, and a failure names its state (inTransit).
	transit, err := e.vmStopped(ctx, active, clerrors.CodeSSHTimeout)
	if err != nil {
		return err
	}
	if err := e.verifyVMPrimaryInterface(ctx, active, false); err != nil {
		return err
	}

	// Never start a first SSH connection without a stored host-key fingerprint
	// until current structural floating IP ownership is confirmed for this VM.
	if active.SSHHostKeyFingerprint == "" || active.FloatingIPUnconfirmed {
		if active.FloatingIPID != "" {
			if err := e.verifyHeldFIPReadOnly(ctx, active.FloatingIPID, active.VMID, active.VMIP); err != nil {
				return err
			}
		} else {
			if _, err := e.verifyVMIPReadOnly(ctx, active.VMID, active.VMIP); err != nil {
				return err
			}
		}
	}

	// Connect via SSH.
	sshUser, err := sshUserOf(active)
	if err != nil {
		return err
	}
	if err := e.Deployer.Connect(ctx, active.VMIP, 22, sshUser, e.SSHKeyPEM, active.SSHHostKeyFingerprint); err != nil {
		return inTransit(err, active, transit)
	}
	defer e.Deployer.Close()

	// Stream instead of collecting: --follow never ends on its own, and a
	// long log would not fit Exec's 120 s limit. Ctrl-C (ctx) ends the stream.
	err = e.Deployer.ExecStream(ctx, logsCommand(opts), e.Printer.Writer(), e.Printer.ErrWriter())
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return inTransit(clerrors.Wrap(clerrors.CodeSSHTimeout,
			i18n.T("failed to retrieve logs", "не удалось получить журналы"),
			i18n.T("Check that containers are running.", "Проверьте, что контейнеры запущены."),
			err), active, transit)
	}
	return nil
}

func deployFirst() string {
	return i18n.T("Run 'evo deploy' first.", "Сначала выполните 'evo deploy'.")
}

// logsCommand builds the remote `docker compose logs` command. The service
// name is quoted: it comes from the user and goes to a remote shell.
func logsCommand(opts LogsOptions) string {
	cmd := "cd " + remoteComposeDir + " && docker compose logs"
	if opts.Tail > 0 {
		cmd += fmt.Sprintf(" --tail %d", opts.Tail)
	}
	if opts.Follow {
		cmd += " -f"
	}
	if opts.Service != "" {
		cmd += " " + deploy.ShellQuote(opts.Service)
	}
	return cmd
}
