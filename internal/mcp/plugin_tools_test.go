package mcp_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	mcpsdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/hollis-labs/substrate/module"
	smcp "github.com/hollis-labs/substrate/modules/mcp"

	"github.com/hollis-labs/cerberus/internal/admin"
	"github.com/hollis-labs/cerberus/internal/admin/admintest"
	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/audit"
	"github.com/hollis-labs/cerberus/internal/config"
	"github.com/hollis-labs/cerberus/internal/gate"
	"github.com/hollis-labs/cerberus/internal/gate/gatetest"
	cmcp "github.com/hollis-labs/cerberus/internal/mcp"
	"github.com/hollis-labs/cerberus/internal/pluginhost"
	"github.com/hollis-labs/cerberus/internal/target"
	contract "github.com/hollis-labs/cerberus/pkg/connector"
)

// pluginLane is the serving Cerberus as the generator sees it over a Backend: managed plugins
// with their exposure, their definitions, and the operations route that runs a call.
type pluginLane struct {
	mu      sync.Mutex
	plugins []admin.PluginState
	defs    []contract.Definition
	listErr error
	refusal *cmcp.Refusal
	calls   []map[string]any
	paths   []string
}

func roundTrip(in, out any) error {
	data, err := json.Marshal(in)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, out)
}

func (l *pluginLane) Do(_ context.Context, method, path string, in, out any) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case method == http.MethodGet && path == "/plugins/connectors":
		if l.listErr != nil {
			return l.listErr
		}
		return roundTrip(l.plugins, out)
	case method == http.MethodGet && path == "/connectors":
		return roundTrip(l.defs, out)
	case method == http.MethodPost && strings.HasPrefix(path, "/connectors/"):
		var body map[string]any
		if err := roundTrip(in, &body); err != nil {
			return err
		}
		l.calls, l.paths = append(l.calls, body), append(l.paths, path)
		if l.refusal != nil {
			return l.refusal
		}
		return roundTrip(map[string]any{"connector": "demo", "data": map[string]any{"ok": true}}, out)
	}
	return errors.New("unexpected call " + method + " " + path)
}

func (l *pluginLane) expose(loaded bool, names ...string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.plugins[0].Loaded, l.plugins[0].MCPExpose = loaded, names
}

// demoDefinition is what GET /api/connectors answers for a plugin: the manifest's effective
// contract, so an operation that declares no effect reads as exec.
func demoDefinition() contract.Definition {
	return contract.DefinitionFromManifest(contract.Manifest{
		APIVersion: contract.ManifestAPIVersion, Kind: "Connector", ID: "demo", Version: "1",
		Operations: []contract.ManifestOperation{
			{Name: "list_things", Description: "List things.", Effect: contract.EffectRead, Target: contract.TargetDescriptor{Kind: "demo.account"},
				InputSchema: contract.ObjectSchema(map[string]any{"region": contract.StringSchema("Region.")})},
			{Name: "delete_thing", Description: "Delete a thing.", Effect: contract.EffectDestructive, Preview: contract.PreviewPlugin, Target: contract.TargetDescriptor{Kind: "demo.thing"},
				InputSchema: contract.ObjectSchema(map[string]any{"id": contract.StringSchema("Thing id.")}, "id")},
			{Name: "legacy", Description: "No effect declared.", InputSchema: contract.ObjectSchema(map[string]any{})},
			{Name: "health", Description: "Collides with a catalog tool.", Effect: contract.EffectRead, InputSchema: contract.ObjectSchema(map[string]any{})},
			{Name: "clash", Effect: contract.EffectRead, InputSchema: contract.ObjectSchema(map[string]any{"dry_run": map[string]any{"type": "boolean"}})},
		},
	})
}

func newPluginLane(loaded bool, expose ...string) *pluginLane {
	return &pluginLane{
		plugins: []admin.PluginState{{ID: "demo", Loaded: loaded, MCPExpose: expose}},
		defs:    []contract.Definition{demoDefinition()},
	}
}

// pluginApp is the MCP app with the catalog registered over b and a syncer for its plugin tools.
func pluginApp(t *testing.T, b cmcp.Backend) (*module.App, *cmcp.PluginToolSync) {
	t.Helper()
	app := mcpApp(t)
	if err := cmcp.Register(app, b); err != nil {
		t.Fatal(err)
	}
	syncer, err := cmcp.NewPluginToolSync(app, b, cmcp.ReservedToolNames(), nil)
	if err != nil {
		t.Fatal(err)
	}
	return app, syncer
}

