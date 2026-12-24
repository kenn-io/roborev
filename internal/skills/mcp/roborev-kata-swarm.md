## Review transport (MCP mode)

Use the workflow above with these rules for MCP sessions:

1. Prerequisite checks (`roborev doctor --from-skill --json`,
   `roborev config --from-skill validate`,
   `roborev config --from-skill list --show-origin`, and the `kata` help checks)
   still run through the local CLI.
2. If you inspect an existing review during setup, resolve `roborev_get_review`
   through the agent's tool discovery instead of running CLI reads. Report
   connection errors and stop if the tool is unavailable.
3. The committed swarm brief keeps the CLI commands shown above so user-started
   teammate sessions can run it directly. Do not comment on or close reviews or
   Kata issues unless the user asks.
