# Install

co:op runs on macOS and Linux, on amd64 or arm64 machines. You need Git and a container runtime. The installer
downloads one static binary:

```bash copy-install
curl -fsSL https://coop.dryga.com/install.sh | sh
```

The script puts `coop` in `~/.local/bin`. It needs `curl` or `wget`, `tar`, and `sha256sum` or
`shasum`. Without `curl`, as on Alpine, start it with
`wget -qO- https://coop.dryga.com/install.sh | sh`.

If the script finds Docker or Apple Container, it also builds the box image and runs `coop doctor` to
test the box. If you install the runtime later, run those two steps yourself:

```bash copy
coop build --egress open && coop doctor
```

To change what the script does, set these variables before `sh`:

```bash
curl -fsSL https://coop.dryga.com/install.sh | COOP_NO_BUILD=1 sh
```

| Variable | What it does |
| --- | --- |
| `COOP_VERSION` | Install this release tag, such as `vX.Y.Z`, instead of the latest one. The `v` is optional. |
| `COOP_BIN_DIR` | Install into this folder instead of `~/.local/bin`. |
| `COOP_NO_BUILD=1` | Skip building the box image. |

## Homebrew

On macOS or Linux, Homebrew installs the same binary with its man page and its Bash and Zsh
completions:

```bash copy
brew install protectoratehq/tap/coop
```

If Homebrew refuses the tap as untrusted, run `brew trust protectoratehq/tap` first. Then build the
box image and test it, as above. `brew upgrade coop` updates this `coop`. `coop update` leaves it
as it is and rebuilds only the box image.

Zsh loads this completion on the first Tab after `coop`. With `setopt correct_all`, add
`alias coop='nocorrect coop'` to `~/.zshrc`, so that before then Zsh does not offer to correct the
`claude` in `coop claude` to `.claude`.

## Container runtimes

