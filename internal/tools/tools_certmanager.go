// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/shatim-ops/evo-cli/internal/certmanager"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
)

// certClient builds an authenticated Certificate Manager client.
func (s *Registry) certClient(ctx context.Context) (*certmanager.Client, error) {
	eng, err := s.engineFor(ctx, nil)
	if err != nil {
		return nil, err
	}
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return nil, err
	}
	return certmanager.New(tok.Value, eng.Config.ProjectID, ""), nil
}

func (s *Registry) handleCertList(ctx context.Context, args map[string]any) (string, bool) {
	cli, err := s.certClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	certs, err := cli.List(ctx, certmanager.ListOptions{
		Name:       stringArg(args, "name"),
		Type:       stringArg(args, "type"),
		DNSName:    stringArg(args, "dns_name"),
		CommonName: stringArg(args, "common_name"),
		State:      stringArg(args, "state"),
	})
	if err != nil {
		return errResult(err), true
	}
	return toJSON(map[string]any{"project": cli.ProjectID(), "count": len(certs), "certificates": certs}), false
}

func (s *Registry) handleCertGet(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "id")
	if id == "" {
		return usageT("'id' is required", "нужен 'id'"), true
	}
	cli, err := s.certClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	c, err := cli.Get(ctx, id)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(c), false
}

func (s *Registry) planCertIssueLE(ctx context.Context, args map[string]any) (*Plan, error) {
	name := stringArg(args, "name")
	dnsNames := stringSliceArg(args, "dns_names")
	if name == "" || len(dnsNames) == 0 {
		return answered(usageT("'name' and 'dns_names' (non-empty) are required", "нужны 'name' и непустой 'dns_names'"), true), nil
	}
	preview := map[string]any{
		"message": i18n.Tf("cert_issue_le will request a Let's Encrypt certificate %q for %v (the domains must be delegated to Evolution DNS).",
			"cert_issue_le запросит сертификат Let's Encrypt %q для %v (домены должны быть делегированы в Evolution DNS).", name, dnsNames),
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		cli, err := s.certClient(ctx)
		if err != nil {
			return errResult(err), true
		}
		list, taken := certNameTaken(ctx, cli, name)
		if taken != "" {
			return taken, true
		}
		op, err := cli.IssueLetsEncrypt(ctx, name, stringArg(args, "description"), dnsNames)
		rawOpID := stringArg(op, "id")
		if err != nil {
			return lostCreate(ctx, "cert_issue_le", list, i18n.T("certificate", "сертификат"), name, nil, "cert_get id", fmt.Errorf(i18n.T("issue certificate: %w", "выпуск сертификата: %w"), err))
		}
		if failure := certWriteFailure(ctx, op, ""); failure != "" {
			return failure, true
		}
		if _, ok := validCloudID(rawOpID); !ok {
			text, isErr := lostCreate(ctx, "cert_issue_le", list, i18n.T("certificate", "сертификат"), name, nil, "cert_get id", fmt.Errorf(i18n.T("issue certificate: %w", "выпуск сертификата: %w"), noID("operation")))
			if isErr {
				var out map[string]any
				if json.Unmarshal([]byte(text), &out) == nil && out["next_tool"] == nil {
					nextStep(out, "cert_list", map[string]any{"name": name})
					text = toJSON(out)
				}
			}
			return text, isErr
		}
		if failure := markAccepted(ctx, rawOpID, ""); failure != "" {
			return failure, true
		}
		// The operation does not name the certificate; the list does, at once
		// (fault matrix, process audit 1.2.1).
		var certID string
		if items, err := list(ctx); err == nil {
			if id, _, ok := takenName(items, name); ok {
				certID = id
			}
		}
		if opID, ok := validCloudUUID(rawOpID); ok {
			op["id"] = opID
			// Async: return the operation; the caller polls cert_operation until done.
			out := map[string]any{"status": "issuing", "note": i18n.T("Let's Encrypt issuance is async — poll cert_operation with this operation id until done=true. Domains must have delegated zones in Evolution DNS.",
				"Сертификат Let's Encrypt выпускается асинхронно — опрашивайте evo cert operation с id этой операции до done=true. Зоны доменов должны быть делегированы в Evolution DNS."), "operation": op}
			nextStep(out, "cert_operation", map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds})
			if certID != "" {
				out["certificate_id"] = certID
			}
			return toJSON(out), false
		}
		// A non-UUID operation ID cannot satisfy cert_operation's UUID schema;
		// clear the unusable operation.id and fall back to a callable read.
		delete(op, "id")
		out := map[string]any{"status": "issuing", "note": i18n.T("Let's Encrypt issuance is async — check certificate progress with cert_get or cert_list until it is active. Domains must have delegated zones in Evolution DNS.",
			"Сертификат Let's Encrypt выпускается асинхронно — проверяйте состояние сертификата через cert_get или cert_list до готовности. Зоны доменов должны быть делегированы в Evolution DNS."), "operation": op}
		if certID != "" {
			out["certificate_id"] = certID
		}
		if uid, ok := validCloudUUID(certID); ok {
			nextStep(out, "cert_get", map[string]any{"id": uid})
			cloudText(out, "next_args")
		} else {
			nextStep(out, "cert_list", map[string]any{"name": name})
		}
		return toJSON(out), false
	}}, nil
}

