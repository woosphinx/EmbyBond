// Package admin implements the local EmbyBond web management page and the
// PassWall-node based dual-exit configuration/test workflow.
package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"embybond/internal/config"
	"embybond/internal/passwall"
	"embybond/internal/version"
)

var Version = version.Version

const (
	defaultConfigPath    = "/etc/embybond/config.json"
	defaultExitMetaPath  = "/etc/embybond/exit-meta.json"
	defaultExitEngine    = "/etc/embybond/exit-engine"
	defaultXrayPath      = "/etc/embybond/xray-split.json"
	defaultSingboxPath   = "/etc/embybond/singbox-split.json"
	defaultAdminListen   = "127.0.0.1:8099"
	defaultAdminAuthPath = "/etc/embybond/admin-auth.json"
)

// Deps groups the filesystem and command hooks so the admin server can be
// tested on a workstation without touching OpenWrt.
type Deps struct {
	ConfigPath        string
	ExitMetaPath      string
	ExitEnginePath    string
	XrayConfigPath    string
	SingboxConfigPath string
	AdminListen       string
	AdminAuthPath     string
	LANIP             string
	TempDir           string

	UCIOutput   func() ([]byte, error)
	RunCommand  func(name string, args ...string) error
	Output      func(name string, args ...string) ([]byte, error)
	CheckConfig func(engine string, cfg []byte) error
	ServicePath func(name string) string
	Now         func() time.Time
}

func DefaultDeps() Deps {
	d := Deps{
		ConfigPath:        defaultConfigPath,
		ExitMetaPath:      defaultExitMetaPath,
		ExitEnginePath:    defaultExitEngine,
		XrayConfigPath:    defaultXrayPath,
		SingboxConfigPath: defaultSingboxPath,
		AdminListen:       defaultAdminListen,
		AdminAuthPath:     defaultAdminAuthPath,
		TempDir:           os.TempDir(),
	}
	d.UCIOutput = func() ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "uci", "show", "passwall").Output()
	}
	d.RunCommand = func(name string, args ...string) error {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, name, args...).Run()
	}
	d.Output = func(name string, args ...string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, name, args...).Output()
	}
	d.ServicePath = func(name string) string { return "/etc/init.d/" + name }
	d.CheckConfig = func(engine string, cfg []byte) error {
		f, err := os.CreateTemp(d.TempDir, "embybond-check-*.json")
		if err != nil {
			return err
		}
		p := f.Name()
		defer os.Remove(p)
		if _, err := f.Write(cfg); err != nil {
			f.Close()
			return err
		}
		f.Close()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		var cmd *exec.Cmd
		switch engine {
		case "xray":
			if _, err := os.Stat("/usr/bin/xray"); err != nil {
				return fmt.Errorf("未找到 /usr/bin/xray")
			}
			cmd = exec.CommandContext(ctx, "/usr/bin/xray", "run", "-test", "-c", p)
		case "sing-box":
			if _, err := os.Stat("/usr/bin/sing-box"); err != nil {
				return fmt.Errorf("未找到 /usr/bin/sing-box")
			}
			cmd = exec.CommandContext(ctx, "/usr/bin/sing-box", "check", "-c", p)
		default:
			return fmt.Errorf("未知引擎 %q", engine)
		}
		cmd.Env = append(os.Environ(), "HOME=/tmp")
		out, err := cmd.CombinedOutput()
		if err != nil {
			return fmt.Errorf("%s 配置校验失败：%s", engine, tailText(string(out), 240))
		}
		return nil
	}
	d.LANIP = detectLANIP(d)
	d.Now = time.Now
	return d
}

func detectLANIP(d Deps) string {
	if d.Output != nil {
		if out, err := d.Output("uci", "-q", "get", "network.lan.ipaddr"); err == nil {
			ip := strings.TrimSpace(string(out))
			if i := strings.IndexByte(ip, '/'); i > 0 {
				ip = ip[:i]
			}
			if net.ParseIP(ip) != nil {
				return ip
			}
		}
	}
	if c, err := config.Load(d.ConfigPath); err == nil {
		host, _, err := net.SplitHostPort(c.Listen)
		if err == nil && host != "" && host != "0.0.0.0" && host != "::" {
			return host
		}
	}
	return "127.0.0.1"
}

func New(d Deps) *Admin {
	if d.ConfigPath == "" {
		d.ConfigPath = defaultConfigPath
	}
	if d.ExitMetaPath == "" {
		d.ExitMetaPath = defaultExitMetaPath
	}
	if d.ExitEnginePath == "" {
		d.ExitEnginePath = defaultExitEngine
	}
	if d.XrayConfigPath == "" {
		d.XrayConfigPath = defaultXrayPath
	}
	if d.SingboxConfigPath == "" {
		d.SingboxConfigPath = defaultSingboxPath
	}
	if d.AdminListen == "" {
		d.AdminListen = defaultAdminListen
	}
	if d.AdminAuthPath == "" {
		d.AdminAuthPath = defaultAdminAuthPath
	}
	if d.TempDir == "" {
		d.TempDir = os.TempDir()
	}
	if d.Now == nil {
		d.Now = time.Now
	}
	if d.ServicePath == nil {
		d.ServicePath = func(name string) string { return "/etc/init.d/" + name }
	}
	a := &Admin{d: d}
	if a.d.LANIP == "" {
		a.d.LANIP = detectLANIP(d)
	}
	return a
}

