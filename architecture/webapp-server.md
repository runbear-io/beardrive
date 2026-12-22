# `bdrive serve` server — class diagram

Source of truth: `internal/webapp` (server, services, persistence) and
`internal/remote` (storage backends). Reflects the code as of this commit;
update this file in any PR that changes these types or their relationships.

## Server core, sources, and services

```mermaid
classDiagram
    direction LR

    class Server {
        +Source Source
        +Volume string
        +Root remote.Backend
        +Projects *ProjectDB
        +Device Identity
        +Refresh time.Duration
        +Upload UploadConfig
        +Auth AuthProvider
        +Devices *DeviceRegistry
        +Shares *ShareDB
        +Reads *ReadLedger
        +Dir Directory
        +Quota QuotaProvider
        +Billing func(email) (plan, url, ok)
        +Analytics AnalyticsConfig
        +ShareRPM int
        +TrustProxy bool
        +Desktop bool
        +DesktopMe func() (email, name)
        +DesktopDevice func() name
        +ReportRead func(project, path)
        +MCP *MCPAuth
        +Data *DataIndex
        +Ops *OpStore
        +Revision string
        -apiMux the bare API mux, re-entered by MCP tools
        -vols per-project volume cache
        -grants reservation ledger
        -resGen uint64
        -grantSweepOnce sync.Once
        -routes what Handler registered
        -frameKey frame-token HMAC key, loaded from Root
        -wikiLinkCache sync.Map (blob sha -> bool)
        -wikiLinkCacheCount atomic.Int64
        +Handler() http.Handler
        +headBlob(ctx, volume, path) (sha, ok)
        -handleDir() GET {prefix}dir, PermRead (paginated listing, 304 ETag)
        -handleResolve() GET {prefix}resolve (?stat=1 extended status + ancestors)
        -handleSearch() GET {prefix}search, PermRead (fzy-ranked SQL + DirSource search)
        -handleSummary() GET {prefix}summary, PermRead (file_count, conflicts, fresh_dirs)
        -handleInsights() GET /api/p/{project}/insights, PermRead (reads + staleness)
        -handleRender() / -renderVersion() / -attachWikilinks() HTML + resolved wikilinks map
        -pathLocks sync.Map (one mutex per project+path)
        -comments *commentCache (comments.go)
        -collabMu sync.Mutex
        -collabBG context.Context
        -collabCancel context.CancelFunc
        -collabClosing context.Context (only during Close)
        +StartRolloutWatcher(ctx)
        +Close(ctx) error
        -trackRolloutTraffic(next) real-traffic heartbeat + rollback clear
        -drainState() / -setDraining(on) reversible drain signal
        -collabContext() process-lifetime context
        -collabHookContext() closing caller or process context
        -handleYCollabSync() POST {prefix}ycollab/sync, PermWrite
        -syncDurable / awaitDurable(ctx, room, text, synced) sha, snapFailure
        -mergeStaleUpload(w, r, v, path, base, head, tmp, size) handled, now
        -moveDocLive(ctx, room, text, to, sha, filed, recompute)
        -parkStaleUpload / stepConflictCopy(w, r, v, up, path, tmp, size, blob, billed) handled
    }
    class recordingMux {
        <<http.ServeMux wrapper>>
        +HandleFunc / Handle record then delegate
        +APIRoutes() []string
    }
    class gzipWriter {
        <<http.ResponseWriter wrapper>>
        +WriteHeader(code) decides once
        +Write / Flush / FlushError / Unwrap
        -compressible(contentType) allowlist
    }
    note for gzipWriter "Everything the viewer serves went out raw to browsers that asked for gzip on every request: a 1.65 MB tree that is 148 KB compressed, a 1.34 MB script bundle that is 431 KB. Outermost in Handler, so it covers what authGate and the rate limiter write themselves. Content types are an ALLOWLIST — an unknown type is left alone rather than compressed hopefully, and everything already compressed is binary with a type of its own. What it refuses to touch is the interesting part. /events and text/event-stream: excluded outright in gzipResponses (suffix /events) AND flushingGzipWriter implements FlushError() delegating via http.ResponseController so broken-pipe flush errors are never swallowed (preventing 45m streamMaxAge leaks), while Flush AND Unwrap keep refuseUnstreamable honest. /store/*: skipped by PATH, not merely when a body is already encoded — syncer.pull skips a journal that did not grow and then resumes at a BYTE OFFSET, so a length meaning anything other than bytes-on-this-socket re-downloads forever. 206/Content-Range: skipped, since a range is an offset into the plaintext and http.FileServerFS answers ranges for the embedded assets. Content-Length: kept as X-Uncompressed-Length, because the file viewer decides too-large-to-render BEFORE reading the body (useBlob.ts) and compressing would have silently disarmed that. serveUntilSignalled (cmd/bdrive/web.go) configures http.Protocols with HTTP/1.1 and unencrypted HTTP/2 (h2c) enabled."
    note for Server "writeJSONCached is writeJSON for a response worth revalidating rather than re-sending: dir and heat carry an ETag over the encoded state/bytes plus Cache-Control: no-cache, and answer If-None-Match with a bodiless 304."
    class desktopRoutes {
        <<cmd/bdrive/desktop.go>>
        routeLocal: /dir, /search, /summary, /resolve, /sync/snapshot
        routeProxy: /insights
    }
    recordingMux ..> desktopRoutes : TestDesktopRoutesClassified classifies every {project} route
    note for recordingMux "Exists for one caller: cmd/bdrive/desktop.go must classify every per-project route this hub serves, because a route it does not know falls through to local state and answers plausibly and WRONGLY. That has shipped twice. Recording beats parsing server.go: the per-project block builds patterns at runtime by concatenating a prefix, so a source scanner would silently miss exactly the routes it is meant to police."
    note for Server "handleDir / handleResolve?stat=1 / handleSearch / handleSummary / handleInsights implement paginated browsing, rich path/NFC/case/move resolution, fzy-ranked search, freshness badges, and read-staleness insights with 3-mode parity across Hub S2 (OpStore), Desktop local volumes, and DirSource (the legacy /tree endpoint and Node tree builder have been removed). handleRender, renderVersion, and POST {prefix}ycollab/sync?render=1 keep RenderMarkdown pure (shares untouched) and attach a permission-filtered wikilinks map via OpStore.ResolveWikilinks or snapshot paths; renderETag switches between w0 and w1-<vis>-<seq>-<rev> using Server.wikiLinkCache for pre-open 304 fast paths."
    note for Server "upload/content is CONDITIONAL when the caller asks. A browser sends If-Match carrying the sha its buffer was read at (the ETag the read already returned), and a mismatch is a 409 carrying the sha that replaced it — because the alternative, taking the body wholesale, is what two browsers holding different documents did to each other every few seconds when one of them lost the co-editing relay: six characters typed by one editor gone, no conflict copy, no warning. The relay is gone and those two browsers now share one document, so that particular divergence cannot recur — but this door still guards the file against every writer that never touches a CRDT at all: an agent, the CLI, a device syncing. A stale base carrying the SAME content is not a conflict, it is a late arrival, and answering it 409 made the editor park copies of text nobody disputed. Optional by design: a caller that sends no If-Match gets the old behaviour. MCP write (given a sha) and edit (always) send one, so the agent door and the editor share this one precondition and this one lock. The check and the write are serialized per path (lockPath), or both halves of a simultaneous save pass a check that the other invalidates and the second still erases the first; a lock holds one process, so on a journal-backed source the base also rides into appendOpsIf (commitBase). The sha reported back is READ BACK, never the content sha just uploaded: a DirSource identifies a file by mtime and size, so handing the caller what it sent would hand it a value the next comparison could never match, and every save after the first on `bdrive serve --dir` would be parked as a conflict copy."
    note for Server "Close publishes its caller context and cancels the process-lifetime collab context BEFORE snapshotting or taking leaseMu. Renewers, snapshot timers, writer waits and park retries capture the process context when created; OnLoad combines it with the request context. Explicit shutdown snapshots and lease release use the independent caller context, so a healthy tail is still written. Storage helpers carry the selected context through file reads, history/head, seed claims and upload CAS; an expired lease release leaves storage to expire by TTL."
    note for Server "ReportRead is the desktop's read seam, dead on a hub. The sidecar keeps no ReadLedger and answers the viewer routes locally, so a person reading in the Mac app reached no ledger at all while the same file in the web app counted. The hook hands each viewer read to the sidecar, which forwards it to the project's own hub as HUMAN traffic — routing it through the agent report route instead would have filed a person's browsing as a device's."
    note for Server "Desktop marks the loopback sidecar posture (`bdrive desktop`), NOT a hub: the server fronts this machine's own volume stores. It is set in exactly one production place — cmd/bdrive/desktop.go — so on a deployed hub it stays false and both branches below are dead code, leaving /api/config byte-identical to a hub without it. DesktopMe supplies `me` from the device's saved sign-in (settings.json), a func because the tray can change it at runtime; the desktop has no AuthProvider. Signed in, desktop /api/config also sends comments:true (comments stay on the hub; the sidecar proxies their routes) and device_name from DesktopDevice, so the app can tell this Mac's sync conflict copies from another device's"
    note for Server "clientIP is a METHOD now, not a package func: X-Forwarded-For is honored when the PEER is loopback/private (the operator's own proxy) or TrustProxy is set, and then only its LAST hop. Every caller that gates on an IP — the auth rate limiter, /s/*, device rows, share telemetry — goes through it, so a client-supplied header cannot forge the identity a limiter counts"
    note for Server "mergeStaleUpload settles a conditional PUT {prefix}upload/content whose If-Match base lost a race: base, the head that replaced it and the incoming bytes are merged three ways (textmerge.Merge), and the result is written held to that head. Every conditional put now records the version it was held to in Op.Base (commitIfBase), so a device merging against it finds the ancestor without guessing. Text only, under maxUploadMergeBytes (4 MiB), never for a room's own write (X-Bdrive-No-Merge), merged again up to three times if the head moves during the append. A retried write whose bytes already landed (landedAfter) and that the head still carries (textmerge.RetainsChanges) is answered as done instead of merged twice. Only the same lines rewritten two ways still return 409. MCP write and edit reach the same door: a stale sha that names a real older version (staleShaError) becomes the base instead of a refusal."
    note for Server "POST {prefix}ycollab/sync merges a client's Yjs state (or its text against base_text) into the live room over plain HTTP, for a browser whose socket has not connected yet or a shrink it must confirm. peek reads the room without writing. ok rests on positive proof: syncDurable snapshots a few times back to back, then waits for storage (snapshotting each second, or for the lease holder's write in another process) up to ycollabSyncDurableWait (8s); an edit storage does not hold yet is a 503 the browser keeps its edits by."
    note for Server "Park on conflict, for a writer that cannot answer a 409 (a closing tab). A conditional PUT {prefix}upload/content carrying X-Bdrive-Park-On-Conflict whose stale base cannot be merged is kept beside the file as a conflict copy (parkStaleUpload) instead of refused; a create-only conflict-copy write (If-None-Match: *) whose name is taken moves to the next free name a second on (stepConflictCopy). A ycollab/sync text checkpoint with park_on_conflict that clashes with the live room is parked the same way. A merged .json or .jsonl result must still parse (validMergedText) or it is not taken as a merge."

    class volume {
        -source Source
        -refresh time.Duration
        -snap *snapshot (non-OpStore only: files + moves + cov)
        -gen, snapGen, staleThrough, covers, accepted
        -unseen, shareMiss bounded negative receipt/share caches
        +snapshot(ctx) errS2SnapshotDisabled when S2 OpStore
        +current(ctx) never behind a background rebuild
        +snapshotHaving(ctx, p) current() when p is missing
        +snapshotForRequest(r) header and query receipts
        +snapshotWithReceipts(ctx, headers) receipt-fenced snapshot
        +snapshotForShareMiss(ctx, token, seen, found) coalesced fresh fold
        +beginRefresh() no-op on S2; pending until refreshThen otherwise
        +refreshThen(done) immediate done() on S2; rebuild in background otherwise
        +invalidate() no-op on S2
    }
    note for volume "On S2 (OpStore) volumes, all reads/writes/resolutions query SQL directly: snapshot* fails closed with errS2SnapshotDisabled, refreshThen/beginRefresh invoke callbacks immediately without spawning rebuildLoop, and v.snap stays nil (zero full-project snapshot dual-state). For non-OpStore volumes (bdrive desktop, DirSource, S1): a device's journal PUT is folded in by refreshThen in the background, and its change event is published only once that rebuild has landed; writes during a rebuild are gathered into the next one; gen/snapGen keep a slow rebuild from putting an older listing back over a newer one, and staleThrough keeps a rebuild that started before an invalidate from satisfying it. Hub-side writes invalidate, current() compares accepted vs covers so callers see everything accepted, and snapshotHaving(p) falls back to current() when p is missing."
    class snapshot {
        -files map path→FileInfo
        -moves moveIndex
        -cov *seqCoverage (the same fold as files)
        +coversReceipt(journalReceipt) bool
    }
    volume --> snapshot : holds (non-OpStore only)
    note for snapshot "Non-OpStore only: immutable once built. An unchanged fold keeps its snapshot unless coverage improves; a coverage-only replacement preserves the generation."
    class seqCoverage {
        -once sync.Once
        -build lazy files+tombstones lower bound
        -seqs map device→highest folded seq
        +covers(journalReceipt) bool
    }
    class journalReceipt {
        -dev string
        -seq int64
        +String() device:seq
    }
    class receiptSink {
        -mu sync.Mutex
        -receipt journalReceipt
        +String() last appended op
    }
    snapshot o-- seqCoverage : coverage travels with its files
    seqCoverage ..> journalReceipt : per-device sequence fence
    volume ..> journalReceipt : parse header and query, refold once if uncovered
    Server ..> receiptSink : request context, stampReceipt on write responses
    RemoteSource ..> receiptSink : appendOpsIf records the appended op
    note for seqCoverage "server.go — a full fold records exact per-journal coverage; checkpoints and incremental folds lazily derive a conservative lower bound from winners and tombstones. RemoteSource publishes files, moves and coverage under one foldMu section. A receipt is a freshness hint, never permission: snapshotForReceipts coalesces an uncovered receipt's refold under volume.mu, returns 503 if storage cannot be reached, and cools down receipts a fresh fold still lacks. A cached fold that covers the receipt needs no storage read."
    note for receiptSink "Uploads, restores and removals return the op actually appended as X-Bdrive-Receipt and receipt in JSON. An unchanged upload names the op for the exact acknowledged sha; a live-room sync names its storage-proven sha's op when available. Dir, file, render and resolve reads carry the fence; frame URLs use ?r= because iframe loads cannot send the header. A public share has no browser receipt and takes one fresh, coalesced fold on a missing target before returning 404 (on non-OpStore) or queries SQL FollowFilesBatch directly (on S2 OpStore)."

    class Source {
        <<interface>>
        +Files(ctx) map path→FileInfo
        +Open(ctx, path, fi) io.ReadCloser
    }
    note for Source "A symlink entry (FileInfo.Link — from an Op.Link folded by RemoteSource, or Readlink in DirSource) is listed as a link: name, target, no size, no blob. Open REFUSES it on both sources (errLinkHasNoContent), and DirSource Lstat-checks the disk as well so a link placed after the last listing is not followed either. Every content door — serveBlob, render, download, shares, MCP, the co-editing room — goes through Open, so the refusal lives once"
    class DirSource {
        +Dir string
    }
    class RemoteSource {
        +Backend remote.Backend
        +Device Identity
        +PresignTTL time.Duration
        +Remove(ctx, path, who, note)
        +OpenBlob(ctx, sha)
        -reassemble(ctx, sha) chunked fallback
        -verify(ctx, sha) re-hash until sealed; returns the hashed bytes ≤8 MiB
        -maybeSeal(ctx, sha) first-seen Modified + sealAfter
        -seedBlobMod(sha, mod) records earliest GET LastModified
        -blobMod sync.Map sha→first Modified seen
        -historyIndex(ctx) histIndex
        -statObject(ctx, key) ObjectStatter.Stat else List
        -blobStat(ctx, blob) remote.Object
        -sealed sync.Map sha→proved immutable
        -jcache map key→cachedJournal
        -jbytes int64 raw bytes cached
        -jverCache map key→*journalVersionRing
        -readVerifiedJournalTail(...) range GET + SHA-256 midstate
        -readVerifiedJournalTailRaw(...) range GET for filteredJournal
        -vshaCache map tag→vshaEntry bounded visible-SHA cache
        -loadSourcedJournals(ctx) []sourcedJournal
        -sourcedJournalsOf(ctx, keep) []sourcedJournal
        -listJournals(ctx) []remote.Object
        -parsedJournals(ctx, keep) [][]journal.Op
        -cacheJournals(keep, misses, parsed, sizes)
        -foldFP/foldFiles/foldMoves last fold
        -foldCov *seqCoverage, installed with foldFiles
        -flight / jflight singleflight.Group fold, history, visibleSHASet, and per-journal parse
        -jgen hubCaches generation of jcache
        -dropJournals(gen) when hubCaches evicts that generation
        +FilesWithMoves(ctx) files, moves
        -filesMovesCoverage(ctx) files, moves, coverage from one fold
        -filesMovesCoverageFor(ctx, keep) fold from a pre-listed journal set
        -appendOp(ctx, op)
        -appendOps(ctx, ops) ONE read-modify-write
        -appendOpsIf(ctx, ops, base) held to a commitBase
    }
    class commitBase {
        path, sha read, blob written
        +holdsJournals(journals, extra) staleWriteError
    }
    note for commitBase "The version of one path a write was built on: the If-Match the upload door was sent, by the browser editor and by MCP write (given a sha) and edit (always, the version it read). appendOpsIf checks only the target path(s) across borrowed journal slices and unseen local existing ops inside the compare-and-swap loop and again on every retry — the handler's own check reads this process's snapshot, which a write from another hub process can postdate. A path that no longer resolves holds, as at the handler; finding the written blob already there is no conflict. A stale base is a 409 carrying the sha that replaced it"
    class sourcedJournal {
        +Key journal object key
        +From journal key's device
        +Ops []journal.Op borrowed read-only
    }
    class opRef {
        +j int32
        +i int32
    }
    class cachedJournal {
        +size int64
        +version remote.Version
        +mod time.Time
        +bytes int64
        +ops []journal.Op views clipped to cap == len on return
        +rawPrefixHash [32]byte
        +hashState []byte
        +endsInNewline bool
    }
    note for cachedJournal "Journals only GROW — a device appends only to its own, and appendOp writes with compare-and-swap — so List's (Size, Modified, Version) proves whether a parse is current. When a journal grows past a newline boundary, fetchJournal and checkpoint/histIndex tail readers verify the prefix against either the in-memory 4-version journalVersionRing or atomic bdrive-append-chain object metadata and fetch only the appended tail via VersionedMetaBackend / VersionedRangeGetter, advancing cached SHA-256 midstate in O(tail) and returning 3-index clipped read-only views without copying ops per request."
    note for RemoteSource "FilesWithMoves reuses the last fold when the journal listing (key, size, modified, version) is unchanged — journals only grow and replay is deterministic, so an idle project's refresh is one List. Incremental fold checkpoints (fold_checkpoint.go) and histIndex (histindex.go) verify grown or new journals via tail reads and skip redundant unchanged prefix downloads when ImmutableVersion and CRC32C match on CAS backends, rejecting tail splices near moves/deletes (Link→Blob transitions and time bounds) back to a full fold. Otherwise foldParsedJournals links opRefs per path, reverses to forward journal order, and stably sorts each path's slice by journal.Less instead of copying or sorting the whole project: the last writer per path and the move pairing depend only on one path's own order, so the answer is the global sort's"
    class histIndex {
        +sources []sourcedJournal borrowed slices
        +order []opRef in journal.Less order
        +kinds []uint8 add/edit/delete
        +prevs replaced blob
        +byTime []int32
        +journals map[string]ckptJournalMeta
        -exists map[string]bool
        -last map[string]string
        +moveIndex() built on first use via opRef
    }
    RemoteSource ..> histIndex : historyIndex, per journal fingerprint
    histIndex ..> sourcedJournal : borrows jcache slices
    histIndex ..> opRef : orders without copying Ops
    class cacheBudget {
        -limit int64 GOMEMLIMIT/4, else 256 MiB
        -entries map (source, kind)→bytes, last use
        +charge(src, kind, bytes) gen, evicted caches of other sources
        +touch(src, kinds...)
    }
    RemoteSource ..> cacheBudget : hubCaches.charge after each journal pass
    histLRU ..> cacheBudget : charge per index, touch both caches per hit
    note for cacheBudget "cachebudget.go — one memory budget for both kinds of per-project cache: parsed journals (raw journal bytes) and history indexes (histOpBytes per op), each entry keyed by (source, kind). Because histIndex borrows jcache's []journal.Op slices, hits refresh both kinds and eviction drops a positive-byte historyCache before journalCache on the same source (and cascades empty history entries with journalCache) so dropJournals actually frees the backing arrays; a drop names the generation it evicted, so a cache rebuilt and charged again in the meantime is left alone"
    note for histIndex "histindex.go — everything the history feed derives that does not depend on who asks, built once per journal state without copying journal.Op structs and shared read-only by every request until a journal grows. Incremental tails append a tail sourcedJournal, extend opRef/kinds/prevs/byTime without mutating prev, and re-anchor base slices onto jcache when prefixes match. Concurrent requests for one journal state share one build (RemoteSource.flight). Each index is charged to hubCaches (histOpBytes per op), the same budget as parsed journals, and histLRU only holds what that budget keeps. Requests keep only the per-reader work: the folder filter, the path/prefix match, the page"
    note for sourcedJournal "An op's Device field is whatever the writer typed; From is the journal object it actually came out of, which the /store door gates. Attribution reads From — a peer cannot sign someone else's name on a change by editing its own journal"
    note for RemoteSource "OpenBlob is the single blob-read door: the sha must match blobRe, and verify re-hashes the bytes whenever the backend is a PutSigner — in direct-upload mode the server never saw the content, so the store is the only thing that could have swapped it. It stops re-hashing only once the object is PROVABLY immutable: both presign doors refuse a key that exists, so every URL for a blob was minted before its first PUT and dies at mint+PresignTTL; past that age the hub is the only writer left. That is what remote.Object.Modified is for"
    note for RemoteSource "reassemble is delta sync's whole backward-compatibility story: when blobs/sha is absent (or fails verify), the manifest under manifests/sha names content-defined chunks that concatenate to the blob — spool, hash-verify against the sha requested, BACKFILL blobs/sha (best-effort; a failed write never fails the read), serve. Old clients ask for whole blobs and never learn anything changed; a hostile whole blob that fails verify is HEALED by the backfill when an honest manifest exists. Bounded by maxReassembleBytes (256 MiB) on the manifest's DECLARED sum, with each chunk's copy capped at its declared size — a member-written manifest is the one non-content-addressed object in the key space, so an amplified or oversized one is refused before it can spool"
    class MoveSource {
        <<interface>>
        +FilesWithMoves(ctx) files, moveIndex
    }
    class moveIndex {
        <<map path→[]pathEvent>>
        +buildMoveIndex(sorted ops)
        +buildMoveIndexFrom(n, at) zero-copy index walk
        +resolveForward(idx, files, p) viewer
        +resolveShare(idx, files, p, since) /s/
        +chainSegments(idx, p) []segment
        +resolveFolder(idx, files, dir) all-or-nothing
    }
    class pathEvent {
        +At the delete that ended it
        +To ""  = deleted, not moved
        +ToAt destination's create
    }
    class segment {
        +Path
        +From, To window it WAS the file
    }
    note for moveIndex "There is no rename op — a move is put(new) + delete(old), same device, same blob, one cycle — so the index is DERIVED inside the replay Files already runs and cached with the snapshot. Pairing needs same device, |Δt| ≤ 30s, B's first-ever put, and one-to-one both ways; anything ambiguous stays a plain deletion. Nothing here writes an op: journal.Less and Replay are untouched"
    note for segment "Time-bounded on purpose: a bare set of paths would make history?path=docs/a.md show the ops of the NEW a.md that took the old address"
    class histFilter {
        +needle user actor device
        +since until
        +parseHistFilter(query) histFilter
        +keepOp(op, from) bool
    }
    class histDay {
        +Date YYYY-MM-DD in the reader's zone
        +Agent, Human counts
    }
    note for histFilter "The reader filters shared by GET history and GET history/summary. actor=agent means op.Session != &quot;&quot; — only the agent hook sets a session, while a note is anyone's to write. device= matches sourcedJournal.From (the journal the op was read from), never op.Device. history/summary answers the Activity header in one pass over the ops the feed already loads: totals plus one histDay per calendar day in the reader's tz (IANA ?tz=, else ?offset= minutes): the last days=1..31, or the days since=/until= touch (latest 31 kept), with the bounds applied to the counts as in the feed (all=1 totals the whole history while the bars keep their window, for an All time feed); each history entry also carries prev, the path's content before it, replayed over the whole journal so an off-page predecessor is still named (a delete of an already-absent path names none: it removed nothing), and seq, which with device.id names one op uniquely where the whole-second time cannot. GET history resolves device attribution only for the returned page, once per journal: the registry join re-checks its store on every lookup, so per-op attribution cost a database-backed hub a minute on a long feed. The browser never pages a week of history to draw seven bars"
    histFilter ..> histDay : summary buckets

    class Uploader {
        <<interface>>
        +Upload(ctx, path, r, size, who, note)
    }
    class DirectUploader {
        <<interface>>
        +SignBlobPut(ctx, blob, size, ttl)
        +BlobSize(ctx, blob) size, exists
        +Commit(ctx, path, blob, size, who, note)
    }
    note for DirectUploader "BlobSize replaced HasBlob: in direct mode the server never sees the bytes, so the CALLER's declared size was the only number it had to quota-check and journal — and the caller picks it. Size now comes from storage, and the commit journals and charges that"
    note for DirectUploader "Commit's note is &quot;&quot; for an upload and &quot;restore &lt;path&gt;@&lt;sha8&gt;&quot; for POST /api/p/{id}/restore — which is the upload commit minus the upload: find the historical op for (path, sha), journal a NEW put at its blob. Never rewrites a journal. When the file has a live co-editing room, foldIntoRoom then splices the restored text into the hub-held document through ygows Apply (so peers receive it) and moves the room base to the restored sha — otherwise the room's next snapshot would write the old text back or park a conflict copy; the response's folded flag tells the restoring editor not to splice it again. The upload door does the same for a write that spells a live room's document exactly (adoptRoomWrite: an editor confirming a shrink the hub refused) — the room adopts that sha as its base so its next snapshot is not refused and parked. seedDoc refuses a file at or over maxSeedBytes, since a room seeded from a truncated prefix would write it back over the whole file. For the same reason a restore of a version that large never folds a prefix: foldIntoRoom drops the room from the registry and closes it with no snapshot, and reports folded=false."
    note for RemoteSource "The hub's Identity is now DERIVED from its storage root when $BDRIVE_HOME holds no device.json (config.LoadDeviceSeeded), not minted at random. An id on disk still wins, so a self-hosted hub with a real home is untouched — but a hub on an ephemeral filesystem used to mint a fresh one every cold start, and since it journals its own writes under it, each boot left a permanent journal/&lt;rand&gt;.jsonl in every project it touched: 43 of them on one production project with about five real devices, a long tail at 321 bytes apiece, none of which can ever be collected because a journal is append-only and might hold real work. Every write ends at appendOps: stamp Seq/Lamport/Time + this server's Identity across the batch, append N ops to journal/&lt;own-device&gt;.jsonl in ONE read-modify-write (appendOp is the single-op call). Commit does that for a put; Remove (POST /api/p/{id}/remove, restore's gates + a snapshot existence check) does it for a delete — the only server path that takes a file away, and itself undone by restoring the DELETED row. The batch is not an optimization: ONE Put of ONE object either lands or it does not, which is the whole atomicity argument for undoRunDoor — a loop of appendOp there would leave half a run reverted with nothing to report it."

    class undoRunDoor {
        <<Server, POST /api/p/id/undo-run>>
        planUndoJournals(journals, undoSel) undoPlan, files
        undoSel Device From-journal, Session xor Note
        undoPlan Ops, Actions, Skipped, After, Refused
        preview plan only, no write, no quota
    }
    note for undoRunDoor "The run-wide form of restore+remove: for every path the run touched, the op that puts it back — a put at the pre-run blob, or a delete for a file the run created. Selection is by sourcedJournal.From (the journal, which /store gates), NEVER op.Device, and the note form additionally requires Session == &quot;&quot; because runs.ts can never file a session-carrying op under a note-keyed card. Append-only: the run's own ops are never touched. Same PermWrite + CheckWrite(org,0) gates as its two siblings; the undo's ops carry a note naming the run, so the undo is itself a run card you can undo."

    class journalDoor {
        <<Server, /api/p/id/store/*>>
        ownJournal(key) whose journal is this
        journalOps(key, spooled) parse + validate
        opsNameTheirAuthor(ops) whose name
        journalKeepsItsOps(ctx, be, key, ops) ok + storedMax
        handleStoreAppend(v, w, r) v2 tail append with prefix + PutIf CAS
    }
    note for journalDoor "store.go — the invariant &quot;each device writes only its own journal&quot; is now ENFORCED here, not assumed. The key must be journal/&lt;canonical device id&gt;.jsonl for the device in the request header, that device must already be owned by the caller (DeviceRegistry.OwnerOf) or the caller must be a project admin (the recovery arm) — the old first-writer-claims arm is gone. Every op must pass journal.SafePath + config.ReservedPath on its Path and journal.SafeText on Note/Author/UserName, must name its own owner's account, and the upload must keep every Seq the stored journal already had: append-only, 409 on truncation. Bodies are spooled first, and a blob PUT must hash to the key it claims. A Content-Encoding: gzip body is inflated ABOVE the spool — the sha, the op count and the billed size are all properties of the plaintext, so nothing below that line knows compression happened — and the inflate is bounded (maxInflatedPut, 256 MiB, only when an encoding was declared), because compression severs the one-wire-byte-one-disk-byte relationship that made spool safe unbounded"
    note for journalDoor "Delta sync grew the key space: validStoreKey also accepts chunks/&lt;sha256&gt; (content-addressed, PUT must hash to its key, presigned like blobs incl. refuse-existing) and manifests/&lt;sha256&gt; (keyed by the whole FILE's sha — not its own content hash — so it is never presigned and gets two ingest gates instead: every chunk it names must already EXIST in the store, and the key is WRITE-ONCE — an identical re-put is a 200 no-op so an interrupted push can retry, a different body 409s. Together these make &quot;a manifest exists ⟹ its chunks exist&quot; an invariant every consumer can lean on: the client's push skip-proof, reassemble, and bdrive import)"
    note for OpStore "sync_v2.go — POST /sync/push, GET /sync/pull, and GET /sync/snapshot. On errRedefinesOp 409, handleSyncPush emits a structured log (project, journal_dev, bounded/SafeText X-Bdrive-Version, conflict_seq, op_count) without secrets or file content. When /sync/pull identifies an owned device via X-Bdrive-Device, it includes own_max_seq from journal_dev_heads (0 when none on hub) so clients avoid minting conflicting seqs. handleSyncSnapshot sets X-Bdrive-Snapshot: 1 unconditionally so cold-joining v0.21 clients cleanly fall back (ErrSnapshotUnsupported) on v0.20 hubs."

    class Backend {
        <<interface>>
        +Put +Get +List +Exists +Close
    }
    class PutSigner {
        <<interface>>
        +SignPut(ctx, key, size, ttl)
    }
    class Watcher {
        <<interface>>
        +Watch(ctx) signal channel
    }
    class Grepper {
        <<interface>>
        +Grep(ctx, GrepRequest) GrepResponse
    }
    class ConditionalPutter {
        <<interface>>
        +GetVersioned(ctx, key) body, Version
        +PutIf(ctx, key, r, size, expect) Version
    }
    class RangeGetter {
        <<interface>>
        +GetRange(ctx, key, offset, length) body
    }
    class VersionedRangeGetter {
        <<interface>>
        +GetVersionedRange(ctx, key, offset, length) body, Version
    }
    class VersionedMetaBackend {
        <<interface>>
        +GetVersionedWithMeta(ctx, key) body, ObjectMeta
        +GetVersionedRangeWithMeta(ctx, key, offset, length) body, ObjectMeta
        +PutIfWithMeta(ctx, key, r, size, expect, meta) ObjectMeta
    }
    class JournalAppender {
        <<interface>>
        +AppendJournal(ctx, req) error
    }
    class JournalTailGetter {
        <<interface>>
        +GetJournalTail(ctx, key, offset, prefixSHA256) rc, appended, error
    }
    class ObjectStatter {
        <<interface>>
        +Stat(ctx, key) Object, ok
    }
    class VersionedModGetter {
        <<interface>>
        +GetVersionedWithMod(ctx, key) body, Version, mod
    }
    class OpSyncer {
        <<interface>>
        +PushOps(ctx, device, ops) PushOpsResult
        +PullOps(ctx, afterSeq, limit) PullOpsPage
    }
    class SnapshotSyncer {
        <<interface>>
        +PullSnapshot(ctx, afterPath, limit) SyncSnapshotPage
    }
    class HistoryClient {
        <<interface>>
        +GetHistory(ctx, HistoryRequest) HistoryPage
    }
    note for SnapshotSyncer "internal/remote — httpBackend implements OpSyncer (/sync/push, /sync/pull), SnapshotSyncer (GET /api/p/{project}/sync/snapshot; 404/501 without X-Bdrive-Snapshot yields ErrSnapshotUnsupported), and HistoryClient (GET /api/p/{project}/history with path XOR prefix, cursor pagination, and add/edit mapped to put)."
    note for ConditionalPutter "internal/remote — optional capabilities exposed via exact capability-preserving combinators in remote.Prefixed: gcsBackend (object generations), s3Backend (ETag If-Match / If-None-Match:*), and localBackend (directory flock + SHA-256 content version in local_cas.go) implement ConditionalPutter, RangeGetter, and VersionedRangeGetter; gcsBackend and localBackend also implement ObjectStatter (single-key Stat without Class A List), and gcsBackend implements VersionedModGetter (reusing GET LastModified in verify/maybeSeal with zero extra Attrs RPC); gcsBackend and s3Backend also implement VersionedMetaBackend for atomic bdrive-append-chain metadata alongside conditional writes and generation/ETag-pinned range GETs. Version is OPAQUE and VersionAbsent means &quot;create, and fail if somebody beat me&quot;. appendOps retries a bounded five times, re-reading after each precondition failure and re-stamping seq/lamport."
    note for ConditionalPutter "file:// CAS opens one descriptor, tries LOCK_EX|LOCK_NB immediately and creates a reusable timer only under contention. Cancellation closes an unacquired descriptor without unlocking the external holder. A successful acquisition is checked for cancellation and released once by its owner."
    note for Watcher "internal/remote — optional, in the PutSigner mold: only httpBackend implements it (GET /api/p/id/events). The channel carries NO payload — the daemon's only question is &quot;talk to the remote now?&quot;, and the answer to a burst is one cycle, so the impl coalesces on a buffer of one and can never make the hub's writer block. A closed channel means the path is gone (hub down, proxy timeout, an older hub with no route) and the caller falls back to its interval. Accelerator only: nothing may depend on a signal arriving, because for every object-store backend none ever will. Its stream gets a client WITHOUT httpBackend's 5-minute whole-request timeout (doWith), which would otherwise sever a healthy idle stream on the dot"
    note for Grepper "internal/remote — optional, in the ReadReporter mold: only httpBackend implements it (POST /api/p/id/grep, handleGrep in webapp/grep.go, PermRead through proj()). A lazy device names the exact paths it does not hold; the hub scans them in order within one page's budget (maxGrepFiles / maxGrepBytes / the match cap, reusing the MCP grep's scanBlob) and answers Scanned, so the client resends the remainder — a search pages and is never cut silently. Paths the caller may not read come back as Missing, the same absence every other door shows"
    note for Backend "internal/remote — impls: localBackend (file://), s3Backend, gcsBackend, httpBackend (https:// hub), Prefixed wrapper"
    note for Backend "Key handling is fallible now: Prefixed.key and localBackend.path RETURN AN ERROR (safeKey / store.UnderRoot) rather than concatenating, so a `..` key cannot walk out of a project's prefix or out of a file:// root — and Prefixed.List re-checks the STRIPPED key on the way out, since the prefix it removes is the only thing that was ever validated. The httpBackend client is origin-bound: the device token is keyed to settings.Server, SameOrigin is the one rule, refuseOffOriginRedirect is its CheckRedirect, a presign target must be https on a trusted origin (directTargetOK), and List drops keys failing journal.SafePath and clamps a negative Size. gcs SignPut now signs Content-Length too. Object carries Modified (S3 LastModified, GCS Updated, file mtime; zero where the backend has none) — RemoteSource.verify reads it to decide when a blob can no longer be rewritten by a presigned URL"

    class eventHub {
        <<internal/webapp, events.go>>
        -subs per project id
        -total int
        +subscribe(project, actor) sub, ok
        +unsubscribe(project, sub)
        +hasActor(project, actor) bool
        +publish(project, changeEvent)
        +fanout(project, frame)
        +fanoutAll(frame)
        -relay eventRelay
    }
    class eventRelay {
        <<internal/webapp, relay.go>>
        +publish(project, frame)
        +start(deliver)
        +Close()
    }
    note for eventRelay "Carries frames to the hub's OTHER processes, because publish only ever reached the subscribers ONE process holds — behind two instances a write on A reaches nobody on B, and their listing simply stops updating. Moves BYTES and knows nothing about them: what arrives is the JSON the far side marshalled, and re-decoding it would only let the two paths disagree. Echo suppression lives here rather than in each transport (both broadcast to the publisher too, and a doubled frame is a doubled refetch); an oversized frame degrades to resync rather than a truncated path list, because a client handed half the paths believes it has all of them. memRelay is the shape, pgRelay the transport: a dedicated LISTEN connection (it blocks for the life of the process), NOTIFY through the existing pool via pg_notify($1,$2) rather than a built statement — the thing that would need escaping is a path chosen by whoever wrote the file. Postgres because it is ALREADY THERE; Redis is the answer past a handful of instances, and this interface is what makes that a swap"
    class subscriber {
        -ch chan of frames
        -lost atomic.Bool
        -actor who holds this stream
    }

    class presenceHub {
        <<internal/webapp, presence.go>>
        -at per project, per actor entry
        +mark(project, actor, name, path, now, stillHere) roster, changed, ok
        +drop(project, actor) roster, changed
    }
    class person {
        +Name string
        +Path string
    }
    class ydocs {
        &lt;&lt;reearth/ygo, embedded&gt;&gt;
        +ServeHTTP websocket, behind proj(PermRead)
        +Authorize per connection, ReadOnly for a reader
        +OnLoadDocument load the committed version or claim an outside edit
        +OnLastPeer / OnUnloadDocument snapshot to the file
        +reconcile 409 or blind base: merge, keep, append, or park
        +AttachRelay cluster.Relay, one per process
        -collabRoomIdleTimeout 2m warm room after the last peer
        -snapshotMax 6s
    }
    note for ydocs "Read the state bound to the file version and verify its digest before replay. A missing committed state refuses the open. Apply an outside edit on a private copy and use the claimed item IDs to preserve concurrent typing. Older hubs use the optional legacy history mirror."
    class roomPublication {
        -project string
        -path string
        -sha string
        -digest string
    }
    class snapshotPutState {
        -publication *roomPublication
        -raw []byte
    }
    class roomObject {
        -hash string
        -size int
    }
    ydocs --> snapshotPutState : captures one immutable update
    snapshotPutState --> roomPublication : binds uploaded file to history
    Server --> roomObject : stage and verify bounded parts
    OpStore --> roomPublication : commit with the winning file operation
    note for roomPublication "ydoc_states maps project, path and winning op to a state digest. The same transaction advances ydoc_heads. A first opener of an external version claims the binding under the current file fence. ydoc_pending protects staged parts until commit or orphan collection."
    class textmerge {
        &lt;&lt;internal/textmerge&gt;&gt;
        +Merge(base, a, b) out, ok
        +DiffHunks(old, new) []CharHunk
        +RetainsChanges(base, candidate, head) bool
        +IsText(b) bool
    }
    note for textmerge "Seeding and snapshotting a room. seedDoc tells a missing file from an unreadable one: a path absent from the current snapshot opens empty, but a read that fails REFUSES the room, because an empty document with no base wrote unconditionally — past both the stale-write and the shrink guard, which only look at If-Match writes — and every editor who opened the file in that window emptied it. An empty file is still a file: the room's base is the empty blob and its writes stay conditional. When a snapshot is refused (409) or has no base to send, reconcile (reconcileTarget) reads their version and picks, in order: the multi-hunk merge of base, room and theirs; theirs alone when the room adds no line theirs lacks (or a conflict copy already holds that text); theirs followed by the room's new lines when the base was empty, or when both sides only added to its end; and only then a conflict copy. A merged result reaches the live document through moveDocLive as a CRDT item delta built from one atomic snapshot, so typing that arrives meanwhile is kept around it, and the room rebases onto theirs. A conflict copy holds the room's text, and the document then takes theirs the same way before rebasing: a room rebased onto theirs while still holding its own text writes that text over theirs on its next pause, conditional on their sha and so accepted. Typed into since, recompute re-derives the target from the snapshot or the document keeps its base and the next pause reconciles again. Empty text is never parked"
    class CollabConfig {
        &lt;&lt;internal/webapp, collab_relay.go&gt;&gt;
        +Redis string
        +LegacyHistory bool
        +HistoryReadLimit int
        -collabStreamRetention 30m
        -collabStreamMaxLen 32768
    }
    note for CollabConfig "Redis Streams replays retained updates over the committed state. Without a relay only the lease holder admits peers. During a rolling upgrade LegacyHistory mirrors updates for older hubs. Server.Close saves live rooms at shutdown."
    note for CollabConfig "The relay's StreamRetention is 30 minutes (ygo's default is 60s) and StreamMaxLen 32768 entries. The retained window is what a process opening a room mid-session replays on top of the last stored state, so it must outlast the gap between two snapshots that landed: a write retried with backoff, a dead lease holder waiting out leaseTTL, an idle room. republishRoom re-sends a room's whole state after a failed snapshot so the window always holds the edits storage does not."
    class roomLease {
        &lt;&lt;internal/webapp, lease.go&gt;&gt;
        -version remote.Version
        -until time.Time
    }
    note for roomLease "Which process WRITES a file while it is co-edited. max_instance_count=1 was never one process — Cloud Run keeps the old revision serving its open websockets through every rollout and overshoots the cap under load — so two processes holding one room is the ordinary state during every deploy, and the writer has to be chosen somewhere both can see: lease/&lt;path&gt; in the project's own storage, through the same ConditionalPutter the journal append relies on (a backend without it is one process by definition and always holds). Taken by holdLease, renewed by keepLease every TTL/3 while the room lives (a quiet room must not lose its writer to a joiner elsewhere), released by dropRoom; with a relay a room takes it only once it has a writer to attribute, so a room the relay created on a process nobody is editing from cannot hold the pen it cannot use. A takeover writer builds on the previous holder's head when its document already holds every item of that stored state (contains, by item identity — never by text) rather than parking a conflict copy; a non-writer re-checks the file after the writer has had time to write (awaitWriter, bounded) and raises the change frame to its own browsers, since the writer's frame reached only its own. Seeds are claimed the same way (claimRoomHistory): two processes seeding one file from its bytes hold two histories spelling the same text, and the merge keeps both"
    note for ydocs "GET {prefix}ycollab, proj(PermRead) — the hub HOLDS the co-editing document now rather than relaying frames between browsers, which is what retired an entire category of machinery: a seed CLAIM with a grace timer, a byte cap on a log that only grows, a rebuild when that cap was hit, a resync-and-replay reconnect, and a solo fallback that let a disconnected client edit its own copy and then overwrite everyone else (six characters of a real user's work, #234). None of that is disabled; it is deleted, because the property each piece faked — somebody owns the document — is now simply true. PermRead and not PermWrite: a read-only member may OPEN a file and watch it being edited, and the CONNECTION carries ReadOnly so their writes are dropped server-side. The room name is DERIVED from (project, path) after proj() resolves the project and never taken from the caller, or the project id in the URL would be decoration — any member of any project could join any other project's document by asking for its name. The hub parses client-supplied CRDT updates to do this, which it never did before: a deliberate, recorded decision (docs/collab-provider-prd.md), possible at all because a pure-Go port removed the cgo that would have broken the cross-compiled release. Snapshotting RE-ENTERS the API rather than calling the uploader, so quota, folder permissions, the no-op check and journaling are the same code every other write goes through, and it is attributed to the human who was editing — a version authored by the server is a regression in History even when the server holds the pen."
    note for presenceHub "POST {prefix}presence, proj(PermRead) — saying &quot;I am reading this&quot; is not a write, and a read-only member is precisely who a teammate most wants to see on a file. NOT persisted and deliberately not a MetaStore repo: presence is true for 15s and then it is a lie, so storing it would only create something to serve staler than the thing it describes. The actor key is an account email and the roster reaches every member of the project, so the key is a MAP KEY ONLY and never serialized — rosterOf emits display name + path, the same pair History already shows them. A claimed path is untrusted text echoed to teammates, so it goes through journal.SafePath. There is no heartbeat any more: a member holding an open change stream is here by definition, so mark takes a stillHere predicate backed by eventHub.hasActor and handleEvents calls streamGone when the last stream for an actor closes. The 15s TTL survives as a backstop for a client that reports presence WITHOUT holding a stream. Expiry is still LAZY, computed in mark rather than by a sweeper: the only people who need to know a roster shrank are the ones still in it. rosterOf sorts because Go map order is random and an unstable roster would look like a change on every beat"

    class changeEvent {
        +Type change or resync
        +Paths list
        +More bool
        +Puts int
        +Deletes int
        +Source sync or browser
        +Device string
        +Receipt string
        +People roster, presence frames only
    }
    note for eventHub "GET {prefix}events, proj(PermRead) — reading the stream names paths, so it sits behind the same permission /dir does, and proj() already walls it by org membership. publish() is called from the FIVE write handlers beside captureChange, never inside it: that one is the PostHog path, whose contract is that &quot;nothing here carries a path or a file name&quot;, and whose signature is counts-only. publish sits on the sync push path, so it never blocks and never errors — it copies the subscriber set under the lock and sends outside it, and a full buffer marks the subscriber lost rather than waiting. Bounded (subBuffer 32, 256/project, 4096/hub) in the ratelimit.go mold. A SIXTH frame type joins change/resync/presence: publishScope, sent by folders.go and perms.go when a rule or a project level moves. It carries NO prefix — the same rule hides a subtree from one account and widens it for another, so naming it would leak a folder name to the people it exists to keep out — and each listener re-asks /scope, which answers per reader. It exists because the daemon now stands down beside a healthy stream, which stretched the window in which a device holds a stale scope from ~10s to ~5m; loadScope runs before the scan precisely so a scan cannot mint an op the hub would refuse with a 403 that wedges a journal"
    note for subscriber "A reader that falls behind is not waited for: the next frame it does receive is preceded by a single {type:resync}, because a client that missed one change and a client that missed fifty both need the same thing — to refetch. The frontend keeps a fallback refetch underneath all of this, so a dropped frame self-heals regardless — slower than the 15s poll it replaced, which is the point: a resync frame already covers the case this insures against"

    class wireCodec {
        <<internal/remote, compress.go>>
        +Compressible(r) (rejoined, worth, err)
        +AcceptsGzip(req) bool
        putPlan.AcceptEncoding []string
    }
    note for wireCodec "Transport compression, and TRANSPORT ONLY: content addressing, the storage layout and the journal format are all over the UNCOMPRESSED bytes. One probe helper serves both legs — it gzips the first 64 KiB and keeps the compressed form only if the sample shrank, so already-compressed content (JPEG, zip, weights) passes through untouched; the reader it returns is the stream REJOINED, since a probe that eats bytes corrupts every transfer. The two legs are not symmetric. PULL needs no negotiation: net/http sends Accept-Encoding: gzip itself and inflates transparently, so devices built before this get it free — which is why httpBackend.do must never set that header. PUSH cannot be unilateral, because an old hub would store the gzip bytes under the sha256 of the plaintext, so the client compresses only when sign() advertised accept_encoding (absent on an old hub → raw). putDirect stays raw: a presigned upload has no hub in the path to inflate it"

    class AuthProvider {
        <<interface>>
        +CLILoginPath()
        +Authenticate(r) User
        +Register(mux)
        +Accounts() []User
        +UseDeviceBinder(bind)
    }
    note for AuthProvider "UseDeviceBinder is a PRECONDITION of ownJournal, which refuses a journal write for every provider: the provider must call the hub's binder at every token mint. It was a field on BuiltinAuth wired behind a type assertion, so a managed provider bound nothing and every push 403'd forever. On the interface so a provider that ignores it does not compile. The hub cannot do it instead — Authenticate reports who a request is, never which credential class it used, and a device token must not reach a bind"
    class AccountApprover {
        <<interface>>
        +PendingUsers() +Approve +Deny +SetPolicy +Policy
    }
    class BuiltinAuth {
        +AllowSignup bool
        +AllowedDomains
        +RequireVerification bool
        +RequireApproval bool
        +PinPolicy(verification, approval)
        -pinnedVerification, pinnedApproval *bool
        +Admins
        +InviteValid func(token)
        +BindDevice func(email, r) error
        +Offboard func(email)
        +BaseURL string
        +Seniority() []string
        -store AccountRepo
        -users, tokens, pending
        -policySeen *authPolicy, last saved gating toggles
        -cli CLIAuth
        -refresh re-reads the store before every decision
    }
    note for BuiltinAuth "Revocation is now a real edge, not a cookie change: revokeTokensFor / revokeGrantsForLocked kill every device token and pending CLI grant an account holds, DELETE /api/auth/token revokes one by name, and the same path runs on offboarding. BaseURL replaces trusting the request's Host when composing a reset or verification link — a mail link built from an attacker's Host header is a credential delivered to the attacker"
    note for BuiltinAuth "refresh propagates changed saved verification/approval toggles across processes. Explicit per-field config pins survive refresh and reject conflicting SetPolicy changes; policySeen tracks the saved policy independently. Signup, domains and admins remain config-owned."
    class CLIAuth {
        +UsePending(PendingRepo)
        -pending PendingRepo
        -seen map[id]ip
        +Register(mux)
        -session func(r) User
        -issue func(w, r, user, device)
        -pending map~cliGrant~
        -pkceOK(challenge, verifier)
        -takeGranted single-use, one lock
        -atGrantCap per-IP and global caps
    }
    note for CLIAuth "The paths bdrive login POSTs by name, served the same way for every provider: /auth/cli, /auth/device/&lt;token&gt;, /api/auth/exchange, /api/auth/device/start, /api/auth/device/poll."
    note for CLIAuth "The loopback flow is PKCE (S256) with NO compatibility arm — a grant without a challenge is refused, because the code rides in a URL the browser and anything watching it can see. cliGrant now separates the LINK the human opens from the credential the CLI polls with, takeGranted consumes a grant inside one critical section (peek-then-take let two pollers win the same code), and pending grants are capped globally and per IP with heaviest-first eviction so the map is not a free memory sink. Grants now live in a PendingRepo rather than a map, because `bdrive login` is THREE separate connections — mint, a human approving in a browser, poll — and behind two instances there is no reason any two of them reach the same process. takeGranted therefore reads through the store's ATOMIC Take, so the two-pollers race stays closed across processes and not merely within one. The caps stay per-process on purpose: they bound MEMORY, which is per-process, so `seen` is this process's index of what it holds and the store is the truth. The link resolves through a keyed sidecar row rather than a scan over every grant — a store has no find-by-field, and that scan was already the flagged thing to fix if the ceiling rose"
    class Mailer
    class User {
        +ID +Email +Name +Admin
    }

    class Directory {
        <<interface>>
        +Role(org, email)
        +Get +OrgsFor +ListInvites +ValidInvite +ManageURL
        +Create +Rename +AddMember +SetRole +RemoveMember
        +CreateInvite +RevokeInvite +Redeem
    }
    class LocalDirectory {
        +ManageURL(orgID)
    }
    class OrgDB {
        -repo OrgRepo
        -byID, invites
        -seniority func() []string
        +EvictMember(org, email)
        +Memberships(email) org→role, one read
        +SetSeniority(f)
        -heir(o) promotes an owner
        -refresh re-reads the store before every decision
    }
    class Org {
        +ID +Name +Members email→role +Created
        +Joined email→when
    }
    class offboard {
        <<Server, orgs.go>>
        drop every project grant
        Devices.Release(email)
        evict from every org
    }
    note for offboard "Deleting an account used to leave its access behind: project grants keyed by email, device rows that still owned journals, org memberships. offboard is the one gesture that unwinds all three, and the two tiny interfaces it goes through (orgEvictor, seniorityLister) keep BuiltinAuth and OrgDB from importing each other. EvictMember has no last-owner guard — it promotes an heir instead: earliest Org.Joined, ties broken by account seniority, and no orphan org if there is no evidence"
    class OrgInvite {
        +Token +Org +Creator +Expires +Uses
    }

    class ProjectDB {
        -repo ProjectRepo
        -byID
        +Get +Create +Update +Rename +List
        +SetCreator +SetDefault +SetTemplate
        +SetPerm +SetPermBy +ClearPerm
        +SetFolder +ClearFolder
        +SetAppFolder +DropAppFolder
        -refresh re-reads the store on reads AND mutators
    }
    class Project {
        +ID +Name +Org +Created
        +Description +Icon
        +Creator string
        +Template string
        +Default string
        +Perms map email→level
        +GrantedBy map app→giver
        +Folders FolderRule slice
        +AppFolders AppFolderGrant slice
        +Data bool
        +OtherHub bool, desktop sidecar only
        +ruleFor(path) longest prefix
    }
    class FolderRule {
        +Prefix slash-terminated
        +Default level, "" inherits
        +Perms map email→level
        +GrantedBy map app→giver
    }
    class AppFolderGrant {
        +Prefix +App +Level +By
    }
    Project *-- AppFolderGrant : beside the rules, never in them
    note for AppFolderGrant "An app's grant on one folder. Not a FolderRule: a rule decides what everyone gets under its prefix, and a grant made for one app must not change that for anyone else. honoredGrants joins it into that app's own view only"
    class seedTemplate {
        <<Server method>>
        POST /api/projects `template`
        templates.Get before GetOrCreate → 400
        Upload() per file, hub's own device
        skips paths that already exist
        CheckWrite / RecordUsage
    }
    note for Project "Default == &quot;&quot; means write — the historical behavior, so an upgraded hub needs no migration. SetPerm/ClearPerm refuse to drop the last explicit admin."
    note for FolderRule "folders.go — the same four levels one level down, as an exception list rather than an ACL tree: longest matching prefix wins outright and rules never merge. May not carry admin (a project-wide capability). Stored in its own tables so a metadata write never carries it."

    class projectPerm {
        <<resolver>>
        capByGrant(...) — OUTERMOST
        Server.Desktop → read (first)
        org owner → admin
        explicit grant → that level
        org member → project Default
        otherwise → none
        projectPermFor(p, email) for public callers
        an app resolves over honoredGrants(p)
    }
    class honoredGrants {
        <<Server method, perms.go>>
        p as one app may use it
        joins the app's AppFolders as rules naming it
        each grant capped at grantCeiling of its giver
        folder grants only → those folders only
        explicit project none stays a denial
    }
    projectPerm ..> honoredGrants : for RoleApp
    pathFilter ..> honoredGrants : visibilityAt, for an app
    honoredGrants ..> Project : reads GrantedBy, AppFolders
    note for honoredGrants "Each app grant counts only as far as the member who gave it could still give it on that folder — read is a writer's to give, more an admin's — judged on every request, so a departed, demoted or narrowed giver's grants stop at once with no offboarding hook. A grant with no recorded giver predates attribution and counts as before. It only ever lowers what the app would have had. Folder grants alone: the view gives the app read on the project and denies every path none of its own grants reaches, with a rule on &quot;&quot; that the SQL predicate reads as its ELSE"
    note for projectPerm "The Desktop arm is FIRST in both projectPerm and projectPermOf: the desktop viewer is read-only for everyone, and reusing this ladder rather than adding a second gate is what keeps every local write route refused by the machinery that already guards the hub. It cannot widen a hub — Desktop is false there"
    class folderLevel {
        <<resolver, one level down>>
        base none → none, always
        longest matching rule
        rule grant → that level
        rule Default → that level
        no rule → base
    }
    class pathFilter {
        <<per-request read visibility>>
        resolved once, not per path
        +canRead(path)
        +visibleSHA / visibleSHASet
        +tag scopeTag for cache keys
    }
    note for folderLevel "A rule may narrow OR widen a subtree of a project you can see — a read-only project with one writable drop-box is a real shape — but base none returns none unconditionally, so it can never open a project you cannot see. That arm is unreachable over HTTP today because proj() answers first; it exists because the filtered fold and the blob gate are NOT behind that gate."
    note for pathFilter "Deliberately not a cached per-reader fold: no cache, no eviction, no memory per scope. Single-path routes pay one comparison; listing routes already iterate. Hidden paths answer 404, never 403 — a 403 confirms the file is there."
    note for projectPerm "perms.go — the single authorization ladder. proj(level, h) in server.go is the one choke point: every per-project route declares its level at registration."
    note for projectPerm "capByGrant wraps the WHOLE ladder, not a branch of it. projectPermOf = capByGrant(resolveProjectPerm(...)): an MCP agent can never exceed the level its human holds, and never reach a project outside its grant. It has to be outermost because the ladder has early returns — the Dir==nil / Auth==nil arm answers admin before any of the org checks run, so a ceiling applied inside the ladder is a ceiling the first early return skips"
    note for projectPerm "Both escape hatches are closed: a project with no org, or naming an org that no longer exists, resolves to none instead of falling through to a default, and org membership is checked BEFORE an explicit grant — so a grant left behind by a removed member is no longer a way back in"

    class ShareDB {
        -repo ShareRepo
        -byToken
        +Create +Get +Revoke +SetExpiry
        -refresh re-reads the store before every decision
    }
    note for ShareDB "A share is now re-checked at READ time, not only at mint time: shareCreatorStillBelongs refuses /s/&lt;token&gt; once its creator has left the project's org, so a link cannot outlive the access that justified it"

    class secretScan {
        <<internal/secrets>>
        +ScanLimit = 1 MiB
        secretRules six anchored regexes
        +Scan(buf) []Finding
        +Label(rule) human words
    }
    class secretFinding {
        <<secrets.Finding>>
        +Rule string
        +Line int
    }
    class renderFindings {
        <<Server, server.go>>
        +renderFindings(src) []Finding
        caps at ScanLimit, then Scan
        findings on the render response, omitted when empty
    }
    note for secretScan "No longer a webapp file: internal/secrets is stdlib-only so internal/syncer can run the SAME rules on the path every file takes (the sync scan, warn-only — see cli-sync.md). The rule ids are a wire contract, keyed off by lib/secrets.ts's SECRET_LABELS and by Label, whose test asserts it covers every rule"
    note for secretScan "Mint-time gate on handleShareCreate: the one place a member turns private bytes into a public URL is the one place the bytes are read first. It returns rule ids and LINE NUMBERS only — the matched text never reaches a response body, a log line, or a metric label, the same rule ReadLedger keeps for actor identity. Bypassed by confirm:true (bdrive share --force, the UI's Share anyway) and by Server.alreadyPublic, since a path that already has a live link is public already. Fails CLOSED: an unreadable blob is 503, not a silent pass"
    note for renderFindings "The SECOND caller, and the reason the gate is no longer the only one (BEA-147): minting is the rarest path in the product, so a hub that could name an AWS key on line 3 well enough to refuse to publish a file rendered that same key to every member as prose. handleRender and renderVersion already hold the bytes RenderMarkdown needs, so the cap is a slice rather than the LimitReader the two streaming callers use — same ScanLimit, so the badge and the share dialog can never disagree about one file. Advisory: findings ride along on the render response (omitted when empty), nothing is blocked and nothing is redacted, because a member who can open the file could already read the key"

    class sandboxInline {
        <<Server, every bytes-out route>>
        inlineMarkup(ct) / inlineType(ct)
        nosniff always
        CSP sandbox allow-scripts allow-downloads for markup
        setContentLength from the stream
        storageErr logs detail, says little
    }
    note for sandboxInline "One helper for every route that returns stored bytes — serveBlob, render, a historical version, the history blob view, and /s/*. Uploaded HTML/SVG/XML is a document a member can author and another member will open on the hub's origin; the sandbox header is what keeps it from acting as the hub. Length is measured from the stream rather than trusting a recorded FileInfo.Size"
    class printView {
        <<serveBlob + handleBlob, ?print=1>>
        text/html only, inline only
        CSP + allow-modals, never allow-same-origin
        appends printSuffix, drops Content-Length
    }
    note for printView "The one thing allowed to relax sandboxInline's wall, and by exactly one flag. The app shell cannot print synced HTML: it renders in a cross-origin frame, and a cross-origin frame prints CLIPPED to its box — the parent may not measure the content to size it, and an over-tall guess prints the slack as blank pages. So ?print=1 serves the document as a TOP-LEVEL page that presses Print itself, which needs allow-modals (the flag that gates print/alert/confirm in a sandbox). allow-same-origin stays off, so the document is still opaque and can no more reach the API or the session cookie than the frame it replaces. text/html only, because the suffix is appended AFTER the stored bytes: HTML's parser accepts that and XHTML — parsed as XML — does not. Never on a download door, where it would corrupt the saved file, and Content-Length is dropped when it fires or the promised length truncates the script straight back off"
    class frameToken {
        <<frame.go, GET frame + GET raw/{token}/{path...}>>
        HMAC over project, folder, reader, expiry
        key shared at hub/frame-key in Root
        reads the page's folder as its reader, inline only
    }
    note for frameToken "Synced HTML renders in an opaque-origin sandbox, so the browser sends no session cookie for the page's own images, and /file?path= cannot be the base a relative src resolves against. /frame mints a path-shaped URL for a signed-in reader; authGate's frameUser resolves its token before the provider, and handleRaw re-checks the folder scope and serves through serveBlob, so the reader's current permissions decide every request. The page can read its own URL, so the token is assumed to leak to the page's authors: what leaks is one reader's read access to one folder for frameTokenTTL"
    class editView {
        <<serveBlob, ?edit=1>>
        text/html only, inline only, PermWrite on the path
        stampEditable marks innermost text blocks
        data-bd-src offsets in UTF-16 units
        injects /inline-edit.js + hash + length + ranges synchronously, before any page script
        own ETag; declines past maxEditableHTML
    }
    note for editView "The bootstrap goes in before the page can run a line of its own: a synchronous script tag (never defer) as the first child of head when the file has one, otherwise just before the first tag that is not html, after the doctype and leading comments. It runs in a realm no page script has touched, so it holds the original MessageChannel, MessagePort and Event.isTrusted before the synced file's scripts could replace them. The tag carries data-src-hash, data-src-len and data-src-ranges (every stamped start,end, semicolon-joined, as the server measured them), so the bootstrap binds only the ranges the server stamped. Only the output moves; every data-bd-src offset is still measured on the source."
    note for editView "Click-to-edit's server half (htmledit.go). It marks the INNERMOST text-bearing block with the byte range of its own inner content, so the browser can send back one element's markup and the app can splice exactly that range — the file keeps its indentation, comments and script blocks, and the history diff is one line instead of a whole-file rewrite. Phrasing content (a, span, strong, sup) is CONTENT, not a region: stamping it instead would make the only editable thing in 'See the &lt;a&gt;notes&lt;/a&gt; for the method' the link text, and real prose almost always contains one. Offsets are UTF-16 code units because the browser resolves them against a Y.Text, which is indexed like every JS string — counting bytes agrees for ASCII and silently splices over a neighbour's markup on the first accented character. A DIFFERENT ETag from the plain render: same blob, different body, and a shared tag lets a cache answer ?edit=1 with unstamped bytes. Never on /s/* or a download, and the sandbox is untouched — editing buys no capability the reading view did not have"
    class Share {
        +Token +Project +Path +Creator +Expires
    }

    class commentCache {
        <<comments.go>>
        -projects map[project]*projectComments (LRU, byte budget)
        -listing per project (3s TTL)
        -locks per-project writer mutex
        list / fetch (bounded parallel Get)
    }
    class projectComments {
        -events map key→commentEvent
        -keys, listedAt cached listing
        -keySet, dead receipt and deleted-thread indexes
        -unseen bounded missing-receipt cooldowns
        +uncoveredReceipts(want, now) keys
    }
    commentCache *-- projectComments : per project
    note for projectComments "Comment writes return X-Bdrive-Comment-Receipt naming their immutable event or deletion tombstone. A listing missing an echoed receipt is refreshed before its TTL, then bounded direct Gets cover objects still absent from List. Missing keys cool down; deleted threads cover their old event receipts. Comment requests also carry journal receipts so a newly created file is visible before its thread is checked."
    class commentEvent {
        +Kind open|reply|resolve|reopen
        +Thread +Path +Anchor +Sha +Body
        +Author +Name +Time
    }
    class CommentThread {
        +ID +Path (where the file is NOW) +Anchor +Sha
        +Messages []CommentMessage
        +Resolved +ResolvedBy +ResolvedAt
        +Outdated +Missing
    }
    class CommentAnchor {
        +Quote +Prefix +Suffix
        +Line +Element
    }
    class commentView {
        <<serveBlob, ?comment=1>>
        text/html only, inline only
        appends commentSuffix (/inline-comment.js)
        own -comment ETag
    }
    note for commentCache "Review comments live in the project's own object store under comments/&lt;thread&gt;/&lt;unix-nanos&gt;-&lt;rand&gt;.json, one IMMUTABLE object per event, and a thread is the fold of its events (foldComments, ordered by time then key). No object has two writers, so two hub processes answering two reviewers cannot lose either write and nothing needs PutIf — and an event read once is cached forever; only the listing of which events exist expires. Being storage rather than a MetaStore repo is what lets a managed deployment get the feature without new wiring. Hub-internal like ydoc/ — never synced, and dropped from /store/list so a filtered member cannot count threads on files they cannot see — but unlike ydoc/ every event is written on request by anyone who can read, so each one goes through QuotaProvider CheckWrite (plus reservedBytes, like every write door)/RecordUsage and under per-author and per-project caps on the events of LIVE threads — enforced on READ as the hard bound (the oldest events win, before anything past the cap is fetched, folded or cached), because the write-side check cannot be atomic across hub processes: every event is its own object, so there is no one object whose compare-and-swap could count them. The backend has no delete, so deleting a thread writes comments/&lt;thread&gt;/deleted.json: the listing alone retires it, its events are never fetched, cached or counted, and the room comes back — the tombstone itself still passes CheckWrite, being permanent bytes, and the decoded-event cache evicts whole projects past a byte budget. The live frame for a comment carries NO path: the stream has no per-reader filter. Every handler resolves threads against the snapshot (placeThreads): a thread is ALWAYS followed with followFile (resolveShare's walk, reporting the whole chain), so it follows its file across renames, never sticks to a new file that took the old address, and is visible only when EVERY path in the chain is readable — a file deleted inside a hidden folder keeps its thread hidden; it is Outdated once the blob moves — 404, never 403, for a hidden one. Read is enough to comment; delete is the author's or a project admin's. Text is cleaned of controls and Cf format characters on the way in, because comments are read by agents"
    note for commentView "printView's shape for commenting on an HTML page: the stored bytes stream untouched and the bootstrap is APPENDED, so nothing is buffered or parsed and the sandbox is unchanged. The bootstrap only reports selections/picks up and paints anchors sent down; comment text never enters the frame, which runs the page's own scripts"

    class markdownRender {
        &lt;&lt;markdown.go&gt;&gt;
        frontmatterPairs(src) pairs + body
        RenderMarkdown → table + body HTML
        RenderMarkdownPairs → pairs + body HTML
        yamlValue(node) text + code flag
        headingIDs NFC Unicode heading ids, per-document duplicate suffixes
    }
    class FrontmatterPair {
        +Key +Value +Code
    }
    note for markdownRender "One parse, two surfaces. The share page is the reason the split exists: RenderMarkdown still bakes the key/value TABLE into its HTML, because every /s/ link ever minted serves that output, while the viewer takes RenderMarkdownPairs and gets the frontmatter as DATA so it can hang it beside the prose instead of on top of it (BEA-154). Values cross the wire as literal text plus a code flag, never pre-escaped markup — the panel is a React text node, so escaping is the client's by construction; the table escapes on its way out. shares_test pins the table, because nothing else would fail if someone later tidied shares.go onto the pairs path"

    class mermaidTag {
        &lt;&lt;shares.go, the .md branch&gt;&gt;
        body contains language-mermaid?
        → module script tag, else ""
        sharedMarkdownShell verb 3 of 5
    }
    note for mermaidTag "A share page is a zero-JavaScript document and stays one unless the document it renders actually has a diagram — the server already holds the rendered HTML, so it can decide. The tag is a MODULE, which only loads because frontend() now sets Access-Control-Allow-Origin on real assets: under this page's `sandbox allow-scripts` the origin is opaque, so a module and every import() it makes are fetched with Origin: null. The CSP itself is unchanged, and no allow-same-origin was added — the sandbox is what keeps shared content off the hub's origin"

    class openGraph {
        &lt;&lt;og.go&gt;&gt;
        ogMeta(title, desc, image, type, url) → meta block
        titleTag(s) → &lt;title&gt;
        Server.shellTitle(upath) → a name, or empty for today
        shareDescription(pairs, body) → fm or 1st para, ≤200
        shareImage(body) → 1st absolute http(s) img
        sharedMarkdownShell verb 2 of 5
    }
    note for openGraph "Unfurlers run no JavaScript, so both injections are server-side; frontend/ and static/ are untouched, which is why go build still needs no Node. The asymmetry is the point: the SPA shell is served with NO session to anyone holding a URL, so it gets name-derived tags only (basename + project name, no storage access — shellTitle reads the URL and one registry entry, behind a projectIDRe guard so a non-project URL never reaches the mutex). Content-derived tags (description, image) live on the markdown share page alone, where the bytes are already public. og:image insists on an absolute http(s) src because RenderMarkdown does no src rewriting, so a relative one is already broken on the live page. .html and binary shares are byte-identical to before — the hub still never injects into raw HTML. An unresolvable project id falls back to the untouched shell, so the tag is not an existence oracle"

    class DeviceRegistry {
        -repo DeviceRepo
        -writeMu sync.Mutex
        -releaseGen atomic.Uint64
        -byKey devKey → row
        -latest id → newest key
        -appUsers account → has the Mac app
        +Observe(DeviceInfo)
        +Bind(user, d, visible) error
        +Release(user)
        +OwnerOf(id) owner, known
        +MayActAs(user, id) bool
        +LookupIn(id, allowed) DeviceInfo
        +LookupAllIn(ids, allowed) map
        +HasApp(user) bool
        -refresh re-reads the store via syncLoad
    }
    class devKey {
        +User account email
        +ID device id
    }
    class DeviceInfo {
        +ID +Name +OS +User +IP
        +FirstSeen +LastSeen
        +App sticky, Mac app signed in
    }
    note for DeviceRegistry "A device is keyed by (account, id), not by id alone — two accounts naming the same id hold two independent rows, so nothing a stranger sends can overwrite yours. Hub-wide ownership is FIRST CLAIM WINS, decided by FirstSeen. Bind, at token issuance, is the only thing that creates a row for an id that has never synced: it refuses an id another account already owns when the caller can see that account (same org) and otherwise binds nothing and says nothing, so the error is never a cross-org existence oracle. OwnerOf is the write gate the /store journal door asks; MayActAs is the looser telemetry gate (mine, or unclaimed); Release is offboarding's half. IDs are shape-checked and lower-cased at one door (deviceID), so case alone can't fork an identity. App is set by the Mac app's sign-in (X-Bdrive-App: desktop) and only ever turns on, in memory and in both stores; HasApp is a lookup in appUsers (kept by recordLocked, refresh and Release) and feeds /api/config desktopApp, which lets that account's browser try beardrive:// links"

    class sharedPostgresDataDB {
        <<db_sql.go, Postgres hub mode>>
        +OpenSharedPostgresDataDB(dsn) *sql.DB
        8 MaxOpenConns, 2 MaxIdleConns, 45s Idle, 30m Lifetime
    }
    class pgdial {
        <<internal/pgdial>>
        +OpenDB(driver, dsn) *sql.DB
        +Connector(dsn) func(ctx) *pgx.Conn
        +UseCloudSQL(ctx, CloudSQL) close
    }
    note for pgdial "Every Postgres connection the hub opens goes through here. With nothing installed OpenDB is sql.Open and Connector is pgx.Connect, dialing the DSN's host. UseCloudSQL installs one cloudsqlconn dialer for the process (lazy refresh, optional IAM authn, public/private/psc IP): pools and the relay's LISTEN connection bind it when opened, the DSN supplies only user, database and parameters, and pgx's own TLS, fallbacks and host lookup are off."
    class OpStore {
        <<opstore.go, opstore_browse.go>>
        -w, -r *sql.DB SQLite 1-conn writer + 4-conn query_only reader, Postgres shared caller-owned pool when !ownsDB
        -ownsDB bool
        -dirsFlight singleflight.Group
        +project_files nullable cols: parent_dir, base_fold, op_unix, op_nsec
        +project_dirs(project, dir_path, parent_dir, direct_items, latest_unix, latest_nsec)
        +project_seq.dirs_seq BIGINT DEFAULT -1
        +partial indexes: idx_pfiles_live_parent, _mtime, _base_fold, _conflicts, _dir_nulls
        +OpenOpStore(driver, dsn)
        +OpenOpStoreWithDB(db, driver) ownsDB=false
        +SetMaxConns(writeMax, readMax) guarded when !ownsDB
        +HeartbeatRevision(...) SQL fallback for rollout_drain
        +ListDirPage(ctx, project, prefix, limit, cursor, sort, includeSys, vis) DirPage
        +ResolveStat(ctx, project, path, ancestors, sort, vis) ResolveStatResult
        +ResolveForward(ctx, project, path) (to, ok, err)
        +ResolveFolder(ctx, project, dir) (to, ok, err)
        +SearchPaths(ctx, project, q, prefix, kind, limitDirs, limitFiles, nameOnly, vis) SearchResult
        +Summary(ctx, project, paths, since, hasSince, vis) SummaryResult
        +ResolveWikilinks(ctx, project, targets, vis) map
        +ResolveWikilinksWithState(ctx, project, targets, vis) (map, seq, rev, err)
        +Insights(ctx, project, scope, days, drill, hasDrill, mode, heat, vis, now) InsightsResponse
        +SnapshotFiles(ctx, project, deviceID, afterPath, limit, vis) SnapshotFilesResult
        +Close() leaves shared DB open when !ownsDB
    }
    note for OpStore "project_dirs and nullable project_files dir columns stay in sync incrementally on CommitOps and via ensureDirsReady (backfillMissingDirFields + dirs_seq incremental/full catch-up outside project_seq FOR UPDATE) to survive mixed Deploy-A rollouts and deletes without scanning project_files per read. SnapshotFiles executes inside one beginReadSnapshotTx, reading project_seq (seq, max_lamport) and JournalHead (own_max_seq), paginating readable non-UTF-8 listRawLiveFiles rows across pages when len(raws) > limit, keyset-paginating live UTF-8 project_files (limit+1, skipping empty hidden-only pages), and sealing next_path via AES-256-GCM using a persistent op_keys key with AAD (project, scopeTag, email)."
    class DataIndex {
        <<dataindex.go>>
        -w, -r *sql.DB SQLite separate applier 2-conn and query_only 4-conn pools, Postgres shared caller-owned pool when !ownsDB, 2s statement timeout
        -ownsDB bool
        -querySem chan struct{} cap 4 dataQueryConns
        +OpenDataIndex(driver, dsn)
        +OpenDataIndexWithDB(db, driver) ownsDB=false
        +write(project, rows) only over an OLDER win
        +rowsDigest(where) visible (path, win)
        -beginReadTx(ctx) bounded by querySem + readTx()
        +readTx() one snapshot per query
        +dropProject(project)
        +SetMaxConns(applier, queries) guarded when !ownsDB
        +Close() leaves shared DB open when !ownsDB
    }
    note for DataIndex "One row per JSON file, and per Markdown file's frontmatter, of every project whose Data setting is on: data_items(project, path, win, sha, changed_at, changed_by, doc, error, deleted) + data_projects(complete, applied_at, gen, epoch). gen fences each pass against later writes; epoch fences completion and cached winners against a sibling's partial rebuild. On SQLite, DataIndex owns separate applier (2) and query_only read (4) pools on data-index.db; on Postgres, OpenDataIndexWithDB and OpenOpStoreWithDB share one caller-owned 8-connection pool from OpenSharedPostgresDataDB (ownsDB=false so store Close/SetMaxConns leave it intact), while DataIndex.querySem bounds read concurrency at 4 (dataQueryConns) so heavy queries cannot starve OpStore or the separate 4-connection sqlMetaStore pool. DERIVED: dropped with the setting or the project, rebuilt by the next pass. win is winKey — journal.Less as bytes over the winning op — and every upsert carries WHERE data_items.win < excluded.win, so no older fold from any process can write over a newer row; a deletion is a tombstone keyed on the path's greatest delete op for the same reason. Queries never touch a snapshot or a blob, which is what makes them the same on every instance and fast on a cold one"
    class dataProject {
        <<dataapply.go, one per project>>
        -mu one pass at a time
        -known path→win, reloaded per build epoch
        -knownEpoch int64
        +dataApplyLocked() diff snapshot.files vs index
    }
    note for dataProject "The applier follows the FOLD, never the op stream. Triggers: the refreshThen callback after a device push lands (dataApplyAsync, coalesced), inside every hub-door write's own request (dataWrote: the writer reads its write), and once after boot. Each pass diffs the whole fold, so a missed one is made up by the next. Only changed shas are fetched and decoded, a slice at a time (256 files or 16 MiB), so a first build holds one slice in memory (JSON as written; frontmatter typed by YAML; over 2 MiB or undecodable is an error row, counted by queries, never silently absent)"
    class dataQuery {
        <<dataquery.go>>
        pattern with captures, each
        where select order limit cursor group count
        +compileDataQuery(dialect, vis) dataPlan
    }
    note for dataQuery "The query carries the interpretation — nothing is declared in the project. Captures and wildcards compile to segment checks (split_part / bd_seg), a literal prefix to a key range, never regex; every value is a numbered parameter, never SQL text. Comparisons are typed (null or a string is never > 50). Folder rules become one predicate, longest prefix first, exactly as ruleFor. The ETag hashes the query, the engine version and the (path, win) of the VISIBLE matching rows, so a change behind a rule never moves it; a cursor is bound to that ETag and answers 409 once it moves. Caps (1000 rows, 1000 groups, 4 MiB, 2s, 600/min per principal) refuse rather than truncate"

    class ReadLedger {
        -repo ReadRepo
        -sessions SessionReadRepo
        -retention, sessionRetention
        -byProject project→bucket map, dirty, seen, pendingSess
        -inflightDeltas, flushGen, closed
        -flushMu sync.Mutex, flushWG sync.WaitGroup
        -ver versionGate, lastRefresh
        -refreshLocked() sibling totals plus local deltas
        +Record(...)
        +RecordSession(project, session, device, path)
        +Heat(project, prefix, days)
        +SessionPaths(project, session, device)
        +WithSessions(repo, days)
        +ShareOpens(project)
        +Close()
    }
    note for ReadLedger "In-tree repos implement readAdder: flush adds only this process's pending increments and keeps the later Last. Heat reloads sibling totals at most every two seconds and overlays unflushed increments; retention folds still use absolute PutBatch. Failed flushes retain their queued deltas."
    class ReadStat {
        +Project +Path +Day +Kind +Actor +Count +Last
    }
    class SessionRead {
        +Project +Session +Device +Path +Last
    }
    note for SessionRead "One row per (session, device, path) — the per-session detail a History run card joins its writes to, on the un-forgeable Op.Session and never on the note. Deliberately OUTSIDE ReadLedger.byKey: that map is loaded whole at boot and full-scanned by Heat on every request, hub-wide, so session cardinality in it would slow the Dashboard for projects that never ran an agent. Device is always the ownsDevice-validated id, never a client field, so a report naming someone else's session can only ever be found under the forger's own device. Its own, much shorter retention (session_retention_days, default 30) DELETES rather than folds — no heat total was ever derived from it"
    class HeatEntry {
        +Human +Agent +Share +Readers +LastRead
    }
    class ShareOpen {
        +Count +Last
    }
    note for ShareOpen "The receipt on a public link: share-kind buckets only, which is what makes Last mean last OPENED — HeatEntry.LastRead is cross-kind, so a member viewing the file in the hub would otherwise move the date. Counts, never openers: the share actor is token+IP+UA hash (token+IP alone folded a whole office into one reader, BEA-151 — the browser component is a heuristic that raises the floor, never identity, and is hashed because Record persists the actor). Keyed by path, so two tokens on one file report the same number. Callers build the map ONCE per project and index it; a per-share call is a full byKey scan per row"

    class QuotaProvider {
        <<interface>>
        +CheckWrite(org, bytes)
        +CheckSeat(org, members)
        +RecordUsage(org, bytes)
        +CheckRead(org, bytes)
        +RecordEgress(org, bytes)
    }
    class UnlimitedQuota
    class SyncEgressRecorder {
        <<interface>>
        +RecordSyncEgress(org, bytes)
    }
    note for SyncEgressRecorder "The sync proxy's meter: measured, never enforced, and never RecordEgress — that one is the counter CheckRead enforces, and when /store/* reported to it a team's own syncing spent the share allowance until every link in the org was refused. OPTIONAL (type-asserted on Server.Quota) rather than a QuotaProvider method, because the managed hub pins this repo and a new required method fails its build on the bump; a provider without it is simply not told"
    note for QuotaProvider "The read half is deliberately ASYMMETRIC. CheckRead is called on /s/* and nowhere else: a public share link is the only unauthenticated door to stored bytes, so it is the only egress a plan can cap and the only bandwidth number worth publishing. Refusing a device mid-sync would surface as ErrForbidden, which the syncer reads as 'access is gone — pause and touch nothing', so /store/* and the viewer are never checked. Metering is split by door, because (org, bytes) cannot say which door the bytes left by: RecordEgress is CheckRead's other half and reports share-link bytes ONLY, and the /store/* GET reports to SyncEgressRecorder when the provider has it — measured, never enforced. When /store/* reported to RecordEgress, a team's own syncing spent the share allowance until every link in the org was refused. Sync must never break over a bill, and never break a share link either"
    class countingWriter {
        <<quota.go>>
        +Write(p) n
        +n int64
    }
    note for countingWriter "Bills what actually reached the client. FileInfo.Size and the journal's Size are claims made BEFORE the write; a reader who abandons a download halfway must not be charged for the whole file. Used by the share route (RecordEgress) and the /store/* GET (SyncEgressRecorder). It wraps the SOCKET and gzip writes INTO it, never the reverse — this is a bandwidth meter, so a compressed response must report its compressed size, and getting that backwards meters plaintext while nothing fails"

    class grant {
        +project +org +key
        +size +expires
    }
    class reservations {
        <<Server, reserve.go>>
        reserve / reserveIfFits(org, size, ttl)
        reservedBytes(org) / outstandingLocked
        claimGrant(project, key)
        reconcileGrants(ctx, project, be)
        dropStaleLocked
    }
    note for reservations "The seam between a presigned URL and the plan it spends. CheckWrite alone answered per request, so N concurrent signs each passed against the same free space and the org wrote N times its quota. Every write door now charges billableBytes + reservedBytes(org), reserveIfFits is the compare-and-set, and a signed-but-unspent grant expires. billableBytes is zero for a blob key the store ALREADY holds: blobs are content-addressed, so rewriting one is byte-identical and grows storage by nothing. Co-editing is where that stops being an edge case — sharedfile.ts restarts every peer's idle timer on any change by anyone, so all N editors save the same converged text at once and every writer after the first is a no-op put. Charging them all billed a room of seven 7x for one blob, against a cloud counter that only ever climbs (deletes never decrement it; only the reconciler corrects it), which walked orgs into 'storage limit reached' without storing anything. Journals are exempt — they are appended to, so a rewrite really is bigger. reconcileGrants asks the backend whether the blob actually landed and either RecordUsage-s it or gives the space back — the reservation is a hold, never the accounting"

    class AnalyticsConfig {
        +Key string
        +Host string
        +Endpoint() string
    }
    note for AnalyticsConfig "Third managed-deployment seam beside Quota and Billing, but a value rather than an interface — there is nothing to implement, only a project to name. Emitted as /api/config `analytics` when Key is set; empty means the frontend loads no tracker and contacts nobody, which is what a self-hosted hub gets. Endpoint() is exported because the cloud module renders its own loader from the same value."

    class productAnalytics {
        <<Server, analytics.go>>
        capture(email, event, props) one POST, own goroutine
        captureChange(r, source, puts, deletes) files_changed
        countOps(ops, storedMax) new ops only
    }
    note for productAnalytics "The events the browser cannot see: a device syncing through /store/* never loads a page, so an agent editing files all day is invisible to the frontend's tracker. Every write door — sync, upload, remove, restore — funnels through captureChange so the file-change count is ONE event rather than a per-route set that silently misses whichever route someone forgets, and distinct_id is the same email analytics.ts identifies with so a person is not counted twice. No SDK: posthog-go would ship a tracker inside every self-hoster's binary, and capture is one JSON POST to Endpoint() + /i/v0/e/ that does nothing at all when Key is empty. Telemetry never fails a request — the POST is a goroutine and its error is a single log line. countOps needs journalDoor's storedMax because a device PUTs its WHOLE journal every cycle: counting the body would re-report the device's entire history every ten seconds. Blob PUTs are deliberately not change events, since content-addressed storage skips a blob it already holds."

    Server o-- "0..1" Source : single-volume mode
    Server o-- "0..1" Backend : Root (hub mode)
    Server o-- ProjectDB
    Server o-- AuthProvider
    Server o-- Directory
    Server o-- DeviceRegistry
    Server o-- ShareDB
    Server o-- AppDB : Apps
    Server *-- commentCache : built on first use
    commentCache ..> Backend : comments/ in the project prefix
    commentCache ..> commentEvent
    commentEvent ..> CommentThread : foldComments
    CommentThread *-- CommentAnchor
    Server ..> commentView : serveBlob
    Server ..> frameToken : handleFrame, handleRaw, authGate
    frameToken ..> Backend : hub/frame-key
    Server o-- ReadLedger
    Server o-- DataIndex : Data
    Server o-- OpStore : Ops
    DataIndex ..> sharedPostgresDataDB : shares Postgres pool (ownsDB=false)
    OpStore ..> sharedPostgresDataDB : shares Postgres pool (ownsDB=false)
    sharedPostgresDataDB ..> pgdial : OpenDB
    DataIndex ..> pgdial : OpenDB (Postgres, owned pools)
    OpStore ..> pgdial : OpenDB (Postgres, owned pools)
    sqlMetaStore ..> pgdial : OpenDB (Postgres)
    eventRelay ..> pgdial : pgRelay LISTEN via Connector
    Server *-- dataProject : per project
    dataProject ..> volume : snapshot.files, FileInfo win fields
    dataProject ..> RemoteSource : changed blobs, delete ops
    dataProject ..> DataIndex : write
    Server ..> dataQuery : /data/query, /data/describe
    dataQuery ..> pathFilter : folder rules as SQL
    mcpTools ..> dataQuery : query, describe through internalClient
    Server ..> recordingMux : Handler registers through it
    Server ..> gzipWriter : Handler wraps the whole chain (gzipResponses, outermost)
    Server o-- QuotaProvider
    Server *-- reservations : holds before it charges
    reservations *-- grant
    reservations ..> QuotaProvider : CheckWrite(size + outstanding), RecordUsage on landing
    ShareDB ..> QuotaProvider : CheckRead before the stream, RecordEgress after
    Server ..> SyncEgressRecorder : /store/* GET, when Quota implements it — never checked
    Server ..> secretScan : handleShareCreate scans the first 1 MiB unless confirmed or alreadyPublic
    Server ..> renderFindings : handleRender + renderVersion, every markdown view
    renderFindings ..> secretScan
    secretScan ..> secretFinding
    Server ..> countingWriter : every bytes-out route that bills
    Server ..> wireCodec : gzip on /store/ GET+list, inflate above spool on PUT
    Backend ..> wireCodec : httpBackend gzips a relayed PUT when sign() allows
    reservations ..> Backend : reconcile — did the blob land
    Server *-- journalDoor : /store/* is the only way a device writes
    journalDoor ..> DeviceRegistry : OwnerOf gates the journal key
    Server *-- sandboxInline : every bytes-out route
    sandboxInline <|.. printView : relaxes, by allow-modals alone
    sandboxInline <|.. editView : relaxes nothing — same sandbox as reading
    Server *-- offboard : account deletion
    offboard ..> OrgDB : orgEvictor
    offboard ..> ProjectDB : dropPerm
    offboard ..> DeviceRegistry : Release
    OrgDB ..> BuiltinAuth : seniorityLister, for the heir
    BuiltinAuth ..> DeviceRegistry : Bind at token issuance
    Server *-- AnalyticsConfig
    Server *-- productAnalytics : every write door emits files_changed
    productAnalytics ..> AnalyticsConfig : Key gates it, Endpoint() addresses it
    journalDoor ..> productAnalytics : storedMax tells this cycle's ops from the whole history
    Server *-- volume : per project, cached
    volume o-- Source

    Source <|.. DirSource
    Source <|.. RemoteSource
    MoveSource <|.. RemoteSource : optional, like Uploader — DirSource has no journals, so no moves
    MoveSource ..> moveIndex
    volume o-- moveIndex : cached with the snapshot
    moveIndex *-- pathEvent
    moveIndex ..> segment : chainSegments
    Uploader <|-- DirectUploader
    DirectUploader <|.. RemoteSource
    RemoteSource o-- Backend : Prefixed(Root, projectID)
    RemoteSource ..> commitBase : appendOpsIf, every attempt
    Backend <|-- PutSigner : optional capability
    Backend <|-- ConditionalPutter : optional capability
    Backend <|-- RangeGetter : optional capability
    Backend <|-- VersionedRangeGetter : optional capability
    Backend <|-- VersionedMetaBackend : optional atomic metadata + range
    Backend <|-- Watcher : optional capability
    Backend <|-- Grepper : optional capability
    Backend <|-- JournalAppender : optional capability (https:// v2 append)
    Backend <|-- JournalTailGetter : optional capability (https:// v2 tail pull)
    Backend <|-- ObjectStatter : optional single-key Stat
    Backend <|-- VersionedModGetter : optional single-GET LastModified
    Backend <|-- OpSyncer : optional hub v2 op sync
    Backend <|-- SnapshotSyncer : optional hub cold-join snapshot
    Backend <|-- HistoryClient : optional hub paginated history
    Server *-- eventHub : live change fan-out
    Server *-- presenceHub : who is looking at what
    eventHub *-- subscriber
    eventHub ..> eventRelay : the processes this one is not
    presenceHub ..> eventHub : publishes roster on the SAME stream
    presenceHub ..> person : rosterOf

    AuthProvider <|.. BuiltinAuth
    AccountApprover <|.. BuiltinAuth
    BuiltinAuth *-- CLIAuth : serves bdrive login
    BuiltinAuth o-- Mailer : nil → log links
    AuthProvider ..> User

    Directory <|.. LocalDirectory
    LocalDirectory *-- OrgDB : embeds
    OrgDB ..> Org
    OrgDB ..> OrgInvite
    BuiltinAuth ..> OrgDB : InviteValid wiring

    ProjectDB ..> Project
    Server *-- seedTemplate : on create, when `template` is set
    seedTemplate ..> Uploader : RemoteSource.Upload (blob, then journal)
    seedTemplate ..> ProjectDB : SetTemplate records it once
    Server *-- projectPerm : gates every per-project route
    projectPerm ..> Project : Perms + Default
    folderLevel ..> FolderRule : longest prefix
    folderLevel ..> projectPerm : base level
    pathFilter ..> folderLevel : per path
    Server *-- pathFilter : filters every read surface
    projectPerm ..> Directory : org role
    ShareDB ..> Share
    ShareDB ..> mermaidTag : markdown shares only
    ShareDB ..> openGraph : ogMeta + shareDescription/shareImage (.md branch)
    Server ..> openGraph : shellTitle + titleTag, templated into the SPA shell
    openGraph ..> ProjectDB : Get(id) for the project name
    openGraph ..> FrontmatterPair : description key
    ShareDB ..> markdownRender : RenderMarkdown (table stays)
    Server ..> markdownRender : RenderMarkdownPairs (viewer)
    markdownRender ..> FrontmatterPair
    DeviceRegistry ..> DeviceInfo
    DeviceRegistry *-- devKey : (account, id)
    RemoteSource ..> sourcedJournal : attribution comes from the journal key
    undoRunDoor ..> sourcedJournal : selects a run by the journal it was read from
    undoRunDoor ..> RemoteSource : appendOps — the whole run in one Put
    RemoteSource *-- cachedJournal : parsed ops, keyed on size+mtime+version
    ReadLedger ..> ReadStat
    ReadLedger ..> SessionRead
    ReadLedger ..> HeatEntry
    ReadLedger ..> ShareOpen
    ShareDB ..> ShareOpen : shares list joins the open count per path
    Server *-- CollabConfig : ConnectCollab at startup
    CollabConfig ..> ydocs : AttachRelay (ygo cluster/redis, Streams)
    Server *-- roomLease : one per live room, holdLease / keepLease / releaseLease
    roomLease ..> ConditionalPutter : one lease object per path in the project storage
    ydocs ..> roomLease : OnLoadDocument without a relay, every snapshot with one
    ydocs ..> textmerge : reconcile an outside write (Merge), splice it as minimal hunks (DiffHunks)
    Server ..> textmerge : mergeStaleUpload (Merge, RetainsChanges), ycollab/sync text against base_text
    Server ..> ydocs : POST ycollab/sync applies a client state, syncDurable waits for storage
    ydocs ..> ConditionalPutter : claimRoomHistory stores a seed once across processes
    QuotaProvider <|.. UnlimitedQuota
```

