// Conflict copies: the one guarantee the shared-folder promise rests on.
// When two devices edit the same file between syncs, the loser is preserved
// beside the winner as `<stem>.bdrive-conflict-<device>-<utc><ext>` (the
// ending last, so plan.md's copy still opens as markdown; copies from before
// that, `plan.md.bdrive-conflict-…`, still parse) — see ConflictName in
// internal/journal/conflictname.go, pinned with this file by
// internal/journal/testdata/conflict_names.json. That name is a pure function of
// the path, so the hub can recognise a conflict copy, and recover the device
// and the moment, from the string alone: no server route, no journal field.
// Unit-tested in conflict.test.ts (`npm test`).

export type Conflict = {
  original: string; // the path the winning version lives at
  device: string; // the device whose edit was preserved
  when: Date; // when that edit was made (UTC in the name)
};

// Anchored at the end — a path that merely CONTAINS the string somewhere in
// the middle (a folder named after a conflict copy) is an ordinary file.
// The character class mirrors syncer.go's sanitize (everything outside
// [A-Za-z0-9_-] becomes '-') and the 32 mirrors its clip.
const RE = /\.bdrive-conflict-([A-Za-z0-9_-]{0,32})-(\d{4})(\d{2})(\d{2})T(\d{2})(\d{2})(\d{2})Z(\.[^./]{1,15})?$/;

/* The conflict copy behind a path, or null for an ordinary file. Anything
   malformed — a truncated suffix, a device name too long, a date that isn't
   one — is "not a conflict copy", never a throw. */
export function parseConflict(path: string): Conflict | null {
  const m = RE.exec(path);
  if (!m) return null;
  const [, device, y, mo, d, h, mi, s, ext] = m;
  // 20260814T060945Z is not ISO-8601, and new Date() on it is
  // implementation-defined — build it by field instead, then round-trip to
  // reject the impossible (month 13, February 30, hour 25).
  const when = new Date(Date.UTC(+y, +mo - 1, +d, +h, +mi, +s));
  if (
    when.getUTCFullYear() !== +y ||
    when.getUTCMonth() !== +mo - 1 ||
    when.getUTCDate() !== +d ||
    when.getUTCHours() !== +h ||
    when.getUTCMinutes() !== +mi ||
    when.getUTCSeconds() !== +s
  ) {
    return null;
  }
  const original = path.slice(0, m.index);
  if (!original || original.endsWith("/")) return null;
  return { original: original + (ext ?? ""), device, when };
}

/* The <who> in a conflict copy's name — journal.ConflictSlug in Go, which
   the sync engine and the hub's parked copies both use. Per CODE POINT, as Go
   maps per rune: a regex over UTF-16 units would turn one emoji into "--".
   Pinned to internal/journal/testdata/conflict_slugs.json on both sides. */
export function conflictSlug(name: string): string {
  return Array.from(name, (ch) => (/^[A-Za-z0-9_-]$/.test(ch) ? ch : "-"))
    .join("")
    .slice(0, 32);
}

/* The inverse: the name a losing version is preserved under.

   Must agree with journal.ConflictName (internal/journal) character for
   character — a browser and a syncing device produce copies that sit in the
   same folder and are read by the same parser above, so a second format would
   be a second thing to explain to the same reader. Round-tripped through
   parseConflict in conflict.test.ts.

   Both variable parts are bounded the way the Go does it: the device is
   sanitized (everything outside [A-Za-z0-9_-] becomes '-') and then clipped
   to 32, and the base name is clipped so the whole thing stays under 255. */
export function conflictName(path: string, device: string, when: Date): string {
  const p2 = (n: number) => String(n).padStart(2, "0");
  const stamp =
    String(when.getUTCFullYear()) +
    p2(when.getUTCMonth() + 1) +
    p2(when.getUTCDate()) +
    "T" +
    p2(when.getUTCHours()) +
    p2(when.getUTCMinutes()) +
    p2(when.getUTCSeconds()) +
    "Z";
  const suffix = ".bdrive-conflict-" + conflictSlug(device) + "-" + stamp;
  const cut = path.lastIndexOf("/");
  const dir = cut < 0 ? "" : path.slice(0, cut + 1);
  const base = cut < 0 ? path : path.slice(cut + 1);
  const ext = conflictExt(base);
  const stem = base.slice(0, base.length - ext.length);
  return dir + stem.slice(0, Math.max(0, 255 - suffix.length - ext.length)) + suffix + ext;
}

/* The ending moved past the marker: Go's path.Ext, minus a dotfile's whole
   name and anything over 16 bytes (journal.conflictExt). */
function conflictExt(base: string): string {
  const dot = base.lastIndexOf(".");
  if (dot <= 0) return "";
  const ext = base.slice(dot);
  const bytes = new TextEncoder().encode(ext).length;
  return bytes < 2 || bytes > 16 ? "" : ext;
}

/* The banner over a file with conflict copies says whose edits each copy
   holds. A copy carries a slug and nothing else: the account name for one
   the hub parked (Mac or browser editor), the DEVICE name for one the sync
   engine made. So "Your edits" only when the slug is this account's or this
   device's; any other copy is named after whoever its slug says. */
export function conflictCopyLine(copies: string[], me: { account?: string; device?: string }): string {
  const mine = [me.account, me.device].filter(Boolean).map((n) => conflictSlug(n!));
  const who = copies.map((c) => parseConflict(c)?.device).filter((d): d is string => !!d);
  if (who.some((d) => mine.includes(d)))
    return "Your edits were saved as a copy because someone else changed this file at the same time.";
  const names = [...new Set(who)];
  return names.length
    ? `Edits from ${names.join(", ")} were saved as a copy because this file changed at the same time.`
    : "Someone's edits were saved as a copy because this file changed at the same time.";
}
