// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

package login

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/auth"
	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/iamadmin"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/pager"
)

// Audience is whom the key is for: the person (account evo) or an agent
// (account evo-agent).
type Audience string

// The two audiences of the consent.
const (
	ForMe    Audience = "me"
	ForAgent Audience = "agent"
)

// account is the service account of an audience.
func (a Audience) account() string {
	if a == ForAgent {
		return "evo-agent"
	}
	return "evo"
}

// Terms are the terms of a key the consent offers, in days; DefaultTerm is
// the one chosen unless the person picks another (contract B-1, section 1).
var Terms = []int{7, 30, 90}

// DefaultTerm is the term chosen by default.
const DefaultTerm = 30

// Choice is what the flags of evo login, or the terminal, choose before the
// page: the page offers it chosen; an empty field leaves it to the page.
type Choice struct {
	Project string
	For     Audience
	Days    int
	// Preselect is the project the page offers checked, by id: the one of
	// the profile or of CLOUDRU_PROJECT_ID (R-48); PreselectFrom names
	// that source on the page and in the terminal. --project filters the
	// list instead and wins.
	Preselect, PreselectFrom string
	// PreselectEnv: the preselected project is CLOUDRU_PROJECT_ID; only
	// then the page names the source (R-48, conclusion 27); the terminal
	// names it always.
	PreselectEnv bool
}

// Store is where the key goes: the profile of an audience, the key it holds
// now and the keeping of the new one. The audience is known only after the
// choice, so the profile is too.
type Store interface {
	Profile(Audience) string
	Previous(Audience) *Previous
	Save(Audience, Saved) error
}

// Previous is the key the profile holds now: replaced by the new one, it
// is deleted after the new one is kept (R-25: by its id, never by a name).
type Previous struct {
	ServiceAccountID, AccessKeyID, KeyID string
}

// Saved is what the login keeps in the profile. Secret is the only secret.
type Saved struct {
	KeyID, Secret                                                  string
	ProjectID, CustomerID                                          string
	ServiceAccountID, ServiceAccountName, AccessKeyID, Role, Login string
	KeyExpiresAt, LoginAt                                          time.Time
}

// Result is what the login answers: no secret, the key IDs masked by the
// caller.
type Result struct {
	Profile, ProjectID, ProjectName, Account, Role, KeyID string
	// For is whom the key is for.
	For Audience
	// Unchecked is why the platform did not confirm the right beforehand,
	// "" when it did; the terminal and the page leave it out (conclusion
	// 35.4), the JSON answer has it.
	Unchecked string
	// CustomerName is the organization of the project, for the page.
	CustomerName string
	// RoleExpiresAt is the role's actual term: a longer one the account
	// already held is kept unchanged; zero when RoleUnbounded (the
	// account holds the role without an end date) or when an existing
	// active permission's non-empty expiry could not be parsed (RoleKept
	// is true, RoleUnbounded is false).
	RoleExpiresAt time.Time
	RoleUnbounded bool
	// RoleKept is true when this sign-in left an existing active role
	// permission unchanged (sent no create or extend write to IAM).
	RoleKept      bool
	AccountReused bool
	// RevokedKeyID is the key ID of the previous key, revoked; PreviousNote
	// says why it is left, when it is.
	RevokedKeyID, PreviousNote string
	KeyExpiresAt               time.Time
}

// The steps a refusal names in details "step", with "http_status" when an
// answer of Cloud.ru made it (the owner's decision, #981: the live runs of
// B-5 are read by them). Never a token or a code.
const (
	stepDiscovery  = "discovery"
	stepLock       = "lock"
	stepListen     = "listen"
	stepWait       = "wait"
	stepCallback   = "callback"
	stepToken      = "token"
	stepIDToken    = "id_token"
	stepCustomers  = "customers"
	stepProjects   = "projects"
	stepBulk       = "bulk-evaluate"
	stepChoice     = "choice"
	stepEvaluate   = "evaluate"
	stepAccount    = "account"
	stepPermission = "permission"
	stepKey        = "key"
	stepKeyCheck   = "key-check"
	stepProfile    = "profile"
)

// at names the step of a refusal: details step and http_status, and the
// same in its text. An error without a code becomes API_ERROR; an
// interruption stays one. A step already named is kept: the deepest wins.
func at(step string, err error) error {
	if err == nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	var ce *clierrors.CLIError
	if !errors.As(err, &ce) {
		code := clierrors.Reason(err)
		if !clierrors.IsCode(code) {
			code = clierrors.CodeAPIError
		}
		ce = clierrors.Wrap(code, err.Error(), eRetry(), err)
		err = ce
	}
	if _, named := ce.Details["step"]; named {
		return err
	}
	status := iamadmin.StatusOf(err)
	if s, ok := ce.Details["http_status"].(int); ok {
		status = s
	}
	details := map[string]any{"step": step}
	for k, v := range ce.Details {
		details[k] = v
	}
	if status != 0 {
		details["http_status"] = status
	}
	ce.Details = details
	ce.Message += tAt(step, status)
	return err
}

// withStatus is a refusal made of an HTTP answer of Cloud.ru, its status
// in the details for at.
func withStatus(ce *clierrors.CLIError, status int) *clierrors.CLIError {
	if status != 0 {
		ce.Details = map[string]any{"http_status": status}
	}
	return ce
}

// existingRole is the login role an audience's service account already holds
// in a project before the person clicks «Grant access», read best-effort for
// the consent page preview. Checked is true only when IAM confirmed the current
// role state (no account, no role, a parsed/unbounded expiry, or an active
// permission with an unparseable non-empty expiry).
type existingRole struct {
	Checked           bool
	Unbounded         bool
	Unparseable       bool
	OtherActiveKeys   bool
	AccessKeysUnknown bool
	ExpiresAt         time.Time
}

// keyTermUntil returns the key and role expiry boundary for days from now,
// truncated to whole seconds in UTC to match RFC3339 timestamps sent to IAM.
func keyTermUntil(now time.Time, days int) time.Time {
	return now.Add(time.Duration(days) * 24 * time.Hour).UTC().Truncate(time.Second)
}

// roleLongerThanKey reports whether an existing shared role will be kept
// unchanged by role() for a key expiring at keyUntil (unbounded, or expiring
// at or after keyUntil). No grace margin is applied so the preview matches
// role() strictly, including short gaps across midnight.
func roleLongerThanKey(roleUntil time.Time, roleUnbounded bool, keyUntil time.Time) bool {
	if roleUnbounded {
		return true
	}
	if roleUntil.IsZero() || keyUntil.IsZero() {
		return false
	}
	return !roleUntil.Before(keyUntil)
}

