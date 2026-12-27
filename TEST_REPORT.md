# EmbyBond 实测与兼容性说明

适用版本：EmbyBond v0.3.1（自动化测试 + 路由器隔离实例验证）与 v0.2.0（历史实机实测，仅作历史基线）  
说明范围：家庭网络环境下的速度、数据完整性、客户端使用与资源占用。本文不包含设备型号、地理位置、线路服务商、服务器域名、账号信息、媒体名称或个人配置。

## v0.3.1 整改验证（本地模拟 + 路由器隔离实例，2026-12-26）

本节是 v0.3.1 代码的**新**测试结果，不沿用 v0.2.0 的实机结果。本地测试在开发电脑上使用本地 HTTPS 模拟 Emby 源、可控 Range 媒体源与模拟 SOCKS 出口完成；路由器验证使用独立端口（不替换 8098 生产服务、不改动 PassWall）。均未在公开材料中使用真实 Emby 账号、节点密钥或媒体签名地址。

### v0.3.1 相对 v0.3.0 的修复

- **滑动窗口/全局预算死锁修复**：`aggregate()` 的槽位数与 Worker 数现在同时受 `global_buffer_mb / chunk_size_kb` 上限约束；新增 `TestBudgetSmallerThanWindowDoesNotDeadlock`（窗口 8 槽、并发配置 4×2=8 Worker、全局预算仅 2 个 1 MiB 块，连续 3 次 6 MiB Range 全部 206 且字节校验通过）。
- **无强 ETag 媒体源的可选采样校验**：新增配置 `entity_validation`（默认 `strict`；可选 `sampled`）及管理面板高级选项。`sampled` 仍要求两条线路分别读取首/中/尾各 64 KiB 且 SHA-256 一致；新增 `TestETaglessOriginStrictAndSampledModes`（`strict` 无 ETag 回退单线路；`sampled` 无 ETag 聚合成功；`sampled` 同长度但中段内容不同的出口被排除）和 `TestEntityValidationMode`。
- **管理面板测试与生产行为一致**：`/api/test` 依据所选 `entity_validation` 判断；`strict` 下无强 ETag 会提示改用 `sampled`，避免“测试说支持、生产却单线路”。

### 测试命令与结果

| 项目 | 命令 | 结果 |
| --- | --- | --- |
| 格式化检查 | `gofmt -l cmd internal` | 通过（无输出） |
| 静态检查 | `go vet ./...` | 通过 |
| 全部自动化测试 | `go test ./... -count=1 -timeout 240s` | 通过：`internal/admin`、`internal/config`、`internal/passwall`、`internal/proxy` 全部 ok（proxy 约 36 秒） |
| Race Detector | `go test -race ./... -count=1` | 本地 Windows 无 C 编译器；由 GitHub Actions Linux amd64 CI 执行（含 20 次并发压力重复），结果见仓库 Actions |
| 多架构交叉编译 | CI 执行 arm64 / amd64 / armv7(7) / mipsle(softfloat) | 由 GitHub Actions 验证；本地 Windows 可构建 arm64/amd64/armv7/mipsle |

### P0 验收证据（自动化测试名）

| 任务 | 测试覆盖 | 状态 |
| --- | --- | --- |
| P0-1 管理端安全 | `TestAdminAnonymousCannotReadOrMutate`（匿名 401/403、文件不被写入）；`TestAdminSetupAndRecovery`（局域网直接首次设置密码+密保问题、密码/答案仅存哈希、重复 setup 409、密保问题读取不泄露答案、错误答案 401、大小写/空白归一化后正确重置并登录、旧密码失效、新密码可登录、CLI 更新密码保留密保、`ResetAdminAuth` 清除后旧会话失效并回到首次设置、重新 setup 后旧会话仍失效）；`TestAdminRecoveryLockoutAndNoRecoveryFallback`（未设置密保时提示 `--reset-admin-password`；密保错误答案复用 5 次/5 分钟 IP 锁定；过短新密码 400）；`TestAdminLoginSessionCSRFAndGuards`（登录/锁定/过期/登出、CSRF、Host/Origin/Content-Type、64 KiB 上限、非法 JSON、409 忙碌）；`TestAdminLogSanitization`；`TestWebSocketUpgradeAndAdminCredentialIsolation`（管理 Cookie/CSRF 不转发上游）；真实 ARM64 路由器隔离实例验证：匿名 401、登录后 200、无 CSRF 写操作 403、登出后 401 | 已修改并通过本地自动化测试与真实路由器隔离实例验证 |
| P0-2 全局内存控制 | `TestSlidingWindowLargeFilesMemory`（10/50/100 GiB 模拟文件，读 8 MiB；预算峰值不超限、结束后归零）；`TestSmallGlobalBudgetNoDeadlockAndChunkLogRing`；新增 `TestBudgetSmallerThanWindowDoesNotDeadlock`；`TestLargeFileCancelSeekAndConcurrency`（读 8 MiB 后取消、双并发、连续 100 次 Seek/取消）；`TestBufferOwnershipDoubleRelease`；`TestConfigValidationRejectsUnsafeTuning` | 已修改并通过本地模拟测试；隔离实例 RSS 约 14.8 MB（含 2 MiB 聚合探针，非 30 分钟长测峰值） |
| P0-3 并发安全 | `TestStatusConcurrentMappingChurn`（8 goroutine 创建/删除/过期映射、注册/结束会话、状态读取与 JSON 编码）；Race 结果以 CI 为准 | 已修改并通过普通测试；Race 由 CI 验证 |

