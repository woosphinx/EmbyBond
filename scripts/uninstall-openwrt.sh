#!/bin/sh
# Remove EmbyBond from an OpenWrt router. PassWall and its nodes are untouched.
# Usage: sh uninstall.sh            (also removes /etc/embybond)
#        KEEP_CONFIG=1 sh uninstall.sh   (keeps configs for later reinstall)
set -eu
export PATH="/usr/sbin:/usr/bin:/sbin:/bin:$PATH"

[ "$(id -u)" = "0" ] || { echo "must run as root" >&2; exit 1; }
[ -x /etc/init.d/embybond ] && /etc/init.d/embybond stop || true
[ -x /etc/init.d/embybond-xray ] && /etc/init.d/embybond-xray stop || true
[ -x /etc/init.d/embybond ] && /etc/init.d/embybond disable || true
[ -x /etc/init.d/embybond-xray ] && /etc/init.d/embybond-xray disable || true
rm -f /etc/init.d/embybond /etc/init.d/embybond-xray
rm -f /usr/bin/embybond /usr/bin/embybond.bak /usr/bin/embybond.new
if [ "${KEEP_CONFIG:-0}" != "1" ]; then
	rm -rf /etc/embybond
	echo "removed EmbyBond and /etc/embybond"
else
	echo "removed EmbyBond; kept /etc/embybond"
fi