type Admin struct {
	d  Deps
	mu sync.Mutex

	authFileMu sync.Mutex // serializes auth file setup/reset writes
	authMu     sync.Mutex
	sessions   map[string]*adminSession
	loginFails map[string]*loginFailState
}

type exitMetaEntry struct {
	NodeID string `json:"node_id"`
	Name   string `json:"name,omitempty"`
	Socks  string `json:"socks"`
}

type exitMeta struct {
	Engine string `json:"engine"`
	// Legacy two-exit fields are still written for backward compatibility.
	NodeA  string `json:"node_a"`
	NodeB  string `json:"node_b"`
	NameA  string `json:"name_a,omitempty"`
	NameB  string `json:"name_b,omitempty"`
	SocksA string `json:"socks_a"`
	SocksB string `json:"socks_b"`
	// Exits is the ordered 1..4 priority pool (index 0 = P1).
	Exits []exitMetaEntry `json:"exits,omitempty"`
}

func (a *Admin) readMeta() exitMeta {
	var m exitMeta
	if b, err := os.ReadFile(a.d.ExitMetaPath); err == nil {
		_ = json.Unmarshal(b, &m)
	}
	if m.Engine == "" {
		if e, err := os.ReadFile(a.d.ExitEnginePath); err == nil {
			m.Engine = strings.TrimSpace(string(e))
		}
	}
	if m.Engine == "" {
		m.Engine = "xray"
	}
	if m.SocksA == "" {
		m.SocksA = "127.0.0.1:10901"
	}
	if m.SocksB == "" {
		m.SocksB = "127.0.0.1:10902"
	}
	if len(m.Exits) == 0 && (m.NodeA != "" || m.NodeB != "") {
		if m.NodeA != "" {
			m.Exits = append(m.Exits, exitMetaEntry{NodeID: m.NodeA, Name: m.NameA, Socks: m.SocksA})
		}
		if m.NodeB != "" {
			m.Exits = append(m.Exits, exitMetaEntry{NodeID: m.NodeB, Name: m.NameB, Socks: m.SocksB})
		}
	}
	return m
}

type NodeView struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Family    string `json:"family"`
	Protocol  string `json:"protocol"`
	Engine    string `json:"engine"`
	Supported bool   `json:"supported"`
	Reason    string `json:"reason,omitempty"`
}

type ProxyState struct {
	Listen     string   `json:"listen"`
	Host       string   `json:"host"`
	Port       int      `json:"port"`
	Origin     string   `json:"origin"`
	Path       string   `json:"path"`
	MediaHosts []string `json:"media_hosts"`
	Aggregate  bool     `json:"aggregate"`
	// EntityValidation is "strict" (default; needs strong ETag) or "sampled".
	EntityValidation    string  `json:"entity_validation"`
	EmbyURL             string  `json:"emby_url"`
	Mode                string  `json:"mode"`
	TargetMode          string  `json:"target_mode"`
	AllocationMode      string  `json:"allocation_mode"`
	SafetyFactor        float64 `json:"safety_factor"`
	MaxTargetMbps       float64 `json:"max_target_mbps"`
	FallbackBitrateMbps float64 `json:"fallback_bitrate_mbps"`
	FixedTargetMbps     float64 `json:"fixed_target_mbps"`
	StartWindowMS       int     `json:"start_window_ms"`
	UpgradeWaitMS       int     `json:"upgrade_wait_ms"`
	RecoveryObserveMS   int     `json:"recovery_observe_ms"`
	CooldownMS          int     `json:"cooldown_ms"`
}

type ExitSlotState struct {
	Priority int    `json:"priority"`
	NodeID   string `json:"node_id"`
	Name     string `json:"name"`
	Socks    string `json:"socks"`
	Enabled  bool   `json:"enabled"`
}

type ExitsState struct {
	Engine string   `json:"engine"`
	NodeA  string   `json:"node_a"`
	NodeB  string   `json:"node_b"`
	NameA  string   `json:"name_a"`
	NameB  string   `json:"name_b"`
	Socks  []string `json:"socks"`
	// Exits is the complete ordered pool including disabled slots.
	Exits []ExitSlotState `json:"exits"`
}

type ServiceState struct {
	Proxy bool `json:"proxy"`
	Exits bool `json:"exits"`
	Admin bool `json:"admin"`
}

// CacheFeedbackState is the admin-authenticated EBCache co-scheduling
// configuration exposed to the management panel. PairingKey is intentionally
// present only in this authenticated admin API so the operator can copy it to
// the TV; it is never exposed by /__embybond/status or logs.
type CacheFeedbackState struct {
	Enabled        bool     `json:"enabled"`
	LanHTTPCompat  bool     `json:"lan_http_compat"`
	PairingKey     string   `json:"pairing_key,omitempty"`
	Listen         string   `json:"listen,omitempty"`
	PairingAddress string   `json:"pairing_address"`
	AllowedCIDRs   []string `json:"allowed_cidrs,omitempty"`
}

type AdminAdaptiveExit struct {
	Name               string  `json:"name"`
	ID                 string  `json:"id,omitempty"`
	Priority           int     `json:"priority"`
	Active             bool    `json:"active"`
	State              string  `json:"state"`
	InFlight           int     `json:"in_flight"`
	GateMbps           float64 `json:"gate_mbps,omitempty"`
	GateState          string  `json:"gate_state,omitempty"`
	CapacityMbps       float64 `json:"capacity_mbps,omitempty"`
	CapacityConfidence float64 `json:"capacity_confidence,omitempty"`
	SessionBytes       int64   `json:"session_bytes,omitempty"`
	EffectiveMbps      float64 `json:"effective_mbps"`
	Reason             string  `json:"reason,omitempty"`
}

