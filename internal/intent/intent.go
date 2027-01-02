// SPDX-FileCopyrightText: 2026 ООО «Облачные технологии» (Cloud.ru)
// SPDX-FileContributor: Тимур Шакирбеков
// SPDX-License-Identifier: Apache-2.0

// Package intent keeps what evo is about to change in the cloud, from the
// consent until the cloud answers: a process killed in between (kill -9,
// a closed terminal, a crashed agent) leaves the intent, and the next run
// names it — the resource may exist and be billed with no record of it
// (release plan 1.8, (и); «Риск», conclusion 46; R-59, cloud-e2e 181).
//
// The receipt is a file in the data directory next to state.json:
// <data dir>/intents/<id>.json, 0600, written whole (temp file and
// rename). It holds no secret and no value of an argument but the name of
// the resource, the project and the zone: the names of the arguments, the
// tool, the surface, the pid and the key the call was sent with (its
// account and its masked Key ID, as a deployment record keeps them). A
// sibling <id>.lock identifies the active writer across processes.
package intent

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/shatim-ops/evo-cli/internal/clock"
	"github.com/shatim-ops/evo-cli/internal/config"
	clierrors "github.com/shatim-ops/evo-cli/internal/errors"
	"github.com/shatim-ops/evo-cli/internal/history"
	"github.com/shatim-ops/evo-cli/internal/i18n"
	"github.com/shatim-ops/evo-cli/internal/projectscope"
	"github.com/shatim-ops/evo-cli/internal/state"
)

// DefiniteRefusal tells an HTTP status of the API's answer that says the
// request was not carried out: a 4xx other than 408 — a request that timed
// out on the way may have been taken. The one rule of it, for the record
// of a call (OutcomeUnknown) and for a call that re-reads the resource
// after an error (the interim delta audit of 1.9; «Риск», conclusion 176,
// У5).
func DefiniteRefusal(status int) bool {
	return status >= 400 && status < 500 && status != http.StatusRequestTimeout
}

// OutcomeUnknown tells a failed write whose outcome the cloud did not
// say, so its intent stays: the call was cut (INTERRUPTED), did not reach
// the cloud's answer (API_UNREACHABLE: a transport break after the request
// may have gone), failed in the API (API_ERROR: a 5xx may follow a done
// write) or without a code. A refusal with a code (USAGE, NOT_FOUND,
// AUTH_*, API_RATE_LIMITED…) says it, and so does an answer with a status
// that is a definite refusal (DefiniteRefusal), when the caller knows it;
// a 408 leaves it unknown whatever the reason. status is
// the HTTP status of the answer, 0 when unknown — a tool's answer gives its
// reason only, and 4xx and 5xx do not part in it. One rule for the tools
// and for evo login («Риск», conclusion 46, condition 1; audit Fable 1.8,
// FB180-3).
func OutcomeUnknown(reason string, status int) bool {
	if DefiniteRefusal(status) {
		return false
	}
	if status == http.StatusRequestTimeout {
		return true
	}
	switch reason {
	case clierrors.ReasonInterrupted, clierrors.CodeAPIUnreachable, clierrors.CodeAPIError, clierrors.ReasonGeneral:
		return true
	}
	return false
}

// Intent is one call that went to the cloud and has not answered yet.
type Intent struct {
	ID   string   `json:"id"`
	Tool string   `json:"tool"`
	Args []string `json:"args,omitempty"`
	Name string   `json:"name,omitempty"`
	// External operations match on module, operation, project and target.
	// ExternalCanon contains only the sanitized projection supplied by the gate.
	External      bool            `json:"external,omitempty"`
	Module        string          `json:"module,omitempty"`
	Version       string          `json:"version,omitempty"`
	Operation     string          `json:"operation,omitempty"`
	TargetID      string          `json:"target_id,omitempty"`
	TokenSource   string          `json:"token_source,omitempty"`
	ExternalCanon json.RawMessage `json:"canon,omitempty"`
	// Target is the resource a call on an existing one names, as
	// «argument=id» (vm_id=…): a delete, a resize. Not a secret.
	Target string `json:"target,omitempty"`
	// Parties are the other resources the change acts on that the call
	// named by a name or an address, as evo resolved them before the
	// call went out («argument=id», sorted): the VM a disk is attached
	// to, the group a port is opened in. A name may later resolve to
	// another resource, and a call there is another call (R-101). Nil in
	// a record of evo before them, or of a call that resolves none.
	Parties []string `json:"parties,omitempty"`
	// ProjectID is the project the request names. A call that addresses
	// its resource by id and sends no project has none: the write lands
	// where the resource is, which the call's project does not tell (R-82).
	ProjectID string `json:"project_id,omitempty"`
	Zone      string `json:"zone,omitempty"`
	// Visibility distinguishes resource visibility scopes that share a list
	// endpoint and name namespace (e.g. "public" vs "private" DNS zones).
	Visibility string `json:"visibility,omitempty"`
	// LinkedVPCID records the VPC linked at creation time for VPC-scoped
	// resources (e.g. a private DNS zone).
	LinkedVPCID string `json:"linked_vpc_id,omitempty"`
	// Key is the key the call was sent with: a read by id answers for the
	// resource only with the key that saw it (state.Maker.Other). Nil in a
	// record of evo before 1.9.
	Key *state.Maker `json:"key,omitempty"`
	// KeyFingerprint identifies a raw access key for local recovery when no service account ID is available.
	KeyFingerprint string `json:"key_fingerprint,omitempty"`
	// KeyAuthDigest proves possession of the paired access key secret for local
	// manual receipt review without storing raw credentials on disk.
	KeyAuthDigest string `json:"key_auth_digest,omitempty"`
	// S3Endpoint and S3Principal identify the canonical Object Storage endpoint
	// and a non-secret hash of the S3 access key for S3 tool receipts.
	S3Endpoint  string `json:"s3_endpoint,omitempty"`
	S3Principal string `json:"s3_principal,omitempty"`
	// S3VersionID records the object version returned by a versioned S3 upload,
	// so an unversioned delete (or delete marker) does not settle that version.
	S3VersionID string `json:"s3_version_id,omitempty"`
	// Evidence for an accepted operation. Keep its verified parent separate
	// from Target, which identifies the resource for recovery and history.
	AcceptedID          string `json:"accepted_id,omitempty"`
	AcceptedParent      string `json:"accepted_parent,omitempty"`
	AcceptedOperation   string `json:"accepted_operation,omitempty"`
	VerificationPending bool   `json:"verification_pending,omitempty"`
	OperationMAC        []byte `json:"operation_mac,omitempty"`
	// Note is what the next run says of the intent when the words of a
	// call that the cloud did not answer do not fit it (evo login killed
	// after its key: findings ledger 1.8, № 37); "" for a tool's call.
	Note      string    `json:"note,omitempty"`
	Surface   string    `json:"surface"`
	PID       int       `json:"pid"`
	StartedAt time.Time `json:"started_at"`
	// SentAt records when the first write was durably marked (MarkSent).
	SentAt time.Time `json:"sent_at,omitempty"`
	// EndedAt records when a returned call was kept with an unknown outcome (End).
	EndedAt time.Time `json:"ended_at,omitempty"`
	// ObservedAt records the first post-termination observation of a crashed or
	// timestamp-less receipt under the create lock so its visibility window has
	// a durable conservative start across restarts.
	ObservedAt time.Time `json:"observed_at,omitempty"`
	// OwnerLock identifies receipts whose active writer must hold the OS
	// lock for this ID. Reusing its PID cannot acquire that lock.
	OwnerLock bool `json:"owner_lock,omitempty"`
	// Held tells a call that ended at its time limit with the operation
	// still going (its answer named the same tool as the next step): the
	// record stays until a call of that step ends the operation, and
	// StartedAt is when the operation began — the limit of its repeats
	// counts from there, not from each repeat (release plan 1.9, «Намерение
	// D92 держит запись, пока операция идёт»).
	Held bool `json:"held,omitempty"`
	// Print tells the same call again from another call of the tool on
	// the same resource (a rule of a security group, a kubectl): the hash
	// of the record's id and of the arguments that make the call what it
	// is (Canon). The values are not written — an argument may hold what
	// the file must not; the id in the hash only keeps two records of the
	// same call from showing it by an equal print, it is no defence of a
	// value. "" in a record of evo before the print: such a record is
	// told by its name and target.
	Print string `json:"print,omitempty"`
	// MadeFingerprint lets a later observer publish the same create receipt
	// without storing the original arguments or reconstructing them from a list.
	MadeFingerprint string `json:"made_fingerprint,omitempty"`
	// Ended tells a call that returned with the record kept: its outcome
	// is not known, and it is no longer in flight. A record without it
	// whose process lives is a call that has not returned (InFlight).
	Ended bool `json:"ended,omitempty"`
	// Sent tells a call whose first write went out: it is marked right
	// before that write is sent (MarkSent), so a process killed after it
	// leaves the mark.
	Sent bool `json:"sent,omitempty"`
	// Counts tells a record of a call whose every write marks it (Sent)
	// before it goes out: such a record of a call that is no longer in
	// flight, not ended and without Sent is of a call killed before it
	// sent anything, and no reader keeps it (Pending; «Риск», conclusion
	// 187, У2). A record without it — of evo before the mark — is kept as
	// it was (У6).
	Counts bool `json:"counts,omitempty"`
	// Machine is the machine the call ran on (thisMachine): a pid tells
	// a process only there. A directory of state may be shared — a volume
	// of containers, a network disk — and a call that runs on another
	// machine looks dead here: only a record of this machine is dropped as
	// one that sent nothing («Риск», conclusion 187, У2-3). A hash, not
	// the name of the host: the file names nothing of the machine.
	Machine string `json:"machine,omitempty"`
	// FloatingIPRetained records that an earlier incomplete VM delete observed a
	// billed floating IP left in the project (for example with release_ip=false
	// or a user-owned address). It keeps create receipts open when a later retry
	// finishes deleting the VM after detachment, without authorizing FIP deletion.
	FloatingIPRetained bool `json:"floating_ip_retained,omitempty"`
	// RetainedFloatingIPIDs lists specific floating IP IDs observed as retained
	// on an earlier incomplete VM delete.
	RetainedFloatingIPIDs []string `json:"retained_floating_ip_ids,omitempty"`
	// RetainedFloatingIPUnknown records that an earlier incomplete VM delete
	// observed an unidentified/unconfirmed floating IP or failed to verify
	// floating IPs, so releasing known IDs alone cannot clear the remainder.
	RetainedFloatingIPUnknown bool `json:"retained_floating_ip_unknown,omitempty"`
	// CutSend is when a call that went on with this held operation sent
	// its write again and was cut before the answer: the operation's
	// resource may have been changed once more, and the next call asks
	// rather than sends a third time («Риск», conclusion 177, У13). Zero
	// when no such send was cut.
	CutSend time.Time `json:"cut_send,omitempty"`
	// Canon is the canonical form of the arguments Print is made of; not
	// saved. The caller sets it before Open and keeps it for Settle.
	Canon []byte `json:"-"`
	// TrimSelectors lists argument names whose surrounding whitespace is
	// trimmed in Canon; not saved. SettleRecords uses it to match pre-trimming
	// receipts whose Print was hashed with the untrimmed selector stored in
	// Name or Target, while still verifying the exact SHA-256 Print.
	TrimSelectors []string `json:"-"`
	// Dir is the directory the intent was read from (Pending); not saved.
	Dir               string `json:"-"`
	activeAtRead      bool
	otherActiveAtRead bool
}

