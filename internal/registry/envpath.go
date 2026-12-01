package registry

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"
)

// EnvPathProblems lists the env PATH entries of pc's local process resources that are not
// absolute directories: an empty entry (the working directory), a relative one, or a
// placeholder left unfilled, such as the deploy descriptors' <OLD_DAEMON_PATH> (cutover runbook
// O8). Only a leading "~/" (or "~") on the whole value is expanded, so it is allowed on the
// first entry alone.
//
// It is an author-time check: register and `validate <path>` refuse a config with a problem,
// while resolving and health-checking the registry do not, so a descriptor registered before
// the check keeps resolving (dropping it would make its resources vanish).
func EnvPathProblems(pc *ProjectConfig) []string {
	if pc == nil {
		return nil
	}
	var out []string
	for _, r := range pc.Resources {
		if r.Type != "process" || r.Connector != "local" {
			continue
		}
		env, _ := r.Config["env"].(map[string]any)
		keys := make([]string, 0, len(env))
		for k := range env {
			if strings.EqualFold(k, "PATH") {
				keys = append(keys, k)
			}
		}
		sort.Strings(keys)
		for _, k := range keys {
			v, ok := env[k].(string)
			if !ok {
				continue
			}
			for i, entry := range strings.Split(v, ":") {
				if i == 0 && (entry == "~" || strings.HasPrefix(entry, "~/")) {
					continue
				}
				if entry == "" || !filepath.IsAbs(entry) || strings.ContainsAny(entry, "<>") {
					out = append(out, fmt.Sprintf("resources[%s].config.env.%s: entry %q is not an absolute directory (an unfilled placeholder such as <OLD_DAEMON_PATH>?); every PATH entry must be an absolute path", r.ID, k, entry))
				}
			}
		}
	}
	return out
}
