import { test, expect, type Page } from "@playwright/test";
import { login, wikiId, ADMIN, expectToast } from "./helpers";

// Pick 1: Home asks a solo org owner to invite a teammate once the project
// has files. The shared e2e org already has teammates, so /api/orgs is
// trimmed to the signed-in owner; the invite itself goes to the real hub.

async function asSoloOwner(page: Page) {
  await page.route("**/api/orgs", async (route) => {
    const res = await route.fetch();
    const body = await res.json();
    for (const o of body.orgs || []) o.members = (o.members || []).filter((m: { email: string }) => m.email === ADMIN);
    await route.fulfill({ response: res, json: body });
  });
}

test("solo owner: invite card mints a project join link and can be dismissed", async ({ page }) => {
  await asSoloOwner(page);
  await login(page);
  const pid = await wikiId(page);
  await page.goto("/" + pid);
  const card = page.locator(".home-invite");
  await expect(card).toBeVisible();
  // The sample shows what a teammate's edit will look like in the feed.
  await expect(card.locator(".hi-sample .fe-who")).toHaveText("Your teammate");

  const created = page.waitForResponse((r) => r.request().method() === "POST" && /\/api\/orgs\/[^/]+\/invites$/.test(r.url()));
  await card.getByRole("button", { name: "Create join link" }).click();
  const res = await created;
  expect(res.status()).toBe(200);
  const { token } = await res.json();
  // The hub is shared across specs: revoke what this test minted.
  const orgId = new URL(res.url()).pathname.split("/")[3];
  await expectToast(page, /Invite link/);
  await expect(card.locator(".gd-code code")).toContainText(new RegExp(`/join/[0-9a-f]+\\?p=${pid}$`));

  await card.getByRole("button", { name: "Dismiss invite prompt" }).click();
  await expect(card).toHaveCount(0);
  await page.reload();
  await expect(page.locator(".home-greet")).toBeVisible();
  await expect(page.locator(".home-invite")).toHaveCount(0);
  expect((await page.request.delete(`/api/orgs/${orgId}/invites/${token}`)).ok()).toBe(true);
});

test("no invite card when the org already has a teammate", async ({ page }) => {
  await login(page);
  const pid = await wikiId(page);
  await page.goto("/" + pid);
  await expect(page.locator(".home-greet")).toBeVisible();
  await expect(page.locator(".home-invite")).toHaveCount(0);
});
