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

type exitMeta struct {
	Engine string `json:"engine"`
	NodeA  string `json:"node_a"`
	NodeB  string `json:"node_b"`
	NameA  string `json:"name_a,omitempty"`
	NameB  string `json:"name_b,omitempty"`
	SocksA string `json:"socks_a"`
	SocksB string `json:"socks_b"`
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
	EntityValidation string `json:"entity_validation"`
	EmbyURL          string `json:"emby_url"`
}

type ExitsState struct {
	Engine string   `json:"engine"`
	NodeA  string   `json:"node_a"`
	NodeB  string   `json:"node_b"`
	NameA  string   `json:"name_a"`
	NameB  string   `json:"name_b"`
	Socks  []string `json:"socks"`
}

type ServiceState struct {
	Proxy bool `json:"proxy"`
	Exits bool `json:"exits"`
	Admin bool `json:"admin"`
}

type LatestSession struct {
	Mode                string  `json:"mode"`
	Status              string  `json:"status"`
	DeliveredMbps       float64 `json:"delivered_mbps"`
	DeliveredBytes      int64   `json:"delivered_bytes"`
	ChunksOK            int     `json:"chunks_ok"`
	ChunksFailed        int     `json:"chunks_failed"`
	Retries             int     `json:"retries"`
	OverlapMS           int64   `json:"overlap_ms"`
	OverlapRatio        float64 `json:"overlap_ratio"`
	ExitABytes          int64   `json:"exit_a_bytes"`
	ExitBBytes          int64   `json:"exit_b_bytes"`
	ExitAUpstream       int64   `json:"exit_a_upstream_bytes"`
	ExitBUpstream       int64   `json:"exit_b_upstream_bytes"`
	UpstreamBytes       int64   `json:"upstream_bytes"`
	RedundantBytes      int64   `json:"redundant_bytes"`
	HedgeBytes          int64   `json:"hedge_bytes"`
	ErrorBytes          int64   `json:"error_bytes"`
	ConfiguredAggregate bool    `json:"configured_aggregate"`
	ActualAggregate     bool    `json:"actual_aggregate"`
	DualExitDelivered   bool    `json:"dual_exit_delivered"`
	ParallelDelivered   bool    `json:"parallel_delivered"`
	TTFBMS              int64   `json:"ttfb_ms"`
}

