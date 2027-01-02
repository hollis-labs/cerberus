// Package fleetssh synchronizes private fleet SSH blocks using the operator's
// existing OpenSSH trust and identities. No private key crosses a host boundary.
package fleetssh

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os/exec"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/hollis-labs/cerberus/internal/hosts"
	"golang.org/x/crypto/ssh"
)

//go:embed peer.py
var helper string

type Report struct {
	Results  []Result `json:"results,omitempty"`
	OK       int      `json:"ok"`
	Failures []string `json:"failures"`
	Stamp    string   `json:"stamp,omitempty"`
	// Notes report hosts present in hosts.yaml and absent from fleet-ssh.yaml.
	Notes []string `json:"notes,omitempty"`
}

type Result struct {
	Name     string   `json:"name"`
	Files    []string `json:"files"`
	Rollback string   `json:"rollback,omitempty"`
}

type request struct {
	Bootstrap  bool                `json:"bootstrap,omitempty"`
	Action     string              `json:"action"`
	User       string              `json:"user"`
	Identities []string            `json:"identities"`
	Targets    []string            `json:"targets,omitempty"`
	Blocks     map[string][]string `json:"blocks,omitempty"`
	Blobs      []string            `json:"blobs,omitempty"`
	Stamp      string              `json:"stamp,omitempty"`
}

type peer struct {
	name, ip          string
	names, identities []string
	local, selected   bool
}

type transport func(context.Context, peer, request, any) error

func invoke(ctx context.Context, p peer, req request, out any) error {
	data, err := json.Marshal(req)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second+time.Duration(len(req.Targets))*32*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "python3", "-c", helper) //nolint:gosec // embedded script, input on stdin
	if !p.local {
		// Only fixed code goes through the remote shell. Data travels over stdin.
		script := "python3 -c '" + strings.ReplaceAll(helper, "'", "'\\''") + "'"
		cmd = exec.CommandContext(ctx, "ssh", "-T", "-oBatchMode=yes", "-oConnectTimeout=8", "-oStrictHostKeyChecking=yes", "-oUpdateHostKeys=no", "-oControlPath=none", p.name, script) //nolint:gosec // validated registry name, fixed embedded script
	}
	cmd.Stdin = bytes.NewReader(data)
	b, err := cmd.Output()
	if err != nil {
		return errors.New("peer command failed")
	}
	return json.Unmarshal(b, out)
}

