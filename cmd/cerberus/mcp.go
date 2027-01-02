package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"

	"github.com/spf13/cobra"

	smcp "github.com/hollis-labs/substrate/modules/mcp"

	"github.com/hollis-labs/cerberus/internal/api"
	cmcp "github.com/hollis-labs/cerberus/internal/mcp"
	"github.com/hollis-labs/cerberus/internal/settings"
)

// stdioScopes are the local principal's under `cerberus mcp` (plan section 4.3). They only let a
// tool call through to the serving Cerberus: every call goes there with the cerberus-mcp key, and
// the key's own scopes decide. Approve is among them so cerberus_approval_decide reaches the
// server, which refuses it (403 scope_required) unless the key holds cerberus.approve.
var stdioScopes = []string{api.ScopeRead, api.ScopeOperate, api.ScopeAdmin, api.ScopeApprove}

// mcpCmd is `cerberus mcp`: MCP over stdio for a locally launched client. It runs no service of
// its own. Every tool call goes to the serving Cerberus's /api over loopback with its own key
// (cerberus.mcp_key_file, the key named cerberus-mcp), so one process supervises, as the old stdio
// client dialed the daemon; with no serving Cerberus a call fails naming its address, and nothing
// runs in-process instead. Each call names the MCP client in api.MCPClientHeader; the server
// reads it only from that key's calls and records them as an agent via mcp_stdio.
func (c *cerberus) mcpCmd(ctx context.Context) *cobra.Command {
	return &cobra.Command{
		Use:   "mcp",
		Short: "Serve Cerberus's MCP tools over stdio, through the serving Cerberus",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			st, err := settings.Parse(c.app.Config[settings.Key], c.home)
			if err != nil {
				return err
			}
			client, err := newKeyedClient(c.app, st.MCPKeyFile, fmt.Sprintf("cerberus identity key create --name %s --scope cerberus.read "+
				"--scope cerberus.operate --scope cerberus.admin --out %s", api.MCPKeyName, st.MCPKeyFile), "cerberus.mcp_key_file")
			if err != nil {
				return err
			}
			client.header = func(ctx context.Context) http.Header {
				return http.Header{api.MCPClientHeader: {cmcp.ClientFrom(ctx)}}
			}
			backend := apiBackend{c: client}
			if err := cmcp.Register(c.app, backend); err != nil {
				return err
			}
			// The plugin operations the operator exposed, as main's startPluginToolSync: polled
			// from the serving Cerberus, so a load or unload reaches the client through
			// tools/list_changed without restarting anything.
			if _, err := cmcp.ServePluginTools(ctx, c.app, backend, pluginToolLog); err != nil {
				return err
			}
			return smcp.ServeStdio(ctx, c.app, smcp.StdioOptions{LocalTrust: true, LocalScopes: stdioScopes})
		},
	}
}

// apiBackend forwards tool calls to the serving Cerberus with `cerberus mcp`'s key.
type apiBackend struct{ c *apiClient }

// Do calls /api; a refusal comes back as the tool's structured refusal, except a refused key,
// whose message names the key file.
func (b apiBackend) Do(ctx context.Context, method, path string, in, out any) error {
	// Pair checks and multi-host previews can exceed the normal 30s
	// request budget. Keep the shared client unchanged for concurrent tools.
	client := b.c
	if strings.HasPrefix(path, "/fleet/ssh/") {
		scoped := *client
		scoped.http = &http.Client{Transport: client.http.Transport, Timeout: fleetTimeout}
		client = &scoped
	}
	err := client.do(ctx, method, path, in, out)
	var ae *apiError
	if errors.As(err, &ae) && ae.Status != http.StatusUnauthorized {
		return &cmcp.Refusal{Status: ae.Status, Code: ae.Code, Message: ae.Message, Approval: ae.Approval}
	}
	return err
}

// pluginToolLog logs the generated plugin tools' changes and refusals (stderr: stdout is the
// protocol under `cerberus mcp`).
func pluginToolLog(format string, args ...any) {
	slog.Info("mcp.plugin_tools", "message", fmt.Sprintf(format, args...))
}
