const AGENT_ALIASES: Record<string, string> = {
  claude: "claude-code",
  agent: "cursor",
  "grok-build": "grok",
};

export function comparableAgent(name: string): string {
  return Object.hasOwn(AGENT_ALIASES, name) ? AGENT_ALIASES[name]! : name;
}
