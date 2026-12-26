# EmbyBond 实测与兼容性说明

适用版本：EmbyBond v0.3.0（自动化测试）与 v0.2.0（历史实机实测，仅作历史基线）  
说明范围：家庭网络环境下的速度、数据完整性、客户端使用与资源占用。本文不包含设备型号、地理位置、线路服务商、服务器域名、账号信息、媒体名称或个人配置。

## v0.3.0 整改验证（本地模拟环境，2026-12-26）

本节是 v0.3.0 代码的**新**测试结果，不沿用 v0.2.0 的实机结果。测试在开发电脑上使用本地 HTTPS 模拟 Emby 源、可控 Range 媒体源与模拟 SOCKS 出口完成；未使用真实 Emby 账号、节点密钥或媒体签名地址。

### 测试命令与结果

| 项目 | 命令 | 结果 |
| --- | --- | --- |
| 格式化检查 | `gofmt -l cmd internal` | 通过（无输出） |
| 静态检查 | `go vet ./...` | 通过 |
| 全部自动化测试 | `go test ./... -count=1 -timeout 240s` | 通过：`internal/admin`、`internal/config`、`internal/passwall`、`internal/proxy` 全部 ok（proxy 约 37–38 秒） |
| Race Detector | `go test -race ./... -count=1` | 本地 Windows 环境无 C 编译器（`gcc` 不可用，CGO 关闭），未在本机执行；已配置 `.github/workflows/ci.yml` 在 Linux amd64 上执行 `go test -race ./...` 与 20 次并发重复，需以该 CI 结果为准 |
| 多架构交叉编译 | CI 中执行 arm64 / amd64 / armv7(7) / mipsle(softfloat) | 在 GitHub Actions 中验证；本地 Windows 可构建 arm64/amd64/armv7/mipsle |

### P0 验收证据（自动化测试名）

| 任务 | 测试覆盖 | 状态 |
| --- | --- | --- |
| P0-1 管理端安全 | `TestAdminAnonymousCannotReadOrMutate`（匿名 401/403、文件不被写入）；`TestAdminPasswordHashAndSetupOnlyLoopback`（首次设置仅回环、无明文密码）；`TestAdminLoginSessionCSRFAndGuards`（登录/锁定/过期/登出、CSRF、Host/Origin/Content-Type、64 KiB 上限、非法 JSON、409 忙碌）；`TestAdminLogSanitization`（密码/Token/Cookie/UUID/签名 URL 脱敏）；`TestWebSocketUpgradeAndAdminCredentialIsolation`（管理 Cookie/CSRF 不转发上游、无关 Cookie 保留）；管理端与 Emby 认证分离 | 已修改并通过本地测试；真实路由器未重测 |
| P0-2 全局内存控制 | `TestSlidingWindowLargeFilesMemory`（10/50/100 GiB 模拟文件，读 8 MiB；全局预算 4 MiB，实测峰值 2–2.5 MiB，结束后归零）；`TestSmallGlobalBudgetNoDeadlockAndChunkLogRing`（64 KiB 块、2 MiB 全局预算、10 MiB 请求 160 块无死锁，分块日志环形上限 128）；`TestLargeFileCancelSeekAndConcurrency`（读 8 MiB 后取消、双并发聚合会话、连续 100 次 Seek/取消，预算归零）；`TestBufferOwnershipDoubleRelease`（重复释放幂等）；`TestConfigValidationRejectsUnsafeTuning` 等 | 已修改并通过本地模拟测试；256 MB 实机 RSS 未重测 |
| P0-3 并发安全 | `TestStatusConcurrentMappingChurn`（8 goroutine 创建/删除/过期映射、注册/结束会话、状态读取与 JSON 编码同时执行）；本地普通测试通过；Race 结果以 CI 为准 | 已修改并通过普通测试；Race 待 CI |

> 10/50/100 GiB 大文件测试只声明长度并按区间生成确定性字节，不生成真实 100 GiB 文件，因此耗时仅代表模拟环境，不代表真实网络吞吐。全局预算仅统计应用层媒体缓冲（下载中、待写出、预取、对冲/重试、等待写出），不等于整个进程 RSS 上限。

### P1 验收证据

