import { test, expect } from "@playwright/test";

// UX round 3: in the Mac app, resolving a conflict copy left "Your edits were
// saved as a copy … Resolve conflict copy" on the original (and the tree's
// "· 1 conflict") until a reload. The resolve is a hub write; this window
// reads the LOCAL copy, which only catches up when the sync engine next pulls
// — after the one refetch the resolve triggered. Simulated here: the local
// view keeps reporting the copy for 15 s after the hub took the remove, a
// pull slower than any fixed re-check (the sidecar's wake makes real ones
// fast; this proves the window follows the local copy, whenever it lands).

const HUB_ID = "11111111-2222-4333-8444-555555555555";
const ORIG = "notes/plan.md";
const COPY = "notes/plan.bdrive-conflict-Laptop-20261222T120000Z.md";
const SHA = "a".repeat(64);

test("the conflict banner clears once this Mac catches up after a resolve", async ({ page }) => {
  test.setTimeout(60_000);
  let removedAt = 0;
  const stale = () => !removedAt || Date.now() - removedAt < 15_000;

  await page.route("**/api/p/*/resolve?*", async (route) => {
    const url = new URL(route.request().url());
    const p = url.searchParams.get("path");
    if (p !== ORIG && p !== COPY) return route.continue();
    if (p === COPY && !stale()) return route.fulfill({ status: 404, body: "not found" });
    url.searchParams.set("path", ORIG);
    const res = await route.fetch({ url: url.toString() });
    const json = await res.json();
    if (p === ORIG && stale()) json.conflict_copies = [COPY];
    if (p === COPY) {
      json.entry = { ...json.entry, path: COPY, name: COPY.split("/").pop() };
      json.original_exists = true;
    }
    await route.fulfill({ response: res, json });
  });
  await page.route(`**/file?path=${encodeURIComponent(COPY)}*`, (route) =>
    route.fulfill({ status: 200, body: "the laptop's version\n", headers: { ETag: `"${SHA}"`, "Content-Type": "text/markdown" } }),
  );
  await page.route("**/api/p/*/remove", (route) => {
    removedAt = Date.now();
    return route.fulfill({ status: 200, json: {} });
  });

  await page.goto(`/${HUB_ID}/${ORIG}`);
  await page.getByRole("button", { name: "Resolve conflict copy" }).click();
  await page.getByRole("button", { name: "Remove copy" }).click();
  await page.getByRole("button", { name: "Confirm remove" }).click();
  await expect(page).toHaveURL(new RegExp(`/${ORIG}$`));
  // Still up while this Mac is behind: nothing pretends the copy is gone.
  await page.waitForTimeout(5_000);
  await expect(page.getByRole("button", { name: "Resolve conflict copy" })).toHaveCount(1);
  await expect(page.getByRole("button", { name: "Resolve conflict copy" })).toHaveCount(0, { timeout: 20_000 });
});