func (s *Registry) planCertImport(ctx context.Context, args map[string]any) (*Plan, error) {
	name := stringArg(args, "name")
	server := pemArg(args, "server_certificate")
	key := pemArg(args, "private_key")
	if name == "" || server == "" || key == "" {
		return answered(usageT("'name', 'server_certificate' and 'private_key' (PEM, or Base64 of it) are required", "нужны 'name', 'server_certificate' и 'private_key' (PEM или он же в Base64)"), true), nil
	}
	// The name is a field of its own, as in every create's preview: the
	// question after a cut call names the certificate by it (D107).
	preview := map[string]any{
		"name": name,
		"message": i18n.Tf("cert_import will upload certificate %q and its private key to Certificate Manager.",
			"cert_import загрузит сертификат %q и его закрытый ключ в Certificate Manager.", name),
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		cli, err := s.certClient(ctx)
		if err != nil {
			return errResult(err), true
		}
		list, taken := certNameTaken(ctx, cli, name)
		if taken != "" {
			return taken, true
		}
		body := map[string]any{"name": name, "serverCertificate": server, "privateKey": key}
		if v := pemArg(args, "intermediate_certificate"); v != "" {
			body["intermediateCertificate"] = v
		}
		if v := stringArg(args, "description"); v != "" {
			body["description"] = v
		}
		c, err := cli.Import(ctx, body)
		if id, _ := c["id"].(string); err != nil || id == "" {
			if err == nil {
				err = noID("certificate")
			}
			return lostCreate(ctx, "cert_import", list, i18n.T("certificate", "сертификат"), name, nil, "cert_get id", fmt.Errorf(i18n.T("import certificate: %w", "импорт сертификата: %w"), err))
		}
		return toJSON(map[string]any{"status": "imported", "certificate": c}), false
	}}, nil
}

// pemArg is a PEM argument of cert_import as Certificate Manager takes it,
// Base64: a PEM given as it is ("-----BEGIN …") is encoded, Base64 goes as
// given (Q17, decision 21.10).
func pemArg(args map[string]any, key string) string {
	v := stringArg(args, key)
	// The blank space before a pasted PEM goes; the PEM itself, its last
	// newline included, is sent as given.
	if pem := strings.TrimLeft(v, " \t\r\n"); strings.HasPrefix(pem, "-----BEGIN ") {
		return base64.StdEncoding.EncodeToString([]byte(pem))
	}
	return v
}

// certNameTaken lists the certificates of the name: one there is refused
// (its answer, else ""), since a repeat after a lost answer made a second
// certificate (fault matrix, process audit 1.2.1). The previews stay
// offline, so the check is the confirmed call's. list is for lostCreate.
func certNameTaken(ctx context.Context, cli *certmanager.Client, name string) (list func(context.Context) ([]map[string]any, error), taken string) {
	list = func(ctx context.Context) ([]map[string]any, error) {
		return namedResources(cli.List(ctx, certmanager.ListOptions{Name: name, CheckNames: true}))
	}
	existing, err := list(ctx)
	if err != nil {
		return list, errResult(fmt.Errorf(i18n.T("check the name is free: list certificates: %w", "проверка, что имя свободно: список сертификатов: %w"), err))
	}
	if id, st, ok := takenName(existing, name); ok {
		taken, _ = nameTakenResult(i18n.T("certificate", "сертификат"), name, id, st, "cert_get id="+quoteCloud(id))
	}
	return list, taken
}

func certRenewID(args map[string]any) (string, error) {
	rawID := stringArg(args, "certificate_id")
	if rawID == "" {
		return "", usageErr("'certificate_id' is required", "нужен 'certificate_id'")
	}
	id, ok := validCloudUUID(rawID)
	if !ok || id != rawID {
		return "", usageErr("'certificate_id' must be a valid certificate ID", "'certificate_id' должен быть корректным ID сертификата")
	}
	return id, nil
}

func validateCertRenewArgs(args map[string]any) error {
	_, err := certRenewID(args)
	return err
}

