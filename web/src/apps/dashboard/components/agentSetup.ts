// How each agent is given memd's address, for the Get started page.

export interface AgentSetup {
  name: string;
  // What to copy, for an address.
  text: (url: string) => string;
  how: string;
  // Runs on the maker's servers, so it can only reach a public address.
  remote?: boolean;
}

export const agents: AgentSetup[] = [
  {
    name: "Claude Code",
    text: (url) => `claude mcp add --scope user --transport http memd "${url}"`,
    how: "Paste this in your terminal, then start a new Claude Code session.",
  },
  {
    name: "Codex",
    text: (url) => `codex mcp add memd --url "${url}"`,
    how: "Paste this in your terminal, then start a new Codex session.",
  },
  {
    name: "Cursor",
    text: (url) => JSON.stringify({ mcpServers: { memd: { url } } }, null, 2),
    how: "Save this as .cursor/mcp.json in your home folder. If that file is there already, add memd to its servers.",
  },
  {
    name: "Claude.ai",
    text: (url) => url,
    how: "In Claude, open Customize, then Connectors. Choose Add custom connector and paste this address.",
    remote: true,
  },
  {
    name: "ChatGPT",
    text: (url) => url,
    how: "On ChatGPT's website, open Settings, Apps, Advanced settings and turn on Developer mode. Then create an app with this address. Some plans can read memory but not save to it.",
    remote: true,
  },
  {
    name: "Another app",
    text: (url) => url,
    how: "Paste this address where the app asks for an MCP server.",
  },
];

// The address with its token cut, for the screen.
export function withoutToken(url: string): string {
  return url.replace(/[^/]+$/, "…");
}
