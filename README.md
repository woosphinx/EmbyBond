# EmbyBond

EmbyBond 是一款运行在家庭路由器上的 Emby 播放加速工具。它可以把同一个视频流的下载任务分配给 1～4 条已经配置好的独立线路：P1 和 P2 始终共同组成基础聚合链路，起播瞬间并行启用全部健康线路尽快填满缓冲，随后按 P4→P3 回收不再需要的低优先级线路；P1+P2 不足时按顺序补充 P3、P4。家里的手机、平板、电脑或电视无需安装新 App，也无需修改播放方式。

你只需要在原来的 Emby 客户端里，把服务器地址改成一个局域网地址，然后继续使用原来的账号和密码即可。

> 当前版本：v0.6.0，面向 **OpenWrt 路由器**的 Emby 多线路媒体加速工具。支持 1～4 条代理线路聚合、媒体码率识别、按需动态启用线路、故障切换与慢切片恢复，以及「优先补足」和「容量感知均衡」两种带宽分配方式。v0.6.0 完成共享聚合核心的缓存水位调度收口：新增可选的 **Cache Feedback Protocol v1** 跨设备主动反馈（默认关闭、独立 HTTPS 监听器与配对密钥、3 秒本地单调有效期、会话绑定与失效安全回退），保留本机轮询模式；对齐 Desktop 的 3.0×/2.0×/1.5×/1.2× 缓存保护倍率；状态接口新增核心版本/提交/协议范围与反馈状态，管理面板显示电视缓存保护时长、反馈状态与最近升降档原因。权威协议见 [`docs/cache-feedback-v1.md`](docs/cache-feedback-v1.md)；v0.5.15～v0.5.20 变化见 [CHANGELOG.md](CHANGELOG.md)。
> 在 v0.2.0 家庭网络实测中，两条线路合并后的单视频流速度约为单条较快线路的 **1.7–2.2 倍**；实际效果取决于你的宽带、上游 Emby 服务器和线路质量，不承诺固定倍数。v0.3.x 不把“能正常播放”当作聚合成功，必须同时看到两条线路交付数据且存在并行重叠；v0.4.0 起智能模式以实际码率/消耗、动态目标、有序交付、各优先级线路状态与交付字节作为判据，不以“能播放”代替聚合验证。

## 它能做什么

- **原生客户端直接用**：手机、电脑、平板、电视上的 Emby 客户端不需要改动，照常登录、浏览媒体库和播放。
- **1～4 条线路通用节点池**：在管理面板添加、移除、启用/停用或上下调整线路顺序；顺序即优先级，P1 最高，P4 最低。
- **起播并行抢速、稳定后逐级回收**：检测到新播放流时暂时并行启用全部健康线路（P1～P4）以最快速度建立播放缓冲；实际交付达到动态目标或缓冲已满并稳定 1.2 秒后结束爆发，按 P4→P3 逐条降低配额并观察 P1+P2 能否维持动态目标，不足则立即恢复。稳定播放阶段 **P1 和 P2 始终共同聚合**（所有自适应模式与分配模式的基础），P3/P4 仅在 P1+P2 仍不足时按顺序补足。默认的**优先补足**模式（`allocation_mode=supplement`）中 P1/P2 均不限速，P3/P4 只补剩余缺口；**容量感知均衡**模式（`allocation_mode=balanced`）使用 Water Filling，但在 P1+P2 基础上计算，并同样保留基础聚合。
  - 示例（目标 30 Mbps，三条线路已启用，P1 能力 5、P2 15、P3 25）：P1+P2 共 20 Mbps 不足，启动 P3 补足；均衡模式分配为 **5 / 12.5 / 12.5 Mbps**，不会因为简单均分只得到 25 Mbps 就提前启用 P4。
  - 示例（优先补足，目标 30 Mbps）：P1 可用 15、P2 可用 14、P3 可用 20 时 P1/P2 不限速、P3 补足约 1 Mbps，P4 待命；若 P1 可用 10、P2 可用 25，则 P1+P2 已覆盖目标，P3/P4 待命。
- **多层级媒体码率识别**：按优先级使用 Emby API 有效总码率 → API 文件大小/时长 → HTTP `Content-Range` 完整长度 + 时长（Emby `RunTimeTicks`；缺失时异步补查条目详情，仍缺失则通过小范围 Range 解析 MKV/MP4 容器时长，`duration_source=playback-info/item-detail/metadata-lookup/container-range`）→ 媒体轨道元数据 → 实际播放消耗自学习 → 未知码率自适应调度。支持 gzip/deflate 解码，不再因压缩的 PlaybackInfo/单片详情解析失败而直接落入固定兜底值；STRM 指针文件大小不会当作真实媒体大小。
- **未知码率不再固定追 60/80 Mbps**：`fallback_bitrate_mbps` 在智能模式中仅作为非强制初始参考；未知码率下除持续供给缺口外，还要求播放进度真实前进才允许升档，暂停/反压/无进度不会升档。拿到时长后立即重算目标并收敛多余线路；固定目标模式仍保留原有强制目标语义。
- **需求自学习与闭环调度**：只使用连续播放、进度可信、缓存量相近、排除暂停/拖动/倍速变化/起播预读/重复下载的有效样本，按 75～270 秒滑动窗口输出低/中/高置信度的估算值；未知码率下新增线路需通过验证窗口，无收益会回退并冷却，稳定后逐步排空并退出低优先级线路，高优先级恢复可及时接管。
- **恢复观察与故障切换**：高优先级线路恢复后需持续满足目标并通过观察窗口，超过基础聚合的低优先级线路才按 P4→P3 顺序退出；P1 或 P2 故障时由下一条健康已验证线路补入核心，仍保持至少两条线路共同聚合；线路失败/超时会进入冷却并立即启用下一健康线路补位。
- **区分无需求与带宽不足**：客户端反压（写阻塞）、播放暂停、路由器本地缓冲压力都不会被误判为网络不足而盲目新增线路；管理界面分别展示“客户端有序交付（近 3 秒）”“累计平均交付（含起停/反压）”“上游线路合计速率（不等于实际交付）”，没有可靠样本时显示未知/待评估，不伪造精确值。
- **统计与状态看得见**：管理面板显示媒体码率及来源、可信度、动态目标/初始参考、供给判定、下载需求状态、活动线路数、验证/退线状态、队头等待占比、反压占比、本地缓冲、学习样本与进度状态、各线路工作/待命/验证/冷却状态、配额门限、上游有效速率和本会话交付量；新增“媒体码率识别诊断”卡片显示 PlaybackInfo/单片详情捕获与解析计数；流量按稳定 NodeID 统计本次运行/今日/本月/累计并支持独立重置。
- **不保存你的账号密码**：登录和播放授权仍然由你的 Emby 服务器完成，EmbyBond 只负责转发请求与媒体数据。
- **管理面板独立认证**：敏感操作需要单独的管理员密码与会话 Cookie；与 Emby 账号完全分离，客户端仍然只需原 Emby 账号密码。

