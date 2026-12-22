// Hand-written TypeScript shapes for the Go API responses. Derived from the
// handler structs in internal/webapp — keep in sync when handlers change.
// The API is deliberately storage-blind: nothing here ever names a bucket,
// remote URL, or credential, and heat responses carry no actor identities.

import type { SecretFinding } from "../lib/secrets";

// GET /api/config (handleConfig, server.go)
export interface ServerConfig {
  mode: "volume" | "hub";
  volume: string;
  brand: string;
  upload: { enabled: boolean };
  auth: {
    enabled: boolean;
    cli_login?: string;
    allow_signup?: boolean;
    admin?: boolean;
  };
  reads: { enabled: boolean };
  // The BearDrive Desktop sidecar (`bdrive desktop`): a loopback server over
  // this machine's own mounts. Projects report perm "read" (the volume store
  // is never written through the viewer; the editor saves into the working
  // folder through the sidecar's own route), but hub-backed surfaces — heat,
  // share links — are proxied to the hub, which enforces the real
  // permission, so desktop-aware gates key off this instead of perm.
  desktop?: boolean;
  // Desktop only: the sidecar offers Keep on this Mac / Free up space on the
  // file page (cmd/bdrive/desktop_keep.go). A hub never does.
  keepFree?: boolean;
  // Desktop only: this machine's device name, the <who> its sync engine
  // writes into conflict copies (lib/conflict.ts conflictCopyLine).
  device_name?: string;
  // Starting structures a new project can be created from (internal/templates,
  // go:embed'ed into the server). Served rather than hardcoded here so a hub
  // shipping another one needs no frontend change.
  templates?: StartTemplate[];
  me?: { email: string; name: string };
  // Hub only: this account's BearDrive Mac app has signed in (devices.go
  // HasApp), so "Always open in the app" may try beardrive:// links.
  desktopApp?: boolean;
  // Managed deployments only: where billing lives + the user's current plan.
  billing?: { plan: string; url: string };
  // The hub serves an MCP endpoint (agents can connect to it). Absent means
  // the feature is off, not merely unconfigured — so the account menu hides
  // connection management entirely rather than offering an empty page.
  mcp?: boolean;
  // Review comments are available (hub mode; never the desktop sidecar or a
  // plain-folder viewer, which have nowhere to keep them).
  comments?: boolean;
  // Managed deployments only: PostHog project key + ingestion host. Absent
  // on a self-hosted hub, and absence is what keeps analytics.ts inert.
  analytics?: { key: string; host: string };
}

// GET <config.billing.url> with Accept: application/json (managed hubs).
// The SPA's /billing view renders this; the money actions stay server-side
// (checkout_url/portal_url are plain form-POST targets that leave the SPA).
export interface BillingInfo {
  org: string;
  role: string;
  owner: boolean;
  plan: { id: string; name: string; status?: string };
  usage: { used: string; cap: string; pct: number };
  seats: { used: number; cap: number };
  plans: { id: string; name: string; price: string; blurb: string; current: boolean }[];
  has_customer: boolean;
  checkout_url: string;
  portal_url: string;
}

// One entry of /api/config's `templates` (templates.Template).
export interface StartTemplate {
  name: string; // the API/flag value, e.g. "docs"
  title: string; // menu label, e.g. "Docs + decision records"
  blurb: string; // the one-line shape, e.g. "docs/, decisions/"
}

// Per-project permission levels (perms.go). Ordered: each includes the ones
// before it.
export type PermLevel = "none" | "read" | "write" | "admin";
const PERM_RANK: Record<string, number> = { read: 1, write: 2, admin: 3 };
// Mirrors atLeast() on the server. The UI uses it to hide affordances; the
// server still enforces every one of them.
export function atLeast(have: string | undefined, want: PermLevel): boolean {
  return (PERM_RANK[have || ""] || 0) >= (PERM_RANK[want] || 0);
}

