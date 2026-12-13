// Command cerberus is the Cerberus control plane, built on Substrate. The shell (config,
// logging, health, HTTP host, database, CLI root) comes from the manifest; this package and
// internal/ are the app. The port lands in slices (docs/substrate-port-plan.md, section 11);
// this is slice 1, the skeleton.
package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"github.com/spf13/cobra"

	gmcp "github.com/hollis-labs/libs/mcp/plugin-mcp/go-mcp/server"
	"github.com/hollis-labs/substrate/boot"
	"github.com/hollis-labs/substrate/module"
	"github.com/hollis-labs/substrate/modules/cli"
	"github.com/hollis-labs/substrate/modules/database"
	smcp "github.com/hollis-labs/substrate/modules/mcp"

	"github.com/hollis-labs/cerberus/internal/api"
	"github.com/hollis-labs/cerberus/internal/datadir"
	cmcp "github.com/hollis-labs/cerberus/internal/mcp"
	"github.com/hollis-labs/cerberus/internal/pluginhost"
	"github.com/hollis-labs/cerberus/internal/policy"
	"github.com/hollis-labs/cerberus/internal/redact"
	"github.com/hollis-labs/cerberus/internal/storage"
)

func main() {
	// The plugin shim: set a plugin's rlimits and exec it. It runs before anything else, so no
	// config, data directory or database is touched on the way to the plugin.
	if len(os.Args) > 1 && os.Args[1] == pluginhost.PluginExecCommand {
		err := pluginhost.RunPluginExec(os.Args[2:], os.Environ())
		fmt.Fprintln(os.Stderr, "Error:", err)
		os.Exit(127)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv, os.Args[1:]); err != nil {
		// Once, as main's did: the root silences cobra's own print, and the text goes through
		// the redactor's regex net. An error a verb already wrote as JSON (schedule --json) is
		// not printed again.
		var reported *reportedCommandError
		if !errors.As(err, &reported) {
			fmt.Fprintln(os.Stderr, "Error:", redact.ErrorText(err))
		}
		stop()
		os.Exit(exitCode(err))
	}
}

// exitCode is 1, or the code an error carries (export-legacy's pending class B step is 3).
func exitCode(err error) int {
	var coded interface{ ExitCode() int }
	if errors.As(err, &coded) && coded.ExitCode() > 0 {
		return coded.ExitCode()
	}
	return 1
}

func run(ctx context.Context, getenv func(string) string, args []string) error {
	// The database module applies the embedded schema when it opens the file.
	database.UseMigrationFS(storage.Migrations())
	modules, opts := substrateModules, bootOptions(getenv)
	switch {
	case isStdioMCP(args):
		// `cerberus mcp` forwards to the serving Cerberus: it opens and creates nothing, and
		// starts only what stdio MCP needs (auth for the local principal's scopes, mcp).
		modules, opts = pickModules(stdioModules), boot.Options{}
	case !needsData(args):
		// Help, version, config and the read verbs open and create nothing: no data directory,
		// no database, no signing key. Only the modules that read config start.
		modules, opts = pickModules(readOnlyModules), boot.Options{}
	}
	modules = serverOnly(args, modules)
	if servesMCP(args) {
		// Main's MCP instructions (CW-20261115-0043): what Cerberus is and the applied posture,
		// sent to every client at initialize, over /mcp and over stdio alike.
		smcp.UseServerOptions(gmcp.WithInstructions(cmcp.Instructions(mcpPosture(getenv))))
	}
	started, err := boot.StartWith(ctx, substrateApp, modules, substrateConfigJSON, opts)
	if err != nil {
		return err
	}
	defer func() { _ = started.Stop(context.Background()) }()

	return rootCommand(ctx, &cerberus{app: started.App, home: home(getenv)}).ExecuteContext(ctx)
}

// rootCommand is the whole CLI over a started app: Substrate's root and every Cerberus verb.
func rootCommand(ctx context.Context, c *cerberus) *cobra.Command {
	rootCmd := cli.Root(c.app)
	// main's root: errors are printed once, by main; misuse (a bad flag or argument, found
	// before any hook runs) prints its usage, and a failure after that does not.
	rootCmd.SilenceErrors, rootCmd.SilenceUsage = true, false
	rootCmd.PersistentPreRun = func(cmd *cobra.Command, _ []string) { cmd.SilenceUsage = true }
	serve := c.serveCmd(ctx)
	// `cerberus` with no command serves, like `cerberus serve`.
	rootCmd.RunE = func(cmd *cobra.Command, args []string) error { return serve.RunE(cmd, args) }
	rootCmd.Args = unknownCommand
	rootCmd.AddCommand(serve, auditCmd(), c.mcpCmd(ctx))
	rootCmd.AddCommand(c.readCommands()...)
	rootCmd.AddCommand(deployCommand(func() (*apiClient, error) { return newAPIClient(c.app, c.home) }))
	rootCmd.AddCommand(c.brakeCommands()...)
	rootCmd.AddCommand(c.pluginCommands()...)
	rootCmd.AddCommand(c.runSecretsCmd(), c.secretsCommand())
	rootCmd.AddCommand(c.registryCommands()...)
	rootCmd.AddCommand(c.migrateFromCmd(), manifestCmd(), c.exportLegacyCmd(), importStandbyCmd())
	if err := c.addFollowUpCommands(rootCmd); err != nil {
		// The pending table is static: a path it cannot place is a build defect, caught by the
		// parity test.
		panic(err)
	}
	guardKeyCreate(rootCmd, c.app)
	return rootCmd
}

