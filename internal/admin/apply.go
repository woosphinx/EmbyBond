package admin

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"embybond/internal/config"
	"embybond/internal/passwall"
)

type ExitChoice struct {
	NodeID  string `json:"node_id"`
	Enabled *bool  `json:"enabled,omitempty"`
}

type ApplyRequest struct {
	ListenPort          int          `json:"listen_port"`
	Port                int          `json:"port"` // alias accepted from older UI builds
	ServerHost          string       `json:"server_host"`
	ServerPort          int          `json:"server_port"`
	ServerPath          string       `json:"server_path"`
	Origin              string       `json:"origin"`
	NodeA               string       `json:"node_a"`
	NodeB               string       `json:"node_b"`
	Exits               []ExitChoice `json:"exits"`
	MediaHosts          []string     `json:"media_hosts"`
	Aggregate           *bool        `json:"aggregate"`
	Mode                string       `json:"mode,omitempty"`
	TargetMode          string       `json:"target_mode,omitempty"`
	AllocationMode      string       `json:"allocation_mode,omitempty"`
	SafetyFactor        *float64     `json:"safety_factor,omitempty"`
	MaxTargetMbps       *float64     `json:"max_target_mbps,omitempty"`
	FallbackBitrateMbps *float64     `json:"fallback_bitrate_mbps,omitempty"`
	FixedTargetMbps     *float64     `json:"fixed_target_mbps,omitempty"`
	StartWindowMS       *int         `json:"start_window_ms,omitempty"`
	UpgradeWaitMS       *int         `json:"upgrade_wait_ms,omitempty"`
	RecoveryObserveMS   *int         `json:"recovery_observe_ms,omitempty"`
	CooldownMS          *int         `json:"cooldown_ms,omitempty"`
	EntityValidation    string       `json:"entity_validation,omitempty"`
	GlobalBufferMB      int          `json:"global_buffer_mb,omitempty"`
	MaxActiveSessions   int          `json:"max_active_sessions,omitempty"`
	HedgeDelayMS        *int         `json:"hedge_delay_ms,omitempty"`

	// EBCache co-scheduling (Cache Feedback Protocol v1). Pointer fields keep
	// older API callers from accidentally changing existing feedback settings.
	CacheFeedbackEnabled       *bool    `json:"cache_feedback_server_enabled,omitempty"`
	CacheFeedbackLanHTTPCompat *bool    `json:"cache_feedback_lan_http_compat,omitempty"`
	CacheFeedbackPairingKey    *string  `json:"cache_feedback_pairing_key,omitempty"`
	CacheFeedbackListen        string   `json:"cache_feedback_listen,omitempty"`
	CacheFeedbackAllowedCIDRs  []string `json:"cache_feedback_allowed_cidrs,omitempty"`
}

type ApplyResult struct {
	OK    bool     `json:"ok"`
	Busy  bool     `json:"busy,omitempty"`
	Error string   `json:"error,omitempty"`
	Steps []string `json:"steps,omitempty"`
	State *State   `json:"state,omitempty"`
}

type fileBackup struct {
	path    string
	data    []byte
	existed bool
	mode    os.FileMode
}

func (a *Admin) backupFiles(paths ...string) ([]fileBackup, error) {
	var out []fileBackup
	for _, p := range paths {
		b := fileBackup{path: p, mode: 0600}
		if st, err := os.Stat(p); err == nil {
			b.mode = st.Mode().Perm()
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("读取 %s 状态失败：%v", filepath.Base(p), err)
		}
		data, err := os.ReadFile(p)
		if err == nil {
			b.data = data
			b.existed = true
		} else if !os.IsNotExist(err) {
			return nil, fmt.Errorf("备份 %s 失败：%v", filepath.Base(p), err)
		}
		out = append(out, b)
	}
	return out, nil
}

