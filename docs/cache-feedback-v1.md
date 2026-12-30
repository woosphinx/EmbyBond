# Cache Feedback Protocol v1

本文档是 EmbyBond **Cache Feedback Protocol v1** 的权威规范，适用于 OpenWrt 版 EmbyBond 与 Android TV EBCache / EmbyBond Desktop 之间的跨设备缓存反馈，也定义本机轮询模式与新协议共存时的兼容边界。

- 当前核心版本：`0.6.1`（核心版本与协议版本独立演进）。
- 协议版本：`1`（`cache_feedback_protocol_min = 1`，`cache_feedback_protocol_max = 1`）。
- 接口：`POST /__embybond/cache-feedback/v1` 与配对接口 `POST /__embybond/cache-pair/v1`，**默认关闭**。
- 反馈只描述电视端 EBCache 的真实缓存状态，不直接启动、停止或切换任何线路；线路调度仍由 OpenWrt EmbyBond 的唯一共享聚合核心决定。

## 1. 兼容性与模式

| 模式 | 配置 | 行为 |
| --- | --- | --- |
| 独立调度（默认） | 无反馈配置 | 保持原有固定倍率/自适应调度，不依赖任何反馈 |
| 本机轮询（保留） | `cache_feedback_url` | EmbyBond 主动拉取本机 EBCache 状态，旧行为不变 |
| 跨设备主动反馈（新增） | `cache_feedback_server_enabled: true` | 电视端每秒一次 `POST` HTTPS 反馈到路由器专用端口 |
| 局域网 HTTP 兼容（v0.6.1） | 上述基础上再设置 `cache_feedback_lan_http_compat: true` | 允许 EBCache Android TV v0.4.x 直接通过 EmbyBond 主 HTTP 端口（如 `http://192.168.3.1:8098`）配对与发送反馈，仅限可信家庭局域网使用 |
| 两种模式并存 | 同时配置 | 优先使用绑定到当前播放会话的跨设备反馈；不可用时回退本机轮询；都不可用时回退独立调度 |

跨设备反馈是**可选增强**，不是播放依赖。任何认证失败、协议不支持、会话不匹配、序号重复、超时未更新、监听器停止或网络中断，都必须让调度器立即恢复原独立调度，**禁止因此中断或重连媒体流**。

新增配置项全部带默认值，旧版本配置文件无需迁移，旧版本 EmbyBond 也会忽略未知字段；新版本在未开启跨设备反馈时行为与 v0.5.20 保持一致。

## 2. 媒体会话标识

媒体响应继续沿用已有响应头：

```http
X-EmbyBond-Media-Id: <opaque-media-session-id>
```

- 该响应头是跨设备反馈的 `media_session_id` 来源。
- 它标识 EmbyBond 当前媒体映射/会话，不是影片名称、Emby Item ID 或文件 URL。
- 电视端不得把完整播放 URL、Token 或 Cookie 发送到反馈接口；只需要保存响应头值。

## 3. 传输与认证

### 3.1 专用 HTTPS 监听器

开启 `cache_feedback_server_enabled` 后，EmbyBond 启动独立的 HTTPS 监听器（默认 `0.0.0.0:8443`，可用 `cache_feedback_listen` 修改）。

- 该监听器**只暴露** `POST /__embybond/cache-feedback/v1` 与 `POST /__embybond/cache-pair/v1`；其他路径一律 `404`。
- `/__embybond/status`、`/__embybond/control`、管理面板和媒体代理路径不会挂载到这个监听器。
- 主监听器上的反馈/配对路径只接受 TLS 请求或回环请求；局域网明文 HTTP 默认得到 `426 tls_required`。显式开启 `cache_feedback_lan_http_compat` 后，来自允许 CIDR 的局域网明文 HTTP 才会被接受，用于兼容通过主端口配对的 EBCache Android TV v0.4.x。
- 最低 TLS 版本为 1.2。

### 3.2 证书与指纹配对

- 若配置了 `cache_feedback_tls_cert_file` 与 `cache_feedback_tls_key_file`，加载该 PEM 证书/私钥，适合把证书持久化到路由器非易失目录以保持指纹稳定。
- 两者都不配置时，进程启动时临时生成 ECDSA P-256 自签名证书（有效 10 年，SAN 包含 `localhost`、主机名、回环地址和路由器私有网卡地址）。该证书只存在内存中，重启后指纹会变化；测试配对后如重启路由器，需要重新确认新指纹。
- 启动日志会输出公开的 SHA-256 证书指纹：