type State struct {
	Version       string         `json:"version"`
	Now           string         `json:"now"`
	LANIP         string         `json:"lan_ip"`
	AdminListen   string         `json:"admin_listen"`
	AdminURL      string         `json:"admin_url"`
	Proxy         ProxyState     `json:"proxy"`
	Exits         ExitsState     `json:"exits"`
	Nodes         []NodeView     `json:"nodes"`
	Unsupported   int            `json:"unsupported_nodes"`
	SuggestedPort int            `json:"suggested_port"`
	Services      ServiceState   `json:"services"`
	LatestSession *LatestSession `json:"latest_session,omitempty"`
	Errors        []string       `json:"errors,omitempty"`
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
	}
	cfg, err := config.Load(a.d.ConfigPath)
	if err != nil {
		st.Errors = append(st.Errors, "读取代理配置失败："+err.Error())
	} else {
		host, port := splitListen(cfg.Listen, a.d.LANIP)
		originPath := ""
		if cfg.OriginURL != nil {
			originPath = cfg.OriginURL.Path
		}
		st.Proxy = ProxyState{
			Listen: cfg.Listen, Host: host, Port: port,
			Origin: cfg.Origin, Path: originPath, MediaHosts: append([]string{}, cfg.MediaHosts...),
			Aggregate:        cfg.Aggregate,
			EntityValidation: cfg.EntityValidation,
			EmbyURL:          fmt.Sprintf("http://%s:%d", a.d.LANIP, port),
		}
		if len(cfg.Exits) >= 2 {
			st.Exits.Socks = []string{cfg.Exits[0].Socks, cfg.Exits[1].Socks}
		}
	}
	meta := a.readMeta()
	st.Exits.Engine = meta.Engine
	st.Exits.NodeA = meta.NodeA
	st.Exits.NodeB = meta.NodeB
	st.Exits.NameA = meta.NameA
	st.Exits.NameB = meta.NameB
	if len(st.Exits.Socks) == 0 {
		st.Exits.Socks = []string{meta.SocksA, meta.SocksB}
	}

	if nodes, err := a.nodes(); err != nil {
		st.Errors = append(st.Errors, err.Error())
	} else {
		for _, n := range nodes {
			if n.ID == meta.NodeA && n.Name != "" {
				st.Exits.NameA = n.Name
			}
			if n.ID == meta.NodeB && n.Name != "" {
				st.Exits.NameB = n.Name
			}
			if !n.Supported {
				st.Unsupported++
				continue
			}
			st.Nodes = append(st.Nodes, NodeView{
				ID: n.ID, Name: n.Name, Family: n.Family, Protocol: n.Protocol,
				Engine: n.Engine, Supported: true,
			})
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
	st.Services.Exits = portReachable("127.0.0.1", 10901) && portReachable("127.0.0.1", 10902)
	st.Services.Admin = true
	if st.Proxy.Port > 0 {
		st.LatestSession = a.fetchLatestSession(st.Proxy.Host, st.Proxy.Port)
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

func (a *Admin) fetchLatestSession(host string, port int) *LatestSession {
	u := fmt.Sprintf("http://%s:%d/__embybond/status", hostDial(host), port)
	c := &http.Client{Timeout: 900 * time.Millisecond}
	resp, err := c.Get(u)
	if err != nil {
		return nil
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return nil
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		return nil
	}
	var raw struct {
		RecentSessions []struct {
			Mode                string  `json:"mode"`
			Status              string  `json:"status"`
			DeliveredMbps       float64 `json:"delivered_mbps"`
			DeliveredBytes      int64   `json:"delivered_bytes"`
			ChunksOK            int     `json:"chunks_ok"`
			ChunksFailed        int     `json:"chunks_failed"`
			Retries             int     `json:"retries"`
			OverlapMS           int64   `json:"overlap_ms"`
			OverlapRatio        float64 `json:"overlap_ratio"`
			UpstreamBytes       int64   `json:"upstream_bytes"`
			RedundantBytes      int64   `json:"redundant_bytes"`
			HedgeBytes          int64   `json:"hedge_bytes"`
			ErrorBytes          int64   `json:"error_bytes"`
			ConfiguredAggregate bool    `json:"configured_aggregate"`
			ActualAggregate     bool    `json:"actual_aggregate"`
			DualExitDelivered   bool    `json:"dual_exit_delivered"`
			ParallelDelivered   bool    `json:"parallel_delivered"`
			TTFBMS              int64   `json:"ttfb_ms"`
			Exits               map[string]struct {
				DeliveredBytes int64 `json:"delivered_bytes"`
				UpstreamBytes  int64 `json:"upstream_bytes"`
			} `json:"exits"`
		} `json:"recent_sessions"`
	}
	if json.Unmarshal(b, &raw) != nil || len(raw.RecentSessions) == 0 {
		return nil
	}
	last := raw.RecentSessions[len(raw.RecentSessions)-1]
	ls := &LatestSession{
		Mode: last.Mode, Status: last.Status, DeliveredMbps: last.DeliveredMbps,
		DeliveredBytes: last.DeliveredBytes, ChunksOK: last.ChunksOK,
		ChunksFailed: last.ChunksFailed, Retries: last.Retries, OverlapMS: last.OverlapMS,
		OverlapRatio: last.OverlapRatio, UpstreamBytes: last.UpstreamBytes,
		RedundantBytes: last.RedundantBytes, HedgeBytes: last.HedgeBytes, ErrorBytes: last.ErrorBytes,
		ConfiguredAggregate: last.ConfiguredAggregate, ActualAggregate: last.ActualAggregate,
		DualExitDelivered: last.DualExitDelivered, ParallelDelivered: last.ParallelDelivered, TTFBMS: last.TTFBMS,
	}
	if v, ok := last.Exits["A"]; ok {
		ls.ExitABytes = v.DeliveredBytes
		ls.ExitAUpstream = v.UpstreamBytes
	}
	if v, ok := last.Exits["B"]; ok {
		ls.ExitBBytes = v.DeliveredBytes
		ls.ExitBUpstream = v.UpstreamBytes
	}
	return ls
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