// listedPluginTools are the tools a session lists that are not the catalog's.
func listedPluginTools(t *testing.T, cs *mcpsdk.ClientSession) map[string]*mcpsdk.Tool {
	t.Helper()
	catalog := cmcp.ReservedToolNames()
	out := map[string]*mcpsdk.Tool{}
	for tool, err := range cs.Tools(context.Background(), nil) {
		if err != nil {
			t.Fatal(err)
		}
		if !catalog[tool.Name] {
			out[tool.Name] = tool
		}
	}
	return out
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}

// Default-deny: nothing is generated for a plugin that exposes nothing, or for exposure on a
// plugin that is not loaded.
func TestPluginToolsNotExposedAreNotServed(t *testing.T) {
	for name, lane := range map[string]*pluginLane{
		"loaded, nothing exposed": newPluginLane(true),
		"exposed but not loaded":  newPluginLane(false, "list_things"),
		"no managed plugins":      {defs: []contract.Definition{demoDefinition()}},
	} {
		t.Run(name, func(t *testing.T) {
			app, syncer := pluginApp(t, lane)
			if err := syncer.Reconcile(context.Background()); err != nil {
				t.Fatal(err)
			}
			if served := syncer.Served(); len(served) != 0 {
				t.Fatalf("served %v", served)
			}
			cs := connect(t, app, stdioScopes)
			if got := listedPluginTools(t, cs); len(got) != 0 {
				t.Fatalf("listed %v", keys(got))
			}
			if out, isErr := call(t, cs, "cerberus_demo_list_things", map[string]any{}); !isErr {
				t.Fatalf("an unexposed operation answered: %s", out)
			}
		})
	}
}

// An exposed operation is served as cerberus_<plugin>_<op>, main's name, description, schema
// and hints: hints from the effective contract, the host's arguments where the contract calls
// for them. A name the catalog holds and a definition declaring a host argument are refused.
func TestPluginToolsExposedAreServedAsMain(t *testing.T) {
	lane := newPluginLane(true, "list_things", "delete_thing", "legacy", "health", "clash", "missing")
	app, _ := pluginApp(t, lane)
	// A plugin whose id is a catalog tool's prefix (a plugin "resource" exposing "list") would
	// shadow it; demo's health stands in for one here.
	reserved := cmcp.ReservedToolNames()
	reserved["cerberus_demo_health"] = true
	var logged []string
	syncer, err := cmcp.NewPluginToolSync(app, lane, reserved, func(f string, a ...any) {
		logged = append(logged, f)
	})
	if err != nil {
		t.Fatal(err)
	}
	set, err := cmcp.PluginTools(context.Background(), app, lane, reserved)
	if err != nil {
		t.Fatal(err)
	}
	refused := strings.Join(set.Refused, "\n")
	for _, want := range []string{
		"cerberus_demo_health, which a built-in tool already is",
		`"dry_run", which the host adds itself`,
		`exposes "missing", which its definition does not declare`,
	} {
		if !strings.Contains(refused, want) {
			t.Errorf("refusals lack %q:\n%s", want, refused)
		}
	}
	if err = syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(logged) == 0 {
		t.Error("nothing logged")
	}
	cs := connect(t, app, stdioScopes)
	tools := listedPluginTools(t, cs)
	if len(tools) != 3 {
		t.Fatalf("listed %v, want the three valid exposures", keys(tools))
	}
	props := func(name string) map[string]any {
		tool := tools[name]
		if tool == nil {
			t.Fatalf("%s not listed", name)
		}
		schema, _ := tool.InputSchema.(map[string]any)
		p, _ := schema["properties"].(map[string]any)
		return p
	}
	for name, op := range map[string]string{"cerberus_demo_list_things": "list_things", "cerberus_demo_delete_thing": "delete_thing", "cerberus_demo_legacy": "legacy"} {
		o, _ := demoDefinition().Operation(op)
		want := contract.HintsFor(o)
		a := tools[name].Annotations
		got := contract.ToolHints{ReadOnly: a.ReadOnlyHint, Destructive: a.DestructiveHint != nil && *a.DestructiveHint,
			Idempotent: a.IdempotentHint, OpenWorld: a.OpenWorldHint != nil && *a.OpenWorldHint}
		if got != want {
			t.Errorf("%s hints = %+v, want %+v from the contract", name, got, want)
		}
	}
	if d := tools["cerberus_demo_list_things"].Description; d != "List things. (plugin demo, effect read)" {
		t.Errorf("description %q", d)
	}
	read := props("cerberus_demo_list_things")
	for _, arg := range []string{"acknowledged", "dry_run", "approval_id"} {
		if _, ok := read[arg]; ok {
			t.Errorf("a read without a preview takes %q", arg)
		}
	}
	destructive := props("cerberus_demo_delete_thing")
	for _, arg := range []string{"id", "dry_run", "acknowledged", "approval_id"} {
		if _, ok := destructive[arg]; !ok {
			t.Errorf("delete_thing lacks %q", arg)
		}
	}
	if _, ok := props("cerberus_demo_legacy")["acknowledged"]; !ok || !strings.Contains(tools["cerberus_demo_legacy"].Description, "effect exec") {
		t.Errorf("an op with no effect must read as exec: %+v", tools["cerberus_demo_legacy"])
	}

	// A call goes to the operations route with the host's arguments lifted out of the config.
	out, isErr := call(t, cs, "cerberus_demo_delete_thing", map[string]any{"id": "t-1", "dry_run": true, "acknowledged": true, "approval_id": "a-1"})
	if isErr || !strings.Contains(out, `"ok": true`) {
		t.Fatalf("call: %v %s", isErr, out)
	}
	lane.mu.Lock()
	body, path := lane.calls[0], lane.paths[0]
	lane.mu.Unlock()
	cfg, _ := body["config"].(map[string]any)
	if path != "/connectors/demo/operations/delete_thing" || body["dry_run"] != true || body["acknowledged"] != true || body["approval_id"] != "a-1" ||
		len(cfg) != 1 || cfg["id"] != "t-1" {
		t.Fatalf("call %s %v", path, body)
	}
}