```text
cache feedback v1 HTTPS listening on https://0.0.0.0:8443/__embybond/cache-feedback/v1 cert_sha256=AA:BB:...
```

- 配对流程：管理员在路由器上读取证书指纹，电视端首次连接时固定该指纹（证书 pinning）；同时把独立配对密钥配置到电视端。指纹不是秘密，可以显示；配对密钥是秘密，**禁止写入日志、状态接口或文档示例**。
- 不要复用 Emby 账号密码、API Key、代理节点密码或管理面板密码作为配对密钥。

### 3.3 配对密钥

- 配置项：`cache_feedback_pairing_key`（开启时必须至少 8 个字符；建议使用至少 32 字符的高熵随机值）。
- 建议用操作系统随机源生成至少 32 字节的高熵字符串，例如在路由器上：

```sh
head -c 32 /dev/urandom | base64
```

- 请求头：

```http
Authorization: Bearer <pairing-key>
```

- 路由器使用常量时间摘要比较；认证失败返回 `401 unauthorized`，不返回密钥信息。

### 3.4 来源与资源限制

| 配置项 | 默认值 | 说明 |
| --- | --- | --- |
| `cache_feedback_allowed_cidrs` | 空 | 为空时只允许回环、RFC1918 私有网段和 IPv6 链路本地地址；填写后严格按 CIDR 白名单匹配 |
| `cache_feedback_max_body_bytes` | `16384` | 请求体上限，范围 1024–131072；超过返回 `413` |
| `cache_feedback_rate_limit_per_sec` | `10` | 每个来源 IP / 每个 `device_id` 每秒请求上限，范围 1–100；超过返回 `429` |
| `cache_feedback_max_active_sessions` | `8` | 同时有效的反馈会话上限，范围 1–64；超过返回 `429 too_many_active_sessions` |

建议只允许电视机所在网段，例如 `192.168.3.0/24`，不要直接开放到公网。路由器防火墙不应把 8443 端口映射到 WAN。

### 3.5 配对接口（v0.6.1）

`POST /__embybond/cache-pair/v1`（专用 HTTPS 监听器与主监听器在允许条件下都可访问）：

```http
POST /__embybond/cache-pair/v1 HTTP/1.1
Content-Type: application/json

{
  "protocol_version": 1,
  "device_id": "tv-livingroom-01",
  "device_name": "EBCache Android TV",
  "pairing_code": "<管理员在面板生成或复制的配对码>"
}
```

成功返回 `200`：

```json
{
  "ok": true,
  "protocol_version": 1,
  "token": "<与 cache_feedback_pairing_key 相同的反馈 Bearer token>",
  "endpoint": "/__embybond/cache-feedback/v1"
}
```

- 仅支持 `POST`，协议版本必须为 `1`；`device_id`/`device_name` 最长 128 字符且不得包含控制字符。
- 配对码即 `cache_feedback_pairing_key`，采用常量时间摘要比较；错误返回 `401 unauthorized`，不泄露配置值。
- 每个来源 IP 每秒最多 5 次配对尝试，超过返回 `429 rate_limited`；请求体上限 4 KiB。
- 来源仍受 `cache_feedback_allowed_cidrs` 限制，不在允许范围返回 `403 source_not_allowed`；未开启跨设备反馈时返回 `404 cache_feedback_disabled`。
- 配对成功只写诊断事件，不记录配对码或完整设备信息。当前版本不签发独立 per-device token，所有已配对设备共用同一个配对密钥；更改配对码后需在电视端重新配对。

## 4. 请求

```http
POST /__embybond/cache-feedback/v1 HTTP/1.1
Host: 192.168.3.1:8443
Authorization: Bearer <pairing-key>
Content-Type: application/json

{
  "protocol_version": 1,
  "device_id": "tv-livingroom-01",
  "session_id": "ebcache-7f3c2a",
  "media_session_id": "m_9d2a1b7c4e",
  "seq": 42,
  "contiguous_forward_bytes": 41943040,
  "cache_capacity_bytes": 268435456,
  "forward_high_watermark_bytes": 251658240,
  "forward_low_watermark_bytes": 67108864,
  "estimated_bitrate_mbps": 18.5,
  "playback_rate": 1.0,
  "playback_active": true,
  "paused": false,
  "cache_state": "healthy",
  "starvation_count": 0,
  "starvation_duration_ms": 0,
  "reconnect_count": 0,
  "updated_at": 1798500000000
}
```

