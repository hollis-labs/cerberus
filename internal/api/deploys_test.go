package api

import (
	"context"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/opsref"
	"github.com/hollis-labs/cerberus/internal/supervise"
)

// The Ops identifiers travel as body fields of the mutation routes: they only annotate the
// records, so an older server that ignores them runs the same operation (AGENTS.md).
func TestMutationBodyCarriesOpsIdentifiers(t *testing.T) {
	m := &recordingMutator{out: &supervise.OpResult{Success: true, ServiceID: "web"}}
	h := mutatingAPI(t, m)
	code, _ := post(t, h, "/api/resources/web/deploy", strings.NewReader(`{"acknowledged":true,"ops_id":" ops-x ","workstream_id":"workstream:W","task":"CW-1"}`))
	want := supervise.Request{Verb: "deploy", ID: "web", Acknowledged: true, Refs: opsref.Refs{OpsID: "ops-x", WorkstreamID: "workstream:W", Task: "CW-1"}}
	if code != 200 || len(m.got) != 1 || !reflect.DeepEqual(m.got[0], want) {
		t.Fatalf("deploy = %d, request %+v, want %+v", code, m.got, want)
	}
}

type recordingDeploys struct {
	got []supervise.DeployRecord
	err error
}

func (d *recordingDeploys) RecordDeploy(_ context.Context, r supervise.DeployRecord) (audit.Record, error) {
	d.got = append(d.got, r)
	if d.err != nil {
		return audit.Record{}, d.err
	}
	return audit.Record{OperationID: "op-1", Target: audit.Target{Resource: strings.TrimSpace(r.Resource)}, DeployOutcome: r.Outcome,
		Revision: r.Revision, Health: r.Health, OpsID: r.Refs.OpsID, WorkstreamID: "workstream:mapped", Task: r.Refs.Task}, nil
}

func deploysAPI(t *testing.T, d DeployRecorder) http.Handler {
	t.Helper()
	a, err := New(Options{Resources: func() ([]config.ResourceDef, error) { return fixture(), nil }, Observer: fixedObserver{}, Home: t.TempDir(), Deploys: d})
	if err != nil {
		t.Fatal(err)
	}
	return a.Mux()
}

// POST /api/deploys/record hands the record to the lane and answers what was recorded; its body is
// strict; the lane's refusals keep their status and code; with no lane it is observe mode's 409.
func TestDeployRecordRoute(t *testing.T) {
	d := &recordingDeploys{}
	h := deploysAPI(t, d)
	code, body := post(t, h, "/api/deploys/record", strings.NewReader(`{"resource":"hub","revision":"v1","outcome":"deployed","health":"ok","ops_id":"o","task":"CW-2"}`))
	if code != 200 || !strings.Contains(body, `"operation_id":"op-1"`) || !strings.Contains(body, `"workstream_id":"workstream:mapped"`) || !strings.Contains(body, `"resource":"hub"`) {
		t.Fatalf("record = %d %s", code, body)
	}
	want := supervise.DeployRecord{Resource: "hub", Revision: "v1", Outcome: "deployed", Health: "ok", Refs: opsref.Refs{OpsID: "o", Task: "CW-2"}}
	if len(d.got) != 1 || !reflect.DeepEqual(d.got[0], want) {
		t.Fatalf("handed %+v, want %+v", d.got, want)
	}
	if code, body = post(t, h, "/api/deploys/record", strings.NewReader(`{"resource":"hub","outcome":"deployed","surprise":1}`)); code != 400 || !strings.Contains(body, `"code":"invalid_args"`) {
		t.Fatalf("unknown field = %d %s", code, body)
	}
	d.err = &supervise.Refusal{Status: http.StatusConflict, Code: "observe_mode", Message: "observe"}
	if code, body = post(t, h, "/api/deploys/record", strings.NewReader(`{"resource":"hub","outcome":"deployed"}`)); code != 409 || !strings.Contains(body, `"code":"observe_mode"`) {
		t.Fatalf("refusal = %d %s", code, body)
	}
	if code, body = post(t, deploysAPI(t, nil), "/api/deploys/record", strings.NewReader(`{"resource":"hub","outcome":"deployed"}`)); code != 409 || !strings.Contains(body, `"code":"observe_mode"`) {
		t.Fatalf("no lane = %d %s", code, body)
	}
}
