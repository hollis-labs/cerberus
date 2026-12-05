package config

import "github.com/hollis-labs/cerberus/internal/target"

// ConfigV2 is the next-generation config format for Cerberus.
// It introduces projects and resources as first-class concepts,
// enabling multi-connector support (local, cloud, container, etc.).
type ConfigV2 struct {
	Routes    *RoutesConfig    `yaml:"routes,omitempty"`
	Version   int              `yaml:"version"`
	Web       *WebConfig       `yaml:"web,omitempty"`
	Build     *BuildConfig     `yaml:"build,omitempty"`
	Transfers *TransfersConfig `yaml:"transfers,omitempty"`
	// HostMonitor sets how the daemon probes hosts on a schedule (Hosts E). Off
	// unless enabled.
	HostMonitor *HostMonitorConfig `yaml:"host_monitor,omitempty"`
	Projects    []ProjectDef       `yaml:"projects,omitempty"`
	Resources   []ResourceDef      `yaml:"resources,omitempty"`
	Pipelines   []PipelineDef      `yaml:"pipelines,omitempty"`
}

// BuildConfig carries global defaults for build-time behavior. Fields use
// pointer types so absence in YAML is distinguishable from explicit zero,
// letting normalize-time defaulting fill in load-bearing values without
// clobbering an operator's explicit override.
type BuildConfig struct {
	// InstallAfterBuild controls whether `cerberus resource deploy` chains
	// a `make install` after a successful `make build`. Default true when
	// absent; resources may override per-resource, and the CLI may override
	// per-invocation. Precedence: CLI > resource > global > built-in true.
	InstallAfterBuild *bool `yaml:"install_after_build,omitempty"`
}

// TransfersConfig is where file transfers an agent or another non-CLI caller
// asks for may read and write on this machine. Only the operator's global
// config sets it: a registered project config cannot, and no call can.
type TransfersConfig struct {
	// Root is the transfer root; empty is DefaultTransferRoot.
	Root string `yaml:"root,omitempty"`
}

// DefaultTransferRoot is the transfer root when the config names none.
const DefaultTransferRoot = "~/.cerberus/transfers"

// TransferRoot is the configured transfer root, "~" expanded, or the
// default.
func (c *ConfigV2) TransferRoot() string {
	if c == nil || c.Transfers == nil || c.Transfers.Root == "" {
		return ExpandHomePath(DefaultTransferRoot)
	}
	return ExpandHomePath(c.Transfers.Root)
}

// InstallAfterBuildDefault returns the resolved global default for the
// install-after-build switch, falling back to true when the config has not
// set it explicitly. Callers should treat this as the layer-3 default in
// the precedence chain.
func (c *ConfigV2) InstallAfterBuildDefault() bool {
	if c == nil || c.Build == nil || c.Build.InstallAfterBuild == nil {
		return true
	}
	return *c.Build.InstallAfterBuild
}

// NormalizeV2 applies home-path expansion and default-filling to a
// ConfigV2. LoadUnified runs this over a single-file config; the
// registry resolver runs it over a ConfigV2 assembled from many
// app-owned project configs. Safe to call more than once — path
// expansion and default-filling are both idempotent.
func NormalizeV2(cfg *ConfigV2) {
	normalizeV2Config(cfg)
}

// ProjectDef groups related resources under a logical project.
//
// ID is the portfolio-wide project slug — the same string Cerberus uses
// as its registry key, an agent memory store may use as a namespace
// segment, and agent setup may use as a project-template basename. It is the value other
// systems join on, so it is validated rather than merely required; see
// ValidateProjectConfig in internal/registry.
type ProjectDef struct {
	ID          string `yaml:"id"`
	Name        string `yaml:"name"`
	Description string `yaml:"description,omitempty"`
	// Capabilities and Links are the portable props the local control
	// plane reads. Shapes follow a shared registry model, so a directory that
	// bootstraps from Cerberus maps across with no translation layer.
	Capabilities []string `yaml:"capabilities,omitempty"`
	Links        []Link   `yaml:"links,omitempty"`
}

// Link is a typed pointer from a project to something outside it — its
// repo, its docs, the org that owns it.
//
// Kind is deliberately free-form rather than an enum. That is the same
// call the shared registry model made: a closed vocabulary means every new
// relation needs a coordinated schema change in every reader, and the
// blessed v1 kinds (repo, docs, pipeline, owned_by, requires_secret, …)
// are a convention to document, not a constraint to enforce.
type Link struct {
	Kind   string `yaml:"kind" json:"kind"`
	Target string `yaml:"target" json:"target"`
}

