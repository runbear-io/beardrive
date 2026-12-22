# `bdrive` CLI & sync engine — class diagram

Source of truth: `cmd/bdrive` (commands, gates) and `internal/{syncer,store,
journal,config,daemon,agenthooks,autostart}`; the `internal/remote` seam is drawn in
[webapp-server.md](webapp-server.md). Reflects the code as of this commit;
update this file in any PR that changes these types or their relationships.

## Sync engine — one cycle

```mermaid
classDiagram
    direction LR

    class Session {
        +Folder string
        +MountID string
        +Store *store.Store
        +Device config.Device
        +Account config.Settings
        +Backend remote.Backend
        +Note string
        +SessionID string
        +Prune bool
        +ConfirmDeletes bool
        +OnProgress func
        +AllowLarge bool
        +Cycle(ctx) Result
        +CycleWithScanHint(ctx, hint) Result
        -cycleLocked(ctx, hint) Result
        -loadScope(ctx, st) scopeMoved
        -readOnlyPath / deniedPath
        -forgetPeerJournals()
        -preserveLocalEntry(abs, rel, fi)
        -firePostSync(res)
        -logInbound(rel, deleted)
        +Restore(ctx, path, sha) error
        +LoadIndex() Index
        +EnsureContent(ctx, rel, want) error
        +Open(ctx, ix, rel) reader, Source
        +Hydrate(ctx, paths) []HydrateResult
        +Free(paths) []FreeResult
        -recoverFrees()
        -noInbound bool
        +OpenVersionBytes(ctx, rel, sha, maxBytes) []byte, error
        -lazy config.Lazy
        -lazyUnmaterialized(rel, want, cache) bool
        -pinnedBlobs(ov, ops) map
        -largeLogged map
        -followPinnedRenames(before, ops, target)
        -pullCeiling(size) int64
        -pushChunked(ctx, blob) bytes
        -fetchChunked(ctx, op, basis) error
        -chunkSpans(blob) []span
    }
    class ScanHint {
        +Full bool
        +Events []ScanEvent
    }
    class ScanEvent {
        +Path string
        +Kind ScanEventKind
        +Directory bool
    }
    note for ScanHint "Daemon-only local discovery hint. Nil keeps the full-scan compatibility path; empty skips local discovery while pull/materialize still run. Uncertain or overflowed batches force Full."
    ScanHint o-- ScanEvent
    Session ..> ScanHint : targeted local discovery
    class Index {
        <<syncer/lazy.go>>
        +Files map path to FileState
        +Lazy config.Lazy
        +Materialized(rel) bool
        +LazyCount() n, bytes
        +TooLarge() paths, bytes
        +HasFolder(rel) bool
        +DanglingPins(root) []string
    }
    Session ..> Index : read side of lazy mode
    class TooLargeError {
        <<syncer/lazy.go>>
        +Path string
        +Size int64
    }
    Session ..> TooLargeError : EnsureContent over MaxDownloadBytes
    note for TooLargeError "A file whose real bytes run past the 100 MiB download ceiling (MaxDownloadBytes = maxPullBytes; the chunked path judges by the manifest when no whole blob exists). Never refused on a peer-declared op.Size. Sync skips it quietly; EnsureContent returns it (no command in the text: the CLI adds bdrive open --allow-large, the Mac app gets 409 + X-Bdrive-Error: too-large). Session.AllowLarge lifts pullCeiling to the declared size. Index.TooLarge lists them for bdrive status. A cycle skips it (never Offline) and logs it once per session (largeLogged). Index.TooLarge skips a held blob (real bytes known). Under AllowLarge a manifest larger than the declared size is a content mismatch, not too-large. Pins: pinnedBlobs reads the overlay base (the pre-cycle cache, untouched by scan and pull) and walks it only when ops delete a non-root pinned path; followPinnedRenames (after the fold, before backfill, never in a targeted cycle) rewrites a pin when everything it held left the fold and each old blob was put (pulled or by this scan) at one new place; DanglingPins reports a pin that could not follow"
    class HydrateResult {
        +Path string
        +State HydrateState
    }
    Session ..> HydrateResult : bdrive open
    class FreeResult {
        <<syncer/free.go>>
        +Path string
        +Size int64
        +Freed bool
        +Reason string
        +Small bool
    }
    Session ..> FreeResult : bdrive free
    note for FreeResult "Free (bdrive free) is the reverse of Hydrate and journals nothing. It refuses outright when lazy is off; per file it refuses a link, a conflict copy, a pinned or small file, a dirty one (cachedPathMatches), one whose cache blob is not the fold winner, and one whose winner is this device's own unpushed op. Before the flock, prehashFrees hashes each candidate (a hint, so a multi-GB read never stalls the daemon). Under the volume flock: record rel to blob in freeing-mount.json, rename to .bdrive-tmp-free-relhash beside it, re-hash (skipped when the aside is the prehashed file: same inode, size and mtime) and re-stat; a recreated real path or a changed aside is put back (link, never over a file) or kept as a conflict copy, and Free refuses; else ApplyCacheDelta drops the cache entry, the aside is re-stat'ed once more (changed: put back, refuse) and unlinked, and the record cleared. Cycle runs recoverFrees before openOverlay and the scan: an aside of a still-cached path goes back, an aside of a dropped path that is the recorded blob is removed"
    note for HydrateResult "Hydrate (bdrive open) is the write side of lazy mode: it fetches each path's fold winner (EnsureContent) with the volume flock RELEASED, then takes the flock only to re-read the winner (re-downloading if a pull moved it) and write it with materializeFileOverlay, recording the cache entry (ApplyCacheDelta) — no op. States: downloaded, on disk (already tracked), deleted locally (tracked but gone; never written back), local file kept (an untracked differing file appeared; the next scan journals it). noInbound keeps an open off the teammate-change spool. The scan's matching rule: an untracked regular file whose sha AND mode equal the fold winner (LookupWinner) is re-cached with no op instead of journaled as a fresh put"
    note for Index "Lazy mode (on-demand files). lazyUnmaterialized is the one rule: lazy on, size over Lazy.Threshold, outside every Pinned folder, and NOT in the mount's state cache. pull's fetch list, backfillOps and materialize all skip such a path, so it is neither downloaded nor written. That is also the whole delete-safety argument: the scan mints a delete only for a path in the state cache that is missing from disk, and a lazy path never enters the cache, so a missing lazy file is never a delete on any scan path (full, watcher hint, restart). A cached (on-disk) path keeps syncing as before, updates included: lazy mode never removes a file from disk. Index/Open/EnsureContent are the read side used by bdrive cat/ls/grep and the local bdrive mcp: disk, then the blob store (sha-addressed, so a hit needs no request), then fetchOneBlob from the hub. They take no lock and write no journal or cache; EnsureContent touches the blob mtime as the LRU clock"
    note for Session "syncer also exposes LogEntries (local) and SessionLogEntries(ctx, sess, pathFilter, isPrefix, limit) (merges remote.HistoryClient with local OwnUnpushedOps, falling back to local ops) plus CommitTime / DisplayTime / SortForDisplay — the order bdrive log prints: newest-first by when a change was journaled (CommitTime), tie-broken by the file's own write time (DisplayTime) so one scan reads by edit time"
    note for Session "Restore writes a historical blob back into the working folder as an ordinary edit (resolving .bdrive/blobs/, verified worktree files via FindMaterializedBlob, or on-demand hub fetch) — the next Cycle journals it like any other change; it takes no lock and appends to no journal itself. OpenVersionBytes uses the same three-tier lookup with a maxBytes bound for local MCP restore."
    note for Session "internal/syncer — re-derive the clock from FoldMeta → scan (HashFileVerified + StageBlobFileVerified) → pull (/sync/snapshot on cold join, else /sync/pull or peer journals) → post-pull rebase & commit local ops (incl. adopt on join) → re-assert withdrawn ops (staging verified worktree bytes) → preserve conflicts → refresh rules → prune → materialize → push blobs then own journal → reclaim materialized/pushed blobs after finish() commits → bounded PruneOldOps when opSyncActive"
    note for Session "The cycle OPENS by reading FoldMeta().MaxLamport from db/volume.db (plus Scan/Pull updates). Nothing falls behind a stale sync.json because fold_winners and fold_meta live transactionally with ops in SQLite; after mountJoining is resolved, st.Lamport absorbs MaxLamport. Derived AFTER `joining` is read, or a device whose first cycle crashed stops being a joiner and adoption changes"
    note for Session "Cold join over OpSyncer (st.AfterSeq == 0 and totalOps == 0 and !needForget): pullOpSyncer calls /sync/snapshot (SnapshotSyncer.PullSnapshot, falling back to /sync/pull?after_seq=0 on ErrSnapshotUnsupported), commits ApplySnapshotOps atomically (is_remote=1, AfterSeq=anchorSeq, SnapshotSeeded=true, PushedSeq/OwnMaxSeq/device_heads updated), then pulls /sync/pull?after_seq=anchorSeq. Above 10,000 total local ops, each sync can prune up to 5,000 while protecting pending paths, fold winners, the latest ignore put and monotonic device heads."
    note for Session "pull returns TWO lists: newly seen ops, and `gone` — ops a peer deleted from a journal this device had already applied. A peer cannot un-say what we already hold: stillHold re-signs each still-held put into OUR journal (reassertNote). Pull resumes at a byte offset by prefix-matching the local journal copy, so a peer's growing journal is read once"
    note for Session "Bounds and hardening applied throughout: sizeBound/pullBound cap a fetch against the op's declared size, maxPeerJournals caps how many peers one cycle reads, absorbLamport/tickLamport refuse an absurd peer clock and saturate instead of wrapping, safeMode masks a materialized file to 0777 &^ 0022 (no setuid/setgid, no group/other write), and safeDevice + os.SameFile keep a peer's device id from naming this device's own journal file"
    note for Session "Cycle is now a thin wrapper: cycleLocked does today's work under the volume flock, then firePostSync spawns the folder's post_sync command AFTER the lock drops, so a hook that runs a bdrive command starts working instead of blocking on the flock the cycle still holds. Splitting the body out is what makes that a property of the code rather than a rule every call site remembers"
    note for Session "logInbound records each materialized peer path BOTH ways — onto Result.Inbound for the post_sync hook (same process as the cycle) and onto the store's inbound spool for bdrive sync --hook (a later process). DrainInbound is destructive and single-consumer: the hook must never drain it"
    note for Session "Prune (bdrive forget / sync --prune, never the daemon) journals a delete for every replayed path the SHARED ignore rules exclude — the include scope is per-device and must never prune it"

    class Result {
        +LocalOps +PulledOps
        +Conflicts +Adopted +Pruned +Materialized
        +HeldDeletes int
        +ScanDuration time.Duration
        +ScanFull bool
        +Reverted []string
        +RetryPaths []string
        +Inbound []store.InboundEvent
        +Pushed +Offline +OfflineErr
        +ReadOnly +NoAccess +AccessErr
        +PushConflict +PushConflictErr +PushRetryAfter
        +RateLimited +RateLimitErr +RateLimitRetryAfter
        +UpgradeRequired +UpgradeErr
        +Reason() string
    }
    note for Result "Adopted counts the paths a JOINING device gave to the project (Cycle step 1b). A first cycle is a join, not an edit: a local file at a path the project already holds is demoted to lamport 0 (adoptNote), so the project's version wins on every device and no conflict copy is made — the local content stays journaled and pushed, which is what bdrive restore reads"
    note for Result "Inbound names the paths this cycle applied on a peer's behalf — what firePostSync hands the post_sync command as JSON on stdin. Empty on a scan-and-push cycle, which is why a local-edit-only cycle fires nothing"
    note for Result "Reverted names paths under a READ-ONLY FOLDER whose local edit this cycle put back from the hub, with the user's own version kept beside the file. Not a conflict: no op was written and no peer will ever see it, so it is a refusal, and bdrive sync names the files rather than counting them"
    note for Result "Offline / ReadOnly / PushConflict / RateLimited / UpgradeRequired / NoAccess are distinct outcomes: unreachable (Offline: retry + back off watch dial), push refused (ReadOnly: pull-only), journal conflict (PushConflict: 409 fail-closed push parking while pulling continues), rate limit (RateLimited: 429 Retry-After backoff keeping stream open), client too old (UpgradeRequired: 426 exponential backoff without stream churn), pull refused (NoAccess: pause, touch nothing)."
    note for Session "seqBase across all five op-minting sites (scan, mountJoining, conflictCopiesWithState, readopt, pruneOps) derives from max(ownMaxSeq, ownMaxLocalSeq, myOpCount) using store.OwnMaxSeq and /sync/pull own_max_seq, while st.PushedOps remains the 0-based count of local ops already pushed."
    note for Result "Reason() is accessReason(AccessErr): the hub's own sentence for a refusal, minus the wrapper chain, dropped unless it passes journal.SafeText. 'read-only' summarizes the STATUS CODE — the sentence is the only thing that tells a device-registration 403 from a project the user really is a reader on"

    class Filter {
        +Skip(rel) bool
        +SkipUp(rel) bool
        +PruneDir(rel) bool
        +AcceptRules(text) scope floor
        +RawIgnoreText() string
        +HasUpGuard() bool
    }
    note for Filter "ignore.go — .bdriveignore rules (incl. the managed `# bdrive scope` negation block written by init --only / bdrive scope) + a legacy .bdrive include list; Negated() is what makes sync --prune refuse on a scoped project. readRegularIgnoreFile fails closed on a non-regular policy: scans and queries stop until it is repaired, rather than dropping exclusions. Only a missing file means no local rules. walkFolder excludes symlinked policy files, and materializeFile refuses peer links there so a peer cannot install an invalid policy"
    note for Filter "Folder permissions are separate from shared ignore rules. Read-only folders are materialized normally and never journaled; dirty local entries are preserved before applying the project version or deletion, while clean peer updates create no sidecar. Regular sidecars retain the opened source's permissions, and identical reused copies only lose excess permissions. Denied folders are never materialized, even from retained own-journal ops. Revocation removes unchanged cached peer entries but leaves dirty local files and links in place without sidecars or journal ops"
    note for Filter "The rules are NO LONGER symmetric. Skip governs materialize (download); SkipUp governs scan (upload) and adds the accepted-rules floor from AcceptRules: a pulled rule that NARROWS applies in both directions, a pulled `!` that WIDENS applies only downward — so a teammate editing .bdriveignore can never start uploading a file this device had excluded. .bdriveignore itself is always exempt. underMountOnDisk asks config.IsMount about each ancestor, so the project boundary no longer depends on what this walk happened to discover"
    note for Filter "EscapeIgnore is compile's inverse (escapes the glob metacharacters, the negation and comment markers, and trailing whitespace) so bdrive forget writes a rule matching exactly that path and nothing else"

    class SyncState {
        +string Remote
        +string Device
        +Lamport +PushedOps +PushedSeq +AfterSeq +OwnMaxSeq +ConflictOpCount +Access
        +AccessReason
        +IgnoreAccepted +IgnorePulled
        +ReadOnly +Denied +ScopeTag +SnapshotSeeded
        +HeldDeletes map mount id to n
    }
    class Scoper {
        <<remote — optional capability>>
        +Scope(ctx) Scope
    }
    class Scope {
        +Tag string
        +ReadOnly slash-terminated prefixes
        +Deny slash-terminated prefixes
    }
    note for SyncState "Access/AccessReason are written ONLY by the leg that asked the hub — pull clears no-access, push records read-only or clears it. A cycle with no remote leg leaves the last answer standing, so the daemon's local-only ticks stop alternating 'read-only' / 'access restored' and bdrive status stops reporting healthy sync moments after a refused push"
    note for SyncState "ReadOnly/Denied/ScopeTag are the hub's folder-permission answer, PERSISTED so an unreachable hub keeps the last scope instead of widening to &quot;everything is writable&quot; and building a journal the hub refuses whole when it returns. A ScopeTag that moved means this account's view changed, so forgetPeerJournals drops every peer copy: the hub serves each peer journal filtered, and pull skips a journal that did not grow and otherwise resumes at a BYTE OFFSET — so a revocation would silently stop that peer being read forever"
    note for Scoper "In the PutSigner mold: a hub knows about folder permissions, a raw object store has no account to answer for and does not implement it. ErrNoScope (a hub too old to have them) means &quot;nothing is restricted&quot; and clears a stale list; a transport error means keep the last answer. sanePrefixes drops what the hub sends that this device will not act on — an empty prefix matches every path and would stop the device syncing its own work, silently"
    note for SyncState "store — IgnoreAccepted is the .bdriveignore scope THIS device consented to; IgnorePulled is the text a peer's version last wrote here. The pair is what tells a locally authored rule change from one that arrived over the wire. vouchedFloor seeds it once on upgrade: keep every exclusion, drop each `!` that no already-materialized path vouches for"

    class SafePath {
        <<internal/journal — one rule>>
        +SafePath(p) bool
        +SafeText(s) bool
    }
    note for SafePath "The single text/path rule for the whole repo, replacing three drifting copies. SafePath: relative, clean, no .., not absolute. SafeText: no C0/C1/DEL, no Unicode Cf format chars (bidi overrides, tag block), no U+2028/9 — applied to Note/Author/UserName too, since those are rendered. Both hub ingest doors and the CLI's own terminal output now answer to it"

    class ReservedPath {
        <<internal/config — one rule>>
        +ReservedDir(name) .git .bdrive
        +ReservedName(name) .DS_Store, tmp
        +AgentHookConfig(p) bool
        +AgentConfigDir(name) bool
        +ReservedPath(p) bool
    }
    note for ReservedPath "Case-and-trailing-dot folded, so `.BDRIVE.` is still reserved. AgentHookConfig names the files an agent EXECUTES (.claude/settings.json, .codex/*, .gemini, .hermes, .mcp.json at any depth) — a synced project must never be able to hand a teammate's agent new hooks. Deliberately its own list, not derived from internal/agenthooks: config imports nothing. AgentConfigDir answers about ONE segment, for init's mount-root gate: the reserved rule only sees segments BELOW a root, so mounting ~/.claude itself leaves settings.json a bare top-level file"

    class UnderRoot {
        <<internal/store — one rule>>
        +UnderRoot(root, p) bool
        +OpenRegularUnderRoot(root, abs)
    }
    note for UnderRoot "path.go — UnderRoot checks symlink-aware containment for materialized writes, the file:// backend, templates, scope files and init's BDRIVE_HOME gate. OpenRegularUnderRoot pins the mount root descriptor and walks every descendant with no-follow Openat calls; the leaf is nonblocking and descriptor-validated as regular. grep, stale, ignore rules and local-copy reads cannot follow a concurrently swapped parent outside the mount. Preservation reads source permissions from that descriptor and tightens reused copies through the opened descriptor. Symlinked mount roots remain valid. ErrNotRegular classifies leaf non-regular entries; the ignore loader propagates it as a fail-closed policy error"

    class walkFolder {
        +walkFolder(folder, filter, fn)
        +walkFolderPathsFast(folder, filter, roots, fastUnchanged, onWalkErr, fn)
        +syncsEntry(verdict) bool
        verdict: vSync vSymlink vSkipFile vDescend vPruneDir vNested
    }
    note for walkFolder "walk.go — the shared sync predicate for scan, Explain, Measure, SyncedFiles and Drift. syncsEntry accepts regular files and symbolic links; the walker classifies a symlink at .bdriveignore as skipped because sync policy must be regular-file content. walkFolderPathsFast adds an unchanged-cache shortcut when the mount's ignore fingerprint matches the last full scan"

    class Measure {
        +Measure(folder, include) files, bytes
    }
    note for Measure "walk.go — sizes what a FIRST sync would upload, for the oversized-folder warning bdrive init prints (1 GiB / 20k files). Filter-aware on purpose: a 40 GB repo whose bulk is already ignored measures as the few MB that really sync, so the warning fires on the folder nobody meant to share and stays quiet on an ordinary checkout. Advice only — an unreadable subtree is skipped, never fatal"

    class SyncedFiles {
        +SyncedFiles(folder, include, accepted) paths
    }
    note for SyncedFiles "walk.go — the mount-relative paths that sync, in walk order: what bdrive grep searches, so a .bdriveignore rule or a narrowed scope excludes a file from search exactly as it excludes it from sync. Deliberately NOT Explain, which countFiles every pruned dir — a grep in a repo with node_modules/ would walk it in full for a count it discards"

    class Drift {
        +Drift(folder, include, accepted, cache) added, modified, removed
    }
    note for Drift "drift.go — the local line in bdrive status: compares entry types and size+mtime fingerprints against the materialization cache. A link with a changed fingerprint counts as modified only when its target changed; a same-target touch stays quiet. Pure read: stores no blob, mints no op and never mutates the cache"

    class Explain {
        +Explain(folder, include, accepted) two lists
        +NotSyncedFiles(entries) int
    }
    note for Explain "`accepted` is SyncState.IgnoreAccepted, passed in rather than loaded: Explain opens no volume store, but it must install the same floor SkipUp uses or --explain would describe an upload set that never leaves. bdrive scope reads it best-effort and degrades to no floor"
    class Entry {
        +Path string
        +Files int
        +Nested bool
    }
    note for Explain "explain.go — bdrive scope --explain. Pure read: own Filter, no Session, no flock, no network. Collapses fully-excluded dirs to one counted line; nested mounts annotated, counted as zero (they sync via their own project)"

    class Store {
        -dir volume dir
        -db *dbHolder SQLite WAL w 1-conn and r 2-conn
        +Close() error
        +Checkpoint(mode) error
        +EnsureMigrated() error
        +PutBlob / PutBlobFileVerified / StageBlobFileVerified
        +MaterializeFileVerified / FindMaterializedBlob / OpenVersionContent
        +MatchingMaterializedBlobs
        +OpenBlob / HasBlob
        +PruneBlobsWithPolicy / RemoveUnreferencedBlob / EvictLazyBlobs
        +ScanBlobs / PruneBlobInventory / WinnersForBlobs / UnevictableBlobsAmong
        +BeginReconcile / MarkReconciled / ReplayPaths / ExistingSlots
        +CacheAt / Subtree / TracksPathOrDescendant
        +AppendOps / AppendRemoteOps / RebaseUnpushedOpsForSeq / ApplySnapshotOps
        +OwnUnpushedOps / OwnUnpushedCount / OpsForPaths / PruneOldOps
        +FoldMeta / MaxLamport / LookupWinner / ReplayFoldReadOnly / ReplayFold
        +PathDisplayTimes / DeviceJournalBytes / JournalStats / ListMountIDs
        +EvictPeerJournals / LoadPeerCursor / SavePeerCursor / DeletePeerCursor
        +IgnoreFingerprintMatches / SetIgnoreFingerprint
        +LoadCache / LoadCacheReadOnly / SaveCache / ApplyCacheDelta mountID
        +HasCache mountID
        +LoadSync / SaveSync / SyncStateEqual
        +SaveNote / LoadNote
        +LogRead / PendingReads / ClearPendingReads
        +LogInboundForMount / DrainInboundForMount
        +LoadSecrets / SaveSecrets mountID
        +Lock() / TryLock() / LockWithin() flock
    }
    note for Store "internal/store: ~/.bdrive/volumes/volume-id stores volume state in db/volume.db (0700 db/, 0600 sidecars, modernc.org/sqlite WAL with 16MiB writer + 2x2MiB reader page caches). blobs/ retains only unpushed own ops, unmaterialized active sibling needs, LatestIgnorePut, and bounded lazy LRU reads (Worktree-as-Store: materialized blobs are reclaimed after finish() commits and served from active worktrees via FindMaterializedBlob with SHA-256 verification). paused-mount-id, pulled, lock, and daemon.* stay lightweight volume files."
    class reconcileStamp
    class pruneCursor
    class prunePlan
    class worktreeSources
    Session ..> worktreeSources : batches missing files per cycle
    worktreeSources ..> Store : verifies active copies by hash
    Store ..> prunePlan : selects obsolete rows on a read snapshot
    prunePlan --> pruneCursor : rechecks progress before deleting
    class BlobInventory
    Store *-- reconcileStamp : last complete comparison per mount
    Store ..> pruneCursor : persists in fold_meta
    daemon ..> BlobInventory : scans present blobs once per cleanup
    Store ..> BlobInventory : checks candidates against protected versions
    note for reconcileStamp "Session consumes the stamp under the volume lock. Matching policy, fold and cache generations allow targeted reads of local, pending and pulled paths. Incomplete work forces a full comparison."
    note for pruneCursor "Keep every version of a path with a pending local edit. Recheck whole paths after push and paths added above the saved op ID. A generation gap or full batch forces a full eligibility check."
    note for Store "Store.Open upgrades the SQLite schema on a short-lived writer. EnsureMigrated streams legacy journals, mount state and spools into SQLite under the volume lock and archives them to legacy-v020.bak/ for seven days. Acquire the volume flock before SQLite BEGIN IMMEDIATE."
    note for Store "Zero-copy steady state: LoadCacheReadOnly returns an immutable cache_gen-stamped map and syncer commits cycle diffs via ApplyCacheDelta; FoldMeta + LookupWinner avoid loading 146k rows on steady-state cycles. HashFileVerified / StageBlobFileVerified / OpenBlob call FADV_DONTNEED on Linux before Close for >=256 KiB reads. gc --apply runs Checkpoint(TRUNCATE) and Store.Close() checkpoints and closes pools cleanly."

    class secretLog {
        <<syncer/secrets.go>>
        found map path to Findings
        dirty bool
        +scanBlob(store, rel, sum)
        +set / drop per path
    }
    note for secretLog "internal/secrets' six rules, run on the path EVERY file takes. Only on the branches that just called PutBlobFile — the cheap size+mtime path never re-reads a file — and it reads the BLOB, i.e. the exact bytes that were hashed and journaled, so a line number can never describe content no op captured"
    note for secretLog "WARN ONLY: the op is journaled and pushed exactly as before. Holding it would strand the file behind a false positive and break the cycle's degrade-to-offline posture. Persisted per path in the SQLite secrets table (db/volume.db) and saved in finish only when dirty — nearly every cycle scans zero files, so a whole-set rewrite would erase the warning seconds after it appeared. A save error is logged, never returned: advisory telemetry gets no veto over convergence"

    class Op {
        +Seq +Lamport +Time +Device
        +Author +User +UserName
        +Kind put or delete
        +Path +Blob +Base +Size +Mode +Note
        +Link symlink target, no blob
        +Session agent session, hook-set
        +Mtime when the file was written
    }
    note for Op "internal/journal — Less orders by (lamport, time, device, seq), capped at MaxValidLamport; Replay folds to LWW-per-path state in a single O(N) pass; ParseWithCheckpoints decodes large journals in parallel across newline-aligned chunks and records sparse byte offsets; each device writes only its own journal. Mtime is display-only (bdrive log shows it, falling back to Time) and never feeds Less or Replay. Session holds the same standing: set only by `bdrive sync --hook` (never by --note, which any member can spell), display/join-only, and the key History run cards group on — a note is forgeable, a session id is not"
    note for Op "Link (put only) marks a symbolic link: the target string verbatim and NO blob — the scan uses Readlink, never Open, so a link to ~/.ssh/id_rsa journals eleven characters and not one byte of the key. Replay carries it into FileState.Link; materializeSymlink recreates the link entry on peers and never resolves it; a link pointing outside the mount is an ordinary op that only the user's own filesystem ever follows. walkFolder answers vSymlink for it, so Explain, Measure and Drift see the same thing scan does"
    note for Op "Op now owns its own JSON: a Path that is not valid UTF-8 rides as a base64 `path_raw` sidecar and is restored only when the lossy form still matches, so one line can never name two different files on two readers. Less falls through to Kind/Path/Blob/Size/Mode, making the order TOTAL — two ops can no longer tie and replay differently per device. Parse skips an undecodable line and drops an unknown Kind instead of failing the whole journal"

    class Manifest {
        +V int
        +Size int64
        +Chunks []chunkRef h, n
    }
    note for Manifest "chunks.go — delta sync. Files over chunkThreshold (4 MiB) push as content-defined chunks (restic/chunker, fixed Rabin polynomial, 256K/1M/4M) under chunks/sha256 plus this manifest under manifests/file-sha — keyed by Op.Blob, so the JOURNAL FORMAT IS UNTOUCHED. pushChunked skips a chunk only when the remote CONFIRMS holding it (one Exists per chunk): three cheaper proxies — local basis, manifest existence, stored manifest content — each proved false or forgeable, and the code comment records why. A refused manifest (write-once 409, ingest 400) falls back to pushing the whole blob, so chunker parameters are not load-bearing. fetchChunked assembles from the manifest, sourcing unchanged chunks from the basis blob already in the local store (cache[path].Blob), verifying the whole against Op.Blob via PutBlobReader; any failure falls through to the whole-blob path, gated on Exists so a transient chunk blip does not trigger hub reassembly every tick. Local blobs stay whole — chunking exists only on the wire and in the remote"

    class Backend {
        <<interface>>
        +Put +Get +List +Exists +Close
        +ErrForbidden sentinel
    }
    note for Backend "internal/remote — client devices use the https:// hub backend (token from BDRIVE_TOKEN / settings.json); httpError maps 403 -> ErrForbidden, 409 -> ConflictError (ErrConflict + Retry-After), 429 -> RateLimitError (ErrRateLimited + Retry-After), and 426 -> ErrUpgradeRequired. Watch skips presence and comments SSE frames so only file/scope changes wake the sync daemon."

    class merge {
        <<internal/syncer, merge.go>>
        +tryMerge(path, mine, theirs, all) blob, ok
        +mergeText(base, a, b) out, ok via textmerge
        +commonAncestor(path, mine, theirs, all)
        +latestPut(path, blob, lists) op, ok
        -maxMergeBytes 4 MiB, UTF-8 only
    }
    note for merge "conflictCopiesWithState merges the losing op against the op that WON (latestPut: the greatest put holding the blob replay resolved to), fetching that blob first when it is not local. Lineage is never guessed from Base links. When the merge yields exactly the winner's bytes (merged blob == cur.Blob), the winner already holds both sides: another device or the hub merged first, so the cycle fast-forwards and writes no op. A real merge is journaled with Op.Base = the winning blob."
    class textmerge {
        <<internal/textmerge>>
        +Merge(base, a, b) out, ok
        +DiffHunks(old, new) []CharHunk
        +RetainsChanges(base, candidate, head) bool
        +IsText(b) bool
    }
    note for textmerge "Each side is diffed against the base with a Myers O(ND) line diff, so a side that touched several places yields several small hunks. Non-overlapping hunks apply independently (diff3). Overlaps resolve only for an identical edit, same-point insertions (ordered by content, never argument position), and one line both sides edited in different words (a token-level merge3). Everything else stays a conflict. DiffHunks gives minimal UTF-16 splices for a CRDT; RetainsChanges proves a later head still carries an earlier edit."

    class daemon {
        +Run(folder, scan, remote)
        +Start / Stop / Running
        +GlobalRunning / WakeSupervisor
        +GlobalLockPath / GlobalPidPath / GlobalLogPath
        +EnsureRunningBestEffort / EnsureRunningAsync
        +PruneVolumeBlobs(st, minAge, dryRun)
        -map~string, volumeWorker~ workers
    }
    note for daemon "When every active mount is lazy, PruneVolumeBlobs uses the same inventory for LRU eviction. It protects materialized, pinned, read-only, young and unpushed blobs and applies the smallest active cache budget."
    note for daemon "PruneVolumeBlobs is the one local-blob GC: the worker runs it every 10 min under TryLock, bdrive gc runs it (dry run by default) under LockWithin. It keeps mount caches, the current fold, and everything past the push cursor, so it only ever drops a local copy of a version the hub holds; restore re-fetches it"
    note for daemon "One detached bdrive daemon run supervisor per machine/user session. Holds BDRIVE_HOME/daemon.lock, with daemon.pid and daemon.log beside it. Reconciles valid, unpaused mounts into one worker per volume; exits cleanly when no active volumes remain"
    note for daemon "init, resume, sync, status &lt;folder&gt; and agent sync hooks start or wake the supervisor for unpaused projects. A binary fingerprint change replaces the old supervisor. Hook self-heal is asynchronous"

    class volumeWorker {
        -string expectedRemote
        -context.CancelFunc cancel
        -chan wakeCh
        -chan done
    }
    note for volumeWorker "runVolumeWorker cycles all enrolled worktrees sharing volDir and holds volumes/volume-id/daemon.lock; daemon.pid and daemon.log stay per-volume. Re-reads config each tick, promotes a live sibling or exits without deletes if a folder vanishes. A changed remote ends the worker"
    note for volumeWorker "bdrive stop pauses the selected mount; stop --all pauses every enrolled project on the device. When no active sibling remains, its worker releases the volume lock; other projects keep running. The global and volume flocks form the Dual-Lock scheme"
    class localFolderWatcher {
        -chan wake
        -chan err
        +close()
        +take(root) localWatchBatch
        +fence() sequence
        +suppress(root, fence, keep)
    }
    note for localFolderWatcher "The watcher accumulates bounded per-mount events, coalesces paths, prunes reserved/nested/ignored directories, and evaluates echo suppression outside pendingMu without loading the state cache when no pre-fence events are pending. Child ENOENT during recursive setup triggers candidate rebuild (releasing the prior watcher first on EMFILE/ENFILE/ENOSPC) and full-scan fallback when roots still exist; ENOSPC watcher exhaustion is retried with 1m/2m/5m/10m backoff and duplicate errors are logged once. Missing roots, closed channels, overflow and other backend errors remain fatal."
    volumeWorker --> ScanHint : routes per-mount event batches
    ScanHint ..> localFolderWatcher : batch source
    note for Session "Concurrent edits to different parts of one text file MERGE now instead of forking. conflictCopies tries a three-way merge first (merge.go): the common ancestor is the greatest op for that path ordered before BOTH sides, which the journal already holds. It declines far more than it resolves — no ancestor, non-UTF-8 or NUL, over 4 MiB, an unreadable blob, or two different rewrites of the same words all fall through to exactly the conflict copy that existed before, because a machine guessing between two rewrites of one sentence is how people lose work quietly. Only non-overlapping hunks (or, within one line, non-overlapping words) are ever taken, and every tie is broken by content, which makes merge(base,a,b) equal merge(base,b,a) — the property that lets two devices each observe the same concurrency and merge independently without pushing different blobs. Result.Merged is counted apart from Result.Conflicts: a merge is work the machine finished, a conflict is work it handed back. An EMPTY version never forks and never keeps a path: an empty loser is not preserved at all, and content that lost to an empty winner is put back at the real path (keptOverEmptyNote, counted as Merged) — a truncated save or a failed read written back is almost never an edit anyone meant, and a copy beside an empty file leaves the reader the empty one"

    note for volumeWorker "remote.Watcher wakes a remote cycle when a peer pushes, reducing arrival latency from about 10s to 1s. A live stream stretches polling to remoteInterval x watchedPollFactor (5m by default); losing it restores remoteInterval on the next tick. Token changes and offline cycles drop the stream (offline sets nextWatch = watchRetry so /events does not churn every 10s). Failed or ended dials back off for watchRetry (1m, or Retry-After on 429 / 15m on 426), including an older hub's 404. 409 PushConflict parks push retries fail-closed for the unchanged local ConflictOpCount/head (unparking only when local unpushed ops change or manual bdrive sync runs) while keeping SSE and pulls flowing. 429 RateLimited and 426 UpgradeRequired apply remote backoff without tearing down the backend or Watch stream. Periodic polling still bounds silent stream failure."
    class pulledVouch {
        -[]string mounts
        -remote.StreamLiveness stream
        passed / withdraw / streaming / renew
    }
    note for pulledVouch "Keeps the volume's pulled marker (store.MarkPulled: pid + mounts) honest for the agent hooks: written after a tick that pulled every mount (passPulled, with no announcement queued), renewed every 5 s while the hub's change stream is alive (remote.StreamLiveness: any frame, keepalives included, within 30 s), withdrawn on a peer announcement, a failed remote pass, or worker exit. Renewal is what covers the stream-paced polls, which are minutes apart"
    volumeWorker *-- pulledVouch : vouches for the agent hooks
    note for volumeWorker "A healthy local watcher gets a 5m safety scan. When it is unavailable, local fallback polling adapts to the last full scan duration (up to 1m, with a 15x multiplier) while remote polling and SSE wakes remain on their independent cadence. Changes to Include or .bdriveignore rebuild the watcher before the next wait."
    class rawWatcher {
        <<interface>>
        +Add(dir) error
        +ForgetPrefix(prefix)
        +Recursive() bool
        +Events() chan Event
        +Errors() chan error
        +Close() error
    }
    class fanotifyRaw
    class fseventsRaw
    class fsnotifyRaw
    volumeWorker --> localFolderWatcher : local filesystem wake and safety fallback
    localFolderWatcher *-- rawWatcher : active backend
    fanotifyRaw ..|> rawWatcher : Linux primary
    fseventsRaw ..|> rawWatcher : macOS primary
    fsnotifyRaw ..|> rawWatcher : fallback / default
    note for localFolderWatcher "Platform backends prefer unprivileged fanotify (FAN_REPORT_DFID_NAME) on Linux with fsnotify/inotify fallback, FSEvents on macOS with fsnotify/kqueue fallback, and fsnotify on other platforms. Unsupported or resource-exhausted backends fall through the chain; a healthy backend is still only an accelerator over safety polling."
    localFolderWatcher ..> Filter : PruneDir on watched trees

    Session --> merge : before a conflict copy
    merge --> textmerge : the line merge itself
    Session --> Store : volume state
    Session --> Backend : pull and push
    Session --> Manifest : chunked push and pull, files over 4 MiB
    Session --> Filter : SkipUp on scan, Skip on materialize
    Session --> walkFolder : scan
    Explain --> walkFolder : same predicate
    Drift --> walkFolder : same predicate
    Drift --> Filter : own fresh instance
    SyncedFiles --> walkFolder : same predicate
    SyncedFiles --> Filter : own fresh instance
    Measure --> walkFolder : same predicate
    Measure --> Filter : own fresh instance
    Explain --> Filter : own fresh instance
    Explain ..> Entry : not-synced lines
    walkFolder --> Filter : SkipUp / PruneDir / addNestedMount
    Session --> secretLog : scan flags, finish persists
    secretLog --> Store : reads the blob/sample, persists secrets in db/volume.db
    Session ..> Op : commits, replays
    Session --> Result
    Store o-- Op : SQLite ops + fold_winners
    Store *-- SyncState : sync_state in db/volume.db
    Session --> SyncState : reads the floor, records what it accepted
    Scoper <|.. Backend : the hub backend answers, a raw bucket has no account to answer for
    Session ..> Scoper : loadScope, once per cycle before scan
    Scoper ..> Scope : tag + readonly + deny prefixes
    Scope ..> SyncState : persisted, so an unreachable hub never widens
    SyncState ..> Filter : AcceptRules(IgnoreAccepted)
    Session ..> SafePath : every path and note, in and out
    Session ..> UnderRoot : materialize writes and deletes
    walkFolder ..> ReservedPath : never-sync set
    Session ..> ReservedPath : neverSync = unsafeRel or reserved
    daemon *-- "0..*" volumeWorker : workers keyed by volDir
    volumeWorker --> Session : one Cycle per tick
