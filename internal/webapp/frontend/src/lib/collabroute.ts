/* Whether a server behind `apiBase` can serve a co-editing room at all.

   Rooms are per project: the hub names one from (project, path) and
   authorizes the connection against that project. A single-volume server
   (`/api/`) has no project, so its socket is refused every time — asking
   would only cost the editor the whole unreachable wait before it opened. */
export function hasCollabRoute(apiBase: string): boolean {
  return !localWrites && hasRoom(apiBase);
}

/* Whether the editor should try the room at all. The Mac app does too (v2
   e4): its sidecar proxies /ycollab to the hub, so with the hub reachable it
   edits the same live document as the web. It differs only in what it falls
   back to — openSharedFile leaves the room for the solo local path the moment
   the room stalls or drops (`localWrites`), because the hub is then
   unreachable and the working folder is the only place a save can land.
   The exit paths (editbeacon, editexit.worker) keep hasCollabRoute: on the
   desktop a closing page writes the local file, which the daemon syncs. */
export function hasRoom(apiBase: string): boolean {
  return /\/p\/[^/]+\/$/.test(apiBase);
}

/* The Mac app's sidecar writes the working folder (v2 e2): when the editor is
   solo — offline, or the room would not answer — it saves with a whole-file
   PUT with If-Match, a 409 rebased three ways, against `file`, the sidecar's
   write route, and the daemon syncs it. Live, the hub's room writes instead.
   Set once from /api/config (useConfig); the hub never sets it. */
export let localWrites = false;
export function enableLocalWrites() {
  localWrites = true;
}
export const writeRoute = () => (localWrites ? "file" : "upload/content");
