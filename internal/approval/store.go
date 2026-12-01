package approval

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"time"

	"github.com/hollis-labs/cerberus/internal/audit"
)

// Event types, one per transition.
const (
	EventRequested = "requested"
	EventDecided   = "decided"
	EventExpired   = "expired"
	EventConsumed  = "consumed"
	EventRevoked   = "revoked"
	// EventReanchored marks where the daemon took up a store whose chain
	// was broken: events after it chain from it and are trusted again.
	EventReanchored = "reanchored"
	// EventUsed is one use of a grant (a session or window approval, P3-5),
	// which, unlike a once approval, is not spent by it.
	EventUsed = "used"
	// EventAcked is the operator acknowledging a break-glass use's
	// follow-up (P3-5b).
	EventAcked = "acked"
	// EventApproveRecorded is one approve, short of the last, on an
	// approval asking for more than one approver (Approval.Approvers): it
	// is added to Approval.Approvals and the approval stays pending.
	//
	// Multi-approver in the event file, additive only: an approval asking
	// for N > 1 approvers carries approvers: N on its requested event; each
	// approve before the N-th is an approve_recorded event, and the N-th is
	// an ordinary decided event, which approves it as before (and is its
	// Decision). Every one carries its own decision and seal, and Consume
	// and a grant's use verify all of them and count their distinct
	// deciders (DeciderKey). A deny is an ordinary decided event at any
	// point. An approval with one approver is written exactly as before:
	// no approvers field, one decided event, no approvals. approve_recorded
	// is not restrictive, so past a broken chain it is not applied, like
	// any approve; a build that does not know it reports it and skips it,
	// so the approval never reaches approved there on fewer approves.
	EventApproveRecorded = "approve_recorded"
)

// Event is one line of the store: a transition of one approval, hash-chained
// to the line before it like the audit log. The chain makes an edit
// evident; it does not make the store trustworthy, because anything that can
// write the file can rebuild the chain (§0).
type Event struct {
	V          int       `json:"v"`
	Seq        uint64    `json:"seq"`
	Time       time.Time `json:"time"`
	Type       string    `json:"type"`
	ApprovalID string    `json:"approval_id"`

	// Approval is the whole request, on a requested event.
	Approval *Approval `json:"approval,omitempty"`
	// Decision is the decision, on a decided event.
	Decision *Decision `json:"decision,omitempty"`
	// OperationID links a consumed event to the audit intent of the
	// operation it let through.
	OperationID string `json:"operation_id,omitempty"`
	// Note is why an expired event expired an approval before its time.
	Note string `json:"note,omitempty"`

	PrevHash string `json:"prev_hash"`
	Hash     string `json:"hash"`
}

const eventVersion = 1

// Errors a transition refuses with. The broker's callers code them.
var (
	ErrNotFound       = errors.New("no such approval")
	ErrNotPending     = errors.New("the approval is not pending")
	ErrNotApproved    = errors.New("the approval is not approved")
	ErrExpired        = errors.New("the approval has expired")
	ErrArgsMismatch   = errors.New("the call's arguments are not the ones approved")
	ErrOtherOperation = errors.New("the approval is for another operation")
	ErrOtherPrincipal = errors.New("the approval belongs to another caller")
	ErrPlanStale      = errors.New("the plan no longer matches the one approved")
	ErrNoPresence     = errors.New("the out-of-band decision carries no presence proof this Cerberus can verify")
	ErrPolicyNowDenys = errors.New("policy now denies the operation")
	// ErrWeakerChannel is an approval met on a weaker channel than the
	// call needs now: a terminal confirmation where a passkey is required.
	ErrWeakerChannel = errors.New("the approval was met on a weaker channel than this call needs")
	// ErrAlreadyApproved is an approve by an identity that has already
	// approved this approval: on a multi-approver approval it counts once.
	ErrAlreadyApproved = errors.New("this identity has already approved the approval")
	// ErrTooFewApprovers is an approval approved by fewer distinct
	// identities than it, or policy as it reads now, asks for.
	ErrTooFewApprovers = errors.New("the approval has fewer distinct approvers than this call needs")
)

