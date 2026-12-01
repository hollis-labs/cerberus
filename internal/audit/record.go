// Package audit is Cerberus's append-only record of what it was asked to do
// and what happened (docs/plans/live-systems-security-target.md, section 9).
//
// Every operation writes two records: an intent before anything runs and an
// outcome after, correlated by operation_id. Records are hash-chained across
// monthly files, and a file is only ever appended to. A record is a DTO: it
// names things — the connector, the target, the credentials resolved — and
// never carries a value a caller supplied, beyond the fields that identify
// the target. Arguments are recorded as a keyed digest.
package audit

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"time"
)

// Record kinds.
const (
	// KindChainStart is the first record ever written to an audit directory.
	KindChainStart = "chain_start"
	// KindFileStart opens each new monthly file. It carries the previous
	// file's name and its last hash, so the chain is checkable across files.
	KindFileStart = "file_start"
	// KindChainBreak records that the previous tail could not be read — a
	// torn write from a crash — so the chain resumes from the last complete
	// record rather than being silently repaired.
	KindChainBreak = "chain_break"
	// KindChainReanchored is a person acknowledging a chain that does not
	// verify (cerberus audit reanchor), in Note. The problems stay problems;
	// what follows it is trusted again, where everything past a break was
	// applied only where it restricts (M1).
	KindChainReanchored = "chain_reanchored"
	// KindIntent is written before an operation runs.
	KindIntent = "intent"
	// KindOutcome is written after it, on every exit.
	KindOutcome = "outcome"

	// The approval broker's records, one per transition (P3-1). Each names
	// the approval, and a consumed one links to the intent of the operation
	// it let through by operation_id.
	KindApprovalRequested = "approval_requested"
	KindApprovalDecided   = "approval_decided"
	KindApprovalExpired   = "approval_expired"
	KindApprovalConsumed  = "approval_consumed"
	KindApprovalRevoked   = "approval_revoked"
	// KindApprovalApproveRecorded is one approve, short of the last, on an
	// approval that asks for more than one approver: the approval stays
	// pending, and its Approval carries how many have approved of how many.
	KindApprovalApproveRecorded = "approval_approve_recorded"
	// Grants (P3-5): a session or window approval given, used by a call,
	// and withdrawn.
	KindGrantCreated = "grant_created"
	KindGrantUsed    = "grant_used"
	KindGrantRevoked = "grant_revoked"
	// KindBreakGlass is a person getting past an approve decision on their
	// own call (P3-5b), written before the call's intent; KindBreakGlassAcked
	// is the operator closing its follow-up.
	KindBreakGlass      = "break_glass"
	KindBreakGlassAcked = "break_glass_acked"
	// KindEnforcementChanged is what is enforced changing (P3-7): the
	// section before, in Note, and after, in Enforcement.
	KindEnforcementChanged = "enforcement_changed"
	// KindBrakeChanged is a lockdown or freeze engaged or lifted (§12),
	// carrying the whole brake state after it in Brakes.
	KindBrakeChanged = "brake_changed"
	// KindEnrollmentChanged is a change to the passkeys out-of-band
	// approvals are verified against (P3-4): a key enrolled or removed, a
	// registry changed outside Cerberus (which starts the cool-down), or a
	// cool-down ended. It carries the registry's hash, which is how the next
	// load knows the file is the one Cerberus wrote.
	KindEnrollmentChanged = "enrollment_changed"
	// KindPresenceHelper is the digest of the cerberus-presence helper a
	// daemon first used to ask the person at the machine (B1-b): a record
	// to compare across restarts, since the helper is not signed.
	KindPresenceHelper = "presence_helper"
)

// SchemaVersion is the record format version.
const SchemaVersion = 1

// PostureSecure is the default posture, recorded when nothing says
// otherwise. Records made through the admin lane carry the posture their
// operation was evaluated under (policy.PostureFor), secure or permissive.
const PostureSecure = "secure"

