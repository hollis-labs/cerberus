package supervise

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/hollis-labs/cerberus/internal/config"
	localconn "github.com/hollis-labs/cerberus/internal/connector/local"
	"github.com/hollis-labs/cerberus/internal/domain"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/registry"
	"github.com/hollis-labs/cerberus/internal/settings"
	"github.com/hollis-labs/cerberus/internal/storage"
)

// OpResult is a mutation's result in the old build's shape (cerbapi OpResult). A failure after
// the gate is Success false with Error, never an error: the API answers it with 200.
type OpResult struct {
	Warnings       []string                      `json:"warnings,omitempty"`
	BuildPerformed bool                          `json:"build_performed"`
	Activation     *localconn.ActivationArtifact `json:"activation,omitempty"`
	Success        bool                          `json:"success"`
	ServiceID      string                        `json:"service_id"`
	Message        string                        `json:"message,omitempty"`
	BuildOutput    string                        `json:"build_output,omitempty" cerb:"untrusted"`
	BuildLogPath   string                        `json:"build_log_path,omitempty"`
	InstallOutput  string                        `json:"install_output,omitempty" cerb:"untrusted"`
	InstallSkipped bool                          `json:"install_skipped,omitempty"`
	Error          string                        `json:"error,omitempty"`
	// Plan is the call's plan, for a plan request; nothing ran.
	Plan *gate.ConnectorPlan `json:"plan,omitempty"`
}

// Digester keys an applied definition's digest. The Substrate build uses the audit chain's
// digest key, copied from the old tree, so a digest migrated from runtime/applied.json compares
// equal (docs/substrate-port-plan.md, section 6).
type Digester interface {
	Digest(v any) string
}

// appliedVerbs record the definition they ran, as in the old build (cerbapi appliedVerbs).
var appliedVerbs = map[string]bool{localconn.OpApply: true, localconn.OpDeploy: true, localconn.OpReload: true, localconn.OpSync: true}

// failed is the old build's post-gate failure: 200 with success false.
func failed(id string, err error) *OpResult {
	return &OpResult{Success: false, ServiceID: id, Error: err.Error()}
}

// Mutate runs one verb, through the operation gate as the old build's recordMutation did. A
// refusal before the run is an error: a *Refusal for observe mode, an unknown verb or a
// missing acknowledgment, and a *gate.Error for the gate's own (policy, approvals, brakes),
// which the API maps with gate.HTTPError. Everything after the gate is an OpResult, with
// Success false when the run failed. In supervise mode the order is the old build's: the
// acknowledgment, then the gate (intent record, brakes, policy and approval), then the run,
// the applied digest, egress on the result and the outcome record.
func (s *Service) Mutate(ctx context.Context, req Request) (*OpResult, error) {
	if _, ok := operation(req.Verb); !ok {
		return nil, requireAck(req)
	}
	// Observe mode refuses before anything else (legacy-routes.md: L7 and L8 answer 409
	// observe_mode until the handover).
	if s.o.Mode != settings.ModeSupervise {
		return nil, s.observeRefusal(req.Verb, req.ID)
	}
	if err := requireAck(req); err != nil {
		return nil, err
	}
	// One read of the config for the whole call (M10): the gate labels the target, the plan
	// hashes the definition and the run executes it, all from this.
	cfg, err := s.config()
	if err != nil {
		return failed(req.ID, err), nil
	}
	res := findResource(cfg, req.ID)
	// The Ops identifiers: what the caller resolved (flag, env), then the configured mapping
	// for the resource and its project.
	facts := gate.DeployFacts{Refs: s.resolveOpsRefs(req.Refs, req.ID, cfg)}
	healthURL := ""
	// A deploy's checkout is read once too: the plan hashes it, and the build refuses a tree
	// that changed since (M10).
	if req.Verb == localconn.OpDeploy && res != nil {
		if pspec, perr := localconn.SpecFromResourceConfig(res.Config); perr == nil {
			if localconn.HasBuildStrategy(pspec) {
				ctx = withCheckedSource(ctx, pspec.Dir)
				facts.Revision = checkoutRevision(ctx, pspec.Dir)
			}
			healthURL = strings.TrimSpace(pspec.HealthCheck.URL)
		}
	}
	call, err := s.o.Gate.Begin(ctx, s.mutationSpec(cfg, req, facts))
	if err != nil {
		return nil, err
	}
	if req.Plan {
		shown, planErr := call.ShowPlan(ctx)
		call.Finish(planErr)
		if planErr != nil {
			return nil, planErr
		}
		return &OpResult{Success: true, ServiceID: req.ID, Message: "plan only; nothing ran", Plan: shown}, nil
	}
	out, err := s.run(ctx, cfg, req)
	if err == nil && out != nil && out.Success && appliedVerbs[req.Verb] && res != nil {
		if aerr := storage.SetApplied(ctx, s.o.Store, req.ID, s.o.Digester.Digest(*res), time.Now()); aerr != nil {
			s.o.Logger.Error("supervise.applied_record_failed", "resource", req.ID, "error", aerr.Error())
		}
	}
	if err == nil && out != nil && out.Success && req.Verb == localconn.OpRemove {
		if derr := storage.DeleteApplied(ctx, s.o.Store, req.ID); derr != nil {
			s.o.Logger.Error("supervise.applied_delete_failed", "resource", req.ID, "error", derr.Error())
		}
	}
	if err == nil && out != nil {
		// Egress policy on what comes back (P4-4): build and install output are untrusted.
		out, err = gate.ShapeAs(call, out)
	}
	if req.Verb == localconn.OpDeploy {
		// What the deploy can say about health: it ran to the end, or it did not. The health
		// ref is "<url> ok|failed" when the resource declares a health URL, else plain ok|failed.
		status := "ok"
		if err != nil || out == nil || !out.Success {
			status = "failed"
		}
		call.SetHealth(strings.TrimSpace(healthURL + " " + status))
	}
	call.Finish(resultError(req.Verb, err, out != nil && !out.Success))
	return out, err
}

