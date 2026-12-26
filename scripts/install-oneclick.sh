#!/bin/sh
# EmbyBond one-click installer for OpenWrt.
# Run as root over SSH or the ttyd web terminal:
#   wget -O /tmp/embybond-install.sh https://raw.githubusercontent.com/woosphinx/EmbyBond/main/scripts/install-oneclick.sh
#   sh /tmp/embybond-install.sh
# or:
#   wget -qO- https://raw.githubusercontent.com/woosphinx/EmbyBond/main/scripts/install-oneclick.sh | sh
#
# Options:
#   --check             Only check OpenWrt, CPU architecture, dependencies and free space.
#   --bundle FILE       Install from a local embybond-openwrt-<arch>.tar.gz instead of downloading.
#   --version TAG       Release tag to download (default: latest, for example v0.3.0).
#   --help              Show this help.
#
# Environment overrides:
#   EMBYBOND_VERSION    Same as --version.
#   EMBYBOND_BUNDLE     Same as --bundle.
#   EMBYBOND_NODE_A / EMBYBOND_NODE_B
#                       Optional PassWall section IDs for a CLI-generated VLESS Reality pair.
#                       Normally leave empty and choose nodes in the web panel.
#   EMBYBOND_SKIP_PASSWALL_CHECK=1
#                       Allow a fresh install even if PassWall has not been configured yet.
#   EMBYBOND_MIN_FREE_KB / EMBYBOND_MIN_TMP_KB
#                       Override free-space thresholds (default 8000 / 12000 KiB).

set -eu

REPO="woosphinx/EmbyBond"
RAW_SCRIPT="https://raw.githubusercontent.com/$REPO/main/scripts/install-oneclick.sh"
CHECK_ONLY=0
BUNDLE="${EMBYBOND_BUNDLE:-}"
VERSION="${EMBYBOND_VERSION:-latest}"
MIN_FREE_KB="${EMBYBOND_MIN_FREE_KB:-8000}"
MIN_TMP_KB="${EMBYBOND_MIN_TMP_KB:-12000}"

say() { printf '%s\n' "$*"; }
warn() { printf 'WARN: %s\n' "$*" >&2; }
die() { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

usage() {
	cat <<EOF
EmbyBond OpenWrt one-click installer

Usage (as root in SSH or ttyd):
  wget -O /tmp/embybond-install.sh $RAW_SCRIPT
  sh /tmp/embybond-install.sh [options]

Options:
  --check            Check platform, architecture, dependencies and free space only.
  --bundle FILE      Use a local embybond-openwrt-<arch>.tar.gz bundle (offline mode).
  --version TAG      Release tag to install (default: latest, e.g. v0.3.0).
  --help             Show this help.

Supported OpenWrt architectures:
  aarch64 (arm64)    Tested / recommended (for example MT7622, 256 MB RAM)
  x86_64  (amd64)    Build provided, not hardware-tested
  armv7l  (armv7)    Build provided, not hardware-tested
  mipsel  (mipsle)   Build provided, not hardware-tested; 256 MB RAM required

Runtime dependencies (checked by this script):
  - OpenWrt with procd + uci (23.05 or newer recommended)
  - PassWall (uci config "passwall") with at least two usable nodes
  - /usr/bin/xray       for VLESS Reality / VMess (Xray nodes) pairs
  - /usr/bin/sing-box   for VMess, Hysteria2, TUIC and mixed pairs
  - ca-bundle plus wget/curl for online download; tar + gzip for unpacking
EOF
}

while [ $# -gt 0 ]; do
	case "$1" in
		--check) CHECK_ONLY=1 ;;
		--bundle)
			[ $# -ge 2 ] || die "--bundle requires a file path"
			BUNDLE="$2"
			shift
			;;
		--version)
			[ $# -ge 2 ] || die "--version requires a tag such as v0.3.0"
			VERSION="$2"
			shift
			;;
		-h|--help) usage; exit 0 ;;
		*) die "unknown option: $1 (use --help)" ;;
	esac
	shift
done

