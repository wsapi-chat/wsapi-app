package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/wsapi-chat/wsapi-app/internal/config"
)

func TestHistorySyncConcurrency(t *testing.T) {
	cases := []struct {
		name, yaml, env string
		want            int
	}{
		{"default", "", "", 1},
		{"yaml", "historySyncConcurrency: 3\n", "", 3},
		{"yaml unlimited", "historySyncConcurrency: 0\n", "", 0},
		{"env overrides yaml", "historySyncConcurrency: 3\n", "2", 2},
		{"env unlimited", "", "0", 0},
		{"negative env is ignored", "", "-1", 1},
		{"invalid env is ignored", "", "many", 1},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.yaml")
			if err := os.WriteFile(path, []byte(c.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			t.Setenv("WSAPI_HISTORY_SYNC_CONCURRENCY", c.env)
			cfg, err := config.Load(path)
			if err != nil {
				t.Fatalf("Load: %v", err)
			}
			if cfg.HistorySyncConcurrency != c.want {
				t.Errorf("HistorySyncConcurrency = %d, want %d", cfg.HistorySyncConcurrency, c.want)
			}
		})
	}
}
