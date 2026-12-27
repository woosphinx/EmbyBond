# EmbyBond v0.5.3 更新日志

发布日期：2026-12-27
基线：v0.5.2（配置格式不变，可直接覆盖 `/usr/bin/embybond`，无需修改 `/etc/embybond/config.json`）

## 修复内容

### 1. 修复优先级倒挂导致 P1 零交付
- 根因：v0.5.2 的 `adaptiveScheduler.chooseExit` 先遍历低优先级 gap-limited 线路、再遍历最高优先级无限线路。当 P2 的令牌桶按带宽缺口获得配额后，任何空闲 worker 都会优先取到 P2 任务；P2 最多占满 `exit_concurrency` 个在途任务后，P1 完全拿不到 worker，出现“P1 工作中、配额不限、上游实测 0 Mbps、在途 0”的假工作状态。
- 修复：恢复严格优先级顺序，`sc.order` 按 P1→P4 遍历；P1（最高优先级无限线路）先用满自身并发槽位，低优先级线路只能在剩余 worker 中按令牌桶配额补充带宽缺口。
- 新增回归测试：`TestV052ChooseExitStrictPriorityAndGapFilling`（P2 令牌充足时仍必须先生成 P1 任务，P1 达到并发上限后才轮到 P2）。

### 2. 修复懒验证模式 worker 数量只按初始单线路计算
- 根因：`aggregate` 使用 `len(active) * exit_concurrency` 计算 worker 数量；v0.5.2 引入 `probeMetadataLazy` 后 `active` 初始只有 1 条基础线路，导致总 worker 固定为 4。即使 P1 优先，也可能被自己的并发上限占满而无法与 P2～P4 并行。
- 修复：worker 数量按整个可能参与的线路池计算（懒验证模式为全部启用线路），仍由 `window_mb` / 内存槽位上限严格封顶，不增加最大内存占用。
- 新增测试：`TestV052AggregateWorkerCountCoversLazyPool`。

### 3. 清理暂停恢复后的陈旧状态说明
- 根因：非需求状态释放低优先级线路时把保留的 P1 标记为 `kept during paused/backpressure/...`；恢复真实下载需求后该文案未刷新，面板错误显示 P1 仍在等待暂停。
- 修复：恢复 demand/startup 时清除 `kept during ...` 文案，恢复为 `highest-priority active exit`。
- 新增测试：`TestV052ResumeDemandClearsKeptReason`。

## 修改文件
- `internal/proxy/adaptive.go`：`chooseExit` 严格优先级调度、恢复需求时刷新原因；新增 `strings` 导入。
- `internal/proxy/media.go`：`aggregateWorkerCount` 按线路池计算 worker 数量并在 `aggregate` 使用。
- `internal/proxy/v052_test.go`：新增 3 个回归测试。
- `internal/version/version.go`：版本号 `0.5.3`。
- `README.md`：当前版本与 v0.5.3 修复说明。

## 验证结果
- Windows 本机：`go vet ./...` 通过；`go test ./... -count=1` 全部通过（admin、config、passwall、proxy）。
- Linux 云主机：`go test -race ./... -count=1` 全部通过，无 DATA RACE。
- `scripts/build-openwrt.ps1 -Arch arm64` 构建成功并部署到生产 Redmi AX6S（固件 aarch64/OpenWrt）。
- 实机部署：arm64 二进制已覆盖生产 Redmi AX6S（固件 aarch64/OpenWrt），`/usr/bin/embybond --version` 为 `0.5.3`，健康接口 `ok`，配置未改动。
- 待用户重新发起播放后做实时 P1 在途请求、各线路交付字节与缓冲连续性采样确认。

## 回滚
- 路由器保留 `/root/embybond-rollback-v0.5.1/`（v0.5.1 二进制、配置快照、`rollback.sh`）。
- 回滚命令：`sh /root/embybond-rollback-v0.5.1/rollback.sh`。
- v0.5.3 未修改 `/etc/embybond/config.json`。

## 已知未覆盖
- 本次仅实机验证 P1 优先调度与聚合恢复；不改变 v0.5.2 的码率学习、动态余量等其他策略。
- 尚未推送到 GitHub / 发布 Release。