> 10/50/100 GiB 大文件测试只声明长度并按区间生成确定性字节，不生成真实文件；耗时代表模拟环境，不代表真实网络吞吐。全局预算仅统计应用层媒体缓冲，不等于整个进程 RSS 上限。

### P1 验收证据

| 任务 | 测试覆盖 | 状态 |
| --- | --- | --- |
| P1-4 HTTP 与故障回退 | `TestIfRangeAndHeadFallback`；`TestHTTPErrorStatusesAndStats`（403/429/500、`Retry-After`、`upstream_error`、错误正文计入 error_bytes、不重试放大）；`TestHTTPRangeEdgeCasesAndPassthroughSafety`（404、416、多 Range、忽略 Range 返回 200）；`TestSameLengthDifferentContentFallsBackSafely`；`TestETaglessOriginStrictAndSampledModes`（无 ETag 严格回退、采样聚合、同长度异内容拒绝）；`TestExternalHeadersIfRange`；集成测试 `B_etag_mismatch_retried_on_A` 及下载中 ETag 变化中止测试 | 已修改并通过本地测试 |
| P1-5 统计准确性 | `TestOverlapMSRequirements`（同出口嵌套区间不重复计并行；双出口重叠 50/100 ms、比例 0.5；零分母=0）；`TestHTTPErrorStatusesAndStats`；对冲输掉计入 discarded/HedgeBytes 不算失败；真实路由器隔离实例 2 MiB 聚合：delivered=2,097,152、A/B 各交付 1,048,576、`dual_exit_delivered=true`、`parallel_delivered=true`、overlap_ms=5446、A/B 上游读取 1,460,032/1,492,361、冗余 855,241 | 已修改并通过本地测试与真实双线路隔离实例验证；公平带宽对照未做 |
| P1-6 WebSocket 与控制面故障恢复 | `TestWebSocketUpgradeAndAdminCredentialIsolation`（原生 TCP 握手 101 + 双向原始字节回显 + 关闭）；`TestAPIFailoverTransportSafety`（GET 传输失败切备用；POST 与 Upgrade 不重试） | 已修改并通过本地测试；真实客户端 WS 长连未重测 |
| P1-7 工程与配置回滚 | `TestAdminRollbackFailureIsReportedAndRestoresConfig`；`TestAdminBackupAndRestoreFileErrors`；`TestAdminVersionMatchesUnifiedVersion`；CI 配置 gofmt/vet/test/race/交叉编译；Release 从 `internal/version/version.go` 读取版本并注入 ldflags | 已修改并通过本地测试；未在路由器制造破坏性故障 |
| P2-8 播放性能与公平带宽实验 | 未执行 | 本轮按用户要求优先 P0/P1，尚未开始 P2；不引用旧数据 |

### 路由器隔离实例验证详情（非破坏性）

- 在真实 ARM64 OpenWrt 路由器上临时运行含 v0.3.1 修复的程序，监听独立端口 `18098`，复用现有两条真实线路（10901/10902），临时配置仅增加 `"entity_validation": "sampled"`；验证结束后已停止并清理 `/tmp` 临时文件，未改动生产 8098 服务、PassWall 节点、默认路由或防火墙。
- 管理端隔离实例（`127.0.0.1:18099`，临时认证文件）：匿名 `/api/state` 401、匿名 `/api/apply` 401、错误密码登录 401、正确登录返回 CSRF、登录后 `/api/state` 200 且 version=0.3.0（该构建早于版本号提升）、无 CSRF `/api/apply` 403、登出 200、登出后 `/api/state` 401、重新登录后错误 CSRF 的 `/api/apply` 403。
- 真实 Emby 媒体源响应：HTTP 206、`Accept-Ranges: bytes`、无 ETag、无 Last-Modified；因此 v0.3.0 的默认 `strict` 会判定无法确认实体而回退单线路——这是本次新增 `sampled` 模式的直接原因。
- 隔离代理 `18098`：真实 Emby 登录 200、获取 302 媒体映射、2×128 KiB Range 206；2 MiB Range 返回 206、`Content-Range: bytes 0-2097151/4812197272`、长度 2,097,152 字节；会话 `mode=aggregate`、`status=ok`、`actual_aggregate=true`、`dual_exit_delivered=true`、`parallel_delivered=true`，A/B 各 2 块 1,048,576 字节、0 失败 0 重试，`overlap_ms=5446`，上游读取合计 2,952,393、冗余 855,241（对冲产生）；隔离进程 VmRSS 约 14.8 MB。

