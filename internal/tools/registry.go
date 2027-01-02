// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package tools is the registry of evo operations: name, group,
// description, JSON schema of the arguments, handler, and whether the
// operation changes anything in the cloud.
//
// The registry does not know about the MCP transports (stdio, HTTP); how a
// tool is presented in the CLI (its command, positional arguments, flags,
// table: CLISpec) is part of the tool's description, like its schema. The
// MCP server (internal/mcp) and the CLI ('evo tools …' and the command
// trees built from CLISpec) are two clients of the same handlers: arguments
// come in as map[string]any, the result goes out as a JSON string plus an
// isError flag.
//
// Handlers never write to stdout: engine output is redirected to in-memory
// buffers, because for MCP stdout is the protocol channel.
package tools

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	"github.com/shatim-ops/evo-cli/internal/engine"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/httpretry"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/intent"
	"github.com/shatim-ops/evo-cli/internal/mk8s"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// EngineFactory builds an *engine.Engine from a set of config overrides.
// Overrides use the same field names as config flags (e.g. "ComposeFile",
// "Region", "ProjectID"), and WarningsShown. A nil or empty map yields the
// default config.
type EngineFactory func(overrides map[string]any) (*engine.Engine, error)

// WarningsShown (true) is the override of a tool whose answer shows the
// configuration's warnings (Config.Warnings: doctor's checks): the factory
// does not print them as well. It is no config field.
const WarningsShown = "WarningsShown"

// Handler executes a single tool call. It returns the textual (JSON) result
// and a flag telling whether the result is a tool-level error.
type Handler func(ctx context.Context, args map[string]any) (text string, isError bool)

// toolHandler is the name the handler files use.
type toolHandler = Handler

