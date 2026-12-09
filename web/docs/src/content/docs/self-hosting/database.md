---
title: Database
description: Where a hub keeps its metadata — file, SQLite, or Postgres — and how to choose.
---

A hub keeps a little **metadata** separate from your files: accounts, projects,
orgs, invites, shares, devices, read buckets, and apps with their keys.

File content and the sync journals always live in the object store. The database
never holds them as the truth. The one derived copy it holds is the
[data index](/reference/data-queries/), for projects that turn Data on. The index
stores their JSON documents and Markdown frontmatter in the tables `data_items` and
`data_projects`. With the `file` driver it uses its own SQLite file instead,
`data-index.db`, which sits next to `projects.json`. Losing the index costs a
rebuild, never data.

## The three drivers

```jsonc
"database": { "driver": "file" }                       // default — JSON under BDRIVE_HOME
"database": { "driver": "sqlite",   "dsn": "/var/lib/bdrive/hub.db" }
"database": { "driver": "postgres", "dsn": "postgres://…@…pooler.supabase.com:6543/postgres" }
```

- **file** (default) — zero dependencies, human-readable JSON. Right for a
  laptop or a small self-hosted hub.
- **sqlite** — one embedded database file. A real database locally, with no
  server to run. The hub runs it in WAL mode, so `hub.db-wal` and `hub.db-shm`
  sit beside it while the hub is up: back up all three with the hub stopped, or
  run `sqlite3 hub.db ".backup /path/to/copy.db"` while it runs.
- **postgres** — a managed Postgres such as **Supabase** for production. Point
  `dsn` at its connection string; use the transaction pooler when you expect
  many connections. Since Supabase *is* Postgres, this stays fully open source
  with no managed-only lock-in.

## Cloud SQL without the Auth Proxy

On Google Cloud SQL for PostgreSQL the hub can connect through the
[Cloud SQL Go connector](https://github.com/GoogleCloudPlatform/cloud-sql-go-connector)
instead of a DSN host or the Cloud Run `/cloudsql` socket. Add a `cloudsql`
block to a `postgres` database; the DSN then names only the user and the
database:

```jsonc
"database": {
  "driver": "postgres",
  "dsn": "user=hub-sa@my-project.iam dbname=bdrive sslmode=disable",
  "cloudsql": {
    "instance": "my-project:us-central1:my-instance", // instance connection name
    "iam_authn": true,                                // log in as the hub's Google identity
    "ip_type": "public"                               // public (default) | private | psc
  }
}
```

- Every Postgres connection the hub opens goes through the connector, which
  handles TLS itself, so the DSN's `sslmode` and host are ignored.
- With `iam_authn` the hub logs in with its Google credentials (on Cloud Run,
  the service account), so the DSN has no password. The user is the IAM
  database user: a service account's email without `.gserviceaccount.com`.
  The project needs the Cloud SQL Admin API (`sqladmin.googleapis.com`)
  enabled, the instance the `cloudsql.iam_authentication` flag on, and that
  IAM user created on it (`gcloud sql users create … --type=cloud_iam_service_account`).
  The IAM user needs privileges on the hub's tables, and ownership of them
  for the migrations a new version may run. The service account needs
  `roles/cloudsql.client` and `roles/cloudsql.instanceUser`.
- Without `iam_authn` the connector still does the dialing, and the DSN
  carries a password as usual.
- Leaving the block out keeps the plain DSN connection exactly as before.

## Choosing

`file` and `sqlite` are single-writer — run one hub instance. Postgres is
transactional and can back more than one.

Both SQL drivers are pure Go, so the binary stays a CGO-free static build.

:::caution
Switching backends does not migrate existing data. Pick one when you set the hub
up.
:::
