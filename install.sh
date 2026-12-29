#!/usr/bin/env sh
# Install the prebuilt `coop` binary — no Go, no clone:
#   curl -fsSL https://coop.dryga.com/install.sh | sh
# Env: COOP_VERSION (pin a release tag), COOP_BIN_DIR (default ~/.local/bin),
#      COOP_NO_BUILD=1 (skip building the box image).
set -eu

# `curl | sh` runs a script as it arrives. sh reads this whole brace group before it runs any of
# it, so a download cut short is a syntax error that installs nothing, and a command below cannot
# read the rest of the script as its input.
{

repo="AndrewDryga/coop"
bindir="${COOP_BIN_DIR:-$HOME/.local/bin}"

# verify_checksum ASSET CHECKSUMS_FILE ARCHIVE — verify ARCHIVE against the sha256 entry for
# ASSET in CHECKSUMS_FILE. Returns non-zero (and aborts the install) on a release-integrity
# failure: a *missing* entry for ASSET is treated as a failure, not as "unverified" — a
# fetched-but-incomplete checksums.txt must never let an unchecked binary through. A host
# without sha256sum or shasum also fails rather than installing unchecked bytes. Pure (no
# network), so it's unit-testable by sourcing this script with COOP_INSTALL_LIB=1.
verify_checksum() {
  vc_asset=$1
  vc_sums=$2
  vc_archive=$3
  vc_want=$(awk -v f="$vc_asset" '$2 == f {print $1}' "$vc_sums")
  if [ -z "$vc_want" ]; then
    echo "Cannot verify $vc_asset: checksums.txt has no checksum for it." >&2
    return 1
  fi
  if command -v sha256sum >/dev/null 2>&1; then
    vc_got=$(sha256sum "$vc_archive" | cut -d ' ' -f 1)
  elif command -v shasum >/dev/null 2>&1; then
    vc_got=$(shasum -a 256 "$vc_archive" | cut -d ' ' -f 1)
  else
    echo "No SHA-256 tool found. Install sha256sum or shasum, then try again." >&2
    return 1
  fi
  if [ "$vc_want" != "$vc_got" ]; then
    echo "Checksum mismatch for $vc_asset. Expected $vc_want, got $vc_got." >&2
    return 1
  fi
  return 0
}

# bundle_required VER — whether release VER ships a Sigstore bundle (checksums.txt.bundle) that the
# installer must therefore verify when cosign is present. Every tag from v2.2.2 on is signed by the
# release workflow, so for those a missing bundle is a tampered or incomplete release, never an
# optional extra: an attacker who can replace the archive and checksums.txt can just as easily omit
# the bundle. A tag that does not parse as a version fails closed too. Pure, unit-testable by
# sourcing with COOP_INSTALL_LIB=1.
bundle_required() {
  br_ver=${1#v}
  case "$br_ver" in
    *[!0-9.]*|'') return 0 ;; # not a plain version: assume signed, verify or abort
  esac
  echo "$br_ver" | awk -F. '{ if ($1+0 > 2 || ($1+0 == 2 && ($2+0 > 2 || ($2+0 == 2 && $3+0 >= 2)))) exit 0; exit 1 }'
}

# atomic_install SRC DEST — install SRC to DEST by staging a temp file in DEST's own
# directory (same filesystem) and rename(2)-ing it over DEST. The rename swaps inodes
# atomically, so replacing the *running* coop during a self-update can't hit ETXTBSY
# (Linux) or corrupt a live binary (macOS), and a failed copy never leaves a
# half-written DEST. The staged copy must run before it replaces a working DEST; $installed keeps
# the version it prints. No network, so it's unit-testable by sourcing with COOP_INSTALL_LIB=1.
atomic_install() {
  ai_src=$1
  ai_dest=$2
  ai_dir=$(dirname "$ai_dest")
  if ! mkdir -p "$ai_dir"; then
    echo "Could not create $ai_dir. Set COOP_BIN_DIR to a folder you can write to, then try again." >&2
    return 1
  fi
  # A killed install leaves its staged copy. One modified over a day ago is no install still running:
  # find's +1 is two days on Linux and one on macOS, which count a part of a day differently.
  for ai_old in "$ai_dir"/.coop.new.*; do
    if [ -f "$ai_old" ] && [ -n "$(find "$ai_old" -prune -mtime +1 2>/dev/null)" ]; then
      rm -f "$ai_old"
    fi
  done
  if [ -d "$ai_dest" ]; then
    echo "$ai_dest is a folder. Set COOP_BIN_DIR to a different folder and try again." >&2
    return 1
  fi
  if ! ai_tmp=$(mktemp "$ai_dir/.coop.new.XXXXXXXX") || ! install -m 0755 "$ai_src" "$ai_tmp"; then
    if [ -n "$ai_tmp" ]; then rm -f "$ai_tmp"; fi
    echo "Could not write to $ai_dir. Set COOP_BIN_DIR to a folder you can write to, then try again." >&2
    return 1
  fi
  if ! installed=$("$ai_tmp" version); then
    rm -f "$ai_tmp"
    echo "Downloaded co:op, but it does not run on this system. Nothing was installed or replaced. See https://coop.dryga.com/install.html" >&2
    return 1
  fi
  if [ -d "$ai_dest" ] || ! mv -f "$ai_tmp" "$ai_dest"; then
    rm -f "$ai_tmp"
    echo "Could not install $ai_dest." >&2
    return 1
  fi
  ai_tmp=
  return 0
}

# fetch URL DEST — download URL to DEST with curl, or with wget on systems that ship only that, such
# as Alpine. The tool's own messages go to $tmp/fetch.err, so the caller decides what to show. Alone,
# curl waits forever on a server that stops answering, and wget 15 minutes on each of 20 tries.
# --proto keeps a redirect on HTTPS too; wget has no such setting.
fetch() {
  if command -v curl >/dev/null 2>&1; then
    curl -fsSL --proto '=https' --connect-timeout 30 --speed-limit 1 --speed-time 60 -o "$2" "$1" 2>"$tmp/fetch.err"
  else
    fe_status=0
    wget -T 60 -t 3 -O "$2" "$1" 2>"$tmp/fetch.err" || fe_status=$?
    # BusyBox's own TLS code accepts any certificate and only prints this note. The checksums would
    # then come over the same unproven connection as the archive.
    if grep -q '^wget: note: TLS certificate validation not implemented' "$tmp/fetch.err"; then
      echo "This wget does not check HTTPS certificates, so the download cannot be trusted. Install curl, then try again." >&2
      exit 1
    fi
    # Without them a stalled server would hold the install for hours. The usage text it prints instead
    # does not name the problem.
    if [ "$fe_status" != 0 ] && grep -Eq '^(wget: ([Ii]nvalid|[Uu]nrecognized|[Uu]nknown) option|Usage: wget )' "$tmp/fetch.err"; then
      echo "This wget does not accept -T and -t, which stop a stalled download. Install curl, then try again." >&2
      exit 1
    fi
    return "$fe_status"
  fi
}

# fetch_error — the last fetch's error: its last line that says anything, since wget reports its
# progress first and may end with only that it gave up.
fetch_error() {
  awk 'NF && $0 != "Giving up." { line = $0 } END { if (line != "") print line }' "$tmp/fetch.err" >&2
}

# Tests source this file (COOP_INSTALL_LIB=1) to reach the functions above without running
# the installer — stop here before any uname probing or network access.
if [ "${COOP_INSTALL_LIB:-}" = 1 ]; then
  return 0 2>/dev/null
fi

os=$(uname -s | tr '[:upper:]' '[:lower:]')
arch=$(uname -m)
case "$arch" in
  x86_64 | amd64) arch=amd64 ;;
  aarch64 | arm64) arch=arm64 ;;
  *) echo "Unsupported architecture: $arch. co:op supports x86-64 and ARM64." >&2; exit 1 ;;
