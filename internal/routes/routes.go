// Package routes reconciles local HTTP routes into one operator-configured Caddy include.
package routes

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/hollis-labs/cerberus/internal/config"
)

const header = "# cerberus-routes removed: "

// Runner executes operator-configured argv. No project value becomes a command.
type Runner func(context.Context, []string) error

// Manager owns no global state; the persistent file lock serializes processes too.
type Manager struct {
	Run Runner
	// Current refuses a configuration snapshot that changed while waiting for the lock.
	Current func() error
}

func run(ctx context.Context, argv []string) error {
	cmd := exec.CommandContext(ctx, argv[0], argv[1:]...) //nolint:gosec // trusted operator configuration, never a project field
	if output, err := cmd.CombinedOutput(); err != nil {
		return fmt.Errorf("route command failed: %w: %s", err, output)
	}
	return nil
}

// Render is deterministic, rejects duplicate hosts, and never interpolates resource IDs.
func Render(c config.RoutesConfig, resources []config.ResourceDef, removed map[string]bool) ([]byte, error) {
	if !regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`).MatchString(c.Guard) {
		return nil, errors.New("routes.guard must name a Caddy snippet")
	}
	var ids []string
	for id, yes := range removed {
		if yes {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)
	meta, err := json.Marshal(ids)
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s%s\n", header, meta)
	var rs []config.ResourceDef
	seen := map[string]bool{}
	for _, r := range resources {
		if r.Route == nil {
			continue
		}
		if err := r.ValidateRoute(); err != nil {
			return nil, fmt.Errorf("resource %q: %w", r.ID, err)
		}
		if removed[r.ID] {
			continue
		}
		host := r.Route.Host
		prefix, ok := strings.CutSuffix(host, "."+c.Domain)
		if c.Domain == "" || !ok || prefix == "" || strings.Contains(prefix, ".") {
			return nil, fmt.Errorf("route %q is outside configured wildcard domain", host)
		}
		if seen[host] {
			return nil, fmt.Errorf("duplicate route host %q", host)
		}
		seen[host] = true
		rs = append(rs, r)
	}
	sort.Slice(rs, func(i, j int) bool { return rs[i].Route.Host < rs[j].Route.Host })
	for _, r := range rs {
		h := r.Route.Host
		name := fmt.Sprintf("cerberus_%x", sha256.Sum256([]byte(h)))
		fmt.Fprintf(&b, "@%s host %s\nhandle @%s {\n\timport %s\n\treverse_proxy 127.0.0.1:%d {\n\t\theader_up X-Forwarded-Proto https\n\t}\n}\n", name, h, name, c.Guard, r.Route.Port)
	}
	return []byte(b.String()), nil
}

// Check verifies setup without writing. Caddyfile itself remains operator-owned.
func Check(c config.RoutesConfig) error {
	for _, p := range []string{c.Caddyfile, c.Snippet, c.BackupDir} {
		if !filepath.IsAbs(p) {
			return errors.New("routes paths must be absolute")
		}
	}
	if c.Caddyfile == c.Snippet {
		return errors.New("route snippet cannot be the Caddyfile")
	}
	if len(c.Validate) == 0 || len(c.Reload) == 0 {
		return errors.New("routes requires validate and reload argv")
	}
	if c.Site == "" || !strings.HasSuffix(c.Site, " {") || strings.Contains(c.Site, "\n") {
		return errors.New("routes.site must be the exact wildcard site opening line")
	}
	if !strings.Contains(c.Site, "*."+c.Domain) {
		return errors.New("routes.site must contain the configured wildcard domain")
	}
	body, err := os.ReadFile(c.Caddyfile)
	if err != nil {
		return err
	} //nolint:gosec // operator-owned path
	imp := "import " + c.Snippet
	n := 0
	inSite := false
	found := false
	for _, line := range strings.Split(string(body), "\n") {
		if line == c.Site {
			inSite = true
		}
		if strings.TrimSpace(line) == imp {
			n++
			found = inSite
		}
		if line == "}" {
			inSite = false
		}
	}
	if n != 1 || !found {
		return errors.New("caddyfile must import the route snippet exactly once inside routes.site")
	}
	return nil
}

// Reconcile validates/reloads before the workload operation. Any failure restores
// the previous snippet; reload/operation failures reload that prior serving config.
// Removed resources stay suppressed until explicitly applied again.
func (m Manager) Reconcile(ctx context.Context, c config.RoutesConfig, resources []config.ResourceDef, id string, remove bool, action func() error) error {
	if err := Check(c); err != nil {
		return err
	}
	lock, err := os.OpenFile(c.Snippet+".lock", os.O_CREATE|os.O_RDWR, 0600) //nolint:gosec // operator-owned path
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil { //nolint:gosec // OS descriptor fits int
		return fmt.Errorf("route reconciliation busy; retry: %w", err)
	}
	if err = ctx.Err(); err != nil {
		return err
	}
	if m.Current != nil {
		if err = m.Current(); err != nil {
			return err
		}
	}
	old, err := os.ReadFile(c.Snippet)
	if err != nil {
		return err
	} //nolint:gosec // operator-owned path
	removed := map[string]bool{}
	if strings.HasPrefix(string(old), header) {
		line, _, _ := strings.Cut(string(old), "\n")
		var ids []string
		if err = json.Unmarshal([]byte(strings.TrimPrefix(line, header)), &ids); err != nil {
			return fmt.Errorf("invalid route metadata: %w", err)
		}
		for _, v := range ids {
			removed[v] = true
		}
	} else if len(strings.TrimSpace(string(old))) != 0 {
		return errors.New("refusing to overwrite an unmanaged route snippet")
	}
	if remove {
		removed[id] = true
	} else {
		delete(removed, id)
	}
	next, err := Render(c, resources, removed)
	if err != nil {
		return err
	}
	if string(next) == string(old) {
		return action()
	}
	backup, err := os.MkdirTemp(c.BackupDir, time.Now().UTC().Format("20060102T150405Z")+"-cerberus-routes-")
	if err != nil {
		return err
	}
	if err = os.WriteFile(filepath.Join(backup, "routes.caddy"), old, 0600); err != nil { //nolint:gosec // unique backup under trusted operator root
		return err
	}
	if err = replace(c.Snippet, next); err != nil {
		return err
	}
	runner := m.Run
	if runner == nil {
		runner = run
	}
	restore := func(cause error, reload bool) error {
		// Recovery gets its own bounded context even if the caller disconnected.
		rbctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		restoreErr := replace(c.Snippet, old)
		if restoreErr == nil && reload {
			restoreErr = runner(rbctx, c.Reload)
		}
		if restoreErr != nil {
			return fmt.Errorf("%w; ROLLBACK FAILED: %w; backup: %s", cause, restoreErr, backup)
		}
		return fmt.Errorf("%w; previous route snippet restored; backup: %s", cause, backup)
	}
	if err = runner(ctx, c.Validate); err != nil {
		return restore(err, false)
	}
	if err = runner(ctx, c.Reload); err != nil {
		return restore(err, true)
	}
	if err = action(); err != nil {
		return restore(err, true)
	}
	return nil
}

func replace(path string, body []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".cerberus-routes-")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer func() { _ = os.Remove(tmp) }()
	if _, err = f.Write(body); err == nil {
		err = f.Chmod(0644)
	} //nolint:gosec // Caddy must read this non-secret route include
	if err == nil {
		err = f.Sync()
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	if closeErr != nil {
		return closeErr
	}
	return os.Rename(tmp, path)
}
