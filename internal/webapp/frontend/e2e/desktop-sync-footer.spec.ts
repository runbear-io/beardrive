import { test, expect } from "@playwright/test";

// The sidebar footer in the Mac app (UX round 1): "synced" is the newest
// change anyone made, so it must yield to this Mac's own state — changes
// waiting to push (offline, a failing push), a paused folder, or a sign-out
// that stopped syncing. The sidecar's tray status carries those per mount.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

async function withStatus(page: import("@playwright/test").Page, patch: { pending?: number; paused?: boolean; hub_unreachable?: boolean }) {
  await page.route("**/api/desktop/status", async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    for (const m of body.mounts) if (m.project === HUB_ID) Object.assign(m, patch);
    await route.fulfill({ response: res, json: body });
  });
}

test("footer says synced when nothing is waiting", async ({ page }) => {
  await page.goto(`/${HUB_ID}`);
  await expect(page.locator("#sync-line")).toContainText("synced");
  await expect(page.locator(".sb-sync .sync-dot")).not.toHaveClass(/warn|off/);
});

test("footer shows unpushed changes instead of synced", async ({ page }) => {
  await withStatus(page, { pending: 2 });
  await page.goto(`/${HUB_ID}`);
  await expect(page.locator("#sync-line")).toContainText("2 changes waiting to sync");
  await expect(page.locator("#sync-line")).not.toContainText("synced");
  await expect(page.locator(".sb-sync .sync-dot")).toHaveClass(/warn/);
});

test("footer shows a paused folder", async ({ page }) => {
  await withStatus(page, { paused: true });
  await page.goto(`/${HUB_ID}`);
  await expect(page.locator("#sync-line")).toContainText("Paused");
  await expect(page.locator(".sb-sync .sync-dot")).toHaveClass(/off/);
});

test("footer says syncing stopped when signed out", async ({ page }) => {
  await page.route("**/api/desktop/session", async (route) => {
    const res = await route.fetch();
    await route.fulfill({ response: res, json: { ...(await res.json()), signed_in: false } });
  });
  await page.goto(`/${HUB_ID}`);
  await expect(page.locator("#sync-line")).toContainText("Signed out · not syncing");
});

// UX round 3: a hung hub left the footer green "synced" — the sidecar now
// reports a hub that stopped answering.
test("footer says the hub can't be reached instead of synced", async ({ page }) => {
  await withStatus(page, { hub_unreachable: true });
  await page.goto(`/${HUB_ID}`);
  await expect(page.locator("#sync-line")).toContainText("Can't reach the hub · changes sync when it's back");
  await expect(page.locator("#sync-line")).not.toContainText("synced");
  await expect(page.locator(".sb-sync .sync-dot")).toHaveClass(/warn/);
});

test("footer counts waiting changes while the hub can't be reached", async ({ page }) => {
  await withStatus(page, { hub_unreachable: true, pending: 1 });
  await page.goto(`/${HUB_ID}`);
  await expect(page.locator("#sync-line")).toContainText("Can't reach the hub · 1 change waiting");
});
