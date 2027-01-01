package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestShadowRuntimeConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.yaml")
	const base = `addr: ":8080"
sqlite_path: "brigade.db"
work_dir: "workspace"
jwt:
  secret: "test"
  access_ttl: "15m"
  refresh_ttl: "1h"
seed:
  username: "admin"
  password: "admin"
`
	for _, tc := range []struct {
		name, config string
		idle         time.Duration
		limit        int
	}{
		{"defaults", "", 30 * time.Minute, 4},
		{"explicit", "shadow:\n  runtime:\n    idle_timeout: 45s\n    max_concurrent_runs: 2\n", 45 * time.Second, 2},
		{"negative idle", "shadow:\n  runtime:\n    idle_timeout: -1s\n", 0, 0},
		{"negative limit", "shadow:\n  runtime:\n    max_concurrent_runs: -1\n", 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(path, []byte(base+tc.config), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(path)
			if tc.limit == 0 {
				if err == nil || !strings.Contains(err.Error(), "shadow.runtime") {
					t.Fatalf("expected shadow.runtime error, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got := cfg.Shadow.Runtime; got.IdleTimeout != tc.idle || got.MaxConcurrentRuns != tc.limit {
				t.Fatalf("unexpected runtime settings: %+v", got)
			}
		})
	}
}
