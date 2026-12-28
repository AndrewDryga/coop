# Releasing the desktop app

The app is released with the same version as `coop`.

## What a release publishes

The release workflow builds the app on every tagged release. Its `desktop` job runs
`make desktop-release` on a `macos-15` runner: it signs the app with the Developer ID, notarizes
and staples the app and the image, attests the image and adds `co-op-vX.Y.Z-macos-arm64.dmg`, its
`.sha256` and `appcast.xml` to the draft release. The `publish` job makes the draft public only
after the archives and the image are both there. A failed desktop build leaves the release a
draft.

Installed apps read `https://github.com/AndrewDryga/coop/releases/latest/download/appcast.xml`,
the feed of the newest public release. So an update is offered from the moment the release is
public, with no separate step.

Before a tag, run `make desktop-test` on a Mac with a display, and check that the `desktop`
workflow passed on `main`. The workflow runs the unit tests and builds the image on a hosted
runner. It does not run the window self-test, whose click and typing checks fail there.

Run `make readme-shots-check` before tagging. If the desktop has changed, [refresh the
README gallery](README.md#readme-screenshots) and review the captions against the new images.

## Checking a release on another Mac

Run this on a Mac that has never had the app or co:op's images, or in a new user account, and
record each result in the release's notes for yourself:

1. Download the image from the release page with a browser. Note the macOS version.
2. Run `gh attestation verify co-op-*-macos-arm64.dmg --repo AndrewDryga/coop`. It must pass.
3. Open the image, drag the app to Applications, open it. macOS must ask once whether to open a
   downloaded app, and show no other warning.
4. The welcome page appears. Press **Try a demo project**, look around, go back.
5. Press **Open a project** and choose a small project. Note what the page says about Git, the
   container runtime and the AI account, and whether each button leads where it says.
6. If the page offers **Add to the box**, press it. Press **Look at the files**, then write them.
7. The sandbox builds by itself. Time it from the first progress bar to the green mark on
   **Project sandbox**, and note the free disk space before and after.
8. Open the project, press **Suggest a first task** and start it. Time it from the press to the
   agent's commit.
9. Quit and reopen the app: it must open the project, not the welcome page.

## The signing keys

| Thing | In the workflow | On the maintainer's Mac |
| --- | --- | --- |
| Developer ID Application certificate, `CreditPilot LLC (MMWKJ4RYB7)`, expires 2028-01-12 | `MACOS_CERTIFICATE_P12` (base64) and `MACOS_CERTIFICATE_PASSWORD` | login keychain; `CODESIGN_IDENTITY` names it |
| App Store Connect API key `NZPTRU69FS`, for notarization | `NOTARY_KEY_P8`, `NOTARY_KEY_ID`, `NOTARY_ISSUER` | `~/.appstoreconnect/private_keys`, and the notarytool profile `coop-notary` (`NOTARY_PROFILE`) |
| Update signing key, public key `yZdmdoivBpvCsY/kCSS1crxw5Voe/km/kD82WeNOf7E=` | `SPARKLE_PRIVATE_KEY` | login keychain account `com.dryga.coop.gui` (`SPARKLE_ACCOUNT`) |

The workflow's copies are secrets of the GitHub environment `release`. Its deployment rule admits
only `v*` tags, so a workflow run on a branch cannot read them. To replace one:
`gh secret set <NAME> --env release`.

The update key is for life: an installed app accepts only updates signed with the key it was built
with. Losing it means every user downloads the next version by hand. Keep a copy outside the Mac.
When the certificate is renewed, export the new identity from Keychain Access as a `.p12` and
replace the two certificate secrets; installed apps keep updating, because updates are checked
against the update key.

## A signed build by hand

The same build runs on the maintainer's Mac, for a rehearsal or when the workflow cannot run:

```sh
make desktop-release VERSION=v17.0.0 \
  CODESIGN_IDENTITY="Developer ID Application: CreditPilot LLC (MMWKJ4RYB7)" \
  NOTARY_PROFILE=coop-notary \
  SPARKLE_PUBLIC_KEY=yZdmdoivBpvCsY/kCSS1crxw5Voe/km/kD82WeNOf7E= SPARKLE_ACCOUNT=com.dryga.coop.gui
```

It signs the app's own programs, the updater's helpers and its framework, then the app, each with
the hardened runtime and a timestamp; notarizes and staples the app and then the image; checks
the image with `spctl` as a download is checked; and writes the `.sha256` and `appcast.xml`
beside it. It stops at the first step that fails. An image built by hand has no attestation.

## Checking a release before it is announced

- On a Mac that never ran the app: download the image with a browser, open it, drag the app to
  Applications and start it. It must open with no warning beyond the first-download question.
- `spctl --assess --type execute -vv /Applications/co-op.app` says `accepted` and
  `source=Notarized Developer ID`.
- `/Applications/co-op.app/Contents/MacOS/coop-gui --check-bundle` lists the coop of this
  version, the history reader and `updater: Sparkle`. Confirm that **About co:op**
  and **Help → Copy Debug Info** match the packaged version and build.
- On a fresh profile, **Settings** enables automatic checks. Downloads and idle
  restarts start off. Check that a scheduled offer appears in the sidebar and
  a running agent or service holds an opted-in idle restart.
- With the previous release installed: **Check for Updates…** offers this version, and Install
  replaces the app and reopens it. Projects, accounts and running loops are as they were.

## A bad release

Mark the previous release as the latest: `gh release edit vX.Y.Z --latest`. The feed and the
download link then lead to it, and no installed app is offered the bad version any more. Then
release a fixed version with a higher number. Sparkle does not install an older version over a
newer one, so a fix is always a new release. A feed that cannot be reached changes nothing for
installed apps: they keep running and ask again the next day.

## Homebrew

After publication, the `cask` job updates the version and SHA-256 in
[`Casks/coop-app.rb`](https://github.com/ProtectorateHQ/homebrew-tap/blob/main/Casks/coop-app.rb)
from the tag and its published `co-op-vX.Y.Z-macos-arm64.dmg.sha256`. A separate Mac runs
`brew audit --cask --strict --online protectoratehq/tap/coop-app`. Only this command gets
the audit job’s read-only GitHub token. Homebrew uses it to check the release without
sharing the runner’s anonymous API quota. The CLI formula still needs a separate update.

Keep `HOMEBREW_TAP_TOKEN` in the tag-only `release` environment. Before it expires, create a
fine-grained GitHub token for **only** `ProtectorateHQ/homebrew-tap` with Contents read and
write, then run `gh secret set HOMEBREW_TAP_TOKEN --env release`.

If either job fails, the release is already public. Fix the cause and rerun the failed jobs.
An identical cask or a newer version stays untouched. A concurrent edit to the cask makes
the write fail so the next run can read the new file.
