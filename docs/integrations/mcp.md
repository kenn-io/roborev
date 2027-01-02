---
last_edited: 2027-01-02
title: MCP Server
description: Expose roborev review data to AI agents over the Model Context Protocol using stdio or streamable HTTP
---

roborev ships an optional
[Model Context Protocol](https://modelcontextprotocol.io) server so coding
agents can read review results without shelling out to the CLI. The server
searches review history, lists repositories, branches, and jobs, and returns
review output, comments, and streamed job output. It can also comment on and
close existing reviews, snooze Agent Hooks, and complete hook fix sessions. It
cannot start or cancel reviews.

Two transports are available and both expose the same tools.

## Server identity

The MCP server declares roborev's website and icon in its implementation
metadata. The icon is a PNG data URI, so stdio and HTTP clients can load it
without an external request. Whether it appears depends on the client.

## Install for coding agents

Run `roborev agent setup --mcp` to connect Claude Code and Codex with MCP, or
`roborev agent setup --print` for the manual `claude mcp add` and
`codex mcp add` commands.

`roborev mcp install` configures agents whose user configuration directories
exist. Skills, Agent Hooks, and MCP installation support Claude Code, Codex,
Factory Droid, Grok Build, Copilot, Cursor, Gemini, Hermes, omp, Pi, Qwen, and
ZCode.

```bash
roborev mcp install
roborev mcp install --agent codex
roborev mcp install --agent all --dry-run
roborev mcp install --agent gemini --transport http --url http://127.0.0.1:7373/mcp
```

Stdio is the default. Use `--binary` to pin an installed executable or shim, and
the global `--server` flag to target a specific daemon. HTTP installation
requires `--transport http --url <daemon MCP URL>` and uses the existing daemon
endpoint. Enable `[mcp]` in that daemon's config as described below.
Installation does not start or restart the daemon.

For Codex over stdio, setup saves the absolute path of `ROBOREV_DATA_DIR` if
you've set it. Run setup again with the new path after moving your data. If you
move back to the default folder, remove `ROBOREV_DATA_DIR` from
`[mcp_servers.roborev.env]` in Codex's `config.toml`. Rerunning setup with the
variable unset keeps the saved path.

If you start Codex from a desktop icon, it won't inherit your shell variables.
Set `auth_key_file` in your data directory's `config.toml` and use `--server`
during setup to save a specific daemon address in the Codex configuration.

When the daemon has an auth key source configured, use the default stdio
transport. The HTTP installers (`mcp install --transport http` and
`agent-hook install --mcp-transport http`) do not configure authentication
headers. Stdio reads the key from the client's configured auth key source
automatically.

Use `--config` with one `--agent` to select a custom MCP configuration file. The
installer writes the `roborev` entry and preserves other settings and servers.
For Codex and Hermes, comments and key order are preserved, though formatting
and blank lines may change; for other agents, reserializing the configuration
may change formatting and comments. Files are replaced atomically, preserving
symlink targets and existing permissions (except for Claude Code, Codex, and
Hermes configs containing a literal credential, which are written with private
`0600` permissions). Avoid editing the same configuration concurrently during
installation. `--dry-run` prints the merged configuration without writing it.

If another tool marks the `roborev` entry with `_managedBy`, the installer
leaves it in place and reports the manager. Update or remove the entry through
that tool before retrying. This also applies to `agent hook install --mcp`.

For Claude Code and Codex, updating the `roborev` entry keeps custom settings
such as environment variables, unless you switch between stdio and HTTP. For
Hermes, updating replaces the whole entry only when it matches the ownership
record below; added settings cause a refusal so your edits are not overwritten.
For other agents, the installer replaces the whole entry.

For Claude Code, Codex, and Hermes, the installer also records the entry in a
`.<config name>.agentmcp` file beside the config (the launch settings — command,
arguments, URL, type, and bearer token variable — for Claude Code and Codex, and
the whole entry for Hermes). It refuses an entry marked as managed by another
tool or whose recorded fields differ from that record. With no record, including
after an earlier release, those fields must match the new installation. To
recover, save any custom settings, remove the entry, and run the same install
command again.

If agent setup refuses a hook, remove the hook it names from the agent's hook
configuration or its managing tool, then run setup again with the same options.

| Agent | User MCP configuration |
| --- | --- |
| Claude Code | `~/.claude.json` |
| Codex | `~/.codex/config.toml` |
| Factory Droid | `~/.factory/mcp.json` |
| Grok Build | `~/.grok/config.toml` |
| Copilot | `~/.copilot/mcp-config.json` |
| Cursor | `~/.cursor/mcp.json` |
| Gemini | `~/.gemini/settings.json` |
| Hermes | `~/.hermes/config.yaml` |
| omp | `~/.omp/agent/mcp.json` |
| Pi | `~/.pi/agent/mcp.json` |
| Qwen | `~/.qwen/settings.json` |
| ZCode | `~/.zcode/cli/config.json` |

`CODEX_HOME`, `CLAUDE_CONFIG_DIR`, `GROK_HOME`, `COPILOT_HOME`, `QWEN_HOME`, and
`HERMES_HOME` overrides are honored. Gemini uses `$GEMINI_CLI_HOME/.gemini/`
when `GEMINI_CLI_HOME` is set. With `CLAUDE_CONFIG_DIR`, Claude's file is
`.claude.json` inside that directory. omp follows `OMP_PROFILE`, `PI_PROFILE`,
`PI_CONFIG_DIR`, and `PI_CODING_AGENT_DIR`. Pi follows `PI_CODING_AGENT_DIR`.

## Opt into MCP skills and hooks

```bash
roborev agent skills install --mcp
roborev agent hook install --mcp
```

Hook installation with `--mcp` also installs the MCP configuration and bundled
MCP skills for each selected agent. For an existing daemon HTTP endpoint:

```bash
roborev agent hook install --agent codex --mcp --mcp-transport http --mcp-url http://127.0.0.1:7373/mcp
```

The HTTP URL also selects the hook's daemon and must use plain HTTP on a
loopback address supported by the daemon client. `--roborev-server` can
explicitly select a daemon for a stdio installation. Hook dry runs show the
final MCP configuration and planned skill directory. Claude MCP configuration is
resolved independently of a hook `--config` path, using its normal home or
`CLAUDE_CONFIG_DIR` location. `agent hook run --mcp` emits MCP instructions, and
`agent hook dump --mcp` prints hooks that pass that flag.

Skill updates preserve the installed mode unless `--mcp` or `--mcp=false` is
explicitly supplied. Use `roborev agent skills install --mcp=false` and
reinstall hooks without `--mcp` to return to CLI mode. Existing MCP
registrations remain. Review creation still uses the CLI; no MCP tool starts a
review. Missing MCP tools produce a connection error rather than silently
switching the skill back to CLI reads.

## Stdio

`roborev mcp serve` speaks MCP over stdin and stdout and reads from the daemon
through its HTTP API. Without `--server`, the discovered daemon is started when
needed. Diagnostics go to stderr so stdout carries only protocol messages.

Configure it as a command-based server in your MCP client:

```json
{
  "mcpServers": {
    "roborev": {
      "command": "roborev",
      "args": ["mcp", "serve"]
    }
  }
}
```

For Claude Code:

```bash
claude mcp add roborev -- roborev mcp serve
```

The `--server` global flag is honored, so a client can target a specific daemon
address with `roborev --server 127.0.0.1:7373 mcp serve`. An explicitly selected
daemon is only probed: it must already be running and match the CLI version, and
nothing is started for it.

## Streamable HTTP

The daemon can serve the same tools at `/mcp` on its API listener. Enable it in
the global configuration and restart the daemon:

```toml
[mcp]
enabled = true
```

With the default `server_addr` the endpoint is `http://127.0.0.1:7373/mcp`. The
daemon only listens on loopback. If a daemon auth key source is configured,
`/mcp` requires `Authorization: Bearer <key>` on every request, like the other
daemon APIs. Without it, clients receive HTTP 401. Use stdio with the
installers, or configure that header manually in an MCP client that supports it.
See [Daemon authentication](/docs/configuration/#daemon-authentication) for key
setup and rotation. With `[daemon_tls]` configured, the endpoint uses `https://`
and the MCP client must present a client certificate. When the daemon listens on
a Unix domain socket, most MCP clients cannot reach it over HTTP; use stdio
instead.

```json
{
  "mcpServers": {
    "roborev": {
      "type": "http",
      "url": "http://127.0.0.1:7373/mcp"
    }
  }
}
```

The HTTP transport runs in the daemon process and reads the database directly.
The stdio transport is a separate process that talks to the daemon over HTTP, so
it never opens the database itself.

## Discovering the HTTP listener

`roborev mcp status` lists daemons that currently serve the HTTP endpoint
without starting anything. Each entry reports the MCP URL and the daemon API
base URL it reads from, so a host that already selected a daemon can match the
listener to it. The daemon also advertises the same URL as `mcp_url` in its
`/api/ping` response.

```bash
roborev mcp status          # MCP http://127.0.0.1:7373/mcp (pid 4242, daemon http://127.0.0.1:7373)
roborev mcp status --json   # [{"pid":4242,"transport":"http","url":"http://127.0.0.1:7373/mcp","backend_url":"http://127.0.0.1:7373"}]
```

The JSON form is an array, empty when no daemon has `[mcp]` enabled.

## Tools

`TestRegisteredToolsAndGuidance` enforces a 30,000-byte coarse guard on the tool
catalog. Budget increases require an explicit reviewed edit.

| Tool | Purpose |
|------|---------|
| `roborev_skills` | List bundled how-to guides, or read one by its exact `name` |
| `roborev_add_comment` | Add a comment with `job_id`, `commenter`, and `comment` |
| `roborev_close_review` | Close an existing review by `job_id` |
| `roborev_snooze` | Snooze or resume reminders using `repo_path`, `worktree_path`, `branch`, `enabled`, and an RFC3339 `snoozed_until` when enabled. `worktree_path` can be any directory in the checkout |
| `roborev_complete_fix` | Complete the exact `fix_session_id` UUID supplied by Agent Hook |
| `roborev_status` | Daemon version, queue counts, and worker usage |
| `roborev_list_repos` | Tracked repositories with job counts; returns the `root_path` used by other tools |
| `roborev_list_branches` | Branches with job counts for one repository |
| `roborev_list_jobs` | Review jobs (metadata only) filtered by repository, branch, status, job type, or closed state, with cursor paging |
| `roborev_get_review` | Full review or analysis output, verdict, and finding counts for a job id, or the latest review of a commit SHA |
| `roborev_list_comments` | Developer responses attached to a review |
| `roborev_get_job_output` | The last lines of the agent's streamed output for a job, at most 2,000, with the size of the daemon's retained snapshot |
| `roborev_search_reviews` | Search completed review history by text or meaning, globally or with repository, branch, time, verdict, and state filters |

For `roborev_list_jobs`, `repo_path` can point anywhere inside a registered
checkout or linked worktree; unknown paths return `not_found`. Relative paths
return `invalid_argument`; omit `repo_path` to list every repository.

By default, `roborev_list_jobs` shows each panel's synthesis job. Pass its
`panel_run_uuid` as `panel_run` to list that run's synthesis job and members, or
set `include_panel_members` to `true` to include members across runs. Member
rows include `panel_member_name` and `non_voting`. Pass a member's `id` as
`job_id` to `roborev_get_review` to read its individual review.

Job listings omit prompts and diffs. Review results omit the prompt and return
`verdict` as `pass`, `fail`, or empty when no verdict exists yet. For a panel
member, `roborev_get_review` also returns a top-level `synthesis_job_id` naming
its run's synthesis parent; comment on and close the parent rather than the
member. A skipped job has no review and no verdict; its job row carries
`skip_reason`, such as every changed file being excluded.

For a panel review, `roborev_get_review` also returns `panel_members`: each
reviewer's `job_id`, name, agent, model, review type, status, verdict, finding
counts, and `non_voting` flag. The list is present while synthesis is still
pending, so you can read finished members early.

`roborev_get_review` returns `review_state` as `pending`, `not_queued`,
`failed`, `canceled`, or `skipped` with a note when a job has no output.
`web_url` appears only when the daemon has a browser listener. An unknown
`job_id` returns `not_found`.

Every tool declares its read-only, destructive, idempotent, and open-world
hints. Reads are non-destructive and idempotent. Search is open-world because
semantic and hybrid modes can send the query to the configured embedding
provider; the other tools operate on the daemon's data. Adding a comment is
additive and non-idempotent. Closing reviews and changing snoozes update
existing state and timestamps, so they are conservatively non-idempotent.
Completing an exact fix session removes it and is idempotent. These hints help
clients classify calls; they do not authorize them.

`roborev_search_reviews` accepts `query`, `mode`, `repo`, `branch`, `since`,
`verdict`, `state`, and `limit`. Search is global when `repo` is omitted. Use
`auto` for normal discovery, `lexical` for exact paths, identifiers, SHA
prefixes, or quoted errors, and `semantic` only when wording-independent
retrieval is specifically needed. Panel reviews are grouped into one result; the
returned `job_id` identifies the member whose content matched.

Search responses include `degraded`, `partial`, and `bounded` state plus mirror
and vector coverage. Fetch a matched review with `roborev_get_review`, then use
`roborev_list_comments` only when its responses are needed. See
[Review History Search](/docs/search/) for exact mode, freshness, privacy, and
coverage semantics.

Unfiltered, empty multi-word lexical results with complete coverage include an
`every_word_required` hint with `code` and `message`: “no review contains every
word; search again with fewer words”.

Review-data and bookkeeping errors are returned as tool errors with a stable
`code` of `not_found`, `invalid_argument`, `unavailable`, or `internal`.

## Read bundled skills

The server always exposes `roborev_skills` on both transports. No local skill
installation is needed to discover or read its bundled guidance:

```text
roborev_skills {}
roborev_skills {"name":"workflow"}
roborev_skills {"name":"roborev-fix"}
```

roborev 0.76.0 and 0.77.0 named this tool `roborev.skills`. Use `roborev_skills`
in saved prompts and tool allowlists.

The catalog lists `name`, `title`, and `summary` for `workflow` and the thirteen
shipped `roborev-*` skills. A named read returns the authored Markdown with its
MCP adaptations as text content; structured content contains only the selected
catalog entry. The workflow guide maps CLI operations to the actual MCP tools
and explains which steps still need local CLI, Git, or code access.

Names are exact and case-sensitive. Empty, null, unknown, or path-like names,
wrong argument types, and extra fields return a tool error with guidance to list
the available guides. This tool reads only shipped allowlisted guides. It does
not load arbitrary files or execute a skill. Reading a guide does not satisfy
its explicit invocation requirement or change a hook's supplied review scope.

## Guidance resource

The server publishes a `roborev://mcp/guidance` Markdown resource describing the
recommended call order: status, search, exact review detail, then responses as
needed. The same text is available through `roborev_skills {"name":"workflow"}`.

## Review links

Job listings and review results include `web_url` when the daemon has a browser
listener. Use that URL when linking to a review. It includes the daemon's public
browser origin and configured base path. The same field appears in
`roborev job list --json` and `roborev job show --json`.

Review IDs are local to a daemon. Do not construct a link using another daemon's
origin. When the browser listener is disabled, `web_url` is omitted.
