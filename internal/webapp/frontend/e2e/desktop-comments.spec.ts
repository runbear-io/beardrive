import { test, expect } from "@playwright/test";

// Comments in the Mac app: the sidecar (TestE2EDesktopComments, :8998)
// proxies the comment routes to a REAL hub (:8999), so a comment left in the
// app is the hub's, and resolving it there is what the app shows.

const APP = "http://localhost:8998";
const HUB = "http://localhost:8999";
const TOKEN = "tok-e2e-comments";
const FILE = "notes/plan.md";

test.use({ baseURL: APP, viewport: { width: 1280, height: 850 } });

async function projectId(request: import("@playwright/test").APIRequestContext) {
  const out = await (await request.get("/api/projects")).json();
  return out.projects[0].id as string;
}

async function hubThreads(request: import("@playwright/test").APIRequestContext, pid: string) {
  const r = await request.get(`${HUB}/api/p/${pid}/comments?status=all&path=${encodeURIComponent(FILE)}`, {
    headers: { Authorization: `Bearer ${TOKEN}` },
  });
  expect(r.status()).toBe(200);
  return (await r.json()).comments as { id: string; resolved: boolean; messages: { body: string }[] }[];
}

test("comment from the Mac app lands on the hub; resolving shows resolved", async ({ page, request }) => {
  const cfg = await (await request.get("/api/config")).json();
  expect(cfg.desktop).toBe(true);
  expect(cfg.comments).toBe(true);
  const pid = await projectId(request);

  await page.goto(`/${pid}/${FILE}`);
  await page.getByRole("button", { name: "Comments" }).click();
  const panel = page.getByRole("complementary", { name: "Comments" });
  await expect(panel).toBeVisible();
  const text = `From the Mac ${Date.now()}`;
  await panel.getByPlaceholder("Comment on the whole file…").fill(text);
  await panel.getByRole("button", { name: "Comment", exact: true }).click();
  await expect(panel.getByText(text)).toBeVisible();

  // On the hub itself, not through the sidecar.
  await expect
    .poll(async () => (await hubThreads(request, pid)).some((t) => t.messages[0]?.body === text && !t.resolved))
    .toBe(true);

  await panel.getByRole("button", { name: "Resolve", exact: true }).first().click();
  await panel.getByRole("tab", { name: /Resolved/ }).click();
  await expect(panel.getByText(/Resolved by/)).toBeVisible();
  await expect
    .poll(async () => (await hubThreads(request, pid)).find((t) => t.messages[0]?.body === text)?.resolved)
    .toBe(true);
  await page.screenshot({ path: "test-results/desktop-comments-resolved.png" });
});

test("offline: the panel says the hub can't be reached instead of 'no comments'", async ({ page, request }) => {
  const pid = await projectId(request);
  // What the sidecar answers when the hub is down (pinned in Go by
  // TestDesktopConfigComments).
  await page.route("**/comments?*", (r) =>
    r.fulfill({ status: 502, contentType: "text/plain", body: "hub unreachable: dial tcp: connection refused" }),
  );
  await page.goto(`/${pid}/${FILE}`);
  await page.getByRole("button", { name: "Comments" }).click();
  const panel = page.getByRole("complementary", { name: "Comments" });
  await expect(panel.getByRole("alert")).toContainText("Can't reach the hub");
  await expect(panel.getByText("No open comments")).toHaveCount(0);
  await page.screenshot({ path: "test-results/desktop-comments-offline.png" });
});