[ "$(id -u)" = "0" ] || die "must run as root"
[ "$(uname -s)" = "Linux" ] || die "this installer only supports OpenWrt/Linux"
[ -f /etc/openwrt_release ] || die "not an OpenWrt system (/etc/openwrt_release not found)"
command -v uci >/dev/null 2>&1 || die "uci not found; is this OpenWrt?"
export PATH="/usr/sbin:/usr/bin:/sbin:/bin:$PATH"

# ---------------------------------------------------------------------------
# 1. Detect and explain the target architecture
# ---------------------------------------------------------------------------
MACHINE="$(uname -m 2>/dev/null || echo unknown)"
OPENWRT_ARCH="$(sed -n "s/^DISTRIB_ARCH=['\"]*\([^'\"]*\).*/\1/p" /etc/openwrt_release 2>/dev/null | head -n 1)"
OPENWRT_REL="$(sed -n "s/^DISTRIB_RELEASE=['\"]*\([^'\"]*\).*/\1/p" /etc/openwrt_release 2>/dev/null | head -n 1)"

case "$MACHINE" in
	aarch64|arm64) ARCH=arm64 ;;
	x86_64|amd64) ARCH=amd64 ;;
	armv7l|armv7|armv8l) ARCH=armv7 ;;
	mips)
		case "$OPENWRT_ARCH" in
			mipsel*) ARCH=mipsle ;;
			*) ARCH=unsupported ;;
		esac
		;;
	mipsel) ARCH=mipsle ;;
	*) ARCH=unsupported ;;
esac

if [ "$ARCH" = "unsupported" ]; then
	cat >&2 <<EOF
ERROR: unsupported CPU architecture: uname -m=$MACHINE, DISTRIB_ARCH=${OPENWRT_ARCH:-unknown}

Supported architectures in official EmbyBond builds:
  arm64   <- aarch64 / aarch64_cortex-a53 / aarch64_generic
  amd64   <- x86_64
  armv7   <- armv7l (32-bit ARMv7)
  mipsle  <- mipsel_24kc / mipsel_74kc / mipsel (little-endian MIPS)

You can still build manually from source for another Linux architecture with:
  GOOS=linux GOARCH=<goarch> CGO_ENABLED=0 go build ./cmd/embybond
EOF
	exit 1
fi

say "EmbyBond installer"
say "  OpenWrt:    ${OPENWRT_REL:-unknown} (${OPENWRT_ARCH:-unknown})"
say "  CPU:        $MACHINE -> release package: $ARCH"

# ---------------------------------------------------------------------------
# 2. Check runtime dependencies without changing anything
# ---------------------------------------------------------------------------
HAS_XRAY=0
HAS_SBOX=0
HAS_CURL=0
HAS_WGET=0
HAS_UCLIENT=0
if [ -x /usr/bin/xray ]; then HAS_XRAY=1; fi
if [ -x /usr/bin/sing-box ]; then HAS_SBOX=1; fi
if command -v curl >/dev/null 2>&1; then HAS_CURL=1; fi
if command -v wget >/dev/null 2>&1; then HAS_WGET=1; fi
if command -v uclient-fetch >/dev/null 2>&1; then HAS_UCLIENT=1; fi

pkg_hint() {
	if command -v apk >/dev/null 2>&1 && ! command -v opkg >/dev/null 2>&1; then
		say "  apk update && apk add $*"
	else
		say "  opkg update && opkg install $*"
	fi
}

if [ "$HAS_XRAY" = 0 ] && [ "$HAS_SBOX" = 0 ]; then
	cat >&2 <<EOF
ERROR: neither /usr/bin/xray nor /usr/bin/sing-box is installed.
EmbyBond needs them as the dedicated exit engines:
  - /usr/bin/xray       required for VLESS Reality / VMess (Xray nodes) pairs
  - /usr/bin/sing-box   required for VMess, Hysteria2, TUIC and mixed pairs
Install them first, for example:
EOF
	pkg_hint xray-core sing-box ca-bundle
	exit 1
fi
if [ "$HAS_XRAY" = 0 ]; then
	warn "/usr/bin/xray is missing: VLESS Reality / VMess (Xray nodes) pairs will not work until xray-core is installed."
	pkg_hint xray-core
fi
if [ "$HAS_SBOX" = 0 ]; then
	warn "/usr/bin/sing-box is missing: VMess, Hysteria2, TUIC and mixed pairs will not work until sing-box is installed."
	pkg_hint sing-box
