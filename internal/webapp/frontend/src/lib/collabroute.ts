/* Whether a server behind `apiBase` can serve a co-editing room at all.

   Rooms are per project: the hub names one from (project, path) and
   authorizes the connection against that project. A single-volume server
   (`/api/`) has no project, so its socket is refused every time — asking
   would only cost the editor the whole unreachable wait before it opened. */
export function hasCollabRoute(apiBase: string): boolean {
  return !localWrites && /\/p\/[^/]+\/$/.test(apiBase);
}

/* The Mac app's sidecar edits the working folder, not a hub room (v2 e2):
   the editor runs solo — whole-file PUT with If-Match, a 409 rebased three
   ways — against `file`, the sidecar's write route, and the daemon syncs it.
   Set once from /api/config (useConfig); the hub never sets it. */
export let localWrites = false;
export function enableLocalWrites() {
  localWrites = true;
}
export const writeRoute = () => (localWrites ? "file" : "upload/content");
