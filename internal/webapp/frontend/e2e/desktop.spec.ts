import { test, expect } from "@playwright/test";

// Desktop-mode parity: the same SPA served by the `bdrive desktop` sidecar
// (TestE2EDesktop in cmd/bdrive, :8994) over local volume-store state — no
// auth gate, read-only projects, hub-proxied heat/shares/restore. This is
// the "tour" check the parity matrix in .claude/desktop-goal.md points at.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

test("desktop mode: no auth gate, read-only project keyed by hub id", async ({ request }) => {
  const cfg = await (await request.get("/api/config")).json();
  expect(cfg.mode).toBe("hub");
  expect(cfg.desktop).toBe(true);
  expect(cfg.auth.enabled).toBe(false);
  expect(cfg.reads.enabled).toBe(true);
  const out = await (await request.get("/api/projects")).json();
  expect(out.projects).toHaveLength(1);
  expect(out.projects[0].id).toBe(HUB_ID);
  expect(out.projects[0].perm).toBe("read");
});

test("renders local markdown; links navigate in-app; reload keeps the deep link", async ({ page }) => {
  await page.goto(`/${HUB_ID}/index.md`);
  await expect(page.locator("h1")).toContainText("Wiki-local");
  await page.locator("main a:visible", { hasText: "the plan" }).first().click();
  await expect(page).toHaveURL(/notes\/plan\.md/);
  await expect(page.locator("h1")).toContainText("Plan");
  await page.reload();
  await expect(page).toHaveURL(/notes\/plan\.md/);
  await expect(page.locator("h1")).toContainText("Plan");
});

test("history comes from the local journals; any version is addressable", async ({ page, request }) => {
  await page.goto(`/${HUB_ID}/activity`);
  // The feed renders the journals' entries, device and all.
  await expect(page.locator(".history .hentry", { hasText: "dev-e2e" }).first()).toBeVisible();
  const hist = await (await request.get(`/api/p/${HUB_ID}/history?path=index.md`)).json();
  expect(hist.entries.length).toBe(2);
  const oldest = hist.entries[hist.entries.length - 1];
  const v1 = await (await request.get(`/api/p/${HUB_ID}/blob?sha=${oldest.blob}`)).text();
  expect(v1).toContain("first draft");
});

test("restore is offered on desktop (hub-backed)", async ({ page }) => {
  await page.goto(`/${HUB_ID}/activity`);
  await expect(page.locator(".hrestore-btn").first()).toBeVisible();
});

test("share mints through the hub proxy and lands on the clipboard", async ({ page }) => {
  await page.goto(`/${HUB_ID}/index.md`);
  await page.locator("#share-btn").click();
  // Minting is a deliberate step now rather than a side effect of opening
  // Share: the dialog opens Restricted, and choosing "Anyone with the link"
  // is what mints (ShareDialog.tsx).
  await page.locator("#share-public").selectOption("public");
  await expect(page.getByText("e2e-share").first()).toBeVisible();
  // The copy control is the whole point of a share link on desktop, and
  // minting still puts the URL on the clipboard — that was the one thing the
  // old one-click flow gave the user, so the dialog kept it.
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  expect(copied).toContain("/s/e2e-share");
});

test("Share's Copy link on a restricted file copies the hub URL, not this Mac's", async ({ page, request }) => {
  // The window is served by the sidecar on loopback, so window.location is a
  // URL only this Mac can open. A teammate needs the hub's (UX round 5).
  const status = await (await request.get("/api/desktop/status")).json();
  const server = status.mounts.find((m: { project: string }) => m.project === HUB_ID).server;
  await page.goto(`/${HUB_ID}/index.md`);
  await page.locator("#share-btn").click();
  await page.getByRole("button", { name: "Copy link" }).click();
  await expect(page.getByText("Copied.")).toBeVisible();
  const copied = await page.evaluate(() => navigator.clipboard.readText());
  expect(copied).toBe(`${server}/${HUB_ID}/index.md`);
});

test("heat reaches the dashboard through the hub proxy", async ({ page }) => {
  await page.goto(`/${HUB_ID}/insights`);
  await expect(page.getByRole("heading", { name: "What the team and its agents actually read" })).toBeVisible();
  await expect(page.getByText("index.md").first()).toBeVisible();
});

test("settings reflect the hub's real permission, not the local read-only", async ({ page }) => {
  // The fake hub answers /permissions with me:"admin" — so this account may
  // edit, and the grants list is the hub's, not the empty local registry's.
  await page.goto(`/${HUB_ID}/settings`);
  await expect(page.getByText("reader@example.com").first()).toBeVisible();
  await expect(page.locator(".ps-chip", { hasText: "Read-only" })).toHaveCount(0);
});

test("new project runs the connect flow, not a hub-only create dialog", async ({ page }) => {
  // On desktop a project without a local folder cannot appear in the list at
  // all (it is built from this machine's mounts), so New project goes where a
  // project actually gets made: pick a folder, name the shared one, sync.
  await page.goto(`/${HUB_ID}/`);
  await page.waitForSelector("#sidebar");
  await page.click("#project-select");
  await page.click("#menu-new-project");
  await expect(page).toHaveURL(/\/setup\/connect$/);
  await expect(page.getByRole("heading", { name: "Add a shared folder to your project" })).toBeVisible();
  await expect(page.getByText("Docs + decision records")).toHaveCount(0);
});

test("command palette opens and finds files", async ({ page }) => {
  await page.goto(`/${HUB_ID}/`);
  await page.waitForSelector("#sidebar");
  await page.keyboard.press("ControlOrMeta+k");
  const input = page.locator("[cmdk-input]");
  await expect(input).toBeVisible();
  await input.fill("plan");
  await expect(page.locator("[cmdk-item]", { hasText: "plan.md" }).first()).toBeVisible();
});

/* A folder the hub restricts has to look restricted HERE too. This is the
   check that was missing when folder permissions shipped: the sidecar
   answered /folders from its own registry, which holds an ID and a Name and
   no rules at all, so the lock never rendered and nothing anywhere failed.

   The tree, not a listing: `notes/` is top level, and the project root
   renders the connect guide rather than a folder listing — the same reason
   the hub's own spec asserts this in the tree. */
test("a folder the hub restricts shows its lock in the app", async ({ page }) => {
  await page.goto(`/${HUB_ID}`);
  await expect(page.locator("nav .trestricted, .file-tree .trestricted").first()).toBeVisible();
});
