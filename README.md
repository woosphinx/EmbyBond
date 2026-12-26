# EmbyBond

EmbyBond 是一款运行在家庭路由器上的 Emby 播放加速工具。它可以把同一个视频流的下载任务同时分配给两条已经配置好的独立线路，让家里的手机、平板、电脑或电视在不安装新 App、不修改播放地址的情况下获得更稳定的播放体验。

你只需要在原来的 Emby 客户端里，把服务器地址改成一个局域网地址，然后继续使用原来的账号和密码即可。

> 当前版本：v0.2.0，适用于 ARM64（aarch64）OpenWrt 路由器。  
> 在家庭网络实测中，两条线路合并后的单视频流速度约为单条较快线路的 **1.7–2.2 倍**；实际效果取决于你的宽带、上游 Emby 服务器和线路质量，不承诺固定倍数。

## 它能做什么

- **原生客户端直接用**：手机、电脑、平板、电视上的 Emby 客户端不需要改动，照常登录、浏览媒体库和播放。
- **单视频流多线路加速**：播放器只看到一个视频流，EmbyBond 在后台把同一段视频拆成小块，同时通过两条线路拉取，再按正确顺序交给播放器。
- **一条线路不好时自动兜底**：某条线路变慢或失败时，会自动重试或改走另一条线路，尽量不打断播放。
- **不保存你的账号密码**：登录和播放授权仍然由你的 Emby 服务器完成，EmbyBond 只负责转发请求与媒体数据。
- **状态页看得见**：可以查看当前是否有播放、两条线路分别承担了多少数据，用来确认“真的在加速”，而不是只看到“能播放”。

## 工作原理

```text
手机 / 电脑 / 平板 / 电视上的原生 Emby 客户端
                    │
                    │ 局域网访问，使用普通 Emby 地址
                    ▼
          路由器上的 EmbyBond（端口 8098）
                    │
        ┌───────────┴───────────┐
        │                       │
   线路 A（独立节点）       线路 B（独立节点）
        │                       │
        └───────────┬───────────┘
                    ▼
             你的 Emby 服务器 / 媒体源
```

- 登录、媒体库、封面、会话、播放进度等控制类请求，固定走一条稳定线路。
- 视频播放请求会被拆成连续的数据块，由两条线路同时下载，再按顺序合并为播放器能识别的普通视频响应。
- 只有配置在白名单内的媒体域名会被代理；未知地址不会被当作通用代理使用。

## 实测效果

在家庭路由器和两条独立线路的测试环境中，对同一段视频的同一范围进行下载测试：

| 方式 | 平均速度 | 相对较快单路 |
| --- | --- | --- |
| 仅线路 A | 约 9.9 Mbps | — |
| 仅线路 B | 约 6.7 Mbps | — |
| 线路 A + B | 约 16.9 Mbps | 约 1.7 倍 |
| 较早一次同环境测试（A + B） | 约 22.0 Mbps | 约 2.2 倍 |

- 三组下载内容的 SHA-256 完全一致，说明合并后的字节顺序正确，没有重复、缺失或错位。
- Windows 桌面原生客户端通过路由器地址完成登录、媒体库浏览、实际视频播放和进度回报；单个播放会话实测约 91.8 秒传输 251.5 MiB，平均约 23 Mbps，两条线路都实际承担了不同数据块。
- 测速结果会随着上游服务器负载和线路状况波动。更多细节、资源占用和未覆盖场景见 [TEST_REPORT.md](TEST_REPORT.md)。

## 支持范围

| 场景 | 行为 |
| --- | --- |
| 登录、媒体库、封面图片、会话、播放进度、WebSocket | 透明转发，保持原 Emby 客户端流程 |
| 媒体请求返回 302 到白名单媒体域名 | 改写为本机媒体地址，进入双线路聚合流程 |
| 单个 HTTP Range（如 `bytes=0-1048575`、`bytes=1048576-`、`bytes=-65536`）或 HEAD | 按标准 206/200/416 语义返回；符合条件的请求走双线路分块 |
| 多个 Range、HLS 切片、实时转码或无法确认文件版本一致 | 自动退回单线路普通转发，不影响基本播放 |
| 一条线路变慢、失败、返回异常数据 | 自动重试或切换到另一条线路；如果已经开始输出且无法保证数据正确，会中断本次响应让客户端重试 |
| 暂停、拖动进度、关闭播放 | 自动取消对应的后台下载任务并释放内存 |