func (a *Admin) restoreFiles(bs []fileBackup) error {
	var errs []string
	for _, b := range bs {
		if b.existed {
			if err := writeFileAtomic(b.path, b.data, b.mode); err != nil {
				errs = append(errs, fmt.Sprintf("%s 恢复失败：%v", filepath.Base(b.path), err))
			}
		} else {
			if err := os.Remove(b.path); err != nil && !os.IsNotExist(err) {
				errs = append(errs, fmt.Sprintf("%s 清理失败：%v", filepath.Base(b.path), err))
			}
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("%s", strings.Join(errs, "；"))
	}
	return nil
}

func (a *Admin) serviceExists(name string) bool {
	p := a.d.ServicePath(name)
	_, err := os.Stat(p)
	return err == nil
}

func (a *Admin) runService(name, action string) error {
	if a.d.RunCommand == nil {
		return fmt.Errorf("无法执行服务命令")
	}
	p := a.d.ServicePath(name)
	if _, err := os.Stat(p); err != nil {
		return fmt.Errorf("服务 %s 未安装", name)
	}
	if err := a.d.RunCommand(p, action); err != nil {
		return fmt.Errorf("服务 %s %s 失败：%v", name, action, err)
	}
	return nil
}

func waitTCP(host string, port int, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		c, err := net.DialTimeout("tcp", net.JoinHostPort(host, strconv.Itoa(port)), 300*time.Millisecond)
		if err == nil {
			c.Close()
			return true
		}
		time.Sleep(200 * time.Millisecond)
	}
	return false
}

func (a *Admin) restartExits(engine string, ports []int) error {
	names := []string{}
	if a.serviceExists("embybond-exits") {
		names = []string{"embybond-exits"}
	} else {
		if engine == "xray" && a.serviceExists("embybond-xray") {
			names = []string{"embybond-xray"}
		} else if engine == "sing-box" && a.serviceExists("embybond-singbox") {
			names = []string{"embybond-singbox"}
		}
	}
	if len(names) == 0 {
		return fmt.Errorf("未找到专用线路服务，请重新安装 EmbyBond")
	}
	for _, n := range names {
		if err := a.runService(n, "restart"); err != nil {
			return err
		}
	}
	time.Sleep(400 * time.Millisecond)
	for _, p := range ports {
		if !waitTCP("127.0.0.1", p, 12*time.Second) {
			return fmt.Errorf("专用线路进程未在预期端口 %d 启动，请查看 logread -e embybond", p)
		}
	}
	return nil
}

func enabledPorts(cfg *config.Config) []int {
	var out []int
	for _, ex := range cfg.Exits {
		if ex.Disabled {
			continue
		}
		_, ps, err := net.SplitHostPort(ex.Socks)
		if err != nil {
			continue
		}
		if p, err := strconv.Atoi(ps); err == nil && p > 0 {
			out = append(out, p)
		}
	}
	if len(out) == 0 {
		return []int{10901}
	}
	return out
}

