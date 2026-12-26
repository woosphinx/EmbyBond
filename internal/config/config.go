package config

import (
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"strings"
	"time"
)

// ExitConfig describes one fixed upstream exit (a dedicated SOCKS5 listener bound
// to a single Reality node, e.g. via a separate Xray instance).
type ExitConfig struct {
	Name  string `json:"name"`
	Socks string `json:"socks"`
}

type Config struct {
	Listen     string       `json:"listen"`
	Origin     string       `json:"origin"`
	APIExit    string       `json:"api_exit"`
	Exits      []ExitConfig `json:"exits"`
	MediaHosts []string     `json:"media_hosts"`
	// MediaRedirectHosts optionally lists additional hosts that an allowed media
	// endpoint may redirect to (strict allowlist, never wildcard).
	MediaRedirectHosts []string `json:"media_redirect_hosts,omitempty"`

	Aggregate       bool   `json:"aggregate"`
	ChunkSizeKB     int    `json:"chunk_size_kb"`
	WindowMB        int    `json:"window_mb"`
	ExitConcurrency int    `json:"exit_concurrency"`
	// HedgeDelayMS enables speculative cross-exit hedging for a slow chunk:
	// if a chunk attempt has not completed after this many milliseconds, a
	// second attempt starts on another healthy exit and the first success wins.
	// 0 disables hedging.
	HedgeDelayMS    int    `json:"hedge_delay_ms,omitempty"`
	ChunkTimeoutSec int    `json:"chunk_timeout_sec"`
	ProbeTimeoutSec int    `json:"probe_timeout_sec"`
	MappingTTLSec   int    `json:"mapping_ttl_sec"`
	MaxMappings     int    `json:"max_mappings"`
	LogLevel        string `json:"log_level"`

	// TLSInsecureSkipVerify is for local automated tests only. Never enable in production.
	TLSInsecureSkipVerify bool `json:"tls_insecure_skip_verify,omitempty"`

	// Derived fields
	OriginURL *url.URL `json:"-"`
}

func Default() *Config {
	return &Config{
		Listen:          "127.0.0.1:8098",
		Aggregate:       true,
		ChunkSizeKB:     1024,
		WindowMB:        8,
		ExitConcurrency: 1,
		ChunkTimeoutSec: 45,
		ProbeTimeoutSec: 25,
		MappingTTLSec:   10800,
		MaxMappings:     512,
		LogLevel:        "info",
	}
}

func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	c := Default()
	if err := json.Unmarshal(b, c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	if err := c.Finalize(); err != nil {
		return nil, err
	}
	return c, nil
}

func (c *Config) Finalize() error {
	if strings.TrimSpace(c.Listen) == "" {
		c.Listen = "127.0.0.1:8098"
	}
	if strings.TrimSpace(c.Origin) == "" {
		return fmt.Errorf("origin is required")
	}
	u, err := url.Parse(c.Origin)
	if err != nil || u.Scheme != "https" || u.Host == "" {
		return fmt.Errorf("origin must be an https URL")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	c.OriginURL = u
	if len(c.Exits) == 0 {
		return fmt.Errorf("at least one exit is required")
	}
	for i := range c.Exits {
		c.Exits[i].Name = strings.TrimSpace(c.Exits[i].Name)
		c.Exits[i].Socks = strings.TrimSpace(c.Exits[i].Socks)
		if c.Exits[i].Name == "" {
			c.Exits[i].Name = fmt.Sprintf("E%d", i+1)
		}
		if c.Exits[i].Socks == "" {
			return fmt.Errorf("exit %q has no socks address", c.Exits[i].Name)
		}
	}
	if strings.TrimSpace(c.APIExit) == "" {
		c.APIExit = c.Exits[0].Socks
	}
	if len(c.MediaHosts) == 0 {
		return fmt.Errorf("media_hosts is required")
	}
	for i := range c.MediaHosts {
		c.MediaHosts[i] = strings.ToLower(strings.TrimSpace(c.MediaHosts[i]))
	}
	if c.ChunkSizeKB < 64 {
		c.ChunkSizeKB = 1024
	}
	if c.WindowMB < 2 {
		c.WindowMB = 8
	}
	if c.ExitConcurrency < 1 {
		c.ExitConcurrency = 1
	}
	if c.HedgeDelayMS < 0 {
		c.HedgeDelayMS = 0
	}
	if c.ChunkTimeoutSec < 5 {
		c.ChunkTimeoutSec = 45
	}
	if c.ProbeTimeoutSec < 5 {
		c.ProbeTimeoutSec = 25
	}
	if c.MappingTTLSec < 60 {
		c.MappingTTLSec = 10800
	}
	if c.MaxMappings < 16 {
		c.MaxMappings = 512
	}
	if c.LogLevel == "" {
		c.LogLevel = "info"
	}
	return nil
}

func (c *Config) ChunkSize() int64      { return int64(c.ChunkSizeKB) * 1024 }
func (c *Config) WindowBytes() int64    { return int64(c.WindowMB) * 1024 * 1024 }
func (c *Config) ChunkTimeout() time.Duration { return time.Duration(c.ChunkTimeoutSec) * time.Second }
func (c *Config) HedgeDelay() time.Duration   { return time.Duration(c.HedgeDelayMS) * time.Millisecond }
func (c *Config) ProbeTimeout() time.Duration { return time.Duration(c.ProbeTimeoutSec) * time.Second }
func (c *Config) MappingTTL() time.Duration   { return time.Duration(c.MappingTTLSec) * time.Second }

// IsMediaHost reports whether host is explicitly allowed as an external media origin.
func (c *Config) IsMediaHost(host string) bool {
	host = strings.ToLower(host)
	for _, h := range c.MediaHosts {
		if h == host {
			return true
		}
	}
	return false
}

// IsMediaRedirectHost reports whether host may be the target of a redirect from an allowed media host.
func (c *Config) IsMediaRedirectHost(host string) bool {
	host = strings.ToLower(host)
	if c.IsMediaHost(host) {
		return true
	}
	for _, h := range c.MediaRedirectHosts {
		if strings.ToLower(strings.TrimSpace(h)) == host {
			return true
		}
	}
	return false
}
