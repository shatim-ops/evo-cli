// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package tools

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"path/filepath"
	"strings"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/iamadmin"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// whoami and doctor say who the tools work as and whether the setup works
// (spec REQ-11, owner's decision Q2). 'evo whoami' and 'evo doctor' are
// their commands; the checks of the machine the CLI runs on (its config
// files, their modes, kubectl and helm in PATH) are the CLI's part of
// doctor's answer (Caller.Doctor): over MCP they would be the server's.

// ComputeBaseURL is the Compute API doctor probes (a variable for the
// tests of the CLI).
var ComputeBaseURL = "https://compute.api.cloud.ru"

// doctorProbeTimeout bounds each reachability probe.
const doctorProbeTimeout = 10 * time.Second

// probeClient sends doctor's probes once: a retry would only make an
// unreachable host slower to report.
var probeClient = &http.Client{Transport: httpretry.UserAgent(nil)}

// Statuses of a doctor check.
const (
	CheckOK   = "ok"
	CheckWarn = "warn"
	CheckFail = "fail"
	CheckSkip = "skip"
)

// DoctorCheck is one check of doctor.
type DoctorCheck struct {
	Name      string   `json:"name"`
	Status    string   `json:"status"`
	Detail    string   `json:"detail"`
	Untrusted []string `json:"_untrusted,omitempty"`
	// HTTPStatus is what a reachability probe got back. Not in the detail
	// (only with Caller.Verbose): the API root answers 404, which reads as
	// an error to a person, while it proves the host is reachable.
	HTTPStatus int `json:"http_status,omitempty"`
	// Files are the files a check names, apart from its detail: the files
	// of the journal of changes a pruning was put off for, each with how
	// many of its lines evo did not write and how many are live.
	Files []history.DeferredFile `json:"files,omitempty"`
	// Auth marks a failure of the configuration or the credentials:
	// doctor then fails with CONFIG_INVALID (exit code 2).
	Auth bool `json:"-"`
	// refused is the key or token IAM refused (D88): doctor then fails
	// with its code, AUTH_FAILED, as whoami does (D94).
	refused error
}

// diagnosticEngine uses the configured project when available. Diagnostics may
// still read IAM and admitted records with a configured, allowed project
// when the server has no usable default. Keep the actual active project separate.
func (s *Registry) diagnosticEngine(over map[string]any) (*engine.Engine, string, error) {
	eng, err := s.newEngine(over)
	if eng == nil && err == nil {
		err = clierrors.ProjectRequired()
	}
	if err == nil && (!s.projectBound || s.admitRecordProject(eng.Config.ProjectID)) {
		return eng, eng.Config.ProjectID, nil
	}
	if s.projectBound && (err == nil || errors.Is(err, ErrProjectNotAllowed)) {
		if p := s.projects.First(); p != "" {
			eng, err = s.engineForRecord(p)
			return eng, "", err
		}
		if err == nil {
			err = clierrors.New(clierrors.CodeConfigInvalid, i18n.T("no admitted default project is configured", "не задан разрешённый проект по умолчанию"), "")
		}
	}
	return nil, "", err
}

// A record may only be checked with credentials for its admitted project.
func (s *Registry) engineForRecord(project string) (*engine.Engine, error) {
	project = projectscope.Canonical(project)
	eng, err := s.newEngine(map[string]any{"ProjectID": project, WarningsShown: true})
	if err != nil {
		return nil, err
	}
	if eng == nil || projectscope.Canonical(eng.Config.ProjectID) != project {
		return nil, clierrors.ProjectRequired()
	}
	return eng, nil
}

func (s *Registry) handleWhoami(ctx context.Context, _ map[string]any) (string, bool) {
	eng, active, err := s.diagnosticEngine(nil)
	if err != nil {
		return failed(ctx, s.diagnosticError(err), nil), true
	}
	cfg := eng.Config
	before := exchanges(eng.Auth)
	tok, err := keyToken(ctx, eng.Auth)
	if err != nil {
		return failed(ctx, s.diagnosticError(err), nil), true
	}
	source := "cache"
	if exchanges(eng.Auth) != before {
		source = "iam"
	}
	out := map[string]any{
		"profile":           cfg.Profile,
		"key_id":            config.MaskKeyID(cfg.KeyID),
		"credentials_from":  cfg.KeyOrigin,
		"project_id":        active,
		"project_from":      projectOrigin(cfg),
		"token_expires_at":  tok.ExpiresAt.UTC().Format(time.RFC3339),
		"token_ttl_seconds": int(tok.TTL().Seconds()),
		"token_source":      source,
	}
	if account := whoamiServiceAccount(cfg); account != "" {
		out["service_account"] = account
	}
	k := s.readKey(ctx, eng.Auth, tok, cfg)
	if k.refused != nil {
		return failed(ctx, s.diagnosticError(k.refused), nil), true
	}
	// The number is unknown when the Organization API does not list
	// projects for the key: then there is no field (ScopeText).
	if !s.projectBound && k.projectsErr == nil {
		out["visible_projects"] = k.projects
	}
	// The roles of the key are a field more: when IAM does not tell them,
	// the answer is the one of before and roles_note says why («Риск»,
	// conclusion 22, У-6).
	if k.roles != nil {
		out["roles"] = k.roles
		if s.projectBound && active == "" {
			out["roles_project_id"] = cfg.ProjectID
		}
	}
	if k.rolesNote != "" {
		out["roles_note"] = k.rolesNote
	}
	term, termNote := k.term, k.termNote
	if !term.IsZero() {
		out["key_expires_at"] = term.UTC().Format(time.RFC3339)
		if keyExpiresSoon(term) {
			out["key_expires_soon"] = true
		}
	} else {
		out["key_term_note"] = termNote
	}
	return toJSON(out), false
}

// whoamiServiceAccount returns the service account name loaded atomically
// with the active key from an evo login profile; empty for configure keys,
// env overrides, or older profiles without a recorded account name or audience.
func whoamiServiceAccount(cfg config.Config) string {
	if cfg.KeyOrigin != config.OriginProfile || cfg.Profile == "" {
		return ""
	}
	return cfg.ServiceAccountName
}

// keyTermWarning is how long before its term a key is said to expire.
const keyTermWarning = 5 * 24 * time.Hour

// keyExpiresSoon reports whether the key's term is within keyTermWarning
// of now (the answer's value: clock).
func keyExpiresSoon(term time.Time) bool { return term.Sub(clock.Now()) <= keyTermWarning }

// keyTerm is the term of the key keyID: the expiredAt of the access key of
// the key's service account — the token's sub — with that keyId (A0-3).
// It is zero when unknown, and note then says why: IAM did not tell (no
// right to read the keys), the key is not in the list, it has no term.
func (s *Registry) keyTerm(ctx context.Context, tp auth.TokenProvider, tok auth.Token, keyID string) (term time.Time, note string, refused error) {
	sub := jwtSub(tok.Value)
	if sub == "" {
		return time.Time{}, i18n.T("unknown: the IAM token names no service account", "неизвестен: токен IAM не называет сервисный аккаунт"), nil
	}
	ctx, cancel := context.WithTimeout(ctx, doctorProbeTimeout)
	defer cancel()
	keys, err := iamadmin.New(tp, "").AccessKeys(ctx, sub)
	if err != nil {
		if s.projectBound && iamadmin.StatusOf(err) == http.StatusUnauthorized {
			return time.Time{}, "", tokenRefused(err)
		}
		if s.projectBound {
			return time.Time{}, i18n.T("unknown: IAM could not return the key term", "неизвестен: IAM не сообщил срок ключа"), nil
		}
		return time.Time{}, i18n.Tf("unknown: IAM did not tell it (%s)", "неизвестен: IAM его не сообщил (%s)", CheckDetail(err)), nil
	}
	for _, k := range keys {
		if k.KeyID != keyID {
			continue
		}
		t, err := time.Parse(time.RFC3339, k.ExpiredAt)
		if k.ExpiredAt == "" || err != nil {
			return time.Time{}, i18n.T("unknown: IAM names no term of the key (no term)", "неизвестен: IAM не называет срок ключа (no term)"), nil
		}
		return t, "", nil
	}
	return time.Time{}, keyNotListed(), nil
}