// thisMachine is the mark of the machine evo runs on: a hash of its host
// name; "" when the system does not tell it — then no record is taken
// for one of this machine.
func thisMachine() string {
	host, err := os.Hostname()
	if err != nil || host == "" {
		return ""
	}
	sum := sha256.Sum256([]byte("evo-machine\x00" + host))
	return hex.EncodeToString(sum[:8])
}

// printOf is the print of the arguments canon in the record id.
func printOf(id string, canon []byte) string {
	h := sha256.New()
	h.Write([]byte(id))
	h.Write([]byte{0})
	h.Write(canon)
	return hex.EncodeToString(h.Sum(nil))
}

// SameCall tells that in is a record of a call with the arguments canon:
// by its print. A record without a print (evo before the print) is told by
// the caller, by its name and target.
func (in Intent) SameCall(canon []byte) bool {
	return in.Print != "" && canon != nil && in.Print == printOf(in.ID, canon)
}

// sameCallForSettle checks whether in's cryptographic Print matches done.Canon,
// or—strictly for arguments declared in done.TrimSelectors—reproduces in.Print
// when substituting in's own untrimmed selector value from in.Target or in.Name
// whose trimmed value equals the normalized argument in done.Canon.
func (in Intent) sameCallForSettle(done Intent) bool {
	if in.SameCall(done.Canon) {
		return true
	}
	if in.Print == "" || done.Canon == nil || len(done.TrimSelectors) == 0 {
		return false
	}
	var base map[string]json.RawMessage
	if json.Unmarshal(done.Canon, &base) != nil || len(base) == 0 {
		return false
	}
	tryReplace := func(arg, rawVal string) bool {
		rawArg, ok := base[arg]
		if !ok {
			return false
		}
		var curVal string
		if json.Unmarshal(rawArg, &curVal) != nil {
			return false
		}
		if rawVal == curVal || strings.TrimSpace(rawVal) != strings.TrimSpace(curVal) {
			return false
		}
		encoded, err := json.Marshal(rawVal)
		if err != nil {
			return false
		}
		cand := make(map[string]json.RawMessage, len(base))
		for k, v := range base {
			cand[k] = v
		}
		cand[arg] = encoded
		canon, err := json.Marshal(cand)
		if err != nil {
			return false
		}
		return in.SameCall(canon)
	}
	if targArg, targVal, ok := strings.Cut(in.Target, "="); ok && slices.Contains(done.TrimSelectors, targArg) {
		if tryReplace(targArg, targVal) {
			return true
		}
	}
	if in.Name != "" {
		for _, sel := range done.TrimSelectors {
			if tryReplace(sel, in.Name) {
				return true
			}
		}
	}
	return false
}

func sameTarget(a, b string, trimSelectors []string) bool {
	if a == b {
		return true
	}
	argA, valA, okA := strings.Cut(a, "=")
	argB, valB, okB := strings.Cut(b, "=")
	if !okA || !okB || argA != argB {
		return false
	}
	if len(trimSelectors) > 0 && slices.Contains(trimSelectors, argA) {
		valA = strings.TrimSpace(valA)
		valB = strings.TrimSpace(valB)
		if valA == valB {
			return true
		}
	}
	return projectscope.IsUUID(valA) && projectscope.IsUUID(valB) && strings.EqualFold(valA, valB)
}

// KeyFingerprint returns the SHA-256 fingerprint of a raw access key ID for
// local owner verification when no service account ID is available.
func KeyFingerprint(keyID string) string {
	if keyID == "" {
		return ""
	}
	sum := sha256.Sum256([]byte(keyID))
	return hex.EncodeToString(sum[:])
}

// KeyAuthDigest returns an HMAC-SHA256 digest proving possession of both keyID
// and secret for local manual receipt review. It returns "" when either value
// is empty.
func KeyAuthDigest(keyID, secret string) string {
	if keyID == "" || secret == "" {
		return ""
	}
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte("evo-intent-owner-v1:"))
	mac.Write([]byte(keyID))
	return hex.EncodeToString(mac.Sum(nil))
}

// SameMaker proves the same principal from an account ID or a complete key
// fingerprint. Display masks are insufficient to establish identity.
func (in Intent) SameMaker(cur *state.Maker, fingerprint string) bool {
	if in.Key == nil || cur == nil {
		return false
	}
	if in.Key.ServiceAccountID != "" && cur.ServiceAccountID != "" {
		return projectscope.SameResourceID(in.Key.ServiceAccountID, cur.ServiceAccountID)
	}
	return fingerprint != "" && in.KeyFingerprint == fingerprint
}

// DifferentMaker detects a known different key even when two stored display
// masks happen to match. Legacy records without fingerprints use the mask and
// account information available at the time.
func (in Intent) DifferentMaker(cur *state.Maker, fingerprint string) bool {
	if in.Key != nil && cur != nil && in.Key.ServiceAccountID != "" && cur.ServiceAccountID != "" {
		return !projectscope.SameResourceID(in.Key.ServiceAccountID, cur.ServiceAccountID)
	}
	if in.KeyFingerprint != "" && fingerprint != "" {
		return in.KeyFingerprint != fingerprint
	}
	return in.Key.Other(cur)
}

// InFlight reports whether the opener still owns the call. A reader of an
// unsent receipt remembers a live owner, which could still mark its send.
func (in Intent) InFlight() bool {
	switch {
	case in.Ended || in.Held:
		return false
	case in.OpenedHere() || in.otherActiveAtRead:
		return true
	case in.OwnerLock:
		return ownerBusy(in.Dir, in.ID)
	case in.PID == os.Getpid():
		return false
	}
	return in.legacyInFlight()
}

// openHere are the ids of the records this process opened (Open) whose
// call has not ended them (End, Hold, Close).
var openHere = struct {
	sync.RWMutex
	files map[string]*os.File
}{files: map[string]*os.File{}}