esac
case "$os" in
  linux | darwin) ;;
  *) echo "Unsupported operating system: $os. co:op supports Linux and macOS." >&2; exit 1 ;;
esac
# A terminal under Rosetta says x86_64 on Apple silicon. Apple Container and arm64 box images need
# the native build. Intel Macs have no such sysctl, and sysctl fails there.
if [ "$os" = darwin ] && [ "$(sysctl -n sysctl.proc_translated 2>/dev/null)" = 1 ]; then
  arch=arm64
fi

if ! command -v curl >/dev/null 2>&1 && ! command -v wget >/dev/null 2>&1; then
  echo "curl or wget is needed to download co:op. Install one of them, then try again." >&2
  exit 1
fi
if ! command -v tar >/dev/null 2>&1; then
  echo "tar is needed to unpack co:op. Install it, then try again." >&2
  exit 1
fi

tmp=$(mktemp -d)
ai_tmp=
trap 'rm -rf "$tmp"; if [ -n "$ai_tmp" ]; then rm -f "$ai_tmp"; fi' EXIT
# dash, sh on Debian and Ubuntu, skips the EXIT trap when a signal ends it; exiting runs it.
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

ver="${COOP_VERSION:-}"
if [ -z "$ver" ]; then
  # The archive's name in the latest release's checksums holds the version. GitHub's API would say
  # it too, but it answers only 60 requests an hour for everyone behind one address.
  if fetch "https://github.com/$repo/releases/latest/download/checksums.txt" "$tmp/latest.txt"; then
    ver=$(awk -v end="_${os}_${arch}.tar.gz" '
      index($2, "coop_") == 1 && substr($2, length($2) - length(end) + 1) == end {
        print substr($2, 6, length($2) - length(end) - 5)
      }' "$tmp/latest.txt")
  else
    fetch_error
  fi
fi
[ -n "$ver" ] || { echo "Could not find the latest release. Set COOP_VERSION to choose a release." >&2; exit 1; }
# Release tags start with v, but a release binary prints its version without it (coop 12.1.0), so
# that is the form people copy.
case "$ver" in
  [0-9]*) ver="v$ver" ;;