type AdminAdaptive struct {
	Mode                   string  `json:"mode"`
	TargetMbps             float64 `json:"target_mbps"`
	TargetSource           string  `json:"target_source"`
	TargetMandatory        bool    `json:"target_mandatory"`
	TargetStatus           string  `json:"target_status,omitempty"`
	BitrateMbps            float64 `json:"bitrate_mbps,omitempty"`
	BitrateSource          string  `json:"bitrate_source"`
	BitrateConfidence      float64 `json:"bitrate_confidence,omitempty"`
	BitrateConfidenceLevel string  `json:"bitrate_confidence_level,omitempty"`
	LearningSamples        int     `json:"learning_samples,omitempty"`
	LearningWindowSec      float64 `json:"learning_window_sec,omitempty"`
	LearningMediaSec       float64 `json:"learning_media_sec,omitempty"`
	LearningNote           string  `json:"learning_note,omitempty"`
	MediaSourceKind        string  `json:"media_source_kind,omitempty"`
	MediaSourceID          string  `json:"media_source_id,omitempty"`
	ItemID                 string  `json:"item_id,omitempty"`
	PlaybackRate           float64 `json:"playback_rate,omitempty"`
	RangeTotalBytes        int64   `json:"range_total_bytes,omitempty"`
	DurationSeconds        int64   `json:"duration_seconds,omitempty"`
	DurationSource         string  `json:"duration_source,omitempty"`
	ProgressAdvancing      bool    `json:"progress_advancing,omitempty"`
	// EffectiveMbps is the sum of measured per-exit upstream chunk throughput.
	EffectiveMbps float64 `json:"effective_mbps"`
	// DeliveredMbps is ordered delivery to the client over the recent 3s window.
	DeliveredMbps        float64 `json:"delivered_mbps"`
	DeliveredWindowSec   float64 `json:"delivered_window_sec,omitempty"`
	DeliveredAverageMbps float64 `json:"delivered_average_mbps,omitempty"`
	HeadWaitRatio        float64 `json:"head_wait_ratio,omitempty"`
	BackpressureRatio    float64 `json:"backpressure_ratio,omitempty"`
	BufferedBytes        int64   `json:"buffered_bytes,omitempty"`
	DemandState          string  `json:"demand_state"`
	SupplyState          string  `json:"supply_state,omitempty"`
	ProgressState        string  `json:"progress_state,omitempty"`
	UpgradeState         string  `json:"upgrade_state,omitempty"`
	StartupBurst         bool    `json:"startup_burst,omitempty"`
	ValidationExit       string  `json:"validation_exit,omitempty"`
	TargetMet            bool    `json:"target_met"`
	Backpressure         bool    `json:"backpressure"`
	LocalResourceLimited bool    `json:"local_resource_limited"`
	Reason               string  `json:"reason"`
	// Cache feedback v1 / desktop-aligned watermark diagnostics.
	TargetReason                   string              `json:"target_reason,omitempty"`
	CacheFeedbackValid             bool                `json:"cache_feedback_valid,omitempty"`
	CacheFeedbackNote              string              `json:"cache_feedback_note,omitempty"`
	CacheProtectionSec             float64             `json:"cache_protection_sec,omitempty"`
	CacheMultiplier                float64             `json:"cache_multiplier,omitempty"`
	CacheFull                      bool                `json:"cache_full,omitempty"`
	ConsumptionMbps                float64             `json:"consumption_mbps,omitempty"`
	CacheFeedbackSamples           int                 `json:"cache_feedback_samples,omitempty"`
	CacheFeedbackValidSamples      int                 `json:"cache_feedback_valid_samples,omitempty"`
	CacheProtectionAvgSec          float64             `json:"cache_protection_avg_sec,omitempty"`
	CacheProtectionMinSec          float64             `json:"cache_protection_min_sec,omitempty"`
	CacheFeedbackValidRatio        float64             `json:"cache_feedback_valid_ratio,omitempty"`
	CacheMultiplierChanges         int                 `json:"cache_multiplier_changes,omitempty"`
	CacheStarvationCount           int64               `json:"cache_starvation_count,omitempty"`
	CacheReconnectCount            int64               `json:"cache_reconnect_count,omitempty"`
	CacheForwardHighWatermarkBytes int64               `json:"cache_forward_high_watermark_bytes,omitempty"`
	CacheForwardLowWatermarkBytes  int64               `json:"cache_forward_low_watermark_bytes,omitempty"`
	CacheSessionID                 string              `json:"cache_session_id,omitempty"`
	CacheFeedbackSource            string              `json:"cache_feedback_source,omitempty"`
	CacheTier                      int                 `json:"cache_tier,omitempty"`
	CacheShiftKind                 string              `json:"cache_shift_kind,omitempty"`
	CacheShiftReason               string              `json:"cache_shift_reason,omitempty"`
	Exits                          []AdminAdaptiveExit `json:"exits"`
}

