package supervise

import (
	"context"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/gitenv"
	"github.com/hollis-labs/cerberus/internal/opsref"
	"github.com/hollis-labs/cerberus/internal/opssink"
	"github.com/hollis-labs/cerberus/internal/settings"
)

// DeployRecord is a deploy done outside `resource deploy` (release scripts for the hub, the
// outposts and the console), reported after the fact by `cerberus deploy record` (main's
// cerbapi.DeployRecord, docs/ops-deploy-sink.md).
type DeployRecord struct {
	Resource string
	Revision string
	// Outcome is deployed, deploy_failed or rolled_back.
	Outcome string
	Health  string
	// Refs are what the caller resolved (flag, env); the mapping completes them.
	Refs opsref.Refs
}

// RecordDeploy writes the audit record of an out-of-band deploy, as main's RecordDeploy did. It
// is the record of a fact, not an operation: nothing runs, so there is no policy decision and no
// intent, only the outcome. The same record drives the deploy.state_changed event (the exporter
// reads the chain) and the Ops post (the gate's audit sink observes it, when cerberus.ops is
// enabled), exactly as for `resource deploy`. Observe mode refuses it: it writes nothing.
func (s *Service) RecordDeploy(ctx context.Context, r DeployRecord) (audit.Record, error) {
	r.Resource = strings.TrimSpace(r.Resource)
	if r.Resource == "" {
		return audit.Record{}, &Refusal{Status: http.StatusBadRequest, Code: "invalid_args", Message: "deploy record: a resource id is required"}
	}
	if !opssink.ValidOutcome(r.Outcome) {
		return audit.Record{}, &Refusal{Status: http.StatusBadRequest, Code: "invalid_args", Message: fmt.Sprintf(
			"deploy record: outcome %q is not one of deployed, deploy_failed, rolled_back", r.Outcome)}
	}
	if s.o.Mode != settings.ModeSupervise {
		return audit.Record{}, s.observeRefusal("deploy record", r.Resource)
	}
	// An unreadable config only loses the project mapping: the record of a fact is still written.
	cfg, _ := s.config()
	refs := s.resolveOpsRefs(r.Refs, r.Resource, cfg)
	rec := audit.Record{
		Kind:        audit.KindOutcome,
		OperationID: audit.NewID(),
		Principal:   gate.AuditPrincipal(ctx),
		Connector:   "local",
		Operation:   opssink.OpDeployRecord,
		Target:      audit.Target{Kind: "resource", Fields: map[string]string{"id": r.Resource}, Resource: r.Resource},
		Decision:    audit.DecisionAllowed,
		OutcomeCode: audit.OutcomeOK,
		Posture:     s.o.Gate.Policy().GlobalPosture(),

		OpsID: refs.OpsID, WorkstreamID: refs.WorkstreamID, Task: refs.Task,
		Revision:      strings.TrimSpace(r.Revision),
		Health:        strings.TrimSpace(r.Health),
		DeployOutcome: r.Outcome,
	}
	out, err := s.o.Gate.Sink().Write(rec)
	if err != nil {
		return audit.Record{}, fmt.Errorf("the audit log could not be written, so the deploy was not recorded: %w", err)
	}
	return out, nil
}

// resolveOpsRefs completes the identifiers a caller sent with the configured mapping (the
// resource's entry, then its project's). An identifier nothing names stays empty: a deploy is
// never refused for a missing one.
func (s *Service) resolveOpsRefs(given opsref.Refs, id string, cfg *config.ConfigV2) opsref.Refs {
	if s.o.OpsMapping == nil {
		return given.Clean()
	}
	project := ""
	if cfg != nil {
		if res := findResource(cfg, id); res != nil {
			project = res.Project
		}
	}
	return given.Fill(s.o.OpsMapping().Lookup(id, project))
}

// checkoutRevision is the short commit of a checkout, "" when it cannot be read. Best effort:
// the revision is evidence, and a deploy does not depend on it.
func checkoutRevision(ctx context.Context, dir string) string {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	out, err := gitenv.Command(ctx, dir, "rev-parse", "--short=12", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}