// keyNotListed is the note of a key its service account's list does not
// have: deleted in the console, or the list lags.
func keyNotListed() string {
	return i18n.T("unknown: the key is not in the list of its service account's keys (not in the list)",
		"неизвестен: ключа нет в списке ключей его сервисного аккаунта (not in the list)")
}

// tokenForgetter is a provider that can drop a cached token (IAMProvider).
type tokenForgetter interface{ Forget(value string) }

// keyToken is the token whoami and doctor read the key by. A cached token
// that names no service account (no sub: a file edited by hand, another
// tool's token) is not the key's: it is dropped and the key exchanged
// again, as for a revoked key (findings ledger 1.8, № 98). A token IAM has
// just issued is kept as it is: the notes say what it lacks.
func keyToken(ctx context.Context, tp auth.TokenProvider) (auth.Token, error) {
	before := exchanges(tp)
	tok, err := tp.Token(ctx)
	if f, ok := tp.(tokenForgetter); ok && err == nil && exchanges(tp) == before && jwtSub(tok.Value) == "" {
		f.Forget(tok.Value)
		return tp.Token(ctx)
	}
	return tok, err
}

// keyFacts is what whoami and doctor read of the key, in one place: the
// projects it sees, its roles on the project, its term — and refused, the
// token or the key IAM refuses (D88), which is no «unknown» in either
// (FB180-4, D94: doctor answered «ok» where whoami failed).
type keyFacts struct {
	projects    int
	projectsErr error
	roles       []keyRole
	rolesNote   string
	term        time.Time
	termNote    string
	refused     error
}

// readKey reads the facts of the key of tok; on refused the rest is not
// read.
func (s *Registry) readKey(ctx context.Context, tp auth.TokenProvider, tok auth.Token, cfg config.Config) keyFacts {
	var k keyFacts
	if !s.projectBound {
		k.projects, k.projectsErr = visibleProjects(ctx, tp)
		if k.refused = tokenRefusedBy(k.projectsErr); k.refused != nil {
			return k
		}
	}
	if k.roles, k.rolesNote, k.refused = s.keyRolesOf(ctx, tp, tok, cfg.ProjectID); k.refused != nil {
		return k
	}
	// The term of the key, read here only (R-26): a person issues the
	// next key, and the agent learns when it has to ask one. A key not in
	// its account's list is exchanged again: IAM refuses a revoked one.
	k.term, k.termNote, k.refused = s.keyTerm(ctx, tp, tok, cfg.KeyID)
	if k.termNote == keyNotListed() {
		k.refused = revokedKey(ctx, tp, tok, cfg.KeyID)
	}
	return k
}

// revokedKey tells a key revoked in the console from a list that lags: the
// cached token tok would work to its deadline while the key is gone (G10,
// F2 of round 3 of Grok). It drops tok and exchanges the key again: IAM
// refuses a revoked key — AUTH_FAILED naming it; a key IAM takes — nil.
func revokedKey(ctx context.Context, tp auth.TokenProvider, tok auth.Token, keyID string) error {
	f, ok := tp.(tokenForgetter)
	if !ok {
		return nil
	}
	f.Forget(tok.Value)
	_, err := tp.Token(ctx)
	var ce *clierrors.CLIError
	if err == nil || !errors.As(err, &ce) || (ce.Code != clierrors.CodeAuthFailed && ce.Code != clierrors.CodeAuthExpired) {
		return err
	}
	// The hint of IAM's refusal — the one whoami's own refusal gives — and
	// RefusedKeyHint only when the refusal brings none (D94).
	hint := ce.Hint
	if hint == "" {
		hint = auth.RefusedKeyHint()
	}
	return clierrors.Wrap(clierrors.CodeAuthFailed,
		i18n.Tf("the key %s is revoked: it is not among its service account's keys, and IAM no longer takes it",
			"ключ %s отозван: его нет среди ключей сервисного аккаунта, и IAM его больше не принимает", config.MaskKeyID(keyID)),
		hint, err)
}

// keyTermCheck is doctor's check of the key's term: a warning within
// keyTermWarning, with the way — a person issues a new key — and
// «unknown» (skip) when IAM does not tell it; never a failure.
func keyTermCheck(k keyFacts) DoctorCheck {
	term, note := k.term, k.termNote
	switch {
	case term.IsZero():
		return DoctorCheck{Name: "key term", Status: CheckSkip, Detail: note}
	case keyExpiresSoon(term):
		return DoctorCheck{Name: "key term", Status: CheckWarn,
			Detail: i18n.Tf("the key expires %s: a person issues a new one before that — 'evo login' or a new key in the console (Users → Service accounts)",
				"ключ истекает %s: новый выпускает человек до этого срока — 'evo login' или новый ключ в консоли («Пользователи» → «Сервисные аккаунты»)",
				term.UTC().Format(time.RFC3339))}
	}
	return DoctorCheck{Name: "key term", Status: CheckOK,
		Detail: i18n.Tf("the key is valid until %s", "ключ действует до %s", term.UTC().Format(time.RFC3339))}
}

// keyRole is a role of the key on the project as whoami names it.
type keyRole struct {
	Name      string `json:"name"`
	ExpiresAt string `json:"expires_at,omitempty"`
}

// keyRolesOf are the roles the key's service account — the token's sub —
// has on the project, by name: its enabled permissions there (A0-2, no
// map of tools to actions). roles is nil when they are unknown, and note
// then says why; an empty list has a note too: a role on the organization
// is a permission of another resource, not read here. refused is the
// refusal of the token itself: IAM answered 401 — the token (or its key)
// is refused, which is no «roles unknown» (D88; «Риск», conclusion 37).
func (s *Registry) keyRolesOf(ctx context.Context, tp auth.TokenProvider, tok auth.Token, projectID string) (roles []keyRole, note string, refused error) {
	if projectID == "" {
		return nil, i18n.T("unknown: no project is set, and roles are given per project",
			"неизвестны: проект не задан, а роли выдаются на проект"), nil
	}
	sub := jwtSub(tok.Value)
	if sub == "" {
		return nil, i18n.T("unknown: the IAM token names no service account", "неизвестны: токен IAM не называет сервисный аккаунт"), nil
	}
	ctx, cancel := context.WithTimeout(ctx, doctorProbeTimeout)
	defer cancel()
	perms, err := iamadmin.New(tp, "").Permissions(ctx, projectID, sub)
	if iamadmin.StatusOf(err) == http.StatusUnauthorized {
		return nil, "", tokenRefused(err)
	}
	if err != nil {
		if s.projectBound {
			return nil, i18n.T("unknown: IAM could not return the roles", "неизвестны: IAM не сообщил роли"), nil
		}
		return nil, i18n.Tf("unknown: IAM did not tell them (%s)", "неизвестны: IAM их не сообщил (%s)", CheckDetail(err)), nil
	}
	roles = []keyRole{}
	for _, p := range perms {
		if p.Enabled && p.RoleName != "" {
			roles = append(roles, keyRole{Name: p.RoleName, ExpiresAt: p.ExpiresAt})
		}
	}
	if len(roles) == 0 {
		note = i18n.T("no role of the key on the project; a role on the organization is not seen here",
			"у ключа нет ролей на проекте; роль на организацию здесь не видна")
	}
	return roles, note, nil
}

