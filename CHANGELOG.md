# Changelog

Notable changes per release. Format loosely follows
[Keep a Changelog](https://keepachangelog.com/); BearDrive is pre-1.0, so
minor versions may ship breaking changes (see [SemVer §4](https://semver.org/#spec-item-4)).
## Unreleased

- **Comments over MCP:** the hub MCP and local `bdrive mcp` gain `comments` (list threads, optionally under a path, by status) and `comment` (leave, reply to or resolve one). They use the viewer's comment routes, so view access is enough and a read-only MCP connection can comment. A comment on a path a folder rule hides is "no such file", and the comment list API now answers 404 for a hidden `path`/`prefix` instead of an empty list. Offline, the local tools say comments need the hub.
- **Large-delete hold:** when more than 20 files go missing within 10 minutes (an agent's `rm -rf`, say, in one scan or spread over several), the daemon journals none of the scan that crosses the limit; `--confirm-deletes` starts a fresh window. The agent hook tells the agent when deletes are held. `bdrive status` shows the held count; `bdrive sync --confirm-deletes` syncs them, and putting all the files back clears the hold. While anything is held, further deletes are held too. A folder rename is not held. Tune per device with `delete_limit` in `.bdrive/config.json` (negative turns it off). The hub's MCP `delete` tool refuses more than 20 deletes within 10 minutes per connection, in one call or several, unless it is called with `confirm: true`.
- **MCP `move` is a rename.** The hub's MCP `move` journals `put(to)` with the source's blob plus `delete(from)` in one write (new `POST /api/p/<id>/move`): no bytes copied, no 64 MiB cap, and it no longer counts toward the 20-deletes-in-10-minutes limit, so a batch of moves cannot leave duplicates behind. Moving into or out of a read-only folder is refused. `bdrive mcp` (local) gains `move` too.
- The local store upgrades SQLite to schema 4 (one `sync_state.deletes_json` column, so `bdrive status` can read the held count without a cycle). Older clients still open it; a v0.23.0 client writing sync state clears the held count, which the next scan restores.

## v0.23.0 — 2026-12-18

- Opening a document on a second hub during a save no longer repeats an edit. Each version retains its own editing history, even when two documents have identical contents. Previously saved duplicates remain in the file. [#425](https://github.com/runbear-io/beardrive/pull/425)
- The hub adds two SQL tables on startup. Back up SQL and object storage together. For automatic cleanup of abandoned history uploads, allow deletion under each project's `ydoc/state/` prefix.
- For a rolling upgrade, enable `collab.legacy_history` on new hubs until old writers drain and the rollback window closes. Mirrored saves require histories of at most 8 MiB. Drain old hubs before upgrading if you expect larger histories. [Upgrade and recovery instructions](web/docs/src/content/docs/reference/hub-config.md#upgrading-hubs-with-live-editing)
- `collab.history_read_limit` controls how much encoded history the hub can load when reopening a document. The default is 64 MiB.

## v0.22.0 — 2026-12-18

**If you still use v0.17.x, run `bdrive stop` in each project with the old binary before upgrading. Run `bdrive resume` afterward.** The supervisor no longer takes over those per-project daemons automatically. `bdrive daemon run` now rejects a folder argument. A PID file alone cannot authorize stopping a process.

The first command that opens a project's local store upgrades SQLite to schema 3 and holds the write lock during the upgrade. This can take longer on large projects. The v0.21.0 client can still open the database, but rolling back brings back the merge issue described below. No hub upgrade is required.

- After a failed upload, BearDrive keeps the history needed to merge later edits from teammates. Cleanup can reclaim that history once the local edit reaches the hub. [#423](https://github.com/runbear-io/beardrive/pull/423)
- Routine sync checks changed paths and pending edits. A restart, interrupted cycle or policy change triggers a full comparison. [#421](https://github.com/runbear-io/beardrive/pull/421)
- When a local blob is missing, BearDrive checks active worktrees for a verified copy. Large cleanup passes read matching files in path order. [#423](https://github.com/runbear-io/beardrive/pull/423)

## v0.21.0 — 2026-12-18

- The CLI migrated local journals and mount state to SQLite and can reuse verified files from active worktrees. [#419](https://github.com/runbear-io/beardrive/pull/419)
- The MCP service added read-only connections and a `bdrive.projects.read` scope. [#418](https://github.com/runbear-io/beardrive/pull/418)
- **Cloud SQL connector with IAM database authentication (opt-in):** a `postgres` database block can add `cloudsql: { instance, iam_authn, ip_type }` to reach Cloud SQL through the official Go connector, with no Cloud SQL Auth Proxy and, with `iam_authn`, no database password. Every Postgres pool the hub opens honors it. Configs without the block connect exactly as before. See [docs/self-hosting.md](docs/self-hosting.md#cloud-sql-without-the-auth-proxy).
- Building from source now needs Go 1.26 or later (the connector's minimum).

## v0.20.1 — 2026-12-04

**Upgrade every hub process that shares a Postgres database and object storage root together; avoid rolling back to `v0.20.0`.** `v0.18.x`–`v0.20.0` clients keep syncing cleanly over the wire, and updating `bdrive` devices is recommended for `409` push-conflict backoff and cached `/scope` reads. Do not run `v0.20.0` and `v0.20.1` hub processes side by side:
- **Co-editing heads move to SQL (`ydoc_heads`):** `v0.20.1` hubs fall back lazily to legacy object-storage `ydoc/head/<path>` objects on read, but write only to `ydoc_heads`. A `v0.20.0` process misses updates written on `v0.20.1` and falls back to older heads or `ydoc/<sha>` history.
- **Negative `epoch` tombstones (`data_projects`):** dropped projects now write negative `epoch` tombstones that `v0.20.0` hubs do not filter (`epoch >= 0`), risking stale writes if mixed or rolled back.
- **SQL background leases (`op_leases`):** `RunDirtyDataPass`, `ArchiveBatch`, and `ReconcileDataDirtyLeased` coordinate through `op_leases` instead of Postgres advisory locks, so mixed `v0.20.0` / `v0.20.1` hubs do not mutually exclude each other.
- **Comment catch-up (`project_seq.comment_rev`):** `v0.20.0` pods do not advance `comment_rev`, so mixed-fleet SSE `?cursor=1` reconnects can miss comments written by `v0.20.0` pods.

**Operational notes:**
- **One-time Postgres migration lock:** the first `v0.20.1` startup runs a one-time transaction adding `project_seq.max_lamport`, installing trigger `trg_jops_max_lamport` on `journal_ops`, and backfilling existing rows (`ACCESS EXCLUSIVE` on `project_seq`, `SHARE ROW EXCLUSIVE` on `journal_ops`). Subsequent restarts are lock-free, and new partial indexes (`idx_pfiles_live_fold`, `idx_pfiles_live_empty`) build `CONCURRENTLY`.
- **Object storage lifecycle on `hub-cache/`:** self-hosted hubs serving large (`>= 8 MiB`) legacy journals now write derived `.jsonl.gz` caches under bucket-root `hub-cache/<project>/journal/...`; add a bucket lifecycle expiration rule targeting `hub-cache/`.
- **2 MiB Markdown render limit:** `GET /api/p/<id>/render` (live and `?sha=`) returns HTTP `413` JSON for `.md` files over 2 MiB, and `/s/<token>` share pages show a `?download=1` link instead of buffering unbounded files; raw `/file` and `/blob` downloads remain uncapped.

- **Hub SQL performance and lock-convoy elimination.** Fixes the S2 receipt `503` loop on `/file`/`/render`/`/download` via linearizable primary SQL lookups, replaces hotpath full-snapshot reloads with synchronous incremental `DataIndex` updates, adds `op_leases` coordination and `project_seq.max_lamport` trigger + partial `CONCURRENTLY` indexes (`idx_pfiles_live_fold`, `idx_pfiles_live_empty`), batches comment follow queries, and eliminates MetaStore/SSE DB storms. (#378, #379, #381, #382, #383, #384, #385, #386)
- **Storage round-trips, Redis collab RPC, and derived `hub-cache/` prefix.** Cuts cold reads with 1-GET `GetVersioned`/`VersionedPutter`, moves co-editing heads into SQL `ydoc_heads`, adds optional `bdrive:collab:flush:` Redis RPC, `?render=1` inline edit responses, and `?text=1` inline restore responses, caches large legacy journal exports under bucket-root `hub-cache/<project>/journal/` capped at 100 MiB JSONL boundaries, and honors link-local proxy hops (`169.254.0.0/16`, `fe80::/10`) plus `CLIAuth.UseClientIP`. (#378, #382, #383, #386, #390)
- **SSE reconnect catch-up, stream eviction, and client `409` backoff.** Adds `Last-Event-ID` / `?last_event_id=` / `?cursor=1` step-by-step SSE catch-up, evicts oldest streams past `16` per actor per project, sets `streamMaxAge` to `45m ± 5m` with `ETag`/`304` on `/blob` and `/render?sha=`, aborts gzip trailers cleanly on mid-stream errors, caches daemon `/scope` while SSE is open, and keeps daemons pulling with `Retry-After` push backoff (and non-zero `bdrive sync` exit) on `409 Conflict`. (#385, #386)
- **Render cap, frontend polish, and maintenance.** Caps Markdown rendering at 2 MiB (`413` JSON on `/render` and `/render?sha=`, with accurate blob size reporting on historical `?sha=`), fixes dark-mode print ink CSS cascades, and resolves daemon test kqueue/pidfile timing flakes. (#380, #385, #389, #391)

## v0.20.0 — 2026-12-02

**Update both clients and self-hosted hubs** for paginated SQL-backed sync,
faster web edit saves, and reduced hub egress. Existing `v0.18.x` and `v0.19.0`
clients continue to sync against updated hubs through the SQL compatibility layer;
older clients without folder-permission support receive `426 Upgrade Required`.

- **SQL-authoritative op log and cold-read elimination on the hub.** Replaces
  per-process journal tail caches, fold checkpoints, and history index files with
  indexed SQL tables (`journal_ops`, `journal_dev_heads`, live file state, and
  history), removing full-journal scans on cold opens and archival write amplification. (#376)
- **Paginated `/sync/pull`, `/sync/push`, and `/sync/file` sync protocol.**
  Updated `bdrive` clients pull incremental op pages and file state directly from
  SQL instead of downloading full device journals from object storage, while
  preserving folder-permission scope consistency across multi-page pulls and exports. (#376)
- **Web editor and live collab performance.** Cuts snapshot idle latency to
  750ms, avoids redundant post-save `/file` and `/history` fetches when delta frames
  carry the committed SHA, adds conditional `304 Not Modified` `/render` responses,
  and applies text checkpoints as item-anchored CRDT deltas. (#376)
- **Client version headers.** CLI, daemon, and login HTTP requests now send
  `X-Bdrive-Version` and `User-Agent: beardrive/<version>`. (#376)

## v0.19.0 — 2026-11-26

**Update your devices** for lazy mode, the local `bdrive mcp` server and
`bdrive gc`; running daemons switch over the first time the updated `bdrive`
runs. **Update self-hosted hubs** too: `bdrive grep` searches files that are
not on disk through the hub's new `POST /api/p/<id>/grep`, and against an older hub
it says on stderr that those files were not searched. Lazy mode is **opt-in and off by
default**; a device that never turns it on syncs exactly as before. Client
wire, journal and storage formats are unchanged.

- **Lazy mode: large files stay on the hub until something reads them.** Turn it on with `bdrive lazy on`, or join a new device with `bdrive init --lazy`. Files over 64 KiB outside pinned folders are no longer downloaded; files already on disk stay and keep syncing as before. On a team-shaped sample tree a new device needs 90% less disk (636.7 MB → 64.5 MB). Settings (`enabled`, `threshold`, `cache_max`, `pinned`) are per device, in the `lazy` block of `.bdrive/config.json`. When lazy mode is on, the agent hook's turn context says how many files stay on the hub and how to read them. Known gap: lazy mode never removes files already on disk, so it saves most on a device that joins with `init --lazy`. (#373)
- **A file that is not on disk is never treated as a delete.** A lazy file never enters the mount's state cache, and the scan only writes a delete for a cached path that went missing, so a lazy file can't be deleted by a scan, a file-watcher event, a daemon restart or `gc`. Conflict copies and reverted files under read-only folders are always written to disk. The read cache (`cache_max`) evicts least-recently-read content only when every mount of the volume is lazy, and never evicts anything on disk, anything pinned, or anything not yet pushed. (#373)
- **`bdrive pin` / `bdrive unpin`** choose folders that always download in full; pinning a folder (or turning lazy mode off) downloads what it holds. (#373)
- **`bdrive cat`, `bdrive ls` and `bdrive grep` read through the cache.** They read the working folder first, then the local content cache, then the hub, so agents can read a file that isn't on disk without downloading the whole project. `bdrive grep` searches local files, then cached content, then the hub, and says on stderr what it searched on the hub and what it could not. (#373)
- **`bdrive mcp` is a local stdio MCP server for one project.** It has the same tool names as the hub's MCP (list, read, glob, grep, write, edit, delete, history, restore) and reads disk, then cache, then hub. Writes go to the working folder after a sha compare-and-swap, and are refused when the file would never sync (ignored, read-only or denied). Before an edit of a lazy file it fetches the hub's version, so a concurrent edit on another device merges instead of making a conflict copy. (#373)
- **`bdrive gc` frees local copies of old versions.** It reports how much disk old versions take on this device, and `--apply` removes them. The hub keeps every version, so `bdrive restore` still works. It never removes current content, anything not yet pushed, or anything newer than `--older-than` (default and minimum 10m). (#371)
- **Connecting an MCP client no longer fails with `invalid_grant` "grant has been revoked"** on a hub running more than one process. (#372)
- **Agent sessions started above a synced folder (such as `$HOME`) no longer time out the turn-start hook.** Mounts below the session folder are left to their daemons instead of being synced on every prompt. (#361)
- **Symlinks sync like regular files** through conflicts, read-only folders, `bdrive status` and `bdrive restore`, and `grep`/`stale`/`.bdriveignore` reads no longer follow symlinks or block on FIFOs. (#360)
- **Web editor:** the styled editor opens instantly with dark mode and HTML/CSS highlighting, JSON/CSV/code editors no longer crash on exit, saved files and restores read back across hub processes, Korean NFC/NFD filenames and `#heading` links resolve, and conflict copies can be resolved from the web UI. (#356)
- **Eliminate per-request full-project journal op copies on the hub.** Hub tree folds, upload/restore/undo-run checks, history indexing and emptied checks, folder-visibility lookups, and data-index delete scans now read borrowed cached journal slices by index instead of copying every `journal.Op` per request, fixing container OOM kills on large projects; storage, journal, and checkpoint formats are unchanged. (#366)
- **Hub reads only appended journal tails instead of re-downloading whole journals.** `gcsBackend` and `s3Backend` now implement `VersionedMetaBackend` (forwarded through `remote.Prefixed`) and `localBackend` implements `VersionedRangeGetter`, storing bounded `bdrive-append-chain` prefix-proof metadata atomically on `PutIfWithMeta` and serving generation- or ETag-pinned range GETs on reads. Warm `fetchJournal` and `filteredJournal` verify the prior prefix and fetch only the appended tail while advancing cached SHA-256 midstate, and incremental fold checkpoints and `historyIndex` verify grown or new journals via `bdrive-append-chain`/`jverCache` and the `prevSize-1` newline proof byte, falling back to streaming `journal.ParseReader` / `filterJournalReader` when unverified. (#367)

## v0.18.10 — 2026-11-11

**Update your devices and self-hosted hubs** for the co-editing and merge
fixes; running daemons switch over the first time the updated `bdrive` runs.
Client wire and local volume on-disk formats remain backward-compatible, and
v0.18.10 hubs read the bare-sha `ydoc/head/<path>` records older hubs wrote.
**Upgrade every hub process that shares a storage root together:** v0.18.10
hubs write `ydoc/head/<path>` as JSON (`{sha, win}`), which a v0.18.9 or
earlier hub process cannot read. During a mixed-version rollout or a rollback,
that older process skips the newest stored room state and falls back to the
per-blob CRDT history (`ydoc/<sha>`) or, when none matches, to fresh file
bytes, so do not run v0.18.9 and v0.18.10 side by side on one storage root.

- **Co-editing rooms seed from the newest stored state across hub processes.** `ydoc/head/<path>` now stores `{sha, win}`, where `win` is the `winKey` of the journal op that produced the stored room state. A head write with an older `win` is refused, so an older fold in any process can no longer move the head backwards, and a room whose file no longer matches the head seeds from the file. `knows()` merges the other state into a scratch copy and checks whether anything changed, so stored histories that contain deletions compare correctly. Empty rooms stay loaded for 2 minutes (`collabRoomIdleTimeout`), and the Redis relay keeps 30 minutes of updates (`StreamRetention`, up from ygo's 60-second default); a failed snapshot republishes the room's full state into that window and retries.
- **Outside writes merge into live rooms without losing concurrent typing.** `moveDocLive` computes the change on a private copy of one atomic room snapshot and applies only the resulting CRDT item delta, so keystrokes that arrive during the merge stay in place instead of shifting by stale character offsets.
- **`POST /api/p/<id>/ycollab/sync` merges browser edits into a room over HTTP.** A browser without a connected socket sends its Yjs state, or its text with the base it started from; `peek` reads the room without writing. The hub answers `ok` only after storage holds the edit, waiting up to 8 seconds (`ycollabSyncDurableWait`), including for the lease holder in another process; otherwise it returns `503` and the browser keeps its edits.
- **Concurrent text edits merge per hunk and per word.** `internal/textmerge` and its browser port `frontend/src/lib/merge3.ts` diff each side with Myers O(ND), so edits in different parts of a file merge as separate hunks (diff3). Two edits to the same line merge word by word when they change different words, and insertions at the same point are ordered by content, so `merge(base, a, b)` equals `merge(base, b, a)`. The merge now runs in four places: `PUT /api/p/<id>/upload/content` with a stale `If-Match` merges base, head and incoming bytes instead of returning `409` (text only, up to 4 MiB; `X-Bdrive-No-Merge` opts out); MCP `write` and `edit` given an outdated sha merge from that version; live room reconciliation; and `internal/syncer` before it writes a conflict copy. Two different rewrites of the same lines or words still conflict.
- **Hub writes record their base, and devices skip redundant merges.** Conditional hub writes record the version they were built on in `Op.Base`. The sync engine merges a losing op against the op that won, and when the result equals the winner's content (another device or the hub already merged both sides), it fast-forwards and writes no new op.
- **Browser co-editing keeps edits through slow joins, saves and most tab closes.** When the room has not answered after 2.5 seconds, the editor mounts a staging buffer (`onStalled`) and checkpoints it into the room as text over `ycollab/sync`, then merges it three ways when the socket connects. Previously the editor gave up on the room after 8 seconds and saved its own copy for the rest of the session. `save()` is single-flight. `Mod-s` saves immediately, and Done saves every edit, including any typed during the save, before leaving, and stays in the editor if the save fails or opens a shrink confirmation. `pagehide` sends pending edits with `keepalive` when the encoded HTTP request body is at most 60,000 bytes (`KEEPALIVE_MAX_BYTES`, below the browser's 64 KiB in-flight `keepalive` limit); a larger body goes out as a regular `fetch`, which the browser may cancel during unload, and delivery is never guaranteed once the browser tears the page down. `pageshow` resets the exit-send guard, so a page restored from the back/forward cache can flush again on a later close. Room snapshots that arrive after a save are recognized as the room's own history (`seenRoomTexts`), which stops false `#peer-wrote` banners when eight or more people edit one meeting note. `VisualEdit` applies an element edit as the smallest splice inside that element.
- **`VisualEdit` flushes unacknowledged iframe edits through a same-origin exit worker when the tab closes.** The editing iframe stays `sandbox="allow-scripts"` and is never given a session, token or URL. `VisualEdit` starts a dedicated Web Worker on the app's origin (`editexit.worker.ts`), keeps it current with the rendered source, the anchored ranges and what the file and document hold after every save, and hands the iframe only one end of a `MessageChannel` (`bd-edit:port`). The iframe streams each edit to the worker as it happens (`bd-edit:span`) and keeps no record of its own; the app tells the worker directly which patches it applied (`ack`), so all span and acknowledgement state lives in the worker. When the iframe unloads it posts `bd-edit:exit`, and the worker saves whatever is still unacknowledged. This exit save is best-effort and runs only once the worker has started and been armed with the anchored render. The worker splices only anchored, script-free spans onto the render, merges the result three ways with the current document, and saves it with the app's own cookie: `POST /api/p/<id>/ycollab/sync` on a hub or `bdrive desktop`, or `PUT upload/content` on the latest `If-Match` in a plain folder, so it also works after earlier auto-saves. A same-word clash parks a conflict copy, an unconfirmed sharp shrink is not sent, and delivery is still subject to the browser's teardown limits (`keepalive` up to 60,000 bytes).
- **The `VisualEdit` iframe talks to the app only over a sealed channel, and the exit worker re-arms after a back/forward-cache restore.** The editable view now injects `/inline-edit.js` synchronously before any script in the synced HTML file, so it captures the browser's own `MessageChannel`, `MessagePort` methods and `Event.isTrusted`, uncurries the `WeakMap`, `Map` and `Set` builtins it uses, and freezes the DOM, Event, Range, Selection and geometry prototypes before page code can replace them. It opens a private `MessageChannel` and sends `bd-edit:hello` with one port to the app once; every later editor message (ready, patch, port, flush, unlock) uses that channel instead of `window.postMessage`, and an editor opens or changes only on a trusted user event. Pasted formatting is kept only from the trusted clipboard's `text/html`. When a page comes back from the back/forward cache, `VisualEdit` sends the exit worker `rearm` with a fresh port, so an unacknowledged edit made after the restore is still saved when the tab closes again.
- **`VisualEdit` edits only the ranges the hub stamped, and page scripts cannot write into an open editor.** The bootstrap tag now also carries `data-src-ranges`, the stamped `start,end` list the hub measured. `inline-edit.js` reads and removes its `data-src-*` attributes at load, locks `data-bd-src` against page-script writes, and binds each stamped element once, refusing a duplicate or unstamped range. A page script that changes the element being edited (its own key or input listener, `execCommand`, any DOM write) is refused, and the frame reports `bd-edit:clobbered` instead of saving. Before anchoring a range or arming the exit worker, `VisualEdit` checks that the element's initial HTML matches the source slice, comparing both as an inert `<template>` parses them.
- **The `VisualEdit` editor runs inside a closed shadow root.** `inline-edit.js` mounts the editor on an element inside a closed shadow root (`attachShadow({ mode: "closed" })`, captured at load) attached to a `<span data-bd-shadow>` inside the element being edited, and writes the edited inner HTML back to that element when the editor closes. Page scripts in the synced file get `null` for its `shadowRoot` and see events retargeted to the host, so they cannot reach the editor's live nodes through reflected properties such as a link's `href`, through references saved before the editor opened, or through another frame's DOM setters, including during a real paste. Removing the edited element or the shadow host reports `bd-edit:clobbered`, and nothing is saved.

## v0.18.9 — 2026-11-11

**Update self-hosted hubs** for faster history and cold starts on large
projects; **update your devices** to keep verified blobs across offline
cycles. Storage formats are unchanged.

- **Incremental history and fold checkpoint tails.** `restoreFoldCheckpoint`, `tryIncrementalFold` and the history index apply only appended journal tails, so a checkpoint is no longer discarded when a journal has grown and a live file with historical delete tombstones (such as `log.md`) no longer forces a rebuild. (#354)
- **Version-pinned range reads for journal tails.** `VersionedRangeGetter` / `GetVersionedRange` (GCS, forwarded through `remote.Prefixed`) read only the appended tail of a peer journal once its prefix digest is verified for that object generation. (#354)
- **Blob existence cache.** `RemoteSource` caches positive `blobs/` and `chunks/` existence checks after folder-visibility checks, and the daemon keeps its `httpBackend` across transient offline cycles, clearing verified blobs on a `404` or a journal-list reset. (#354)

## v0.18.8 — 2026-11-10

**Update self-hosted hubs** for the fold checkpoint, history and live tree
changes; **update your devices** for faster push retries. Storage formats are
unchanged.

- **Push retries skip blobs the hub already confirmed.** The `https://` backend remembers blobs and chunks confirmed by `Exists` or `Put` during a session (bounded FIFO), so a retry after a partial failure skips `/store/sign` and `/store/exists` for them and `Session.push` does not reopen their local files. (#351)
- **Derived fold checkpoint, pre-sorted history and hub hot-path caches.** The hub persists a fold checkpoint (`hub-cache/fold-v1.bin.gz`: live winners, delete tombstones, move history) so a cold instance restores a large project without re-parsing every journal; journal hashes are verified on restore. `histIndex` keeps a time-ordered permutation and `handleHistory` stops once the page is full, instead of sorting every op per request. `handleStoreSign` checks blob existence before quota reservation, so an org at its storage limit can still reference blobs already stored. Journal append and tail prefixes, unsealed blob generations, restricted tree responses and visible blob sets are cached. (#352)
- **Open tabs patch the file tree from change events.** Small SSE `change` frames (up to 16 paths) carry permission-filtered file metadata, so open tabs update their tree and since-visit caches without refetching `/tree` or `/history`; a reader with hidden paths falls back to a filtered refetch. The ambient history query runs only on Home, the 30- and 60-second `/comments` polls are gone, and a tab promoted to stream leader resyncs at once. (#353)

## v0.18.7 — 2026-11-10

**Update your devices** to reclaim superseded local blobs and skip redundant
peer-journal tail requests on idle sync cycles; running daemons switch over the
first time the updated `bdrive` runs. On-disk and storage formats remain
backward-compatible.

- **Local blob garbage collection reclaims superseded and deleted history.** `PruneLocalBlobsForDevice` retains blobs referenced by the current replayed volume state, all mount materialization caches, `.bdriveignore` history, and unpushed local operations (along with historical blobs on unpushed paths for offline 3-way merges), while pruning already-pushed historical blobs that have been overwritten or deleted. (#349)
- **Idle sync cycles skip validated unchanged peer journals and prefetch only unpushed conflict bases.** `pull` records each peer journal's remote `(Size, Modified)` timestamp once its prefix or content is validated in the local fold sidecar and skips subsequent tail requests while that remote state is unchanged, while still validating shrinking or rewritten objects. Conflict and common-ancestor blob prefetching in `pull` now scopes to unpushed local operations (`OwnOpsFrom(device, PushedOps)`) plus adopted join operations. (#349)
- **Read-only pulled blobs, verified prefix caching, and Copy-on-Write peer-tail appends.** Blobs written via `PutBlobReader` now receive `0400` permissions matching `PutBlobFileVerified`. `JournalPrefixAt` caches verified `(dev, ino, byteOffset, prefixSHA256, tailCheck)` boundaries per `(device, opCount)`, `AppendValidatedPeerTail` clones peer journals via Copy-on-Write (`tryCloneFile`) before appending new lines, and `handleStorePut` bounds manifest conflict comparisons to `8 MiB`. (#349)

## v0.18.6 — 2026-11-10

**Update your devices** for incremental journal append/tail sync, lazy blob
downloads, Copy-on-Write local blob storage, and automatic local blob garbage
collection; running daemons switch over the first time the updated `bdrive`
runs. **Update self-hosted hubs** for `POST /api/p/<id>/store/append`,
prefix-verified journal tail reads, chunked-file streaming without duplicate
whole-blob backfill, and net-delta journal quota accounting. Older clients and
hubs keep syncing through the existing full-journal `PUT`/`GET` fallback; update
both sides before relying on chunked sync for files larger than 4 MiB.

- **Incremental journal append and prefix-verified tail sync.** Devices push only newly committed journal lines to `POST /api/p/<id>/store/append` (with `prev_size` and `prev_sha256` verification, torn-tail newline repair, strict JSONL and monotonic sequence validation, and conditional storage CAS) and pull only appended bytes via `GET /api/p/<id>/store/object?offset=&prefix_sha256=` (`X-Bdrive-Tail-Offset`), falling back to full-object `PUT`/`GET` against older peers or on prefix mismatch. The S3 backend now implements conditional writes (`If-Match` / `If-None-Match`) alongside GCS and `file://`. (#346)
- **Lazy blob pulls, Copy-on-Write local storage, and local orphan-blob garbage collection.** Sync cycles download only blobs needed for the current live file tree, concurrent conflict copies, and 3-way merge bases instead of every historical version ever written to the project. On macOS (APFS `clonefile`) and Linux (`FICLONE`), local blob capture and materialization use Copy-on-Write clones with `0400` read-only blob permissions, and the daemon periodically prunes unreferenced local blobs while preserving all blobs referenced by active worktrees, local journals, and state caches. (#346)
- **Base-aware 3-way merge and chunked-file deduplication on the hub.** Local edits record the prior blob digest in `Op.Base` (`base,omitempty`) so concurrent edits merge against their true common ancestor, with line-boundary-safe merging for `.json` and `.jsonl` files. On the hub, reading a chunked file (`manifests/<sha>`) streams reassembled chunks through a reference-counted spool without writing a second full `blobs/<sha>` copy back to object storage, and quota accounting bills only net journal growth and once per manifest. (#346)
- **Cross-journal and co-editing concurrency hardening.** Browser writes (`upload`, `restore`, `remove`, `undorun`) serialize journal updates under `rs.upmu` and re-verify cross-journal state and target base conditions (existence, absence, and symlink targets) before committing. Shared journal fetches and chunk reassembly detach from individual request cancellation, and co-editing room shutdown snapshots retain conditional CAS on `ydoc/head/<path>`. (#346)

## v0.18.5 — 2026-11-09

**Update your devices** for the faster agent hooks; running daemons switch over
the first time the updated `bdrive` runs. **Update self-hosted hubs** for the
co-editing fixes; on-disk and storage formats are unchanged.

- **Agent hooks no longer walk the whole tree when the daemon is current.** The turn-start hook (`bdrive sync --hook`) skips its sync cycle when the mount's daemon vouches that it has pulled everything the hub announced: it reads what the daemon already recorded (inbound changes, secret findings) and saves the session note. On a 78,685-file tree, hook latency went from `644 ms` to `16 ms` at p50 and from `715 ms` to `18 ms` at p95. The post-edit hook now runs `bdrive sync --defer`, which only saves the note under the same condition. The daemon writes `<volume>/pulled` after a tick that pulled every mount and renews it while the hub's change stream is alive; a peer announcement, a failed pass, the stream ending, or the worker exiting withdraws it. Without a daemon, or beside one that cannot vouch, both hooks run a full cycle as before. Existing installs pick up the post-edit hook change on the next `bdrive init` or `bdrive hooks install`. (#343)
- **Inbound changes are no longer dropped when the daemon appends while a hook drains them.** Appends and the drain of the inbound spool share a lock, so an event written during a drain is kept for the next one. (#343)
- **The hub no longer empties files or forks conflict copies of co-edited files.** A co-editing room that could not read its file opened as if the file were new and could write empty text past the stale-write and shrink guards; a read error now refuses the room, and every room write is conditional. A refused snapshot merges line by line against the outside write instead of always parking a conflict copy, and parks one only when both sides changed the same lines. In the sync engine, an empty version never forks and never keeps a path. (#339)
- **An agent appending to a file that people are editing in the browser keeps both appends.** The room writes the outside version followed by its own new lines instead of forking a copy, and a room that parks a copy now takes the outside version first, so its next snapshot no longer overwrites the outside write. (#344)
- **Rejoining a co-edited file after such a merge no longer duplicates lines.** The room stores the document state that spells the file it wrote, so the next room starts from it. One room's snapshots now run one at a time, and a final snapshot that fails during shutdown is retried without blocking shutdown. (#345)

## v0.18.4 — 2026-11-08

**Update your devices.** Running sync daemons switch over automatically the first
time the updated `bdrive` runs (`bdrive resume`, `bdrive sync`,
`bdrive status <folder>`, or an agent turn). Update self-hosted hubs if you view
synced HTML pages with relative assets.

### Measured Resource Savings

Measured on a project volume with `12,952`–`13,036` directories, `77,200`–`77,679`
files, and `349,938` journal operations across `49`–`52` device journals
(`v0.18.3` vs `v0.18.4` incorporating #340 and #341):

| Environment | Metric | `v0.18.3` | `v0.18.4` | Change |
|---|---|---|---|---|
| **macOS** (`FSEvents` vs `kqueue`, `12,952` dirs / `77,278` files) | Open file descriptors (`lsof`) | `90,647` (`O_EVTONLY` per dir & file, `65.6%` of `kern.maxfilesperproc`, `34.4%` of `kern.maxvnodes`) | **`25`** (`1` `FSEvents` stream, `0` watched file/dir FDs) | **-99.97% (`-90,622` FDs)** |
| **macOS** (`bdrive daemon`) | Process memory (RSS) & idle CPU | `1,045–1,499 MB` RSS, `+3.2–4.0 CPU s` spike every 60s | **`187 MB` steady-state RSS** (`45 MB` at startup; `311–539 MB` after #340 on `kqueue`), **`0.00%` idle CPU** | **-82–88% steady RSS (`-95%` at startup), 0 idle spikes** |
| **Linux containers** (`fanotify` vs `inotify`, `12,960–13,036` dirs, `max_user_watches=12,288`) | Watcher slots & kernel slab | `12,288 / 12,288` `inotify` watches exhausted (`ENOSPC` → `0` watches, 3s full-tree `lstat` polling) | **`0` `inotify` watches**, **`12,960–13,036` `fanotify` dir marks** (`1` FD, `87.9 B/dir` = `~1.14 MB` `slab_unreclaimable`) | **100% `inotify` headroom, 0 `ENOSPC`** |
| **Linux containers** (`bdrive daemon`) | Process memory (RSS) & idle CPU | `597–823 MB` RSS, `48.6–63.0%` avg CPU (`100%+` single-core spikes) | **`191–399 MB` RSS** (`280–291 MB` under fallback polling), **`0.00–0.03%` idle CPU** | **-33–77% RSS, ~100% idle CPU reduction** |

### Changes

- **Native macOS `FSEvents` and Linux unprivileged `fanotify` local watchers.** On macOS (`darwin/arm64`, `darwin/amd64`), the daemon now watches each mounted root through a single recursive `FSEvents` stream (`CGO_ENABLED=0`) instead of opening a `kqueue` file descriptor for every directory and file, falling back to `fsnotify`/`kqueue` if `FSEvents` initialization fails. On Linux (`5.17+`), the daemon now prefers unprivileged `fanotify` (`FAN_CLASS_NOTIF | FAN_REPORT_DFID_NAME` with `name_to_handle_at(..., AT_HANDLE_FID)`) on directories before falling back to `inotify` (e.g., on older kernels, filesystems that do not export decodable file handles, or when `fanotify` is blocked), avoiding `fs.inotify.max_user_watches` exhaustion on shared container hosts while keeping `.git`, `.bdrive`, nested mounts, and `.bdriveignore` directories pruned. (#341)
- **In-memory journal, fold, and state caching with adaptive fallback polling.** `store.Store` caches parsed device journals in memory (parsing only newly appended byte ranges), persists a fold sidecar (`fold-cache/<device>.fold`) validated against each journal file's `(ino, size, mtime_ns)` and raw tail bytes (or full SHA-256 when recently modified), and caches `state-<mount>.json` keyed by `(size, mtime_ns)`. `syncer.pull` skips full-file re-reads when a peer journal only appended bytes, and `syncer.scan` skips loading the full journal fold when a targeted local scan finds zero dirty files. When a local filesystem watcher is active, the full-scan safety interval increases from `60s` to `5m` (so an unwatched external mutation can wait up to `5m`); when the watcher is unavailable, fallback polling backs off to `15×` the last full-scan duration (floored at `--scan-interval`, `3s` by default, and capped at `60s`) while keeping remote polling on `--remote-interval`. (#340)
- **Synced HTML pages show their relative images again.** A page's `src="shot.png"` resolved against `/api/p/<id>/` instead of the page's folder, and the sandboxed frame sends no session cookie for it anyway, so every relative image broke. The frame now loads from a path-shaped URL (`/api/p/<id>/raw/<token>/<path>`) carrying a short-lived (4-hour), folder-scoped read credential minted at `/api/p/<id>/frame`. The hub stores its signing key at `hub/frame-key` in the storage root on first use when the storage backend supports atomic create (`PutIf` / `PutIfAbsent`); backends without atomic create keep using `/file`. (#338)
## v0.18.3 — 2026-11-05

**Update your devices.** Everything here is in the client and sync daemon; the
hub and on-disk formats are unchanged, and running daemons switch over the first
time the updated `bdrive` runs.

- **Large-folder local syncs no longer stall behind full-volume ignore and journal passes.** `.bdriveignore` matching uses non-backtracking regexes with literal and segment prefilters, `backfillOps` and `materialize` skip ignore evaluation for regular files whose cached state already matches the journal target, and each cycle reuses its loaded journal fold when peer journals on disk have not changed instead of re-reading and re-sorting all device journals up to three times. (#336)
- **Local watcher pruning, echo suppression, and transient error retries.** Local watcher setup and runtime directory creation skip `.git`, `.bdrive`, nested mounts, and `.bdriveignore`-pruned directories. Echo suppression evaluates candidates outside `pendingMu` and skips loading the state cache when no pre-fence events are pending, `EMFILE`/`ENFILE` watcher rebuilds release the prior watcher before retrying, and non-`ENOENT` file or directory read failures during targeted scans queue a bounded single retry while preserving cached children against spurious deletes. (#336)

## v0.18.2 — 2026-11-03

Update your devices for targeted watcher scans, and update self-hosted hubs for
the co-editing and MCP changes. A single-process hub needs no Redis setting.
For co-editing across processes, configure `collab.redis` and use shared project
storage that supports conditional writes.

- **Co-editing across hub processes.** An optional Redis Streams relay carries
  document updates between processes, while a storage lease chooses the one
  that writes each room's snapshots. Processes share the document's seed and
  rebuild from its newest stored history, avoiding duplicate seeding and replay
  of edits that an outside revert removed. Without the relay, a second process
  refuses a room another holds so the browser can retry on the holder. (#325)
- **Conditional writes for local hub storage.** The `file://` backend now
  supports compare-and-swap under a filesystem lock, used by leases, room
  history, and the hub's existing conditional journal-append path. This relies
  on local-filesystem locking, not shared network-filesystem guarantees. (#325)
- **Snapshot live co-editing rooms on graceful shutdown.** `bdrive serve`
  attempts to snapshot live rooms on SIGTERM or SIGINT before HTTP shutdown.
  The shutdown context now cancels local file-lock waits; storage backends
  outside that local path and a hard kill can still interrupt saving. (#325)
- **MCP tool titles and safety hints.** Every tool has a human-readable title
  and closed-world annotations. Read tools declare read-only and idempotent
  behavior; tools that change files declare destructive behavior. These are
  hints for clients, not a replacement for permission checks. (#330)
- **Local watcher wakes scan only affected paths.** Materialization echoes no longer trigger extra full-tree scans, and transient macOS watcher `ENOENT` races recover without stopping the watcher. Full scans remain the safety path for startup, policy changes, uncertain batches, and the one-minute deadline. (#328)
- **Malformed collab Redis settings no longer expose credentials.** Parse
  errors omit the URL and input values. BearDrive still refuses to start with
  an invalid setting; the error is generic, so the parser's detailed diagnosis
  is no longer available.
- **Shutdowns no longer hang on a busy local file remote.** A canceled file CAS lock wait returns without disturbing the other writer, while normal graceful shutdowns still save live co-editing changes.
- **Website and setup references are easier to find.** The README links
  directly to the website and documentation, and the CLI and hub configuration
  references explain targeted scans and the optional Redis relay. (#327)

## v0.18.1 — 2026-10-27

The entries below preserve two fixes already included in v0.18.1. See the
[original release](https://github.com/runbear-io/beardrive/releases/tag/v0.18.1)
for the full commit list.

- **Local watcher recovery releases resources.** Recreated directories are re-registered, and macOS watcher shutdown no longer retains file descriptors.
- **Share links no longer run out because your team synced.** The hub reported every byte a device pulled through `/store/*` to `QuotaProvider.RecordEgress`, the counter a managed hub enforces its monthly share-link transfer cap against, so ordinary syncing used up the allowance and every `/s/*` link in the org answered "This link has exceeded its transfer limit". `RecordEgress` now reports share-link transfers only, and sync traffic goes to `RecordSyncEgress` on a provider that implements the new optional `SyncEgressRecorder` — measured, never enforced. Existing providers keep compiling and simply aren't told.


## v0.18.0 — 2026-10-15

**Update your devices.** Everything here is in the client; the hub is
unchanged, and older clients keep syncing with it. Running sync daemons switch
over to the new supervisor the first time the updated `bdrive` runs on a
machine (`bdrive init`, `resume`, `sync`, `status <folder>`, or an agent turn), with
nothing to re-init.

- **One project, several folders on the same device.** Git worktrees and extra
  checkouts of a project can now all be mounted at once. They share one local
  volume store and one device journal (`volume_id` in `mounts.json`), while
  each folder keeps its own materialization cache (`state-<mount-id>.json`),
  pause state (`paused-<mount-id>`), session note (`note-<mount-id>.json`),
  secret warnings (`secrets-<mount-id>.json`), and agent-hook inbound list
  (`inbound-<mount-id>.jsonl`). `bdrive init` used to refuse a second folder,
  and deleting a worktree before running `init` in a fresh one started the
  device's journal over and hit `409 Conflict` on every push. A folder joining
  a project already synced on this device reuses the shared local volume's
  `.bdriveignore` instead of overwriting it with the starter template. (#278)
- **One background sync supervisor per user session instead of one process per
  project.** A single `bdrive daemon run` supervisor (`~/.bdrive/daemon.lock`)
  runs one worker goroutine per active project volume
  (`~/.bdrive/volumes/<volume-id>/daemon.lock`) and shares HTTP/2 hub
  connections across projects. After a binary upgrade, the next `bdrive`
  command or agent turn replaces the running supervisor automatically.
  `bdrive stop` pauses only the selected folder while sibling worktrees and
  other projects keep syncing; `bdrive stop --all` pauses every project on the
  device. (#281, #282)
- **Pulling a large batch of changes downloads in parallel.** Missing blobs on
  pull now download with up to 16 concurrent requests instead of one by one,
  matching push concurrency. (#280)

## v0.17.1 — 2026-10-14

A hub-only fix; clients are unchanged. Live on the managed hub already.

- **The web app's first screen no longer stalls on a busy hub.** Every
  request now authenticates once. The project list used to re-authenticate
  once per project on the whole hub — other organizations' projects
  included — so on a hub whose auth provider looks sessions up in a database,
  opening the app could wait 20+ seconds on `/api/projects` and slow every
  other request sharing that database. (#275)

## v0.17.0 — 2026-10-14

**Update your devices to get `bdrive comments` and symlink sync.** The hub
side of this release is already live on the managed hub. Older clients keep
syncing: they never see comments, and they skip a synced symlink rather than
materializing it.

- **Review comments.** Anyone who can read a file on the hub can leave
  feedback on it while reading, the way a Vercel preview toolbar works. Select
  text in rendered markdown, text or HTML, or pick any element on an HTML
  page. Comments show as highlights with numbered pins and as threads in a
  side panel. An agent sweeps the open ones with the new `bdrive comments`
  command: each thread shows the quoted text and its line in the local copy
  of the file. Then `bdrive comments resolve <id> -m "what changed"`;
  `reply` and `reopen` too, and `--json` for scripts. Comments follow their
  file across renames, are hidden with it by folder rules, and count toward
  the org's storage. (#276)
- **Symlinks sync as links.** A symbolic link in a mount used to vanish
  without a word. It now syncs as a link carrying its target string — never
  the target's bytes — and the hub lists it with its target, never serving
  content through it. (#273)
- **MCP agents see the project's `AGENTS.md` / `CLAUDE.md`**, marked as
  teammate-written, and every single-file tool names the guides that apply
  to its path. (#274)

Web app, live on the managed hub already:

- A light theme, with a System / Light / Dark switch in the profile menu;
  System is the default. (#272)
- Drag the reading column wider or narrower. (#266)
- Browser tabs are named after the document, not its folder path. (#268)
- Download and export buttons inside a synced HTML page work, in the viewer
  and on share links. (#277)
- Reconnecting to a co-editing room no longer duplicates the file's
  content. (#267)

## v0.16.1 — 2026-09-25

**Update your devices.** The fix that matters here is in the client, and a
hub cannot apply it on a device's behalf.

- **A device no longer keeps a partial copy of a project forever.** A blob
  whose download failed in the cycle that pulled its op — a dropped
  connection, a hub shedding load, a `bdrive init` interrupted mid-download —
  was never requested again, because the peer journal naming it was already
  on disk and yielded nothing on later pulls. The path stayed unwritten while
  `bdrive status` reported a healthy mount, and a device joining a large
  project could hold a small fraction of its files indefinitely. Each remote
  pass now backfills content the merged state names but the store lacks,
  in batches bounded by count and bytes; while a backfill is landing
  content the daemon runs its remote passes back to back instead of waiting
  out the five-minute watched cadence. Devices already in this state heal
  on their own after upgrading — no re-init. (#264)

Hub and web editor fixes, live on the managed hub already:

- Co-editing: while a room is live the hub is the only writer of the file,
  so co-editors no longer race each other into conflict copies (#257, #258,
  #260), and two files open in one browser no longer mix (#259).
- The hub bounds its Postgres pool, and a transient 401 no longer turns into
  an endless login redirect loop (#256).
- Multi-process hubs: journal appends are compare-and-swap (#254), and
  `bdrive login` survives landing on a different hub process (#251, #252).

## v0.16.0 — 2026-09-22

**Deploy hubs before clients.** A hub older than this release refuses the
chunk keys a new client pushes for large files (sync degrades to
offline-retry until the hub upgrades; nothing is lost). And a *client* older
than this release cannot pull files between 32 and 100 MiB — it caps reads
at its old 32 MiB ceiling, fails the content check, and reports "blob
corrupt on remote" every cycle even though the hub is healthy. Upgrade the
hub first, then clients promptly if your projects hold large files.

- **Delta sync** — files larger than 4 MiB move as content-defined chunks:
  a small edit to a 20 MiB file now transfers ~2 MB instead of ~21 MB, in
  both directions. Chunk boundaries come from a rolling hash, so insertions
  anywhere in the file stay cheap. Local storage keeps files whole; the hub
  reassembles whole blobs on demand, so older clients and every hub read
  surface (viewer, history, shares, downloads) work unchanged.
- The per-file sync ceiling rises from 32 MiB to 100 MiB — files up to
  100 MiB now materialize on every device.
- `bdrive import` refuses an archive whose journals reference content the
  archive does not hold (what an old `bdrive export` produces against a
  newer hub, silently missing large files); `--allow-incomplete` overrides.
- Hub hardening around the new key classes: manifests are write-once, must
  name only chunks the store holds, and reassembly is bounded (256 MiB) —
  a project member cannot poison, re-point, or amplify large-file storage.

**Update your devices to get the sync traffic fix.** The largest change here
is a change to the *client*: a daemon holding a healthy change stream now
polls the hub every five minutes instead of every ten seconds. The hub cannot
lower a cadence a client decides, so an un-upgraded device keeps costing what
it always did — about 17,000 requests a day while doing nothing at all.

- **An idle device stops shouting at the hub.** The daemon already held a
  live change stream that announces every peer write, and polled at full rate
  beside it anyway. With the stream healthy the remote cadence drops 30x; it
  snaps back to the old one the instant the stream dies, for any reason, so a
  hub that cannot stream syncs exactly as before. Measured against
  production: one idle device on one project was 9.4% of the entire hub&apos;s
  daily traffic.
- **An idle browser tab stops announcing itself.** Presence was a 10-second
  heartbeat per TAB, ~19% of everything the hub served, sent by people who
  were reading. A member holding an open change stream is present by
  definition, so the hub keys presence to that connection and the tab speaks
  only when it arrives, navigates or leaves.
- **Co-editing writes the file once per pause, not once per editor.** Every
  client&apos;s save timer was rearmed by a peer&apos;s keystroke, so four people in
  one document wrote four identical copies and grew four History versions
  every time the room went quiet.
- **A permission change reaches devices in under a second** (it could take up
  to the poll interval), pushed on the stream that is already open. The frame
  deliberately names no prefix: a rule that hides a folder must not leak its
  name to the people it hides it from.
- **Fixes a hub that minted a new identity on every restart.** A hub whose
  state directory does not survive a restart — a container, anything on a
  tmpfs — was writing its own journal under a fresh random device id each
  time, leaving a permanent file per boot in every project it touched. Hubs
  with a persistent home are unaffected and keep the id they have.
- **An MCP connection revoked elsewhere now stops working immediately**
  rather than at the next hub restart, and an MCP consent can be completed by
  a hub process other than the one that started it.

## v0.15.0 — 2026-08-11

**Upgrade if your pushes are being refused.** Hubs running the journal
ownership gate require a device id to be bound to its account, and that
binding is made by the login request naming its device — something a CLI
older than this release does not do. The symptom is a sync that pulls
normally while every push 403s with "this device is not registered to your
account on this hub", surviving any number of re-logins. Update, then run
`bdrive login` on that machine; pending local changes are journaled and go
out on the next cycle (#112, #146).

- **`bdrive grep`** — search the text inside the files a project syncs,
  without materializing them (BEA-99).
- **Agents see what changed before they overwrite it**: the sync hook
  reports teammates' changes into the session (BEA-127), and the hub tracks
  what each agent session *read*, not just what it changed (BEA-98).
- **Hub rendering**: mermaid fences render as diagrams in the viewer and on
  share pages (BEA-91); `.csv`/`.tsv` render as a table instead of a wall
  of monospace (BEA-74).
- **Sharing is harder to do by accident**: the hub refuses to share a file
  that looks like it holds credentials (BEA-111), share links follow a
  moved file and old URLs redirect (BEA-81), and a link reports how many
  times it has been opened (BEA-76).
- **Honest degraded sync** — a refused push keeps its verdict instead of
  being cleared by the daemon's local-only ticks, and `bdrive status`,
  `bdrive sync` and the daemon log print the hub's own reason for the
  refusal rather than a generic "read-only" (BEA-403, #146).
- **Restore asks before it syncs to every device** (BEA-129); history stops
  re-downloading every journal on each view (BEA-85); `/history?path=` shows
  that file rather than the whole project (BEA-64).
- **Agent hooks**: agent skills sync, and `~/.claude` is refused as a mount
  root (BEA-117); macOS asks before it pops "Background Items Added" at
  init (#139).
- 318 security hardening fixes across hub, sync, CLI and SPA (#112), and
  launch pricing guardrails — egress caps, ignore defaults, storage
  tiering (#114).

<!-- v0.12.0–v0.14.0 shipped without changelog entries. -->

## v0.11.0 — 2026-07-27

- **`bdrive forget` + `bdrive sync --prune`** — take an already-synced path
  off the hub after ignoring it, without deleting anyone's local files
  (BEA-20).
- **Per-project permissions** — none/read/write/admin per member,
  invite-only projects, and honest degraded sync when a device's access
  shrinks (#46).
- **File version history grew up**: a history row opens the exact version
  it describes (`?v=<sha>` deep links, BEA-7), the hub shows what changed
  between versions (BEA-10), the feed sorts by wall-clock time instead of
  Lamport clock (BEA-9), and the kind marker is a text badge instead of a
  fake disclosure toggle (BEA-17).
- **Hub UX**: the project Dashboard opens to every member and `/insights`
  is now `/dashboard` (old URLs redirect, BEA-12); a file's public share
  links are managed from the file itself and from project settings, not
  the org panel (BEA-16); read counts say what they're made of and the
  visit debounce is pinned (BEA-15); folder rows keep their metadata on
  phones and the heat dot has a name (BEA-14).
- **Sync scope**: multi-folder `--shared` at init plus `bdrive scope` to
  edit the sync scope later (#53); `.bdriveignore` itself always syncs
  (#54); `--shared` include entries anchor to the mount root instead of
  matching same-named nested dirs (BEA-5).
- **Agent-first onboarding**: `INSTALL_FOR_AGENTS.md` is one paste-able
  URL that onboards any agent (#57), and a hub with no projects shows the
  same two-line agent prompt (#60).
- Project rename, description and icon from its Settings page (#51); the
  sidebar always brands as BearDrive, never the storage name (#52);
  Billing entry in the account menu for managed hubs (#55).
- CLI copy no longer points at a hub device list that doesn't exist
  (BEA-13).
- Claude Code plugin **0.4.0**.

## v0.10.0 — 2026-07-26

(v0.9.0 was tagged 2026-07-25 without a changelog section; its items are
folded in here.)

- **`bdrive export` / `bdrive import`** — move projects between hubs with
  full change history.
- **Onboarding fixes**: headless login falls back to the device-code flow
  instead of hanging on a browser that never opens; `bdrive --version`
  works; `bdrive init` prints next steps; changes are attributed to the
  signed-in account with labeled authorship. Follow-ups: init next-steps
  gated on background mode, daemon reconnects on token change, `whoami`
  surfaces settings errors.
- `bdrive version` now reports the real version for
  `go install …@vX.Y.Z` builds (previously always `0.1.0-dev`).
- Web: delete a project from its Settings page, behind type-the-name.
- **Fix: agent hooks no longer sync (or inject hub links into) folders this
  device never opted into.** `bdrive sync`/`sync --hook`/`read-log` now
  require the mount to be enrolled here — a `.bdrive/config.json` that
  merely arrived with a folder (git clone, copied dir) is inert until
  `bdrive init`; previously one hook firing silently minted a device
  identity, registered the mount, and journaled the whole folder. And
  `bdrive stop` now truly pauses: it sets a per-device paused marker that
  gates the hooks and `bdrive sync` (which previously resumed a stopped
  project every agent turn and re-registered even after `stop --forget`);
  only `bdrive init` resumes.
- **`bdrive skill install`** — the binary now carries the `beardrive`
  skill and installs it into any agent that reads `SKILL.md`
  (`~/.claude|.codex|.gemini|.hermes/skills/beardrive/`), idempotently;
  bare `bdrive skill` prints the detection table.
- **Hub install guide, Codex and Hermes tabs: one paste, no terminal** —
  the same shape as the Claude tab. The pasted prompt has the agent install
  the CLI, keep the skill, sign in (`login --device`, so it can relay the
  code instead of hoping a browser opened), `bdrive init`, and
  `bdrive hooks install` — the step hand-copied setups routinely skipped.
  The plain commands moved into an "or run it yourself" fallback.

## v0.8.0 — 2026-07-16

- **Gated links on every mentioned file path**: Claude Code's turn-start
  hook (`bdrive sync --hook`) now injects the project's link formula each
  turn, so agents append `` `path` `` [🔗](hub link) to any synced path
  they mention — sign-in + membership required, safe to paste internally.
  Works even with stale skill copies; other platforms get the same
  convention via the skill. Plugin 0.3.0.
- `bdrive hooks install` now converges its managed hook groups to the
  current shape on reinstall — improvements reach existing projects
  instead of being frozen by the idempotency marker.

## v0.7.1 — 2026-07-15

- **Markdown frontmatter renders as a key/value table** in the viewer and
  on public share pages (author key order, escaped, strict fallthrough
  for anything that isn't a well-formed YAML mapping).
- Landing-page copy: the Claude chat mockup demonstrates the gated team
  link, matching the shipped default.

## v0.7.0 — 2026-07-14

- **`bdrive url <file>`** — internal, permission-walled links (sign-in +
  project membership required) that agents share when they create files;
  the plugin now teaches agents to include the link in their reply.
- Mobile layout overhaul: responsive chrome now covers tablet and phone
  landscape, 44px touch targets throughout, five designer-review rounds.
- Read-heat hooks re-registered on upgrade pick up broader matchers.

## v0.6.0 — 2026-07-13

- **Web UI rewritten in React + TypeScript** (same URLs, same design):
  committed build output keeps `go build`/`go install` Node-free.
- **Read-heat coverage fix**: agent reads via shell commands (`cat`,
  `grep`, `tail`) and Grep matches now count, not just native file reads;
  `bdrive hooks install` upgrades existing hook matchers in place.
- Content-hashed assets served immutable; committed e2e harness +
  42-spec Playwright suite.

## v0.5.0 — 2026-07-12

- **Project home page**: connect-an-agent guide (Claude Code & Cowork
  plugin flow, Hermes/Codex CLI) with real hub URL + project id filled
  in; Insights embedded for admins/org owners.
- Two-file AGENTS.md orientation for shared folders in the plugin flows.
- Expandable history notes; RESTful `/insights` and `/history` routes.

## v0.4.0 — 2026-07-12

- **Read heat / Insights**: per-file read telemetry (human vs agent vs
  share), heat dots in listings, and the Insights dashboard — treemap,
  reads×staleness scatter with the hot-but-stale danger quadrant, hot
  path, per-agent coverage matrix.
- **Agent read reporting**: `bdrive read-log` + hooks spool agent file
  reads locally and report on next sync.

## v0.3.1 — 2026-07-10

- Parallel blob upload + progress bar for large initial imports.

## v0.3.0 — 2026-07-10

- **Hub-only architecture**: clients sync exclusively through a
  `bdrive web` hub over HTTPS (the `remote` command and direct
  client-to-bucket sync were removed); `bdrive logout` added.
- **SQL metadata backends**: hub accounts/projects/orgs/shares can live
  in SQLite or Postgres (incl. Supabase) instead of JSON files.
- Dockerfile + Cloud Run deployment recipe.

## v0.2.2 — 2026-07-08

- **BearDrive**: the project (formerly `sfs`) got its name; CLI became
  `bdrive`.
- Multi-project sync hub with accounts and orgs; interactive
  `bdrive init` / browser `bdrive login` onboarding; public share links;
  web viewer folded into the CLI as `bdrive web`; per-file history in
  the web UI; `/beardrive:install` team onboarding for Claude Code.

## v0.1.0 — 2026-06-12

- First release: per-device append-only journals, last-writer-wins
  replay, content-addressed blobs, offline-first sync through S3/GCS/
  file remotes, conflict copies, daemon with turn-boundary agent hooks.
