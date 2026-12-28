#!/bin/bash
# Capture the native window with sample projects. Never publish a personal window or a cached shot.
set -euo pipefail
cd "$(dirname "$0")"
assets=../.github/assets
record=readme-shots.sha256

# Clocks and charts move. Compare the renderer inputs and the published files, not two frames.
inputs() {
    git ls-files -co --exclude-standard -z -- src assets Cargo.lock Cargo.toml rust-toolchain.toml readme-shots.sh |
        LC_ALL=C sort -zu | xargs -0 shasum -a 256 | shasum -a 256 | cut -d' ' -f1
}

before=$(inputs)
case ${1-} in
    --check) out=$assets ;;
    '')
        [[ $(uname -s) == Darwin ]] || { echo "Capture needs a Mac with a Retina display." >&2; exit 1; }
        # Cargo's configured target may leave an older binary in target/debug.
        app=$(cargo build --locked --message-format=json-render-diagnostics |
            jq -ser '.[] | select(.target.name == "coop-gui" and .executable) | .executable')
        out=$(mktemp -d "${TMPDIR:-/tmp}/coop-gallery.XXXXXX")
        trap 'rm -rf "$out"' EXIT
        mkdir "$out/home"
        ;;
    *) echo "Usage: $0 [--check]" >&2; exit 2 ;;
esac

unset steps action
files=()
shot() {
    local file=$1.png width=$2 height=$3
    shift 3
    files+=("$file")
    grep -Fq "](.github/assets/$file)](.github/assets/$file)" ../README.md ||
        { echo "Missing full-size README link for $file" >&2; exit 1; }
    [[ $out != "$assets" ]] || return 0

    # Start with default preferences, no inherited test hooks and the pointer over blank space.
    env -i HOME="$out/home" PATH=/usr/bin:/bin:/usr/sbin:/sbin \
        COOP_GUI_TASKS="${steps:+$steps,}hover=2x2" COOP_GUI_DO="${action-}" \
        "$app" --demo --shot-after 1 --size "${width}x${height}" --shot "$out/$file" "$@"
    # A failed render can quit successfully. AppKit can also shrink the requested window.
    local size
    size=$(sips -g pixelWidth -g pixelHeight "$out/$file" | awk '/pixelWidth:|pixelHeight:/ {print $2}' | paste -sd x -)
    [[ $size == "$((2 * width))x$((2 * height))" ]] ||
        { echo "Missing or wrong-sized capture of $file ($size). Check the display size and scale." >&2; exit 1; }
}

shot overview 1600 980 --page overview
shot tasks 1560 950 --page tasks
shot needs-you 1560 950 --page needs-you
shot fork 1440 900 --scope atlas-api --land fork:atlas-api/quota --tab summary
steps=all-agent,dock=419 shot branch 1440 900 --land branch:dispatch
action=loadout:presets-row shot loadout 1344 876 --page loadout
shot accounts 1344 876 --page accounts
steps=preview-running=atlas-api shot boxes 1600 964 --page boxes
shot network 1600 964 --page network

manifest() {
    echo "# Desktop sources $before"
    (cd "$out" && shasum -a 256 "${files[@]}")
}

if [[ $out == "$assets" ]]; then
    manifest | diff -u "$assets/$record" - ||
        { echo "The gallery changed or its desktop sources moved on. Run make readme-shots on a Mac and review the images." >&2; exit 1; }
else
    [[ $(inputs) == "$before" ]] || { echo "Desktop sources changed during capture. Run again." >&2; exit 1; }
    manifest > "$out/$record"
    cp "$out"/*.png "$out/$record" "$assets/"
fi
