import { useMemo, useState, type ReactNode } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { getJSON, postJSON } from "../api/http";
import type {
  CommentThread,
  DirPage,
  FolderRule,
  HeatMap,
  HistoryEntry,
  InsightsResponse,
  Project,
  SummaryFile,
  SummaryResult,
} from "../api/types";
import { linkProps } from "../nav";
import { urlForPath, urlForView } from "../router";
import { agentName, isAgent } from "../lib/activity";
import { ACTIVITY_CAP, agoText, useSinceHistory } from "../hooks/useSidebar";
import { useVisitBaseline } from "../lib/visits";
import { useRecents, liveRecents } from "../lib/recents";
import { agoLabel } from "../lib/heat";
import { groupRuns, runFileCount } from "../lib/runs";
import {
  ACTIVE_MS,
  conflictDeviceName,
  devicesFrom,
  greeting,
  mergeEntries,
  sinceSummary,
  type Attention,
} from "../lib/home";
import { agentPrompt } from "../lib/prompt";
import { dismissInvite, inviteDismissed, inviteLink, orgOf, shouldPromptInvite, teammateCanSee } from "../lib/invite";
import { useHubOrigin, useOrgs, usePermissions } from "../hooks/useHub";
import { agentSetups, type AgentClient } from "../lib/connectAgent";
import { track } from "../analytics";
import { toast } from "../toast";
import { copyText } from "../util";
import { ConnectGuide, GuideCode } from "./ConnectGuide";
import { FolderListing } from "./FolderListing";
import { Icon } from "./shell";
import { Button } from "@/components/ui/button";

/* ---- project Home ----
   "What changed and what needs me?" — derived from SQL-backed endpoints:
   one page of history (summary, feed, devices), /summary (file count,
   conflicts, recent liveness), /dir (root folder listing), /insights?mode=home
   (stale files, where reads go), and the open-comments list shared with the
   sidebar's pin badges. An empty project shows the connect guide instead. */

const PAGE = 200;
const base = (pid: string) => "/api/p/" + pid + "/";
const dirOf = (p: string) => (p.includes("/") ? p.slice(0, p.lastIndexOf("/") + 1) : "");
const nameOf = (p: string) => p.slice(p.lastIndexOf("/") + 1);

type Actor = "" | "agent" | "human";