// roleLaterDay reports whether roleUntil is after keyUntil and renders as a
// different calendar date in day(). When both fall on the same displayed date
// (e.g. a 30s gap), result wording omits "longer than the new key".
func roleLaterDay(roleUntil, keyUntil time.Time) bool {
	if roleUntil.IsZero() || keyUntil.IsZero() {
		return false
	}
	return roleUntil.After(keyUntil) && day(roleUntil) != day(keyUntil)
}

// project is a project the person may choose.
type project struct {
	ID, Name, Customer, CustomerName string
	Allowed                          bool
	// ExistingRoles holds the current login role term for each audience's
	// service account when already present in the project (best-effort preview).
	ExistingRoles map[Audience]existingRole
}

// session is one evo login: its secrets, what the person chose and what it
// made, for the rollback.
type session struct {
	// intentDone ends the intent of the key (№ 37) with the line of its
	// outcome in the journal of changes (D43); nil without one.
	intentDone func(out history.Outcome, keep bool)
	// undoLeft: the rollback could not remove what this login made.
	undoLeft bool
	// keyUnknown: the issue of the key failed with an outcome the cloud
	// did not say (intent.OutcomeUnknown) — the key may be in the cloud
	// with no id evo knows, so its intent stays (FB180-3).
	keyUnknown bool
	cfg        Config
	choice     Choice
	store      Store
	// until is the end of the wait, which the consent page names.
	until time.Time
	// previewNow is the clock reading used when rendering the consent page so
	// grant can detect calendar-day rollovers or role state changes since preview.
	previewNow time.Time
	// lock is the one login of this computer, while this one runs.
	lock *loginLock

	// consent is the token of the consent page (R-47): made with the page,
	// never printed; /grant and /cancel take it with the state.
	state, nonce, verifier, redirect, consent string
	disc                                      Discovery
	human                                     string // the person's access token, in memory only
	who                                       person
	projects                                  []project
	unchecked                                 string          // why the right is not confirmed (U-9, R-49)
	catalog                                   map[string]bool // the IAM catalog of actions, read after a false
	catalogUnread                             string          // why the catalog could not be read, once
	roleIDs                                   map[string]string
	admin                                     *iamadmin.Client

	made []undo // what this login created, oldest first

	tellMu      sync.Mutex
	agentWarned bool // the warning of a key for an agent is said once
}

// undo deletes one thing this login made.
type undo struct {
	what string
	do   func(context.Context) error
}

// humanToken is the person's access token as a token provider of
// iamadmin.
type humanToken string

func (t humanToken) Token(context.Context) (auth.Token, error) {
	return auth.Token{Value: string(t), ExpiresAt: time.Now().Add(time.Hour)}, nil
}

