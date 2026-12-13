# Releasing the desktop app

The app is released with the same version as `coop`.

## What a release publishes today

The release workflow builds the app on every tagged release. Its `desktop` job runs
`make desktop-dmg` on a `macos-15` runner, attests the image and adds
`co-op-vX.Y.Z-macos-arm64.dmg` with its `.sha256` to the draft release. The `publish` job makes
the draft public only after the archives and the image are both there. A failed desktop build
leaves the release a draft.

That image is signed ad hoc: the Developer ID and the notary and update keys are only on the
maintainer's Mac, and the workflow has none of them. A person who downloads it has
to allow it once in System Settings (`docs/install.md` has the steps), and the app has no updater:
without `SPARKLE_PUBLIC_KEY` the build leaves Sparkle out. No Homebrew cask is published for an
unsigned image.

Before a tag, run `make desktop-test` on a Mac with a display, and check that the `desktop`
workflow passed on `main`. The workflow runs the unit tests and builds the image on a hosted
runner. It does not run the window self-test, whose click and typing checks fail there.

## Checking a release on another Mac

Run this on a Mac that has never had the app or Coop's images, or in a new user account, and
record each result in the release's notes for yourself:

1. Download the image from the release page with a browser. Note the macOS version.
2. Run `gh attestation verify co-op-*-macos-arm64.dmg --repo AndrewDryga/coop`. It must pass.
3. Open the image, drag the app to Applications, open it. macOS must stop it; follow the steps in
   `docs/install.md` for that macOS version and note whether they are exact.
4. The welcome page appears. Press **Try a demo project**, look around, go back.
5. Press **Open a project** and choose a small project. Note what the page says about Git, the
   container runtime and the AI account, and whether each button leads where it says.
6. If the page offers **Add to the box**, press it. Press **Look at the files**, then write them.
7. Press **Prepare the sandbox**. Time it from the press to the green mark, and note the free
   disk space before and after.
8. Start the suggested first task. Time it from the press to the agent's commit.
9. Quit and reopen the app: it must open the project, not the welcome page.

## The signed release

This is the procedure for a signed release and the list of what has to exist before it.
`make desktop-release` runs steps 2 to 5 and stops at the first one that fails. It ran in full on
the maintainer's Mac on 2026-12-13: Apple accepted the app and the image, and a notarized 16.3.0
updated itself to 16.3.1 from a local feed. For the release workflow to sign, its `desktop` job
changes from `make desktop-dmg` to `make desktop-release`, with the credentials below stored as
secrets.

## What must exist first

| Thing | Where it comes from | How the build gets it |
| --- | --- | --- |
| Developer ID Application certificate | An Apple Developer Program membership | `CODESIGN_IDENTITY`, the identity's name in the keychain |
| Notarization credential | `xcrun notarytool store-credentials`, or an App Store Connect API key | `NOTARY_PROFILE`, or `NOTARY_KEY`, `NOTARY_KEY_ID` and `NOTARY_ISSUER` |
| Update signing key | `generate_keys` from the pinned Sparkle release, run once. It keeps the private key in the login keychain; export it to a file with `generate_keys -x` to back it up or to store it as a secret | `SPARKLE_PUBLIC_KEY` for every build; `SPARKLE_ACCOUNT` (the keychain account) or `SPARKLE_KEY_FILE` to sign the feed |

The maintainer's Mac has all three: the identity `Developer ID Application: CreditPilot LLC
(MMWKJ4RYB7)`, the notary profile `coop-notary` and the update key in the keychain account
`com.dryga.coop.gui`, whose public key is `yZdmdoivBpvCsY/kCSS1crxw5Voe/km/kD82WeNOf7E=`.

The update key is for life: an installed app accepts only updates signed with the key it was built
with. Losing it means every user downloads the next version by hand. Keep a copy outside the Mac.

## Steps

1. Tag the release as usual, so `VERSION` is `vX.Y.Z`. The bundle's build number is the commit
   count, which grows with every release.
2. Build and sign: the app's own programs, the updater's two helpers and its framework, then the
   app, each with the hardened runtime and a timestamp.
3. Notarize and staple the app, so the copy in Applications opens on a Mac that is offline.
4. Build the disk image, sign it, notarize and staple it, and check it with `spctl` as a download
   is checked. Write its SHA-256 beside it.
5. With `SPARKLE_ACCOUNT` or `SPARKLE_KEY_FILE`, write `appcast.xml` for the image.
6. Upload `co-op-vX.Y.Z-macos-arm64.dmg` and its `.sha256` to the release.
7. Publish `appcast.xml` at `https://coop.dryga.com/appcast.xml` only after the image downloads
   from the release. Installed apps find the update within a day.

```sh
make desktop-release VERSION=v17.0.0 \
  CODESIGN_IDENTITY="Developer ID Application: CreditPilot LLC (MMWKJ4RYB7)" \
  NOTARY_PROFILE=coop-notary \
  SPARKLE_PUBLIC_KEY=yZdmdoivBpvCsY/kCSS1crxw5Voe/km/kD82WeNOf7E= SPARKLE_ACCOUNT=com.dryga.coop.gui
```

## Checking a release before it is announced

- On a Mac that never ran the app: download the image with a browser, open it, drag the app to
  Applications and start it. It must open with no warning beyond the first-download question.
- `spctl --assess --type execute -vv /Applications/co-op.app` says `accepted` and
  `source=Notarized Developer ID`.
- `/Applications/co-op.app/Contents/MacOS/coop-gui --check-bundle` lists the coop of this
  version, the history reader and `updater: Sparkle`.
- With the previous release installed: **Check for Updates…** offers this version, and Install
  replaces the app and reopens it. Projects, accounts and running loops are as they were.

## A bad release

Take `appcast.xml` back to the previous version's entry first: that stops new installs within a
day. Point the download link at the last good image. Then release a fixed version with a higher
number. Sparkle does not install an older version over a newer one, so a fix is always a new
release. A feed that cannot be reached changes nothing for installed apps: they keep running and
ask again the next day.

## Homebrew

A cask can follow the first signed release. It needs the image's address and SHA-256, and
`auto_updates true`, because the app updates itself. The draft is in the desktop distribution
task's `artifacts/`.