// Store is the event store and the state folded from it.
type Store struct {
	path string
	now  func() time.Time

	mu    sync.Mutex
	state map[string]*Approval
	seq   uint64
	last  string
	// broken is a fold that has met a broken chain and not yet a
	// reanchoring after it.
	broken bool

	// Problems are what the fold found wrong with the file: a broken
	// chain, a line that did not parse, a transition that did not apply.
	Problems []string
}

// FileName is the store's file under its directory.
const FileName = "events.jsonl"

// Open opens (creating if needed) the store in dir and folds it into state.
func Open(dir string) (*Store, error) {
	return open(dir, time.Now)
}

func open(dir string, now func() time.Time) (*Store, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("approvals: create %s: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil { //nolint:gosec // a directory: 0700 is owner-only
		return nil, fmt.Errorf("approvals: restrict %s: %w", dir, err)
	}
	s := &Store{path: filepath.Join(dir, FileName), now: now, state: map[string]*Approval{}}
	if err := s.fold(); err != nil {
		return nil, err
	}
	if s.broken {
		// Taken up here: what follows chains from this line and is trusted.
		// What came between the break and here stays as folded, restrictive
		// events only.
		if err := s.append(Event{Type: EventReanchored}); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// fold replays the file into state. A line that does not parse, a broken
// chain, or a transition that is not allowed is reported and skipped, never
// fatal: a damaged store must not take the daemon down, and nothing in it is
// trusted to authorize anything on its own.
func (s *Store) fold() error {
	data, err := os.ReadFile(s.path) //nolint:gosec // the store's own file
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("approvals: read %s: %w", s.path, err)
	}
	_ = audit.ScanLines(bytes.NewReader(data), audit.MaxLineBytes, func(raw []byte, tooLong bool) {
		if tooLong {
			s.Problems = append(s.Problems, fmt.Sprintf("a line after seq %d is over %d bytes and is not read", s.seq, audit.MaxLineBytes))
			s.broken = true
			return
		}
		line := bytes.TrimSpace(raw)
		if len(line) == 0 {
			return
		}
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			s.Problems = append(s.Problems, fmt.Sprintf("line after seq %d does not parse", s.seq))
			return
		}
		chained := ev.Seq == s.seq+1 && ev.PrevHash == s.last && (audit.LineHashMatches(line, ev.Hash) || hashEvent(ev) == ev.Hash)
		if !chained {
			s.Problems = append(s.Problems, fmt.Sprintf("seq %d does not chain to the one before it", ev.Seq))
			s.broken = true
		}
		switch {
		case ev.Type == EventReanchored && chained:
			s.broken = false
		case s.broken && !restrictive(ev):
			// Past a break, only what restricts is applied (H4): an
			// approval, a grant's acknowledgment or a request's decision
			// written there is not trusted.
			s.Problems = append(s.Problems, fmt.Sprintf("seq %d (%s) is past a broken chain and is not applied", ev.Seq, ev.Type))
		default:
			if err := s.apply(ev); err != nil {
				s.Problems = append(s.Problems, fmt.Sprintf("seq %d: %v", ev.Seq, err))
			}
		}
		s.seq, s.last = ev.Seq, ev.Hash
	})
	return nil
}

