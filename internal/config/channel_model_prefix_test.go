package config

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestChannelModelPrefixConfig(t *testing.T) {
	for _, tt := range []struct {
		name, yaml string
		want       map[string]string
	}{
		{"defaults", "", DefaultChannelModelPrefix()},
		{"override", "channel-model-prefix:\n  Codex: \" cx/ \"\n  claude: \"\"\n", map[string]string{"codex": "cx", "claude": ""}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte("port: 8317\n"+tt.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := LoadConfig(path)
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(cfg.ChannelModelPrefix, tt.want) {
				t.Fatalf("ChannelModelPrefix = %v, want %v", cfg.ChannelModelPrefix, tt.want)
			}
		})
	}
}

func TestUpstreamPanelRepositoryMeansTheFork(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	data := "remote-management:\n  panel-github-repository: \"https://github.com/router-for-me/Cli-Proxy-API-Management-Center/\"\n"
	if err := os.WriteFile(path, []byte(data), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := LoadConfig(path)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RemoteManagement.PanelGitHubRepository != DefaultPanelGitHubRepository {
		t.Fatalf("panel repository = %q", cfg.RemoteManagement.PanelGitHubRepository)
	}
}