**适合的场景**：家中有两条可用线路，希望普通 Emby 客户端在播放单个视频时获得更高吞吐或更稳的体验。

**不适合的场景**：DRM 加密内容、HLS/转码切片、需要绕过 Emby 服务器授权或限流的内容，以及把 EmbyBond 当作通用 VPN/代理使用。

## 安装前准备

1. 一台 ARM64（aarch64）架构、运行 OpenWrt 23.05 或更高版本的路由器，建议至少 256 MB 内存，并预留约 20 MB 可用存储空间。
2. 路由器上已有可用的 Xray 和 sing-box，以及两条可以正常访问同一个 Emby 服务器的 PassWall 线路（支持 VLESS Reality、Hysteria2、TUIC 及混合组合）。
3. 当前安装脚本会从 PassWall 已配置的节点生成 EmbyBond 专用线路配置，不会修改现有 PassWall 规则；也可以在网页管理面板中直接选择节点，不需要手工编辑配置。
4. 你的 Emby 服务器 HTTPS 地址，以及播放时实际重定向到的媒体域名。

## 快速开始

### 1. 构建

需要 Go 1.23 或更高版本。

在 Windows 上（PowerShell 7）：

```powershell
git clone https://github.com/woosphinx/EmbyBond.git EmbyBond
cd EmbyBond
pwsh -File scripts/build-openwrt.ps1
```

在 Linux / macOS 上：

```sh
git clone https://github.com/woosphinx/EmbyBond.git EmbyBond
cd EmbyBond
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -trimpath -ldflags="-s -w" -o embybond-linux-arm64 ./cmd/embybond
```

Windows 脚本会在 `dist/` 下生成 `embybond-openwrt-arm64.tar.gz` 安装包；也可以按脚本中的打包步骤把二进制、配置和 `scripts/`、`openwrt/` 中的脚本放到路由器上。

运行自动化测试：

```sh
go test ./... -count=1
```

### 2. 安装到路由器

先确认 PassWall 中两条 Reality 节点的 UCI section 名称（只使用匿名标签，不要把节点 UUID、私钥或公钥写进命令历史或公开仓库）：

```sh
uci show passwall | grep -E '=nodes|address|tls_serverName' | head -30
```

把 `embybond-openwrt-arm64.tar.gz` 上传到路由器的 `/tmp`：

```sh
mkdir -p /tmp/embybond && cd /tmp/embybond
tar -xzf /tmp/embybond-openwrt-arm64.tar.gz
cd embybond-openwrt-arm64
sh install.sh <节点A的section名> <节点B的section名>
```

安装脚本会：

- 安装 `/usr/bin/embybond`；
- 生成 `/etc/embybond/config.json` 与线路配置（仅 root 可读）；
- 安装并启用 `embybond`、`embybond-exits`、`embybond-admin` 三个 OpenWrt 服务。

### 3. 网页管理面板（推荐）

安装完成后，在浏览器打开：

```text
http://<你的路由器局域网IP>:8099/
```

面板会读取 PassWall 中已配置的节点（自动隐藏不支持的节点类型），你可以：

1. 选择 Emby 服务器协议与地址，填写服务器端口和路径；
2. 从 PassWall 中选择线路 A 和线路 B（支持 VLESS Reality、Hysteria2、TUIC 以及任意混合组合）；
3. 填写 Emby 账号密码并点击“测试”，面板会临时启动两条独立线路，验证登录、媒体地址发现、两条线路的 206 Range 支持、内容一致性以及并行拉取；
4. 选择或使用系统推荐的未占用本地端口，点击“应用”即可写入配置并自动重启相关服务，失败会自动回滚。

测速日志与已有播放不受影响；测试时的账号密码只用于本次检测，不会保存。面板也支持查看端口占用、推荐空闲端口、当前线路和最近播放会话。

也可以直接编辑 `/etc/embybond/config.json`，至少把下面几项换成你自己的信息：

```json
{
  "listen": "0.0.0.0:8098",
  "origin": "https://你的-emby-服务器.example.com",
  "api_exit": "127.0.0.1:10901",
  "exits": [
    {"name": "A", "socks": "127.0.0.1:10901"},
    {"name": "B", "socks": "127.0.0.1:10902"}
  ],
  "media_hosts": ["你的媒体域名.example.com"],
  "aggregate": true
}
```

然后重启服务：

```sh
/etc/init.d/embybond restart
```

> 如果只想让局域网设备访问，可以把 `listen` 改成路由器的局域网 IP（例如 `192.168.1.1:8098`），并确认路由器防火墙没有把 8098 端口开放到公网。

