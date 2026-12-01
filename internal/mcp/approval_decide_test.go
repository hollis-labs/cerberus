package mcp_test

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/hollis-labs/cerberus/internal/api"
	cmcp "github.com/hollis-labs/cerberus/internal/mcp"
)

// decideBackend records the calls a tool makes and answers each with err, or with answer.
type decideBackend struct {
	calls  []string
	bodies []string
	err    error
	answer string
}

func (d *decideBackend) Do(_ context.Context, method, path string, in, out any) error {
	body, _ := json.Marshal(in)
	d.calls = append(d.calls, method+" "+path)
	d.bodies = append(d.bodies, string(body))
	if d.err != nil {
		return d.err
	}
	if out != nil {
		return json.Unmarshal([]byte(d.answer), out)
	}
	return nil
}

var approveScopes = []string{api.ScopeRead, api.ScopeApprove}

// The tool posts the decision to the decide route, with the reason, and answers the approval and
// the next step.
func TestApprovalDecideCallsTheRoute(t *testing.T) {
	for _, approve := range []bool{true, false} {
		b := &decideBackend{answer: `{"id":"apr_1","status":"approved"}`}
		app := mcpApp(t)
		if err := cmcp.Register(app, b); err != nil {
			t.Fatal(err)
		}
		cs := connect(t, app, approveScopes)
		out, isErr := call(t, cs, cmcp.ApprovalDecideTool, map[string]any{"approval_id": "apr_1", "approve": approve, "reason": "asked to"})
		if isErr || len(b.calls) != 1 || b.calls[0] != "POST /approvals/apr_1/decide" {
			t.Fatalf("decide approve=%v: %v %s, calls %v", approve, isErr, out, b.calls)
		}
		var body map[string]any
		if err := json.Unmarshal([]byte(b.bodies[0]), &body); err != nil || body["approve"] != approve || body["reason"] != "asked to" {
			t.Fatalf("decide body %s", b.bodies[0])
		}
		var res struct {
			Success  bool `json:"success"`
			Approval struct {
				ID string `json:"id"`
			} `json:"approval"`
			NextStep string `json:"next_step"`
		}
		if err := json.Unmarshal([]byte(out), &res); err != nil || !res.Success || res.Approval.ID != "apr_1" {
			t.Fatalf("decide answer %s", out)
		}
		if approve != strings.Contains(res.NextStep, "approval_id apr_1") {
			t.Fatalf("approve=%v next step %q", approve, res.NextStep)
		}
	}
}

// A missing argument is answered without calling the route.
func TestApprovalDecideNeedsItsArguments(t *testing.T) {
	b := &decideBackend{}
	app := mcpApp(t)
	if err := cmcp.Register(app, b); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, app, approveScopes)
	if out, isErr := call(t, cs, cmcp.ApprovalDecideTool, map[string]any{"approve": true}); !isErr || !strings.Contains(out, "approval_id is required") {
		t.Fatalf("no approval_id: %v %s", isErr, out)
	}
	if out, isErr := call(t, cs, cmcp.ApprovalDecideTool, map[string]any{"approval_id": "apr_1"}); !isErr || !strings.Contains(out, "approve is required") {
		t.Fatalf("no approve: %v %s", isErr, out)
	}
	if len(b.calls) != 0 {
		t.Fatalf("calls %v", b.calls)
	}
}

type decideRefusal struct {
	Success  bool   `json:"success"`
	Error    string `json:"error"`
	Code     string `json:"code"`
	NextStep string `json:"next_step"`
}

func decideRefused(t *testing.T, out string, isErr bool) decideRefusal {
	t.Helper()
	var r decideRefusal
	if !isErr || json.Unmarshal([]byte(out), &r) != nil || r.Success {
		t.Fatalf("not a refusal: %v %s", isErr, out)
	}
	if strings.Contains(r.Error+r.NextStep, "cannot approve") {
		t.Fatalf("a refusal says the client can never approve: %s", out)
	}
	return r
}