## MCP server (`mcp.go`, `mcpauth.go`)

A remote MCP server at `/mcp` that presents the hub's projects as one virtual
filesystem. The tools are the ones an agent already knows — read, write, edit,
grep, glob — so the agent needs no BearDrive-specific vocabulary. Every tool
re-enters the hub's own API rather than reaching for storage, which is what
keeps permissions, quota, journaling and history identical to a browser's.

```mermaid
classDiagram
    direction LR

    class PendingRepo {
        <<internal/webapp, db.go>>
        +Put(PendingGrant)
        +Get(kind, key) grant, ok
        +Take(kind, key) grant, ok
        +Delete(kind, key)
        +Prune(now)
    }
    note for PendingRepo "Short-lived single-use sign-in state — a pending bdrive login, an OAuth state nonce, an MCP consent code — in a place a SECOND PROCESS can see. Every flow that uses it spans more than one request (login is mint/approve/poll; an OAuth sign-in is redirect/callback), and while the state was a map inside one process each hop had to land on that process: a coin flip per hop behind two instances, and the real blocker on max_instance_count, not the journal. Payload is OPAQUE — those owners share a key, a deadline and single use and nothing else, so encoding each shape here would buy nothing. Take is ATOMIC (a transaction on SQL): read-then-delete let two pollers win one code, which is the bug takeGranted already fixes inside a process. Expiry is checked on READ, never left to a sweeper having run — Prune only reclaims space, and compares in Go because tenc is RFC3339Nano and strips trailing zeros, so string ordering is wrong across fractional digits"

    class MCPAuth {
        <<OAuth 2.1 AS + RS>>
        +Enabled bool
        +Grants map[id]MCPGrant
        +Clients map[id]MCPClient
        +Repo MCPRepo
        +ver versionGate
        +pending PendingRepo
        +Authorize / Token / Register
        +GrantFor(bearer) MCPGrant
        +Revoke(account, id)
    }
    note for MCPAuth "mcpauth.go — the hub is both the authorization server and the resource server, because an MCP client discovers everything from the resource URL alone: RFC 9728 protected-resource metadata points at RFC 8414 AS metadata, RFC 7591 dynamic registration mints a client, PKCE S256 and RFC 8707 resource indicators carry the rest. No pre-registration, no shared secret to paste — the user types the hub URL into their agent and the handshake does the rest. Grants and clients are re-read behind a versionGate, the same change-token check ProjectDB/OrgDB/ShareDB/DeviceRegistry use: this registry loaded once at construction and never looked again, so a grant REVOKED anywhere else stayed honoured for the life of the process. The maps are REBUILT rather than merged, because a revocation is an absence and merging can only add. `codes` is deliberately excluded — pending authorization codes are ephemeral and single-use, and a re-read must not drop a consent that is mid-flight"

    class MCPGrant {
        +ID, Account
        +ClientID, ClientName
        +Projects []string
        +Level string
        +Created, LastUsed, Expires
        +TokenDigest, RefreshDigest
    }
    note for MCPGrant "Projects is a CEILING, not a permission: it names what the human ticked on the consent screen, and every access still resolves live through projectPermOf. A project the account later loses stays listed and grants nothing. Access tokens live an hour, refresh tokens 30 days and rotate on use, so a leaked token is a bounded window and a replayed refresh is detectable"

    class consentPage {
        <<server-rendered HTML>>
        one checkbox per project
        Read only checkbox
        scope bdrive.projects.read → Read only ticked and locked
        nothing pre-checked
        shows your level per project
    }
    note for consentPage "Deliberately NOT the React app: it has to work before any grant exists, it is where a human decides what an agent may touch, and a server-rendered form has no bundle to go stale. Nothing is pre-ticked — the default answer to &quot;which projects may this agent read and change&quot; is none of them"

    class capByGrant {
        <<the one choke point>>
        capByGrant(r, projectID, have) string
        not in grant → none
        read-only grant → min(have, read)
        else have
    }
    note for capByGrant "Wraps projectPermOf, so it applies to every per-project route at once — including routes written before MCP existed and routes written after. Mutation-tested: disabling it fails 7 tests. Anything reached with an MCP bearer token is capped here or it is not capped at all"

    class mcpTools {
        <<12 tools>>
        list read glob grep
        write edit delete move
        history restore
        query describe
        refuseReadOnly() on every writes tool
    }
    note for mcpTools "mcp.go — list and glob are the ls/tree pair; grep is an on-demand bounded scan (2000 files / 64 MiB / 200 matches), no index to build or invalidate. history and restore are the two BearDrive has that a local filesystem does not, and they are why an agent can undo itself. Bounds are reported in the output, never silent: a truncated grep says so, because a scan that quietly stopped reads to an agent as proof the string is absent"
    note for mcpTools "write and edit given a sha the file has moved on from are not refused outright: checkStale returns staleShaError carrying the full older sha, edit applies its substitution to that version, and both send it as the If-Match base so the upload door merges it with what landed since (mergeStaleUpload). Only the same lines changed two ways still come back as stale."

    class internalClient {
        <<mcp.go>>
        re-enters Server.apiMux
        memWriter captures the response
        withGrant + withUser on the context
    }
    note for internalClient "A tool builds an http.Request and sends it through the hub's OWN mux instead of calling handlers directly, so permissions, folder rules, quota, journaling, history and read telemetry all happen exactly once, in the code that already does them. apiMux is the BARE mux, not the wrapped handler — the wrapper re-authenticates from cookies, and an MCP request has none"

    class fileURL {
        &lt;&lt;mcp.go&gt;&gt;
        origin off the request (mcpBaseKey)
        /&lt;project-ID&gt;/&lt;percent-encoded path&gt;
    }
    note for fileURL "Every tool that names a file prints that file's hub page beside the path, so an answer can link what it is talking about instead of naming a path a human then has to go and find. Emitted rather than described in the instructions, because a formula the agent applies gets it wrong twice over: the paths these tools print carry the project NAME, and the viewer resolves a name only when it is unique among the READER's projects; and each segment needs percent-encoding with the separators left literal. The origin comes off the request for the same reason issuer() does — one hub answers on a tunnel, a LAN address and a public name. grep match rows are the one place with no link: a row is path:N:text and a trailing links block is path-shaped lines with no line number in them, which broke the first reader that parsed it — files_only is the grep mode whose rows carry the link"

    class recordAgentRead {
        ReadKindAgent
        actor mcp:&lt;grantID&gt;
    }
    note for recordAgentRead "An MCP read is an AGENT read, not a human one — the Knowledge insights split is only meaningful if the two are actually distinguished. The grant id never escapes: heatByDevice skips any actor that is not shaped like a device id, so the identity-free heat API stays identity-free"

    MCPAuth ..> PendingRepo : consent codes, so another instance can exchange them
    MCPAuth *-- MCPGrant
    MCPAuth *-- consentPage
    MCPAuth ..> capByGrant : grant on the request context
    capByGrant ..> projectPerm : caps the resolved level
    mcpTools ..> internalClient : every tool
    mcpTools ..> recordAgentRead : read
    mcpTools ..> fileURL : link beside every named file
    internalClient ..> Server : apiMux
    Server *-- MCPAuth
```

