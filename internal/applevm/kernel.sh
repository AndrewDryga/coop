#!/bin/sh
set -eu
apt-get update
apt-get install -y --no-install-recommends build-essential bc bison flex libssl-dev libelf-dev dwarves python3 xz-utils perl cpio ca-certificates curl
cd /out
src=linux-6.18.68.tar.xz
if [ ! -s "$src" ]; then
  curl -fsSLo "$src" "https://cdn.kernel.org/pub/linux/kernel/v6.x/$src"
fi
echo "9d7f704852de64d324b3583de3c639762895dfb4a00ef788a7109ac6591e340b  $src" | sha256sum -c -
mkdir /kernel
tar -xf "$src" --strip-components=1 -C /kernel
cd /kernel
cp /out/config .config
make olddefconfig
cmp .config /out/config
export KBUILD_BUILD_TIMESTAMP='2026-12-01 00:00:00 UTC' KBUILD_BUILD_USER=coop KBUILD_BUILD_HOST=apple
make -j6 Image
cp arch/arm64/boot/Image /out/Image
sha256sum /out/Image