fi

XRAY_STATE=missing
SBOX_STATE=missing
if [ "$HAS_XRAY" = 1 ]; then XRAY_STATE=present; fi
if [ "$HAS_SBOX" = 1 ]; then SBOX_STATE=present; fi
say "  Engines:    /usr/bin/xray=$XRAY_STATE, /usr/bin/sing-box=$SBOX_STATE"
if [ "$HAS_CURL" = 1 ]; then
	say "  Downloader: curl"
elif [ "$HAS_WGET" = 1 ]; then
	say "  Downloader: wget"
elif [ "$HAS_UCLIENT" = 1 ]; then
	say "  Downloader: uclient-fetch"
else
	say "  Downloader: none (use --bundle FILE for offline install)"
fi

PASSWALL_NODES="$(uci -q show passwall 2>/dev/null | grep -c '=nodes' || true)"
[ -n "$PASSWALL_NODES" ] || PASSWALL_NODES=0
if [ "$PASSWALL_NODES" -lt 2 ]; then
	if [ -f /etc/embybond/config.json ] || [ "${EMBYBOND_SKIP_PASSWALL_CHECK:-0}" = "1" ]; then
		warn "PassWall has fewer than two configured nodes ($PASSWALL_NODES); continuing because EmbyBond is already installed or the check was skipped."
	else
		cat >&2 <<EOF
ERROR: PassWall configuration with at least two nodes was not found in UCI (found $PASSWALL_NODES).
This project reads node definitions from PassWall (uci config "passwall") and does not support PassWall2 yet.
Install/configure PassWall first, or set EMBYBOND_SKIP_PASSWALL_CHECK=1 for an advanced install.
EOF
		exit 1
	fi
else
	say "  PassWall:   $PASSWALL_NODES configured node sections found"
fi

avail_kb() {
	df -Pk "$1" 2>/dev/null | awk 'NR==2 {print $4}'
}
FREE_KB="$(avail_kb /)"
TMP_KB="$(avail_kb /tmp)"
FREE_KB="${FREE_KB:-0}"
TMP_KB="${TMP_KB:-0}"
say "  Free space: overlay ${FREE_KB} KiB, /tmp ${TMP_KB} KiB"

if [ "$CHECK_ONLY" != "1" ]; then
	[ "$FREE_KB" -ge "$MIN_FREE_KB" ] || die "not enough free space on overlay: ${FREE_KB} KiB < ${MIN_FREE_KB} KiB. EmbyBond binary is about 6 MB; free up overlay space first."
	[ "$TMP_KB" -ge "$MIN_TMP_KB" ] || die "not enough free space in /tmp: ${TMP_KB} KiB < ${MIN_TMP_KB} KiB. Free some RAM or reboot the router first."
fi

if [ "$ARCH" = "arm64" ]; then
	say "  Status:     architecture tested (ARM64); dependencies checked"
else
	warn "Release package for $ARCH is provided but has not been hardware-tested on this architecture; 256 MB RAM is strongly recommended."
fi

if [ "$CHECK_ONLY" = "1" ]; then
	say "Check passed. Nothing was changed. Re-run without --check to install."
	exit 0
fi

# ---------------------------------------------------------------------------
# 3. Obtain and verify the release bundle
# ---------------------------------------------------------------------------
have_tool() {
	[ "$HAS_CURL" = 1 ] || [ "$HAS_WGET" = 1 ] || [ "$HAS_UCLIENT" = 1 ]
}

fetch() {
	url="$1"
	dest="$2"
	if [ "$HAS_CURL" = 1 ]; then
		curl -fL --connect-timeout 15 --retry 2 -o "$dest" "$url"
	elif [ "$HAS_WGET" = 1 ]; then
		wget -O "$dest" "$url"
	else
		uclient-fetch -O "$dest" "$url"
	fi
}

TMP="/tmp/embybond-install.$$"
cleanup() { rm -rf "$TMP"; }
trap cleanup EXIT INT TERM
mkdir -p "$TMP"

if [ -n "$BUNDLE" ]; then
	[ -f "$BUNDLE" ] || die "bundle not found: $BUNDLE"
	TGZ="$BUNDLE"
	say "Using local bundle: $TGZ"