| 任务 | 测试覆盖 | 状态 |
| --- | --- | --- |
| P1-4 HTTP 与故障回退 | `TestIfRangeAndHeadFallback`（If-Range/Range 透传、HEAD 无正文）；`TestHTTPErrorStatusesAndStats`（403 506 字节正文、429 带 Retry-After、500 均返回原状态、`upstream_error`、不计交付、错误正文计入 error_bytes、无出口重试放大）；`TestHTTPRangeEdgeCasesAndPassthroughSafety`（404、416+Content-Range、多 Range 透传、源站忽略 Range 返回 200 完整对象不拼接）；`TestSameLengthDifferentContentFallsBackSafely`（同长度同 ETag 类型但中段字节不同，抽样 SHA-256 发现并回退单线路）；`TestExternalHeadersIfRange`（不转发 Cookie/X-Emby-Token） | 已修改并通过本地测试；ETag 在分块中途变化由 `tryChunk` 校验失败中止（代码路径已覆盖到 ETag/Last-Modified/Content-Range/长度不一致即失败；未单列独立测试） |
| P1-5 统计准确性 | `TestOverlapMSRequirements`（测试 A：仅 A 两个嵌套区间重叠=0；测试 B：A 活跃 100 ms、B 活跃 100 ms、双线路重叠 50 ms、比例 0.5；零分母=0）；`TestHTTPErrorStatusesAndStats`（错误正文不计交付）；对冲输掉计入 discarded/HedgeBytes 不算失败；面板展示字段与后端对齐 | 已修改并通过本地测试；尚未在真实双线路下重新测速 |
| P1-6 WebSocket 与控制面故障恢复 | `TestWebSocketUpgradeAndAdminCredentialIsolation`（原生 TCP 握手 101 + 双向原始字节回显 + 关闭）；`TestAPIFailoverTransportSafety`（GET 传输失败切备用；POST 与 Upgrade 请求绝不重试） | 已修改并通过本地测试；真实客户端 WebSocket 长连未重测 |
| P1-7 工程与配置回滚 | `TestAdminRollbackFailureIsReportedAndRestoresConfig`（无 init 服务时应用失败：旧配置恢复、明确报告“回滚失败”与旧线路/旧代理失败）；`TestAdminBackupAndRestoreFileErrors`（目录备份失败、恢复失败、缺失文件容忍）；`TestAdminVersionMatchesUnifiedVersion`；CI 配置 gofmt/vet/test/race/交叉编译；Release 从 `internal/version/version.go` 读取版本并注入 ldflags | 已修改并通过本地测试；回滚健康检查使用真实本地 HTTP 与 TCP 端口，未在路由器上制造破坏性故障 |
| P2-8 播放性能与公平带宽实验 | 未执行 | 本轮按用户要求优先 P0/P1，尚未开始 P2；不引用旧数据作为 v0.3.0 结论 |

### v0.3.0 已知限制与未完成项

- 路由器实机切换、真实 PassWall 节点下 30 分钟播放、温度/内存/CPU 复测尚未执行；需要用户授权维护时段，未改动路由器现有 PassWall、默认路由或防火墙。
- 生产构建的 `go test -race` 以 GitHub Actions 结果为准，本机环境不支持 CGO。
- 媒体域名白名单目前通过管理面板测试发现后需管理员点击应用确认写入，未实现单独的“待确认域名队列”。
- 管理面板为局域网 HTTP；远程访问需 SSH 隧道、VPN 或 HTTPS 反向代理。
- 控制面自动故障切换仅覆盖可安全重放的 GET/HEAD 且主线路存在另一 SOCKS 出口；登录等 POST 失败时不会自动重发，需要客户端重试。

---

## v0.2.0 历史实机实测（保留作基线，不代表 v0.3.0 已实机验证）

适用版本：EmbyBond v0.2.0

## 一、结论摘要

| 测试项目 | 结果 | 说明 |
| --- | --- | --- |
| 两条独立线路分别连通 | 通过 | 每条线路都能正常访问同一个 Emby 服务器 |
| 单个视频流双线路分块下载 | 通过 | 同一次播放请求被拆成多个数据块，两条线路分别承担了不同区间 |
| 下载数据完整性 | 通过 | 单线路与双线路下载同一段数据后，SHA-256 完全一致 |
| 单视频流速度提升 | 通过 | 双线路平均约 16.9 Mbps，较快单路约 9.9 Mbps，约 1.7 倍；另一次测试约 22.0 Mbps，约 2.2 倍 |
| 原生客户端播放 | 通过核心链路 | 通过路由器地址完成登录、媒体库访问、实际播放和进度回报；单个会话约 23 Mbps，两条线路均有贡献 |
| 一条线路变慢时的处理 | 通过 | 自动化模拟测试中，慢线路不会拖死播放，另一条线路可以完成传输 |
| 线路失败自动重试/切换 | 通过 | 自动化测试覆盖了 500 错误、ETag 变化、忽略 Range 等异常情况 |
| 安装和开机自启配置 | 已完成 | 程序与两个后台服务已安装并设为开机自启；尚未实际重启路由器验证 |
| 路由器性能影响 | 可控 | 测速期间插件合计平均约占整机 CPU 的 11%，峰值约 17.7%；常驻内存约 45–56 MB；单路播放稳定，多路并发需注意内存 |

