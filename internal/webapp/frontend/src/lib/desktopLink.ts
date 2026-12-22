import { toast as sonner } from "sonner";
import { navigate } from "../nav.ts";

// The Mac app's in-app opener for beardrive:// links. The shell
// (desktop/src-tauri main.rs open_link) calls window.__bdriveOpenLink on a
// page that has finished loading, instead of reloading the window onto
// /desktop/link: a reload would throw away whatever the editor had not saved
// yet. The sidecar still validates the link (cmd/bdrive/desktop_link.go); this
// only moves to the view it answers, through the same router as any click.
//
// `fallback` is the shell's fresh one-time-code URL: when this page can't ask
// (the sidecar is gone, the session cookie expired) it takes that instead —
// the same full load a window still loading gets.
export async function openDesktopLink(u: string, fallback?: string): Promise<void> {
  let r: Response;
  try {
    r = await fetch("/desktop/link?u=" + encodeURIComponent(u), { headers: { Accept: "application/json" } });
  } catch {
    if (fallback) location.replace(fallback);
    return;
  }
  if (r.status === 400) {
    sonner.error("BearDrive can't open this link: it is not a link to a file or folder.");
    return;
  }
  if (!r.ok) {
    if (fallback) location.replace(fallback);
    else sonner.error("BearDrive couldn't open this link. Try again.");
    return;
  }
  const out: { view?: string; web?: string } = await r.json();
  if (out.view) navigate(out.view);
  else if (out.web) {
    const web = out.web;
    // An https: page leaves the window for the user's browser (the shell's
    // on_navigation), so this page — and its unsaved work — stays.
    sonner("This project is not connected on this Mac.", {
      duration: Infinity,
      closeButton: true,
      action: { label: "Open in browser", onClick: () => location.assign(web) },
    });
  }
}

export function registerDesktopLinks(): () => void {
  const w = window as unknown as { __bdriveOpenLink?: (u: string, fallback?: string) => void };
  w.__bdriveOpenLink = (u, fallback) => void openDesktopLink(u, fallback);
  return () => {
    delete w.__bdriveOpenLink;
  };
}
