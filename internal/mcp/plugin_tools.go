package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"sort"
	"sync"
	"time"

	gmcp "github.com/hollis-labs/libs/mcp/plugin-mcp/go-mcp/server"
	"github.com/hollis-labs/substrate/module"
	smcp "github.com/hollis-labs/substrate/modules/mcp"

	contract "github.com/hollis-labs/cerberus/pkg/connector"
	"github.com/hollis-labs/cerberus/pkg/plugin"
)

// Plugin operations reach MCP as generated tools, one per operation the operator exposed under
// `<id>: mcp: expose: [...]` in cerberus.connectors (main's connector-config.yaml). Exposure is
// default-deny: a loaded plugin with nothing listed serves no tools, so installing a plugin never
// silently widens what an agent can call; under the permissive posture an undeclared list exposes
// the plugin's exposable operations, as on main (the admin lane reports that as mcp_expose).
//
// A generated tool is named plugin.ToolNameForOperation(id, op), takes the definition's input
// schema plus dry_run, acknowledged and approval_id where the contract calls for them, gets its
// hints from the operation's effective contract (a gap reads as exec), and runs through the admin
// lane's operations route (POST /api/connectors/{id}/operations/{op}, admin.Service.Execute), the
// one path that gates, refuses, redacts and audits, like every hand-written connector tool. This
// is main's internal/mcp/plugin_tools.go over the port's Backend; the generated tools are dynamic
// and not part of main-catalog.json.

// PluginToolRefreshInterval is how often a served tool list is reconciled with the serving
// Cerberus's loaded plugins and their exposure. `cerberus mcp` is a separate process from it, so a
// change there is noticed by polling; a client learns of it through notifications/tools/list_changed.
const PluginToolRefreshInterval = 15 * time.Second

// PluginToolScope is the scope-table entry every generated tool is authorized under. The table
// is built once at start and is not safe to write while serving, so a tool that comes and goes
// with a plugin cannot have its own entry: each authorizes as this name, which Register maps to
// cerberus.admin, the scope of the operations route the tool calls (stricter than main's
// per-effect scope for a read, never wider, as for cerberus_ssh_status). The name is reserved:
// "plugin" is a host-served id no plugin can claim.
const PluginToolScope = "cerberus_plugin_operation"

// validToolName is MCP's tool-name grammar.
var validToolName = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// Host-added arguments. They are not operation arguments, so a definition that declares one of
// them cannot have a generated tool: the call would be ambiguous.
const (
	argDryRun       = "dry_run"
	argAcknowledged = "acknowledged"
	argApprovalID   = "approval_id"
)

// PluginToolSet is the generated tools the serving Cerberus's state calls for, and the exposures
// it refused.
type PluginToolSet struct {
	Tools   []gmcp.Tool
	Refused []string
}

// exposure is the part of GET /api/plugins/connectors the generator reads.
type exposure struct {
	ID        string   `json:"id"`
	Loaded    bool     `json:"loaded"`
	MCPExpose []string `json:"mcp_expose"`
}

// PluginTools builds the generated tools for every loaded managed plugin's exposed operations.
// reserved holds the names the catalog's tools occupy; a generated tool that would take one of
// them is refused rather than shadowing it. Each tool authorizes against app's scope table
// (PluginToolScope) and calls b.
func PluginTools(ctx context.Context, app *module.App, b Backend, reserved map[string]bool) (PluginToolSet, error) {
	var plugins []exposure
	if err := b.Do(ctx, http.MethodGet, "/plugins/connectors", nil, &plugins); err != nil {
		return PluginToolSet{}, fmt.Errorf("list managed plugins: %w", err)
	}
	var exposing []exposure
	for _, p := range plugins {
		if p.Loaded && len(p.MCPExpose) > 0 {
			exposing = append(exposing, p)
		}
	}
	if len(exposing) == 0 {
		return PluginToolSet{}, nil
	}
	var defs []contract.Definition
	if err := b.Do(ctx, http.MethodGet, "/connectors", nil, &defs); err != nil {
		return PluginToolSet{}, fmt.Errorf("list connectors: %w", err)
	}
	byID := make(map[string]contract.Definition, len(defs))
	for _, def := range defs {
		byID[def.ID] = def
	}

	var set PluginToolSet
	for _, p := range exposing {
		def, ok := byID[p.ID]
		if !ok {
			set.Refused = append(set.Refused, fmt.Sprintf("plugin %q is loaded but has no definition; exposing nothing", p.ID))
			continue
		}
		for _, name := range p.MCPExpose {
			op, ok := def.Operation(name)
			if !ok {
				set.Refused = append(set.Refused, fmt.Sprintf("plugin %q exposes %q, which its definition does not declare", p.ID, name))
				continue
			}
			tool, err := pluginTool(app, b, p.ID, op)
			if err != nil {
				set.Refused = append(set.Refused, err.Error())
				continue
			}
			if reserved[tool.Name] {
				set.Refused = append(set.Refused, fmt.Sprintf("plugin %q operation %q would be served as %s, which a built-in tool already is; not generated", p.ID, name, tool.Name))
				continue
			}
			set.Tools = append(set.Tools, tool)
		}
	}
	sort.Slice(set.Tools, func(i, j int) bool { return set.Tools[i].Name < set.Tools[j].Name })
	return set, nil
}

