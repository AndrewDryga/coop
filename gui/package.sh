#!/bin/sh
# Assembles the desktop app as it ships: an optimized co-op.app that carries its own coop, so a
# Mac with no command-line coop runs it.
#
#   gui/package.sh app       build target/dist/co-op.app
#   gui/package.sh install   also put it in the Applications folder, in place of the one there
#   gui/package.sh dmg       also wrap it in a disk image with an Applications shortcut
#   gui/package.sh release   sign with a Developer ID, notarize, staple and verify the image
#
# Inputs, all optional except for `release`:
#   VERSION            the release's name, as in v16.2.0 (default: git describe)
#   BUILD              the bundle's build number, which must grow with every release
#                      (default: the number of commits)
#   CODESIGN_IDENTITY  a "Developer ID Application: ..." identity (default: this Mac's own
#                      Developer ID when it has one; otherwise ad hoc, which another Mac opens
#                      only after its owner allows it in System Settings)
#   CODESIGN_ADHOC     set it to sign ad hoc even on a Mac that has a Developer ID
#   NOTARY_PROFILE     a notarytool keychain profile, or NOTARY_KEY, NOTARY_KEY_ID and
#                      NOTARY_ISSUER for an App Store Connect API key
#   SPARKLE_PUBLIC_KEY the EdDSA public key updates are checked against. With it the app
#                      carries the Sparkle updater; without it the app has no updater.
#   SPARKLE_FEED_URL   where the app looks for updates (default: appcast.xml of the newest
#                      public GitHub release)
#   SPARKLE_KEY_FILE   for `release`: a file with the EdDSA private key, to write the signed
#                      appcast.xml beside the image
#   SPARKLE_ACCOUNT    for `release`, in place of SPARKLE_KEY_FILE: the login keychain account
#                      that holds the key, as generate_keys --account made it. With neither,
#                      sign the feed by hand.
#   APP_DIR            for `install`: the folder the app goes in (default: /Applications)
#   SPARKLE_DIR        an unpacked Sparkle release to use, in place of downloading the pinned one
set -eu
cd "$(dirname "$0")"
what="${1:-app}"
case "$what" in app | install | dmg | release) ;; *)
  echo "usage: gui/package.sh app|install|dmg|release" >&2
  exit 2
  ;;
esac

# GPUI follows the newest stable Rust. When this Mac's cargo is older, the toolchain kept in
# ~/.cache/coop-gui/rust is used instead, if it is there.
if [ -x "$HOME/.cache/coop-gui/rust/bin/cargo" ]; then
  PATH="$HOME/.cache/coop-gui/rust/bin:$PATH"
fi

VERSION="${VERSION:-$(git describe --tags --always --dirty 2>/dev/null || echo dev)}"
BUILD="${BUILD:-$(git rev-list --count HEAD 2>/dev/null || echo 1)}"
identity="${CODESIGN_IDENTITY:--}"
# A local build takes this Mac's Developer ID when it has one. macOS ties the microphone, speech
# and folder permissions to the signature, and every ad hoc build is a new app to it, so an ad hoc
# install loses them each time. A release still has to name its identity.
if [ "$identity" = - ] && [ "$what" != release ] && [ -z "${CODESIGN_ADHOC:-}" ]; then
  found="$(security find-identity -v -p codesigning 2>/dev/null | sed -n 's/^ *[0-9]*) \([0-9A-F]\{40\}\) "Developer ID Application: .*/\1/p' | head -n 1)"
  [ -n "$found" ] && identity="$found"
fi
# macOS takes only numbers and dots as a version: v16.2.0-3-gabc123 is 16.2.0 there, and the
# full name stays in coop's own version.
short="$(printf '%s' "$VERSION" | sed -E 's/^v//; s/[^0-9.].*$//')"
case "$short" in [0-9]*.[0-9]*.[0-9]*) ;; *) short="0.0.0" ;; esac
case "$BUILD" in '' | *[!0-9]*)
  echo "package: BUILD must be a whole number, got '$BUILD'" >&2
  exit 2
  ;;
esac

