# EmbyBond v0.3.3 — 新增 VMess 协议支持

v0.3.3 将 PassWall 中的 **VMess** 节点加入 EmbyBond 支持的协议列表，Emby 客户端使用方式、代理端口 8098 和管理端口 8099 均保持不变。

## 新增

- 管理面板自动识别 PassWall 的 VMess 节点：
  - `type='Xray' protocol='vmess'` 节点由 EmbyBond 自带的 Xray 独立运行；
  - `type='sing-box' protocol='vmess'` 节点由 sing-box 独立运行；
  - VMess 与 VLESS Reality、Hysteria2、TUIC 之间可任意混合选择两条线路。
- 支持 VMess 常用传输与加密参数：
  - 传输方式：TCP/RAW、WebSocket、gRPC、HTTPUpgrade；
  - 可选 TLS（含 SNI、`allowInsecure`、uTLS 指纹）；
  - VMess 加密方式：`auto`、`none`、`zero`、`aes-128-gcm`、`chacha20-poly1305`；
  - `alter_id` 默认 0，WS 的 Host/Path、gRPC ServiceName/多路模式、HTTPUpgrade Host/Path 均从 PassWall 节点读取。
- 暂不支持的 VMess 变体会明确标注原因并在面板中隐藏：mKCP、XHTTP、Reality、TCP HTTP 伪装，以及未知的加密方式或传输方式。

## 验证

- `go vet ./...` 与 `go test ./... -count=1` 全部通过。
- 在 ARM64 路由器上使用真实 PassWall VMess 节点完成非破坏性验证：
  - Xray 双 VMess 配置语法校验通过，两个临时 SOCKS 出口均成功访问外部 HTTPS（HTTP 204）；
  - sing-box 的 VMess + TUIC 混合配置校验通过，两个临时 SOCKS 出口均成功访问外部 HTTPS（HTTP 204）；
  - 合成节点生成的 WS+TLS、gRPC、HTTPUpgrade 配置通过 Xray / sing-box 官方配置校验。
- 验证只使用临时端口和临时文件，完成后已清理；未改动 PassWall、默认路由、防火墙或生产 8098 代理。

## 升级说明

- 使用 v0.3.3 的 `embybond-openwrt-<arch>.tar.gz` 运行 `install.sh` 即可保留现有配置和管理密码。
- 升级后在管理面板刷新节点列表，即可在“线路 A / 线路 B”中看到 VMess 节点；首次使用前建议先点击“测试”确认节点可用并自动探测媒体域名。
- 生产 8098 正式切换与升级后的长时间播放回归仍需在维护时段执行。