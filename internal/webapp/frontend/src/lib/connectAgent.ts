// "Connect an agent" on project Home. Every client below talks to the hub's
// own /mcp door over HTTP and signs in through the hub's OAuth consent screen
// the first time it connects, so none of them needs the CLI or a synced
// folder. Hosted apps (Claude, ChatGPT) reach the hub from their own servers,
// so they need a public https URL; desktop and CLI clients do not.

export type AgentClient = "claude" | "chatgpt" | "cursor" | "codex" | "claude-code";

export interface AgentSetup {
  client: AgentClient;
  label: string;
  hint: string; // where the snippet goes
  code: string; // what the copy button copies
  hosted: boolean; // connects from the vendor's servers, not this machine
}

export function agentSetups(origin: string): AgentSetup[] {
  const url = origin + "/mcp";
  return [
    {
      client: "claude",
      label: "Claude",
      hint: "In Claude (desktop or claude.ai), open Settings → Connectors → Add custom connector and paste this URL.",
      code: url,
      hosted: true,
    },
    {
      client: "chatgpt",
      label: "ChatGPT",
      hint: "In ChatGPT, turn on Developer mode in Settings → Apps & Connectors, then create a connector with this URL.",
      code: url,
      hosted: true,
    },
    {
      client: "cursor",
      label: "Cursor",
      hint: "Add to ~/.cursor/mcp.json (or .cursor/mcp.json in a project).",
      code: JSON.stringify({ mcpServers: { beardrive: { url } } }, null, 2),
      hosted: false,
    },
    {
      client: "codex",
      label: "Codex",
      hint: "Add to ~/.codex/config.toml, then run codex mcp login beardrive.",
      code: `[mcp_servers.beardrive]\nurl = ${JSON.stringify(url)}`,
      hosted: false,
    },
    {
      client: "claude-code",
      label: "Claude Code",
      hint: "Run in a terminal.",
      code: `claude mcp add --transport http beardrive ${url}`,
      hosted: false,
    },
  ];
}
