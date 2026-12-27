# EmbyBond v0.4.0

## 本次更新：Adaptive Priority Bonding（自适应优先级聚合）

v0.4.0 将原来的双线路固定并行架构升级为 **1～4 条线路通用节点池 + 媒体码率感知 + 用户优先级驱动** 的自适应聚合系统，并保留传统并行模式兼容旧配置。

### 核心功能

- **1～4 条线路通用节点池**：管理面板可从 PassWall 节点中自由添加、移除、启用/停用及上下调整顺序，顺序即优先级（P1 最高 → P4 最低）；固定端口槽位 `10901+i`，未启用的槽位不启动线路。
- **三种调度模式**：
  - `smart`（智能优先级，新安装模板默认）：按实际播放媒体的码率 × 安全系数计算目标带宽；
  - `fixed`：使用固定目标带宽；
  - `legacy`：保留原有并行行为，**缺少 `mode` 的旧配置升级后自动按 `legacy` 运行**，不会静默改变现有行为。
- **媒体码率感知**：从已代理的 Emby PlaybackInfo 读取实际 MediaSourceId 对应码率；缺失时按文件大小/时长或轨道码率估算；STRM/未知码率使用 `fallback_bitrate_mbps` 兜底。目标策略支持 `moderate`(1.2×)、`balanced`(1.5×)、`fast`(2.0×) 与 `custom` 安全系数，另有可选 `max_target_mbps` 上限。
- **严格优先级与缺口补充**：P1 满足目标时 P2～P4 待命；持续存在真实下载需求且高优先级供给不足时，按 P1→P2→P3→P4 每次只启用下一路；高优先级线路配额不限（用于探测上限），低优先级线路通过令牌桶把速率限制在“目标 − 所有更高优先级有效供给”的缺口内，不会因速度更快抢占高优先级任务。
- **起播与恢复防抖**：起播观察 `start_window_ms`；吞吐持续不足 `upgrade_wait_ms` 后才升档；高优先级恢复并持续满足目标达到 `recovery_observe_ms` 后，低优先级按 P4→P3→P2 顺序退出并进入 `cooldown_ms` 冷却。线路失败/超时会冷却并立即启用下一健康线路补位。
- **需求状态识别**：区分真实下载需求 `demand`、客户端写阻塞反压 `backpressure`、播放暂停 `paused`、本地缓冲压力 `local_resource`；反压/暂停/本地受限时不升档，样本不足时显示未知/待评估，不伪造精确数值。
- **资源约束**：启用线路共享同一份全局缓冲预算、滑动窗口、`exit_concurrency` 与 `max_active_sessions`，不会按线路数成倍放大媒体内存；纯 Xray 节点由单个 Xray 进程承载，包含 sing-box 节点时由单个 sing-box 进程承载全部所选线路。
- **按 NodeID 流量统计**：按稳定节点 ID 记录本次运行 / 今日 / 本月 / 累计交付字节，支持全部节点或单节点、按周期独立重置；持久化文件采用临时文件替换原子写入，只保存 ID 与计数，不含节点名称或凭据。
- **管理面板升级**：新增线路池优先级编辑、模式/目标策略/高级时序设置、当前线路槽位与状态、会话码率来源/目标/达成情况/需求状态、各线路状态/配额门限/有效速率/交付字节，以及按 NodeID 的流量统计和重置。

### 配置与兼容

- 新增配置字段：`mode`、`target_mode`、`safety_factor`、`max_target_mbps`、`fallback_bitrate_mbps`、`fixed_target_mbps`、`start_window_ms`、`upgrade_wait_ms`、`recovery_observe_ms`、`cooldown_ms`、`stats_file`；`exits` 每项支持稳定 `id`、`disabled`，顺序即优先级，最多 4 条。
- 旧版 `node_a` / `node_b` 请求与旧配置文件继续兼容；旧配置无 `mode` 时默认 `legacy`，新安装模板 `config/openwrt.example.json` 为 `mode=smart`、`target_mode=balanced`、`fallback_bitrate_mbps=80`、`stats_file=/var/lib/embybond/traffic-stats.json`。
- 安装脚本新增 `/var/lib/embybond` 目录（0700），并把升级时的二进制替换改为先备份旧程序到 `/tmp`、移除旧文件后再写入新文件，失败可恢复旧二进制；避免 64–66 MB overlay 上同时存放新旧两个二进制的峰值占用。
- 网页管理端、CLI 摘要及文档同步更新。

