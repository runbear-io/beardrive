import { test, expect, type Page } from "@playwright/test";

// Pick 1 on the Mac app: the Home "Invite a teammate" card. The sidecar's
// projects carry no org (they come from this machine's mounts), so the card
// resolves the caller's sole org. The org list is stubbed here (page.route),
// so the sidecar's GET /api/orgs proxy is not exercised; the mint is real: it
// goes through the sidecar's /api/orgs/{org}/invites proxy to the harness hub,
// which checks the device token.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

async function withOrg(page: Page, members: string[]) {
  await page.route("**/api/orgs", (route) =>
    route.fulfill({
      json: {
        orgs: [
          {
            id: "o-e2e",
            name: "E2E",
            role: "owner",
            manage_url: "",
            members: members.map((email, i) => ({ email, role: i ? "member" : "owner" })),
          },
        ],
      },
    }),
  );
}

test("solo owner on the Mac app: invite card mints a project join link through the hub", async ({ page }) => {
  await withOrg(page, ["e2e@example.com"]);
  await page.goto("/" + HUB_ID);
  const card = page.locator(".home-invite");
  await expect(card).toBeVisible();
  const created = page.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith("/api/orgs/o-e2e/invites"));
  await card.getByRole("button", { name: "Create join link" }).click();
  expect((await created).status()).toBe(200);
  await expect(card.locator(".gd-code code")).toHaveText(`https://hub.example/join/e2einvite?p=${HUB_ID}`);

  await card.getByRole("button", { name: "Dismiss invite prompt" }).click();
  await expect(card).toHaveCount(0);
  await page.reload();
  await expect(page.locator(".home-greet")).toBeVisible();
  await expect(page.locator(".home-invite")).toHaveCount(0);
});

test("no invite card on the Mac app when the org already has a teammate", async ({ page }) => {
  await withOrg(page, ["e2e@example.com", "mate@example.com"]);
  const orgs = page.waitForResponse((r) => r.url().endsWith("/api/orgs"));
  await page.goto("/" + HUB_ID);
  await orgs;
  // Home rendered with files (the feed), so only the teammate hides the card.
  await expect(page.locator(".home-fe").first()).toBeVisible();
  await expect(page.locator(".home-invite")).toHaveCount(0);
});

test("org owner on the Mac app: Project settings offers Invite a teammate", async ({ page }) => {
  // UX round 6: the desktop's projects carry no org, so Settings matched none
  // and the owner had no way to invite from the app outside Home's card.
  await withOrg(page, ["e2e@example.com", "mate@example.com"]);
  await page.goto("/" + HUB_ID + "/settings");
  const invite = page.locator("#ps-invite");
  await expect(invite).toBeVisible();
  const created = page.waitForResponse((r) => r.request().method() === "POST" && r.url().endsWith("/api/orgs/o-e2e/invites"));
  await invite.click();
  expect((await created).status()).toBe(200);
  await expect(page.getByText("Invite link copied — it opens this project.")).toBeVisible();
  expect(await page.evaluate(() => navigator.clipboard.readText())).toBe(`https://hub.example/join/e2einvite?p=${HUB_ID}`);
});
