package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/hollis-labs/substrate/apierr"

	"github.com/hollis-labs/cerberus/internal/opsref"
	"github.com/hollis-labs/cerberus/internal/supervise"
)

// DeployRecordArgs is the body of POST /api/deploys/record: a deploy Cerberus did not run, as
// `cerberus deploy record` reports it (docs/ops-deploy-sink.md). The Ops identifiers are the
// ones the caller resolved (its flags, then its environment); the server fills the empty ones
// from cerberus.ops.map.
type DeployRecordArgs struct {
	Resource     string `json:"resource"`
	Revision     string `json:"revision,omitempty"`
	Outcome      string `json:"outcome"`
	Health       string `json:"health,omitempty"`
	OpsID        string `json:"ops_id,omitempty"`
	WorkstreamID string `json:"workstream_id,omitempty"`
	Task         string `json:"task,omitempty"`
}

// DeployRecordResult is what was recorded: the record's operation id and the identifiers as
// resolved.
type DeployRecordResult struct {
	OperationID  string `json:"operation_id"`
	Resource     string `json:"resource"`
	Outcome      string `json:"outcome"`
	Revision     string `json:"revision,omitempty"`
	Health       string `json:"health,omitempty"`
	OpsID        string `json:"ops_id,omitempty"`
	WorkstreamID string `json:"workstream_id,omitempty"`
	Task         string `json:"task,omitempty"`
}

// deployRecord serves POST /api/deploys/record (cerberus.operate). It writes one outcome record
// and nothing runs, so there is no policy decision, as on main; the Ops post is the audit
// sink's, in the background, and never fails or delays the answer. The body is strict: this
// route has no older server to stay compatible with.
func (a *API) deployRecord(w http.ResponseWriter, r *http.Request) {
	if a.o.Deploys == nil {
		apierr.Write(w, http.StatusConflict, "observe_mode",
			"this Cerberus is in observe mode, so it records no deploy: the old Cerberus still records them", nil)
		return
	}
	var args DeployRecordArgs
	dec := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&args); err != nil {
		apierr.Write(w, http.StatusBadRequest, "invalid_args", fmt.Sprintf("decode deploy record body: %v", err), nil)
		return
	}
	ctx := GateContext(r.Context())
	rec, err := a.o.Deploys.RecordDeploy(ctx, supervise.DeployRecord{
		Resource: args.Resource, Revision: args.Revision, Outcome: args.Outcome, Health: args.Health,
		Refs: opsref.Refs{OpsID: args.OpsID, WorkstreamID: args.WorkstreamID, Task: args.Task},
	})
	if err != nil {
		var refusal *supervise.Refusal
		if errors.As(err, &refusal) {
			apierr.Write(w, refusal.Status, refusal.Code, refusal.Message, nil)
			return
		}
		writeErr(w, err)
		return
	}
	writeScoped(ctx, w, DeployRecordResult{
		OperationID: rec.OperationID, Resource: rec.Target.Resource, Outcome: rec.DeployOutcome, Revision: rec.Revision, Health: rec.Health,
		OpsID: rec.OpsID, WorkstreamID: rec.WorkstreamID, Task: rec.Task,
	})
}
