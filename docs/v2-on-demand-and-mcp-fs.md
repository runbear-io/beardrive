# BearDrive v2: on-demand files and an MCP file system

Status: proposal, 2026-12-20. Base: `origin/v2` at `4b742b58` (v2 + main up to v0.23.0).
Inputs: `research/2026-11-26-on-demand-files-research.md` (internal research notes),
`research/2026-12-12-flashdrive-gap-and-gtm-plan.md`, `docs/mcp-server-prd.md`,
`desktop/DESIGN.md`, the PR #432 merge review (problem 3).

## 1. Problem

A teammate joining a project waits for every byte before the folder is useful
(13.8 GB on `team/`). An agent with no terminal reaches the project through the
hub MCP server, whose tools behave a little differently from the folder (move
copies bytes and is capped, comments are missing). The Mac app can browse but
not open, edit or comment. Each of these is a separate small gap, and together
they make BearDrive feel harder than a shared drive.

Much of the machinery already exists, and v2 builds on it instead of starting over:

| Exists today (on main) | Where |
|---|---|
| Lazy mode: files over 64 KiB stay on the hub until read; folder pins; 2 GiB LRU blob cache | `cmd/bdrive/lazy.go`, `internal/syncer/lazy.go`, `store.EvictLazyBlobs`, `config.Lazy` |
| The invariant that makes lazy safe: a lazy path never enters the state cache, so its absence is never a delete | `syncer.lazyUnmaterializedOverlay` |
| Hub MCP: list, read, glob, grep, write, edit, delete, move, history, restore, query, describe | `internal/webapp/mcp.go` |
| Local stdio MCP with the same names (no move, no comments) | `cmd/bdrive/mcplocal.go` |
| Review comments on the hub (`/api/p/<id>/comments`), `bdrive comments` | `internal/webapp/comments.go`, `cmd/bdrive/comments.go` |
| Mac app: the hub frontend served over local state by a sidecar, read-only | `desktop/DESIGN.md` |
| Fast join from a fold snapshot | `GET /api/p/<id>/sync/snapshot` (#419) |

**Goals.** (1) Stay compatible with main; break only when critical. (2) A project
appears at once and costs only the disk it uses. (3) MCP behaves like the folder.
(4) Open, edit and comment from the Mac app and the web app with one UI codebase.
(5) Fewer steps for every common task.

**Non-goals for v2.** A kernel mount of any kind (FUSE, NFS loopback, File
Provider, FSKit). Windows. Live co-editing inside the Mac app. A hub search
index. Any change to the journal format or to `Replay`. Taking a file off disk
without the user asking.

## 2. On-demand files

### 2.1 Pick: no placeholder on disk; hydrate on open

A file kept on the hub is **absent** from the working folder. It is not a
stub, not a sparse file and not a File Provider item. It is visible wherever
BearDrive draws the tree from the journal fold: the Mac app, the web app,
`bdrive ls`, both MCP servers, and one line in the agent hook. Opening it
**hydrates** it: BearDrive downloads the blob, writes the real file, and adds
it to the state cache. From then on it is an ordinary synced file.

Why not the alternatives:

- **Sparse or zero-byte placeholder.** It is a regular file, so every tool
  treats it as content. `grep` matches zeros or nothing, an editor opens
  garbage and saves it, and the scanner sees a size and mtime it must never
  journal. Keeping it safe would need a "this file is fake" flag checked in
  scan, `Drift`, `Explain` and `bdrive grep`. One missed check would publish an
  empty file to the whole team. An absent file needs no such flag.
- **File Provider.** A read from an agent started by launchd fails with
  `EDEADLK` (claude-code #40783, closed "not planned"). It also needs a signed
  Swift extension, which the Tauri app does not have. This is roughly 2 to 3
  months of work for a product whose main readers are agents.
- **FUSE / NFS loopback.** These give real transparency, but they need a
  mount layer and a macOS spike (research §8, phases 2 and 3). They are the
  post-v2 path and read the same fold and cache, so nothing here is undone.

**Invariants, and why each one holds without new code in the scan:**

- *A placeholder is never journaled as a delete.* The scan mints a delete only
  for a path that is in the state cache and missing from disk. A lazy path is
  never in the cache (`lazyUnmaterializedOverlay`). With no file on disk there
  is nothing to read as empty content either.
- *Scan before pull.* Hydrate and free (2.3) run under the volume flock, the
  same lock `Cycle` holds, so they never interleave with a scan. Hydrate writes
  only paths absent from disk, so there is no local edit it could overwrite and
  nothing a prior scan would have needed to capture.
- *Never clobber dirty files.* Hydrate writes only a path that is absent from
  disk. If a file appeared there meanwhile, the normal adopt path decides
  (`syncer.go`: a local file at a path the project holds is adopted, or merged
  as an edit). Free refuses any file whose size or mtime differs from the cache.

### 2.2 Cache and eviction

- **Cache directory:** the volume's own content-addressed blob store,
  `~/.bdrive/volumes/<volume-id>/blobs/`. A blob is named by its SHA-256, so a
  cached copy is valid exactly when the fold still points at that SHA. There is
  no ETag round trip and no staleness check.
- **Eviction (automatic, blobs only):** `EvictLazyBlobs`, LRU by blob mtime
  (a read touches the mtime), down to `lazy.cache_max` (default 2 GiB). It
  never evicts a blob the hub does not hold yet (past the push cursor) or one
  that backs a file on disk. Unchanged.
- **Files on disk are never evicted automatically.** A hydrated file leaves
  the disk only through an explicit Free (2.3). This is the iCloud "Keep
  Downloaded" model without the surprise of a file disappearing from under an
  open editor.

### 2.3 The pinned set, open and free

- **Pinned set:** `lazy.pinned` in `.bdrive/config.json`. It is per mount and
  never synced, so one teammate's offline set never changes another's.
  `IsPinned` already accepts file paths as well as folders. v2 exposes file
  pins in the CLI and the app. A pinned path always downloads and is never
  freed.
- **Open = hydrate one file:** `bdrive open <path>`, the app's Open button, and
  "Reveal in Finder". `Session.Hydrate(paths)` takes the volume flock,
  fetches each blob (`fetchBlob`, chunked over 4 MiB), writes the file with the
  existing materialize writer and records its cache entry. No new state file is
  needed: once a path is in the cache, `lazyUnmaterialized` is false for it and
  it syncs like any file. The opener runs after the write.
- **Free = dehydrate one file or folder:** `bdrive free <path>`, "Free up
  space" in the app. Free refuses a pinned path, a dirty file, or a file whose
  blob is not pushed yet. Otherwise, under the flock, it **drops the cache
  entry first** (atomic state write), then removes the
  file. If the process crashes between the two steps, an untracked file stays
  at a path the project holds, and the next scan adopts it. The reverse order
  would leave a cached path missing from disk, which is a delete. That is why
  the order is fixed. A file at or under the eager limit is always local, so
  Free reports it as kept rather than freeing it and having the next cycle
  download it again.
- **Default for new projects:** `bdrive init` and the Mac app's connect flow
  turn lazy mode on (`--no-lazy` turns it off). Existing mounts keep their
  setting. Together with `/sync/snapshot`, the tree is browsable as soon as the
  journals arrive. Small files fill in behind it, pinned folders first.
- **Agents:** the UserPromptSubmit hook adds one line when a mount has files on
  the hub: how many there are, and "read them with `bdrive cat` or the
  BearDrive MCP `read`; `bdrive open <path>` puts one on disk". An agent's
  built-in Read on an absent file gets "no such file", so this line is what
  makes lazy safe as a default.

## 3. MCP as a file system

One tool surface, served twice: the hub at `/mcp` (for agents with no folder)
and `bdrive mcp` over stdio (for agents beside a synced folder). Names,
arguments, result text and error text are the same on both. An agent that
learned one has learned the other. Every write lands as the **same journal
ops a person's edit in the folder would produce**. There is no MCP-only op.

| Tool | Args | Local folder equivalent | Journal effect |
|---|---|---|---|
| `list` | `path`, `recursive` | `ls` | none; each entry has size, sha, and `on hub` if lazy |
| `read` | `path`, `offset`, `limit`, `raw` | `cat` | none; prints the sha. Lazy: fetched into the blob cache, **not** hydrated |
| `glob` | `pattern` | `find -name` | none |
| `grep` | `pattern`, `path`, `glob` | `rg` | none; local files plus hub-side grep for on-hub files, caps reported |
| `write` | `path`, `content`, `sha?` | save a file | one `put` (new blob); `sha` = compare-and-swap |
| `edit` | `path`, `old`, `new`, `sha?` | edit in place | one `put`; refused if `sha` moved |
| `delete` | `path` or `paths`, `confirm?` | `rm` | one `delete` per file; >20 in 10 min needs `confirm` |
| `move` | `from`, `to` | `mv` | `put(to, same blob)` + `delete(from)`; **not** a loss (see below) |
| `history` | `path` | History tab | none |
| `restore` | `path`, `sha` | History → Restore | one `put` of the old blob |
| `comments` | `path?`, `status?` | the viewer's comment pane | none; hub comment store |
| `comment` | `path`, `text`, `quote?` or `thread`, `resolve?` | leave, reply to, resolve a comment | none; one comment object |

`query`/`describe` (data queries) stay hub-only. There is no `mkdir`: folders
exist because files do, the same as in a synced folder.

**Move (fixes PR #432 review, problem 3).** Today `mcpMove` reads the bytes,
re-uploads them (capped by size) and then calls `mcpDelete` without `confirm`.
After about 20 moves in 10 minutes, a move copies the file and then refuses the
delete, which leaves duplicates. v2 changes three things:

1. A move journals `put(to)` with the **source's blob SHA** and then
   `delete(from)`, in one append under the hub's device. No bytes are copied
   and there is no size cap. These are the two ops a local `mv` produces, so
   an old client replays them unchanged.
2. A move never calls `admit`. The local large-delete hold already treats a
   delete whose blob reappears at another path in the same scan as a move,
   not a loss (`syncer.go`, the hold's moved/lost split). The hub now applies
   the same rule.
3. The local server gains `move` as `os.Rename` inside the folder, with the
   hub's refusals (target exists, target is a folder, across projects). The
   next scan journals it, and the hold counts it as a move. A source that is
   on the hub is hydrated first (2.3), so the scan sees its blob at `to`.

**Comments.** The hub tools read and write the existing comment store
(`comments/` in the project prefix, never synced) through the same handlers as
`/api/p/<id>/comments`, at the caller's permission. The local server calls that
API with the device token, as `bdrive comments` does today. When the hub is
unreachable, it returns "comments need the hub". Comments are never cached
locally, so the local server cannot show a stale thread as the truth.

**Permissions** are unchanged. On the hub, every tool goes through
`mcpAuthorize` and the folder `pathFilter` (a hidden path is "not found"). The
local server refuses writes under a read-only prefix from `/api/p/<id>/scope`,
as `bdrive mcp` does today. A read-only MCP grant (#418) refuses `write`,
`edit`, `delete`, `move` and `restore`. It allows `comment`, because the hub's
comment routes need only read permission: a reviewing agent can leave notes
without being able to change a file.

## 4. Open, edit and comment in the Mac app and the web app

One frontend (`internal/webapp/frontend`), one set of components, one route
table. The Mac sidecar serves the same `/api/*` contract as the hub. The only
fork is in what each server answers. A capability flag in `/api/config`
switches an affordance on, never a second component.

| Action | Web app (hub) | Mac app (sidecar) |
|---|---|---|
| Browse | fold of hub journals | fold of local journals, with `on hub` badges on absent files |
| Open | viewer at `/<id>/<path>` | same viewer; **Open in app** hydrates, then calls the OS opener; **Reveal in Finder** hydrates, then reveals |
| Edit | `/<id>/edit/<path>`, live co-editing room | same route and editor component; saves to the working folder with `base` sha compare-and-swap; the daemon syncs it |
| Comment | `/api/p/<id>/comments` | sidecar proxies to the project's hub with the device token (as it does shares today) |
| Keep / free | not shown | **Keep on this Mac** (file pin), **Free up space** (2.3) |

- **Sidecar writes.** `Server.Desktop` stops forcing `PermRead` for the file
  route only. `PUT /api/p/<id>/file?path=&base=<sha>` writes through the same
  staged-swap code the local MCP `write` uses (`swapIn`, which keeps a
  displaced writer's bytes aside), so an agent saving the same file at the
  same moment is never silently overwritten. Writes keep the existing
  custom-header CSRF guard and the per-launch bearer token (desktop phase 3).
- **No live co-editing on the Mac in v2.** Proxying the hub room's websocket
  adds a second writer path where cross-process leases already live. When
  presence shows someone in the room, the Mac editor offers "open live in the
  browser"; a save still works, and the hub splices it in as one edit.
- **The sidecar lists from the fold, not the folder.** Today it browses the
  working folder, which would hide every absent file. v2 serves the tree and
  file bodies from the CLI's `projectView` (fold + disk + blob cache + hub
  fetch, the view `bdrive cat` and the local MCP already use). Viewing an
  absent file therefore reads through the cache without hydrating it, and
  comments work on it because they are hub state keyed by path.

**Fewer steps (goal 5), measured as clicks or commands from nothing to the
task:**

| Task | Today | v2 |
|---|---|---|
| Join a 10k-file project, see its tree | wait for the full download | tree in seconds |
| Open a big PDF / edit a note in the Mac app | not possible in the app | one click each |
| Get disk back | no way to drop a downloaded file | Free up space |
| Agent renames 30 files / answers a comment | duplicates after 20 / needs a terminal | works over MCP |

## 5. Compatibility with main

**No breaking change is needed.** Nothing below changes the journal format,
`Replay`, the store schema or a wire route that an old client calls.

| Surface | Change | What a main (v0.23) client sees |
|---|---|---|
| Journal | none; move = existing `put` + `delete` ops | replays it like a local `mv` on a peer |
| `.bdrive/config.json` | `lazy` block already on main; file entries in `pinned` | main reads the same block; a file pin works there too (`IsPinned`) |
| `init` default | lazy on for **new** mounts only | unaffected; a v2 mount opened by a main binary keeps lazy, which main supports |
| Store schema | none (cache drop and blob mtime already exist) | — |
| Hub MCP | `move` no longer copies or counts as deletes; new `comments`, `comment` | MCP clients discover the new tools; old tool args unchanged |
| Hub HTTP | none for the hub; `PUT …/file` and the comment proxy exist only on the sidecar | — |
| Sidecar | lists from the fold; accepts file writes | the app and its sidecar ship together, so there is no cross-version pair |

The one behavior change a user can notice is the lazy default. An agent's
built-in Read on a large file in a new project now gets "no such file" until
the file is opened. This is deliberate: it is what makes a project appear at
once (goal 2). Two things cover it: the hook line (2.3) and `--no-lazy`.

## 6. Tasks

Each task is one PR into `v2` with the test that proves it. Task a is this doc.

**b. MCP move as a move.** Hub `mcpMove` journals `put(to, source sha)` +
`delete(from)` with no byte copy, no size cap and no `admit`. Local `bdrive
mcp` gains `move`. *Done:* a hub test makes 30 moves in one minute and all
succeed with no duplicate left; the journal shows the same blob SHA at `to`; a
syncing peer replays the two ops and converges; a local-MCP move of 25 files
is not held by the large-delete hold.

**c. Comments over MCP.** `comments` and `comment` on both servers, sharing the
hub comment handlers; the local server proxies with the device token and says
"comments need the hub" when offline. *Done:* hub test: a folder-hidden path's
comments are "not found"; a read-only grant can comment and cannot write;
`cli_e2e` test: an agent lists, replies to and resolves a thread through local
`bdrive mcp`, and the viewer API shows it resolved.

**d. Open, free, file pins, hook line.** `Session.Hydrate` / `Session.Free`
under the flock; `bdrive open`, `bdrive free`, `bdrive pin <file>`; the hook's
on-hub line. *Done:* multi-device `syncer_test`: free a clean file and no
device ever sees a delete op; a peer's later edit to a freed file stays on the
hub; free refuses dirty, pinned and unpushed files; a crash injected between
the cache drop and the unlink leaves a file the next scan adopts with no
delete; hydrate onto a path where a local file just appeared adopts instead of
overwriting.

**e. Mac app open, edit, comment; lazy by default.** The sidecar lists from
`projectView`, accepts `PUT …/file` with `base` CAS, proxies comments; the
frontend gains Open in app, Reveal, Keep on this Mac, Free up space and
on-hub badges behind `/api/config` flags; `init` and the connect flow default
to lazy. *Done:* `desktop_test` writes through the sidecar and sees the op
after one cycle, and a concurrent agent write is kept aside, not lost;
a desktop Playwright spec opens, edits and comments on an absent file;
the onboarding e2e shows the tree before small files finish downloading. If
this PR runs long, split the `init` default into its own PR.

**After v2 (not in this plan):** the macOS NFS loopback spike and Linux FUSE
(research §8 phases 2 and 3), which read the same fold and cache; live
co-editing in the Mac app.
