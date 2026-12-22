package pluginhost

// Plugin MCP servers over ABI 1 (fork patch "plugin-mcp", see
// pluginapi.MCPServer). The declaration is read from the raw plugin.register
// result into an unexported field of rpcRegistration, so the shared
// registration schema and its ABI 2 binding stay unchanged.

import (
	"context"
	"fmt"
	"strings"

	"github.com/MoeForge/moego/json"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginabi"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
	log "github.com/sirupsen/logrus"
)

const maxMCPServerNameLen = 32

// rpcMCPRegistration is the fork-only part of a plugin.register result.
type rpcMCPRegistration struct {
	Capabilities struct {
		MCPServers []pluginapi.MCPServerInfo `json:"mcp_servers,omitempty"`
	} `json:"capabilities"`
}

// decodeMCPRegistration reads the MCP server declaration of an ABI 1
// registration result. A malformed declaration is logged and ignored, so it
// cannot fail an otherwise valid plugin.
func decodeMCPRegistration(raw json.RawMessage) rpcMCPRegistration {
	var out rpcMCPRegistration
	if len(raw) == 0 {
		return out
	}
	if errUnmarshal := json.Unmarshal(raw, &out); errUnmarshal != nil {
		log.Warnf("pluginhost: ignoring malformed mcp_servers declaration: %v", errUnmarshal)
		return rpcMCPRegistration{}
	}
	return out
}

// validMCPServers drops declared servers with invalid or duplicate names.
func validMCPServers(id string, declared []pluginapi.MCPServerInfo) []pluginapi.MCPServerInfo {
	var out []pluginapi.MCPServerInfo
	seen := map[string]bool{}
	for _, server := range declared {
		server.Name = strings.TrimSpace(server.Name)
		if !ValidMCPServerName(server.Name) {
			log.Warnf("pluginhost: plugin %s declared invalid MCP server name %q", id, server.Name)
			continue
		}
		if seen[server.Name] {
			continue
		}
		seen[server.Name] = true
		out = append(out, server)
	}
	return out
}

// ValidMCPServerName reports whether name can be a gateway upstream name.
func ValidMCPServerName(name string) bool {
	if name == "" || len(name) > maxMCPServerNameLen {
		return false
	}
	for _, r := range name {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
			return false
		}
	}
	return true
}

type rpcMCPServer struct {
	*rpcPluginAdapter
	servers []pluginapi.MCPServerInfo
}

type rpcMCPListToolsRequest struct {
	pluginapi.MCPListToolsRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

type rpcMCPCallToolRequest struct {
	pluginapi.MCPCallToolRequest
	HostCallbackID string `json:"host_callback_id,omitempty"`
}

func (a rpcMCPServer) MCPServers() []pluginapi.MCPServerInfo {
	return append([]pluginapi.MCPServerInfo(nil), a.servers...)
}

func (a rpcMCPServer) ListMCPTools(ctx context.Context, req pluginapi.MCPListToolsRequest) (pluginapi.MCPListToolsResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.MCPListToolsResponse](ctx, a.client, pluginabi.MethodMCPToolsList, rpcMCPListToolsRequest{
		MCPListToolsRequest: req,
		HostCallbackID:      callbackID,
	})
}

func (a rpcMCPServer) CallMCPTool(ctx context.Context, req pluginapi.MCPCallToolRequest) (pluginapi.MCPCallToolResponse, error) {
	callbackID, closeCallback := a.openHostCallbackContext(ctx)
	defer closeCallback()
	return callPlugin[pluginapi.MCPCallToolResponse](ctx, a.client, pluginabi.MethodMCPToolsCall, rpcMCPCallToolRequest{
		MCPCallToolRequest: req,
		HostCallbackID:     callbackID,
	})
}

// PluginMCPServer is one MCP server served by an active plugin.
type PluginMCPServer struct {
	PluginID string
	// Revision changes whenever the plugin is reloaded or reconfigured, so
	// consumers can drop sessions bound to the previous instance.
	Revision string
	Info     pluginapi.MCPServerInfo
	Server   pluginapi.MCPServer
}

// MCPServers lists the MCP servers of the active plugins in priority order.
// When two plugins declare the same server name the first one wins.
func (h *Host) MCPServers() []PluginMCPServer {
	if h == nil {
		return nil
	}
	h.mu.Lock()
	records := h.activeRecordsFromSnapshotLocked(h.Snapshot())
	h.mu.Unlock()

	var out []PluginMCPServer
	seen := map[string]string{}
	for _, record := range records {
		server := record.plugin.Capabilities.MCPServer
		if server == nil || h.isPluginFused(record.id) {
			continue
		}
		runtimeGeneration, artifactSHA256 := h.pluginRuntimeIdentity(record)
		revision := fmt.Sprintf("%s/%d/%d/%s", record.version, record.configGeneration, runtimeGeneration, artifactSHA256)
		for _, info := range server.MCPServers() {
			if owner, taken := seen[info.Name]; taken {
				log.Warnf("pluginhost: plugin %s MCP server %q conflicts with plugin %s and was skipped", record.id, info.Name, owner)
				continue
			}
			seen[info.Name] = record.id
			out = append(out, PluginMCPServer{PluginID: record.id, Revision: revision, Info: info, Server: server})
		}
	}
	return out
}
