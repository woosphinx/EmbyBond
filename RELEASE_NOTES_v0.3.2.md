# EmbyBond v0.3.2 — LuCI 左侧菜单入口

v0.3.2 仅增加 OpenWrt LuCI 管理页面左侧菜单入口，Emby 客户端使用方式、代理端口 8098 和管理端口 8099 均保持不变。

## 新增

- 在 LuCI 左侧 **服务 → EmbyBond** 增加入口；点击后自动跳转到 `http://<路由器局域网IP>:8099/` 的独立管理面板，无需记忆端口号。
- 安装包新增 `luci-app-embybond.json` 与 `embybond-admin.js`，`install.sh` 自动安装到 `/usr/share/luci/menu.d/` 与 `/www/luci-static/resources/view/embybond/` 并清理 LuCI 菜单缓存；`uninstall.sh` 同步删除这些文件，不影响其他 LuCI 应用或 PassWall。
- 管理面板仍使用独立管理员密码，LuCI 登录状态不会被转发给 EmbyBond 管理面板，也不会写入 Emby 代理请求。

## 升级说明

- 直接用 v0.3.2 的 `embybond-openwrt-<arch>.tar.gz` 运行 `install.sh` 即可保留现有配置和管理密码，并自动添加菜单入口。
- 如果只想在当前路由器补菜单入口，也可手动放置：
  - `/usr/share/luci/menu.d/luci-app-embybond.json`
  - `/www/luci-static/resources/view/embybond/admin.js`
  然后执行 `rm -f /tmp/luci-indexcache*; rm -rf /tmp/luci-modulecache` 并刷新 LuCI 页面。

## 已知限制

- 菜单入口依赖 LuCI（OpenWrt 23.05 默认的 ucode LuCI 已在本项目目标环境验证）；没有 LuCI 的精简固件仍可直接访问 `http://<路由器IP>:8099/`。
- 生产 8098 正式切换、30 分钟原生客户端长测、公平带宽对照实验仍待维护时段执行。