func releaseOwner(in Intent) {
	openHere.Lock()
	defer openHere.Unlock()
	file := recordPath(in.Dir, in.ID)
	if f := openHere.files[file]; f != nil {
		f.Close()
		delete(openHere.files, file)
	}
}

func openedHereLive(dir, id string) bool {
	openHere.RLock()
	defer openHere.RUnlock()
	return openHere.files[recordPath(dir, id)] != nil
}

// OpenedHere reports whether this process held the file open when it was
// read or still owns the call. A reader can defer its notification until
// the call returns, even if the call ends while the directory is scanned.
func (in Intent) OpenedHere() bool {
	if in.activeAtRead {
		return true
	}
	return openedHereLive(in.Dir, in.ID)
}

// MarkSent marks the record in as a call whose write goes out (Sent). An
// error: the mark is not written, and the write must not go out — the
// record would say, after a kill, that nothing was sent.
func MarkSent(in Intent) error {
	in.Sent = true
	if in.SentAt.IsZero() {
		in.SentAt = clock.Now()
	}
	if err := write(in); err != nil {
		return notWritten(in.Dir, err)
	}
	return nil
}

// MarkAccepted checkpoints a successful send before the first verification GET.
// The owner still holds the call lock. A cancelled request must not interrupt
// the local commit, even if cancellation raced the HTTP response.
func MarkAccepted(_ context.Context, in Intent) error {
	in.Sent, in.VerificationPending = true, true
	return checkpoint(in)
}

// checkpoint serializes final snapshots with acceptance. A caller may still
// have the copy returned by Open. Never replace a newer proof with that copy,
// or recreate a receipt already removed by a confirmed settlement.
func checkpoint(in Intent) error {
	if in.Dir == "" || !validID(in.ID) {
		return os.ErrInvalid
	}
	root, err := OpenExistingIntentsRoot(in.Dir)
	if err != nil {
		return err
	}
	defer root.Close()
	// The sending goroutine owns the exclusive call lock through its
	// final checkpoint. Only a later update needs the metadata lock.
	if !openedHereLive(in.Dir, in.ID) {
		lock, err := acquireReceiptMetaLock(root, in.Dir, in.ID, 0)
		if err != nil {
			return err
		}
		defer lock.Close()
	}
	cur, err := readReceiptInRoot(root, in.Dir, in.ID+".json", in.ID)
	if err != nil {
		return err
	}
	if cur.Sent {
		in.Sent = true
	}
	if !cur.SentAt.IsZero() {
		in.SentAt = cur.SentAt
	}
	if in.Sent && in.SentAt.IsZero() {
		in.SentAt = clock.Now()
	}
	if cur.AcceptedID != "" {
		in.AcceptedID = cur.AcceptedID
	}
	if cur.AcceptedOperation != "" {
		in.AcceptedOperation = cur.AcceptedOperation
	}
	// Enriching a receipt with a newly discovered ID changes the signed
	// message. A stale snapshot may not pair the new ID with the old MAC.
	if len(cur.OperationMAC) > 0 && (in.AcceptedID == cur.AcceptedID || len(in.OperationMAC) == 0 || bytes.Equal(in.OperationMAC, cur.OperationMAC)) {
		in.AcceptedID = cur.AcceptedID
		in.OperationMAC = cur.OperationMAC
	}
	if cur.VerificationPending {
		in.VerificationPending = true
		in.AcceptedParent = cur.AcceptedParent
		in.Name, in.Target, in.ProjectID = cur.Name, cur.Target, cur.ProjectID
		in.Key, in.KeyFingerprint = cur.Key, cur.KeyFingerprint
	}
	return writeInRoot(root, in)
}

// LeaveSent releases the owner after a local storage error. Rename may
// already have succeeded, so neither retry the write nor remove the file.
func LeaveSent(in Intent, out history.Outcome) {
	defer releaseOwner(in)
	out.Result = history.Unknown
	journal(in, out)
}

const maxReceiptLockAttempts = 16

type lockIdentityError struct{}

func (lockIdentityError) Error() string {
	return i18n.T("receipt lock file identity could not be verified", "не удалось подтвердить подлинность файла блокировки квитанции")
}

// ErrLockIdentity is returned when a receipt metadata lock cannot be verified
// to refer to the current directory entry after bounded retries.
var ErrLockIdentity error = lockIdentityError{}

type cleanupPendingError struct{}

func (cleanupPendingError) Error() string {
	return i18n.T("could not remove abandoned unsent intent receipt", "не удалось удалить брошенную неотправленную квитанцию намерения")
}

// ErrCleanupPending is returned by PendingForChecked when one or more abandoned
// unsent receipts could not be removed from disk.
var ErrCleanupPending error = cleanupPendingError{}

type receiptReadError struct{}

func (receiptReadError) Error() string {
	return i18n.T("could not read intent receipt", "не удалось прочитать квитанцию намерения")
}

// ErrReceiptRead is joined into errors returned by ReadRecords when the intents
// directory was opened and scanned, but at least one receipt file could not be
// read or parsed. All valid receipts read from the directory are still returned.
var ErrReceiptRead error = receiptReadError{}

var (
	// receiptCloseWait bounds how long a non-owner close waits for a short
	// concurrent MarkObserved write to release <id>.meta.lock.
	receiptCloseWait = 5 * time.Second
	// sameLockFile compares lock file identities; tests override it to exercise
	// bounded identity verification failure deterministically.
	sameLockFile = os.SameFile
)

const receiptMetaLockPoll = 5 * time.Millisecond

// lockFileUntil acquires an exclusive non-blocking OS lock on f, polling with
// a single reusable timer until the deadline channel done closes or jsonName
// disappears. Returning on timeout leaves no background goroutine running and
// lets the caller close f immediately.
func lockFileUntil(done <-chan struct{}, intentsRoot *os.Root, jsonName string, f *os.File) error {
	select {
	case <-done:
		return config.ErrLocked
	default:
	}
	poll := time.NewTimer(receiptMetaLockPoll)
	defer poll.Stop()
	for {
		select {
		case <-done:
			return config.ErrLocked
		case <-poll.C:
		}
		if _, statErr := intentsRoot.Lstat(jsonName); errors.Is(statErr, os.ErrNotExist) {
			return os.ErrNotExist
		}
		err := config.LockFile(f)
		if !errors.Is(err, config.ErrLocked) {
			return err
		}
		poll.Reset(receiptMetaLockPoll)
	}
}

// acquireReceiptMetaLock locks <id>.meta.lock exclusively inside the verified
// intentsRoot — kept separate from the owner lock <id>.lock so maintenance and
// cleanup never look like a live owning call to concurrent readers. It verifies
// that the locked handle still refers to the current regular directory entry at
// <id>.meta.lock. When wait > 0, it polls non-blocking OS lock acquisition
// bounded by wait and stops early if <id>.json is gone.
func acquireReceiptMetaLock(intentsRoot *os.Root, dir, id string, wait time.Duration) (*os.File, error) {
	if intentsRoot == nil || dir == "" || !validID(id) {
		return nil, os.ErrInvalid
	}
	jsonName := id + ".json"
	lockName := id + ".meta.lock"
	lockPath := filepath.Join(dir, lockName)
	var done <-chan struct{}
	if wait > 0 {
		ch := make(chan struct{})
		timer := time.AfterFunc(wait, func() { close(ch) })
		defer timer.Stop()
		done = ch
	}
	for range maxReceiptLockAttempts {
		if wait > 0 {
			if _, err := intentsRoot.Lstat(jsonName); errors.Is(err, os.ErrNotExist) {
				return nil, os.ErrNotExist
			}
		}
		if info, err := intentsRoot.Lstat(lockName); err == nil && !info.Mode().IsRegular() {
			return nil, &os.PathError{Op: "open", Path: lockPath, Err: os.ErrInvalid}
		} else if err != nil && !errors.Is(err, os.ErrNotExist) {
			return nil, err
		}
		var lockFile *os.File
		err := config.YieldingToReaders(func() error {
			var openErr error
			lockFile, openErr = openOrCreateLockFile(intentsRoot, lockName)
			return openErr
		})
		if err != nil {
			return nil, err
		}
		err = config.LockFile(lockFile)
		if errors.Is(err, config.ErrLocked) && wait > 0 {
			err = lockFileUntil(done, intentsRoot, jsonName, lockFile)
		}
		if err != nil {
			_ = lockFile.Close()
			if errors.Is(err, config.ErrLocked) && wait > 0 {
				if _, statErr := intentsRoot.Lstat(jsonName); errors.Is(statErr, os.ErrNotExist) {
					return nil, os.ErrNotExist
				}
			}
			return nil, err
		}
		openedInfo, statErr := lockFile.Stat()
		pathInfo, lstatErr := intentsRoot.Lstat(lockName)
		if statErr == nil && lstatErr == nil && openedInfo.Mode().IsRegular() && pathInfo.Mode().IsRegular() && sameLockFile(openedInfo, pathInfo) {
			return lockFile, nil
		}
		_ = lockFile.Close()
		if wait > 0 {
			if _, jErr := intentsRoot.Lstat(jsonName); errors.Is(jErr, os.ErrNotExist) {
				return nil, os.ErrNotExist
			}
		}
	}
	return nil, ErrLockIdentity
}

