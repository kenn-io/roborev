## Review transport (MCP mode)

Use the workflow above with these rules for MCP sessions.

1. Discover `roborev_get_review` and `roborev_list_comments`. Pass `job_id` to
   read the result and any needed roborev comments in place of the JSON job
   read. These comments are separate from the Kata discussion. Resolve the
   review UUID through the Kata discussion for that job, never the job UUID.
2. Keep Kata and Docbank reads, typed replies and authorized goal reviews on
   the local CLI. Use the CLI `job show --from-skill --job "$job" --prompt`
   step for the stored snapshot. Match the CLI job to the same server, repo
   and review as the MCP result.
3. If a required tool or identity check is unavailable, report the blocked
   step. Never substitute a roborev review comment for a Kata reply.