### v0.3.1 已知限制与未完成项

- 生产 8098 正式切换、真实 PassWall 节点下 30 分钟原生客户端播放、温度/内存/CPU 长测、同总并发数公平带宽对照实验尚未完成，不引用旧 v0.2.0 数据替代。
- `entity_validation=sampled` 的局限：源站没有 ETag/Last-Modified 时无法识别播放途中源文件被原位替换；仅建议在自己可控的媒体源上使用。
- 生产构建的 `go test -race` 以 GitHub Actions 结果为准；本机环境不支持 CGO。
- 媒体域名白名单通过管理面板测试发现后需管理员确认并应用，未实现单独的待确认域名队列。
- 管理面板为局域网 HTTP；远程访问需 SSH 隧道、VPN 或 HTTPS 反向代理。
- 控制面自动故障切换仅覆盖可安全重放的 GET/HEAD 且主线路存在另一 SOCKS 出口；POST 失败不会自动重发，需要客户端重试。

---
## v0.2.0 历史实机实测（保留作基线，不代表 v0.3.1 已实机验证）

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

- 面板可从 PassWall 自动读取节点并隐藏不支持的节点（v0.2.0 当时不含 VMess；v0.3.3 起已新增 VMess 支持），支持 VLESS Reality、VMess、Hysteria2、TUIC 以及任意两种混合组合；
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

## 十二、v0.3.3 VMess 支持验证

- 自动化测试覆盖 VMess 的 PassWall UCI 字段解析、Xray/sing-box 双引擎生成、VMess + VLESS Reality / Hysteria2 / TUIC / 跨引擎 VMess 混合组合、WS/TLS 参数，以及 mKCP、未知加密方式、TCP HTTP 伪装、Reality 和缺少 UUID 等不支持变体。
- 在 ARM64 路由器上使用 PassWall 中真实 VMess 节点生成临时配置，并仅占用临时本地端口验证：
  - Xray 双 VMess 配置：`xray run -test` 返回 `Configuration OK`；两个 SOCKS 出口访问 `https://www.gstatic.com/generate_204` 均返回 HTTP 204；
  - sing-box 的 VMess + TUIC 配置：`sing-box check` 通过；两个 SOCKS 出口访问同一地址均返回 HTTP 204。
- 使用合成节点生成的 Xray VMess WS+TLS / gRPC 配置与 sing-box VMess WS+TLS / HTTPUpgrade 配置，均通过对应引擎的官方配置校验。
- 验证结束后临时配置与临时进程已全部清理；未修改 PassWall、默认路由、防火墙或生产 8098 代理。



## 十三、v0.4.0 Adaptive Priority Bonding 验证

### 13.1 自动化验证

- `gofmt -l cmd internal` 无输出；`go vet ./...` 无输出；`go test ./... -count=1` 全部通过：`internal/admin` 6.209s、`internal/config` 0.180s、`internal/passwall` 6.017s、`internal/proxy` 48.408s（`cmd/embybond`、`internal/version` 无测试文件）；管理面板内嵌 JavaScript 通过 `node --check`。
- 新增/扩展自动化测试覆盖：
  - 目标带宽解析：API 码率、按文件大小与时长估算、按流码率估算、STRM、缺失兜底、目标上限、fixed、legacy；
  - PlaybackInfo 多版本按 MediaSourceId 严格匹配、暂停隔离、播放会话 ID 回填；
  - 1～4 路调度模拟：只从 P1 起播、持续缺口逐级启用 P2→P3→P4、每路配额等于目标扣除所有更高优先级有效供给的缺口、低优先级高速不抢占、P1 恢复后先退 P3 再退 P2 并进入冷却、故障切换与冷却后回归原优先级并重新限流；
  - 反压、暂停、本地缓冲压力不升档，恢复真实需求后按缺口升档；
  - 按 NodeID 的会话/今日/本月/累计流量、单节点与全节点重置、持久化、跨日跨月清零、节点改名保留统计、持久化文件不含节点名称；
  - 真实 HTTP 端到端 `smart` 缺口补位（P1 限速 80 KiB/s 拉取 1 MiB Range，P1/P2 均实际交付且 P2 进入 active）、`BuildPool` 1～4 路混合与纯 Xray 组合及超过 4 路/重复/无效配置拒绝。

