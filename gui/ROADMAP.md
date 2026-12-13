# Desktop platform roadmap

The first desktop release is one disk image for macOS 13 or later on Apple silicon. This page
records what was decided for the other platforms and what each needs before it ships. Nothing here
is scheduled.

| Platform | Decision | Needs before it ships |
| --- | --- | --- |
| Intel Mac | Not built. The CLI already ships for Intel; the app waits for demand and for hardware to test on. | Build both architectures and join each program and the updater framework with `lipo` before signing, or ship a second image. Run the self-test and an update on an Intel Mac. Add the architecture to the feed's hardware requirements. |
| Linux | Next after macOS. | Turn on GPUI's Wayland and X11 features. Replace the Mac-only parts: the app bundle lookup in `live.rs`, `open -g -a` and `xcode-select` in `onboard.rs`, the Sparkle updater in `updater.rs`, and `package.sh`. Pick one package format to test first, a Debian package. Updates come from the package manager, not from the app. Run the self-test under Wayland and X11 in CI. |
| Windows | Not planned. | Coop itself does not build for Windows: its locks use `flock`. The app would run Coop inside WSL, which is a design of its own. |
| Managed runtime | Not built. The app asks for OrbStack or Docker Desktop and links to their downloads. | A runtime the app installs and updates means shipping and patching a virtual machine. Decide it only if the Docker step proves to be where first-time users stop; the setup page's runtime line is where to measure that. |

## What stays the same on every platform

- The app runs the `coop` it carries and never one from the PATH or the project.
- Setup goes through `coop init --plan`, `--apply` and `--check`. No platform gets its own setup logic.
- An update is installed only after the person agrees, because agents may be running.
- The project's files, accounts and settings stay where the CLI keeps them, so the app and a
  command-line `coop` of the same version can be used on one project.
