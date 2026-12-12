// Pick 2 of the 2026-12 GTM plan: "Connect an agent" on project Home. Every
// client below talks to the hub's own /mcp door over HTTP and signs in through
// the hub's OAuth consent screen the first time it connects, so none of them
// needs the CLI or a synced folder — the user with no terminal is the point.

export type AgentClient = "claude" | "chatgpt" | "cursor" | "codex";

export interface AgentSetup {
  client: AgentClient;
  label: string;
  hint: string; // where the snippet goes
  code: string; // what the copy button copies
  after: string; // what happens next
}

const APPROVE = "The first connection opens this hub in your browser to approve it and pick projects.";

export function mcpURL(origin: string): string {
  return origin.replace(/\/+$/, "") + "/mcp";
}

export function agentSetups(origin: string): AgentSetup[] {
  const url = mcpURL(origin);
  return [
    {
      client: "claude",
      label: "Claude",
      hint: "Run in a terminal for Claude Code. In Claude Desktop or claude.ai, add a custom connector with the URL " + url + " instead.",
      code: `claude mcp add --transport http beardrive ${url}`,
      after: APPROVE,
    },
    {
      client: "chatgpt",
      label: "ChatGPT",
      hint: "In ChatGPT settings, add a custom connector with this URL.",
      code: url,
      after: APPROVE,
    },
    {
      client: "cursor",
      label: "Cursor",
      hint: "Add to ~/.cursor/mcp.json (or .cursor/mcp.json in a project).",
      code: JSON.stringify({ mcpServers: { beardrive: { url } } }, null, 2),
      after: APPROVE,
    },
    {
      client: "codex",
      label: "Codex",
      hint: "Add to ~/.codex/config.toml, then run codex mcp login beardrive.",
      code: `[mcp_servers.beardrive]\nurl = ${JSON.stringify(url)}`,
      after: APPROVE,
    },
  ];
}