### 13.2 OpenWrt 实机升级与安装结果

- 设备：Redmi AX6S（MT7622 双核，aarch64，Linux 5.15.147），总内存 244,280 KiB，overlay 66.6 MB 级别（升级后剩余约 5.8 MB，使用率 91%），`/tmp` 为 122 MB tmpfs。
- 升级前基线：`/root/embybond-rollback-v0.3.4/baseline.tar.gz`（2,717,119 字节，包含 v0.3.4 程序、配置、init 脚本与 LuCI 菜单/JS，不含 `admin-auth.json`）及 `rollback.sh`；基线 SHA-256：`4b5d9a4b18b1a6c3c06927adb1dc38ce0e24721de82968ab25c808477b23f76c`。**回滚包已创建并校验，未在本轮实机演练切换。**
- 通过安装包 `install.sh` 从 v0.3.4 升级到 v0.4.0：保留原 `/etc/embybond/config.json`、线路配置、管理认证；`/usr/bin/embybond --version` 输出 `embybond 0.4.0`；升级后三服务 running，`/__embybond/healthz` 返回 `ok`，管理面板 `/api/session` 返回 `configured=true`；初始配置兼容为 `mode=legacy exits=2`。
- 升级后通过 v0.4 管理端“应用”将生产切换为 `mode=smart`、`target_mode=balanced`、安全系数 1.5、`fallback_bitrate_mbps=80`、4 条启用线路（P1/P2 为 VLESS Reality，P3 为 Hysteria2，P4 为 TUIC，混合池由单个 sing-box 进程承载），线路服务、代理服务启动成功；最终 `--check` 输出 `mode=smart exits=4 aggregate=true chunk=512KiB window=8MiB`，健康检查 `ok`，生产管理端正常响应。
- 验证完成后已调用管理端流量重置接口清空测试期间的会话/今日/本月/累计统计，持久化文件 `/var/lib/embybond/traffic-stats.json` 中各节点计数归零；临时测试管理进程与 `/tmp` 测试包已清理。最终路由器总可用内存约 54 MB、swap 使用约 54 MB（包含 PassWall 等既有进程，空闲值随系统与缓存波动）。

### 13.3 管理端真实“测试”结果（1～4 路）

使用 v0.4 管理端测试接口在路由器上一次性启动 1～4 条临时线路（不影响正在运行的生产配置），测试同一媒体源（媒体域名发现一致、媒体文件长度 4,812,197,272 字节）：

| 线路数 | 节点组合 | 实体校验 | 结果 | 耗时 | 短时并行拉取 |
| --- | --- | --- | --- | --- | --- |
| 1 | VLESS Reality | strict | 通过 | 12.01 s | 每路 256 KiB，合计约 1.9 Mbps |
| 2 | VLESS Reality ×2 | strict | 被安全策略阻止 | 13.11 s | 源站无强 ETag，`strict` 拒绝多线路；符合预期 |
| 2 | VLESS Reality ×2 | sampled | 通过 | 17.26 s | 每路 256 KiB，合计约 4.5 Mbps |
| 3 | VLESS Reality ×2 + Hysteria2 | sampled | 通过 | 19.33 s | 每路 256 KiB，合计约 6.5 Mbps |
| 4 | VLESS Reality ×2 + Hysteria2 + TUIC | sampled | 通过 | 20.40 s | 每路 256 KiB，合计约 9.4 Mbps |

- 2/3/4 路测试步骤均显示：全部线路 HTTP 200、账号验证成功、媒体域名发现成功、全部线路返回 206 且文件长度一致、全部线路各读取 64 KiB SHA-256 一致、无强 ETag 时首/中/尾 64 KiB 采样 SHA-256 一致、并行拉取各线路均交付 256 KiB。
- 上述拉取为每条 256 KiB 的短时校验，耗时包含认证、探测与建连开销，**不能当作持续吞吐或带宽叠加倍数**。

### 13.4 真实播放会话与调度观测

测试使用真实 Emby 账号经生产 8098 代理发起播放：媒体项“吃吃的爱”，PlaybackInfo 码率 7,329,406 bps（7.3 Mbps，`bitrate_source=api`），媒体大小 4,812,197,272 字节；客户端持续读取并通过 SSH 读取路由器本机 `/__embybond/status` 采样。播放结束后客户端关闭被记录为 `client_canceled`，不是网络错误。