// Principal is who asked, as the serving process knows it
// (cerbapi.Principal). It is a label for default policy and proves nothing
// about a human: an agent with a shell can run the CLI as the user. Only
// the uid can be established, and UIDVerified says when it was — the
// socket's peer credentials, or the CLI's own process. Kind, Via and Client
// are the caller's claim when SelfReported is set.
type Principal struct {
	// Kind is human, agent or automation.
	Kind string `json:"kind,omitempty"`
	// Surface is the transport the request entered through (in_process,
	// socket, web, monitor); Via is who is on the other end of it (cli,
	// mcp_stdio, mcp_http, web, monitor, pipeline).
	Surface      string `json:"surface"`
	Via          string `json:"via,omitempty"`
	UID          *int   `json:"uid,omitempty"`
	UIDVerified  bool   `json:"uid_verified,omitempty"`
	Client       string `json:"client,omitempty"`
	Session      string `json:"session,omitempty"`
	OnBehalfOf   string `json:"on_behalf_of,omitempty"`
	SelfReported bool   `json:"self_reported"`
	// A verified bearer token's caller (WP-S8): names and ids, never the
	// token.
	Subject    string   `json:"subject,omitempty"`
	Issuer     string   `json:"issuer,omitempty"`
	AuthMethod string   `json:"auth_method,omitempty"`
	TokenID    string   `json:"token_id,omitempty"`
	Scopes     []string `json:"scopes,omitempty"`
	// OnBehalfOfSubject is, for automation acting for a caller (a pipeline
	// run), that caller's identity (its Subject): what the self-approval
	// setting compares, so the run's approval is not approved by whoever
	// started it when self-approval is off.
	OnBehalfOfSubject string `json:"on_behalf_of_subject,omitempty"`
	// Parent is the user who created the API key the caller authenticated with
	// ("user:<id>"), when known: the identity a key's work is attributed to,
	// so a person and their own key count as one identity for self-approval
	// and distinct approvers. Empty for a person's own session, and for a key
	// minted offline, which is its own identity.
	Parent string `json:"parent,omitempty"`
}

// PrincipalAutomation is the kind of a principal that is Cerberus itself.
const PrincipalAutomation = "automation"

// Target is what an operation touched: the contract's target kind, and the
// values of the input fields its descriptor names (a droplet id, a resource
// id). Those identify the target; no other argument value is recorded.
type Target struct {
	Kind   string            `json:"kind,omitempty"`
	Fields map[string]string `json:"fields,omitempty"`

	// The target's policy labels (target.Target): inherited from the
	// registered resource it was resolved through, or unknown. Admin is who
	// administers the part this operation touches. Adhoc marks a target
	// named by connection settings rather than a registered resource.
	Resource string   `json:"resource,omitempty"`
	Env      string   `json:"env,omitempty"`
	Owner    string   `json:"owner,omitempty"`
	Admin    string   `json:"admin,omitempty"`
	Tags     []string `json:"tags,omitempty"`
	Adhoc    bool     `json:"adhoc,omitempty"`
}