// markObservedWrite writes the updated receipt in MarkObserved; tests override
// it to synchronize inter-process race ordering deterministically.
var markObservedWrite = writeInRoot

// MarkObserved records the first time a terminated receipt without a known
// outcome timestamp was observed under the receipt metadata lock, giving its
// visibility window a durable conservative start across process restarts.
// Re-reading the current receipt from disk under lock ensures a stale snapshot
// never overwrites a newer outcome or resurrects a closed receipt.
func MarkObserved(in Intent, at time.Time) (Intent, error) {
	if in.Dir == "" || !validID(in.ID) {
		return in, os.ErrInvalid
	}
	if openedHereLive(in.Dir, in.ID) {
		return in, config.ErrLocked
	}
	intentsRoot, err := OpenExistingIntentsRoot(in.Dir)
	if err != nil {
		return Intent{}, err
	}
	defer intentsRoot.Close()
	jsonName := in.ID + ".json"
	if _, err := readReceiptInRoot(intentsRoot, in.Dir, jsonName, in.ID); err != nil {
		return Intent{}, err
	}
	lockFile, err := acquireReceiptMetaLock(intentsRoot, in.Dir, in.ID, 0)
	if err != nil {
		return in, err
	}
	cur, err := readReceiptInRoot(intentsRoot, in.Dir, jsonName, in.ID)
	if err != nil {
		_ = lockFile.Close()
		if errors.Is(err, os.ErrNotExist) {
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		}
		return Intent{}, err
	}
	defer lockFile.Close()
	cur.Dir = in.Dir
	if openedHereLive(in.Dir, in.ID) {
		return cur, config.ErrLocked
	}
	if !cur.Ended && !cur.Held {
		if cur.OwnerLock && ownerBusy(in.Dir, in.ID) {
			return cur, config.ErrLocked
		}
		if !cur.OwnerLock && cur.PID != os.Getpid() && cur.legacyInFlight() {
			return cur, config.ErrLocked
		}
	}
	if cur.Held || (cur.Ended && !cur.EndedAt.IsZero()) || !cur.ObservedAt.IsZero() {
		return cur, nil
	}
	cur.ObservedAt = at
	if err := markObservedWrite(intentsRoot, cur); err != nil {
		return cur, err
	}
	return cur, nil
}

// HoldCut keeps the record in of a cut call whose change goes on as the
// operation evo goes on with (Held), marked as the cut send it is
// (CutSend at at): the call that waits for it opens no record of its own,
// and the trace of the cut send outlives the wait. Its line: unknown.
func HoldCut(in Intent, at time.Time) {
	journal(in, history.Outcome{Result: history.Unknown})
	in.Held, in.CutSend = true, at
	_ = write(in)
}

// MarkCutSend marks the held record in with a send of its operation that
// was cut at at (CutSend).
func MarkCutSend(in Intent, at time.Time) {
	in.CutSend = at
	_ = write(in)
}

// MarkFloatingIPRetainedInfo durably records retained floating IP IDs and
// whether any unidentified/unconfirmed remainder was observed before VM
// deletion.
func MarkFloatingIPRetainedInfo(in Intent, ids []string, unknown bool) error {
	in.FloatingIPRetained = true
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !slices.ContainsFunc(in.RetainedFloatingIPIDs, func(existing string) bool {
			return projectscope.SameResourceID(existing, id)
		}) {
			in.RetainedFloatingIPIDs = append(in.RetainedFloatingIPIDs, id)
		}
	}
	if unknown || len(in.RetainedFloatingIPIDs) == 0 {
		in.RetainedFloatingIPUnknown = true
	}
	if err := write(in); err != nil {
		return notWritten(in.Dir, err)
	}
	return nil
}

// SetFloatingIPRetainedInfo replaces the retained floating IP ID list and
// unknown flag on a delete intent and writes it durably.
func SetFloatingIPRetainedInfo(in Intent, ids []string, unknown bool) error {
	in.FloatingIPRetained = true
	var cleaned []string
	for _, id := range ids {
		id = strings.TrimSpace(id)
		if id == "" {
			continue
		}
		if !slices.ContainsFunc(cleaned, func(existing string) bool {
			return projectscope.SameResourceID(existing, id)
		}) {
			cleaned = append(cleaned, id)
		}
	}
	in.RetainedFloatingIPIDs = cleaned
	in.RetainedFloatingIPUnknown = unknown || len(cleaned) == 0
	if err := write(in); err != nil {
		return notWritten(in.Dir, err)
	}
	return nil
}

// KeepFloatingIPRetained updates the open receipt with its retained floating IP
// set (preserving original StartedAt, project, and owner) and records out in
// the journal once the receipt update succeeds.
func KeepFloatingIPRetained(in Intent, ids []string, unknown bool, out history.Outcome) error {
	if err := SetFloatingIPRetainedInfo(in, ids, unknown); err != nil {
		return err
	}
	journal(in, out)
	return nil
}

// RecordOutcome appends out to the journal for in without modifying or removing
// the open receipt file on disk.
func RecordOutcome(in Intent, out history.Outcome) {
	journal(in, out)
}

// End marks the record in as a call that returned with its outcome not
// known: the record stays, and a later call of the same may settle it.
// Its line is unknown, with what out says of the answer (its code).
func End(in Intent, out history.Outcome) {
	defer releaseOwner(in)
	out.Result = history.Unknown
	journal(in, out)
	in.Ended = true
	if in.EndedAt.IsZero() {
		in.EndedAt = clock.Now()
	}
	_ = checkpoint(in)
}

// Keep records out in the journal while keeping the receipt open as ended for
// follow-up cleanup (for example, a deleted VM whose retained floating IP
// remains to be verified or released).
func Keep(in Intent, out history.Outcome) {
	defer releaseOwner(in)
	journal(in, out)
	in.Ended = true
	_ = checkpoint(in)
}

// Dir is the directory of the intents of root's data directory: the calls
// of the tools, which the folder's state follows.
func Dir(root string) string { return filepath.Join(config.DataDir(root), "intents") }

// ConfigDir is the directory of the intents of the configuration directory:
// what belongs to the profiles, not to a folder — evo login's key (№ 37,
// «Риск», conclusion 75: a login in one folder, doctor in another). ""
// when there is no configuration directory.
func ConfigDir() string {
	if d := config.Dir(); d != "" {
		return filepath.Join(d, "intents")
	}
	return ""
}

// Dirs are the directories of intents a run in root reads: the folder's
// and the configuration's.
func Dirs(root string) []string {
	out := []string{Dir(root)}
	if c := ConfigDir(); c != "" && c != out[0] {
		out = append(out, c)
	}
	return out
}

// Begin writes in before the call goes out and returns the end of it:
// done writes the line of out and removes the file — or keeps it (End),
// when keep: the outcome is not known and the next run names it. An
// error means nothing was written: the caller refuses the call before it
// goes out.
func Begin(dir string, in Intent) (done func(out history.Outcome, keep bool), err error) {
	rec, err := Open(dir, in)
	if err != nil {
		return nil, err
	}
	return func(out history.Outcome, keep bool) {
		if keep {
			End(rec, out)
			return
		}
		Close(rec, out)
	}, nil
}

// Open writes in as Begin does and returns the record written, with its
// id and directory: Close removes it, Hold keeps it as an operation that
// goes on.
func Open(dir string, in Intent) (Intent, error) {
	return openRecord(dir, in, write)
}

func openRecord(dir string, in Intent, publish func(Intent) error) (Intent, error) {
	intentsRoot, err := OpenIntentsRoot(dir)
	if err != nil {
		return Intent{}, notWritten(dir, err)
	}
	defer intentsRoot.Close()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return Intent{}, notWritten(dir, err)
	}
	in.ID, in.Dir = hex.EncodeToString(b[:]), dir
	in.OwnerLock = true
	if in.Machine == "" {
		in.Machine = thisMachine()
	}
	if in.Canon != nil {
		in.Print = printOf(in.ID, in.Canon)
	}
	sort.Strings(in.Args)
	sort.Strings(in.Parties)
	if in.PID == os.Getpid() && !in.Ended && !in.Held {
		f, err := in.lockOwner(intentsRoot)
		if err != nil {
			return Intent{}, notWritten(dir, err)
		}
		openHere.Lock()
		openHere.files[recordPath(dir, in.ID)] = f
		openHere.Unlock()
	}
	if err := publish(in); err != nil {
		if in.OpenedHere() {
			releaseOwner(in)
			_ = removeInRoot(intentsRoot, dir, in.ID, ".lock")
		}
		return Intent{}, notWritten(dir, err)
	}
	return in, nil
}