## 工作原理

```text
手机 / 电脑 / 平板 / 电视上的原生 Emby 客户端
                    │
                    │ 局域网访问，使用普通 Emby 地址
                    ▼
          路由器上的 EmbyBond（端口 8098）
                    │
   P1 + P2（永久基础聚合，共同取流）  →  P3  →  P4（仅 P1+P2 不足时按需补足）
        │             │   │   │
        └─────────────┴───┴───┘
                    ▼
             你的 Emby 服务器 / 媒体源
```

- 登录、媒体库、封面、会话、播放进度等控制类请求默认走 P1（`api_exit`，即首个启用槽位）；主线路传输失败且另一条线路可用时，仅对可安全重放的 GET/HEAD 请求自动切换（不会自动重发登录等 POST）；WebSocket 升级请求保持 Upgrade 语义，不重试。
- 视频播放请求会被拆成连续的数据块，在固定大小的滑动窗口内由当前已激活的线路按优先级下载，再按正确顺序合并为播放器能识别的普通视频响应。`legacy` 模式保持原有双/多线路固定并行轮询；`smart`/`fixed` 模式由调度器按目标带宽缺口动态分配分块任务。
- 智能/固定模式下全局分块缓冲区、在途并发和 Worker 数仍有统一上限，不随启用线路数量线性增长（最多 4 路线路共享同一份 `global_buffer_mb` 与窗口预算）。
- 只有配置在白名单内的媒体域名会被代理，且只允许 HTTPS、无 userinfo、端口合法；重定向的每一跳都会重新校验，未知地址不会被当作通用代理使用。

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
| 媒体请求返回 302 到白名单媒体域名 | 改写为本机媒体地址，进入多线路聚合/自适应调度流程 |
| 单个 HTTP Range（如 `bytes=0-1048575`、`bytes=1048576-`、`bytes=-65536`）或 HEAD | 按标准 206/200/416 语义返回；HEAD 不返回正文；`If-Range` 与 Range 一并透传并遵守源站条件语义；符合条件的请求走多线路分块 |
| 多个 Range、HLS 切片、实时转码或无法确认文件版本一致 | 自动退回单线路普通转发，不影响基本播放；源站忽略 Range 返回 200 时原样透传完整对象，绝不当作单个分块拼接 |
| 403 / 404 / 416 / 429 / 5xx | 正确返回对应状态码（429 尊重并透传 `Retry-After`），会话标记为 `upstream_error` 且不计入有效交付；401/403/404/416/429 等永久拒绝不会更换出口反复绕过授权或限流 |
| 实体一致性 | 默认 `entity_validation=strict`：必须存在一致的强 ETag（且不弱校验），并抽样比对 prefix/mid/tail 各 64 KiB 的 SHA-256；仅文件长度相同但内容不同时，排除该出口并回退单线路；分块下载中 ETag/Last-Modified/范围变化会失败而不错误拼接。可选 `entity_validation=sampled`：源站没有 ETag/Last-Modified 时，也必须由所有启用线路分别读取首/中/尾各 64 KiB 且 SHA-256 完全一致后才允许聚合；该模式无法识别播放途中源文件被替换，适合自建/对象存储等自身可控的媒体源 |
| 控制面故障 | 主线路传输失败时，仅对可安全重放的 GET/HEAD 且响应未提交的请求切换备用出口；登录等 POST 与 WebSocket 升级不自动重发，管理面板明确提示错误 |
| 一条线路变慢、失败、返回异常数据 | 自动重试或切换到已探测健康的线路；窄预算时对冲请求不抢占必选块资源；如果已经开始输出且无法保证数据正确，会中断本次响应让客户端重试 |
| 暂停、拖动进度、关闭播放 | 自动取消对应的后台下载任务，幂等释放缓冲区并归还全局预算 |

**适合的场景**：家中有 1～4 条可用线路，希望普通 Emby 客户端在播放单个视频时按自己的线路优先级获得更高吞吐或更稳的体验；智能模式下只在当前媒体码率真正需要时使用低优先级线路。

**不适合的场景**：DRM 加密内容、HLS/转码切片、需要绕过 Emby 服务器授权或限流的内容，以及把 EmbyBond 当作通用 VPN/代理使用。

## 适用平台

EmbyBond 运行在 OpenWrt 路由器上，通过 procd 服务常驻；**它不是 OpenWrt 的 ipk 插件，也不需要编译进固件**。主程序是纯 Go 静态二进制（`CGO_ENABLED=0`），不依赖路由器上的 glibc、Go 运行时或 Python。

### 支持的架构

| 架构 | 常见 OpenWrt `DISTRIB_ARCH` | 状态 | 说明 |
| --- | --- | --- | --- |
| ARM64 / aarch64 | `aarch64_cortex-a53`、`aarch64_generic` | **已实机验证，推荐** | 已在 256 MB 内存的 MT7622 路由器上完成原生客户端播放与多协议聚合验证 |
| x86_64 / amd64 | `x86_64` | 已提供构建，未实机验证 | 适合 x86 软路由；内存同样建议 ≥256 MB |
| ARMv7 / armhf | `arm_cortex-a7`、`arm_cortex-a9`、`arm_cortex-a15` | 已提供构建，未实机验证 | 32 位 ARM；建议 ≥256 MB 内存 |
| MIPSel / mipsel | `mipsel_24kc`（小端） | 已提供构建，未实机验证 | 仅适合内存 ≥256 MB 且能运行 Xray / sing-box 的设备；低内存设备不建议 |

查看路由器架构：

```sh
uname -m
grep DISTRIB_ARCH /etc/openwrt_release
```

其他架构（例如大端 MIPS、RISC-V）当前没有官方构建，可使用 Go 1.23+ 自行交叉编译：`GOOS=linux GOARCH=<arch> CGO_ENABLED=0 go build ./cmd/embybond`。

### 依赖清单

| 依赖 | 要求 | 用途 |
| --- | --- | --- |
| OpenWrt | 23.05 及以上（已实测 23.05；需要 `uci` 和 `procd`） | 系统与服务管理 |
| PassWall | 已安装并配置至少一条可用节点（最多选 4 条）；读取 `uci show passwall`，**暂不支持 PassWall2** | 为管理面板提供节点配置 |
| Xray | `/usr/bin/xray`（`xray-core` 包） | 全部所选线路均为 VLESS Reality / VMess（Xray 节点）时的多出口引擎 |
| sing-box | `/usr/bin/sing-box`（1.11+ 已测试） | 包含 Hysteria2、TUIC、sing-box 类型 VMess 或混合组合时的多出口引擎 |
| HTTPS 下载 | `ca-bundle`，以及 `wget` / `curl` / `uclient-fetch` 之一 | 一键脚本下载 GitHub Release 安装包 |
| 解包工具 | `tar`、`gzip`（OpenWrt 默认自带） | 解压安装包 |
| 存储 | `/overlay` 至少留 8 MB（主程序约 7 MB；旧程序升级备份放 `/tmp`，不占 overlay） | 安装主程序与配置 |
| 内存 | 建议整机 256 MB 及以上；安装时 `/tmp` 至少 16 MB 可用；实际占用取决于启用的线路进程数（见 `TEST_REPORT.md`） | 多线路聚合播放；内存不足会 OOM |

