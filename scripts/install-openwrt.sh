#!/bin/sh
# Install / upgrade EmbyBond on an OpenWrt router (run as root from the unpacked bundle).
# Usage: sh install.sh <passwall-node-id-A> <passwall-node-id-B>
#    or: NODE_A=... NODE_B=... sh install.sh
# Existing /etc/embybond/config.json and xray-split.json are preserved on upgrade
# unless node IDs are supplied (xray config is regenerated from PassWall UCI).
set -eu

DIR="$(cd "$(dirname "$0")" && pwd)"
export PATH="/usr/sbin:/usr/bin:/sbin:/bin:$PATH"

[ "$(id -u)" = "0" ] || { echo "must run as root" >&2; exit 1; }
command -v uci >/dev/null 2>&1 || { echo "uci not found; is this OpenWrt?" >&2; exit 1; }
[ -x /usr/bin/xray ] || { echo "/usr/bin/xray not found; install/enable PassWall Xray first" >&2; exit 1; }
[ -f "$DIR/embybond" ] || { echo "bundle binary missing" >&2; exit 1; }

NODE_A="${NODE_A:-${1:-}}"
NODE_B="${NODE_B:-${2:-}}"
CONF=/etc/embybond/config.json
XCONF=/etc/embybond/xray-split.json

# 1. Stop existing EmbyBond services (never touches PassWall).
[ -x /etc/init.d/embybond ] && /etc/init.d/embybond stop || true
[ -x /etc/init.d/embybond-xray ] && /etc/init.d/embybond-xray stop || true
sleep 1

# 2. Install binary (keep a one-generation backup for rollback).
mkdir -p /etc/embybond
chmod 700 /etc/embybond
if [ -f /usr/bin/embybond ]; then
	cp -p /usr/bin/embybond /usr/bin/embybond.bak
fi
cp "$DIR/embybond" /usr/bin/embybond.new
chmod 755 /usr/bin/embybond.new
mv /usr/bin/embybond.new /usr/bin/embybond

# 3. Install default config only on first install; keep tuned config on upgrade.
if [ ! -f "$CONF" ]; then
	cp "$DIR/config.json" "$CONF"
	chmod 600 "$CONF"
	echo "installed $CONF (review origin/media_hosts before production use)"
else
	echo "kept existing $CONF"
fi

# 4. Generate dedicated Xray Reality split config from PassWall UCI nodes.
if [ -n "$NODE_A" ] && [ -n "$NODE_B" ]; then
	tmp="$XCONF.test.json"
	sh "$DIR/gen-xray-split.sh" "$NODE_A" "$NODE_B" > "$tmp"
	chmod 600 "$tmp"
	if ! /usr/bin/xray run -test -c "$tmp" >/dev/null 2>&1; then
		rm -f "$tmp"
		echo "xray config validation failed" >&2
		exit 1
	fi
	mv "$tmp" "$XCONF"
	echo "generated $XCONF from PassWall nodes"
elif [ ! -s "$XCONF" ]; then
	echo "no $XCONF and no node IDs supplied" >&2
	exit 1
fi

# 5. Install procd services and enable at boot.
cp "$DIR/embybond-xray.init" /etc/init.d/embybond-xray
cp "$DIR/embybond.init" /etc/init.d/embybond
chmod 755 /etc/init.d/embybond-xray /etc/init.d/embybond
/etc/init.d/embybond-xray enable
/etc/init.d/embybond enable
/etc/init.d/embybond-xray start
sleep 1
/etc/init.d/embybond start
sleep 2

ps w | grep -q '[e]mbybond --config /etc/embybond/config.json' && echo "embybond: running" || echo "embybond: NOT running (check logread -e embybond)"
ps w | grep -q '[x]ray run -c /etc/embybond/xray-split.json' && echo "embybond-xray: running" || echo "embybond-xray: NOT running (check logread -e embybond-xray)"
echo "done. LAN URL: http://<router-LAN-IP>:8098 (check listen in $CONF)"