// apply moves state by one event, refusing a transition the lifecycle does
// not allow.
func (s *Store) apply(ev Event) error {
	if ev.Type == EventReanchored {
		return nil
	}
	if ev.Type == EventRequested {
		if ev.Approval == nil || ev.Approval.ID != ev.ApprovalID {
			return errors.New("a requested event without its approval")
		}
		if _, dup := s.state[ev.ApprovalID]; dup {
			return fmt.Errorf("approval %s requested twice", ev.ApprovalID)
		}
		a := *ev.Approval
		a.Status = Pending
		// The approves so far are folded from their own events, never read
		// off the request.
		a.Approvals, a.Progress = nil, ""
		if a.Approvers > 1 {
			a.Progress = a.progress()
		}
		s.state[a.ID] = &a
		return nil
	}
	a, ok := s.state[ev.ApprovalID]
	if !ok {
		return fmt.Errorf("%s event for unknown approval %s", ev.Type, ev.ApprovalID)
	}
	switch ev.Type {
	case EventApproveRecorded:
		if a.Status != Pending || ev.Decision == nil || !ev.Decision.Approve || a.Approvers <= 1 {
			return fmt.Errorf("approve recorded from %s (approvers %d)", a.Status, a.Approvers)
		}
		if err := a.countsAnother(*ev.Decision); err != nil {
			return err
		}
		if a.ApprovedBy()+1 >= a.RequiredApprovers() {
			return errors.New("approve recorded where it is the last approve, which is a decided event")
		}
		a.Approvals = append(a.Approvals, *ev.Decision)
		a.Progress = a.progress()
	case EventDecided:
		if a.Status != Pending || ev.Decision == nil {
			return fmt.Errorf("decided from %s", a.Status)
		}
		d := *ev.Decision
		if d.Approve && a.Approvers > 1 {
			// The last approve of several: it decides only once it makes N.
			if err := a.countsAnother(d); err != nil {
				return err
			}
			if a.ApprovedBy()+1 < a.RequiredApprovers() {
				return fmt.Errorf("decided approved with %d of %d approvers", a.ApprovedBy()+1, a.RequiredApprovers())
			}
			a.Approvals = append(a.Approvals, d)
			a.Progress = a.progress()
		}
		a.Decision = &d
		if d.Approve {
			a.Status = Approved
			// A grant is valid for its TTL from when it was approved.
			if a.IsGrant() && a.TTL > 0 {
				a.ExpiresAt = d.At.Add(a.TTL)
			}
		} else {
			a.Status = Denied
		}
	case EventExpired:
		if a.Status != Pending && a.Status != Approved {
			return fmt.Errorf("expired from %s", a.Status)
		}
		a.Status, a.ExpiredReason = Expired, ev.Note
	case EventConsumed:
		if a.Status != Approved {
			return fmt.Errorf("consumed from %s", a.Status)
		}
		a.Status, a.ConsumedAt, a.ConsumedOperationID = Consumed, ev.Time, ev.OperationID
	case EventUsed:
		if a.Status != Approved || !a.IsGrant() {
			return fmt.Errorf("used from %s (scope %s)", a.Status, a.Scope)
		}
		a.Uses++
		a.LastUsedAt, a.LastUsedOperationID = ev.Time, ev.OperationID
	case EventAcked:
		if a.BreakGlass == nil || !a.BreakGlass.AckedAt.IsZero() || ev.Decision == nil {
			return errors.New("acked: not an unacknowledged break glass")
		}
		bg := *a.BreakGlass
		by := ev.Decision.By
		bg.AckedAt, bg.AckedBy, bg.AckNote = ev.Time, &by, ev.Decision.Reason
		a.BreakGlass = &bg
	case EventRevoked:
		if a.Status != Approved {
			return fmt.Errorf("revoked from %s", a.Status)
		}
		a.Status, a.RevokedAt = Revoked, ev.Time
		if ev.Decision != nil {
			by := ev.Decision.By
			a.RevokedBy = &by
		}
	default:
		return fmt.Errorf("unknown event type %q", ev.Type)
	}
	return nil
}