var safe = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_.-]*$`)

func members(file *hosts.File, cfg *Config, names []string, local func(hosts.Host) bool) ([]peer, string, []string, error) {
	if cfg == nil || !safe.MatchString(cfg.User) || len(file.Hosts) == 0 {
		return nil, "", nil, errors.New("configure user in fleet-ssh.yaml and hosts in hosts.yaml")
	}
	registered := map[string]bool{}
	for _, h := range file.Hosts {
		registered[h.Name] = true
	}
	unlisted, unknown := cfg.mismatch(registered)
	if len(unknown) > 0 {
		// An entry for a host the registry lacks is usually a misspelled name,
		// which would silently leave that host with default settings.
		// A rename or typo usually produces both differences, so show both.
		msg := "fleet-ssh.yaml names hosts missing from hosts.yaml: " + strings.Join(unknown, ", ")
		if len(unlisted) > 0 {
			msg += "; hosts.yaml hosts without a fleet-ssh.yaml entry: " + strings.Join(unlisted, ", ")
		}
		return nil, "", nil, errors.New(msg)
	}
	var notes []string
	for _, name := range unlisted {
		notes = append(notes, name+": in hosts.yaml but not in fleet-ssh.yaml; joined as a default full member")
	}
	from := []string{"100.64.0.0/10", "fd7a:115c:a1e0::/48"}
	for _, s := range cfg.LAN {
		n, err := netip.ParsePrefix(s)
		if err != nil || !n.Addr().IsPrivate() || n != n.Masked() || !privateSubnet(n) {
			return nil, "", nil, errors.New("fleet-ssh.yaml lan requires private network prefixes")
		}
		from = append(from, s)
	}
	from = append(from, "127.0.0.1", "::1")
	var peers []peer
	seen := map[string]bool{}
	wanted := map[string]bool{}
	for _, name := range names {
		wanted[name] = true
	}
	sources := 0
	for _, h := range file.Hosts {
		m := cfg.Hosts[h.Name]
		p := peer{name: h.Name, ip: h.TailnetIP, names: append([]string{h.Name}, m.Aliases...), local: local(h), selected: len(names) == 0 || wanted[h.Name]}
		delete(wanted, h.Name)
		// hosts.Load validates the tailnet range.
		if p.ip == "" || seen[p.ip] {
			return nil, "", nil, errors.New("each fleet member needs a distinct tailnet_ip")
		}
		seen[p.ip] = true
		for _, name := range p.names {
			k := strings.ToLower(name)
			if !safe.MatchString(name) || seen[k] {
				return nil, "", nil, errors.New("invalid or repeated SSH name or alias")
			}
			seen[k] = true
		}
		p.identities = []string{}
		if !m.Inbound {
			sources++
			if m.Identity == "" {
				m.Identity = "id_ed25519"
			}
			p.identities = append([]string{m.Identity}, m.Extra...)
			for _, id := range p.identities {
				if !safe.MatchString(id) {
					return nil, "", nil, errors.New("invalid SSH identity basename")
				}
			}
		}
		peers = append(peers, p)
	}
	if sources == 0 || len(wanted) > 0 {
		return nil, "", nil, errors.New("unknown selected host or no outbound members")
	}
	return peers, `from="` + strings.Join(from, ",") + `"`, notes, nil
}

func privateSubnet(n netip.Prefix) bool {
	for _, s := range []string{"10.0.0.0/8", "172.16.0.0/12", "192.168.0.0/16", "fc00::/7"} {
		b := netip.MustParsePrefix(s)
		if b.Contains(n.Addr()) && n.Bits() >= b.Bits() {
			return true
		}
	}
	return false
}

// Canonicalize a single public key, discarding comments and rejecting options.
func public(line string) (string, error) {
	key, _, opts, rest, err := ssh.ParseAuthorizedKey([]byte(line))
	if err != nil || len(opts) != 0 || len(rest) != 0 || key.Type() != ssh.KeyAlgoED25519 {
		return "", errors.New("expected one Ed25519 public key")
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key))), nil
}

type facts struct {
	Host string
	Keys []string
}

func collect(ctx context.Context, peers []peer, user, from string, syncKeys bool, run transport) (auth, known, blobs []string, err error) {
	for _, p := range peers {
		var f facts
		if run(ctx, p, request{Action: "facts", Bootstrap: syncKeys && p.selected && len(p.identities) > 0, User: user, Identities: p.identities}, &f) != nil || len(f.Keys) != len(p.identities) {
			return nil, nil, nil, fmt.Errorf("%s: cannot read public SSH facts", p.name)
		}
		host, err := public(f.Host)
		if err != nil {
			return nil, nil, nil, fmt.Errorf("%s: %w", p.name, err)
		}
		known = append(known, strings.Join(p.names, ",")+","+p.ip+" "+host)
		for _, line := range f.Keys {
			key, err := public(line)
			if err != nil {
				return nil, nil, nil, fmt.Errorf("%s: %w", p.name, err)
			}
			auth = append(auth, from+" "+key+" fleet-ssh:"+p.name)
			blobs = append(blobs, strings.Fields(key)[1])
		}
	}
	return auth, known, blobs, nil
}

func config(peers []peer, user, id string) []string {
	var lines []string
	for _, p := range peers {
		lines = append(lines, "Host "+strings.Join(p.names, " "), "    HostName "+p.ip, "    User "+user, "    IdentityFile ~/.ssh/"+id, "    IdentitiesOnly yes", "    RequestTTY auto", "    ConnectTimeout 10")
	}
	return append(lines, "Match all")
}

func Run(ctx context.Context, file *hosts.File, cfg *Config, local func(hosts.Host) bool, action string, names []string) (Report, error) {
	return execute(ctx, file, cfg, local, action, names, invoke)
}

func execute(ctx context.Context, file *hosts.File, cfg *Config, local func(hosts.Host) bool, action string, names []string, run transport) (Report, error) {
	r := Report{Failures: []string{}}
	peers, from, notes, err := members(file, cfg, names, local)
	if err != nil {
		return r, err
	}
	r.Notes = notes
	user := cfg.User
	switch action {
	case "check":
		c := check(ctx, peers, user, run)
		c.Notes = notes
		return c, nil
	case "sync":
		r.Stamp = time.Now().UTC().Format("20060102T150405.000000000Z")
	case "plan":
	default:
		return r, errors.New("unknown fleet SSH action")
	}
	auth, known, blobs, err := collect(ctx, peers, user, from, action == "sync", run)
	if err != nil {
		return r, err
	}
	for _, p := range peers {
		if !p.selected {
			continue
		}
		blocks := map[string][]string{"authorized_keys": auth}
		if len(p.identities) > 0 {
			blocks["config"] = config(peers, user, p.identities[0])
			blocks["known_hosts"] = known
		}
		var out struct{ Files, Created []string }
		if run(ctx, p, request{Action: action, User: user, Blocks: blocks, Blobs: blobs, Stamp: r.Stamp}, &out) != nil || out.Files == nil {
			r.Failures = append(r.Failures, p.name+": inspect SSH files and backups")
			break
		}
		// Never render commands received from a peer. Build rollback locally
		// from the known filenames and our own stamp.
		var undo []string
		for _, name := range out.Files {
			if _, ok := blocks[name]; !ok {
				return r, errors.New("unexpected file in SSH result")
			}
			if action == "sync" {
				path := "~/.ssh/" + name
				if slices.Contains(out.Created, name) {
					undo = append(undo, "rm -f "+path)
				} else {
					undo = append(undo, "cp -p "+path+".before-fleet-ssh-"+r.Stamp+" "+path)
				}
			}
		}
		r.Results = append(r.Results, Result{Name: p.name, Files: out.Files, Rollback: strings.Join(undo, " && ")})
		r.OK++
	}
	return r, nil
}

// Limit simultaneous sources. A selection includes both directions touching
// a named host, so an inbound-only selection still exercises its access.
func check(ctx context.Context, peers []peer, user string, run transport) Report {
	rows := make([]Report, len(peers))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 4)
	for i, p := range peers {
		if len(p.identities) == 0 {
			continue
		}
		var targets []string
		for _, q := range peers {
			if p.name != q.name && (p.selected || q.selected) {
				targets = append(targets, q.name)
			}
		}
		if len(targets) == 0 {
			continue
		}
		wg.Go(func() {
			sem <- struct{}{}
			defer func() { <-sem }()
			var out Report
			req := request{Action: "check", User: user, Targets: targets}
			err := run(ctx, p, req, &out)
			if err != nil && ctx.Err() == nil {
				err = run(ctx, p, req, &out)
			}
			for _, name := range targets {
				if err != nil || out.Failures == nil || slices.Contains(out.Failures, name) {
					rows[i].Failures = append(rows[i].Failures, p.name+" -> "+name)
				} else {
					rows[i].OK++
				}
			}
		})
	}
	wg.Wait()
	r := Report{Failures: []string{}}
	for _, row := range rows {
		r.OK += row.OK
		r.Failures = append(r.Failures, row.Failures...)
	}
	return r
}
