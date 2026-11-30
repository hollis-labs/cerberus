package main

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// The old verbs whose backend no served lane carries yet (slice 7c's plan): each exists with
// old's use line, short help and flags, so a script that runs it parses as it did, and answers
// "pending (slice N)" with exit 1, having done nothing. The flags mirror main's
// (`cerberus <path> --help` on main); the parity test checks every one of them, and fails for a
// pending verb that is not in its allowlist (pendingAllowed in cli_parity_test.go).
//
// Slice 8b served the host writes, actions and capacity, components, pipelines and portfolio
// health, and its CLI verbs are real clients now (cli_host_write.go, cli_pipeline.go,
// cli_portfolio.go); schedule answers that the scheduler is off (cli_schedule.go). What is
// left waits on no slice yet.

// pendingAnnotation marks a pending command, for the parity test.
const pendingAnnotation = "cerberus.pending"

// pendingSlice is the slice path waits for.
func pendingSlice(string) string { return "no slice owns it yet" }

// flagSpec is one old flag: name, shorthand, type (bool, string, int, float, duration,
// stringArray), default as old printed it, and usage.
type flagSpec struct{ name, short, kind, def, usage string }

// pendingSpec is one old command path. A group carries its flags as persistent flags, as old's
// did, and runs nothing itself.
type pendingSpec struct {
	path, use, short string
	group            bool
	flags            []flagSpec
}

// pendingWhy is why a path is pending, by the longest prefix that names it.
var pendingWhy = map[string]string{
	"connectors describe": "the definitions are served (GET /api/connectors), but the live field needs the serving Cerberus's live-connector read, which no route serves yet; `cerberus connectors exec <id> <op>` runs the connector's operations",
}

// pendingError is a pending verb's answer.
func pendingError(path string) error {
	return fmt.Errorf("cerberus %s: pending (%s): %s; nothing was done", path, pendingSlice(path), pendingWhy[whyKey(path)])
}

// whyKey is the longest pendingWhy key that names path.
func whyKey(path string) string {
	best := ""
	for p := range pendingWhy {
		if (path == p || strings.HasPrefix(path, p+" ")) && len(p) > len(best) {
			best = p
		}
	}
	return best
}

// addPendingCommands adds every pending path under root, beside the commands already there
// (a pending host verb joins the served ones).
func addPendingCommands(root *cobra.Command, specs []pendingSpec) error {
	for _, s := range specs {
		parent := root
		words := strings.Fields(s.path)
		for _, w := range words[:len(words)-1] {
			next := childNamed(parent, w)
			if next == nil {
				return fmt.Errorf("pending %q: no command %q under %q", s.path, w, parent.CommandPath())
			}
			parent = next
		}
		cmd := childNamed(parent, words[len(words)-1])
		if cmd == nil {
			cmd = &cobra.Command{Use: s.use, Short: s.short}
			parent.AddCommand(cmd)
		}
		flags := cmd.Flags()
		if s.group {
			flags = cmd.PersistentFlags()
		} else {
			path := s.path
			cmd.Long = s.short + "\n\nPending (" + pendingSlice(path) + "): " + pendingWhy[whyKey(path)] + "."
			cmd.Args = cobra.ArbitraryArgs
			cmd.RunE = func(*cobra.Command, []string) error { return pendingError(path) }
			cmd.Annotations = map[string]string{pendingAnnotation: pendingSlice(path)}
		}
		for _, f := range s.flags {
			if err := addFlagSpec(flags, f); err != nil {
				return fmt.Errorf("pending %q: %w", s.path, err)
			}
		}
	}
	return nil
}

// addFlagSpec defines f on fs with old's type and default.
func addFlagSpec(fs *pflag.FlagSet, f flagSpec) error {
	switch f.kind {
	case "bool":
		fs.BoolP(f.name, f.short, f.def == "true", f.usage)
	case "string":
		fs.StringP(f.name, f.short, f.def, f.usage)
	case "int":
		n := 0
		if f.def != "" {
			if _, err := fmt.Sscan(f.def, &n); err != nil {
				return fmt.Errorf("flag %s default %q: %w", f.name, f.def, err)
			}
		}
		fs.IntP(f.name, f.short, n, f.usage)
	case "float":
		fs.Float64P(f.name, f.short, 0, f.usage)
	case "duration":
		var d time.Duration
		if f.def != "" {
			var err error
			if d, err = time.ParseDuration(f.def); err != nil {
				return fmt.Errorf("flag %s default %q: %w", f.name, f.def, err)
			}
		}
		fs.DurationP(f.name, f.short, d, f.usage)
	case "stringArray":
		fs.StringArrayP(f.name, f.short, nil, f.usage)
	default:
		return fmt.Errorf("flag %s: unknown type %q", f.name, f.kind)
	}
	return nil
}

var pendingSpecs = []pendingSpec{
	{path: "connectors describe", use: "describe <connector-id>", short: "Show detailed connector discovery metadata", group: false, flags: []flagSpec{}},
}
