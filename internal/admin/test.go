package admin

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"embybond/internal/passwall"
)

type TestRequest struct {
	NodeA            string `json:"node_a"`
	NodeB            string `json:"node_b"`
	ServerHost       string `json:"server_host"`
	ServerPort       int    `json:"server_port"`
	ServerPath       string `json:"server_path"`
	Origin           string `json:"origin"`
	EntityValidation string `json:"entity_validation,omitempty"`
	Username         string `json:"username"`
	Password         string `json:"password"`
}

type TestStep struct {
	Key    string `json:"key"`
	Title  string `json:"title"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

type TestResult struct {
	OK               bool           `json:"ok"`
	Busy             bool           `json:"busy,omitempty"`
	Supported        *bool          `json:"supported"`
	NeedsCredentials bool           `json:"needs_credentials,omitempty"`
	Error            string         `json:"error,omitempty"`
	MediaHosts       []string       `json:"media_hosts,omitempty"`
	Steps            []TestStep     `json:"steps"`
	Measurements     map[string]any `json:"measurements,omitempty"`
}

func boolPtr(v bool) *bool { return &v }

func testErrText(err error) string {
	if err == nil {
		return ""
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "连接超时"
	}
	s := strings.ToLower(err.Error())
	switch {
	case strings.Contains(s, "certificate") || strings.Contains(s, "tls"):
		return "TLS 证书校验失败"
	case strings.Contains(s, "connection refused"):
		return "连接被拒绝"
	case strings.Contains(s, "no such host"):
		return "域名解析失败"
	case strings.Contains(s, "eof"):
		return "连接被远端关闭"
	case strings.Contains(s, "socks"):
		return "线路代理连接失败"
	default:
		return "网络请求失败"
	}
}

func freeLoopbackPort() (int, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	p := l.Addr().(*net.TCPAddr).Port
	l.Close()
	return p, nil
}

func freeLoopbackPair() (int, int, error) {
	a, err := freeLoopbackPort()
	if err != nil {
		return 0, 0, err
	}
	for i := 0; i < 20; i++ {
		b, err := freeLoopbackPort()
		if err != nil {
			return 0, 0, err
		}
		if b != a {
			return a, b, nil
		}
	}
	return 0, 0, fmt.Errorf("无法分配本地测试端口")
}

func socks5DialContext(socksAddr string, dialTimeout time.Duration) func(ctx context.Context, network, targetAddr string) (net.Conn, error) {
	return func(ctx context.Context, network, targetAddr string) (net.Conn, error) {
		if network != "tcp" && network != "tcp4" && network != "tcp6" {
			return nil, fmt.Errorf("socks5: unsupported network")
		}
		d := net.Dialer{Timeout: dialTimeout}
		c, err := d.DialContext(ctx, "tcp", socksAddr)
		if err != nil {
			return nil, fmt.Errorf("socks5 dial proxy: %w", err)
		}
		ok := false
		defer func() {
			if !ok {
				c.Close()
			}
		}()
		if dl, has := ctx.Deadline(); has {
			c.SetDeadline(dl)
		} else {
			c.SetDeadline(time.Now().Add(15 * time.Second))
		}
		if tc, isTCP := c.(*net.TCPConn); isTCP {
			tc.SetNoDelay(true)
		}
		if _, err := c.Write([]byte{5, 1, 0}); err != nil {
			return nil, err
		}
		var rep [2]byte
		if _, err := io.ReadFull(c, rep[:]); err != nil {
			return nil, err
		}
		if rep[0] != 5 || rep[1] != 0 {
			return nil, fmt.Errorf("socks5 auth rejected")
		}
		host, portStr, err := net.SplitHostPort(targetAddr)
		if err != nil {
			return nil, err
		}
		port, err := strconv.Atoi(portStr)
		if err != nil || port < 1 || port > 65535 {
			return nil, fmt.Errorf("socks5 invalid port")
		}
		req := []byte{5, 1, 0}
		if ip := net.ParseIP(host); ip != nil {
			if ip4 := ip.To4(); ip4 != nil {
				req = append(req, 1)
				req = append(req, ip4...)
			} else {
				req = append(req, 4)
				req = append(req, ip.To16()...)
			}
		} else {
			if len(host) == 0 || len(host) > 255 {
				return nil, fmt.Errorf("socks5 invalid host")
			}
			req = append(req, 3, byte(len(host)))
			req = append(req, host...)
		}
		req = binary.BigEndian.AppendUint16(req, uint16(port))
		if _, err := c.Write(req); err != nil {
			return nil, err
		}
		var hdr [4]byte
		if _, err := io.ReadFull(c, hdr[:]); err != nil {
			return nil, err
		}
		if hdr[0] != 5 || hdr[1] != 0 {
			return nil, fmt.Errorf("socks5 connect rejected")
		}
		var skip int
		switch hdr[3] {
		case 1:
			skip = 6
		case 4:
			skip = 18
		case 3:
			var lb [1]byte
			if _, err := io.ReadFull(c, lb[:]); err != nil {
				return nil, err
			}
			skip = int(lb[0]) + 2
		default:
			return nil, fmt.Errorf("socks5 bad reply")
		}
		if _, err := io.CopyN(io.Discard, c, int64(skip)); err != nil {
			return nil, err
		}
		c.SetDeadline(time.Time{})
		ok = true
		return c, nil
	}
}

func newSocksClient(socksAddr string, timeout time.Duration) *http.Client {
	tr := &http.Transport{
		Proxy:                 nil,
		DialContext:           socks5DialContext(socksAddr, 8*time.Second),
		ForceAttemptHTTP2:     false,
		MaxIdleConns:          4,
		MaxIdleConnsPerHost:   4,
		IdleConnTimeout:       30 * time.Second,
		TLSHandshakeTimeout:   12 * time.Second,
		ResponseHeaderTimeout: 25 * time.Second,
		DisableCompression:    true,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	return &http.Client{
		Transport: tr,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

type exitPairProcess struct {
	cmd     *exec.Cmd
	exited  chan error
	tempDir string
}

func (p *exitPairProcess) stop() {
	if p == nil {
		return
	}
	if p.cmd != nil && p.cmd.Process != nil {
		_ = p.cmd.Process.Kill()
	}
	select {
	case <-p.exited:
	case <-time.After(2 * time.Second):
	}
	if p.tempDir != "" {
		_ = os.RemoveAll(p.tempDir)
	}
}

func (a *Admin) startTempExits(plan *passwall.PairPlan) (*exitPairProcess, error) {
	dir, err := os.MkdirTemp(a.d.TempDir, "embybond-test-*")
	if err != nil {
		return nil, err
	}
	cfgPath := dir + "/config.json"
	if err := os.WriteFile(cfgPath, plan.Config, 0600); err != nil {
		_ = os.RemoveAll(dir)
		return nil, err
	}
	bin := "/usr/bin/sing-box"
	if plan.Engine == "xray" {
		bin = "/usr/bin/xray"
	}
	if _, err := os.Stat(bin); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("未找到 %s 程序", bin)
	}
	cmd := exec.Command(bin, "run", "-c", cfgPath)
	cmd.Env = append(os.Environ(), "HOME=/tmp")
	var stderr limitedBuffer
	cmd.Stderr = &stderr
	cmd.Stdout = &stderr
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return nil, fmt.Errorf("启动临时线路失败")
	}
	p := &exitPairProcess{cmd: cmd, exited: make(chan error, 1), tempDir: dir}
	go func() { p.exited <- cmd.Wait() }()

	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if portReachable("127.0.0.1", plan.SocksPorts[0]) && portReachable("127.0.0.1", plan.SocksPorts[1]) {
			return p, nil
		}
		select {
		case err := <-p.exited:
			p.exited <- err
			msg := tailText(stderr.String(), 300)
			p.stop()
			if msg == "" {
				msg = "进程提前退出"
			}
			return nil, fmt.Errorf("临时线路进程启动失败：%s", stripSecrets(msg, *plan))
		default:
		}
		time.Sleep(120 * time.Millisecond)
	}
	p.stop()
	return nil, fmt.Errorf("临时线路进程未在预期时间启动")
}

type limitedBuffer struct {
	buf bytes.Buffer
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if b.buf.Len() < 4096 {
		rem := 4096 - b.buf.Len()
		if len(p) > rem {
			p = p[:rem]
		}
		b.buf.Write(p)
	}
	return len(p), nil
}
func (b *limitedBuffer) String() string { return b.buf.String() }

func stripSecrets(s string, plan passwall.PairPlan) string {
	for _, n := range plan.Nodes {
		for _, secret := range []string{n.Password, n.UUID, n.PublicKey, n.ShortID, n.Address} {
			if secret != "" {
				s = strings.ReplaceAll(s, secret, "<redacted>")
			}
		}
	}
	// Pattern-based pass for tokens/URLs/UUIDs that may be unknown to the plan.
	return redactAdminLog(s)
}

func (a *Admin) Test(req TestRequest) TestResult {
	if !a.mu.TryLock() {
		return TestResult{Busy: true, Error: "已有配置应用或线路测试正在执行，请稍后再试", Steps: []TestStep{}}
	}
	defer a.mu.Unlock()
	return a.testLocked(req)
}

func (a *Admin) testLocked(req TestRequest) TestResult {
	res := TestResult{Steps: []TestStep{}}
	entityValidation := strings.ToLower(strings.TrimSpace(req.EntityValidation))
	if entityValidation == "" {
		entityValidation = "strict"
	}
	addStep := func(key, title string, ok bool, detail string) {
		res.Steps = append(res.Steps, TestStep{Key: key, Title: title, OK: ok, Detail: detail})
	}
	fail := func(err error) TestResult {
		res.OK = false
		res.Error = err.Error()
		res.Supported = boolPtr(false)
		return res
	}
	if entityValidation != "strict" && entityValidation != "sampled" {
		err := fmt.Errorf("实体校验模式无效，只能是 strict 或 sampled")
		addStep("config", "参数检查", false, err.Error())
		return fail(err)
	}
	origin, err := normalizeOrigin(req.ServerHost, req.ServerPort, req.ServerPath)
	if req.Origin != "" && req.ServerHost == "" {
		origin, err = normalizeOrigin(req.Origin, req.ServerPort, req.ServerPath)
	}
	if err != nil {
		addStep("config", "参数检查", false, err.Error())
		return fail(err)
	}
	nodes, err := a.nodes()
	if err != nil {
		addStep("config", "读取 PassWall 节点", false, err.Error())
		return fail(err)
	}
	na := passwall.Find(nodes, req.NodeA)
	nb := passwall.Find(nodes, req.NodeB)
	if na == nil || nb == nil {
		err := fmt.Errorf("选择的 PassWall 节点不存在，请刷新页面")
		addStep("config", "选择线路", false, err.Error())
		return fail(err)
	}
	pa, pb, err := freeLoopbackPair()
	if err != nil {
		addStep("config", "分配测试端口", false, err.Error())
		return fail(err)
	}
	plan, err := passwall.BuildPlan(*na, *nb, pa, pb)
	if err != nil {
		addStep("config", "生成测试配置", false, err.Error())
		return fail(err)
	}
	if a.d.CheckConfig != nil {
		if err := a.d.CheckConfig(plan.Engine, plan.Config); err != nil {
			addStep("config", "测试配置校验", false, err.Error())
			return fail(err)
		}
	}
	proc, err := a.startTempExits(plan)
	if err != nil {
		addStep("engine", "启动临时线路", false, err.Error())
		return fail(err)
	}
	defer proc.stop()
	addStep("engine", "临时线路进程", true, fmt.Sprintf("%s 已启动（临时端口，不影响当前播放）", plan.Engine))

	clients := []*http.Client{
		newSocksClient("127.0.0.1:"+strconv.Itoa(pa), 20*time.Second),
		newSocksClient("127.0.0.1:"+strconv.Itoa(pb), 20*time.Second),
	}
	nodeLabels := []string{na.Name + "（" + na.Family + "）", nb.Name + "（" + nb.Family + "）"}
	nodeOK := [2]bool{}
	var apiClient *http.Client
	for i := 0; i < 2; i++ {
		start := time.Now()
		status, errText := probePublicInfo(clients[i], origin)
		elapsed := time.Since(start).Milliseconds()
		if errText == "" && status == 200 {
			nodeOK[i] = true
			if apiClient == nil {
				apiClient = clients[i]
			}
			addStep(fmt.Sprintf("node%d", i+1), "线路 "+string(rune('A'+i))+" 连通", true,
				fmt.Sprintf("%s · HTTP 200 · %d ms", nodeLabels[i], elapsed))
		} else {
			detail := nodeLabels[i] + " · "
			if errText != "" {
				detail += errText
			} else {
				detail += fmt.Sprintf("HTTP %d", status)
			}
			addStep(fmt.Sprintf("node%d", i+1), "线路 "+string(rune('A'+i))+" 连通", false, detail)
		}
	}
	if !nodeOK[0] || !nodeOK[1] {
		res.OK = false
		res.Supported = boolPtr(false)
		res.Error = "至少有一条线路无法访问该 Emby 服务器，请检查节点或服务器地址"
		return res
	}
	if strings.TrimSpace(req.Username) == "" || req.Password == "" {
		res.OK = true
		res.NeedsCredentials = true
		addStep("login", "Emby 登录与媒体测试", false, "请填写 Emby 用户名和密码后重新测试，以验证视频流是否支持双线路聚合")
		return res
	}

	// --- Emby API discovery through one healthy exit ---
	token, uid, err := embyLogin(apiClient, origin, req.Username, req.Password)
	if err != nil {
		addStep("login", "Emby 登录", false, err.Error())
		return fail(err)
	}
	addStep("login", "Emby 登录", true, "账号验证成功（密码仅用于本次测试，不会保存）")

	itemIDs, err := embyPickItems(apiClient, origin, uid, token)
	if err != nil {
		addStep("discover", "查找可测试视频", false, err.Error())
		return fail(err)
	}
	// Libraries often contain a few stale or access-restricted STRM entries;
	// try several items so one dead source does not fail the whole check.
	var (
		itemID     string
		streamURL  string
		mediaURL   string
		hosts      []string
		lastErr    error
		sawDirect  bool
		triedItems int
	)
	for _, id := range itemIDs {
		if triedItems >= 8 {
			break
		}
		triedItems++
		surl, err := embyStreamLocation(apiClient, origin, id, uid, token)
		if err != nil {
			lastErr = err
			if strings.Contains(err.Error(), "直接返回视频内容") {
				sawDirect = true
			}
			continue
		}
		murl, mhosts, err := followMediaRedirects(apiClient, origin, surl)
		if err != nil {
			lastErr = err
			continue
		}
		if len(mhosts) == 0 {
			lastErr = fmt.Errorf("媒体请求没有跳转到外部媒体域名，当前版本无法启用双线路聚合")
			continue
		}
		itemID, streamURL, mediaURL, hosts = id, surl, murl, mhosts
		_ = streamURL
		break
	}
	if mediaURL == "" {
		if sawDirect {
			addStep("discover", "媒体地址发现", false, "播放接口直接返回视频内容而非外部重定向，当前版本无法对它启用双线路聚合")
			return fail(fmt.Errorf("该 Emby 服务器的视频请求未返回外部媒体重定向，无法进行聚合测试"))
		}
		if lastErr == nil {
			lastErr = fmt.Errorf("没有找到可用于测试的视频")
		}
		addStep("discover", "媒体地址发现", false, testErrText(lastErr))
		return fail(lastErr)
	}
	_ = itemID
	addStep("discover", "媒体地址发现", true, "检测到媒体域名："+strings.Join(hosts, "、"))
	res.MediaHosts = hosts

	// --- Dual-exit probe: both must return consistent 206 ---
	probeA, err := probeRange(clients[0], mediaURL, "bytes=0-0")
	if err != nil {
		addStep("probe", "线路 A 媒体探测", false, testErrText(err))
		return fail(fmt.Errorf("线路 A 无法访问媒体地址：%s", testErrText(err)))
	}
	probeB, err := probeRange(clients[1], mediaURL, "bytes=0-0")
	if err != nil {
		addStep("probe", "线路 B 媒体探测", false, testErrText(err))
		return fail(fmt.Errorf("线路 B 无法访问媒体地址：%s", testErrText(err)))
	}
	if probeA.status != 206 || probeB.status != 206 {
		detail := fmt.Sprintf("线路 A HTTP %d，线路 B HTTP %d", probeA.status, probeB.status)
		addStep("probe", "双线路媒体 Range 支持", false, detail+"；媒体服务器可能不支持分段")
		res.OK = false
		res.Supported = boolPtr(false)
		res.Error = "媒体服务器未对两条线路都返回 206，无法进行带宽叠加"
		return res
	}
	totalA, errA := parseTotal(probeA.contentRange)
	totalB, errB := parseTotal(probeB.contentRange)
	if errA != nil || errB != nil || totalA <= 0 || totalA != totalB {
		addStep("probe", "媒体文件长度一致性", false, "两路返回的文件长度或 Content-Range 不一致")
		return fail(fmt.Errorf("两条线路返回的媒体信息不一致"))
	}
	if probeA.etag != probeB.etag || probeA.lastModified != probeB.lastModified {
		addStep("probe", "媒体文件版本一致性", false, "两路 ETag 或修改时间不一致，可能命中了不同版本")
		res.OK = false
		res.Supported = boolPtr(false)
		res.Error = "两条线路获取到的媒体版本不一致，不能安全合并"
		return res
	}
	sampledMode := !strongETag(probeA.etag)
	if sampledMode && entityValidation == "strict" {
		addStep("probe", "媒体文件版本标识", false, "媒体源未提供强 ETag；严格模式下只走单线路，不会启用双线路聚合")
		res.OK = false
		res.Supported = boolPtr(false)
		res.Error = "媒体源没有强 ETag；请把高级设置中的“无 ETag 校验方式”改为采样校验后再测试和应用"
		return res
	}
	supportDetail := fmt.Sprintf("两路均返回 HTTP 206，文件长度 %d 字节，版本信息一致", totalA)
	if sampledMode {
		supportDetail = fmt.Sprintf("两路均返回 HTTP 206，文件长度 %d 字节；源站无强 ETag，将使用采样校验", totalA)
	}
	addStep("probe", "双线路媒体 Range 支持", true, supportDetail)

	// --- Same range through both exits must have identical bytes ---
	overlap := int64(64 * 1024)
	if totalA < overlap {
		overlap = totalA
	}
	if overlap < 1 {
		return fail(fmt.Errorf("媒体文件为空，无法测试"))
	}
	rng := fmt.Sprintf("bytes=0-%d", overlap-1)
	var ba, bb []byte
	var errBa, errBb error
	done := make(chan struct{}, 2)
	go func() {
		var e error
		ba, e = fetchExact(clients[0], mediaURL, rng, int(overlap))
		errBa = e
		done <- struct{}{}
	}()
	go func() {
		var e error
		bb, e = fetchExact(clients[1], mediaURL, rng, int(overlap))
		errBb = e
		done <- struct{}{}
	}()
	<-done
	<-done
	if errBa != nil || errBb != nil || len(ba) != int(overlap) || len(bb) != int(overlap) {
		addStep("consistency", "双线路内容一致性", false, "同一区间的并行读取未完整成功")
		return fail(fmt.Errorf("双线路同一区间读取失败"))
	}
	if sha256.Sum256(ba) != sha256.Sum256(bb) {
		addStep("consistency", "双线路内容一致性", false, "两条线路同一区间的字节哈希不一致")
		return fail(fmt.Errorf("两条线路返回的媒体内容不一致，不能合并"))
	}
	addStep("consistency", "双线路内容一致性", true, fmt.Sprintf("两路各读取 %d KiB，SHA-256 完全一致", overlap/1024))

	// Without a strong ETag, compare additional prefix/middle/suffix windows
	// (same sampling model the proxy uses) before claiming aggregation support.
	if sampledMode {
		sampleSize := int64(64 * 1024)
		if sampleSize > totalA {
			sampleSize = totalA
		}
		var wins []string
		addWin := func(start int64) {
			if start < 0 {
				start = 0
			}
			if start+sampleSize > totalA {
				start = totalA - sampleSize
			}
			r := fmt.Sprintf("bytes=%d-%d", start, start+sampleSize-1)
			for _, x := range wins {
				if x == r {
					return
				}
			}
			wins = append(wins, r)
		}
		addWin(totalA/2 - sampleSize/2)
		addWin(totalA - sampleSize)
		for _, rng := range wins {
			var xa, xb []byte
			var ea, eb error
			ch := make(chan struct{}, 2)
			go func() { xa, ea = fetchExact(clients[0], mediaURL, rng, int(sampleSize)); ch <- struct{}{} }()
			go func() { xb, eb = fetchExact(clients[1], mediaURL, rng, int(sampleSize)); ch <- struct{}{} }()
			<-ch
			<-ch
			if ea != nil || eb != nil || len(xa) != int(sampleSize) || len(xb) != int(sampleSize) || sha256.Sum256(xa) != sha256.Sum256(xb) {
				addStep("sampled", "双线路采样校验", false, "中段/尾段采样读取失败或哈希不一致")
				return fail(fmt.Errorf("两条线路采样区间内容不一致，不能合并"))
			}
		}
		addStep("sampled", "双线路采样校验", true, fmt.Sprintf("首/中/尾各 %d KiB 采样 SHA-256 一致（无强 ETag）", sampleSize/1024))
	}

	// --- Parallel non-overlapping chunks, one per exit ---
	chunk := int64(256 * 1024)
	if totalA < chunk*2 {
		chunk = totalA / 2
	}
	if chunk < 1 {
		return fail(fmt.Errorf("媒体文件太小，无法测试并行拉取"))
	}
	r1 := fmt.Sprintf("bytes=0-%d", chunk-1)
	r2 := fmt.Sprintf("bytes=%d-%d", chunk, 2*chunk-1)
	start := time.Now()
	var b1, b2 []byte
	var e1, e2 error
	done = make(chan struct{}, 2)
	go func() { b1, e1 = fetchExact(clients[0], mediaURL, r1, int(chunk)); done <- struct{}{} }()
	go func() { b2, e2 = fetchExact(clients[1], mediaURL, r2, int(chunk)); done <- struct{}{} }()
	<-done
	<-done
	elapsed := time.Since(start)
	if e1 != nil || e2 != nil || len(b1) != int(chunk) || len(b2) != int(chunk) {
		addStep("parallel", "双线路并行拉取", false, "并行分块下载未完整成功")
		return fail(fmt.Errorf("双线路并行分块下载失败"))
	}
	mbps := float64(chunk*2) * 8 / elapsed.Seconds() / 1e6
	addStep("parallel", "双线路并行拉取", true,
		fmt.Sprintf("A 下载 %d KiB、B 下载 %d KiB，用时 %.2f 秒，合计 %.1f Mbps",
			chunk/1024, chunk/1024, elapsed.Seconds(), mbps))
	res.Measurements = map[string]any{
		"total_bytes": totalA, "chunk_bytes": chunk, "parallel_elapsed_ms": elapsed.Milliseconds(),
		"a_bytes": chunk, "b_bytes": chunk, "combined_mbps": mbps,
	}
	res.OK = true
	res.Supported = boolPtr(true)
	return res
}

func probePublicInfo(c *http.Client, origin string) (int, string) {
	req, err := http.NewRequest("GET", origin+"/System/Info/Public", nil)
	if err != nil {
		return 0, "请求构建失败"
	}
	req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
	resp, err := c.Do(req)
	if err != nil {
		return 0, testErrText(err)
	}
	io.CopyN(io.Discard, resp.Body, 4096)
	resp.Body.Close()
	return resp.StatusCode, ""
}

func embyLogin(c *http.Client, origin, user, pass string) (token, uid string, err error) {
	body, _ := json.Marshal(map[string]string{"Username": user, "Pw": pass})
	req, err := http.NewRequest("POST", origin+"/Users/AuthenticateByName", bytes.NewReader(body))
	if err != nil {
		return "", "", fmt.Errorf("无法构建登录请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Authorization", `MediaBrowser Client="EmbyBond Admin", Device="EmbyBond Admin", DeviceId="embybond-admin-test", Version="`+Version+`"`)
	req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
	resp, err := c.Do(req)
	if err != nil {
		return "", "", fmt.Errorf("Emby 登录请求失败：%s", testErrText(err))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 256*1024))
	if resp.StatusCode != 200 {
		return "", "", fmt.Errorf("Emby 登录失败（HTTP %d），请检查用户名或密码", resp.StatusCode)
	}
	var data struct {
		AccessToken string `json:"AccessToken"`
		User        struct {
			ID string `json:"Id"`
		} `json:"User"`
	}
	if json.Unmarshal(b, &data) != nil || data.AccessToken == "" || data.User.ID == "" {
		return "", "", fmt.Errorf("Emby 登录返回格式异常")
	}
	return data.AccessToken, data.User.ID, nil
}

func embyPickItems(c *http.Client, origin, uid, token string) ([]string, error) {
	u := origin + "/Users/" + url.PathEscape(uid) + "/Items?Recursive=true&IncludeItemTypes=Movie,Episode&Limit=12&Fields=Path"
	req, err := http.NewRequest("GET", u, nil)
	if err != nil {
		return nil, fmt.Errorf("无法构建媒体库请求")
	}
	req.Header.Set("X-Emby-Token", token)
	req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
	resp, err := c.Do(req)
	if err != nil {
		return nil, fmt.Errorf("读取媒体库失败：%s", testErrText(err))
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("读取媒体库失败（HTTP %d）", resp.StatusCode)
	}
	var data struct {
		Items []struct {
			ID string `json:"Id"`
		} `json:"Items"`
	}
	if json.Unmarshal(b, &data) != nil {
		return nil, fmt.Errorf("媒体库返回格式异常")
	}
	if len(data.Items) == 0 {
		return nil, fmt.Errorf("媒体库中没有找到可测试的电影或剧集")
	}
	ids := make([]string, 0, len(data.Items))
	for _, it := range data.Items {
		if it.ID != "" {
			ids = append(ids, it.ID)
		}
	}
	if len(ids) == 0 {
		return nil, fmt.Errorf("媒体库中没有找到可测试的电影或剧集")
	}
	return ids, nil
}

func embyStreamLocation(c *http.Client, origin, itemID, uid, token string) (string, error) {
	// PlaybackInfo gives the real MediaSourceId (often "mediasource_<item>"
	// for STRM libraries) and, for some servers, a direct stream URL.
	piURL := origin + "/Items/" + url.PathEscape(itemID) + "/PlaybackInfo?UserId=" + url.QueryEscape(uid)
	req, err := http.NewRequest("POST", piURL, strings.NewReader("{}"))
	if err != nil {
		return "", fmt.Errorf("无法构建播放信息请求")
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Emby-Token", token)
	req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
	resp, err := c.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取播放信息失败：%s", testErrText(err))
	}
	pb, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", fmt.Errorf("获取播放信息失败（HTTP %d）", resp.StatusCode)
	}
	var pi struct {
		MediaSources []struct {
			ID              string `json:"Id"`
			DirectStreamURL string `json:"DirectStreamUrl"`
		} `json:"MediaSources"`
	}
	if json.Unmarshal(pb, &pi) != nil || len(pi.MediaSources) == 0 {
		return "", fmt.Errorf("没有找到可播放的媒体源")
	}
	ms := pi.MediaSources[0]
	streamURL := ""
	if ms.DirectStreamURL != "" {
		if base, err := url.Parse(origin); err == nil {
			if rel, err2 := base.Parse(ms.DirectStreamURL); err2 == nil {
				streamURL = rel.String()
			}
		}
	}
	if streamURL == "" {
		streamURL = origin + "/Videos/" + url.PathEscape(itemID) + "/stream?static=true&MediaSourceId=" + url.QueryEscape(ms.ID) + "&DeviceId=embybond-admin-test"
	}
	req, err = http.NewRequest("GET", streamURL, nil)
	if err != nil {
		return "", fmt.Errorf("无法构建播放请求")
	}
	req.Header.Set("X-Emby-Token", token)
	req.Header.Set("Range", "bytes=0-1")
	req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
	resp, err = c.Do(req)
	if err != nil {
		return "", fmt.Errorf("获取播放地址失败：%s", testErrText(err))
	}
	io.CopyN(io.Discard, resp.Body, 4096)
	resp.Body.Close()
	loc := resp.Header.Get("Location")
	switch resp.StatusCode {
	case 301, 302, 303, 307, 308:
		if loc == "" {
			return "", fmt.Errorf("播放接口返回重定向但没有地址")
		}
		return loc, nil
	case 200:
		return "", fmt.Errorf("播放接口直接返回视频内容而非外部重定向，当前版本无法对它启用双线路聚合")
	default:
		return "", fmt.Errorf("播放接口返回 HTTP %d", resp.StatusCode)
	}
}

func followMediaRedirects(c *http.Client, origin, first string) (string, []string, error) {
	cur, err := url.Parse(first)
	if err != nil {
		return "", nil, fmt.Errorf("媒体重定向地址格式异常")
	}
	base, _ := url.Parse(origin)
	seen := map[string]bool{}
	var hosts []string
	for hop := 0; hop < 4; hop++ {
		if !cur.IsAbs() {
			cur = base.ResolveReference(cur)
		}
		if cur.Scheme != "https" {
			return "", nil, fmt.Errorf("媒体重定向不是 HTTPS，已拒绝")
		}
		host := strings.ToLower(cur.Hostname())
		if host == "" {
			return "", nil, fmt.Errorf("媒体重定向缺少域名")
		}
		if strings.ToLower(base.Hostname()) != host && !seen[host] {
			seen[host] = true
			hosts = append(hosts, host)
		}
		req, _ := http.NewRequest("GET", cur.String(), nil)
		req.Header.Set("Range", "bytes=0-0")
		req.Header.Set("Accept-Encoding", "identity")
		req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
		resp, err := c.Do(req)
		if err != nil {
			return "", nil, fmt.Errorf("访问媒体地址失败：%s", testErrText(err))
		}
		io.CopyN(io.Discard, resp.Body, 1024)
		resp.Body.Close()
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			loc := resp.Header.Get("Location")
			if loc == "" {
				return "", nil, fmt.Errorf("媒体跳转缺少目标地址")
			}
			next, err := cur.Parse(loc)
			if err != nil {
				return "", nil, fmt.Errorf("媒体跳转地址异常")
			}
			cur = next
			continue
		}
		if resp.StatusCode != 206 {
			return "", nil, fmt.Errorf("媒体服务器返回 HTTP %d（需要 206 Range 响应）", resp.StatusCode)
		}
		return cur.String(), hosts, nil
	}
	return "", nil, fmt.Errorf("媒体跳转次数过多")
}

func strongETag(etag string) bool {
	etag = strings.TrimSpace(etag)
	return etag != "" && !strings.HasPrefix(etag, "W/") && strings.HasPrefix(etag, "\"")
}

type rangeProbe struct {
	status       int
	contentRange string
	etag         string
	lastModified string
}

func parseTotal(cr string) (int64, error) {
	parts := strings.SplitN(cr, "/", 2)
	if len(parts) != 2 {
		return 0, fmt.Errorf("bad content-range")
	}
	total, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || total <= 0 {
		return 0, fmt.Errorf("bad total")
	}
	return total, nil
}

func probeRange(c *http.Client, mediaURL, rng string) (*rangeProbe, error) {
	req, err := http.NewRequest("GET", mediaURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", rng)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	io.CopyN(io.Discard, resp.Body, 64)
	resp.Body.Close()
	return &rangeProbe{
		status:       resp.StatusCode,
		contentRange: resp.Header.Get("Content-Range"),
		etag:         resp.Header.Get("ETag"),
		lastModified: resp.Header.Get("Last-Modified"),
	}, nil
}

func fetchExact(c *http.Client, mediaURL, rng string, expected int) ([]byte, error) {
	req, err := http.NewRequest("GET", mediaURL, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Range", rng)
	req.Header.Set("Accept-Encoding", "identity")
	req.Header.Set("User-Agent", "EmbyBond-Admin/"+Version)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 206 {
		return nil, fmt.Errorf("status %d", resp.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, int64(expected)+1))
	if err != nil {
		return nil, err
	}
	if len(b) != expected {
		return nil, fmt.Errorf("short read %d", len(b))
	}
	return b, nil
}

var _ = subtle.ConstantTimeCompare
