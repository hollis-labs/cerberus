package config

import (
	"fmt"
	"regexp"
	"strings"
)

// HTTPRoute exposes a local process through the operator's Caddy site.
type HTTPRoute struct {
	Host        string `yaml:"host" json:"host"`
	Port        int    `yaml:"port" json:"port"`
	TailnetOnly bool   `yaml:"tailnet_only" json:"tailnet_only"`
}

// RoutesConfig is operator-owned. Projects cannot supply paths or commands.
// The snippet must already be imported exactly once in Site's block.
type RoutesConfig struct {
	Caddyfile string   `yaml:"caddyfile"`
	Snippet   string   `yaml:"snippet"`
	Site      string   `yaml:"site"`
	Domain    string   `yaml:"domain"`
	Guard     string   `yaml:"guard"`
	BackupDir string   `yaml:"backup_dir"`
	Validate  []string `yaml:"validate"`
	Reload    []string `yaml:"reload"`
}

var dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)

// ValidateRoute rejects ambiguous hosts, Caddy injection and non-local workloads.
func (r ResourceDef) ValidateRoute() error {
	if r.Route == nil {
		return nil
	}
	if r.Type != "process" || r.Connector != "local" || r.Host != "" {
		return fmt.Errorf("route requires a local process without a remote host")
	}
	host := r.Route.Host
	if len(host) > 253 || !strings.Contains(host, ".") {
		return fmt.Errorf("route host must be a lowercase DNS name")
	}
	for _, label := range strings.Split(host, ".") {
		if !dnsLabel.MatchString(label) {
			return fmt.Errorf("route host must be a lowercase DNS name")
		}
	}
	if r.Route.Port < 1 || r.Route.Port > 65535 {
		return fmt.Errorf("route port must be between 1 and 65535")
	}
	if !r.Route.TailnetOnly {
		return fmt.Errorf("route requires tailnet_only: true")
	}
	return nil
}