// run runs a verb that passed the gate.
func (s *Service) run(ctx context.Context, cfg *config.ConfigV2, req Request) (*OpResult, error) {
	s.opMu.Lock()
	defer s.opMu.Unlock()
	switch req.Verb {
	case localconn.OpReload:
		return s.reload(ctx, cfg, req.ID), nil
	case localconn.OpStop:
		return s.stop(ctx, cfg, req.ID), nil
	case localconn.OpDeploy:
		return s.deploy(ctx, cfg, req), nil
	case localconn.OpApply:
		return s.withRoutes(ctx, cfg, req, func() *OpResult { return s.apply(ctx, cfg, req.ID) }), nil
	case localconn.OpSync:
		// The old build's sync answers a canceled call with the error, not a result.
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return s.sync(cfg, req.ID), nil
	case localconn.OpRemove:
		return s.withRoutes(ctx, cfg, req, func() *OpResult { return s.remove(ctx, cfg, req.ID) }), nil
	}
	return nil, fmt.Errorf("unknown resource verb %q", req.Verb)
}

func (s *Service) config() (*config.ConfigV2, error) {
	cfg, err := s.o.Config()
	if err != nil {
		return nil, err
	}
	if cfg == nil {
		return nil, errors.New("no config available")
	}
	return cfg, nil
}

func findResource(cfg *config.ConfigV2, id string) *config.ResourceDef {
	for i := range cfg.Resources {
		if cfg.Resources[i].ID == id {
			return &cfg.Resources[i]
		}
	}
	return nil
}

// requireLocalProcess is the old build's requireLocalProcessResource and spec decode. res is
// nil when the lookup failed and set when only the spec did not decode, because the old
// build's deploy and apply add their warnings only once the resource was found.
func requireLocalProcess(cfg *config.ConfigV2, id string) (*config.ResourceDef, localconn.ProcessSpec, error) {
	res := findResource(cfg, id)
	if res == nil {
		return nil, localconn.ProcessSpec{}, fmt.Errorf("resource %q not found", id)
	}
	if res.Type != string(domain.ResourceProcess) || res.Connector != "local" {
		return nil, localconn.ProcessSpec{}, fmt.Errorf("resource %q is %s/%s; operation currently supports local process resources only", res.ID, res.Type, res.Connector)
	}
	spec, err := localconn.SpecFromResourceConfig(res.Config)
	if err != nil {
		return nil, localconn.ProcessSpec{}, err
	}
	return res, spec, nil
}

