// Keep on this Mac (desktop_keep.go): whether a pin keeps path. Mirrors Go's
// config.Lazy.IsPinned exactly — each pin trimmed of slashes, "" or "." the
// whole project — so the app never offers an unkeep the sidecar refuses.
export function pinnedBy(pins: readonly string[], path: string): boolean {
  return pins.some((raw) => {
    const p = raw.replace(/^\/+|\/+$/g, "");
    return p === "" || p === "." || path === p || path.startsWith(p + "/");
  });
}