else
	have_tool || die "curl/wget/uclient-fetch not found; install ca-bundle and curl (or wget-ssl), or use --bundle FILE"
	ASSET="embybond-openwrt-${ARCH}.tar.gz"
	if [ "$VERSION" = "latest" ]; then
		BASE="https://github.com/$REPO/releases/latest/download"
	else
		case "$VERSION" in
			v*) TAG="$VERSION" ;;
			*) TAG="v$VERSION" ;;
		esac
		BASE="https://github.com/$REPO/releases/download/$TAG"
	fi
	TGZ="$TMP/$ASSET"
	SHA_FILE="$TMP/$ASSET.sha256"
	say "Downloading $BASE/$ASSET"
	if ! fetch "$BASE/$ASSET" "$TGZ"; then
		cat >&2 <<EOF
ERROR: failed to download $ASSET.
Check the router's Internet access and DNS, or install offline:
  1. Download $ASSET on another computer and copy it to the router's /tmp
  2. Run: sh /tmp/embybond-install.sh --bundle /tmp/$ASSET
EOF
		exit 1
	fi
	if fetch "$BASE/$ASSET.sha256" "$SHA_FILE" 2>/dev/null; then
		EXPECTED="$(awk 'NR==1 {print $1}' "$SHA_FILE" | tr -d '\r\n')"
		if command -v sha256sum >/dev/null 2>&1; then
			ACTUAL="$(sha256sum "$TGZ" | awk '{print $1}')"
			[ -n "$EXPECTED" ] && [ "$EXPECTED" = "$ACTUAL" ] || die "SHA-256 verification failed for $ASSET"
			say "SHA-256 verified: $ACTUAL"
		else
			warn "sha256sum not available; skipping checksum verification"
		fi
	else
		warn "checksum file $ASSET.sha256 not found; skipping verification"
	fi
fi

mkdir -p "$TMP/unpack"
tar -xzf "$TGZ" -C "$TMP/unpack" || die "failed to unpack $TGZ"
set -- "$TMP/unpack"/embybond-openwrt-*
PKG="$1"
[ -d "$PKG" ] || die "unexpected bundle layout in $TGZ"
[ -f "$PKG/install.sh" ] && [ -f "$PKG/embybond" ] || die "bundle is missing install.sh or embybond"

# ---------------------------------------------------------------------------
# 4. Run the bundled installer (keeps existing /etc/embybond config on upgrade)
# ---------------------------------------------------------------------------
say "Installing EmbyBond (PassWall configuration is never modified)..."
if [ -n "${EMBYBOND_NODE_A:-}" ] && [ -n "${EMBYBOND_NODE_B:-}" ]; then
	( cd "$PKG" && sh ./install.sh "$EMBYBOND_NODE_A" "$EMBYBOND_NODE_B" )
else
	( cd "$PKG" && sh ./install.sh )
fi

LAN_IP="$(uci -q get network.lan.ipaddr 2>/dev/null | cut -d/ -f1)"
[ -n "$LAN_IP" ] || LAN_IP='<router-LAN-IP>'
if [ ! -f /etc/embybond/admin-auth.json ]; then
	INITIAL_PW="$(dd if=/dev/urandom bs=48 count=1 2>/dev/null | base64 | tr -dc 'A-Za-z0-9' | cut -c1-16)"
	[ "${#INITIAL_PW}" -ge 8 ] || INITIAL_PW="EmbyBond-$(date +%s)"
	if printf '%s\n' "$INITIAL_PW" | /usr/bin/embybond --set-admin-password >/dev/null 2>&1; then
		say ""
		say "Initial web admin password: $INITIAL_PW"
		say "Save this password now. It is stored only as a salted hash."
		say "Change it later over SSH with: embybond --set-admin-password"
	else
		warn "Could not initialize admin password automatically. Run over SSH: embybond --set-admin-password"
	fi
fi
say ""
say "Done. Open the web panel (SSH and ttyd both work for this command):"
say "  http://$LAN_IP:8099/  (or LuCI -> Services -> EmbyBond)"
say "Log in with the admin password (independent from Emby accounts)."
say "Choose two PassWall nodes, fill in the Emby server address, click Test, then Apply."
say "Logs: logread -e embybond"