func (s *Service) refusePortConflict(ctx context.Context, cfg *config.ConfigV2, id string) error {
	for _, conflict := range registry.AllPortConflicts(cfg.Resources) {
		inConflict := false
		for _, r := range conflict.Resources {
			if r.ID == id {
				inConflict = true
				break
			}
		}
		if !inConflict {
			continue
		}
		var blockers []config.ResourceDef
		for _, r := range conflict.Resources {
			if r.ID == id || s.portPeerBlocks(ctx, r) {
				blockers = append(blockers, r)
			}
		}
		if len(blockers) >= 2 {
			return errors.New(registry.PortConflict{Port: conflict.Port, Resources: blockers}.String())
		}
	}
	return nil
}

// portPeerBlocks reports whether another local process resource sharing a TCP
// port should prevent activation. A peer that is stopped and explicitly marked
// auto_start: false (and not an unpaused auto_restart dev session) does not
// block a same-port replacement; any running/unknown peer or non-disabled peer
// still blocks.
func (s *Service) portPeerBlocks(ctx context.Context, peer config.ResourceDef) bool {
	probeCtx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
	state, err := s.conn.Status(probeCtx, ResourceToDomain(&peer))
	cancel()
	if err != nil || state != domain.StateStopped {
		return true
	}
	if !registry.ExplicitAutoStartFalse(peer.Config) {
		return true
	}
	spec, err := localconn.SpecFromResourceConfig(peer.Config)
	if err != nil {
		return true
	}
	if isDevSession(spec) && spec.AutoRestart {
		paused, perr := storage.Paused(ctx, s.o.Store, peer.ID)
		if perr != nil || !paused {
			return true
		}
	}
	return false
}

func isDevSession(spec localconn.ProcessSpec) bool {
	return spec.Mode == "" || spec.Mode == localconn.ProcessModeDevSession
}

// pause records operator intent for a dev session (pause state, store class A).
func (s *Service) pause(ctx context.Context, id string, paused bool) error {
	return storage.SetPaused(ctx, s.o.Store, id, paused, time.Now())
}

func (s *Service) reload(ctx context.Context, cfg *config.ConfigV2, id string) *OpResult {
	res, spec, err := requireLocalProcess(cfg, id)
	if err != nil {
		return failed(id, err)
	}
	if err := s.refusePortConflict(ctx, cfg, id); err != nil {
		return failed(id, err)
	}
	if err := s.refuseSelf(res); err != nil {
		return failed(id, err)
	}
	if err := s.conn.Reload(ctx, ResourceToDomain(res)); err != nil {
		return failed(id, err)
	}
	if isDevSession(spec) {
		_ = s.pause(ctx, id, false)
	}
	return &OpResult{Success: true, ServiceID: id, Message: fmt.Sprintf("resource %q reloaded successfully", id)}
}

func (s *Service) stop(ctx context.Context, cfg *config.ConfigV2, id string) *OpResult {
	res, spec, err := requireLocalProcess(cfg, id)
	if err != nil {
		return failed(id, err)
	}
	if err := s.refuseSelf(res); err != nil {
		return failed(id, err)
	}
	paused := false
	if isDevSession(spec) {
		if err := s.pause(ctx, id, true); err != nil {
			return failed(id, err)
		}
		paused = true
	}
	if err := s.conn.Stop(ctx, ResourceToDomain(res)); err != nil {
		if paused {
			_ = s.pause(ctx, id, false)
		}
		return failed(id, err)
	}
	return &OpResult{Success: true, ServiceID: id, Message: fmt.Sprintf("resource %q stopped successfully; install state preserved", id)}
}

