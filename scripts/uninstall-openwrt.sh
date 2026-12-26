#!/bin/sh
# Remove EmbyBond from an OpenWrt router. PassWall and its nodes are untouched.
# Usage: sh uninstall.sh            (also removes /etc/embybond)
#        KEEP_CONFIG=1 sh uninstall.sh   (keeps configs for later reinstall)
set -eu
export PATH="/usr/sbin:/usr/bin:/sbin:/bin:$PATH"

[ "$(id -u)" = "0" ] || { echo "must run as root" >&2; exit 1; }
for svc in embybond embybond-admin embybond-exits embybond-xray embybond-singbox; do
	[ -x "/etc/init.d/$svc" ] && "/etc/init.d/$svc" stop || true
	[ -x "/etc/init.d/$svc" ] && "/etc/init.d/$svc" disable || true
	rm -f "/etc/init.d/$svc"
done
rm -f /usr/bin/embybond /usr/bin/embybond.bak /usr/bin/embybond.new

# Remove optional LuCI sidebar entry and view (do not touch other LuCI files).
rm -f /usr/share/luci/menu.d/luci-app-embybond.json
rm -f /www/luci-static/resources/view/embybond/admin.js
rmdir /www/luci-static/resources/view/embybond 2>/dev/null || true
rm -f /tmp/luci-indexcache* 2>/dev/null || true
rm -rf /tmp/luci-modulecache 2>/dev/null || true
if [ "${KEEP_CONFIG:-0}" != "1" ]; then
	rm -rf /etc/embybond
	echo "removed EmbyBond and /etc/embybond"
else
	echo "removed EmbyBond; kept /etc/embybond"
fi