安装依赖（OpenWrt 23.05 使用 `opkg`；如果系统只带 `apk`，把命令换成 `apk update && apk add ...`）：

```sh
opkg update
opkg install passwall xray-core sing-box ca-bundle curl
```

说明：

- 管理面板不会修改 PassWall 的节点和规则，只读取 UCI 中的节点参数，生成 EmbyBond 自己的独立出口配置。
- `xray` 与 `sing-box` 至少要有一个；两个都装好后才能使用全部协议组合：VLESS Reality / VMess（Xray 节点）之间的任意组合走 Xray，包含 Hysteria2、TUIC、sing-box 类型 VMess 或跨引擎混合组合时走 sing-box。VMess 支持 TCP/RAW、WebSocket、gRPC、HTTPUpgrade 和可选 TLS；mKCP、XHTTP、Reality 及 TCP HTTP 伪装暂不支持，面板会隐藏这些节点。
- 节点必须位于 PassWall 的 `passwall` 配置中；其他插件（例如 PassWall2）的节点暂时无法读取。
- 还需要一个可用的 Emby HTTPS 地址，以及播放时实际重定向到的媒体域名（管理面板的“测试”会自动探测）。

## 一键安装（SSH / ttyd 通用）

SSH 和 OpenWrt 的 ttyd 网页终端本质上都是路由器的 shell，下面的命令在两者中完全相同。

### 在线一键安装（推荐）

在路由器上执行：

```sh
wget -O /tmp/embybond-install.sh https://raw.githubusercontent.com/woosphinx/EmbyBond/main/scripts/install-oneclick.sh
sh /tmp/embybond-install.sh
```

或者执行一行命令：

```sh
wget -qO- https://raw.githubusercontent.com/woosphinx/EmbyBond/main/scripts/install-oneclick.sh | sh
```

脚本会自动完成：

1. 检查是否 OpenWrt、是否 root、CPU 架构（`aarch64` / `x86_64` / `armv7l` / `mipsel`），并选择对应安装包；
2. 检查 PassWall 节点数量、`/usr/bin/xray`、`/usr/bin/sing-box`、overlay 与 `/tmp` 剩余空间；
3. 从 GitHub Release 下载 `embybond-openwrt-<arch>.tar.gz` 和 `.sha256`，校验 SHA-256；
4. 调用安装脚本；升级时保留已有 `/etc/embybond` 配置，旧程序备份到 `/tmp/embybond.bin.bak`；
5. 安装并启动 `embybond`、`embybond-exits`、`embybond-admin` 三个服务；
6. 首次打开管理面板时，直接在页面里设置管理员密码、密保问题和答案（密码和答案都只以加盐哈希保存）；升级时不会重置已有管理密码或密保问题。

如果安装后暂时不想用网页设置，也可以 SSH 登录路由器执行命令设置管理密码（从标准输入读取，不回显，不写入 shell 历史）：

```sh
embybond --set-admin-password
```

> 管理密码独立于路由器 root 密码和 Emby 账号密码，至少 8 个字符。通过面板首次设置时会同时设置密保问题，忘记密码可在登录页点击“忘记密码？”用密保答案重置；如果密保问题也没设置或答案也忘了，SSH 执行 `embybond --reset-admin-password` 清除认证文件，再回到面板重新设置。`--set-admin-password` 覆盖密码时会保留已有密保问题。

只检查、不安装：

```sh
sh /tmp/embybond-install.sh --check
```

离线安装（先在电脑下载对应架构的 `embybond-openwrt-<arch>.tar.gz` 并上传到路由器 `/tmp`）：

```sh
sh /tmp/embybond-install.sh --bundle /tmp/embybond-openwrt-arm64.tar.gz
```

指定版本（默认 `latest`）：

```sh
sh /tmp/embybond-install.sh --version v0.2.0
```

安装完成后打开管理页：

```text
http://<路由器局域网IP>:8099/
```

也可以在 OpenWrt 的 LuCI 管理页面左侧 **服务 → EmbyBond** 点击进入（v0.3.2 起安装包会自动添加菜单入口并跳转到管理面板，无需记忆端口）。

> 一键脚本只安装 EmbyBond，不会安装或修改 PassWall、Xray、sing-box；缺少依赖时会给出对应的 `opkg` / `apk` 安装命令。
> 如果路由器访问 GitHub 较慢或被拦截，请使用 `--bundle` 离线安装。
> 全新安装时也可以通过环境变量 `EMBYBOND_NODE_A` / `EMBYBOND_NODE_B` 传入两个 PassWall 节点 section ID，直接生成两条 VLESS Reality 线路；通常推荐留空，安装后在网页管理面板里选择节点。

### 手动构建与安装（高级）

需要 Go 1.23 或更高版本。

在 Windows 上（PowerShell 7）：

```powershell
git clone https://github.com/woosphinx/EmbyBond.git EmbyBond
cd EmbyBond
pwsh -File scripts/build-openwrt.ps1
# 默认生成全部四个架构；只构建单个架构：-Arch arm64
```

在 Linux / macOS 上：

```sh
git clone https://github.com/woosphinx/EmbyBond.git EmbyBond
cd EmbyBond
VER=0.3.1
SHA=$(git rev-parse --short=12 HEAD)
GOOS=linux GOARCH=arm64 CGO_ENABLED=0 \
  go build -trimpath -ldflags="-s -w -X embybond/internal/version.Version=$VER -X embybond/internal/version.Commit=$SHA" \
  -o embybond-linux-arm64 ./cmd/embybond
```

Windows 脚本会自动读取 `internal/version/version.go` 并尝试注入当前 Git 短提交号，在 `dist/` 下生成 `embybond-openwrt-<arch>.tar.gz` 及 `.sha256` 安装包。运行自动化测试：

```sh
gofmt -l cmd internal
go vet ./...
go test ./... -count=1 -timeout 10m
go test -race ./... -count=1 -timeout 15m   # 需要 CGO 与 C 编译器，建议 Linux amd64 CI 运行
```

手动安装（以 arm64 为例）：把安装包上传到路由器 `/tmp` 后执行：

