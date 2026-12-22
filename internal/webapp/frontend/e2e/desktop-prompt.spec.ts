import { test, expect } from "@playwright/test";

// The agent paste prompts on the Mac app name the project's HUB, never the
// sidecar's loopback address: an agent on another machine (the whole point of
// "Connect another device") cannot reach this Mac's 127.0.0.1.

const HUB_ID = "11111111-2222-4333-8444-555555555555";

async function hubServer(request: import("@playwright/test").APIRequestContext) {
  const st = await (await request.get("/api/desktop/status")).json();
  const server: string = st.mounts.find((m: { project: string }) => m.project === HUB_ID).server;
  expect(server).toMatch(/^http:\/\/127\.0\.0\.1:\d+$/);
  return server;
}

test("Home's Connect another device prompt points at the hub, not the sidecar", async ({ page, request }) => {
  const server = await hubServer(request);
  await page.goto("/" + HUB_ID);
  const code = page.locator(".home-connect .gd-code code");
  await expect(code).toContainText(server);
  await expect(code).not.toContainText(new URL(page.url()).origin);
});

test("the install guide's prompt and manual command point at the hub", async ({ page, request }) => {
  const server = await hubServer(request);
  await page.goto(`/${HUB_ID}/install`);
  const codes = page.locator(".guide .gd-code code");
  await expect(codes.first()).toContainText(server);
  const origin = new URL(page.url()).origin;
  for (const c of await codes.all()) await expect(c).not.toContainText(origin);
});
