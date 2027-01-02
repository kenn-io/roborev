---
title: Agent Hook
description: Bring background roborev findings back into active coding-agent sessions
---

`roborev agent hook` connects roborev's asynchronous reviews to coding-agent
harness hooks. It records shell-tool and stop events, checks for open failed
reviews, and reminds the active agent to fix them before the session goes cold.

Run `roborev agent setup [--mcp]` to connect Claude Code and Codex. If Codex
asks for review, run `/hooks` in Codex, then `roborev agent setup --check`.

The integration supports these harnesses:

- Claude Code
- Codex
- GitHub Copilot CLI
- Cursor
- Factory Droid
- Gemini CLI
- Hermes Agent
- omp (oh-my-pi)
- Pi
- Qwen Code
- Grok Build
- ZCode

Ten of them use profiles from
[`go.kenn.io/kit/agenthook`](https://pkg.go.dev/go.kenn.io/kit/agenthook); Grok
Build and ZCode are implemented in roborev. Roborev does not install the other
kit profiles: Antigravity (`agy`) has no post-tool event, OpenCode has no tool
events, and Muse is unvalidated.

Kit owns each harness's native config format, event names, command quoting,
payload normalization, and response encoding. Roborev owns only installed-agent
selection, reminder policy, and local session state.

!!! note

    This differs from [Review Hooks](/docs/guides/hooks/), which run your own shell
    commands when a review completes. Agent Hook plugs into the coding agent's hook
    system to steer the active session itself.

## The Loop

Agent Hook tracks three signals per session:

- **Turns:** `Stop` events, for periodic repair during long sessions.
- **Commits:** normalized shell `PreToolUse` and `PostToolUse` events. Kit maps
    each harness's native shell tool to the common `Bash` vocabulary. Claude
    also records commit commands through `PostToolUseFailure` when a later
    command in the same call fails. Agent Hook follows literal paths in `cd` and
    `pushd`, restores the previous directory on `popd`, and applies Git's `-C`
    options from there. For example, `git status && cd ../topic && git commit`
    counts the commit in `topic`. If the path depends on a variable, a branch,
    or a loop, Agent Hook uses the session directory as the starting point for
    `git -C`.
- **Failed reviews:** open, non-closed roborev reviews of commits this session
    gained during `git commit`, `git cherry-pick`, or `git revert`, including
    amends and batched reviews whose range contains one of those commits.
    Reviews of uncommitted changes do not count. Design reviews do not count.
    They grade a written design, so the agent fixing the code usually cannot
    resolve their findings. To stop reviews whose findings are all low from
    failing, and so from counting, set
    [`review_min_severity`](configuration.md#per-repository-options) to `medium`.

When a post-commit hook reuses a review from another clone of the same
repository, Agent Hook can wait for that review and report its findings. It
checks the session's commits against the local Git history. Branch names can
differ between clones.

Existing sessions start collecting newly observed commits after an upgrade.

New commit discovery follows the hook caller's cancellation and deadline. Slow
Git reads after an amend do not have a separate two-second cutoff that can
prevent the amended commit's review from triggering a reminder.

Roborev scopes commit and failed-review accounting to repository lineage, so
activity in one worktree does not consume another worktree's reminder. Older
failed reviews, compacted reviews, and reviews moved by a rebase remain
available in the TUI and `/roborev-fix`. Outside a tracked git repository the
hook returns an empty native response.

Agents that roborev launches for reviews, synthesis, and fixes run with
`ROBOREV_AGENT_HOOK_SUPPRESS=1`. The hook returns an empty native response in
those sessions, so a review agent is never asked to triage roborev's own
reviews. This relies on the harness passing its environment to hook commands.

### Review guidelines are required

Agent Hook never sends a reminder in a repository that has no review guidance of
its own. The daemon reads the same repository guidance that reviews use:
`review_guidelines` in `.roborev.toml` on the default branch, or a root
`REVIEW.md` when `review_guidelines` is unset. Global `review_guidelines` in
`~/.roborev/config.toml` do not count, because they are not tuned to the
repository. Without guidance, the hook behaves as if the checkout were
[snoozed](#snoozing-reminders): baselines advance, reminders never build up, and
adding guidance later does not cause a burst of catch-up reminders.

If the default branch has no `.roborev.toml`, guideline loading falls back to
the working tree's file. This lets a repository keep local review guidance
without committing it to the default branch.

The rule exists because the agent fixes what the reviewer flags. A reviewer
without project guidance flags generic concerns, such as defensive checks, extra
abstraction, and unlikely edge cases, and a hook-driven agent that fixes all of
them overengineers the code. Guidance alone does not prevent this; tune it on
real reviews before relying on the hook. See
[Review Guidelines](configuration.md#review-guidelines) for the options.

Every reminder opens with a fixed preamble. It says the reminder is background
maintenance, that the user's latest instruction comes first, and that findings
are a reviewer's suggestions to triage, not requirements.

### Triage diagram

The default instruction names the exact review job IDs and asks the agent to
triage them with the `roborev-fix` skill. Unless a custom instruction replaces
it, new Stop, commit, failed-review, deferred, and injected reminders include a
DOT triage flow, a Graphviz-style diagram the agent reads. The exact diagram the
hook emits is `DefaultInstruction` in
[`internal/agenthook/triage.go`](https://github.com/kenn-io/roborev/blob/main/internal/agenthook/triage.go).

The flow has two endings, and both run the completion command when the reminder
gives one. If the user asked to see findings first, asked to pause, or is
waiting on an answer, the agent triages without editing, reports each
disposition under any pending question, and waits for the user's decision.
Otherwise it records each finding and returns to the interrupted work.

Stop, commit, failed-review, and deferred reminders put their trigger counts and
review job IDs after the flow. UserPromptSubmit and SessionStart injections put
the failed-review facts before the preamble and flow. An active fix-session
continuation repeats its saved review job IDs and completion command without
repeating the flow. The built-in flow never discovers additional reviews. It
gives each finding one disposition:

- **Fix:** a reachable defect with real harm, removable by a small change inside
    the current task.
- **Decline:** true, but not worth its cost now, such as hardening for paths
    nothing reaches. The agent records why.
- **Invalid:** stale, already resolved, unreachable, or wrong. The agent records
    the evidence.
- **Ask:** outside the current task, unclear in scope, or a fix that adds new
    surface such as an endpoint, schema, or config option.

A review closes when every finding is Fix, Decline, or Invalid. A review with an
Ask finding stays open until the user gives direction. The skill weighs cost
because a reviewer looks for gaps without weighing what a fix costs. An agent
that fixes every true finding overbuilds the code.

Delivered review IDs are acknowledged in the Agent Hook daemon's session state,
scoped to the repository lineage. They do not trigger another reminder in that
session, while newly created review IDs still do. Deferred reminders acknowledge
their IDs only when delivered.

An empty `instruction` uses the built-in workflow. So does a saved copy of any
earlier built-in instruction: older versions wrote the default into
`config.toml`. Custom text still replaces the workflow.

`instruction` replaces the default instruction, diagram included, but not the
preamble. A reminder separates the preamble, instruction, and trigger facts with
blank lines. When it starts a fix session, roborev adds the completion command
after those facts.

### Repository review flow

A repository can add its own DOT flow to reminders that use the built-in
instruction, telling the fixing agent which sources each reviewer checks and
what it may change. Set `review_flow` under `[agent_hook]` in `.roborev.toml`:

```toml
[agent_hook]
review_flow = '''
digraph {
  finding -> "Cites a file in exhibits/?";
  "Cites a file in exhibits/?" -> "Correct the draft. Never edit exhibits/." [label="yes"];
  "Cites a file in exhibits/?" -> "Triage as usual" [label="no"];
}
'''
```

Roborev trims surrounding whitespace and passes the text through as written
without checking DOT syntax (run `dot -Tnull` locally if Graphviz is installed).

- Stop, commit, failed-review, deferred, and injected reminders append the flow
    after their trigger facts to refine the disposition step. Fix-session
    continuations do not repeat it, and a custom `instruction` omits it.
- Reminders read `.roborev.toml` from the default branch, falling back to the
    working tree only when no default branch resolves or it has no
    `.roborev.toml`. Errors reading or parsing the default branch config omit
    the flow without falling back to disk.
- Reminders still require
    [repository review guidelines](#review-guidelines-are-required).
    `roborev doctor` notes the loaded flow source in its guidelines check.

### Acting on the first failed review

A repository can ask the hook to hand back its first failed review in the same
turn. Set `act_on_first_failed_review` under `[agent_hook]` in `.roborev.toml`:

```toml
[agent_hook]
act_on_first_failed_review = true
```

- Set it on the default branch to take effect. It is read like `review_flow`.
- The failed-review threshold becomes 1 for the repository. A user threshold of
    0 stays disabled.
- When the agent stops, the hook waits, for at most 3 minutes, while reviews of
    the agent's own commits are queued or running. Single-commit and range
    reviews both count. A review that covers none of the agent's commits that
    the checkout still has holds nothing.
- The first review that fails to run or is canceled ends the wait, as does the
    limit, and the agent stops as it does without the setting.
- The repository reviews every commit at once, so the setting overrides
    `post_commit_batch_size` and `post_commit_quiet_period` for it from its next
    commit, even when repository review guidelines are absent. An excluded
    branch or a paused repository still gets no review, so nothing is waited on
    there. A quiet-period review already waiting when the setting lands still
    arrives after the agent stops.
- Reinstall hooks (`roborev agent-hook install`) to raise the Stop timeout to
    210 seconds. This covers every agent except Grok and ZCode, which keep their
    Stop timeouts (10 and 30 seconds), so their wait ends at that timeout.
- Repositories without the setting keep the user's thresholds, batching, and the
    hook's 5-second request.

### Coordinating hook-triggered fixes

Agent Hook allows one active fix session for each physical worktree. The daemon
records the owner as the agent profile and harness session ID when it delivers a
reminder. Other sessions receive no duplicate fix instruction while that owner
remains active. The ownership follows that worktree across branch switches and
detached HEAD transitions. Separate worktrees remain independent.

Each delivered instruction includes its exact completion command. The preferred
spelling is:

```bash
roborev agent hook fix-done [--roborev-server <address>] <fix-session-id>
```

Existing hooks may emit the compatible `roborev agent-hook fix-done` spelling.
Run the exact command the instruction provides.

When the hook uses `--roborev-server` or `ROBOREV_AGENT_HOOK_ROBOREV_ADDR`, the
emitted command includes the resolved address. Completion therefore reaches the
daemon that granted ownership rather than the daemon found through runtime
discovery.

The bundled `roborev-fix` skill runs that command after its final review audit,
including when no code changed or an Ask finding remains open. The command
releases ownership immediately. Completion stops the hook from blocking later
Stops. It does not close reviews or mean the findings are fixed. Repeating it
for the same current fix session is safe, while an old ID cannot release a newer
owner.

If the owner reaches a normal `Stop` event before completion, Agent Hook blocks
with a reminder naming the original review job IDs and the same completion
command. The IDs are saved with the fix session and survive daemon restarts; new
reviews do not expand an active session. For sessions created before this state
included review IDs, the skill uses the original IDs from conversation context.
Recursive Stop events remain skipped. Ownership also expires 12 hours after
delivery. Hook activity does not extend that fixed period.

This coordination applies only to Agent Hook reminders. Direct human invocations
of the `roborev-fix` skill do not create or check a fix session.

When a reminder triggers for a supported agent, the hook compares that agent's
installed `roborev-fix` skill with the version embedded in the running roborev
binary. If the skill is missing or outdated, the reminder begins with a warning
to run `roborev agent skills install`. The original instruction and its exact
review job IDs are still delivered. The hook never updates skills automatically.

## Install

Install hooks for every locally detected coding agent:

```bash
roborev agent hook install
```

An agent is detected when its executable is on `PATH` or its config directory
already exists. The executable candidates are `claude`, `codex`, `copilot`,
`agent` (Cursor), `droid`, `gemini`, `hermes`, `omp`, `pi`, `qwen`, `grok`, and
`zcode`.

Select one profile or deliberately install all twelve integrations (the ten kit
profiles plus Grok Build and ZCode):

```bash
roborev agent hook install --agent qwen
roborev agent hook install --agent all
```

Use one uniform config override when selecting exactly one agent:

```bash
roborev agent hook install --agent hermes --config ~/.hermes/config.yaml
```

Automatic and `all` installs attempt every selected profile and report all
errors after preserving successful installs. `--dry-run` plans the same changes
without writing.

For every supported agent, installation also creates or updates that profile's
bundled roborev skills before activating the hook. Skills that you edited are
kept, and the output prints the `--replace` command to overwrite them. Pass
`--mcp` to install MCP configuration and MCP skill instructions together. The
default transport is stdio; use
`--mcp-transport http --mcp-url <daemon URL>/mcp` for an existing daemon
endpoint. See [MCP setup](integrations/mcp.md).

If another tool manages an existing hook carrying roborev's marker, install
leaves it alone and reports the conflicting manager. Stop managing the hook in
the other tool, then preview taking it over with
`roborev agent hook install --agent <profile> --replace --dry-run` (for one
explicit Kit profile, not Grok or ZCode) and rerun without `--dry-run` using the
same `--config` and `--command` options.

Factory Droid remains user-scoped. Roborev rejects project `.factory/hooks.json`
paths because they are executable repository-local configuration.

ZCode's prompt-only events establish no commit ownership, so its reminders stay
silent. See [ZCode](#zcode) for its installation details and diagnostics. All
profiles require
[repository review guidelines](#review-guidelines-are-required).

Agent Hook uses the same stable binary resolver as `roborev init`. Pin a shim or
binary explicitly when needed:

```bash
roborev agent hook install --binary ~/.local/share/mise/shims/roborev
```

For configs synced across machines, `--binary roborev` or `--binary roborev.exe`
checks the name on PATH and keeps the bare name in generated hooks. The harness
must have roborev on its runtime PATH. With `--mcp`, the stdio server entry uses
the same name. Other bare names and paths are saved as absolute paths.

On Windows, generated Claude Code hook commands use Git Bash-compatible quoting,
including for Scoop installation paths.

`--command` supplies one complete command for an explicit profile. It must
directly invoke `agent-hook run` and select exactly one matching `--agent`;
shell pipelines, chaining, command substitutions, and wrappers are rejected.
Roborev adds its ownership marker before installation. `--command` cannot be
combined with `--binary`.

### After upgrading

Check the version selected by the configured hook command, not just the version
of a newly downloaded binary. Version-manager shims may still select an older
installation. Check the running daemon's version through `/api/status` too.

Run `roborev agent hook install --agent <profile> --dry-run` using the intended
installed binary and the existing `--config`, `--binary`, and MCP options. Then
repeat without `--dry-run` to refresh the registration and bundled skills.
`roborev agent skills install` updates only skills. Reinstalling a hook that
uses a shim does not change the version selected by that shim.

A daemon restart is a separate operation. Agents must follow local approval
rules before restarting an existing daemon. `roborev daemon status` never
starts, restarts, or upgrades the daemon.

### ZCode

Install the ZCode hook and bundled skills:

```bash
roborev agent hook install --agent zcode
```

Automatic installation also detects `zcode` on `PATH` or its existing
`~/.zcode/cli/` directory. Update and restart the daemon before installing; an
older daemon may skip events it does not recognize.

The installer registers a plugin under `~/.roborev/zcode-plugin/` in
`plugins.dirs` in `~/.zcode/cli/config.json`. It also installs bundled skills
under `~/.zcode/skills/`. Add `--mcp` to install MCP configuration too.

Reminders arrive as additional session context. Each names the repository,
review jobs, commits, and verdicts, and tells the agent how to handle them. The
usual reminder thresholds, acknowledgments, and
[review-guideline requirement](#review-guidelines-are-required) apply.

The tested ZCode versions dispatch only `SessionStart` and `UserPromptSubmit`.
Those events establish no commit ownership, so reminders stay silent. Reviews
remain available through `/roborev-fix` and the TUI. A Stop registration stays
installed for versions that dispatch shell events and stops.

`--stop-form` replaces the `SessionStart` and `UserPromptSubmit` registrations
with `Stop`, `PreToolUse`, and `PostToolUse`. Use it only with a ZCode version
that dispatches those events; on the tested versions it disables reminders. Both
forms share the same thresholds and acknowledgment state. Registrations allow at
least 30 seconds because an observed run took 15 seconds from start to finish.

If no reminder arrives, inspect ZCode's hook execution log. Roborev writes the
repository, branch, failed-review counts, and threshold to the hook's error
stream. It also reports reasons such as `review guidelines missing`, so you can
distinguish a muted reminder from a failed query.

## Check and remove registrations

Use `check` to inspect hook registrations. Use `status` to see runtime session
counters.

```bash
roborev agent hook check
roborev agent hook check --agent codex
roborev agent hook check --agent qwen --config ~/.qwen/settings.json
```

Like install, check detects agents by default. Select `--agent all` to check
every supported profile. For active Claude Code and Codex configs, check
compares hooks with the expected install settings. Pass `--mcp`, `--timeout`,
`--roborev-server`, or `--command` if you used them at install time. Codex may
start its app-server and update its own state. Roborev never grants trust during
a check. Review untrusted or modified hooks with `/hooks` in Codex.

New or updated Codex hooks include `statusMessage` labels
(`roborev before command`, `roborev after command`, and `roborev review check`)
so `/hooks` shows descriptive names. Custom labels you set in `hooks.json` are
accepted by `check` and preserved on reinstall. Existing unnamed hooks from
earlier releases are left untouched until another hook setting changes (or you
run `roborev agent hook uninstall --agent codex` and install again), so Codex
does not prompt for a new trust review.

`ok` means the available readiness checks passed. Other profiles report
`registered` when roborev finds its registration, without verifying that the
agent loads or trusts it. Check exits nonzero for any other state, including
`missing` and `unknown`. A Claude Code or Codex config outside the active config
directory can show a registration with `unknown` readiness.

Preview removal, then repeat without `--dry-run` to apply it.

```bash
roborev agent hook uninstall --agent qwen --config ~/.qwen/settings.json --dry-run
roborev agent hook uninstall --agent qwen --config ~/.qwen/settings.json
```

Uninstall requires one profile or `--agent all`. Use `--config` only with a
single profile. Uninstall removes roborev registrations even if the old binary
is gone. It keeps unrelated hooks, MCP settings, skills, trust, session data,
Git hooks and `AGENTS.md`. For ZCode it removes the selected plugin directory
from `plugins.dirs` and clears legacy roborev hooks, leaving plugin files on
disk. ZCode removal uses the current Roborev data directory; if it changed since
installation, restore the previous `ROBOREV_DATA_DIR` to find the registration.
Kit-managed hooks without an ownership record may require manual removal. For
Grok and legacy ZCode, an entry is owned when it directly runs `agent-hook run`
with the matching `--agent`, exact `--source=roborev-agent-hook`, and no other
manager marker, regardless of the binary name or whether it exists. The preview
lists each matching entry and selected plugin path; identical hand-entered
commands also match. When Kit reports foreign hooks, uninstall keeps them and
exits nonzero even if it removed owned hooks from the same file.

## Declarative Config

`dump` requires one profile and writes the complete planned native config to
stdout without modifying the file:

```bash
roborev agent hook dump --agent codex
roborev agent hook dump --agent qwen
roborev agent hook dump --agent hermes
```

`dump` accepts exactly the profiles `install` accepts and refuses the rest.
JSON-backed harnesses produce JSON. Hermes produces YAML. omp and Pi produce a
JavaScript module. Use `--config` to merge an existing file into the plan.
Binary-resolution diagnostics stay on stderr so stdout remains safe to pipe into
declarative configuration tooling.

## Runtime Model

Installers keep the compatible `agent-hook run` spelling. Installed commands
identify their profile and carry an internal ownership marker:

```bash
roborev agent-hook run --agent <profile>
```

`run` rejects commands without the installed ownership marker. If this happens,
edit the agent's hook config and remove the `roborev agent-hook run` command
that does not contain `--source=roborev-agent-hook`. Then run
`roborev agent hook install`. The installer does not keep rules for recognizing
or removing old registrations.

Current commands require `--agent`, read one finite native hook payload from
stdin, pass it through kit's typed dispatcher, post a normalized request to the
regular roborev daemon, and let kit encode the native response.

The regular daemon loads and persists session accounting and delivered review
IDs at:

```text
${ROBOREV_DATA_DIR:-~/.roborev}/agent-hook/state.json
```

Sessions idle for 30 days, including their queued reminders, are dropped when
the daemon loads or saves state. Resuming a dropped session starts its counts
and acknowledged reviews fresh, so it can receive reminders again about reviews
still open and failed.

The same process reads repository registration, review jobs, verdicts, and
workspace snoozes from the review database. Hook communication fails open: a
diagnostic goes to stderr and the harness receives an empty native response.
Invalid native payloads or unsupported profile names remain normal CLI errors.
If the JSON snapshot is unreadable, only Agent Hook event, status, and reset
operations are unavailable; review and queue APIs continue to run, and roborev
does not overwrite the unreadable file. Repair or remove the file, then restart
the regular daemon to load it again.

Persisting reminder state is the at-most-once delivery boundary. Cancellation
observed before that commit leaves a reminder queued; a disconnect after the
commit can consume it because coding-agent hook protocols do not acknowledge
receipt.

### Hermes

Hermes observes post-tool events but cannot inject control output there. When a
post-tool threshold fires, roborev queues a reminder by repository lineage and
trigger type. The next Hermes `Stop` delivers one reminder, ordered by failed
reviews before commits and then creation time. Hermes acquires fix-session
ownership only when that Stop event delivers the reminder.

Queued reminders retain the absolute triggering worktree and tell the agent to
change to it before running review commands, even if the session changed
directories or used `git -C`. Delivery waits until that worktree is back on the
triggering branch, or the exact triggering commit for a detached checkout, so
the fallback commands query the intended lineage. Repeated triggers coalesce
without losing their original queue position. Failed-review reminders are
rechecked before delivery and discarded if the reviews have been resolved.
Commit reminders receive the same recheck, so no queued reminder is delivered
after its failed reviews are resolved.

### omp

omp loads the hook as an extension at `<agent dir>/extensions/agenthook-omp.js`,
where the agent directory is `~/.omp/agent` unless `OMP_PROFILE`, `PI_PROFILE`,
`PI_CONFIG_DIR`, or `PI_CODING_AGENT_DIR` select another one. Skills and MCP
configuration use the same directory.

- The extension runs only in omp's interactive terminal UI, for the main agent.
    Print-mode runs, RPC runs, and subagents never fire it, so reviews that
    roborev launches with omp get no reminders.
- omp starts the hook without a shell, so `--binary` must name an executable on
    omp's own `PATH` or an absolute path. `--command` is rejected for omp.
- omp reports the same session ID from several terminals that share a session,
    so those terminals share reminder counters.
- The hook needs omp 19.2.1 or later.
- Hook auto-detection finds omp by the `omp` executable or an existing
    `<agent dir>/extensions` directory. Skills and MCP installation need only
    `<agent dir>` itself to exist. When only `PI_CODING_AGENT_DIR` selects the
    directory, auto-detection ignores it and needs the `omp` executable on
    `PATH`; `--agent omp` still uses that directory.

### Pi

Pi loads the hook as an extension at `<agent dir>/extensions/agenthook.js`,
where the agent directory is `~/.pi/agent` unless `PI_CODING_AGENT_DIR` selects
another one. Skills and MCP configuration use the same directory.

- The extension runs only in Pi's interactive terminal UI. Print-mode, JSON and
    RPC runs never fire it, so reviews that roborev launches with Pi get no
    reminders.
- A reminder after a shell command reaches the model as a hidden message before
    its next turn. A reminder at the end of an answer continues the session, and
    Escape cancels the hook while it waits for reviews.
- Continuing the session needs Pi 0.87.0 or later. Older versions drop a
    reminder that falls due at the end of an answer.
- If the hook command fails, Pi shows the error and still runs the shell
    command.
- Pi starts the hook without a shell, so `--binary` must name an executable on
    Pi's own `PATH` or an absolute path. `--command` is rejected for Pi.
- omp also reads `PI_CODING_AGENT_DIR`. When it is set, auto-detection needs the
    `pi` executable on `PATH` or an installed Pi hook, and ignores Pi when
    `OMP_PROFILE` or `PI_PROFILE` selects an omp profile; `--agent pi` still
    uses that directory.

### Cursor

Cursor sends the same normalized events, thresholds, and accounting requests as
every other profile. Kit v0.14.0 cannot encode control output for Cursor's
post-tool or stop boundaries, so roborev always emits an empty Cursor response.
Because Cursor cannot receive the fix or completion instructions, its events do
not acquire fix-session ownership.

## Snoozing Reminders

Silence Agent Hook reminders temporarily when a session needs a longer stretch
of implementation work:

```bash
roborev agent hook snooze                 # defaults to eight hours
roborev agent hook snooze on --duration 2h
roborev agent hook snooze off             # resume immediately
```

The snooze is scoped to the current linked worktree and branch, including
requests from its subdirectories or through a symlink to the checkout. Switching
branches or working in another checkout does not inherit it. Reviews continue to
enqueue and failed reviews keep accumulating; only the coding-agent reminder is
muted. Hook baselines advance while snoozed, avoiding a catch-up reminder for
every commit made during the quiet period.

Run `roborev daemon status` to list every active snooze with its exact
repository, worktree, branch, and expiry. When the TUI is launched from a
snoozed checkout with automatic repository and branch filters enabled, its title
shows the snooze deadline. Clearing or changing either filter hides the badge
because the view no longer identifies that exact snooze scope.

The bundled `/roborev-snooze` skill (or `$roborev-snooze` in Codex) exposes both
the `on` and `off` operations from an agent session.

## Configuration

Set the top-level global `fix_guidelines` value when agents should validate
review suggestions against a standing policy before editing:

```toml
fix_guidelines = """
Treat review findings as hypotheses. Verify each one against the code and
project requirements. Explain findings that are intentionally not applied.
"""
```

Roborev appends this policy to triggered reminders after the profile's complete
instruction and continuation text. An empty value keeps the current automatic
behavior unchanged.

`fix_guidelines` belongs only in the standard global config. It is separate from
the profile `instruction`, which remains a full replacement for workflow text.
If `agent-hook run --config` selects another file for thresholds or instruction,
fix guidelines still come from the standard global config.

All profiles except Factory Droid use `[agent_hook]` in the global config:

```toml
[agent_hook]
turn_threshold = 5
commit_threshold = 0
failed_review_threshold = 4
instruction = "Resolve open roborev findings now."
```

| Trigger | Default | TOML key | `run` flag | Environment variable |
|---------|---------|----------|------------|----------------------|
| Stop hooks | `5` | `turn_threshold` | `--turn-threshold` | `ROBOREV_AGENT_HOOK_TURN_THRESHOLD` |
| Commits | `0` | `commit_threshold` | `--commit-threshold` | `ROBOREV_AGENT_HOOK_COMMIT_THRESHOLD` |
| Open failed reviews | `4` | `failed_review_threshold` | `--failed-review-threshold` | `ROBOREV_AGENT_HOOK_FAILED_REVIEW_THRESHOLD` |
| Instruction | built-in triage flow (empty) | `instruction` | `--instruction` | `ROBOREV_AGENT_HOOK_INSTRUCTION` |
| Main daemon address | runtime discovery | | `--roborev-server` | `ROBOREV_AGENT_HOOK_ROBOREV_ADDR` |

Factory Droid keeps `[droid_hook]` and the existing `ROBOREV_DROID_HOOK_*`
environment variables. Its default instruction is now the same self-contained
workflow as every other profile.

Set a threshold to `0` to disable that trigger. Resolution order is:

```text
run flags > environment variables > profile config section > defaults
```

`--roborev-server` and `ROBOREV_AGENT_HOOK_ROBOREV_ADDR` select the regular
roborev daemon used by the hook callback. Address overrides are operational and
are not persisted in TOML. Fix-session instructions preserve the resolved
override in their `fix-done` command.

## Inspecting Sessions

Status includes counters and queued Hermes reminders for every profile:

```bash
roborev agent hook status
```

Resetting a session clears its queued reminders and any fix session owned by
that harness session. Resetting all sessions clears all fix-session state:

```bash
roborev agent hook reset <session-id>
roborev agent hook reset --all
```

These commands use the regular roborev daemon; there is no separate Agent Hook
process to manage.
