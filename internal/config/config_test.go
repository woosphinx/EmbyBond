package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func validCfg() *Config {
	c := Default()
	c.Origin = "https://emby.example.com"
	c.Exits = []ExitConfig{{Name: "A", Socks: "127.0.0.1:10901"}, {Name: "B", Socks: "127.0.0.1:10902"}}
	c.MediaHosts = []string{"media.example.com"}
	return c
}

func TestConfigDefaultResourceBudget(t *testing.T) {
	c := validCfg()
	if err := c.Finalize(); err != nil {
		t.Fatalf("default finalize: %v", err)
	}
	if c.ChunkSizeKB != 1024 || c.WindowMB != 8 || c.ExitConcurrency != 1 {
		t.Fatalf("unexpected defaults: %+v", c)
	}
	if c.GlobalBufferMB != 12 || c.MaxActiveSessions != 2 {
		t.Fatalf("resource defaults = %d/%d want 12/2", c.GlobalBufferMB, c.MaxActiveSessions)
	}
	if c.GlobalBufferBytes() != 12<<20 || c.WindowBytes() != 8<<20 || c.ChunkSize() != 1<<20 {
		t.Fatalf("derived byte sizes wrong")
	}
}

func TestConfigValidationRejectsUnsafeTuning(t *testing.T) {
	cases := []struct {
		name string
		mod  func(c *Config)
	}{
		{"chunk_too_big", func(c *Config) { c.ChunkSizeKB = 8192; c.GlobalBufferMB = 128 }},
		{"window_too_big", func(c *Config) { c.WindowMB = 512 }},
		{"window_smaller_than_workers", func(c *Config) { c.WindowMB = 2; c.ExitConcurrency = 8; c.ChunkSizeKB = 512 }},
		{"exit_concurrency_too_high", func(c *Config) { c.WindowMB = 64; c.ExitConcurrency = 9 }},
		{"global_buffer_too_small", func(c *Config) { c.GlobalBufferMB = 1 }},
		{"global_buffer_too_small_for_chunk", func(c *Config) { c.GlobalBufferMB = 2; c.ChunkSizeKB = 2048 }},
		{"global_buffer_too_high", func(c *Config) { c.GlobalBufferMB = 256 }},
		{"max_sessions_zero", func(c *Config) { c.MaxActiveSessions = -1 }},
		{"max_sessions_too_high", func(c *Config) { c.MaxActiveSessions = 99 }},
		{"hedge_too_high", func(c *Config) { c.HedgeDelayMS = 60000 }},
		{"chunk_timeout_too_high", func(c *Config) { c.ChunkTimeoutSec = 900 }},
		{"probe_timeout_too_high", func(c *Config) { c.ProbeTimeoutSec = 900 }},
		{"max_mappings_too_high", func(c *Config) { c.MaxMappings = 100000 }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := validCfg()
			tc.mod(c)
			if err := c.Finalize(); err == nil {
				t.Fatalf("expected validation error for %s, got nil", tc.name)
			}
		})
	}
}

func TestConfigRejectsInsecureOrigin(t *testing.T) {
	c := validCfg()
	c.Origin = "http://emby.example.com"
	if err := c.Finalize(); err == nil || !strings.Contains(err.Error(), "https") {
		t.Fatalf("http origin accepted: %v", err)
	}
}