// finish adds what the old build's deploy and apply add to every result: the config and
// dependency warnings, and the output redacted through the resource's own redactor.
func (s *Service) finish(ctx context.Context, cfg *config.ConfigV2, res *config.ResourceDef, out *OpResult) *OpResult {
	out.Warnings = append(out.Warnings, localconn.ProcessConfigWarnings(res.Config)...)
	out.Warnings = append(out.Warnings, s.dependencyWarnings(ctx, cfg, res)...)
	if spec, err := localconn.SpecFromResourceConfig(res.Config); err == nil {
		r := localconn.OutputRedactor(spec)
		out.Message = r.Text(out.Message)
		out.Error = r.Text(out.Error)
		out.BuildOutput = r.Text(out.BuildOutput)
		out.InstallOutput = r.Text(out.InstallOutput)
	}
	return out
}

func (s *Service) deploy(ctx context.Context, cfg *config.ConfigV2, req Request) *OpResult {
	id := req.ID
	res, spec, err := requireLocalProcess(cfg, id)
	if res == nil {
		return failed(id, err)
	}
	if err != nil {
		return s.finish(ctx, cfg, res, failed(id, err))
	}
	return s.finish(ctx, cfg, res, s.deployRun(ctx, cfg, res, spec, req))
}

func (s *Service) deployRun(ctx context.Context, cfg *config.ConfigV2, res *config.ResourceDef, spec localconn.ProcessSpec, req Request) *OpResult {
	id := res.ID
	if err := s.refusePortConflict(ctx, cfg, id); err != nil {
		return failed(id, err)
	}
	if err := s.refuseSelf(res); err != nil {
		return failed(id, err)
	}
	if err := localconn.ValidateDeployOutput(spec); err != nil {
		return failed(id, err)
	}
	installAfterBuild := ResolveInstallAfterBuild(res.Config, spec.InstallAfterBuild, s.installAfterBuildDefault(), req.InstallAfterBuildOverride)
	ctx, release, err := localconn.WithBuildLock(ctx, spec, id)
	if err != nil {
		return failed(id, err)
	}
	defer release()
	// Under the build lock, the tree must still be the one the gate read.
	if changed := sourceChanged(ctx, spec.Dir); changed != "" {
		return failed(id, errors.New(changed))
	}
	dr := ResourceToDomain(res)
	out := &OpResult{ServiceID: id}
	if localconn.HasBuildStrategy(spec) {
		result, buildErr := localconn.BuildProcessResultContext(ctx, spec)
		if result == nil {
			// An unknown build_strategy kind: fail with buildErr, never panic.
			result = &localconn.BuildResult{}
		}
		out.BuildOutput = strings.TrimSpace(result.Output)
		if p, logErr := localconn.WriteBuildLog(dr, spec, result, buildErr); logErr == nil {
			out.BuildLogPath = p
		}
		if buildErr != nil {
			out.Error = fmt.Sprintf("build failed for resource %q (%s): %s", id, localconn.BuildCommandSummary(spec, result), buildErr.Error())
			if out.BuildLogPath != "" {
				out.Error += fmt.Sprintf(" — see %s", out.BuildLogPath)
			}
			return out
		}
		if installAfterBuild {
			skipped, instOut, installErr := localconn.RunInstallContext(ctx, spec)
			out.InstallOutput = strings.TrimSpace(instOut)
			if installErr != nil {
				out.Error = fmt.Sprintf("install failed for resource %q: %s", id, installErr.Error())
				return out
			}
			out.InstallSkipped = skipped
			if skipped {
				s.o.Logger.Info("resource_runtime.install.skipped", "resource", id, "reason", "no_install_target_in_makefile")
			}
		}
		// The build must have produced the binary an artifact-mode resource runs.
		if spec.RunFrom == localconn.ProcessRunFromArtifact {
			if src, srcErr := localconn.ResolveArtifactSourcePath(spec); srcErr == nil {
				if _, statErr := os.Stat(src); statErr != nil {
					out.Error = fmt.Sprintf(
						"build for %q completed but produced no artifact at %s; the build_strategy output does not match what the service runs (command[0]) — set the build_strategy `output` rule to the built binary",
						id, src)
					out.InstallOutput, out.InstallSkipped = "", false
					return out
				}
			}
		}
	}
	if isDevSession(spec) {
		_ = s.pause(ctx, id, false)
	}
	applyRes, applyErr := s.conn.ActivateBuilt(ctx, dr)
	if applyErr != nil {
		out.BuildLogPath = ""
		out.Error = s.formatApplyError(id, res, spec, applyErr)
		return out
	}
	out.Activation, _ = localconn.InspectActivationArtifact(dr, spec)
	msg := localconn.FormatApplyResultMessage(id, spec, applyRes)
	if localconn.HasBuildStrategy(spec) {
		msg = fmt.Sprintf("resource %q deployed successfully (build completed; runtime %s)", id, applyRes.Action)
	} else {
		msg += "; no build_strategy configured, activated existing output"
	}
	out.Success, out.BuildPerformed, out.Message = true, localconn.HasBuildStrategy(spec), msg
	return out
}