### 4. 在客户端中使用

打开你常用的 Emby 客户端，把服务器地址改成：

```text
http://<你的路由器局域网IP>:8098
```

然后使用原来的 Emby 账号和密码登录即可。不需要在客户端里设置代理，也不需要额外安装证书或插件。

## 配置说明

完整示例见 `config/openwrt.example.json`。你自己的真实配置、账号信息和测试配置不要提交到公开仓库。

| 字段 | 说明 |
| --- | --- |
| `listen` | EmbyBond 的监听地址，默认端口 `8098`；建议只允许局域网访问 |
| `origin` | 你的 Emby 服务器 HTTPS 根地址 |
| `api_exit` | 登录、媒体库等控制请求使用的 SOCKS5 地址，默认使用第一个线路 |
| `exits` | 两条线路的 SOCKS5 地址；`name` 只是显示名称，如 A/B |
| `media_hosts` | 允许进入媒体加速流程的域名白名单，必须精确填写，不支持通配符 |
| `media_redirect_hosts` | 可选的额外跳转域名白名单，仅在你确认媒体会再次跳转时填写 |
| `aggregate` | 是否启用双线路聚合；设为 `false` 时只走单线路 |
| `chunk_size_kb` | 每个数据块的大小，推荐 512 KiB |
| `window_mb` | 本机预取缓冲上限，推荐 8 MiB；内存较小的路由器可以调到 4 |
| `exit_concurrency` | 每条线路同时下载的数据块数量，推荐 4；调高会增加内存和源站压力 |
| `hedge_delay_ms` | 慢线路切换阈值（毫秒），默认 2000；设为 0 可关闭 |
| `chunk_timeout_sec` | 单个数据块的超时时间，推荐 30 秒 |
| `probe_timeout_sec` | 开始播放前确认媒体信息的超时时间，推荐 25 秒 |
| `mapping_ttl_sec` | 媒体映射有效期，默认 10800 秒（3 小时） |
| `max_mappings` | 同时保留的媒体映射数量上限，默认 512 |
| `log_level` | `info` 或 `warn`；日常使用推荐 `warn` |
| `tls_insecure_skip_verify` | 仅用于本地自动化测试，日常使用不要开启 |

启动参数：

```text
embybond --config <配置文件路径> [--listen 地址] [--exits A,B|A|B] [--aggregate=false]
         [--check] [--version]
embybond --admin --config <配置文件路径> [--admin-listen 地址:端口]
```

- `--check`：只检查配置并打印摘要。
- `--admin`：运行网页管理面板，默认监听 `127.0.0.1:8099`；OpenWrt 服务脚本会自动绑定路由器局域网 IP。
- `--exits A` / `--exits B`：只用指定线路，方便对比测速。
- `--aggregate=false`：关闭聚合，排查基础播放问题。
- 也可以用环境变量 `EMBYBOND_CONFIG` 指定配置文件路径。

## 日常管理

| 项目 | 路径或命令 |
| --- | --- |
| 程序文件 | `/usr/bin/embybond` |
| 配置文件 | `/etc/embybond/config.json`、`/etc/embybond/xray-split.json` 或 `singbox-split.json` |
| 服务管理 | `/etc/init.d/embybond start|stop|restart|status` |
| 线路服务 | `/etc/init.d/embybond-exits start|stop|restart|status` |
| 管理面板服务 | `/etc/init.d/embybond-admin start|stop|restart|status` |
| 查看日志 | `logread -e embybond` |
| 状态页 | `http://<你的路由器局域网IP>:8098/__embybond/status` |

状态页只显示匿名统计信息，不包含账号、密码、token、Cookie、完整播放地址或媒体链接。可以看到每条线路的下载块数、字节数、失败次数、重试次数，以及当前播放会话的进度。

### 如何确认真的在加速

“能正常播放”不等于“带宽叠加成功”。播放时打开状态页，查看 `recent_sessions` 中最新会话：

- `mode` 应为 `aggregate`；
- 线路 A 和线路 B 的 `chunks_ok` 都大于 0，`delivered_bytes` 都明显大于 0；
- `overlap_ratio` 大于 0，表示两条线路确实在同一时间段分别下载了不同数据块；
- `chunks_failed` 和 `retries` 为 0 更理想；偶发重试不代表失败，但频繁重试说明某条线路不稳定。

如果只看到其中一条线路有数据，说明当前请求可能回退到了单线路，并不是加速成功。

### 卸载与回滚