## 二、测试环境（已脱敏）

- 一台 ARM64（aarch64）OpenWrt 家用路由器，内存 256 MB。
- 两条相互独立的网络线路，均能访问同一个 Emby 服务器。
- 一台运行 Windows 的普通桌面电脑，用于自动化测试和原生客户端验收。
- 一条由测试者自行授权访问的普通视频文件；不在本文披露媒体名称、服务器名称、账号或播放链接。

测试过程中未尝试绕过上游服务器的授权、403 限制或带宽限制。

## 三、速度与数据完整性

测试方法：对同一段视频的同一 32 MiB（33,554,432 字节）范围，分别用线路 A、线路 B、线路 A+B 各测试两轮，比较耗时、速度以及下载文件的 SHA-256。

| 模式 | 两轮速度（Mbps） | 平均速度（Mbps） |
| --- | --- | --- |
| 仅线路 A | 10.25 / 9.63 | 9.94 |
| 仅线路 B | 7.22 / 6.09 | 6.65 |
| 线路 A + B | 18.08 / 15.64 | 16.86 |

- 双线路相对较快单路的平均提升约为 **1.70 倍**。
- 另一次较早的同环境测试中，线路 A 平均约 10.11 Mbps，线路 B 平均约 8.05 Mbps，双线路平均约 21.98 Mbps，提升约 **2.17 倍**。
- 两次测试的差异说明真实网络和上游服务器速度会随时间波动；本项目不承诺固定速度或固定倍数。
- A 单路、B 单路、A+B 双线路下载得到的 32 MiB 数据 SHA-256 完全一致，证明双线路合并没有造成字节错位、重复或缺失。
- 双线路聚合时每轮 64 个数据块全部成功，0 失败、0 重试；两条线路都实际下载了不同区间的数据。

### 为什么没有达到“千兆”或“百兆”

在当前测试环境中，两条线路各自的单连接速度并不高，而媒体服务器对多连接并发的支持也存在上限。测试中：

- 线路 A 单独 4 并发约 16 Mbps，线路 B 单独 4 并发约 16 Mbps，两条线路合计 8 并发约 21 Mbps。
- 纯线路测速可以明显高于媒体下载速度，说明主要瓶颈在媒体服务器的并发下载能力，而不是路由器 CPU 或内存。

因此，实际提升幅度取决于你的上游 Emby 服务器、媒体源和宽带条件；EmbyBond 的作用是把两条可用线路的并行能力合并给一个视频流，而不是凭空创造带宽。

## 四、原生客户端播放验证

- 使用普通 Windows 桌面 Emby 客户端，通过 `http://<路由器局域网IP>:8098` 登录。登录、媒体库加载、封面和会话请求均正常。
- 播放时客户端仍使用原有的 Emby 账号和密码，没有设置额外代理，也没有修改客户端程序。
- 实际播放的一个视频会话持续约 91.8 秒，向客户端交付 251.5 MiB 数据，平均有效吞吐约 23.0 Mbps。
- 该会话中：
  - 线路 A 承担约 160.5 MiB；
  - 线路 B 承担约 91.0 MiB；
  - 数据块成功 503 个，失败 0 个，重试 0 个；
  - 两条线路存在明显的并行下载时间重叠。
- 播放进度从 9% 更新到 11%，关闭客户端后播放进度成功回传到 Emby 服务器，说明控制面转发正常。
- 关闭客户端后，后台下载任务自动结束，没有残留会话。
- 播放器自身的预读机制会产生额外流量：本次会话除实际播放内容外，还额外预读了约 252 MiB。使用流量卡或计费网络时，请在客户端中限制预读或缓存大小。

### 尚未完成的人工界面验收

以下项目没有通过界面逐项人工点验，但对应的底层逻辑已通过自动化测试：

