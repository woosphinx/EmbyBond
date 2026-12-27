# EmbyBond v0.5.1 — 时长补查与未知码率调度收敛

发布日期：2026-12-27

本版本解决 v0.5.0 在部分 STRM/外链媒体上“总长度可读、但 Emby API 不返回 `RunTimeTicks`”导致的码率仍为 `unknown`，以及客户端暂停/不读取时自适应报告停在旧需求状态的问题。核心变化是：**先补查媒体时长（API 优先，容器头兜底），拿到真实平均码率后立即收敛到所需线路；拿不到时收紧未知码率的升档门槛；调度评估与媒体写循环解耦，暂停时状态也能及时更新。**

## 重点修复

- **媒体时长补查（`GET /Users/{uid}/Items/{itemId}?Fields=RunTimeTicks,MediaSources`）**
  - 从已代理的 Emby 客户端请求中临时捕获授权（`X-Emby-Token` / `X-MediaBrowser-Token` / `api_key` / `Authorization`），仅在内存中按客户端 IP 缓存 30 分钟（最多 64 条），不写日志、状态或磁盘。
  - 当媒体首次 Range 已知总长度，但媒体资料缺码率/时长时，异步补查条目详情；1.5 秒超时、响应上限 1 MiB、按 `clientIP|itemID|mediaSourceId` 去重；成功缓存 30 分钟，失败冷却 10 分钟。
- **容器时长兜底（API 仍无时长时）**
  - 使用已签名的媒体 URL 通过一条工作线路做小范围 Range（前 256 KiB；MP4 必要时再读尾部 256 KiB），解析 MKV EBML `Info/Duration`（含 `TimestampScale`）或 MP4 `mvhd`，写入媒体资料并标记 `duration_source=container-range`。
  - 总超时 2 秒，仅对完整长度 ≥ 16 MiB 的媒体执行，避免小文件与测试场景产生额外上游流量。
- **拿到时长后立即收敛**
  - 刷新目标码率、取消未知码率验证、回滚未完成验证的候选线路、清除排空/短缺/冷却状态；若目标为强制且最高优先级活动线路有效吞吐已达到目标的 95%，立即释放其余低优先级线路。
- **未知码率升档收紧**
  - 未知码率升级到参考值必须同时满足：存在队头等待证据、有序交付明显偏低（> 0.05 Mbps 判定）、且播放进度确实在前进（20 秒内位置增加且更新时间前进）。
  - 暂停、后台缓冲、无进度更新时不再因为 60 Mbps 非强制参考值而升档。
- **无读取时自适应状态不再陈旧**
  - `adaptiveScheduler` 增加独立的 300ms 后台评估循环，不再依赖可能阻塞在客户端写循环中的评估调用；客户端暂停、反压或停止读取时，`demand_state=backpressure/no_demand` 能及时刷新并释放低优先级线路。

## 真实验证结果（Redmi AX6S / MT7622 / ARM64 / 256 MB，生产 4 路真实节点）

测试媒体为一次真实的 Emby 外链条目（`Type=Episode`，`container=strm`）：`Content-Range` 总长 10,878,344,415 字节；播放器显示时长 2 小时 14 分 17 秒（8057 秒）；Emby API 的 `RunTimeTicks=null`、`Size=0`、`Bitrate=null`；容器头 `Duration=8,088,741`（约 8088.741 秒，默认 `TimestampScale=1,000,000` ns）。

1. **冷启动补查（首次播放）**
   - `duration_lookup_seen=1`、`duration_container_seen=1`、`duration_container_found=1`；
   - `last_duration_lookup`: `kind=container-range`、`status=206`、`raw_bytes=262144`、`encoding=mkv`、`had_duration=true`；
   - 结果：媒体时长 8089 秒、平均码率 **10.76 Mbps**（`bitrate_source=http-range-duration`）、动态目标 **16.14 Mbps**（`target_source=bitrate-aware`、`target_mandatory=true`）、`duration_source=container-range`；
   - 仅 P1 工作，P2～P4 全部 `standby`、0 字节交付；会话原因记录“已补查媒体时长 8088 秒，实际媒体码率 10.76 Mbps，目标 16.14 Mbps”。
2. **复播 48 秒（含主动读取、暂停、恢复）**
   - 客户端实际读取 46,792,704 字节；全程媒体码率 10.76 Mbps、目标 16.14 Mbps，P1 为默认唯一工作线路。
   - 播放中 P1 瞬时有效吞吐回落到约 7 Mbps 并出现持续供给不足时，调度器按规则进入 `upgrade_state=waiting`，短暂启用 P2 验证，满足目标后 P2 自动回到 `standby`；没有像 v0.5.0 那样因未知码率 60 Mbps 长期四路全开。
   - 暂停读取 10 秒：`delivered_bytes` 停在 40,370,176，客户端交付速率降为 0；约 1 个采样周期内报告切换为 `demand_state=backpressure`、`supply_state=no_demand`、`target_met=true`，P2～P4 保持 `standby`。
   - 恢复读取 12 秒：P1 单独恢复，P2～P4 继续待命；停止后活动会话归零，无残留会话。
3. **资源占用**：探测完成后主进程 RSS 约 31.4 MB、管理进程约 9.8 MB，系统可用内存约 43.9 MB；服务健康检查 `ok`，无 OOM。

## 自动化验证

- `gofmt -w` 后全量 `go test ./... -count=1` 全部通过（`internal/admin`、`internal/config`、`internal/passwall`、`internal/proxy`），`go vet ./...` 无输出。
- 新增/更新测试覆盖：时长补查成功与去重、401 失败冷却、超时上限、无进度不升档、晚到时长收敛并释放低优先级线路；MKV / MP4 容器头尾解析与无 scale 时长；旧行为端到端缺口补线测试连续 3 轮稳定通过。
- 容器探测的 16 MiB 门槛由 `TestAdaptiveEndToEndSmartGapFill` 暴露：小文件测试会与主媒体流争用同一线路，加入门槛后小文件不再触发容器探测，行为更轻量。

## 已知限制

- 容器时长兜底仅支持 MKV（EBML `Info/Duration`）与 MP4（`mvhd`）；其他容器若 API 也不返回时长，则继续依赖播放消耗自学习与非强制参考调度。
- 未在电视端人工逐项复现暂停/恢复/拖动；实机验证使用真实 Emby 服务、真实媒体流与真实代理线路，通过播放进度上报客户端完成；未做 4 小时以上长稳与多会话并发长测。
- 16 MiB 阈值、30 分钟资料缓存、10 分钟失败冷却为本轮实测后的保守取值，不是不可调整的协议限制。

## 升级与回滚

- 升级只需替换 `/usr/bin/embybond` 并重启 `embybond` 与 `embybond-admin`；保留 `/etc/embybond/config.json` 与已有管理员密码/密保。
- 升级前已创建 v0.5.0 基线快照：`/root/embybond-rollback-v0.5.0/`（`embybond` SHA-256 `d24805bd2ecb6ca9c6f55263b88b5e41a00280b2e774acb6aca5ac93465435f1`、`etc-embybond.tar.gz`、`rollback.sh`）；回滚会恢复 v0.5.0 程序并保留当前配置。
- 源代码与安装包均不包含真实账号、密码、Token、节点密钥、服务器地址、媒体域名或个人配置。