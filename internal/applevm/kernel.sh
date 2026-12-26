#!/bin/sh
set -eu
apt-get update
apt-get install -y --no-install-recommends build-essential bc bison flex libssl-dev libelf-dev dwarves python3 xz-utils perl cpio ca-certificates curl
cd /out
src=linux-6.18.71.tar.xz
if [ ! -s "$src" ]; then
  curl -fsSLo "$src" "https://cdn.kernel.org/pub/linux/kernel/v6.x/$src"
fi
echo "d11c81147c62c5e79497a5b21c53e157cc76ffca768b677f52d8433664896536  $src" | sha256sum -c -
mkdir /kernel
tar -xf "$src" --strip-components=1 -C /kernel
cd /kernel
# VirtioFS may remember a file that a host save has already replaced.
# Let Linux repeat the lookup and all permission checks once for a failed
# read. Do not retry a write, a cached-only lookup or an opened file.
python3 - <<'PYTHON'
from pathlib import Path

source = Path('fs/namei.c')
text = source.read_text()
anchor = '\t\terror = vfs_open(&nd->path, file);\n'
if text.count(anchor) != 1:
    raise SystemExit('review the read-open retry for this kernel')
retry = '''\tif (unlikely(error == -ENOENT || error == -EACCES) &&
\t    !(nd->flags & LOOKUP_REVAL) && !(op->lookup_flags & LOOKUP_CACHED) &&
\t    op->acc_mode == MAY_READ &&
\t    !(open_flag & (O_ACCMODE | O_CREAT | O_TRUNC | __FMODE_EXEC)) &&
\t    !(file->f_mode & (FMODE_CREATED | FMODE_OPENED)) &&
\t    d_is_reg(nd->path.dentry) &&
\t    !strcmp(nd->path.dentry->d_sb->s_type->name, "virtiofs"))
\t\treturn -ESTALE;
'''
source.write_text(text.replace(anchor, anchor + retry))
PYTHON
cp /out/config .config
make olddefconfig
cmp .config /out/config
export KBUILD_BUILD_TIMESTAMP='2026-12-01 00:00:00 UTC' KBUILD_BUILD_USER=coop KBUILD_BUILD_HOST=apple
make -j6 Image
cp arch/arm64/boot/Image /out/Image
sha256sum /out/Image
