#!/bin/sh
# Git's submodule helper writes core.worktree even when the module
# already has the right path. Build the helper from the installed
# package's source and keep real changes under Git's usual writer.
set -eu

sed -i 's/^Types: deb$/Types: deb deb-src/' /etc/apt/sources.list.d/debian.sources
apt-get -o APT::Update::Error-Mode=any update
DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends \
    libpcre2-dev libcurl4-gnutls-dev libexpat1-dev zlib1g-dev
install -d -m 0755 -o _apt /src
cd /src
# shellcheck disable=SC2016
version=$(dpkg-query -W -f='${source:Version}' git)
test -n "$version"
apt-get source "git=$version"
cd git-*/

node <<'PATCH'
const fs = require('fs')
const path = 'builtin/submodule--helper.c'
const source = fs.readFileSync(path, 'utf8')
const write = 'git_config_set_in_file(cfg_file, "core.worktree", rel_path);'
if (source.split(write).length !== 2) throw Error('Review the submodule worktree update for this Git version')
fs.writeFileSync(path, source.replace(write, [
  'struct config_set file;',
  'const struct string_list *entries;',
  'git_configset_init(&file);',
  'if (strcmp(cw, rel_path) || git_configset_add_file(&file, cfg_file) ||',
  '    git_configset_get_string_multi(&file, "core.worktree", &entries) ||',
  '    entries->nr != 1 || strcmp(entries->items[0].string, rel_path))',
  '	' + write,
  'git_configset_clear(&file);'
].join('\n\t\t')))
PATCH

make -s -j4 git prefix=/usr gitexecdir=/usr/lib/git-core USE_LIBPCRE2=YesPlease \
    CFLAGS="$(dpkg-buildflags --get CFLAGS) $(dpkg-buildflags --get CPPFLAGS) -O1 -g0" \
    LDFLAGS="$(dpkg-buildflags --get LDFLAGS)"
install -Ds -m 755 git /out/git
test "$(/out/git version)" = "$(/usr/bin/git version)"
sha256sum /usr/bin/git /usr/lib/git-core/git >/out/package.sha256
