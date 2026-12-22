import { test, expect } from "@playwright/test";

// UX round 3: after Log out in the Mac app, the hub-proxied calls answer 401.
// The web app's 401 handler sent the window to /auth/login, a route the local
// sidecar does not serve, so the window became a raw "404 page not found"
// with no way back. On desktop a 401 must leave the window where it is; the
// sidebar's Sign in is the way back.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

test("a 401 from the hub after sign-out keeps the app window, never /auth/login", async ({ page }) => {
  await page.route("**/api/desktop/session", async (route) => {
    const res = await route.fetch();
    await route.fulfill({ response: res, json: { ...(await res.json()), signed_in: false } });
  });
  // What a signed-out sidecar's per-project hub proxies answer (/api/orgs
  // already answers an empty list when signed out).
  await page.route(/\/api\/p\/[^/]+\/(permissions|heat|shares|comments|folders|scope)/, (route) =>
    route.fulfill({ status: 401, body: "unauthorized" }),
  );
  await page.goto(`/${HUB_ID}`);
  await page.waitForTimeout(3000);
  await expect(page).not.toHaveURL(/\/auth\/login/);
  await expect(page.locator("#sync-line")).toContainText("Signed out");
});