### 4.1 字段定义

| 字段 | 类型 | 可空 | 说明 |
| --- | --- | --- | --- |
| `protocol_version` | integer | 否 | 必须为 `1`；其他值返回 `400 unsupported_protocol` |
| `device_id` | string | 否 | 设备稳定标识（如 Android ID 的哈希或随机安装 ID），1–128 字符，建议 `[A-Za-z0-9._:-]`；重启后保持稳定 |
| `session_id` | string | 否 | 本次 EBCache/播放器启动会话标识；与 `device_id` 组合区分同一设备的不同运行会话 |
| `media_session_id` | string | 否 | 来自 `X-EmbyBond-Media-Id` 响应头的值，用于关联 EmbyBond 当前媒体会话 |
| `seq` | integer | 否 | 同一 `(device_id, session_id, media_session_id)` 内单调递增的正整数；建议从 1 开始，每次反馈 +1 |
| `contiguous_forward_bytes` | integer | 否 | 从当前播放位置开始**连续可读的前向缓存字节数**；不是累计下载量，也不是缓存目录总大小 |
| `cache_capacity_bytes` | integer | 否 | EBCache 为当前媒体配置的缓存容量上限，必须 > 0 |
| `forward_high_watermark_bytes` | integer | 否 | 前向高水位字节数，必须 > 0 且不超过 `cache_capacity_bytes` |
| `forward_low_watermark_bytes` | integer | 否 | 前向低水位字节数，必须 ≥ 0 且不超过高水位 |
| `estimated_bitrate_mbps` | number | 是 | 电视端估算的当前媒体码率（Mbps，十进制约 1 Mbps = 1,000,000 bit/s）；为 `null` 或缺失时路由器只信任自身可信码率，否则回退独立调度 |
| `playback_rate` | number | 是 | 当前播放倍速，范围 0.1–16；`null` 时使用 Emby 播放进度报告的倍速，仍无则按 1.0；路由器只会乘一次 |
| `playback_active` | boolean | 否 | 主播放读取器是否正在消费数据；`false` 会让路由器进入 paused 路径，不把低吞吐误判为线路能力不足 |
| `paused` | boolean | 是 | 播放器是否暂停；`true` 时即使 `playback_active` 为 `true` 也按暂停处理 |
| `cache_state` | string | 否 | 电视端自描述状态，≤ 32 字符，建议 `healthy` / `filling` / `low` / `starved` / `paused` / `full`；路由器不依赖此字符串做安全判定，可接受未知值 |
| `starvation_count` | integer | 否 | 自本次播放会话开始累计的真实缓存饥饿次数，≥ 0，单调不减 |
| `starvation_duration_ms` | integer | 是 | 累计饥饿时长（毫秒），≥ 0；`null` 表示未统计 |
| `reconnect_count` | integer | 否 | 自本次播放会话开始累计的上游重连次数，≥ 0，单调不减 |
| `updated_at` | integer | 否 | 电视端生成该反馈时的 Unix 毫秒时间戳，必须 > 0；**仅作诊断，不参与有效期判断** |

单位约定：所有字节字段为十进制字节数；所有码率为十进制 Mbps；时间为毫秒（除字段名注明外）。

### 4.2 发送频率与生命周期

- 默认每秒发送一次；也可在播放状态变化（开始、暂停、恢复、seek、缓存饥饿、退出）时立即发送一次。
- 电视端必须在退出播放后停止该 `media_session_id` 的反馈；重新开始播放时生成新的 `session_id` 与递增 `seq`。
- `media_session_id` 从媒体响应头 `X-EmbyBond-Media-Id` 获取；如果在同一个 `session_id` 中开始新影片/新 Range 会话，必须使用新的响应头值并重置 `seq`（或从新的最小值开始）。
- 建议实现指数退避：网络失败后不要以超过每秒 1 次的频率重试；连续失败不应影响媒体播放。

## 5. 路由器端校验与状态

### 5.1 隔离键与播放会话绑定

路由器以 `(device_id, session_id, media_session_id)` 作为反馈隔离键，并且必须同时满足：