// append writes one event, fsynced, then applies it. Called with s.mu held.
func (s *Store) append(ev Event) error {
	ev.V, ev.Seq, ev.Time, ev.PrevHash = eventVersion, s.seq+1, s.now().UTC(), s.last
	ev.Hash = ""
	ev.Hash = hashEvent(ev)
	line, err := json.Marshal(ev)
	if err != nil {
		return err
	}
	f, err := os.OpenFile(s.path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600) //nolint:gosec // the store's own file
	if err != nil {
		return fmt.Errorf("approvals: %w", err)
	}
	if _, err := f.Write(append(line, '\n')); err != nil {
		_ = f.Close()
		return fmt.Errorf("approvals: append: %w", err)
	}
	if err := f.Sync(); err != nil {
		_ = f.Close()
		return fmt.Errorf("approvals: sync: %w", err)
	}
	if err := f.Close(); err != nil {
		return err
	}
	if err := s.apply(ev); err != nil {
		return err
	}
	s.seq, s.last = ev.Seq, ev.Hash
	return nil
}

func hashEvent(ev Event) string {
	ev.Hash = ""
	data, _ := json.Marshal(ev)
	sum := sha256.Sum256(data)
	return "sha256:" + hex.EncodeToString(sum[:])
}

// NewID is a random approval id, short enough to type.
func NewID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("approval: no randomness: " + err.Error())
	}
	return "apr_" + hex.EncodeToString(b[:])
}

// Request records a new pending approval and returns it.
func (s *Store) Request(a Approval, ttl time.Duration) (Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if a.ID == "" {
		a.ID = NewID()
	}
	now := s.now().UTC()
	a.Status, a.CreatedAt = Pending, now
	if ttl > 0 {
		a.ExpiresAt = now.Add(ttl)
	}
	if a.Scope == "" {
		a.Scope = ScopeOnce
	}
	// A session grant is the requester's session's; with no session to
	// bind it to, it is a once approval (P3-5).
	if a.Scope == ScopeSession && a.Principal.Session == "" {
		a.Scope = ScopeOnce
	}
	if a.IsGrant() {
		a.TTL = ttl
	}
	a.Decision, a.Approvals, a.Progress = nil, nil, ""
	if a.Approvers <= 1 {
		// One approver is written as it always was.
		a.Approvers = 0
	}
	if err := s.append(Event{Type: EventRequested, ApprovalID: a.ID, Approval: &a}); err != nil {
		return Approval{}, err
	}
	return *s.state[a.ID], nil
}

// Get is an approval as it reads now.
func (s *Store) Get(id string) (Approval, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.state[id]
	if !ok {
		return Approval{}, false
	}
	return a.viewAt(s.now()), true
}

// List is every approval as it reads now, newest first.
func (s *Store) List() []Approval {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	out := make([]Approval, 0, len(s.state))
	for _, a := range s.state {
		out = append(out, a.viewAt(now))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out
}

// Sweep writes the expired event for every approval past its expiry and
// returns them.
func (s *Store) Sweep() ([]Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var expired []Approval
	ids := make([]string, 0, len(s.state))
	for id := range s.state {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		a := s.state[id]
		if a.viewAt(now).Status == Expired && a.Status != Expired {
			if err := s.append(Event{Type: EventExpired, ApprovalID: id}); err != nil {
				return expired, err
			}
			expired = append(expired, *s.state[id])
		}
	}
	return expired, nil
}

// ExpireWhere expires, with note, every approved approval stale says can
// no longer be used, and returns them: approvals whose proof an upgrade no
// longer accepts, so they do not sit there looking valid.
func (s *Store) ExpireWhere(stale func(Approval) bool, note string) ([]Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.state))
	for id := range s.state {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []Approval
	for _, id := range ids {
		a := s.state[id]
		if a.Status != Approved || !stale(*a) {
			continue
		}
		if err := s.append(Event{Type: EventExpired, ApprovalID: id, Note: note}); err != nil {
			return out, err
		}
		out = append(out, *s.state[id])
	}
	return out, nil
}