1. **正常 `smart/balanced`（生产最终配置）：仅 P1 工作**
   - 目标 `11.0 Mbps`（7.3 × 1.5，`target_source=smart`），30.2 秒读取 114,360,320 字节，客户端平均 30.28 Mbps；
   - `adaptive.effective_mbps` 稳定在 32.2–37.7 Mbps，`target_met=true`、`demand_state=demand`、`backpressure=false`、`local_resource_limited=false`；
   - P1 为 `working` 并交付 116,238,044 字节（234 个数据块，`chunks_failed=0`、`retries=0`），P2/P3/P4 全程 `standby`、交付 0 字节；
   - 缓冲峰值 8.5 MiB（上限 12 MiB），代理进程 RSS 观测 20,212–29,540 KiB，`MemAvailable` 最低 23,292 KiB（约 22.7 MiB）；`reason=起播从 P1 开始`，超后的线路没有被无谓启用。
   - 恢复生产配置后再次 15.7 秒验证：读取 48,300,032 字节，平均 24.63 Mbps，目标 11 Mbps，P1 有效 33.6 Mbps、P2～P4 `standby`。

2. **临时高目标 `smart/custom=14`：真实逐级启用 P1→P2→P3→P4（测试后已恢复 balanced）**
   - 目标 `102.6 Mbps`（7.3 × 14），55.0 秒读取 316,473,344 字节，客户端平均 46.0 Mbps；
   - 采样时间线：约 4.8 s 启用 P2（`有效吞吐不足，启用 P2 补缺口`），约 9.5 s 启用 P3，约 14.0 s 启用 P4；此前每步都只新启用下一个优先级线路，没有越过优先级；
   - 结束时 4 路均为 `working`；最终各线路 `gate_mbps`：P1 不限、P2=90、P3=76、P4=62.1，与“目标减去所有更高优先级有效供给”一致（例如 P3 门限 ≈ 102.6 − 12.6 − 14 = 76）；
   - 各线路实际交付字节：P1=113,770,496（217 块）、P2=74,448,896（142 块）、P3=74,448,896（144 块）、P4=55,574,528（108 块）；4 路均实际参与同一播放流，`chunks_failed=0`、`retries=0`，有少量对冲读取（P1 9 次、P2 4 次、P3 3 次、P4 2 次）；
   - 目标未达成（有效供给约 54.5 Mbps < 102.6 Mbps，受所选节点/源站并发能力限制），调度器保持 4 路工作状态；
   - 缓冲峰值 9,437,184 字节（9 MiB，上限 12 MiB），代理进程 RSS 14,844–33,584 KiB，生产 sing-box 进程 RSS 最高 25,944 KiB，`MemAvailable` 最低 21,228 KiB（约 20.7 MiB）；无 OOM、服务保持 healthy。
   - 对比：P1 单路会话客户端平均 30.28 Mbps，4 路测试平均 46.0 Mbps；两者为不同时段独立会话且节点负载会变化，仅作本次实测对比，不构成固定加速倍数承诺。

3. **慢读反压测试（临时高目标仍为 102.6 Mbps，客户端限速约 800 KiB/s ≈ 6.6 Mbps）**
   - 22 秒内读取 18,022,400 字节，客户端平均 6.58 Mbps；
   - 约 4.7 s 时在起播爬升阶段已启用 P2；约 7.1 s 起识别 `demand_state=backpressure`、`backpressure=true`，此后直至结束 P3/P4 一直 `standby`、交付 0 字节；
   - 最终 P1/P2 为 `working`（各交付 17,585,256 / 4,194,304 字节），P3/P4 未启用，验证反压期间不再继续升档。该结果同时表明反压识别前约 2 秒内可能已触发一次升级，随后不再扩展。

### 13.5 本轮实机未完成项与风险

- 未执行 4 小时连续播放长测，也未做多轮反复启停后的长期 RSS/内存碎片观测；当前内存数据仅覆盖 15～55 秒真实播放会话。
- 高优先级线路真实断流→冷却→下一线路补位→高优先级恢复→低优先级自动退出的完整实机演练未单独执行；对应行为由自动化调度测试与真实反压测试部分覆盖。生产实测只验证了真实逐级升档和 P1 满足时不升档。
- `paused` 与 `local_resource` 状态只在自动化测试中覆盖，未在实机播放器中触发验证。
- 仅 ARM64 路由器做了实机测试；amd64/armv7/mipsle 仅交叉编译与发布，未在对应硬件实机运行。
- 源站无强 ETag 时依赖 `sampled` 首/中/尾采样一致性，仍无法发现播放期间源文件被原位替换；追求强一致性应使用提供强 ETag/Last-Modified 的源站与 `strict`。
- overlay 仅剩约 5.8 MB，后续继续增加大体积文件需先清理旧基线；`/root/embybond-rollback-v0.3.3` 与更早的 `/root/embybond-rollback` 未删除，待确认 v0.4.0 长期稳定后再决定是否清理。
> 本文所有数据均为特定测试环境下的实测结果，网络状况、服务器负载和客户端行为都会影响最终体验，不构成长期速度保证或服务等级承诺。

