# EmbyBond

**多线路协同，让播放更流畅。**

[English](README.md) · [下载安装](https://github.com/woosphinx/EmbyBond/releases) · [更新日志](CHANGELOG.md)

EmbyBond 是一款专为 OpenWrt 路由器设计的轻量级流媒体代理。它将最多四条现有网络线路用于同一个 Emby 视频流，充分利用可用带宽，并缓解短时网络降速造成的播放问题。

专为通过 OpenWrt 路由器上的 PassWall 插件访问 Emby 服务器，并希望叠加多个已有代理节点带宽、不再依赖单条线路的用户设计。本版本需要安装 PassWall（不支持 PassWall2），并配备相应的 Xray 或 sing-box 核心。

继续使用你喜欢的 Emby 播放器，只需将服务器地址改为路由器上的 EmbyBond 地址，再使用原 Emby 账号登录，无需修改播放器。

## 核心功能

- **多线路聚合：** 将同一媒体流的不同数据块分配给 1～4 条独立线路，再按顺序交付。
- **按播放需求调度：** 根据 Emby 元数据、文件大小与时长或实际消耗估算媒体码率，动态调整目标带宽。
- **用户自定义优先级：** 自适应模式下，当 P1/P2 健康且通过校验时共同组成核心聚合；P3/P4 按需补足缺口，能力恢复后反向依次退出。支持优先级补足和容量感知均衡两种分配方式。
- **快速恢复：** 最长四秒的起播加速、约 600 毫秒的短窗口缺口检测，以及针对阻塞队头分块的救援机制，减少卡顿，同时避免无差别重复下载。
- **缓存感知调度：** 收到有效缓存反馈时，根据缓存保护程度调整目标带宽；否则独立调度。
- **适应路由器资源：** 共享有界分块缓冲区与并发预算，避免内存占用随线路数量线性增长。
- **清晰的运行诊断：** 网页控制台显示真实有序交付、媒体码率及来源、线路状态、有效流量贡献及独立的额外流量统计。

## 工作原理

```mermaid
flowchart LR
    A["Emby 服务器 / 媒体源"] --> P["P1–P4 网络线路"]
    P --> B["OpenWrt 上的 EmbyBond"]
    B --> C["Emby 播放器"]
```

EmbyBond 对符合条件的 HTTP 字节范围媒体进行分块，在不同线路之间校验媒体实体一致性，再按正确顺序合并。登录、媒体库浏览等控制请求正常转发。代理不能凭空创造带宽，实际效果取决于线路、接入网络与媒体源。

## 快速开始

**环境要求：** OpenWrt 23.05 或以上、PassWall（非 PassWall2）、至少一个已配置节点，以及相应的 Xray 或 sing-box 核心。建议路由器内存至少 256 MB。ARM64 有既往实机验证记录；x86_64、ARMv7 和小端 MIPS 支持构建，但未获得同等实机验证。

支持 VLESS Reality、VMess、Hysteria2、TUIC 等节点组合，具体取决于核心与传输协议兼容性，详见 [OpenWrt 配置指南](docs/setup.zh-CN.md)。

1. 通过 SSH 或 ttyd 登录路由器。下载并检查安装脚本，以 root 身份运行：

   ```sh
   wget -O /tmp/embybond-install.sh https://raw.githubusercontent.com/woosphinx/EmbyBond/main/scripts/install-oneclick.sh
   sh /tmp/embybond-install.sh --check
   sh /tmp/embybond-install.sh
   ```

   安装脚本从 [Releases](https://github.com/woosphinx/EmbyBond/releases) 下载匹配的已发布安装包、校验 SHA-256，升级时保留现有配置，不安装或修改 PassWall。

2. 打开 `http://ROUTER_IP:8099/`（或 LuCI → 服务 → EmbyBond），设置独立管理员密码。
3. 填写 HTTPS Emby 服务器、受信任的媒体域名及最多四条按优先级排列的线路，测试并应用。
4. 播放器中填写 `http://ROUTER_IP:8098`，使用原 Emby 账号登录。将 `ROUTER_IP` 替换为路由器局域网 IP。

## 缓存协同与版本状态

当前主分支核心版本为 **0.6.1**，在可选的 [Cache Feedback Protocol v1](docs/cache-feedback-v1.md) 接收端基础上新增配对接口 `POST /__embybond/cache-pair/v1`，使用独立 HTTPS 监听器、配对密钥、会话绑定与三秒有效期。默认关闭；反馈不可用或无效时回退到独立调度，不中断播放。管理面板“调度策略”可直接启用协同调度并生成/复制配对码，“节点与线路”新增“确认线路并应用”按钮。

EBCache Android TV v0.4.x 通过 EmbyBond 主 HTTP 端口（如 `http://192.168.3.1:8098`）配对和发送反馈，需要在路由器端显式开启 `cache_feedback_lan_http_compat`；该模式会在可信局域网明文传输配对码与 token，禁止把端口暴露到公网。

原有本机轮询接口继续支持。自适应预设随缓存保护程度增加采用 3.0×、2.0×、1.5×、1.2× 等动态倍率，线路调度始终由 EmbyBond 决定。

EmbyCache 无需该协议即可将 EmbyBond 作为上游；当前 EmbyCache Android v0.4.x 已可通过主端口配对客户端发送反馈，但需要路由器启用上述配对接口与局域网 HTTP 兼容模式。Desktop 当前使用锁定的较早核心与本机反馈。主分支源码版本不等同于已发布安装包版本，请分别确认。

## 选择适合你的工具

三个项目均为专注于 Emby 播放的独立工具，不替代原有播放器，也不提供通用 VPN 功能。

| 项目 | 适用场景 |
| --- | --- |
| [EmbyBond](https://github.com/woosphinx/EmbyBond) | 在 OpenWrt 路由器上实现多线路播放加速 |
| [EmbyCache（EBCache）](https://github.com/woosphinx/EBCache) | 在 Android TV 或电脑上独立进行主动预缓存 |
| [EmbyBond Desktop](https://github.com/woosphinx/EmbyBond-Desktop) | 在 Windows 上使用带宽聚合与缓存 |

三个项目均可独立使用。家庭网络可以将路由器上的 EmbyBond 与播放设备上的 EmbyCache 搭配；Windows 则可使用 Desktop 在本机统一管理两个共享核心。

## 兼容性与使用限制

- 聚合要求稳定、可校验的 HTTP 字节范围媒体。不支持的范围、HLS、直播/动态转码及无法确认一致性的媒体，在可行时回退普通转发。
- HTTPS 媒体目标需要明确列入信任范围。默认严格校验要求一致的强 ETag 与内容抽样；自建可控且没有 ETag 的媒体源可使用抽样模式，但对播放期间文件替换的检测能力较弱。
- 保留原 Emby 授权及服务器限制，并非下载器、通用 VPN 或绕过服务方限制的工具。
- 早期 ARM64 路由器双线路实测在特定环境中达到较快单线路约 1.7～2.2 倍，非固定加速承诺。0.6.1 已记录定向测试、ARM64 构建验证与路由器部署/配对接口冒烟检查，但未进行新一轮真实播放验证。

## 文档

- [OpenWrt 安装、配置与故障排查](docs/setup.zh-CN.md)
- [Cache Feedback Protocol v1](docs/cache-feedback-v1.md)
- [历史测试与资源占用记录](TEST_REPORT.md)
- [全部版本更新日志](CHANGELOG.md)

## 许可证

[MIT](LICENSE)。EmbyBond 是独立开源项目，与 Emby 官方无隶属或背书关系。
