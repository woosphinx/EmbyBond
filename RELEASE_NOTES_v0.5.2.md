# EmbyBond v0.5.2 — Reliability & Adaptive Scheduling Improvements

发布日期：2026-12-27（草稿，基于最新源码与自动化验证；本版本未连接路由器做实时播放验收，见文末实机验收清单）

## 主要变更

### 1. 未知码率需求状态细分与受控升档
- 新增诊断字段 `demand_detail`：`startup_buffer / normal_playback / seek_buffer / probable_stall / no_progress / paused / backpressure / local_resource / cached`。
- 未知码率下，进度推进仍是重要证据之一，但不再是所有场景的必要条件：
  - 起播/拖动重缓冲：持续关键块等待（HOL wait）+ 真实有序交付/上游供给，持续 `UpgradeWait` 后允许受控验证下一条线路；
  - 正常播放：进度推进 + HOL 等待 + 真实下载需求；
  - 进度停滞（存在进度上报但未推进）：有 HOL 且上游/有序交付存在真实缺口时允许有限验证；
  - 无进度上报：仅在传输状态显示持续等待且存在真实供给缺口（或起播阶段有真实传输需求）时验证；
  - 暂停、客户端反压、本地缓存充足/本地资源受限、缓存命中均不升档；明确节点故障仍立即切换。
- 进度位置大幅跳变/回退记录拖动状态 5 秒，拖动后重新识别需求，不把“进度停滞”直接当网络卡顿。

### 2. 按线路独立验证冷却与优先级调度
- `AdaptiveExitReport` 新增每线路 `last_validation_time`、`validation_result`（`passed / no_benefit / fault / entity_mismatch`）、`no_benefit_until`、`no_benefit_count`、`last_validation_gain`、`verified`。
- 某线路（如 P2）当前会话验证无收益时只跳过该线路并回退，不再全局阻塞，立即按用户原始优先级继续验证下一条健康候选（如 P3）；冷却结束后可再次参与，不永久否定节点。
- 所有健康候选都无改善时，才进入整体冷却并提示可能受源站/本地/客户端共同瓶颈，避免反复加线。
- 节点故障冷却与“本次会话无收益”状态分离；用户优先级顺序始终不变，高优先级恢复仍接管，低优先级在足够且观察窗口后退出。

### 3. 时长补查授权会话隔离（安全）
- 授权缓存从“按客户端 IP 单键覆盖”改为按 `客户端IP + Origin + DeviceID + 令牌指纹` 的后台键保存，并关联 `UserID`、`PlaySessionID`/媒体映射。
- 仅在上游 API 请求成功（2xx/3xx）后记录授权；停止播放请求清理对应条目；仍保留 30 分钟 TTL 与最多 64 条数量限制；全局并发补查上限 4。
- 媒体映射保存的 `AuthKey` 是单向 SHA-256 摘要，不保存可逆令牌；原始 Token/Authorization 仅在必要内存上下文，不写入日志、诊断、状态或磁盘。
- 映射无可靠绑定且同 IP 存在多个账户时，不借用其他用户 Token，跳过需认证的条目详情查询，继续安全容器探测/消耗学习/未知码率自适应；合法媒体转发不受影响。
- 播放资料（profile）与进度补充 `AuthKey` 字段，多用户/多客户端不互相覆盖授权身份。

### 4. STRM 真实长度识别
- 管理端/报告新增 `resource_length`、`resource_length_source`、`resource_length_confidence`，与 `duration_*` 分离。
- `.strm` 指针自身大小永不作为视频长度；真实 HTTP `Content-Range` 总长（`http-content-range`）与容器/API 可靠时长可用于计算平均码率。
- STRM 的 API 大小仅在实测 `Content-Range` 与之相等时视为独立确认；不混用其他版本大小、单块长度或转码时长。

### 5. MKV/MP4 容器解析安全加固与 Fuzz
- MKV：EBML 长度全程以 `uint64` 校验后再收窄到切片索引，禁止负数/越界切片；限制嵌套深度 6、元素数 2048；处理未知长度 master 仅限当前切片；默认 TimestampScale；拒绝 NaN/Inf/0/超 48 小时/转换溢出。
- MP4：不再全文件搜索 `mvhd` 字节。头部按 ISO-BMFF Box 类型/长度逐层解析并要求 `mvhd` 是 `moov` 直接子 Box；尾部仅接受声明长度恰好结束于切片末尾的 `moov` 候选（最多 32 个），校验子 Box 与版本（仅 version 0/1）、timescale>0、非哨兵/合理范围时长；拒绝截断、扩展长度异常、普通 `mdat` 载荷伪造的 `mvhd`。
- 输入切片上限 512 KiB，异常输入只返回未知，不 panic/越界/退出；不引入 FFmpeg/FFprobe。