// ResourceDef represents a managed resource (process, server, container, etc.).
type ResourceDef struct {
	ID        string         `yaml:"id"`
	Name      string         `yaml:"name"`
	Type      string         `yaml:"type"`           // "process", "server", "container", etc.
	Project   string         `yaml:"project"`        // project ID
	Connector string         `yaml:"connector"`      // "local", "digitalocean", "github", etc.
	Host      string         `yaml:"host,omitempty"` // optional target host name in hosts.yaml; defaults to local controller host
	Config    map[string]any `yaml:"config"`         // connector-specific config
	Tags      []string       `yaml:"tags,omitempty"`
	DependsOn []string       `yaml:"depends_on,omitempty"`
	Route     *HTTPRoute     `yaml:"route,omitempty" json:"Route,omitempty"`

	// Env, Owner and Admin label the resource for policy (Decision 18):
	// where it runs, who provisions and owns it, and who administers it day
	// to day, optionally per sub-target kind. Unset is unknown, read as
	// strictly as possible (Decision 17). Operations on the resource, and on
	// anything under it, inherit these.
	Env   target.Env   `yaml:"env,omitempty"`
	Owner string       `yaml:"owner,omitempty"`
	Admin target.Admin `yaml:"admin,omitempty"`
}

// TargetLabels are the resource's policy labels.
func (r ResourceDef) TargetLabels() target.ResourceLabels {
	return target.ResourceLabels{ID: r.ID, Labels: target.Labels{Env: r.Env, Owner: r.Owner, Admin: r.Admin, Tags: append([]string(nil), r.Tags...)}}
}

// PipelineDef defines a multi-step workflow in config.
type PipelineDef struct {
	ID          string     `yaml:"id"`
	Name        string     `yaml:"name"`
	Description string     `yaml:"description,omitempty"`
	Stages      []StageDef `yaml:"stages"`
}

// StageDef defines a single stage within a pipeline.
type StageDef struct {
	Name      string      `yaml:"name"`
	DependsOn []string    `yaml:"depends_on,omitempty"`
	Actions   []ActionDef `yaml:"actions"`
}

// ActionDef defines a single action within a stage.
type ActionDef struct {
	Argv     []string `yaml:"argv,omitempty"`     // portable argv form of the existing shell action
	Type     string   `yaml:"type"`               // "build", "deploy", "start", "stop", "health_wait", "shell"
	Resource string   `yaml:"resource,omitempty"` // resource ID (for build/deploy/start/stop/health_wait)
	Command  string   `yaml:"command,omitempty"`  // shell command (for shell type)
	Dir      string   `yaml:"dir,omitempty"`      // working directory (for shell type)
	Timeout  string   `yaml:"timeout,omitempty"`  // duration string (for health_wait)
}

// HostMonitorConfig is the daemon's host monitoring settings. Every field is
// optional; an absent one takes the default. Durations are Go durations ("60s").
type HostMonitorConfig struct {
	Enabled         bool    `yaml:"enabled,omitempty"`
	OutpostInterval string  `yaml:"outpost_interval,omitempty"`
	SSHInterval     string  `yaml:"ssh_interval,omitempty"`
	MinInterval     string  `yaml:"min_interval,omitempty"`
	JitterPercent   float64 `yaml:"jitter_percent,omitempty"`
	MaxBackoff      string  `yaml:"max_backoff,omitempty"`
	Concurrency     int     `yaml:"concurrency,omitempty"`
	SSHConcurrency  int     `yaml:"ssh_concurrency,omitempty"`
	ProbeTimeout    string  `yaml:"probe_timeout,omitempty"`
	SampleRetention string  `yaml:"sample_retention,omitempty"`
	// Rollup5mRetention and Rollup1hRetention keep the 5-minute and hourly
	// rollups; daily rollups are kept.
	Rollup5mRetention string `yaml:"rollup_5m_retention,omitempty"`
	Rollup1hRetention string `yaml:"rollup_1h_retention,omitempty"`
	// EventRetention keeps status events (default 90 days).
	EventRetention string `yaml:"event_retention,omitempty"`

	Thresholds *HostMonitorThresholds `yaml:"thresholds,omitempty"`
}

// HostMonitorThresholds are the readable limits a host's status is derived from.
type HostMonitorThresholds struct {
	DiskFreePercent        float64 `yaml:"disk_free_percent,omitempty"`
	DiskFreeBytes          string  `yaml:"disk_free_bytes,omitempty"`
	MemoryAvailablePercent float64 `yaml:"memory_available_percent,omitempty"`
	LoadFactor             float64 `yaml:"load_factor,omitempty"`
	LoadSamples            int     `yaml:"load_samples,omitempty"`
	SlowProbeFraction      float64 `yaml:"slow_probe_fraction,omitempty"`
	SlowProbeSamples       int     `yaml:"slow_probe_samples,omitempty"`
	OfflineAfter           int     `yaml:"offline_after,omitempty"`
	DegradeConfirm         int     `yaml:"degrade_confirm,omitempty"`
	StaleIntervals         int     `yaml:"stale_intervals,omitempty"`
}
