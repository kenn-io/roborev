---
title: Supported Agents
description: AI agents supported by roborev
---

roborev supports multiple AI coding agents and auto-detects which ones are
installed.

## Supported Agents

| Agent | CLI Command | Install |
|-------|-------------|---------|
| Codex | `codex` | `npm install -g @openai/codex` |
| Claude Code | `claude` | `npm install -g @anthropic-ai/claude-code` |
| Gemini | `agy` or `gemini` | `curl -fsSL https://antigravity.google/cli/install.sh \| bash` (preferred) or `npm install -g @google/gemini-cli` |
| Copilot | `copilot` | `npm install -g @github/copilot` |
| Cursor | `agent` | See [cursor.com/cli](https://cursor.com/cli) |
| OpenCode | `opencode` | `npm install -g opencode-ai@latest` ([anomalyco/opencode](https://github.com/anomalyco/opencode)) |
| Droid | `droid` | See [factory.ai](https://factory.ai/) |
| Kilo | `kilo` | `npm install -g @kilocode/cli` |
| Kiro | `kiro-cli` | See [kiro.dev](https://kiro.dev/) |
| Pi | `pi` | `npm install -g @mariozechner/pi-coding-agent` |
| Grok Build | `grok` | `curl -fsSL https://x.ai/cli/install.sh \| bash` ([x.ai/cli](https://x.ai/cli)) |
| Muse Code | `muse` | `curl -fsSL https://dev.meta.ai/install.sh \| sh` ([Meta installation guide](https://dev.meta.ai/docs/overview)) |
| omp | `omp` | `curl -fsSL https://omp.sh/install \| sh` ([can1357/oh-my-pi](https://github.com/can1357/oh-my-pi)) |

For Claude Code, Codex, and Copilot, roborev checks the resolved executable's
path, size, and modification time before reusing cached CLI capabilities. When
an upgrade changes any of these, the next capability check refreshes the
supported flags without a daemon restart.

## Auto-Detection

roborev auto-detects installed agents and falls back in this order:

1. Codex
1. Claude Code
1. Gemini
1. Copilot
1. OpenCode
1. Cursor
1. Kiro
1. Kilo
1. Droid
1. Pi
1. Grok Build
1. Muse Code
1. omp

The first available agent is used unless you specify one explicitly.

## Specifying an Agent

### Per-Command

```bash
roborev review --agent claude-code <sha>
roborev run --agent codex "Explain this code"
roborev refine --agent gemini
```

### Per-Repository

```toml
# .roborev.toml
agent = "claude-code"
```

### Global Default

```toml
# ~/.roborev/config.toml
default_agent = "codex"
```

## Model Selection

You can override the default model for any agent using the `--model` flag:

```bash
roborev review --model gpt-4.1 <sha>
roborev refine --model claude-sonnet-4-20250514
```

### Model Format by Agent

| Agent | Model Format | Example |
|-------|--------------|---------|
| Codex | OpenAI model name | `gpt-4.1`, `o3-mini` |
| Claude Code | Anthropic model name | `claude-sonnet-4-20250514`, `claude-opus-4-20250514` |
| Gemini | Google model name | `gemini-2.5-pro`, `gemini-2.5-flash` |
| Copilot | OpenAI model name | `gpt-4.1` |
| Cursor | Model name | `claude-sonnet-4-20250514`, `gpt-4.1` |
| OpenCode | `provider/model` | `anthropic/claude-sonnet-4-20250514`, `openai/gpt-4.1` |
| Droid | Factory model ID, passed as `droid exec -m` | `claude-opus-5-5`, `custom:My-Model-0` |
| Kilo | `provider/model` | `anthropic/claude-sonnet-4-20250514`, `openai/gpt-4.1` |
| Kiro | Model name | (see Kiro docs) |
| Pi | Model name | `claude-sonnet-4-20250514`, `gpt-4.1` |
| Grok Build | xAI model ID | `grok-4.5` (see [x.ai/cli](https://x.ai/cli)) |
| Muse Code | Meta model ID | `muse-spark-1.3` |
| omp | Model name, or `provider/model` for an exact match | `claude-sonnet-4-5`, `anthropic/claude-sonnet-4-5` |

### Configuration

Set a default model globally or per-repository:

```toml
# ~/.roborev/config.toml
default_model = "claude-sonnet-4-20250514"
```

```toml
# .roborev.toml
model = "gpt-4.1"  # Override for this repo
```

Model resolution priority: CLI flag > per-repo config > global config > agent
default.

A workflow model such as `review_model` goes only to the agent its workflow
selects. If you pick another agent with `--agent` and pass no `--model`, roborev
skips that workflow model. The generic `model` or `default_model` still applies
when you pick the default agent; any other agent runs on its own default model.
See
[Workflow-Specific Agent and Model](/docs/configuration/#workflow-specific-agent-and-model).

## Strict Claude Code Reviews

A custom review type with `tools.mode = "read-only"` runs as a strict review.
Claude Code is the only agent that supports strict reviews; other agents fail
before the review starts.

A strict review starts a fresh, locked-down Claude session:

- Only the built-in `Read`, `Glob`, and `Grep` tools are loaded, plus
    `StructuredOutput` for schema output.
- User, project, and local Claude settings are not loaded, so their hooks,
    plugins, and permission rules cannot add tools. Managed settings still
    apply.
- To keep gateway, Bedrock, Vertex, and Foundry setups working, roborev copies
    only the `env`, `apiKeyHelper`, `awsAuthRefresh`, `awsCredentialExport`,
    `gcpAuthRefresh`, `forceLoginMethod`, `forceLoginOrgUUID`, and
    `modelOverrides` keys from your user settings file
    (`$CLAUDE_CONFIG_DIR/settings.json` or `~/.claude/settings.json`) into a
    private settings file for the review. Hooks, permissions, and plugins are
    never loaded.
- MCP servers come only from a private config file that roborev writes for the
    review and deletes afterwards. It lists only the servers the review was
    granted, and only the granted tools are allowed.
- Permissions use `dontAsk` mode with no prompts. Slash commands are disabled.
- The session never resumes an earlier session, is not saved, and is never
    reused by a later review.

Before trusting the output, roborev checks Claude's startup report. If it shows
a different tool set, a different permission mode, a missing or unconnected
granted server, a missing granted tool, or any other MCP server, roborev stops
Claude and fails the review. If the installed Claude Code CLI lacks a required
flag, the review fails with an upgrade error instead of running.

## Routing Claude Code to a Proxy

The `claude-code` agent accepts a model spec of the form `<model>@<base_url>`.
When `<base_url>` starts with `http://` or `https://`, roborev points Claude
Code at that endpoint and pins all tier aliases (Opus, Sonnet, Haiku, subagent)
to the given model. This lets you use local runtimes (Ollama, LM Studio) or
gateways (LiteLLM, OpenRouter) that expose an Anthropic-compatible API.

```toml
# .roborev.toml: local Ollama for reviews, real Anthropic for fixes
agent = "claude-code"
review_model = "glm-5.1:cloud@http://127.0.0.1:11434"
fix_model    = "sonnet"
```

Or per invocation:

```bash
roborev review --model 'glm-5.1:cloud@http://127.0.0.1:11434'
```

A bare proxy spec (`@http://...` with no model) is rejected with an error. The
full URL (including any path or query string) is forwarded as-is to
`ANTHROPIC_BASE_URL`, so include the path your gateway expects. For example,
LiteLLM typically wants a trailing `/v1`, while Ollama wants no path.

### Proxy Authentication

Set `ROBOREV_CLAUDE_PROXY_TOKEN` in your environment to forward a bearer token
to the proxy as `ANTHROPIC_AUTH_TOKEN`. If unset, roborev sends a placeholder
token, which is sufficient for gateways that do not validate the header (such as
Ollama).

roborev does not forward `anthropic_api_key` (or `ANTHROPIC_API_KEY`) to proxy
endpoints. Doing so would leak a real Anthropic credential to arbitrary third
parties.

### URL Restrictions

- Proxy URLs must not embed `user:pass@` credentials. Use
    `ROBOREV_CLAUDE_PROXY_TOKEN` instead.
- `http://` is only accepted for loopback hosts (`127.0.0.1`, `::1`,
    `localhost`), so plaintext tokens can't be sent over the wire. Use
    `https://` for remote proxies.

### Environment Behavior

!!! warning

    As of 0.52, the `claude-code` agent always strips the following variables from
    the child process environment: `ANTHROPIC_API_KEY`, `ANTHROPIC_BASE_URL`,
    `ANTHROPIC_AUTH_TOKEN`, `ANTHROPIC_DEFAULT_OPUS_MODEL`,
    `ANTHROPIC_DEFAULT_SONNET_MODEL`, `ANTHROPIC_DEFAULT_HAIKU_MODEL`, and
    `CLAUDE_CODE_SUBAGENT_MODEL`. If you previously routed Claude Code by exporting
    these in your shell, switch to the `<model>@<base_url>` spec, or configure
    `anthropic_api_key` in `~/.roborev/config.toml` for native (non-proxy) mode.
    roborev re-injects the configured key rather than inheriting from the operator's
    shell.

## Gemini: Antigravity vs Legacy CLI

The Gemini agent works with either the Antigravity `agy` CLI or the legacy
`gemini` CLI. Google has deprecated the legacy CLI, so roborev prefers `agy`
when both are installed and falls back to `gemini` otherwise.

```bash
# Preferred: Antigravity CLI
curl -fsSL https://antigravity.google/cli/install.sh | bash

# Legacy CLI (still supported)
npm install -g @google/gemini-cli
```

Antigravity runs in print mode. Roborev probes `agy --version` and checks the
prompt size to choose the transport. Version 1.1.1 and newer receive prompts
through `--prompt` when the text fits within the platform's command-line size
limit. Other prompts use standard input, with a bare `--print` flag on older
versions. Review jobs omit both `--sandbox` and
`--dangerously-skip-permissions`; agentic jobs use
`--dangerously-skip-permissions`. Omitting `--sandbox` is intentional because
agy's print-mode sandbox can deny the read-only workspace probes that reviews
need.

Since
[agy 1.1.3](https://github.com/google-antigravity/antigravity-cli/releases/tag/1.1.3),
print mode soft-denies tool calls that would need a permission confirmation
instead of silently auto-approving them. A review can hit this on the model's
first tool call, usually a file read or terminal command. In that case, `agy`
exits successfully without producing a review. Roborev marks the job failed,
retries it, then uses a configured backup agent if one is available.

**agy 1.6.5 and later.** Roborev passes the permissions for each non-agentic
review through `--settings`, which applies to that run only. It does not change
`~/.gemini/antigravity-cli/settings.json`:

```json
{
  "permissions": {
    "allow": ["read_file(*)"],
    "deny": ["command(*)", "write_file(*)", "execute_url(*)", "mcp(*)"]
  }
}
```

The review uses agy's own file tools and cannot run shell commands, write files,
or call MCP tools, even if your saved settings allow them. Roborev adds your
saved permission rules to this object, because agy would otherwise ignore them
for the run. Your own `deny` and `ask` rules therefore still apply. If roborev
cannot parse the saved settings file, the review fails with the parse error.
These versions also support [rebuttals](../guides/responding-to-reviews.md).

Earlier roborev releases added allow-rules to the saved file. Roborev does not
remove them. If you did not add them yourself, you can delete the rules listed
below.

**Older agy versions.** Before each non-agentic review, roborev merges these
allow-rules into `~/.gemini/antigravity-cli/settings.json`:

```json
{
  "permissions": {
    "allow": [
      "read_file(*)",
      "command(pwd)",
      "command(wc)",
      "command(ls)",
      "command(cat)",
      "command(head)",
      "command(tail)",
      "command(stat)",
      "command(file)"
    ]
  }
}
```

Roborev preserves existing settings and allow entries, appending only missing
rules. `read_file(*)` is the rule that matters: agy's native read tools (view
file, search, list directory) do the real work of a review once file reads are
allowed. The `command` rules keep inspect commands from aborting the run.

These rules apply to every `agy` session. Command targets use prefix matching,
as described in the
[agy permissions docs](https://antigravity.google/docs/cli-permissions). Treat
any `command(...)` rule as broad shell authority rather than a read-only grant.
The `read_file(*)` rule also applies globally and auto-approves reads of any
path on the system. Narrow its target to your source roots if necessary. Review
jobs run without agy's OS-level `--sandbox`, so these command permissions are
not confined to agy's scratch directory. Avoid `command(*)` and
`unsandboxed(*)`, which broaden permission scope further. Agentic jobs are
unaffected by this merge because `--dangerously-skip-permissions` auto-approves
all tools.

To stop the automatic settings merge, upgrade `agy` to 1.6.5 or later. You can
also pin the legacy CLI with `gemini_cmd = "gemini"` in your config, or choose
another agent.

A configured model reaches `agy` as `--model`. Use the names `agy models` lists,
such as `gemini-4-neon-high`, which include the thinking level. The built-in
default model belongs to the legacy CLI, so roborev sends `--model` to `agy`
only when you configure one. Print mode before agy 1.1.10 ignores `--model`, so
roborev fails the review there instead of running the wrong model.

Reviews on `agy` 1.1.8 and later return the review JSON through `--json-schema`,
the same way Claude Code and Grok do, so the Gemini agent can run
[custom review types](../advanced/custom-review-types.md) when it resolves to
`agy`. The legacy `gemini` CLI has no schema option: it runs built-in review
types and cannot run custom ones. `roborev config validate` reports a custom
type, panel member, or CI review that would resolve to it. A Gemini backup agent
that is not installed counts as `agy` when `gemini_cmd` names `agy`.

## Pi Structured Output

Pi requires the JSON schema output extension for all review types and for
classification, which decides whether a change needs an automatic design review.
The default extension source is `npm:@nqbao/pi-json-schema@0.1.1`.

Install the default extension in Pi:

```bash
pi install npm:@nqbao/pi-json-schema
```

When your global Pi settings or the repository's `.pi/settings.json` install
that npm package, at any version, reviews use the installed copy. Loading a
second copy would make Pi exit with a flag conflict. Otherwise roborev passes
the configured extension source explicitly. Classifier jobs and planning runs
turn off other extensions, so they always pass it explicitly. Installing it in
Pi makes setup visible in `pi list` and avoids runtime package-fetch surprises
in offline or locked-down environments.

Override the extension source in global config if you vendor or mirror it:

```toml
[agent.pi]
jsonschemaextension = "/opt/roborev/pi-json-schema/index.ts"
```

If the selected Pi model is registered by another extension, pass that extension
explicitly on every Pi launch:

```toml
[agent.pi]
launch_args = ["--extension", "npm:@example/pi-provider"]
```

See [Pi Classifier Options](/docs/configuration/#pi-classifier-options) for
argument ordering and tokenization details.

Pi exits successfully even when the model provider rejects a request. roborev
reads Pi's event stream and reports the provider's error message as the job
error. Some providers reject image input for text-only models; Pi sends an image
when the reviewer reads an image file. Amazon Bedrock reports this as
`This model doesn't support the image field`. roborev treats that error as
permanent: the job goes to the backup agent, or fails, without retries.

## Agentic Support

Agents run in review mode by default and in agentic mode when a job may edit
files and run commands. This table shows what roborev passes to each agent in
both modes:

| Agent | Review mode | Agentic mode |
|-------|-------------|--------------|
| Codex | `--sandbox read-only`, with Codex hooks off | `--dangerously-bypass-approvals-and-sandbox` |
| Claude Code | Loads only `Read`, `Glob`, and `Grep` | `--dangerously-skip-permissions` |
| Gemini (Antigravity) | `--settings` that allows file reads and denies commands, writes, and MCP (agy 1.6.5 or later); see [permissions](#gemini-antigravity-vs-legacy-cli) | `--dangerously-skip-permissions` |
| Gemini (legacy) | `--approval-mode plan` | `--approval-mode yolo` |
| Copilot | `--allow-all-tools`, with `--deny-tool` for file writes, `rm`, and `git push`, `commit`, `checkout`, `reset`, `rebase`, `merge`, `stash`, and `clean` | `--allow-all-tools` |
| Cursor | `--mode plan` | `--force` |
| OpenCode | No permission flags | No permission flags |
| Droid | `--auto low`, which permits file edits | `--auto medium` |
| Kilo | No permission flags | `--auto` |
| Kiro | No permission flags | `--trust-all-tools` |
| Pi | `--tools read,grep,find,ls`, plus `json_output` for structured reviews; see [Pi](#pi) | No tool limits |
| Grok Build | Layered read-only limits; see [Grok Build](#review-vs-agentic-launch-lines) | `--always-approve` |
| Muse Code | Allows only `read_file` and `search` | `--yolo` |
| omp | Allows only `read`, `grep`, and `glob` | `--approval-mode yolo` |

With `disable_codex_sandbox = true`, Codex reviews also run with
`--dangerously-bypass-approvals-and-sandbox`. Copilot versions without
`--allow-all-tools` get no permission flags in either mode.

ACP agents aren't in the table because their permissions come from the modes in
their own `[acp.<name>]` configuration; see
[ACP modes](/docs/advanced/acp/#modes).

See [Custom Tasks & Agentic Mode](/docs/advanced/custom-tasks/) for details on
review vs agentic modes.

## Sandboxed Codex runs

The Codex backend can run agentic jobs inside nono. This is an internal API for
callers that supply a job directory, read-only paths, an explicit environment, a
memory cap in bytes, and a host Codex login file. The CI checker uses this API
when
[`ci.check` is enabled](/docs/integrations/github/#checking-findings-before-posting),
and CI reviewers and synthesis use it when
[`ci.sandbox_reviews` is enabled](/docs/integrations/github/#sandboxing-ci-reviews).

The job can write its work directory and read the caller's read-only paths plus
nono's default system paths. Keep the Git directory outside the work directory
and grant it read access, so commands can inspect history while commits and
local configuration changes fail. Put temporary files and writable caches inside
the work directory too. Give nono a job-private, disposable `HOME` outside the
work directory for its session state. nono refuses grants that overlap this
state directory.

Grant read access to the Codex launcher and its runtime files, including any
symlink targets. Codex runs through the absolute launcher path the caller
supplies, preserving its invocation name.

Host requirements:

- Linux x86_64.
- nono 0.80.0 on PATH, using the x86_64-gnu release binary with SHA-256
    `e02d003d52b3f65e8c75358eb73e339ad952a2876529047e61183b46eff1287d`.
- A systemd user manager reachable through `XDG_RUNTIME_DIR` and, when needed,
    `DBUS_SESSION_BUS_ADDRESS`. Each run uses a scope with the caller's
    `MemoryMax` and `MemorySwapMax=0`.
- A Codex login file with a ChatGPT login or an OpenAI API key, by default in
    the host's `CODEX_HOME` or `~/.codex`.
- `/bin/sh` for the scope launcher.
- Bash, cat, touch, and rm under `/bin`, plus `/usr/bin/python3`, for the
    self-check.

Before each run, roborev verifies nono's checksum and runs a probe under the
same policy. The probe checks work-directory writes, secret reads, network
access, environment filtering, and access to the user D-Bus. Any mismatch or
unenforceable policy stops the run before Codex starts.

Codex runs in agentic mode with a private `CODEX_HOME`. By default, it is inside
the job directory. When log retention is enabled, it is inside the configured
log directory. Its provider uses nono's credential route. The nono supervisor
reads the host login on demand and injects its access token or API key into
model requests. The job sees only a placeholder key and a loopback URL. Only
`POST /responses` to the Codex upstream goes out. The configuration file
contains provider settings. Web search is disabled. The host login and user
D-Bus stay outside the sandbox. Planning refuses this agentic mode.

Tests that start a loopback server, such as `httptest.NewServer`, fail inside
this sandbox. Run `make test-sandbox-integration` with nono and Codex on PATH to
exercise the policy with real binaries and a local stand-in Responses server. On
Linux x86_64, `mise install` in a roborev checkout installs the pinned nono.

## Pi

Non-agentic Pi reviews use a positive read-only tool allowlist:

```bash
pi -p --mode json --tools read,grep,find,ls
```

Structured reviews also allow the `json_output` tool registered by the
configured JSON schema extension. They cannot run commands or change files.
Agentic jobs and runs with `allow_unsafe_agents = true` omit the allowlist and
use Pi's default tools, including `bash`, `edit`, and `write`.

Roborev appends the managed allowlist after `[agent.pi].launch_args`, so a
duplicate `--tools` option in global configuration does not replace the review
restriction. Non-agentic Pi reviews also load a temporary containment extension
(`--extension`) that rejects `read`, `grep`, `find`, and `ls` calls whose paths
or symlinks resolve outside the review checkout.

### Agent environment inheritance

Agent subprocesses inherit the environment of the process that started the
daemon (such as an interactive shell when a command auto-starts the daemon),
minus stripped forge tokens, daemon secrets, and preload variables. To limit
inherited variables explicitly, set global `agent_env_allowlist` in
`~/.roborev/config.toml` (for example
`agent_env_allowlist = ["PATH", "HOME", "USER", "LANG", "TMPDIR", "TERM"]`
plus any provider API key variable your agent requires).

## Muse Code

[Muse Code](https://dev.meta.ai/docs/muse-code) runs headlessly with
`muse exec`. Authenticate with `muse login` or set `META_API_KEY`. Set
`muse_cmd` in global config to use a custom binary path. Auto-detection uses the
bare `muse` binary name, so another program with that name on `PATH` can be
selected.

Requires Muse Code 1.4.10 or later; the flags were verified against 1.4.10.

Reviews and planning pass `-c 'run.toolset=["read_file","search"]'` to allow
only native file reads and searches, excluding write, shell, web, MCP, and
workflow tools regardless of saved Muse permissions. Reviews and planning don't
start MCP servers. Fix and refine pass `--yolo`. Setting
`allow_unsafe_agents = true` also enables that mode for reviews. Planning always
uses the read-only allowlist. Reviews and planning also pass `-c 'hooks={}'` and
`-c managed_hooks_path=null` to clear user and managed hooks for the run.
Reviews and planning set `HOME` and `USERPROFILE` to one temporary home, with
private `XDG_CONFIG_HOME`, `XDG_DATA_HOME`, `XDG_CACHE_HOME`, and temp
(`TMPDIR`, `TMP`, `TEMP`) directories under it. Muse's `auth.json` is copied,
and a login Muse renews during the run is saved back if the original credentials
are unchanged and no other Muse process holds the login lock. Its
`settings.json` is copied with `mcpServers` and `mcp_servers` removed; only
settings schema version 1 is accepted. Saved workspace trust and installed user
plugins are excluded, so trusted project `.muse/hooks.json` hooks and user
plugin hooks don't run. The `--no-foreign-personal-context` flag also excludes
foreign personal rules and skills, including configured foreign roots. Muse's
bundled plugins remain available. Agentic runs inherit your environment and
plugins.

The private home has only been verified on Linux; macOS Muse normally stores
login credentials in Keychain. If a macOS review can't find saved credentials,
set `META_API_KEY`, which reviews inherit.

Muse has no session resume or rebuttal support. Muse has no structured-output
(schema) review or classification support.

roborev always passes `--contributor-mode off` to turn off Muse's subscription
Contributor mode for the run. On pay-as-you-go, the tier follows the model name.
Muse 1.4.10 defaults to `muse-spark-1.3-contributor`, so set
`model = "muse-spark-1.3"` in roborev to keep pay-as-you-go reviews off that
tier. roborev passes `--model` only when it has a model configured; otherwise,
Muse uses its own model settings.

## omp

[omp](https://github.com/can1357/oh-my-pi) (oh-my-pi) is a fork of Pi with its
own tools, flags, and session store, so roborev runs it as a separate agent. Set
`omp_cmd` in global config to a command name on `PATH` or an absolute path. The
flags were verified against omp 19.5.1.

roborev starts omp in a temporary directory of its own, which holds at most the
output schema, and passes `--cwd` with the repository. omp loads the `.env` in
the directory it starts in, so a repository's `.env` can't set omp's provider
keys or base URLs. Tools, sessions, and context files such as `AGENTS.md` still
use the repository. Put provider settings in the daemon's environment or in
`~/.omp/agent/.env`. A version manager shim also resolves omp from the temporary
directory, so an omp version pinned inside the repository doesn't apply.

Reviews and planning run omp with a read-only tool allowlist:

```bash
omp -p --mode json --tools read,grep,glob --no-tools --approval-mode always-ask
```

- `--tools read,grep,glob` names the built-in tools the run may use. omp has no
    `ls` tool, and its `find` tool is a semantic search that calls a second
    model, so `glob` takes their place.
- `--no-tools` leaves out MCP, extension, custom, and memory tools, and stops
    extensions and LSP from loading.
- `--approval-mode always-ask` refuses every tool call that needs approval, such
    as a `read` of an `ssh://` path, because print mode has nobody to answer the
    prompt.

Reviews, rebuttals, and classification need omp 19.5.1 or later. Planning and
other read-only runs, such as `roborev run` tasks and `roborev analyze`, need
omp 19.2.0 or later. roborev checks `omp --version` before each run and fails it
on an older release:

- 19.2.0 is the first release whose `--no-tools` leaves out MCP, extension, and
    custom tools. Earlier releases accept the flag but still add them.
- 19.5.1 is the first release with `--output-schema`, which roborev needs for
    every review, including built-in review types.

Fix and refine use omp's default tools with `--approval-mode yolo`, whatever
approval mode your omp settings choose. Per-tool `deny` rules and restricted
folders in those settings still apply. Setting `allow_unsafe_agents = true` also
enables that mode for reviews. Planning always uses the read-only allowlist.

roborev passes `--model` only when it has a model configured; otherwise, omp
uses its own default. omp matches a bare model name fuzzily; `provider/model`
matches exactly. Reasoning levels map to `--thinking`, and `standard` leaves
omp's default unchanged.

When omp stops a run early, roborev reports why from omp's event stream: the
model provider's error message, or the reason for a cost cap or an abort. A job
that reaches omp's cost cap goes to the backup agent, or fails, without retries.

roborev refuses to run omp on untrusted checkouts; see
[Agent configuration in the pull request](/docs/integrations/github/#agent-configuration-in-the-pull-request).

### omp Structured Output

omp returns reviews, rebuttal assessments, and classifier decisions as JSON that
matches roborev's schema, so it can run
[custom review types](../advanced/custom-review-types.md) and serve as
`classify_agent`. roborev writes the schema to a file and passes it with
`--output-schema`:

- Reviews and rebuttals keep the review flags above, plus the `yield` tool that
    returns the result. A read-only review or a rebuttal still has only `read`,
    `grep`, and `glob` besides `yield`.
- Classification runs `--no-tools` without `--tools`, so `yield` is the only
    tool, and `--no-session`, so the turn saves no session.
- Agentic schema reviews (`--agentic` or `allow_unsafe_agents`) also pass
    `--wait-async`. omp then waits for the background jobs and subagents it
    started even when your `async.printWake` setting is off, where it would
    otherwise exit with status 4. It also waits for background shell jobs that
    have their own timeout, which omp otherwise only watches, so the model gets
    their output. The job timeout bounds the wait.

roborev reads the result from the last successful `yield` call in omp's event
stream and accepts it only when omp exits with status 0. A run fails when omp
exits with status 4, which means it has no valid result, or when the model sent
its result in sections: omp assembles sections only in its text output, which
roborev does not read.

omp resumes sessions with `--resume`. roborev uses this for branch session
reuse, `roborev fix` (its commit retry and `--resume` across calls), and
rebuttals.

For branch session reuse and `roborev fix`, roborev starts a fresh omp session
instead of resuming when either of these holds:

- The session was recorded in another checkout. omp resumes a session in the
    directory where it was recorded and ignores `--cwd`, so resuming would run
    omp in that other directory.
- The session file is not in omp's default session store: `PI_CODING_AGENT_DIR`
    when set, otherwise `$XDG_DATA_HOME/omp` on Linux and macOS once omp has
    moved its data there, otherwise `~/.omp/agent`. This happens when omp keeps
    its sessions elsewhere, such as with an omp profile or `PI_CONFIG_DIR`.

A rebuttal must continue the review's own session, so roborev refuses it with a
400 error in either case, before saving your explanation or queuing a job.
`roborev fix --resume` prints one warning that omp cannot resume the session and
runs a fresh session.

## Grok Build

[Grok Build](https://x.ai/cli) (`grok`) is xAI's coding agent
([source](https://github.com/xai-org/grok-build)). roborev drives it in
**headless mode** — the same one-shot CommandAgent pattern as Claude Code and
Codex — not the long-lived ACP stdio server.

```bash
# Install
curl -fsSL https://x.ai/cli/install.sh | bash
grok login   # or set XAI_API_KEY

# Use as a first-class agent
roborev review --agent grok HEAD
roborev config set agent grok
```

Alias `grok-build` resolves to `grok`. Override the binary path with `grok_cmd`
in config when `grok` is not on `PATH`.

### Review vs agentic launch lines

Non-agentic review is **layered**, not absolute "all tools disabled":

1. `--sandbox read-only` — OS-level filesystem/network sandbox (see
    [Sandbox profile](#sandbox-profile) to choose another profile)
1. `--deny Edit` — Grok permission rule that blocks file edits and writes, even
    under a sandbox profile that permits writes
1. `--tools <reads and shell>` — positive built-in allowlist: `read_file`,
    `grep`, `list_dir`, and the shell tools (`run_terminal_cmd`,
    `run_terminal_command`, `bash`, and their background-output and kill
    tools). The shell lets reviews run commands such as `git log` for context
1. `--disallowed-tools <mutating + MCP meta>` — closes residual MCP
    `search_tool`/`use_tool` and other mutating defaults that can outlive the
    allowlist alone
1. `--no-subagents` and `--disable-web-search`

```bash
grok --no-auto-update --output-format streaming-json \
  --sandbox read-only --deny Edit --tools <reads and shell> \
  --disallowed-tools <mutating defaults including search_tool,use_tool,...> \
  --no-subagents --disable-web-search \
  [--model <id>] [--reasoning-effort <level>] [--resume <id>] \
  --prompt-file <path>
```

Agentic mode (`roborev fix` / `allow_unsafe_agents` / job `agentic`):

```bash
grok --no-auto-update --output-format streaming-json --always-approve \
  [--model <id>] [--reasoning-effort <level>] [--resume <id>] \
  --prompt-file <path>
```

### Sandbox profile

Grok's `read-only` and `strict` sandbox profiles hide container runtime sockets
such as `/var/run/docker.sock` from the agent. If one of those sockets is a
symlink, Grok refuses to start instead of hiding the link's target. OrbStack
sets up `/var/run/docker.sock` this way, so non-agentic Grok reviews fail with
an error like:

```text
could not resolve runtime-socket deny path /var/run/docker.sock: endpoint is a symlink
... Refusing to start with its protections missing.
```

Grok has no flag to skip that socket check. When no profile is configured,
roborev detects the refusal, logs a warning, and retries the run once under the
`workspace` profile.

To choose the profile yourself, set it under `[agent.grok]` in
`~/.roborev/config.toml`. roborev uses an explicit profile as-is: if Grok
refuses it, the job fails with a hint instead of retrying.

```toml
[agent.grok]
sandbox = "workspace"
```

| Profile | What changes compared with `read-only` |
|---------|----------------------------------------|
| `read-only` (default) | Nothing. Grok refuses to start when a masked container runtime socket is a symlink |
| `workspace` | The repository becomes writable at the OS level, and shell commands may use the network. Writes elsewhere stay blocked. `--deny Edit` still blocks edit tools, and Grok applies it to shell commands that write to a file, such as `echo x > file` |
| Custom profile | Whatever `~/.grok/sandbox.toml` defines. For example, `extends = "read-only"` with `restrict_network = false` keeps the filesystem read-only and skips the socket check |
| `off` | No OS sandbox |

The profile applies only to non-agentic reviews and classification. The other
review restrictions stay in place under every profile: the `--deny Edit`
permission rule, the read and shell tool allowlist, the denylist,
`--no-subagents`, and `--disable-web-search`. Agentic runs pass neither
`--sandbox` nor `--deny Edit`.

`[agent.grok]` is global-only, so a repository's `.roborev.toml` cannot loosen
the sandbox.

Legacy reasoning mapping: `maximum` → `max`, `thorough` → `high`, `fast` →
`low`. Standard leaves Grok's default effort. Exact `low`, `medium`, `high`,
`xhigh`, and `max` values pass through unchanged.

Session resume uses Grok's `--resume` flag when a session ID is available (same
`SessionAgent` path as Claude/Codex).

### Classification (`SchemaAgent`)

Grok implements `SchemaAgent` for design-routing (`classify_agent = "grok"`) via
headless `--json-schema`. Classification uses **structural tool isolation** (not
absolute Claude-style deny-all equivalence):

- non-empty `--tools <seed>` (empty `--tools ""` is **not** used — Grok
    normalizes an empty CSV to "no override", leaving the default toolset)
- `--disallowed-tools` lists the seed plus every known default Grok Build tool
    and MCP meta (`search_tool`/`use_tool`); when both flags are set, the
    denylist wins on overlap
- `--sandbox read-only`, `--deny Edit`, `--no-subagents`, `--disable-web-search`
- `--max-turns 1`, `--no-memory`, `--no-plan`
- never `--always-approve`
- only Grok-validated `structuredOutput` is accepted; free-form `text` and
    `structuredOutputError` fail the classify call

Residual drift remains if Grok adds tools or aliases; re-validate the deny list
against the auditable pins in source (`grokToolsCLIVersion`, `grokToolsRepoRev`,
`grokToolsMonorepoRev`).

### Skills, hooks, and streaming

Install roborev skills into `~/.grok/skills` with `roborev agent skills install`
(full review/design/fix/refine/respond surface). Optional mid-session fix hooks:
`roborev agent hook install --agent grok`. Headless `streaming-json` events
(`text`, `thought`, `tool_call`, …) render through the shared TTY formatter.

### Cursor identity note

The official Grok installer also creates an `agent` symlink/copy. roborev
identifies Cursor via the `agent` command but rejects Grok's alias so a
Grok-only machine is not misdetected as Cursor (local availability and generated
GitHub Actions workflows both pin explicit agent names). Identity probes are
**prompt-safe**: they use only documented version flags (`--version` / `-v`) —
never positional prompts that Cursor would treat as an agent session — and treat
inconclusive results (timeout, crash, empty or oversize version output) as
unavailable rather than as Cursor. Probes are bounded (context deadline plus a
short `WaitDelay` so orphan pipes cannot hang availability checks forever).

## ACP (Agent Client Protocol)

ACP lets you integrate any agent that speaks the
[Agent Client Protocol](https://zed.dev/acp), even if roborev doesn't have a
built-in adapter for it. Configure one or more named ACP agents in
`~/.roborev/config.toml`:

```toml
[acp.codex-acp]
command = "codex-acp"

[acp.goose]
command = "goose"
args = ["acp"]
disable_mode_negotiation = true
```

The subtable key supplies the suffix of the canonical agent identity, so these
entries can be selected with `--agent acp.codex-acp` and `--agent acp.goose`.

See the [Agent Client Protocol (ACP) guide](/docs/advanced/acp/) for setup
examples, the full configuration reference, mode negotiation, and
troubleshooting.

## See Also

- [Custom Tasks & Agentic Mode](/docs/advanced/custom-tasks/): Review vs agentic
    mode
- [Configuration](/docs/configuration/): API keys and auth setup