### 6. 按需延迟备用线路一致性验证
- smart/fixed 聚合模式启动时只探测第一条健康线路并立即开始交付；P1 足够时 P2~P4 不探测、不采样、不耗流量，慢的低优先级节点不阻塞起播。
- 调度器持续判定供给不足并选出下一优先级候选后，才异步发起该候选的实体验证（强 ETag/Last-Modified/完整长度/版本/首中尾内容哈希/strict/sampled 规则）；通过网络请求时不持有全局调度锁；同媒体+节点验证去重，结果缓存 2 分钟，资源/版本变化或过期后重验。
- 未通过的一致性校验线路不参与分块重组并暂时排除（5 分钟冷却）；failover 需要时按序验证下一健康线路；播放停止通过会话 context 取消验证与探测。
- legacy 模式保持原有静态并行行为，不改变现有播放器使用方式。

### 7. 动态带宽余量（smart 模式，有界）
- 保留 `基础目标 = 平均媒体码率 × 安全系数 × 当前播放速率`，新增 `dynamic_headroom_mbps` 与 `gate_target_mbps`。
- 仅在 smart、已有强制/学习目标、持续可信供给压力达到 2×`UpgradeWait` 时按基础目标 10% 分步上调，最高不超过基础目标 50% 且绝不突破 `MaxTargetMbps`；稳定且无等待/反压 5 秒后每步回落 10% 至 0。
- 暂停/反压/本地资源受限/共同瓶颈整体冷却/未知码率参考目标不调整；单次瞬时波动不触发；fixed/legacy 不启用。

### 8. 分线路流量分类统计
- 每线路新增生命周期分类：有效交付 `effective_delivered_bytes`、探测 `probe_bytes`、按需一致性验证 `validation_bytes`、容器头尾探测 `container_probe_bytes`、失败读取 `failed_retry_bytes` 与 `failed_attempts/failed_retries`、对冲未使用 `hedge_unused_bytes`、累计实际读取 `upstream_read_bytes`。
- 管理端流量表展示有效交付、探测/验证、失败重试/对冲、累计实际读取及应用层口径说明（不含协议头、重传、其他应用，也不等于代理服务商计费）；统计仍按低频合并落盘，避免频繁写 Flash。

### 9. 后台任务生命周期与资源收敛
- 时长补查、容器探测、按需线路验证均继承播放会话 context；会话结束/客户端断开取消剩余探测与验证；旧调度器停止后不再修改统计或唤醒。
- 共享补查/探测受全局并发预算限制，在途查询不无限增长；容器临时缓冲由切片上限约束；保留现有全局内存、并发、连接上限，未扩大默认缓冲。
- 调度器 300ms 独立循环、验证回调与旧会话清理均通过 `-race` 验证。

## 修改文件
- `internal/proxy/adaptive.go`：需求细分、每线路验证冷却、动态余量、STRM 目标解析、报告字段。
- `internal/proxy/media.go`：按需延迟验证、验证缓存/去重、会话 context、探测流量分类、失败/对冲统计。
- `internal/proxy/duration_lookup.go`：授权上下文隔离、并发预算、上下文取消、容器探测计数。
- `internal/proxy/server.go`、`stats.go`、`diagnostics.go`：请求上下文（Origin/Device/指纹）、映射缓存/验证状态、配置/资料字段。
- `internal/proxy/container_duration.go`：安全重写 MKV/MP4 解析。
- `internal/proxy/traffic.go`、`internal/admin/admin.go`、`internal/admin/web/index.html`：分类统计与管理端展示。
- `internal/version/version.go`：`0.5.2`。
- 新增/更新测试：`internal/proxy/v052_test.go`、`container_duration_fuzz_test.go`，并更新 `demand_test.go` 中随新调度语义变化的断言。