## 十四、v0.5.0 Demand-Aware Bonding 验证（2026-12-27）

### 14.1 根因确认与修复

- 生产环境 Emby `PlaybackInfo` 与 `GET /Users/{uid}/Items/{itemId}` 返回 `Content-Encoding: gzip`。v0.4.0 直接对压缩字节执行 JSON 解析失败，导致媒体码率一直为 `unknown`，智能模式使用固定兜底目标 60 Mbps；该媒体 API 的 `Bitrate=null`、`Size=0`，只有 `RunTimeTicks=27690000000`（2769 秒）。固定 60 Mbps 与实际码率严重不符，导致 P1 单独可满足时仍长时间开启多路。
- v0.5.0 增加 gzip/deflate 解码与安全限制，捕获 PlaybackInfo（POST/GET）与单片详情；当 API 无码率/大小时，用真实媒体 `Content-Range` 完整长度 3,407,920,107 字节 + Emby 时长 2769 秒计算得到 **9.85 Mbps**（`http-range-duration`，high 可信度），balanced×1.5 动态目标 **14.77 Mbps**。
- 测试环境：Redmi AX6S（MT7622 双核 Cortex-A53，ARM64，244,280 kB 可识别内存，OpenWrt 23.05 分支），生产 4 路真实节点配置；先在 192.168.3.1:18098 启动 v0.5.0 临时验证实例，再替换生产 `/usr/bin/embybond` 并重启 `embybond` 与 `embybond-admin`。测试使用真实线路与真实 Emby 媒体请求，未修改节点或 PassWall 配置。

### 14.2 真实播放实测（v0.5.0）

1. **生产根因媒体（API 无码率/无大小，MP4，2769 秒）**
   - 诊断：PlaybackInfo 原始 592 B → gzip 解码 976 B，解析 1 个媒体源，含时长但无码率/大小；映射 `profile-matched`；媒体 Range 响应 206，`Content-Range: bytes 0-1048575/3407920107`。
   - 临时验证实例（36 秒读取，未限速）：读取 143,196,160 字节，客户端平均 **31.72 Mbps**；全程 `bitrate_source=http-range-duration`、`bitrate_mbps=9.85`、`target_mbps=14.77`、`target_mandatory=true`；自约 6.4 秒起 `target_met=true`，P1 有效吞吐约 32–36 Mbps，**P2/P3/P4 始终 `standby`、0 字节交付**。起播 4.2 秒内曾短暂 `supply_state=shortage/upgrade_state=waiting`，未达到等待窗口即恢复，未错误升档。
   - 正式升级到生产端口后（18 秒回归）：读取 63,504,384 字节（60.6 MiB），客户端平均 **27.58 Mbps**；目标 14.77 Mbps，P1 有效约 28–37.7 Mbps，P2～P4 待命；`version=0.5.0`，健康检查 `ok`。
   - 对比 v0.4.0 基线：同一媒体 v0.4.0 为 `bitrate_source=unknown`、`target=60 Mbps（config-fallback）`、P1～P4 全部 `working`、`in_flight=4`；v0.5.0 将目标修正为 14.77 Mbps 且仅 P1 工作。这是相同真实媒体、相同 4 路节点池、同类探测读取下的调度行为对比。

2. **客户端限速反压（真实 6.16 Mbps 读取，慢于媒体 9.85 Mbps）**
   - 25 秒读取 19,202,048 字节，客户端平均 **6.16 Mbps**；
   - 约 6.3 秒起稳定识别 `demand_state=backpressure`、`backpressure_ratio=1`、`supply_state=no_demand`、`target_met=true`；
   - 全程 P1 为唯一工作线路，P2～P4 `standby` 且交付 0 字节，验证反压/停读不乱开线路。

3. **API 自带码率媒体（API 码率 7,329,406 bps）**
   - 32 秒读取 122,748,928 字节，客户端平均 **29.86 Mbps**；`bitrate_source=emby-api`、`bitrate_mbps=7.33`、`target_mbps=10.99`；仅 P1 工作，P2～P4 待命。

### 14.3 资源占用与回滚

