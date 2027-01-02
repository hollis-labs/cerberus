package fleetssh

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"

	"gopkg.in/yaml.v3"
)

// FileName is the private companion file next to hosts.yaml. Host membership
// stays in hosts.yaml, which every Cerberus reader understands; the SSH
// settings live here so no reader of the shared registry needs to change.
const FileName = "fleet-ssh.yaml"

// CompanionPath returns the companion file that belongs to a hosts file.
func CompanionPath(hostsPath string) string {
	return filepath.Join(filepath.Dir(hostsPath), FileName)
}

// Config is the companion file, keyed by registered host name.
type Config struct {
	Version int               `yaml:"version"`
	User    string            `yaml:"user"`
	LAN     []string          `yaml:"lan,omitempty"`
	Hosts   map[string]Member `yaml:"hosts,omitempty"`
}

// Member overrides the default full membership and standard identity.
type Member struct {
	Aliases  []string `yaml:"aliases,omitempty"`
	Identity string   `yaml:"identity,omitempty"`
	Extra    []string `yaml:"extra,omitempty"`
	Inbound  bool     `yaml:"inbound_only,omitempty"`
}

// ErrNotConfigured means the companion file does not exist.
var ErrNotConfigured = errors.New("fleet SSH is not configured: create the private fleet-ssh.yaml next to hosts.yaml")

// Parse reads a companion file. Unknown fields are an error, as in hosts.yaml.
func Parse(data []byte) (*Config, error) {
	var c Config
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("fleet-ssh.yaml is empty; expected version: 1 and user")
		}
		return nil, fmt.Errorf("fleet-ssh.yaml: %w", err)
	}
	if c.Version != 1 {
		return nil, errors.New("fleet-ssh.yaml: version must be 1")
	}
	return &c, nil
}

// Load reads the companion file at path. The file names the SSH account and
// addresses, so any group or world access is refused. Owner-only modes pass;
// 0600 is the recommended one.
func Load(path string) (*Config, error) {
	f, err := os.Open(path) //nolint:gosec // operator config path
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrNotConfigured
	}
	if err != nil {
		return nil, errors.New("read fleet-ssh.yaml")
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, errors.New("read fleet-ssh.yaml")
	}
	if st.Mode().Perm()&0o077 != 0 {
		return nil, errors.New("fleet-ssh.yaml must not be readable by group or others: chmod 600 it")
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return nil, errors.New("read fleet-ssh.yaml")
	}
	return Parse(data)
}

// mismatch lists hosts present in one file and not the other, sorted.
// Unlisted registry hosts are ordinary full members; listed names that the
// registry does not know are a configuration error reported by members.
func (c *Config) mismatch(registered map[string]bool) (unlisted, unknown []string) {
	for name := range registered {
		if _, ok := c.Hosts[name]; !ok {
			unlisted = append(unlisted, name)
		}
	}
	for name := range c.Hosts {
		if !registered[name] {
			unknown = append(unknown, name)
		}
	}
	sort.Strings(unlisted)
	sort.Strings(unknown)
	return unlisted, unknown
}
