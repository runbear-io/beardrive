import { encodePath } from "../router.ts";

// "Open in BearDrive": the hub URL /<project-id>/<path> with the scheme and
// host swapped for beardrive://, which the Mac app maps to the same view
// (cmd/bdrive/desktop_link.go). The "Always open in the app" choice is per
// account per browser (localStorage, like the theme): it only matters on a
// machine that has the app, and the hub keeps no per-user preferences.

export function appLink(project: string, path: string): string {
  return "beardrive://" + project + "/" + encodePath(path);
}

const KEY = (email: string) => "bdrive.openInApp." + email;
// The one try per tab: a tab that already tried (and stayed, because nothing
// opened) never tries again, so there is no loop and no error page.
const TRIED = "bdrive.openInApp.tried";

export function getOpenInApp(email: string): boolean {
  try {
    return localStorage.getItem(KEY(email)) === "1";
  } catch {
    return false;
  }
}

export function setOpenInApp(email: string, on: boolean): void {
  try {
    if (on) localStorage.setItem(KEY(email), "1");
    else localStorage.removeItem(KEY(email));
  } catch {
    // storage blocked: the choice lasts as long as nothing reads it back
  }
}

// Hands the link to the OS once per tab. An anchor click rather than a
// location change: when no app answers, the page stays exactly where it is.
export function tryOpenInAppOnce(link: string): boolean {
  try {
    if (sessionStorage.getItem(TRIED)) return false;
    sessionStorage.setItem(TRIED, "1");
  } catch {
    return false; // can't remember having tried: don't risk trying twice
  }
  const a = document.createElement("a");
  a.href = link;
  a.click();
  return true;
}