// Record is one audit record.
type Record struct {
	Version     int       `json:"v"`
	Seq         uint64    `json:"seq"`
	ID          string    `json:"id"`
	Time        time.Time `json:"time"`
	Kind        string    `json:"kind"`
	OperationID string    `json:"operation_id,omitempty"`

	Principal Principal `json:"principal"`
	Connector string    `json:"connector,omitempty"`
	Operation string    `json:"operation,omitempty"`
	Effect    string    `json:"effect,omitempty"`
	Target    Target    `json:"target,omitzero"`
	// ArgsDigest is an HMAC-SHA256 of the canonical JSON of the arguments,
	// under a per-install key, so equal arguments are recognizable and a
	// short secret in them cannot be brute-forced from the log.
	ArgsDigest string `json:"args_digest,omitempty"`
	// CredentialNames are the secrets the operation's connector resolves, as
	// "<connector>/<name>". Names, never values.
	CredentialNames []string `json:"credential_names,omitempty"`
	// For a plugin operation: fingerprints of the plugin's connector config
	// (~/.cerberus/connector-config.yaml as loaded) and of its entrypoint,
	// so a record shows which config and which binary ran.
	PluginConfigSHA256     string `json:"plugin_config_sha256,omitempty"`
	PluginEntrypointSHA256 string `json:"plugin_entrypoint_sha256,omitempty"`

	Acknowledged bool `json:"acknowledged"`
	DryRun       bool `json:"dry_run"`

	// Decision is set on the outcome: allowed, or refused by a gate.
	Decision string `json:"decision,omitempty"`
	// OutcomeCode is ok, or the error code the caller received.
	OutcomeCode string `json:"outcome_code,omitempty"`
	DurationMS  int64  `json:"duration_ms,omitempty"`
	Posture     string `json:"posture"`

	// Reason is why automation acted: what the monitor saw.
	Reason string `json:"reason,omitempty"`

	// PluginTelemetry is what a plugin reported for this operation, bounded
	// and redacted by the host. It enriches the host's outcome record; a
	// plugin cannot write a record of its own.
	PluginTelemetry *PluginTelemetry `json:"plugin_telemetry,omitempty"`
	// CredentialSources names, on an outcome, where each credential the call
	// resolved came from: "cloudflare/api_token": "mapping:op via
	// onepassword@0.1.0", "github/token": "keyring". Names only, never a value
	// or a reference's path.
	CredentialSources map[string]string `json:"credential_sources,omitempty"`

	// Egress is what egress policy said about the result (P4-4): each
	// labeled part a rule matched, the action, and whether it was applied
	// (enforce) or only recorded (shadow). On outcome records.
	Egress []EgressAction `json:"egress,omitempty"`

	// Preview is plugin_claimed on a dry run a plugin served from its own
	// preview: the plugin's claim, which Cerberus cannot verify (Decision 7).
	Preview string `json:"preview,omitempty"`

	// Policy is what the policy decision point said about the operation. In
	// P2 it is recorded and enforces nothing (shadow mode): would_block says
	// what enforcement would do.
	Policy *PolicyDecision `json:"policy,omitempty"`

	// ApprovalID and PlanHash are the approval an operation ran under and
	// the plan it was bound to (I6): a verifier joins the request, the
	// decision, the consume and this outcome on them.
	ApprovalID string `json:"approval_id,omitempty"`
	PlanHash   string `json:"plan_hash,omitempty"`

	// Approval is the approval a broker record is about.
	Approval *ApprovalRef `json:"approval,omitempty"`
	// BreakGlass is a break-glass use's reason and whether its target is
	// protected, on a break_glass record (P3-5b).
	BreakGlass *BreakGlassRef `json:"break_glass,omitempty"`
	// Enforcement is a policy snapshot apply's enforcement section (P3-7),
	// so a snapshot that later fails its hash check is enforced as it was
	// last verified, from this hash-chained record.
	Enforcement json.RawMessage `json:"enforcement,omitempty"`
	// PolicySnapshot is the snapshot a successful policy apply wrote, as
	// written, on its outcome: so a snapshot later edited, deleted or failing
	// its hash check is enforced as it was last verified, rules and all
	// (M3). A policy file holds no credential.
	PolicySnapshot string `json:"policy_snapshot,omitempty"`
	// Brakes is the brake state after a brake_changed (§12), so the brakes
	// can be read back from this hash-chained record.
	Brakes json.RawMessage `json:"brakes,omitempty"`

	// PluginReview is what an install review showed and what was accepted.
	PluginReview *PluginReview `json:"plugin_review,omitempty"`

	// OpsID, WorkstreamID and Task say which Ops item, workstream and Torque task
	// a deploy belongs to, each when known. Revision is what was deployed (a
	// commit or tag), Health what the deploy's health check said, and
	// DeployOutcome the outcome a deploy_record reports (deployed, deploy_failed,
	// rolled_back). All are on deploy and deploy_record outcomes only.
	OpsID         string `json:"ops_id,omitempty"`
	WorkstreamID  string `json:"workstream_id,omitempty"`
	Task          string `json:"task,omitempty"`
	Revision      string `json:"revision,omitempty"`
	Health        string `json:"health,omitempty"`
	DeployOutcome string `json:"deploy_outcome,omitempty"`

	// Note explains a chain_start, file_start, chain_break or
	// chain_reanchored record.
	Note     string `json:"note,omitempty"`
	PrevFile string `json:"prev_file,omitempty"`

	PrevHash string `json:"prev_hash"`
	Hash     string `json:"hash"`
}

// Decisions.
const (
	DecisionAllowed = "allowed"
	DecisionRefused = "refused"
)

// OutcomeOK is the outcome code of an operation that succeeded.
const OutcomeOK = "ok"

// NewID returns a random record or operation id.
func NewID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic("audit: no randomness: " + err.Error())
	}
	return hex.EncodeToString(b[:])
}

// PluginTelemetry is the bounded, redacted record of what a plugin reported
// during one operation: the events it returned with its result, and the
// stderr lines it wrote while the call ran.
type PluginTelemetry struct {
	Events []PluginEvent `json:"events,omitempty"`
	Stderr []string      `json:"stderr,omitempty"`
	// SharedStderr is set when another call to the same plugin ran at the
	// same time, so a stderr line may belong to either.
	SharedStderr bool `json:"shared_stderr,omitempty"`
	// Truncated is set when the plugin reported more than the bounds keep.
	Truncated bool `json:"truncated,omitempty"`
}

