#!/bin/sh
# zwieback installer. In crosh: `shell`, then
#   curl -fsSL https://raw.githubusercontent.com/kriscrossapplesauce2004/zwieback/main/install.sh | sudo sh
set -eu

REPO=kriscrossapplesauce2004/zwieback
BASE="https://raw.githubusercontent.com/$REPO/${ZWIEBACK_BRANCH:-bin}"
DEST=/usr/local/bin/zwieback

die() { echo "zwieback install: $*" >&2; exit 1; }

[ "$(id -u)" = 0 ] || die "needs root: curl -fsSL https://raw.githubusercontent.com/$REPO/main/install.sh | sudo sh"

# The binary is static, so a 64-bit kernel is all that matters. Some ARM
# Chromebooks run a 32-bit userland on a 64-bit kernel and report armv8l.
case "$(uname -m)" in
x86_64 | amd64) arch=x86_64 ;;
aarch64 | arm64 | armv8l) arch=aarch64 ;;
*) die "unsupported CPU $(uname -m); zwieback needs x86_64 or 64-bit ARM" ;;
esac

# /usr/local is the writable spot on ChromeOS; /tmp can be noexec.
tmp=$(mktemp -d /usr/local/.zwieback-install.XXXXXX)
trap 'rm -rf "$tmp"' EXIT INT TERM

echo "==> Downloading zwieback for $arch"
curl -fL --progress-bar -o "$tmp/zwieback-$arch" "$BASE/zwieback-$arch" || die "download failed"
curl -fsSL -o "$tmp/SHA256SUMS" "$BASE/SHA256SUMS" || die "could not fetch SHA256SUMS"

# Catches truncated or mangled downloads. Both files come from the same
# place, so this is an integrity check, not a signature.
(cd "$tmp" && grep " zwieback-$arch\$" SHA256SUMS | sha256sum -c -) >/dev/null 2>&1 ||
	die "checksum mismatch for zwieback-$arch; try again"

# Make sure it actually runs here before replacing a working install.
chmod 755 "$tmp/zwieback-$arch"
ver=$("$tmp/zwieback-$arch" version 2>/dev/null) ||
	die "zwieback-$arch won't run on this machine ($(uname -m)); nothing was changed"

# Write next to the target, flush it to disk, then rename over the old one.
# Without the flush, a reboot soon after installing (Refresh+Power) can leave
# a 0-byte file, which the shell then "runs" as an empty script.
mkdir -p "$(dirname "$DEST")"
install -m 755 "$tmp/zwieback-$arch" "$DEST.new"
sync "$DEST.new" 2>/dev/null || sync
mv -f "$DEST.new" "$DEST"
sync
[ -s "$DEST" ] && (grep " zwieback-$arch\$" "$tmp/SHA256SUMS" | sed "s| zwieback-$arch\$| $DEST|" | sha256sum -c -) >/dev/null 2>&1 ||
	die "installed file at $DEST doesn't match; run the installer again"
echo "==> Installed $ver to $DEST"
cat <<'MSG'

Next:
  sudo zwieback create     # Arch + Denial + the Material You rice (~1 GB download)
  sudo zwieback start      # start the desktop

Run this installer again any time to update.
MSG
