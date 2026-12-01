package approval

import (
	"bytes"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/hollis-labs/cerberus/internal/audit"
)

// approverA and approverB are two identities holding the approve grant.
var (
	approverA = audit.Principal{Kind: "human", Via: "web", Session: "sess_a", Subject: "user:u_a"}
	approverB = audit.Principal{Kind: "agent", Via: "api", Session: "key:k_b", Subject: "key:k_b"}
)

func signedBy(by audit.Principal) Decision {
	return Decision{Approve: true, By: by, Assertion: []byte("signed")}
}

func requestN(t *testing.T, s *Store, n int) Approval {
	t.Helper()
	a, err := s.Request(Approval{Principal: asker, Connector: "kubernetes", Operation: "delete_pod",
		Effect: "destructive", Target: audit.Target{Kind: "kubernetes.pod", Env: "prod"}, ArgsDigest: "hmac:args", PlanHash: "sha256:plan",
		Rule: "two-person", Channel: ChannelOutOfBand, Approvers: n}, time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func eventTypes(t *testing.T, dir string) []string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(dir, FileName)) //nolint:gosec // the test's own store
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, line := range bytes.Split(bytes.TrimSpace(data), []byte("\n")) {
		var ev Event
		if err := json.Unmarshal(line, &ev); err != nil {
			t.Fatal(err)
		}
		out = append(out, ev.Type)
	}
	return out
}

var useCheck = ConsumeCheck{Principal: asker, Connector: "kubernetes", Operation: "delete_pod", ArgsDigest: "hmac:args", PlanHash: "sha256:plan", OperationID: "op1"}

// An approval asking for two approvers stays pending after one approve (recorded as
// approve_recorded, "1 of 2 approved"), refuses the same identity twice, is approved by a second
// distinct identity (an ordinary decided event, which is its Decision), and folds the same from
// the file.
func TestTwoApproversNeedTwoDistinctIdentities(t *testing.T) {
	s, _, dir := newStore(t)
	a := requestN(t, s, 2)
	if a.Approvers != 2 || a.Progress != "0 of 2 approved" {
		t.Fatalf("requested %+v", a)
	}
	a, err := s.Decide(a.ID, signedBy(approverA), fakePresence{})
	if err != nil || a.Status != Pending || a.Decision != nil || len(a.Approvals) != 1 || a.Progress != "1 of 2 approved" {
		t.Fatalf("first approve: %+v %v", a, err)
	}
	if _, err = s.Consume(a.ID, useCheck, fakePresence{}); !errors.Is(err, ErrNotApproved) {
		t.Fatalf("consumed with one of two: %v", err)
	}
	// The same identity again, through another session: refused, nothing written.
	again := approverA
	again.Session = "sess_other"
	if _, err = s.Decide(a.ID, signedBy(again), fakePresence{}); !errors.Is(err, ErrAlreadyApproved) {
		t.Fatalf("the same identity twice: %v", err)
	}
	a, err = s.Decide(a.ID, signedBy(approverB), fakePresence{})
	if err != nil || a.Status != Approved || a.Decision == nil || a.Decision.By.Subject != approverB.Subject || len(a.Approvals) != 2 || a.Progress != "2 of 2 approved" {
		t.Fatalf("second approve: %+v %v", a, err)
	}
	if got := strings.Join(eventTypes(t, dir), ","); got != "requested,approve_recorded,decided" {
		t.Fatalf("events %s", got)
	}
	reopened, err := open(dir, s.now)
	if err != nil || len(reopened.Problems) != 0 {
		t.Fatalf("reopen: %v %v", err, reopened.Problems)
	}
	got, _ := reopened.Get(a.ID)
	if got.Status != Approved || len(got.Approvals) != 2 || got.ApprovedBy() != 2 {
		t.Fatalf("folded %+v", got)
	}
	if _, err = reopened.Consume(a.ID, useCheck, fakePresence{}); err != nil {
		t.Fatalf("consume: %v", err)
	}
}

// A deny after one approve decides the approval denied.
func TestADenyAfterOneApproveDenies(t *testing.T) {
	s, _, _ := newStore(t)
	a := requestN(t, s, 3)
	if _, err := s.Decide(a.ID, signedBy(approverA), fakePresence{}); err != nil {
		t.Fatal(err)
	}
	a, err := s.Decide(a.ID, Decision{Approve: false, By: approverB, Reason: "no"}, fakePresence{})
	if err != nil || a.Status != Denied || a.Decision == nil || a.Decision.Approve {
		t.Fatalf("deny: %+v %v", a, err)
	}
	if _, err = s.Decide(a.ID, signedBy(approverB), fakePresence{}); !errors.Is(err, ErrNotPending) {
		t.Fatalf("approve after the deny: %v", err)
	}
}