## 自动化与构建结果（真实执行）
- `go vet ./...`：通过，无输出。
- `go test ./... -count=1`（Windows 本机 Go 工具链）：`admin`、`config`、`passwall`、`proxy` 全部 `ok`；`proxy` 约 47.9 秒。
- `go test -race ./... -count=1`：本机无 C 编译器无法跑 `-race`，在同一提交源码的 Linux 云主机（Go 1.23、gcc、CGO_ENABLED=1）执行通过：`admin 7.9s`、`config 1.0s`、`passwall 1.0s`、`proxy 30.7s`，无 DATA RACE。
- Go Fuzz（Linux 云主机，各 `-fuzztime=10s`，最终源码复测）：
  - `FuzzParseMKVDuration`：PASS，覆盖 4 个种子 + 随机/截断/超大 EBML 长度/非法嵌套输入；
  - `FuzzParseMP4Duration`：PASS，覆盖 5 个种子 + 截断/伪造 `mvhd` 载荷/扩展长度/未知版本；
  - `FuzzParseContainerDuration`：PASS，覆盖 MKV/MP4/Box 边界/大长度输入。
- 四架构交叉构建（Windows 工具链，`scripts/build-openwrt.ps1 -Arch all`）：`arm64 / amd64 / armv7 / mipsle` 全部成功，生成 `.tar.gz` 与 `.sha256`（验证后产物已按过程文件清理）。
- 回归矩阵覆盖：代码/测试覆盖 P1 够不提前验证待命线路、P1 不足按需验证后启用 P2~P3、P2 无收益跳过并尝试 P3、未知码率起播无进度受控升线、暂停/反压不升、STRM 真实长度算码率、异常容器安全回退、同 IP 多账户授权隔离、验证失败不参与聚合、停止取消补查/验证、源站共同瓶颈整体冷却、fixed/legacy 语义保持、HTTP Range 数据正确性、动态余量上限与回落。对应实机播放矩阵需按下方清单在 Redmi AX6S 上由用户最终确认。

## 配置兼容与回滚
- 配置结构无破坏性变更：现有 `config.json` 可直接使用；`legacy` 行为保持，`fixed`/`smart` 采用新调度与按需验证；`MaxTargetMbps` 仍为硬上限。
- 回滚基线：升级前把当前 v0.5.1 `/usr/bin/embybond` 与 `/etc/embybond` 备份到 `/root/embybond-rollback-v0.5.1/`（含 `rollback.sh`），确认 v0.5.2 稳定后再清理更旧快照。v0.5.2 本次未部署路由器，不修改生产。

## 已知问题 / 未验证项
- 未在 Redmi AX6S 上执行真实播放、内存/CPU 峰值、暂停/恢复与多会话实测；自动化与交叉编译不等同于实机通过。
- 32 位架构（armv7/mipsle）完成交叉编译与解析边界测试，但未在对应真机做 Fuzz/性能测试。
- 校验失败线路排除 5 分钟后会重新验证；若节点内容持续变化，可能重复产生少量验证流量（有去重与缓存期限限制）。
- 应用层分类统计不包含协议开销、内核/TCP 重传或代理服务商侧计费；无法观测的“已拉取但会话中止未交付”仅计入上游实际读取，不拆分到每个细节子类。

## 用户后续实机验收清单（Redmi AX6S，256 MB）
1. 备份 v0.5.1 到 `/root/embybond-rollback-v0.5.1/`，升级 v0.5.2 后确认版本与启动健康检查。
2. 冷启动媒体（无 API 时长）：确认只探测 P1，起播不被 P2~P4 拖慢；容器探测/时长补查成功或安全回退未知，日志/诊断无 Token。
3. P1 足够播放：管理端确认 P2~P4 待命且探测流量为 0；暂停/恢复时 `demand_detail` 正确显示 `paused/backpressure`，不增线。
4. 人为限制 P1 或选低带宽节点，确认持续等待后仅按需验证下一优先级，验证通过才参与聚合；P2 能力不足时跳过 P2 后验证 P3，源站整体限速时整体冷却不反复加线。
5. 取消/关闭播放后确认补查、容器探测与备用线路验证停止，RSS/可用内存回到预期范围，无持续上游请求。
6. 用 STRM/外链媒体验证真实长度与时长规则的码率结果；确认指针大小不产生错误码率。
7. 管理端流量表核对有效交付、探测/验证、失败/重试、累计实际读取与总交付一致性。
8. 如需回退：执行回滚快照脚本恢复 v0.5.1，确认配置与代理服务正常。