// pluginTool builds the tool for one exposed operation. op is the definition's effective
// contract, so an operation with no effect reads as exec and its hints say so.
func pluginTool(app *module.App, b Backend, connectorID string, op contract.Operation) (gmcp.Tool, error) {
	name := plugin.ToolNameForOperation(connectorID, op.Name)
	if !validToolName.MatchString(name) {
		return gmcp.Tool{}, fmt.Errorf("plugin %q operation %q would be served as %q, which is not a valid MCP tool name; not generated", connectorID, op.Name, name)
	}
	schema := cloneJSON(op.InputSchema)
	if schema == nil {
		schema = map[string]any{"type": "object"}
	}
	props, _ := schema["properties"].(map[string]any)
	if props == nil {
		props = map[string]any{}
		schema["properties"] = props
	}
	for _, reservedArg := range []string{argDryRun, argAcknowledged, argApprovalID} {
		if _, clash := props[reservedArg]; clash {
			return gmcp.Tool{}, fmt.Errorf("plugin %q operation %q declares an argument named %q, which the host adds itself; not generated", connectorID, op.Name, reservedArg)
		}
	}
	if op.SupportsDry {
		props[argDryRun] = map[string]any{"type": "boolean", "description": "Preview without changing anything. The preview is the plugin's claim; Cerberus does not verify it."}
	}
	if op.RequiresAck {
		props[argAcknowledged] = map[string]any{"type": "boolean", "description": fmt.Sprintf("Acknowledge this %s operation. Required unless dry_run.", op.Effect)}
	}
	// main's withApprovalArg: anything but a read can need an approval.
	if op.Effect != contract.EffectRead {
		props[argApprovalID] = map[string]any{"type": "string", "description": "The approval id from an approval_pending answer, once it is approved (by any principal holding cerberus.approve). Retry with exactly the same arguments; anything different is plan_stale."}
	}

	description := op.Description
	if description == "" {
		description = op.Name
	}
	operationName := op.Name
	hints := contract.HintsFor(op)
	return gmcp.Tool{
		Name:            name,
		Description:     fmt.Sprintf("%s (plugin %s, effect %s)", description, connectorID, op.Effect),
		InputSchema:     schema,
		ReadOnlyHint:    hints.ReadOnly,
		DestructiveHint: hints.Destructive,
		IdempotentHint:  hints.Idempotent,
		OpenWorldHint:   hints.OpenWorld,
		Handler: withRequestScope(func(ctx context.Context, args map[string]any) (any, error) {
			if err := smcp.Authorize(ctx, app, PluginToolScope); err != nil {
				return nil, err
			}
			cfg := make(map[string]any, len(args))
			for key, value := range args {
				if key == argDryRun || key == argAcknowledged || key == argApprovalID {
					continue
				}
				cfg[key] = value
			}
			out, err := operation(ctx, b, connectorID, operationName, cfg, boolArg(args, argDryRun), boolArg(args, argAcknowledged), args)
			if err != nil {
				return nil, err
			}
			return connectorData(out.Data)
		}),
	}, nil
}

// ReservedToolNames is the set of names the catalog's tools and the Additions occupy, plus
// PluginToolScope.
func ReservedToolNames() map[string]bool {
	defs, _ := Catalog()
	defs = append(defs, Additions()...)
	names := make(map[string]bool, len(defs)+1)
	for _, d := range defs {
		names[d.Name] = true
	}
	names[PluginToolScope] = true
	return names
}