```sh
mkdir -p /tmp/embybond && cd /tmp/embybond
tar -xzf /tmp/embybond-openwrt-arm64.tar.gz
cd embybond-openwrt-arm64
sh install.sh
```

安装脚本会：

- 安装 `/usr/bin/embybond`；
- 生成 `/etc/embybond/config.json` 与线路配置（仅 root 可读）；
- 安装并启用 `embybond`、`embybond-exits`、`embybond-admin` 三个 OpenWrt 服务。

如果不想使用网页管理面板，也可以在手动安装时传入两个 PassWall 节点（仅限两条 VLESS Reality）：

```sh
sh install.sh <节点A的section名> <节点B的section名>
```

先确认 PassWall 中两条 Reality 节点的 UCI section 名称（不要把节点 UUID、私钥或公钥写进命令历史或公开仓库）：

```sh
uci show passwall | grep -E '=nodes|address|tls_serverName' | head -30
```

## 网页管理面板

安装完成后，在浏览器打开：

```text
http://<你的路由器局域网IP>:8099/
```

或者登录 OpenWrt LuCI 后点击左侧 **服务 → EmbyBond**，会自动跳转到同一个管理面板。

面板首次使用直接在页面设置管理员密码和密保问题（见安装章节）；密码和密保答案只以加盐哈希保存，登录后获得随机会话 Cookie 与 CSRF 令牌，12 小时过期，退出立即失效。忘记密码时可在登录页点击“忘记密码？”回答密保问题重置；未设置密保或答案也忘记时，SSH 执行 `embybond --reset-admin-password` 后回到面板重新设置。面板会读取 PassWall 中已配置的节点（自动隐藏不支持的节点类型），你可以：

1. 在“线路池与优先级”中添加 1～4 条 PassWall 节点（支持 VLESS Reality、VMess、Hysteria2、TUIC 以及任意混合组合），用 ↑/↓ 调整 P1→P4 顺序，可勾选启用或移除；每条线路占用固定本地端口槽位 `10901` 起，未启用线路不会启动专用进程。
2. 填写 Emby 服务器协议、地址、端口、路径与本地聚合端口；选择调度模式：智能优先级（推荐，新安装模板默认）、固定目标或传统并行（兼容旧行为）；可设置安全倍率、未知码率初始参考、可选目标上限、固定目标带宽及高级时序参数。
3. 填写 Emby 账号密码并点击“测试”，面板会临时启动所有已启用线路，验证登录、媒体地址发现、每条线路的 206 Range 支持、同一区间字节一致性以及按线路并行的分块拉取；
4. 查看实时自适应状态、电视缓存保护时长、当前缓存反馈状态与最近一次升降档原因，以及按 NodeID 的流量统计，必要时按节点与统计周期（本次运行/今日/本月/累计）独立重置；
5. 点击“保存并应用”写入配置并重启服务，失败会自动回滚到修改前配置并验证旧服务恢复。

测试过程不影响当前播放；测试时的账号密码只用于本次检测，不会保存。面板也支持查看端口占用、推荐空闲端口、当前线路池与槽位状态、当前/最近播放会话的码率来源、目标、下载需求状态、各线路状态与有效贡献、电视缓存保护时长/倍率/反馈状态与折叠的调试字段，以及按 NodeID 的流量统计。`/api/state`、`/api/check-port`、`/api/apply`、`/api/test` 均要求登录会话，写操作还要求同源、JSON Content-Type、Host/Origin 校验与 CSRF 令牌；同一时间只允许一个应用或测试任务，重复请求返回 409 忙碌。局域网内首次打开面板可直接设置管理员密码与密保问题（尚未配置密码时允许一次）；密保找回接口为 `/api/forgot/question` 与 `/api/forgot/reset`，错误答案复用每 IP 登录失败限流（5 次/5 分钟锁定 5 分钟）。管理 Cookie 与 CSRF 头在转发到上游 Emby 前会被剥离，不会泄露给 Emby 服务器。

也可以直接编辑 `/etc/embybond/config.json`，至少把下面几项换成你自己的信息：

```json
{
  "listen": "0.0.0.0:8098",
  "origin": "https://你的-emby-服务器.example.com",
  "api_exit": "127.0.0.1:10901",
  "exits": [
    {"id": "node-id-1", "name": "节点一", "socks": "127.0.0.1:10901"},
    {"id": "node-id-2", "name": "节点二", "socks": "127.0.0.1:10902"}
  ],
  "media_hosts": ["你的媒体域名.example.com"],
  "mode": "smart",
  "target_mode": "balanced",
  "allocation_mode": "supplement",
  "fallback_bitrate_mbps": 80,
  "stats_file": "/var/lib/embybond/traffic-stats.json",
  "aggregate": true
}
```

然后重启服务：

```sh
/etc/init.d/embybond restart
```

> 如果只想让局域网设备访问，可以把 `listen` 改成路由器的局域网 IP（例如 `192.168.1.1:8098`），并确认路由器防火墙没有把 8098 端口开放到公网。