// Tool is one registry entry.
type Tool struct {
	Title       string         `json:"title,omitempty"`
	Name        string         `json:"name"`
	Group       string         `json:"group"`
	Mutating    bool           `json:"mutating"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
	// ShortRU, DescriptionRU and ArgDescriptionsRU describe the tool and
	// its arguments in Russian, for the CLI (toolsRU): ShortRU is the
	// summary, DescriptionRU the rest. Description and the schema stay the
	// English text MCP sends.
	ShortRU           string            `json:"-"`
	DescriptionRU     string            `json:"-"`
	ArgDescriptionsRU map[string]string `json:"-"`
	// UntrustedOutput: the answer carries what a workload or a stored
	// object wrote (logs, kubectl output, S3 objects), which the agent must
	// not take for instructions (Decl.Untrusted).
	UntrustedOutput bool `json:"-"`
	// CLI is the tool's command in the CLI (cliSpecs).
	CLI CLISpec `json:"-"`
	// Decl belongs to this tool. Only built-ins default to the decls table.
	Decl    Decl    `json:"-"`
	Handler Handler `json:"-"`
}

// OpWaitMaxSeconds is the longest wait_seconds the *_operation tools honour.
const OpWaitMaxSeconds = opWaitMaxSeconds

// Registry holds every tool and its handler. Handlers build an engine per
// call through the factory, so each call sees the current config, profile
// and working directory.
type Registry struct {
	newEngine EngineFactory
	tools     []Tool
	byName    map[string]int
	handlers  map[string]toolHandler
	// unchecked are the handlers under the check of the arguments
	// (checkedArgs): Wrap wraps them, so the check stays the first layer of
	// every call whatever a transport adds (G13-1).
	unchecked map[string]Handler

	// served reports whether the server serves the tool named (evo mcp
	// --toolsets, --read-only); nil: every tool. agent_skill marks by it
	// the tools of a card that are not on the server (SetServed).
	served func(name string) bool

	// jobLocks serialize the stack tools per job_id (see lockJob).
	jobMu    sync.Mutex
	jobLocks map[string]*sync.Mutex

	// previewSigs binds a confirmed call to the dynamic names (generated VM
	// or floating IP names) shown in the last preview for the same client/session
	// and scope, bounded by TTL and max entries. previewStale remembers keys
	// whose entries expired or were evicted so a stale confirmation is not
	// silently accepted without re-checking the preview.
	previewMu          sync.Mutex
	previewSigs        map[string]previewSigEntry
	previewTokens      map[string]previewTokenEntry
	previewStale       map[string]struct{}
	previewStaleAll    bool
	destroyLostBlocked map[string]destroyLostBlockedEntry
	// previewTTL overrides defaultPreviewSigTTL when positive (used in tests).
	previewTTL time.Duration
	// previewMax overrides defaultPreviewSigMax when positive (used in tests).
	previewMax int

	// standaloneDeleteMu serializes standalone vpc_route_delete receipt checks
	// and tracks in-flight standalone deletes so concurrent repeats do not send
	// a second DELETE before the first completes.
	standaloneDeleteMu  sync.Mutex
	standaloneDeleteSeq uint64
	standaloneDeletes   map[string]standaloneInFlight

	// readOnly: SetReadOnly was called; stack_status advances no stack,
	// deploy_plan writes no deploy key and no plan.
	readOnly bool
	// projectBound: SetProjectBound was called; a read that names no
	// project reads the configuration's project, not the agreement or the
	// organization, and a resource named by id must be of an allowed
	// project (boundToProjects).
	projectBound bool
	projects     projectscope.Policy
	retries      retryDecisions
	previews     previewBindings
	// ops are the operations this bound registry started (kindOperation).
	ops operationSet
	// callBudget: SetCallBudget; 0 — a call waits as long as its work
	// takes (the CLI).
	callBudget time.Duration
	// stateDirOf: SetStateDir.
	stateDirOf string

	pending PendingNotice

	// destroyPins remembers the VM UUID shown in a destroy-by-name preview
	// for (projectID, name) so a subsequent confirmed destroy by name is
	// refused with USAGE and required to pass vm_id instead.
	destroyPinMu sync.Mutex
	destroyPins  map[destroyPinKey]string

	// deployPins and deployTokens remember the approved project, action
	// (create/update), target VM/attempt identity, planned VM name, compose
	// hash and side-effect parameters shown in a deploy preview (or deploying
	// continuation) bound to a one-use preview_token per (session scope,
	// state directory, project, compose file) so overlapping previews, stateless
	// HTTP clients, restarts, and stale retries cannot execute another preview.
	deployPinMu  sync.Mutex
	deployPins   map[deployPinKey]deployPinEntry
	deployTokens map[string]deployPreviewTokenEntry
	instanceID   string
}

var (
	registryInstanceSeq atomic.Uint64
	deployPinDiskMu     sync.Mutex
)

const deployPreviewTokenTTL = defaultPreviewSigTTL

type deployPinKey struct {
	scope       string
	stateDir    string
	projectID   string
	composeFile string
}

type deployPinEntry struct {
	token        string
	target       engine.DeployTarget
	ambiguous    bool
	requireToken bool
}

type deployPreviewTokenEntry struct {
	key     deployPinKey
	target  engine.DeployTarget
	expires time.Time
}

type persistedDeployPin struct {
	InstanceID string              `json:"instance_id"`
	Target     engine.DeployTarget `json:"target"`
	Ambiguous  bool                `json:"ambiguous,omitempty"`
	At         time.Time           `json:"at"`
}

type persistedCLIDeployToken struct {
	DiskKey string              `json:"disk_key"`
	Target  engine.DeployTarget `json:"target"`
	Expires time.Time           `json:"expires"`
}

type deployPinDiskStatus int

const (
	deployPinDiskMissing deployPinDiskStatus = iota
	deployPinDiskFound
	deployPinDiskCorrupt
)

type deployScopeKey struct{}

// WithDeployScope associates a transport session scope (such as an HTTP
// session ID or stdio session) with deploy preview consent pins so overlapping
// sessions sharing one state directory cannot overwrite each other's preview.
func WithDeployScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, deployScopeKey{}, scope)
}

func deployScope(ctx context.Context) string {
	if v, _ := ctx.Value(deployScopeKey{}).(string); v != "" {
		return v
	}
	if c := callerOf(ctx); c != nil {
		return fmt.Sprintf("cli:%p", c)
	}
	return ""
}

func isCLIDeployScope(scope string) bool {
	return strings.HasPrefix(scope, "cli:")
}

func (r *Registry) deployPinKey(ctx context.Context, args map[string]any, eng *engine.Engine) deployPinKey {
	proj := firstNonEmptyStr(stringArg(args, "project_id"), eng.Config.ProjectID, r.projectID(ctx))
	return makeDeployPinKey(ctx, eng.StateDir, proj, eng.Config.ComposeFile)
}

func makeDeployPinKey(ctx context.Context, stateDir, projectID, composeFile string) deployPinKey {
	cf := composeFile
	if cf != "" {
		if abs, err := filepath.Abs(cf); err == nil {
			cf = abs
		}
		cf = filepath.Clean(cf)
	}
	return deployPinKey{
		scope:       deployScope(ctx),
		stateDir:    filepath.Clean(stateDir),
		projectID:   projectscope.Canonical(projectID),
		composeFile: cf,
	}
}

func (k deployPinKey) diskKey() string {
	return k.stateDir + "\x00" + k.projectID + "\x00" + k.composeFile
}

func deployPinDiskLocation(stateDir string) (dir, name string, corrupt bool) {
	if stateDir == "" {
		return "", "", false
	}
	base := os.TempDir()
	if base == "" {
		return "", "", true
	}
	dir = filepath.Join(base, fmt.Sprintf("evo-deploy-previews-%d", os.Getuid()))
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", "", true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", true
	}
	sum := sha256.Sum256([]byte(filepath.Clean(stateDir)))
	return dir, hex.EncodeToString(sum[:16]) + ".json", false
}

func (r *Registry) ensureInstanceIDLocked() string {
	if r.instanceID == "" {
		r.instanceID = fmt.Sprintf("%d-%d", os.Getpid(), registryInstanceSeq.Add(1))
	}
	return r.instanceID
}

func newDeployPreviewToken() (string, error) {
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(nonce[:]), nil
}

func (r *Registry) pruneExpiredDeployTokensLocked(now time.Time) {
	for tok, entry := range r.deployTokens {
		if !entry.expires.After(now) {
			delete(r.deployTokens, tok)
		}
	}
}

func (r *Registry) hasOtherTokensForDiskKeyLocked(diskKey string) bool {
	for _, entry := range r.deployTokens {
		if !isCLIDeployScope(entry.key.scope) && entry.key.diskKey() == diskKey {
			return true
		}
	}
	return false
}

// issueDeployPreview mints a cryptographically random one-use preview_token
// bound to key and target, records it in memory, and persists a restart-marker
// on disk (failing closed if the cache write fails).
func (r *Registry) issueDeployPreview(key deployPinKey, target engine.DeployTarget, requireToken bool) (string, error) {
	token, err := newDeployPreviewToken()
	if err != nil {
		return "", err
	}
	now := clock.Now().UTC()
	r.deployPinMu.Lock()
	if r.deployPins == nil {
		r.deployPins = make(map[deployPinKey]deployPinEntry)
	}
	if r.deployTokens == nil {
		r.deployTokens = make(map[string]deployPreviewTokenEntry)
	}
	r.pruneExpiredDeployTokensLocked(now)
	entry := deployPinEntry{
		token:        token,
		target:       target,
		requireToken: requireToken || key.scope != "",
	}
	if prev, ok := r.deployPins[key]; ok {
		entry.requireToken = true
		if prev.ambiguous || prev.target != target {
			entry.ambiguous = true
		}
	}
	r.deployTokens[token] = deployPreviewTokenEntry{
		key:     key,
		target:  target,
		expires: now.Add(deployPreviewTokenTTL),
	}
	r.deployPins[key] = entry
	inst := r.ensureInstanceIDLocked()
	r.deployPinMu.Unlock()

	if isCLIDeployScope(key.scope) {
		if err := saveCLIDeployToken(key.stateDir, token, persistedCLIDeployToken{
			DiskKey: key.diskKey(),
			Target:  target,
			Expires: now.Add(deployPreviewTokenTTL),
		}); err != nil {
			r.deployPinMu.Lock()
			delete(r.deployTokens, token)
			if cur, ok := r.deployPins[key]; ok && cur.token == token {
				delete(r.deployPins, key)
			}
			r.deployPinMu.Unlock()
			return "", err
		}
	} else {
		if err := savePersistedDeployPin(key.stateDir, key.diskKey(), persistedDeployPin{
			InstanceID: inst,
			Target:     target,
			Ambiguous:  entry.ambiguous,
			At:         now,
		}); err != nil {
			r.deployPinMu.Lock()
			delete(r.deployTokens, token)
			if cur, ok := r.deployPins[key]; ok && cur.token == token {
				delete(r.deployPins, key)
			}
			r.deployPinMu.Unlock()
			return "", err
		}
	}
	return token, nil
}

// redeemDeployPreview atomically consumes a one-use preview_token (or, only
// for direct in-process calls without a transport scope, an unambiguous single
// preview pin) and removes the persisted disk marker when no unconsumed
// previews remain for that disk key. Any filesystem error fails closed.
func (r *Registry) redeemDeployPreview(key deployPinKey, token string, hasComposeHash bool) (target *engine.DeployTarget, needFresh bool, fsErr error) {
	now := clock.Now().UTC()
	if token != "" {
		r.deployPinMu.Lock()
		r.pruneExpiredDeployTokensLocked(now)
		tokEntry, ok := r.deployTokens[token]
		if ok {
			delete(r.deployTokens, token)
		}
		if ok {
			if tokEntry.key != key {
				if r.deployPins == nil {
					r.deployPins = make(map[deployPinKey]deployPinEntry)
				}
				prev := r.deployPins[key]
				prev.requireToken = true
				r.deployPins[key] = prev
				r.deployPinMu.Unlock()
				if isCLIDeployScope(key.scope) {
					_ = deleteCLIDeployToken(key.stateDir, token)
				}
				return nil, true, nil
			}
			if cur, hasPin := r.deployPins[key]; hasPin && cur.token == token {
				delete(r.deployPins, key)
			}
			keepDisk := r.hasOtherTokensForDiskKeyLocked(key.diskKey())
			r.deployPinMu.Unlock()
			if isCLIDeployScope(key.scope) {
				if err := deleteCLIDeployToken(key.stateDir, token); err != nil {
					return nil, false, err
				}
			} else if !keepDisk {
				if err := deletePersistedDeployPin(key.stateDir, key.diskKey()); err != nil {
					return nil, false, err
				}
			}
			cp := tokEntry.target
			return &cp, false, nil
		}
		if r.deployPins == nil {
			r.deployPins = make(map[deployPinKey]deployPinEntry)
		}
		prev := r.deployPins[key]
		prev.requireToken = true
		r.deployPins[key] = prev
		r.deployPinMu.Unlock()
		if isCLIDeployScope(key.scope) {
			diskTarget, found, err := consumeCLIDeployToken(key.stateDir, token, key.diskKey(), now)
			if err != nil {
				return nil, false, err
			}
			if found {
				return diskTarget, false, nil
			}
		}
		return nil, true, nil
	}

	// Any transport-scoped call (MCP stdio, HTTP session, stateless HTTP, or
	// CLI tools call) MUST present the one-use preview_token from its preview.
	if key.scope != "" {
		r.deployPinMu.Lock()
		if r.deployPins == nil {
			r.deployPins = make(map[deployPinKey]deployPinEntry)
		}
		prev := r.deployPins[key]
		prev.requireToken = true
		r.deployPins[key] = prev
		r.deployPinMu.Unlock()
		return nil, true, nil
	}

	// Direct unscoped in-process handler call without preview_token: fail
	// closed if a prior preview is ambiguous, requires a token, came from a
	// previous process, or has a corrupted disk cache or compose_hash.
	r.deployPinMu.Lock()
	r.pruneExpiredDeployTokensLocked(now)
	entry, ok := r.deployPins[key]
	if !ok {
		r.deployPinMu.Unlock()
		if r.hasRestartedOrCorruptDeployPin(key) || hasComposeHash {
			return nil, true, nil
		}
		return nil, false, nil
	}
	tokenAlive := true
	if entry.token != "" {
		_, tokenAlive = r.deployTokens[entry.token]
		delete(r.deployTokens, entry.token)
	}
	if !tokenAlive || entry.ambiguous || entry.requireToken {
		r.deployPins[key] = deployPinEntry{ambiguous: true, requireToken: true}
		r.deployPinMu.Unlock()
		return nil, true, nil
	}
	delete(r.deployPins, key)
	keepDisk := r.hasOtherTokensForDiskKeyLocked(key.diskKey())
	r.deployPinMu.Unlock()
	if !keepDisk {
		if err := deletePersistedDeployPin(key.stateDir, key.diskKey()); err != nil {
			return nil, false, err
		}
	}
	cp := entry.target
	return &cp, false, nil
}

// hasRestartedOrCorruptDeployPin reports whether a previous server/registry
// instance showed an unconsumed deploy preview for this (stateDir, project,
// composeFile), whether conflicting previews were recorded, or whether the
// persisted preview cache is unreadable/corrupted (fail-closed).
func (r *Registry) hasRestartedOrCorruptDeployPin(key deployPinKey) bool {
	if isCLIDeployScope(key.scope) {
		return false
	}
	r.deployPinMu.Lock()
	inst := r.ensureInstanceIDLocked()
	r.deployPinMu.Unlock()
	p, status := loadPersistedDeployPin(key.stateDir, key.diskKey())
	switch status {
	case deployPinDiskCorrupt:
		return true
	case deployPinDiskFound:
		return p.InstanceID != inst || p.Ambiguous
	default:
		return false
	}
}

// ClearDeployScope removes all deploy preview pins and tokens associated with
// scope (called when an HTTP session is closed or expires).
func (r *Registry) ClearDeployScope(scope string) {
	if scope == "" {
		return
	}
	r.deployPinMu.Lock()
	defer r.deployPinMu.Unlock()
	for k := range r.deployPins {
		if k.scope == scope {
			delete(r.deployPins, k)
		}
	}
	for tok, entry := range r.deployTokens {
		if entry.key.scope == scope {
			delete(r.deployTokens, tok)
		}
	}
}

func readPersistedDeployPinsLocked(path string) (map[string]persistedDeployPin, bool) {
	data, err := config.ReadFileNoFollow(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return map[string]persistedDeployPin{}, false
		}
		return nil, true
	}
	var m map[string]persistedDeployPin
	if json.Unmarshal(data, &m) != nil || m == nil {
		return nil, true
	}
	return m, false
}

func writePersistedDeployPinsLocked(path string, m map[string]persistedDeployPin) error {
	// Prune entries older than 7 days to keep the cache bounded.
	cutoff := time.Now().UTC().Add(-7 * 24 * time.Hour)
	for k, v := range m {
		if !v.At.IsZero() && v.At.Before(cutoff) {
			delete(m, k)
		}
	}
	data, err := json.Marshal(m)
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(path, data, 0o600)
}

func savePersistedDeployPin(stateDir, diskKey string, pin persistedDeployPin) error {
	dir, name, corrupt := deployPinDiskLocation(stateDir)
	if corrupt {
		return errors.New(i18n.T("deploy preview cache location is invalid", "некорректное расположение кэша превью deploy"))
	}
	if dir == "" || name == "" {
		return nil
	}
	path := filepath.Join(dir, name)
	deployPinDiskMu.Lock()
	defer deployPinDiskMu.Unlock()
	m, readCorrupt := readPersistedDeployPinsLocked(path)
	if readCorrupt {
		m = map[string]persistedDeployPin{}
	}
	m[diskKey] = pin
	return writePersistedDeployPinsLocked(path, m)
}

func loadPersistedDeployPin(stateDir, diskKey string) (persistedDeployPin, deployPinDiskStatus) {
	dir, name, corrupt := deployPinDiskLocation(stateDir)
	if corrupt {
		return persistedDeployPin{}, deployPinDiskCorrupt
	}
	if dir == "" || name == "" {
		return persistedDeployPin{}, deployPinDiskMissing
	}
	path := filepath.Join(dir, name)
	deployPinDiskMu.Lock()
	defer deployPinDiskMu.Unlock()
	m, readCorrupt := readPersistedDeployPinsLocked(path)
	if readCorrupt {
		return persistedDeployPin{}, deployPinDiskCorrupt
	}
	p, ok := m[diskKey]
	if !ok {
		return persistedDeployPin{}, deployPinDiskMissing
	}
	return p, deployPinDiskFound
}

func deletePersistedDeployPin(stateDir, diskKey string) error {
	dir, name, corrupt := deployPinDiskLocation(stateDir)
	if corrupt {
		return errors.New(i18n.T("deploy preview cache location is invalid", "некорректное расположение кэша превью deploy"))
	}
	if dir == "" || name == "" {
		return nil
	}
	path := filepath.Join(dir, name)
	deployPinDiskMu.Lock()
	defer deployPinDiskMu.Unlock()
	removeFile := func() error {
		root, err := os.OpenRoot(dir)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil
			}
			return err
		}
		defer root.Close()
		if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	m, readCorrupt := readPersistedDeployPinsLocked(path)
	if readCorrupt {
		return removeFile()
	}
	if _, ok := m[diskKey]; !ok {
		return nil
	}
	delete(m, diskKey)
	if len(m) == 0 {
		return removeFile()
	}
	return writePersistedDeployPinsLocked(path, m)
}

func isHexDeployToken(token string) bool {
	if len(token) != 32 {
		return false
	}
	for i := 0; i < len(token); i++ {
		c := token[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func cliDeployTokenFile(token string) string {
	return "cli-" + token + ".json"
}

type persistedPlanPreview struct {
	PlanID string    `json:"plan_id"`
	Digest string    `json:"digest"`
	At     time.Time `json:"at"`
}

func isValidPlanPreviewID(planID string) bool {
	const prefix = "plan-"
	if !strings.HasPrefix(planID, prefix) || len(planID) != len(prefix)+12 {
		return false
	}
	for i := len(prefix); i < len(planID); i++ {
		c := planID[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func planPreviewFileLocation(stateDir, planID string) (dir, name string, corrupt bool) {
	if stateDir == "" || planID == "" {
		return "", "", false
	}
	if !isValidPlanPreviewID(planID) {
		return "", "", true
	}
	dataDir := config.DataDir(stateDir)
	if info, err := os.Lstat(dataDir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", "", true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", true
	}
	dir = filepath.Join(dataDir, "plan-previews")
	if info, err := os.Lstat(dir); err == nil {
		if info.Mode()&os.ModeSymlink != 0 || !info.IsDir() {
			return "", "", true
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return "", "", true
	}
	return dir, planID + ".json", false
}

func savePersistedPlanPreview(stateDir, planID, digest string) error {
	if stateDir == "" || planID == "" || digest == "" {
		return nil
	}
	dir, name, corrupt := planPreviewFileLocation(stateDir, planID)
	if corrupt {
		return errors.New(i18n.T("plan preview storage location is invalid", "некорректное расположение хранилища превью плана"))
	}
	if dir == "" || name == "" {
		return nil
	}
	if err := config.MkdirPrivate(dir); err != nil {
		return err
	}
	data, err := json.Marshal(persistedPlanPreview{
		PlanID: planID,
		Digest: digest,
		At:     time.Now().UTC(),
	})
	if err != nil {
		return err
	}
	return config.WriteFileAtomic(filepath.Join(dir, name), data, 0o600, config.WithDurableSync())
}

func loadPersistedPlanPreview(stateDir, planID string) (string, deployPinDiskStatus) {
	if stateDir == "" || planID == "" {
		return "", deployPinDiskMissing
	}
	dir, name, corrupt := planPreviewFileLocation(stateDir, planID)
	if corrupt {
		return "", deployPinDiskCorrupt
	}
	if dir == "" || name == "" {
		return "", deployPinDiskMissing
	}
	data, err := config.ReadFileNoFollow(filepath.Join(dir, name))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", deployPinDiskMissing
		}
		return "", deployPinDiskCorrupt
	}
	var entry persistedPlanPreview
	if json.Unmarshal(data, &entry) != nil || entry.Digest == "" {
		return "", deployPinDiskCorrupt
	}
	if entry.PlanID != "" && entry.PlanID != planID {
		return "", deployPinDiskCorrupt
	}
	return entry.Digest, deployPinDiskFound
}

func deletePersistedPlanPreview(stateDir, planID string) error {
	if stateDir == "" || planID == "" {
		return nil
	}
	dir, name, corrupt := planPreviewFileLocation(stateDir, planID)
	if corrupt {
		return errors.New(i18n.T("plan preview storage location is invalid", "некорректное расположение хранилища превью плана"))
	}
	if dir == "" || name == "" {
		return nil
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()
	if err := root.Remove(name); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func saveCLIDeployToken(stateDir, token string, entry persistedCLIDeployToken) error {
	dir, _, corrupt := deployPinDiskLocation(stateDir)
	if corrupt {
		return errors.New(i18n.T("deploy preview cache location is invalid", "некорректное расположение кэша превью deploy"))
	}
	if dir == "" || !isHexDeployToken(token) {
		return nil
	}
	data, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	deployPinDiskMu.Lock()
	defer deployPinDiskMu.Unlock()
	if err := config.WriteFileAtomic(filepath.Join(dir, cliDeployTokenFile(token)), data, 0o600); err != nil {
		return err
	}
	pruneExpiredCLIDeployTokensLocked(dir, clock.Now().UTC())
	return nil
}

func pruneExpiredCLIDeployTokensLocked(dir string, now time.Time) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return
	}
	defer root.Close()
	cutoff := now.Add(-deployPreviewTokenTTL)
	for _, de := range entries {
		name := de.Name()
		if !strings.HasPrefix(name, "cli-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		info, err := de.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			_ = root.Remove(name)
		}
	}
}

func deleteCLIDeployToken(stateDir, token string) error {
	dir, _, corrupt := deployPinDiskLocation(stateDir)
	if corrupt {
		return errors.New(i18n.T("deploy preview cache location is invalid", "некорректное расположение кэша превью deploy"))
	}
	if dir == "" || !isHexDeployToken(token) {
		return nil
	}
	deployPinDiskMu.Lock()
	defer deployPinDiskMu.Unlock()
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer root.Close()
	if err := root.Remove(cliDeployTokenFile(token)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func consumeCLIDeployToken(stateDir, token, wantDiskKey string, now time.Time) (*engine.DeployTarget, bool, error) {
	if !isHexDeployToken(token) {
		return nil, false, nil
	}
	dir, _, corrupt := deployPinDiskLocation(stateDir)
	if corrupt || dir == "" {
		return nil, false, nil
	}
	deployPinDiskMu.Lock()
	defer deployPinDiskMu.Unlock()
	root, err := os.OpenRoot(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer root.Close()
	src := cliDeployTokenFile(token)
	claim := fmt.Sprintf("cli-%s.%d-%d.claim", token, os.Getpid(), registryInstanceSeq.Add(1))
	if err := root.Rename(src, claim); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	defer root.Remove(claim)
	info, err := root.Lstat(claim)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return nil, false, nil
	}
	data, err := root.ReadFile(claim)
	if err != nil {
		return nil, false, nil
	}
	var entry persistedCLIDeployToken
	if json.Unmarshal(data, &entry) != nil {
		return nil, false, nil
	}
	if !entry.Expires.After(now) || entry.DiskKey != wantDiskKey {
		return nil, false, nil
	}
	cp := entry.Target
	return &cp, true, nil
}

type destroyPinKey struct {
	project string
	name    string
}

func (r *Registry) pinDestroyPreview(projectID, name, vmID string) {
	if name == "" || vmID == "" {
		return
	}
	r.destroyPinMu.Lock()
	defer r.destroyPinMu.Unlock()
	if r.destroyPins == nil {
		r.destroyPins = make(map[destroyPinKey]string)
	}
	r.destroyPins[destroyPinKey{project: projectID, name: name}] = vmID
}

func (r *Registry) pinnedDestroyPreview(projectID, name string) (string, bool) {
	if name == "" {
		return "", false
	}
	r.destroyPinMu.Lock()
	defer r.destroyPinMu.Unlock()
	id, ok := r.destroyPins[destroyPinKey{project: projectID, name: name}]
	return id, ok
}

func (r *Registry) clearDestroyPinByID(projectID, vmID string) {
	if vmID == "" {
		return
	}
	r.destroyPinMu.Lock()
	defer r.destroyPinMu.Unlock()
	for k, id := range r.destroyPins {
		if k.project == projectID && id == vmID {
			delete(r.destroyPins, k)
		}
	}
}

// WithRequireDestroyUUID marks a context (such as an MCP stdio or HTTP
// server call) so confirmed destroy requests targeting a VM by name without
// vm_id are always refused with USAGE, regardless of process restarts,
// multiple clients, or earlier failed attempts.
func WithRequireDestroyUUID(ctx context.Context) context.Context {
	return context.WithValue(ctx, requireDestroyUUIDKey{}, true)
}

type requireDestroyUUIDKey struct{}

func requireDestroyUUID(ctx context.Context) bool {
	v, _ := ctx.Value(requireDestroyUUIDKey{}).(bool)
	return v
}

// MCPCallBudget is how long a call of evo mcp may wait for the cloud before
// it answers with the state of what it started (D69): MCP clients often
// break a call off at 60 s (Claude Code's default MCP_TOOL_TIMEOUT).
const MCPCallBudget = 45 * time.Second

// SetCallBudget bounds the wait of every call of the registry for the
// cloud: a call that has not seen its work end answers within d of its
// start with the state so far and the next step (D69). The CLI sets none
// and waits as before (H14); a call's wait argument overrides it. evo mcp
// sets MCPCallBudget. Call it before the registry serves calls.
func (r *Registry) SetCallBudget(d time.Duration) { r.callBudget = d }

// CallBudget is the budget SetCallBudget set, 0 without one.
func (r *Registry) CallBudget() time.Duration { return r.callBudget }

type callUntilKey struct{}

type confirmedPreviewSigKey struct{}

func withConfirmedPreviewSig(ctx context.Context, sig string) context.Context {
	return context.WithValue(ctx, confirmedPreviewSigKey{}, sig)
}

func confirmedPreviewSig(ctx context.Context) (string, bool) {
	sig, ok := ctx.Value(confirmedPreviewSigKey{}).(string)
	return sig, ok && sig != ""
}

type clientScopeKey struct{}

// WithClientScope tags ctx with a transport/session client identifier (such as
// an HTTP MCP session ID or "stdio") so preview signatures stay isolated per
// client/session in a shared Registry.
func WithClientScope(ctx context.Context, scope string) context.Context {
	return context.WithValue(ctx, clientScopeKey{}, scope)
}

func clientScope(ctx context.Context) string {
	if ctx == nil {
		return ""
	}
	if scope, ok := ctx.Value(clientScopeKey{}).(string); ok && scope != "" {
		return scope
	}
	if callerOf(ctx) != nil {
		return "cli"
	}
	return ""
}

const (
	defaultPreviewSigTTL = 15 * time.Minute
	defaultPreviewSigMax = 256
	maxPreviewStaleKeys  = 1024
	statelessScopePrefix = "http:stateless:"
)

type previewSigStatus int

const (
	previewSigAbsent previewSigStatus = iota
	previewSigValid
	previewSigStale
	previewSigConflict
)

type previewSigEntry struct {
	key       string
	sig       string
	token     string
	stateless bool
	expiresAt time.Time
	lastUsed  time.Time
}

type previewTokenEntry struct {
	key            string
	sig            string
	nonce          string
	statelessKey   string
	statelessUntil time.Time
	scopes         map[string]time.Time
	expiresAt      time.Time
	lastUsed       time.Time
}

type destroyLostBlockedEntry struct {
	key       string
	sig       string
	blocked   []state.LostFloatingIP
	stateless bool
	expiresAt time.Time
	lastUsed  time.Time
}

func (r *Registry) rememberDestroyLostBlocked(ctx context.Context, key, sig string, blocked []state.LostFloatingIP) {
	fullKey := scopedPreviewKey(ctx, key)
	if fullKey == "" || sig == "" {
		return
	}
	scope := clientScope(ctx)
	stateless := isStatelessScope(scope)
	now := clock.Now()
	exp := now.Add(r.previewSigTTL())
	limit := r.previewSigMax()
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	if r.destroyLostBlocked == nil {
		r.destroyLostBlocked = map[string]destroyLostBlockedEntry{}
	}
	r.sweepExpiredPreviewSigsLocked(now)
	if stateless {
		for k, e := range r.destroyLostBlocked {
			if e.stateless && e.key == key {
				delete(r.destroyLostBlocked, k)
			}
		}
	}
	if len(blocked) == 0 {
		delete(r.destroyLostBlocked, fullKey)
		return
	}
	if _, exists := r.destroyLostBlocked[fullKey]; !exists && len(r.destroyLostBlocked) >= limit {
		var oldestKey string
		var oldestTime time.Time
		for k, e := range r.destroyLostBlocked {
			if oldestKey == "" || e.lastUsed.Before(oldestTime) {
				oldestKey, oldestTime = k, e.lastUsed
			}
		}
		if oldestKey != "" {
			delete(r.destroyLostBlocked, oldestKey)
		}
	}
	r.destroyLostBlocked[fullKey] = destroyLostBlockedEntry{
		key:       key,
		sig:       sig,
		blocked:   slices.Clone(blocked),
		stateless: stateless,
		expiresAt: exp,
		lastUsed:  now,
	}
}

func (r *Registry) takeDestroyLostBlocked(ctx context.Context, key, sig string) []state.LostFloatingIP {
	if key == "" || sig == "" {
		return nil
	}
	scope := clientScope(ctx)
	now := clock.Now()
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	r.sweepExpiredPreviewSigsLocked(now)
	if isStatelessScope(scope) {
		var matched []state.LostFloatingIP
		for k, e := range r.destroyLostBlocked {
			if e.stateless && e.key == key {
				if e.sig == sig {
					matched = slices.Clone(e.blocked)
				}
				delete(r.destroyLostBlocked, k)
			}
		}
		return matched
	}
	fullKey := scopedPreviewKey(ctx, key)
	e, ok := r.destroyLostBlocked[fullKey]
	if !ok {
		return nil
	}
	delete(r.destroyLostBlocked, fullKey)
	if e.sig != sig {
		return nil
	}
	return slices.Clone(e.blocked)
}

var previewTokenSeq atomic.Uint64

func newPreviewNonce() string {
	seq := previewTokenSeq.Add(1)
	var b [8]byte
	_, _ = rand.Read(b[:])
	return fmt.Sprintf("%d:%x:%s", seq, clock.Now().UnixNano(), hex.EncodeToString(b[:]))
}

func previewTokenFor(key, sig, nonce string) string {
	h := sha256.New()
	h.Write([]byte(key))
	h.Write([]byte{0})
	h.Write([]byte(sig))
	if nonce != "" {
		h.Write([]byte{0})
		h.Write([]byte(nonce))
	}
	return "pt-" + hex.EncodeToString(h.Sum(nil)[:12])
}

func validPreviewToken(token string) bool {
	if !strings.HasPrefix(token, "pt-") || len(token) != 27 {
		return false
	}
	for i := 3; i < len(token); i++ {
		c := token[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

func previewTokenMapKey(key, token string) string {
	return key + "\x00" + token
}

func supportsPreviewToken(name string) bool {
	return name == "provision" || name == "deploy_apply"
}

func declarePreviewToken(t Tool) {
	props := t.InputSchema["properties"].(map[string]any)
	props["preview_token"] = map[string]any{
		"type": "string", "minLength": 1, "description": "Pass with confirmed=true",
	}
}

func isStatelessScope(scope string) bool {
	return strings.HasPrefix(scope, statelessScopePrefix)
}

func (r *Registry) previewSigTTL() time.Duration {
	if r.previewTTL > 0 {
		return r.previewTTL
	}
	return defaultPreviewSigTTL
}

func (r *Registry) previewSigMax() int {
	if r.previewMax > 0 {
		return r.previewMax
	}
	return defaultPreviewSigMax
}

func scopedPreviewKey(ctx context.Context, key string) string {
	if key == "" {
		return ""
	}
	return clientScope(ctx) + "\x00" + key
}

func statelessStaleKey(key string) string {
	return statelessScopePrefix + "\x00" + key
}

func (r *Registry) markPreviewStaleLocked(fullKey string, entry previewSigEntry) {
	marker := fullKey
	if entry.stateless {
		marker = statelessStaleKey(entry.key)
	}
	if r.previewStale == nil {
		r.previewStale = map[string]struct{}{}
	}
	if _, exists := r.previewStale[marker]; exists {
		return
	}
	if len(r.previewStale) >= maxPreviewStaleKeys {
		r.previewStaleAll = true
		return
	}
	r.previewStale[marker] = struct{}{}
}

func (r *Registry) sweepExpiredPreviewSigsLocked(now time.Time) {
	for k, e := range r.previewSigs {
		if !now.Before(e.expiresAt) {
			r.markPreviewStaleLocked(k, e)
			delete(r.previewSigs, k)
		}
	}
	for tok, e := range r.previewTokens {
		if !e.statelessUntil.IsZero() && !now.Before(e.statelessUntil) {
			e.statelessUntil = time.Time{}
		}
		for sc, exp := range e.scopes {
			if !now.Before(exp) {
				delete(e.scopes, sc)
			}
		}
		if e.statelessUntil.IsZero() && len(e.scopes) == 0 {
			delete(r.previewTokens, tok)
		} else {
			r.previewTokens[tok] = e
		}
	}
	for k, e := range r.destroyLostBlocked {
		if !now.Before(e.expiresAt) {
			delete(r.destroyLostBlocked, k)
		}
	}
}

func (r *Registry) rememberPreviewSig(ctx context.Context, key, sig string) string {
	return r.storePreviewSig(ctx, key, sig, false)
}

func (r *Registry) resetPreviewSig(ctx context.Context, key, sig string) string {
	return r.storePreviewSig(ctx, key, sig, true)
}

func (r *Registry) storePreviewSig(ctx context.Context, key, sig string, resetStateless bool) string {
	fullKey := scopedPreviewKey(ctx, key)
	if fullKey == "" || sig == "" {
		return ""
	}
	scope := clientScope(ctx)
	stateless := isStatelessScope(scope)
	now := clock.Now()
	ttl := r.previewSigTTL()
	limit := r.previewSigMax()
	nonce := newPreviewNonce()
	token := previewTokenFor(key, sig, nonce)
	tokKey := previewTokenMapKey(key, token)
	exp := now.Add(ttl)
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	if r.previewSigs == nil {
		r.previewSigs = map[string]previewSigEntry{}
	}
	if r.previewTokens == nil {
		r.previewTokens = map[string]previewTokenEntry{}
	}
	r.sweepExpiredPreviewSigsLocked(now)
	if stateless && resetStateless {
		// Never delete another stateless client's live conflicting preview;
		// only clear a stale-key marker when no conflicting live entry remains.
		hasConflict := false
		for _, e := range r.previewSigs {
			if e.stateless && e.key == key && e.sig != sig {
				hasConflict = true
				break
			}
		}
		if !hasConflict {
			delete(r.previewStale, statelessStaleKey(key))
		}
	}
	if _, exists := r.previewSigs[fullKey]; !exists && len(r.previewSigs) >= limit {
		var oldestKey string
		var oldestTime time.Time
		for k, e := range r.previewSigs {
			if oldestKey == "" || e.lastUsed.Before(oldestTime) {
				oldestKey, oldestTime = k, e.lastUsed
			}
		}
		if oldestKey != "" {
			r.markPreviewStaleLocked(oldestKey, r.previewSigs[oldestKey])
			delete(r.previewSigs, oldestKey)
		}
	}
	r.previewSigs[fullKey] = previewSigEntry{
		key:       key,
		sig:       sig,
		token:     token,
		stateless: stateless,
		expiresAt: exp,
		lastUsed:  now,
	}
	if !stateless {
		delete(r.previewStale, fullKey)
	}
	e, exists := r.previewTokens[tokKey]
	if !exists && len(r.previewTokens) >= limit {
		var oldestTok string
		var oldestTime time.Time
		for tok, cur := range r.previewTokens {
			if oldestTok == "" || cur.lastUsed.Before(oldestTime) {
				oldestTok, oldestTime = tok, cur.lastUsed
			}
		}
		if oldestTok != "" {
			delete(r.previewTokens, oldestTok)
		}
	}
	if !exists || e.key != key || e.sig != sig {
		e = previewTokenEntry{
			key:   key,
			sig:   sig,
			nonce: nonce,
		}
	} else if e.nonce == "" {
		e.nonce = nonce
	}
	if stateless {
		e.statelessKey = fullKey
		e.statelessUntil = exp
	} else {
		if e.scopes == nil {
			e.scopes = map[string]time.Time{}
		}
		e.scopes[scope] = exp
	}
	if exp.After(e.expiresAt) {
		e.expiresAt = exp
	}
	e.lastUsed = now
	r.previewTokens[tokKey] = e
	return token
}

func (r *Registry) previewTokenNonce(key, token string) string {
	if key == "" || token == "" {
		return ""
	}
	tokKey := previewTokenMapKey(key, token)
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	if e, ok := r.previewTokens[tokKey]; ok && e.key == key {
		return e.nonce
	}
	return ""
}

// rememberPreviewToken loads a specific previously-issued preview token
// (e.g. persisted in a CLI deploy plan file) into the registry with its exact
// issuance token, nonce, and expiry so an older expired token cannot match it.
func (r *Registry) rememberPreviewToken(ctx context.Context, key, sig, token, nonce string, exp time.Time) {
	fullKey := scopedPreviewKey(ctx, key)
	if fullKey == "" || sig == "" || !validPreviewToken(token) || exp.IsZero() {
		return
	}
	now := clock.Now()
	if !now.Before(exp) {
		return
	}
	maxExp := now.Add(r.previewSigTTL())
	if exp.After(maxExp) {
		exp = maxExp
	}
	scope := clientScope(ctx)
	stateless := isStatelessScope(scope)
	tokKey := previewTokenMapKey(key, token)
	limit := r.previewSigMax()
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	if r.previewSigs == nil {
		r.previewSigs = map[string]previewSigEntry{}
	}
	if r.previewTokens == nil {
		r.previewTokens = map[string]previewTokenEntry{}
	}
	r.sweepExpiredPreviewSigsLocked(now)
	if _, exists := r.previewSigs[fullKey]; !exists && len(r.previewSigs) >= limit {
		var oldestKey string
		var oldestTime time.Time
		for k, e := range r.previewSigs {
			if oldestKey == "" || e.lastUsed.Before(oldestTime) {
				oldestKey, oldestTime = k, e.lastUsed
			}
		}
		if oldestKey != "" {
			r.markPreviewStaleLocked(oldestKey, r.previewSigs[oldestKey])
			delete(r.previewSigs, oldestKey)
		}
	}
	r.previewSigs[fullKey] = previewSigEntry{
		key:       key,
		sig:       sig,
		token:     token,
		stateless: stateless,
		expiresAt: exp,
		lastUsed:  now,
	}
	if !stateless {
		delete(r.previewStale, fullKey)
	}
	e, exists := r.previewTokens[tokKey]
	if !exists && len(r.previewTokens) >= limit {
		var oldestTok string
		var oldestTime time.Time
		for tok, cur := range r.previewTokens {
			if oldestTok == "" || cur.lastUsed.Before(oldestTime) {
				oldestTok, oldestTime = tok, cur.lastUsed
			}
		}
		if oldestTok != "" {
			delete(r.previewTokens, oldestTok)
		}
	}
	if !exists || e.key != key || e.sig != sig {
		e = previewTokenEntry{
			key:   key,
			sig:   sig,
			nonce: nonce,
		}
	}
	if stateless {
		e.statelessKey = fullKey
		e.statelessUntil = exp
	} else {
		if e.scopes == nil {
			e.scopes = map[string]time.Time{}
		}
		e.scopes[scope] = exp
	}
	e.expiresAt = exp
	e.lastUsed = now
	r.previewTokens[tokKey] = e
}

func (r *Registry) checkPreviewSigWithToken(ctx context.Context, key, token string) (string, previewSigStatus) {
	return r.lookupPreviewSig(ctx, key, token, false)
}

// Consume a stateless creation token under the same lock as the lookup.
// Concurrent confirmations must never both authorize a write.
func (r *Registry) lookupPreviewSig(ctx context.Context, key, token string, consumeStateless bool) (string, previewSigStatus) {
	if key == "" {
		return "", previewSigAbsent
	}
	if token != "" {
		scope := clientScope(ctx)
		stateless := isStatelessScope(scope)
		tokKey := previewTokenMapKey(key, token)
		now := clock.Now()
		r.previewMu.Lock()
		defer r.previewMu.Unlock()
		e, ok := r.previewTokens[tokKey]
		if !ok || e.key != key {
			return "", previewSigStale
		}
		if stateless {
			if e.statelessUntil.IsZero() || !now.Before(e.statelessUntil) {
				e.statelessUntil = time.Time{}
				if len(e.scopes) == 0 {
					delete(r.previewTokens, tokKey)
				} else {
					r.previewTokens[tokKey] = e
				}
				return "", previewSigStale
			}
			if consumeStateless {
				e.statelessUntil = time.Time{}
				if len(e.scopes) == 0 {
					delete(r.previewTokens, tokKey)
				} else {
					r.previewTokens[tokKey] = e
				}
			}
			return e.sig, previewSigValid
		}
		exp, ok := e.scopes[scope]
		if !ok || !now.Before(exp) {
			delete(e.scopes, scope)
			if e.statelessUntil.IsZero() && len(e.scopes) == 0 {
				delete(r.previewTokens, tokKey)
			} else {
				r.previewTokens[tokKey] = e
			}
			return "", previewSigStale
		}
		return e.sig, previewSigValid
	}
	return r.checkPreviewSig(ctx, key)
}

func (r *Registry) checkPreviewSig(ctx context.Context, key string) (string, previewSigStatus) {
	if key == "" {
		return "", previewSigAbsent
	}
	scope := clientScope(ctx)
	now := clock.Now()
	r.previewMu.Lock()
	defer r.previewMu.Unlock()
	if isStatelessScope(scope) {
		for k, e := range r.previewSigs {
			if e.stateless && e.key == key && !now.Before(e.expiresAt) {
				r.markPreviewStaleLocked(k, e)
				delete(r.previewSigs, k)
			}
		}
		if _, stale := r.previewStale[statelessStaleKey(key)]; stale {
			return "", previewSigStale
		}
		var seenSig string
		found := false
		for _, e := range r.previewSigs {
			if !e.stateless || e.key != key {
				continue
			}
			if !found {
				seenSig = e.sig
				found = true
			} else if e.sig != seenSig {
				return "", previewSigConflict
			}
		}
		if found {
			return seenSig, previewSigValid
		}
		if r.previewStaleAll {
			return "", previewSigStale
		}
		return "", previewSigAbsent
	}
	fullKey := scopedPreviewKey(ctx, key)
	if fullKey == "" {
		return "", previewSigAbsent
	}
	e, ok := r.previewSigs[fullKey]
	if ok {
		if !now.Before(e.expiresAt) {
			r.markPreviewStaleLocked(fullKey, e)
			delete(r.previewSigs, fullKey)
			return "", previewSigStale
		}
		return e.sig, previewSigValid
	}
	if r.previewStaleAll {
		return "", previewSigStale
	}
	if _, stale := r.previewStale[fullKey]; stale {
		return "", previewSigStale
	}
	return "", previewSigAbsent
}

func (r *Registry) forgetPreviewToken(ctx context.Context, key, token string) {
	if key == "" {
		return
	}
	if token != "" {
		scope := clientScope(ctx)
		stateless := isStatelessScope(scope)
		tokKey := previewTokenMapKey(key, token)
		r.previewMu.Lock()
		var consumedStatelessKey string
		if e, ok := r.previewTokens[tokKey]; ok {
			consumedStatelessKey = e.statelessKey
			if stateless {
				e.statelessUntil = time.Time{}
				e.statelessKey = ""
			} else {
				delete(e.scopes, scope)
			}
			if e.statelessUntil.IsZero() && len(e.scopes) == 0 {
				delete(r.previewTokens, tokKey)
			} else {
				r.previewTokens[tokKey] = e
			}
		}
		if stateless {
			if consumedStatelessKey != "" {
				delete(r.previewSigs, consumedStatelessKey)
			} else {
				for k, se := range r.previewSigs {
					if se.stateless && se.key == key && se.token == token {
						delete(r.previewSigs, k)
					}
				}
			}
		} else {
			fullKey := scopedPreviewKey(ctx, key)
			delete(r.previewSigs, fullKey)
			delete(r.previewStale, fullKey)
		}
		r.previewMu.Unlock()
		return
	}
	scope := clientScope(ctx)
	if isStatelessScope(scope) {
		r.previewMu.Lock()
		var oldestKey string
		var oldestTime time.Time
		remaining := 0
		for k, se := range r.previewSigs {
			if !se.stateless || se.key != key {
				continue
			}
			remaining++
			if oldestKey == "" || se.lastUsed.Before(oldestTime) {
				oldestKey, oldestTime = k, se.lastUsed
			}
		}
		if oldestKey != "" {
			delete(r.previewSigs, oldestKey)
			remaining--
		}
		if remaining == 0 {
			delete(r.previewStale, statelessStaleKey(key))
		}
		r.previewMu.Unlock()
		return
	}
	r.forgetPreviewSig(ctx, key)
}

func (r *Registry) forgetPreviewSig(ctx context.Context, key string) {
	if key == "" {
		return
	}
	scope := clientScope(ctx)
	r.previewMu.Lock()
	if isStatelessScope(scope) {
		for k, e := range r.previewSigs {
			if e.stateless && e.key == key {
				delete(r.previewSigs, k)
			}
		}
		delete(r.previewStale, statelessStaleKey(key))
	} else {
		fullKey := scopedPreviewKey(ctx, key)
		delete(r.previewSigs, fullKey)
		delete(r.previewStale, fullKey)
		for tok, e := range r.previewTokens {
			if e.key == key {
				delete(e.scopes, scope)
				if e.statelessUntil.IsZero() && len(e.scopes) == 0 {
					delete(r.previewTokens, tok)
				} else {
					r.previewTokens[tok] = e
				}
			}
		}
	}
	r.previewMu.Unlock()
}

// ForgetClientPreviewSigs drops all preview signatures owned by scope (for
// example when an HTTP MCP session is explicitly deleted).
func (r *Registry) ForgetClientPreviewSigs(scope string) {
	if scope == "" {
		return
	}
	prefix := scope + "\x00"
	r.previewMu.Lock()
	for k := range r.previewSigs {
		if strings.HasPrefix(k, prefix) {
			delete(r.previewSigs, k)
		}
	}
	for k := range r.previewStale {
		if strings.HasPrefix(k, prefix) {
			delete(r.previewStale, k)
		}
	}
	for k := range r.destroyLostBlocked {
		if strings.HasPrefix(k, prefix) {
			delete(r.destroyLostBlocked, k)
		}
	}
	for tok, e := range r.previewTokens {
		if _, ok := e.scopes[scope]; ok {
			delete(e.scopes, scope)
			if e.statelessUntil.IsZero() && len(e.scopes) == 0 {
				delete(r.previewTokens, tok)
			} else {
				r.previewTokens[tok] = e
			}
		}
	}
	r.previewMu.Unlock()
}

// deleteDeadlineKey holds the caller's context before budgeted applies
// errDeleteDeadline, so handlers and intent tracking can distinguish the
// internal MCP delete budget from caller cancellation or an outer deadline.
type deleteDeadlineKey struct{}

// Distinguish the registry's deadline from the caller's while preserving
// errors.Is(err, context.DeadlineExceeded) in the cloud clients.
var errDeleteDeadline = errors.Join(context.DeadlineExceeded)

func hasDeleteDeadline(ctx context.Context) bool {
	_, ok := ctx.Value(deleteDeadlineKey{}).(context.Context)
	return ok
}

// callerErr reports the error of the caller's context, ignoring the internal
// delete call budget applied by budgeted.
func callerErr(ctx context.Context) error {
	if caller, ok := ctx.Value(deleteDeadlineKey{}).(context.Context); ok && caller != nil {
		return caller.Err()
	}
	return ctx.Err()
}

// withCallStart is ctx with the end of the budget of the outermost call: a
// tool a tool calls (a step of a stack) spends the budget of the call it is
// a step of. Without a budget ctx is as it was.
func (r *Registry) withCallStart(ctx context.Context) context.Context {
	if _, ok := ctx.Value(callUntilKey{}).(time.Time); ok || r.callBudget <= 0 {
		return ctx
	}
	// wall-clock: the end of D69's budget of the call.
	return context.WithValue(ctx, callUntilKey{}, time.Now().Add(r.callBudget))
}

// waitLeft is how long the call may still wait for the cloud, and whether
// it is bounded at all: the argument wait (false — not at all, true — as
// long as the work takes), else what is left of the budget of the
// outermost call (budgetLeft).
func (r *Registry) waitLeft(ctx context.Context, args map[string]any) (time.Duration, bool) {
	if waitOff(args) {
		return 0, true
	}
	if _, given := args["wait"].(bool); given {
		return 0, false
	}
	return budgetLeft(ctx)
}

// waitOff reports whether the call asked not to wait for the cloud at all
// (wait=false): the one reading of the argument wait.
func waitOff(args map[string]any) bool {
	w, given := args["wait"].(bool)
	return given && !w
}

// budgetLeft bounds a wait inside the outermost call. When the call itself
// has a hard delete deadline, the wait must finish early enough for its
// caller to observe the outcome and record it.
func budgetLeft(ctx context.Context) (time.Duration, bool) {
	until, ok := ctx.Value(callUntilKey{}).(time.Time)
	if !ok {
		return 0, false
	}
	// wall-clock: D69's budget is a bound on the wall clock of the call.
	left := max(time.Until(until), 0)
	if hasDeleteDeadline(ctx) {
		left = beforeReply(left)
	}
	return left, true
}

func beforeReply(left time.Duration) time.Duration {
	return left - min(left/10, 2*time.Second)
}

// callBound is how long a step of this call may run: its own limit, or —
// in an MCP call (D69) — what is left of the call's budget, less a tenth
// (at most 2 s) to answer; capped says the budget set it. One point for the
// steps that run their own clock: kubectl, helm, the waits for a disk.
func callBound(ctx context.Context, own time.Duration) (time.Duration, bool) {
	left, ok := budgetLeft(ctx)
	if !ok {
		return own, false
	}
	if !hasDeleteDeadline(ctx) {
		left = beforeReply(left)
	}
	if left >= own {
		return own, false
	}
	return left, true
}

// callCtx is ctx ended where callBound ends this call's steps: the reads
// of the cloud a call makes while it waits end with the call, leaving it
// time to answer, not past it (D69, H14; agent run of 1.7.0: a read after
// the budget had no bound, and a call took 56 s and more). Without a
// budget it is ctx.
func callCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if t, capped := callBound(ctx, time.Duration(math.MaxInt64)); capped {
		return context.WithTimeout(ctx, t)
	}
	return ctx, func() {}
}

// callEndCtx is ctx ended with the budget of the call itself, without the
// time to answer callCtx leaves: a last read in that time. Without a
// budget it is ctx.
func callEndCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	if until, bounded := ctx.Value(callUntilKey{}).(time.Time); bounded {
		return context.WithDeadline(ctx, until)
	}
	return ctx, func() {}
}

// callRecords are the records the call itself opened (beginIntent), by
// id: its own answer says how it ended and does not name them as what an
// earlier run left (notePending).
//
// It also holds what the call has read of the directory of the records:
// the layers of one call (the question after a cut call, the held record,
// the records of another key) read it once and again only after the call
// itself wrote there — not once each.
// The holder is of one call and is not guarded: the layers of a call run
// one after another, in its goroutine.
type callRecords struct {
	ids []string
	// kept names admitted records the repeat warning also delivers.
	kept map[pendingRecordID]bool

	root    string
	pending []intent.Intent
	read    bool

	// open is the record the call opened (beginIntent), with hasOpen.
	open       intent.Intent
	openEngine *engine.Engine
	hasOpen    bool
	// held is the existing Held record this call continues (goesOn), with hasHeld.
	// Updated in place when durability markers (such as FloatingIPRetained) are
	// persisted before a retry write so cutSendOf never overwrites the file with
	// a stale copy.
	held    intent.Intent
	hasHeld bool
	// retireOnSend holds superseded open receipts approved by an explicit
	// retry_confirmation decision; they close only once the approved retry
	// completes without error (never on HTTP 4xx/5xx refusal or lost reply).
	retireOnSend []intent.Intent
	// provisionAdoptID binds a provision call to an existing VM UUID (from a
	// held or observed receipt) so it may only adopt that VM or refuse, never
	// fall back to CreateVM.
	provisionAdoptID string
	// releaseLock releases a per-target ReserveTarget lock as soon as the
	// durable sent mark is persisted on disk.
	releaseLock func()

	deleteDone bool // DELETE itself returned a successful terminal operation.

	// deletedProject, deletedNames, and deletedParent carry the cloud-verified
	// canonical project ID, name(s), and optional parent ("arg=id") read by a
	// delete planner before deletion, so settleCreatedByDelete and
	// forgetDeletedMadeFor can match the resource's real project and close an
	// earlier cut create receipt without altering the delete call's own
	// intent/journal project scope.
	deletedProject    string
	deletedNames      []string
	deletedParent     string
	deletedVisibility string
	deletedVPCIDs     []string
	resolvedTarget    string
	readOnlyPreview   bool

	// resolved is what the call has resolved of the cloud by a read that
	// more than one of its layers needs (onceACall).
	resolved map[string]resolvedOnce
}

// resolvedOnce is one result of onceACall.
type resolvedOnce struct {
	value any
	err   error
}

// onceACall is read() for the call of ctx, made once for key: the layer
// of intents resolves the resource a call names before the plan of the
// tool does, by the same resolver, and the call reads the cloud once for
// both. A call with no holder (a layer called on its own) reads each time.
// Under resolvedOnly it reads nothing: what the call has not resolved is
// errNotResolved.
func onceACall[T any](ctx context.Context, key string, read func() (T, error)) (T, error) {
	c, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok {
		if ctx.Value(resolvedOnlyKey{}) != nil {
			var zero T
			return zero, errNotResolved
		}
		return read()
	}
	if was, ok := c.resolved[key]; ok {
		v, _ := was.value.(T)
		return v, was.err
	}
	if ctx.Value(resolvedOnlyKey{}) != nil {
		var zero T
		return zero, errNotResolved
	}
	v, err := read()
	if c.resolved == nil {
		c.resolved = map[string]resolvedOnce{}
	}
	c.resolved[key] = resolvedOnce{value: v, err: err}
	return v, err
}

func isReadOnlyPreview(ctx context.Context) bool {
	if isDryRun(ctx) {
		return true
	}
	c, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	return ok && c != nil && c.readOnlyPreview
}

// pendingIn are the records of root as the call of ctx sees them: read
// once for the call, and again after forgetPending. A call with no holder
// (a layer called on its own) reads the directory.
func (r *Registry) pendingIn(ctx context.Context, root string) []intent.Intent {
	read := readPending
	if isReadOnlyPreview(ctx) {
		read = func(dir string) []intent.Intent { return intent.PendingForReadOnly(dir, r.admitRecordProject) }
	} else if r.projectBound {
		read = func(dir string) []intent.Intent { return intent.PendingFor(dir, r.admitRecordProject) }
	}
	c, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok {
		return read(intent.Dir(root))
	}
	if !c.read || c.root != root {
		c.root, c.pending, c.read = root, read(intent.Dir(root)), true
	}
	return c.pending
}

// readPending reads the records of a directory (tests count the reads of
// a call).
var readPending = intent.Pending

// forgetPending makes the next pendingIn of the call read the directory:
// the call wrote or closed a record there.
func forgetPending(ctx context.Context) {
	if c, ok := ctx.Value(callRecordsKey{}).(*callRecords); ok {
		c.read = false
	}
}

// resolvedOnlyKey marks a context in which onceACall reads nothing and
// tells only what the call has resolved already (resolvedOnly).
type resolvedOnlyKey struct{}

// errNotResolved is onceACall's answer under resolvedOnly for what the
// call has not resolved.
var errNotResolved = i18n.Err("not resolved by the call", "вызов не дал значения")

// resolvedOnly is ctx in which onceACall reads nothing (resolvedOnlyKey).
func resolvedOnly(ctx context.Context) context.Context {
	return context.WithValue(ctx, resolvedOnlyKey{}, true)
}

// markSent is told by the counter of the call's writes
// (httpretry.CountWrites) right before a write goes out, until it says the
// call is marked: the record the call opened is marked at once — a process
// killed after the write leaves the mark. A write before the record is
// opened marks nothing and does not spend the mark (false). An error: the
// mark is not written, and the write does not go out. The mark names the
// parties the call has resolved by then (parties; nil names none): what
// the write goes to, read before it as the handler read it (R-101).
func markSent(ctx context.Context, parties func() []string) (marked bool, err error) {
	c, ok := ctx.Value(callRecordsKey{}).(*callRecords)
	if !ok || !c.hasOpen {
		// Nothing to mark yet: the next write asks again.
		return false, nil
	}
	if c.open.Sent {
		return true, nil
	}
	if parties != nil {
		c.open.Parties = parties()
	}
	if c.open.SentAt.IsZero() {
		c.open.SentAt = clock.Now()
	}
	if err := intent.MarkSent(c.open); err != nil {
		c.open.SentAt = time.Time{}
		return false, err
	}
	c.open.Sent = true
	if c.releaseLock != nil {
		c.releaseLock()
		c.releaseLock = nil
	}
	return true, nil
}

// callSent tells whether the call of ctx sent a write (httpretry.Writes).
func callSent(ctx context.Context) bool {
	n, _ := httpretry.Writes(ctx)
	return n > 0
}

type callRecordsKey struct{}

// budgeted stamps a call with its start (withCallStart) and notes in its
// answer what earlier calls left.
func (r *Registry) budgeted(name string, next Handler) Handler {
	t, _ := r.Lookup(name)
	hardBudget := t.Decl.Delete.arg != "" || (t.Decl.ReserveTarget != nil && t.Decl.Irreversible)
	return func(ctx context.Context, args map[string]any) (string, bool) {
		if r.projectBound {
			if raw, ok := args["project_id"].(string); ok && !r.argRefused(name, "project_id", raw) {
				if id := projectscope.Canonical(raw); id != raw {
					args["project_id"] = id
				}
			}
		}
		note := callerOf(ctx) == nil && (!r.projectBound || ctx.Value(callRecordsKey{}) == nil)
		own := &callRecords{readOnlyPreview: t.Decl.External && !takesConsent(t)}
		ctx = context.WithValue(r.withCallStart(ctx), callRecordsKey{}, own)
		if until, bounded := ctx.Value(callUntilKey{}).(time.Time); hardBudget && bounded && !hasDeleteDeadline(ctx) {
			// Start before project checks and the consent gate. A nested call
			// inherits the same absolute deadline and caller context.
			caller := ctx
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadlineCause(ctx, until, errDeleteDeadline)
			defer cancel()
			ctx = context.WithValue(ctx, deleteDeadlineKey{}, caller)
		}
		text, isErr := next(ctx, args)
		if note {
			text = r.notePending(ctx, text, own.ids, r.callOn(name, args))
		}
		return text, isErr
	}
}

var (
	toolTemplatesOnce sync.Once
	toolTemplates     []Tool
	toolTemplateIndex map[string]int
)

func staticToolTemplates() ([]Tool, map[string]int) {
	toolTemplatesOnce.Do(func() {
		tools := registerTools()
		idx := make(map[string]int, len(tools))
		for i := range tools {
			t := &tools[i]
			// Cache derived schema and text, keeping the original declaration
			// so each registry binds built-in defaults when it is created.
			original := t.Decl
			prepareTemplate(t)
			t.Decl = original
			idx[t.Name] = i
		}
		for _, t := range embeddedTemplates {
			if _, dup := idx[t.Name]; dup {
				panic("duplicate embedded tool: " + t.Name)
			}
			idx[t.Name] = len(tools)
			tools = append(tools, t)
		}
		toolTemplates = tools
		toolTemplateIndex = idx
	})
	return toolTemplates, toolTemplateIndex
}

// prepareTemplate derives the same consent schema and descriptions for both
// sources. The original object-get contract has a closed two-key schema.
func prepareTemplate(t *Tool) {
	t.bindDecl()
	if t.Decl.RequiresConfirmPreview() && !slices.Contains(t.Decl.Untrusted.fields, "diff") {
		t.Decl.Untrusted.fields = append(slices.Clone(t.Decl.Untrusted.fields), "diff")
	}
	t.Mutating = isMutating(*t)
	t.InputSchema["additionalProperties"] = false
	if !takesConsent(*t) && !(t.Decl.External && t.Decl.Op.Kind == "") {
		// checkArgs accepts and ignores confirmed on these tools. Keep
		// it outside properties, which declares actual consent gates.
		t.InputSchema["patternProperties"] = map[string]any{"^confirmed$": true}
	}
	if t.Decl.NetworkCreate || (t.Decl.RetryReview != nil && !t.Decl.Irreversible) {
		declareRetryConfirmation(*t)
	}
	if supportsPreviewToken(t.Name) {
		declarePreviewToken(*t)
	}
	if (t.Decl.BindsPreview() && !t.Decl.RequiresConfirmPreview()) || t.Decl.Irreversible || (t.Decl.External && takesConsent(*t)) {
		declarePreviewID(*t)
	}
	if takesConsent(*t) && t.Decl.PartialConsent == nil {
		t.Description += " " + t.consentText()
	}
	t.deriveText()
	if t.Decl.External {
		return
	}
	spec := listSpecs[t.Name]
	spec.declare(t)
	noEmptyValue(t, scopeArgs...)
	noEmptyValue(t, t.Decl.Place...)
	noEmptyValue(t, t.Decl.Source...)
	noEmptyValue(t, t.Decl.Choice...)
	noEmptyValue(t, spec.own...)
	declareLegacyAliases(t)
}

// deriveText is shared by built-ins and external operations. The declaration
// owns both the CLI translation and the warning attached to both languages.
func (t *Tool) deriveText() {
	if t.UntrustedOutput = t.Decl.Untrusted.workload; t.UntrustedOutput {
		t.Description += " " + untrustedOutputNote
	}
	ru := t.Decl.RU
	t.ShortRU, t.DescriptionRU = ru.Short, ru.Long
	if t.UntrustedOutput {
		if t.DescriptionRU != "" {
			t.DescriptionRU += " "
		}
		t.DescriptionRU += untrustedOutputNoteRU
	}
	t.ArgDescriptionsRU = argDescriptionsRU(*t, ru.Args)
}

// BuiltinCommands returns just the matching CLI descriptions for early
// flag parsing. It neither creates handlers nor exposes the shared schemas.
func BuiltinCommands(match func(group, verb string) bool) []Tool {
	templates, _ := staticToolTemplates()
	var out []Tool
	for i := range templates {
		spec := templates[i].CLI
		if spec.Verb != "" && match(spec.Group, spec.Verb) {
			t := templates[i]
			t.bindTemplate()
			t.Handler = nil
			out = append(out, t)
		}
	}
	return out
}

func (t *Tool) bindTemplate() {
	t.bindDecl()
	// Deep-clone every tool's mutable schema tree and arg descriptions so
	// independent Registry instances share no maps or slices, while
	// callers that already copied Tool from this Registry still see
	// in-place SetProjectBound updates.
	t.InputSchema = deepCloneSchemaMap(t.InputSchema)
	t.ArgDescriptionsRU = maps.Clone(t.ArgDescriptionsRU)
	if t.Decl.Embedded {
		op := *t.Decl.Op
		op.InputSchema = t.InputSchema
		op.IDLists = maps.Clone(op.IDLists)
		op.ArgDescriptionsRU = maps.Clone(op.ArgDescriptionsRU)
		op.FieldNotesEN = slices.Clone(op.FieldNotesEN)
		op.FieldNotesRU = slices.Clone(op.FieldNotesRU)
		t.Decl.Op = &op
		t.Decl.IDArgs = slices.Clone(t.Decl.IDArgs)
		t.Decl.NoCompletion = maps.Clone(t.Decl.NoCompletion)
		t.Decl.CLI.Omit = maps.Clone(t.Decl.CLI.Omit)
		t.Decl.CLI.Args = slices.Clone(t.Decl.CLI.Args)
		t.CLI = t.Decl.CLI
	}
}

// NewCalls counts entries to New. RegistryBuilds also includes registries
// built directly by NewWithExternal, e.g. for signed modules.
var NewCalls, RegistryBuilds atomic.Uint64

// New builds the registry. factory is called by handlers that need an
// engine (credentials, project, region).
func New(factory EngineFactory) *Registry {
	NewCalls.Add(1)
	r, _ := NewWithExternal(factory, nil) // No external declarations can fail.
	return r
}

func newRegistry(factory EngineFactory, templates []Tool, idx map[string]int) *Registry {
	RegistryBuilds.Add(1)
	r := &Registry{
		newEngine: factory,
		tools:     slices.Clone(templates),
		byName:    idx,
		unchecked: make(map[string]Handler, len(templates)),
	}
	r.registerHandlers()
	for i := range r.tools {
		t := &r.tools[i]
		t.bindTemplate()
		if t.Decl.External && takesConsent(*t) {
			r.handlers[t.Name] = r.gated(t.Name, r.externalPlanner(*t))
		} else if t.Handler != nil {
			r.handlers[t.Name] = t.Handler
		}
		if h := r.handlers[t.Name]; h != nil {
			toolCopy := *t
			r.uncheckedTool(toolCopy, h)
			// Outermost: the fields every answer marks (markAlways), over
			// the answer every surface shows. Built lazily on first call so
			// constructing a registry for one tool does not allocate wrapper
			// chains for all others.
			u := r.unchecked[toolCopy.Name]
			name := toolCopy.Name
			var outerOnce sync.Once
			var outerHandler Handler
			wrapped := func(ctx context.Context, args map[string]any) (string, bool) {
				outerOnce.Do(func() {
					outerHandler = markAlways(r.budgeted(name, outer(toolCopy, u)))
				})
				return outerHandler(ctx, args)
			}
			r.handlers[name] = wrapped
		}
		t.Handler = r.handlers[t.Name]
	}
	// The group enum belongs to this registry as well. Build it only after
	// all declarations have been bound, including any external groups.
	r.SetServed(nil)
	return r
}

// A supplied declaration is complete. Never merge it with a built-in
// declaration, even if the name happens to have a built-in prefix.
func (t *Tool) bindDecl() {
	if reflect.ValueOf(t.Decl).IsZero() {
		t.Decl = decls[t.Name]
	}
	t.Group = t.Decl.group(t.Name)
	t.CLI = t.Decl.CLI
}

func (r *Registry) decorateTool(t Tool, h Handler) Handler {
	if t.Decl.Created.declared() || t.Decl.targetArgs() != nil {
		h = r.namedProject(t, h)
	}
	if echoed := t.Decl.EchoedArgs; echoed != nil {
		h = namedArgs(echoed, h)
	}
	if u := t.Decl.Untrusted; u.marked() {
		h = markUntrusted(u, h)
	}
	return r.commitPreviewBinding(h)
}

func (r *Registry) projectAndRefsTool(t Tool, h Handler) Handler {
	if refs := t.Decl.RefArgs; refs != nil {
		h = r.resolveRefs(refs, h)
	}
	if t.Decl.Project && !t.Decl.External {
		h = r.requireProject(h)
	}
	return h
}

// unrestricted and bound calls share the same handler. Bound calls must
// establish admission before opening a record or inspecting a repeat.
func (r *Registry) uncheckedTool(t Tool, h Handler) {
	if r.unchecked == nil {
		r.unchecked = map[string]Handler{}
	}
	var once sync.Once
	var built Handler
	r.unchecked[t.Name] = func(ctx context.Context, args map[string]any) (string, bool) {
		once.Do(func() {
			built = r.buildUncheckedTool(t, h)
		})
		return built(ctx, args)
	}
}

func (r *Registry) buildUncheckedTool(t Tool, h Handler) Handler {
	// Innermost: every policy of the call stands over the list
	// the selection is made from.
	if spec, isList := listSpecs[t.Name]; isList && spec.args() != nil {
		h = r.filtered(spec, h)
	}
	h = withCallerDeadlineMessage(h)
	var (
		plainOnce, boundOnce sync.Once
		plain, bound         Handler
	)
	next := func(ctx context.Context, args map[string]any) (string, bool) {
		ctx = withCallAuthPin(ctx)
		if r.projectBound {
			boundOnce.Do(func() {
				checked := r.boundToProjects(t, r.intended(t, r.decorateTool(t, h)))
				bound = r.admitCall(t, r.projectAndRefsTool(t, r.reconcileBoundDelete(t, checked)))
			})
			return bound(ctx, args)
		}
		plainOnce.Do(func() {
			plain = r.intended(t, r.decorateTool(t, r.projectAndRefsTool(t, h)))
			if t.Decl.External && t.Decl.Project {
				// The provider needs a project even without --allow-project.
				plain = r.admitCall(t, plain)
			}
		})
		return plain(ctx, args)
	}
	next = withCallerDeadlineMessage(next)
	if fn := t.Decl.ValidateArgs; fn != nil {
		inner := next
		next = func(ctx context.Context, args map[string]any) (string, bool) {
			if takesConsent(t) && r.stateDirUndeclared() {
				return errResult(errNoStateDir()), true
			}
			if err := fn(args); err != nil {
				return errResult(err), true
			}
			return inner(ctx, args)
		}
	}
	return checkedVMGetSelector(t.Name, checkedCreateName(t.Name, checkedExclusiveArgs(t, next)))
}

// Some handlers return errResult(ctx.Err()) when the caller's deadline
// expires during a read. Give that bare diagnostic a local-language
// message before the registry adds the request ID and other fields.
func withCallerDeadlineMessage(next Handler) Handler {
	return func(ctx context.Context, args map[string]any) (string, bool) {
		text, failed := next(ctx, args)
		if failed && ctx.Err() == context.DeadlineExceeded && text == errResult(context.DeadlineExceeded) {
			err := fmt.Errorf(i18n.T("%w", "Истекло время ожидания ответа на вызов: %w"), context.DeadlineExceeded)
			return errResult(err), true
		}
		return text, failed
	}
}

// Tools returns the tools in registration order (the order MCP advertises).
func (r *Registry) Tools() []Tool {
	return r.tools
}

// Lookup returns the tool with the given name.
func (r *Registry) Lookup(name string) (Tool, bool) {
	if i, ok := r.byName[name]; ok && i < len(r.tools) && r.tools[i].Name == name {
		return r.tools[i], true
	}
	if _, idx := staticToolTemplates(); idx != nil {
		if i, ok := idx[name]; ok && i < len(r.tools) && r.tools[i].Name == name {
			return r.tools[i], true
		}
	}
	for _, t := range r.tools {
		if t.Name == name {
			return t, true
		}
	}
	return Tool{}, false
}

// Wrap replaces the handler of the named tool with wrap(current handler),
// under the check of its arguments: a call with arguments the tool does
// not take gets that USAGE first, never a refusal of a server mode
// (--read-only, the HTTP restrictions) that reads as if the call were
// otherwise right (Grok on rc.1, G13-1). Every caller sees the new
// handler: transports, Tools/Lookup, and the in-process calls the stack
// orchestrator makes. It reports whether the tool exists. Transport
// policies (MCP over HTTP) use it; the CLI builds its own registry and is
// not affected.
func (r *Registry) Wrap(name string, wrap func(next Handler) Handler) bool {
	next, ok := r.unchecked[name]
	if !ok {
		return false
	}
	t, _ := r.Lookup(name)
	r.unchecked[name] = wrap(next)
	h := markAlways(r.budgeted(name, outer(t, r.unchecked[name])))
	r.handlers[name] = h
	for i := range r.tools {
		if r.tools[i].Name == name {
			r.tools[i].Handler = h
		}
	}
	return true
}

// SetReadOnly makes the registry act on no consent given before: a running
// stack is reported by stack_status, not advanced, since its steps would
// create resources on the consent stack_apply was given. Nor does it
// prepare a call it will not make: deploy_plan shows the plan without
// creating the deploy key or saving the plan, so it hands out no plan_id
// (break 1.2, B12-9). evo mcp --read-only sets it, and refuses every call
// that needs consent (NeedsConsent) itself (internal/mcp, H11). Call it
// before the registry serves calls.
func (r *Registry) SetReadOnly() { r.readOnly = true }

// SetProjectBound binds the registry to the project of its engines'
// configuration: a read that names no project_id and would read more than
// a project otherwise reads that project only — billing_consumption and
// billing_finops the consumption of the project, not of the whole billing
// agreement (billingClient), and the balance of the agreement is not given
// (balanceRefused); org_projects lists that project, not the
// organization's. A call in another project is the factory's to refuse,
// and so is a resource a tool names by id (Decl.IDArgs): before the handler,
// the registry finds the resource's project and asks the factory for an
// engine there (boundToProjects); a *_operation tool reads only the
// operations this registry started. evo mcp --allow-project sets it (H9),
// where the factory admits allowed projects only; org_quotas and
// iam_service_accounts with project_id stay the documented reads of other
// projects. Without it the CLI and MCP read as documented: the agreement,
// the organization, a resource by id with no check. Call it before the
// registry serves calls.
func deepCloneSchemaMap(src map[string]any) map[string]any {
	if src == nil {
		return nil
	}
	dst := make(map[string]any, len(src))
	for k, v := range src {
		dst[k] = deepCloneSchemaValue(v)
	}
	return dst
}

func deepCloneSchemaValue(v any) any {
	switch x := v.(type) {
	case nil, string, bool, int, int64, float64:
		return x
	case map[string]any:
		return deepCloneSchemaMap(x)
	case []any:
		if x == nil {
			return []any(nil)
		}
		dst := make([]any, len(x))
		for i, item := range x {
			dst[i] = deepCloneSchemaValue(item)
		}
		return dst
	case []string:
		return slices.Clone(x)
	case []int:
		return slices.Clone(x)
	case []float64:
		return slices.Clone(x)
	case []bool:
		return slices.Clone(x)
	case map[string]string:
		return maps.Clone(x)
	case []map[string]any:
		if x == nil {
			return []map[string]any(nil)
		}
		dst := make([]map[string]any, len(x))
		for i, item := range x {
			dst[i] = deepCloneSchemaMap(item)
		}
		return dst
	default:
		rv := reflect.ValueOf(v)
		switch rv.Kind() {
		case reflect.Map:
			if rv.IsNil() {
				return v
			}
			dst := reflect.MakeMapWithSize(rv.Type(), rv.Len())
			iter := rv.MapRange()
			for iter.Next() {
				val := deepCloneSchemaValue(iter.Value().Interface())
				if val == nil {
					dst.SetMapIndex(iter.Key(), reflect.Zero(rv.Type().Elem()))
				} else {
					dst.SetMapIndex(iter.Key(), reflect.ValueOf(val))
				}
			}
			return dst.Interface()
		case reflect.Slice:
			if rv.IsNil() {
				return v
			}
			dst := reflect.MakeSlice(rv.Type(), rv.Len(), rv.Len())
			for i := 0; i < rv.Len(); i++ {
				val := deepCloneSchemaValue(rv.Index(i).Interface())
				if val != nil {
					dst.Index(i).Set(reflect.ValueOf(val))
				}
			}
			return dst.Interface()
		default:
			return v
		}
	}
}

func (r *Registry) SetProjectBound() {
	r.projectBound = true
	for i := range r.tools {
		t := &r.tools[i]
		if t.Name == "stack_plan" {
			props := t.InputSchema["properties"].(map[string]any)
			props["project_id"] = withMinLength(uuidProp("Allowed project UUID for this stack. Defaults to the current project."))
			if !slices.ContainsFunc(t.Decl.IDArgs, func(a idArg) bool { return a.name == "project_id" }) {
				t.Decl.IDArgs = append(slices.Clone(t.Decl.IDArgs), idArg{name: "project_id", why: whyProjectArg})
			}
		}
		if t.Decl.RecordsChange() && len(t.Decl.targetArgs()) != 0 {
			declareRetryConfirmation(*t)
		}
	}
}

// ProjectBound reports whether MCP responses are restricted to allowed projects.
func (r *Registry) ProjectBound() bool { return r.projectBound }

// SetProjectPolicy installs the same membership policy as the engine factory,
// before serving calls.
func (r *Registry) SetProjectPolicy(p projectscope.Policy) {
	r.projects = p
	if p.Bound() {
		r.SetProjectBound()
	}
}

// ErrResult formats an error as a JSON tool result, as a handler's answer
// reads to its caller (outer: without the status of the record).
func ErrResult(err error) string { return withoutAPIStatus(errResult(err)) }

// BoolArg reads a boolean argument, def when it is absent.
func BoolArg(args map[string]any, key string, def bool) bool { return boolArg(args, key, def) }

// Groups lists the built-in groups. Registry.Groups also sees the modules
// of that registry, without adding them to any process-wide table.
func Groups() []string {
	templates, _ := staticToolTemplates()
	return groupNames(templates)
}

func (r *Registry) Groups() []string { return visibleGroups(r.tools, r.served) }

func groupNames(tools []Tool) []string { return visibleGroups(tools, nil) }

func visibleGroups(tools []Tool, served func(string) bool) []string {
	seen := map[string]bool{}
	for i := range tools {
		if tools[i].Decl.External && served != nil && !served(tools[i].Name) {
			continue
		}
		if g := tools[i].Group; g != "" {
			seen[g] = true
		}
	}
	return slices.Sorted(maps.Keys(seen))
}

// ParseToolsets parses the built-in groups for agent setup.
func ParseToolsets(groups []string) ([]string, error) {
	templates, _ := staticToolTemplates()
	return parseToolsets(groups, templates)
}

// ParseToolsets accepts explicitly named module groups of this registry.
// nil selects all built-ins. Keep "all" alongside explicit module groups
// so callers can distinguish those two selections.
func (r *Registry) ParseToolsets(groups []string) ([]string, error) {
	return parseToolsets(groups, r.tools)
}

func parseToolsets(groups []string, tools []Tool) ([]string, error) {
	externalGroup := map[string]bool{}
	for i := range tools {
		t := &tools[i]
		externalGroup[t.Group] = externalGroup[t.Group] || (t.Decl.External && !t.Decl.Embedded)
	}
	var want []string
	seen := map[string]bool{}
	var external bool
	for i, g := range groups {
		g = strings.ToLower(strings.TrimSpace(g))
		if g == "" {
			return nil, fmt.Errorf(i18n.T("empty toolset (item %d of the list)", "пустой набор инструментов (элемент %d списка)"), i+1)
		}
		if seen[g] {
			continue
		}
		isExternal, ok := externalGroup[g]
		if g != "all" && !ok {
			// Name the position only: a value typed by mistake may be a secret.
			return nil, fmt.Errorf(i18n.T("unknown toolset (item %d of the list); known: all, %s", "неизвестный набор инструментов (элемент %d списка); допустимые: all, %s"), i+1, strings.Join(groupNames(tools), ", "))
		}
		external = external || isExternal
		seen[g] = true
		want = append(want, g)
	}
	if seen["all"] && !external {
		return nil, nil
	}
	return want, nil
}

// groupPrefixes assigns the rest by name prefix.
var groupPrefixes = []struct{ prefix, group string }{
	{"vm_", "vm"},
	{"image_", "image"},
	{"disk_", "disk"},
	{"backup_", "backup"},
	{"vpc_", "vpc"},
	{"snat_", "snat"},
	{"k8s_", "k8s"},
	{"pg_", "pg"},
	{"kafka_", "kafka"},
	{"redis_", "redis"},
	{"lb_", "nlb"},
	{"tg_", "nlb"},
	{"dns_", "dns"},
	{"secret_", "secret"},
	{"ar_", "ar"},
	{"ca_", "ca"},
	{"cert_", "cert"},
	{"s3_", "s3"},
	{"billing_", "billing"},
	{"metrics_", "monitoring"},
	{"audit_", "audit"},
	{"stack_", "stack"},
}

func (d Decl) group(name string) string {
	if g := d.Group; g != "" || d.External {
		return g
	}
	for _, p := range groupPrefixes {
		if strings.HasPrefix(name, p.prefix) {
			return p.group
		}
	}
	return ""
}

// needsProject marks the context of a call of a Decl.Project tool that names no
// project itself (project_id).
type needsProject struct{}

// requireProject marks the call: engineFor then refuses an engine without
// a project. The check is where the handler builds its engine, so a
// preview or an argument refused before any engine stays as it was.
func (r *Registry) requireProject(next Handler) Handler {
	return func(ctx context.Context, args map[string]any) (string, bool) {
		if stringArg(args, "project_id") == "" {
			ctx = context.WithValue(ctx, needsProject{}, true)
		}
		return next(ctx, args)
	}
}

// engineFor builds the engine of a handler, as newEngine does; for a
// Decl.Project call with no project configured it is CONFIG_INVALID
// (errors.ProjectRequired), before any token or API request. With no key
// either, the missing key is reported first (AUTH_REQUIRED, the same exit
// code 2): it is the first step of a new setup, and 'evo configure' sets
// both, while the project hint alone led to a second refusal.
func (r *Registry) engineFor(ctx context.Context, overrides map[string]any) (*engine.Engine, error) {
	required, _ := ctx.Value(needsProject{}).(bool)
	eng, err := r.resolveProject(ctx, overrides, required)
	if err != nil {
		// Only built-ins probe the missing-key diagnostic on a missing
		// project. Module admission never asks IAM for a token.
		if eng != nil && (eng.Config.KeyID == "" || eng.Config.Secret == "") && eng.Auth != nil {
			if _, authErr := eng.Auth.Token(ctx); authErr != nil {
				return nil, authErr
			}
		}
		return nil, err
	}
	return eng, nil
}

// resolveProject applies the call's project and the local factory policy
// before authentication. Only a missing required project returns the local
// engine alongside an error, for engineFor's setup diagnostic.
func (r *Registry) resolveProject(ctx context.Context, overrides map[string]any, required bool) (*engine.Engine, error) {
	if project := callProject(ctx); project != "" && overrides["ProjectID"] == nil {
		overrides = maps.Clone(overrides)
		if overrides == nil {
			overrides = map[string]any{}
		}
		overrides["ProjectID"] = project
	}
	eng, err := r.newEngine(overrides)
	if err != nil {
		return nil, err
	}
	if required && (eng == nil || projectscope.Canonical(eng.Config.ProjectID) == "") {
		return eng, clierrors.ProjectRequired()
	}
	return eng, nil
}

type callAuthPinKey struct{}

// callAuthPin freezes the authenticated engine (credentials, subject, token)
// and project-scoped mk8s clients within a single tool call so a profile or
// account change on disk between admission, reads, POST and operation-owner
// registration cannot switch keys or lock out the original sender.
type callAuthPin struct {
	mu         sync.Mutex
	eng        *engine.Engine
	tok        string
	hasTok     bool
	sub        string
	k8sClients map[string]*mk8s.Client
}

func withCallAuthPin(ctx context.Context) context.Context {
	if callAuthPinOf(ctx) != nil {
		return ctx
	}
	return context.WithValue(ctx, callAuthPinKey{}, &callAuthPin{})
}

func callAuthPinOf(ctx context.Context) *callAuthPin {
	p, _ := ctx.Value(callAuthPinKey{}).(*callAuthPin)
	return p
}

func (p *callAuthPin) pinnedEngine() *engine.Engine {
	if p == nil {
		return nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.eng
}

func (p *callAuthPin) setEngineIfEmpty(eng *engine.Engine) {
	if p == nil || eng == nil {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.eng == nil {
		p.eng = eng
	}
}

func (p *callAuthPin) pinnedSub() (string, bool) {
	if p == nil {
		return "", false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.sub, p.hasTok
}

type profileSubjectMismatchError struct{}

func (profileSubjectMismatchError) Error() string {
	return i18n.T("profile service account does not match IAM token subject",
		"сервисный аккаунт профиля не совпадает с субъектом IAM-токена")
}

var errProfileSubjectMismatch error = profileSubjectMismatchError{}

func sameServiceAccountID(a, b string) bool {
	a, b = strings.TrimSpace(a), strings.TrimSpace(b)
	return a != "" && b != "" && strings.EqualFold(a, b)
}

// verifyProfileSubject verifies that a profile's configured ServiceAccountID
// agrees with the actual IAM token `sub` claim whenever both are present.
// A mismatch fails closed before any cloud request is sent.
func verifyProfileSubject(eng *engine.Engine, tokSub string) error {
	if eng == nil {
		return nil
	}
	cfgSA := strings.TrimSpace(eng.Config.ServiceAccountID)
	tokSub = strings.TrimSpace(tokSub)
	if cfgSA != "" && tokSub != "" && !sameServiceAccountID(cfgSA, tokSub) {
		return clierrors.Wrap(clierrors.CodeConfigInvalid,
			i18n.Tf("profile service account %s does not match the IAM token subject %s; nothing was sent",
				"сервисный аккаунт профиля %s не совпадает с субъектом IAM-токена %s; ничего не отправлено",
				quoteCloud(cfgSA), quoteCloud(tokSub)),
			i18n.T("Re-authenticate with evo login or fix the profile configuration so the key and service account match.",
				"Повторите вход через evo login или исправьте конфигурацию профиля, чтобы ключ и сервисный аккаунт совпадали."),
			errProfileSubjectMismatch)
	}
	return nil
}

// pinnedMaker returns the call's verified state.Maker without network I/O.
// Whenever a token with a decodable `sub` claim has already been pinned for
// this call and agrees with Config.ServiceAccountID, the token's verified `sub`
// is used so the sent bearer token, dedicated receipt, general intent, and
// change journal all record the exact same authenticated principal.
func pinnedMaker(ctx context.Context, eng *engine.Engine) *state.Maker {
	if eng == nil {
		return nil
	}
	if sub, ok := callAuthPinOf(ctx).pinnedSub(); ok && sub != "" {
		if verifyProfileSubject(eng, sub) != nil {
			return nil
		}
		return state.NewMaker(sub, eng.Config.KeyID)
	}
	return eng.Maker()
}

// resolveIAMSubjectChecked returns the verified IAM service-account subject
// (`sub` claim) from the pinned token or by fetching a token from eng.Auth,
// checking consistency with Config.ServiceAccountID before pinning.
func resolveIAMSubjectChecked(ctx context.Context, eng *engine.Engine) (string, error) {
	if eng == nil {
		return "", nil
	}
	pin := callAuthPinOf(ctx)
	if sub, ok := pin.pinnedSub(); ok {
		if err := verifyProfileSubject(eng, sub); err != nil {
			return "", err
		}
		return sub, nil
	}
	if eng.Auth == nil {
		return "", nil
	}
	tok, err := eng.Auth.Token(ctx)
	if err != nil {
		return "", err
	}
	sub := strings.TrimSpace(jwtSub(tok.Value))
	if err := verifyProfileSubject(eng, sub); err != nil {
		return "", err
	}
	if pin != nil {
		pin.mu.Lock()
		if !pin.hasTok {
			pin.tok = tok.Value
			pin.hasTok = true
			pin.sub = sub
		} else {
			sub = pin.sub
		}
		pin.mu.Unlock()
	}
	return sub, nil
}

// effectiveMaker returns the caller's verified state.Maker and service-account
// ID. When the IAM token provides a decodable `sub` claim, it verifies
// consistency with Config.ServiceAccountID and uses the token's verified `sub`
// so sending and attribution always name the same principal.
func effectiveMaker(ctx context.Context, eng *engine.Engine) (*state.Maker, string) {
	if eng == nil {
		return nil, ""
	}
	sub, err := resolveIAMSubjectChecked(ctx, eng)
	if errors.Is(err, errProfileSubjectMismatch) {
		return nil, ""
	}
	if sub != "" {
		return state.NewMaker(sub, eng.Config.KeyID), sub
	}
	m := eng.Maker()
	if m != nil && m.ServiceAccountID != "" {
		return m, m.ServiceAccountID
	}
	return m, ""
}

// pinnedEngineFor returns the single engine pinned for the current tool call,
// adapted to callProject(ctx) when set. If no engine has been pinned yet for
// this call, it builds one via engineFor and pins it for the rest of the call.
func (r *Registry) pinnedEngineFor(ctx context.Context) (*engine.Engine, error) {
	pin := callAuthPinOf(ctx)
	if pin == nil {
		return r.engineFor(ctx, nil)
	}
	wantProject := callProject(ctx)
	pin.mu.Lock()
	eng := pin.eng
	pin.mu.Unlock()
	if eng == nil {
		var err error
		eng, err = r.engineFor(ctx, nil)
		if err != nil || eng == nil {
			return eng, err
		}
		pin.mu.Lock()
		if pin.eng == nil {
			pin.eng = eng
		} else {
			eng = pin.eng
		}
		pin.mu.Unlock()
	}
	if wantProject != "" && projectscope.Canonical(eng.Config.ProjectID) != wantProject {
		if r.projectBound && r.projects.Bound() && !r.projects.Allows(wantProject) {
			return nil, clierrors.Wrap(clierrors.CodeConfigInvalid,
				i18n.Tf("project %s is not allowed on this server", "проект %s не разрешён на этом сервере", wantProject),
				i18n.T("Pass an allowed project_id where supported, or ask the operator to check the server configuration.", "Передайте разрешённый project_id, если инструмент его принимает, или попросите оператора проверить настройки сервера."),
				ErrProjectNotAllowed)
		}
		cp := *eng
		cp.Config.ProjectID = wantProject
		eng = &cp
	}
	if marked, _ := ctx.Value(needsProject{}).(bool); marked && eng.Config.ProjectID == "" {
		if (eng.Config.KeyID == "" || eng.Config.Secret == "") && eng.Auth != nil {
			if _, err := eng.Auth.Token(ctx); err != nil {
				return nil, err
			}
		}
		return nil, clierrors.ProjectRequired()
	}
	return eng, nil
}

// IsSensitive reports whether a tool reveals a secret and asks for consent
// although it changes nothing (Decl.Sensitive).
func IsSensitive(t Tool) bool { return t.Decl.Sensitive }

// AlwaysListed reports whether a server serves t under any --toolsets.
func AlwaysListed(t Tool) bool { return t.Decl.AlwaysListed != "" }

// SetServed tells the registry which tools the server serves (nil: all):
// the cards of agent_skill mark the rest.
func (r *Registry) SetServed(served func(name string) bool) {
	r.served = served
	if skill, ok := r.Lookup("agent_skill"); ok {
		props := skill.InputSchema["properties"].(map[string]any)
		group := props["group"].(map[string]any)
		group["enum"] = enumValues(r.Groups())
	}
}

// SetStateDir declares the directory this registry works in: the one its
// engines are built with (engine.StateDir). Every registry built with an
// engine factory declares it — the records of the calls (intent) are
// written and read there and nowhere else, whatever directory the process
// stands in and whether an engine can be built. dir comes from the build
// of evo, never from an argument of a tool.
func (r *Registry) SetStateDir(dir string) { r.stateDirOf = dir }

// StateDir returns the directory declared by SetStateDir, or "".
func (r *Registry) StateDir() string { return r.stateDirOf }

// stateDir is the directory declared by SetStateDir; false when none is.
func (r *Registry) stateDir() (string, bool) { return r.stateDirOf, r.stateDirOf != "" }

// stateDirUndeclared reports the defect of a build: a registry that can
// reach the cloud and was told no directory for the records of its calls.
func (r *Registry) stateDirUndeclared() bool { return r.newEngine != nil && r.stateDirOf == "" }

// errNoStateDir refuses a call of a registry of stateDirUndeclared. The
// reason is the one evo has for «it cannot work as it was set up»; the
// words say whose defect it is — nothing the person sets repairs it.
func errNoStateDir() error {
	return clierrors.New(clierrors.CodeConfigInvalid,
		i18n.T("evo was built without the directory of its call records: this is a defect of evo, not of your configuration",
			"evo собран без каталога записей вызовов: это дефект evo, а не вашей конфигурации"),
		i18n.T("Nothing was sent to the cloud. Report it: github.com/shatim-ops/evo-cli/issues.",
			"В облако ничего не отправлено. Сообщите об этом: github.com/shatim-ops/evo-cli/issues."))
}

// HasSideEffects reports whether a tool that takes no consent is not a
// read (Decl.SideEffects).
func HasSideEffects(t Tool) bool { return t.Decl.SideEffects != "" }

// IsDestructive reports whether a mutating tool may delete or overwrite
// data; the other mutating tools only add or change in place.
func IsDestructive(t Tool) bool {
	if t.Decl.External {
		return t.Mutating && (t.Decl.Destructive || t.Decl.Op != nil && t.Decl.Op.MutationKind == "delete")
	}
	return t.Mutating && (t.Decl.Delete.arg != "" || t.Decl.Destructive)
}

// isMutating reports whether the tool changes state in the cloud.
func isMutating(t Tool) bool {
	return takesConsent(t) && !t.Decl.Sensitive
}

// takesConsent reports whether some call of the tool needs the person's
// consent: its schema has confirmed. Those are the mutating tools and
// Decl.Sensitive tools; the schema is where the agent learns it, so it is where
// the registry reads it too.
func takesConsent(t Tool) bool {
	props, _ := t.InputSchema["properties"].(map[string]any)
	_, gated := props["confirmed"]
	return gated
}

// NeedsConsent reports whether this call of t needs confirmed=true: the
// call changes the cloud or reveals a secret, and the handler answers
// confirmation_required without it. This is the one decision behind the
// gates of the handlers and evo mcp --read-only, which refuses such a
// call whether confirmed is set or not.
func NeedsConsent(t Tool, args map[string]any) bool {
	if !takesConsent(t) {
		return false
	}
	if t.Decl.PartialConsent != nil {
		return t.Decl.PartialConsent(args)
	}
	return true
}

// AlwaysNeedsConsent reports whether every call of t needs confirmed=true
// (NeedsConsent whatever the arguments).
func AlwaysNeedsConsent(t Tool) bool {
	return takesConsent(t) && t.Decl.PartialConsent == nil
}