// ServePluginTools starts keeping app's generated plugin tools in step with b until ctx ends,
// beside the catalog's tools Register already added. It returns at once; the first reconcile
// runs in the background, so a serving Cerberus that is not up yet does not delay the server.
func ServePluginTools(ctx context.Context, app *module.App, b Backend, logf func(string, ...any)) (*PluginToolSync, error) {
	syncer, err := NewPluginToolSync(app, b, ReservedToolNames(), logf)
	if err != nil {
		return nil, err
	}
	go syncer.Run(ctx, PluginToolRefreshInterval)
	return syncer, nil
}

// PluginToolSync keeps a server's generated tools in step with the serving Cerberus.
type PluginToolSync struct {
	app      *module.App
	server   *gmcp.Server
	backend  Backend
	reserved map[string]bool
	logf     func(format string, args ...any)

	mu      sync.Mutex
	served  map[string]string // tool name -> definition fingerprint
	refused map[string]bool   // refusals already logged
}

// NewPluginToolSync reconciles app's MCP server's generated tools against b. reserved is the
// catalog's names (ReservedToolNames). logf receives one line per change and per new refusal; it
// may be nil.
func NewPluginToolSync(app *module.App, b Backend, reserved map[string]bool, logf func(string, ...any)) (*PluginToolSync, error) {
	srv := smcp.Server(app)
	if srv == nil {
		return nil, fmt.Errorf("mcp: the mcp module is not started")
	}
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &PluginToolSync{app: app, server: srv, backend: b, reserved: reserved, logf: logf, served: map[string]string{}, refused: map[string]bool{}}, nil
}

// Reconcile adds the tools the serving Cerberus's state now calls for, replaces any whose
// definition changed, and removes the rest. When it cannot be asked, the served set is left as
// it is rather than emptied: a restart must not make a client's tools flicker away and back.
func (s *PluginToolSync) Reconcile(ctx context.Context) error {
	set, err := PluginTools(ctx, s.app, s.backend, s.reserved)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()

	for _, reason := range set.Refused {
		if !s.refused[reason] {
			s.refused[reason] = true
			s.logf("mcp plugin tool refused: %s", reason)
		}
	}

	want := make(map[string]gmcp.Tool, len(set.Tools))
	for _, tool := range set.Tools {
		want[tool.Name] = tool
	}
	var stale []string
	for name := range s.served {
		if _, keep := want[name]; !keep {
			stale = append(stale, name)
		}
	}
	if len(stale) > 0 {
		sort.Strings(stale)
		s.server.RemoveTools(stale...)
		for _, name := range stale {
			delete(s.served, name)
		}
		s.logf("mcp plugin tools removed: %v", stale)
	}
	for _, tool := range set.Tools {
		fingerprint := toolFingerprint(tool)
		if s.served[tool.Name] == fingerprint {
			continue
		}
		if _, replacing := s.served[tool.Name]; replacing {
			s.server.RemoveTools(tool.Name)
		}
		s.server.RegisterTool(tool)
		s.served[tool.Name] = fingerprint
		s.logf("mcp plugin tool served: %s", tool.Name)
	}
	return nil
}

// Run reconciles now and then every interval until ctx ends. A failed reconcile is logged once
// per distinct error and retried on the next tick.
func (s *PluginToolSync) Run(ctx context.Context, interval time.Duration) {
	var lastErr string
	tick := func() {
		err := s.Reconcile(ctx)
		switch {
		case err != nil && err.Error() != lastErr:
			lastErr = err.Error()
			s.logf("mcp plugin tools not refreshed: %v", err)
		case err == nil:
			lastErr = ""
		}
	}
	tick()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			tick()
		}
	}
}

// Served names the generated tools currently registered.
func (s *PluginToolSync) Served() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.served))
	for name := range s.served {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}

func toolFingerprint(t gmcp.Tool) string {
	data, _ := json.Marshal(struct {
		Name, Description string
		Schema            any
		R, D, I, O        bool
	}{t.Name, t.Description, t.InputSchema, t.ReadOnlyHint, t.DestructiveHint, t.IdempotentHint, t.OpenWorldHint})
	return string(data)
}

// cloneJSON deep-copies a JSON-shaped schema, so adding the host's arguments never writes into
// the definition it came from.
func cloneJSON(in map[string]any) map[string]any {
	if in == nil {
		return nil
	}
	data, err := json.Marshal(in)
	if err != nil {
		return nil
	}
	var out map[string]any
	if json.Unmarshal(data, &out) != nil {
		return nil
	}
	return out
}