- 在客户端界面中暂停/恢复、前后拖动进度、切换字幕或音轨；
- 播放过程中手动断掉其中一条线路后继续播放；
- 其他操作系统客户端和电视端客户端的界面操作。

这些项目属于客户端交互与真机兼容性验证，不代表服务端协议不支持。标准 Emby HTTP API、WebSocket 和 206 响应均可正常通过本项目转发。

## 五、自动化测试覆盖

自动化测试命令：

```sh
go test ./... -count=1
```

当前版本共有 12 个自动化测试，覆盖：

- HTTP Range 解析：普通范围、开放结尾、后缀范围、越界 416、多范围回退；
- 单个视频流分块下载与有序合并；
- 两条线路内容一致性校验；
- 某条线路返回 500、忽略 Range、文件版本变化时的自动重试与回退；
- 一条线路极慢时，另一条线路接管且不把正常取消计为失败；
- 线路 B 完全卡住时，按阈值启用对冲请求，避免慢线路拖住播放；
- 关闭聚合时只走单线路；
- 未知媒体映射、非授权客户端 IP、过期映射的安全拦截；
- 多个播放会话并发时的独立性；
- 客户端取消播放后的资源释放；
- 聚合结果逐字节一致。

其中“慢线路不阻塞播放”测试中，把线路 B 限速到极低速度后，完成 1 MiB 聚合并通过哈希校验，耗时约 0.12 秒，线路 A 完成了全部字节传输，失败和重试均为 0。

## 六、路由器资源占用

测试条件：一条视频流以双线路聚合方式持续下载约 11 秒。

| 指标 | 结果 |
| --- | --- |
| 整机双核 CPU 平均占用 | 约 26–28% |
| 整机 CPU 峰值 | 约 38.6% |
| EmbyBond 进程平均占用 | 整机约 5.9%（峰值约 9.9%） |
| 专用线路进程平均占用 | 整机约 5.1%（峰值约 7.9%） |
| 两个进程合计平均占用 | 整机约 11%（峰值约 17.7%） |
| 路由器温度 | 由约 35°C 升至最高约 37.4°C |
| EmbyBond 常驻内存 | 约 23–33 MB |
| 加上专用线路进程后的总常驻内存 | 约 45–56 MB |
| Swap 使用 | 没有增加 |

结论：

- 对 256 MB 内存的 ARM64 路由器，**单路视频聚合播放**的资源余量足够，CPU 和温度都不是主要问题。
- **内存是主要限制**：如果一个家庭同时有多路高码率视频走聚合，或者还运行了较多其他插件，建议升级到 512 MB 或以上内存，并适当降低 `window_mb`、`exit_concurrency`。
- 程序二进制约 6.2 MB；OpenWrt 安装包约 2.4–2.8 MB；安装前建议预留约 8–20 MB 可用存储空间。

## 七、安装与开机自启状态

- 已安装 `/usr/bin/embybond` 以及配套配置文件。
- 已安装 `embybond`、`embybond-exits` 和 `embybond-admin` 三个 OpenWrt 后台服务，并设置为开机自启。
- 服务运行时监听局域网 8098 端口；专用线路进程只监听本机回环地址，不对外暴露。
- 原有代理插件的进程、端口和配置没有改动，正常上网不受影响。
- **尚未实际重启路由器验证开机自启**：目前只确认了启动脚本和开机自启配置存在且服务正在运行。首次部署后建议自行重启一次路由器，并打开状态页确认服务恢复。

## 八、已知限制与未验证项

| 项目 | 当前状态 |
| --- | --- |
| 暂停/恢复、拖动进度、字幕/音轨切换的界面操作 | 未逐项人工验证；底层 Range、取消与回退已有自动化测试覆盖 |
| 真实断开一条线路后的客户端续播 | 仅通过自动化模拟故障验证；未手动断开真实线路测试 |
| 电视端及其他系统客户端 | 未逐一实测；它们只要支持标准 Emby 服务器地址即可按同样方式使用 |
| 路由器重启后的开机自启 | 已配置，未实际重启验证 |
| 100 Mbps 级别单流加速 | 不承诺；受上游媒体服务器和线路并发能力限制 |
| HLS 切片、实时转码、多 Range 请求 | 自动回退为单线路普通转发，不做多线路聚合 |
| 所有媒体类型和所有客户端界面 | 不保证完全覆盖 |

## 九、如何自行确认加速是否生效

播放视频时访问：

```text
http://<你的路由器局域网IP>:8098/__embybond/status
```

