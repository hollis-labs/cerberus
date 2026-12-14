package registry

import (
	"fmt"
	"sort"
	"strings"

	"github.com/hollis-labs/cerberus/internal/config"
)

const duplicatePortField = "duplicate-port"

type PortConflict struct {
	Port      int64
	Resources []config.ResourceDef
}

func (c PortConflict) String() string {
	names := make([]string, 0, len(c.Resources))
	for _, r := range c.Resources {
		names = append(names, fmt.Sprintf("%q (project %q)", r.ID, r.Project))
	}
	return fmt.Sprintf("TCP port %d is assigned to multiple local resources: %s; assign distinct ports before activation", c.Port, strings.Join(names, ", "))
}

// ExplicitAutoStartFalse reports whether a resource config explicitly opts out
// of automatic startup with auto_start: false. Omitting auto_start returns false.
func ExplicitAutoStartFalse(cfg map[string]any) bool {
	if cfg == nil {
		return false
	}
	v, ok := cfg["auto_start"]
	if !ok {
		return false
	}
	switch val := v.(type) {
	case bool:
		return !val
	case string:
		return strings.EqualFold(strings.TrimSpace(val), "false")
	default:
		return false
	}
}

// PortConflicts checks local TCP listeners that may be active or auto-started.
// Omitted/invalid ports, remote connectors, and resources explicitly marked
// auto_start: false (standby/disabled for cutover) are skipped here; runtime
// activation still checks live peers with AllPortConflicts.
func PortConflicts(resources []config.ResourceDef) []PortConflict {
	return portConflicts(resources, false)
}

// AllPortConflicts checks all local TCP listeners regardless of auto_start so
// runtime activation can check whether any peer sharing the port is running.
func AllPortConflicts(resources []config.ResourceDef) []PortConflict {
	return portConflicts(resources, true)
}

func portConflicts(resources []config.ResourceDef, includeExplicitDisabled bool) []PortConflict {
	ports := map[int64]map[string]config.ResourceDef{}
	for _, r := range resources {
		if r.Connector != "local" || r.Type != "process" {
			continue
		}
		if !includeExplicitDisabled && ExplicitAutoStartFalse(r.Config) {
			continue
		}
		port, ok := resourcePort(r)
		if !ok || port <= 0 {
			continue
		}
		if ports[port] == nil {
			ports[port] = map[string]config.ResourceDef{}
		}
		ports[port][r.ID] = r
	}
	var conflicts []PortConflict
	for port, group := range ports {
		if len(group) < 2 {
			continue
		}
		conflict := PortConflict{Port: port}
		for _, r := range group {
			conflict.Resources = append(conflict.Resources, r)
		}
		sort.Slice(conflict.Resources, func(i, j int) bool { return conflict.Resources[i].ID < conflict.Resources[j].ID })
		conflicts = append(conflicts, conflict)
	}
	sort.Slice(conflicts, func(i, j int) bool { return conflicts[i].Port < conflicts[j].Port })
	return conflicts
}

// PortConflictIssues are fatal when authoring, but stay warnings during
// resolution so an existing collision remains inspectable and stoppable.
func (r ValidationResult) PortConflictIssues() []ValidationIssue {
	var issues []ValidationIssue
	for _, issue := range r.Issues {
		if issue.Field == duplicatePortField {
			issues = append(issues, issue)
		}
	}
	return issues
}