## 在客户端中使用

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
| `exits` | 1～4 条线路池，数组顺序即优先级 P1→P4；每项含 `id`（稳定 NodeID，用于流量统计）、`name`、`socks`、可选 `disabled`（旧配置未填 `id` 时以 `name` 代替） |
| `media_hosts` | 允许进入媒体加速流程的域名白名单；填主域名会自动包含其子域名（如 `6i6i6.com` 覆盖 `strm.6i6i6.com`），不支持通配符 |
| `media_redirect_hosts` | 可选的额外跳转域名白名单，仅在你确认媒体会再次跳转时填写 |
| `mode` | `smart`（智能码率感知优先级聚合，新安装推荐默认）、`fixed`（固定目标带宽）或 `legacy`（传统并行兼容旧行为）；**旧配置缺少该字段时默认 `legacy`，升级不会静默改变原有行为** |
| `target_mode` | 智能模式安全系数预设：`moderate`=1.2、`balanced`=1.5（默认）、`fast`=2.0、`custom`=使用 `safety_factor` |
| `allocation_mode` | 带宽分配方式：`supplement`（默认，优先补足：P1 与 P2 共同作为不限速基础聚合，P3/P4 只补基础聚合按容量估算无法覆盖的剩余缺口）、`balanced`（容量感知均衡：在 P1+P2 基础聚合之上按 Water Filling 分配，慢线路拿满容量、较快线路分摊剩余目标，仍按 P1→P4 逐级启用并通过受控排空验证退出超出基础聚合的线路）；旧配置缺省按 `supplement` 处理 |
| `safety_factor` | 自定义安全系数（0～20；为 0 时按预设 moderate=1.2 / balanced=1.5 / fast=2.0 回填，custom 留空按 1.5） |
| `max_target_mbps` | 可选目标带宽上限（Mbps），0 表示不设用户上限；仍受实际硬件、连接与全局资源预算约束 |
| `fallback_bitrate_mbps` | 无法可靠获取媒体码率时的初始参考带宽（默认 80 Mbps）。**v0.5.0 起在 `smart` 模式中它是非强制参考**，不是必须追满的目标；`fixed` 模式仍作为强制兜底/固定目标参考 |
| `fixed_target_mbps` | 固定目标模式的目标带宽（Mbps）；未填时使用 `fallback_bitrate_mbps` |
| `start_window_ms` | 起播稳定观察窗口，默认 2500 ms（允许 1000–30000） |
| `upgrade_wait_ms` | 有效吞吐持续不足后启用下一优先级线路的等待，默认 3500 ms（允许 1000–60000） |
| `recovery_observe_ms` | 高优先级恢复并足以满足目标后的持续观察退出窗口，默认 18000 ms（允许 10000–120000） |
| `cooldown_ms` | 故障/退出线路的冷却时间，默认 20000 ms（允许 1000–120000） |
| `stats_file` | 按 NodeID 的今日/本月/累计流量持久化文件；默认模板为 `/var/lib/embybond/traffic-stats.json`，空字符串关闭持久化，写入采用 tmp+rename 原子更新且仅保存稳定 ID 与计数 |
| `aggregate` | 传统并行模式（`legacy`）的兼容开关；智能/固定模式由调度器决定线路启停 |
| `chunk_size_kb` | 每个数据块的大小，范围 64–4096 KiB，推荐 512 KiB（256 MB 路由器） |
| `window_mb` | 单请求滑动窗口大小，范围 2–64 MiB，推荐 8 MiB；必须至少容纳 `exit_concurrency × 2 × chunk_size` |
| `exit_concurrency` | 每条线路同时下载的数据块数量，范围 1–8，256 MB 路由器推荐 1–4；调高会增加内存和源站压力 |
| `hedge_delay_ms` | 慢线路对冲阈值（毫秒），0–10000，默认 2000；设为 0 可关闭，对冲请求也占用全局缓冲预算 |
| `chunk_timeout_sec` | 单个数据块超时，范围 5–300 秒，推荐 30 秒 |
| `probe_timeout_sec` | 开始播放前确认媒体信息的超时，范围 5–120 秒，推荐 25 秒 |
| `mapping_ttl_sec` | 媒体映射有效期，默认 10800 秒（3 小时） |
| `max_mappings` | 媒体映射数量上限，范围 16–8192，默认 512 |
| `global_buffer_mb` | 全局媒体缓冲预算（MiB），范围 2–128，默认 12；限制所有聚合会话/对冲/重试/待写出块的合计缓冲区，不是进程 RSS 硬上限 |
| `max_active_sessions` | 最大并发聚合请求数，范围 1–16，默认 2；超出时后续请求自动回退单线路透传 |
| `entity_validation` | `strict`（默认）或 `sampled`；无强 ETag/Last-Modified 的媒体源只有设为 `sampled` 且首/中/尾采样哈希一致才聚合，详见“支持范围” |
| `log_level` | `info` 或 `warn`；日常使用推荐 `warn` |
| `tls_insecure_skip_verify` | 仅用于本地自动化测试，日常使用不要开启 |
| `cache_feedback_url` | 可选本机轮询地址（保留的旧模式）；空字符串关闭本机轮询 |
| `cache_feedback_interval_ms` | 本机轮询间隔，范围 200–10000 ms，默认 1000 ms |
| `cache_feedback_server_enabled` | 是否开启跨设备 Cache Feedback Protocol v1 HTTPS 监听器；**默认 `false`** |
| `cache_feedback_listen` | 跨设备反馈专用 HTTPS 监听地址，开启且留空时默认 `0.0.0.0:8443`；不能与主 `listen` 相同 |
| `cache_feedback_pairing_key` | 独立配对密钥，开启时至少 32 字符；只通过 `Authorization: Bearer` 发送，不写入日志或状态接口 |
| `cache_feedback_tls_cert_file` / `cache_feedback_tls_key_file` | 可选 PEM 证书/私钥路径，必须成对配置；留空时启动临时生成自签名证书并在日志输出 SHA-256 证书指纹 |
| `cache_feedback_allowed_cidrs` | 允许的来源 CIDR 数组；为空时仅允许回环、私有网段和 IPv6 链路本地地址 |
| `cache_feedback_max_body_bytes` | 反馈请求体上限，默认 16384 字节（1024–131072） |
| `cache_feedback_rate_limit_per_sec` | 每来源 IP / 每 `device_id` 每秒请求上限，默认 10（1–100） |
| `cache_feedback_max_active_sessions` | 同时有效的反馈会话上限，默认 8（1–64） |

旧版配置（没有 `global_buffer_mb` / `max_active_sessions` / `entity_validation` / `mode` 等新字段）会自动按默认 `12` / `2` / `strict` / `legacy` 读取，保持向后兼容；新安装模板已显式写入 `mode=smart`。超出资源承受能力的组合会在启动或应用配置时被拒绝并说明原因，不会静默放大窗口。v0.6.0 的跨设备反馈配置同样全部可选、默认关闭，未配置时行为与 v0.5.20 一致；协议字段、隔离/TTL/回退规则、配对步骤与安全清单见 [`docs/cache-feedback-v1.md`](docs/cache-feedback-v1.md)。

启动参数：

```text
embybond --config <配置文件路径> [--listen 地址] [--exits A,B|A|B] [--aggregate=false]
         [--check] [--version]
embybond --admin --config <配置文件路径> [--admin-listen 地址:端口] [--admin-auth-file 路径]
embybond --set-admin-password [--admin-auth-file 路径]
embybond --reset-admin-password [--admin-auth-file 路径]
```

- `--check`：只检查配置并打印摘要。
- `--version`：显示统一版本号与构建注入的 Git Commit（发行包由 CI 注入）。
- `--set-admin-password`：从标准输入读取新密码并写入加盐哈希文件，默认 `/etc/embybond/admin-auth.json`；已有密保问题会保留。
- `--reset-admin-password`：删除 `/etc/embybond/admin-auth.json`（密码与密保问题一起清除），面板立即回到首次设置；已登录的旧会话同时失效。
- `--admin`：运行网页管理面板，默认监听 `127.0.0.1:8099`；OpenWrt 服务脚本会自动绑定路由器局域网 IP。
- `--exits 节点A` / `--exits 节点A,节点B`：只用名称匹配的 1～多条已配置线路，方便对比单路/多路测速。
- `--aggregate=false`：关闭聚合，排查基础播放问题。
- 也可以用环境变量 `EMBYBOND_CONFIG` 指定配置文件路径。

## 日常管理

