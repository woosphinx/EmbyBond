#!/bin/sh
# Install / upgrade EmbyBond on an OpenWrt router (run as root from the unpacked bundle).
# Usage: sh install.sh [passwall-node-id-A passwall-node-id-B]
# Existing /etc/embybond/config.json and exit configs are preserved on upgrade.
# The recommended way to choose VMess / Hysteria2 / TUIC / VLESS Reality pairs is the
# local web panel started by this script.
set -eu

DIR="$(cd "$(dirname "$0")" && pwd)"
export PATH="/usr/sbin:/usr/bin:/sbin:/bin:$PATH"

[ "$(id -u)" = "0" ] || { echo "must run as root" >&2; exit 1; }
command -v uci >/dev/null 2>&1 || { echo "uci not found; is this OpenWrt?" >&2; exit 1; }
[ -f "$DIR/embybond" ] || { echo "bundle binary missing" >&2; exit 1; }

NODE_A="${NODE_A:-${1:-}}"
NODE_B="${NODE_B:-${2:-}}"
CONF=/etc/embybond/config.json
XCONF=/etc/embybond/xray-split.json
SBOXCONF=/etc/embybond/singbox-split.json
ENGINE=/etc/embybond/exit-engine

# 1. Stop existing EmbyBond services (never touches PassWall).
for svc in embybond embybond-admin embybond-exits embybond-xray embybond-singbox; do
	[ -x "/etc/init.d/$svc" ] && "/etc/init.d/$svc" stop || true
done
sleep 1

# 2. Install binary. Keep the rollback copy on tmpfs (/tmp) instead of the small
#    overlay filesystem, avoiding a peak of two large binaries on overlay.
mkdir -p /etc/embybond
chmod 700 /etc/embybond
mkdir -p /var/lib/embybond
chmod 700 /var/lib/embybond
if [ -f /usr/bin/embybond ]; then
	cp -p /usr/bin/embybond /tmp/embybond.bin.bak
	rm -f /usr/bin/embybond.bak
fi
# Keep the new binary staging on tmpfs; remove the old binary only after the
# /tmp backup succeeds so the 64-66 MB overlay needs room for one binary, not two.
rm -f /usr/bin/embybond
if ! cp "$DIR/embybond" /usr/bin/embybond; then
	if [ -f /tmp/embybond.bin.bak ]; then
		cp /tmp/embybond.bin.bak /usr/bin/embybond
		chmod 755 /usr/bin/embybond
	fi
	echo "installing /usr/bin/embybond failed (overlay full?); previous binary restored" >&2
	exit 1
fi
chmod 755 /usr/bin/embybond

# 3. Install default config only on first install; keep tuned config on upgrade.
if [ ! -f "$CONF" ]; then
	cp "$DIR/config.json" "$CONF"
	chmod 600 "$CONF"
	echo "installed $CONF (configure it in the web panel or edit it before production use)"
else
	echo "kept existing $CONF"
fi

# 4. Optional CLI generation for VLESS Reality pairs. Other protocols are
#    configured from the web panel, which reads PassWall UCI directly.
if [ -n "$NODE_A" ] && [ -n "$NODE_B" ]; then
	if [ -x /usr/bin/xray ]; then
		tmp="$XCONF.test.json"
		if sh "$DIR/gen-xray-split.sh" "$NODE_A" "$NODE_B" > "$tmp" 2>/dev/null && /usr/bin/xray run -test -c "$tmp" >/dev/null 2>&1; then
			chmod 600 "$tmp"
			mv "$tmp" "$XCONF"
			echo xray > "$ENGINE"
			echo "generated $XCONF from PassWall nodes"
		else
			rm -f "$tmp"
			echo "CLI generation skipped (use the web panel for Hysteria2/TUIC or check node IDs)" >&2
		fi
	fi
fi
if [ ! -s "$ENGINE" ]; then
	if [ -s "$XCONF" ]; then
		echo xray > "$ENGINE"
	elif [ ! -s "$SBOXCONF" ]; then
		echo "no exit config yet; open the web panel to choose 1-4 lines" >&2
	fi
fi
chmod 600 "$ENGINE" 2>/dev/null || true
chmod 600 "$XCONF" "$SBOXCONF" 2>/dev/null || true

# 5. Install procd services and enable at boot. The old embybond-xray service is
#    retired in favour of the protocol-aware embybond-exits service.
cp "$DIR/embybond-exits.init" /etc/init.d/embybond-exits
cp "$DIR/embybond-admin.init" /etc/init.d/embybond-admin
cp "$DIR/embybond.init" /etc/init.d/embybond
chmod 755 /etc/init.d/embybond-exits /etc/init.d/embybond-admin /etc/init.d/embybond

# 5b. Optional LuCI sidebar entry (Services -> EmbyBond) that opens the
#     standalone admin panel, so users do not need to remember port 8099.
if [ -f "$DIR/luci-app-embybond.json" ] && [ -f "$DIR/embybond-admin.js" ] && [ -d /usr/share/luci/menu.d ]; then
	mkdir -p /usr/share/luci/menu.d /www/luci-static/resources/view/embybond
	cp "$DIR/luci-app-embybond.json" /usr/share/luci/menu.d/luci-app-embybond.json
	cp "$DIR/embybond-admin.js" /www/luci-static/resources/view/embybond/admin.js
	chmod 644 /usr/share/luci/menu.d/luci-app-embybond.json /www/luci-static/resources/view/embybond/admin.js
	rm -f /tmp/luci-indexcache* 2>/dev/null || true
	rm -rf /tmp/luci-modulecache 2>/dev/null || true
	echo "installed LuCI menu entry: Services -> EmbyBond"
fi
if [ -x /etc/init.d/embybond-xray ]; then
	/etc/init.d/embybond-xray disable 2>/dev/null || true
fi
if [ -x /etc/init.d/embybond-singbox ]; then
	/etc/init.d/embybond-singbox disable 2>/dev/null || true
fi
/etc/init.d/embybond-exits enable
/etc/init.d/embybond-admin enable
/etc/init.d/embybond enable
/etc/init.d/embybond-exits start
sleep 1
/etc/init.d/embybond start
sleep 2
/etc/init.d/embybond-admin start
sleep 1

LAN_IP="$(uci -q get network.lan.ipaddr 2>/dev/null | cut -d/ -f1)"
[ -n "$LAN_IP" ] || LAN_IP='<router-LAN-IP>'
ps w | grep -q '[e]mbybond --config /etc/embybond/config.json' && echo "embybond: running" || echo "embybond: NOT running (check logread -e embybond)"
if ps w | grep -Eq '[x]ray run -c /etc/embybond/xray-split.json|[s]ing-box run -c /etc/embybond/singbox-split.json'; then
	echo "embybond-exits: running"
else
	echo "embybond-exits: NOT running (check logread -e embybond-exits)"
fi
ps w | grep -q '[e]mbybond --admin' && echo "embybond-admin: running" || echo "embybond-admin: NOT running (check logread -e embybond-admin)"
echo "LAN Emby URL: http://$LAN_IP:<listen-port> (check $CONF)"
echo "Admin panel:  http://$LAN_IP:8099/ (or open LuCI -> Services -> EmbyBond)"
if [ ! -f /etc/embybond/admin-auth.json ]; then
	echo "Admin password not set yet. Open the admin panel in your browser to set a password and recovery question (or run over SSH: embybond --set-admin-password)."
fi