// AdminMediaCapture and AdminMediaDiagnostics mirror the credential-free
// capture counters exposed by the local proxy status endpoint.
type AdminMediaCapture struct {
	At           string `json:"at,omitempty"`
	Status       int    `json:"status,omitempty"`
	RawBytes     int    `json:"raw_bytes,omitempty"`
	Encoding     string `json:"encoding,omitempty"`
	DecodedBytes int    `json:"decoded_bytes,omitempty"`
	Parsed       int    `json:"parsed_sources,omitempty"`
	HadBitrate   bool   `json:"had_bitrate,omitempty"`
	HadSize      bool   `json:"had_size,omitempty"`
	HadDuration  bool   `json:"had_duration,omitempty"`
	Error        string `json:"error,omitempty"`
}

type AdminMediaDiagnostics struct {
	PlaybackInfoSeen       int64              `json:"playback_info_seen"`
	PlaybackInfoOK         int64              `json:"playback_info_ok"`
	PlaybackInfoCanceled   int64              `json:"playback_info_canceled"`
	PlaybackInfoError      int64              `json:"playback_info_error"`
	PlaybackInfoGzip       int64              `json:"playback_info_gzip"`
	PlaybackInfoParsed     int64              `json:"playback_info_parsed"`
	ItemInfoSeen           int64              `json:"item_info_seen"`
	ItemInfoOK             int64              `json:"item_info_ok"`
	ItemInfoGzip           int64              `json:"item_info_gzip"`
	ItemInfoParsed         int64              `json:"item_info_parsed"`
	ItemInfoError          int64              `json:"item_info_error"`
	StoredProfiles         int                `json:"stored_profiles"`
	StoredPlaybackStates   int                `json:"stored_playback_states"`
	DurationLookupSeen     int64              `json:"duration_lookup_seen"`
	DurationLookupOK       int64              `json:"duration_lookup_ok"`
	DurationLookupFound    int64              `json:"duration_lookup_found"`
	DurationLookupError    int64              `json:"duration_lookup_error"`
	DurationContainerSeen  int64              `json:"duration_container_seen"`
	DurationContainerFound int64              `json:"duration_container_found"`
	DurationContainerError int64              `json:"duration_container_error"`
	LastLookup             string             `json:"last_lookup,omitempty"`
	LastPlaybackInfo       *AdminMediaCapture `json:"last_playback_info,omitempty"`
	LastItemInfo           *AdminMediaCapture `json:"last_item_info,omitempty"`
	LastDurationLookup     *AdminMediaCapture `json:"last_duration_lookup,omitempty"`
}

type TrafficExitRow struct {
	ID                      string  `json:"id"`
	Name                    string  `json:"name"`
	Session                 int64   `json:"session_bytes"`
	Today                   int64   `json:"today_bytes"`
	Month                   int64   `json:"month_bytes"`
	Lifetime                int64   `json:"lifetime_bytes"`
	Share                   float64 `json:"share"`
	EffectiveDeliveredBytes int64   `json:"effective_delivered_bytes,omitempty"`
	ProbeBytes              int64   `json:"probe_bytes,omitempty"`
	ValidationBytes         int64   `json:"validation_bytes,omitempty"`
	ContainerProbeBytes     int64   `json:"container_probe_bytes,omitempty"`
	FailedRetryBytes        int64   `json:"failed_retry_bytes,omitempty"`
	FailedAttempts          int64   `json:"failed_attempts,omitempty"`
	FailedRetries           int64   `json:"failed_retries,omitempty"`
	HedgeUnusedBytes        int64   `json:"hedge_unused_bytes,omitempty"`
	HedgeBytes              int64   `json:"hedge_bytes,omitempty"`
	RetryBytes              int64   `json:"retry_bytes,omitempty"`
	EmergencyBytes          int64   `json:"emergency_bytes,omitempty"`
	UpstreamReadBytes       int64   `json:"upstream_read_bytes,omitempty"`
}

type TrafficState struct {
	Since string           `json:"since"`
	Total int64            `json:"lifetime_total_bytes"`
	Exits []TrafficExitRow `json:"exits"`
	Note  string           `json:"note,omitempty"`
}

type LatestSession struct {
	Mode                string           `json:"mode"`
	Status              string           `json:"status"`
	DeliveredMbps       float64          `json:"delivered_mbps"`
	DeliveredBytes      int64            `json:"delivered_bytes"`
	ChunksOK            int              `json:"chunks_ok"`
	ChunksFailed        int              `json:"chunks_failed"`
	Retries             int              `json:"retries"`
	OverlapMS           int64            `json:"overlap_ms"`
	OverlapRatio        float64          `json:"overlap_ratio"`
	ExitABytes          int64            `json:"exit_a_bytes"`
	ExitBBytes          int64            `json:"exit_b_bytes"`
	ExitAUpstream       int64            `json:"exit_a_upstream_bytes"`
	ExitBUpstream       int64            `json:"exit_b_upstream_bytes"`
	UpstreamBytes       int64            `json:"upstream_bytes"`
	RedundantBytes      int64            `json:"redundant_bytes"`
	HedgeBytes          int64            `json:"hedge_bytes"`
	ErrorBytes          int64            `json:"error_bytes"`
	ConfiguredAggregate bool             `json:"configured_aggregate"`
	ActualAggregate     bool             `json:"actual_aggregate"`
	DualExitDelivered   bool             `json:"dual_exit_delivered"`
	ParallelDelivered   bool             `json:"parallel_delivered"`
	TTFBMS              int64            `json:"ttfb_ms"`
	Active              bool             `json:"active,omitempty"`
	Adaptive            *AdminAdaptive   `json:"adaptive,omitempty"`
	ExitDelivered       map[string]int64 `json:"exit_delivered_bytes,omitempty"`
}

