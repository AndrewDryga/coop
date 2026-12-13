# Releasing the desktop app

The app is released with the same version as `coop`. This page is the procedure and the list of
what has to exist before the first signed release. `make desktop-release` runs steps 2 to 5 and
stops at the first one that fails.

## What must exist first

| Thing | Where it comes from | How the build gets it |
| --- | --- | --- |
| Developer ID Application certificate | An Apple Developer Program membership | `CODESIGN_IDENTITY`, the identity's name in the keychain |
| Notarization credential | `xcrun notarytool store-credentials`, or an App Store Connect API key | `NOTARY_PROFILE`, or `NOTARY_KEY`, `NOTARY_KEY_ID` and `NOTARY_ISSUER` |
| Update signing key | `generate_keys` from the pinned Sparkle release, run once. It keeps the private key in the login keychain; export it to a file with `generate_keys -x` and store that file as a secret | `SPARKLE_PUBLIC_KEY` for every build, `SPARKLE_KEY_FILE` to sign the feed |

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
5. With `SPARKLE_KEY_FILE`, write `appcast.xml` for the image.
6. Upload `co-op-vX.Y.Z-macos-arm64.dmg` and its `.sha256` to the release.
7. Publish `appcast.xml` at `https://coop.dryga.com/appcast.xml` only after the image downloads
   from the release. Installed apps find the update within a day.

```sh
make desktop-release VERSION=v17.0.0 \
  CODESIGN_IDENTITY="Developer ID Application: Example (TEAMID)" \
  NOTARY_PROFILE=coop-notary \
  SPARKLE_PUBLIC_KEY=... SPARKLE_KEY_FILE=~/keys/coop-sparkle.key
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