- 升级后刚启动：主进程 RSS 7,228 kB，管理进程 6,476 kB，系统 `MemFree` 约 65 MB。
- 18 秒生产会话结束后：主进程 RSS 24,480 kB（`rss_kb=24604`），管理进程 7,340 kB，线程 8/7，goroutine 14，系统可用内存约 50 MB，无 OOM、服务健康。
- 临时验证实例（含 36 秒与 25 秒会话）结束后 RSS 约 29.9 MB；清理临时实例后系统可用内存恢复约 63 MB。
- 升级前已在路由器保存 v0.4.0 基线：`/root/embybond-rollback-v0.4.0/embybond`（SHA-256 `9985011ee9a645ddc0d011a845f78c62e4c0a0f948e7313d8fc17f5d0dfdfe6a`，与升级前 `/usr/bin/embybond` 一致）、`etc-embybond.tar.gz` 与 `rollback.sh`。未实际执行回滚，以免破坏已验证的 v0.5.0 生产状态。

### 14.4 自动化与 UI 验证

- `gofmt -l internal cmd` 无输出；`go vet ./...` 无输出。
- `go test ./... -count=1` 全部通过：`internal/admin`、`internal/config`、`internal/passwall`、`internal/proxy`（proxy 约 42.8 秒）。
- 关键测试重复 3 轮通过：`TestAdaptive|TestGzipPlaybackInfo|TestConsumptionEstimator`（proxy 约 17.6 秒）。
- 新增/加强测试：`TestDecodeJSONBodyGzipAndLimits`、`TestItemDetailIDPreservesCaseAndExcludesCollections`、`TestConsumptionEstimatorRateSeekPauseAndBufferGuard`、`TestAdaptiveUnknownBitrateValidationNoBenefitBacksOff`、`TestAdaptiveUnknownReferenceGrowsGateWhenStillShort`、`TestAdaptiveDrainProbeFailureRestoresLowPriority`、`TestAdaptiveNonDemandReleasesLowerPriorityAfterGrace`、`TestGzipPlaybackInfoCaptureRangeTargetEndToEnd`、`TestGzipPlaybackInfoGetCaptureAndProfileLifecycle`。
- 管理页使用无头 Chrome 实际加载：先验证首次设置页无运行时异常；再用模拟多会话状态验证“会话 1/2 与 2/2”、媒体码率来源/可信度、动态目标/初始参考、三类速率口径、活动线路、验证/退线状态、媒体识别诊断卡片与待命线路均正常渲染，无 JS 异常（仅 favicon 404）；未知码率反压场景不再显示“目标未达成”告警。
- 升级后生产管理面板 `http://192.168.3.1:8099/` 返回 200（57,262 字节），`/api/session` 返回 `configured=true, authenticated=false, recovery_available=true`，原有管理员密码/密保未重置。

### 14.5 本轮未执行项

- 未在 VisInk 电视端人工执行暂停/恢复、倍速、拖动、自动跳过片头片尾操作；这些行为由消耗学习与调度自动化测试覆盖，真实路由器验证使用播放探测客户端。
- 未知码率（`bitrate_source=unknown` 且无 Range 总长）真实播放路径未在路由器实机单独复现；由单元/端到端自动化测试覆盖。
- 未做 4 小时以上长时间播放与多会话同时播放实机长测；未在 amd64/armv7/mipsle 硬件实机运行。
- 未实际执行路由器 v0.4.0 回滚脚本（快照哈希已验证）。

## 十五、v0.5.1 时长补查与未知码率调度收敛验证（2026-12-27）

### 15.1 根因与修复

- 生产复现媒体为一次真实 Emby 外链条目（`Type=Episode`，`container=strm`）：`Content-Range` 总长 10,878,344,415 字节；播放器显示时长 2 小时 14 分 17 秒（8057 秒）；但 Emby 条目详情即使带 `Fields=RunTimeTicks,MediaSources` 仍返回 `RunTimeTicks=null`、`Size=0`、`Bitrate=null`。v0.5.0 因此落入 `bitrate_source=unknown`、`target=60 Mbps（adaptive-reference）`，并在真实播放中一度出现四条线路活跃、P4 验证中的情况。
- v0.5.1 增加两层时长获取：先从客户端已代理请求中临时捕获的授权异步补查 `/Users/{uid}/Items/{itemId}?Fields=RunTimeTicks,MediaSources`（1.5 秒超时、1 MiB 上限、成功缓存 30 分钟、失败冷却 10 分钟、按 `clientIP|itemID|msid` 去重，授权只在内存按客户端 IP 缓存 30 分钟/最多 64 条，不记录日志、状态或磁盘）；API 仍无时长时，用已签名 URL 通过工作线路做小范围 Range 解析容器头，支持 MKV EBML `Info/Duration`（含 `TimestampScale`）与 MP4 `mvhd`（前 256 KiB，MP4 必要时再读尾部 256 KiB，总超时 2 秒，仅对 ≥16 MiB 媒体执行），`DurationSource=container-range`。
- 拿到时长后：刷新目标、取消未知码率验证、回滚候选、清除排空/短缺/冷却；若目标为强制且最高优先级活动线路有效吞吐 ≥ 目标 95%，立即释放其余低优先级线路。
- 未知码率升档要求 `holEvidence && ordered > 0.05 Mbps && progressAdvancing`；`progressAdvancing` 在 20 秒有效期内要求位置与更新时间同时前进。自适应评估改为 300ms 独立后台循环，客户端暂停/不读取导致媒体写阻塞时，报告仍持续更新并释放低优先级线路。