type State struct {
	Version          string                 `json:"version"`
	Now              string                 `json:"now"`
	LANIP            string                 `json:"lan_ip"`
	AdminListen      string                 `json:"admin_listen"`
	AdminURL         string                 `json:"admin_url"`
	Proxy            ProxyState             `json:"proxy"`
	Exits            ExitsState             `json:"exits"`
	Nodes            []NodeView             `json:"nodes"`
	Unsupported      int                    `json:"unsupported_nodes"`
	SuggestedPort    int                    `json:"suggested_port"`
	Services         ServiceState           `json:"services"`
	CacheFeedback    CacheFeedbackState     `json:"cache_feedback"`
	LatestSession    *LatestSession         `json:"latest_session,omitempty"`
	ActiveSessions   []LatestSession        `json:"active_sessions,omitempty"`
	MediaDiagnostics *AdminMediaDiagnostics `json:"media_diagnostics,omitempty"`
	Traffic          TrafficState           `json:"traffic"`
	Errors           []string               `json:"errors,omitempty"`
}

func (a *Admin) nodes() ([]passwall.Node, error) {
	if a.d.UCIOutput == nil {
		return nil, fmt.Errorf("无法读取 PassWall 节点")
	}
	out, err := a.d.UCIOutput()
	if err != nil {
		return nil, fmt.Errorf("读取 PassWall 节点失败：%v", err)
	}
	return passwall.ParseShow(string(out)), nil
}