// keyRolesCheck is doctor's check of the key's roles on the project: a
// warning without one, «unknown» (skip) when IAM does not tell — never a
// failure: the key may work all the same («Риск», conclusion 22, У-7).
func keyRolesCheck(k keyFacts, projectID string) DoctorCheck {
	roles, note := k.roles, k.rolesNote
	switch {
	case roles == nil:
		return DoctorCheck{Name: "key roles", Status: CheckSkip, Detail: note}
	case len(roles) == 0:
		return DoctorCheck{Name: "key roles", Status: CheckWarn, Detail: note}
	}
	names := make([]string, len(roles))
	for i, r := range roles {
		// The cloud's name, quoted on one line in evo's own text.
		names[i] = quoteCloud(r.Name)
		if r.ExpiresAt != "" {
			names[i] += i18n.Tf(" until %s", " до %s", r.ExpiresAt)
		}
	}
	return DoctorCheck{Name: "key roles", Status: CheckOK,
		Detail: i18n.Tf("on project %s: %s", "на проекте %s: %s", projectID, strings.Join(names, ", "))}
}

func (s *Registry) handleDoctor(ctx context.Context, _ map[string]any) (string, bool) {
	c := callerOf(ctx)
	checks, hasAccessFile := s.doctorChecks(ctx, c != nil && c.Verbose)
	if c != nil && c.Doctor != nil {
		checks = c.Doctor(checks)
	}
	err := doctorVerdict(checks)
	answer := map[string]any{"checks": checks, "ok": err == nil}
	if hasAccessFile {
		answer["access_file_note"] = doctorAccessFileNote()
	}
	if err != nil {
		return failed(ctx, err, answer), true
	}
	return toJSON(answer), false
}

// doctorChecks are doctor's own checks: the configuration the next call
// uses, the reachability of IAM and Compute, the key and what it sees.
func (s *Registry) doctorChecks(ctx context.Context, verbose bool) ([]DoctorCheck, bool) {
	// The configuration's warnings are checks here: the factory does not
	// print them as well.
	eng, active, err := s.diagnosticEngine(map[string]any{WarningsShown: true})
	var checks []DoctorCheck
	hasAccessFile := false
	if err != nil || s.projectBound && active == "" {
		detail := i18n.T("Ask the operator to check the configuration and select an allowed default project.", "Попросите оператора проверить настройки и выбрать разрешённый проект по умолчанию.")
		if err != nil && !s.projectBound {
			detail = CheckDetail(err)
		}
		checks = append(checks, DoctorCheck{Name: "config", Status: CheckFail, Detail: detail, Auth: true})
	} else {
		checks = append(checks, s.configChecks(eng.Config)...)
	}
	root, declared := s.stateDir()
	if declared && (s.projectBound || err == nil) {
		recChecks, recAccess := s.doctorRecords(ctx, root, eng, active)
		checks = append(checks, recChecks...)
		hasAccessFile = hasAccessFile || recAccess
	}
	checks = append(checks,
		s.probe(ctx, "IAM API", auth.IAMEndpoint, verbose),
		s.probe(ctx, "Compute API", ComputeBaseURL, verbose),
	)

	switch {
	case err != nil:
		checks = append(checks, DoctorCheck{Name: "credentials", Status: CheckSkip,
			Detail: i18n.T("configuration is broken", "настройки сломаны")})
	case eng.Config.KeyID == "" || eng.Config.Secret == "":
		checks = append(checks, DoctorCheck{Name: "credentials", Status: CheckFail, Auth: true,
			Detail: i18n.T("no access key. ", "нет ключа доступа. ") + auth.NoKeyHint()})
	default:
		before := exchanges(eng.Auth)
		tok, terr := keyToken(ctx, eng.Auth)
		if terr != nil {
			// The exchange refused — a revoked key with no token cached:
			// the refusal whoami answers, one point with readKey's (D94).
			terr = s.diagnosticError(terr)
			c := DoctorCheck{Name: "credentials", Status: CheckFail, Detail: CheckDetail(terr),
				Auth: clierrors.ExitCode(terr) == clierrors.ExitAuth}
			if c.Auth {
				c.refused = terr
			}
			checks = append(checks, c)
			break
		}
		src := i18n.T("cached token", "токен из кэша")
		if exchanges(eng.Auth) != before {
			src = i18n.T("token issued", "токен выдан")
		}
		// The key as whoami reads it: a key IAM refuses fails here too
		// (D88, D94), not «ok» with a cached token.
		k := s.readKey(ctx, eng.Auth, tok, eng.Config)
		if k.refused != nil {
			k.refused = s.diagnosticError(k.refused)
			checks = append(checks, DoctorCheck{Name: "credentials", Status: CheckFail, Detail: CheckDetail(k.refused), Auth: true, refused: k.refused})
			break
		}
		checks = append(checks, DoctorCheck{Name: "credentials", Status: CheckOK,
			Detail: i18n.Tf("key %s: %s, valid for %s", "ключ %s: %s, действует ещё %s",
				config.MaskKeyID(eng.Config.KeyID), src, tok.TTL().Truncate(time.Minute))})
		if !s.projectBound {
			checks = append(checks, keyScopeCheck(k))
		}
		checks = append(checks, keyRolesCheck(k, eng.Config.ProjectID), keyTermCheck(k))
	}
	return checks, hasAccessFile
}

// Diagnostic failures may wrap file, transport and profile errors originating
// on the server. Keep their machine reason and a recovery action.
func (s *Registry) diagnosticError(err error) error {
	if !s.projectBound {
		return err
	}
	if errors.Is(err, context.Canceled) {
		return context.Canceled
	}
	reason, _, _ := errReason(err, nil)
	msg := i18n.T("could not read the server configuration or contact the service", "не удалось прочитать настройки сервера или обратиться к сервису")
	hint := i18n.T("Ask the operator to check the configuration and the service connection.", "Попросите оператора проверить настройки и подключение к сервису.")
	if reason == clierrors.CodeAuthFailed || reason == clierrors.CodeAuthExpired {
		msg = i18n.T("IAM refused the token or access key", "IAM отклонил токен или ключ доступа")
		hint = auth.RefusedKeyHint()
	}
	return clierrors.New(reason, msg, hint)
}

type resourceListScope struct {
	list    string
	project string
	parent  string
}

type doctorNameGroup struct {
	scope resourceListScope
	name  string
}

type journalFoundClaim struct {
	list           string
	kind           string
	project        string
	parent         string
	intentID       string
	key            *state.Maker
	keyFingerprint string
}

type journalFoundIndex struct {
	byID           map[string][]journalFoundClaim
	unverifiedDirs map[string]bool
	anyUnverified  bool
}

func (f journalFoundIndex) unverified(dir string) bool {
	return f.anyUnverified || f.unverifiedDirs[dir]
}

func journalFoundProjectMatches(inProj, activeProj, lineProj string, projectBound bool) bool {
	if inProj != "" {
		if lineProj == inProj {
			return true
		}
		return !projectBound && lineProj == ""
	}
	if projectBound {
		return false
	}
	return lineProj == "" || (activeProj != "" && lineProj == activeProj)
}

func (f journalFoundIndex) claimed(in intent.Intent, scope resourceListScope, idKey, activeProj string, projectBound bool) bool {
	if idKey == "" {
		return false
	}
	wantKind := resourceKind(in.Tool)
	for _, c := range f.byID[idKey] {
		if c.intentID != "" && c.intentID == in.ID {
			continue
		}
		if c.list != scope.list || c.parent != scope.parent {
			continue
		}
		if wantKind != "" && c.kind != "" && c.kind != wantKind {
			continue
		}
		if !journalFoundProjectMatches(scope.project, activeProj, c.project, projectBound) {
			continue
		}
		if in.DifferentMaker(c.key, c.keyFingerprint) {
			continue
		}
		return true
	}
	return false
}

