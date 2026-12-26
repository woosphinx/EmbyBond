#!/bin/sh
# Generate a dedicated Xray config for EmbyBond's two independent Reality exits.
# Reads VLESS/Reality parameters from the existing PassWall UCI nodes so no
# credentials need to be stored in this repository.
#
# Usage (on OpenWrt router as root):
#   sh gen-xray-split.sh <passwall-node-id-A> <passwall-node-id-B> > /etc/embybond/xray-split.json
#
# Output: SOCKS5 127.0.0.1:10901 -> first line, 127.0.0.1:10902 -> second line
set -eu

NODE_A="${1:-${NODE_A:-}}"
NODE_B="${2:-${NODE_B:-}}"
[ -n "$NODE_A" ] && [ -n "$NODE_B" ] || {
	echo "usage: $0 <passwall-node-id-A> <passwall-node-id-B>" >&2
	exit 2
}

uget() {
	uci -q get "passwall.$1.$2" 2>/dev/null | tr -d '\r\n'
}

json_escape() {
	printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g'
}

# Emit one outbound JSON object for a PassWall node section.
emit_outbound() {
	sec="$1"
	tag="$2"
	addr="$(uget "$sec" address)"
	port="$(uget "$sec" port)"
	uuid="$(uget "$sec" uuid)"
	sni="$(uget "$sec" tls_serverName)"
	pbk="$(uget "$sec" reality_publicKey)"
	sid="$(uget "$sec" reality_shortId)"
	fp="$(uget "$sec" fingerprint)"
	flow="$(uget "$sec" flow)"
	[ -n "$fp" ] || fp="chrome"
	[ -n "$flow" ] || flow="xtls-rprx-vision"
	for pair in "address:$addr" "port:$port" "uuid:$uuid" "tls_serverName:$sni" "reality_publicKey:$pbk" "reality_shortId:$sid"; do
		[ -n "${pair#*:}" ] || {
			echo "passwall.$sec is missing ${pair%%:*}" >&2
			exit 1
		}
	done
	case "$port" in
		*[!0-9]*) echo "invalid port for passwall.$sec" >&2; exit 1 ;;
	esac
	cat <<EOF
		{
			"tag": "$tag",
			"protocol": "vless",
			"settings": {
				"vnext": [{
					"address": "$(json_escape "$addr")",
					"port": $port,
					"users": [{"id": "$(json_escape "$uuid")", "encryption": "none", "flow": "$(json_escape "$flow")"}]
				}]
			},
			"streamSettings": {
				"network": "raw",
				"security": "reality",
				"realitySettings": {
					"serverName": "$(json_escape "$sni")",
					"fingerprint": "$(json_escape "$fp")",
					"publicKey": "$(json_escape "$pbk")",
					"shortId": "$(json_escape "$sid")",
					"spiderX": "/"
				},
				"sockopt": {"domainStrategy": "UseIP"}
			},
			"mux": {"enabled": false}
		}
EOF
}

cat <<EOF
{
	"log": {"loglevel": "warning"},
	"inbounds": [
		{
			"tag": "in-A",
			"listen": "127.0.0.1",
			"port": 10901,
			"protocol": "socks",
			"settings": {"auth": "noauth", "udp": false},
			"sniffing": {"enabled": true, "destOverride": ["http", "tls", "quic"], "routeOnly": true}
		},
		{
			"tag": "in-B",
			"listen": "127.0.0.1",
			"port": 10902,
			"protocol": "socks",
			"settings": {"auth": "noauth", "udp": false},
			"sniffing": {"enabled": true, "destOverride": ["http", "tls", "quic"], "routeOnly": true}
		}
	],
	"outbounds": [
$(emit_outbound "$NODE_A" "out-A"),
$(emit_outbound "$NODE_B" "out-B"),
		{"tag": "direct", "protocol": "freedom", "settings": {}}
	],
	"routing": {
		"domainStrategy": "AsIs",
		"rules": [
			{"type": "field", "inboundTag": ["in-A"], "outboundTag": "out-A"},
			{"type": "field", "inboundTag": ["in-B"], "outboundTag": "out-B"}
		]
	}
}
EOF