if [ "$what" = release ]; then
  if ! printf '%s' "$VERSION" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+$'; then
    echo "package: a release needs VERSION as vX.Y.Z, got '$VERSION'" >&2
    exit 2
  fi
  if [ "$identity" = - ]; then
    echo "package: a release needs CODESIGN_IDENTITY, a Developer ID Application identity" >&2
    exit 2
  fi
  if [ -z "${NOTARY_PROFILE:-}" ] && { [ -z "${NOTARY_KEY:-}" ] || [ -z "${NOTARY_KEY_ID:-}" ] || [ -z "${NOTARY_ISSUER:-}" ]; }; then
    echo "package: a release needs NOTARY_PROFILE, or NOTARY_KEY with NOTARY_KEY_ID and NOTARY_ISSUER" >&2
    exit 2
  fi
  if [ -z "${SPARKLE_PUBLIC_KEY:-}" ]; then
    echo "package: a release needs SPARKLE_PUBLIC_KEY, or the app could never update itself" >&2
    exit 2
  fi
fi

# The updater framework, pinned by version and checksum. It is downloaded once into target/.
SPARKLE_VERSION=2.10.1
SPARKLE_SHA256=1a856d2a9edb8e628de88121d7be04cf0e2167f8641650b78fca00b14244cf27
sparkle=""
if [ -n "${SPARKLE_PUBLIC_KEY:-}" ]; then
  sparkle="${SPARKLE_DIR:-target/sparkle/$SPARKLE_VERSION}"
  if [ ! -d "$sparkle/Sparkle.framework" ]; then
    mkdir -p "$sparkle"
    archive="target/sparkle/Sparkle-$SPARKLE_VERSION.tar.xz"
    curl --fail --silent --show-error --location --proto '=https' --tlsv1.2 \
      -o "$archive" "https://github.com/sparkle-project/Sparkle/releases/download/$SPARKLE_VERSION/Sparkle-$SPARKLE_VERSION.tar.xz"
    got="$(shasum -a 256 "$archive" | cut -d' ' -f1)"
    if [ "$got" != "$SPARKLE_SHA256" ]; then
      echo "package: Sparkle $SPARKLE_VERSION has checksum $got, expected $SPARKLE_SHA256" >&2
      rm -f "$archive"
      exit 1
    fi
    tar -xf "$archive" -C "$sparkle"
  fi
fi

export MACOSX_DEPLOYMENT_TARGET=13.0
arch="$(uname -m)"
dist="target/dist"
app="$dist/co-op.app"
rm -rf "$dist"
mkdir -p "$app/Contents/MacOS" "$app/Contents/Resources"

echo "package: building coop-gui $VERSION (build $BUILD) for macOS $MACOSX_DEPLOYMENT_TARGET $arch"
cargo build --locked --release --no-default-features
cp target/release/coop-gui "$app/Contents/MacOS/coop-gui"
strip -x "$app/Contents/MacOS/coop-gui"
(
  cd ..
  CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X github.com/AndrewDryga/coop/internal/cli.Version=$VERSION" \
    -o "gui/$app/Contents/MacOS/coop" .
  CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "gui/$app/Contents/MacOS/coop-network-history" ./gui/blocked
)
cp assets/coop.icns "$app/Contents/Resources/coop.icns"
cp assets/Info.plist "$app/Contents/Info.plist"
plutil -replace CFBundleShortVersionString -string "$short" "$app/Contents/Info.plist"
plutil -replace CFBundleVersion -string "$BUILD" "$app/Contents/Info.plist"
plutil -replace LSMinimumSystemVersion -string "$MACOSX_DEPLOYMENT_TARGET" "$app/Contents/Info.plist"
if [ -n "$sparkle" ]; then
  plutil -replace SUFeedURL -string "${SPARKLE_FEED_URL:-https://github.com/AndrewDryga/coop/releases/latest/download/appcast.xml}" "$app/Contents/Info.plist"
  plutil -replace SUPublicEDKey -string "$SPARKLE_PUBLIC_KEY" "$app/Contents/Info.plist"
  plutil -replace SUEnableAutomaticChecks -bool true "$app/Contents/Info.plist"
  plutil -replace SUScheduledCheckInterval -integer 14400 "$app/Contents/Info.plist"
  # Allow opt-in downloads. Sparkle installs downloaded updates on normal quit.
  plutil -replace SUAllowsAutomaticUpdates -bool true "$app/Contents/Info.plist"
  plutil -replace SUAutomaticallyUpdate -bool false "$app/Contents/Info.plist"
  mkdir -p "$app/Contents/Frameworks"
  cp -R "$sparkle/Sparkle.framework" "$app/Contents/Frameworks/"
  fw="$app/Contents/Frameworks/Sparkle.framework"
  # Headers are for building against the framework. The XPC services are for a sandboxed app,
  # which this is not.
  rm -rf "$fw/Headers" "$fw/PrivateHeaders" "$fw/Modules" "$fw/XPCServices" \
    "$fw/Versions/B/Headers" "$fw/Versions/B/PrivateHeaders" "$fw/Versions/B/Modules" "$fw/Versions/B/XPCServices"