func certListHint(ctx context.Context) string {
	if caller := callerOf(ctx); caller != nil && !caller.JSON {
		return i18n.T("Check the certificate list with 'evo cert list'.", "Проверьте список сертификатов командой 'evo cert list'.")
	}
	return i18n.T("Check the certificate list with cert_list.", "Проверьте список сертификатов через cert_list.")
}

// certWriteFailure checks both Certificate Manager failure formats before
// interpreting an operation ID. A plural errors payload can arrive without
// an ID or completion flag. Its messages must not enter the error text.
// renewID is the validated certificate ID for renewal, empty for issuance.
func certWriteFailure(ctx context.Context, op map[string]any, renewID string) string {
	_, code, failed := opFailure(op["error"])
	if !failed && isOpOKError(op["error"]) && !clierrors.HasCloudErrors(op["errors"]) {
		return ""
	}
	detail, platformCode := formatSafeOpFailureDetail(ctx, code)
	fields := map[string]any{}
	if platformCode != nil {
		fields["platform_code"] = platformCode
	}
	if opID, ok := validCloudUUID(stringArg(op, "id")); ok {
		fields["operation_id"] = opID
	}
	if renewID == "" {
		return errAnswer(clierrors.New(clierrors.CodeAPIError,
			i18n.Tf("Cloud.ru could not issue the certificate: %s", "Cloud.ru не смог выпустить сертификат: %s", detail),
			certListHint(ctx)), fields)
	}
	hint := i18n.T("Check the certificate with cert_get.", "Проверьте сертификат через cert_get.")
	if caller := callerOf(ctx); caller != nil && !caller.JSON {
		hint = i18n.Tf("Check the certificate with 'evo cert get %q'.", "Проверьте сертификат командой 'evo cert get %q'.", renewID)
	}
	return errAnswer(clierrors.New(clierrors.CodeAPIError,
		i18n.Tf("Cloud.ru could not renew the certificate: %s", "Cloud.ru не смог перевыпустить сертификат: %s", detail),
		hint), fields)
}

func (s *Registry) planCertRenew(ctx context.Context, args map[string]any) (*Plan, error) {
	id, err := certRenewID(args)
	if err != nil {
		return answered(errResult(err), true), nil
	}
	preview := map[string]any{
		"message": i18n.Tf("cert_renew will trigger Let's Encrypt renewal of certificate %q.",
			"cert_renew запустит перевыпуск Let's Encrypt для сертификата %q.", id),
	}
	return &Plan{Preview: preview, Execute: func(ctx context.Context) (string, bool) {
		cli, err := s.certClient(ctx)
		if err != nil {
			return errResult(err), true
		}
		op, err := cli.Renew(ctx, id)
		if err != nil {
			return errResult(err), true
		}
		if failure := certWriteFailure(ctx, op, id); failure != "" {
			return failure, true
		}
		out := map[string]any{"status": "renewing", "operation": op}
		if opID, ok := validCloudUUID(stringArg(op, "id")); ok {
			op["id"] = opID
			nextStep(out, "cert_operation", map[string]any{"operation_id": opID, "wait_seconds": opWaitMaxSeconds})
		} else {
			if op != nil {
				delete(op, "id")
			}
			nextStep(out, "cert_get", map[string]any{"id": id})
		}
		return toJSON(out), false
	}}, nil
}

func (s *Registry) planCertDelete(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "id")
	if id == "" {
		return nil, usageErr("'id' is required", "нужен 'id'")
	}
	cli, err := s.certClient(ctx)
	if err != nil {
		return nil, err
	}
	// A certificate that is not there is already deleted (D26).
	cert, err := cli.Get(ctx, id)
	if err != nil {
		return answered(s.deleteFailed("cert_delete", id, err)), nil
	}
	if s.projectBound && (!projectscope.SameExactID(stringArg(cert, "id"), id) || !deleteProjectMatches(ctx, cert, cli.ProjectID())) {
		return nil, notInProject(kindCert, id)
	}
	// One value of force for the preview and the DELETE (Астра, full audit
	// 14.11, finding 04): the argument, false by default. What force means
	// is the specification's (Certificate Manager, DELETE
	// /v1/certificate/{id}, parameter force: to delete a certificate even
	// if other services use it).
	force, _ := args["force"].(bool)
	preview := map[string]any{"force": force, "message": i18n.Tf("cert_delete permanently deletes certificate %q if no service uses it (force=false: if one does, the service refuses the delete, by its specification).",
		"cert_delete безвозвратно удаляет сертификат %q, если его не использует ни один сервис (force=false: если использует, сервис откажет в удалении — по его спецификации).", id),
	}
	if force {
		preview["message"] = i18n.Tf("cert_delete permanently deletes certificate %q even if a service uses it (force=true): the service may lose HTTPS.",
			"cert_delete безвозвратно удаляет сертификат %q, даже если его использует сервис (force=true): у привязанного сервиса может перестать работать HTTPS.", id)
	}
	p := &Plan{
		provenProject: projectField(cert),
		provenNames:   nonEmptyStrings(stringArg(cert, "name")),
		Preview:       preview,
		Execute: func(ctx context.Context) (string, bool) {
			if err := cli.Delete(ctx, id, force); err != nil {
				return s.deleteFailed("cert_delete", id, err)
			}
			out := map[string]any{"status": "deleted", "id": id, "force": force}
			cloudText(out, "id")
			return toJSON(out), false
		}}
	return s.deleteWithState("cert_delete", id, p, stringArg(cert, "state"), stringArg(cert, "status")), nil
}