export function Home(props: {
  project: Project;
  summary: SummaryResult | undefined;
  livenessFiles?: Record<string, SummaryFile>;
  rootDir: DirPage | undefined;
  homeInsights: InsightsResponse | undefined;
  heatMap: HeatMap | null;
  folders: FolderRule[];
  me?: { email: string; name: string };
  comments: boolean;
  mcp?: boolean; // the hub serves /mcp, so "Connect an agent" has somewhere to point
  existing?: boolean;
  onOpen: (path: string) => void;
  onFullHistory: (path: string) => void;
  onLoadMoreRoot?: () => void;
  loadingMoreRoot?: boolean;
  onRendered?: () => void;
}) {
  const { project, summary: projectSummary, rootDir, homeInsights, heatMap, me } = props;
  const pid = project.id;
  const apiBase = base(pid);
  const hubOrigin = useHubOrigin(pid);
  const since = useVisitBaseline(pid);
  const recents = useRecents(pid);
  const [actor, setActor] = useState<Actor>("");
  // Disabled on purpose: HubApp owns the ["orgs"] fetch, and a disabled
  // observer reads its cache without ever sending /api/orgs itself.
  const { data: orgs } = useOrgs(false);
  const org = orgOf(orgs, project.org, project.other_hub);
  const [dismissed, setDismissed] = useState(() => inviteDismissed(pid));
  const loaded = projectSummary !== undefined;
  const hasFiles = (projectSummary?.file_count ?? 0) > 0;
  const solo = shouldPromptInvite(org, hasFiles, dismissed);
  // Fetched only for the solo owner who would see the card.
  const perms = usePermissions(solo ? pid : undefined);
  const inviteOrg = solo && teammateCanSee(perms.data?.default) ? org : null;

  /* Two history pages. The sidebar's since-last-visit page is shared (same
     key, one request) and is the one the change stream refreshes, so a
     peer's write stays a one-or-two-request event (netbudget.spec.ts). The
     wider page for the feed and devices is not refreshed by writes; every
     write lands after the baseline, so merging the two keeps the feed live. */
  const recent = useSinceHistory(pid);
  const hist = useQuery({
    queryKey: ["homeHistory", apiBase],
    queryFn: () => getJSON<{ entries: HistoryEntry[] }>(apiBase + "history?n=" + PAGE),
    enabled: loaded && hasFiles,
    retry: false,
    staleTime: 60_000,
  });
  // Same key and request as the sidebar's pin badges, so it is one fetch.
  const comments = useQuery({
    queryKey: ["comments", apiBase, "open"],
    queryFn: () => getJSON<{ comments: CommentThread[] }>(apiBase + "comments?status=open"),
    enabled: props.comments && loaded && hasFiles,
    retry: false,
  });

  const fresh = useMemo(() => recent.data?.entries || [], [recent.data]);
  const entries = useMemo(() => mergeEntries(fresh, hist.data?.entries || []), [fresh, hist.data]);
  const summary = useMemo(() => sinceSummary(fresh, fresh.length >= ACTIVITY_CAP), [fresh]);
  const devices = useMemo(() => devicesFrom(entries, me?.email), [entries, me?.email]);
  const jump = useMemo(
    () => liveRecents(recents, props.livenessFiles ?? projectSummary?.files).slice(0, 4),
    [recents, props.livenessFiles, projectSummary],
  );

  const attention = useMemo(() => {
    const out: Attention[] = (projectSummary?.conflicts ?? []).map((c) => ({
      kind: "conflict",
      path: c.path,
      original: c.original,
      device: conflictDeviceName(c.device, entries),
    }));
    const per = new Map<string, number>();
    for (const t of comments.data?.comments || []) {
      const involved =
        !!me &&
        (t.file_user === me.email || t.author === me.email || t.messages.some((m) => m.author === me.email));
      if (!involved) continue;
      per.set(t.path, (per.get(t.path) || 0) + 1);
    }
    for (const [path, count] of per) out.push({ kind: "comments", path, count });
    for (const s of homeInsights?.stale_hot ?? []) {
      out.push({ kind: "stale", path: s.path, reads: s.reads, days: s.days });
    }
    return out;
  }, [projectSummary, comments.data, homeInsights, me, entries]);

  const reads = useMemo(() => homeInsights?.reads_by_folder ?? [], [homeInsights]);
  const feed = useMemo(() => {
    const list = actor ? entries.filter((e) => (actor === "agent") === isAgent(e)) : entries;
    return { list, items: groupRuns(list).slice(0, 6) };
  }, [entries, actor]);

  if (!loaded) return <div className="empty">Loading…</div>;
  if (!hasFiles) {
    return (
      <div className="home home-empty">
        <ConnectGuide project={project} existing={props.existing} />
        {props.mcp && <ConnectAgent placement="empty" />}
      </div>
    );
  }

  const href = (p: string) => urlForPath(p, pid);
  const activityHref = urlForView("history", pid, "", actor ? { actor } : undefined);

  return (
    <div className="home">
      <header className="home-head">
        <h1 className="home-greet">{greeting(me?.name)}</h1>
        <p className="home-since">
          {recent.data
            ? summary.changes === 0
              ? `Nothing changed since your last visit ${agoText(since)}.`
              : `Since your last visit ${agoText(since)} — ${summary.changes}${summary.capped ? "+" : ""} ` +
                `change${summary.changes === 1 ? "" : "s"} across ${summary.files} file${summary.files === 1 ? "" : "s"}` +
                (summary.agent ? `, ${summary.agent} of them by agents.` : ".")
            : project.description || ""}
        </p>
      </header>

      {jump.length > 0 && (
        <section className="home-sec home-jump" aria-label="Jump back in">
          <h2 className="home-eyebrow">Jump back in</h2>
          <div className="home-cards">
            {jump.map((r) => (
              <a key={r.path} className="home-card" {...linkProps(href(r.path))}>
                <span className="hc-name">
                  <Icon name="doc" />
                  {nameOf(r.path)}
                </span>
                <span className="hc-dir">{dirOf(r.path) || "/"}</span>
                <span className="hc-when">Viewed {agoText(r.at)}</span>
              </a>
            ))}
          </div>
        </section>
      )}

      <div className="home-grid">
        <div className="home-main">
          <section className="home-sec home-attn" aria-label="Needs your attention">
            <h2 className="home-h">
              Needs your attention
              {attention.length > 0 && <span className="home-count">{attention.length}</span>}
            </h2>
            {attention.length === 0 ? (
              <p className="home-none">Nothing needs you right now.</p>
            ) : (
              <ul className="home-list">
                {attention.map((a) => (
                  <AttentionRow key={a.kind + a.path} a={a} href={href} />
                ))}
              </ul>
            )}
          </section>

          <section className="home-sec home-activity" aria-label="Recent activity">
            <div className="home-row">
              <h2 className="home-h">Recent activity</h2>
              <a className="home-more" {...linkProps(activityHref)}>
                View all activity →
              </a>
            </div>
            <div className="hf-seg" role="group" aria-label="Who made the change">
              {(
                [
                  ["", "Everyone"],
                  ["agent", "Agents"],
                  ["human", "People"],
                ] as const
              ).map(([v, label]) => (
                <button key={v} aria-pressed={actor === v} onClick={() => setActor(v)}>
                  {label}
                </button>
              ))}
            </div>
            {hist.isError ? (
              <p className="home-none">Activity is unavailable right now.</p>
            ) : !hist.data ? (
              <p className="home-none">Loading…</p>
            ) : feed.items.length === 0 ? (
              <p className="home-none">No changes yet.</p>
            ) : (
              <ul className="home-feed">
                {feed.items.map((it) => {
                  const e = feed.list[it.i];
                  const run = it.run;
                  const agent = isAgent(e);
                  const who = agent ? agentName(e.note) : e.user_name || e.author || "Someone";
                  const what = run
                    ? `${e.kind === "delete" ? "changed" : "updated"} ${runFileCount(run)} files`
                    : e.kind === "add"
                      ? "created"
                      : e.kind === "delete"
                        ? "deleted"
                        : "edited";
                  return (
                    <li key={it.i} className="home-fe">
                      <span className={"fe-avatar " + (agent ? "agent" : "human")} aria-hidden="true">
                        <Icon name={agent ? "sparkle" : "users"} />
                      </span>
                      <div className="fe-body">
                        <div>
                          <b className="fe-who">{who}</b> <span className="fe-what">{what}</span>
                        </div>
                        {run ? (
                          <span className="fe-path">{dirOf(e.path) || nameOf(e.path)}</span>
                        ) : e.kind === "delete" ? (
                          <span className="fe-path del">{e.path}</span>
                        ) : (
                          <a className="fe-path" {...linkProps(href(e.path))}>
                            {e.path}
                          </a>
                        )}
                        {e.device?.name && <span className="fe-dev">{e.device.name}</span>}
                      </div>
                      <span className="fe-when">{agoText(Date.parse(e.time))}</span>
                    </li>
                  );
                })}
              </ul>
            )}
          </section>
        </div>

        <aside className="home-side">
          {inviteOrg && (
            <InviteCard
              orgId={inviteOrg.id}
              pid={pid}
              onDismiss={() => {
                dismissInvite(pid);
                setDismissed(true);
              }}
            />
          )}

          <section className="home-sec home-devices" aria-label="Devices">
            <h2 className="home-h">Devices</h2>
            {devices.length === 0 ? (
              <p className="home-none">No device has synced a change recently.</p>
            ) : (
              <ul className="home-devlist">
                {devices.slice(0, 5).map((d) => {
                  const active = Date.now() - d.last < ACTIVE_MS;
                  return (
                    <li key={d.id}>
                      <span className={"dev-dot" + (active ? " on" : "")} aria-hidden="true" />
                      <div className="dev-text">
                        <span className="dev-name">{d.name}</span>
                        <span className="dev-sub">
                          {active ? "Active now" : "Last change " + agoText(d.last)}
                          {d.you ? " · you" : ""}
                        </span>
                      </div>
                      {d.agent && <span className="dev-agent">{d.agent}</span>}
                    </li>
                  );
                })}
                {devices.length > 5 && <li className="home-none">+ {devices.length - 5} more devices</li>}
              </ul>
            )}
          </section>

          <section className="home-sec home-connect" aria-label="Connect another device">
            <h2 className="home-h">
              <Icon name="terminal" />
              Connect another device
            </h2>
            <p className="gd-desc">Paste this into your coding agent in the folder you want synced.</p>
            <GuideCode code={agentPrompt(hubOrigin, { project })} />
            <a className="home-more" {...linkProps(urlForView("install", pid))}>
              Full setup guide →
            </a>
          </section>

          {props.mcp && <ConnectAgent placement="home" />}

          {reads.length > 0 && (
            <section className="home-sec home-reads" aria-label="Where reads go">
              <div className="home-row">
                <h2 className="home-h">Where reads go</h2>
                <a className="home-more" {...linkProps(urlForView("dashboard", pid))}>
                  Insights →
                </a>
              </div>
              <ul className="home-bars">
                {reads.slice(0, 6).map((r) => (
                  <li key={r.name} className={"fresh-" + r.fresh}>
                    <a className="hb-label" {...linkProps(href(r.name))}>
                      <span>{r.name}</span>
                      <span className="hb-n">{r.reads}</span>
                    </a>
                    <span className="hb-track">
                      <span className="hb-fill" style={{ width: (100 * r.reads) / reads[0].reads + "%" }} />
                    </span>
                  </li>
                ))}
              </ul>
              <div className="home-legend">
                <span className="fresh-fresh">fresh</span>
                <span className="fresh-aging">aging</span>
                <span className="fresh-stale">stale</span>
              </div>
            </section>
          )}
        </aside>
      </div>

      {rootDir && (
        <section className="home-sec home-files" aria-label="Browse files" id="home-files">
          {/* No folder feed under it: Recent activity above is that feed. */}
          <FolderListing
            title={project.name}
            path=""
            dirPage={rootDir}
            heatMap={heatMap}
            folders={props.folders}
            hub={false}
            apiBase={apiBase}
            onOpen={props.onOpen}
            onFullHistory={props.onFullHistory}
            onLoadMore={props.onLoadMoreRoot}
            loadingMore={props.loadingMoreRoot}
            onRendered={props.onRendered}
          />
        </section>
      )}
    </div>
  );
}