esac
# It goes into the download address and the output, so it may hold only what a release tag does.
case "$ver" in
  *..* | *[!0-9A-Za-z.+-]*)
    echo "Unexpected release version: $(printf '%s' "$ver" | LC_ALL=C tr -cd '[:print:]')" >&2
    exit 1
    ;;
esac

asset="coop_${ver#v}_${os}_${arch}.tar.gz"
url="https://github.com/$repo/releases/download/$ver/$asset"

printf 'Installing co:op %s\n' "${ver#v}"
printf '  Downloading %s…\n\n' "$asset"
# Every release ships this archive for each supported system, so a 404 means there is no such
# release. Say that plainly: the tool's own error reads like a network problem. Any other failure
# keeps the tool's error.
if ! fetch "$url" "$tmp/coop.tar.gz"; then
  if grep -Eq '(error: |ERROR )404|404 Not Found' "$tmp/fetch.err"; then
    echo "No co:op release $ver. Release tags look like v12.1.0." >&2
  else
    fetch_error
    echo "Download failed: $url" >&2
  fi
  exit 1
fi

# Verify the download against the release's published checksums — defends against a
# tampered or MITM'd asset. Fails closed on a mismatch, a missing entry, or a host with no
# sha256 tool to check it.
# When cosign is present we first verify checksums.txt's Sigstore signature, so the checksum
# file itself is trusted (not just internally consistent) — an attacker who swapped both the
# archive and checksums.txt would be caught here. For a release that ships a bundle (every tag
# from v2.2.2 on) a missing bundle is then a failure, not a downgrade: omitting it is the one move
# left to that attacker. Without cosign we fall back to the plain checksum and say the signature
# was not verified. The checksum file itself is mandatory either way: no release metadata means
# no install.
if ! fetch "https://github.com/$repo/releases/download/$ver/checksums.txt" "$tmp/checksums.txt"; then
  fetch_error
  echo "Could not download checksums.txt for $ver. Installation stopped." >&2
  exit 1
fi
if command -v cosign >/dev/null 2>&1; then
  if fetch "https://github.com/$repo/releases/download/$ver/checksums.txt.bundle" "$tmp/checksums.txt.bundle"; then
    if cosign verify-blob "$tmp/checksums.txt" \
        --bundle "$tmp/checksums.txt.bundle" \
        --certificate-identity "https://github.com/AndrewDryga/coop/.github/workflows/release.yml@refs/tags/$ver" \
        --certificate-oidc-issuer 'https://token.actions.githubusercontent.com' \
        >/dev/null 2>&1; then
      printf '  ✓ Release signature verified with Cosign\n'
    else
      echo "Cosign could not verify checksums.txt. Installation stopped." >&2
      exit 1
    fi
  elif bundle_required "$ver"; then
    fetch_error
    echo "checksums.txt.bundle is missing for $ver. Releases from v2.2.2 require this file, so installation stopped. This release cannot be trusted without it. Retry, or set COOP_VERSION to a release with a bundle." >&2
    exit 1
  else
    echo "checksums.txt.bundle is missing for $ver. Releases before v2.2.2 were not signed; signature verification was skipped." >&2
  fi