func (s *Service) apply(ctx context.Context, cfg *config.ConfigV2, id string) *OpResult {
	res, spec, err := requireLocalProcess(cfg, id)
	if res == nil {
		return failed(id, err)
	}
	if err != nil {
		return s.finish(ctx, cfg, res, failed(id, err))
	}
	return s.finish(ctx, cfg, res, s.applyRun(ctx, cfg, res, spec))
}

func (s *Service) applyRun(ctx context.Context, cfg *config.ConfigV2, res *config.ResourceDef, spec localconn.ProcessSpec) *OpResult {
	id := res.ID
	if err := s.refusePortConflict(ctx, cfg, id); err != nil {
		return failed(id, err)
	}
	if err := s.refuseSelf(res); err != nil {
		return failed(id, err)
	}
	if isDevSession(spec) {
		_ = s.pause(ctx, id, false)
	}
	dr := ResourceToDomain(res)
	applyRes, err := s.conn.Apply(ctx, dr)
	if err != nil {
		return &OpResult{Success: false, ServiceID: id, Error: s.formatApplyError(id, res, spec, err)}
	}
	activation, _ := localconn.InspectActivationArtifact(dr, spec)
	return &OpResult{
		Activation: activation,
		Success:    true,
		ServiceID:  id,
		Message: localconn.FormatApplyResultMessage(id, spec, applyRes) +
			"; no build ran and source freshness was not checked; use cerberus resource deploy " + id + " --ack after source changes",
	}
}

func (s *Service) formatApplyError(id string, res *config.ResourceDef, spec localconn.ProcessSpec, err error) string {
	msg := strings.TrimSpace(err.Error())
	inspectHint := fmt.Sprintf("run `cerberus resource doctor %s` for a full runtime/install check", id)
	if spec.Mode != localconn.ProcessModeOSService {
		return fmt.Sprintf("%s; %s", msg, inspectHint)
	}
	layout, layoutErr := localconn.DefaultInstallLayout(s.o.Home, ResourceToDomain(res), spec)
	if layoutErr != nil {
		return fmt.Sprintf("%s; %s", msg, inspectHint)
	}
	definition := "plist: " + layout.PlistPath
	if localconn.IsSystemdSupervised(spec) {
		definition = "unit: " + layout.UnitPath
	}
	return fmt.Sprintf("%s; stderr log: %s; stdout log: %s; %s; install: %s; artifact: %s; %s",
		msg,
		filepath.Join(layout.RootDir, "logs", "stderr.log"),
		filepath.Join(layout.RootDir, "logs", "stdout.log"),
		definition,
		layout.RootDir,
		layout.ArtifactPath,
		inspectHint,
	)
}

func (s *Service) sync(cfg *config.ConfigV2, id string) *OpResult {
	res, spec, err := requireLocalProcess(cfg, id)
	if err != nil {
		return failed(id, err)
	}
	if err = s.refuseSelf(res); err != nil {
		return failed(id, err)
	}
	if spec.RunFrom != localconn.ProcessRunFromArtifact {
		return &OpResult{Success: true, ServiceID: id, Message: fmt.Sprintf("resource %q does not use artifact mode; nothing to sync", id)}
	}
	_, syncRes, err := localconn.SyncArtifactInstall(ResourceToDomain(res), spec)
	if err != nil {
		return failed(id, err)
	}
	msg := fmt.Sprintf("resource %q artifact already current", id)
	if syncRes.Changed {
		msg = fmt.Sprintf("resource %q artifact synced", id)
	}
	return &OpResult{Success: true, ServiceID: id, Message: msg}
}