查看 `recent_sessions` 中最新的播放会话：

- `mode` 为 `aggregate`：当前走的是聚合模式；
- `exits.A.chunks_ok` 和 `exits.B.chunks_ok` 都大于 0：两条线路都参与了下载；
- `overlap_ratio` 大于 0：两条线路确实有并行工作；
- `chunks_failed`、`retries` 为 0 或很少：线路稳定；
- `delivered_mbps`：本次会话的实际平均速度。

如果只有一条线路的 `chunks_ok` 大于 0，或者 `mode` 是 `passthrough`，说明当前没有成功启用双线路聚合。不要仅凭“视频能正常播放”判断带宽叠加成功。

## 十、复现测试

- 运行自动化测试：在仓库根目录执行 `go test ./... -count=1`。
- 查看运行状态：打开 `http://<你的路由器局域网IP>:8098/__embybond/status`，或登录路由器执行 `wget -qO- http://127.0.0.1:8098/__embybond/status`。
- 单线路对照：使用 `--exits A` 或 `--exits B` 启动程序，或临时只保留一条线路；双线路使用默认配置或 `--exits A,B`。
- 安装、配置和卸载方法见 [README.md](README.md)。

## 十一、v0.2.0 管理面板与多协议聚合验证

在 OpenWrt 路由器上通过网页管理面板（`http://<路由器局域网IP>:8099/`）完成以下真实验证：

- 面板可从 PassWall 自动读取节点并隐藏不支持的 vmess 节点，支持 VLESS Reality、Hysteria2、TUIC 以及任意两种混合组合；
- 通过面板的“测试”接口临时启动独立线路，以下组合均通过：Hysteria2 + TUIC、TUIC + TUIC、Hysteria2 + VLESS Reality、TUIC + VLESS Reality、VLESS Reality + VLESS Reality；
- 每种组合都验证了：两条线路分别连通 Emby、账号登录成功、发现外部媒体域名、两条线路均返回 HTTP 206 Range、同一区间 64 KiB 内容 SHA-256 一致、两条线路并行拉取；
- 通过面板“应用”切换到 Hysteria2 + TUIC（sing-box 双线路）后，真实 8098 代理对 2 MiB Range 请求返回完整 206，状态页显示线路 A 与线路 B 分别完成 3 个和 1 个数据块（1.5 MiB + 0.5 MiB），随后可正常切回 VLESS Reality（xray 双线路）；
- 路由器可用内存约 58 MB 的场景下，服务运行期间代理进程常驻 RSS 约 14 MB，临时测试进程结束即回收。

### 一键安装与多架构发布验证

- GitHub Actions 工作流 `Build OpenWrt release` 已成功执行：`go test ./...` 通过，并依次构建 `arm64`、`amd64`、`armv7`、`mipsle` 四个架构的 OpenWrt 安装包及对应 `.sha256`。
- Release `v0.2.0` 已发布上述 4 个架构的安装包与校验文件。
- 在 ARM64（aarch64_cortex-a53）OpenWrt 路由器上通过 SSH 执行：
  - `wget -O /tmp/embybond-install.sh https://raw.githubusercontent.com/woosphinx/EmbyBond/main/scripts/install-oneclick.sh`
  - `sh /tmp/embybond-install.sh`
- 一键脚本自动识别架构为 `aarch64 -> arm64`，检测到 `xray`、`sing-box`、`curl`、35 个 PassWall 节点、overlay 约 13 MB 可用、`/tmp` 约 96 MB 可用；下载 `embybond-openwrt-arm64.tar.gz` 并通过 SHA-256 校验后完成安装。
- 升级安装保留了已有 `/etc/embybond/config.json`；安装后 `embybond`、`embybond-exits`、`embybond-admin` 全部为 `running`，管理页 `:8099` 返回正常页面。
- 安装后回归播放模拟：登录 200、媒体映射成功、两个 128 KiB Range 与一个 2 MiB Range 全部返回正确 206；2 MiB 会话 `mode=aggregate`，线路 A 与线路 B 各承担 2 个数据块（各 1,048,576 字节），失败 0、重试 0，进程 RSS 约 14 MB。
- 四个架构中仅 `arm64` 完成实机安装与播放回归；`amd64`、`armv7`、`mipsle` 已成功交叉构建并发布，尚未在对应硬件上实测。

> 本文所有数据均为特定测试环境下的实测结果，网络状况、服务器负载和客户端行为都会影响最终体验，不构成长期速度保证或服务等级承诺。