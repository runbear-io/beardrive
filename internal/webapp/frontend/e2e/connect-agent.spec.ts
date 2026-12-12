import { test, expect, type Page } from "@playwright/test";
import { login, wikiId } from "./helpers";

// Home shows "Connect an agent" when the hub serves /mcp. The seeded
// e2e hub runs without an MCP block, so /api/config is patched to say it does.

async function withMCP(page: Page) {
  await page.route("**/api/config", async (route) => {
    const res = await route.fetch();
    await route.fulfill({ response: res, json: { ...(await res.json()), mcp: true } });
  });
}

test("connect an agent: one snippet per client, all pointing at this hub's /mcp", async ({ page, context }) => {
  await context.grantPermissions(["clipboard-read", "clipboard-write"]);
  await withMCP(page);
  await login(page);
  const pid = await wikiId(page);
  await page.goto("/" + pid);
  const card = page.locator(".home-agent");
  await expect(card).toBeVisible();
  const origin = new URL(page.url()).origin;
  const code = card.locator(".gd-code code");

  await expect(code).toHaveText(`${origin}/mcp`);
  await card.getByRole("button", { name: "Claude Code", exact: true }).click();
  await expect(code).toHaveText(`claude mcp add --transport http beardrive ${origin}/mcp`);
  await card.getByRole("button", { name: "ChatGPT" }).click();
  await expect(code).toHaveText(`${origin}/mcp`);
  // The seeded hub is plain http, which hosted apps cannot reach.
  await expect(card.locator(".ha-note")).toContainText("cannot reach it");
  await card.getByRole("button", { name: "Codex" }).click();
  await expect(code).toContainText(`url = "${origin}/mcp"`);
  await card.getByRole("button", { name: "Cursor" }).click();
  await expect(code).toContainText(`"url": "${origin}/mcp"`);

  // The copy fires connect_agent_copied when analytics is loaded.
  await page.evaluate(() => {
    const w = window as unknown as { posthog: unknown; __ev: unknown[] };
    w.__ev = [];
    w.posthog = { capture: (e: string, p: unknown) => w.__ev.push([e, p]) };
  });
  await card.getByRole("button", { name: "Copy" }).click();
  await expect(card.getByRole("button", { name: "Copied" })).toBeVisible();
  expect(JSON.parse(await page.evaluate(() => navigator.clipboard.readText()))).toEqual({
    mcpServers: { beardrive: { url: `${origin}/mcp` } },
  });
  expect(await page.evaluate(() => (window as unknown as { __ev: unknown[] }).__ev)).toEqual([
    ["connect_agent_copied", { client: "cursor", placement: "home" }],
  ]);
});

test("no connect-an-agent card on a hub without MCP", async ({ page }) => {
  await login(page);
  const pid = await wikiId(page);
  await page.goto("/" + pid);
  await expect(page.locator(".home-greet")).toBeVisible();
  await expect(page.locator(".home-agent")).toHaveCount(0);
});