// Every approving decision is verified when the approval is used: one whose seal does not
// verify (written by something that could write the store) refuses the consume, even with the
// others genuine.
func TestAForgedSecondApproveRefusesConsume(t *testing.T) {
	s, _, _ := newStore(t)
	a := requestN(t, s, 2)
	if _, err := s.Decide(a.ID, signedBy(approverA), fakePresence{}); err != nil {
		t.Fatal(err)
	}
	forged := Decision{Approve: true, By: approverB, Assertion: []byte("forged")}
	if _, err := s.Decide(a.ID, forged, trustAll{}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Consume(a.ID, useCheck, fakePresence{}); !errors.Is(err, ErrNoPresence) {
		t.Fatalf("consumed with a forged second approve: %v", err)
	}
}

type trustAll struct{}

func (trustAll) Verify(Approval, Decision) error { return nil }

// An edited store that decides a two-approver approval approved on one approve does not fold
// it approved; nor does an approve_recorded event by an identity already counted.
func TestTheFoldRefusesTooFewApprovers(t *testing.T) {
	s, _, dir := newStore(t)
	a := requestN(t, s, 2)
	s.mu.Lock()
	err := s.append(Event{Type: EventDecided, ApprovalID: a.ID, Decision: &Decision{Approve: true, By: approverA, Assertion: []byte("signed")}})
	s.mu.Unlock()
	if err == nil {
		t.Fatal("a decided approve with one of two approvers applied")
	}
	reopened, err := open(dir, s.now)
	if err != nil {
		t.Fatal(err)
	}
	if got, _ := reopened.Get(a.ID); got.Status != Pending || len(reopened.Problems) == 0 {
		t.Fatalf("folded %+v, problems %v", got, reopened.Problems)
	}
}

// One approver is written and read exactly as before multi-approver: no approvers, no
// approvals and no progress on the events or the approval, one decided event, and a requested
// approvers of 1 is the same as none. Policy asking for more approvers than the approval was
// met with refuses it.
func TestOneApproverIsUnchanged(t *testing.T) {
	s, _, dir := newStore(t)
	a := requestN(t, s, 1)
	if a.Approvers != 0 || a.Progress != "" {
		t.Fatalf("requested %+v", a)
	}
	a, err := s.Decide(a.ID, signedBy(approverA), fakePresence{})
	if err != nil || a.Status != Approved || len(a.Approvals) != 0 || a.ApprovedBy() != 1 {
		t.Fatalf("decide %+v %v", a, err)
	}
	data, _ := os.ReadFile(filepath.Join(dir, FileName)) //nolint:gosec // the test's own store
	for _, field := range []string{`"approvers"`, `"approvals"`, `"progress"`} {
		if bytes.Contains(data, []byte(field)) {
			t.Fatalf("a one-approver store carries %s:\n%s", field, data)
		}
	}
	if got := strings.Join(eventTypes(t, dir), ","); got != "requested,decided" {
		t.Fatalf("events %s", got)
	}
	more := useCheck
	more.RequireApprovers = 2
	if _, err = s.Consume(a.ID, more, fakePresence{}); !errors.Is(err, ErrTooFewApprovers) {
		t.Fatalf("policy now asking for two: %v", err)
	}
	if _, err = s.Consume(a.ID, useCheck, fakePresence{}); err != nil {
		t.Fatalf("consume: %v", err)
	}
}

// A decision recorded without an identity (a decision 0.1 owner-session approve) counts as its
// session; decisions with nothing to tell them apart count as one.
func TestDeciderKey(t *testing.T) {
	session := Decision{By: audit.Principal{Kind: "human", Via: "web", Session: "sess_owner"}, KeyFingerprint: "owner-session:0123456789abcdef"}
	if DeciderKey(session) != "session:sess_owner" || DeciderKey(signedBy(approverA)) != "id:user:u_a" {
		t.Fatalf("keys %q %q", DeciderKey(session), DeciderKey(signedBy(approverA)))
	}
	if DeciderKey(Decision{}) != DeciderKey(Decision{By: audit.Principal{Kind: "agent"}}) {
		t.Fatal("two unknown deciders count as two")
	}
}
