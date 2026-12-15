package config

import (
	"github.com/stretchr/testify/require"
	"os"
	"path/filepath"
	"testing"
)

func TestLoadIndependentConnectionPool(t *testing.T) {
	t.Run("legacy default", func(t *testing.T) {
		resetViperWithJWTSecret(t)
		t.Setenv("GATEWAY_CONNECTION_POOL_INDEPENDENT_SIZING", "")
		cfg, err := Load()
		require.NoError(t, err)
		require.False(t, cfg.Gateway.ConnectionPoolIndependentSizing)
	})
	t.Run("environment enable", func(t *testing.T) {
		resetViperWithJWTSecret(t)
		t.Setenv("GATEWAY_CONNECTION_POOL_INDEPENDENT_SIZING", "true")
		cfg, err := Load()
		require.NoError(t, err)
		require.True(t, cfg.Gateway.ConnectionPoolIndependentSizing)
	})
	t.Run("file and environment rollback", func(t *testing.T) {
		resetViperWithJWTSecret(t)
		p := filepath.Join(t.TempDir(), "config.yaml")
		require.NoError(t, os.WriteFile(p, []byte("gateway:\n  connection_pool_independent_sizing: true\n"), 0600))
		t.Setenv("CONFIG_FILE", p)
		t.Setenv("GATEWAY_CONNECTION_POOL_INDEPENDENT_SIZING", "")
		cfg, err := Load()
		require.NoError(t, err)
		require.True(t, cfg.Gateway.ConnectionPoolIndependentSizing)
		t.Setenv("GATEWAY_CONNECTION_POOL_INDEPENDENT_SIZING", "false")
		cfg, err = Load()
		require.NoError(t, err)
		require.False(t, cfg.Gateway.ConnectionPoolIndependentSizing)
	})
}