| 项目 | 路径或命令 |
| --- | --- |
| 程序文件 | `/usr/bin/embybond` |
| 配置文件 | `/etc/embybond/config.json`、`/etc/embybond/xray-split.json` 或 `singbox-split.json` |
| 管理认证 | `/etc/embybond/admin-auth.json`（密码与密保答案仅保存加盐哈希，权限 0600；首次在面板直接设置，或 `embybond --set-admin-password`；重置用 `embybond --reset-admin-password`） |
| 服务管理 | `/etc/init.d/embybond start|stop|restart|status` |
| 线路服务 | `/etc/init.d/embybond-exits start|stop|restart|status` |
| 管理面板服务 | `/etc/init.d/embybond-admin start|stop|restart|status` |
| 查看日志 | `logread -e embybond` |
| 详细状态 | 只允许路由器本机访问：SSH 到路由器后执行 `wget -qO- http://<路由器IP>:8098/__embybond/status`，或在管理面板查看多会话与媒体识别诊断 |
| 最小健康检查 | `http://<路由器IP>:8098/__embybond/healthz` 返回 `ok`，可匿名访问 |

> `/__embybond/status` 会暴露线路与请求统计，因此默认拒绝局域网其他设备直接访问；管理面板通过路由器本机接口读取并展示摘要。局域网客户端仍可正常使用 8098 上的全部原生 Emby API。

状态页只显示匿名统计信息，不包含账号、密码、token、Cookie、完整播放地址或媒体链接。详细分块日志最多保留最近 128 条（环形缓存），累计统计保持准确，避免长视频占用内存。

### 如何确认真的在加速

“能正常播放”不等于“带宽叠加成功”。播放时在管理面板查看最近会话（或 SSH 到路由器本机查看 `/__embybond/status`）：

- `legacy` 模式：`mode` 为 `aggregate`，必须同时满足 `dual_exit_delivered=true`（两条线路均有有效交付字节），且 `parallel_delivered=true`、`overlap_ms > 0`、`overlap_ratio > 0` 表示确实并行重叠；
- `smart` / `fixed` 模式：查看 `latest_session.adaptive` / `active_sessions[].adaptive`（管理面板“当前/最近播放会话”）：`target_mbps` 与 `target_source` 是否合理、`bitrate_mbps` 与 `bitrate_source`（`emby-api` / `file-size-duration` / `http-range-duration` / `media-metadata` / `observed-consumption` / `unknown`）、`duration_seconds` 与 `duration_source`（`playback-info` / `item-detail` / `metadata-lookup` / `container-range`）与可信度、`target_mandatory`、`demand_state`（startup/demand/backpressure/paused/local_resource）、`supply_state`、`progress_state`、`progress_advancing`、`target_met`、`upgrade_state`、`validation_exit`、`effective_mbps`/`delivered_mbps`，以及各线路 `state`（working/standby/validating/cooldown/draining）、`gate_mbps`、`effective_mbps` 和 `exit_delivered_bytes`；
- 智能模式验收规则（v0.5.13 起）：P1 和 P2 是永久基础聚合，只要健康就应同时处于 `working` 并共同产生媒体交付（`gate_state=unlimited`），不会在 P1 足够时让 P2 待命；仅当 P1+P2 仍低于动态目标时才按 P3、P4 顺序补足，超出基础聚合的线路按 P4→P3 受控退出。P3/P4 在补足模式下只携带剩余缺口配额，`gate_mbps` 约等于目标减去 P1/P2 已确认容量；故障时由下一健康已验证线路补入核心，仍保持至少两条线路共同取流；
- v0.5.13 灵敏度规则：自适应评估周期 200 ms；当 P1+P2 并发槽位全部用满、关键块等待持续且播放进度真实前进时，连续 3 个周期（约 600 ms）确认供给不足即可快速补线，不再固定等待完整升级窗口；单次慢分块、无进度上报和短暂抖动不触发快速路径。
- v0.5.10 规则：`adaptive.exits[]` 增加 `quota_limited`、`capacity_learning`、`capacity_confirmed`、`saturation_state`、`saturation_age_ms`，用于区分容量学习、配额受限、真实容量饱和、短期波动与故障状态。升档诊断会输出 `upgrade-diagnostic`，说明当前缺口、已确认的线路容量、阻塞原因；只有高优先级线路获得充分任务并完成容量/饱和确认后，才允许按 P1→P4 启用下一级线路，短期吞吐抖动不会误触发下一级。新线路收益验证只有在总有效吞吐、有序交付和队头等待占比不回退时才判定通过；仅取到流量但拖慢有序交付或抬升等待的候选会被回退并进入冷却。播放暂停、拖动、切换或退出时取消上游任务并释放缓冲，不留下活动会话或协程死锁；
- v0.5.2 规则：未知码率不再把“进度前进”当作所有场景的必要条件，新增 `demand_detail` 区分 `startup_buffer`、`normal_playback`、`seek_buffer`、`probable_stall`、`no_progress`、`paused`、`backpressure`、`local_resource`；起播/拖动重缓冲依据持续关键块等待与实际下载需求受控验证下一条线路，暂停/反压/缓存充足/无真实供给缺口不增线，仍保留故障快切。验证失败只对该线路记录 `no_benefit_until/count/last_gain` 并跳过，继续按用户优先级验证下一条健康线路；所有候选都无收益时整体冷却（视为共同瓶颈），不修改优先级。smart/fixed 模式只先验证第一条健康线路，待命线路在需要时才做实体一致性（强 ETag/长度/Range/首中尾采样）验证并去重、缓存，未验证线路不参与分块重组。授权补查仅使用与该媒体映射绑定的令牌/用户/设备指纹，同 IP 多账户不会混用，无法可靠绑定时跳过 API 补查并继续安全容器探测。STRM 指针自身大小永不算码率；取得真实 `Content-Range` 总长与可靠时长后可计算码率。容器解析严格校验 EBML/MP4 Box 结构、版本与边界，随机/截断/伪造输入只回退未知。管理端流量统计区分有效交付、探测/验证、容器探测、失败重试、对冲未用与累计实际读取（应用层口径，不等同代理计费）；
- v0.5.0/v0.5.1 未知码率规则：`bitrate_source=unknown` 时 `target_source=adaptive-reference` 且 `target_mandatory=false`，不因固定兜底目标未达成而升级；只有 `demand_state=demand`、持续供给不足达到等待窗口且 `progress_advancing=true`（20 秒内播放位置和更新时间都在前进），才逐级补线。新线路先进入 `validating`，按验证窗口确认有序交付是否改善，无收益会标记 `validate-fail` 并回退/冷却；稳定后用排空探测降低低优先级配额，确认高优先级可独立满足则退出。拿回真实时长后目标变为强制 `bitrate-aware`，若最高优先级活跃线路有效吞吐已达到目标 95%，立即释放其余线路；自适应评估由 300ms 独立后台循环驱动，客户端暂停/不读取时 `demand_state` 仍会及时更新为 `backpressure/no_demand`；
- 速率口径：面板“客户端有序交付（近 3 秒）”是近 3 秒真正写给客户端的有序媒体字节速率，用于判断播放获得的有效吞吐；“累计平均交付”含起播/暂停/反压/等待，仅作参考；“上游线路合计速率”是各线路上游实测分块吞吐之和，不等于客户端实际交付，也不自动代表带宽叠加成功；
- 客户端反压/暂停/本地缓冲受限时 `demand_state` 应为 `backpressure`/`paused`/`local_resource`，此时不应新增线路；无可靠样本时显示未知/待评估，不显示假精确值；
- 媒体码率识别诊断：`media_diagnostics` 显示 PlaybackInfo/单片详情请求数、成功、gzip 解压、解析源数与错误数，以及时长补查/容器探测的次数、最近结果（`kind=item-api/container-range`）与缓存中的媒体资料和播放进度状态数量；如 `playback_info_gzip` 有计数但 `playback_info_parsed` 为 0，可据此排查客户端 API 响应格式变化；该接口不记录认证信息或完整媒体 URL；
- 上游实际读取、冗余/重试/探测流量与交付给客户端的有效媒体流量分开统计；错误响应（403/404/429/5xx 等）不计为有效播放；
- 流量统计按稳定 NodeID 计算本次运行/今日/本月/累计，面板可针对全部节点或单节点、按周期独立重置；
- 面板在缺少可比基线时不显示“加速倍数”，只显示本会话实际有效吞吐与各线路有效速率/贡献。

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