// GET /api/projects (handleProjectList, server.go)
export interface Project {
  id: string;
  name: string;
  org?: string;
  created?: string;
  description?: string;
  /** lucide icon name (kebab-case); unknown or absent → the folder placeholder */
  icon?: string;
  creator?: string;
  /** the starting structure it was created from ("" / absent for an empty project) */
  template?: string;
  /** whether the hub indexes its JSON and Markdown frontmatter for data queries */
  data?: boolean;
  /** Mac app only: the mount syncs through a hub other than the signed-in one */
  other_hub?: boolean;
  // The signed-in account's effective level on this project, resolved
  // server-side. A project you cannot read never appears in the list at all,
  // so this is always read or better here.
  perm?: PermLevel;
}

// GET /api/p/{id}/permissions (handleProjectPerms, perms.go)
export interface ProjectPerms {
  default: PermLevel; // what org members get without a grant
  me: PermLevel; // the caller's own effective level
  creator?: string;
  grants: Array<{ email: string; level: PermLevel }>;
}

// GET /api/p/{id}/folders (handleProjectFolders, folders.go). A rule narrows
// the project levels above over one subtree. The list is already filtered to
// what the caller may know about: a rule that hides a folder from you is not
// in your copy at all, so its existence stays hidden.
export interface FolderRule {
  prefix: string; // slash-terminated, e.g. "designs/"
  default: PermLevel | ""; // "" = inherit the project default
  grants: Array<{ email: string; level: PermLevel }>;
  me: PermLevel; // the caller's own effective level on this folder
}

export interface ProjectFolders {
  folders: FolderRule[];
  scope: string;
}

export interface ProjectList {
  projects: Project[];
}

// POST /api/projects (handleProjectCreate) — create-or-join by name.
export interface ProjectCreated {
  project: Project;
  created: boolean;
}

// GET /api/orgs (handleOrgList, orgs.go)
export interface OrgMember {
  email: string;
  role: string; // "owner" | "member"
}

export interface Org {
  id: string;
  name: string;
  role: string; // the signed-in account's role in this org
  members: OrgMember[];
  created?: string;
  // Where this org is administered: the hub's own page on a self-hosted
  // install, an external directory's page on a managed one. Follow it; do
  // not branch on it.
  manage_url: string;
}

export interface OrgList {
  orgs: Org[];
}

// POST /api/invites/{token} (handleInviteAccept, orgs.go)
export interface InviteAccepted {
  ok: boolean;
  org: { id: string; name: string };
}

// GET /api/admin/pending (handleAdminPending, admin.go)
export interface PendingList {
  pending: Array<{ id: string; email: string; name: string }>;
}

// GET .../dir (handleDir → DirPage, browse.go / opstore_browse.go)
export interface DirListDir {
  name: string;
  path: string;
  item_count: number;
  time?: string;
}

export interface DirListFile {
  name: string;
  path: string;
  size?: number;
  time?: string;
  user?: string;
  user_name?: string;
  author?: string;
  device?: string;
  // Symlink target, verbatim. Present only on symlink entries; the viewer
  // shows it and never follows it.
  link?: string;
  conflict_count?: number;
}

export interface DirPage {
  prefix: string;
  dir_count: number;
  file_count: number;
  system_count?: number;
  has_system: boolean;
  dirs: DirListDir[];
  files: DirListFile[];
  has_more: boolean;
  next_cursor?: string;
}

// GET .../resolve?stat=1 (handleResolveStat, browse.go / opstore_browse.go)
export interface ResolveTwin {
  path: string;
  kind: "file" | "dir";
}

export interface ResolveStatResult {
  kind: "file" | "dir" | "symlink" | "nfc_redirect" | "nfc_ambiguous" | "moved" | "missing";
  entry?: DirListFile | DirListDir;
  canonical_path?: string;
  target_kind?: "file" | "dir";
  nfc_twins?: ResolveTwin[];
  case_twins?: ResolveTwin[];
  moved_to?: string;
  moved_kind?: "file" | "folder";
  link_in_project?: boolean;
  conflict_copies?: string[];
  original_exists?: boolean;
  ancestors?: DirPage[];
  ancestor_entries?: DirListDir[];
}

// GET .../search (handleSearch, browse.go / opstore_browse.go)
export type SearchRange = readonly [start: number, end: number];

export interface SearchDirHit {
  name: string;
  path: string;
  score: number;
  ranges: SearchRange[];
  typo?: boolean;
}