func (s *Registry) historyFoundScope(l history.Line) (resourceListScope, bool) {
	c, isCreate := createdOf(l.Tool)
	if !isCreate || c.arg != "" || c.id == "" {
		return resourceListScope{}, false
	}
	listTool := c.list
	if listTool == "" && s.listsCreatedVM(l.Tool) {
		listTool = s.listToolOf(l.Tool)
	}
	if listTool == "" {
		return resourceListScope{}, false
	}
	parent := ""
	if len(c.listArgs) == 1 {
		parent = canonicalParent(firstNonEmptyStr(l.Parent, l.Target))
	}
	return resourceListScope{
		list:    listTool,
		project: projectscope.Canonical(l.ProjectID),
		parent:  parent,
	}, true
}

func intentJournalScanDirs(dir string) []string {
	var out []string
	if dir != "" {
		out = append(out, dir)
	}
	if c := intent.ConfigDir(); c != "" && (dir == "" || filepath.Clean(c) != filepath.Clean(dir)) {
		out = append(out, c)
	}
	return out
}

func (s *Registry) loadJournalFoundClaims(ctx context.Context, dirs []string, badDirs map[string]bool, projects map[string]bool, activeProj string) journalFoundIndex {
	seenDir := map[string]bool{}
	scanDirs := make([]string, 0, len(dirs))
	for _, d := range dirs {
		if d == "" {
			continue
		}
		clean := filepath.Clean(d)
		if !seenDir[clean] {
			seenDir[clean] = true
			scanDirs = append(scanDirs, d)
		}
	}
	if len(scanDirs) == 0 {
		return journalFoundIndex{}
	}
	out := journalFoundIndex{
		byID:           map[string][]journalFoundClaim{},
		unverifiedDirs: map[string]bool{},
	}
	readCtx := ctx
	if readCtx != nil {
		if readCtx.Err() != nil {
			out.anyUnverified = true
			return out
		}
		if left, capped := budgetLeft(readCtx); capped {
			if left <= 0 {
				out.anyUnverified = true
				return out
			}
			var cancel context.CancelFunc
			readCtx, cancel = context.WithTimeout(readCtx, left)
			defer cancel()
		}
	}
	wantProjects := make(map[string]bool, len(projects)+1)
	for p, ok := range projects {
		if ok {
			wantProjects[projectscope.Canonical(p)] = true
		}
	}
	activeProj = projectscope.Canonical(activeProj)
	if !s.projectBound && wantProjects[""] && activeProj != "" {
		wantProjects[activeProj] = true
	}
	selectProject := func(p string) bool {
		cp := projectscope.Canonical(p)
		if wantProjects[cp] {
			return true
		}
		return !s.projectBound && cp == ""
	}
	for _, dir := range scanDirs {
		if badDirs[dir] {
			out.anyUnverified = true
			out.unverifiedDirs[dir] = true
			continue
		}
		var (
			j   history.Journal
			err error
		)
		if readCtx != nil {
			j, err = history.ReadSelectedContext(readCtx, history.DirOf(dir), s.historyCheck, selectProject)
		} else {
			j, err = history.ReadSelected(history.DirOf(dir), s.historyCheck, selectProject)
		}
		if err != nil {
			out.anyUnverified = true
			out.unverifiedDirs[dir] = true
			continue
		}
		if j.Skipped > 0 {
			out.anyUnverified = true
			out.unverifiedDirs[dir] = true
		}
		for _, line := range j.Lines {
			if line.Format != history.Format || (line.Outcome != history.Found && line.Outcome != history.Deleted && line.Outcome != history.AlreadyDeleted) {
				continue
			}
			idKey := canonicalResourceIDKey(line.ResourceID)
			if idKey == "" {
				continue
			}
			lineScope, ok := s.historyFoundScope(line)
			if !ok {
				continue
			}
			out.byID[idKey] = append(out.byID[idKey], journalFoundClaim{
				list:           lineScope.list,
				kind:           line.Kind,
				project:        lineScope.project,
				parent:         lineScope.parent,
				intentID:       line.IntentID,
				key:            line.Key,
				keyFingerprint: line.KeyFingerprint,
			})
		}
	}
	return out
}

func (s *Registry) resourceClaimedByJournalFound(ctx context.Context, dirs []string, in intent.Intent, resourceID, activeProj string) bool {
	scope, _, _ := s.createListKey(in, "")
	if scope.list == "" {
		return false
	}
	activeProj = projectscope.Canonical(activeProj)
	projects := map[string]bool{scope.project: true}
	if activeProj != "" {
		projects[activeProj] = true
	}
	journalFound := s.loadJournalFoundClaims(ctx, dirs, nil, projects, activeProj)
	if journalFound.unverified(in.Dir) {
		return true
	}
	idKey := canonicalResourceIDKey(resourceID)
	return idKey != "" && journalFound.claimed(in, scope, idKey, activeProj, s.projectBound)
}

func (s *Registry) doctorJournalFoundClaims(ctx context.Context, dirs []string, badDirs map[string]bool, pending []intent.Intent, vmIDs map[pendingRecordID]string, activeProj string) journalFoundIndex {
	nameOnlyDirs := map[string]bool{}
	projects := map[string]bool{}
	for _, in := range pending {
		if s.projectBound && in.OpenedHere() {
			continue
		}
		recordedID, _ := vmIDs[pendingRecordID{in.Dir, in.ID}]
		scope, exactID, nameOnly := s.createListKey(in, recordedID)
		if exactID != "" || !nameOnly {
			continue
		}
		nameOnlyDirs[in.Dir] = true
		projects[scope.project] = true
	}
	if len(nameOnlyDirs) == 0 {
		return journalFoundIndex{}
	}
	scanDirs := make([]string, 0, len(dirs)+len(nameOnlyDirs))
	scanDirs = append(scanDirs, dirs...)
	for d := range nameOnlyDirs {
		scanDirs = append(scanDirs, d)
	}
	return s.loadJournalFoundClaims(ctx, scanDirs, badDirs, projects, activeProj)
}

func (s *Registry) createListKey(in intent.Intent, recordedID string) (scope resourceListScope, exactID string, nameOnly bool) {
	c, isCreate := createdOf(in.Tool)
	if !isCreate || c.arg != "" || c.id == "" {
		return resourceListScope{}, "", false
	}
	listTool := c.list
	if listTool == "" && s.listsCreatedVM(in.Tool) {
		listTool = s.listToolOf(in.Tool)
	}
	if listTool == "" {
		return resourceListScope{}, "", false
	}
	parent := ""
	if len(c.listArgs) == 1 {
		parent = canonicalParent(in.Target)
	}
	scope = resourceListScope{list: listTool, project: projectscope.Canonical(in.ProjectID), parent: parent}
	d, _ := deleteOf(c.delete)
	exactID = firstNonEmptyStr(in.AcceptedID, recordedID)
	if exactID == "" && hasCreateIDTarget(in.Target, c, d) {
		_, exactID, _ = strings.Cut(in.Target, "=")
	}
	if exactID != "" {
		return scope, exactID, false
	}
	if in.Name == "" {
		return scope, "", false
	}
	return scope, "", true
}

