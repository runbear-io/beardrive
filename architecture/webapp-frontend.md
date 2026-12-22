# Hub frontend (React SPA) — module diagram

Source of truth: `internal/webapp/frontend/src`. The built output is
committed at `internal/webapp/static` (the `go:embed` target), so `go build`
never needs Node. Reflects the code as of this commit; update this file in
any PR that changes these modules or their relationships.

```mermaid
classDiagram
    direction LR

    class ErrorBoundary {
        getDerivedStateFromError
        resetKey clears error on navigation
        renders a page with a way back
    }
    note for ErrorBoundary "ErrorBoundary.tsx — catches render errors below App and offers a way back. RouteErrorBoundary passes the current URL as resetKey, so Back, Forward or another route clears the error; QueryClientProvider stays mounted and keeps its cache."
    class RouteErrorBoundary {
        useLocationPath() resetKey
        ErrorBoundary wraps App
    }
    class QueryClientProvider {
        shared QueryClient survives route recovery
    }

    class shareMermaid {
        <<second Vite entry>>
        src/share-mermaid.ts → static/share-mermaid.js
        picks DARK/LIGHT from prefers-color-scheme
    }
    note for shareMermaid "The only script the server-rendered /s/ share page ever loads, and only when shares.go finds a mermaid fence in the document. Built as a SECOND rollup input with a fixed, unhashed name at the static root — sharedMarkdownShell is a Go const and cannot know a content hash, and server.go marks assets/ immutable for a year, so an unhashed file there would pin a stale bundle in shared caches. Mermaid's own chunks keep their hashed assets/ names, which is why the share page needs the ACAO header: its sandbox origin is opaque"

    class inlineComment {
        <<third Vite pass, IIFE>>
        src/inline-comment.ts → static/inline-comment.js
        selection / pick up, anchors down, by postMessage
    }
    note for inlineComment "Injected into a commented HTML page by the server's ?comment=1 view, IIFE for inline-edit.js's reason (an opaque-origin frame cannot load a module without CORS). It reports what the reader selected or, in pick mode, clicked (a cssPath plus short text), paints the anchors the app sends down with the Custom Highlight API and numbered pins in a closed shadow root, and reports a click on one. Only anchors come down, never a comment's text: the frame runs the page's own scripts, which can reach the network"
    note for components "Comments.tsx: CommentSurface sits around FileView and adds NO element — .page's children are a layout other code reads (the file rail hangs off .page's right edge) — finding the page through a hidden marker and putting everything it draws after the file view, marked data-bd-ignore. Markdown and text are handled in this document: selections become TextQuote anchors (lib/anchor.ts), highlights are painted with the CSS Custom Highlight API rather than &lt;mark&gt;s because MarkdownView's dangerouslySetInnerHTML re-applies its markup and would drop DOM patches, and pins re-place on any document mutation. HTML is handled by trading messages with inlineComment. CommentPanel is the thread list (Open/Resolved tabs, reply, resolve, reopen, jump to text, delete; an open thread says it is queued for the next agent sweep, because `bdrive comments` lists exactly the open ones — the data model has no agent marker, so there is no AGENT tag); Browser owns its open state, the focused thread and ?comment=&lt;id&gt; (the link `bdrive comments` prints)"

    class App {
        mode from /api/config
    }
    note for App "App.tsx — picks HubApp (multi-project) or VolumeApp (single volume) from server config; frontend learns everything from the API, never sees storage or credentials"

    class HubApp {
        project list, org walls
        admin panels, invites
        remembers last opened project (localStorage)
        +desktop mode: /setup/* routes, no project id
    }
    note for HubApp "One codebase serves the hub and the desktop sidecar; `desktop: true` from /api/config is the only switch. In desktop mode HubApp routes the project-less /setup, /setup/connect, /setup/syncing and /setup/done frames the same way it already routes /join/<token>, and Browser gains a Copy-web-link item built from the mount's own hub URL"

    class Setup {
        onboarding frames
        inspect folder → connect → syncing → done
        name from the URL, not the first poll
    }
    note for Setup "components/Setup.tsx — desktop-only. Every frame owns a URL, so reload and Back behave; the Syncing frame reads ?name= so its heading is right on the FIRST paint rather than reading 'Syncing your folder' until the 400ms status poll lands. That poll navigates away on a terminal phase, which is what makes the frame order-dependent under test"
    class VolumeApp {
        thin wrapper: one volume
    }
    class Browser {
        folder listing, file view
        per-view routes
        +resolveStat: /resolve?stat=1&ancestors=1 (NFC, moves, symlinks, ancestors)
        +scroll restoration: contentRef, memo, goal from lib/scroll
        +fullscreen: body.full-view from route.full, Exit / Esc / Back
        +readWidth: dragged reading width, tab memory only
        +Done: saves via editFlushRef (saveNow) before leaving; stays in the editor if the save fails or asks about a shrink
    }
    note for Browser "Path status and sidebar ancestors load via /resolve?stat=1&ancestors=1; unique NFC twins and moved paths redirect with replaceState and moved routes render a Moved from banner, while ambiguous NFC matches stay selectable. Route target resolution (routeTarget.ts) distinguishes root, dir, file, missing, and pending states without injecting synthetic sidebar rows, and expands sidebar ancestors cleanly; root and expanded folders stream via DirInfiniteLoader and useDirInfinite. #heading goals survive asynchronous rendering and Back/Forward, with NFC-aware lookup and manual scrolling retiring the goal. New files verify availability with /resolve?stat=1 and invalidate/seed the dir, summary, and canonical text queries before navigation. Conflict copies are offered on the original file as well as the copy."
    note for Browser "readWidth is the reading column's width as the reader drags it (components/WidthHandle.tsx), held in Browser's state and nowhere else: it follows the reader across files and in and out of fullscreen because Browser outlives both, and a reload or a new tab is the reset — no storage, by design. It reaches the DOM as ONE variable, --page-read on the .page element, so the file rail's placement arithmetic follows without its own rule. During a drag the handle writes that variable straight onto the element and commits to state only on release, so the file page is not re-rendered on every pointer move"
    note for Browser "Fullscreen is a QUERY PARAM on the file route (?full=1), for the reason ?v= is one: the first segment after the project id is reserved for view names, and a fullscreen file is the same page with different chrome. Two things the code forced: routeKey is withoutFull(useLocationPath()), because a ?full=1 push otherwise looks like a fresh route and arms a scroll goal of 0 — the reader is thrown to the top of the document the moment they ask for more of it; and the chrome is HIDDEN by a body class, never unmounted, so &lt;article id=content&gt; survives the toggle and keeps its scrollTop in both directions. display:none also takes the hidden controls out of the tab order and the accessibility tree together, which is what syncSidebarInert already encodes for the off-canvas sidebar. The Exit control is rendered by AppShell OUTSIDE the topbar it hides and painted over the content: the HTML sandbox is an opaque origin and the PDF viewer is the browser's own, so Esc can never reach the app from inside either one (BEA-195)"
    note for Browser "Missing paths, moved targets, NFC redirects, symlinks, and ancestor DirPages all arrive from /resolve?stat=1&ancestors=1 — no full-tree fetch is needed. Moved files and folders replaceState-navigate to the destination and print one Moved from … line above it (BEA-81)"

    class router {
        +VIEW_ROUTES dashboard history install settings
        +LEGACY_VIEWS insights to dashboard
        +top-level routes orgs billing connections
        +parseRoute(url, mode) Route
        +Route.version ?v= sha, one past version
        +Route.full ?full=1, the file page with the chrome hidden
        +Route.editing /edit/&lt;path&gt;, the file page with the editor open
        +Route.trailingSlash notes/ resolves, then replaces to notes
        +Route.queryTarget history ?path= / ?prefix= resolves, then replaces to /history/target
        +Route.filters q user actor device range since until, history feed
        +historyFilterQuery(filters) / hasHistoryFilters
        +urlForPath(path, projectId, version, full, editing)
        +withoutFull(url) the same URL minus full — the scroll memo key
        +urlForView(view, projectId, target, filters) / encodePath / decodePath
        +projectByName(projects, seg) id, only when exactly one name matches
    }
    class McpConnections {
        the grants this account holds
        client name, projects, last used
        Disconnect → DELETE /api/mcp/grants/:id
    }
    note for McpConnections "components/McpConnections.tsx — the browser half of MCP. CONNECTING is not here: it happens on the server-rendered /oauth/authorize consent screen, which has to work before any grant exists and is where a human decides what an agent may touch. This page is seeing and revoking. Account-level, not per-project, so HubApp's stale-route guard has to name route.connections alongside route.org and route.billing — a top-level route missing from that condition is silently redirected to the last-opened project id"

    class nav {
        +navigate(url)
        +useLocationPath() pathname + search
        +linkProps(href)
        +Redirect
    }
    note for router "Two lookups on peer-authored path segments are now prototype-safe and one is throw-safe: legacyView() goes through Object.hasOwn, because LEGACY_VIEWS['constructor'] is truthy and turned a folder of that name into a view whose name was a FUNCTION; decodePath falls back to the raw segment instead of letting decodeURIComponent throw URIError out of a useMemo during render. Same shape as ProjectIcon's PROJECT_ICONS lookup in shell.tsx"
    note for router "Route.editing is the odd one: a path segment (/&lt;project-id&gt;/edit/&lt;path&gt;) for a thing that is not a view. The editor is the FILE page with a different surface, so `path` keeps carrying the file and nothing in Browser has to learn about editing — but it is a path rather than a ?flag because everyone editing one file shares a co-editing room, which makes the URL the INVITATION: paste it and the recipient is in the document with you. It is parsed before the view names, so /edit/history/notes.md edits a file under a folder called history, and urlForPath never emits the prefix without a path (the trailing-slash redirect would rewrite /edit/ to itself forever)"
    note for router "projectByName is what makes /wiki reach the project called wiki: the id never appears in the UI as something to copy, so a hand-typed first segment is the NAME the sidebar shows. It decodes the segment (route.project is the still-encoded slice) and returns an id only on EXACTLY one case-insensitive match — ProjectDB names are scoped per organization, so a viewer in two orgs can hold two projects named wiki and guessing between them is worse than the not-found page (BEA-140)"
    note for nav "nav.ts + router.ts — deliberately NOT a router library (react-router v7 startTransition left stale views); History-API path routing, slashes literal, every user-facing page owns a URL path. A version is not a view route (the first segment after the project id is reserved for view names) — it rides as ?v=, so useLocationPath must snapshot the search too or the URL changes and nothing re-renders"

    class api {
        +getJSON / postJSON / api
        +putText(..., keepalive) / syncCollab(url, req, keepalive) POST ycollab/sync
        +getResponse (raw bytes)
        +PRODUCT_EVENTS method+path → event
        +prefetchForURL(queryClient, url)
        +bootRequests(route, isMarkdown)
        +prefetchFile / prefetchEditText share textQueryOptions
        types.ts server contracts
    }
    note for api "api/prefetch.ts — main.tsx starts URL-determined requests before React mounts (summary, resolve?stat=1&ancestors=1, dir, insights, render, blob), under the hooks' query keys, seeding resolved ancestor DirPages into the dir cache. File bodies use fetchBlobText in quiet mode and keep the canonical BlobText shape. Boot and hover prefetches load only the relevant source-editor or visual-editor chunk. Config retains its own signed-out redirect."
    note for api "api/http.ts — all URLs root-absolute so deep paths never break relative resolution. Every mutating call goes through api()/postJSON(), so one table there is the whole product-event surface: a new write is measured or it isn't, instead of depending on someone remembering a capture() call"
    note for api "syncCollab posts a staging checkpoint, a shrink confirmation or a peek to POST {prefix}ycollab/sync. putText and syncCollab take keepalive for the tab-close flush; it is set only for bodies up to KEEPALIVE_MAX_BYTES (60,000 bytes), below the 64 KiB browsers allow for in-flight keepalive bodies, past which they reject the fetch. A larger body goes out as a regular fetch, which the browser may cancel during unload."
    class http {
        <<api/http.ts>>
        -journalReceipts, commentReceipts per-project maps
        -Held token, at
        +recordProjectReceipt / recordCommentReceipt
        +latestProjectReceipt(apiBase) recent journal tokens
        -projectFetch(url, init) send and collect receipts
    }
    note for http "Project response headers seed short-lived in-memory receipts: up to four journal ops and eight comment keys per project, for 30 seconds. Dir, search, summary, file, render, resolve and frame requests echo journal receipts; comment requests echo both kinds. These freshness hints never change authorization. withReceipt carries journal tokens as ?r= for an iframe load."

    class analytics {
        +initAnalytics(config)
        +track(event, props)
    }
    note for analytics "analytics.ts — posthog-js is fetched from the CDN at runtime, never installed: with no `analytics` in /api/config this module makes no request and the OSS bundle carries no tracker. capture_pageview history_change because the router is History-API. Replay masks every text node (maskTextSelector *) — in this product nearly all of it is customer file names and document bodies"

    class hooks {
        +useConfig
        +useHub
        +useComments useCommentActions (["comments", apiBase, path])
        +useBrowse (useDirInfinite, useProjectSummary, usePathLiveness, useResolveStat, useInsightsBase, useInsightsDrill, useHomeInsights, useHeat, useFolderHistory)
        +useSearch (120ms debounced /search with exact-match guard)
        +useSidebar useActivityCount useSyncLine useDesktopSyncState (desktop-status pending, paused, hub_unreachable + desktop-session) useOpenCommentCounts
        +useProjectEvents (one SSE per BROWSER -> receipt + coalesced invalidate)
        +usePresence (announces on arrive/navigate/leave)
        +useTextAt (any URL) → useBlobText (sha-keyed, immutable)
        +fetchBlobText(url) BlobText
        +textQueryOptions(url, immutable) canonical ["text", url] BlobText
        +isTransientBlobError(error) retry policy
        +fileURLFor(apiBase, path, version) string
        +useFrameURL(apiBase, path, fileURL, version) the HTML iframe's signed URL
        +withReceipt(url, apiBase) ?r= for iframe loads
    }
    note for lib "collab.ts wraps y-websocket against the hub-held document. A source Editor is already mounted while connecting; sync attaches the room to its existing view. peerCount distinguishes a co-editor from an outside writer. A project room that is slow keeps reconnecting and checkpoints staging text over HTTP; only a server with no room route uses solo saving."
    note for hooks "usePresence announces the path you are on and renders the roster the hub pushes back — the roster ARRIVES on useProjectEvents' stream (onPresence), not on the POST, which is used only for first paint so a tab opening into a quiet project still sees who is there. One EventSource carries both frame types: presence invalidates nothing. There is NO heartbeat: it was 10s per TAB — unlike the stream, which is leader-elected per browser — and ~19% of every request the hub served, sent by people who were reading (docs/hub-load-prd.md). Liveness is the stream itself now: the hub keys presence to that connection and drops you when your last one closes, so the uplink fires only on arrive, navigate and leave. Leaving is a SEPARATE effect that does not depend on path — folded into the other one it sent a leave racing the arrive behind it, dropping you off your own teammates' rosters. Every failure is swallowed: presence is decoration and must never surface an error"
    note for hooks "useProjectEvents is the non-polling source: one EventSource on {apiBase}events records causal journal receipts, emits bdrive:changed, and coalesces (80ms leading+trailing) invalidations for affected dir infinite queries, summary, pathLiveness, resolveStat, render, text, insights, heat, and folderHistory. Incomplete, scope or resync frames invalidate cached dir, summary, resolveStat, pathLiveness, insights, and body queries. EventSource reconnects silently; a five-minute summary refetch covers missed frames."
    note for hooks "ONE stream per browser, not per tab. Every tab of a project gets the identical fan-out, so tab two onward cost a slot at both ends for nothing: a permanently in-flight request against the hub's per-instance concurrency, and one of the browser's ~6 per-origin HTTP/1.1 sockets — which is how six tabs wedged the whole app, not just live updates. One tab holds the EventSource and relays each frame verbatim over a BroadcastChannel keyed per project; followers run the same handler on the same raw data string. Leadership is a Web Lock held for the leader's lifetime, so the browser reassigns it when that tab dies — a crash or force-quit included, which is the case a heartbeat-and-TTL scheme gets wrong. Frames lost in the handover gap are the poll's job, as they always were. Web Locks needs a secure context, so a plain-http LAN hub falls back to a stream per tab. /collab is deliberately NOT shared: two tabs editing one document are two distinct CRDT peers with their own awareness state"
    note for hooks "useBlob.ts owns the file-byte query contract: every [text, url] cache entry is a BlobText, including reading views, the editor seed, Copy and prefetches. textQueryOptions centralizes the key, decoder and retry policy, preventing the raw-string/BlobText collision that crashed React when leaving the editor. Content-addressed queries stay immutable; live paths retry transient failures. useFrameURL runs only for a surface that needs an iframe; withReceipt adds recent journal receipts to its URL."

    class components {
        FileView FileRail (DocHeader) FolderListing FileTree (TreeFilter, TreeActions row menu) DirInfiniteLoader
        ProjectNav (SidebarMenu SidebarSearch SyncFooter ProjectRailNav ProjectRailMenu) Pinned PinnedRail
        HistoryView (ActivitySummary ActivityPanel) HistoryRow HistoryFilters DiffView (DiffTabs DiffStat) VersionBanner ConflictBanner
        PresenceBar (Avatar) Editor (EditMode EditorInfo) VisualEdit
        EditRail (Attendees Versions) ShrinkDialogHost askShrink
        Comments (CommentSurface CommentPanel)
        Home Insights ShareDialog NewProjectDialog
        ShareBanner SharesTable AdminTable
        OrgAdmin HubSettings ProjectSettings
        Palette Marked shell (RailBase RailButton) SignedOutBar WidthHandles ...
    }
    class Editor {
        one EditorView per document, mounted in useLayoutEffect
        collabSlot, langSlot, meetingSlot, modeSlot Compartments
        attach() splice room text, then enable yCollab
        languageFor(path) Markdown JSON JS/TS Python HTML/SVG CSS
        jumpToLine(number) selection and scroll
    }
    class EditorView {
        <<CodeMirror>>
        local history while staging
        Y.UndoManager when attached to the room
    }
    Editor *-- EditorView : first frame through room attach
    components ..> Editor : FileView loads the source editor on demand
    Editor --> lib : openSharedFile, staging checkpoints, room readiness
    note for Editor "The typeable view exists before first paint. Joining the room applies a minimal text splice while the binding is off, then enables collaboration through Compartment effects on the same view, preserving selection and scroll. Reconnects leave an attached binding alone. Syntax highlighting uses theme variables for light and dark backgrounds."
    class RestoreHost {
        <<EditRail.tsx callback contract>>
        post() RestoreAnswer
        returns reconciled
    }
    components ..> RestoreHost : EditView owns the restore, EditRail requests it
    note for components "FileRail.tsx is the markdown file page's DocHeader (frontmatter type / OKF chips, size, who-edited · device · date · reads/30d — provenance lives here, not in the top bar's #meta, which now carries only the editor's save state) and its right rail: On this page (h2/h3 read from the rendered HTML's goldmark ids, current section by #content scroll), Reads · 30 days (the path's /heat entry only: total, agent/human/share split, distinct readers — the API has no per-day series and no per-path reader identities, so there are no daily bars or top readers), and Properties (full frontmatter). ≥1400px it is an absolute aside beside .page.read; below, a closed <details> above the document; data-bd-ignore keeps all of it out of comment anchoring. The comments panel replaces it while open"
    note for components "NewProjectDialog replaced ProjectNav's name-only modalPrompt: name + starting point, POSTing {name, template}. Its options come from useConfig()'s `templates`, never a hardcoded list, so a hub shipping another template needs no frontend change; the initial selection is options[0].value — the same array element the RECOMMENDED badge indexes, so the badged row and the checked row are one row by construction (on a template-less hub that row is 'I already have a folder', which still creates an empty project). modal.tsx keeps its one-field API — teaching it about choices would tax every other caller"
    note for components "Home (the project root route) combines /summary (file counts, conflicts, pin/recent liveness), root /dir, /insights?mode=home (stale-hot files, reads per top-level folder), one page of history (since-last-visit summary, Everyone/Agents/People feed, devices by last change), and open comments shared with sidebar badges. Recents are per-browser (recents.ts). An empty project renders ConnectGuide in place of all of it"
    note for components "Activity (HistoryView): day headers are SIBLINGS of the rows, never wrappers, so every row stays a direct child of .history; the summary is one GET history/summary, never a client walk over pages; a request still pending after 10 s becomes an error with Try again (resetQueries abandons the hung request). Selecting a row (Details, or J/K) opens ActivityPanel, a drawer with DiffTabs (Changes / Rendered / Full file), Open file, Restore previous and Copy link; Esc closes it. Row clicks still navigate to the version, and the inline show-changes diff stays"
    note for components "HistoryFilters drives the SERVER (?q=/?user=/?actor=/?device=/?since=/?until= on the history API; lib/activity.ts turns a preset or a local custom day into RFC3339 instants at the reader's midnight), never the loaded page — filtering what is on screen would lie about everything below the fold and break next_cursor. Its state is Route.filters, so a narrowed feed is linkable, survives reload, and Back undoes it; the author list accumulates across fetches, because filtering by one author leaves only their rows loaded"
    note for components "FileView's transformHTML resolves the server's `wiki:` markers using the `wikilinks` map returned by `/render` (and `/ycollab/sync?render=1`) into real urlForPath() hrefs (unresolvable ones lose the href and get .wiki-missing), so copy-link/middle-click/new-tab work and only a plain click reaches the delegated handler (BEA-136). It also drops `data:image/svg` from any rendered img and any `data:` href from any rendered link — goldmark admits them, and an inline SVG is a document rather than a picture (the same property the server's sandboxInline walls off). Insights consumes GET /insights directly (KPIs, fix-first worklist with live reader lens and threshold controls driving scatter and treemap flags, folder-level treemap that drills via `?prefix=` into files, hot-path charts, emphasis scatter, coverage matrix with generated takeaways, and on-demand history/emptied check when zero-byte files exist) and builds its per-device folder bag with Object.create(null). style.css sets unicode-bidi isolate-override on the peer-authored strings a reader is expected to CHECK (listing rows, breadcrumb, history path/note/device)."
    note for components "HistoryView's RunGroup header carries the run-wide undo (POST undo-run, gated by the same write permission as the per-row restore/remove). It asks the SERVER for the file list first (preview: true) rather than deriving it from the loaded feed — that window is paged and filterable, so a client-computed list is wrong exactly when the run is old. modal.tsx's Confirm.message widened from string to ReactNode for it (the prompt's one-field API is untouched), so the dialog can show every path, its action, and the &quot;changed after this run&quot; warning inline"
    note for components "FileView's MarkdownView renders SecretBadge above the content when the render response carries findings — VersionBanner's shape (a strip, role=status, no actions), the red family rather than the accent because accent+glow already means 'you are looking at an old version' and the two strips stack on the ?sha= view. It phrases from lib/secrets so the badge and the share dialog name the rule and the line identically"
    note for lib "openSharedFile arms the idle save on MY changes only: Y.Text.observe gets the transaction, and CollabDoc.isRemote tests its origin against the y-websocket provider. It used to arm on ANY change including a peer&apos;s — &quot;whoever stops typing last writes the file&quot; — so a room of N editors each PUT the identical full body 700ms after the last keystroke by anyone: N writes of one text and N History versions per quiet period, which is the too-many-versions report. Nothing is lost by dropping to one writer: every copy is identical by construction and ycollab.go still snapshots on last peer. Seeding is a remote change too, so the document arriving no longer marks the buffer dirty and schedules a save of bytes the file already has. rebase(sha) exists because of what that exposed: `base`, the If-Match every save carries, only ever moved on our OWN write, so a co-editor&apos;s save moved the head and everyone else was refused for a conflict that did not exist — parking work in a conflict copy of the file against itself. The sha is adopted only where merge ACCEPTS the content, never on blocked, or If-Match stops being a guard"
    note for components "VisualEdit is click-to-edit for a synced HTML file: the page is rendered by the server's ?edit=1 view inside the SAME sandboxed iframe reading uses, and the editor is injected into it as a separate bundle (src/inline-edit.ts, built IIFE by vite.inline-edit.config.ts — an opaque-origin iframe cannot load a module script without CORS the hub has no business growing). Nothing here serializes the document: the iframe reports ONE element's inner HTML and the source range it belongs to, and this splices that range into the shared Y.Text, which is why the rest of the file survives byte-for-byte. Those ranges are held as Y.RelativePosition, never offsets — a peer's edit earlier in the file moves every number — and they are anchored against the CRDT ITSELF, never openSharedFile.current(), whose seed fallback reports a full document while the Y.Text being measured is empty and collapses every anchor onto index 0 (one edit then replaced an entire file). A patch whose resolved range would swallow a document the stamped range was only part of is refused outright. The iframe does NOT debounce its patch: for 700ms the edit lived only inside it, and Done tears the iframe down — typing and pressing Done is what finishing an edit looks like, and it silently lost the text"
    note for components "FileView's HtmlView re-mounts its iframe on the change stream. An iframe loads once, so leaving the editor rendered the file as it was when Done was pressed — BEFORE the save landed — and then sat there with the edit saved on the hub and invisible on screen; the same reload makes a teammate's edit appear in a page you are already looking at. EditView's banner is raised by the MERGE VERDICT for the source editor and by the change stream only for the visual one: the verdict knows whether the write could be folded in and the event cannot, so raising a banner on the event would flash the wrong answer ahead of it. For that visual path `mine` is a COUNT, not a flag: the change stream announces a write as soon as the hub journals it, often before the PUT's own response, so openSharedFile reports a write BEFORE it goes out, and two saves in flight (routine — clicking between paragraphs saves each) left the second event with nothing to claim it and raised the peer banner on the user's own edit"
    note for lib "A save carries the version its buffer was read at (If-Match), and a 409 is not an error to retry — it means somebody else's write is already the file. By then merge() has necessarily declined, because a save only happens when this buffer has changes of its own, so there is nothing left to reconcile: the losing version is written BESIDE the file as <stem>.bdrive-conflict-<who>-<utc><ext>, the same name the sync path builds and the same one ConflictBanner already explains. conflictName is therefore a second implementation of a pure function that lives in Go (journal.ConflictName + journal.ConflictSlug, shared by syncer.conflictName and webapp.conflictPath; conflictSlug mirrors it per code point, pinned to one fixture on both sides) — round-tripped through parseConflict in the unit tests, because two formats for one filename would be two explanations for one reader."
    note for lib "sharedfile.merge is how an agent's write reaches a document somebody is typing in. The editor still never re-seeds itself from the server — that resets the buffer under a cursor — so the write arrives as textEdit's single splice instead: everything it does not change is untouched, and so is the caret sitting in it. It REFUSES in the two cases where a splice destroys something, and the refusal is FileView's banner: unsaved local edits (never overwrite half a sentence), and a co-editor in the room (both clients would compute the same splice, and two identical splices into one CRDT is the change applied twice). `saved` moves to the incoming text BEFORE the splice, or the document change it causes schedules a save that writes back what was just read. A relay-less surface has no Y.Text to splice, so it passes soloApply — without one merge reports blocked rather than claiming a change it could not make"
    note for lib "Solo is for a server with no room route (a single volume), and for the Mac app once its room is unreachable (leaveRoom: the first handshake stalls, or a held socket stays down past LEAVE_GRACE_MS). The Mac app joins the hub's room through the sidecar's /ycollab socket proxy whenever it can, re-anchors on the disk's text before its first local PUT after leaving (an unknown disk text is merged from leaveBase, the known text closest to it), and rejoins a room it held once a probe finds it answering again (rejoin: when the room holds nothing the buffer lacks, holdsAllOf, the same Y.Doc reconnects and the handshake hands over only the offline items, otherwise, a teammate's typing or its own offline save spliced in by the hub, the texts are merged three ways from rejoinBase, the newest disk text since the drop the room still carries, and the probe becomes the file's document, SharedFile.collab is a getter and the editors rebind on onReady); while it holds a room, a read of its own (trailing) disk never becomes the document. On the web a slow room never goes solo. A room that is merely slow raises onStalled once after STALLED_MS (2.5s) and the provider keeps reconnecting; it used to be onUnavailable, which ended the transport after 8s, so a room that answered at 8.6s was never joined and the editor wrote its own copy against everyone else's. Until the socket syncs the surface is STAGING: nothing is written into the Y.Doc (a local copy merged with the hub's would hold every character twice), the buffer is checkpointed into the room as TEXT over POST ycollab/sync, and on sync it is merged three ways (merge3) into the shared document. A checkpoint that failed ambiguously is settled by a peek before the join, so typing is never applied twice"
    note for lib "sharedfile.ts save() is single-flight: a second call joins the save in flight and marks the buffer dirty for one more pass. saveNow() flushes a live room (its state over ycollab/sync when no snapshot is known to carry it) and askingShrink() reports a shrink question still open, which is what Done waits on. pagehide sends whatever the current mode owes the hub, with keepalive for bodies up to 60,000 bytes. pageshow sends nothing: it resets the exit-send guard so a page restored from the back/forward cache can flush again on a later close. After a save, seenRoomTexts keeps the room states newer than `saved` (bounded at 32) so a snapshot of this room coming back through the change stream is recognized as the room's own history instead of raising the peer-wrote banner"
    note for lib "merge3.ts is the browser's copy of internal/textmerge: merge3 (Myers line hunks, diff3, intra-line token merge, content-ordered ties), diffSplices (minimal splices in old-text UTF-16 offsets, applied last first), applySplices and retainsChanges. Ordering compares codepoints so the browser and the hub break ties identically"
    note for lib "sharedfile.ts is everything about having a file open that is not about a keyboard — join the room, hold the CRDT, save on idle, save once more on the way out. Both surfaces sit on it: Editor binds CodeMirror to the Y.Text, VisualEdit splices ranges into the same one, so somebody typing markup and somebody clicking a headline are in one room and neither has to know the other exists"
    note for components "components/ui — shadcn/ui primitives (Radix, copied in), themed from BearDrive tokens in tw.css; rendered markdown is transformed as a string before mounting, link clicks delegated on the container — never patch the dangerouslySetInnerHTML subtree"

    class lib {
        +anchor.ts squash locate bestMatch rangeFor describe cssPath hitTest
        +diff.ts splitLines lcsDiff diffText (patience anchors split large ranges)
        +diff.ts textEdit (the one splice that folds an outside write in)
        +runs.ts groupRuns runFileCount
        +activity.ts dateWindow historyApiQuery dayLabel isAgent agentName
        +heat.ts heatFor heatTotal heatText heatLevel hotPathSplit
        +heat.ts HEAT_DISCLOSURE (what the count includes, said once)
        +heat.ts ageRange isFlatRange ageSpanLabel (treemap scale)
        +heat.ts placeLabels LABEL_MAX (scatter danger-dot labels)
        +heat.ts HOT_READS STALE_DAYS isDanger daysSince agoLabel staleNote
        +conflict.ts parseConflict conflictName conflictSlug conflictCopyLine Conflict
        +treeview.ts buildDirRows flattenDirPages asciiLower asciiLowerCmp parentOf ancestorPrefixesOf systemKey SYSTEM_FILE_PATTERNS
        +routeTarget.ts resolveRouteTarget lookupCachedDirEntry expandPathsForTarget
        +paletteSearch.ts mergePaletteHits PALETTE_LIMIT PALETTE_TYPO_LIMIT
        +visits.ts visitBaseline markAllSeen noteLeaving usePins togglePin (localStorage, per project)
        +recents.ts noteOpened useRecents pushRecent (localStorage, per project)
        +home.ts greeting sinceSummary devicesFrom
        +sidebarSearch.ts useSidebarSearch setFilterQuery registerFilterResults
        +collab.ts CollabDoc peerCount isRemote onStalled encodeState applySplices applyRemoteUpdate setMe holdsAllOf (y-websocket to the hub-held document; stop when there is no room route, or when the Mac app leaves an unreachable room, reconnect when it rejoins one it held)
        +collabroute.ts hasRoom hasCollabRoute localWrites writeRoute (hasRoom: a project api base has a room, on the web and the Mac app alike; hasCollabRoute: the exit paths' room check, false on the Mac app, whose closing page writes the local file)
        +merge3.ts merge3 merge3PreferRight merge3ForPath validMergedText diffSplices applySplices retainsChanges (TS port of internal/textmerge; .json/.jsonl merges held to valid JSON as the hub holds them)
        +frameflush.ts frameChannel FrameChannel saveLocked (FIFO queue of iframe messages; drain posts bd-edit:flush, optionally with lock, and waits for bd-edit:flushed; saveLocked unlocks with bd-edit:unlock unless the save landed)
        +editbeacon.ts ackEditedSpan unackedExitPatches applyRenderPatches buildExitSaveRequest (pure exit-save logic, tested without a DOM, ExitWorkerState.room sends a held room's exit to the room)
        +editexit.worker.ts (dedicated same-origin Web Worker: arm / ack / sync / rearm / disarm from VisualEdit; bd-edit:span and bd-edit:exit from the iframe's MessagePort; holds all edited-span and ack state)
        +sharedfile.ts openSharedFile SharedFile SAVE_IDLE_MS saveNow askingShrink inRoom leaveBase rejoinBase
        +sharedfile.ts merge MergeResult (an outside write, offered to an open document; held = already in the room)
        +sharedfile.ts rebase (the head sha moved because a co-editor saved)
        +sharedfile.ts preserve (a save that lost, parked beside the file)
        +sharedfile.ts ShrinkAsk onShrinkRefused onShrinkWithdrawn onPending (the empty-save guard, client side; destroy withdraws its open ask)
        +sharedfile.ts staging checkpoints, peek recovery, seenRoomTexts, pagehide keepalive flush, pageshow exit-guard reset
        +meeting.ts isMeetingNote sections actionItems openItems previousNote collectCarryOverFiles sharpShrink personHue
        +cm-meeting.ts meetingSections (per-person folds, status, offline section guard)
        +cm-slash.ts slashMenu carryAnchorField setCarryAnchor (/ commands, @mention, [[ file)
        +sniff.ts sniffBytes BlobText MAX_BYTES
        +scroll.ts Goal armGoal applyGoal noteScroll MAX_APPLY
        +scroll.ts anchorFromHash retarget (heading goal after render)
        +csv.ts parseDelimited Csv CSV_ROWS
        +fuzzy.ts prepare search Prepared Hit Range
        +prompt.ts INSTALL_DOC agentPrompt
        +secrets.ts SecretFinding secretsMessage secretsBadge
        +mermaid.ts hasMermaid renderMermaid Palette DARK LIGHT
        +theme.ts ThemePref Theme useTheme setThemePref initTheme (System/Light/Dark onto html data-theme)
        +openInApp.ts appLink getOpenInApp setOpenInApp tryOpenInAppOnce (beardrive:// hand-off, one try per tab)
        +desktopLink.ts openDesktopLink registerDesktopLinks (Mac app: window.__bdriveOpenLink moves in-app, no reload)
        +utils.ts
    }
    note for lib "mermaid.ts is the one exception to 'pure, no React, unit-tested on node': it needs a DOM and a browser-only library, so its coverage is Playwright. html in → html out, so neither caller can be tempted to patch a live subtree. It imports mermaid only when hasMermaid() says a document has a fence — that gate is what keeps a diagram-free page from downloading any of it — and every failure (unparseable fence, render throw, chunk that never loads) returns the untouched &lt;pre&gt;&lt;code&gt; instead of throwing"
    note for lib "pure, no React, unit-tested on node (npm test) — diff.ts trims equal edges, uses bounded LCS for small gaps and splits large gaps on unique-line patience anchors; only an oversized gap without anchors falls back to replacement. heat.ts is the one read-count arithmetic: every surface (file header, folder listing, Dashboard bar) totals and splits through it, so they cannot disagree; useBrowse re-exports it. HEAT_DISCLOSURE sits beside that arithmetic for the same reason: a member's own views count toward the number, and four surfaces printing their own copy of that promise is four promises that can drift (BEA-61). The constant is NOT re-exported through useBrowse — surfaces import it straight from lib/heat, and a unit test asserts src/ holds exactly one copy of the sentence. The hot-and-stale VERDICT joined the totals for the same reason (BEA-119): HOT_READS/STALE_DAYS/isDanger were private to Insights.tsx, so the Dashboard was the only screen that could say a doc was hot and unmaintained — the file page and the folder listing showed the ingredients and no verdict. isDanger takes (reads, days) rather than a heat entry because only the Dashboard has a reader lens: it passes its lens-filtered count, the other two pass heatTotal. staleNote returns a STRING (empty when not flagged) so the badge stays pure and survives whichever component owns the meta line"
    note for lib "scroll.ts is the per-route scroll goal, lifted out of Browser.tsx so it can be tested at all — the frontend suite is node --test over pure TS with no jsdom. A route change arms a goal (0 on a fresh navigation, the memoized offset on POP) and views re-apply it up to MAX_APPLY times as content grows after first paint; noteScroll RETIRES it the moment the reader scrolls, which is the choke point that stops any onRendered caller — a metadata refresh, a poll, anything added later — from moving a reader mid-read (BEA-155). Two clauses in that guard are load-bearing and each has its own test: scrollTo fires a scroll event of its own, so movement is measured against the goal and never against zero, and a page shorter than the last one makes the browser CLAMP the carried-over offset to the bottom, which is either the old page arriving or a goal that does not fit yet"
    note for lib "secrets.ts is the six credential rules in words, mirroring internal/secrets' Label map. It lived in Browser.tsx under a comment saying one caller did not justify a file; BEA-147 gave it a second one, and the two callers are the two surfaces that report the SAME finding — the share dialog that refuses to mint, and FileView's badge that only warns. One map is what makes 'wording consistent with the share dialog' mechanical rather than a copy-editing promise"
    note for lib "treeview.ts flattens infinite /dir pages (flattenDirPages), sorts with ASCII-lower tie-breakers (asciiLowerCmp), and builds virtualized sidebar rows from DirPages and ProjectSummary: conflict copies fold onto their original, names matching SYSTEM_FILE_PATTERNS group under an expandable per-folder System files row, folders paginate via /dir cursor ('Show N more'), deep-linked keep entries remain visible past page 1, and folders display fresh_dirs counts relative to the visit baseline. routeTarget.ts resolves URL targets against cached/resolved state without inventing fake entries; paletteSearch.ts merges exact path hits with typo matches; meeting.ts collectCarryOverFiles traverses newest YYYY-MM folders first with bounded concurrency; cm-slash.ts tracks concurrent /carry anchors per request ID via carryAnchorField. visits.ts holds the visit baseline and pins in localStorage per project."
    note for lib "conflict.ts recognises a conflict copy from its NAME alone — syncer.conflictName is a pure function of the path, so the device and the moment come out of the string with no server route, no journal field and no request. The regex is an ANCHORED suffix (the stamp, then an optional ending of up to 15 characters: the ending stays last, plan.bdrive-conflict-…Z.md, and the old plan.md.bdrive-conflict-…Z still parses) and a match of the Go convention (journal.ConflictName, journal.ConflictSlug's character class and 32-byte clip), and every mismatch — truncated suffix, impossible date — is null rather than a throw, so a stray filename can never break a listing. Two callers: FolderListing marks the row, ConflictBanner explains the file (BEA-128). conflictCopyLine words the banner over a file with copies: 'Your edits' only when a copy's slug is this account's (hub-parked) or this device's (desktop device_name, a sync copy), else 'Edits from <slug>'"
    note for lib "fuzzy.ts scores static command palette entries (pages, projects, actions) using fzy dynamic programming with UTF-16 highlight ranges (+NAME_BONUS, +EXACT_BONUS, AND-ed whitespace tokens, 1-drop typo forgiveness on 5+ char tokens). Server-side /search mirrors the exact scoring and UTF-16 range contract for project files and folders in both Palette and TreeFilter."
    note for lib "prompt.ts is the agent paste-prompt — the single most important string in onboarding, and it was assembled by hand in ConnectGuide, EmptyState and Setup's Done frame, three wordings drifting independently. They differ only in what is being set up, so they are one function with one varying clause. Pure and origin-injected so the node suite can test it: each previous wording is pinned by a test, and one more pins that every variant still ASKS which folder, which is the runbook's hard gate"
    note for lib "csv.ts parses .csv/.tsv for FileView's table view — ~50 lines against RFC 4180, so no papaparse. It NEVER throws: null means 'not a table' (unterminated quote, no delimiter) and the caller falls back to the plain-text preview, which is why the fallback is a type-level guarantee rather than a try/catch someone can forget"
    note for lib "theme.ts owns the one appearance preference: System (default), Light or Dark, kept per browser in localStorage and resolved onto html[data-theme]. index.html's inline bootstrap applies it before first paint, so a light reader never sees a dark flash. The dark tokens stay the unprefixed :root default and light overrides them under :root[data-theme=light], which leaves tw.css's @theme literals — the ones web/docs and the cloud landing read — untouched. JS-side palettes (mermaid, toasts) read useTheme rather than the OS; the Insights charts paint only from CSS tokens (--viz-agent/human/share, --viz-fresh-1…4, --viz-cov-1…4), so they follow html[data-theme] with no JS, so the choice in the project menu (ProjectNav's SidebarMenu) reaches every surface"
    class util {
        +headingSlug(text) NFC Unicode ids matching markdown.go
        +splitWikiTarget(target) file and fragment
        +joinPath(dir, rel) relative path join
    }
    note for util "util.ts splits wikilink targets into file and #heading fragment while server /render and /ycollab/sync supply resolved target paths. Heading slugs follow the server's Unicode rules; repeated-heading suffixes are determined by the rendered document."

    QueryClientProvider --> RouteErrorBoundary : cache stays outside recovery
    RouteErrorBoundary --> ErrorBoundary : current URL resetKey
    ErrorBoundary --> App : wraps the routed tree
    App --> HubApp
    App --> VolumeApp
    HubApp --> Browser
    VolumeApp --> Browser
    HubApp --> router
    Browser --> router
    Browser --> lib : parseConflict visits sidebarSearch ancestorPrefixesOf resolveRouteTarget expandPathsForTarget flattenDirPages
    components --> lib : buildDirRows parentOf systemKey (FileTree), sidebarSearch (ProjectNav)
    Browser --> components
    components --> lib : openSharedFile (Editor and VisualEdit share one room, both loaded on demand)
    note for components "FileView loads Editor/VisualEdit by hand through useModule; preloaded modules render on the first pass without React.lazy's fallback delay. preloadEditorForPath and prefetchFile load the surface and bytes the path needs. Editor mounts one styled CodeMirror before first paint and attaches the live room to it later. Comment writes update cached threads from the hub response while receipt-fenced background reads catch up."
    note for components "Editor binds Mod-s to saveNow. VisualEdit stages into a private Y.Doc (stageDoc) while the room is stalled and splices an edited element as the minimal change inside it (diffSplices) instead of replacing its whole range; both hand their SharedFile to FileView through handle. FileView fills Browser's flushRef with saveNow (Promise&lt;boolean&gt;) + askingShrink, and Done saves every edit, including any typed during the save, before leaving, and stays in the editor if the save fails or opens a shrink confirmation"
    note for lib "frameflush.ts is VisualEdit's side of the iframe's sealed message channel. frameChannel handles every message strictly in arrival order, each after the one before it finishes (anchoring is async), so an edit typed just before Done cannot still be queued when the save looks at the buffer. drain() posts bd-edit:flush with an id; inline-edit.ts posts any edit it still holds and then answers bd-edit:flushed with that id on the same channel, so once the answer is handled every earlier patch is in the document. A drain waits as long as the frame is there to answer, never on a timer, and gives up only when the frame is gone or the editor closes. Done's save goes through saveLocked(drain, save, unlock): the flush carries lock: true, so the frame stops accepting edits until bd-edit:unlock and nothing typed during the save can be left out of it. If saveNow returns false or throws (a failed save or an open shrink question, so the editor stays), saveLocked posts bd-edit:unlock; a save that lands leaves the frame locked because the editor is about to close. Concurrent Done calls share one saveLocked"
    note for components "EditView (FileView.tsx) is the editing page: a Write / Markdown / Preview segmented control over ONE Editor — Write and Markdown reconfigure the same CodeMirror through a Compartment, Preview hides it without unmounting, so the room, the cursor and the undo stack survive a switch and the /edit/ URL stays the invitation. The top bar's #editor-state reads Live · saved Ns ago / Offline · N edits pending, beside avatars of everyone in the room (awareness). EditRail is the markdown edit rail: attendee progress (meeting notes), action items from - [ ] … @owner lines (Copy as markdown), and recent versions with a one-click Restore that POSTs /restore — a new op, never a rewrite. ShrinkDialogHost is the blocking empty-save dialog: sharedfile raises it on the hub's 422 when this client saves, and — because a hub-held room's refusal never reaches a client — on seeing the document itself sharpShrink against the last known file text; Keep (the default) splices the file's current bytes back into the document, Save anyway PUTs the document as it stands with X-Bdrive-Confirm-Shrink. The ask belongs to its editor: destroying the SharedFile withdraws it (withdrawShrink closes the dialog without running either answer, and no parting save is written), and both answers are no-ops on a destroyed file. After a Restore, EditView reconciles the open document itself through the Editor's SharedFile handle (onRestored) instead of relying on the change stream: merge with held when the hub reports it folded the restore into the live room, as an ordinary outside write otherwise. Meeting notes (any daily-meetings/ folder) get cm-meeting's per-person sections: fold state is CodeMirror folding (view-only), status derives from awareness cursors and changes seen in this tab, and while the socket is down only your own section takes edits (meeting.ts offlineEditable) — the preamble, other sections, and the whole note when it has no section of yours are filtered before they reach the CRDT"
    HubApp --> components
    components --> nav : linkProps navigate
    components --> lib : diffText groupRuns hotPathSplit placeLabels staleNote isDanger parseDelimited renderMermaid parseConflict secretsBadge prepare search
    components --> lib : useTheme (SidebarMenu's theme row, FileView mermaid, toasts)
    Browser --> lib : secretsMessage (the share dialog's half of lib/secrets)
    Browser --> lib : armGoal applyGoal noteScroll
    hooks --> lib : re-exports heat.ts, sniffBytes
    shareMermaid --> lib : renderMermaid
    inlineComment --> lib : anchor.ts (no app imports)
    components --> lib : rangeFor describe hitTest (Comments)
    components --> lib : merge3PreferRight diffSplices frameChannel saveLocked, Worker(editexit.worker.ts) + MessageChannel (VisualEdit), saveNow askingShrink (FileView flush)
    note for lib "The VisualEdit exit save. The editing iframe runs the synced file's own scripts in sandbox allow-scripts with no allow-same-origin, so it is never given a session, a token or a URL. VisualEdit spawns a dedicated same-origin Worker (editexit.worker.ts) and arms it with the rendered source, the anchored allowedRanges and the live (savedText, baseSha, docText), which it keeps current on every save and rebase through SharedFile's onBaseChange. It transfers one end of a MessageChannel to inline-edit.ts as bd-edit:port. The iframe keeps no edited-span map: on each edit inline-edit.ts streams { type: bd-edit:span, seq, start, end, html } down that port, and VisualEdit posts { type: ack, seq } straight to the worker for each patch it applied (ackEditedSpan), so all span and ack state lives in the worker's isolated realm. On beforeunload or pagehide inline-edit.ts posts { type: bd-edit:exit }, and the worker builds the exit patches itself (unackedExitPatches). The worker trusts none of it: applyRenderPatches splices only anchored, ordered, script-free spans onto renderText, and buildExitSaveRequest three-way merges the result with docText / savedText, refuses an unconfirmed sharp shrink, and sends one request with the app's own same-origin cookie: POST ycollab/sync with park_on_conflict on a hub or desktop, or PUT upload/content with the latest If-Match and X-Bdrive-Park-On-Conflict on a plain folder (a create-only conflict copy for a same-word clash). keepalive when the body is at most 60,000 bytes"
    note for lib "The iframe channel is sealed. The hub injects /inline-edit.js synchronously before any page script (editView), so inline-edit.ts captures the native MessageChannel, MessagePort.prototype methods and the Event.prototype.isTrusted getter at t = 0, uncurries the WeakMap, Map and Set builtins it uses, and freezes the DOM, Event, Range, Selection and geometry prototypes before the page can patch them. It creates a private MessageChannel and posts { type: bd-edit:hello } with one port to VisualEdit exactly once, before the page's own scripts parse. Every later message (bd-edit:ready, patch, port, flush, flushed, unlock) travels on that channel, never window.postMessage, so a page script can neither read nor forge it, and an editor opens or changes only on a trusted user event (Event.isTrusted). Pasted marks are whitelisted strictly from the trusted clipboard's text/html. On pageshow after a back/forward-cache restore, VisualEdit sends the worker { type: rearm } with a fresh MessageChannel and hands the iframe its end as bd-edit:port over the sealed channel; the worker clears exited and parentUnloading, so an edit left unacknowledged on a second close is saved too"
    note for lib "Range binding and the DOM write lock. At t = 0 inline-edit.ts reads data-src-ranges, data-src-hash and data-src-len from its own currentScript and strips them, locks data-bd-src against untrusted attribute writes, and binds each stamped element once into a private WeakMap (boundRanges), rejecting a duplicate or unstamped range. Editor callbacks are taint-tracked (inEditorCall), so a page script that mutates the open host element (its own keydown or input listener, execCommand, a DOM mutator) is refused and the frame sends bd-edit:clobbered instead of a patch; nothing is saved. On the app side, VisualEdit's anchorRanges checks each span's initial html against text.slice(start, end), both read back through an inert template element (canonicalHTML), before it anchors the range or arms editexit.worker.ts"
    note for lib "Closed shadow root isolation. mount(el) puts ProseMirror on an inner element inside a closed shadow root (attachShadow mode closed, captured at t = 0) on a span data-bd-shadow inside el, and unmount() writes the serialized inner HTML back to el's light DOM. shadowRoot is null from every realm and events are retargeted at the host, so a page script cannot reach the editor's live nodes through reflected property setters (an anchor's href), light-DOM references it saved earlier, or another realm's DOM setters, even during a real paste. Detaching el or the shadow host sends bd-edit:clobbered, and nothing is saved"
    Browser ..> components : Done awaits FileView's flushRef
    lib --> api : syncCollab putText keepalive (sharedfile)
    components ..> inlineComment : postMessage via the ?comment=1 iframe
    hooks --> api
    App --> api : main.tsx startConfig, then prefetchForURL (same query keys as hooks)
    Browser --> hooks : useDirInfinite useProjectSummary usePathLiveness useResolveStat useHomeInsights useHeat useShares useProjectEvents useComments, textQueryOptions + fileURLFor (Copy)
    HubApp --> hooks
    HubApp --> Setup : desktop mode only, /setup/* frames
    HubApp --> McpConnections : /connections, account-level
    Setup --> api : /api/desktop/init/{start,status}
    Setup --> nav : each frame owns a URL
    hooks --> analytics : initAnalytics + identify on config
    api --> analytics : track(product event)
    Browser --> analytics : share_created (the one raw fetch)
    api --> http : projectFetch carries and records receipts
    hooks --> http : recordProjectReceipt (SSE) + latestProjectReceipt (frame URLs)
    components --> util : splitWikiTarget (MarkdownView)
    Browser --> util : canonical path and heading navigation
    note for components "ConflictBanner compares versions on demand and resolves with a conditional write of the chosen copy over the original, followed by removing the copy, or removes the copy to keep the original. RestoreHost brackets a restore with file reads and updates the open document before its text query, so a live room cannot save the replaced bytes back. EditorInfo.jumpToLine drives action-item navigation in EditRail."
    note for hooks "useProjectEvents records causal journal receipts from SSE change frames so sibling-hub refetches are receipt-fenced, dispatches bdrive:changed, and runs leading+trailing coalesced invalidations across affected dir infinite queries, summary, resolveStat, pathLiveness, render, text, insights, heat, and folderHistory; incomplete, scope or resync frames invalidate all cached listings, resolveStat, insights, and bodies."
```
