package gate

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	libauth "github.com/hollis-labs/libs/security/auth"

	"github.com/hollis-labs/cerberus/internal/approval"
	"github.com/hollis-labs/cerberus/internal/audit"
)

// Grant-based authority.
//
// Deciding an approval, and the extra approval step of an owner operation, is authorized by a
// scope: ApproveScope (cerberus.approve), held by any principal the operator granted it to, on
// any surface. The principal's kind (human, agent) is a policy label and never decides this.
//
// An out-of-band approve is verified when it is made and again every time it is used, because
// the store's file can be edited in between. DecideAs puts the grant proof on the decision, in
// the field the old build's passkey fingerprint used (approval.Decision.KeyFingerprint, so the
// event file format is unchanged): the fixed marker "grant:" and a digest of the decider's
// stable identity (identityOf: the user who created its key when known, else its user id or
// key id), never the identity itself.
// Its Assertion carries a seal: the time it was made, the scope it was made under, and an HMAC
// over the approval id, the action's digests, the verdict, the marker, the decider's identity,
// the scope and that time, under the audit digest key (@archie's ruling (b)). A process that can
// write the approvals store but cannot read the key cannot forge one. The owner's own account
// can read the key, so a same-user process still could: that residual risk is recorded in
// docs/conversion-notes.md.
//
// Decisions made before this (decision 0.1, the owner's console session) carry the marker
// "owner-session:" and a version 1 seal; GrantVerifier keeps accepting them exactly as before,
// so approvals decided or pending across the upgrade stay consumable and verifiable.

// ApproveScope is the scope that decides an approval (api.ScopeApprove).
const ApproveScope = "cerberus.approve"

// grantPrefix is the marker a grant proof starts with; ownerSessionPrefix is the decision 0.1
// marker, still verified.
const (
	grantPrefix        = "grant:"
	ownerSessionPrefix = "owner-session:"
)

// proofDigestLen is the hex length of the digest a proof carries.
const proofDigestLen = 16

// HoldsScope reports whether p holds scope, by libauth's matching ("*", "<app>.*" or exact).
// A self-reported principal holds nothing: only a caller the HTTP layer authenticated carries
// grants.
func HoldsScope(p audit.Principal, scope string) bool {
	return !p.SelfReported && libauth.Principal{Scopes: p.Scopes}.HasScope(scope)
}

// CanApprove reports whether p may decide an approval: it holds ApproveScope and has a stable
// identity the decision can be recorded and sealed under.
func CanApprove(p audit.Principal) bool {
	return identityOf(p) != "" && HoldsScope(p, ApproveScope)
}

// identityOf is p's stable identity: the user who created its API key when known (Parent,
// "user:<id>"), else the user id or key id the HTTP layer authenticated ("user:<id>",
// "key:<id>": a key minted offline is its own identity), or "" when it has none (automation, an
// unauthenticated caller). A person and the keys they made are one identity.
func identityOf(p audit.Principal) string {
	if parent := strings.TrimSpace(p.Parent); parent != "" {
		return parent
	}
	return strings.TrimSpace(p.Subject)
}

// IdentityOf is identityOf, for the HTTP layer and the reports.
func IdentityOf(p audit.Principal) string { return identityOf(p) }

// SameIdentity reports whether a and b are the same known identity: the same user (a console
// session, a token minted from it, or a key they created) or the same offline-minted API key.
// Two unknown identities are not the same.
func SameIdentity(a, b audit.Principal) bool {
	ia := identityOf(a)
	return ia != "" && ia == identityOf(b)
}

// GrantProof is the grant proof for a decider with this identity.
func GrantProof(identity string) string {
	sum := sha256.Sum256([]byte(identity))
	return grantPrefix + hex.EncodeToString(sum[:])[:proofDigestLen]
}