func (s *Registry) doctorRecords(ctx context.Context, root string, defaultEngine *engine.Engine, activeProject string) ([]DoctorCheck, bool) {
	var checks []DoctorCheck
	hasAccessFile := false
	sf, sfErr := state.Read(state.DefaultPath(root))
	cliCaller := callerOf(ctx) != nil
	var cliSnap *pendingAccessSnap
	if cliCaller {
		cliSnap = &pendingAccessSnap{cli: true}
	}
	var accessSnap *pendingAccessSnap
	shownPaths := map[string]bool{}
	activePendingPaths := map[string]bool{}
	if sfErr == nil {
		accessSnap = &pendingAccessSnap{sf: sf, shown: shownPaths, cli: cliCaller}
		if activeProject != "" && defaultEngine != nil {
			for _, a := range sf.PendingVMAccess(activeProject, defaultEngine.Maker(), "") {
				if a.Path != "" {
					activePendingPaths[a.Path] = true
				}
			}
		}
	}
	pendingCheck := func(status, detail string) DoctorCheck {
		return DoctorCheck{Name: "pending operation", Status: status, Detail: detail, Untrusted: []string{"detail"}}
	}
	var pending []intent.Intent
	badDirs := map[string]bool{}
	dryRun := isDryRun(ctx)
	dirs := intent.Dirs(root)
	for _, dir := range dirs {
		var recs []intent.Intent
		var err error
		if dryRun {
			recs, err = intent.PendingForCheckedReadOnly(dir, s.admitRecordProject)
		} else {
			recs, err = intent.PendingForChecked(dir, s.admitRecordProject)
		}
		if err != nil {
			if errors.Is(err, intent.ErrCleanupPending) {
				detail := i18n.T("could not remove an abandoned unsent operation record; check state directory permissions and run doctor again",
					"не удалось удалить брошенную неотправленную запись операции; проверьте права доступа к каталогу состояния и повторите doctor")
				if !s.projectBound {
					detail = i18n.Tf("could not remove an abandoned unsent operation record in %s (%s); check state directory permissions and run doctor again",
						"не удалось удалить брошенную неотправленную запись операции в %s (%s); проверьте права доступа к каталогу состояния и повторите doctor", quoteCloud(dir), quoteCloud(err.Error()))
				}
				checks = append(checks, pendingCheck(CheckWarn, detail))
				pending = append(pending, recs...)
				continue
			}
			if errors.Is(err, intent.ErrReceiptRead) {
				// Valid receipts were still returned; foreign/unreadable *.json
				// files are reported separately below in unbound mode.
				pending = append(pending, recs...)
				continue
			}
			badDirs[dir] = true
			detail := i18n.T("could not inspect pending operations: state directory boundary check failed",
				"не удалось проверить незавершённые операции: каталог состояния не прошёл проверку границ")
			if !s.projectBound {
				detail = i18n.Tf("could not inspect pending operations in %s: state directory boundary check failed",
					"не удалось проверить незавершённые операции в %s: каталог состояния не прошёл проверку границ", quoteCloud(dir))
			}
			checks = append(checks, pendingCheck(CheckWarn, detail))
			continue
		}
		pending = append(pending, recs...)
	}
	vmIDs := s.doctorVMIDs(pending)
	ownFoundIDs, ownFoundConflict := s.doctorOwnFoundIDs(ctx, pending, vmIDs)
	nameGroupCounts := map[doctorNameGroup]int{}
	claimedIDs := map[resourceListScope]map[string]bool{}
	claimID := func(scope resourceListScope, id string) {
		key := canonicalResourceIDKey(id)
		if key == "" {
			return
		}
		if claimedIDs[scope] == nil {
			claimedIDs[scope] = map[string]bool{}
		}
		claimedIDs[scope][key] = true
	}
	for _, in := range pending {
		if s.projectBound && in.OpenedHere() {
			continue
		}
		key := pendingRecordID{in.Dir, in.ID}
		recordedID := firstNonEmptyStr(vmIDs[key], ownFoundIDs[key])
		scope, exactID, nameOnly := s.createListKey(in, recordedID)
		if exactID != "" {
			claimID(scope, exactID)
		} else if nameOnly && !ownFoundConflict[key] {
			nameGroupCounts[doctorNameGroup{scope: scope, name: in.Name}]++
		}
	}
	activeProj := projectscope.Canonical(activeProject)
	if activeProj == "" && defaultEngine != nil {
		activeProj = projectscope.Canonical(defaultEngine.Config.ProjectID)
	}
	journalFound := s.doctorJournalFoundClaims(ctx, dirs, badDirs, pending, vmIDs, activeProj)
	noteFor := func(in intent.Intent, eng *engine.Engine) string {
		var note string
		var access bool
		if accessSnap != nil {
			note, access = s.pendingNote(in, eng, accessSnap)
		} else {
			note, _ = s.pendingNote(in, nil, cliSnap)
		}
		if access {
			hasAccessFile = true
		}
		return note
	}
	manuallyClosed := 0
	retained := false
	for _, in := range pending {
		eng := defaultEngine
		if s.projectBound {
			if in.OpenedHere() {
				continue
			}
			in.ProjectID = projectscope.Canonical(in.ProjectID)
			var err error
			eng, err = s.engineForRecord(in.ProjectID)
			if err != nil {
				note, _ := s.pendingNote(in, nil, cliSnap)
				checks = append(checks, pendingCheck(CheckWarn, note))
				continue
			}
		}
		if !in.InFlight() && manualReviewClosed(root, in, eng) {
			manuallyClosed++
			retained = retained || in.FloatingIPRetained
			continue
		}
		key := pendingRecordID{in.Dir, in.ID}
		recordedID, recorded := vmIDs[key]
		if (recorded && recordedID == "") || ownFoundConflict[key] {
			var note string
			var access bool
			if accessSnap != nil {
				note, access = s.pendingNote(in, eng, accessSnap)
			} else {
				note, _ = s.pendingNote(in, nil, cliSnap)
			}
			if access {
				hasAccessFile = true
			}
			checks = append(checks, pendingCheck(CheckWarn, note+"; "+i18n.T(
				"the journal could not establish a unique resource ID; the record remains open",
				"не удалось подтвердить однозначный ID ресурса по журналу; запись остаётся открытой")))
			continue
		}
		if ownID := ownFoundIDs[key]; ownID != "" {
			if !in.InFlight() && !in.Held && (!s.projectBound || in.SameMaker(eng.Maker(), makerFingerprint(eng))) {
				msg := i18n.Tf("the journal already recorded %s with ID %s%s",
					"журнал уже зафиксировал %s с ID %s%s",
					quoteCloud(in.Tool), quoteCloud(ownID), settledRecordSuffix(ctx))
				if dryRun {
					checks = append(checks, pendingCheck(CheckWarn, msg))
					continue
				}
				if err := intent.RemoveSettled(in); err != nil {
					detail := noteFor(in, eng) + "; " + i18n.Tf(
						"the journal already recorded %s with ID %s, but the record file could not be removed; it remains open",
						"журнал уже зафиксировал %s с ID %s, но не удалось удалить файл записи; запись остаётся открытой",
						quoteCloud(in.Tool), quoteCloud(ownID))
					checks = append(checks, pendingCheck(CheckWarn, detail))
					continue
				}
				forgetPending(ctx)
				checks = append(checks, pendingCheck(CheckOK, msg))
				continue
			}
			if recordedID == "" {
				recordedID = ownID
			}
		}
		found, settled, id, row := s.checkPending(ctx, in, eng, recordedID)
		if settled {
			scope, exactID, nameOnly := s.createListKey(in, recordedID)
			if exactID != "" && !sameResourceID(id, exactID) {
				reason := i18n.Tf("the listed ID %s does not match the recorded ID %s. The record remains open.",
					"ID %s в списке не совпадает с сохранённым ID %s. Запись остаётся открытой.",
					quoteCloud(id), quoteCloud(exactID))
				checks = append(checks, pendingCheck(CheckWarn, noteFor(in, eng)+"; "+reason))
				continue
			}
			if nameOnly {
				group := doctorNameGroup{scope: scope, name: in.Name}
				if count := nameGroupCounts[group]; count > 1 {
					shownName := quoteCloud(s.displayIntentName(in.Tool, in.Name))
					var reason string
					if id != "" {
						reason = i18n.Tf("multiple open create records (%d) share the name %s (listed ID: %s). The record remains open.",
							"несколько открытых записей создания (%d) используют имя %s (ID в списке: %s). Запись остаётся открытой.",
							count, shownName, quoteCloud(id))
					} else {
						reason = i18n.Tf("multiple open create records (%d) share the name %s. The record remains open.",
							"несколько открытых записей создания (%d) используют имя %s. Запись остаётся открытой.",
							count, shownName)
					}
					checks = append(checks, pendingCheck(CheckWarn, noteFor(in, eng)+"; "+reason))
					continue
				}
				if journalFound.unverified(in.Dir) {
					reason := i18n.T("could not verify previous journal matches for this resource. The record remains open.",
						"не удалось проверить предыдущие совпадения ресурса в журнале. Запись остаётся открытой.")
					checks = append(checks, pendingCheck(CheckWarn, noteFor(in, eng)+"; "+reason))
					continue
				}
				idKey := canonicalResourceIDKey(id)
				if idKey != "" && claimedIDs[scope][idKey] {
					shownName := quoteCloud(s.displayIntentName(in.Tool, in.Name))
					reason := i18n.Tf("the listed resource %s (id %s) is already matched by another open record. The record remains open.",
						"ресурс %s в списке (id %s) уже сопоставлен с другой открытой записью. Запись остаётся открытой.",
						shownName, quoteCloud(id))
					checks = append(checks, pendingCheck(CheckWarn, noteFor(in, eng)+"; "+reason))
					continue
				}
				if idKey != "" && journalFound.claimed(in, scope, idKey, activeProj, s.projectBound) {
					shownName := quoteCloud(s.displayIntentName(in.Tool, in.Name))
					reason := i18n.Tf("the listed resource %s (id %s) is already matched in the journal by another operation. The record remains open.",
						"ресурс %s в списке (id %s) уже сопоставлен в журнале с другой операцией. Запись остаётся открытой.",
						shownName, quoteCloud(id))
					checks = append(checks, pendingCheck(CheckWarn, noteFor(in, eng)+"; "+reason))
					continue
				}
				claimID(scope, id)
			}
			if dryRun {
				if accessSnap != nil {
					if ah := s.pendingAccessHintFrom(accessSnap.sf, in, eng, accessSnap.shown); ah != "" {
						found += ah
						hasAccessFile = true
					}
				}
				checks = append(checks, pendingCheck(CheckWarn, found))
				continue
			}
			if !s.settleObservedIntent(ctx, in, id, row, eng) {
				detail := noteFor(in, eng)
				if found != "" {
					detail += "; " + strings.TrimSuffix(found, settledRecordSuffix(ctx))
				}
				detail += "; " + i18n.T("could not persist or close the record; it remains open",
					"не удалось сохранить запись в журнале или закрыть её; запись остаётся открытой")
				checks = append(checks, pendingCheck(CheckWarn, detail))
				continue
			}
			if accessSnap != nil {
				// Settled pending operations are CheckOK (closed). Receipts
				// already queued for the active project's CheckWarn "VM access"
				// check are emitted once there so the warning is preserved and
				// the access path is never duplicated.
				if ah := s.pendingAccessHintFrom(accessSnap.sf, in, eng, accessSnap.shown, activePendingPaths); ah != "" {
					found += ah
					hasAccessFile = true
				}
			}
			checks = append(checks, pendingCheck(CheckOK, found))
			continue
		}
		var detail string
		var access bool
		if accessSnap != nil {
			detail, access = s.pendingNote(in, eng, accessSnap)
		} else {
			detail, _ = s.pendingNote(in, nil, cliSnap)
		}
		if access {
			hasAccessFile = true
		}
		if found != "" {
			detail += "; " + found
		}
		if cliCaller {
			if hint := DestroyReviewHint(root, eng, in); hint != "" {
				detail += ". " + hint
			}
		}
		checks = append(checks, pendingCheck(CheckWarn, detail))
	}
	if manuallyClosed > 0 {
		checks = append(checks, DoctorCheck{
			Name:   "manual intent review",
			Status: CheckWarn,
			Detail: manualClosedSummary(manuallyClosed, retained),
		})
	}
	// A floating IP with an unanswered create may still be billed.
	if sfErr == nil {
		if activeProject != "" && defaultEngine != nil {
			for _, a := range sf.PendingVMAccess(activeProject, defaultEngine.Maker(), "") {
				if shownPaths[a.Path] {
					continue
				}
				checks = append(checks, DoctorCheck{Name: "VM access", Status: CheckWarn, Detail: s.provisionAccessNote(a)})
				hasAccessFile = true
			}
		}
		for _, m := range sf.LostFloatingIPs {
			if !s.admitRecordProject(m.ProjectID) {
				continue
			}
			lostDetail := i18n.Tf("floating IP %s for VM %s, requested %s, got no answer from the cloud and may be billed: check list_floating_ips for the name; the next deploy of the VM takes it if it is listed; whether to release it (release_floating_ip) — ask the person",
				"floating IP %s для ВМ %s, запрошенный %s, не получил ответа облака и может тарифицироваться: проверьте 'evo vpc fips' по имени; следующий deploy этой ВМ возьмёт его, если он в списке; освобождать ли его ('evo vpc fip-release') — спросите человека",
				m.Name, firstNonEmptyStr(m.VMID, m.VMName), m.RequestedAt.Local().Format("02.01.2006 15:04"))
			if cliCaller {
				lostDetail = i18n.Tf("floating IP %s for VM %s, requested %s, got no answer from the cloud and may be billed: check 'evo vpc fips' for the name; the next 'evo deploy' of the VM takes it if it is listed; whether to release it ('evo vpc fip-release') — ask the person",
					"floating IP %s для ВМ %s, запрошенный %s, не получил ответа облака и может тарифицироваться: проверьте 'evo vpc fips' по имени; следующий 'evo deploy' этой ВМ возьмёт его, если он в списке; освобождать ли его ('evo vpc fip-release') — спросите человека",
					m.Name, firstNonEmptyStr(m.VMID, m.VMName), m.RequestedAt.Local().Format("02.01.2006 15:04"))
			}
			checks = append(checks, DoctorCheck{Name: "lost floating IP", Status: CheckWarn, Detail: lostDetail})
		}
		for _, a := range sf.AllPendingEngineDeployAttempts() {
			if !s.admitRecordProject(a.ProjectID) {
				continue
			}
			when := ""
			if !a.StartedAt.IsZero() {
				when = i18n.Tf(" (started %s)", " (запущена %s)", a.StartedAt.Local().Format("02.01.2006 15:04"))
			}
			fipPart := ""
			if a.FloatingIPID != "" {
				fipPart = i18n.Tf("; held floating IP %s (id %s) may still be billed",
					"; удерживаемый floating IP %s (id %s) может тарифицироваться",
					firstNonEmptyStr(a.FloatingIP, quoteCloud(a.FloatingIPID)), quoteCloud(a.FloatingIPID))
			}
			attemptDetail := i18n.Tf("deploy attempt %s for VM %s%s has an unknown outcome%s: check vm_list and list_floating_ips; if the VM exists, run deploy to adopt it; if the VM was never created, inspect with 'evo cleanup receipts' and close the receipt explicitly with 'evo cleanup resolve'",
				"исход попытки deploy %s для ВМ %s%s неизвестен%s: проверьте 'evo vm list' и 'evo vpc fips'; если ВМ существует, повторите 'evo deploy', чтобы принять её; если ВМ не создалась, просмотрите квитанцию ('evo cleanup receipts') и закройте её явно через 'evo cleanup resolve'",
				a.Description, quoteCloud(a.VMName), when, fipPart)
			if cliCaller {
				attemptDetail = i18n.Tf("deploy attempt %s for VM %s%s has an unknown outcome%s: check 'evo vm list' and 'evo vpc fips'; if the VM exists, run 'evo deploy' to adopt it; if the VM was never created, inspect with 'evo cleanup receipts' and close the receipt explicitly with 'evo cleanup resolve'",
					"исход попытки deploy %s для ВМ %s%s неизвестен%s: проверьте 'evo vm list' и 'evo vpc fips'; если ВМ существует, повторите 'evo deploy', чтобы принять её; если ВМ не создалась, просмотрите квитанцию ('evo cleanup receipts') и закройте её явно через 'evo cleanup resolve'",
					a.Description, quoteCloud(a.VMName), when, fipPart)
			}
			checks = append(checks, DoctorCheck{
				Name:      "pending deploy attempt",
				Status:    CheckWarn,
				Untrusted: []string{"detail"},
				Detail:    attemptDetail,
			})
		}
	}
	// A shared journal cannot attribute foreign files or retention statistics to a project.
	if s.projectBound {
		return append(checks, DoctorCheck{Name: "local journal", Status: CheckSkip, Detail: i18n.T("Ask the operator to inspect shared journal files on the server.", "Попросите оператора проверить общие файлы журнала на сервере.")}), hasAccessFile
	}
	for _, dir := range dirs {
		if badDirs[dir] {
			continue
		}
		for _, path := range intent.Foreign(dir) {
			checks = append(checks, DoctorCheck{Name: "foreign intent record", Status: CheckWarn,
				Detail: i18n.Tf("%s is not a record evo wrote: evo neither reads nor removes it — check where it came from (a cloned repository may bring it) and delete it yourself",
					"%s — не запись evo: evo её не читает и не удаляет — проверьте, откуда она (её мог принести клонированный репозиторий), и удалите сами", quoteCloud(path))})
		}
		// Report the size, age and live entries of the local journal.
		if c, ok := s.journalCheck(history.DirOf(dir)); ok {
			checks = append(checks, c)
		}
	}
	return checks, hasAccessFile
}