fi
plutil -lint "$app/Contents/Info.plist" >/dev/null

# Inside out: each program the app starts, then the app that holds them. A Developer ID
# signature also takes the hardened runtime and a timestamp, which notarization requires.
sign() {
  if [ "$identity" = - ]; then
    codesign --force --sign - "$@"
  else
    codesign --force --sign "$identity" --options runtime --timestamp "$@"
  fi
}
if [ -n "$sparkle" ]; then
  sign "$fw/Versions/B/Autoupdate"
  sign "$fw/Versions/B/Updater.app"
  sign "$fw"
fi
sign "$app/Contents/MacOS/coop"
sign "$app/Contents/MacOS/coop-network-history"
# The app itself asks for the microphone when a message is dictated: under the hardened runtime
# only an app signed with this entitlement is given it.
sign --entitlements assets/entitlements.plist "$app"
codesign --verify --strict --deep "$app"

# The bundle answers for itself before anything wraps it.
carried="$("$app/Contents/MacOS/coop-gui" --check-bundle)" || {
  echo "package: the app is incomplete:" >&2
  echo "$carried" >&2
  exit 1
}
case "$carried" in *"app: $short ($BUILD)"*) ;; *)
  echo "package: the Mac app does not report $short ($BUILD)" >&2
  exit 1
  ;;
esac
case "$carried" in *"coop version: "*"$VERSION"*) ;; *)
  echo "package: the bundled coop does not report $VERSION:" >&2
  echo "$carried" >&2
  exit 1
  ;;
esac
if [ -n "$sparkle" ]; then
  case "$carried" in *"updater: Sparkle"*) ;; *)
    echo "package: the updater framework is in the app and does not load" >&2
    exit 1
    ;;
  esac
fi
# No program inside may need a newer macOS than the app's Info.plist promises.
newer() { [ "$(printf '%s\n%s\n' "$1" "$2" | sort -t. -k1,1n -k2,2n -k3,3n | tail -1)" != "$2" ]; }
for exe in coop-gui coop coop-network-history; do
  min="$(otool -l "$app/Contents/MacOS/$exe" | awk '/LC_BUILD_VERSION/{f=1} f&&/minos/{print $2; exit}')"
  if [ -z "$min" ]; then
    echo "package: could not read the macOS version $exe needs" >&2
    exit 1
  fi
  if newer "$min" "$MACOSX_DEPLOYMENT_TARGET"; then
    echo "package: $exe needs macOS $min, newer than the $MACOSX_DEPLOYMENT_TARGET the app promises" >&2
    exit 1
  fi
done

# Notarize with either kind of credential.
notarize() {
  if [ -n "${NOTARY_PROFILE:-}" ]; then
    xcrun notarytool submit "$1" --keychain-profile "$NOTARY_PROFILE" --wait
  else
    xcrun notarytool submit "$1" --key "$NOTARY_KEY" --key-id "$NOTARY_KEY_ID" --issuer "$NOTARY_ISSUER" --wait
  fi
}
# A release's app carries its own ticket, so the copy in Applications opens on a Mac that is
# offline. The image gets a second one below.
if [ "$what" = release ]; then
  ditto -c -k --keepParent "$app" "$dist/co-op.zip"
  notarize "$dist/co-op.zip"
  rm -f "$dist/co-op.zip"
  xcrun stapler staple "$app"
  spctl --assess --type execute --verbose "$app"