func (a *Admin) State() State {
	st := State{
		Version: Version, Now: a.d.Now().Format(time.RFC3339),
		LANIP: a.d.LANIP, AdminListen: a.d.AdminListen,
		AdminURL: "http://" + a.d.AdminListen,
		Nodes:    []NodeView{},
		Traffic:  TrafficState{Exits: []TrafficExitRow{}},
	}
	cfg, cfgErr := config.Load(a.d.ConfigPath)
	if cfgErr != nil {
		st.Errors = append(st.Errors, "读取代理配置失败："+cfgErr.Error())
	}
	if cfg != nil {
		host, port := splitListen(cfg.Listen, a.d.LANIP)
		originPath := ""
		if cfg.OriginURL != nil {
			originPath = cfg.OriginURL.Path
		}
		mode := cfg.Mode
		if mode == "" {
			mode = "legacy"
		}
		st.Proxy = ProxyState{
			Listen: cfg.Listen, Host: host, Port: port,
			Origin: cfg.Origin, Path: originPath, MediaHosts: append([]string{}, cfg.MediaHosts...),
			Aggregate:           cfg.Aggregate,
			EntityValidation:    cfg.EntityValidation,
			EmbyURL:             fmt.Sprintf("http://%s:%d", a.d.LANIP, port),
			Mode:                mode,
			TargetMode:          cfg.TargetMode,
			AllocationMode:      cfg.AllocationMode,
			SafetyFactor:        cfg.SafetyFactor,
			MaxTargetMbps:       cfg.MaxTargetMbps,
			FallbackBitrateMbps: cfg.FallbackBitrateMbps,
			FixedTargetMbps:     cfg.FixedTargetMbps,
			StartWindowMS:       cfg.StartWindowMS,
			UpgradeWaitMS:       cfg.UpgradeWaitMS,
			RecoveryObserveMS:   cfg.RecoveryObserveMS,
			CooldownMS:          cfg.CooldownMS,
		}
		st.CacheFeedback = CacheFeedbackState{
			Enabled:        cfg.CacheFeedbackServerEnabled,
			LanHTTPCompat:  cfg.CacheFeedbackLanHTTPCompat,
			PairingKey:     cfg.CacheFeedbackPairingKey,
			Listen:         cfg.CacheFeedbackListen,
			PairingAddress: fmt.Sprintf("http://%s:%d", a.d.LANIP, port),
			AllowedCIDRs:   append([]string{}, cfg.CacheFeedbackAllowedCIDRs...),
		}
	}
	meta := a.readMeta()
	st.Exits.Engine = meta.Engine
	st.Exits.Exits = []ExitSlotState{}
	if cfg != nil && len(cfg.Exits) > 0 {
		for i, ex := range cfg.Exits {
			name := ex.Name
			nodeID := ex.ID
			if i < len(meta.Exits) {
				if nodeID == "" {
					nodeID = meta.Exits[i].NodeID
				}
				if meta.Exits[i].Name != "" {
					name = meta.Exits[i].Name
				}
				if nodeID == meta.Exits[i].NodeID && meta.Exits[i].Name != "" {
					name = meta.Exits[i].Name
				}
			}
			slot := ExitSlotState{Priority: i + 1, NodeID: nodeID, Name: name, Socks: ex.Socks, Enabled: !ex.Disabled}
			st.Exits.Exits = append(st.Exits.Exits, slot)
			if slot.Enabled {
				st.Exits.Socks = append(st.Exits.Socks, ex.Socks)
			}
		}
	} else {
		// Legacy meta without a readable config: expose the two stored exits.
		for i, me := range meta.Exits {
			st.Exits.Exits = append(st.Exits.Exits, ExitSlotState{Priority: i + 1, NodeID: me.NodeID, Name: me.Name, Socks: me.Socks, Enabled: true})
			st.Exits.Socks = append(st.Exits.Socks, me.Socks)
		}
	}
	if len(st.Exits.Exits) > 0 {
		st.Exits.NodeA, st.Exits.NameA = st.Exits.Exits[0].NodeID, st.Exits.Exits[0].Name
	}
	if len(st.Exits.Exits) > 1 {
		st.Exits.NodeB, st.Exits.NameB = st.Exits.Exits[1].NodeID, st.Exits.Exits[1].Name
	}
	if len(st.Exits.Socks) == 0 {
		for _, se := range st.Exits.Exits {
			if se.Enabled {
				st.Exits.Socks = append(st.Exits.Socks, se.Socks)
			}
		}
	}

	if nodes, err := a.nodes(); err != nil {
		st.Errors = append(st.Errors, err.Error())
	} else {
		nameByID := map[string]string{}
		for _, n := range nodes {
			nameByID[n.ID] = n.Name
			if !n.Supported {
				st.Unsupported++
				continue
			}
			st.Nodes = append(st.Nodes, NodeView{
				ID: n.ID, Name: n.Name, Family: n.Family, Protocol: n.Protocol,
				Engine: n.Engine, Supported: true,
			})
		}
		for i := range st.Exits.Exits {
			if nm := nameByID[st.Exits.Exits[i].NodeID]; nm != "" {
				st.Exits.Exits[i].Name = nm
			}
		}
		if len(st.Exits.Exits) > 0 {
			st.Exits.NameA = st.Exits.Exits[0].Name
		}
		if len(st.Exits.Exits) > 1 {
			st.Exits.NameB = st.Exits.Exits[1].Name
		}
		sort.SliceStable(st.Nodes, func(i, j int) bool {
			if st.Nodes[i].Family != st.Nodes[j].Family {
				return st.Nodes[i].Family < st.Nodes[j].Family
			}
			return st.Nodes[i].Name < st.Nodes[j].Name
		})
	}
	st.SuggestedPort = a.suggestPort(st.Proxy.Port)
	if st.Proxy.Port > 0 {
		st.Services.Proxy = portReachable(hostDial(st.Proxy.Host), st.Proxy.Port)
	}
	// Exits service is healthy when every enabled slot's dedicated listener is up.
	enabledSlots := 0
	allUp := true
	for _, se := range st.Exits.Exits {
		if !se.Enabled {
			continue
		}
		enabledSlots++
		_, portStr, err := net.SplitHostPort(se.Socks)
		if err != nil {
			allUp = false
			continue
		}
		p, _ := strconv.Atoi(portStr)
		if p <= 0 || !portReachable("127.0.0.1", p) {
			allUp = false
		}
	}
	st.Services.Exits = enabledSlots > 0 && allUp
	st.Services.Admin = true
	if st.Proxy.Port > 0 {
		st.LatestSession, st.ActiveSessions, st.MediaDiagnostics, st.Traffic = a.fetchStatus(st.Proxy.Host, st.Proxy.Port)
	}
	// Proxy counters are keyed by stable NodeID only; fill display names from
	// the configured exit slots (including disabled slots after restart).
	nameByID := map[string]string{}
	for _, slot := range st.Exits.Exits {
		if slot.NodeID != "" && slot.Name != "" {
			nameByID[slot.NodeID] = slot.Name
		}
	}
	for i := range st.Traffic.Exits {
		if st.Traffic.Exits[i].Name == "" {
			if n, ok := nameByID[st.Traffic.Exits[i].ID]; ok {
				st.Traffic.Exits[i].Name = n
			} else if st.Traffic.Exits[i].ID == "" {
				st.Traffic.Exits[i].Name = "未知节点"
			}
		}
	}
	return st
}

func hostDial(h string) string {
	if h == "" || h == "0.0.0.0" || h == "::" {
		return "127.0.0.1"
	}
	return h
}

func splitListen(listen, lanIP string) (string, int) {
	h, p, err := net.SplitHostPort(listen)
	if err != nil {
		return lanIP, 0
	}
	port, _ := strconv.Atoi(p)
	if h == "" || h == "0.0.0.0" || h == "::" {
		h = lanIP
	}
	return h, port
}

func portReachable(host string, port int) bool {
	if port <= 0 {
		return false
	}
	c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 350*time.Millisecond)
	if err != nil {
		return false
	}
	c.Close()
	return true
}

func isPortFree(port int) bool {
	if port < 1024 || port > 65535 {
		return false
	}
	l, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return false
	}
	l.Close()
	return true
}

func (a *Admin) adminPort() int {
	_, p, err := net.SplitHostPort(a.d.AdminListen)
	if err != nil {
		return 8099
	}
	n, _ := strconv.Atoi(p)
	return n
}

func (a *Admin) suggestPort(current int) int {
	adminP := a.adminPort()
	for p := 8098; p <= 8199; p++ {
		if p == adminP || p == current {
			continue
		}
		if isPortFree(p) {
			return p
		}
	}
	for p := 8200; p <= 8999; p++ {
		if p == adminP || p == current {
			continue
		}
		if isPortFree(p) {
			return p
		}
	}
	return 0
}