export interface SearchFileHit {
  name: string;
  path: string;
  score: number;
  ranges: SearchRange[];
  typo?: boolean;
  size?: number;
  time?: string;
  user?: string;
  author?: string;
  device?: string;
  link?: string;
}

export interface SearchResult {
  query: string;
  dirs: SearchDirHit[];
  files: SearchFileHit[];
  dir_count: number;
  file_count: number;
}

// GET .../summary (handleSummary, browse.go / opstore_browse.go)
export interface SummaryConflict {
  path: string;
  original: string;
  device: string;
  time?: string;
  size?: number;
  original_live?: boolean;
}

export interface SummaryFile {
  live: boolean;
  dir?: boolean;
  user?: string;
  user_name?: string;
  author?: string;
  time?: string;
  size?: number;
}

export interface SummaryResult {
  file_count: number;
  latest_time?: string;
  conflicts: SummaryConflict[];
  files: Record<string, SummaryFile>;
  fresh_dirs?: Record<string, number>;
  fresh_truncated?: boolean;
}

// GET /api/p/{project}/insights (handleInsights, browse.go / opstore_browse.go)
export interface InsightsStaleItem {
  path: string;
  reads: number;
  human: number;
  agent: number;
  share: number;
  days: number;
  time?: string;
  user?: string;
  user_name?: string;
  author?: string;
}

export interface InsightsFolderReads {
  name: string;
  reads: number;
  fresh: "fresh" | "aging" | "stale";
}

export interface InsightsAgeRange {
  min: number;
  max: number;
}

export interface InsightsFilePoint {
  path: string;
  name?: string;
  human: number;
  agent: number;
  share: number;
  total: number;
  days: number;
  time?: string;
  size?: number;
  user?: string;
  user_name?: string;
  author?: string;
  editor?: string;
}

export interface InsightsOrphanPoint {
  path: string;
  human: number;
  agent: number;
  share: number;
  total: number;
}

export interface InsightsTreemapFolder {
  key: string;
  label: string;
  file_count: number;
  reads: number;
  human: number;
  agent: number;
  share: number;
  value: number;
  days: number;
  danger: boolean;
  stale_count: number;
  all_days?: number;
}

export interface InsightsResponse {
  scope: string;
  days: number;
  stale_hot: InsightsStaleItem[];
  reads_by_folder: InsightsFolderReads[];
  scope_is_dir?: boolean;
  total_files?: number;
  age_range?: InsightsAgeRange;
  read_files?: InsightsFilePoint[];
  orphans?: InsightsOrphanPoint[];
  treemap_folders?: InsightsTreemapFolder[];
  drill_files?: InsightsFilePoint[];
  drill_truncated?: boolean;
}

// One path's current state carried by a complete, small SSE change frame.
export interface ChangeFileDelta {
  path: string;
  op: "put" | "delete";
  sha?: string;
  seq?: number;
  size?: number;
  time?: string;
  user?: string;
  user_name?: string;
  author?: string;
  device?: string;
  link?: string;
}

// One key/value row of a document's YAML frontmatter, in author order.
// `value` is plain text, never markup — the panel renders it as a text node,
// so escaping is React's job and not a rule anyone has to remember. `code`
// marks the nested values that read as compact YAML.
export interface FrontmatterPair {
  key: string;
  value: string;
  code?: boolean;
}

// GET .../render (handleRender, server.go)
export interface RenderDoc {
  path: string;
  html: string;
  // Content hash of the markdown source the server rendered.
  sha?: string;
  // Absent when the document has none: no field, no panel.
  frontmatter?: FrontmatterPair[];
  size: number;
  time?: string;
  user?: string;
  user_name?: string;
  author?: string;
  device?: string;
  // The share gate's credential scan, run on the render path too (BEA-147).
  // Omitted by the server when the file is clean, so a truthiness test is
  // the whole check. Rule ids and line numbers only — never the matched text.
  findings?: SecretFinding[];
  // Permission-filtered wikilink target -> resolved project path map.
  wikilinks?: Record<string, string>;
}

// GET .../heat (handleHeat, reads.go) — counts only, never who.
export interface HeatEntry {
  human?: number;
  agent?: number;
  share?: number;
  readers?: number;
  last_read?: string;
}
export type HeatMap = Record<string, HeatEntry>;

