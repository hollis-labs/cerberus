package mcp

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"

	libauth "github.com/hollis-labs/libs/security/auth"

	"github.com/hollis-labs/cerberus/internal/redact"
)

// Additions are the tools this build serves beyond main's catalog, each reviewed on purpose
// (TestServedCatalogIsMain checks main's 73 unchanged and these exactly, schema and all). Main's
// catalog stays the dump of main; a tool is added here, never by regenerating main-catalog.json.
func Additions() []Def {
	return append([]Def{approvalDecideDef()}, fleetSSHDefs()...)
}

// ApprovalDecideTool decides a pending approval: any principal holding cerberus.approve may, on
// any surface (grant-based authority), so an MCP client whose key holds it decides here.
const ApprovalDecideTool = "cerberus_approval_decide"

func approvalDecideDef() Def {
	return Def{
		Name: ApprovalDecideTool,
		Description: "Approve or deny a pending approval. It needs the cerberus.approve scope on this client's key; without it, " +
			"your operator decides it. Decide only when the person you work for asked you to, after reading what it runs " +
			"(cerberus_approval_wait returns the approval). Once approved, retry the call that asked for it with the same " +
			"arguments and approval_id. The operator may refuse self-approval (cerberus.approvals.allow_self_approval): " +
			"then an approval this client asked for is decided by someone else.",
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"properties": map[string]any{
				"approval_id": map[string]any{"type": "string", "description": "Approval ID, from approval_pending."},
				"approve":     map[string]any{"type": "boolean", "description": "true to approve, false to deny."},
				"reason":      map[string]any{"type": "string", "description": "Why, for the operator and the record."},
			},
			"required": []any{"approval_id", "approve"},
		},
		DestructiveHint: true,
	}
}

// approvalDecideResult is the tool's answer: the approval as decided and what to do next.
type approvalDecideResult struct {
	Success  bool            `json:"success"`
	Approval json.RawMessage `json:"approval"`
	NextStep string          `json:"next_step"`
}

func approvalDecide(ctx context.Context, b Backend, args map[string]any) (any, error) {
	id := str(args, "approval_id")
	if id == "" {
		return required("approval_id")
	}
	approve, ok := args["approve"].(bool)
	if !ok {
		return toolResult(lifecycleResult{Success: false, Error: "approve is required: true to approve, false to deny"})
	}
	body := map[string]any{"approve": approve}
	if r := str(args, "reason"); r != "" {
		body["reason"] = r
	}
	var raw json.RawMessage
	if err := b.Do(ctx, http.MethodPost, "/approvals/"+url.PathEscape(id)+"/decide", body, &raw); err != nil {
		return nil, decideRefusal(err, id)
	}
	next := redact.Guidance("denied: the call it was asked for does not run under it")
	var head struct {
		Status    string            `json:"status"`
		Approvers int               `json:"approvers"`
		Approvals []json.RawMessage `json:"approvals"`
	}
	_ = json.Unmarshal(raw, &head)
	switch {
	case approve && head.Status == "pending" && head.Approvers > 1:
		// One approve of several: the approval stays pending for the others.
		next = redact.Guidance("%d of %d approved: approval %s stays pending until %d distinct principals holding cerberus.approve approve it; "+
			"this identity counts once. Call cerberus_approval_wait with id %s, and once it is approved retry the call with approval_id %s",
			len(head.Approvals), head.Approvers, id, head.Approvers, id, id)
	case approve:
		next = redact.Guidance("approved: retry the call that asked for it, with the same arguments and approval_id %s. It can be used once", id)
	}
	return approvalDecideResult{Success: true, Approval: raw, NextStep: next.Error()}, nil
}

// decideRefusal turns the decide route's refusal into a result that says what happened and what
// to do: a missing scope, an unknown id and a decided or expired approval each say so; anything
// else (a self-approval the operator's setting refuses) is the server's text, with the operator as
// the next step.
func decideRefusal(err error, id string) error {
	if errors.Is(err, libauth.ErrForbidden) {
		return decideFailure(redact.Guidance("this client's key does not hold the cerberus.approve scope, so it cannot decide approval %s", id).Error(),
			"insufficient_scope", noScopeNextStep(id))
	}
	var r *Refusal
	if !errors.As(err, &r) {
		return err
	}
	switch {
	case r.Status == http.StatusForbidden && r.Code == "scope_required":
		return decideFailure(redact.Guidance("this client's key does not hold the cerberus.approve scope, so it cannot decide approval %s", id).Error(),
			r.Code, noScopeNextStep(id))
	case r.Status == http.StatusNotFound:
		return decideFailure(redact.Guidance("no approval %s", id).Error(), r.Code,
			redact.Guidance("check the id: use the approval id from the approval_pending answer").Error())
	case r.Status == http.StatusConflict && r.Code == "approval_already_approved":
		return decideFailure(r.Message, r.Code,
			redact.Guidance("your approve already counts; other principals holding cerberus.approve approve it. Call cerberus_approval_wait with id %s to see when it is approved", id).Error())
	case r.Status == http.StatusConflict:
		return decideFailure(r.Message, r.Code,
			redact.Guidance("it is not pending any more: call cerberus_approval_wait with id %s to see what happened to it", id).Error())
	case r.Status == http.StatusForbidden:
		return decideFailure(r.Message, r.Code,
			redact.Guidance("you may not decide this one: ask your operator to decide approval %s, then call cerberus_approval_wait with id %s", id, id).Error())
	}
	return err
}

func noScopeNextStep(id string) string {
	return redact.Guidance("ask your operator to decide approval %s (on the Cerberus console, or with a key holding cerberus.approve), "+
		"then call cerberus_approval_wait with id %s", id, id).Error()
}

func decideFailure(msg, code, next string) error {
	return toolFailure{message: msg, content: toolRefusal{Success: false, Error: msg, Code: code, NextStep: next}}
}