func (s *Service) remove(ctx context.Context, cfg *config.ConfigV2, id string) *OpResult {
	res, spec, err := requireLocalProcess(cfg, id)
	if err != nil {
		return failed(id, err)
	}
	if err := s.refuseSelf(res); err != nil {
		return failed(id, err)
	}
	if isDevSession(spec) {
		_ = s.pause(ctx, id, true)
	}
	if err := s.conn.Destroy(ctx, ResourceToDomain(res)); err != nil {
		return failed(id, err)
	}
	return &OpResult{Success: true, ServiceID: id, Message: fmt.Sprintf("resource %q removed successfully", id)}
}

// installAfterBuildDefault is the global default: the setting, or the old build's true.
func (s *Service) installAfterBuildDefault() bool {
	if s.o.InstallAfterBuild == nil {
		return true
	}
	return *s.o.InstallAfterBuild
}

// ResolveInstallAfterBuild is the old build's precedence: the caller's override, then the
// resource's own key when present, then the global default.
func ResolveInstallAfterBuild(rawCfg map[string]any, resourceVal, globalDefault bool, override *bool) bool {
	if override != nil {
		return *override
	}
	if _, present := rawCfg["install_after_build"]; present {
		return resourceVal
	}
	return globalDefault
}

const statusProbeTimeout = 750 * time.Millisecond

// DependencyWarnings is the advisory dependency check for res against cfg (the portfolio
// projection's dependency_warnings).
func (s *Service) DependencyWarnings(ctx context.Context, cfg *config.ConfigV2, res *config.ResourceDef) []string {
	return s.dependencyWarnings(ctx, cfg, res)
}

// dependencyWarnings are advisory, as in the old build: an explicit operation runs, with each
// unavailable dependency named. Nothing else is started.
func (s *Service) dependencyWarnings(ctx context.Context, cfg *config.ConfigV2, res *config.ResourceDef) []string {
	if len(res.DependsOn) == 0 {
		return nil
	}
	warnings := dependencyCycles(cfg.Resources, res.ID)
	for _, dep := range res.DependsOn {
		d := findResource(cfg, dep)
		if d == nil {
			warnings = append(warnings, fmt.Sprintf("resource %q requires dependency %q, which is not configured", res.ID, dep))
			continue
		}
		if d.Connector != "local" || d.Type != "process" {
			warnings = append(warnings, fmt.Sprintf("resource %q requires dependency %q (%s/%s); availability was not checked", res.ID, dep, d.Connector, d.Type))
			continue
		}
		probeCtx, cancel := context.WithTimeout(ctx, statusProbeTimeout)
		state, err := s.conn.Status(probeCtx, ResourceToDomain(d))
		cancel()
		if err != nil {
			warnings = append(warnings, fmt.Sprintf("resource %q requires dependency %q; availability check failed: %v", res.ID, dep, err))
			continue
		}
		if state != domain.StateRunning && state != domain.StateHealthy {
			warnings = append(warnings, fmt.Sprintf("resource %q requires dependency %q, currently %s; start/repair the dependency first", res.ID, dep, state))
		}
	}
	return warnings
}

// dependencyCycles is the cycle half of the old build's resourceStartupOrder from root.
func dependencyCycles(resources []config.ResourceDef, root string) []string {
	byID := make(map[string]config.ResourceDef, len(resources))
	for _, r := range resources {
		byID[r.ID] = r
	}
	state := map[string]int{}
	var warnings, stack []string
	var visit func(string)
	visit = func(id string) {
		if state[id] == 2 {
			return
		}
		if state[id] == 1 {
			warnings = append(warnings, "dependency cycle: "+strings.Join(append(append([]string(nil), stack...), id), " -> "))
			return
		}
		r, ok := byID[id]
		if !ok {
			return
		}
		state[id] = 1
		stack = append(stack, id)
		for _, dep := range r.DependsOn {
			visit(dep)
		}
		stack = stack[:len(stack)-1]
		state[id] = 2
	}
	visit(root)
	return warnings
}