// The journal can hold the VM ID from the create response or a later
// interruption. Read each journal once and join on the original call in
// its directory and project, never on a VM name.
func (s *Registry) doctorVMIDs(pending []intent.Intent) map[pendingRecordID]string {
	byDir := make(map[string]map[string]intent.Intent)
	for _, in := range pending {
		if !s.listsCreatedVM(in.Tool) {
			continue
		}
		if id, ok := strings.CutPrefix(in.Target, continuedVMArg+"="); ok && id != "" {
			continue
		}
		if byDir[in.Dir] == nil {
			byDir[in.Dir] = make(map[string]intent.Intent)
		}
		byDir[in.Dir][in.ID] = in
	}
	ids := make(map[pendingRecordID]string)
	for dir, records := range byDir {
		projects := make(map[string]bool)
		for _, in := range records {
			projects[projectscope.Canonical(in.ProjectID)] = true
		}
		j, err := history.ReadSelected(history.DirOf(dir), s.historyCheck, func(p string) bool {
			return projects[projectscope.Canonical(p)]
		})
		if err != nil {
			for id := range records {
				ids[pendingRecordID{dir, id}] = ""
			}
			continue
		}
		for _, line := range j.Lines {
			in, ok := records[line.IntentID]
			if !ok || line.Tool != in.Tool || line.Outcome != history.Unknown || line.ResourceID == "" ||
				projectscope.Canonical(line.ProjectID) != projectscope.Canonical(in.ProjectID) || line.Key.Other(in.Key) {
				continue
			}
			key := pendingRecordID{dir, in.ID}
			if prev, exists := ids[key]; exists && !sameResourceID(prev, line.ResourceID) {
				ids[key] = ""
			} else {
				ids[key] = line.ResourceID
			}
		}
	}
	return ids
}