On Apple silicon with macOS 26 or later, you can run agents with
[Apple Container](https://github.com/apple/container) alone. Use a 1.x release from 1.7.1
onwards. Install the CLI and kernel following Apple's instructions. From a project, run

```bash
container system start
export COOP_RUNTIME=container
coop net setup
coop doctor
coop codex
```

The first setup builds co:op's Linux kernel and image, then checks filtered HTTPS access. Sign in to your
agent as usual. Each run gets a private VM. The Mac keeps the credentials and handles task
requests. Concurrent boxes share a project cache, except the downloads of some tools, such as Cargo and Go, which
[one box at a time uses](box.md#the-projects-cache-volume). Each checkout has its own
private folders. Apple stores both under `apple-cache` in co:op's local state folder.
See [Apple networking](networking.md#apple-container) for the supported rules.

Docker works on both macOS and Linux. If both engines are present, co:op prefers a running
Docker daemon. Set `COOP_RUNTIME=container` to select Apple explicitly. co:op reads the project's
Compose file directly on Apple Container. Run `coop up` to start the project's services.

In the desktop app, choose **Settings → Apple Container → Restart to apply**.
If co:op cannot find the CLI, choose **Get Apple Container**, install it and select it again.
If the service is stopped, open **Boxes → Start Apple Container**. **Default** follows
your co:op configuration, including `COOP_RUNTIME` in `~/.config/coop/coop.conf`.

On a Linux host with SELinux, such as Fedora or RHEL, co:op starts its containers with SELinux
labels turned off (`label=disable`), so a box can read your project without relabeling your files.
Capabilities, seccomp, the box's user, mounts and filesystem protection still confine it, but
SELinux no longer separates boxes from the host or from each other. A Compose service you start
yourself keeps your compose file's own settings.

## Build from source

```bash copy
git clone https://github.com/AndrewDryga/coop && \
  cd coop && make install
```

`make install` needs Go and puts `coop` in `~/.local/bin`, like the installer. Then build the box
image and test it, as above.

## Desktop app for macOS

The desktop app shows what every agent is doing, sets a project up from a window and carries its
own `coop`, so it needs no command-line install. It runs on macOS 13 or later on Apple silicon and
uses either Docker or Apple Container on a supported Mac.

Download `co-op-<version>-macos-arm64.dmg` from the
[latest release](https://github.com/AndrewDryga/coop/releases/latest), open it and drag the app
to Applications.

The app is signed and notarized by Apple, so it opens like any other downloaded app: macOS asks
once whether to open it. The first window lets you open a project folder, create a new project,
clone a repo from a URL or try a demo project. **Install Command-Line Tool** in the app menu
links the app's `coop` for use in a terminal.

With [Homebrew](#homebrew), this installs the same app and links its `coop`:

```bash copy
brew install --cask protectoratehq/tap/coop-app
```

Install either `coop-app` or the `coop` formula. Both link `coop` into Homebrew's `bin`, and
whichever you install second cannot.

To check that the image was built by this repository's release workflow:

```bash copy
gh attestation verify co-op-*-macos-arm64.dmg --repo AndrewDryga/coop
```

By default, the app checks for a new version at launch and every four hours.
**Check for Updates…** in the app menu checks now. In **Settings → General**, turn on
**Download updates** to install them when you quit. With **Install when idle** on too,
the app can restart after a minute in the background with no agents, services or queued work.

To build it from source instead:

```bash copy
git clone https://github.com/AndrewDryga/coop && \
  cd coop && make desktop-dmg
```

The build needs Go, the Rust version in `gui/rust-toolchain.toml` and the Xcode Command Line Tools. It writes the disk
image to `gui/target/dist/`.

## Update

`coop update` installs the newest release, then rebuilds the box image for this project's network
mode. Add at most one of these options:

| Option | What it does |
| --- | --- |
| `--check` | Reports available updates and local build records, and changes nothing. |
| `--self-only` | Updates only the binary. Needs no container runtime. |
| `--box-only` | Prepares only this project's box image. |

A `coop` that Homebrew or the desktop app installed is left as it is: run `brew upgrade coop`, or
update the app.

Once a day, co:op checks for a newer release and tells you in the terminal when there is one, except
for a `coop` from Homebrew or the desktop app. Set `COOP_NO_UPDATE_CHECK=1` to turn that check off.
[Upgrading](../MIGRATING.md) lists what to change when a new version needs it.

`coop update` and `install.sh` check a release the same way, described in
[Verifying a download](#verifying-a-download). Without cosign, the signature is not checked.

## Verifying a download

`install.sh` comes from the `main` branch, served by GitHub Pages at coop.dryga.com. You can also
fetch it from `https://raw.githubusercontent.com/AndrewDryga/coop/main/install.sh`.

The script checks the archive against the release's `checksums.txt` with `sha256sum` or `shasum`,
and stops if the file or the tool is missing. If [cosign](https://github.com/sigstore/cosign) is
installed, it also verifies the release signature, which proves `checksums.txt` came from the
release workflow for that tag, and stops if the signature is missing or does not match.

`curl` refuses a redirect to plain HTTP. `wget` cannot refuse one, so on a system without `curl`,
install cosign first to be sure of the files. The script stops if `wget` does not check HTTPS
certificates, as in some BusyBox builds.

To verify a release yourself before you run anything, download the release files. Set `VER` to a
tag from the [releases page](https://github.com/AndrewDryga/coop/releases). The Mac example is for
Apple silicon and the Linux one for Intel or AMD. Switch `arm64` and `amd64` to match your machine:

```bash macos
VER=vX.Y.Z
ASSET="coop_${VER#v}_darwin_arm64.tar.gz"
repo=https://github.com/AndrewDryga/coop
base="$repo/releases/download/$VER"
curl -fsSLO "$base/$ASSET"
curl -fsSLO "$base/checksums.txt"
curl -fsSLO "$base/checksums.txt.bundle"

# 1. the release workflow signed checksums.txt (keyless Sigstore):
cosign verify-blob checksums.txt \
  --bundle checksums.txt.bundle \
  --certificate-identity \
    "$repo/.github/workflows/release.yml@refs/tags/$VER" \
  --certificate-oidc-issuer \
    https://token.actions.githubusercontent.com

# 2. the archive matches the now-trusted checksum:
awk -v f="$ASSET" '$2==f{print $1"  "f}' checksums.txt \
  | shasum -a 256 -c -
```

```bash linux
VER=vX.Y.Z
ASSET="coop_${VER#v}_linux_amd64.tar.gz"
repo=https://github.com/AndrewDryga/coop
base="$repo/releases/download/$VER"
curl -fsSLO "$base/$ASSET"
curl -fsSLO "$base/checksums.txt"
curl -fsSLO "$base/checksums.txt.bundle"

# 1. the release workflow signed checksums.txt (keyless Sigstore):
cosign verify-blob checksums.txt \
  --bundle checksums.txt.bundle \
  --certificate-identity \
    "$repo/.github/workflows/release.yml@refs/tags/$VER" \
  --certificate-oidc-issuer \
    https://token.actions.githubusercontent.com

# 2. the archive matches the now-trusted checksum:
awk -v f="$ASSET" '$2==f{print $1"  "f}' checksums.txt \
  | sha256sum -c -
```

## Uninstall

Quit editor sessions, loops and other `coop` commands first. Then, in each project:

```bash
coop fork ls   # forks to merge or save first
coop down      # stop its services, if any
```

Add `--delete-volumes` to `coop down` to also delete their data, such as a database.

Fork folders are in `<project>-forks/`, in the same parent folder as the project.

If you used Docker, remove co:op's containers, images and volumes. The volumes hold caches and service
data `coop down` kept, in volumes named `coop-<project>-<id>_<name>`. Each `ls` shows what the next
command removes, so check it first:

```bash
docker ps -a --filter label=coop
docker rm -f $(docker ps -aq --filter label=coop)

docker image ls --filter reference='coop-*'
docker image rm $(docker image ls --filter reference='coop-*' \
  --format '{{.Repository}}:{{.Tag}}')

docker volume ls --filter name=^coop-
docker volume rm $(docker volume ls -q --filter name=^coop-)
```

Removing an image by its tag keeps the image if another tag still uses it.

If you used Apple Container, back up any files you need from `apple-cache` first.
The next step deletes that folder along with run history, network approvals and editor sessions.

Remove the binary and this machine's records.
Use your `COOP_BIN_DIR` if you installed elsewhere, or `command -v coop` to find the binary. With
Homebrew, run `brew uninstall coop` or `brew uninstall --cask coop-app` in place of the first line.

```bash
rm -f ~/.local/bin/coop
rm -rf ~/.local/state/coop \
  "${XDG_STATE_HOME:-$HOME/.local/state}/coop"
```

In each project you approved, you can delete the hidden approval file. Without the records above it
grants nothing, and a later install asks you to approve the project again and replaces it:

```bash
rm -f .coop-network-approval
```

The last step deletes your settings and every account you signed in to with `coop login`, along
with the API keys in `agents/env`, your presets and MCP servers. If the folder syncs through
Dropbox or another service, it disappears from your other machines too. Copy anything you want to
keep, then:

```bash
rm -rf "${COOP_HOME:-${XDG_CONFIG_HOME:-$HOME/.config}/coop}"
```

Your projects keep their `.agent/` folder and the instruction files `coop init` added, which are
yours to keep or delete. Also remove any `coop completion` line from your shell startup file and
any editor setting that runs `coop acp`.