停止后把客户端里的服务器地址改回原来的 Emby 地址即可恢复。卸载脚本不会修改 PassWall 的节点配置和原有网络设置。升级时如果保留 `/etc/embybond/config.json`，原有配置会继续使用（旧配置缺少 `mode` 时自动按 `legacy` 兼容）；旧版本程序会备份到 `/tmp/embybond.bin.bak`（内存盘，不占 overlay 空间）。升级前建议把上一稳定版本程序与 `/etc/embybond` 手工保存到 `/root/embybond-rollback-<版本>/`（例如本机从 v0.5.0 升级到 v0.5.1 前的快照为 `/root/embybond-rollback-v0.5.0/`，其中 `rollback.sh` 可一键恢复旧程序、保留当前配置并打印版本与健康检查）；确认新版正常并观察稳定后再清理更早的旧基线。

## 性能与资源建议

- **内存要求**：建议整机内存 256 MB 及以上。在 244 MB 实机上，v0.2.0 单路播放时 EmbyBond 常驻内存约 23–33 MB；v0.5.0 在 Redmi AX6S 上刚启动约 7 MB，18 秒真实播放会话结束后主进程 RSS 约 24.5 MB、管理进程约 7.3 MB；v0.5.1 首次真实播放加 48 秒探测（含暂停/恢复）后主进程 RSS 约 31.4 MB、管理进程约 9.8 MB，系统可用内存约 43.9 MB；64–128 MB 的路由器不建议运行。
- **低内存路由器（256 MB）建议参数**：`chunk_size_kb=512`、`window_mb=8`、`exit_concurrency=4`（或 2）、`global_buffer_mb=12`、`max_active_sessions=2`、`hedge_delay_ms=2000`。以上为首轮验证建议值，不是最终最优参数；`global_buffer_mb` 只是媒体缓冲区预算，不包含 Go 运行时、线路进程与连接开销，不能当作整个进程 RSS 上限。`entity_validation` 建议：媒体源提供强 ETag 时用默认 `strict`；自建 Emby/对象存储确认不返回 ETag 时，在管理面板“无 ETag 媒体源的实体校验（高级）”选择 `sampled`（或配置 `"entity_validation": "sampled"`），否则会按安全策略只走单线路。
- **全局内存控制**：v0.3.x 不再按整部视频总块数预建 Channel；聚合只使用固定大小的滑动窗口与有界全局缓冲池，播放器断开、拖动、错误、对冲取消都会归还预算。实际并发槽位数和 Worker 数还会被 `global_buffer_mb / chunk_size_kb` 进一步封顶，避免“预算只能放 2 块但窗口有 8 个槽”时慢首块与后续块互相等待造成死锁。缓冲区峰值、上限与当前使用量可在管理面板或状态中查看（`buffer.limit_bytes/used_bytes/peak_bytes`）。
- **并发限制**：超过 `max_active_sessions` 的聚合请求会自动回退为单线路透传，避免路由器内存被多个 4K 原盘会话同时耗尽。
- **CPU 占用较轻**：v0.2.0 测速时两个相关进程合计平均约占整机 CPU 的 11%，峰值约 17.7%，温度仅小幅上升；v0.3.1 尚未重新做 30 分钟 CPU/温度长测。
- **多个视频同时播放**：内存是主要限制。256 MB 路由器建议保持 `max_active_sessions` 为 1–2；如果经常有多人同时播放，建议使用 512 MB 或以上内存的路由器。
- **播放器会预读**：部分客户端会提前缓存后续内容，实际消耗流量可能高于视频本身大小；如果使用有流量限制的网络，请留意客户端预读设置。
- **速度上限取决于源站**：如果播放源本身的并行下载能力有限，增加线路也不一定继续提速；v0.3.x 的公平对照实验（同总并发数下单/双线路）尚未在路由器上执行，旧 v0.2.0 数据不能替代公平对照结论。

## 隐私与安全