/* "Invite a teammate", shown to a solo org owner once the project has files.
   The sample row is what a teammate's edit will look like in Recent activity
   (same markup as the feed), so the value is visible before anyone joins. */
function InviteCard({ orgId, pid, onDismiss }: { orgId: string; pid: string; onDismiss: () => void }) {
  const qc = useQueryClient();
  const [link, setLink] = useState<{ url: string; expires: string } | null>(null);
  const [busy, setBusy] = useState(false);
  const create = async () => {
    setBusy(true);
    try {
      const out = await postJSON<{ url: string; expires: string }>(`/api/orgs/${orgId}/invites`);
      const url = inviteLink(out.url, pid);
      setLink({ url, expires: out.expires });
      // Organization settings lists (and revokes) live links; keep it current.
      qc.invalidateQueries({ queryKey: ["invites", orgId] });
      const ok = await copyText(url);
      toast(ok ? "Invite link copied to clipboard." : "Invite link created. Copy it from the card.");
    } catch (e) {
      toast((e as Error).message, true);
    } finally {
      setBusy(false);
    }
  };
  return (
    <section className="home-sec home-invite" aria-label="Invite a teammate">
      <div className="home-row">
        <h2 className="home-h">
          <Icon name="users" />
          Invite a teammate
        </h2>
        <button type="button" className="hi-close" aria-label="Dismiss invite prompt" title="Dismiss" onClick={onDismiss}>
          ×
        </button>
      </div>
      <p className="hi-desc">Your files are synced. Send a teammate a join link and their edits show up here:</p>
      <ul className="home-feed hi-sample" aria-label="Example of a teammate's edit">
        <li className="home-fe">
          <span className="fe-avatar human" aria-hidden="true">
            <Icon name="users" />
          </span>
          <div className="fe-body">
            <div>
              <b className="fe-who">Your teammate</b> <span className="fe-what">edited</span>
            </div>
            <span className="fe-path">README.md</span>
            <span className="fe-dev">their laptop</span>
          </div>
          <span className="fe-when">example</span>
        </li>
      </ul>
      {link ? (
        <GuideCode code={link.url} />
      ) : (
        <Button variant="primary" disabled={busy} onClick={create}>
          {busy ? "Creating…" : "Create join link"}
        </Button>
      )}
      <p className="hi-note">
        Anyone with the link joins your organization and can open every project in it, not only this one.
        {link?.expires && ` It works until ${new Date(link.expires).toLocaleDateString()}; revoke it in Organization settings.`}
      </p>
    </section>
  );
}