// write writes the record in whole (temp file and rename) inside the verified
// intents root.
func write(in Intent) error {
	if in.Dir == "" || !validID(in.ID) {
		return os.ErrInvalid
	}
	intentsRoot, err := OpenIntentsRoot(in.Dir)
	if err != nil {
		return err
	}
	defer intentsRoot.Close()
	return writeInRoot(intentsRoot, in)
}

// DurableSyncFile and DurableSyncDir flush intent receipt files and directory
// entries to durable storage. Tests may replace them to inject sync faults.
var (
	DurableSyncFile = func(f *os.File) error { return f.Sync() }
	DurableSyncDir  = config.SyncDir
)

// needsDurableSync reports whether writing in represents a crash-critical
// checkpoint that must be fsynced (file + directory) before returning.
// An initial pre-send open (Counts && !Sent with no durable metadata) precedes
// any cloud write and is followed by a durable MarkSent before the first HTTP
// write leaves the process.
func needsDurableSync(in Intent) bool {
	return in.VerificationPending || in.External || !in.Counts || in.Sent || in.Ended || in.Held || in.FloatingIPRetained ||
		in.AcceptedID != "" || in.AcceptedOperation != "" || !in.ObservedAt.IsZero() || !in.CutSend.IsZero()
}

func writeInRoot(root *os.Root, in Intent) error {
	if root == nil || !validID(in.ID) {
		return os.ErrInvalid
	}
	durable := needsDurableSync(in)
	data, err := json.MarshalIndent(in, "", "  ")
	if err != nil {
		return err
	}
	// The sanitized argument projection can still be large. Never send
	// under a receipt the next process cannot read.
	if in.External && len(data) > maxIntentFileBytes {
		return os.ErrInvalid
	}
	var suffix [8]byte
	if _, err := rand.Read(suffix[:]); err != nil {
		return err
	}
	name := in.ID + ".json"
	tmpName := "." + name + "." + hex.EncodeToString(suffix[:]) + ".tmp"
	f, err := config.CreatePrivateFileInRoot(root, tmpName)
	if err != nil {
		return err
	}
	defer root.Remove(tmpName)
	if _, err := f.Write(data); err != nil {
		_ = f.Close()
		return err
	}
	if durable {
		syncFile := DurableSyncFile
		if syncFile == nil {
			syncFile = func(f *os.File) error { return f.Sync() }
		}
		if err := syncFile(f); err != nil {
			_ = f.Close()
			return err
		}
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := config.YieldingToReaders(func() error {
		return root.Rename(tmpName, name)
	}); err != nil {
		return err
	}
	if durable && in.Dir != "" {
		syncDir := DurableSyncDir
		if syncDir == nil {
			syncDir = config.SyncDir
		}
		if err := syncDir(in.Dir); err != nil {
			return err
		}
	}
	return nil
}

// Hold keeps the record in as an operation that goes on (Held), as the
// caller names it now: by the resource its next step names — a call that
// named a VM by name goes on by its id. A record that cannot be rewritten
// stays as it was written — a cut call, which is what the next run then
// says of it. Its line is unknown — the operation has not ended — with
// what out says of the answer: the resource, the operation.
func Hold(in Intent, out history.Outcome) {
	defer releaseOwner(in)
	out.Result = history.Unknown
	journal(in, out)
	in.Held = true
	_ = checkpoint(in)
}

// notWritten is the refusal of a call whose intent could not be written:
// a local error, the call not sent (CONFIG_INVALID, code 2) — the same
// for a tool's call and for evo login («Риск», conclusion 75).
func notWritten(dir string, err error) error {
	return clierrors.Wrap(clierrors.CodeConfigInvalid,
		i18n.Tf("could not write what evo is about to do to %s (%v); nothing was sent to the cloud",
			"не удалось записать, что evo собирается сделать, в %s (%v); в облако ничего не отправлено", dir, err),
		i18n.Tf("Make %s writable (evo keeps there what a cut call may have left in the cloud), then repeat the call.",
			"Сделайте каталог %s доступным для записи (evo хранит там, что мог оставить в облаке прерванный вызов) и повторите вызов.", filepath.Dir(dir)), err)
}

// CheckWritable verifies that dir can accept intent records without creating
// dir or leaving files behind. When dir already exists, it probes creating and
// removing a file inside dir. When dir does not exist yet, it probes creating
// a temporary subdirectory in the nearest existing ancestor and a file inside
// that subdirectory — matching both subdirectory-creation and file-creation
// rights (distinct on Windows: FILE_ADD_SUBDIRECTORY vs FILE_ADD_FILE). Used
// before asking for consent so a call that cannot record its intent is refused
// before the question (#2517).
func CheckWritable(dir string) error {
	root, exists, err := openProbeRoot(dir)
	if err != nil {
		return notWritten(dir, err)
	}
	defer root.Close()
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return notWritten(dir, err)
	}
	name := ".evo-probe-" + hex.EncodeToString(b[:])
	if err := probeWritable(exists, name, rootProbeOps(root)); err != nil {
		return notWritten(dir, err)
	}
	return nil
}

// openProbeRoot opens the target directory (exists=true) or its nearest
// existing ancestor (exists=false) for writability probing without creating
// missing directories, rejecting symlinks and Windows reparse points on
// dataDir or intents consistently with OpenExistingIntentsRoot.
func openProbeRoot(dir string) (*os.Root, bool, error) {
	if root, err := OpenExistingIntentsRoot(dir); err == nil {
		return root, true, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, false, err
	}
	clean := filepath.Clean(dir)
	dataDir := filepath.Dir(clean)
	parentDir := filepath.Dir(dataDir)
	dataBase := filepath.Base(dataDir)
	if parentDir != dataDir && dataBase != "." && dataBase != ".." {
		parentRoot, err := os.OpenRoot(parentDir)
		if err == nil {
			dataRoot, subErr := openExistingSubdir(parentRoot, dataDir, dataBase)
			parentRoot.Close()
			if subErr == nil {
				return dataRoot, false, nil
			}
			if !errors.Is(subErr, os.ErrNotExist) {
				return nil, false, subErr
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, false, err
		}
	}
	probeDir, _, err := existingParentDir(parentDir)
	if err != nil {
		return nil, false, err
	}
	root, err := os.OpenRoot(probeDir)
	if err != nil {
		return nil, false, err
	}
	return root, false, nil
}

type probeOps struct {
	createFile  func(name string) (func() error, error)
	removeEntry func(name string) error
	mkdir       func(name string) error
	openSubdir  func(name string) (probeOps, func() error, error)
}

func rootProbeOps(root *os.Root) probeOps {
	return probeOps{
		createFile: func(name string) (func() error, error) {
			f, err := config.CreatePrivateFileInRoot(root, name)
			if err != nil {
				return nil, err
			}
			return f.Close, nil
		},
		removeEntry: root.Remove,
		mkdir: func(name string) error {
			return config.MkdirPrivateInRoot(root, name)
		},
		openSubdir: func(name string) (probeOps, func() error, error) {
			sub, err := root.OpenRoot(name)
			if err != nil {
				return probeOps{}, nil, err
			}
			return rootProbeOps(sub), sub.Close, nil
		},
	}
}

func probeWritable(exists bool, name string, ops probeOps) error {
	if exists {
		closeFile, err := ops.createFile(name)
		if err != nil {
			return err
		}
		return finishProbe(closeFile, func() error { return ops.removeEntry(name) })
	}
	if err := ops.mkdir(name); err != nil {
		return err
	}
	subOps, closeSub, err := ops.openSubdir(name)
	if err != nil {
		cleanupErr := finishProbe(func() error { return nil }, func() error { return ops.removeEntry(name) })
		return errors.Join(err, cleanupErr)
	}
	fileName := name + "-file"
	var fileErr error
	if closeFile, cerr := subOps.createFile(fileName); cerr != nil {
		fileErr = cerr
	} else {
		fileErr = finishProbe(closeFile, func() error { return subOps.removeEntry(fileName) })
	}
	dirErr := finishProbe(closeSub, func() error { return ops.removeEntry(name) })
	return errors.Join(fileErr, dirErr)
}

func finishProbe(closeFile, removeFile func() error) error {
	closeErr := closeFile()
	removeErr := removeFile()
	if removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
		if retryErr := removeFile(); retryErr == nil {
			removeErr = nil
		} else {
			removeErr = errors.Join(removeErr, retryErr)
		}
	}
	return errors.Join(closeErr, removeErr)
}