## Metadata persistence (`MetaStore`)

Service structs keep in-memory maps + logic; every change persists as one
record through a typed repo. Blobs and journals never touch this layer.

Two things changed shape here. Every service now `refresh()`es — re-reads its
repo before any decision — because a hub is not always one process: with two
replicas over one Postgres, a revocation or a removal only took effect on the
replica that served it, and the other kept honoring the old map until restart.
And a whole-record `Put` is no longer the only write: the row-scoped
interfaces below let a permission or a membership persist as ONE row, so two
concurrent grants stop overwriting each other's map.

```mermaid
classDiagram
    direction LR

    class MetaStore {
        <<interface>>
        +Accounts() AccountRepo
        +Projects() ProjectRepo
        +Orgs() OrgRepo
        +Shares() ShareRepo
        +Devices() DeviceRepo
        +Reads() ReadRepo
        +SessionReads() SessionReadRepo
        +MCP() MCPRepo
        +Apps() AppRepo
        +Close()
    }

    class AccountRepo {
        <<interface>>
        +Load() +PutAccount +DeleteAccount +PutToken +DeleteToken +PutPolicy
    }
    class ProjectRepo {
        <<interface>>
        +Load() +Put +Delete
    }
    class OrgRepo {
        <<interface>>
        +Load() +PutOrg +DeleteOrg +PutInvite +DeleteInvite
    }
    class ShareRepo {
        <<interface>>
        +Load() +Put +Delete
    }
    class DeviceRepo {
        <<interface>>
        +Load() +Put +Delete(user, id)
    }
    class AppRepo {
        <<interface>>
        +Load() apps, keys
        +PutApp +DeleteApp(and its keys) +PutKey +DeleteKey
    }
    note for AppRepo "apps.json (file) / apps + app_keys (SQL). A key is stored as its DIGEST; the plaintext exists once, in the answer that minted it, and the list API never returns the digest either"
    class MCPRepo {
        <<interface>>
        +LoadGrants() +PutGrant +DeleteGrant
        +LoadClients() +PutClient
    }
    note for MCPRepo "mcp.json (file) / mcp_grants + mcp_clients (SQL). A grant stores project IDs and token DIGESTS, never a token — the same posture as device tokens in AccountRepo. Clients are separate because dynamic registration (RFC 7591) mints one before any human has consented to anything"

    class Versioned {
        <<optional interface>>
        +Version() (string, error)
    }
    note for Versioned "Every registry re-reads its whole store before every authorization decision — a correctness floor, not a cache. This is that read made cheap: one os.Stat (file) or one lookup on a per-registry meta_version counter bumped inside every write transaction (SQL). A repo that cannot answer, or errors, counts as CHANGED, so the fallback is the unconditional re-read. Not a TTL: a moved token is always followed by the full re-read"

    class versionGate {
        <<per registry>>
        -token, valid
        -localGen uint64
        -reads coalescedRead
        -loadMu sync.Mutex
        +stale(repo, mu) token, bool
        +syncLoad(repo, mu, loadFn) error
        +fresh(token)
        +noteMutation()
        +invalidate() force the next reload
    }
    class coalescedRead {
        -busy, next *readCall
        +do(read) token, error
    }
    versionGate *-- coalescedRead
    note for coalescedRead "The version read runs with the registry's lock RELEASED and is shared: a caller never takes the answer of a read already in flight when it arrived (it may predate a change the caller must see) — it joins the NEXT read, which starts when the current one ends. However many requests ask at once, at most two reads per registry are outstanding, and every answer comes from a read that began after its caller asked. Under load this is what stopped every authorization read on the hub from queueing behind one query"

    class rowScopedProjectRepo {
        <<optional interface>>
        +PutMeta(p)
        +PutPerm(project, email, level, by)
        +PutFolder(project, rule)
        +PutAppFolder(project, g) +DropAppFolder(project, prefix, app)
        +DropFolderPerm(project, prefix, email)
        +DeleteFolder(project, prefix)
    }
    class rowScopedOrgRepo {
        <<optional interface>>
        +PutOrgMeta(o)
        +PutMember(org, email, role, joined)
    }
    note for rowScopedProjectRepo "Type-asserted, not part of ProjectRepo/OrgRepo, so a third-party MetaStore stays valid — the whole-record Put is still the fallback. All four in-tree repos implement them. An empty level or role means delete the row. ProjectDB.put / putPerm and OrgDB.putOrg / putMember write through them and roll the in-memory map back when the write fails, so the map and the store can no longer disagree"

    class ownerGuardedOrgRepo {
        <<optional interface>>
        +PutMemberGuarded(org, email, role, joined) error
    }
    class orgCreator {
        <<optional interface>>
        +CreateOrgIfAbsent(o) created, error
    }
    class projectCreator {
        <<optional interface>>
        +CreateProjectIfAbsent(p) id, created, error
    }
    class shareExpiryUpdater {
        <<optional interface>>
        +UpdateExpiry(token, expires) error
    }
    class readAdder {
        <<optional interface>>
        +AddBatch(deltas) error
    }
    class deviceHeartbeatWriter {
        <<optional interface>>
        +TouchLastSeen(user, id, at) error
    }
    note for ownerGuardedOrgRepo "db.go — optional store-side capabilities preserve the base MetaStore repo interfaces. Membership writes count owners under the write lock; org/project creation checks uniqueness there; expiry updates refuse a revoked share; additive read flushes retain sibling counts; per-minute device heartbeats update last_seen in place without bumping meta_version. Both in-tree backends implement every capability, with compile-time assertions."

    class storable {
        <<db.go — one gate>>
        storable / storableMap
        checkAccount checkToken checkProject
        checkOrg checkInvite checkShare
        checkDevice checkReadStat checkSessionRead
    }
    note for storable "Called at the top of every repo write in BOTH backends. A NUL byte or invalid UTF-8 in a name is accepted by JSON and rejected by Postgres, so the file backend used to persist rows the SQL backend would refuse — the same hub, migrated, would silently lose them. Refusing at one gate makes the two backends agree on what is storable"
    class ReadRepo {
        <<interface>>
        +Load() +PutBatch +DeleteBatch
    }
    note for ReadRepo "batch-oriented: one flush = one write"
    class SessionReadRepo {
        <<interface>>
        +PutBatch +ListBySession +PruneBefore
    }
    note for SessionReadRepo "read_sessions / sessions.json — never Load()ed whole; queried by (project, session, device) and pruned by date, which is what keeps the boot load and Heat's scan the size they are today"

    class fileMetaStore {
        JSON files, atomic rewrite per change
        repo writes hold fileMu across reload, mutate, atomic rename
    }
    class fileMu {
        <<db_file.go, per repo>>
        -mu sync.Mutex
        -lock stable path.lock
        -f held flock descriptor
        -err failed acquisition, writes refused
        +Lock() +Unlock()
    }
    fileMetaStore *-- fileMu : repos serialize local processes
    note for fileMu "The separate lock file survives data-file atomic renames. Reads can continue after an acquisition failure, while every write fails closed. Requires a shared filesystem with working flock; SQL transactions provide multi-host coordination."
    class sqlMetaStore {
        one database/sql impl
        sqlite (modernc) or postgres (pgx, pgMaxOpenConns=4 isolated)
        +OpenSharedPostgresDataDB(dsn) shared 8-conn data pool
        +schema_meta version row
        +addColumns(cols, guarded) ALTER
        +device_rows keyed (user, id)
        +lockReg(tx, reg) serialize store-side checks
    }
    note for sqlMetaStore "ProjectRepo.Put is transactional over projects + project_perms + project_folders + project_folder_perms, and is the FALLBACK path — a single grant goes through PutPerm, a single rule through PutFolder. project_folders is a GUARDED TABLE: recreating it empty reads as &quot;nothing is restricted&quot;, so migrate refuses when the recorded schema version says it should exist. So are project_perms (1), project_folder_perms (2) and project_app_folders (3): they hold denials, and an empty one drops every none. Compile-time assertions keep both backends satisfying rowScopedProjectRepo, which is reached by type assertion and would otherwise degrade silently."
    note for sqlMetaStore "addColumns takes a second, GUARDED set. Probing the live columns and re-adding a missing one is how a running hub gains a field on restart, but on a security column (projects.default_level) it is also how a downgrade silently re-creates it EMPTY — every project back to its default visibility. A guarded column missing from a non-empty table past schema version 0 is now a hard startup error. device_rows is the new (account, device) primary key, copied once from the old id-keyed devices table, which is left in place"

    MetaStore <|.. fileMetaStore
    MetaStore <|.. sqlMetaStore
    MetaStore *-- AccountRepo
    MetaStore *-- ProjectRepo
    MetaStore *-- OrgRepo
    MetaStore *-- ShareRepo
    MetaStore *-- DeviceRepo
    MetaStore *-- ReadRepo
    MetaStore *-- SessionReadRepo
    MetaStore *-- MCPRepo
    MetaStore *-- AppRepo

    class BuiltinAuth
    class ProjectDB
    class OrgDB
    class ShareDB
    class DeviceRegistry
    class ReadLedger
    class MCPAuth
    class AppDB {
        <<apps.go>>
        -apps -keys -digest→key
        +Create(org, name, creator) +Delete
        +Mint(app, by) bda_ key, once +Revoke
        +Authenticate(key) App, AppKey, last_used ≤1/min
    }
    class AppKey {
        +ID +App +Digest +Hint
        +Created +LastUsed
        +MintedBy member
    }
    AppDB *-- AppKey
    note for AppKey "Works only while MintedBy could still mint it (Server.keyStands): an owner, or a member who created the app. A key minted before keys were attributed has no MintedBy and was an owner's"
    note for AppDB "Apps are org-owned principals for servers, in the hub's own metadata rather than the AuthProvider's directory, so they work under any provider. authGate resolves a bda_ key BEFORE the provider (appUser) and admits it to POST data/query|describe and GET history only (appRoute) — everything else is 403. The app acts as app:<id>, a key every email-keyed grant map takes as is; roleIn answers RoleApp for an app of the project's own org, and projectPermWithRole gives RoleApp its EXPLICIT grant only: never the project default, never admin. Any org member creates apps at /api/orgs/<org>/apps; the member who created one, or an owner, manages it; refresh() through versionGate means a key revoked on one hub process stops on all"
    AppDB o-- AppRepo
    AppDB *-- versionGate

    BuiltinAuth o-- AccountRepo
    ProjectDB o-- ProjectRepo
    OrgDB o-- OrgRepo
    ShareDB o-- ShareRepo
    DeviceRegistry o-- DeviceRepo
    ReadLedger o-- ReadRepo
    ReadLedger o-- SessionReadRepo
    MCPAuth o-- MCPRepo

    BuiltinAuth *-- versionGate
    ProjectDB *-- versionGate
    OrgDB *-- versionGate
    ShareDB *-- versionGate
    DeviceRegistry *-- versionGate
    ReadLedger *-- versionGate
    versionGate ..> Versioned : asks before every reload
    fileMetaStore ..> Versioned : mtime + size
    sqlMetaStore ..> Versioned : meta_version row per registry
    fileMetaStore ..> rowScopedProjectRepo : its project and org repos also implement
    sqlMetaStore ..> rowScopedProjectRepo : its project and org repos also implement
    fileMetaStore ..> rowScopedOrgRepo
    sqlMetaStore ..> rowScopedOrgRepo
    ProjectDB ..> rowScopedProjectRepo : one perm, one row
    OrgDB ..> rowScopedOrgRepo : one member, one row
    fileMetaStore ..> ownerGuardedOrgRepo : org repo
    sqlMetaStore ..> ownerGuardedOrgRepo : org repo
    fileMetaStore ..> orgCreator : org repo
    sqlMetaStore ..> orgCreator : org repo
    fileMetaStore ..> projectCreator : project repo
    sqlMetaStore ..> projectCreator : project repo
    fileMetaStore ..> shareExpiryUpdater : share repo
    sqlMetaStore ..> shareExpiryUpdater : share repo
    fileMetaStore ..> readAdder : read repo
    sqlMetaStore ..> readAdder : read repo
    sqlMetaStore ..> deviceHeartbeatWriter : device repo
    OrgDB ..> ownerGuardedOrgRepo : last-owner guard
    OrgDB ..> orgCreator : deterministic personal-org creation
    ProjectDB ..> projectCreator : org and case-insensitive name uniqueness
    ShareDB ..> shareExpiryUpdater : update existing only
    ReadLedger ..> readAdder : flush local increments
    DeviceRegistry ..> deviceHeartbeatWriter : heartbeat last_seen in place
    fileMetaStore ..> storable : before every write
    sqlMetaStore ..> storable : before every write
```