/* "Connect an agent": the hub's /mcp door for AI apps with no synced folder.
   One snippet per client; the client's first connection opens the hub's
   existing OAuth consent screen. */
function ConnectAgent({ placement }: { placement: "home" | "empty" }) {
  const setups = agentSetups(window.location.origin);
  const [client, setClient] = useState<AgentClient>("claude");
  const s = setups.find((x) => x.client === client)!;
  const local = window.location.protocol !== "https:";
  return (
    <section className="home-sec home-connect home-agent" aria-labelledby="home-agent-h">
      <h2 className="home-h" id="home-agent-h">
        <Icon name="sparkle" />
        Connect an agent
      </h2>
      <p className="gd-desc">Give an AI app this project over MCP, no install or synced folder needed.</p>
      <div className="hf-seg" role="group" aria-label="Agent app">
        {setups.map((x) => (
          <button key={x.client} type="button" aria-pressed={client === x.client} onClick={() => setClient(x.client)}>
            {x.label}
          </button>
        ))}
      </div>
      <p className="gd-desc">{s.hint}</p>
      <GuideCode key={s.client} code={s.code} onCopy={() => track("connect_agent_copied", { client: s.client, placement })} />
      <p className="ha-note">
        The first connection opens this hub in your browser to approve it and pick projects.
        {s.hosted && local && " This hub is not served over https, so this app cannot reach it."}
      </p>
    </section>
  );
}