// validProof reports a proof with this marker and a digest, nothing else.
func validProof(p, prefix string) bool {
	digest, ok := strings.CutPrefix(p, prefix)
	if !ok || len(digest) != proofDigestLen {
		return false
	}
	for _, r := range digest {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// validOwnerSessionProof reports a decision 0.1 proof: the marker and a session digest.
func validOwnerSessionProof(p string) bool { return validProof(p, ownerSessionPrefix) }

// SealedProof reports whether p is a proof GrantVerifier checks the seal of (grant or owner
// session), as opposed to a legacy decision made before either.
func SealedProof(p string) bool {
	return strings.HasPrefix(p, grantPrefix) || strings.HasPrefix(p, ownerSessionPrefix)
}

// Keyer is the keyed digest the seal is made with: the audit chain's digest key
// (audit.Digester, audit/.digest_key in the data dir, 0600).
type Keyer interface {
	Digest(v any) string
}

// sealSkew is how far the time inside a seal may be from the decision's recorded time: the
// store stamps the decision just after the seal is made.
const sealSkew = 2 * time.Minute

// seal is a sealed decision's Assertion: the version, when it was made, the scope it was made
// under (version 2), and the HMAC.
type seal struct {
	V     int    `json:"v"`
	At    int64  `json:"t"`
	Scope string `json:"scope,omitempty"`
	MAC   string `json:"mac"`
}

// sealInputV1 is what a version 1 (owner-session) seal's HMAC covers.
type sealInputV1 struct {
	ApprovalID string `json:"approval_id"`
	ArgsDigest string `json:"args_digest"`
	PlanHash   string `json:"plan_hash"`
	Approve    bool   `json:"approve"`
	Marker     string `json:"marker"`
	At         int64  `json:"at"`
}

// sealInputV2 is what a version 2 (grant) seal's HMAC covers: version 1's fields, the decider's
// identity and the scope the decision was made under, and, on an approval that asks for more
// than one approver, how many it asks for (omitted for one, so a seal made before multi-approver
// was enforced verifies unchanged). Each approver's decision is sealed on its own; covering N
// means an edit that lowers it, so fewer approves would do, breaks every seal on the approval.
type sealInputV2 struct {
	V          int    `json:"v"`
	ApprovalID string `json:"approval_id"`
	ArgsDigest string `json:"args_digest"`
	PlanHash   string `json:"plan_hash"`
	Approve    bool   `json:"approve"`
	Marker     string `json:"marker"`
	Decider    string `json:"decider"`
	Scope      string `json:"scope"`
	At         int64  `json:"at"`
	Approvers  int    `json:"approvers,omitempty"`
}

// GrantVerifier is the broker's approval.PresenceVerifier. An out-of-band decision verifies
// when it is an approve carrying either
//   - a grant proof of its decider's identity (identityOf(By)), made by a principal holding
//     ApproveScope, with a version 2 seal that verifies under Key; or
//   - a decision 0.1 owner-session proof, made by a human over the web console, with a
//     version 1 seal that verifies under Key.
//
// Anything else (no proof, an old passkey decision, a forged, edited or unsealed decision, or
// no key at all) is approval.ErrNoPresence.
type GrantVerifier struct {
	Key Keyer
}

// OwnerSessionVerifier is GrantVerifier's name before grant-based authority.
type OwnerSessionVerifier = GrantVerifier

// Seal is the Assertion DecideAs puts on an approve d of a made at: version 2, over d's grant
// proof and decider. It is nil without a key or a grant proof.
func (v GrantVerifier) Seal(a approval.Approval, d approval.Decision, at time.Time) []byte {
	if v.Key == nil || !validProof(d.KeyFingerprint, grantPrefix) {
		return nil
	}
	t := at.UTC().UnixNano()
	raw, _ := json.Marshal(seal{V: 2, At: t, Scope: ApproveScope, MAC: v.macV2(a, d, ApproveScope, t)})
	return raw
}

// SealOwnerSession is a version 1 seal, as decision 0.1's DecideAs made: what a decision
// recorded before the upgrade carries. Tests use it to make one.
func (v GrantVerifier) SealOwnerSession(a approval.Approval, marker string, at time.Time) []byte {
	if v.Key == nil || marker == "" {
		return nil
	}
	t := at.UTC().UnixNano()
	raw, _ := json.Marshal(seal{V: 1, At: t, MAC: v.macV1(a, true, marker, t)})
	return raw
}

// OwnerSessionProof is the decision 0.1 proof for a console session id. Tests use it to make a
// decision as recorded before the upgrade.
func OwnerSessionProof(sessionID string) string {
	sum := sha256.Sum256([]byte(sessionID))
	return ownerSessionPrefix + hex.EncodeToString(sum[:])[:proofDigestLen]
}

func (v GrantVerifier) macV1(a approval.Approval, approve bool, marker string, at int64) string {
	return v.Key.Digest(sealInputV1{ApprovalID: a.ID, ArgsDigest: a.ArgsDigest, PlanHash: a.PlanHash, Approve: approve, Marker: marker, At: at})
}

func (v GrantVerifier) macV2(a approval.Approval, d approval.Decision, scope string, at int64) string {
	return v.Key.Digest(sealInputV2{V: 2, ApprovalID: a.ID, ArgsDigest: a.ArgsDigest, PlanHash: a.PlanHash, Approve: d.Approve,
		Marker: d.KeyFingerprint, Decider: identityOf(d.By), Scope: scope, At: at, Approvers: sealedApprovers(a)})
}

// sealedApprovers is the approver count a seal covers: N above one, else nothing.
func sealedApprovers(a approval.Approval) int {
	if a.Approvers > 1 {
		return a.Approvers
	}
	return 0
}

// Verify implements approval.PresenceVerifier.
func (v GrantVerifier) Verify(a approval.Approval, d approval.Decision) error {
	if !d.Approve {
		return approval.ErrNoPresence
	}
	switch {
	case strings.HasPrefix(d.KeyFingerprint, grantPrefix):
		if !CanApprove(d.By) || d.KeyFingerprint != GrantProof(identityOf(d.By)) {
			return approval.ErrNoPresence
		}
	case strings.HasPrefix(d.KeyFingerprint, ownerSessionPrefix):
		if d.By.Kind != string(PrincipalHuman) || d.By.Via != ViaWeb || !validOwnerSessionProof(d.KeyFingerprint) {
			return approval.ErrNoPresence
		}
	default:
		return approval.ErrNoPresence
	}
	return v.checkSeal(a, d)
}

// checkSeal verifies d's seal for its proof's version: present, made with the key, over this
// approval, verdict and (version 2) decider and scope, and made when the decision was recorded
// (when it has been).
func (v GrantVerifier) checkSeal(a approval.Approval, d approval.Decision) error {
	if v.Key == nil {
		return approval.ErrNoPresence
	}
	var sl seal
	if err := json.Unmarshal(d.Assertion, &sl); err != nil || sl.MAC == "" {
		return approval.ErrNoPresence
	}
	var want string
	switch {
	case sl.V == 2 && strings.HasPrefix(d.KeyFingerprint, grantPrefix):
		if sl.Scope != ApproveScope {
			return approval.ErrNoPresence
		}
		want = v.macV2(a, d, sl.Scope, sl.At)
	case sl.V == 1 && strings.HasPrefix(d.KeyFingerprint, ownerSessionPrefix):
		want = v.macV1(a, d.Approve, d.KeyFingerprint, sl.At)
	default:
		return approval.ErrNoPresence
	}
	if !hmac.Equal([]byte(sl.MAC), []byte(want)) {
		return approval.ErrNoPresence
	}
	if !d.At.IsZero() {
		if skew := d.At.Sub(time.Unix(0, sl.At)); skew > sealSkew || skew < -sealSkew {
			return approval.ErrNoPresence
		}
	}
	return nil
}

// ApprovalsReport is what VerifyApprovals found among the out-of-band approves in a store. Each
// entry is one approving decision: an approval's id, or, on an approval that asks for more than
// one approver, its id and the decision's place among its approves ("apr_x#2"), every one
// checked on its own.
type ApprovalsReport struct {
	// Verified are sealed approves (grant or owner-session) whose seal verifies.
	Verified []string
	// Legacy are approves made before the cutover (a passkey or no sealed proof): accepted as
	// the old build's record, listed, never consumable here.
	Legacy []string
	// Failed are sealed approves whose seal is missing or does not verify: forged or edited.
	// Any entry fails verification.
	Failed []string
	// Problems are what folding the store found wrong (its own hash chain).
	Problems []string
}

// Err is the report's verdict: an error when any sealed approve failed its seal or the store's
// chain has problems.
func (r ApprovalsReport) Err() error {
	if len(r.Failed) == 0 && len(r.Problems) == 0 {
		return nil
	}
	return fmt.Errorf("approvals do not verify: %d sealed decision(s) fail their seal (%s); %d store problem(s)",
		len(r.Failed), strings.Join(r.Failed, ", "), len(r.Problems))
}

// VerifyApprovals checks every out-of-band approve in the approvals store at dir against key:
// what `cerberus audit verify` and the export-legacy check run.
func VerifyApprovals(dir string, key Keyer) (ApprovalsReport, error) {
	store, err := approval.Open(dir)
	if err != nil {
		return ApprovalsReport{}, err
	}
	r := ApprovalsReport{Problems: append([]string(nil), store.Problems...)}
	v := GrantVerifier{Key: key}
	for _, a := range store.List() {
		if a.Channel != approval.ChannelOutOfBand {
			continue
		}
		approves := a.Approves()
		for i, d := range approves {
			entry := a.ID
			if a.Approvers > 1 {
				entry = fmt.Sprintf("%s#%d", a.ID, i+1)
			}
			switch {
			case !SealedProof(d.KeyFingerprint):
				r.Legacy = append(r.Legacy, entry)
			case v.checkSeal(a, d) != nil:
				r.Failed = append(r.Failed, entry)
			default:
				r.Verified = append(r.Verified, entry)
			}
		}
	}
	return r, nil
}