// A client whose scopes lack cerberus.approve is refused before the route is called, and told it
// is the scope it lacks and that its operator decides.
func TestApprovalDecideWithoutTheScope(t *testing.T) {
	b := &decideBackend{}
	app := mcpApp(t)
	if err := cmcp.Register(app, b); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, app, stdioScopes)
	out, isErr := call(t, cs, cmcp.ApprovalDecideTool, map[string]any{"approval_id": "apr_1", "approve": true})
	r := decideRefused(t, out, isErr)
	if len(b.calls) != 0 || !strings.Contains(r.Error, "does not hold the cerberus.approve scope") || !strings.Contains(r.NextStep, "ask your operator to decide approval apr_1") {
		t.Fatalf("without the scope: %s, calls %v", out, b.calls)
	}
}

// The route's refusals are clear results: a key without the scope (403 scope_required), another
// 403 (a self-approval the operator refuses), an unknown id (404) and a decided one (409).
func TestApprovalDecideMapsTheRoutesRefusals(t *testing.T) {
	for _, tc := range []struct {
		refusal         cmcp.Refusal
		code, err, next string
	}{
		{cmcp.Refusal{Status: 403, Code: "scope_required", Message: "missing scope cerberus.approve"}, "scope_required",
			"does not hold the cerberus.approve scope", "ask your operator to decide approval apr_1"},
		{cmcp.Refusal{Status: 403, Code: "approver_refused", Message: "self-approval is off: another principal decides approval apr_1"}, "approver_refused",
			"self-approval is off", "ask your operator to decide approval apr_1"},
		{cmcp.Refusal{Status: 404, Code: "not_found", Message: `no approval "apr_1"`}, "not_found",
			"no approval apr_1", "the approval id from the approval_pending answer"},
		{cmcp.Refusal{Status: 409, Code: "approval_not_pending", Message: "approval apr_1 is no longer pending"}, "approval_not_pending",
			"approval apr_1 is no longer pending", "call cerberus_approval_wait with id apr_1"},
		{cmcp.Refusal{Status: 409, Code: "approval_already_approved", Message: "you have already approved apr_1"}, "approval_already_approved",
			"already approved apr_1", "your approve already counts"},
	} {
		refusal := tc.refusal
		b := &decideBackend{err: &refusal}
		app := mcpApp(t)
		if err := cmcp.Register(app, b); err != nil {
			t.Fatal(err)
		}
		cs := connect(t, app, approveScopes)
		out, isErr := call(t, cs, cmcp.ApprovalDecideTool, map[string]any{"approval_id": "apr_1", "approve": true})
		r := decideRefused(t, out, isErr)
		if len(b.calls) != 1 || r.Code != tc.code || !strings.Contains(r.Error, tc.err) || !strings.Contains(r.NextStep, tc.next) {
			t.Fatalf("%d %s: %s", tc.refusal.Status, tc.refusal.Code, out)
		}
	}
}

// An approve that leaves a multi-approver approval pending says "k of N approved" and to wait.
func TestApprovalDecideSaysKOfN(t *testing.T) {
	b := &decideBackend{answer: `{"id":"apr_1","status":"pending","approvers":2,"approvals":[{"approve":true}],"progress":"1 of 2 approved"}`}
	app := mcpApp(t)
	if err := cmcp.Register(app, b); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, app, approveScopes)
	out, isErr := call(t, cs, cmcp.ApprovalDecideTool, map[string]any{"approval_id": "apr_1", "approve": true})
	var res struct {
		Success  bool   `json:"success"`
		NextStep string `json:"next_step"`
	}
	if isErr || json.Unmarshal([]byte(out), &res) != nil || !res.Success || !strings.Contains(res.NextStep, "1 of 2 approved") ||
		!strings.Contains(res.NextStep, "cerberus_approval_wait with id apr_1") {
		t.Fatalf("partial approve: %v %s", isErr, out)
	}
}
