#!/bin/bash
# Capture the native window with sample projects. Never publish a personal window or a cached shot.
set -euo pipefail
cd "$(dirname "$0")"
assets=../.github/assets
record=readme-shots.sha256
site=../site/assets/img

# Clocks and charts move. Compare the renderer inputs and the published files, not two frames.
inputs() {
    git ls-files -co --exclude-standard -z -- src assets Cargo.lock Cargo.toml rust-toolchain.toml readme-shots.sh \
        "$site/og-image.png" "$site/og-orchestrator.png" |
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
        cp ../README.md "$out/original.md"
        cp "$out/original.md" "$out/README.md"
        mkdir "$out/home"
        cat > "$out/answer.md" <<'EOF'
**Search indexing now runs in the background.** Uploads return as soon as the file is saved, even if the indexer is busy.

**What I checked**

- An upload puts one job on the queue.
- A retry updates the existing entry.
- Searches still find files from the old index.

**Next**

I'm testing what happens if the worker stops halfway through a batch.
EOF
        echo "Check that a restart won't index the same file twice." > "$out/reply.md"
        ;;
    *) echo "Usage: $0 [--check]" >&2; exit 2 ;;
esac

unset steps action
files=()
retired=()
shot() {
    local name=$1 width=$2 height=$3 file digest next link
    shift 3
    file=$(awk -v view="$name" '$2 ~ ("^" view "-[0-9a-f]+[.]png$") {
        print view "-" substr($1, 1, 12) ".png"
    }' "$assets/$record")
    # A new view starts with a plain link until its first capture.
    if [[ -z $file && $out != "$assets" ]]; then
        file=$name.png
    elif [[ ! $file =~ ^$name-[0-9a-f]{12}[.]png$ ]]; then
        echo "Missing or invalid gallery entry for $name" >&2
        exit 1
    fi
    link="](.github/assets/$file)](.github/assets/$file)"
    grep -Fq "$link" ../README.md ||
        { echo "Missing full-size README link for $file" >&2; exit 1; }
    if [[ $out == "$assets" ]]; then
        files+=("$file")
        return
    fi

    # Editors can cache a preview by path even after the PNG changes.
    # Keep plain names in the temporary directory for the Screens examples.
    capture "$name.png" "$width" "$height" "$@"
    digest=$(shasum -a 256 "$out/$name.png")
    next="$name-${digest:0:12}.png"
    files+=("$next")
    cp "$out/$name.png" "$out/$next"
    if [[ $file != "$next" ]]; then
        sed -i.bak "s|${link//./\\.}|](.github/assets/$next)](.github/assets/$next)|g" "$out/README.md"
        if [[ -f $assets/$file ]]; then
            retired+=("$file")
        fi
    fi
}

capture() {
    local file=$1 width=$2 height=$3
    shift 3
    # Start with default preferences, no inherited test hooks and the pointer over blank space.
    env -i HOME="$out/home" PATH=/usr/bin:/bin:/usr/sbin:/sbin \
        COOP_GUI_MD="$out/answer.md" COOP_GUI_REPLY="$out/reply.md" \
        COOP_GUI_TASKS="${steps:+$steps,}hover=2x2" COOP_GUI_DO="${action-}" \
        "$app" --demo --shot-after 1 --size "${width}x${height}" --shot "$out/$file" "$@"
    # A failed render can quit successfully. AppKit can also shrink the requested window.
    local size
    size=$(sips -g pixelWidth -g pixelHeight "$out/$file" | awk '/pixelWidth:|pixelHeight:/ {print $2}' | paste -sd x -)
    [[ $size == "$((2 * width))x$((2 * height))" ]] ||
        { echo "Missing or wrong-sized capture of $file ($size). Check the display size and scale." >&2; exit 1; }
}

shot overview 1600 980 --page overview
steps='open=Move search indexing,thread=waiting' shot tasks 1600 980 --page tasks --scope atlas-api
shot needs-you 1560 950 --page needs-you
shot fork 1440 900 --scope atlas-api --land fork:atlas-api/quota --tab summary
steps=all-agent,dock=419 shot branch 1440 900 --land branch:dispatch
action=loadout:presets-row shot loadout 1344 876 --page loadout
shot accounts 1344 876 --page accounts
steps=preview-running=atlas-api shot boxes 1600 964 --page boxes
shot network 1600 964 --page network

# Open the only pair first so the viewer stays on the link preview regardless of task order.
if [[ $out != "$assets" ]]; then
    mkdir -p "$out/done/01/screenshots/link-preview"
    echo 'Update the project page and its link preview' > "$out/done/01/title.txt"
    cp "$site/og-image.png" "$out/done/01/screenshots/link-preview/before.png"
    cp "$site/og-orchestrator.png" "$out/done/01/screenshots/link-preview/v1.png"
fi
steps="group=screens,screens=$out/done,key=down,key=enter" shot compare 1360 802 --page tasks

# The other pairs show the same native views before and after opening the agent or starting the server.
if [[ $out != "$assets" ]]; then
    mkdir -p "$out/done/01/screenshots/dev-server" "$out/done/02/screenshots/"{branch,task-board}
    echo 'Show agent conversations in the Mac walkthrough' > "$out/done/02/title.txt"
    capture done/01/screenshots/dev-server/before.png 1600 964 --page boxes
    capture done/02/screenshots/branch/before.png 1440 900 --land branch:dispatch
    capture done/02/screenshots/task-board/before.png 1600 980 --page tasks --scope atlas-api
    cp "$out/boxes.png" "$out/done/01/screenshots/dev-server/v1.png"
    cp "$out/branch.png" "$out/done/02/screenshots/branch/v1.png"
    cp "$out/tasks.png" "$out/done/02/screenshots/task-board/v1.png"
fi
steps="group=screens,screens=$out/done" shot screens 1456 848 --page tasks

manifest() {
    echo "# Desktop sources $before"
    (cd "$out" && shasum -a 256 "${files[@]}")
}

if [[ $out == "$assets" ]]; then
    manifest | diff -u "$assets/$record" - ||
        { echo "The gallery changed or its desktop sources moved on. Run make readme-shots on a Mac and review the images." >&2; exit 1; }
else
    [[ $(inputs) == "$before" ]] || { echo "Desktop sources changed during capture. Run again." >&2; exit 1; }
    cmp -s ../README.md "$out/original.md" || { echo "README changed during capture. Run again." >&2; exit 1; }
    for file in "${files[@]}"; do
        [[ ! -e $assets/$file && ! -L $assets/$file ]] && continue
        if [[ -L $assets/$file || ! -f $assets/$file ]] || ! cmp -s "$assets/$file" "$out/$file"; then
            echo "Refusing to overwrite $file" >&2
            exit 1
        fi
    done
    if ((${#retired[@]})); then
        for file in "${retired[@]}"; do
            actual=$(cd "$assets" && shasum -a 256 "$file")
            grep -Fxq "$actual" "$assets/$record" ||
                { echo "Refusing to remove a modified $file" >&2; exit 1; }
        done
    fi
    manifest > "$out/$record"
    for file in "${files[@]}"; do
        [[ -e $assets/$file ]] || cp -n "$out/$file" "$assets/"
    done
    cp "$out/$record" "$assets/"
    cp "$out/README.md" ../README.md
    if ((${#retired[@]})); then
        for file in "${retired[@]}"; do rm -f "$assets/$file"; done
    fi
fi
