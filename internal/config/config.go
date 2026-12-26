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

	Aggregate       bool `json:"aggregate"`
	ChunkSizeKB     int  `json:"chunk_size_kb"`
	WindowMB        int  `json:"window_mb"`
	ExitConcurrency int  `json:"exit_concurrency"`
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

	// GlobalBufferMB is the shared in-flight media buffer budget across all
	// aggregation sessions. It is an application-level budget, not a hard RSS cap.
	GlobalBufferMB int `json:"global_buffer_mb"`
	// MaxActiveSessions limits concurrent aggregation requests.
	MaxActiveSessions int `json:"max_active_sessions"`
	// EntityValidation controls how media entity identity across exits is
	// confirmed before aggregation:
	//   "strict"  (default) requires a matching strong ETag, otherwise a safe
	//             single-exit pass-through is used;
	//   "sampled" additionally allows origins without ETag/Last-Modified after
	//             comparing prefix/middle/suffix SHA-256 samples on every exit.
	// Sampled mode cannot detect an entity change mid-stream if the origin
	// provides no ETag/Last-Modified; its limitation is documented in README.
	EntityValidation string `json:"entity_validation,omitempty"`

	// TLSInsecureSkipVerify is for local automated tests only. Never enable in production.
	TLSInsecureSkipVerify bool `json:"tls_insecure_skip_verify,omitempty"`

	// Derived fields
	OriginURL *url.URL `json:"-"`
}

func Default() *Config {
	return &Config{
		Listen:            "127.0.0.1:8098",
		Aggregate:         true,
		ChunkSizeKB:       1024,
		WindowMB:          8,
		ExitConcurrency:   1,
		ChunkTimeoutSec:   45,
		ProbeTimeoutSec:   25,
		MappingTTLSec:     10800,
		MaxMappings:       512,
		LogLevel:          "info",
		GlobalBufferMB:    12,
		MaxActiveSessions: 2,
		EntityValidation:  "strict",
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
	c.EntityValidation = strings.ToLower(strings.TrimSpace(c.EntityValidation))
	if c.EntityValidation == "" {
		c.EntityValidation = "strict"
	}
	if c.EntityValidation != "strict" && c.EntityValidation != "sampled" {
		return fmt.Errorf("entity_validation must be \"strict\" or \"sampled\"")
	}
	// Validate explicit tuning limits instead of silently creating a configuration
	// the router cannot afford. Zero values (old configs without the field) fall
	// back to resource-safe defaults above.
	if c.ChunkSizeKB < 64 || c.ChunkSizeKB > 4096 {
		return fmt.Errorf("chunk_size_kb must be between 64 and 4096")
	}
	if c.WindowMB < 2 || c.WindowMB > 64 {
		return fmt.Errorf("window_mb must be between 2 and 64")
	}
	if c.ExitConcurrency < 1 || c.ExitConcurrency > 8 {
		return fmt.Errorf("exit_concurrency must be between 1 and 8")
	}
	if c.GlobalBufferMB < 2 || c.GlobalBufferMB > 128 {
		return fmt.Errorf("global_buffer_mb must be between 2 and 128")
	}
	if c.MaxActiveSessions < 1 || c.MaxActiveSessions > 16 {
		return fmt.Errorf("max_active_sessions must be between 1 and 16")
	}
	if c.HedgeDelayMS < 0 || c.HedgeDelayMS > 10000 {
		return fmt.Errorf("hedge_delay_ms must be between 0 and 10000")
	}
	if c.ChunkTimeoutSec < 5 || c.ChunkTimeoutSec > 300 {
		return fmt.Errorf("chunk_timeout_sec must be between 5 and 300")
	}
	if c.ProbeTimeoutSec < 5 || c.ProbeTimeoutSec > 120 {
		return fmt.Errorf("probe_timeout_sec must be between 5 and 120")
	}
	if c.MaxMappings < 16 || c.MaxMappings > 8192 {
		return fmt.Errorf("max_mappings must be between 16 and 8192")
	}
	// A window must at least fit all workers' in-flight chunks; refuse
	// combinations that would force unbounded buffers or guarantee starvation.
	if int64(c.WindowMB)*1024*1024 < int64(c.ExitConcurrency)*2*c.ChunkSize() {
		return fmt.Errorf("window_mb is too small for exit_concurrency and chunk_size_kb")
	}
	if int64(c.GlobalBufferMB)*1024*1024 < int64(c.ChunkSizeKB)*1024*2 {
		return fmt.Errorf("global_buffer_mb must hold at least two chunks")
	}
	return nil
}

func (c *Config) ChunkSize() int64            { return int64(c.ChunkSizeKB) * 1024 }
func (c *Config) WindowBytes() int64          { return int64(c.WindowMB) * 1024 * 1024 }
func (c *Config) GlobalBufferBytes() int64    { return int64(c.GlobalBufferMB) * 1024 * 1024 }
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
