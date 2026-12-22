# Releasing BearDrive Desktop (macOS)

Status: nothing here has been run for real. There is no Apple Developer
membership yet, no signing certificate, no notary key and no updater key.
`dist.sh` still makes the unsigned test builds. This file is the plan for
the first signed build.

## What Snow must create or decide

None of these can be done by an agent. Each one is a decision or an account.
Start them after you have tested the unsigned test build (step 1 in
docs/v2-release-checklist.md).

1. **Enroll in the Apple Developer Program as an organization**: legal entity
   "Runbear, Inc.", 99 USD a year. You need a D-U-N-S number for the company.
   Apple checks it, which can take one to two weeks.
2. **Create a "Developer ID Application" certificate** (Account Holder only):
   developer.apple.com → Certificates → "+" → Developer ID Application. Make
   the CSR in Keychain Access on a Mac you own, then export the certificate
   and its private key as a `.p12` file with a strong password.
3. **Create an App Store Connect API key for notarization**: App Store Connect
   → Users and Access → Integrations → Team Keys → "+", role "Developer".
   Download the `.p8` file (one time only). Note the Key ID and Issuer ID.
4. **Create the updater signing key** (only if auto-update ships):
   `npx tauri signer generate -w ~/.tauri/beardrive.key`. Keep the private
   key and its password in 1Password. The public key is not secret.
5. **Pick the update feed host**: a URL that serves `latest.json` over HTTPS.
   GitHub Releases works (`.../releases/latest/download/latest.json`), or a
   path on beardrive.ai.
6. **Store the secrets** in GitHub → repo Settings → Environments →
   `desktop-release` (add yourself as a required reviewer). Names are below.
   Keep the originals in 1Password.

## Secrets the CI workflow reads

All are optional. The workflow skips each step whose secrets are absent.

| Secret | What it is |
| --- | --- |
| `APPLE_CERTIFICATE` | the `.p12`, base64 (`base64 -i cert.p12`) |
| `APPLE_CERTIFICATE_PASSWORD` | the `.p12` password |
| `APPLE_SIGNING_IDENTITY` | `Developer ID Application: Runbear, Inc. (TEAMID)` |
| `APPLE_API_KEY` | the `.p8` file contents |
| `APPLE_API_KEY_ID` | the key's Key ID |
| `APPLE_API_ISSUER` | the Issuer ID |
| `TAURI_SIGNING_PRIVATE_KEY` | updater private key contents |
| `TAURI_SIGNING_PRIVATE_KEY_PASSWORD` | its password |
| `BEARDRIVE_UPDATER_PUBKEY` | updater public key (not secret; stored with the rest) |
| `BEARDRIVE_UPDATER_ENDPOINT` | feed URL for `latest.json` |

## How signing and notarization work with Tauri

Tauri 2 signs and notarizes inside `tauri build` when these environment
variables are set (no config file change is needed):

- **Signing**: `APPLE_CERTIFICATE` + `APPLE_CERTIFICATE_PASSWORD` import the
  `.p12` into a temporary keychain; `APPLE_SIGNING_IDENTITY` selects it. The
  same identity can also go in `tauri.conf.json` as
  `bundle.macOS.signingIdentity`, but env keeps the committed config
  identical for unsigned builds. Tauri signs the sidecar (`externalBin`)
  too, with the hardened runtime.
- **Notarization**: with `APPLE_API_KEY_PATH` (path to the `.p8`),
  `APPLE_API_KEY` (the Key ID) and `APPLE_API_ISSUER`, Tauri runs
  `xcrun notarytool submit --wait` and then `xcrun stapler staple` on the
  `.app`. Careful: for Tauri, `APPLE_API_KEY` is the Key ID, not the file.
  The workflow writes the secret to a file and maps the names.
- **DMG**: Tauri signs the DMG but does not notarize it. The workflow runs
  `notarytool submit --wait` + `stapler staple` on the DMG itself.
- **Entitlements**: none needed today (no sandbox, no camera, no network
  server beyond loopback). Add `bundle.macOS.entitlements` only if
  notarization asks for one.

Check a signed build by hand:

```sh
codesign --verify --deep --strict --verbose=2 BearDrive.app
spctl --assess --type execute --verbose BearDrive.app   # "source=Notarized Developer ID"
xcrun stapler validate BearDrive.app
```

Important: today's test users have folder-access grants (TCC) tied to the
unsigned build. The first signed build has a new identity, so macOS asks
again once. After that, grants stay across signed updates.

## Auto-update (off by default)

- The code is in `src-tauri/src/updater.rs`. It compiles only with
  `--features updater`. The default build has no updater code.
- A feature build must merge `src-tauri/tauri.updater.conf.json`. It holds
  the plugin's config block and turns on `createUpdaterArtifacts` (the
  `.app.tar.gz` and its `.sig`). Without it the app does not start.
- The feed URL and public key are read at BUILD time from
  `BEARDRIVE_UPDATER_ENDPOINT` and `BEARDRIVE_UPDATER_PUBKEY`. If either is
  empty, the app does not check for updates.
- At launch, the app checks once. If a newer version is there, it
  downloads it, checks its signature and replaces the `.app`. The new
  version starts at the next launch.
- The bundler signs the update with `TAURI_SIGNING_PRIVATE_KEY`. Without it,
  a feature build stops with "A public key has been found, but no private
  key".

```sh
cd desktop
BEARDRIVE_UPDATER_ENDPOINT=... BEARDRIVE_UPDATER_PUBKEY=... \
TAURI_SIGNING_PRIVATE_KEY=... TAURI_SIGNING_PRIVATE_KEY_PASSWORD=... \
npx tauri build --target universal-apple-darwin --bundles app,dmg \
  --features updater --config src-tauri/tauri.updater.conf.json
```

Publishing `latest.json` and the artifacts is a separate manual step. No
workflow publishes them.

## The CI skeleton

`.github/workflows/desktop-release.yml` runs only when started by hand
(`workflow_dispatch`). It builds the universal app, signs and notarizes when
the Apple secrets exist, builds the updater artifacts when the updater
secrets exist, and uploads everything as a workflow artifact (kept 14
days). It never creates a tag, a GitHub release, or an upload to a store.

## Not decided yet

- Version scheme: the app is `0.1.0` in `tauri.conf.json`. The CLI is
  `v0.23.x`. Decide whether the app follows the CLI version. The release
  workflow already stamps its `version` input into the bundle
  (`tauri build --config '{"version":…}'`). The updater needs that: it
  compares the feed's version with the app's own, so a build left at
  `0.1.0` would download and install the same release at every launch.
  A local `dist.sh` build still says `0.1.0`; never publish one to the
  update feed.
- Where the DMG lives for download (GitHub Releases or beardrive.ai).
