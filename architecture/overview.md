# BearDrive — system overview

The whole repo on one page: every package and surface, and which detail
diagram drills into it. Reflects the code as of this commit; update this
file in any PR that adds/removes a package or changes how the pieces
connect. Detail diagrams: [cli-sync.md](cli-sync.md),
[webapp-server.md](webapp-server.md),
[webapp-frontend.md](webapp-frontend.md).

```mermaid
flowchart LR
    subgraph device["User device"]
        wf["working folder<br/>(real files + .bdrive/config.json)"]
        cli["cmd/bdrive<br/>CLI commands"]
        dmn["internal/daemon<br/>global supervisor + volume workers"]
        eng["internal/syncer Session.Cycle<br/>internal/journal ops + replay"]
        vs["volume store ~/.bdrive/volumes/volume-id<br/>internal/store: blobs, journals,<br/>sync.json + per-mount state"]
        cfg["internal/config<br/>device.json, settings.json, mounts.json"]
        wsr["workspace root (optional)<br/>.bdrive/workspace.json — an INDEX of the<br/>project folders beside it, never identity"]
    end

    subgraph mac["BearDrive Desktop (macOS, desktop/)"]
        tauri["Tauri shell — tray, window<br/>spawns and supervises the sidecar<br/>beardrive:// links → sidecar /desktop/link"]
        side["bdrive desktop (hidden command)<br/>loopback webapp.Server on 127.0.0.1:8990<br/>Desktop:true ⇒ PermRead for everyone"]
    end

    subgraph agents["Agent platforms (claude / codex / gemini / hermes)"]
        hooks["internal/agenthooks<br/>turn-boundary sync hooks"]
    end

    subgraph hub["bdrive serve hub"]
        srv["internal/webapp Server<br/>auth, orgs, projects, shares,<br/>history, read heat, store proxy"]
        fe["webapp/frontend React SPA<br/>committed dist go:embed'ed at webapp/static"]
        meta["MetaStore: file JSON (default)<br/>or sqlite / postgres (db_sql)"]
        pgd["internal/pgdial<br/>how every Postgres pool dials: the DSN host (default)<br/>or the Cloud SQL Go connector, optional IAM authn"]
    end

    store["object store (hub-owned)<br/>internal/remote: file:// s3:// gs://<br/>blobs + per-device journals"]

    tm["internal/textmerge<br/>Myers multi-hunk diff3 merge + intra-line token merge<br/>Merge, DiffHunks, RetainsChanges, IsText"]

    tpl["internal/templates<br/>go:embed'ed starting structures<br/>(docs, wiki, para, skills: skeleton + AGENTS.md)"]

    sec["internal/secrets<br/>six credential rules, stdlib only<br/>shared by the share gate and the sync scan"]

    docs["web/docs — docs.beardrive.ai<br/>Astro/Starlight, deploys separately"]
    cloud["cloud/ (PRIVATE nested repo, gitignored)<br/>managed beardrive.ai: swaps AuthProvider,<br/>QuotaProvider, MetaStore seams"]

    wf <-->|scan / materialize| eng
    cli --> eng
    dmn --> eng
    cli --> cfg
    eng --> vs
    eng <-->|"https:// backend (internal/remote/http.go)<br/>device token, /api/p/id/store/*"| srv
    hooks -->|"bdrive sync --hook / --note, read-log<br/>gated: enrolled + not paused"| cli
    srv --> store
    srv --> meta
    eng -->|"scan: warn, never hold"| sec
    srv -->|"share mint: refuse · markdown render: badge"| sec
    meta -->|"postgres pools, data index,<br/>op store, change relay"| pgd
    cli -->|"init --template: seed locally"| tpl
    eng -->|"concurrent edits from two devices"| tm
    srv -->|"co-editing room reconciliation, conditional<br/>upload/content, MCP write / edit on a stale sha"| tm
    srv -->|"POST /api/projects template:<br/>seed as ops under the hub's device"| tpl
    fe -->|/api/config, /api/projects, viewer APIs| srv
    cloud -.->|imports OSS packages,<br/>replaces providers| srv
    docs -.->|documents| cli
    tauri -->|spawns| side
    side -->|"browse + history from THIS machine's<br/>volume stores, never the network"| vs
    side -->|"writes it cannot serve locally: shares,<br/>restore, uploads, project create — proxied<br/>with the device token"| srv
    side -->|serves the same committed SPA| fe
    side -->|"onboarding writes it; daemon start<br/>rewrites it from what is on disk"| wsr
```

Not drawn in any detail diagram (deliberately): `web/docs` (content site, no
Go/TS application code) and `cloud/` (private repo — its architecture lives
there; here it only consumes the provider seams drawn in webapp-server.md).
