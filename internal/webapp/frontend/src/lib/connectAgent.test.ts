import { test } from "node:test";
import assert from "node:assert/strict";
import { agentSetups } from "./connectAgent.ts";

const ORIGIN = "https://hub.example.com";

test("every client points at the hub's /mcp door, terminal-free clients first", () => {
  const s = agentSetups(ORIGIN);
  assert.deepEqual(
    s.map((x) => x.client),
    ["claude", "chatgpt", "cursor", "codex", "claude-code"],
  );
  for (const x of s) assert.ok(x.code.includes(ORIGIN + "/mcp"), x.client);
});

test("snippets match each client's config shape", () => {
  const by = Object.fromEntries(agentSetups(ORIGIN).map((x) => [x.client, x.code]));
  assert.equal(by.claude, "https://hub.example.com/mcp");
  assert.equal(by.chatgpt, "https://hub.example.com/mcp");
  assert.deepEqual(JSON.parse(by.cursor), { mcpServers: { beardrive: { url: "https://hub.example.com/mcp" } } });
  assert.equal(by.codex, '[mcp_servers.beardrive]\nurl = "https://hub.example.com/mcp"');
  assert.equal(by["claude-code"], "claude mcp add --transport http beardrive https://hub.example.com/mcp");
});
