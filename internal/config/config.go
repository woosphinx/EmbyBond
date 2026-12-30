package config

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"strings"
	"time"
)

// ExitConfig describes one fixed upstream exit (a dedicated SOCKS5 listener bound
// to a single Reality node, e.g. via a separate Xray instance).
type ExitConfig struct {
	// ID is the stable, credential-free identity of the user's PassWall node.
	// It is used for per-node long-term traffic accounting; Name is display only.
	ID       string `json:"id,omitempty"`
	Name     string `json:"name"`
	Socks    string `json:"socks"`
	Disabled bool   `json:"disabled,omitempty"`
	// Priority is derived from array order by Finalize (1..4) and is never
	// persisted as an independent user-editable value.
	Priority int `json:"-"`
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

	// Mode controls the aggregation scheduler:
	//   "smart"  - bitrate-aware, user-priority-driven adaptive bonding;
	//   "fixed"  - priority bonding against a fixed target Mbps;
	//   "legacy" - historical static round-robin over all enabled exits.
	// A missing value (old config) means legacy, so upgrades never silently change behavior.
	Mode string `json:"mode,omitempty"`

	// TargetMode selects the smart target multiplier: moderate (1.2),
	// balanced (1.5), fast (2.0) or custom (SafetyFactor).
	TargetMode string `json:"target_mode,omitempty"`
	// AllocationMode controls how the target bandwidth is shared among the
	// currently active exits:
	//   "supplement" (default) - P1 is unlimited; every lower active line is
	//                            capped only to the remaining gap after higher
	//                            priority lines' measured throughput;
	//   "balanced"             - the target is split equally among active lines.
	AllocationMode      string  `json:"allocation_mode,omitempty"`
	SafetyFactor        float64 `json:"safety_factor,omitempty"`
	MaxTargetMbps       float64 `json:"max_target_mbps,omitempty"`
	FallbackBitrateMbps float64 `json:"fallback_bitrate_mbps,omitempty"`
	// FixedTargetMbps is used by mode=fixed.
	FixedTargetMbps float64 `json:"fixed_target_mbps,omitempty"`
	// Adaptive timing controls are advanced settings (milliseconds).
	StartWindowMS     int `json:"start_window_ms,omitempty"`
	UpgradeWaitMS     int `json:"upgrade_wait_ms,omitempty"`
	RecoveryObserveMS int `json:"recovery_observe_ms,omitempty"`
	CooldownMS        int `json:"cooldown_ms,omitempty"`
	// StatsFile optionally enables low-frequency atomic persistence of per-node
	// traffic totals. Empty disables disk persistence.
	StatsFile string `json:"stats_file,omitempty"`
	// PlaybackHistoryFile optionally enables the bounded (20 records, <=2 MiB)
	// sanitized playback diagnostic summary file. Empty disables persistence.
	PlaybackHistoryFile string `json:"playback_history_file,omitempty"`
	// CacheFeedbackURL points to EBCache's lightweight loopback feedback endpoint
	// (/__ebcache/feedback). Empty disables cache-aware dynamic target (for
	// example aggregate-only mode, which never depends on EBCache).
	CacheFeedbackURL        string `json:"cache_feedback_url,omitempty"`
	CacheFeedbackIntervalMS int    `json:"cache_feedback_interval_ms,omitempty"`

	// Cross-device Cache Feedback Protocol v1 (v0.6.0). Disabled by default.
	// This server is independent of the loopback feedback poller above and is
	// intended for an Android TV EBCache instance sending authenticated HTTPS
	// feedback. Never expose the local control/status endpoints through it.
	CacheFeedbackServerEnabled     bool     `json:"cache_feedback_server_enabled,omitempty"`
	CacheFeedbackLanHTTPCompat     bool     `json:"cache_feedback_lan_http_compat,omitempty"`
	CacheFeedbackListen            string   `json:"cache_feedback_listen,omitempty"`
	CacheFeedbackPairingKey        string   `json:"cache_feedback_pairing_key,omitempty"`
	CacheFeedbackTLSCertFile       string   `json:"cache_feedback_tls_cert_file,omitempty"`
	CacheFeedbackTLSKeyFile        string   `json:"cache_feedback_tls_key_file,omitempty"`
	CacheFeedbackAllowedCIDRs      []string `json:"cache_feedback_allowed_cidrs,omitempty"`
	CacheFeedbackMaxBodyBytes      int64    `json:"cache_feedback_max_body_bytes,omitempty"`
	CacheFeedbackRateLimitPerSec   int      `json:"cache_feedback_rate_limit_per_sec,omitempty"`
	CacheFeedbackMaxActiveSessions int      `json:"cache_feedback_max_active_sessions,omitempty"`

	// TLSInsecureSkipVerify is for local automated tests only. Never enable in production.
	TLSInsecureSkipVerify bool `json:"tls_insecure_skip_verify,omitempty"`

	// Derived fields
	OriginURL *url.URL `json:"-"`
}