// exchange trades the code for the person's tokens and checks the ID
// token (steps 6–7).
func (s *session) exchange(ctx context.Context, code string) error {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {s.redirect},
		"client_id": {auth.LoginClientID}, "code_verifier": {s.verifier}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.disc.TokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return at(stepToken, err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.cfg.HTTP.Do(req)
	if err != nil {
		return at(stepToken, clierrors.Wrap(clierrors.CodeAPIUnreachable,
			eOIDCUnreachable(),
			clierrors.NetworkHint(err, eRetry()), err))
	}
	defer resp.Body.Close()
	var tok struct {
		AccessToken string `json:"access_token"`
		IDToken     string `json:"id_token"`
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode != http.StatusOK || json.Unmarshal(body, &tok) != nil || tok.AccessToken == "" || tok.IDToken == "" {
		return at(stepToken, withStatus(clierrors.New(clierrors.CodeAuthFailed, eSession(resp.StatusCode), eRetry()), resp.StatusCode))
	}
	who, err := s.cfg.verifyIDToken(ctx, s.disc.JWKSURI, tok.IDToken, s.cfg.Issuer, s.nonce, s.cfg.Now())
	if err != nil {
		return at(stepIDToken, err)
	}
	clierrors.RegisterProcessSecret(tok.AccessToken)
	clierrors.RegisterProcessSecret(tok.IDToken)
	s.human, s.who = tok.AccessToken, who
	s.admin = iamadmin.New(humanToken(s.human), s.cfg.AdminBase)
	return nil
}

// prepare reads the organizations and projects of the person and whether
// each lets them make the account and grant the role (steps 8–10).
func (s *session) prepare(ctx context.Context) error {
	customers, err := s.orgList(ctx, "/v3/customers", nil, "customers")
	if err != nil {
		return at(stepCustomers, err)
	}
	for _, c := range customers {
		ps, err := s.orgList(ctx, "/v3/projects", url.Values{"customer_ids": {str(c, "id")}}, "projects")
		if err != nil {
			return at(stepProjects, err)
		}
		for _, p := range ps {
			if str(p, "status") == "deleted" {
				continue
			}
			s.projects = append(s.projects, project{ID: str(p, "id"), Name: str(p, "name"),
				Customer: str(c, "id"), CustomerName: str(c, "name")})
		}
	}
	if s.choice.Project != "" {
		s.projects = slices.DeleteFunc(s.projects, func(p project) bool {
			return p.ID != s.choice.Project && p.Name != s.choice.Project
		})
	}
	if len(s.projects) == 0 {
		hint := eNoProjectHint()
		if s.choice.Project != "" {
			hint = eNoProjectHintFlag()
		}
		return at(stepProjects, clierrors.New(clierrors.CodeUsage, eNoProject(s.choice.Project, s.who.Login), hint))
	}
	var checks []iamadmin.Check
	for _, p := range s.projects {
		checks = append(checks, iamadmin.Check{Action: auth.LoginActionCreateAccount, ResourceID: p.ID},
			iamadmin.Check{Action: auth.LoginActionGrantRole, ResourceID: p.ID})
	}
	got, err := s.admin.BulkEvaluate(ctx, checks)
	if err != nil {
		// U-9: only an explicit «denied» refuses before a write; the
		// first write gives the platform's answer otherwise.
		if err := s.uncheck(err); err != nil {
			return at(stepBulk, err)
		}
		got = make([]bool, len(checks))
		for i := range got {
			got[i] = true
		}
	}
	for i, ok := range got {
		if !ok && !s.deniedForReal(ctx, checks[i].Action) {
			got[i] = true
		}
	}
	anyAllowed := false
	for i := range s.projects {
		s.projects[i].Allowed = got[2*i] && got[2*i+1]
		anyAllowed = anyAllowed || s.projects[i].Allowed
	}
	if !anyAllowed {
		return at(stepBulk, noRightIn(s.projects))
	}
	s.readExistingRoles(ctx)
	return nil
}

const (
	// maxPreviewRoleProjects bounds best-effort role lookups during prepare so
	// organizations with many projects do not stall the consent page.
	maxPreviewRoleProjects = 20
	// defaultPreviewRoleTimeout bounds all best-effort role preview lookups
	// together so a slow or failing IAM never stalls the consent page.
	defaultPreviewRoleTimeout = 3 * time.Second
)

// readExistingRoles looks up the existing login role of evo and evo-agent in
// allowed projects (read-only, best-effort, single-attempt, bounded by one
// short overall timeout) so the consent page can show when a shared role
// already outlasts the selected key validity or has an unparseable expiry that
// will be kept unchanged. Unchecked projects/audiences (timeout, 403, read
// error, or beyond maxPreviewRoleProjects) stay Checked=false so the consent
// page shows neutral wording rather than claiming the role ends with the key.
func (s *session) readExistingRoles(ctx context.Context) {
	if s.admin == nil {
		return
	}
	order := make([]int, 0, len(s.projects))
	pre := s.preselected()
	if pre >= 0 {
		order = append(order, pre)
	}
	for i, p := range s.projects {
		if p.Allowed && i != pre {
			order = append(order, i)
		}
	}
	if len(order) > maxPreviewRoleProjects {
		order = order[:maxPreviewRoleProjects]
	}
	if len(order) == 0 {
		return
	}
	timeout := s.cfg.PreviewRoleTimeout
	if timeout <= 0 {
		timeout = defaultPreviewRoleTimeout
	}
	previewCtx, cancel := context.WithTimeout(httpretry.NoStatusRetries(httpretry.Once(ctx)), timeout)
	defer cancel()

	audiences := [2]Audience{ForMe, ForAgent}
	if s.choice.For == ForAgent {
		audiences = [2]Audience{ForAgent, ForMe}
	}
	for _, idx := range order {
		if previewCtx.Err() != nil {
			return
		}
		p := &s.projects[idx]
		for _, aud := range audiences {
			if previewCtx.Err() != nil {
				return
			}
			sas, err := s.admin.ServiceAccounts(previewCtx, p.ID, aud.account())
			if err != nil {
				if stopRolePreview(previewCtx, err) {
					return
				}
				if iamadmin.StatusOf(err) == http.StatusForbidden {
					break
				}
				continue
			}
			if len(sas) == 0 {
				setExistingRole(p, aud, existingRole{Checked: true})
				continue
			}
			perms, err := s.admin.RolePermissions(previewCtx, p.ID, sas[0].ID, auth.LoginRoleName)
			if err != nil {
				if stopRolePreview(previewCtx, err) {
					return
				}
				if iamadmin.StatusOf(err) == http.StatusForbidden {
					break
				}
				continue
			}
			matched, _, err := s.matchingRolePermissions(previewCtx, *p, perms)
			if err != nil {
				var unconf roleIdentityUnconfirmedError
				if errors.As(err, &unconf) {
					continue
				}
				if stopRolePreview(previewCtx, err) {
					return
				}
				if iamadmin.StatusOf(err) == http.StatusForbidden {
					break
				}
				continue
			}
			st := inspectRolePermissions(matched)
			switch {
			case !st.Found:
				setExistingRole(p, aud, existingRole{Checked: true})
			case st.Unbounded:
				setExistingRole(p, aud, existingRole{Checked: true, Unbounded: true})
			case st.Unparseable:
				setExistingRole(p, aud, existingRole{Checked: true, Unparseable: true})
			default:
				er := existingRole{Checked: true, ExpiresAt: st.Latest}
				now := s.cfg.Now()
				if len(Terms) > 0 && st.Latest.Before(keyTermUntil(now, Terms[len(Terms)-1])) {
					keys, kerr := s.admin.AccessKeys(previewCtx, sas[0].ID)
					if kerr == nil {
						var prev *Previous
						if s.store != nil {
							prev = s.store.Previous(aud)
						}
						er.OtherActiveKeys = hasOtherActiveKeys(keys, sas[0].ID, prev, now)
					} else {
						er.AccessKeysUnknown = true
						setExistingRole(p, aud, er)
						if stopRolePreview(previewCtx, kerr) {
							return
						}
						continue
					}
				}
				setExistingRole(p, aud, er)
			}
		}
	}
}

type rolePermState struct {
	Found       bool
	Unbounded   bool
	Unparseable bool
	Latest      time.Time
	LatestPerm  iamadmin.Permission
}

func (s *session) productRoleID(ctx context.Context, customerID string) (string, error) {
	if customerID == "" {
		return "", nil
	}
	if id, ok := s.roleIDs[customerID]; ok {
		return id, nil
	}
	id, err := s.admin.RoleID(ctx, customerID, auth.LoginRoleName)
	if err != nil {
		return "", err
	}
	if s.roleIDs == nil {
		s.roleIDs = map[string]string{}
	}
	s.roleIDs[customerID] = id
	return id, nil
}

type roleIdentityUnconfirmedError struct{}

func (roleIdentityUnconfirmedError) Error() string {
	return eRoleIdentityUnconfirmed(auth.LoginRoleDisplayName)
}

// matchingRolePermissions filters perms to enabled assignments of the product
// login role. Every active assignment must carry a non-empty primaryRoleId so
// a same-named custom role can never be mistaken for the product role in either
// preview or grant; when any active row lacks primaryRoleId, it refuses before
// any write.
func (s *session) matchingRolePermissions(ctx context.Context, p project, perms []iamadmin.Permission) ([]iamadmin.Permission, string, error) {
	active := activePermissions(perms)
	if len(active) == 0 {
		return nil, "", nil
	}
	for _, perm := range active {
		if strings.TrimSpace(perm.RoleID) == "" {
			return nil, "", clierrors.Wrap(clierrors.CodeAPIError,
				eRoleIdentityUnconfirmed(auth.LoginRoleDisplayName),
				eRoleIdentityUnconfirmedHint(),
				roleIdentityUnconfirmedError{})
		}
	}
	if p.Customer == "" {
		return nil, "", errors.New(eCustomerIDRequired(auth.LoginRoleName))
	}
	productID, err := s.productRoleID(ctx, p.Customer)
	if err != nil {
		return nil, "", err
	}
	if strings.TrimSpace(productID) == "" {
		return nil, "", clierrors.Wrap(clierrors.CodeAPIError,
			eRoleIdentityUnconfirmed(auth.LoginRoleDisplayName),
			eRoleIdentityUnconfirmedHint(),
			roleIdentityUnconfirmedError{})
	}
	matched := make([]iamadmin.Permission, 0, len(active))
	for _, perm := range active {
		if perm.RoleID == productID {
			matched = append(matched, perm)
		}
	}
	return matched, productID, nil
}

// inspectRolePermissions summarizes active assignments of the product login
// role with one shared precedence rule for both preview and grant:
// unbounded > unparseable > latest valid RFC3339 expiry.
func inspectRolePermissions(active []iamadmin.Permission) rolePermState {
	var st rolePermState
	for _, perm := range active {
		st.Found = true
		if perm.ExpiresAt == "" {
			st.Unbounded = true
			return st
		}
		have, perr := time.Parse(time.RFC3339, perm.ExpiresAt)
		if perr != nil {
			st.Unparseable = true
			continue
		}
		if st.Latest.IsZero() || have.After(st.Latest) {
			st.Latest = have
			st.LatestPerm = perm
		}
	}
	return st
}

// activePermissions keeps only enabled role permissions, matching whoami:
// disabled permissions (enabled: false) do not grant access and must not be
// treated as an active or unbounded role.
func activePermissions(perms []iamadmin.Permission) []iamadmin.Permission {
	var out []iamadmin.Permission
	for _, p := range perms {
		if p.Enabled {
			out = append(out, p)
		}
	}
	return out
}

func setExistingRole(p *project, aud Audience, er existingRole) {
	if p.ExistingRoles == nil {
		p.ExistingRoles = map[Audience]existingRole{}
	}
	p.ExistingRoles[aud] = er
}

// stopRolePreview reports whether a preview lookup error indicates a deadline,
// transport, auth, rate-limit, or server failure where further preview calls
// would only stall the consent page.
func stopRolePreview(ctx context.Context, err error) bool {
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return true
	}
	status := iamadmin.StatusOf(err)
	return status == 0 || status == http.StatusUnauthorized || status == http.StatusTooManyRequests || status >= http.StatusInternalServerError
}

// uncheck takes an error of evaluate as no answer, not a refusal («Риск»,
// U-9): the names of the actions are a hypothesis until the probe, and a
// wrong one must not refuse everyone. The terminal and the page say the
// right is not checked. An interruption stays one.
func (s *session) uncheck(err error) error {
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	s.uncheckFor(tEvaluateFailed(oneLine(err.Error())))
	return nil
}

// uncheckFor marks the right not confirmed by the platform, once, with
// what evaluate answered: the terminal and the page say it.
func (s *session) uncheckFor(reason string) {
	if s.unchecked == "" {
		s.unchecked = reason
		s.tell(tUnchecked())
	}
}

// deniedForReal reports whether evaluate's false for action is a «no
// right» («Риск», R-49): only when the IAM catalog names the action. An
// action the catalog lacks, or a catalog evo could not read, makes the
// false «not confirmed» (U-9): the first write answers. The catalog is
// read only after a false, once a login.
func (s *session) deniedForReal(ctx context.Context, action string) bool {
	if s.catalog == nil {
		// Read once a login, a failure too: an empty catalog marked unread.
		s.catalog = map[string]bool{}
		names, err := s.admin.Actions(ctx)
		if err != nil {
			s.catalogUnread = oneLine(err.Error())
		}
		for _, n := range names {
			s.catalog[n] = true
		}
	}
	if s.catalogUnread != "" {
		s.uncheckFor(tCatalogUnread(action, s.catalogUnread))
		return false
	}
	if !s.catalog[action] {
		s.uncheckFor(tActionUnknown(action))
		return false
	}
	return true
}

// preselected is the index of the project to offer checked: the
// preselected one, when it is listed and allowed; -1 otherwise.
func (s *session) preselected() int {
	for i, p := range s.projects {
		if s.choice.Preselect != "" && p.ID == s.choice.Preselect && p.Allowed {
			return i
		}
	}
	return -1
}

// preselectDenied reports whether the preselected project is listed but
// may not be chosen: the page says why it is not checked.
func (s *session) preselectDenied() bool {
	for _, p := range s.projects {
		if p.ID == s.choice.Preselect && !p.Allowed {
			return true
		}
	}
	return false
}

// tellPreselect names in the terminal the project the page offers checked
// and where it came from, or why it is not checked (R-48).
func (s *session) tellPreselect() {
	if s.choice.Preselect == "" {
		return
	}
	if i := s.preselected(); i >= 0 {
		s.tell(tPreselectTerminal(s.projects[i].Name, s.choice.PreselectFrom))
	} else if s.preselectDenied() {
		s.tell(projectNoRight(s.choice.PreselectEnv))
	}
}

// projectNoRight says why the preselected project is not checked, by
// where it came from.
func projectNoRight(env bool) string {
	if env {
		return tEnvProjectNoRight()
	}
	return tProfileProjectNoRight()
}

// accessKeysReadError marks a failed AccessKeys read before extending a shared
// role so generic write-403 translation in forbidden() preserves the specific
// explanation and hint while keeping the underlying HTTP status for at().
type accessKeysReadError struct {
	err error
}

func (e accessKeysReadError) Error() string { return e.err.Error() }
func (e accessKeysReadError) Unwrap() error { return e.err }

// forbidden is a 403 of the platform at a write as what it is, «no right
// in the project» (AUTH_FAILED, «Риск», R-49): the right evaluate did not
// confirm is refused here. A specialized pre-write AccessKeys read failure
// and any other error stay as they are.
func forbidden(err error, project string) error {
	var keysErr accessKeysReadError
	if errors.As(err, &keysErr) {
		return err
	}
	if iamadmin.StatusOf(err) != http.StatusForbidden {
		return err
	}
	return clierrors.Wrap(clierrors.CodeAuthFailed, eForbidden(project), eNoRightHint(), err)
}

// refused keeps a refusal of the platform other than 403, 409 and 429 in
// the platform's own words, with a hint that a retry alone meets it again
// (R-55: evo holds no limits of its own, IAM names them). The hint advises
// no delete: what evo did not make may be a cluster's (R-56).
//
// Every refusal of the platform at a write says first what Cloud.ru did not
// do, its own words follow in the same line («Риск», conclusion 35.3);
// «the same refusal» is said of a 4xx only, anything else may pass.
func refused(err error, what, hint string) error {
	var ce *clierrors.CLIError
	if err == nil || errors.As(err, &ce) || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return err
	}
	msg := what + ": " + err.Error()
	st := iamadmin.StatusOf(err)
	if st >= 400 && st < 500 && st != http.StatusForbidden && st != http.StatusConflict && st != http.StatusTooManyRequests {
		return clierrors.Wrap(clierrors.CodeAPIError, msg, hint, err)
	}
	code := clierrors.Reason(err)
	if !clierrors.IsCode(code) {
		code = clierrors.CodeAPIError
	}
	return clierrors.Wrap(code, msg, eRetry(), err)
}