func (a *Admin) restartProxy(host string, port int) error {
	if err := a.runService("embybond", "restart"); err != nil {
		return err
	}
	time.Sleep(500 * time.Millisecond)
	if !waitTCP(hostDial(host), port, 12*time.Second) {
		return fmt.Errorf("EmbyBond 主服务未在端口 %d 启动，请查看 logread -e embybond", port)
	}
	// A listening socket alone is not proof of a working proxy: require the
	// local health endpoint to answer HTTP 200 with the expected body.
	c := &http.Client{Timeout: 1500 * time.Millisecond}
	resp, err := c.Get(fmt.Sprintf("http://%s:%d/__embybond/healthz", hostDial(host), port))
	if err != nil {
		return fmt.Errorf("EmbyBond 主服务健康检查失败：%v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 32))
	if resp.StatusCode != http.StatusOK || strings.TrimSpace(string(body)) != "ok" {
		return fmt.Errorf("EmbyBond 主服务健康检查异常：HTTP %d", resp.StatusCode)
	}
	return nil
}

func (a *Admin) Apply(req ApplyRequest) ApplyResult {
	if !a.mu.TryLock() {
		return ApplyResult{Busy: true, Error: "已有配置应用或线路测试正在执行，请稍后再试"}
	}
	defer a.mu.Unlock()
	return a.applyLocked(req)
}

func (a *Admin) applyLocked(req ApplyRequest) ApplyResult {
	res := ApplyResult{}
	addStep := func(s string) { res.Steps = append(res.Steps, s) }
	fail := func(err error) ApplyResult {
		res.OK = false
		res.Error = err.Error()
		return res
	}
	if req.ListenPort == 0 {
		req.ListenPort = req.Port
	}
	if req.ListenPort == 0 {
		return fail(fmt.Errorf("请填写 EmbyBond 监听端口"))
	}
	oldCfg, err := config.Load(a.d.ConfigPath)
	if err != nil {
		return fail(fmt.Errorf("读取现有配置失败：%v", err))
	}
	oldHost, oldPort := splitListen(oldCfg.Listen, a.d.LANIP)
	listenHost := oldHost
	if listenHost == "" {
		listenHost = a.d.LANIP
	}
	okPort, portMsg := a.checkPort(req.ListenPort, oldPort)
	if !okPort {
		return fail(fmt.Errorf("监听端口不可用：%s", portMsg))
	}
	addStep(fmt.Sprintf("监听端口 %d 检查通过", req.ListenPort))

	origin := ""
	if strings.TrimSpace(req.Origin) != "" && strings.TrimSpace(req.ServerHost) == "" {
		origin, err = normalizeOrigin(req.Origin, req.ServerPort, req.ServerPath)
	} else {
		origin, err = normalizeOrigin(req.ServerHost, req.ServerPort, req.ServerPath)
	}
	if err != nil {
		return fail(err)
	}
	mediaHosts := cleanMediaHosts(req.MediaHosts)
	if len(mediaHosts) == 0 {
		return fail(fmt.Errorf("请先填写或自动检测至少一个媒体域名"))
	}
	nodes, err := a.nodes()
	if err != nil {
		return fail(err)
	}
	choices := req.Exits
	if len(choices) == 0 {
		if req.NodeA != "" {
			choices = append(choices, ExitChoice{NodeID: req.NodeA})
		}
		if req.NodeB != "" {
			choices = append(choices, ExitChoice{NodeID: req.NodeB})
		}
	}
	if len(choices) < 1 || len(choices) > 4 {
		return fail(fmt.Errorf("请选择 1 到 4 条线路，并至少启用一条"))
	}
	seen := map[string]bool{}
	allMeta := make([]exitMetaEntry, 0, len(choices))
	cfgExits := make([]config.ExitConfig, 0, len(choices))
	var poolNodes []passwall.Node
	var poolPorts []int
	firstEnabledSocks := ""
	for i, ch := range choices {
		nodeID := strings.TrimSpace(ch.NodeID)
		if nodeID == "" {
			return fail(fmt.Errorf("第 %d 条线路未选择节点", i+1))
		}
		if seen[nodeID] {
			return fail(fmt.Errorf("不能重复选择同一个节点"))
		}
		seen[nodeID] = true
		n := passwall.Find(nodes, nodeID)
		if n == nil {
			return fail(fmt.Errorf("选择的 PassWall 节点不存在，请刷新页面"))
		}
		enabled := ch.Enabled == nil || *ch.Enabled
		if enabled && !n.Supported {
			return fail(fmt.Errorf("线路 P%d 节点不可用：%s", i+1, n.Reason))
		}
		if !enabled && !n.Supported && len(choices) > 1 {
			// Keep disabled unsupported entries out of the passwall pool;
			// they remain visible as disabled config slots.
		}
		port := 10901 + i
		socks := fmt.Sprintf("127.0.0.1:%d", port)
		allMeta = append(allMeta, exitMetaEntry{NodeID: n.ID, Name: n.Name, Socks: socks})
		cfgExits = append(cfgExits, config.ExitConfig{ID: n.ID, Name: n.Name, Socks: socks, Disabled: !enabled})
		if enabled {
			poolNodes = append(poolNodes, *n)
			poolPorts = append(poolPorts, port)
			if firstEnabledSocks == "" {
				firstEnabledSocks = socks
			}
		}
	}
	if len(poolNodes) == 0 {
		return fail(fmt.Errorf("至少需要启用一条线路"))
	}
	plan, err := passwall.BuildPool(poolNodes, poolPorts)
	if err != nil {
		return fail(err)
	}
	for i, se := range allMeta {
		state := "启用"
		if cfgExits[i].Disabled {
			state = "禁用"
		}
		addStep(fmt.Sprintf("线路 P%d：%s（%s，%s，端口 %d）", i+1, se.Name, poolNodeFamily(poolNodes, se.NodeID), state, 10901+i))
	}
	addStep(fmt.Sprintf("专用线路引擎：%s，共 %d 条启用线路", plan.Engine, len(poolNodes)))

	if a.d.CheckConfig != nil {
		if err := a.d.CheckConfig(plan.Engine, plan.Config); err != nil {
			return fail(err)
		}
		addStep("线路配置校验通过")
	}

	newCfg := *oldCfg
	newCfg.Listen = net.JoinHostPort(listenHost, strconv.Itoa(req.ListenPort))
	newCfg.Origin = origin
	newCfg.MediaHosts = mediaHosts
	if req.Aggregate != nil {
		newCfg.Aggregate = *req.Aggregate
	}
	if mode := strings.ToLower(strings.TrimSpace(req.Mode)); mode != "" {
		newCfg.Mode = mode
	} else if newCfg.Mode == "" {
		newCfg.Mode = "legacy"
	}
	if am := strings.ToLower(strings.TrimSpace(req.AllocationMode)); am != "" {
		newCfg.AllocationMode = am
	}
	if tm := strings.ToLower(strings.TrimSpace(req.TargetMode)); tm != "" {
		newCfg.TargetMode = tm
		if tm != "custom" {
			// Let Finalize resolve the chosen preset instead of keeping a stale
			// explicit factor from a previous custom setting.
			newCfg.SafetyFactor = 0
		} else if req.SafetyFactor != nil {
			newCfg.SafetyFactor = *req.SafetyFactor
		}
	} else if req.SafetyFactor != nil {
		newCfg.SafetyFactor = *req.SafetyFactor
	}
	if req.MaxTargetMbps != nil {
		newCfg.MaxTargetMbps = *req.MaxTargetMbps
	}
	if req.FallbackBitrateMbps != nil {
		newCfg.FallbackBitrateMbps = *req.FallbackBitrateMbps
	}
	if req.FixedTargetMbps != nil {
		newCfg.FixedTargetMbps = *req.FixedTargetMbps
	}
	if req.StartWindowMS != nil && *req.StartWindowMS > 0 {
		newCfg.StartWindowMS = *req.StartWindowMS
	}
	if req.UpgradeWaitMS != nil && *req.UpgradeWaitMS > 0 {
		newCfg.UpgradeWaitMS = *req.UpgradeWaitMS
	}
	if req.RecoveryObserveMS != nil && *req.RecoveryObserveMS > 0 {
		newCfg.RecoveryObserveMS = *req.RecoveryObserveMS
	}
	if req.CooldownMS != nil && *req.CooldownMS > 0 {
		newCfg.CooldownMS = *req.CooldownMS
	}
	if ev := strings.ToLower(strings.TrimSpace(req.EntityValidation)); ev != "" {
		if ev != "strict" && ev != "sampled" {
			return fail(fmt.Errorf("实体校验模式无效，只能是 strict 或 sampled"))
		}
		newCfg.EntityValidation = ev
	}
	if req.GlobalBufferMB > 0 {
		newCfg.GlobalBufferMB = req.GlobalBufferMB
	}
	if req.MaxActiveSessions > 0 {
		newCfg.MaxActiveSessions = req.MaxActiveSessions
	}
	if req.HedgeDelayMS != nil {
		newCfg.HedgeDelayMS = *req.HedgeDelayMS
	}
	if req.CacheFeedbackEnabled != nil {
		newCfg.CacheFeedbackServerEnabled = *req.CacheFeedbackEnabled
	}
	if req.CacheFeedbackLanHTTPCompat != nil {
		newCfg.CacheFeedbackLanHTTPCompat = *req.CacheFeedbackLanHTTPCompat
	}
	if !newCfg.CacheFeedbackServerEnabled {
		newCfg.CacheFeedbackLanHTTPCompat = false
	}
	if req.CacheFeedbackPairingKey != nil {
		if k := strings.TrimSpace(*req.CacheFeedbackPairingKey); k != "" {
			newCfg.CacheFeedbackPairingKey = k
		}
	}
	if s := strings.TrimSpace(req.CacheFeedbackListen); s != "" {
		newCfg.CacheFeedbackListen = s
	}
	if req.CacheFeedbackAllowedCIDRs != nil {
		newCfg.CacheFeedbackAllowedCIDRs = append([]string{}, req.CacheFeedbackAllowedCIDRs...)
	}
	if newCfg.CacheFeedbackServerEnabled && len(newCfg.CacheFeedbackPairingKey) < 32 {
		key, gerr := generateCachePairingKey()
		if gerr != nil {
			return fail(fmt.Errorf("生成 EBCache 配对码失败：%v", gerr))
		}
		newCfg.CacheFeedbackPairingKey = key
	}
	newCfg.Exits = cfgExits
	newCfg.APIExit = firstEnabledSocks
	if serverStats := "/var/lib/embybond/traffic-stats.json"; newCfg.StatsFile == "" {
		newCfg.StatsFile = serverStats
	}
	if err := newCfg.Finalize(); err != nil {
		return fail(fmt.Errorf("新配置无效：%v", err))
	}
	cfgBytes, err := json.MarshalIndent(&newCfg, "", "  ")
	if err != nil {
		return fail(err)
	}
	cfgBytes = append(cfgBytes, '\n')
	meta := exitMeta{Engine: plan.Engine, Exits: allMeta}
	if len(allMeta) > 0 {
		meta.NodeA, meta.NameA, meta.SocksA = allMeta[0].NodeID, allMeta[0].Name, allMeta[0].Socks
	}
	if len(allMeta) > 1 {
		meta.NodeB, meta.NameB, meta.SocksB = allMeta[1].NodeID, allMeta[1].Name, allMeta[1].Socks
	} else {
		meta.SocksB = "127.0.0.1:10902"
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	metaBytes = append(metaBytes, '\n')

	oldEngine := "xray"
	if b, rerr := os.ReadFile(a.d.ExitEnginePath); rerr == nil {
		if e := strings.TrimSpace(string(b)); e != "" {
			oldEngine = e
		}
	} else if !os.IsNotExist(rerr) {
		return fail(fmt.Errorf("读取旧线路引擎标记失败：%v", rerr))
	}
	backup, berr := a.backupFiles(a.d.ConfigPath, a.d.ExitMetaPath, a.d.ExitEnginePath, a.d.XrayConfigPath, a.d.SingboxConfigPath)
	if berr != nil {
		return fail(fmt.Errorf("配置备份不完整，已停止应用：%v", berr))
	}
	rollback := func(cause error) ApplyResult {
		var rollbackErrs []string
		if rerr := a.restoreFiles(backup); rerr != nil {
			rollbackErrs = append(rollbackErrs, rerr.Error())
			addStep("回滚文件恢复失败：" + rerr.Error())
		}
		if rerr := a.restartExits(oldEngine, enabledPorts(oldCfg)); rerr != nil {
			rollbackErrs = append(rollbackErrs, "旧线路服务恢复失败："+rerr.Error())
			addStep("回滚旧线路服务失败：" + rerr.Error())
		}
		if rerr := a.restartProxy(oldHost, oldPort); rerr != nil {
			rollbackErrs = append(rollbackErrs, "旧代理服务恢复失败："+rerr.Error())
			addStep("回滚旧代理服务失败：" + rerr.Error())
		}
		if len(rollbackErrs) > 0 {
			addStep("回滚未完全成功，请查看 logread -e embybond，并手动执行 /etc/init.d/embybond-exits restart 与 /etc/init.d/embybond restart")
			return fail(fmt.Errorf("%v；回滚失败：%s", cause, strings.Join(rollbackErrs, "；")))
		}
		addStep("已回滚到修改前的配置并验证旧服务恢复")
		return fail(cause)
	}

	exitConfigPath := a.d.XrayConfigPath
	if plan.Engine == "sing-box" {
		exitConfigPath = a.d.SingboxConfigPath
	}
	if err := writeFileAtomic(exitConfigPath, plan.Config, 0600); err != nil {
		return rollback(fmt.Errorf("写入线路配置失败：%v", err))
	}
	if err := writeFileAtomic(a.d.ExitEnginePath, []byte(plan.Engine+"\n"), 0600); err != nil {
		return rollback(fmt.Errorf("写入引擎标记失败：%v", err))
	}
	if err := writeFileAtomic(a.d.ExitMetaPath, metaBytes, 0600); err != nil {
		return rollback(fmt.Errorf("写入线路信息失败：%v", err))
	}
	if err := writeFileAtomic(a.d.ConfigPath, cfgBytes, 0600); err != nil {
		return rollback(fmt.Errorf("写入代理配置失败：%v", err))
	}
	addStep("已写入配置")
	if err := a.restartExits(plan.Engine, poolPorts); err != nil {
		return rollback(err)
	}
	addStep(fmt.Sprintf("%d 条专用线路已启动", len(poolPorts)))
	if err := a.restartProxy(listenHost, req.ListenPort); err != nil {
		return rollback(err)
	}
	addStep("EmbyBond 已在 " + net.JoinHostPort(listenHost, strconv.Itoa(req.ListenPort)) + " 启动")
	res.OK = true
	st := a.State()
	res.State = &st
	return res
}

func generateCachePairingKey() (string, error) {
	var raw [32]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(raw[:]), nil
}

func poolNodeFamily(nodes []passwall.Node, id string) string {
	for _, n := range nodes {
		if n.ID == id {
			return n.Family
		}
	}
	return "未知协议"
}

func originHost(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func cleanPathForDisplay(origin string) string {
	u, err := url.Parse(origin)
	if err != nil {
		return ""
	}
	return u.Path
}

var _ = filepath.Clean
