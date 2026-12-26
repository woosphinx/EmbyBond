# EmbyBond v0.3.1 — P0/P1 整改补强与无 ETag 媒体源采样校验

v0.3.1 在 v0.3.0 的 P0/P1 整改基础上修复实机验证发现的两个问题；客户端使用方式不变，仍然只需填写 `http://<路由器局域网IP>:8098` 与原 Emby 账号密码。

## 修复与新增

- **修复滑动窗口/全局预算边界死锁**：当 `global_buffer_mb` 只能容纳的块数小于 `window_mb / chunk_size_kb` 的槽位数时，原实现可能让后到的块占满全部缓冲区并等待队首块写出，形成循环等待。现在聚合槽位数与 Worker 数同时受 `global_buffer_mb / chunk_size_kb` 上限约束，并新增 `TestBudgetSmallerThanWindowDoesNotDeadlock` 回归测试。
- **新增 `entity_validation` 配置与网页高级选项**：
  - `strict`（默认，最安全）：源站必须返回一致的强 ETag，并比对首/中/尾各 64 KiB 的 SHA-256，否则只走单线路透传。
  - `sampled`（显式选择）：源站没有 ETag/Last-Modified 时，仍必须由两条线路分别读取首/中/尾各 64 KiB、SHA-256 完全一致后才允许聚合。局限：无法识别播放途中源文件被原位替换，适合自己可控的自建/对象存储源站。
- **管理面板测试与生产配置对齐**：线路测试现在会按所选校验模式判断；`strict` 模式下发现媒体源无强 ETag 会明确提示改用 `sampled`，不再出现“测试说支持、实际却回退单线路”的不一致。
- **管理面板**：新增“无 ETag 媒体源的实体校验（高级）”选择；状态接口返回当前 `entity_validation`；`/api/apply` 支持保存该选项。
- **实机证据（非破坏性，独立端口）**：在 ARM64 OpenWrt 路由器上使用独立端口与真实双线路完成验证：管理端匿名访问 401、登录后 200、无 CSRF 写操作 403、登出后 401；真实 2 MiB Range 聚合返回 206，两条线路各交付 1,048,576 字节，`dual_exit_delivered=true`、`parallel_delivered=true` 且存在并行重叠；隔离实例 RSS 约 14.8 MB。详见 [TEST_REPORT.md](TEST_REPORT.md)。

## 升级说明

- 从 v0.3.0 升级：保留 `/etc/embybond/config.json` 和已有线路配置；缺少 `entity_validation` 时默认按 `strict` 生效。
- 如果媒体源（如自建 Emby / 对象存储）不返回 ETag：请在管理面板高级选项中选择“采样校验”，或在配置中加入 `"entity_validation": "sampled"`，否则会按安全策略只走单线路。
- 从 v0.2.0 升级：旧配置缺少的新字段按 `global_buffer_mb=12`、`max_active_sessions=2`、`entity_validation=strict` 生效。
- 管理面板仍使用独立管理员密码；升级不会重置。忘记密码或旧版本升级后尚未设置时，SSH 执行 `embybond --set-admin-password`。

## 回滚说明

- 配置应用失败会自动恢复旧配置并重启旧服务；回滚失败时面板会明确报告并提示手动命令。
- 版本回滚：将 `/tmp/embybond.bin.bak` 恢复为 `/usr/bin/embybond`（或安装包内的备份）并重启 `/etc/init.d/embybond`、`/etc/init.d/embybond-admin`；不会改动 PassWall 节点、默认路由或防火墙规则。

## 验证范围与已知限制

- 已完成：本地模拟源自动化测试（含新增死锁回归、`strict`/`sampled` 模式、同长度异内容拒绝）、GitHub Actions（gofmt/vet/普通测试/Race Detector/20 次并发压力/四架构交叉编译）、真实 ARM64 OpenWrt 独立端口管理端与双线路聚合验证。
- 未完成：生产 8098 正式切换、30 分钟原生客户端长测、同总并发数公平带宽对照实验、P2 首帧/慢线路优化；不引用 v0.2.0 数据替代。