// noRightIn is the refusal of a person with the right in none of their
// projects: the one project by its name, or how many there are.
func noRightIn(ps []project) error {
	if len(ps) == 1 {
		return noRight(ps[0].Name)
	}
	return clierrors.New(clierrors.CodeAuthFailed, eNoRightAny(len(ps)), eNoRightHint())
}

// noRight is the refusal of a person who may not make the access: AUTH_FAILED
// before any write (contract B-1, step 12).
func noRight(projectName string) error {
	return clierrors.New(clierrors.CodeAuthFailed, eNoRight(projectName), eNoRightHint())
}

// orgList reads every page of a list of the Organization API with the
// person's token, through pager like every list of evo, at most
// iamadmin.MaxPages pages: an empty page is the end of it
// (pager.AllUntilEmpty, IAM-10).
func (s *session) orgList(ctx context.Context, path string, q url.Values, key string) ([]map[string]any, error) {
	var out []map[string]any
	err := pager.AllUntilEmpty("organization: "+key, iamadmin.MaxPages, func(token string) (string, int, error) {
		pq := url.Values{}
		for k, v := range q {
			pq[k] = v
		}
		if token != "" {
			pq.Set("page_token", token)
		}
		u := strings.TrimRight(s.cfg.OrgBase, "/") + path
		if len(pq) > 0 {
			u += "?" + pq.Encode()
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
		if err != nil {
			return "", 0, err
		}
		req.Header.Set("Authorization", "Bearer "+s.human)
		resp, err := s.cfg.HTTP.Do(req)
		if err != nil {
			return "", 0, clierrors.Wrap(clierrors.CodeAPIUnreachable,
				eOrgUnreachable(),
				clierrors.NetworkHint(err, eRetry()), err)
		}
		defer resp.Body.Close()
		body, status, err := httpretry.ReadAPIResponse(req, resp, 4<<20)
		if err != nil {
			return "", 0, err
		}
		err = pager.PageStatus(status, body, token != "", func(status int, _ []byte) error {
			return withStatus(clierrors.New(clierrors.CodeAPIError, eOrgStatus(status, path), eRetry()), status)
		})
		if err != nil {
			return "", 0, err
		}
		items, next, err := pager.ObjectPage[map[string]any](body, key, "next_page_token")
		if err != nil {
			return "", 0, err
		}
		for _, item := range items {
			if strings.TrimSpace(str(item, "id")) == "" {
				return "", 0, pager.Incomplete(eOrgMissingID(key))
			}
		}
		out = append(out, items...)
		return next, len(items), nil
	})
	if err != nil {
		return nil, err
	}
	return out, nil
}

func str(m map[string]any, k string) string {
	s, _ := m[k].(string)
	return s
}

// plan is the access the person chose, with what is known of it before
// any write: the account there and its keys, the profile and its key.
type plan struct {
	p                   project
	aud                 Audience
	days                int
	term                time.Time
	saID                string // the account of that name, when there is one
	profile             string
	previous            *Previous
	previewChecked      bool
	previewPromisedKeep bool
	previewKeyUntil     time.Time
}

// planFor checks the chosen access before the question (axis 1 of the
// contract): the right asked again for this project, and the account by its
// name. No limit of accounts or keys is checked here: none is known — «10
// accounts» (#563) was refuted live (acceptance C2.1, 06.11: 20 and 18) —
// and IAM's refusal at the write is the answer, with what this login made
// undone (R-44).
func (s *session) planFor(ctx context.Context, p project, aud Audience, days int) (plan, error) {
	pl := plan{p: p, aud: aud, days: days, profile: s.store.Profile(aud), previous: s.store.Previous(aud),
		term: keyTermUntil(s.cfg.Now(), days)}
	if !s.previewNow.IsZero() {
		pl.previewKeyUntil = keyTermUntil(s.previewNow, days)
		if er, ok := p.ExistingRoles[aud]; ok && er.Checked {
			pl.previewChecked = true
			pl.previewPromisedKeep = er.Unbounded || er.Unparseable || roleLongerThanKey(er.ExpiresAt, false, pl.previewKeyUntil)
		}
		if day(pl.term) != day(pl.previewKeyUntil) {
			return pl, at(stepChoice, clierrors.New(clierrors.CodeUsage, eConsentPlanChanged(), eConsentPlanChangedHint()))
		}
	}
	// 12. Asked again for the chosen project, before any write.
	for _, a := range []string{auth.LoginActionCreateAccount, auth.LoginActionGrantRole} {
		ok, err := s.admin.Evaluate(ctx, iamadmin.Check{Action: a, ResourceID: p.ID})
		if err != nil {
			if err := s.uncheck(err); err != nil {
				return pl, at(stepEvaluate, err)
			}
			break
		}
		if !ok && s.deniedForReal(ctx, a) {
			return pl, at(stepEvaluate, noRight(p.Name))
		}
	}
	// 13. The account by its name: reused when there.
	sas, err := s.admin.ServiceAccounts(ctx, p.ID, aud.account())
	if err != nil {
		return pl, at(stepAccount, err)
	}
	if len(sas) > 0 {
		pl.saID = sas[0].ID
	} else if pl.previewPromisedKeep {
		return pl, at(stepPermission, clierrors.New(clierrors.CodeUsage, eConsentPlanChanged(), eConsentPlanChangedHint()))
	}
	return pl, nil
}

// grant makes the planned access (steps 14–19), the key last; a failure
// after a write undoes what this login made, newest first (R-44). say tells
// each step done, in the terminal; nil on the page.
func (s *session) grant(ctx context.Context, pl plan, say func(string)) (Result, error) {
	if say == nil {
		say = func(string) {}
	}
	res, err := s.make(ctx, pl, say)
	if err != nil && len(s.made) > 0 {
		err = s.rollback(ctx, err)
	}
	// Alive to here, the login knows what it left and says it: the
	// intent goes. Killed between the key and here, it stays (№ 37); so it
	// does when the answer to the key was lost (FB180-3): the key may be
	// there, and evo doctor and the next run name it — its line in the
	// journal is unknown. A login that failed undid what it made (R-44).
	if s.intentDone != nil {
		s.intentDone(loginOutcome(err, s.keyUnknown, s.undoLeft), s.keyUnknown)
		s.intentDone = nil
	}
	return res, err
}

// loginOutcome is the line of the journal of changes a login ends with:
// created; error — refused, and what it made undone (R-44); unknown when
// the key's answer was lost (FB180-3) or the undo left what it could not
// remove — the account or the key may be in the cloud.
func loginOutcome(err error, keyUnknown, undoLeft bool) history.Outcome {
	switch {
	case keyUnknown || (err != nil && undoLeft):
		return history.Outcome{Result: history.Unknown, Reason: clierrors.Reason(err)}
	case err != nil:
		return history.Outcome{Result: history.Error, Reason: clierrors.Reason(err)}
	}
	return history.Outcome{Result: history.Created}
}

func (s *session) make(ctx context.Context, pl plan, say func(string)) (Result, error) {
	if pl.aud == ForAgent {
		s.warnAgent(pl.term)
	}
	aud, p := pl.aud, pl.p
	res := Result{Profile: pl.profile, ProjectID: p.ID, ProjectName: p.Name, CustomerName: p.CustomerName,
		Account: aud.account(), For: aud, Role: auth.LoginRoleName}
	now := s.cfg.Now()
	desc := fmt.Sprintf("evo login, %s, %s", s.who.Login, now.UTC().Format("2006-01-02"))

	// The intent, before the first write: a login killed after its key and
	// before the profile leaves a key no profile holds, and the next run
	// names it, as a cut paid create (R-59; findings ledger 1.8, № 37). Not
	// written, it is a local error, nothing sent (intent.Begin).
	if dir := s.cfg.IntentDir; dir != "" {
		done, err := intent.Begin(dir, intent.Intent{Tool: "login", Name: aud.account(), ProjectID: p.ID,
			Surface: "cli", PID: os.Getpid(), StartedAt: now, Note: tKilledLogin(aud.account(), p.Name, now)})
		if err != nil {
			return res, at(stepAccount, err)
		}
		s.intentDone = done
	}

	// 14. The account: the planned one, or created; a 409 is another
	// login's: list again and reuse.
	sa := pl.saID
	res.AccountReused = sa != ""
	if sa == "" {
		a, err := s.admin.CreateServiceAccount(ctx, p.ID, aud.account(), desc)
		switch {
		case err == nil:
			sa = a.ID
			s.made = append(s.made, undo{tUndoAccount(aud.account()),
				func(ctx context.Context) error { return ignoreNotFound(s.admin.DeleteServiceAccount(ctx, a.ID)) }})
		case iamadmin.StatusOf(err) == http.StatusConflict:
			again, lerr := s.admin.ServiceAccounts(ctx, p.ID, aud.account())
			if lerr != nil || len(again) == 0 {
				return res, at(stepAccount, err)
			}
			sa, res.AccountReused = again[0].ID, true
		default:
			return res, at(stepAccount, refused(forbidden(err, p.Name), eNotCreatedAccount(), eAccountRefusedHint()))
		}
	}
	say(tStepAccount(aud.account(), res.AccountReused))

	// 15. The role until the key's term: a shorter one is moved forward,
	// a longer one kept, none created.
	roleTerm, roleUnbounded, roleKept, err := s.roleFor(ctx, pl, sa)
	if err != nil {
		return res, at(stepPermission, refused(forbidden(err, p.Name), eNotGrantedRole(), eRoleRefusedHint()))
	}
	res.RoleExpiresAt, res.RoleUnbounded, res.RoleKept = roleTerm, roleUnbounded, roleKept
	say(tStepRole(roleTerm, roleUnbounded, roleKept))

	// 16. The key, last.
	key, err := s.admin.CreateAccessKey(ctx, sa, desc, time.Duration(pl.days)*24*time.Hour)
	if err != nil {
		refusal := refused(forbidden(err, p.Name), eNotIssuedKey(), eKeyRefusedHint(aud.account()))
		if intent.OutcomeUnknown(clierrors.Reason(refusal), iamadmin.StatusOf(err)) {
			s.keyUnknown = true
			return res, at(stepKey, keyOutcomeUnknown(refusal, err, aud.account(), now))
		}
		return res, at(stepKey, refusal)
	}
	s.made = append(s.made, undo{tUndoKey(),
		func(ctx context.Context) error { return ignoreNotFound(s.admin.DeleteAccessKey(ctx, sa, key.ID)) }})
	res.KeyID = key.KeyID
	res.KeyExpiresAt = pl.term
	if t, err := time.Parse(time.RFC3339, key.ExpiredAt); err == nil {
		res.KeyExpiresAt = t
	}
	say(tStepKey())

	// 17. The key works, by the exchange of every later command.
	if err := s.checkKey(ctx, key); err != nil {
		return res, at(stepKeyCheck, err)
	}
	say(tStepKeyCheck())

	// 18. The profile, at once (R-44); then the previous key goes.
	if err := s.store.Save(aud, Saved{KeyID: key.KeyID, Secret: key.Secret, ProjectID: p.ID, CustomerID: p.Customer,
		ServiceAccountID: sa, ServiceAccountName: aud.account(), AccessKeyID: key.ID, Role: auth.LoginRoleName, Login: s.who.Login,
		KeyExpiresAt: res.KeyExpiresAt, LoginAt: now}); err != nil {
		return res, at(stepProfile, err)
	}
	s.made = nil // kept: nothing to undo now
	if prev := pl.previous; prev != nil && prev.AccessKeyID != "" && prev.AccessKeyID != key.ID {
		if err := s.admin.DeleteAccessKey(ctx, prev.ServiceAccountID, prev.AccessKeyID); err != nil && iamadmin.StatusOf(err) != http.StatusNotFound {
			res.PreviousNote = eKeyLeft(config.MaskKeyID(prev.KeyID), err)
		} else {
			res.RevokedKeyID = prev.KeyID
		}
	}
	return res, nil
}

type keySnapshot struct {
	ids    map[string]bool
	keyIDs map[string]bool
}

func snapshotKeys(keys []iamadmin.AccessKey) keySnapshot {
	snap := keySnapshot{
		ids:    make(map[string]bool, len(keys)),
		keyIDs: make(map[string]bool, len(keys)),
	}
	for _, k := range keys {
		if k.ID != "" {
			snap.ids[k.ID] = true
		}
		if k.KeyID != "" {
			snap.keyIDs[k.KeyID] = true
		}
	}
	return snap
}

func isKeyActive(k iamadmin.AccessKey, now time.Time) bool {
	if strings.TrimSpace(k.ExpiredAt) == "" {
		return true
	}
	exp, err := time.Parse(time.RFC3339, k.ExpiredAt)
	if err != nil {
		return true
	}
	return exp.After(now)
}

func isOwnPreviousKey(k iamadmin.AccessKey, sa string, prev *Previous) bool {
	if prev == nil {
		return false
	}
	if prev.ServiceAccountID != "" && sa != "" && prev.ServiceAccountID != sa {
		return false
	}
	if prev.AccessKeyID != "" && k.ID != "" && k.ID == prev.AccessKeyID {
		return true
	}
	if prev.KeyID != "" && k.KeyID != "" && k.KeyID == prev.KeyID {
		return true
	}
	return false
}

func hasOtherActiveKeys(keys []iamadmin.AccessKey, sa string, prev *Previous, now time.Time) bool {
	for _, k := range keys {
		if isOwnPreviousKey(k, sa, prev) {
			continue
		}
		if isKeyActive(k, now) {
			return true
		}
	}
	return false
}

func hasNewActiveKey(after []iamadmin.AccessKey, before keySnapshot, now time.Time) bool {
	for _, k := range after {
		if !isKeyActive(k, now) {
			continue
		}
		known := (k.ID != "" && before.ids[k.ID]) || (k.KeyID != "" && before.keyIDs[k.KeyID])
		if !known {
			return true
		}
	}
	return false
}

// undoSkippedError reports that rollback intentionally kept a change in place
// (for example, another active key or newer role update appeared) instead of
// reverting it, so rollback diagnostics never claim it was undone.
type undoSkippedError struct {
	what string
}

func (e undoSkippedError) Error() string { return e.what }

// undoUncheckedError reports that rollback could not verify the current IAM
// state before reverting a shared role extension, so no reverting write was
// sent and the operator must check the state manually.
type undoUncheckedError struct {
	what string
}

func (e undoUncheckedError) Error() string { return e.what }

// undoRestoreFailedError reports that rollback attempted to restore an
// existing role's previous expiry after verification passed, but IAM did not
// confirm the reverting write. The existing role must never be lumped into
// manual deletion cleanup.
type undoRestoreFailedError struct {
	what string
}

func (e undoRestoreFailedError) Error() string { return e.what }

// ignoreNotFound treats HTTP 404 as idempotent success for explicit rollback
// delete operations (service account, permission, access key), never for
// verification reads.
func ignoreNotFound(err error) error {
	if iamadmin.StatusOf(err) == http.StatusNotFound {
		return nil
	}
	return err
}

// roleFor grants the account the login role until pl.term: a shorter active
// permission is moved forward only when no other active access keys share the
// account, while a longer, unbounded, or unparseable active permission is left
// unchanged so existing access is never shortened. It returns the role's actual
// term (zero when unbounded or unparseable), whether it is unbounded, and
// whether the existing permission was left unchanged (no write sent to IAM).
func (s *session) roleFor(ctx context.Context, pl plan, sa string) (time.Time, bool, bool, error) {
	p, term := pl.p, pl.term
	perms, err := s.admin.RolePermissions(ctx, p.ID, sa, auth.LoginRoleName)
	if err != nil {
		return term, false, false, err
	}
	matched, productID, err := s.matchingRolePermissions(ctx, p, perms)
	if err != nil {
		return term, false, false, err
	}
	if st := inspectRolePermissions(matched); st.Found {
		if st.Unbounded {
			// Unbounded: kept, and named so, not by the key's term.
			return time.Time{}, true, true, nil
		}
		if st.Unparseable {
			// An active permission with a non-empty unparseable expiry could
			// outlast term (e.g., RFC1123 date); never overwrite or shorten it.
			return time.Time{}, false, true, nil
		}
		if !st.Latest.IsZero() && st.Latest.Before(term) {
			if pl.previewPromisedKeep {
				return term, false, false, clierrors.New(clierrors.CodeUsage, eConsentPlanChanged(), eConsentPlanChangedHint())
			}
			keys, kerr := s.admin.AccessKeys(ctx, sa)
			if kerr != nil {
				return term, false, false, clierrors.Wrap(clierrors.CodeAPIError,
					eSharedRoleKeysCheckFailed(auth.LoginRoleDisplayName, pl.aud.account(), kerr),
					eSharedRoleExtendHint(st.Latest), accessKeysReadError{err: kerr})
			}
			if hasOtherActiveKeys(keys, sa, pl.previous, s.cfg.Now()) {
				return term, false, false, clierrors.New(clierrors.CodeUsage,
					eSharedRoleOtherKeys(auth.LoginRoleDisplayName, pl.aud.account()),
					eSharedRoleExtendHint(st.Latest))
			}
			beforeKeys := snapshotKeys(keys)
			if err := s.admin.ExtendPermission(ctx, st.LatestPerm.ID, term); err != nil {
				return term, false, false, err
			}
			// A later refusal moves the term back only when IAM still holds
			// the expiry written by this sign-in and no new active key appeared.
			permID, previous := st.LatestPerm.ID, st.Latest
			s.made = append(s.made, undo{tUndoRoleTerm(),
				func(ctx context.Context) error {
					return s.undoRoleExtension(ctx, p, sa, permID, term, previous, beforeKeys)
				}})
			return term, false, false, nil
		}
		return st.Latest, false, true, nil
	}
	if pl.previewPromisedKeep {
		return term, false, false, clierrors.New(clierrors.CodeUsage, eConsentPlanChanged(), eConsentPlanChangedHint())
	}
	g := iamadmin.Grant{SubjectID: sa, ResourceID: p.ID, RoleName: auth.LoginRoleName, ExpiresAt: term}
	if productID != "" {
		g.RoleName, g.RoleID = "", productID
	}
	perm, err := s.admin.CreatePermission(ctx, g)
	if g.RoleID == "" && iamadmin.StatusOf(err) == http.StatusBadRequest {
		// A custom role of the same name: the product role by its id.
		id, rerr := s.productRoleID(ctx, p.Customer)
		if rerr != nil {
			return term, false, false, err
		}
		g.RoleName, g.RoleID = "", id
		perm, err = s.admin.CreatePermission(ctx, g)
	}
	if err != nil {
		return term, false, false, err
	}
	s.made = append(s.made, undo{tUndoRole(),
		func(ctx context.Context) error { return ignoreNotFound(s.admin.DeletePermission(ctx, perm.ID)) }})
	return term, false, false, nil
}

// undoRoleExtension reverts a permission extension back to previous only when
// IAM still holds the exact expiry written by this sign-in and no new active
// access key appeared on the service account after the extension. If another
// sign-in updated the role or issued a key reusing the extended role, rollback
// leaves the role intact and reports it as kept rather than undone.
func (s *session) undoRoleExtension(ctx context.Context, p project, sa, permID string, written, previous time.Time, beforeKeys keySnapshot) error {
	perms, err := s.admin.RolePermissions(ctx, p.ID, sa, auth.LoginRoleName)
	if err != nil {
		return undoUncheckedError{what: tUndoRoleTermUnchecked()}
	}
	var target *iamadmin.Permission
	for i := range perms {
		if perms[i].ID == permID {
			target = &perms[i]
			break
		}
	}
	if target == nil || !target.Enabled || target.ExpiresAt == "" {
		return undoSkippedError{what: tUndoRoleTermKept()}
	}
	cur, perr := time.Parse(time.RFC3339, target.ExpiresAt)
	if perr != nil || !cur.Equal(written) {
		return undoSkippedError{what: tUndoRoleTermKept()}
	}
	afterKeys, kerr := s.admin.AccessKeys(ctx, sa)
	if kerr != nil {
		return undoUncheckedError{what: tUndoRoleTermUnchecked()}
	}
	if hasNewActiveKey(afterKeys, beforeKeys, s.cfg.Now()) {
		return undoSkippedError{what: tUndoRoleTermKept()}
	}
	if err := s.admin.ExtendPermission(ctx, permID, previous); err != nil {
		return undoRestoreFailedError{what: tUndoRoleTermNotRestored()}
	}
	return nil
}

// checkKey exchanges the new key for a token as every later command will.
func (s *session) checkKey(ctx context.Context, key iamadmin.NewKey) error {
	clierrors.RegisterProcessSecret(key.Secret)
	body, _ := json.Marshal(map[string]string{"keyId": key.KeyID, "secret": key.Secret})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.KeyToken, strings.NewReader(string(body)))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := s.cfg.HTTP.Do(req)
	if err == nil {
		resp.Body.Close()
	}
	if err != nil || resp.StatusCode != http.StatusOK {
		status := 0
		if resp != nil {
			status = resp.StatusCode
		}
		return withStatus(clierrors.New(clierrors.CodeAuthFailed, eKeyCheck(status), eIDTokenHint()), status)
	}
	return nil
}

