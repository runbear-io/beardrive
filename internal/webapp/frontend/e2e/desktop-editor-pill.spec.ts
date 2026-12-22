import { test, expect } from "@playwright/test";

// The Mac editor's save pill when the live room is not in use (UX round 6).
// Solo means the save landed in this Mac's folder; that is not the same as
// offline. "Offline" is claimed only when the sidecar's hub probe agrees,
// the same signal the sync footer reads.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

async function editSolo(page: import("@playwright/test").Page) {
  // Every room socket is refused: the editor saves solo to the working folder.
  await page.routeWebSocket(/\/ycollab/, (ws) => ws.close());
  await page.goto(`/${HUB_ID}/edit/index.md`);
  const state = page.locator("#editor-state");
  await expect(state).toHaveAttribute("data-collab", "solo");
  const saved = page.waitForResponse(
    (r) => r.request().method() === "PUT" && r.url().includes("/file?path=") && r.status() === 200,
    { timeout: 15_000 },
  );
  await page.locator(".cm-host .cm-content").click();
  await page.keyboard.press("ControlOrMeta+End");
  await page.keyboard.type("\nPill line.");
  await saved;
  return state;
}

test("hub reachable, room not in use: the pill says the save is on this Mac, not Offline", async ({ page }) => {
  const state = await editSolo(page);
  await expect(state).toContainText("On this Mac · saved");
  await expect(state).not.toContainText("Offline");
});

test("hub unreachable: the pill says Offline, matching the footer", async ({ page }) => {
  await page.route("**/api/desktop/status", async (route) => {
    const r = await route.fetch();
    const j = await r.json();
    for (const m of j.mounts || []) m.hub_unreachable = true;
    await route.fulfill({ response: r, json: j });
  });
  const state = await editSolo(page);
  await expect(state).toContainText("Offline · saved");
});