// unknownCommand is cobra's answer to a word that names no command, as main's root (which had
// no Run) gave it: one line, with cobra's suggestions, and no usage block.
func unknownCommand(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return nil
	}
	cmd.SilenceUsage = true
	msg := fmt.Sprintf("unknown command %q for %q", args[0], cmd.CommandPath())
	if suggestions := cmd.SuggestionsFor(args[0]); len(suggestions) > 0 {
		msg += "\n\nDid you mean this?\n"
		for _, s := range suggestions {
			msg += "\t" + s + "\n"
		}
	}
	return errors.New(msg)
}

// guardKeyCreate refuses `cerberus identity key create` with a reserved name a live key already
// holds (api.RefusedKeyName): the offline path gets the same rule as the HTTP one. Scopes are
// not limited. app's database lists the live keys; it is started for key create (needsData).
func guardKeyCreate(root *cobra.Command, app *module.App) {
	create, _, err := root.Find([]string{"identity", "key", "create"})
	if err != nil || create == nil || create.Name() != "create" {
		return
	}
	prev := create.PreRunE
	create.PreRunE = func(cmd *cobra.Command, args []string) error {
		name, _ := cmd.Flags().GetString("name")
		var live []api.LiveKey
		if st := database.From(app); st != nil && api.ReservedKeyName(name) {
			var err error
			if live, err = api.StoreLiveKeys(st)(cmd.Context()); err != nil {
				return err
			}
		}
		if why := api.RefusedKeyName(name, live); why != "" {
			return errors.New(why)
		}
		if prev != nil {
			return prev(cmd, args)
		}
		return nil
	}
}

// readOnlyModules open and create no file.
var readOnlyModules = []string{"config", "logging", "health", "cli"}

// stdioModules are `cerberus mcp`'s: no database, data directory, signing key or loop.
var stdioModules = []string{"config", "logging", "auth", "mcp", "cli"}

// isStdioMCP reports whether the command line is `cerberus mcp` (not its help).
func isStdioMCP(args []string) bool {
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "--version" {
			return false
		}
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a == "mcp"
		}
	}
	return false
}

// needsData reports whether the command line runs a command bound to the data (the database,
// the signing key, the data directory): serve (also the default with no command) and the offline
// identity commands (setup, setup-link, recover, key create). Help anywhere on the line, version, config, health, completion, the read
// verbs (they call the serving Cerberus over HTTP), run-secrets (a managed service's start, which
// must not open the database; whatever follows its "--" is the service's command line),
// migrate-from, export-legacy, import-standby and manifest (they open what they need themselves:
// migrate-from creates the data directory and database under its own refusals, export-legacy
// opens the ones migrate-from created, import-standby writes only its sidecar, manifest reads the
// old tree only) and unknown
// words do not. Every argument that
// does not start with "-" counts as a command word, which holds while the root has no global flag
// taking a value (TestRootHasNoValueFlags).
func needsData(args []string) bool {
	var words []string
	for _, a := range args {
		if a == "-h" || a == "--help" || a == "--version" {
			return false
		}
		if !strings.HasPrefix(a, "-") {
			words = append(words, a)
		}
	}
	switch {
	case len(words) == 0 || words[0] == "serve":
		return true
	case words[0] == "identity" && len(words) > 1 && (words[1] == "setup" || words[1] == "setup-link" || words[1] == "recover" ||
		(words[1] == "key" && len(words) > 2 && words[2] == "create")):
		return true
	}
	return false
}

// servesMCP reports whether the command line serves MCP: `cerberus mcp` (stdio) or serve (the
// default with no command), whose /mcp is beside /api.
func servesMCP(args []string) bool {
	if isStdioMCP(args) {
		return true
	}
	if !needsData(args) {
		return false
	}
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a == "serve"
		}
	}
	return true
}

// serverOnly drops the telemetry module unless args run the server: a CLI verb exports nothing.
func serverOnly(args, modules []string) []string {
	if serves(args) {
		return modules
	}
	return slices.DeleteFunc(slices.Clone(modules), func(m string) bool { return m == "telemetry" })
}

// serves reports whether args run the server (`cerberus serve`).
func serves(args []string) bool {
	for _, a := range args {
		if !strings.HasPrefix(a, "-") {
			return a == "serve"
		}
	}
	return false
}

// mcpPosture is the posture the instructions name, read once at start as main read it
// (policy.Store.CurrentPosture): the policy files, vouched for by the audit chain under the data
// directory. It reads and creates nothing else; nothing applied, or a data directory it cannot
// resolve, reads as the baseline, which is secure.
func mcpPosture(getenv func(string) string) policy.PostureSummary {
	st := policy.Store{Dir: policyDir(home(getenv))}
	if dirs, err := datadir.Resolve(getenv); err == nil {
		st.AuditDir = filepath.Join(dirs.Data, "audit")
	}
	return st.CurrentPosture()
}

// pickModules keeps the start order of substrateModules.
func pickModules(want []string) []string {
	var out []string
	for _, m := range substrateModules {
		if slices.Contains(want, m) {
			out = append(out, m)
		}
	}
	return out
}
