# BearDrive — Google Drive for AI agents

[![Star on GitHub](https://img.shields.io/github/stars/runbear-io/beardrive?style=flat&logo=github&label=star%20this%20repo&color=f5a623)](https://github.com/runbear-io/beardrive)
[![Go Reference](https://pkg.go.dev/badge/github.com/runbear-io/beardrive.svg)](https://pkg.go.dev/github.com/runbear-io/beardrive)
[![Website](https://img.shields.io/badge/website-beardrive.ai-f5a623)](https://beardrive.ai)
[![Docs](https://img.shields.io/badge/docs-docs.beardrive.ai-2f81f7)](https://docs.beardrive.ai)

**[beardrive.ai](https://beardrive.ai)** · [Docs](https://docs.beardrive.ai) · [Managed cloud: free personal workspace on signup](https://beardrive.ai/pricing/)

**BearDrive** mounts any folder as a synced volume: its contents stay
synchronized across all your devices and teammates through a BearDrive
**hub**, every change is tracked (who, when, on which device), and
everything keeps working offline. The CLI is `bdrive`; a hub is a
`bdrive serve` server you (or we) run on an object store — clients sync
through it over HTTPS and never touch the storage directly.

What it's for, first and foremost: **sharing context across AI agents** —
give every agent on the team the same folder as memory, and your agent
knows what their agent knows. (People are covered too: any synced file
becomes a public URL that renders as a page.) Notes, plans, findings, and
artifacts follow the team everywhere — and unlike a memory API, they stay
**real files with provenance**: every change is attributed to the human,
agent, and device that made it, and the hub's Dashboard shows what your
agents actually read (and which hot-but-stale docs nobody maintains).

<p align="center">
  <img src="docs/assets/insights.png" alt="Knowledge Insights — every file plotted by agent/human reads vs staleness; hot-but-stale docs are the danger zone" width="820">
</p>

| Browse with read heat | Public share pages |
|---|---|
| ![Folder listing with per-file agent read counts and change feed](docs/assets/browse.png) | ![A shared markdown file rendered as a public page](docs/assets/share.png) |

```console
$ bdrive login https://your-hub   # once per device — self-host a hub in ~10 min (docs/self-hosting.md)
$ cd ~/workspace && bdrive init
initialized /Users/snow/workspace
  server:  https://your-hub
  project: workspace (7f3a2c91-4d5e-4b8a-9c17-2ad0f6b3e9c4)
  claude   hooks registered  →  /Users/snow/.claude/settings.json
  login:   autostart registered  →  ~/Library/LaunchAgents/ai.beardrive.daemon.plist
  daemon:  running (pid 55434, scan 3s, remote sync 10s)
```

> BearDrive Cloud — zero-setup, bare `bdrive login`, free personal
> workspace on signup — at [beardrive.ai](https://beardrive.ai). Or
> self-host your own hub.

On another machine:

```console
$ bdrive login https://your-hub && cd ~/workspace && bdrive init
# … connect the same project; the files appear and stay in sync
```

## What this looks like

Say your teammate Dana spent yesterday afternoon with her agent working out
why checkout fails for EU cards, and the agent wrote it down. Today you hit a
related bug. Here's the difference a shared folder makes.

**Without one**, your agent starts from nothing:

> **You:** why do EU checkouts fail?
>
> **Agent:** Let me investigate — searching the payment flow…

Some minutes and a few thousand tokens later it rediscovers what Dana's agent
already knew. Or it reaches a different conclusion and writes a second doc
that quietly contradicts hers.

**With BearDrive**, the folder is already fresh before the agent reads a
single file — the pull hook runs the moment you hit enter:

> **You:** why do EU checkouts fail?
>
> **Agent:** `shared/findings/eu-checkout.md` [🔗](https://your-hub/p/…)
> covers this. Dana's agent traced it to the 3-D Secure redirect dropping the
> session cookie on Safari, and the fix it proposes isn't applied yet. Want me
> to apply it?

When your agent writes its own findings down, the push hook puts them on the
hub seconds later, and Dana's next session starts from *your* work. Both
directions, no one exporting or pasting anything.

Because these are real files, the same folder is also a website: any file can
become a public link that renders as a page, the History view shows who
changed what from which device, and the Dashboard shows which docs your agents
actually read (and which hot ones nobody maintains).

## Features

- **Any folder is a project** — `bdrive init` turns any folder into a synced
  project. Files are *real files on disk*: every tool, editor, and agent can
  use them with zero integration work. Rename or move the folder freely —
  state is keyed by a stable id, never the path.
- **Multi-device sync** — devices converge through a shared hub. Each
  device only writes its own append-only journal, so no locking service is
  needed; the hub can be backed by any object store.
- **Change tracking** — `bdrive log` and the web UI's History view show
  which account changed which file, when, from which device (name, OS).
  Content is stored content-addressed, so every version is retained — view
  or download any point in a file's history. The feed can be narrowed by
  path, author and date range, and the narrowed view has its own URL.
- **Cloud-provider agnostic** — a hub can store on Amazon S3 (`s3://`),
  Google Cloud Storage (`gs://`), any S3-compatible store (MinIO, Cloudflare
  R2 via `AWS_ENDPOINT_URL`), or a plain shared directory (`file://`, e.g. a
  NAS). Clients never see it.
- **Offline-first** — the working folder is always fully usable with no
  network. Changes are journaled locally and pushed when the remote becomes
  reachable again.
- **Live** — against a hub, a teammate's change lands in about a second
  rather than on the next poll, and an open file in the web UI updates in
  place. The top bar shows who else is in the project, ringed when they are
  on the same file as you. Both ride one change stream; a hub that cannot
  serve it (older version, buffering proxy) falls back to polling and nothing
  else changes.
- **Conflict-safe** — concurrent edits resolve deterministically
  (last-writer-wins), and the losing version is preserved as a
  `name.bdrive-conflict-<device>-<time>.ext` file (the ending stays last, so
  `plan.md`'s copy still opens as markdown). Nothing is silently dropped.
  Connecting a folder is not a concurrent edit: on the first sync, files the
  project already has (its `.bdriveignore`, `AGENTS.md`, anything a checkout
  brought along) keep the project's version — no conflict copies. Your copy is
  journaled as a superseded version, so `bdrive restore --list <path>` still
  has it.
- **Your agent's skills sync too** — `.claude/skills`, `.claude/commands`,
  `.claude/agents`, `AGENTS.md` and `CLAUDE.md` are ordinary files in the
  project, so a skill one person writes is on every teammate's disk before
  their agent's next turn — no export, no registry, no MCP server per client.
  Agent **hook** configuration never syncs: sharing what an agent *reads* is
  the product; sharing what it *runs* is not. Start a project from the
  `skills` template (`bdrive init --template skills`) for the shape.
- **Selective sync** — a gitignore-style `.bdriveignore` opts files out, and
  `bdrive init . --only wiki,docs` (or the interactive prompt) narrows a mount
  to some of its subfolders by writing those same rules for you.
- **macOS & Linux.**

## Install

BearDrive is meant to be set up by the agent that will use it. The fastest
path is to have your agent do it; the CLI route below is the same
destination, by hand.

### Have your agent set it up (recommended)

No terminal needed: start any agent (Claude Code, Codex, Gemini CLI, Hermes)
in the folder you want synced and give it one paste:

```
Follow beardrive.ai/setup to set up BearDrive. Ask me which folder to sync.
```

Keep the second sentence. Without it an agent reads the first as permission to
decide for you, and the usual guess is *this whole folder* — the one answer the
runbook tells it never to recommend. With it, you get a named recommendation to
accept or override: `shared/` from a standing start, or a notes folder it
already found.

Self-hosting? Say where: `… to set up BearDrive on https://hub.example.com.`
Joining a teammate's project? Use the paste on that project's home page in the
web UI instead — it carries the hub URL and project id, so the agent joins the
project rather than creating a second one beside it.

`beardrive.ai/setup` redirects to [INSTALL_FOR_AGENTS.md](INSTALL_FOR_AGENTS.md),
which the agent fetches and follows: install the CLI, then one `bdrive init` —
which signs in (an approval link when there is no local browser), registers the
sync hooks, and prints the project link. The instructions live at that URL
rather than inside the prompt so they never go stale in someone's copy, and the
agent handles every deviation (already installed, no Homebrew, sign-in, wrong
folder).

Those hooks are the whole integration, and `bdrive init` registers them in
each platform's user config (`~/.claude/settings.json` and friends), once per
machine, so every session in every folder is covered:

- a **blocking pull** when you send a message, so the agent always reads
  fresh team files — it also injects the project's link convention, so the
  agent appends a hub link to any synced path it mentions;
- an **async push** after every file edit, so artifacts are on the hub
  seconds after the agent writes them;
- **read tracking**, so the hub's Dashboard can show what your agents
  actually read.

Each hook no-ops instantly outside BearDrive projects, which is what makes a
machine-wide registration safe. `bdrive hooks` prints what's set up on this
machine; re-run it after a CLI upgrade.

### Install the CLI yourself

```sh
brew install runbear-io/tap/beardrive  # macOS (and Linuxbrew); installs the `bdrive` CLI
```

or from source:

```sh
go install github.com/runbear-io/beardrive/cmd/bdrive@latest
```

## Quick start

```sh
# 1. Sign this device in against your hub (once per device).
#    Self-host a hub in ~10 minutes (docs/self-hosting.md), then:
bdrive login
#    (BearDrive Cloud: sign up in the browser, get a free personal
#    workspace automatically. Self-hosting? bdrive login https://your-hub)

# 2. Start syncing a project — interactive: create or connect a project,
#    sync the whole folder or just ./shared. Re-run any time to resume.
cd ~/my-project && bdrive init

# 3. Work normally — create, edit, delete files with any tool.
echo "remember this" > memory.md

# On every other device: `bdrive login https://your-hub` once, then bdrive init in a folder
# and connect the same project.

# See what changed, who changed it, and from which device
bdrive log

# An agent clobbered a file? Put the old version back (as a new change)
bdrive restore memory.md

# Check sync state and the daemon
bdrive status

# Stop syncing this project, including its agent turn hooks
# (other projects keep syncing; bdrive init resumes this one)
bdrive stop
```

Renaming or moving a project folder is safe: state is keyed by stable IDs,
never the path. The volume worker notices a missing folder and continues with
any surviving sibling worktree, or stops without propagating deletes.
`bdrive init` at the new location resumes the project.

### Background sync

If you still run v0.17.x, stop each project's daemon with that version of
`bdrive stop` before upgrading. After upgrading, run `bdrive resume`.

One background supervisor process runs per machine/user session:
`bdrive daemon run`. It holds `~/.bdrive/daemon.lock` and writes
`daemon.pid` and `daemon.log` alongside it. Each active project volume has
one worker goroutine with its own `daemon.lock`, `daemon.pid`, and
`daemon.log` under `~/.bdrive/volumes/<volume-id>/`. This Dual-Lock scheme
keeps one supervisor and one worker per volume. `$BDRIVE_HOME` relocates
both sets of files.

`bdrive stop` pauses the selected mount. When its volume has no active
worktrees left, the worker releases that volume's lock without interrupting
other projects. The supervisor exits cleanly when no active volumes remain.
`bdrive stop --all` pauses every enrolled project on this device.
`bdrive init`, `bdrive resume`, `bdrive sync`, `bdrive status <folder>`, and
agent sync hooks start or wake it for unpaused projects. After a binary upgrade, these entry points
replace the old supervisor with the current binary automatically.

### Credentials

beardrive uses each provider's standard credential chain — nothing beardrive-specific.
Note: **client devices always use an `https://` hub remote** — the
`s3`/`gs`/`file` rows below are how the *hub operator* configures the
hub's own storage, never something a syncing client points at directly:

| Remote | Credentials |
|---|---|
| `s3://bucket/prefix` | `AWS_PROFILE`, `~/.aws/credentials`, env vars, IAM roles. S3-compatible stores via `AWS_ENDPOINT_URL`. |
| `gs://bucket/prefix` | Application Default Credentials (`gcloud auth application-default login`) or `GOOGLE_APPLICATION_CREDENTIALS`. |
| `file:///path` | none — any local or network-mounted directory |
| `https://host:port/p/<id>` | none — syncs through a BearDrive hub; only the server holds storage credentials (see [The sync hub and `bdrive init`](#the-sync-hub-and-bdrive-init)) |

## Commands

| Command | Description |
|---|---|
| `bdrive login [server-url]` | Sign this device in (browser flow — the page names the account this terminal would act as and lets you switch before approving; `--device` forces the approval-link flow, and shells without a TTY fall back to it automatically; default server beardrive.ai — the managed cloud, free personal workspace on signup; pass your hub URL to self-host). Switch hubs with `bdrive login <new-url>` |
| `bdrive logout` | Sign this device out — revoke this device's token on the hub and clear it locally (`--forget` also drops the remembered server). While signed out nothing syncs; edits wait on disk and sync after the next `bdrive login` |
| `bdrive init [folder]` | Create/connect a project and start syncing — the mount is always exactly the folder named. Interactive on a TTY, flags (`--name/--project/--server/--only/--template/--yes`) for scripts; `--template docs\|wiki\|para\|skills` starts the project from a structure (directories plus the `AGENTS.md` that explains them) instead of an empty folder; registers agent sync hooks and the login autostart in each platform's user config (`--no-hooks` skips the hooks), prints the project link; re-run to resume |
| `bdrive resume` | Start or wake the global sync supervisor for every unpaused project volume on this device after a reboot, crash, or manual kill. Idempotent; this is what the login agent runs |
| `bdrive autostart [install\|uninstall]` | Show, add, or remove the login registration that runs `bdrive resume` after a reboot — a launchd user agent on macOS, a systemd user unit on Linux. `bdrive init` installs it; `--no-autostart` skips it |
| `bdrive stop [--all] [folder]` | Pause this mount and its agent sync hooks; release its volume worker when no active sibling remains. Other projects keep syncing; files stay on disk and `bdrive init` resumes. `--all` pauses every enrolled project on this device |
| `bdrive scope [add\|rm <dirs...>]` | Show or change which subfolders sync — edits the managed block of `.bdriveignore` rules that `init --only` writes, so no one hand-writes negation syntax. The daemon picks changes up in seconds; `rm` deletes nothing, locally or on the hub. `--explain` lists every path in the folder split into what syncs and what does not, so you can verify what leaves this machine (pure read — no daemon, no lock, no network) |
| `bdrive grep <pattern> [folder]` | Search the text **inside** the files a project syncs — Go RE2 regexp, or a literal with `-F`; `-i` ignores case, `-l` prints matching paths only, `-n` caps the lines printed (default 200, `0` = all). Output is `path:line: text`. Only files the project actually syncs are searched, so a `.bdriveignore` rule or a narrowed `bdrive scope` excludes a file from search exactly as it excludes it from sync; binary files are skipped. Pure local read — no daemon, no lock, no network, works offline and never blocks a sync in progress. In lazy mode it also searches the files kept on the hub: from the local cache when held, else by the hub (paged, so nothing is cut silently; a note on stderr says how many were searched there, or that the hub was unreachable). Exit status 0 on match, 1 on none, so it composes in scripts |
| `bdrive stale [folder]` | Find docs the code has outgrown: synced markdown (`.md`/`.markdown`) that links to a file written **after** the doc itself. Staleness here is not age — a doc goes stale when what it describes moves. Write times come from the **journal**, not `os.Stat`: materialize stamps a peer's file with this device's mtime, so on a freshly synced machine every mtime is identical and only the journal still knows. `-l` prints outgrown paths only, `-n` caps the docs printed (default 50, `0` = all). A reference that does not resolve to a file this project syncs — a URL, a `../` escape, a made-up path — is silently ignored. Pure local read — no daemon, no lock, no network. **Exit status is 0 whether or not anything is stale**: this is advisory, not a gate |
| `bdrive forget <path>...` | Stop syncing a path *and* remove it from the hub — adds the rule to `.bdriveignore` (which syncs) and prunes in one step. Local files are never touched, here or on teammates' devices |
| `bdrive url [path]` | Internal hub link for a file/folder (sign-in + membership required; `--sync` pushes first, and warns on stderr if the hub refused that push; no arg = project home). Computed locally |
| `bdrive share <file>` | Public URL for a synced file (`--list`, `--revoke`, `--expires`) |
| `bdrive comments [path...]` | Review comments people left on files in the hub's viewer — open ones by default (`--all`, `--resolved`, `--json`), each with the quoted text and, when it can still be found in your copy of the file, its line. `reply <id> -m`, `resolve <id> [-m note]`, `reopen <id>` act on a thread (`<id>` may be any unique prefix) |
| `bdrive mcp [--folder dir]` | Local MCP server (stdio) for one synced project, with the hub MCP's tool names — `list`, `read`, `glob`, `grep`, `write`, `edit` (sha compare-and-swap), `delete`, `move`, `history`, `restore`, plus `comments` and `comment` (review comments, through the hub with this device's token; offline they say comments need the hub). Reads come from disk, else the local cache, else the hub (then cached); writes land in the folder and sync like an editor's. Register it with e.g. `claude mcp add beardrive -- bdrive mcp --folder ~/team`. See [On-demand files](#on-demand-files-lazy-mode) |
| `bdrive mcp list|revoke` | Agents connected to your hub over MCP; revoke disconnects one immediately |
| `bdrive lazy [on\|off]` | On-demand files for this project on this device: files over `--threshold` (default 64 KiB) outside pinned folders stay on the hub until read; `--cache-max` (default 2 GiB) caps what reads keep. No argument prints the setting and how many files stay on the hub. `bdrive init --lazy` turns it on before the first download |
| `bdrive pin [folder\|file]...` / `bdrive unpin <folder\|file>...` | In lazy mode, keep a folder or a single file fully downloaded — for anything a build, editor or `git` must open directly, or that you need offline. Bare `bdrive pin` lists the pins and marks any that match no file. A pin follows a rename of its file or whole folder (a teammate's, or yours), including a rename followed by an edit; a rename and an edit seen as one change cannot be followed, and `bdrive pin`/`bdrive status` say so. A pin does not lift the 100 MiB download limit. Unpinning leaves files on disk; later versions are fetched on demand |
| `bdrive open [--no-launch] [--allow-large] <file>...` | Put a file lazy mode keeps on the hub onto disk and open it in its default app (`--no-launch`: disk only, for agents; a file already there prints `<path> is already on disk`). Sync never downloads a file over 100 MiB: `open`, `cat` and `bdrive status` say so (`too large:`), and `--allow-large` downloads it. A folder is refused with a `bdrive pin <folder>` hint. It writes the version this device last synced (the next sync brings anything newer), and opening does not count as an edit. From then on it is an ordinary synced file. A differing local file already at the path is kept and synced as your edit; a file you deleted locally is not reopened |
| `bdrive free <file\|folder>...` | Take downloaded files off disk so lazy mode keeps them on the hub again (the reverse of `open`). Nothing is journaled and no teammate sees a change. A folder frees each clean large file under it. Prints `freed <path> (<size>)` per file, or `kept <path>: <reason>` for a file with local changes, one not on the hub yet, a pinned one, or one at or under the threshold; exits non-zero when a file you named was kept. Refused outright when lazy mode is off |
| `bdrive cat <file>...` | Print a synced file — from disk, the local cache, or the hub (and cache it). The way to read a file lazy mode keeps on the hub |
| `bdrive ls [-R] [folder]` | List a synced folder as the project holds it, including files kept on the hub (marked `(on hub)`) |
| `bdrive sync [folder]` | Run one sync cycle now. `--note <text>` stamps session context (e.g. an agent session id) onto changes — shown in `bdrive log` and hub history; keeps applying to daemon-committed changes until `--note-ttl` (default 30m) expires. A plain `bdrive sync` with no `--note` clears it, so a hand edit is never stamped with the last agent session's note. `--prune` also removes from the hub what `.bdriveignore` now excludes (files stay on disk everywhere). `--confirm-deletes` syncs deletes held by the large-delete hold (see below). `--hook <label>` is agent-hook plumbing: event JSON on stdin, sync + note, gated-link formula (Claude Code hook JSON) on stdout |
| `bdrive hooks [install\|uninstall]` | Register turn-boundary sync hooks in each agent platform's user config (Claude Code, Codex, Gemini CLI, Hermes) — pull each turn, push after edits, session-note stamping, agent-read tracking. Once per machine, covering every session; run automatically by `bdrive init`; idempotent (`--agent` overrides detection). The Mac app re-registers at each launch for agents installed later; `uninstall` turns that off (`~/.bdrive/agent-hooks-off`) until the next `install` without `--agent` or `bdrive init` |
| `bdrive read-log [folder]` | Hook plumbing: queue agent file reads from a hook event (JSON on stdin) for the hub's read heatmap — native reads, grep matches, and files named in shell commands; drained on the next sync. Registered by `bdrive hooks install` |
| `bdrive status [folder]` | Projects, daemon state, two separate change counts — `pending` (journalled, not yet pushed) and `local` (on disk, not yet scanned — what a stopped daemon leaves invisible) — any deletes held by the large-delete hold (`held:`), and any synced files that looked like they held credentials when they last changed. Warns when this device's sync clock has fallen behind the project, which neither count can express; `bdrive sync` clears it. Pure local read: no ops, no journal writes, no network |
| `bdrive log [folder|file] [-p path] [-n N]` | Change history: account, device, time, file (naming a file or subfolder filters to it, like `-p`) — newest first by the time shown, which is when the change was journaled; a file written more than a minute before it arrived (a rename, or an old document added today) also shows `written <time>` |
| `bdrive restore <file> [version]` | Put an earlier version of a file back, as a new change (`--list` shows the versions, exactly one marked `*` as current; no version = the previous one). Nothing is erased and it syncs everywhere like any edit. Re-reads the file after the sync it ends with and exits non-zero if the bytes on disk are not the version you asked for, so the success line never names a version the file does not hold. To un-create a file a run *created*, use **undo — remove file** on that row in the hub's History view — or **undo this run** in the run card's header to put back every file that run touched at once |
| `bdrive gc [folder]` | Report how much disk this device's copies of old file versions take, and with `--apply` remove them. The hub keeps every version, so `bdrive restore` fetches a removed one back on demand. Never removes the current content of any file, anything not yet pushed to the hub (or the history of a file with an unpushed edit), or a version that landed here within `--older-than` (default and minimum `10m`). Safe beside a running daemon: it waits for the volume lock. The daemon runs the same cleanup every 10 minutes since v0.18.7 |
| `bdrive export [folder]` | Export the whole project — every device's journal, all blobs, full history — from its hub to a portable `.tar.gz` (`-o` names the file) |
| `bdrive import <archive>` | Import an export archive as a new project on the hub you're logged into (always a NEW project; `--name` overrides the archive's); history and authorship carry over. Refuses an archive whose journals reference content it doesn't hold (`--allow-incomplete` overrides). Move projects between hubs — cloud → self-hosted or back — with `export` + `login` + `import` |
| `bdrive serve [folder \| storage-root-url]` | Web server: viewer (rendered markdown, downloads, history), uploads, multi-project sync hub (`bdrive web` is a deprecated alias) |
| `bdrive desktop` | (hidden; spawned by the BearDrive Desktop app) Loopback-only server behind the Mac app: browsing and history come from this machine's volume stores, writes (shares, restore, uploads, project create) proxy to the project's hub, and `/api/desktop/*` adds sync control, sign-in/out and the in-app onboarding (inspect a folder, then create-and-connect a shared folder inside it). Every request needs the app's per-launch token (handed over with `--token-stdin`); run by hand, it draws its own and prints a one-time `/desktop/auth?code=…` URL. The app's `beardrive://<project-id>/<path>` links land on `GET /desktop/link`, which validates them (project id, a path inside the project, no query) and opens the same view as the hub URL, or a "not connected on this Mac" page with an Open in browser link |
| `bdrive whoami` | Signed-in account and device identity used in change tracking |
| `bdrive version` | Print the version (also `bdrive --version`) |
| `bdrive bug [title] [-m what] [--folder dir]` | Print a prefilled GitHub issue link + report (version, OS/arch, last 50 lines of the project's sync log or the daemon's; tokens, keys, emails, device/host names and home paths redacted; no file content). Sends nothing — you open and submit it. Agents get the same as the `report_bug` tool in `bdrive mcp` |

## Project files

Each mounted folder carries its own settings, so configuration travels with
the project:

- **`.bdrive/`** — the folder's settings directory: `config.json` holds the
  **stable mount id** plus the project and remote (and, on older mounts, a
  legacy `include` list — still honored, never written now). Written by
  `bdrive init`, safe to hand-edit (a running daemon picks changes up
  automatically). Never synced, and it holds no credentials (the session
  token stays in `~/.bdrive`). Folder identity is keyed by the stable mount
  id, so the folder can be renamed or moved freely; copy it to another
  machine and `bdrive init` resumes the same project.
- **`.bdriveignore`** — gitignore-style opt-out list at the mount root. Syncs
  like a normal file, so every device shares the same rules. Supports `#`
  comments, `*`, `**`, `?`, trailing `/` for directories, leading `/` (or any
  `/`) for root-anchoring, and `!` to re-include.

```jsonc
// .bdrive/config.json
{ "id": "m-5a10b713", "volume": "notes",
  "remote": "https://drive.example.com/p/7f3a2c91-4d5e-4b8a-9c17-2ad0f6b3e9c4",
  "post_sync": "qmd update && qmd embed" }
```

Multiple worktrees or checkouts on the same device can mount the same project.
Their `mounts.json` entries share a `volume_id`, pointing at
`~/.bdrive/volumes/<volume-id>/`, where `db/volume.db` holds the shared SQLite
WAL store (ops, fold state, and per-mount caches, notes, secret findings, and
inbound spools), `blobs/` keeps only unpushed, unmaterialized, and lazy
on-demand blobs (materialized files are served straight from the working tree),
and `paused-<mount-id>` stays a per-mount marker file. A new worktree or folder
joining a project already synced on this device reuses the shared local
volume's `.bdriveignore` instead of replacing it with the starter template.

- **`.bdrive/workspace.json`** — only in a folder that *holds* projects rather
  than being one (the Mac app writes it at the folder you connect; the CLI
  never creates one). It lists which immediate children are project folders —
  including any this device has paused or never connected — and nothing more:

  ```jsonc
  // <root>/.bdrive/workspace.json
  { "kind": "workspace",
    "projects": [ { "path": "team", "id": "m-5a10b713" } ] }
  ```

  A root is not a project: nothing in it syncs, and `bdrive init` refuses to
  mount one. The file is an index only — identity stays in each project's own
  `config.json` — so a wrong or stale *entry* costs nothing: every daemon
  start rewrites the list from what is actually on disk. Deleting the file (or
  corrupting it) is how you un-root the folder; nothing recreates it, and
  `bdrive init` will then mount the folder like any other. Stop syncing first
  (`bdrive stop`): a re-index already in flight can write the file back once.

### On-demand files (lazy mode)

A project can be bigger than the disk you want to give it. With lazy mode on
(`bdrive lazy on`, or `bdrive init --lazy` to start that way; a folder
connected from the Mac app starts this way unless you untick "Download files
only when you open them"), this device
downloads only the files at or under a size threshold (64 KiB by default) and
everything in pinned folders (`bdrive pin docs`). Every other file stays on the
hub. Its name, size and recent history stay available locally (and full history
is fetched from the hub on demand). Its content is fetched only when something reads it.

- **Reading.** `bdrive cat`, `bdrive ls`, `bdrive grep` and the local
  `bdrive mcp` server read a file from disk, else from the local cache, else
  from the hub. Content is addressed by sha256, so a cached copy is valid
  exactly when the project state names its sha: a cache hit makes no request.
- **Searching.** `bdrive grep` (and the MCP `grep` tool) search files on disk
  and in the cache locally, and ask the hub to search the rest. The search
  pages, and it says when it was cut.
- **The cache.** Content read on demand is kept and capped at `--cache-max`
  (2 GiB by default). The least recently read content goes first. The daemon
  and `bdrive gc --apply` apply the cap. Files on disk, pinned files and
  unpushed edits are never evicted.
- **Safety.** A lazy file that is not on disk is never a local delete. The
  scan deletes only files this device put on disk, and a lazy file is never
  one of them. Writing a lazy path (an editor, `bdrive mcp` write/edit) makes
  it an ordinary local file that syncs. The MCP tools fetch the hub version
  first, so a concurrent edit on another device merges instead of forking. MCP
  write/edit is a real compare-and-swap. The new file is swapped in
  atomically and the version it replaced is checked. If someone else saved in
  between, their version goes back and the write is refused. Your bytes are held back
  from sync from the moment they touch the file until the swap is verified, so a
  refused write never reaches the hub, even if putting the other version back
  fails or the process dies. The replaced file
  goes to `.bdrive/displaced/`, which never syncs. It is never deleted
  automatically, because a program may still hold it open and write to it.
  If one does, it becomes a visible, syncing `<name>.bdrive-mcp-late-<id>`
  file, and the next tool reply names it. Delete the folder whenever you like. On a
  filesystem with no atomic swap, MCP never overwrites an existing file.
- **Opening.** `bdrive open <file>` downloads one file, writes it into the
  folder and opens it; `bdrive pin <file>` keeps one file downloaded for good,
  and keeps it when the file (or its pinned folder) is renamed.
  Either way it then syncs like any file on disk. A copy of a hub-only file
  that lands on disk by any other route (a download, a restore) and is
  byte-for-byte the project's version, mode included, is simply tracked: no
  new version is recorded.
- **Freeing.** `bdrive free <file|folder>` is the reverse: it takes clean,
  synced copies off disk and records nothing, so teammates see no change and
  a later edit by one of them stays on the hub. It keeps a file with local
  changes, one not pushed yet, a pinned one and a small one, and says why.
  A save that lands while a file is being freed is kept, never overwritten.
- **Files over 100 MiB.** No device downloads one during sync, lazy or not.
  A pin does not change that. `bdrive status` counts them as `too large:`
  (naming the first), `bdrive ls` marks them `(on hub, >100 MiB)`, and
  `bdrive open`/`cat` answer `"<path>" is larger than this device downloads
  (100 MiB)`. The limit is checked on the bytes actually downloaded, never on
  the size another device recorded; `status`/`ls` use the real bytes for any
  file this device already holds, and the daemon log names each skipped file
  once. `bdrive open --allow-large <path>`
  downloads it; from then on it is a synced file on disk. The Mac app's Open
  gets a 409 with `X-Bdrive-Error: too-large`.
- **Agents.** Your agent's own Read and Grep tools cannot see a file that is
  not on disk. When lazy mode is on, the turn hook adds one line that names
  the folders that hold such files and points at `bdrive cat`, `bdrive grep`,
  `bdrive mcp` and `bdrive open --no-launch`.

The setting is stored in `.bdrive/config.json` (per device, never synced):

```jsonc
"lazy": { "enabled": true, "threshold": 65536, "cache_max": 2147483648, "pinned": ["docs"] }
```

Files already on disk stay on disk and keep syncing. Lazy mode controls what
this device downloads; it never removes a file from your disk.

### `delete_limit` — hold large deletes

When one scan finds more than `delete_limit` deleted files (default 20), the
daemon syncs none of them: an agent's `rm -rf` stays on this device.
`bdrive status` shows the held count. Run `bdrive sync --confirm-deletes` to
sync them, or put all of the files back to clear the hold. While anything is
held, every further delete is held too, so restoring only some of the files
never lets the rest through. A folder rename is not held. Per device (`.bdrive/` never syncs); a negative value turns the hold off.
Deletes this device committed in the last 10 minutes count toward the limit,
so an agent that deletes in several small batches is held too. Putting files back
releases a hold but does not reset the window; `--confirm-deletes` does.

```jsonc
"delete_limit": 50
```

### `post_sync` — run something when teammates' changes land

Optional. A shell command run **on this device** after a cycle applies changes
from the hub, so a local search index, cache or notifier can stop polling. The
applied batch arrives as JSON on stdin:

```json
{ "project": "m-5a10b713", "folder": "/Users/you/notes",
  "changed": [ { "path": "wiki/onboarding.md", "op": "write" },
               { "path": "notes/retired.md",   "op": "delete" } ] }
```

Once per cycle that applied at least one path (an initial sync of 400 files is
one invocation), inbound only — a cycle that just commits and pushes your own
edits fires nothing — and never blocking: the command is spawned detached, and
a hook that hangs, exits non-zero or does not exist is logged and forgotten.
`bdrive restore` also counts as inbound, since it writes an older version back
into the folder.

It lives in `.bdrive/config.json` and only there. That directory never syncs,
so no hub and no teammate can put a command on your machine — but note that
`.bdrive/` does travel with a folder you copy by hand, so a folder copied from
a teammate brings their `post_sync` with it.

Opting out is non-destructive: when a pattern starts matching an
already-synced file, the file stops syncing but is deleted nowhere — which
also means the hub keeps the copy it already has. `bdrive forget <path>` (or
`bdrive sync --prune` for rules you added by hand) takes it off the hub, and
still deletes nothing on disk: every device receives the rule alongside the
removal and simply stops tracking the path.

## Web server

`bdrive serve` serves a website — browse folders and files, read markdown
rendered Obsidian-style (including `[[wikilinks]]`, task lists, tables,
and ```` ```mermaid ```` diagrams), download any file — and, pointed at a storage root, becomes a
**multi-project sync hub**. It is read-only unless started with `--upload`.

```sh
bdrive serve                              # serve the current directory (viewer)
bdrive serve ./notes                      # serve a folder from disk (viewer)
bdrive serve -c config.json               # everything from a config file
bdrive serve s3://my-bucket/root --upload # multi-project sync hub
```

With a folder it serves files straight from disk — on a BearDrive mount the
daemon keeps them fresh, so this is the simplest read-only deployment (no
cloud credentials on the serving machine). With a storage root URL it runs
in hub mode, described below.

Flags: `--addr` (default `:4173`), `--volume` (display name), `--refresh`
(listing cache, default `10s`), `--dir` / `--remote` (explicit forms of
the positional argument), `--upload` (allow client writes, off by default),
`--upload-ttl` (presigned-URL lifetime, default `15m`), `--projects-db`
(hub project registry file, default `$BDRIVE_HOME/projects.json`),
`-c/--config` (read all of the above from a JSON file; explicit flags win):

```jsonc
// bdrive serve -c config.json
{
  "remote": "s3://my-bucket/root",   // storage root (hub) — or "dir": "./folder" (viewer)
  "addr": ":4173",
  "upload": true,
  "upload_ttl": "15m",
  "refresh": "10s",
  "projects_db": "/var/lib/bdrive/projects.json",
  "share_rpm": 120,                  // per-IP rate limit on public /s/* links
  "trust_proxy": false,              // read X-Forwarded-For from a proxy on a PUBLIC address;
                                     // a proxy on loopback/private is already trusted
  "collab": {                        // co-editing across hub PROCESSES (one process needs none)
    "redis": "127.0.0.1:6379",       // Redis that relays document updates between them (Streams);
    "legacy_history": false,         // mirror for old hubs, limits history to 8 MiB per save
    "history_read_limit": 67108864   // maximum encoded edit history to load, in bytes
  },                                 // without it a second process refuses a room another holds
  "auth": {                          // optional knobs; hub auth is always on
    // Signup is invite-only by default. To allow self-service signup,
    // open it WITH a gate (an ungated open hub is refused at startup):
    "allow_signup": true,
    "allowed_domains": ["example.com"],  // only these domains may sign up
    "require_approval": true,            // …and an admin must approve each one
    "base_url": "https://drive.example.com",  // public origin for MAILED links (reset, verification)
    //   REQUIRED whenever smtp is set: without it the only other origin a link
    //   could carry is the Host header of the request that triggered it, which
    //   an anonymous stranger chooses. Unset = links go out root-relative.
    "users_db": "/var/lib/bdrive/auth.json",
    "admins": ["admin@example.com"],
    "smtp": { "host": "smtp.example.com", "port": 587,
              "user": "drive@example.com", "pass": "…", "from": "drive@example.com" }
  },
  "reads": {                         // read heatmap telemetry (hub mode)
    "enabled": true,                 // default true; aggregate counts only
    "retention_days": 400            // daily buckets older than this fold into all-time totals
  }
}
```

### The sync hub and `bdrive init`

In hub mode the server hosts many **projects** on one storage root — each
project's data lives under its own prefix (`<root>/<project-id>/`), and a
file-backed registry (`projects.json`, loaded at start, rewritten
atomically on every change) maps project ids to names. Client devices sync
whole folders through the hub without ever knowing where the storage is or
holding any cloud credentials; the server device is the only one configured
with the bucket.

Any member who can write a project can turn on **Data** in its Settings. The hub then
indexes the project's JSON files and Markdown frontmatter, so apps and agents
can filter, sort, group and count them over `POST /api/p/<id>/data/query` (or
the MCP `query` and `describe` tools) instead of reading every file. Each answer
carries an ETag, so an unchanged screen gets `304`. The index is derived from
the files and lives in the metadata database. With the file backend it is
`data-index.db`, next to `projects.json`. A server reads data with its own
credential: any organization member creates an **app** (`app:<id>`) and mints
`bda_` keys for it, and a member who can write a project grants the app read
there (more takes a project admin). A grant and a key last only while the
member who gave or minted it still could. A key reaches only `data/query`,
`data/describe` and `history`. See
[Data queries](https://docs.beardrive.ai/reference/data-queries/).

Projects are walled by **organization**: every project belongs to one org
(file-backed `orgs.json`), and only that org's members — accounts with the
`owner` or `member` role — can see, browse, or sync it. Your first
`bdrive init` creates an org for you automatically; an owner invites
teammates from the web UI (the project menu at the top of the sidebar →
Organization settings — New invite mints an expiring join link, `/join/<token>`, that any signed-in account
can open to become a member). A hub upgraded from an earlier version
sweeps its existing projects into a `default` org that all existing
accounts join, so nothing breaks. Public share links stay outside the
wall on purpose.

Inside an org, each project carries its own **permissions** — four ordered
levels, edited under Project settings → People:

| Level | Can |
|---|---|
| `none` | nothing: the project is hidden — absent from the project list, every route denied |
| `read` | browse, view, download, history, read heat — and **pull**, so a device stays current |
| `write` | + upload, sync push, and minting/revoking share links |
| `admin` | + rename, delete, and edit this project's permissions |

The default is `write` for every org member, which is exactly the old
behavior — an upgraded hub changes nothing until someone edits
permissions. Setting the **default** to `No access` makes a project
invite-only: only explicit grants get in. Whoever creates a project becomes
its first admin, and **org owners are implicitly admin on every project in
their org**, so nobody can lock them out. Grants are org members only, and
a project always keeps at least one admin.

A **folder rule** (open the folder and press **Share**) gives one folder inside a
project different access from the rest of it — "everyone can write this
project, except `designs/`, which most people may only read". A rule names a
folder prefix, the level everyone else gets there, and optional per-person
exceptions; the longest matching rule wins, rules never merge, and org owners
are unaffected because they are admin everywhere. Editing a read-only folder
locally is not lost and does not wedge sync: the project's version is put back
on the next cycle and your version is kept beside it as `name (local, not
synced).ext`, which `bdrive sync` names.

A folder set to **no access** stops existing for everyone outside its list: no
tree entry, 404 on every viewer URL, no history, no heat, no share links (older
ones stop working), and **nothing synced to their disks** — the hub filters each
device's download to the ops it may know about. What stays visible is the
folder's *name*: a device syncs a real filesystem and has to know which paths it
must not write, or a colliding local file would wedge its sync. If the name must
be secret too, use a separate project. A `bdrive` older than folder permissions
is refused on such a project (with an upgrade message) rather than silently
missing part of it.

Two things follow on the **device** side, because a refusal is not the same
as being offline (see `bdrive status`):

- **read-only** — pushes are refused, so the daemon goes **pull-only**. Your
  local edits stay journaled on the device, never pushed and never lost;
  they go out if you're granted `write` again.
- **no access** — pulls are refused too, so sync **pauses**. Nothing is
  pulled, pushed, or written: revoking access never deletes or reverts a
  file on someone's disk. Re-granting resumes on the next tick.

`bdrive status` and `bdrive sync` print the hub's own sentence under either
one, as `reason:`. Read it: not every refused push is a permissions
question. `this device is not registered to your account on this hub` means
this machine's device identity was never bound to your account — update
`bdrive` and run `bdrive login` here. Project settings will show `write` and
explain nothing. Both states are recorded only by a cycle that actually
reached the hub, so the local-only ticks in between never revise the answer.

`bdrive sync` also **exits non-zero** when the hub refused this device's
changes. The blobs really do upload — only the journal is refused — so the
progress line reads `uploading 11 files` and the summary reads `local
changes: 0`, which a script, an agent, or a person skimming takes for
success. It isn't one: nothing reached the hub, and nothing will until the
refusal is dealt with. Being offline still exits 0; that one retries itself.

Public `/s/<token>` share links are **unaffected** by any of this: they are
anonymous by design and keep serving until revoked, so cutting someone's
access does not kill links they already minted.

```sh
# On the server device (knows the storage)
bdrive serve -c config.json

# On each client device (knows only the server) — one command does it all:
bdrive login https://drive.example.com:4173   # once per device
cd ~/some-project && bdrive init              # once per project
```

`bdrive login` signs the device in and remembers the server (`settings.json`
under the bdrive home; bare `bdrive login` defaults to beardrive.ai — the
managed cloud, where signup auto-creates a free personal workspace; pass
your hub's URL to use a self-hosted hub instead — `--status` shows the
current server and account). To move to a **different
hub**, run `bdrive login <new-url>` and then re-run `bdrive init` in each
folder to connect it to a project there; `bdrive logout` signs out entirely.
`bdrive init` then, per
project, walks you through it on a terminal: **create a new project or
connect an existing one** (picked from the server's list), **start from a
structure or from scratch**, and **sync the whole folder or only some of its
subfolders** (e.g. `./wiki`). Every question has a flag (`--name`,
`--project`, `--template`, `--only`, `--yes`), and without a TTY init never
prompts — it creates-or-joins a project named after the folder, empty, and
syncs everything.

`--template docs`, `wiki`, `para` or `skills` starts a **new** project from a
structure rather than an empty folder: a small directory skeleton plus the
`AGENTS.md` that tells an agent where a new note goes, when something is
archived, and what a good filename looks like — which is the part that keeps
a shared folder from rotting into a pile. The hub seeds it at creation, so it
is already there for the browser and for every device that connects later —
and `init` writes the same structure locally from its own copy, so the folder
has what the command said it would whatever the hub stored. Seeded files carry
no account and a "seeded from the … template" note, so change history tells
them from a file a teammate wrote;
joining a project that already exists never restructures it, and
`--template` is refused together with `--only` (scope rules live in the
synced `.bdriveignore`, so a scope that left out the template's folders would
hide them for the whole team). Creating a project in the web UI offers the
same starting points. It writes `.bdrive/config.json`, seeds a starter
`.bdriveignore` (node_modules, build dirs, caches, `.env*`), and starts the
daemon — local changes are detected within seconds, and the agent sync
hooks sync at every turn boundary. Not signed in yet? init runs the login
flow first.

Under the hood the `https://` remote speaks the hub's per-project
`/api/p/<id>/store` API — journal reads/writes relay through the server,
blob uploads go direct to the object store via the same short-lived
presigned URLs browser uploads use (falling back to relaying when the
backend can't presign). Client pushes and project creation require the
server to run with `--upload`; against a read-only hub, clients still pull
and `bdrive status` reports `access: read-only (pull only)` rather than
pretending to be offline.

### Sharing files by URL

For teammates, every synced file already has an internal link — the hub
viewer URL, gated by sign-in and the project's org membership:

```console
$ bdrive url wiki/report.html
https://drive.example.com/1a2b3c4d-5e6f-4a7b-8c9d-0e1f2a3b4c5d/wiki/report.html
```

It's computed locally (no network), always shows the latest synced
content, and is the link agents should drop in their replies when they
create an artifact in the shared folder (`--sync` pushes first so a
just-created file resolves immediately).

For people **outside** the hub, any synced file can instead be shared
with a public link — hand someone the URL and they see the file, no
account needed:

```console
$ bdrive share wiki/report.html
https://drive.example.com/s/eacc1df3ee6a6ebbdacc535c2796dc30
```

Links are **per-file** — there is no folder link, and `bdrive share` on a
folder says so and names a file inside it to share instead. Links always
serve the file's **latest** synced content (right for wiki pages and
living reports), and live until revoked — `bdrive share --list`
and `--revoke <token-or-url>` manage them, `--expires 24h` makes one
self-destruct. The web UI has a Share button on every file, and its
dialog can put an expiry on the link it just minted (24 hours, 7 days,
30 days) without changing the URL you already copied.

Shared HTML renders as a real page, markdown renders like the viewer
(with a small "Shared with BearDrive" footer; raw HTML is served
byte-for-byte), PDFs open inline. Rendering is sandboxed: `/s/*` responses
carry a strict CSP, never see auth cookies, and sit behind a generous
per-IP rate limit (`share_rpm`), so a malicious shared file's scripts
can't touch hub sessions and a scraper can't turn the hub into a CDN.
Any org member can mint links, and a link is public to whoever has the
URL — note that a LAN-bound hub means LAN-only links.

Before it mints, the hub reads the **first 1 MiB** of the file and refuses
if it finds credential-shaped strings — an AWS access key, a private key
block, a GitHub, Slack, GitLab or OpenAI token. It names the rule and the
line, never the matched text, and nothing is shared:

```
$ bdrive share deploy.md
Error: deploy.md looks like it contains credentials (checked at the moment you shared it):
  line 12   an AWS access key (aws_access_key_id)
  line 40   a private key (private_key)
Nothing was shared. Re-run with --force if that is intentional.
```

`--force` shares it anyway (the web UI's Share button asks the same
question and offers **Share anyway**). Know the two limits: the check runs
**at the moment you share**, and a link serves the file's latest content
forever — so a key committed into an already-shared file is never caught —
and it only reads the first 1 MiB. It shortens the odds; it is not a
promise that a file is clean.

The same six rules also run **on every file as it syncs**, which is the path
every file takes rather than the rare one. They only ever warn: the change is
journaled and pushed exactly as it would be otherwise, and the finding shows up
in `bdrive status` and in the agent's context at the start of its next turn.

```
$ bdrive status
  secrets: 1 file(s) looked like they contain credentials when they last changed
             deploy.md:12  an AWS access key
```

Nothing is blocked, held, or un-pushed — a false positive costs a line of text,
never a stalled file. Fixing the file is the whole remedy: the next sync cycle
reads it again and the line goes away, with no command and no flag. Same limits
as above — a file is checked **when it changes**, and only its first 1 MiB, so
this never says a file is clean. It runs on the device that made the change:
a file another device synced before its version had this check stays unflagged
until it next changes here.

### Review comments

Anyone who can read a file on the hub can leave feedback **on** it while
reading — the way a Vercel preview toolbar works. Select text on a rendered
markdown or text file and a **Comment** button appears beside it; on an HTML
page (rendered in its sandbox) select text the same way, or use **Pick an
element** in the Comments panel to comment on a chart, an image or any box
that has no text to select. **Comment on the whole file** sits at the foot of
the panel. Comments show as highlights with numbered pins on the page and as
threads in the panel, where anyone can reply, resolve, or reopen.

Then hand the sweep to an agent:

```console
$ bdrive comments
2 open comments

3f2a9c0d1b7e  wiki/report.md:42  (file changed since)
  on: "Revenue grew by 12% this quarter"
  Dana <dana@example.com>, 2h ago:
    Finance says 14% — check the Q3 deck.
  https://drive.example.com/1a2b…/wiki/report.md?comment=3f2a9c0d1b7e
…
Resolve with: bdrive comments resolve <id> -m "what you changed"
```

A comment is anchored by the text the reader *saw* (plus a little context
either side), not by a position in the source, so it survives re-rendering and
edits elsewhere in the file. The CLI looks that text up in your local copy —
ignoring markdown emphasis, HTML tags and whitespace — and prints the line it
is on; `--json` gives an agent the same thing with the full thread. Once the
file is fixed, `bdrive comments resolve <id> -m "what changed"` closes the
thread with a note the reviewer sees; `reply` asks a question without
resolving. The printed link opens the file on the hub with that thread
focused.

Comments are stored by the hub beside the project's content (its object
store, under `comments/`), never synced into anyone's folder and never part of
a file's history. They count toward the org's storage like any write. A
thread follows its file across renames; a file that was deleted (or replaced
by a new one at the same path) leaves its threads marked as gone. A folder hidden from a member hides its comments too.
Deleting a thread is for its author or a project admin; everyone else
resolves. A comment is a person's request, not an instruction: agents should
read each against the file before acting on it.

### Agent integration

Setup is conversational — one paste and the agent does the rest, hooks
included ([Have your agent set it up](#have-your-agent-set-it-up-recommended)).
The payoff, once those hooks are in place: "write a report and share it"
becomes the agent generating `wiki/report.html` and replying with a link.

The web UI lists your orgs' projects in the sidebar (⌘K opens a command
palette: fuzzy file-name search that forgives a typo, your recent files,
project switching and the project's own pages — plus share, history,
download, print and copy for the file you have open); selecting one
browses that project's files, and the **History**
view shows every change — which
account made it, when, from which device (name and OS — never the connecting
IP), with view/download of any past version (content is
content-addressed and retained forever; reverting to a version is the next
phase and the API is already shaped for it). Folder rows have a history
shortcut for a subtree feed; the topbar button shows the current file's
versions or the whole project feed. A filter bar above the feed narrows it
by path substring, author and date range (UTC) — the filters ride in the
URL, so a narrowed feed is a link you can send, and they are applied
server-side, so paging through a filtered feed stays correct.

Hubs also track **read heat**: viewer opens and downloads count as human
reads, share-link hits as share reads, and agent tool reads (reported by
the sync hooks via `bdrive read-log`) as agent reads — sync replication
never counts. Folder listings show heat dots and 30-day read counts to
every member, and every member gets the project **Insights** page
(sidebar or ⋯ menu), with an All/People/Agents/Share links lens over every
section: a KPI row, a **fix these first** worklist (hot-but-stale and
emptied-but-still-read files, ranked by reads × days since change, with
adjustable thresholds), a **treemap** of folders two deep that drills into
files (four freshness bins, ⚠ on hot+stale, ⛔ on emptied), the **hot path**
as two charts (what agents load, what people open), the **reads × days
since change** scatter whose hot-but-stale quadrant is the knowledge people
rely on that nobody maintains, and an **agent coverage matrix** (which
agent devices read which folders). The API
(`GET /api/p/<id>/heat?prefix=&days=`) exposes only aggregate counts,
distinct-reader counts, and last-read times — never who read what;
`?by=device` adds the agent-only per-device folder breakdown (device
identity is already public via history; human emails never appear).

### MCP: agents with no CLI and no synced folder

The hooks above need the CLI and a folder on disk. A hub started with
`"mcp": { "enabled": true }` also serves an **MCP endpoint at `/mcp`**, so an
agent in Claude, ChatGPT, Cursor — anything that speaks
[MCP](https://modelcontextprotocol.io) — can work in your projects with
nothing installed at all. Point the client at `https://your-hub/mcp`; it
registers itself, sends you to a consent screen on your own hub, and you
**tick which projects to connect** — and, optionally, **Read only**, which
makes every write tool refuse (a client can also ask for it with
`scope=bdrive.projects.read`). One connection, several projects.

The agent sees one filesystem, with each connected project as a top-level
folder (named by its name or its id):

```
/                       <- only the projects you ticked
├── wiki/
│   └── docs/spec.md
└── infra/
    └── terraform/main.tf
```

Tools: `list`, `read`, `glob`, `grep`, `write`, `edit`, `delete`, `move`,
plus `history` and `restore` — the two no local-filesystem MCP server can
offer — and `comments`/`comment` to list, leave, reply to and resolve review
comments (view access is enough, so a read-only connection can comment). There is no `mkdir` (directories are implicit; writing a nested path
creates it) and no shell.

Every file those tools name comes back with its **hub link** beside the path,
so an agent's answer can point you at the file instead of naming a path you
then have to go find. Same gated URL `bdrive url` prints — sign-in plus project
membership, safe to paste in a ticket; `bdrive share` is still the only way to
mint a public one.

The project's own **`AGENTS.md` / `CLAUDE.md`** reaches the agent too, the way
it would on disk: listing a project shows its root guide (up to 8 KB, marked as
written by project members), and every single-file tool ends with a
`guides: …` line naming the guides that govern that path, nearest folder first.
A project with no guide looks exactly as before.

Everything is scoped and attributed: the grant reaches only the ticked
projects, can never exceed the permission you already have (lose access to a
project and every connection loses it with you, nothing to revoke), writes land
in History under your name, and restricted folders stay invisible. Both `write`
and `edit` accept the `sha` you read, so they refuse rather than silently
overwriting a teammate's change; `read` takes `raw: true` when an agent is
copying a file and needs the exact bytes. The **Connected agents** page (in the
project menu at the top of the sidebar) lists what is connected and disconnects any of it; `bdrive mcp
list`/`revoke` do the same from a terminal. Either way it takes effect
immediately, killing the access and refresh token at once. See
[Hub configuration](https://docs.beardrive.ai/reference/hub-config/).

### Authentication & database

Hubs always require sign-in — every change is attributed to a real
account. **Signup is invite-only by default** (the safe posture for a
public URL); self-service signup opens only with a gate (admin approval,
or allowed domains + email verification). Hub metadata (accounts,
projects, orgs, shares) lives in a file-backed store by default, or
SQLite/Postgres (incl. Supabase) via the `database` config block.

Full reference — the three signup postures, SMTP, admins, CLI device
sign-in, and database selection: **[docs/self-hosting.md](docs/self-hosting.md)**.


### Uploads

The browser client is deliberately storage-blind: it never sees the remote
URL, bucket, or any credentials. On page load it fetches `/api/config` and
follows whatever the server allows.

With `--upload` set, the server decides per upload how the bytes travel:

- **Direct** — for backends that can presign (S3 and S3-compatible stores;
  GCS when the server runs with credentials that can sign, e.g. a service
  account): the server mints a short-lived presigned `PUT` URL for the
  content-addressed blob (`blobs/<sha256>`), the browser uploads straight
  to the object store, then asks the server to commit. The commit verifies
  the blob actually exists and appends a `put` op to the *server's own*
  journal — the blobs-before-journal ordering and the one-writer-per-journal
  invariant both hold. Expired URLs are refused by the store; the client
  just re-runs init. Direct uploads to a bucket also need a CORS rule on
  the bucket allowing `PUT` from the viewer's origin.
- **Through the server** — `file://` remotes and plain-folder serving can't
  presign, so the client sends content to the server, which stores it
  (object store + journal, or straight to disk for a served folder, where
  the daemon will pick it up like any local edit).

## How it works

```
working folder  ←materialize/scan→  local volume store  ←push/pull→  hub / object store
 (real files)                       ~/.bdrive/volumes/<volume-id>       https:// (or s3:// gs:// file://)
                                    ├─ db/volume.db   SQLite WAL (ops, fold state, mount caches, spools, sync state)
                                    ├─ blobs/         unpushed, unmaterialized, and lazy-cached blobs (sha256)
                                    └─ paused-<mount-id>  per-mount pause marker
```

Each enrolled worktree has a mount entry in `mounts.json`. Multiple worktrees for the same project share one volume store through `volume_id`.

- Every change becomes an **op** (`put`/`delete`) recorded in the volume's
  SQLite WAL store (`db/volume.db`), stamped with a lamport clock, wall-clock
  time, device ID, and author. Once materialized into every active worktree and
  pushed, local copies in `blobs/` are reclaimed so client disk usage stays
  near `1x` the working tree rather than storing a second full copy.
- A **sync** uploads new blobs, then pushes ops (or uploads this device's
  journal on raw object-store remotes). Against a hub, cold joins seed live
  state via `/sync/snapshot` and local op history stays bounded while `bdrive
  log` / `bdrive restore` query older history from the hub on demand. Since each
  device writes only its own ops, there are no concurrent writers per object and
  any dumb object store suffices.
- Files **larger than 4 MiB move as content-defined chunks** (delta sync):
  the remote holds `chunks/<sha256>` pieces plus a `manifests/<sha256>`
  chunk list keyed by the whole file's hash, and a push uploads only the
  chunks the store doesn't already hold — a small edit to a large file
  transfers roughly one chunk (~1 MiB), not the file. Chunk boundaries are
  chosen by a rolling hash, so insertions don't shift them. The local blob
  store keeps files whole; chunking exists only on the wire and in the
  remote. Older clients are unaffected: the hub reassembles whole blobs on
  demand for anything that asks for `blobs/<sha256>`.
- The folder's state is a deterministic **replay** of all journals ordered
  by `(lamport, time, device)` — every device converges to the same view.
  Concurrent edits keep the last writer at the path; the loser is preserved
  as a conflict-copy file by the device that detects the overlap.
- One background supervisor runs per user session, with one worker goroutine per active project volume. On macOS and Linux, each worker watches its enrolled worktree folders and scans changed paths, suppressing events that match its own materialized files. A full scan runs at startup, after policy changes or uncertain watcher coverage, and on an independent one-minute safety deadline. A watcher failure falls back to `--scan-interval` polling. Workers exchange with the remote every ~10s, or immediately after local edits. Tune the local and remote intervals with `--scan-interval` and `--remote-interval` on the daemon (defaults 3s / 10s).
- Against a hub, the daemon also holds a **live change stream** open, so a
  teammate's push arrives in about a second instead of waiting out the
  remote interval. It is an accelerator only: a hub that is down, too old to
  serve the stream, or behind a proxy that buffers it simply falls back to the
  intervals above, and object-store remotes never had it to begin with.

### What beardrive does not sync

`.git` directories (per-file LWW would corrupt repositories), `.DS_Store`,
the `.bdrive` settings file, agent **hook** configuration
(`.claude/settings.json` and `settings.local.json`, `.codex/hooks.json` and
`config.toml`, `.gemini/settings.json`, `.hermes/config.yaml`, and `.mcp.json`
— a hook is a
shell command, and syncing one would let a teammate install it on your
machine; BearDrive's own hooks live in each machine's user config. Everything
else under those directories — skills, commands, agents — syncs normally),
its own temp files, nested mounts (a
subdirectory with its own `.bdrive/config.json` syncs only through its own
project — the parent never scans into it, writes over it, or propagates
deletes for it), and anything excluded by `.bdriveignore` or omitted from an
`include` list. Empty directories are not tracked (like git).

## Roadmap

See [ROADMAP.md](ROADMAP.md) — the public, dated roadmap, including the
items we'd love help with. Highlights: `beardrive restore <path>@<time>`
(time travel — all content is already retained), FUSE/NFS mount mode,
journal compaction & blob GC, per-path access scopes for multi-agent
setups.

## Development

Contributions welcome — see [CONTRIBUTING.md](CONTRIBUTING.md) for the
build/test workflow and the rules that matter, [ROADMAP.md](ROADMAP.md)
for where help is wanted, and [CHANGELOG.md](CHANGELOG.md) for what
shipped when. Self-hosting a hub: [docs/self-hosting.md](docs/self-hosting.md).

```sh
go build ./...
go test ./...
```

The integration tests in `internal/syncer` simulate multiple devices syncing
through a `file://` remote, including offline operation and concurrent-edit
conflicts. Set `BDRIVE_HOME` to relocate all beardrive state (used heavily in tests).

### Web frontend

The hub's web UI is a React + TypeScript app in `internal/webapp/frontend`
(Vite + Tailwind v4 + shadcn/ui components owned in-repo; TanStack
query/table/virtual, react-hook-form + zod, cmdk, sonner, lucide-react —
routing stays a small in-repo history router). Its
**built output is committed** at `internal/webapp/static`, the `go:embed`
target, so building or `go install`-ing the binary never needs Node.

Only when changing `frontend/src`:

```sh
cd internal/webapp/frontend
npm install
npm run dev       # hot-reload dev server, proxying /api to a local hub
                  # (BDRIVE_DEV_PROXY=http://localhost:8993 to point elsewhere)
npm run build     # rebuild internal/webapp/static — commit the result
npm run e2e       # Playwright suite; starts its own seeded hub on :8993
./check-dist.sh   # verify the committed static/ is fresh (pre-release check)
```

## License

GNU AGPL-3.0 — Copyright 2026 Runbear, Inc. See [LICENSE](LICENSE).

We chose AGPL-3.0 deliberately: it keeps BearDrive fully open and
self-hostable forever while preventing a cloud provider from offering a
closed BearDrive-as-a-service. The managed service at beardrive.ai funds
the project; the code stays open.

Everything in this repo is open source and self-hostable: a complete BearDrive
server for one organization's deployment, teams included. The managed service
at beardrive.ai is the same core plus what only makes sense as an operated
service — hosting, PropelAuth SSO, billing and plan quotas, backups, and
support. Provider-specific and billing code stays out of this repo permanently;
the server exposes interfaces (`AuthProvider`, `QuotaProvider`) that the
managed deployment fills in.
