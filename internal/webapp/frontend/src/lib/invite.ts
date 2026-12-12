import type { Org, PermLevel } from "../api/types";

// Pick 1 of the 2026-12 GTM plan: once a project has synced its first files,
// a solo owner sees "Invite a teammate" on Home. It reuses the org invite
// (POST /api/orgs/{org}/invites → /join/<token>), so `invite_created` and
// `invite_accepted` in api/http.ts already measure it. Only an owner can mint
// an invite, and an org that already has a second member has done the thing
// this prompt asks for, so neither sees it.

export function shouldPromptInvite(
  org: Org | null | undefined,
  hasFiles: boolean,
  dismissed: boolean,
): org is Org {
  return !!org && hasFiles && !dismissed && org.role === "owner" && (org.members?.length ?? 0) <= 1;
}

// A new org member gets the project's default level. On an invite-only
// project (default "none") they would not see it, so the prompt's promise
// ("their edits show up here") would be false. Unknown yet = do not show.
export function teammateCanSee(defaultLevel: PermLevel | undefined): boolean {
  return !!defaultLevel && defaultLevel !== "none";
}

// "?p=" tells HubApp's /join route which project the invite was sent about,
// so the teammate lands on that project's install page.
export function inviteLink(url: string, pid: string): string {
  const u = new URL(url);
  u.searchParams.set("p", pid);
  return u.toString();
}

// Dismissal is one person's preference in one browser, like the visit marker
// in visits.ts. Storage can throw (private modes); that reads as "not dismissed".
const KEY = (pid: string) => "bdrive.inviteDismissed." + pid;

export function inviteDismissed(pid: string): boolean {
  try {
    return localStorage.getItem(KEY(pid)) === "1";
  } catch {
    return false;
  }
}

export function dismissInvite(pid: string) {
  try {
    localStorage.setItem(KEY(pid), "1");
  } catch {
    /* ignore */
  }
}