// PresenceVerifier checks an out-of-band decision's presence proof against
// the enrolled keys (P3-4). Until one is installed, no out-of-band decision
// verifies, so none is consumed: the store's word is never enough.
type PresenceVerifier interface {
	Verify(a Approval, d Decision) error
}

// NoPresence is the verifier before P3-4: it verifies nothing.
type NoPresence struct{}

// Verify implements PresenceVerifier.
func (NoPresence) Verify(Approval, Decision) error { return ErrNoPresence }

// Decide records an approve or deny on a pending approval. An out-of-band
// decision must verify now, and again at consume, because the file it is
// stored in can be edited between the two.
func (s *Store) Decide(id string, d Decision, verifier PresenceVerifier) (Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.state[id]
	if !ok {
		return Approval{}, ErrNotFound
	}
	view := a.viewAt(s.now())
	switch {
	case view.Status == Expired:
		return view, ErrExpired
	case view.Status != Pending:
		return view, ErrNotPending
	}
	if d.Approve && a.Approvers > 1 {
		if err := a.countsAnother(d); err != nil {
			return view, err
		}
	}
	if d.Approve && a.Channel == ChannelOutOfBand {
		if verifier == nil {
			verifier = NoPresence{}
		}
		if err := verifier.Verify(*a, d); err != nil {
			return view, err
		}
	}
	d.At = s.now().UTC()
	typ := EventDecided
	if d.Approve && a.Approvers > 1 && a.ApprovedBy()+1 < a.RequiredApprovers() {
		// Short of N: recorded, and the approval stays pending.
		typ = EventApproveRecorded
	}
	if err := s.append(Event{Type: typ, ApprovalID: id, Decision: &d}); err != nil {
		return Approval{}, err
	}
	return *s.state[id], nil
}

// countsAnother refuses an approve by an identity already among the
// approval's approvers.
func (a *Approval) countsAnother(d Decision) error {
	key := DeciderKey(d)
	for _, prev := range a.Approvals {
		if DeciderKey(prev) == key {
			return ErrAlreadyApproved
		}
	}
	return nil
}

// checkApproves is what an approved approval must still show when it is
// used: every approving decision of an out-of-band approval verifies (one
// edited or forged seal among several refuses it), and its distinct
// approvers are as many as it asked for and as many as require (policy as
// it reads now). With one approver this is the one Decision verified, as
// before.
func checkApproves(a *Approval, verifier PresenceVerifier, require int) error {
	if a.Channel == ChannelOutOfBand {
		if verifier == nil {
			verifier = NoPresence{}
		}
		approves := a.Approves()
		if len(approves) == 0 {
			return ErrNoPresence
		}
		for _, d := range approves {
			if err := verifier.Verify(*a, d); err != nil {
				return err
			}
		}
	}
	if a.ApprovedBy() < max(a.RequiredApprovers(), require) {
		return ErrTooFewApprovers
	}
	return nil
}

// ConsumeCheck is what a consume must match: the call's arguments and plan,
// the audit operation it will run as, and policy re-evaluated now (D8).
type ConsumeCheck struct {
	// Connector and Operation must be the approval's.
	Connector string
	Operation string
	// Principal is who is using the approval. A once approval is the
	// requester's: kind and via must match, and the session must too where
	// the request had one.
	Principal audit.Principal
	// Target is the call's target, which a grant must cover.
	Target      audit.Target
	ArgsDigest  string
	PlanHash    string
	OperationID string
	// Reauthorized is the policy decision now: a deny refuses.
	ReauthorizedDeny bool
	// RequireOutOfBand is policy as it reads now asking for out of band
	// for this call: an approval the store says was met on a terminal does
	// not do, whatever channel it was asked on (H4).
	RequireOutOfBand bool
	// RequireApprovers is how many distinct approvers policy as it reads
	// now asks for: an approval approved by fewer does not do.
	RequireApprovers int
}