else
  echo "Cosign is not installed, so the release signature was not verified. See https://coop.dryga.com/install.html#verifying-a-download" >&2
fi
verify_checksum "$asset" "$tmp/checksums.txt" "$tmp/coop.tar.gz" || exit 1
printf '  ✓ Download checksum verified\n'

tar -xzf "$tmp/coop.tar.gz" -C "$tmp"
atomic_install "$tmp/coop" "$bindir/coop"
printf '  ✓ Installed %s (%s)\n' "$bindir/coop" "$installed"

case ":$PATH:" in
  *":$bindir:"*)
    # Homebrew's coop, or an old copy, may come earlier. One of the same version does no harm.
    first=$(command -v coop || true)
    if [ "$first" != "$bindir/coop" ] && [ "$("$first" version 2>/dev/null)" != "$installed" ]; then
      printf '\n  Your PATH finds another coop first: %s\n  Remove it, or put %s earlier on your PATH.\n' "$first" "$bindir"
    fi
    ;;
  *) printf "\n  %s is not on your PATH. Add this to your shell startup file:\n    export PATH=\"%s:\$PATH\"\n" "$bindir" "$bindir" ;;
esac

# Instructions only: the installer never edits a shell startup file. Bash is the default shell on
# most Linux hosts, so it gets its lines too.
# The path is the user's own ~/.config/coop, the same one `coop completion` prints, never the first
# fpath entry, which is not theirs: on a clean macOS Zsh it is /usr/local/share/zsh/site-functions,
# missing and unwritable, and where another tool's completions come first, it is that tool's directory.
# The generated integration must be SOURCED (after compinit), not merely autoloaded — the
# `alias coop='nocorrect coop'` inside it has to exist before Zsh parses the command line, or
# CORRECT_ALL offers to "correct" `coop codex` to the repo's own .codex/ directory.
case "${SHELL:-}" in
  *zsh)
    printf "\nZsh completion (optional)\n\n"
    printf "  co:op does not edit your shell files. Run once:\n\n"
    printf "    mkdir -p ~/.config/coop\n"
    printf "    coop completion zsh > ~/.config/coop/completion.zsh\n"
    printf "\n  Then add this to ~/.zshrc, after your compinit line:\n\n"
    printf "    source ~/.config/coop/completion.zsh\n\n"
    printf "  Spelling correction stays on everywhere; only co:op's own arguments are exempt.\n"
    ;;
  *bash)
    printf "\nBash completion (optional)\n\n"
    printf "  co:op does not edit your shell files. Run once:\n\n"
    printf "    mkdir -p ~/.config/coop\n"
    printf "    coop completion bash > ~/.config/coop/completion.bash\n"
    printf "\n  Then add this to ~/.bashrc:\n\n"
    printf "    source ~/.config/coop/completion.bash\n\n"
    ;;
esac

# Build the sandbox image + verify, when the online-agent runtime is available.
printf '\n'
if [ "${COOP_NO_BUILD:-0}" = 1 ]; then
  echo "Image build skipped (COOP_NO_BUILD=1). Next: coop build --egress open && coop doctor"
elif command -v docker >/dev/null 2>&1 || command -v container >/dev/null 2>&1; then
  if ! "$bindir/coop" build --egress open; then
    echo "Image build failed. The co:op binary is installed, but setup is incomplete." >&2
    echo "Retry: coop build --egress open && coop doctor" >&2
    exit 1
  fi
  printf '\n'
  if ! "$bindir/coop" doctor; then
    echo "Setup checks failed. The co:op binary is installed, but setup is incomplete." >&2
    echo "After fixing the reported problem, run: coop doctor" >&2
    exit 1
  fi
else
  echo "Install and start Docker or Apple Container,"
  echo "      then run: coop build --egress open && coop doctor"
fi

printf '\nDone. Now run in any repo:\n\n'
printf '  coop claude   # start a sandboxed agent\n\n'
printf 'For more information:\n\n'
printf '  coop help\n'

}