```sh
# 保留配置文件，只移除程序和启动服务
KEEP_CONFIG=1 sh /tmp/embybond/embybond-openwrt-arm64/uninstall.sh

# 彻底卸载（同时删除 /etc/embybond）
sh /tmp/embybond/embybond-openwrt-arm64/uninstall.sh
```

紧急停止：

```sh
/etc/init.d/embybond stop
/etc/init.d/embybond-exits stop
/etc/init.d/embybond-admin stop
```

停止后把客户端里的服务器地址改回原来的 Emby 地址即可恢复。卸载脚本不会修改 PassWall 的节点配置和原有网络设置。升级时如果保留 `/etc/embybond/config.json`，原有配置会继续使用；旧版本程序会备份为 `/usr/bin/embybond.bak`。

## 性能与资源建议

- **单个播放会话**：在 256 MB 内存的路由器上可以稳定运行；测速时 EmbyBond 常驻内存约 23–33 MB，加上专用线路进程合计约 45–56 MB。
- **CPU 占用较轻**：测速时两个相关进程合计平均约占整机 CPU 的 11%，峰值约 17.7%，温度仅小幅上升。
- **多个视频同时播放**：内存是主要限制。256 MB 路由器建议同时只让一个视频走聚合加速；如果经常有多人同时播放，建议使用 512 MB 或以上内存的路由器，并降低 `window_mb` 或 `exit_concurrency`。
- **播放器会预读**：部分客户端会提前缓存后续内容，实际消耗流量可能高于视频本身大小；如果使用有流量限制的网络，请留意客户端预读设置。
- **速度上限取决于源站**：如果播放源本身的并行下载能力有限，增加线路也不一定继续提速；通常两条线路的聚合上限会在状态页和实际测速中体现。

## 隐私与安全

- EmbyBond **不保存**你的 Emby 账号、密码或播放 token；这些信息仍由客户端与 Emby 服务器按原有流程处理。
- 状态页和日志不记录凭据、完整 URL、媒体签名参数或账号名；只保留匿名会话统计。
- 媒体映射只保存在内存中，有有效期和数量上限；未知映射、非法域名、非 HTTPS 跳转会被拒绝，不会成为开放代理。
- 媒体域名白名单是精确匹配，不会自动信任任意域名；请只填写你有权访问的媒体域名。
- 请勿把 8098 端口直接暴露到公网；如果需要外网访问，请自行增加 HTTPS、访问控制或 VPN。
- 仓库中不包含任何真实账号、密码、token、节点密钥、服务器地址、媒体域名或个人配置；本地私有配置与构建产物均不会提交。

## 常见问题

**1. 能登录、能看媒体库，但一点播放就失败或没有走加速？**  
打开状态页，查看 `recent_events`。如果媒体跳转的模式是 `pass-through`，通常说明播放地址不在 `media_hosts` 里，或者跳转地址不是 HTTPS。请只添加实际使用的媒体域名，不要填写不必要的通配范围。

**2. 能播放，但速度没有明显提升？**  
先在状态页确认两条线路是否都承担了数据块（见“如何确认真的在加速”）。如果显示只有一条线路工作，检查 `xray-split.json` 和线路是否正常；如果两条线路都在工作但速度仍上不去，瓶颈通常在上游媒体服务器的并行能力或宽带本身。可以尝试适度调整 `exit_concurrency`，但不要盲目调高。

**3. 路由器内存紧张或播放卡顿？**  
把 `window_mb` 调到 4、`chunk_size_kb` 调到 256，或把 `exit_concurrency` 降到 2；然后重启服务并观察状态页的 `runtime.rss_kb` 与系统剩余内存。

**4. 安装或启动失败？**  
依次检查：

```sh
/etc/init.d/embybond status
/etc/init.d/embybond-exits status
/etc/init.d/embybond-admin status
logread -e embybond
```

确认 `/usr/bin/embybond`、`/usr/bin/xray` 或 `/usr/bin/sing-box`、`/etc/embybond/config.json`、`/etc/embybond/xray-split.json` 或 `singbox-split.json` 都存在，并且配置文件里的 `origin`、`media_hosts` 已替换成真实值。

**5. 重启路由器后会自动运行吗？**  
安装脚本会启用开机自启。首次部署后建议重启一次路由器，再访问状态页确认服务正常。

更多测试数据和限制说明见 [TEST_REPORT.md](TEST_REPORT.md)。

## 许可证

MIT License，详见 [LICENSE](LICENSE)。