// doctorOwnFoundIDs detects open create receipts whose own IntentID already has
// a persisted history.Found line in the journal (for example after an earlier
// unlink failure). That ID is treated as the receipt's exact ID so a later
// doctor run never rebinds the leftover file by name to a different namesake
// resource; contradictory IDs are marked in conflict so the receipt stays open.
func (s *Registry) doctorOwnFoundIDs(ctx context.Context, pending []intent.Intent, vmIDs map[pendingRecordID]string) (ownFound map[pendingRecordID]string, conflict map[pendingRecordID]bool) {
	byDir := make(map[string]map[string]intent.Intent)
	for _, in := range pending {
		c, isCreate := createdOf(in.Tool)
		if !isCreate || c.arg != "" || c.id == "" {
			continue
		}
		if byDir[in.Dir] == nil {
			byDir[in.Dir] = make(map[string]intent.Intent)
		}
		byDir[in.Dir][in.ID] = in
	}
	ownFound = make(map[pendingRecordID]string)
	conflict = make(map[pendingRecordID]bool)
	for dir, records := range byDir {
		list := make([]intent.Intent, 0, len(records))
		for _, in := range records {
			list = append(list, in)
		}
		_, termIDs, ambig, complete := s.recordedOwnOutcomesChecked(ctx, dir, list)
		if !complete {
			for _, in := range list {
				key := pendingRecordID{dir, in.ID}
				if in.AcceptedID == "" && vmIDs[key] == "" {
					conflict[key] = true
				}
			}
			continue
		}
		for _, in := range list {
			key := pendingRecordID{dir, in.ID}
			if ambig[in.ID] {
				conflict[key] = true
				continue
			}
			foundID := termIDs[in.ID]
			if foundID == "" {
				continue
			}
			if (in.AcceptedID != "" && !sameResourceID(in.AcceptedID, foundID)) ||
				(vmIDs[key] != "" && !sameResourceID(vmIDs[key], foundID)) {
				conflict[key] = true
				continue
			}
			ownFound[key] = foundID
		}
	}
	return ownFound, conflict
}

// configChecks show where the key settings come from.
func (s *Registry) configChecks(cfg config.Config) []DoctorCheck {
	// "project_id from default" read as if a default project existed: an
	// unset project says so (release audit, R-06).
	project := i18n.Tf("project_id from %s", "project_id из %s", projectOrigin(cfg))
	if cfg.ProjectID == "" {
		project = i18n.T("project_id not set", "project_id не задан")
	}
	checks := []DoctorCheck{{
		Name: "config", Status: CheckOK,
		Detail: i18n.Tf("profile %s; key_id from %s; %s", "профиль %s; key_id из %s; %s",
			cfg.Profile, cfg.KeyOrigin, project),
	}}
	// Without a key "ok config … key_id from default" above a failed
	// credentials check read as a contradiction: say the key is missing.
	if cfg.KeyID == "" || cfg.Secret == "" {
		checks[0].Status = CheckWarn
		checks[0].Detail = i18n.Tf("profile %s; access key not set; %s",
			"профиль %s; ключ доступа не задан; %s", cfg.Profile, project)
	}
	// Without a project every project command (vm list, vpc subnets, …)
	// fails with CONFIG_INVALID, exit 2: doctor fails the same way, not
	// "ok" with exit 0 (release audit, R-06).
	// Without a key the key is the first thing to fix: the project is a
	// warning then, and evo login sets both (plan 1.8, #1087, audit of
	// 06.11; findings ledger 1.8, № 86).
	if cfg.ProjectID == "" {
		ce := clierrors.ProjectRequired()
		st, hint := CheckFail, ce.Hint
		if cfg.KeyID == "" || cfg.Secret == "" {
			st, hint = CheckWarn, i18n.T("evo login sets it together with the key", "evo login задаст его вместе с ключом")
		}
		checks = append(checks, DoctorCheck{Name: "project_id", Status: st, Auth: true,
			Detail: i18n.T("not set: ", "не задан: ") + hint})
	}
	if s.projectBound && len(cfg.Warnings) > 0 {
		return append(checks, DoctorCheck{Name: "config", Status: CheckWarn, Detail: i18n.T("Configuration settings were overridden. Ask the operator to check the server profile.", "Настройки переопределены. Попросите оператора проверить профиль сервера.")})
	}
	for _, w := range cfg.Warnings {
		checks = append(checks, DoctorCheck{Name: "config", Status: CheckWarn, Detail: w})
	}
	return checks
}