// rollback deletes what this login made, newest first, with the person's
// token. What it could not delete is named, with the way: the console. The
// cause's step and status stay in the details.
// keyOutcomeUnknown is the error of a key whose issue has no known
// outcome: its reason stays the one of refusal, its words say the key may
// be in the cloud, not that none was issued, and where to look (FB180-3).
func keyOutcomeUnknown(refusal, err error, account string, at time.Time) error {
	code := clierrors.Reason(refusal)
	if !clierrors.IsCode(code) {
		code = clierrors.CodeAPIError
	}
	return clierrors.Wrap(code, eKeyOutcomeUnknown(err.Error()), eKeyOutcomeUnknownHint(account, at), refusal)
}

func (s *session) rollback(ctx context.Context, cause error) error {
	// The rollback runs even when the login's context is done.
	ctx = context.WithoutCancel(ctx)
	made := make([]string, 0, len(s.made))
	undone, left, kept, unverified, unrestored, cleanup := []string{}, []string{}, []string{}, []string{}, []string{}, []string{}
	failed := 0
	for i := len(s.made) - 1; i >= 0; i-- {
		made = append(made, s.made[i].what)
		err := s.made[i].do(ctx)
		var skip undoSkippedError
		var uncheck undoUncheckedError
		var restoreErr undoRestoreFailedError
		switch {
		case err == nil:
			undone = append(undone, s.made[i].what)
		case errors.As(err, &skip):
			left = append(left, skip.what)
			kept = append(kept, skip.what)
		case errors.As(err, &uncheck):
			left = append(left, uncheck.what)
			unverified = append(unverified, uncheck.what)
			failed++
		case errors.As(err, &restoreErr):
			left = append(left, restoreErr.what)
			unrestored = append(unrestored, restoreErr.what)
			failed++
		default:
			left = append(left, s.made[i].what)
			cleanup = append(cleanup, s.made[i].what)
			failed++
		}
	}
	s.made = nil
	s.undoLeft = failed > 0
	slices.Reverse(made)
	if s.keyUnknown {
		left = append(left, tKeyMaybeLeft())
		cleanup = append(cleanup, tKeyMaybeLeft())
	}
	code := clierrors.Reason(cause)
	if len(left) > 0 || !clierrors.IsCode(code) {
		code = clierrors.CodeAPIError
	}
	var why string
	next := eRetry()
	details := map[string]any{"created": made, "undone": undone, "left": left}
	if len(kept) > 0 {
		details["kept"] = kept
	}
	if len(unverified) > 0 {
		details["unverified"] = unverified
	}
	if len(unrestored) > 0 {
		details["unrestored"] = unrestored
	}
	if len(cleanup) > 0 && (len(kept) > 0 || len(unverified) > 0 || len(unrestored) > 0) {
		details["cleanup"] = cleanup
	}
	var ce *clierrors.CLIError
	if errors.As(cause, &ce) {
		why = ce.Message
		if ce.Hint != "" {
			next = ce.Hint
		}
		for k, v := range ce.Details {
			details[k] = v
		}
	} else {
		why = cause.Error()
	}
	var hint string
	switch {
	case s.keyUnknown:
		// The key is no record of this rollback: which one to check, and
		// not another, is the cause's hint.
		hint = next
		if len(kept) > 0 || len(unverified) > 0 || len(unrestored) > 0 {
			hint = next + " " + eNotCompleteHint(true, "", nil, unverified, unrestored, kept)
		}
	case len(left) > 0:
		hint = rollbackHint(cleanup, unverified, unrestored, kept, next)
	default:
		hint = eNotCompleteHint(false, next)
	}
	out := clierrors.Wrap(code, eNotComplete(why, made, undone, left), hint, cause)
	out.Details = details
	return out
}