- EmbyBond **不保存**你的 Emby 账号、密码或播放 token；这些信息仍由客户端与 Emby 服务器按原有流程处理。管理面板登录测试使用的 Emby 账号密码只用于当次检测，不写配置、不写日志。
- 管理面板使用独立管理员密码（PBKDF2-HMAC-SHA256，10 万次迭代，随机盐，仅存哈希，文件权限 0600）、自设密保问题（答案同样只存加盐哈希，不存明文）、随机会话令牌（12 小时过期、退出立即失效）、CSRF 令牌、Host/Origin/Content-Type 校验、每 IP 登录/密保失败限流（5 次/5 分钟锁定 5 分钟）、64 KiB 请求体上限与请求超时，并对应用/测试操作做互斥（409 忙碌）。管理凭据不会转发给上游 Emby。
- 日志、错误信息与管理面板输出会进行结构化脱敏：移除控制字符，URL 仅保留 `scheme://host/[redacted]`，对密码、Token、Cookie、UUID、长随机串、节点私钥/密码等做模式与已知值双重替换，不再仅靠截断。
- 媒体映射只保存在内存中，有有效期和数量上限；未知映射、非法域名、非 HTTPS、含 userinfo、非法端口及重定向每一跳的越权域名都会被拒绝，不会成为开放代理。外部媒体请求只带必要请求头（Range/If-Range/User-Agent/Accept-Encoding），不转发 Emby 凭据。
- 媒体域名白名单按域名匹配并自动包含其子域名（不接受通配符），不会自动信任无关域名；管理面板“测试”发现的媒体域名需要你在应用时确认后才会写入 `media_hosts`，不会静默永久信任。
- 配置应用采用事务式备份/回滚；任何写入、线路重启、代理重启或健康检查（`/__embybond/healthz` 返回 200 `ok`）失败都会恢复旧文件并重启旧服务；回滚中任一步失败会明确提示失败原因与手动恢复命令，不会伪称回滚成功。
- 详细状态接口仅限路由器本机访问；`/__embybond/healthz` 仅返回存活状态。
- v0.6.0 跨设备缓存反馈默认关闭；开启后专用 HTTPS 监听器只提供 `POST /__embybond/cache-feedback/v1`，不挂载 status/control/管理端，局域网非回环明文请求返回 426；强制配对密钥、来源白名单、请求体/频率/活跃会话上限，3 秒本地单调有效期，任何失效或会话不匹配都会回退独立调度且不中断播放。状态接口与日志不会输出配对密钥、Cookie、Token 或完整媒体 URL。
- 请勿把 8098 / 8099 / 8443 端口直接暴露到公网；管理面板当前为局域网 HTTP，如需外网管理请通过 HTTPS 反向代理或 VPN/SSH 隧道。
- 仓库中不包含任何真实账号、密码、token、节点密钥、服务器地址、媒体域名或个人配置；本地私有配置与构建产物均不会提交。

## 常见问题

**1. 能登录、能看媒体库，但一点播放就失败或没有走加速？**  
在管理面板查看最近会话，或 SSH 到路由器本机查看 `http://<路由器IP>:8098/__embybond/status` 的 `recent_events`。如果媒体跳转的模式是 `passthrough`，通常说明播放地址不在 `media_hosts` 里、跳转地址不是 HTTPS、实体版本不一致（检查是否是无 ETag 源站且仍为 `entity_validation=strict`），或者当前请求超出了 `max_active_sessions`。请只添加实际使用的媒体域名，不要填写不必要的通配范围。

**2. 能播放，但速度没有明显提升、只有 P1 工作，或媒体码率显示未知？**  
先确认当前模式：`smart` 模式下 P1 和 P2 应同时工作并共同聚合，只有在 P1+P2 仍不足时才会按顺序启动 P3/P4；如果只有 P1 有交付，先检查 P2 是否启用、健康、验证通过。需要更多吞吐可把目标策略改为更高安全系数或固定目标，或查看 `latest_session.adaptive.reason`。媒体码率显示未知时，先看管理面板“媒体码率识别诊断”卡片：PlaybackInfo/单片详情是否收到并解析（gzip 压缩也会自动解码），HTTP Range 是否提供了完整长度和时长；诊断只展示计数与状态，不记录认证信息或完整媒体 URL。未知码率会按 `adaptive-reference` 非强制参考运行，只有真实持续供给不足才补线。若目标未达成且低优先级线路未启用，检查线路服务 `xray-split.json`/`singbox-split.json`、线路状态是否处于冷却、以及 `demand_state` 是否被识别为 `backpressure`/`paused`/`local_resource`。若所有线路都在工作但速度仍上不去，瓶颈通常在上游媒体服务器的并行能力、源站限速或宽带本身。

**3. 路由器内存紧张或播放卡顿？**  
查看管理面板的内存预算使用量与峰值，确认未超过 `global_buffer_mb`；把 `max_active_sessions` 降到 1 或 2、`global_buffer_mb` 保持在 12 MiB 左右，必要时减少启用线路数（每减少一条可省下一个独立线路进程）或把 `exit_concurrency` 降到 2、`window_mb` 保持 8 MiB（需满足校验约束）；然后重启服务并观察 `logread -e embybond` 与系统剩余内存。多线路共享同一全局缓冲/并发上限，不会按线路数成倍增长媒体缓冲。若出现 409 忙碌提示，说明已有测试或应用任务在运行，稍后重试即可。

**4. 管理面板登录或升级后打不开？**  
- 首次安装：直接打开管理面板设置管理员密码和密保问题；升级不会重置密码或密保。忘记密码时在登录页点击“忘记密码？”用密保答案重置；密保问题也未设置或答案忘记时，SSH 执行 `embybond --reset-admin-password` 清除认证文件，再回到面板重新设置。
- 登录失败过多被锁定：等待 5 分钟，或从路由器本机用 SSH 操作。
- 升级后原来的状态页链接打不开：`/__embybond/status` 只允许路由器本机访问，请使用管理面板查看会话摘要，或 SSH 到路由器后访问 `http://<路由器IP>:8098/__embybond/status`。

**5. 安装或启动失败？**  
依次检查：

```sh
/etc/init.d/embybond status
/etc/init.d/embybond-exits status
/etc/init.d/embybond-admin status
logread -e embybond
```

确认 `/usr/bin/embybond`、`/usr/bin/xray`（或 `/usr/bin/sing-box`）、`/etc/embybond/config.json`、`/etc/embybond/xray-split.json` 或 `/etc/embybond/singbox-split.json` 都存在，并且配置文件里的 `origin`、`media_hosts` 已替换成真实值。

**6. 重启路由器后会自动运行吗？**  
安装脚本会启用开机自启。升级后首次部署建议重启一次路由器，再访问状态页确认服务正常。

**7. 当前不支持或尚未验证的场景**
- HLS / DASH 切片、实时转码、DRM 加密内容、未发生外部 302 跳转的直出媒体：不会启用多线路聚合，只做单线路透传。
- 源站没有可靠强 ETag 时默认走安全的单线路回退，不尝试凭文件长度猜测内容一致；仅当管理员明确选择 `entity_validation=sampled` 时，才允许在首/中/尾采样哈希一致的前提下启用多线路，且播放中无法发现源文件被原位替换。
- 公网暴露、HTTPS 管理面板、多实例集群、PassWall2 节点读取不支持。
- v0.3.1 已通过本地模拟源自动化测试、GitHub Actions Race Detector 与多架构交叉编译，并在真实 ARM64 OpenWrt 路由器上用独立端口完成管理端认证、真实双线路 2 MiB 聚合拉取（隔离实例 RSS 约 14.8 MB）验证；**生产 8098 正式切换、30 分钟原生客户端长测与同总并发数公平带宽对照实验**尚未完成，不能引用旧 v0.2.0 数据替代。
- 不同服务器、不同媒体资源的提速不同；项目不承诺固定 Mbps 或固定加速倍数。

更多测试数据和限制说明见 [TEST_REPORT.md](TEST_REPORT.md)。

## 许可证

MIT License，详见 [LICENSE](LICENSE)。

