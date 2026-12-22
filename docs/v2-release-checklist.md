# v2 release candidate: checklist and changelog draft

Branch `v2` against `main`. v2 is PRs #405 to #464 merged into `v2`
(#432 brought in main at v0.23.0). Nothing here is released, tagged or
published. Snow does those steps.

## Step 1: unsigned test build (Snow chose this on 2026-12-21)

- [x] Build the Mac app from `v2` with `desktop/dist.sh` (no target: build
      and zip only, no Taildrop, no upload, no tag). Built from `cf811786`
      on 2026-12-21.
- [ ] Snow tests the build on a second Mac (not the one that built it, so
      the first launch is what a real user sees). It is not signed, so
      Gatekeeper blocks it: open it once, then System Settings > Privacy &
      Security > "Open Anyway". If macOS says the app is damaged, run
      `xattr -dr com.apple.quarantine /Applications/BearDrive.app`.
      The first signed build will ask for folder access again.
- [ ] This zip is not the RC build. The RC gets its own build under
      "Test gates" below.
- [ ] Apple enrollment (desktop/RELEASING.md, "What Snow must create or
      decide", items 1 to 6) waits until Snow has tested this build.

## Before the RC

- [x] #461 (Mac editor rejoin follow-up) is merged or moved out of this
      release. Merged into `v2` on 2026-12-21.
- [x] #464 (legacy conflict-name dedupe on targeted cycles, HTML edit e2e
      checks the file on disk) is merged or moved out of this release.
      Merged into `v2` on 2026-12-21.
- [ ] Merge `main` into `v2` again if main has moved since v0.23.0.
- [ ] Decide the version: `v0.24.0-rc.1` for the CLI and hub. The Mac app is
      a separate decision (see desktop/RELEASING.md).
- [ ] Decide on Apple signing (see #463, which adds this file), after the
      unsigned test build in step 1.
- [ ] The release notes carry the mixed-version note below: while old and
      new clients share a project, one conflict can leave two copies.

## Test gates (all must pass on the RC commit)

- [ ] CI green on Linux and macOS (`ci.yml`: build, vet, `go test ./...`,
      the Postgres metadata job).
- [ ] `go test ./...` locally (about 8 minutes).
- [ ] `cd internal/webapp/frontend && npm ci && npm run e2e` (Playwright,
      about 2 minutes; ports 8993 to 8996 must be free).
- [ ] `internal/webapp/frontend/check-dist.sh`: the committed `static/`
      matches `frontend/src`. Do not run it while a `go build` or `go test`
      runs: it empties `static/` while it rebuilds.
- [ ] Mac app: `cd desktop/src-tauri && cargo test`, then `desktop/dist.sh`
      and the manual checklist in the `mac-app` skill on a second Mac.
- [ ] Two-device smoke test against a staging hub: edit, offline edit,
      conflict, large delete hold, `bdrive open`, `bdrive free`.

## Compatibility notes (for the release notes)

- **Mixed versions can make two conflict copies.** v2 keeps the file ending
  last in a conflict copy's name (`plan.bdrive-conflict-<who>-<utc>.md`
  instead of `plan.md.bdrive-conflict-<who>-<utc>`). When an old and a new client save the same conflict,
  each makes its own copy, so the user sees two copies of one conflict.
  Nothing is lost. Ask teams to update all devices.
- **v0.17.x daemons are no longer migrated.** The automatic migration of
  old per-volume daemons was retired after its 2026-12-15 sunset (#421, from
  main). Anyone still on v0.17.x must run `bdrive stop` with that version
  before upgrading, then `bdrive resume` after.
- **Large deletes wait for confirmation.** A scan that would delete more
  than 20 files now holds them until `bdrive sync --confirm-deletes`
  (`bdrive status` shows `held: N delete(s)`). Scripts that delete many
  files on purpose need the flag. The hub MCP `delete` tool needs
  `confirm: true` for the same case.
- **On-demand files.** New folders connected in the Mac app start "on hub":
  files download when opened. Older clients in the same project are not
  affected.
- **The Mac app sidecar needs a per-launch token.** Anything that called the
  sidecar on `127.0.0.1:8990` directly now gets 401.
- **MCP write tools take paths literally.** A path that used to be guessed
  now gets a "did you mean" hint instead.

## Known gaps (open after review, not blockers)

- Mac app: `setPins` reads and writes the config without a lock, so two
  quick Keep clicks can lose a pin. The folder "un-keep" 409 path has no test.
- Mac app: the content policy allows `https:` to other TLS ports on
  127.0.0.1.
- `bdrive free`: a write in the same mtime tick right before free can be
  missed (window narrowed, not closed).
- Pins: a pin deleted in an earlier targeted cycle is not checked again.
- MCP: writing `docs/README.md` in a project named "docs" with no `docs/`
  folder is refused with no override (a change from before v2).
- `TestCollabClosePropagatesContextToRoomStorage` flakes under `-race`.

## Changelog draft

### Files on demand
- `bdrive open` downloads one file when you need it; pins keep files on disk
  and follow renames (#436, #438, #444, #446, #448).
- `bdrive free` takes clean synced files off disk, safely (#449, #450).
- Files too large to sync are shown as such, not skipped silently (#444).

### Safer sync
- Large deletes are held until you confirm, counted across scans and across
  MCP calls (#406, #412, #415, #417, #434).
- Concurrent edits to different CSV rows merge by key (#408).
- Conflict copies keep their file ending (#462, #464).

### Agents and MCP
- MCP works like a file system: move is a rename, one path style, comments,
  read-only connections (#410, #435, #437, #439, #440, #442, #445).
- Local MCP write tools take paths literally, with clearer hints
  (#452, #454, #455).
- `bdrive bug` and the MCP `report_bug` tool file an agent bug report (#409).

### Mac app
- Open, Reveal in Finder, and an "on hub" badge on files (#441, #443).
- Edit files in the app, together with teammates in the live room, and keep
  working offline (#447, #456, #459, #461).
- Comments in the app (#451, #453).
- Keep on this Mac and Free up space buttons (#460).
- New folders start "on hub" in the connect flow (#458).
- The helper process accepts only requests with this launch's secret
  (#457).
- Invite a teammate from Home (#411, #413, #416).

### Web
- Invite a teammate and connect an agent from project Home (#405, #407).

### Under the hood
- Release prep: signing steps, the updater behind a build flag, a manual
  release workflow, this checklist (#463).
- Test stability fixes (#414); design doc for v2 (#433); main v0.23.0
  merged in (#432).
