#!/usr/bin/env bash
# Build the standalone Linux programmer from PrusaSlicer e45e1e9d08781ef3aac1bfaed6af4be1e14b23fb with Zig 0.16.0.
set -euo pipefail
export SOURCE_DATE_EPOCH=0 TZ=UTC LC_ALL=C
root=$(realpath "${1:?path to PrusaSlicer checkout}")
arch=${2:?aarch64 or x86_64}
case "$arch" in aarch64|x86_64) ;; *) exit 2;; esac
zig=${ZIG:-zig}
[[ $("$zig" version) == 0.16.0 ]]
out="$PWD/avrdude-slic3r-$arch"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
cd "$root/bundled_deps/avrdude"
# The two diagnostic paths receive raw bytes, not C strings. Apply the
# same tiny change as the panel build, without editing the checkout.
sed 's/code: .*%\*s.*\\n", progname, recv_size, buffer);/code\\n", progname);/' avrdude/arduino.c > "$tmp/arduino.c"
printf '%s  %s\n' 7154e9c26e73f6dddc7eb3e1321fe835bab4d5b26e6d30453cbe3375a7226ca6 "$tmp/arduino.c" | sha256sum -c -
# Remove the timestamp that makes the upstream version banner non-reproducible.
sed 's/, compiled on %s at %s//; s/version, __DATE__, __TIME__, progbuf/version, progbuf/' avrdude/main.c > "$tmp/main.c"
printf '%s  %s\n' 996e6e2d59a14ff2247b6c5192a7c1bce9962657c0731daceaf42e608e8464c8 "$tmp/main.c" | sha256sum -c -
# CMake's bin2h embeds the built-in device and programmer definitions.
{ xxd -i -n avrdude_slic3r_conf avrdude/avrdude-slic3r.conf; printf '#define avrdude_slic3r_conf_SIZE avrdude_slic3r_conf_len\n'; } > "$tmp/avrdude-slic3r.conf.h"
# Use the same C sources and entry point, without the GUI C++ wrapper.
mapfile -t src < <(awk '/^ +avrdude\/[a-zA-Z0-9_]+\.c$/ {print $1}' CMakeLists.txt)
[[ ${#src[@]} -gt 25 && ${src[0]} == avrdude/arduino.c && ${src[-1]} == avrdude/main.c ]]
src[0]="$tmp/arduino.c"
src[-1]="$tmp/main.c"
flags=(-target "$arch-linux-musl" -Os -DNDEBUG -D_DEFAULT_SOURCE -I"$tmp" -Iavrdude -ffunction-sections -fdata-sections -fno-ident)
"$zig" c++ "${flags[@]}" -c avrdude/main-standalone.cpp -o "$tmp/main.o"
"$zig" cc "${flags[@]}" -static -s -Wl,--gc-sections -std=gnu99 -Werror=implicit-function-declaration "$tmp/main.o" "${src[@]}" -o "$out"
sha256sum "$out"