func existingParentDir(dir string) (string, bool, error) {
	clean := filepath.Clean(dir)
	cur := clean
	for {
		info, err := os.Lstat(cur)
		if err == nil {
			if info.IsDir() {
				return cur, cur == clean, nil
			}
			if info.Mode()&os.ModeSymlink != 0 {
				if target, serr := os.Stat(cur); serr == nil && target.IsDir() {
					return cur, cur == clean, nil
				}
			}
			return "", false, errors.New(i18n.T("not a directory", "не каталог"))
		}
		if !errors.Is(err, os.ErrNotExist) {
			return "", false, err
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", false, err
		}
		cur = parent
	}
}

// idForm is the form of the id begin gives a record: its file's name.
var idForm = regexp.MustCompile(`^[0-9a-f]{16}$`)

// validID tells an id of evo's own form.
func validID(id string) bool { return idForm.MatchString(id) }

// recordPath is the file of the record id in dir; "" for an id not of
// evo's form — the path of a removal is never built from what a file says
// (FB180-1, R-67: the project directory comes with git clone).
func recordPath(dir, id string) string {
	if !validID(id) {
		return ""
	}
	return filepath.Join(dir, id+".json")
}

// Pending are the intents of root, oldest first. A record is read only in
// evo's form: a regular file named by an id of evo's, whose content names
// the same id; anything else is skipped, not read — a link, another name,
// another id (FB180-1).
//
// A record of a call that sent nothing and will not (Counts, not Sent,
// not in flight, not ended) is removed, not returned: the request did
// not go out, so there is nothing to look for. Its age does not matter.
// It has no line in the journal: nothing was changed, and no end of it
// was written (a call killed before its first write).
func Pending(dir string) []Intent {
	return PendingFor(dir, nil)
}

// PendingFor selects projects before sorting or cleaning up abandoned calls.
func PendingFor(dir string, admit func(string) bool) []Intent {
	out, _ := PendingForChecked(dir, admit)
	return out
}

func isAbandonedUnsent(in Intent) bool {
	return !in.VerificationPending && in.AcceptedOperation == "" && in.AcceptedID == "" && in.Counts && !in.Sent && !in.Ended && !in.Held && in.Machine != "" && in.Machine == thisMachine() && !in.InFlight()
}

// PendingForChecked preserves readable receipts and reports an incomplete
// scan even when a different, abandoned record also failed cleanup.
func PendingForChecked(dir string, admit func(string) bool) ([]Intent, error) {
	all, readErr := ReadRecords(dir, admit)
	if readErr != nil && !errors.Is(readErr, ErrReceiptRead) {
		return nil, readErr
	}
	var out []Intent
	var cleanupErr error
	for _, in := range all {
		if isAbandonedUnsent(in) {
			if rmErr := in.removeFiles(); rmErr != nil && cleanupErr == nil {
				cleanupErr = errors.Join(ErrCleanupPending, rmErr)
			}
			continue
		}
		out = append(out, in)
	}
	return out, errors.Join(readErr, cleanupErr)
}

// PendingForCheckedReadOnly selects projects and filters out abandoned unsent
// calls without removing files or creating lock files on disk, preserving
// directory boundary and receipt read errors (including ErrReceiptRead). A
// missing directory returns nil, nil.
func PendingForCheckedReadOnly(dir string, admit func(string) bool) ([]Intent, error) {
	all, err := ReadRecords(dir, admit)
	if err != nil && !errors.Is(err, ErrReceiptRead) {
		return nil, err
	}
	var out []Intent
	for _, in := range all {
		if isAbandonedUnsent(in) {
			continue
		}
		out = append(out, in)
	}
	return out, err
}

// PendingForReadOnly returns the same pending intents as PendingFor without
// removing abandoned unsent receipts or creating any lock files on disk.
func PendingForReadOnly(dir string, admit func(string) bool) []Intent {
	out, _ := PendingForCheckedReadOnly(dir, admit)
	return out
}

// Foreign are the files of dir that look like records (*.json) but are
// not of evo's form: evo neither reads nor removes them, and doctor names
// them («Риск», conclusion 88: a record skipped silently hides a planted
// one). The names are the directory's, not evo's.
func Foreign(dir string) []string {
	_, foreign := scan(dir, nil, nil)
	return foreign
}

// maxIntentFileBytes bounds a single intent receipt file read from disk so a
// large or corrupted file cannot exhaust memory.
const maxIntentFileBytes = 64 * 1024

// ReadRecords distinguishes a missing journal from one whose entries cannot
// be enumerated or read. Reservations must know which earlier sends are present.
func ReadRecords(dir string, admit func(string) bool) ([]Intent, error) {
	return readRecords(nil, dir, admit)
}

// ReadRecordsContext is ReadRecords with context cancellation checked before
// opening the directory and between entries.
func ReadRecordsContext(ctx context.Context, dir string, admit func(string) bool) ([]Intent, error) {
	var check func() error
	if ctx != nil {
		check = ctx.Err
	}
	return readRecords(check, dir, admit)
}

func readRecords(check func() error, dir string, admit func(string) bool) ([]Intent, error) {
	if check != nil {
		if err := check(); err != nil {
			return nil, err
		}
	}
	journal, err := OpenExistingIntentsRoot(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer journal.Close()
	if check != nil {
		if err := check(); err != nil {
			return nil, err
		}
	}
	entries, err := fs.ReadDir(journal.FS(), ".")
	if err != nil {
		return nil, err
	}
	out, _, err := scanEntriesCheck(check, journal, dir, entries, admit, nil)
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartedAt.Before(out[j].StartedAt) })
	if err != nil {
		if check != nil && check() != nil {
			return nil, err
		}
		err = errors.Join(ErrReceiptRead, err)
	}
	return out, err
}

// ProjectlessIDs supplies the anonymous journal count. These records must
// never enter the sorted pending inventory or abandoned-record cleanup.
func ProjectlessIDs(dir string) []string {
	records, _ := scan(dir, func(project string) bool { return strings.TrimSpace(project) == "" }, nil)
	ids := make([]string, 0, len(records))
	for _, in := range records {
		ids = append(ids, in.ID)
	}
	return ids
}

// LegacyCalls reads only the projectless records matching an already resolved
// operation. It neither sorts nor cleans up the shared directories.
func LegacyCalls(dir, tool, name, target string) []Intent {
	records, _ := scan(dir, func(project string) bool { return strings.TrimSpace(project) == "" }, func(in Intent) bool {
		return in.Tool == tool && in.Name == name && in.Target == target
	})
	return records
}

// scan reads dir once: the records of evo's form, and the paths of the
// other *.json files.
func scan(dir string, admit func(string) bool, match func(Intent) bool) (out []Intent, foreign []string) {
	journal, err := OpenExistingIntentsRoot(dir)
	if err != nil {
		return nil, nil
	}
	defer journal.Close()
	entries, err := fs.ReadDir(journal.FS(), ".")
	if err != nil {
		return nil, nil
	}
	out, foreign, _ = scanEntries(journal, dir, entries, admit, match)
	return out, foreign
}

func scanEntries(journal *os.Root, dir string, entries []os.DirEntry, admit func(string) bool, match func(Intent) bool) (out []Intent, foreign []string, readErr error) {
	return scanEntriesCheck(nil, journal, dir, entries, admit, match)
}

func scanEntriesCheck(check func() error, journal *os.Root, dir string, entries []os.DirEntry, admit func(string) bool, match func(Intent) bool) (out []Intent, foreign []string, readErr error) {
	for _, e := range entries {
		if check != nil {
			if err := check(); err != nil {
				return out, foreign, err
			}
		}
		id, ok := strings.CutSuffix(e.Name(), ".json")
		if !ok {
			continue
		}
		file := filepath.Join(dir, e.Name())
		if !e.Type().IsRegular() {
			foreign = append(foreign, file)
			if readErr == nil {
				readErr = &os.PathError{Op: "open", Path: file, Err: os.ErrInvalid}
			}
			continue
		}
		if !validID(id) {
			foreign = append(foreign, file)
			continue
		}
		openHere.RLock()
		in, err := readReceiptInRoot(journal, dir, e.Name(), id)
		in.activeAtRead = openHere.files[file] != nil
		openHere.RUnlock()
		if err == nil {
			in.Dir = dir
			in, err = in.snapshotOwnerInRoot(journal, e.Name())
		}
		if err != nil {
			// Close may remove the receipt between ReadDir and either read.
			if !errors.Is(err, os.ErrNotExist) {
				if _, replaced := errors.AsType[*config.FileReplacedError](err); !replaced {
					foreign = append(foreign, file)
				}
				if readErr == nil {
					readErr = err
				}
			}
			continue
		}
		if (admit == nil || admit(in.ProjectID)) && (match == nil || match(in)) {
			out = append(out, in)
		}
	}
	return out, foreign, readErr
}

