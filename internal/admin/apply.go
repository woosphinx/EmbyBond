package admin

import (
	"encoding/json"
	"fmt"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"embybond/internal/config"
	"embybond/internal/passwall"
)

type ApplyRequest struct {
	ListenPort int      `json:"listen_port"`
	Port       int      `json:"port"` // alias accepted from older UI builds
	ServerHost string   `json:"server_host"`
	ServerPort int      `json:"server_port"`
	ServerPath string   `json:"server_path"`
	Origin     string   `json:"origin"`
	NodeA      string   `json:"node_a"`
	NodeB      string   `json:"node_b"`
	MediaHosts []string `json:"media_hosts"`
	Aggregate  *bool    `json:"aggregate"`
}

type ApplyResult struct {
	OK     bool     `json:"ok"`
	Error  string   `json:"error,omitempty"`
	Steps  []string `json:"steps,omitempty"`
	State  *State   `json:"state,omitempty"`
}

type fileBackup struct {
	path    string
	data    []byte
	existed bool
	mode    os.FileMode
}

func (a *Admin) backupFiles(paths ...string) []fileBackup {
	var out []fileBackup
	for _, p := range paths {
		b := fileBackup{path: p, mode: 0600}
		if st, err := os.Stat(p); err == nil {
			b.mode = st.Mode().Perm()
		}
		if data, err := os.ReadFile(p); err == nil {
			b.data = data
			b.existed = true
		}
		out = append(out, b)
	}
	return out
}

func (a *Admin) restoreFiles(bs []fileBackup) {
	for _, b := range bs {
		if b.existed {
			_ = writeFileAtomic(b.path, b.data, b.mode)
		} else {
			_ = os.Remove(b.path)
		}
	}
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

func (a *Admin) restartExits(engine string) error {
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
	if !waitTCP("127.0.0.1", 10901, 12*time.Second) || !waitTCP("127.0.0.1", 10902, 12*time.Second) {
		return fmt.Errorf("专用线路进程未在预期端口启动，请查看 logread -e embybond")
	}
	return nil
}

func (a *Admin) restartProxy(host string, port int) error {
	if err := a.runService("embybond", "restart"); err != nil {
		return err
	}
	time.Sleep(500 * time.Millisecond)
	if !waitTCP(hostDial(host), port, 12*time.Second) {
		return fmt.Errorf("EmbyBond 主服务未在端口 %d 启动，请查看 logread -e embybond", port)
	}
	return nil
}

func (a *Admin) Apply(req ApplyRequest) ApplyResult {
	a.mu.Lock()
	defer a.mu.Unlock()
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
	na := passwall.Find(nodes, req.NodeA)
	nb := passwall.Find(nodes, req.NodeB)
	if na == nil || nb == nil {
		return fail(fmt.Errorf("选择的 PassWall 节点不存在，请刷新页面"))
	}
	plan, err := passwall.BuildPlan(*na, *nb, 10901, 10902)
	if err != nil {
		return fail(err)
	}
	addStep(fmt.Sprintf("线路 A：%s（%s）", na.Name, na.Family))
	addStep(fmt.Sprintf("线路 B：%s（%s）", nb.Name, nb.Family))
	addStep(fmt.Sprintf("专用线路引擎：%s", plan.Engine))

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
	newCfg.Exits = []config.ExitConfig{
		{Name: "A", Socks: "127.0.0.1:10901"},
		{Name: "B", Socks: "127.0.0.1:10902"},
	}
	newCfg.APIExit = "127.0.0.1:10901"
	if err := newCfg.Finalize(); err != nil {
		return fail(fmt.Errorf("新配置无效：%v", err))
	}
	cfgBytes, err := json.MarshalIndent(&newCfg, "", "  ")
	if err != nil {
		return fail(err)
	}
	cfgBytes = append(cfgBytes, '\n')
	meta := exitMeta{
		Engine: plan.Engine, NodeA: na.ID, NodeB: nb.ID,
		NameA: na.Name, NameB: nb.Name,
		SocksA: "127.0.0.1:10901", SocksB: "127.0.0.1:10902",
	}
	metaBytes, _ := json.MarshalIndent(meta, "", "  ")
	metaBytes = append(metaBytes, '\n')

	backup := a.backupFiles(a.d.ConfigPath, a.d.ExitMetaPath, a.d.ExitEnginePath, a.d.XrayConfigPath, a.d.SingboxConfigPath)
	rollback := func(cause error) ApplyResult {
		a.restoreFiles(backup)
		oldEngine := "xray"
		if b, err := os.ReadFile(a.d.ExitEnginePath); err == nil && strings.TrimSpace(string(b)) != "" {
			oldEngine = strings.TrimSpace(string(b))
		}
		_ = a.restartExits(oldEngine)
		_ = a.restartProxy(oldHost, oldPort)
		addStep("已回滚到修改前的配置")
		return fail(cause)
	}

	exitConfigPath := a.d.XrayConfigPath
	if plan.Engine == "sing-box" {
		exitConfigPath = a.d.SingboxConfigPath
	}
	if err := writeFileAtomic(exitConfigPath, plan.Config, 0600); err != nil {
		a.restoreFiles(backup)
		return fail(fmt.Errorf("写入线路配置失败：%v", err))
	}
	if err := writeFileAtomic(a.d.ExitEnginePath, []byte(plan.Engine+"\n"), 0600); err != nil {
		a.restoreFiles(backup)
		return fail(fmt.Errorf("写入引擎标记失败：%v", err))
	}
	if err := writeFileAtomic(a.d.ExitMetaPath, metaBytes, 0600); err != nil {
		a.restoreFiles(backup)
		return fail(fmt.Errorf("写入线路信息失败：%v", err))
	}
	if err := writeFileAtomic(a.d.ConfigPath, cfgBytes, 0600); err != nil {
		a.restoreFiles(backup)
		return fail(fmt.Errorf("写入代理配置失败：%v", err))
	}
	addStep("已写入配置")
	if err := a.restartExits(plan.Engine); err != nil {
		return rollback(err)
	}
	addStep("两条专用线路已启动")
	if err := a.restartProxy(listenHost, req.ListenPort); err != nil {
		return rollback(err)
	}
	addStep("EmbyBond 已在 " + net.JoinHostPort(listenHost, strconv.Itoa(req.ListenPort)) + " 启动")
	res.OK = true
	st := a.State()
	res.State = &st
	return res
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