1. 请求通过 HTTPS（或回环诊断）、来源白名单、配对认证、体积和频率限制；
2. 字段校验通过且 `protocol_version == 1`；
3. `media_session_id` 对应一个**当前真实活跃的 EmbyBond 聚合播放会话**（活跃会话由媒体传输线程注册，播放结束/取消即移除）；
4. 同一隔离键的 `seq` 严格大于已接收的最后一个 `seq`；旧序号和重复序号返回 `409 stale_sequence`，且不刷新旧反馈；
5. 同一隔离键绑定到一个具体活跃播放会话 ID；如果原播放会话已结束而 `media_session_id` 出现新的活跃会话，允许重新绑定到新的活跃会话。

路由器不会仅凭影片名、客户端 IP 或 `media_session_id` 做全局匹配；`media_session_id` 只用于找到候选活跃会话，最终必须校验并绑定到活跃播放会话实例。若找不到活跃会话，返回 `409 playback_session_mismatch`，旧缓存反馈不会被更新。

### 5.2 有效期与时钟

- 反馈有效期固定为 **3 秒**，按路由器接收到请求时的本地单调时间计算（`received` 时间戳，`time.Time` 单调时钟）。
- `updated_at` 只用于状态展示/诊断，不比较电视与路由器系统时间；即使电视时间快/慢数小时，只要本地 3 秒内收到且会话有效，反馈仍有效。
- 超过 3 秒没有新反馈（或新反馈被拒绝导致旧记录过期）时，调度器立即回到独立调度。

### 5.3 响应

成功：

```json
{
  "ok": true,
  "protocol_version": 1,
  "accepted_seq": 42,
  "ttl_ms": 3000
}
```

错误统一格式：

```json
{
  "ok": false,
  "code": "stale_sequence",
  "error": "sequence number was already received for this session",
  "protocol_version": 1
}
```

| HTTP | `code` | 含义 |
| --- | --- | --- |
| `200` | — | 已接受 |
| `400` | `invalid_json` / 各字段 `invalid_*` | 载荷格式或字段非法 |
| `400` | `unsupported_protocol` | 协议版本不在支持范围 |
| `401` | `unauthorized` | 缺少或错误的 Bearer 配对密钥 |
| `403` | `source_not_allowed` | 来源 IP 不在允许范围 |
| `404` | `cache_feedback_disabled` / `not_found` | 未开启跨设备反馈或路径错误 |
| `405` | `method_not_allowed` | 非 `POST` |
| `409` | `stale_sequence` | 旧序号或重复反馈（不更新状态） |
| `409` | `playback_session_mismatch` | 无匹配的当前活跃播放会话 |
| `413` | `body_too_large` | 请求体超过上限 |
| `426` | `tls_required` | 非回环来源使用了明文 HTTP |
| `429` | `rate_limited` / `too_many_active_sessions` | 触发频率或活跃会话上限 |
| `503` | `feedback_unavailable` | 内部反馈存储不可用 |

任何非 `200` 响应，电视端都只需记录计数/退避，不应中断播放或停止向 EmbyBond 请求媒体。

## 6. 缓存水位调度算法

路由器只保存必要的调度窗口和反馈状态；缓存内容仍由电视端 EBCache 保存。反馈处理只做短内存操作，不阻塞媒体传输线程。

### 6.1 可信码率与消费码率

- 优先使用 EmbyBond 自己识别且可信度 ≥ 0.60 的媒体码率；否则使用反馈中的 `estimated_bitrate_mbps`；两者都不可用时反馈视为 `bitrate_untrusted`，回退独立调度。
- 消费码率：

```text
consumptionMbps = trustedBitrateMbps × playbackRate
```

`playbackRate` 取反馈的 `playback_rate`（若提供且合法），否则取 Emby 播放进度倍速，否则为 1.0。倍速只乘一次；`consumptionMbps` 同时用于保护时长和动态目标计算。

### 6.2 保护时长

```text
protectionSeconds = contiguousForwardBytes × 8 / (consumptionMbps × 1,000,000)
```

- 必须使用真实连续前向缓存 `contiguous_forward_bytes`，**不得**使用累计下载量、整个缓存目录大小或历史峰值。
- 水位分界默认按 10s / 30s / 60s；如果高水位保护上限（`forward_high_watermark_bytes` 对应的可播放秒数）不足以覆盖 60s，则按以下比例动态缩放到当前媒体：