### 15.2 实机验证（Redmi AX6S / MT7622 / ARM64 / 244,280 kB 内存，生产 4 路真实节点）

使用真实代理入口、真实 Emby 账号登录、真实媒体流 `GET /Videos/{itemId}/stream?static=true&MediaSourceId={mediaSourceId}`（206，`Content-Range: bytes 0-10878344414/10878344415`，`video/x-matroska`）与真实播放进度上报完成。

1. **冷启动时长补查（首次播放）**
   - `media_diagnostics`: `duration_lookup_seen=1`、`duration_lookup_found=1`、`duration_container_seen=1`、`duration_container_found=1`、`duration_container_error=0`；
   - `last_duration_lookup`: `kind=container-range`、`status=206`、`raw_bytes=262144`、`encoding=mkv`、`had_duration=true`；
   - 会话：`bitrate_mbps=10.76`、`bitrate_source=http-range-duration`、`duration_seconds=8089`、`duration_source=container-range`、`target_mbps=16.14`、`target_source=bitrate-aware`、`target_mandatory=true`；原因“已补查媒体时长 8088 秒，实际媒体码率 10.76 Mbps，目标 16.14 Mbps”；P1 `working`，P2～P4 `standby`。
2. **复播 48 秒（读取 → 暂停 → 恢复）**
   - 客户端共读取 46,792,704 字节；媒体码率 10.76 Mbps、目标 16.14 Mbps 全程稳定。
   - 播放阶段 P1 默认唯一工作线路；其中一次 P1 有效吞吐测到约 7 Mbps、`demand_state=demand`、`supply_state=shortage`、`target_met=false`、`upgrade_state=waiting` 时，P2 被短暂启用验证；随后 P1 有效吞吐恢复，P2 回到 `standby`。未再出现未知码率 60 Mbps 驱动的长期多路全开。
   - 暂停读取 10 秒期间：`delivered_bytes` 停在 40,370,176 字节，客户端交付速率 0；采样在暂停后约 1 个周期内即显示 `demand_state=backpressure`、`supply_state=no_demand`、`target_met=true`，P2～P4 待命，无陈旧 shortage 报告。
   - 恢复读取 12 秒：P1 单独恢复，P2～P4 待命；`/Sessions/Playing/Stopped` 后 `active_sessions` 归零。
3. **服务与资源**
   - 升级后生产版本 `embybond 0.5.1`，SHA-256 `8ea613bdbce17d34572a0344ed2bd756d196a9cb1c848e3325639607adb3cb16`；健康检查 `ok`。
   - 两轮探测后空闲时：主进程 `VmRSS=31,360 kB`、管理进程 `VmRSS=9,804 kB`，系统可用内存约 43.9 MB；无 OOM。
   - 升级前已创建 v0.5.0 回滚快照 `/root/embybond-rollback-v0.5.0/`（`embybond` SHA-256 `d24805bd2ecb6ca9c6f55263b88b5e41a00280b2e774acb6aca5ac93465435f1`、`etc-embybond.tar.gz`、`rollback.sh`）；未实际执行回滚。

### 15.3 自动化与边界

- `gofmt` 后 `go test ./... -count=1` 全部通过（`internal/admin`、`internal/config`、`internal/passwall`、`internal/proxy`），`go vet ./...` 无输出；`TestAdaptiveEndToEndSmartGapFill` 连续 3 轮通过。
- 自动化覆盖：条目详情补查成功/去重/401 冷却/超时上限、无进度不升档、晚到时长收敛并释放低优先级线路、MKV/MP4 头尾解析及无 scale 合理时长、容器探测 16 MiB 门槛。
- 未执行项：未在电视端人工逐项暂停/恢复/拖动；未做 4 小时以上长稳与多会话并发长测；容器时长兜底仅覆盖 MKV 与 MP4，其他容器继续依赖 API 时长、消耗学习与非强制参考调度。

> 本文所有数据均为特定测试环境下的实测结果，网络状况、服务器负载和客户端行为都会影响最终体验，不构成长期速度保证或服务等级承诺。