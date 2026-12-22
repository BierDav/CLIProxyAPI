package api

import (
	"context"
	"net/http"

	"github.com/MoeForge/moego/json"
	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/mcpgateway"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/pluginhost"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/pluginapi"
)

// The MCP gateway (fork patch "mcp-gateway") lives in internal/mcpgateway.
// These are its only hooks into the server: routes, reload and shutdown.

// setupMCPGatewayRoutes registers /mcp behind the same client API key auth as
// /v1. The route exists even when the gateway is disabled and then answers 404,
// so enabling it is a hot reload.
func (s *Server) setupMCPGatewayRoutes(cfg *config.Config) {
	var gwCfg config.MCPGatewayConfig
	var clientKeys []string
	if cfg != nil {
		gwCfg, clientKeys = cfg.MCPGateway, cfg.APIKeys
	}
	s.mcpGateway = mcpgateway.New(gwCfg, clientKeys)
	handler := func(c *gin.Context) {
		s.mcpGateway.ServeHTTP(c.Writer, c.Request, mcpgateway.Principal{
			Key:      c.GetString("userApiKey"),
			Provider: c.GetString("accessProvider"),
		})
	}
	for _, method := range []string{http.MethodPost, http.MethodGet, http.MethodDelete} {
		s.engine.Handle(method, "/mcp", s.mcpGatewayEnabled, AuthMiddleware(s.accessManager), handler)
	}
	// Upload URLs carry their own one-time token instead of an API key, so a
	// shell without the key can send a file (see mcpgateway/uploads.go).
	upload := gin.WrapF(func(w http.ResponseWriter, r *http.Request) { s.mcpGateway.ServeUpload(w, r) })
	// Every method reaches the handler, so any request uses the URL up and a
	// logged upload path is never usable.
	s.engine.Any(mcpgateway.UploadPathPrefix+":token", s.mcpGatewayEnabled, upload)
	// Download URLs work the same way, but stay valid for an hour, so their
	// path must not reach the access log (see mcpgateway/downloads.go).
	s.engine.GET(mcpgateway.DownloadPathPrefix+":token", s.mcpGatewayEnabled, func(c *gin.Context) {
		logging.SkipGinRequestLogging(c)
		s.mcpGateway.ServeDownload(c.Writer, c.Request)
	})
}

// mcpGatewayEnabled answers 404 before authentication when the gateway is off.
func (s *Server) mcpGatewayEnabled(c *gin.Context) {
	if !s.mcpGateway.Enabled() {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "MCP gateway is not enabled"})
	}
}

// mcpPolicyPublishHook lets tests pause between publishing the access
// configuration and the MCP policy. It is nil in production.
var mcpPolicyPublishHook func()

// applyAccessAndMCPConfig publishes the client API keys and the MCP policy as
// one step. Concurrent reloads are serialized, so the two can never end up on
// different configurations. Between the two statements a request may see the
// new keys with the old policy; the policy denies config keys it does not
// know, so that window fails closed.
func (s *Server) applyAccessAndMCPConfig(oldCfg, cfg *config.Config) bool {
	s.mcpPolicyMu.Lock()
	defer s.mcpPolicyMu.Unlock()
	applied := s.applyAccessConfig(oldCfg, cfg)
	if mcpPolicyPublishHook != nil {
		mcpPolicyPublishHook()
	}
	if s.mcpGateway != nil && cfg != nil {
		s.mcpGateway.Apply(cfg.MCPGateway, cfg.APIKeys)
	}
	return applied
}

func (s *Server) closeMCPGateway() {
	if s.mcpGateway != nil {
		s.mcpGateway.Close()
	}
}

// registerMCPGatewayManagementRoutes serves the gateway status under
// /v8/management/mcp-gateway/status (management key required).
func (s *Server) registerMCPGatewayManagementRoutes() {
	if s.mcpGateway == nil || s.mgmt == nil {
		return
	}
	s.engine.GET("/v8/management/mcp-gateway/status", s.managementAvailabilityMiddleware(), s.mgmt.Middleware(), s.getMCPGatewayStatus)
}

// getMCPGatewayStatus serves GET /v0/management/mcp-gateway/status and its v8
// twin.
func (s *Server) getMCPGatewayStatus(c *gin.Context) {
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, s.mcpGateway.Status())
}

// refreshPluginMCPServers hands the MCP servers of the active plugins to the
// gateway (fork patch "plugin-mcp"). It runs whenever plugin routes are
// rebuilt, which happens on every plugin load, reload and removal.
func (s *Server) refreshPluginMCPServers() {
	if s == nil || s.mcpGateway == nil {
		return
	}
	var servers []mcpgateway.PluginServer
	if s.pluginHost != nil {
		for _, ps := range s.pluginHost.MCPServers() {
			servers = append(servers, mcpgateway.PluginServer{
				Name:        ps.Info.Name,
				Title:       ps.Info.Title,
				Description: ps.Info.Description,
				PluginID:    ps.PluginID,
				Revision:    ps.Revision,
				Backend:     pluginMCPBackend{server: ps},
			})
		}
	}
	s.mcpGateway.SetPluginServers(servers)
}

// pluginMCPBackend adapts a plugin MCP server to the gateway.
type pluginMCPBackend struct {
	server pluginhost.PluginMCPServer
}

func (b pluginMCPBackend) ListTools(ctx context.Context) ([]json.RawMessage, error) {
	resp, err := b.server.Server.ListMCPTools(ctx, pluginapi.MCPListToolsRequest{Server: b.server.Info.Name})
	return resp.Tools, err
}

func (b pluginMCPBackend) CallTool(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error) {
	resp, err := b.server.Server.CallMCPTool(ctx, pluginapi.MCPCallToolRequest{Server: b.server.Info.Name, Name: name, Arguments: arguments})
	return resp.Result, err
}
