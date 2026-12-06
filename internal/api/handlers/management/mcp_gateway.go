package management

import (
	"context"
	"errors"
	"fmt"

	"github.com/router-for-me/CLIProxyAPI/v8/internal/config"
)

// MCP gateway connector accounts (fork patch "mcp-gateway") are written by the
// gateway page through these methods, so they share the management lock,
// save path and reload with every other configuration change.

// MCPGatewayConfig returns a copy of the mcp-gateway section.
func (h *Handler) MCPGatewayConfig() config.MCPGatewayConfig {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		return config.MCPGatewayConfig{}
	}
	return (&config.Config{MCPGateway: h.cfg.MCPGateway}).CloneForRuntime().MCPGateway
}

// MCPGatewayLinkKey returns a secret every replica shares: the management
// password from the environment, or else the configured management key hash
// (which can differ between replicas briefly after a plaintext key is hashed).
// The gateway derives the key that seals its sign-in state from it, so a
// sign-in can finish on any replica.
func (h *Handler) MCPGatewayLinkKey() []byte {
	if h.envSecret != "" {
		return []byte(h.envSecret)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil || h.cfg.RemoteManagement.SecretKey == "" {
		return nil
	}
	return []byte(h.cfg.RemoteManagement.SecretKey)
}

// UpdateMCPGateway applies mutate to a copy of the mcp-gateway section, saves
// the configuration and reloads it. Nothing changes if mutate or the save fails.
func (h *Handler) UpdateMCPGateway(ctx context.Context, mutate func(*config.MCPGatewayConfig) error) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.cfg == nil {
		return errors.New("configuration is not loaded")
	}
	previous := h.cfg.MCPGateway
	next := (&config.Config{MCPGateway: previous}).CloneForRuntime().MCPGateway
	if errMutate := mutate(&next); errMutate != nil {
		return errMutate
	}
	h.cfg.MCPGateway = next
	if errSave := config.SaveConfigPreserveComments(h.configFilePath, h.cfg, true); errSave != nil {
		h.cfg.MCPGateway = previous
		return fmt.Errorf("save config: %w", errSave)
	}
	h.reloadConfigAfterManagementSaveAsync(ctx, h.reloadSnapshotConfigLocked())
	return nil
}