func readReceiptInRoot(root *os.Root, dir, name, id string) (Intent, error) {
	var in Intent
	f, err := openReceiptInRoot(root, dir, name)
	// MarkSent publishes by rename. If it replaced a regular file during
	// open, repeat the complete no-follow check on the new inode once.
	if _, replaced := errors.AsType[*config.FileReplacedError](err); replaced {
		f, err = openReceiptInRoot(root, dir, name)
	}
	if err != nil {
		return in, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, maxIntentFileBytes+1))
	if err != nil {
		return in, err
	}
	if len(data) > maxIntentFileBytes {
		return in, config.ErrFileTooLarge
	}
	if err := json.Unmarshal(data, &in); err != nil {
		return in, err
	}
	if in.External {
		in.Canon = in.ExternalCanon
	}
	if in.ID != id || strings.TrimSpace(in.Tool) == "" {
		return in, os.ErrInvalid
	}
	return in, nil
}

func (in Intent) snapshotOwnerInRoot(root *os.Root, name string) (Intent, error) {
	if in.activeAtRead || in.Ended || in.Held || (!in.Counts && !in.Sent) {
		return in, nil
	}
	in.otherActiveAtRead = in.InFlight()
	if in.otherActiveAtRead {
		return in, nil
	}
	if !in.Sent && !in.OwnerLock && in.PID != os.Getpid() && processAlive(in.PID) {
		// A PID or wall-clock comparison cannot prove that the original
		// writer sent nothing. Keep its outcome unknown.
		in.Counts = false
		return in, nil
	}
	// The owner may have updated or closed the receipt and exited after the
	// first read. Re-read so callers observe its final state rather than a
	// stale in-flight snapshot.
	final, err := readReceiptInRoot(root, in.Dir, name, in.ID)
	final.Dir = in.Dir
	return final, err
}

// Settle removes the earlier intents of the same call as done: a later
// call of it answered, so what the cut one did is now known to that call —
// an existing resource by the name (D49), a new one, or «already deleted»
// (D26). The same call is the same tool in the same project with the same
// arguments (SameCall): another rule of the same security group is another
// call, and its answer says nothing of this one; nor does a call of the
// same arguments whose resolved target or parties differ (R-101). A record
// without a print (evo before the print) is the same call by its name or its
// target, as it was. Only a record that began no later than done and is not
// in flight is removed: the answer of one of two calls in flight says
// nothing of the other, whose record must outlive it (the interim delta
// audit of 1.9, FB19I-13 and FB19I-34; «Риск», conclusion 177, У4, У6 and У8). An
// operation going on (Held) is not a cut call: the call that ends it
// closes it. A record another key left is kept and returned: the key of
// done may not see what that key changed — its «already deleted» is a 404
// of its own view, not the outcome of the cut call (R-82, «Риск»,
// conclusion 128). A record with a print and no key is of a call whose
// key was not known: no repeat settles it. Each record removed gets the
// line out: what the call that settled it says of the cut one — the
// caller's to tell (found with the id it made, removed, unknown).
// When sameProject is set, cleanup requires an admitted project and a known
// matching key. A nil predicate preserves unrestricted settlement.
func Settle(dir string, done Intent, out history.Outcome, sameProject func(string) bool) (kept []Intent) {
	_, kept = SettleRecords(dir, done, out, sameProject)
	return kept
}

// SettleRecords removes the earlier intents of the same call as done and
// returns both the settled records and any records kept for another key.
func SettleRecords(dir string, done Intent, out history.Outcome, sameProject func(string) bool) (settled, kept []Intent) {
	return SettleRecordsWithIDs(dir, done, out, sameProject, false, nil)
}

// SettleRecordsWithIDs behaves like SettleRecords and may resolve a legacy
// create record's resource ID via acceptedID when AcceptedID was not stored on
// the intent file. When requireByID is true (e.g. a nameless create that may
// carry input-only targets such as image_id), settlement requires a terminal
// non-error outcome, a matching AcceptedID, and a positive SameMaker match.
func SettleRecordsWithIDs(dir string, done Intent, out history.Outcome, sameProject func(string) bool, requireByID bool, acceptedID func(Intent) string) (settled, kept []Intent) {
	namelessByID := requireByID || (done.Name == "" && done.Target == "")
	if out.CleanupPending || (namelessByID && done.AcceptedID == "") {
		return nil, nil
	}
	// A terminal delete can settle a prior send to the same target.
	// Nameless creates still require a confirmed create or lookup by ID.
	deleted := !namelessByID && (out.Result == history.Deleted || out.Result == history.AlreadyDeleted)
	terminal := deleted || out.Result == history.Found || out.Result == history.Changed || out.Result == history.Created
	if (namelessByID || done.AcceptedID != "") && (out.Reason != "" || !terminal) {
		return nil, nil
	}
	for _, in := range PendingFor(dir, sameProject) {
		if in.ID == done.ID || in.Tool != done.Tool || (sameProject == nil && in.ProjectID != done.ProjectID) {
			continue
		}
		if in.S3Endpoint != "" || done.S3Endpoint != "" || in.S3Principal != "" || done.S3Principal != "" {
			if in.S3Endpoint == "" || in.S3Endpoint != done.S3Endpoint || in.S3Principal == "" || in.S3Principal != done.S3Principal {
				continue
			}
		}
		if namelessByID {
			inID := in.AcceptedID
			if inID == "" && acceptedID != nil {
				inID = acceptedID(in)
			}
			if inID == "" || !projectscope.SameResourceID(inID, done.AcceptedID) {
				continue
			}
		} else if in.AcceptedID != "" && done.AcceptedID != "" && !projectscope.SameResourceID(in.AcceptedID, done.AcceptedID) {
			continue
		}
		if in.Print != "" {
			// The same arguments are the same call only on the same
			// resources: a name may resolve to another resource now (a
			// group renamed and its name taken by a new one, a VM's name
			// given to another VM), and the outcome there says nothing
			// of the cut call (R-101).
			if !in.sameCallForSettle(done) ||
				in.Target != "" && done.Target != "" && !sameTarget(in.Target, done.Target, done.TrimSelectors) ||
				in.Parties != nil && done.Parties != nil && !slices.Equal(in.Parties, done.Parties) {
				continue
			}
			// A tool that names no resource in its arguments (such as deploy)
			// settles only an earlier identical call without a distinct target
			// (allowing the recordAcceptedVM fallback target vm_id=<AcceptedID>).
			gotTargetID, isVMTarget := strings.CutPrefix(in.Target, "vm_id=")
			if namelessByID && done.Target == "" && ((in.Name != "" && in.Name != done.Name) || (in.Target != "" && !(isVMTarget && projectscope.SameResourceID(gotTargetID, done.AcceptedID)))) {
				continue
			}
		} else {
			if namelessByID {
				continue
			}
			nameMatch := in.Name == done.Name || (len(done.TrimSelectors) > 0 && strings.TrimSpace(in.Name) == strings.TrimSpace(done.Name))
			if !nameMatch || !sameTarget(in.Target, done.Target, done.TrimSelectors) {
				continue
			}
		}
		if in.Key.Other(done.Key) || in.DifferentMaker(done.Key, done.KeyFingerprint) || ((sameProject != nil || namelessByID) && !in.SameMaker(done.Key, done.KeyFingerprint)) {
			kept = append(kept, in)
			continue
		}
		if in.VerificationPending || in.StartedAt.After(done.StartedAt) || in.Held || in.InFlight() || in.FloatingIPRetained || (in.Print != "" && in.Key == nil) {
			continue
		}
		if Close(in, out) == nil {
			settled = append(settled, in)
		}
	}
	return settled, kept
}

// Close removes the intent in: what the call did is now known, and out
// says it — the line of the journal is written first, once removal ownership
// is established. Returns an error without writing a completion journal line
// or removing the receipt if the intents directory boundary or metadata lock
// cannot be verified, and propagates any permanent error removing <id>.json
// (treating os.ErrNotExist as already removed).
func Close(in Intent, out history.Outcome) error {
	return closeIntent(in, out, false)
}

// CloseWithDurableJournal closes the intent like Close, except that a failure
// appending the outcome line to the journal aborts before removing <id>.json
// and returns the error so the receipt stays open until the journal evidence
// is durably persisted.
func CloseWithDurableJournal(in Intent, out history.Outcome) error {
	return closeIntent(in, out, true)
}

