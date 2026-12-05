package main

import (
	"fmt"
	"os/exec"
	"path/filepath"
)

// resolveCerberus searches on every invocation, so installation changes are seen.
// An explicit setting is authoritative: a typo must not run another installation.
func resolveCerberus(configured, executable, home string) (string, error) {
	if configured != "" {
		if !filepath.IsAbs(configured) {
			return "", fmt.Errorf("FLEET_INSTALL_CERBERUS must be an absolute executable path")
		}
		path, err := exec.LookPath(configured)
		if err != nil {
			return "", fmt.Errorf("FLEET_INSTALL_CERBERUS: %w", err)
		}
		return path, nil
	}
	var candidates []string
	if filepath.IsAbs(executable) {
		candidates = append(candidates, filepath.Join(filepath.Dir(executable), "cerberus"))
	}
	if filepath.IsAbs(home) {
		candidates = append(candidates, filepath.Join(home, ".local", "bin", "cerberus"))
	}
	candidates = append(candidates, "cerberus")
	for _, candidate := range candidates {
		if path, err := exec.LookPath(candidate); err == nil {
			return path, nil
		}
	}
	return "", fmt.Errorf("cerberus executable not found: set FLEET_INSTALL_CERBERUS or install beside fleet-install, in $HOME/.local/bin, or on PATH")
}
