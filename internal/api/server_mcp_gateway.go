package api

import (
	"net/http"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/mcpgateway"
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
}

// mcpGatewayEnabled answers 404 before authentication when the gateway is off.
func (s *Server) mcpGatewayEnabled(c *gin.Context) {
	if !s.mcpGateway.Enabled() {
		c.AbortWithStatusJSON(http.StatusNotFound, gin.H{"error": "MCP gateway is not enabled"})
	}
}

func (s *Server) applyMCPGatewayConfig(cfg *config.Config) {
	if s.mcpGateway != nil && cfg != nil {
		// The policy carries the API keys of the same generation, so a key
		// the access manager already accepts but this policy does not know
		// is denied until this call publishes the matching allowlist.
		s.mcpGateway.Apply(cfg.MCPGateway, cfg.APIKeys)
	}
}

func (s *Server) closeMCPGateway() {
	if s.mcpGateway != nil {
		s.mcpGateway.Close()
	}
}

// getMCPGatewayStatus serves GET /v0/management/mcp-gateway/status.
func (s *Server) getMCPGatewayStatus(c *gin.Context) {
	c.JSON(http.StatusOK, s.mcpGateway.Status())
}