// PluginEvent is one event a plugin reported.
type PluginEvent struct {
	Kind    string `json:"kind,omitempty"`
	Message string `json:"message,omitempty"`
	Target  string `json:"target,omitempty"`
}

// PreviewPluginClaimed marks a dry run served by a plugin's own preview.
const PreviewPluginClaimed = "plugin_claimed"

// PluginReview is the record of a plugin install review: the digest of the
// summary the operator was shown, so the record names exactly what was
// accepted, the bundle it covers, its gaps, and for a re-review the changes
// against the review accepted before.
type PluginReview struct {
	Kind          string   `json:"kind"`
	SummarySHA256 string   `json:"summary_sha256"`
	BundleDigest  string   `json:"bundle_digest"`
	Source        string   `json:"source,omitempty"`
	Gaps          []string `json:"gaps,omitempty"`
	Changes       []string `json:"changes,omitempty"`
	// Unattended marks a review accepted without the typed confirmation:
	// `install --yes` under the permissive posture (section 13).
	Unattended bool `json:"unattended,omitempty"`
}

// PolicyDecision is a policy result as recorded: the decision, every rule
// that matched, whether enforcement would stop the operation, and which
// policy snapshot decided (its hash, "baseline", or "mismatch").
type PolicyDecision struct {
	Decision     string        `json:"decision"`
	MatchedRules []MatchedRule `json:"matched_rules"`
	WouldBlock   bool          `json:"would_block"`
	Snapshot     string        `json:"snapshot"`
	Shadow       bool          `json:"shadow"`
}

// MatchedRule is one rule behind a decision.
type MatchedRule struct {
	Rule     string `json:"rule"`
	Decision string `json:"decision"`
	Reason   string `json:"reason,omitempty"`
}

// ApprovalRef is an approval as a broker record names it.
type ApprovalRef struct {
	ID        string    `json:"id"`
	Status    string    `json:"status"`
	Channel   string    `json:"channel,omitempty"`
	Scope     string    `json:"scope,omitempty"`
	Rule      string    `json:"rule,omitempty"`
	PlanHash  string    `json:"plan_hash,omitempty"`
	ExpiresAt time.Time `json:"expires_at,omitzero"`
	// DecidedBy and KeyFingerprint are a decision's: who, and with which
	// enrolled key when it was out of band.
	DecidedBy      *Principal `json:"decided_by,omitempty"`
	KeyFingerprint string     `json:"key_fingerprint,omitempty"`
	// DecidedSameSurface is an out-of-band approve made, with a passkey, on
	// the surface the request came through (I5, 2026-09-30).
	DecidedSameSurface bool `json:"decided_same_surface,omitempty"`
	// Approvers and Approved are, on an approval asking for more than one
	// approver, how many distinct approvers it asks for and how many have
	// approved so far.
	Approvers int `json:"approvers,omitempty"`
	Approved  int `json:"approved,omitempty"`
	// Uses is a grant's count of uses, with this one.
	Uses int `json:"uses,omitempty"`
	// GrantOnProtectedTarget marks the use of a session or window grant on
	// a prod, shared, not-ours or unlabeled target: policy allowed it, and
	// it is loud (P3-5, D5).
	GrantOnProtectedTarget bool `json:"grant_on_protected_target,omitempty"`
}

// BreakGlassRef is a break-glass use as the audit log records it.
type BreakGlassRef struct {
	Reason string `json:"reason"`
	// Protected is a prod, shared, not-ours or unlabeled target, where the
	// use is completed with a passkey on the console.
	Protected bool `json:"protected"`
	// ApprovalID is the break-glass approval, on an acknowledgment.
	ApprovalID string `json:"approval_id,omitempty"`
}

// EgressAction is one egress rule's decision on a result: which label, at
// which places, what it did or would do, and how much it withheld.
type EgressAction struct {
	Rule     string   `json:"rule"`
	Label    string   `json:"label"`
	Action   string   `json:"action"`
	Mode     string   `json:"mode"`
	Pointers []string `json:"pointers"`
	// Applied is true when the rule enforced and the result was changed or
	// refused; false in shadow, where it records what would have happened.
	Applied bool `json:"applied"`
	// Withheld counts what a cap or mask held back (lines, elements or
	// characters), or would have in shadow.
	Withheld int `json:"withheld,omitempty"`
}