// projectOrigin is where the project came from, OriginDefault when it was
// not set.
func projectOrigin(cfg config.Config) string {
	if cfg.ProjectOrigin == "" {
		return config.OriginDefault
	}
	return cfg.ProjectOrigin
}

// probe checks that an API host answers HTTP at all; the status code does
// not matter, only that TLS and the connection work.
func (s *Registry) probe(ctx context.Context, name, rawURL string, verbose bool) DoctorCheck {
	failure := func(err error) DoctorCheck {
		detail := err.Error()
		if s.projectBound {
			detail = clierrors.NetworkFailureClass(err)
		}
		return DoctorCheck{Name: name, Status: CheckFail, Detail: detail}
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return failure(err)
	}
	base := u.Scheme + "://" + u.Host + "/"
	ctx, cancel := context.WithTimeout(ctx, doctorProbeTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, base, nil)
	if err != nil {
		return failure(err)
	}
	start := clock.Now()
	resp, err := probeClient.Do(req)
	if err != nil {
		if s.projectBound {
			return failure(err)
		}
		detail := i18n.Tf("%s unreachable: %v", "%s недоступен: %v", u.Host, err)
		if hint := clierrors.NetworkHint(err, ""); hint != "" {
			// The hint names the cause itself (the certificate, the proxy).
			detail = i18n.Tf("%s unreachable: %s", "%s недоступен: %s", u.Host, hint)
		}
		return DoctorCheck{Name: name, Status: CheckFail, Detail: detail}
	}
	resp.Body.Close()
	host := u.Host
	if s.projectBound {
		host = name
	}
	took := latencyText(clock.Since(start))
	detail := i18n.Tf("%s reachable (%s)", "%s доступен (%s)", host, took)
	if verbose {
		detail = i18n.Tf("%s reachable (HTTP %d, %s)", "%s доступен (HTTP %d, %s)", host, resp.StatusCode, took)
	}
	return DoctorCheck{Name: name, Status: CheckOK, Detail: detail, HTTPStatus: resp.StatusCode}
}

// latencyText is a probe's time: "66ms", in Russian «66 мс».
func latencyText(d time.Duration) string {
	if d < time.Second {
		return i18n.Tf("%dms", "%d мс", d.Milliseconds())
	}
	return i18n.Tf("%.1fs", "%.1f с", d.Seconds())
}

// keyScopeCheck warns about a key that sees several projects: the project
// a call works in is then a setting, not a limit of the key.
func keyScopeCheck(k keyFacts) DoctorCheck {
	n, err := k.projects, k.projectsErr
	switch {
	case err != nil:
		return DoctorCheck{Name: "key scope", Status: CheckSkip, Detail: ScopeText(0, false)}
	case n > 1:
		return DoctorCheck{Name: "key scope", Status: CheckWarn, Detail: ManyProjectsWarning(n)}
	default:
		return DoctorCheck{Name: "key scope", Status: CheckOK, Detail: ScopeText(n, true)}
	}
}

// doctorVerdict is the error of a doctor whose checks failed: CONFIG_INVALID
// (exit code 2) when the configuration or the key is broken, else
// API_UNREACHABLE (exit code 1): only connectivity failed.
func doctorVerdict(checks []DoctorCheck) error {
	failedN, authFailed := 0, false
	var refused error
	for _, c := range checks {
		if c.Status == CheckFail {
			failedN++
			authFailed = authFailed || c.Auth
			if refused == nil {
				refused = c.refused
			}
		}
	}
	msg := i18n.Tf("doctor: %d check(s) failed", "doctor: не прошли проверки: %d", failedN)
	switch {
	case failedN == 0:
		return nil
	case refused != nil:
		// The key IAM refuses: the reason whoami gives (D94).
		code, hint := clierrors.CodeAuthFailed, auth.RefusedKeyHint()
		var ce *clierrors.CLIError
		if errors.As(refused, &ce) {
			if ce.Code != "" {
				code = ce.Code
			}
			if ce.Hint != "" {
				hint = ce.Hint
			}
		}
		return clierrors.Wrap(code, msg, hint, refused)
	case authFailed:
		return clierrors.New(clierrors.CodeConfigInvalid, msg,
			i18n.T("Fix the configuration or credentials above: evo login (through the browser) or evo configure",
				"Исправьте настройки или ключ (см. выше): evo login (через браузер) или evo configure"))
	default:
		return clierrors.New(clierrors.CodeAPIUnreachable, msg, "")
	}
}

// CheckDetail is err as the detail of a failed check: the message and the
// hint.
func CheckDetail(err error) string {
	if cliErr, ok := err.(*clierrors.CLIError); ok && cliErr.Hint != "" {
		return cliErr.Message + " — " + cliErr.Hint
	}
	return err.Error()
}

// exchanges is how many times tp went to IAM: auth.IAMProvider counts
// them, a provider that does not count never goes.
func exchanges(tp auth.TokenProvider) int {
	if c, ok := tp.(interface{ Exchanges() int }); ok {
		return c.Exchanges()
	}
	return 0
}

// visibleProjects is how many projects the key of tp sees, an error when
// the Organization API does not list them for it.
func visibleProjects(ctx context.Context, tp auth.TokenProvider) (int, error) {
	raw, _, err := orgProjectPages(ctx, tp)
	return len(raw), err
}

// ScopeText says how many projects the key sees: n, or, when the
// Organization API does not list them for the key (known false), that the
// number is unknown. That is no error: the API lists no projects for a
// service account (400 "user not found", 14.10.2026), which works in its
// project.
func ScopeText(n int, known bool) string {
	switch {
	case !known:
		// No name of an API: «the Organization API does not list» read as
		// a failure (release audit 1.8, L7).
		return i18n.T("unknown: Cloud.ru does not give a service account key the list of projects — not an error, the key works in its project",
			"неизвестно: ключу сервисного аккаунта Cloud.ru не отдаёт список проектов — это не ошибка, ключ работает в своём проекте")
	case n == 1:
		return i18n.T("1 visible to the key", "ключ видит 1 проект")
	}
	return i18n.Tf("%d visible to the key", "ключ видит %d "+i18n.Plural(n, "проект", "проекта", "проектов"), n)
}

// ManyProjectsWarning explains what a key that sees several projects means:
// every command works in the configured project, and an MCP server with
// this key can be told to work in any of them (QA P5).
func ManyProjectsWarning(n int) string {
	return i18n.Tf("the key sees %d projects (organization-level access): commands work in the project above "+
		"unless --project-id says otherwise; limit a shared 'evo mcp --http' server with --allow-project",
		"ключ видит %d "+i18n.Plural(n, "проект", "проекта", "проектов")+" (доступ уровня организации): команды работают "+
			"в проекте выше, если --project-id не задаёт другой; общий сервер 'evo mcp --http' ограничьте флагом --allow-project", n)
}

// tokenRefused is AUTH_FAILED for a token the cloud answered 401 to: the
// token, or the key it came of, is refused — whoami does not answer «roles
// unknown» with exit 0 (D88; «Риск», conclusion 37).
func tokenRefused(err error) error {
	return clierrors.Wrap(clierrors.CodeAuthFailed,
		i18n.T("the cloud refused the token of the key (401)", "облако отвергло токен ключа (401)"),
		auth.RefusedKeyHint(), err)
}

// tokenRefusedBy is tokenRefused when err is a 401 of the Organization API,
// nil for any other error or none.
func tokenRefusedBy(err error) error {
	var he *adminHTTPError
	if errors.As(err, &he) && he.Status == http.StatusUnauthorized {
		return tokenRefused(err)
	}
	return nil
}