func (a *Admin) checkPort(port int, current int) (bool, string) {
	if port < 1024 || port > 65535 {
		return false, "端口需在 1024–65535 之间"
	}
	if port == a.adminPort() {
		return false, "该端口被管理页面占用"
	}
	if port == current {
		return true, "当前正在使用该端口"
	}
	if !isPortFree(port) {
		return false, "该端口已被其他程序占用"
	}
	return true, "端口可用"
}

type statusSessionRaw struct {
	ID                  string         `json:"id"`
	Mode                string         `json:"mode"`
	Status              string         `json:"status"`
	Active              bool           `json:"active"`
	DeliveredMbps       float64        `json:"delivered_mbps"`
	DeliveredBytes      int64          `json:"delivered_bytes"`
	ChunksOK            int            `json:"chunks_ok"`
	ChunksFailed        int            `json:"chunks_failed"`
	Retries             int            `json:"retries"`
	OverlapMS           int64          `json:"overlap_ms"`
	OverlapRatio        float64        `json:"overlap_ratio"`
	UpstreamBytes       int64          `json:"upstream_bytes"`
	RedundantBytes      int64          `json:"redundant_bytes"`
	HedgeBytes          int64          `json:"hedge_bytes"`
	ErrorBytes          int64          `json:"error_bytes"`
	ConfiguredAggregate bool           `json:"configured_aggregate"`
	ActualAggregate     bool           `json:"actual_aggregate"`
	DualExitDelivered   bool           `json:"dual_exit_delivered"`
	ParallelDelivered   bool           `json:"parallel_delivered"`
	TTFBMS              int64          `json:"ttfb_ms"`
	Adaptive            *AdminAdaptive `json:"adaptive"`
	Exits               map[string]struct {
		DeliveredBytes int64 `json:"delivered_bytes"`
		UpstreamBytes  int64 `json:"upstream_bytes"`
	} `json:"exits"`
}

func (a *Admin) fetchStatus(host string, port int) (*LatestSession, []LatestSession, *AdminMediaDiagnostics, TrafficState) {
	traffic := TrafficState{Exits: []TrafficExitRow{}}
	u := fmt.Sprintf("http://%s:%d/__embybond/status", hostDial(host), port)
	c := &http.Client{Timeout: 900 * time.Millisecond}
	resp, err := c.Get(u)
	if err != nil {
		return nil, nil, nil, traffic
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil, nil, nil, traffic
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil, nil, nil, traffic
	}
	var raw struct {
		ActiveSessions   []statusSessionRaw     `json:"active_sessions"`
		RecentSessions   []statusSessionRaw     `json:"recent_sessions"`
		MediaDiagnostics *AdminMediaDiagnostics `json:"media_diagnostics"`
		Traffic          struct {
			Since string           `json:"since"`
			Total int64            `json:"lifetime_total_bytes"`
			Note  string           `json:"reset_note"`
			Exits []TrafficExitRow `json:"exits"`
		} `json:"traffic"`
	}
	if json.Unmarshal(b, &raw) != nil {
		return nil, nil, nil, traffic
	}
	if raw.Traffic.Exits != nil {
		traffic.Exits = raw.Traffic.Exits
	}
	traffic.Since = raw.Traffic.Since
	traffic.Total = raw.Traffic.Total
	traffic.Note = raw.Traffic.Note
	active := make([]LatestSession, 0, len(raw.ActiveSessions))
	for i := range raw.ActiveSessions {
		active = append(active, convertStatusSession(&raw.ActiveSessions[i]))
	}
	var last *statusSessionRaw
	if len(raw.ActiveSessions) > 0 {
		last = &raw.ActiveSessions[len(raw.ActiveSessions)-1]
	} else if len(raw.RecentSessions) > 0 {
		last = &raw.RecentSessions[len(raw.RecentSessions)-1]
	}
	if last == nil {
		return nil, active, raw.MediaDiagnostics, traffic
	}
	ls := convertStatusSession(last)
	return &ls, active, raw.MediaDiagnostics, traffic
}

func convertStatusSession(last *statusSessionRaw) LatestSession {
	ls := LatestSession{
		Mode: last.Mode, Status: last.Status, Active: last.Active,
		DeliveredMbps: last.DeliveredMbps, DeliveredBytes: last.DeliveredBytes,
		ChunksOK: last.ChunksOK, ChunksFailed: last.ChunksFailed, Retries: last.Retries,
		OverlapMS: last.OverlapMS, OverlapRatio: last.OverlapRatio,
		UpstreamBytes: last.UpstreamBytes, RedundantBytes: last.RedundantBytes,
		HedgeBytes: last.HedgeBytes, ErrorBytes: last.ErrorBytes,
		ConfiguredAggregate: last.ConfiguredAggregate, ActualAggregate: last.ActualAggregate,
		DualExitDelivered: last.DualExitDelivered, ParallelDelivered: last.ParallelDelivered,
		TTFBMS: last.TTFBMS, Adaptive: last.Adaptive, ExitDelivered: map[string]int64{},
	}
	for name, v := range last.Exits {
		ls.ExitDelivered[name] = v.DeliveredBytes
		if name == "A" {
			ls.ExitABytes, ls.ExitAUpstream = v.DeliveredBytes, v.UpstreamBytes
		}
		if name == "B" {
			ls.ExitBBytes, ls.ExitBUpstream = v.DeliveredBytes, v.UpstreamBytes
		}
	}
	return ls
}