### 验证

- 本地 `go vet ./...` 无输出，`go test ./... -count=1` 全部通过（admin、config、passwall、proxy）；内嵌 JavaScript 通过 `node --check`。
- 新增自动化测试覆盖：目标带宽解析（API/大小+时长/流码率/STRM/缺失/上限/fixed/legacy）、PlaybackInfo 多版本匹配与暂停隔离、1～4 路逐级启用与每路缺口配额、低优先级高速不抢占、恢复观察退出与冷却、反压/暂停/本地压力不升档、故障切换与恢复回归优先级、流量按 NodeID 持久化/跨日跨月/改名保留/独立重置、真实 HTTP 端到端缺口补位、1～4 路 `BuildPool` 与非法组合拒绝。
- 真实 Redmi AX6S（MT7622，ARM64，244 MB 内存）实测：
  - 管理端“测试”对 2/3/4 路混合节点（VLESS Reality + VLESS Reality + Hysteria2 + TUIC）全部通过登录、发现媒体域名、206 Range、内容一致性、采样校验与并行拉取；1 路也通过；
  - 真实媒体（7.3 Mbps）在 `smart/balanced` 目标 11 Mbps 下仅 P1 工作（36.4 Mbps 有效供给 > 目标），P2～P4 待命且交付 0 字节；30 秒传输约 114 MB，客户端平均 30.3 Mbps；
  - 临时将自定义安全系数调高至目标 102.6 Mbps 后，同一播放会话中约 4.8 s 启用 P2、9.5 s 启用 P3、14.0 s 启用 P4，4 路全部实际交付数据，约 55 秒传输 316 MB，客户端平均 46.0 Mbps；最终配额门限依次为 P2 90 / P3 76 / P4 62.1 Mbps，对应目标扣除更高优先级有效供给后的缺口；
  - 限速慢读（约 6.6 Mbps）测试中，调度器在约 7 s 识别 `demand_state=backpressure`，此后未再启用 P3/P4；详细过程、内存与限制见 `TEST_REPORT.md` 第十三节。
  - 生产已升级到 v0.4.0，最终配置为 `smart/balanced`、4 条线路启用（P1/P2 VLESS Reality、P3 Hysteria2、P4 TUIC），服务与健康检查正常；验证流量统计已重置。
- 尚未在实机完成：4 小时连续播放、真实节点断流后恢复退出的实时演练、暂停/本地缓冲压力的实机触发、非 ARM64 架构实机测试；对应逻辑由自动化测试覆盖。

## 升级说明

- 从 v0.3.4 升级：安装包保留 `/etc/embybond/config.json`、线路配置、管理认证文件与流量统计目录；旧配置默认按 `legacy` 运行，可在面板切换到 `smart` 并调整节点优先级。
- 面板“测试/应用”若发现媒体源不提供强 ETag（例如使用 STRM 且源站无强 ETag），需要在高级设置选择 `sampled`（生产既有配置已为 `sampled`），否则 `strict` 会按安全策略只走单线路。
- 升级前已在路由器创建 `/root/embybond-rollback-v0.3.4/`：包含 `baseline.tar.gz`（程序、配置、init 脚本与 LuCI 文件，不含 `admin-auth.json`）和 `rollback.sh`，基线 SHA-256 为 `4b5d9a4b18b1a6c3c06927adb1dc38ce0e24721de82968ab25c808477b23f76c`。

## 回滚说明

```sh
sh /root/embybond-rollback-v0.3.4/rollback.sh
```

回滚脚本会停止三个 EmbyBond 服务、恢复 v0.3.4 的程序、旧版配置、服务脚本与 LuCI 文件并重启服务。`admin-auth.json` 不在基线包内，因此当前管理员密码与密保保持不变。回滚包已创建并校验，但本轮未在实机上执行回滚切换演练。