// GET .../history (HistoryEntry, history.go)
export interface DeviceInfo {
  id?: string;
  name?: string;
  os?: string;
  hub?: boolean; // the hub's own device (browser/MCP writes): its name names no one
}
export interface HistoryEntry {
  time: string;
  kind: string; // add | edit | delete (older servers: raw "put")
  path: string;
  size?: number;
  blob?: string;
  // The content the path last had before this change (what a delete removed,
  // what an edit replaced); absent when there was none, or from an older hub.
  prev?: string;
  user?: string;
  user_name?: string;
  author?: string;
  device: DeviceInfo;
  note?: string;
  // The agent session this change was committed during (hook-set, and unlike
  // the note not settable by hand). It groups a run card and is the key the
  // card's reads are fetched with.
  session?: string;
  // With device.id, names one op uniquely; time is only to the second.
  seq?: number;
  live?: boolean;
}

// POST .../shares (handleShareCreate, shares.go)
export interface ShareCreated {
  token: string;
  url: string;
}

// GET /api/orgs/{org}/invites (handleInviteList, orgs.go)
export interface OrgInviteInfo {
  token: string;
  url: string;
  creator?: string;
  created?: string;
  expires: string;
  uses: number;
}

// One live public link. Both listings return the same shape (shareJSON,
// shares.go): GET /api/p/{project}/shares for one project, and
// GET /api/orgs/{org}/shares for the org-wide audit, which alone adds
// project_name.
export interface ShareInfo {
  token: string;
  url: string;
  path: string;
  project: string;
  project_name?: string;
  creator?: string;
  created?: string;
  expires?: string;
  /* Share-link receipts (shareJSON, shares.go). Both keys are ABSENT — not
     zero — when the hub has read telemetry off, which is why opens must be
     tested with `=== undefined` and never with a falsy check: 0 is a real,
     meaningful value ("minted, never opened"). Counted per FILE, not per
     link, because heat is keyed by path. */
  opens?: number;
  last_opened?: string;
}

// GET/POST /api/admin/policy (handleAdminPolicy, admin.go)
export interface AdminPolicy {
  require_verification: boolean;
  require_approval: boolean;
  allow_signup: boolean;
  allowed_domains?: string[]; // read-only (server config)
  admins?: string[]; // read-only (server config)
  mailer: boolean;
}

// POST .../upload/init (handleUploadInit, upload.go)
export interface UploadPlan {
  mode: "direct" | "server";
  exists?: boolean;
  url?: string;
  method?: string;
  headers?: Record<string, string>;
}

// POST .../undo-run (handleUndoRun, undorun.go). The same shape answers a
// `preview: true` call and the real one, so the dialog and the result read
// from one type — and the plan the dialog showed is recomputed server-side
// before anything is written.
export interface UndoPlan {
  ok: boolean;
  undone: { path: string; action: "restore" | "remove" }[];
  skipped: string[]; // already at their pre-run content: nothing to write
  changed_after: string[]; // someone landed a change on this path after the run
  refused: string[]; // a path the hub's own upload door would refuse
}

// One agent's standing permission to act as you over a chosen set of projects
// (GET /api/mcp/grants). The server never sends the tokens themselves, only
// which client holds them and what it may touch.
export interface McpGrant {
  id: string;
  client_name?: string;
  projects: string[];
  level?: "read"; // absent = full access (capped by your own level)
  created: string;
  last_used?: string;
}

// GET /api/p/<id>/comments (handleCommentList, comments.go)
export interface CommentAnchor {
  quote?: string;
  prefix?: string;
  suffix?: string;
  line?: number;
  element?: string;
}

export interface CommentMessage {
  id: string;
  author?: string;
  name?: string;
  body: string;
  time: string;
}

export interface CommentThread {
  id: string;
  // Where the file is now: a thread follows its file across renames.
  path: string;
  anchor: CommentAnchor;
  sha?: string;
  author?: string;
  name?: string;
  created: string;
  updated: string;
  messages: CommentMessage[];
  resolved: boolean;
  resolved_by?: string;
  resolved_name?: string;
  resolved_at?: string;
  // The file changed since the comment was left / no longer exists.
  outdated?: boolean;
  missing?: boolean;
  file_user?: string;
}