// ResetTraffic forwards a reset request to the local-only proxy stats endpoint.
func (a *Admin) ResetTraffic(node, scope string) (TrafficState, error) {
	cfg, err := config.Load(a.d.ConfigPath)
	if err != nil {
		return TrafficState{Exits: []TrafficExitRow{}}, err
	}
	host, port := splitListen(cfg.Listen, a.d.LANIP)
	if port <= 0 {
		return TrafficState{Exits: []TrafficExitRow{}}, fmt.Errorf("代理监听端口无效")
	}
	if scope == "" {
		scope = "session"
	}
	if node == "" {
		node = "*"
	}
	body, _ := json.Marshal(map[string]string{"node": node, "scope": scope})
	u := fmt.Sprintf("http://%s:%d/__embybond/stats/reset", hostDial(host), port)
	req, err := http.NewRequest(http.MethodPost, u, strings.NewReader(string(body)))
	if err != nil {
		return TrafficState{Exits: []TrafficExitRow{}}, err
	}
	req.Header.Set("Content-Type", "application/json")
	c := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Do(req)
	if err != nil {
		return TrafficState{Exits: []TrafficExitRow{}}, fmt.Errorf("代理统计服务不可达，请确认 EmbyBond 正在运行")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return TrafficState{Exits: []TrafficExitRow{}}, fmt.Errorf("统计重置失败（HTTP %d）", resp.StatusCode)
	}
	var ts struct {
		Since string           `json:"since"`
		Total int64            `json:"lifetime_total_bytes"`
		Note  string           `json:"reset_note"`
		Exits []TrafficExitRow `json:"exits"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&ts) != nil {
		return TrafficState{Exits: []TrafficExitRow{}}, fmt.Errorf("统计响应格式异常")
	}
	return TrafficState{Since: ts.Since, Total: ts.Total, Note: ts.Note, Exits: ts.Exits}, nil
}

// normalizeOrigin accepts a host/port/path separator form and returns an https origin.
func normalizeOrigin(host string, port int, path string) (string, error) {
	host = strings.TrimSpace(host)
	if host == "" {
		return "", fmt.Errorf("请填写 Emby 服务器地址")
	}
	scheme := "https"
	if strings.Contains(host, "://") {
		u, err := url.Parse(host)
		if err != nil {
			return "", fmt.Errorf("Emby 服务器地址格式不正确")
		}
		if u.Scheme != "https" {
			return "", fmt.Errorf("仅支持 HTTPS 的 Emby 服务器地址")
		}
		scheme = u.Scheme
		if u.Port() != "" && port == 0 {
			p, _ := strconv.Atoi(u.Port())
			port = p
		}
		if u.Path != "" && u.Path != "/" && strings.TrimSpace(path) == "" {
			path = u.Path
		}
		host = u.Hostname()
	} else {
		host = strings.TrimSpace(host)
		if i := strings.IndexByte(host, '/'); i >= 0 {
			if strings.TrimSpace(path) == "" {
				path = host[i:]
			}
			host = host[:i]
		}
		if h, p, err := net.SplitHostPort(host); err == nil {
			host = h
			if port == 0 {
				port, _ = strconv.Atoi(p)
			}
		} else if strings.Count(host, ":") == 1 {
			// hostname:port without brackets
			parts := strings.SplitN(host, ":", 2)
			if pn, err := strconv.Atoi(parts[1]); err == nil {
				host = parts[0]
				if port == 0 {
					port = pn
				}
			}
		}
		_ = scheme
	}
	host = strings.TrimSpace(host)
	if host == "" || strings.ContainsAny(host, " \t\r\n/\\") {
		return "", fmt.Errorf("Emby 服务器地址格式不正确")
	}
	if port == 0 {
		port = 443
	}
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("Emby 服务器端口无效")
	}
	path = strings.TrimSpace(path)
	if path != "" && !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	path = strings.TrimRight(path, "/")
	if strings.ContainsAny(path, " \t\r\n?#") {
		return "", fmt.Errorf("Emby 服务器路径格式不正确")
	}
	origin := "https://" + host
	if port != 443 {
		origin += ":" + strconv.Itoa(port)
	}
	origin += path
	u, err := url.Parse(origin)
	if err != nil || u.Host == "" || u.Scheme != "https" {
		return "", fmt.Errorf("Emby 服务器地址格式不正确")
	}
	return strings.TrimRight(origin, "/"), nil
}

func cleanMediaHosts(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, v := range in {
		for _, part := range strings.FieldsFunc(v, func(r rune) bool {
			return r == ',' || r == '\n' || r == '\r' || r == ' ' || r == '，'
		}) {
			h := strings.ToLower(strings.TrimSpace(part))
			if h == "" {
				continue
			}
			if i := strings.IndexByte(h, ':'); i > 0 && !strings.Contains(h, "]") {
				// strip accidental scheme or port
				if strings.HasPrefix(h, "http") {
					continue
				}
			}
			if strings.Contains(h, "://") {
				continue
			}
			if h == "" || len(h) > 253 || strings.ContainsAny(h, "/\\ ") {
				continue
			}
			if !seen[h] {
				seen[h] = true
				out = append(out, h)
			}
		}
	}
	return out
}

func writeFileAtomic(path string, data []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".embybond-*.tmp")
	if err != nil {
		return err
	}
	tmp := f.Name()
	defer os.Remove(tmp)
	if err := f.Chmod(mode); err != nil {
		f.Close()
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		return err
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func tailText(s string, max int) string {
	return safeTail(s, max)
}