// Consume spends an approved approval on one call, write-ahead: the consumed
// event is durable before the caller runs anything. It refuses an approval
// that is not approved, has expired, was approved for other arguments or
// another plan, whose out-of-band proof does not verify, or that policy now
// denies.
func (s *Store) Consume(id string, check ConsumeCheck, verifier PresenceVerifier) (Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.state[id]
	if !ok {
		return Approval{}, ErrNotFound
	}
	view := a.viewAt(s.now())
	if a.IsGrant() {
		// A retry naming a grant uses it: bound to the operation, target
		// and requester, not to one call's arguments.
		return s.use(a, view, GrantCheck{Connector: check.Connector, Operation: check.Operation, Target: check.Target,
			Principal: check.Principal, OperationID: check.OperationID, ReauthorizedDeny: check.ReauthorizedDeny,
			RequireOutOfBand: check.RequireOutOfBand, RequireApprovers: check.RequireApprovers}, verifier)
	}
	switch {
	case view.Status == Expired:
		return view, ErrExpired
	case view.Status != Approved:
		return view, ErrNotApproved
	case check.Connector != a.Connector || check.Operation != a.Operation:
		return view, ErrOtherOperation
	case !SameRequester(a.Principal, check.Principal):
		return view, ErrOtherPrincipal
	case check.ArgsDigest != a.ArgsDigest:
		return view, ErrArgsMismatch
	case a.PlanHash != "" && check.PlanHash != a.PlanHash:
		return view, ErrPlanStale
	case check.ReauthorizedDeny:
		return view, ErrPolicyNowDenys
	case check.RequireOutOfBand && a.Channel != ChannelOutOfBand:
		return view, ErrWeakerChannel
	}
	if err := checkApproves(a, verifier, check.RequireApprovers); err != nil {
		return view, err
	}
	if err := s.append(Event{Type: EventConsumed, ApprovalID: id, OperationID: check.OperationID}); err != nil {
		return Approval{}, err
	}
	return *s.state[id], nil
}

// SameRequester reports whether user is the principal that asked.
func SameRequester(asked, user audit.Principal) bool {
	if asked.Kind != user.Kind || asked.Via != user.Via || !sameCaller(asked, user) {
		return false
	}
	return asked.Session == "" || asked.Session == user.Session
}

// sameCaller reports whether two principals are the same caller: the same
// token issuer and subject (identity), or both without one (M6). Every
// mcp-http caller is an agent over mcp_http with no session, so without
// this one token holder's grant covered every other's calls, and a once
// approval was anyone's who learned its id. The token id is not compared:
// a token refreshed while its approval waits is the same caller.
//
// An approval asked for before callers carried their identity (no issuer,
// no subject) but with a session is its session's: SameRequester compares
// the session, which for those callers was the key or session id, so an
// approval pending across the upgrade stays usable by its requester.
func sameCaller(asked, user audit.Principal) bool {
	if asked.Issuer != user.Issuer {
		return false
	}
	return asked.Subject == user.Subject || asked.Issuer == "" && asked.Subject == "" && asked.Session != ""
}

// Revoke withdraws an approved approval before it is used.
func (s *Store) Revoke(id string, by Decision) (Approval, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.state[id]
	if !ok {
		return Approval{}, ErrNotFound
	}
	view := a.viewAt(s.now())
	if view.Status != Approved {
		return view, ErrNotApproved
	}
	by.At = s.now().UTC()
	if err := s.append(Event{Type: EventRevoked, ApprovalID: id, Decision: &by}); err != nil {
		return Approval{}, err
	}
	return *s.state[id], nil
}

// restrictive reports whether an event only narrows what an approval
// allows: past a broken chain these still apply, so a consume or a revoke
// is never undone by damage, while an approval written there does nothing.
func restrictive(ev Event) bool {
	switch ev.Type {
	case EventRequested, EventExpired, EventConsumed, EventRevoked, EventUsed:
		return true
	case EventDecided:
		return ev.Decision != nil && !ev.Decision.Approve
	}
	return false
}