```text
maxProtectionSec = highWatermarkBytes × 8 / (consumptionMbps × 1,000,000)
scale = min(1.0, maxProtectionSec × 0.90 / (60 × 1.15))
boundaries = 10s × scale, 30s × scale, 60s × scale
```

### 6.3 动态倍率表（Desktop 对齐）

| 连续前向保护时长 | 倍率 | 变化规则 |
| --- | --- | --- |
| `< 10s × scale`（极低水位） | `3.0×` | 立即升档，目标立刻提高 |
| `10s–30s × scale`（低水位） | `2.0×` | 立即升档 / 降档需滞回 |
| `30s–60s × scale`（正常） | `1.5×` | 立即升档 / 降档需滞回 |
| `≥ 60s × scale`（充足） | `1.2×` | 降档需持续 15 秒且超过分界 15% |

```text
targetMbps = min(consumptionMbps × dynamicMultiplier, MaxTargetMbps)
```

- 升档（提高目标倍率）立即生效；降档（降低目标倍率）需要持续高于当前档位分界 15% 至少 15 秒，避免抖动。
- 当 EBCache 已接近/达到前向高水位（`contiguous_forward_bytes ≥ 95% × forward_high_watermark_bytes`）、播放器暂停、`playback_active=false` 或下游背压时，低吞吐**不得**被判定为线路能力不足，不触发 P3/P4 升档。
- 真实缓存饥饿（低前向缓存且播放器正在消费）时保持立即升档，允许已有 600 ms 快速切片救援逻辑生效；饥饿次数/时长只参与状态与诊断，不直接切换线路。
- 优先级补足策略保持不变：P1/P2 为核心聚合；只有真实缺口超过核心能力时才依次启用 P3/P4；回收时优先 P4 再 P3；不得根据历史峰值直接扣减当前缺口，不得让已激活线路长期拿不到任务，不硬编码节点免费/付费/廉价。

### 6.4 反馈不可用时的回退

以下任一情况发生时，调度器立刻恢复固定倍率独立调度，并保持媒体流继续传输：

- 3 秒内没有有效反馈；
- 跨设备反馈会话不匹配（`playback_session_mismatch`）或绑定到旧播放会话；
- 收到不支持的协议版本；
- 认证/来源/限流/体积拒绝或监听器停止；
- 反馈中缺少可信码率或前向高水位。

回退时状态中会记录最近一次变化类型 `cache_shift_kind = "fallback"` 及原因，便于管理面板定位。

## 7. 状态字段与管理面板

本地 `/__embybond/status` 响应新增/保证以下字段（仅本地管理端或路由器本机可访问，不对局域网暴露）：

```json
{
  "version": "0.6.1",
  "core_version": "0.6.1",
  "git_commit": "<build commit or unknown>",
  "cache_feedback_protocol_min": 1,
  "cache_feedback_protocol_max": 1,
  "cache_feedback": {
    "enabled": true,
    "lan_http_compat": false,
    "mode": "cross_device",
    "protocol_min": 1,
    "protocol_max": 1,
    "listen": "0.0.0.0:8443",
    "tls": true,
    "cert_fingerprint": "AA:BB:...",
    "local_poll_url_configured": false,
    "active_sessions": 1,
    "accepted": 42,
    "rejected": 0,
    "last_error": "",
    "last_accepted_at": "2026-12-29T12:00:00Z",
    "last_reject_at": "",
    "ttl_ms": 3000
  }
}
```

`core_version` 是共享聚合核心版本，与 `cache_feedback_protocol_min/max` 独立管理。状态接口不会返回配对密钥、Authorization、Cookie、完整媒体 URL 或 Token。

每个播放会话的 `adaptive` 报告包含：

- `cache_feedback_valid`、`cache_feedback_note`、`cache_feedback_source`（`cross_device` / `local_poll`）
- `cache_protection_sec`、`cache_multiplier`、`cache_full`、`consumption_mbps`
- `target_reason`（目标带宽计算说明）
- `cache_shift_kind`（`upgrade` / `downgrade` / `fallback`）、`cache_shift_reason`（最近一次升降档原因）
- 调试字段：`cache_feedback_samples`、`cache_feedback_valid_samples`、`cache_protection_avg_sec`、`cache_protection_min_sec`、`cache_feedback_valid_ratio`、`cache_multiplier_changes`、`cache_starvation_count`、`cache_reconnect_count`、`cache_forward_high_watermark_bytes`、`cache_forward_low_watermark_bytes`、`cache_session_id`、`cache_tier`