fi
echo "package: $app ($(du -sh "$app" | cut -f1))"
[ "$what" = app ] && exit 0

# The new app takes the old one's place in one rename, so the folder never holds half an app.
# An app that is open keeps running the old program until it is quit and opened again.
if [ "$what" = install ]; then
  to="${APP_DIR:-/Applications}"
  if [ ! -d "$to" ] || [ ! -w "$to" ]; then
    echo "package: cannot write to $to; set APP_DIR to a folder you can write to, such as ~/Applications" >&2
    exit 1
  fi
  rm -rf "$to/.co-op.app.new" "$to/.co-op.app.old"
  ditto "$app" "$to/.co-op.app.new"
  if [ -e "$to/co-op.app" ]; then
    mv "$to/co-op.app" "$to/.co-op.app.old"
  fi
  mv "$to/.co-op.app.new" "$to/co-op.app"
  rm -rf "$to/.co-op.app.old"
  # Right after the copy, macOS can still be checking the new files, and a verify then fails once
  # with "nested code is modified or invalid" on a bundle that is whole. So it gets three tries.
  tries=0
  until codesign --verify --strict --deep "$to/co-op.app" 2>/dev/null; do
    tries=$((tries + 1))
    if [ "$tries" -ge 3 ]; then
      codesign --verify --strict --deep "$to/co-op.app"
      exit 1
    fi
    sleep 1
  done
  echo "package: installed $to/co-op.app ($VERSION)"
  if pgrep -qf "$to/co-op.app/Contents/MacOS/coop-gui"; then
    echo "package: co-op is open; quit it and open it again to run this build"
  fi
  exit 0
fi

dmg="$dist/co-op-$VERSION-macos-$arch.dmg"
stage="$dist/dmg"
mkdir -p "$stage"
cp -R "$app" "$stage/"
ln -s /Applications "$stage/Applications"
hdiutil create -quiet -volname "co-op" -srcfolder "$stage" -fs HFS+ -format UDZO -ov "$dmg"
rm -rf "$stage"
if [ "$identity" != - ]; then
  codesign --force --sign "$identity" --timestamp "$dmg"
fi
hdiutil verify -quiet "$dmg"
echo "package: $dmg ($(du -h "$dmg" | cut -f1))"
if [ "$what" = dmg ]; then
  (cd "$dist" && shasum -a 256 "$(basename "$dmg")" >"$(basename "$dmg").sha256")
  exit 0
fi

# Notarize the image, staple the ticket to it, then check it the way a download is checked.
notarize "$dmg"
xcrun stapler staple "$dmg"
xcrun stapler validate "$dmg"
spctl --assess --type open --context context:primary-signature --verbose "$dmg"
(cd "$dist" && shasum -a 256 "$(basename "$dmg")" >"$(basename "$dmg").sha256")
# The feed entry for this image, signed with the update key. It is uploaded to the release
# beside the image, so both become public together.
if [ -n "${SPARKLE_KEY_FILE:-}" ] || [ -n "${SPARKLE_ACCOUNT:-}" ]; then
  feed="$dist/appcast"
  mkdir -p "$feed"
  cp "$dmg" "$feed/"
  if [ -n "${SPARKLE_KEY_FILE:-}" ]; then
    key="--ed-key-file $SPARKLE_KEY_FILE"
  else
    key="--account $SPARKLE_ACCOUNT"
  fi
  # shellcheck disable=SC2086 # key is an option and its value, two words on purpose
  "$sparkle/bin/generate_appcast" $key \
    --download-url-prefix "https://github.com/AndrewDryga/coop/releases/download/$VERSION/" "$feed"
  cp "$feed/appcast.xml" "$dist/appcast.xml"
  rm -rf "$feed"
  echo "package: $dist/appcast.xml"
fi
echo "package: released $dmg"
