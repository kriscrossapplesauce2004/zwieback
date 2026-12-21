#!/bin/sh
# Builds internal/gpu/malishim/libEGL.so.1 for aarch64, which zwieback embeds.
# Needs clang, lld and an aarch64 glibc sysroot, for example an Arch Linux ARM
# chroot made by zwieback itself:
#   scripts/build-malishim.sh /usr/local/zwieback/chroots/alarm
set -eu
sysroot=${1:?usage: $0 AARCH64_SYSROOT}
cd "$(dirname "$0")/../internal/gpu/malishim"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cc="clang --target=aarch64-linux-gnu --sysroot=$sysroot -fuse-ld=lld"
# A stub with libmali's soname, only so the shim records it as DT_NEEDED.
echo 'void zwieback_libmali_stub(void) {}' > "$tmp/stub.c"
$cc -shared -fPIC -o "$tmp/libmali.so.0" -Wl,-soname,libmali.so.0 "$tmp/stub.c"
$cc -shared -fPIC -O2 -fvisibility=hidden -Wall -Wextra -Werror \
	-Wl,-soname,libEGL.so.1 -Wl,--no-as-needed -Wl,-z,now \
	-o libEGL.so.1 egl.c "$tmp/libmali.so.0" -lpthread -ldl
echo "built $(pwd)/libEGL.so.1"