管理面板总览优先显示当前播放状态、媒体码率与原始大小、目标带宽、各线路有效贡献、电视缓存保护时长、当前反馈状态和最近一次升降档原因；调试字段折叠。

## 8. 配置示例

字段均为独立配置，`cache_feedback_server_enabled` 默认 `false`。开启示例（示例密钥只是占位符，不要使用）：

```json
{
  "cache_feedback_server_enabled": true,
  "cache_feedback_lan_http_compat": false,
  "cache_feedback_listen": "0.0.0.0:8443",
  "cache_feedback_pairing_key": "REPLACE_WITH_AT_LEAST_32_RANDOM_CHARACTERS",
  "cache_feedback_allowed_cidrs": ["192.168.3.0/24"],
  "cache_feedback_max_body_bytes": 16384,
  "cache_feedback_rate_limit_per_sec": 10,
  "cache_feedback_max_active_sessions": 8
}
```

可选证书持久化（不配置则在内存生成临时证书）：

```json
{
  "cache_feedback_tls_cert_file": "/etc/embybond/cache-feedback-cert.pem",
  "cache_feedback_tls_key_file": "/etc/embybond/cache-feedback-key.pem"
}
```

本机轮询配置 `cache_feedback_url` 与 `cache_feedback_interval_ms` 保持不变。

## 9. 电视端 / Desktop 实现要点

- 媒体请求响应中读取 `X-EmbyBond-Media-Id` 并开始每秒一次反馈。
- 只发送本规范定义字段；不要附加完整 URL、Token、Cookie 或本地路径。
- 使用独立配对密钥与固定证书指纹；缺少任一配置时不要启用跨设备反馈，保留本机轮询或独立调度。
- EBCache Android TV v0.4.x 的配对地址填写 EmbyBond 主 HTTP 端口（如 `http://192.168.3.1:8098`）。此时路由器端必须启用 `cache_feedback_lan_http_compat`，并在管理面板“调度策略 → EBCache 协同调度”中生成/复制配对码；配对码与反馈 token 当前共用 `cache_feedback_pairing_key`。该模式会在家庭局域网明文传输配对码与 Bearer token，只应在可信局域网使用，禁止把 EmbyBond 端口映射到公网。
- `contiguous_forward_bytes` 只统计从当前播放位置连续可读的前向字节；发生 seek 后立刻重新计算，不要沿用 seek 前统计。
- `playback_active` 反映主播放读取器是否消费；暂停、缓冲完成且无读取需求时设为 `false` 或 `paused=true`，避免路由器误判线路能力不足。
- `playback_rate` 变化时下一次反馈立即上报；路由器端只乘一次倍速。
- 收到任何非 2xx（除 429 退避外）都不要停止媒体播放；连续失败时保持独立调度体验。
- Desktop 如需固定共享聚合核心，固定到包含本文档与实现的核心版本 / 提交，不要复制第二套调度算法；平台专属逻辑（Windows 进程/Clash/凭据/UI）保留在 Desktop。

## 10. 安全与资源检查清单

- [ ] 跨设备反馈默认关闭，开启前未暴露专用监听端口。
- [ ] 专用 HTTPS 监听器只服务 `/__embybond/cache-feedback/v1` 与 `/__embybond/cache-pair/v1`；`/status`、`/control`、管理端仅限路由器本机/管理端访问。
- [ ] 仅当电视端 EBCache 版本确实需要主端口明文配对时才开启 `cache_feedback_lan_http_compat`，并确认端口不会暴露到 WAN。
- [ ] 配对密钥 ≥ 8 字符（生产建议 32 字符以上），来自随机源，不在日志/状态/配置示例/提交中泄露。
- [ ] 客户端固定证书 SHA-256 指纹（或使用受信任证书），最低 TLS 1.2。
- [ ] `cache_feedback_allowed_cidrs` 仅包含电视所在私有网段；路由器 WAN 不映射 8443。
- [ ] 请求体大小、频率、活跃会话均有上限；过期记录不会无限积累。
- [ ] 反馈路径不记录完整 URL、Token、Cookie、Authorization 或配对密钥。
- [ ] 反馈失效/错误不会中断或阻塞媒体传输。