function AttentionRow({ a, href }: { a: Attention; href: (p: string) => string }) {
  let icon: string, title: ReactNode, sub: string, action: string, cls: string;
  if (a.kind === "conflict") {
    icon = "alert";
    cls = "conflict";
    title = (
      <>
        Sync conflict on <b>{a.original}</b>
      </>
    );
    sub = `A diverged copy from ${a.device || "another device"} was kept beside it`;
    action = "Resolve";
  } else if (a.kind === "comments") {
    icon = "comment";
    cls = "comments";
    title = (
      <>
        {a.count} open comment{a.count === 1 ? "" : "s"} on <b>{nameOf(a.path)}</b>
      </>
    );
    sub = a.path;
    action = "Reply";
  } else {
    icon = "clock";
    cls = "stale";
    title = (
      <>
        <b>{nameOf(a.path)}</b> is read a lot but going stale
      </>
    );
    sub = `${a.reads} reads in 30d · last changed ${agoLabel(a.days)}`;
    action = "Review";
  }
  return (
    <li className={"home-attn-row " + cls}>
      <span className="ha-icon" aria-hidden="true">
        <Icon name={icon} />
      </span>
      <div className="ha-text">
        <span className="ha-title">{title}</span>
        <span className="ha-sub">{sub}</span>
      </div>
      <a className={a.kind === "conflict" ? "pbtn" : "btn"} {...linkProps(href(a.path))}>
        {action}
      </a>
    </li>
  );
}