func Default() *Config {
	return &Config{
		Listen:              "127.0.0.1:8098",
		Aggregate:           true,
		ChunkSizeKB:         1024,
		WindowMB:            8,
		ExitConcurrency:     1,
		ChunkTimeoutSec:     45,
		ProbeTimeoutSec:     25,
		MappingTTLSec:       10800,
		MaxMappings:         512,
		LogLevel:            "info",
		GlobalBufferMB:      12,
		MaxActiveSessions:   2,
		EntityValidation:    "strict",
		Mode:                "legacy",
		TargetMode:          "balanced",
		AllocationMode:      "supplement",
		FallbackBitrateMbps: 80,
		StartWindowMS:       2500,
		UpgradeWaitMS:       3500,
		RecoveryObserveMS:   18000,
		CooldownMS:          20000,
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
	if len(c.Exits) > 4 {
		return fmt.Errorf("at most 4 exits are supported")
	}
	seenName := map[string]bool{}
	for i := range c.Exits {
		c.Exits[i].Priority = i + 1
		c.Exits[i].ID = strings.TrimSpace(c.Exits[i].ID)
		c.Exits[i].Name = strings.TrimSpace(c.Exits[i].Name)
		c.Exits[i].Socks = strings.TrimSpace(c.Exits[i].Socks)
		if c.Exits[i].Name == "" {
			c.Exits[i].Name = fmt.Sprintf("E%d", i+1)
		}
		if seenName[c.Exits[i].Name] {
			return fmt.Errorf("duplicate exit name %q", c.Exits[i].Name)
		}
		seenName[c.Exits[i].Name] = true
		if c.Exits[i].ID == "" {
			c.Exits[i].ID = c.Exits[i].Name
		}
		if c.Exits[i].Socks == "" {
			return fmt.Errorf("exit %q has no socks address", c.Exits[i].Name)
		}
	}
	enabledCount := 0
	for _, ex := range c.Exits {
		if !ex.Disabled {
			enabledCount++
		}
	}
	if enabledCount == 0 {
		return fmt.Errorf("at least one exit must be enabled")
	}
	c.Mode = strings.ToLower(strings.TrimSpace(c.Mode))
	if c.Mode == "" {
		c.Mode = "legacy"
	}
	if c.Mode != "smart" && c.Mode != "fixed" && c.Mode != "legacy" {
		return fmt.Errorf("mode must be smart, fixed or legacy")
	}
	c.TargetMode = strings.ToLower(strings.TrimSpace(c.TargetMode))
	if c.TargetMode == "" {
		c.TargetMode = "balanced"
	}
	switch c.TargetMode {
	case "moderate", "balanced", "fast", "custom":
	default:
		return fmt.Errorf("target_mode must be moderate, balanced, fast or custom")
	}
	c.AllocationMode = strings.ToLower(strings.TrimSpace(c.AllocationMode))
	if c.AllocationMode == "" {
		c.AllocationMode = "supplement"
	}
	if c.AllocationMode != "supplement" && c.AllocationMode != "balanced" {
		return fmt.Errorf("allocation_mode must be supplement or balanced")
	}
	if c.FallbackBitrateMbps == 0 {
		c.FallbackBitrateMbps = 80
	}
	if c.FallbackBitrateMbps < 1 || c.FallbackBitrateMbps > 100000 {
		return fmt.Errorf("fallback_bitrate_mbps must be between 1 and 100000")
	}
	if c.MaxTargetMbps < 0 || c.MaxTargetMbps > 100000 {
		return fmt.Errorf("max_target_mbps must be between 0 and 100000")
	}
	if c.FixedTargetMbps < 0 || c.FixedTargetMbps > 100000 {
		return fmt.Errorf("fixed_target_mbps must be between 0 and 100000")
	}
	// Resolve the chosen preset to an explicit safety factor; custom mode keeps
	// the user's factor (defaulting to 1.5 if left empty).
	if c.SafetyFactor < 0 || c.SafetyFactor > 20 {
		return fmt.Errorf("safety_factor must be between 0 and 20")
	}
	if c.SafetyFactor == 0 {
		switch c.TargetMode {
		case "moderate":
			c.SafetyFactor = 1.2
		case "fast":
			c.SafetyFactor = 2.0
		default:
			c.SafetyFactor = 1.5
		}
	}
	if c.StartWindowMS == 0 {
		c.StartWindowMS = 2500
	}
	if c.UpgradeWaitMS == 0 {
		c.UpgradeWaitMS = 3500
	}
	if c.RecoveryObserveMS == 0 {
		c.RecoveryObserveMS = 18000
	}
	if c.CooldownMS == 0 {
		c.CooldownMS = 20000
	}
	if c.StartWindowMS < 1000 || c.StartWindowMS > 30000 ||
		c.UpgradeWaitMS < 1000 || c.UpgradeWaitMS > 60000 ||
		c.RecoveryObserveMS < 10000 || c.RecoveryObserveMS > 120000 ||
		c.CooldownMS < 1000 || c.CooldownMS > 120000 {
		return fmt.Errorf("adaptive timing is out of range")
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
	if strings.TrimSpace(c.CacheFeedbackURL) != "" {
		fu, ferr := url.Parse(strings.TrimSpace(c.CacheFeedbackURL))
		host := ""
		if ferr == nil {
			host = strings.ToLower(fu.Hostname())
		}
		if ferr != nil || fu.Scheme != "http" || (host != "127.0.0.1" && host != "localhost" && host != "::1") {
			return fmt.Errorf("cache_feedback_url must be a loopback http URL")
		}
	}
	if c.CacheFeedbackIntervalMS == 0 {
		c.CacheFeedbackIntervalMS = 1000
	}
	if c.CacheFeedbackIntervalMS < 200 || c.CacheFeedbackIntervalMS > 10000 {
		return fmt.Errorf("cache_feedback_interval_ms must be between 200 and 10000")
	}
	// Cross-device protocol v1 server defaults and validation. All resource
	// limits are bounded so a misconfigured LAN endpoint cannot exhaust router
	// memory or block media transport.
	c.CacheFeedbackListen = strings.TrimSpace(c.CacheFeedbackListen)
	c.CacheFeedbackPairingKey = strings.TrimSpace(c.CacheFeedbackPairingKey)
	c.CacheFeedbackTLSCertFile = strings.TrimSpace(c.CacheFeedbackTLSCertFile)
	c.CacheFeedbackTLSKeyFile = strings.TrimSpace(c.CacheFeedbackTLSKeyFile)
	if c.CacheFeedbackMaxBodyBytes == 0 {
		c.CacheFeedbackMaxBodyBytes = 16 << 10
	}
	if c.CacheFeedbackRateLimitPerSec == 0 {
		c.CacheFeedbackRateLimitPerSec = 10
	}
	if c.CacheFeedbackMaxActiveSessions == 0 {
		c.CacheFeedbackMaxActiveSessions = 8
	}
	if c.CacheFeedbackMaxBodyBytes < 1024 || c.CacheFeedbackMaxBodyBytes > 128<<10 {
		return fmt.Errorf("cache_feedback_max_body_bytes must be between 1024 and 131072")
	}
	if c.CacheFeedbackRateLimitPerSec < 1 || c.CacheFeedbackRateLimitPerSec > 100 {
		return fmt.Errorf("cache_feedback_rate_limit_per_sec must be between 1 and 100")
	}
	if c.CacheFeedbackMaxActiveSessions < 1 || c.CacheFeedbackMaxActiveSessions > 64 {
		return fmt.Errorf("cache_feedback_max_active_sessions must be between 1 and 64")
	}
	cleanCIDRs := make([]string, 0, len(c.CacheFeedbackAllowedCIDRs))
	for _, raw := range c.CacheFeedbackAllowedCIDRs {
		s := strings.TrimSpace(raw)
		if s == "" {
			continue
		}
		if _, _, err := net.ParseCIDR(s); err != nil {
			return fmt.Errorf("cache_feedback_allowed_cidrs contains invalid CIDR %q", s)
		}
		cleanCIDRs = append(cleanCIDRs, s)
	}
	c.CacheFeedbackAllowedCIDRs = cleanCIDRs
	if c.CacheFeedbackLanHTTPCompat && !c.CacheFeedbackServerEnabled {
		return fmt.Errorf("cache_feedback_lan_http_compat requires cache_feedback_server_enabled")
	}
	if c.CacheFeedbackServerEnabled {
		if c.CacheFeedbackListen == "" {
			c.CacheFeedbackListen = "0.0.0.0:8443"
		}
		_, port, err := net.SplitHostPort(c.CacheFeedbackListen)
		if err != nil || port == "" {
			return fmt.Errorf("cache_feedback_listen must be a host:port address")
		}
		if p, perr := net.LookupPort("tcp", port); perr != nil || p < 1 || p > 65535 {
			return fmt.Errorf("cache_feedback_listen has invalid port")
		}
		if c.CacheFeedbackListen == strings.TrimSpace(c.Listen) {
			return fmt.Errorf("cache_feedback_listen must be separate from the main listen address")
		}
		if len(c.CacheFeedbackPairingKey) < 32 {
			return fmt.Errorf("cache_feedback_server_enabled requires cache_feedback_pairing_key with at least 32 characters")
		}
		if (c.CacheFeedbackTLSCertFile == "") != (c.CacheFeedbackTLSKeyFile == "") {
			return fmt.Errorf("cache_feedback_tls_cert_file and cache_feedback_tls_key_file must be configured together")
		}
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
func (c *Config) StartWindow() time.Duration {
	return time.Duration(c.StartWindowMS) * time.Millisecond
}
func (c *Config) UpgradeWait() time.Duration {
	return time.Duration(c.UpgradeWaitMS) * time.Millisecond
}
func (c *Config) RecoveryObserve() time.Duration {
	return time.Duration(c.RecoveryObserveMS) * time.Millisecond
}
func (c *Config) Cooldown() time.Duration { return time.Duration(c.CooldownMS) * time.Millisecond }

// EnabledExits returns configured exits in user priority order (P1..P4).
func (c *Config) EnabledExits() []ExitConfig {
	out := make([]ExitConfig, 0, len(c.Exits))
	for _, ex := range c.Exits {
		if !ex.Disabled {
			out = append(out, ex)
		}
	}
	return out
}

// IsMediaHost reports whether host is explicitly allowed as an external media origin.
// A whitelist entry also covers its subdomains: entering example.com allows
// strm.example.com (common for Emby redirect/CDN hosts) while still rejecting
// unrelated or lookalike domains.
func (c *Config) IsMediaHost(host string) bool {
	return hostMatchesAny(host, c.MediaHosts)
}

// IsMediaRedirectHost reports whether host may be the target of a redirect from an allowed media host.
func (c *Config) IsMediaRedirectHost(host string) bool {
	if c.IsMediaHost(host) {
		return true
	}
	return hostMatchesAny(host, c.MediaRedirectHosts)
}

func hostMatchesAny(host string, patterns []string) bool {
	host = strings.TrimSuffix(strings.ToLower(strings.TrimSpace(host)), ".")
	if host == "" {
		return false
	}
	for _, raw := range patterns {
		h := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(raw)), ".")
		if h == "" {
			continue
		}
		if host == h || strings.HasSuffix(host, "."+h) {
			return true
		}
	}
	return false
}
