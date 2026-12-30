# EmbyBond

**Multiple connections. One smoother stream.**

[简体中文](README.zh-CN.md) · [Releases](https://github.com/woosphinx/EmbyBond/releases) · [Changelog](CHANGELOG.md)

EmbyBond is a lightweight streaming proxy designed for OpenWrt routers. It combines up to four existing network paths to deliver a single Emby video stream, helping you make better use of available bandwidth and recover from temporary slowdowns.

Designed specifically for users who access their Emby server through PassWall on an OpenWrt router and want to combine multiple existing proxy nodes instead of relying on a single path. This edition requires PassWall (not PassWall2) and the appropriate Xray or sing-box engine.

Keep the Emby player you already use. Change its server address to your router's EmbyBond endpoint and sign in with your existing Emby credentials. No player modifications are required.

## Features

- **Multi-path streaming:** Download different parts of the same media stream across 1–4 independent paths and deliver them in order.
- **Demand-aware bandwidth:** Estimate the media bitrate from Emby metadata, file size and duration, or observed consumption; adapt the target to actual playback demand.
- **User-defined priorities:** In adaptive modes, the first two healthy, verified paths form the core pair when available. P3 and P4 supplement shortages and are released in reverse order as capacity recovers. Choose priority supplementation or capacity-aware balancing.
- **Faster recovery:** A startup burst of up to four seconds, short-window shortage detection (around 600 ms), and targeted rescue of blocked head chunks help reduce interruptions without indiscriminately replicating downloads.
- **Cache-aware scheduling:** With valid cache feedback, adjust target bandwidth as buffer protection changes. Otherwise schedule independently.
- **Router-friendly resource limits:** A shared bounded chunk buffer and concurrency budget prevent memory use from scaling linearly with the number of paths.
- **Clear diagnostics:** A web dashboard shows genuine ordered delivery, media bitrate and its source, path activity, traffic contributions, and separate overhead statistics.

## How it works

```mermaid
flowchart LR
    A["Emby server / media origin"] --> P["P1–P4 network paths"]
    P --> B["EmbyBond on OpenWrt"]
    B --> C["Emby player"]
```

EmbyBond divides eligible HTTP byte-range media into chunks, validates media identity across paths, and reassembles the results in order. Control requests such as sign-in and library browsing are forwarded normally. The proxy does not create bandwidth; performance depends on your paths, access connection and media origin.

## Getting started

**Requirements:** OpenWrt 23.05 or later, PassWall (not PassWall2), at least one configured node, and the appropriate Xray or sing-box engine. At least 256 MB router RAM is recommended. ARM64 has prior hardware validation; x86_64, ARMv7 and little-endian MIPS builds are supported but not equivalently hardware-tested.

Supported node combinations include VLESS Reality, VMess, Hysteria2 and TUIC, subject to engine and transport compatibility. See the [OpenWrt setup guide](docs/setup.zh-CN.md) for details.

1. Connect to your router over SSH or ttyd. Download the installer, inspect it, then run it as root:

   ```sh
   wget -O /tmp/embybond-install.sh https://raw.githubusercontent.com/woosphinx/EmbyBond/main/scripts/install-oneclick.sh
   sh /tmp/embybond-install.sh --check
   sh /tmp/embybond-install.sh
   ```

   The installer downloads a matching published bundle from [Releases](https://github.com/woosphinx/EmbyBond/releases), verifies its checksum and preserves existing configuration on upgrade. It does not install or change PassWall.

2. Open `http://ROUTER_IP:8099/` (or LuCI → Services → EmbyBond). Set a separate administrator password.
3. Configure your HTTPS Emby server, trusted media hostnames, and up to four paths in priority order. Test and apply the configuration.
4. On your player, use `http://ROUTER_IP:8098` and your existing Emby account. Replace `ROUTER_IP` with your router's LAN address.

## Cache coordination and version status

The current main-branch core is **0.6.1**. It adds the optional [Cache Feedback Protocol v1](docs/cache-feedback-v1.md) receiver and pairing endpoint `POST /__embybond/cache-pair/v1`: a separate HTTPS listener, pairing key, session binding and a three-second freshness limit. The receiver is off by default and falls back to independent scheduling when feedback is unavailable or invalid, without interrupting playback. The admin panel's Scheduling tab can enable co-scheduling and generate/copy the pairing code, and the Nodes & Paths tab now has a "Confirm paths and apply" button.

For EBCache Android TV v0.4.x, which pairs and sends feedback to the main EmbyBond HTTP port (for example `http://192.168.3.1:8098`), explicitly enable `cache_feedback_lan_http_compat`; only use this on a trusted LAN and never expose the port to the WAN.

The local polling interface remains supported. The adaptive presets include cache-protection multipliers of 3.0×, 2.0×, 1.5× and 1.2× as protection increases. Only EmbyBond makes path scheduling decisions.

EmbyCache can also use EmbyBond as its upstream without this protocol. The current EmbyCache Android v0.4.x pairing/feedback client targets the main HTTP address and expects the router-side pairing endpoint and LAN HTTP compatibility mode described above. Desktop currently uses older pinned cores and local feedback. Check release assets separately from main-branch source versions.

## Choose the right tool

All three projects are independent tools focused on Emby playback. They do not replace your media player or provide a general-purpose VPN.

| Project | Best for |
| --- | --- |
| [EmbyBond](https://github.com/woosphinx/EmbyBond) | Multi-path streaming on an OpenWrt router |
| [EmbyCache (EBCache)](https://github.com/woosphinx/EBCache) | Independent read-ahead caching on Android TV or a computer |
| [EmbyBond Desktop](https://github.com/woosphinx/EmbyBond-Desktop) | Bandwidth aggregation and caching on Windows |

Each can be used without the others. For a home network, combine EmbyBond on the router with EmbyCache on your playback device. On Windows, Desktop manages both shared cores locally.

## Compatibility and limitations

- Aggregation requires stable, verifiable HTTP byte-range media. Unsupported ranges, HLS, live/dynamic transcoding and unverifiable entities fall back to ordinary forwarding where possible.
- HTTPS media destinations must be explicitly trusted. The default strict entity checks require consistent strong ETags and content samples; sampled mode for controlled ETag-less origins has weaker replacement detection.
- Existing Emby authentication and server limits remain in effect. This is not a downloader, general VPN, or a tool for bypassing provider restrictions.
- Two-path tests on earlier ARM64 router builds measured approximately 1.7–2.2× the faster single path in specific conditions, not a guaranteed speedup. Version 0.6.1 has targeted checks, ARM64 build verification and router deployment/pairing-endpoint smoke checks recorded, but no new real-playback validation.

## Documentation

- [OpenWrt setup, configuration and troubleshooting (中文)](docs/setup.zh-CN.md)
- [Cache Feedback Protocol v1](docs/cache-feedback-v1.md)
- [Historical testing and resource measurements](TEST_REPORT.md)
- [All version changes](CHANGELOG.md)

## License

[MIT](LICENSE). EmbyBond is an independent community project, not affiliated with or endorsed by Emby.