// A gated call answers main's structured refusal, the approval and its next step in the
// result's text, which is what reaches the model.
func TestPluginToolGatedCallNamesTheNextStep(t *testing.T) {
	lane := newPluginLane(true, "delete_thing")
	lane.refusal = &cmcp.Refusal{Status: 409, Code: string(gate.CodeApprovalPending), Message: "demo delete_thing needs an approval",
		Approval: &gate.ApprovalRef{ID: "ap-1", ApproveWith: "the console", Channel: "out_of_band"}}
	app, syncer := pluginApp(t, lane)
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	cs := connect(t, app, stdioScopes)
	out, isErr := call(t, cs, "cerberus_demo_delete_thing", map[string]any{"id": "t-1", "acknowledged": true})
	if !isErr || !strings.Contains(out, `"code":"approval_pending"`) || !strings.Contains(out, "cerberus_approval_wait with id ap-1") ||
		!strings.Contains(out, "approval_id ap-1") {
		t.Fatalf("gated call: %v %s", isErr, out)
	}
}

// The served list follows the serving Cerberus: an exposed op appears, a withdrawn one goes,
// a client is told through tools/list_changed, an unreachable server leaves the set alone, and
// an unloaded plugin's tools go.
func TestPluginToolSyncFollowsTheServer(t *testing.T) {
	lane := newPluginLane(true, "list_things")
	app, syncer := pluginApp(t, lane)
	changed := make(chan struct{}, 16)
	cs := connectWith(t, app, &mcpsdk.ClientOptions{
		ToolListChangedHandler: func(context.Context, *mcpsdk.ToolListChangedRequest) { changed <- struct{}{} },
	})
	awaitChange := func() {
		t.Helper()
		select {
		case <-changed:
		case <-time.After(5 * time.Second):
			t.Fatal("no tools/list_changed notification")
		}
	}
	listed := func() string {
		t.Helper()
		names := keys(listedPluginTools(t, cs))
		return strings.Join(names, ",")
	}
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitChange()
	if got := listed(); got != "cerberus_demo_list_things" {
		t.Fatalf("listed %q", got)
	}
	lane.expose(true, "delete_thing")
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitChange()
	if got := listed(); got != "cerberus_demo_delete_thing" {
		t.Fatalf("after re-exposure, listed %q", got)
	}
	lane.mu.Lock()
	lane.listErr = errors.New("the serving Cerberus is unreachable")
	lane.mu.Unlock()
	if err := syncer.Reconcile(context.Background()); err == nil {
		t.Fatal("Reconcile hid the error")
	}
	if got := strings.Join(syncer.Served(), ","); got != "cerberus_demo_delete_thing" {
		t.Fatalf("an unreachable server changed the served set: %s", got)
	}
	lane.mu.Lock()
	lane.listErr = nil
	lane.mu.Unlock()
	lane.expose(false, "delete_thing")
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	awaitChange()
	if got := listed(); got != "" {
		t.Fatalf("an unloaded plugin's tools are listed: %s", got)
	}
}