func closeIntent(in Intent, out history.Outcome, requireJournal bool) error {
	defer releaseOwner(in)
	if in.Dir == "" || !validID(in.ID) {
		return nil
	}
	intentsRoot, err := OpenExistingIntentsRoot(in.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer intentsRoot.Close()
	if openedHereLive(in.Dir, in.ID) {
		if err := journalLine(in, out, requireJournal); err != nil {
			return err
		}
		removeErr := removeInRoot(intentsRoot, in.Dir, in.ID, ".json")
		releaseOwner(in)
		if removeErr != nil {
			return removeErr
		}
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
		return nil
	}
	jsonName := in.ID + ".json"
	if _, err := intentsRoot.Lstat(jsonName); errors.Is(err, os.ErrNotExist) {
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
		return nil
	}
	lockFile, err := acquireReceiptMetaLock(intentsRoot, in.Dir, in.ID, receiptCloseWait)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
			return nil
		}
		return err
	}
	if _, err := intentsRoot.Lstat(jsonName); errors.Is(err, os.ErrNotExist) {
		_ = lockFile.Close()
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		return nil
	}
	if err := journalLine(in, out, requireJournal); err != nil {
		_ = lockFile.Close()
		return err
	}
	return removeReceiptFiles(intentsRoot, in.Dir, in.ID, lockFile)
}

// RemoveSettled removes an open receipt file whose terminal outcome was already
// persisted to the journal (for example after an earlier unlink or sync failed),
// without writing a duplicate journal line. Before unlinking the receipt file,
// it re-confirms durability of the journal files and directory so a repeat call
// after a Sync failure never deletes the last local evidence while EIO persists.
func RemoveSettled(in Intent) error {
	defer releaseOwner(in)
	if in.Dir == "" || !validID(in.ID) {
		return nil
	}
	intentsRoot, err := OpenExistingIntentsRoot(in.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer intentsRoot.Close()
	if openedHereLive(in.Dir, in.ID) {
		if err := history.SyncJournalDurable(history.DirOf(in.Dir)); err != nil {
			return err
		}
		removeErr := removeInRoot(intentsRoot, in.Dir, in.ID, ".json")
		releaseOwner(in)
		if removeErr != nil {
			return removeErr
		}
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
		return nil
	}
	jsonName := in.ID + ".json"
	if _, err := intentsRoot.Lstat(jsonName); errors.Is(err, os.ErrNotExist) {
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
		return nil
	}
	lockFile, err := acquireReceiptMetaLock(intentsRoot, in.Dir, in.ID, receiptCloseWait)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
			return nil
		}
		return err
	}
	if _, err := intentsRoot.Lstat(jsonName); errors.Is(err, os.ErrNotExist) {
		_ = lockFile.Close()
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		return nil
	}
	if err := history.SyncJournalDurable(history.DirOf(in.Dir)); err != nil {
		_ = lockFile.Close()
		return err
	}
	return removeReceiptFiles(intentsRoot, in.Dir, in.ID, lockFile)
}

// CloseErr removes the intent in like Close and returns any error deleting its
// local intent files so callers can log or retry cleanup.
func CloseErr(in Intent, out history.Outcome) error {
	return Close(in, out)
}

// Discard removes an open intent receipt without writing a history journal line.
// Used when a call stopped at a fresh confirmation_required preview before
// sending any write, or when a repeated no-mutation call reuses an existing
// open cleanup receipt.
func Discard(in Intent) {
	defer releaseOwner(in)
	in.removeFiles()
}

// journal writes the line of what is known now of the record in, before
// the record changes: a process killed between the two leaves the line
// and the record, not neither («Риск», conclusion 296, У4). A line that
// cannot be written is said once on stderr, and the record changes as it
// would: a journal that fails leaves no intent hanging. A record not of
// evo's form (its id) has no line: it is no record of a call.
func journal(in Intent, out history.Outcome) {
	_ = journalLine(in, out, false)
}

func journalLine(in Intent, out history.Outcome, require bool) error {
	if !validID(in.ID) || in.Dir == "" {
		return nil
	}
	surface := in.Surface
	if surface == "" {
		surface = "mcp"
	}
	l := history.Line{Time: clock.Now().UTC().Format(time.RFC3339), Tool: in.Tool, Surface: surface,
		ProjectID: in.ProjectID, Zone: in.Zone, Name: in.Name, Target: in.Target,
		CreateReceipt: out.CreateReceipt, Kind: out.Kind, Parent: out.Parent, ResourceID: out.ResourceID, Outcome: out.Result, Reason: out.Reason, OperationID: out.OperationID,
		IntentID: in.ID, JobID: out.JobID, StateDir: stateDirOf(in.Dir), Key: in.Key}
	if out.Kind == "disk" || in.Tool == "snat_create" || in.Tool == "dns_record_create" || in.Tool == "vpc_route_create" ||
		in.Tool == "snat_delete" || in.Tool == "dns_record_delete" || in.Tool == "vpc_route_delete" {
		l.KeyFingerprint = in.KeyFingerprint
	}
	fn := appendLine
	if require && reflect.ValueOf(appendLine).Pointer() == reflect.ValueOf(history.Append).Pointer() {
		fn = history.AppendDurable
	}
	if err := fn(history.DirOf(in.Dir), l); err != nil {
		if require {
			return err
		}
		config.Warn(i18n.Tf("the journal of changes in %s got no line of %s (%v); the call is as it answered",
			"в журнал изменений %s не записана строка %s (%v); вызов — как он ответил", history.DirOf(in.Dir), in.Tool, err))
	}
	return nil
}

// appendLine writes a line of the journal; tests see the order of a line
// and its record through it.
var appendLine = history.Append

// stateDirOf is the folder of state of the records of dir: the root of
// its data directory; "" for the configuration's (evo login).
func stateDirOf(dir string) string {
	data := filepath.Dir(dir)
	if c := config.Dir(); c != "" && filepath.Clean(c) == filepath.Clean(data) {
		return ""
	}
	return filepath.Dir(data)
}

// removeReceiptFiles deletes <id>.json while holding <id>.meta.lock, releases
// the lock handle (required on Windows before unlinking .meta.lock), and
// removes both .meta.lock and .lock when <id>.json was removed or absent.
// Tests override it to synchronize inter-process race ordering deterministically.
var removeReceiptFiles = defaultRemoveReceiptFiles

// beforeRemoveReceipt runs immediately before unlinking a receipt file; tests
// override it to assert lock ordering deterministically.
var beforeRemoveReceipt = func(dir, id, suffix string) {}

// removeReceiptFile removes name inside root; tests override it to inject
// deterministic unlink failures.
var removeReceiptFile = func(root *os.Root, name string) error {
	return root.Remove(name)
}

// removeHook, when non-nil in tests, intercepts file removal to inject
// cross-platform filesystem errors without OS skips.
var removeHook func(string) error

func defaultRemoveReceiptFiles(intentsRoot *os.Root, dir, id string, lockFile *os.File) error {
	err := removeInRoot(intentsRoot, dir, id, ".json")
	_ = lockFile.Close()
	if err != nil {
		return err
	}
	_ = removeInRoot(intentsRoot, dir, id, ".meta.lock")
	_ = removeInRoot(intentsRoot, dir, id, ".lock")
	return nil
}

func (in Intent) removeFiles() error {
	if in.Dir == "" || !validID(in.ID) {
		return nil
	}
	intentsRoot, err := OpenExistingIntentsRoot(in.Dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		return err
	}
	defer intentsRoot.Close()
	jsonName := in.ID + ".json"
	if _, err := intentsRoot.Lstat(jsonName); errors.Is(err, os.ErrNotExist) {
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
		_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
		return nil
	}
	lockFile, err := acquireReceiptMetaLock(intentsRoot, in.Dir, in.ID, receiptCloseWait)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".lock")
			_ = removeInRoot(intentsRoot, in.Dir, in.ID, ".meta.lock")
			return nil
		}
		return err
	}
	return removeReceiptFiles(intentsRoot, in.Dir, in.ID, lockFile)
}

// removeInRoot accepts only an ID of evo's form and unlinks <id><suffix>
// strictly inside the verified root. os.ErrNotExist is treated as already
// removed; any other storage error is returned.
func removeInRoot(root *os.Root, dir, id, suffix string) error {
	if !validID(id) {
		return nil
	}
	beforeRemoveReceipt(dir, id, suffix)
	name := id + suffix
	// A concurrent read of the record by another call blocks the
	// removal on Windows: it is retried (config.YieldingToReaders).
	err := config.YieldingToReaders(func() error {
		if removeHook != nil {
			return removeHook(filepath.Join(dir, name))
		}
		return removeReceiptFile(root, name)
	})
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}
