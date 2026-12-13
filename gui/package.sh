#!/bin/sh
# Assembles the desktop app as it ships: an optimized co-op.app that carries its own coop, so a
# Mac with no command-line coop runs it.
#
#   gui/package.sh app       build target/dist/co-op.app
#   gui/package.sh dmg       also wrap it in a disk image with an Applications shortcut
#   gui/package.sh release   sign with a Developer ID, notarize, staple and verify the image
#
# Inputs, all optional except for `release`:
#   VERSION            the release's name, as in v16.2.0 (default: git describe)
#   BUILD              the bundle's build number, which must grow with every release
#                      (default: the number of commits)
#   CODESIGN_IDENTITY  a "Developer ID Application: ..." identity (default: ad hoc, which runs
#                      on this Mac only)
#   NOTARY_PROFILE     a notarytool keychain profile, or NOTARY_KEY, NOTARY_KEY_ID and
#                      NOTARY_ISSUER for an App Store Connect API key
set -eu
cd "$(dirname "$0")"
what="${1:-app}"
case "$what" in app | dmg | release) ;; *)
  echo "usage: gui/package.sh app|dmg|release" >&2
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
sign "$app/Contents/MacOS/coop"
sign "$app/Contents/MacOS/coop-network-history"
sign "$app"
codesign --verify --strict --deep "$app"

# The bundle answers for itself before anything wraps it.
bundled="$("$app/Contents/MacOS/coop" version 2>/dev/null | head -1)"
case "$bundled" in *"$VERSION"*) ;; *)
  echo "package: the bundled coop reports '$bundled', expected $VERSION" >&2
  exit 1
  ;;
esac
for exe in coop-gui coop coop-network-history; do
  min="$(otool -l "$app/Contents/MacOS/$exe" | awk '/LC_BUILD_VERSION/{f=1} f&&/minos/{print $2; exit}')"
  if [ "$min" != "$MACOSX_DEPLOYMENT_TARGET" ] && [ "${min%%.*}" -gt "${MACOSX_DEPLOYMENT_TARGET%%.*}" ]; then
    echo "package: $exe needs macOS $min, newer than the $MACOSX_DEPLOYMENT_TARGET the app promises" >&2
    exit 1
  fi
done
echo "package: $app ($(du -sh "$app" | cut -f1))"
[ "$what" = app ] && exit 0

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
[ "$what" = dmg ] && exit 0

# Notarize the image, staple the ticket to it, then check it the way a download is checked.
if [ -n "${NOTARY_PROFILE:-}" ]; then
  xcrun notarytool submit "$dmg" --keychain-profile "$NOTARY_PROFILE" --wait
else
  xcrun notarytool submit "$dmg" --key "$NOTARY_KEY" --key-id "$NOTARY_KEY_ID" --issuer "$NOTARY_ISSUER" --wait
fi
xcrun stapler staple "$dmg"
xcrun stapler validate "$dmg"
spctl --assess --type open --context context:primary-signature --verbose "$dmg"
(cd "$dist" && shasum -a 256 "$(basename "$dmg")" >"$(basename "$dmg").sha256")
echo "package: released $dmg"