// A connector tool tells the client how its operation goes, as main did: progress under
// connector:<id>:<op>, 0 of 2 then 2 of 2.
func TestConnectorToolsSendProgress(t *testing.T) {
	lane := newPluginLane(true, "list_things")
	app, syncer := pluginApp(t, lane)
	if err := syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var got []string
	cs := connectWith(t, app, &mcpsdk.ClientOptions{
		ProgressNotificationHandler: func(_ context.Context, req *mcpsdk.ProgressNotificationClientRequest) {
			mu.Lock()
			defer mu.Unlock()
			got = append(got, req.Params.ProgressToken.(string)+" "+req.Params.Message)
		},
	})
	if out, isErr := call(t, cs, "cerberus_demo_list_things", map[string]any{}); isErr {
		t.Fatal(out)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		mu.Lock()
		n := len(got)
		mu.Unlock()
		if n >= 2 || time.Now().After(deadline) {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	want := "connector:demo:list_things Validating connector operation,connector:demo:list_things Connector operation completed"
	if strings.Join(got, ",") != want {
		t.Fatalf("progress %v, want %s", got, want)
	}
}

// connectWith connects a client with opts over stdio under the stdio scopes.
func connectWith(t *testing.T, app *module.App, opts *mcpsdk.ClientOptions) *mcpsdk.ClientSession {
	t.Helper()
	srvIn, cliOut := io.Pipe()
	cliIn, srvOut := io.Pipe()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	t.Cleanup(cancel)
	go func() {
		_ = smcp.ServeStdio(ctx, app, smcp.StdioOptions{In: srvIn, Out: srvOut, LocalTrust: true, LocalScopes: stdioScopes, Notice: io.Discard})
		_ = srvOut.Close()
	}()
	client := mcpsdk.NewClient(&mcpsdk.Implementation{Name: "t", Version: "1"}, opts)
	// The client opens its subscriptions/listen stream without waiting for it, so Connect
	// returns before the server registered the subscription, and a change made in that window
	// notifies no one. The server acknowledges once it is registered; wait for that.
	subscribed := make(chan struct{})
	var once sync.Once
	client.AddReceivingMiddleware(func(next mcpsdk.MethodHandler) mcpsdk.MethodHandler {
		return func(ctx context.Context, method string, req mcpsdk.Request) (mcpsdk.Result, error) {
			if method == "notifications/subscriptions/acknowledged" {
				once.Do(func() { close(subscribed) })
			}
			return next(ctx, method, req)
		}
	})
	cs, err := client.Connect(ctx, &mcpsdk.IOTransport{Reader: cliIn, Writer: cliOut}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = cs.Close() })
	if opts != nil && opts.ToolListChangedHandler != nil {
		select {
		case <-subscribed:
		case <-time.After(10 * time.Second):
			t.Fatal("the server never acknowledged the tools/list_changed subscription")
		}
	}
	return cs
}

// The generated tools end to end on the real admin lane, with a third-party plugin built from
// source and loaded from an adopted root: only the operations cerberus.connectors exposes are
// served; the read runs and a credential the host resolved for the plugin never reaches the
// result; a write on a production target stops at the approval gate for the stdio local
// principal (read, operate, admin, never approve), with the next step in the text, and nothing
// ran; a principal without cerberus.admin is refused before the lane; the tools go when the
// plugin is unloaded.
func TestPluginToolsOnTheAdminLane(t *testing.T) {
	// A value the host resolves for the plugin, built here so it reads as no literal credential.
	resolved := strings.Join([]string{"resolved", "by", "the", "host", "0123456789"}, "-")
	dir := t.TempDir()
	binary, err := admintest.BuildEcho(dir)
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(dir, "adopted")
	for _, id := range []string{"echo", "quiet"} {
		if _, err = admintest.Install(root, binary, admintest.Plugin{ID: id, Loaded: true}); err != nil {
			t.Fatal(err)
		}
	}
	w := gatetest.New(t, gatetest.Options{})
	db := config.ResourceDef{ID: "db", Name: "db", Type: "service", Connector: "echo", Env: target.EnvProd, Owner: target.OwnerSelf,
		Admin: target.Admin{Default: target.AdminSelf}}
	svc, err := admin.New(admin.Options{
		Gate: w.Gate, Paths: admin.Paths{AdoptRoot: root, ConfigDir: filepath.Join(dir, "config")},
		Keyring: memKeyring{"echo/token": resolved}, HostVersion: "test", Stderr: &bytes.Buffer{},
		ConnectorConfig: pluginhost.ConnectorConfig{Path: "cerberus.connectors", Entries: map[string]pluginhost.PluginSettings{
			"echo":  {MCP: pluginhost.MCPSettings{Expose: []string{"echo", "provision"}}},
			"quiet": {MCP: pluginhost.MCPSettings{Expose: []string{}}},
		}},
		Resources: func(id string) (*config.ResourceDef, bool) {
			if id != db.ID {
				return nil, false
			}
			return &db, true
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { svc.Plugins().Stop(context.Background()) })
	if err = svc.Plugins().RestorePlugins(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !svc.Plugins().Loaded("echo") || !svc.Plugins().Loaded("quiet") {
		t.Fatal("the plugins did not load")
	}
	a, err := api.New(api.Options{Resources: func() ([]config.ResourceDef, error) { return []config.ResourceDef{db}, nil },
		Home: t.TempDir(), Gate: w.Gate, Admin: svc})
	if err != nil {
		t.Fatal(err)
	}
	backend := cmcp.MuxBackend{Handler: a.Mux()}
	app, syncer := pluginApp(t, backend)
	if err = syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(syncer.Served(), ","); got != "cerberus_echo_echo,cerberus_echo_provision" {
		t.Fatalf("served %q, want echo's two exposed operations and nothing of quiet's", got)
	}
	cs := connect(t, app, stdioScopes)
	if got := listedPluginTools(t, cs); len(got) != 2 {
		t.Fatalf("listed %v", keys(got))
	}
	if out, isErr := call(t, cs, "cerberus_quiet_echo", map[string]any{"message": "hi"}); !isErr {
		t.Fatalf("an unexposed plugin's operation answered: %s", out)
	}

	out, isErr := call(t, cs, "cerberus_echo_echo", map[string]any{"message": "the token is " + resolved})
	if isErr || !strings.Contains(out, `"token_set": true`) || !strings.Contains(out, "the token is") {
		t.Fatalf("echo: %v %s", isErr, out)
	}
	if strings.Contains(out, resolved) {
		t.Fatalf("the resolved credential reached the MCP result: %s", out)
	}

	out, isErr = call(t, cs, "cerberus_echo_provision", map[string]any{"id": "db", "issuance_id": "i-1", "acknowledged": true})
	var refusal struct {
		Code     string `json:"code"`
		NextStep string `json:"next_step"`
		Approval struct {
			ID string `json:"id"`
		} `json:"approval"`
	}
	if !isErr || json.Unmarshal([]byte(out), &refusal) != nil || refusal.Code != "approval_pending" || refusal.Approval.ID == "" ||
		!strings.Contains(refusal.NextStep, "cerberus_approval_decide") || strings.Contains(refusal.NextStep, "cannot approve") {
		t.Fatalf("provision on a production target as the local principal: %v %s", isErr, out)
	}
	for _, r := range w.Records(audit.KindOutcome) {
		if r.Connector == "echo" && r.Operation == "provision" && r.OutcomeCode == audit.OutcomeOK {
			t.Fatalf("the provision ran: %+v", r)
		}
	}

	reader := connect(t, app, []string{api.ScopeRead})
	if out, isErr = call(t, reader, "cerberus_echo_echo", map[string]any{"message": "hi"}); !isErr || strings.Contains(out, "token_set") {
		t.Fatalf("echo with read only: %v %s", isErr, out)
	}

	if _, _, err = svc.Plugins().Unload(gateOwner(), "echo", admin.GateOpts{}); err != nil {
		t.Fatal(err)
	}
	if err = syncer.Reconcile(context.Background()); err != nil {
		t.Fatal(err)
	}
	if served := syncer.Served(); len(served) != 0 {
		t.Fatalf("an unloaded plugin's tools are served: %v", served)
	}
	if got := listedPluginTools(t, cs); len(got) != 0 {
		t.Fatalf("an unloaded plugin's tools are listed: %v", keys(got))
	}
}

// gateOwner is the owner's console session, which the gate classes a person.
func gateOwner() context.Context {
	return gate.WithPrincipal(gate.BeginRequest(context.Background(), gate.SurfaceWeb), gate.WebSessionPrincipal("s1"))
}