```

## CLI commands, device state, and the opt-in gate

```mermaid
classDiagram
    direction LR

    class Commands {
        init login logout
        sync stop(--all) scope grep stale forget status log
        restore url share comments export import
        web desktop daemon hooks read-log
        resume autostart mcp bug
        lazy pin unpin cat ls gc
    }
    note for Commands "On-demand files: lazy / pin / unpin edit the per-device Lazy block of .bdrive/config.json (init --lazy sets it before the first download). cat / ls and the local stdio `bdrive mcp` (no subcommand; mcplocal.go) share projectView: findProject, the volume store, syncer.Index, and Session.Open — never ResolveMount, never a lock. mcp tools mirror the hub MCP's names; comments/comment (mcpcomments.go) proxy to the hub's comment API with the device token and print through webapp's shared FormatComments/CommentResult, never caching a thread. history and restore use SessionLogEntries (hub HistoryClient + unpushed local ops, local fallback); mcp restore reads bytes via Session.OpenVersionBytes (OpenBlob, verified worktree via FindMaterializedBlob, or hub). write/edit/restore are a real compare-and-swap: the 'current' read fetches a lazy file's hub version first (so a concurrent edit merges), Session.Writable refuses paths that would never sync (ignored, read-only, denied, nested project), and put swaps the staged file in atomically (renamex_np RENAME_SWAP / renameat2 RENAME_EXCHANGE) UNDER THE VOLUME FLOCK, checks what it displaced and swaps back on a mismatch. Before the swap it QUARANTINES its bytes (Store.LoadQuarantine/SaveQuarantine in db/volume.db; the scan never journals a file whose content is a quarantined sha, and any other content there syncs and ends the entry), releasing only on a known-safe outcome — so a failed swap back or a crash leaves the refused bytes on disk but never synced, and nothing is ever written over the path to undo it; a displaced inode is never unlinked (kept in .bdrive/displaced, surfaced as a visible *.bdrive-mcp-late-* file if written after the swap). No atomic exchange = no overwrite. Session.Open serves disk only for files this device would upload, else the journaled version. grep and the mcp grep add lazyGrep after the local pass: the blob cache for held versions, then remote.Grepper pages for the rest, with stderr/bracket notes for what was not searched. grepLocal scans working files in parallel batches, emitting in path order"
    note for Commands "bug (bug.go) and the local mcp's report_bug tool build a prefilled GitHub new-issue URL from version, GOOS/GOARCH and the last 50 lines of the project's worker daemon.log (else the supervisor's), redacted before each line is capped, oldest lines dropped to fit the URL. No network call: the human opens the link and submits"
    note for Commands "mcp list / mcp revoke &lt;id&gt; is the terminal half of the hub's Connected agents page — the same /api/mcp/grants routes, reached with the saved device token. A revocation is a security control, so it must not depend on a browser being available"
    note for Commands "desktop is hidden and spawned by the BearDrive Desktop app: a loopback-only webapp.Server over this machine's volume stores (Desktop:true ⇒ PermRead for everyone), with sync control, sign-in and onboarding under /api/desktop/*. volumesBackend serves DeviceJournalBytes / JournalStats from db/volume.db and resolves blobs via OpenBlob with FindMaterializedBlob worktree fallback, closing opened stores on shutdown. desktopAuth (desktop_auth.go) gates the whole mux inside loopbackHostOnly: this launch's token (from the app on stdin, or self-drawn when run by hand) as a Bearer header or the HttpOnly SameSite=Strict cookie that GET /desktop/auth swaps a one-time code for; only that swap and the HMAC-signed raw-frame route pass without it. GET /desktop/link (desktop_link.go) is where the Tauri shell sends every beardrive://&lt;project-id&gt;/&lt;path&gt; link: parseDeepLink refuses any query, fragment, port, userinfo, non-project host, dot/empty/backslash/NUL segment, then a connected project redirects to the hub-identical view path and any other shows a not-connected page with an Open in browser link; the swap's next= carries only a /desktop/link path, for a window opened by a link. A page that has finished loading gets the link in-app instead: the shell evals window.__bdriveOpenLink, the SPA asks /desktop/link with Accept: application/json ({view} or {web}) and moves through its router, so a link never reloads a window with unsaved editor text."
    note for Commands "desktopRoutes classifies every per-project hub route as local (with a required reason) or proxied, and desktopHandler REGISTERS FROM IT — so &quot;classified as proxied&quot; and &quot;actually proxied&quot; cannot drift. It exists because the desktop mux falls through to a local server, which makes forgetting a route invisible: the local registry answers plausibly and wrongly. TestDesktopRoutesClassified fails on any hub route not listed, reading the hub's own list from webapp.APIRoutes. A websocket upgrade (the /ycollab co-editing room) goes through proxyHubSocket, an httputil.ReverseProxy that hands the connection over, refuses a cross-origin Origin, and presents the device token without the browser's Origin or cookies"
    note for Commands "comments lists the hub's review threads (GET /api/p/&lt;id&gt;/comments) and acts on them (reply / resolve / reopen, any unique id prefix). The one thing it adds over the API is LOCAL: locateQuote finds each thread's quoted text in this device's copy of the file — both sides reduced to what survives rendering (no whitespace, markdown emphasis characters or tags, entities decoded, case folded), the occurrence whose recorded prefix/suffix agree best wins — and prints path:line, so an agent goes straight to it. Every comment string is reviewer-authored and goes through safeField line by line"
    note for Commands "cmd/bdrive — thin cobra layer; init is the front door (one command: login + hooks + sync + link), stop pauses. status uses LoadCacheReadOnly, OwnUnpushedCount(dev, PushedSeq), and MaxLamport; log and restore use SessionLogEntries (restore checks LookupWinner); gc --apply calls PruneVolumeBlobs (Worktree-as-Store policy) + Checkpoint(TRUNCATE) + Store.Close."
    note for Commands "grep searches file CONTENTS in the working folder via syncer.SyncedFiles — LoadProject not ResolveMount (a read must not enroll the device), no session, no flock, and the volume store is opened only if it already exists, so a search creates nothing. Exit 1 on no match is a status, not an error (errNoMatch + SilenceErrors). stale copies that whole posture and swaps the predicate: it extracts path-shaped references from synced markdown, keeps only the ones resolving into the SyncedFiles set, and flags a doc whose reference was written later. It dates a path from st.PathDisplayTimes() in db/volume.db, not os.Stat — materialize stamps a peer's file with this device's mtime, so mtime comparison reports nothing on a freshly cloned machine — taking the max clamped DisplayTime per path across fold_winners and retained ops, which drops a forged future stamp instead of dating that path to year 1. Unlike grep it exits 0 either way: advisory output, not a gate"
    note for Commands "Every peer-authored string status / log / whoami print goes through safeField first — a teammate's file name is attacker-controlled text landing in your terminal, and an escape sequence there rewrites the line above it. grep runs BOTH the path and the matched line through it — a matched line is a teammate's file content, the widest version of that surface. login now does PKCE on the loopback callback (no compat arm) and both its client and init's refuse to follow a redirect off the hub's origin with the device token attached"

    class Templates {
        <<internal/templates>>
        go:embed all:files — docs, wiki, para, skills
        List / Get / Names
        WriteTo(dir) skips existing paths
    }
    note for Templates "The embed directive is `all:` — a plain pattern drops dot-prefixed paths silently, and the skills template IS .claude/skills/<name>/SKILL.md. init --template <name>: refused with --only and on an unknown name BEFORE any write. The hub seeds at creation (the CLI creates through POST /api/projects), so WriteTo runs only as the fallback for a hub too old to know the field, and in an already-initialized folder — the agent's post-init path. Skipping existing paths is what makes a double-seed a no-op"

    class syncBlocked {
        <<gate>>
        enrolled in mounts.json?
        volume not paused?
    }
    note for syncBlocked "cmd/bdrive/helpers.go — sync, sync --hook, and read-log must pass it; reads the registry WITHOUT ResolveMount's enrolling self-heal. Hook mode fails silent; plain sync errors with a bdrive init pointer"

    class openSession {
        mustProject → ResolveMount
        store.Open + remote.Open
    }
    class startSync {
        enroll + clear paused
        initial Cycle
        daemon.Start
    }
    note for startSync "cmd/bdrive/sync_run.go — init's engine; the ONLY enroller and the only thing that resumes a pause"

    class Project {
        +ID stable mount id
        +Volume +Remote
        +Include legacy, read-only
        +PostSync local hook command
        +Lazy enabled, threshold, cache_max, pinned
        +DeleteLimit large-delete hold, 0 = 20, negative = off
    }
    note for Project ".bdrive/config.json — travels with the folder (git clone, copy); presence alone is NOT consent to sync"
    note for Project "PostSync is a shell command this device runs after a cycle applies peers' changes. It lives here and ONLY here: .bdrive is in ReservedDirs and never syncs, so no hub and no teammate can put a command on someone else's machine. The daemon re-reads this file every tick, so an edit takes effect without a restart"

    class Workspace {
        .bdrive/workspace.json
        +Kind = "workspace"
        +Projects path + id
        +HasManifest(dir) stat only
        +IsWorkspaceRoot(dir) READS
        +DesignateWorkspace / UndesignateWorkspace
        +RefreshWorkspace / RefreshWorkspaceOf
    }
    note for Workspace "internal/config/workspace.go — a folder that HOLDS projects rather than being one; the desktop app writes it at the folder you connect, the CLI never creates one. An INDEX, never a source of truth: identity stays in each project's own config.json, so a wrong or stale entry costs nothing and every daemon start rewrites the list from what is on disk. Deleting the file un-roots the folder"
    note for Workspace "The blocking boundary is the whole design. HasManifest is a STAT and can be called anywhere; IsWorkspaceRoot OPENS the file and can block forever on a FIFO, a dead network mount, or a TCC prompt with nobody to answer. So IsWorkspaceRoot has exactly ONE production caller — RefreshWorkspace — whose only caller is the daemon's goroutine, where blocking is affordable. Everything on a hot path (init, share, the agent hook guard) uses HasManifest. The read is bounded to 1 MiB anyway"
    note for Workspace "The manifest is workspace.json, NOT config.json with a kind field: the agent hook guard walks up looking for .bdrive/config.json to decide 'am I in a project', and a root carrying that name would answer yes for every folder beside it. It lives under .bdrive, which is in ReservedDirs, so it never syncs at any depth. A root is never a mount — LoadProject rejects the workspace kind, and init refuses both a root and a folder containing one"

    class MountRegistry {
        mounts.json
        id → Path Volume Remote
        + Dev + Ino directory identity
        +ResolveMount read and self-heal
        +EnrollMount writes the row
        +ValidMountID(id) bool
    }
    class MountInfo {
        +string VolumeID
    }
    note for MountRegistry "ResolveMount and EnrollMount are now two gestures, not one. ResolveMount NEVER creates a row: it self-heals the path only when Dev/Ino prove it is the same directory (a move), so a COPY of a project folder no longer silently enrolls itself as the original and starts writing that project's journal — it errors and points at bdrive init. EnrollMount is ResolveMount plus the write, and startSync is its only caller. ValidMountID keeps a hand-edited id out of a filesystem path (it names a directory under BDRIVE_HOME)"
    class Device {
        device.json
    }
    class Settings {
        settings.json
        server + token + account + signed_out
    }
    note for MountRegistry "internal/config — per-device state under BDRIVE_HOME, which Home() now absolutises and ensureHome() creates 0700 (and tightens if an older version left it 0755): device.json, settings.json and every volume live there"

    class AgentHooks {
        Detect / Install / Uninstall / Registered
        ConfigPath = USER config
        turn-start: sync --hook
        post-edit: sync --defer --note
        post-read: read-log
    }
    note for AgentHooks "internal/agenthooks — registers per-platform hook commands (claude, codex, gemini, hermes) in each platform's USER config, once per machine; they fire in every folder, every turn, and no-op outside mounts"
    note for AgentHooks "Beside a daemon that vouches for the mount the sync hooks skip their cycle (a full walk on every turn and edit): sync --hook drains the inbound spool and reads secret findings, sync --defer only saves the note. Vouching = daemonCurrent: the hook takes the volume lock within 5 s (store.LockWithin, so a cycle in flight finishes first) and, holding it through its reads, finds the pulled marker under 15 s old, written by the pid holding the daemon lock, listing its mount. Otherwise both run a full cycle, except for mounts below the session folder (syncTargetsBelow: a home folder or repo root above them), which they never cycle and leave to the daemon (EnsureRunningAsync); --defer refuses --prune"
    note for AgentHooks "config.AgentHookConfig is the OTHER half of this story and deliberately NOT this package: it names the files an agent READS hooks from, so sync refuses to carry them. A teammate must never be able to push .claude/settings.json into your mount and have your next turn run their command. The two lists are kept apart on purpose — one is what we write, one is what the agent executes — and internal/config imports nothing to say it"

    class PausedMarker {
        volumes/id/paused
        volumes/id/paused-mount-id
    }
    note for PausedMarker "set by bdrive stop, cleared only by bdrive init (startSync)"

    class Autostart {
        Install / Uninstall / Installed / Path
        launchd | systemd | HKCU Run
        ErrUnsupported (BSD, no-systemd)
    }
    note for Autostart "internal/autostart — ONE login unit per machine that runs `bdrive resume`: darwin a LaunchAgents plist (RunAtLoad, no KeepAlive), linux a systemd user unit + its default.target.wants symlink (needs sd_booted), windows an HKCU Run value. Writes the registration only — never launchctl/systemctl/schtasks"

    class GlobalDaemonLock {
        BDRIVE_HOME/daemon.lock
        BDRIVE_HOME/daemon.pid
        BDRIVE_HOME/daemon.log
    }
    note for GlobalDaemonLock "Held for the supervisor process lifetime. GlobalRunning checks the flock; WakeSupervisor sends SIGHUP to its recorded PID. No active volumes means a clean exit"

    class DaemonLock {
        volumes/volume-id/daemon.lock
        volumes/volume-id/daemon.pid
        volumes/volume-id/daemon.log
    }
    note for DaemonLock "Held for the volume worker lifetime. Running(volDir) checks the flock. Start waits for the worker lock; stopping a project reconciles workers instead of killing their shared process"
    note for DaemonLock "Liveness comes from the flock, never daemon.pid. The PID used for signalling is stored inside the held lock and cleared on release. Lock files use O_NOFOLLOW. The kernel releases both lock levels on process death or reboot"

    Commands --> Autostart : autostart install/uninstall (init runs install automatically)
    Autostart ..> Commands : login runs `bdrive resume`
    Commands --> daemon : Start / Stop / Running and self-heal
    daemon --> GlobalDaemonLock : supervisor owns
    volumeWorker --> DaemonLock : worker owns
    daemon --> MountRegistry : discovers valid unpaused volumes
    daemon --> PausedMarker : reconciles active workers
    startSync --> daemon : starts or wakes supervisor
    Commands --> AgentHooks : hooks install/uninstall (init runs install automatically)
    AgentHooks --> Commands : runs sync and read-log
    Commands --> syncBlocked : sync and read-log gate first
    syncBlocked --> MountRegistry : reads only, never enrolls
    MountRegistry *-- MountInfo : rows
    syncBlocked --> PausedMarker : Paused check
    Commands --> openSession : after the gate
    openSession --> MountRegistry : ResolveMount — self-heal only, never enrolls
    Commands --> Templates : init --template (seed) / init resume (agent's post-init path)
    Commands ..> ReservedPath : init refuses an AgentConfigDir mount root
    Commands --> startSync : init
    startSync --> MountRegistry : EnrollMount — the only writer
    startSync --> PausedMarker : clears
    Commands --> PausedMarker : stop sets
    openSession ..> Project : loads
    openSession ..> Device : identity
    openSession ..> Settings : account and token
    Commands ..> Workspace : init refuses a root, desktop onboarding designates one
    volumeWorker ..> Workspace : RefreshWorkspaceOf, the only manifest reader
    Workspace ..> Project : indexes them, never owns their identity
```