func (s *Registry) handleCertUsage(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "id")
	if id == "" {
		return usageT("'id' is required", "нужен 'id'"), true
	}
	cli, err := s.certClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	u, err := cli.Usage(ctx, id)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(u), false
}

func (s *Registry) handleCertVersions(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "certificate_id")
	if id == "" {
		return usageT("'certificate_id' is required", "нужен 'certificate_id'"), true
	}
	cli, err := s.certClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	v, err := cli.Versions(ctx, id)
	if err != nil {
		return errResult(err), true
	}
	return toJSON(v), false
}

// planCertPrivateKey plans cert_private_key (D35): the certificate is read
// before the question — one that is not there is NOT_FOUND then, not after
// consent (W6, G13-3).
func (s *Registry) planCertPrivateKey(ctx context.Context, args map[string]any) (*Plan, error) {
	id := stringArg(args, "certificate_id")
	if id == "" {
		return nil, usageErr("'certificate_id' is required", "нужен 'certificate_id'")
	}
	cli, err := s.certClient(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := cli.Get(ctx, id); err != nil {
		return nil, err
	}
	return &Plan{
		Preview: map[string]any{
			"message": i18n.T("cert_private_key returns the SECRET private key in plaintext.",
				"cert_private_key возвращает СЕКРЕТНЫЙ закрытый ключ открытым текстом."),
		},
		Execute: func(ctx context.Context) (string, bool) {
			ver := int64(pgInt(args, "version_id", 0))
			pk, err := cli.PrivateKey(ctx, id, ver)
			if err != nil {
				return errResult(err), true
			}
			pemKey(pk)
			return toJSON(pk), false
		},
	}, nil
}

// pemKey turns the private key of a GetPrivateKey answer into PEM text, as
// the description promises: the API sends the PEM Base64-encoded (swagger:
// «Приватный ключ PEM в декодированном Base64»), and the tool passed that
// on (release audit, L-19). The swagger names the field privateKey, the
// live API sends private_key (live run 18.10: the key came out as Base64,
// key_format missing); the field the API sent is decoded in place.
// key_format says what it holds: "pem", or "base64" when the value does
// not decode to a PEM block (passed on as the API sent it). Over HTTP the
// redaction of both names still applies.
func pemKey(pk map[string]any) {
	field := "privateKey"
	v, _ := pk[field].(string)
	if v == "" {
		field = "private_key"
		v, _ = pk[field].(string)
	}
	if v == "" {
		return
	}
	if strings.HasPrefix(strings.TrimSpace(v), "-----BEGIN") {
		pk["key_format"] = "pem"
		return
	}
	if b, err := base64.StdEncoding.DecodeString(strings.TrimSpace(v)); err == nil && strings.HasPrefix(strings.TrimSpace(string(b)), "-----BEGIN") {
		pk[field] = string(b)
		pk["key_format"] = "pem"
		return
	}
	pk["key_format"] = "base64"
}

func (s *Registry) handleCertOperation(ctx context.Context, args map[string]any) (string, bool) {
	id := stringArg(args, "operation_id")
	if id == "" {
		return usageT("'operation_id' is required", "нужен 'operation_id'"), true
	}
	cli, err := s.certClient(ctx)
	if err != nil {
		return errResult(err), true
	}
	return s.operation(ctx, "cert_operation", args, func(ctx context.Context) (any, error) {
		op, err := cli.GetOperation(ctx, id)
		if err != nil {
			return nil, err
		}
		// The operation's singular error is part of the polling result.
		// The API's plural errors envelope instead rejects this read.
		if clierrors.HasCloudErrors(op["errors"]) {
			return nil, clierrors.New(clierrors.CodeAPIError,
				i18n.T("Cloud.ru reported errors for the certificate operation.", "Cloud.ru сообщил об ошибках операции с сертификатом."),
				certListHint(ctx))
		}
		return op, nil
	})
}
