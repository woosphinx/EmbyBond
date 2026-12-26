# EmbyBond v0.3.0 — 安全、内存、并发与协议兼容整改

本版本在 v0.2.0 现有功能基础上完成 P0 与 P1 级整改，不推倒重写，不改变 Emby 客户端的使用方式：仍然只需填写 `http://<路由器局域网IP>:8098` 和原 Emby 账号密码。

## 重点变更

### P0 安全与资源控制

- **管理面板独立认证**：管理员密码使用 PBKDF2-HMAC-SHA256（100,000 次迭代、随机盐）仅保存哈希至 `/etc/embybond/admin-auth.json`（0600）；随机会话 Cookie（HttpOnly、SameSite=Strict、12 小时过期）、CSRF 令牌、退出立即失效、登录失败限流（每 IP 5 次/5 分钟锁定 5 分钟）。
- **首次设置防抢注**：仅允许路由器本机回环地址首次设置，或 SSH 执行 `embybond --set-admin-password`；一键安装脚本首次安装时生成随机 16 位初始管理员密码并打印一次，升级不重置。
- **管理接口防护**：`/api/state`、`/api/check-port`、`/api/apply`、`/api/test` 全部需要登录；写操作校验 Host、Origin、JSON Content-Type、CSRF、64 KiB 请求体上限与请求超时；应用/测试互斥，重复请求返回 409。
- **凭据隔离**：管理 Cookie 与 CSRF 请求头在转发上游 Emby 前剥离；外部媒体请求使用严格请求头白名单。
- **日志脱敏**：控制字符清理，URL 仅保留 `scheme://host/[redacted]`，对密码、Token、Cookie、Authorization、UUID、长随机串及已知节点密钥做替换。
- **详细状态限制**：`/__embybond/status` 仅允许路由器本机访问，新增最小 `/__embybond/healthz` 返回 `ok`；原 8098 Emby API 不受影响。
- **WebSocket 修复**：API 代理正确保留合法 WebSocket 握手（101 升级与双向通信）。
- **全局内存预算**：取消按整部视频总块数预建 Channel，改为固定 Worker/队列/结果槽的滑动窗口 + `global_buffer_mb`（默认 12）全局缓冲池 + `max_active_sessions`（默认 2）并发聚合上限；预算不足跳过对冲，杜绝死锁与重复释放；分块日志改为最近 128 条环形缓存。
- **并发安全**：状态读取不再无锁访问映射 Map，不在全局锁内做网络/排序/JSON 编码，会话快照在锁外逐会话生成。
- **配置校验**：对块大小、窗口、并发、缓冲预算、会话数、对冲延迟、超时、映射数做范围及组合校验，拒绝超出设备能力的配置；旧配置文件向后兼容。

### P1 正确性、统计与工程

- **HTTP 语义**：`If-Range` 透传；HEAD 保留 HEAD 且不返回正文；403/404/416/429/5xx 正确返回并标记 `upstream_error`，错误正文不计入有效交付；429 透传 `Retry-After`；永久 4xx 不作跨出口重试绕过；多 Range / 忽略 Range / If-Range 安全回退透传，不错误拼接。
- **实体一致性**：必须有一致的强 ETag，并抽样比对 prefix/mid/tail 各 64 KiB 的 SHA-256；同长度不同内容自动排除异常出口并回退单线路；分块中途 ETag/Last-Modified/Content-Range/长度变化则失败中止。
- **故障回退**：单线路回退优先使用已探测健康的线路；控制面主线路传输失败时，仅对可安全重放的 GET/HEAD 且响应未提交的请求切备用出口，POST 与 Upgrade 不自动重发。
- **统计准确性**：每个出口活跃时间先求并集，再计算双线路时间交集；区分配置聚合、实际双出口交付、真实并行重叠；分别统计交付字节、各线路上游读取、对冲/冗余、HTTP 错误正文、重试；面板不把正常播放误报为聚合成功。
- **配置回滚**：区分文件不存在与读取失败；备份、写入、恢复、服务重启、健康检查（HTTP 200 `ok`，不再只看端口）错误全部检查；回滚失败明确提示原因与手动恢复命令。
- **统一版本与 CI**：新增 `internal/version`，`--version`、管理面板、状态接口、日志、发布流程统一读取；`release.yml` 注入 Version/Commit 并拒绝发布 `-dev` 版本；新增 `.github/workflows/ci.yml` 执行 gofmt、go vet、普通测试、Race Detector（含 20 次并发重复）和四架构交叉编译。

## 升级说明

- 从 v0.2.0 升级：保留 `/etc/embybond/config.json` 与已有线路配置；旧配置缺少的新字段自动按 `global_buffer_mb=12`、`max_active_sessions=2` 生效。
- 升级后首次打开管理面板需要管理员密码：如果是由一键脚本首次安装，使用安装时打印的初始密码；如果是旧版本升级或忘记密码，SSH 执行 `embybond --set-admin-password`。
- 建议低内存（256 MB）路由器参数：`chunk_size_kb=512`、`window_mb=8`、`exit_concurrency=4`（或 2）、`global_buffer_mb=12`、`max_active_sessions=2`。

## 回滚说明

- 应用配置失败会自动恢复旧配置并重启旧服务；若回滚步骤本身失败，管理面板会明确报告，按提示 SSH 执行 `/etc/init.d/embybond-exits restart` 与 `/etc/init.d/embybond restart` 并查看 `logread -e embybond`。
- 版本回滚：安装脚本会把旧二进制备份到 `/tmp/embybond.bin.bak`；恢复该文件并重启三个 EmbyBond 服务即可。升级/卸载不会改动 PassWall 节点配置、默认路由或防火墙规则。

## 验证范围与已知限制

- 已完成：本地模拟源自动化测试（管理端安全、内存、并发普通测试、HTTP/回退、统计时间轴、WebSocket、配置校验、回滚失败、PassWall 解析）；详见 [TEST_REPORT.md](TEST_REPORT.md)。
- 待 CI 确认：`go test -race ./...` 与多架构交叉编译在 GitHub Actions Linux amd64 上执行；开发机为 Windows 且无 C 编译器，未在本地运行 Race。
- 未完成：路由器实机切换与 30 分钟原生客户端播放验收、同总并发数公平带宽对照实验、P2 首帧延迟/慢线路优化。需用户授权维护时段后执行，不引用 v0.2.0 数据替代。