func TestOldConfigWithoutNewFieldsLoadsWithDefaults(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "config.json")
	old := `{
  "listen": "192.168.3.1:8098",
  "origin": "https://emby.example.com",
  "api_exit": "127.0.0.1:10901",
  "exits": [{"name":"A","socks":"127.0.0.1:10901"},{"name":"B","socks":"127.0.0.1:10902"}],
  "media_hosts": ["media.example.com"],
  "aggregate": true,
  "chunk_size_kb": 512,
  "window_mb": 8,
  "exit_concurrency": 4,
  "chunk_timeout_sec": 45,
  "probe_timeout_sec": 25,
  "mapping_ttl_sec": 10800,
  "max_mappings": 512,
  "log_level": "info"
}`
	if err := os.WriteFile(p, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	c, err := Load(p)
	if err != nil {
		t.Fatalf("legacy config failed to load: %v", err)
	}
	if c.ChunkSizeKB != 512 || c.ExitConcurrency != 4 {
		t.Fatalf("legacy tuning not preserved: chunk=%d conc=%d", c.ChunkSizeKB, c.ExitConcurrency)
	}
	if c.GlobalBufferMB != 12 || c.MaxActiveSessions != 2 {
		t.Fatalf("new fields not defaulted for legacy config: %d/%d", c.GlobalBufferMB, c.MaxActiveSessions)
	}
	if c.WindowBytes() < int64(c.ExitConcurrency)*2*c.ChunkSize() {
		t.Fatalf("legacy 512KiB/8MiB/4 workers should satisfy window check")
	}
	if c.Mode != "legacy" {
		t.Fatalf("old config without mode must stay legacy, got %q", c.Mode)
	}
	if c.TargetMode != "balanced" || c.FallbackBitrateMbps != 80 || c.StartWindowMS != 2500 || c.UpgradeWaitMS != 3500 || c.RecoveryObserveMS != 18000 || c.CooldownMS != 20000 {
		t.Fatalf("adaptive defaults not applied: %+v", c)
	}
}

func TestLowMemoryRouterSuggestedProfileValid(t *testing.T) {
	c := validCfg()
	c.ChunkSizeKB = 512
	c.WindowMB = 8
	c.GlobalBufferMB = 12
	c.MaxActiveSessions = 2
	c.ExitConcurrency = 4
	if err := c.Finalize(); err != nil {
		t.Fatalf("low-memory profile rejected: %v", err)
	}
}

func TestEntityValidationMode(t *testing.T) {
	c := validCfg()
	if err := c.Finalize(); err != nil {
		t.Fatalf("default finalize: %v", err)
	}
	if c.EntityValidation != "strict" {
		t.Fatalf("default entity_validation = %q want strict", c.EntityValidation)
	}
	c = validCfg()
	c.EntityValidation = "SAMPLED"
	if err := c.Finalize(); err != nil || c.EntityValidation != "sampled" {
		t.Fatalf("sampled mode rejected/normalized wrong: err=%v mode=%q", err, c.EntityValidation)
	}
	c = validCfg()
	c.EntityValidation = "loose"
	if err := c.Finalize(); err == nil {
		t.Fatalf("invalid entity_validation accepted")
	}
}

func TestMediaHostMatchesSubdomains(t *testing.T) {
	c := validCfg()
	c.MediaHosts = []string{"cdn.example.org", "media.example.com", ".", ""}
	cases := []struct {
		host string
		want bool
	}{
		{"cdn.example.org", true},
		{"strm.cdn.example.org", true},
		{"a.b.cdn.example.org", true},
		{"STRM.CDN.EXAMPLE.ORG.", true},
		{"notcdn.example.org", false},
		{"cdn.example.org.evil.com", false},
		{"login.example.org", false},
		{"", false},
	}
	for _, tc := range cases {
		if got := c.IsMediaHost(tc.host); got != tc.want {
			t.Errorf("IsMediaHost(%q) = %v, want %v", tc.host, got, tc.want)
		}
	}
	c.MediaRedirectHosts = []string{"cdn.example.net"}
	if !c.IsMediaRedirectHost("edge.cdn.example.net") {
		t.Errorf("IsMediaRedirectHost should cover subdomains of redirect hosts")
	}
	if !c.IsMediaRedirectHost("strm.cdn.example.org") {
		t.Errorf("IsMediaRedirectHost should include media hosts and their subdomains")
	}
	if c.IsMediaRedirectHost("evilcdn.example.net") {
		t.Errorf("IsMediaRedirectHost accepted lookalike host")
	}
}
