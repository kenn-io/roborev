---
title: Installation
description: Install roborev on your system
---

On macOS, use [Homebrew](#homebrew-macos). On Linux, use the
[install script](#install-script) or a
[DEB or RPM package](#linux-packages-deb-and-rpm). On macOS, Linux, or Windows,
you can also install prebuilt wheels from [PyPI](#python-pypi).

## Homebrew (macOS)

Install roborev from [Homebrew core](https://formulae.brew.sh/formula/roborev):

```bash
brew install roborev
```

No extra tap is needed. The package includes the CLI, terminal UI, and browser
application. Homebrew manages [updates](#update).

## Install Script

The install script downloads the latest release binary for your platform:

=== "macOS / Linux"

    ```bash
    curl -fsSL https://roborev.io/install.sh | bash
    ```

    This installs to `/usr/local/bin` if you can write to it, otherwise to
    `~/.local/bin`. If the release download fails and Go is installed, the script
    falls back to [`go install`](#go-install). It prints the folder it used.

    If that folder isn't in your PATH, the script adds it to your bash, zsh, or fish
    startup files, so new terminals find `roborev`.

    The script checks the download's SHA256 checksum and that the program runs. If
    the checksum is missing or doesn't match, or the program won't run, it stops
    without trying `go install` and keeps any version you already have. If
    `sha256sum` and `shasum` are both missing, or the one it finds fails, it falls
    back to `go install`, which can replace that version.

=== "Windows"

    ```powershell
    powershell -ExecutionPolicy ByPass -c "irm https://roborev.io/install.ps1 | iex"
    ```

    This installs to `%USERPROFILE%\.roborev\bin` and adds it to your PATH. Both x64
    and ARM64 are supported.

    The installer verifies SHA256 checksums by default.

To customize installation, set these environment variables before running the
script. On macOS or Linux, use `export` so that `bash` receives them:

| Environment Variable | Platforms | Description |
| --- | --- | --- |
| `ROBOREV_INSTALL_DIR` | All | Install to this folder instead of the default |
| `ROBOREV_NO_MODIFY_PATH` | All | Set to `1`, `true`, or `yes` on macOS and Linux, or to any non-empty value on Windows, to leave PATH unchanged |
| `ROBOREV_SKIP_CHECKSUM` | All | Set to `1` on macOS and Linux, or to any non-empty value on Windows, to skip checksum verification (not recommended) |

## Python (PyPI)

Install prebuilt binaries from [PyPI](https://pypi.org/project/roborev/) with
`uv` or `pip`:

```bash
uv tool install roborev   # or: pip install roborev
```

To run a one-off command without installing permanently:

```bash
uvx roborev version
```

PyPI publishes platform-specific wheels for macOS (`arm64`, `x86_64`), Linux
(`x86_64`, `aarch64`), and Windows (`amd64`, `arm64`), requiring Python 3.9 or
newer. Each wheel bundles the full release binary, including the CLI, terminal
UI, and browser application. Because `roborev init` installs a Git hook pointing
to the `roborev` binary, install permanently (`uv tool install`, `pip`, or
`pipx`) rather than using `uvx` for per-commit reviews.

## Linux Packages: DEB and RPM

Starting with 0.57.0, GitHub releases include `.deb` and `.rpm` packages for
Linux `amd64` and `arm64`. Download the package for your architecture from the
[GitHub Releases](https://github.com/kenn-io/roborev/releases) page, then
install it locally:

```bash
# Debian / Ubuntu
sudo apt install ./roborev_<version>_linux_amd64.deb

# Fedora / RHEL
sudo dnf install ./roborev_<version>_linux_amd64.rpm
```

The packages install the `roborev` binary to `/usr/bin` and include user-level
systemd units for the daemon.

## Container Image

Releases publish `ghcr.io/kenn-io/roborev:<version>` for `linux/amd64` and
`linux/arm64`. The image runs `roborev daemon run` in the foreground as UID and
GID `1000`. `/data` is both `HOME` and the data directory, so the database,
logs, and `/data/config.toml` live there. Keep `/data` on a volume:

```bash
docker run -d --name roborev -v roborev-data:/data \
  ghcr.io/kenn-io/roborev:<version>
```

The daemon API and browser listener bind loopback inside the container. Run CLI
commands there:

```bash
docker exec roborev roborev status
```

Repositories must be mounted at the paths the daemon records for them.
`roborev update` refuses to replace the binary; pull a newer image instead.

The image includes Git but no review agents, so it rejects reviews until an
agent can run. It is built on
[distroless](https://github.com/GoogleContainerTools/distroless) Debian 13 and
has no package manager, so a derived image cannot run `apt-get` or `npm`.
Install the [agents](agents/index.md) you use in a Debian 13 image and copy
them:

```dockerfile
FROM node:26-trixie-slim AS agents
RUN npm install --global @openai/codex @anthropic-ai/claude-code

FROM ghcr.io/kenn-io/roborev:<version>
COPY --from=agents /usr/local/ /usr/local/
```

[Hooks](guides/hooks.md) and agents can use `sh`, Bash, and basic text and file
tools such as `cat`, `grep`, `sed`, `awk`, and `find`. Other programs that they
run, such as `curl`, `jq`, or `gh`, must be in the derived image. To add Debian
packages, install them and `git` and `tini` in a Debian 13 image, copy
`/usr/local/bin/roborev` into it, and keep the user, environment, and entrypoint
from the
[release Dockerfile](https://github.com/kenn-io/roborev/blob/main/docker/release/Dockerfile).

## Go Install

If you have Go installed:

```bash
go install go.kenn.io/roborev/cmd/roborev@latest
```

Go installs to `GOBIN` if it is set, otherwise to `bin` in the first `GOPATH`
folder. Ensure that folder is in your PATH. On macOS or Linux:

```bash
gobin="$(go env GOBIN)"
export PATH="$PATH:${gobin:-$(go env GOPATH | cut -d: -f1)/bin}"
```

On Windows, add the folder to your user PATH under **Edit environment variables
for your account**. It is `%USERPROFILE%\go\bin` unless you changed `GOBIN` or
`GOPATH`.

Go module source archives contain a compilation stub rather than generated web
assets, so `go install ...@latest` installs the CLI and terminal UI but leaves
the browser listener disabled. Use a release package or `make install` when you
need the browser application.

## Build from Source

Building Roborev requires Go 1.27.5 or newer. The embedded browser application
also requires Bun 1.4.4.

```bash
git clone https://github.com/kenn-io/roborev
cd roborev
make install
```

The `make install` target builds and validates the browser application and
embeds it alongside version information (for example, `v0.7.0-5-gabcdef`).

For quick iteration during development:

```bash
go install ./cmd/...
```

## Verify Installation

```bash
roborev version
```

## Update

For Homebrew installations:

```bash
brew upgrade roborev
```

For PyPI installations:

```bash
uv tool upgrade roborev   # or: pip install --upgrade roborev
```

Homebrew builds do not replace themselves with `roborev update`. Use your
package manager to upgrade other
[package-managed builds](/docs/development/#package-builds).

For installations from the install script or a direct binary download:

```bash
roborev update
```

This downloads and replaces the current binary with the latest release. When
`daemon_managed = true` (or `ROBOREV_NO_AUTOSTART=1`) is set, `roborev update`
skips the daemon restart as if `--no-restart` were given. Read the
[changelog](/docs/changelog/) before updating, or press `U` in the terminal
interface to read recent release notes. The browser application also has a
release-notes viewer in its header.

### Upgrading past 0.80.0

Check this item before updating from 0.80.0 or earlier:

| If you use... | Upgrade action |
| --- | --- |
| Raw agent job logs older than 30 days | `job_log_retention_days` now defaults to `30` and runs immediately at daemon startup. Set `job_log_retention_days = 0` in `~/.roborev/config.toml` before upgrading or restarting the daemon if you need to keep older job logs on disk. Reviews and comments stored in SQLite are unaffected. See [Stored prompts and retention](/docs/configuration/#stored-prompts-and-retention). |

### Upgrading to 0.79.0

Check these items before updating from 0.78.x or earlier:

| If you use... | Upgrade action |
| --- | --- |
| A local database | Stop the daemon (`roborev daemon stop`) and back up `~/.roborev` (or `$ROBOREV_DATA_DIR`) plus any custom `--db` path before upgrading. SQLite migration 27 cannot be opened by releases 0.72.0 through 0.78.x, and older releases skip the schema check. To roll back, restore that backup before running an older release. |
| omp reviews, rebuttals, or classification | Upgrade omp to 19.5.1 or later (other read-only runs such as `roborev run` and `roborev analyze` still require 19.2.0 or later). See [omp](/docs/agents/#omp). |
| Secret files or GitHub App keys | Tighten permissions on user-owned secret files (`chmod 600` on macOS and Linux; protected ACL with `icacls` on Windows) and ensure parent directories are not group- or world-writable. A GitHub App key that fails to load no longer falls back to your personal GitHub token. See [Secret Files](/docs/configuration/#secret-files), [Request Signing](/docs/advanced/request-signing/), and [GitHub App setup](/docs/integrations/github/#setup-with-github-app-recommended). |
| Claude Code or Codex MCP setup | `roborev mcp install`, `roborev agent setup --mcp`, and `roborev agent hook install --mcp` now refuse to overwrite an existing `roborev` entry whose launch settings differ or that another tool marked with `_managedBy`. Save custom settings, remove the entry, and rerun setup. See [Install for coding agents](/docs/integrations/mcp/#install-for-coding-agents). |
| `[agent_hook] act_on_first_failed_review` | Reinstall hooks (`roborev agent hook install`) to raise the Stop hook timeout to 210 seconds for supported agents (Grok and ZCode keep theirs). See [Acting on the first failed review](/docs/agent-hook/#acting-on-the-first-failed-review). |
| Source builds | Use Go 1.27.5 or later (and Bun 1.4.4 for the embedded browser application). |

### Upgrading to 0.77.0

Check these items before updating from 0.76.x or earlier:

| If you use... | Upgrade action |
| --- | --- |
| A local database | Stop the daemon and back up its data directory plus any custom `--db` path before updating. Version 0.77 adds one SQLite migration (schema version 21). Releases 0.72.0 through 0.76.x refuse to open the upgraded database. Releases before 0.72.0 do not check the schema version and may try to use it. To roll back, restore the pre-upgrade backup before running an older version. |
| Gemini reviews through `agy` | Upgrade `agy` to 1.1.8 or later (1.1.10 or later if you configure a model). Every review type on `agy` now uses `--json-schema`, and older versions fail with an upgrade error. See [Gemini: Antigravity vs Legacy CLI](/docs/agents/#gemini-antigravity-vs-legacy-cli). |
| Review exports from a synced machine | Run one full export after upgrading so synced reviews with unknown origins omit `source_machine_id` instead of being credited to the exporting machine. Rows already stamped with the local ID by earlier releases keep that ID. See [Exporting Reviews](/docs/commands/#exporting-reviews). |

### Upgrading to 0.76.0

Check these items before updating from 0.75.x or earlier. If you skip releases,
read their upgrade notes and complete their preparations before updating. Do not
run their update or daemon-start steps. Follow the 0.76.0 update and restart
steps below once.

If you're upgrading from 0.71.x or earlier, check the free disk space required
for the [0.72.0 database conversion](#upgrading-to-0720) before updating. The
conversion runs when the new daemon starts.

| If you use... | Upgrade action |
| --- | --- |
| A local database | Stop the daemon and back up its data directory plus any custom `--db` path before updating. Version 0.76 adds six SQLite migrations (schema versions 15 through 20). Releases 0.72.0 through 0.75.x refuse to open the upgraded database. Releases before 0.72.0 do not check the schema version and may try to use it. To roll back, restore the pre-upgrade backup before running an older version. |
| A shared PostgreSQL mirror | Upgrade every roborev machine that uses the mirror before restarting any of them, as described below. Version 0.76 advances the mirror schema to 25, which older releases refuse. To roll back, follow the rollback steps below. |

To upgrade machines that share a PostgreSQL mirror:

1. On each machine, stop the daemon with `roborev daemon stop`. If a service
    manager runs the daemon, stop it through that manager so it stays stopped.
    Back up each data directory and the mirror; see the PostgreSQL guide to
    [backup and restore](https://www.postgresql.org/docs/current/backup-dump.html).
    Until step 3, do not commit in repositories with roborev hooks or run
    other roborev commands, because they start the daemon automatically.
1. On each machine, upgrade through your usual installation method. If you use
    `roborev update`, add `--no-restart`. Without it, the update may restart a
    daemon that is already running. When no daemon is running, the update also
    repairs the hooks of registered repositories, and that repair starts a
    daemon on the new version, which upgrades the database and the mirror
    early.
1. After every machine is upgraded, start each daemon with
    `roborev daemon start`, or through its service manager.

To roll back after upgrading machines that share a PostgreSQL mirror, stop every
daemon that uses the mirror. Restore each machine's local backup and the mirror
backup made before the upgrade, then start the older release. Restoring the
mirror backup discards every write made to the mirror after that backup.

### Upgrading to 0.74.0

Check this item before updating from 0.73.x or earlier:

| If you use... | Upgrade action |
| --- | --- |
| Claude Code reviews, panel synthesis, or planning | Run `claude --help` and check that it lists `--tools`. If it does not, upgrade Claude Code first. roborev now passes `--tools` so that Claude loads only `Read`, `Glob`, and `Grep`, and older Claude Code versions reject the flag. See [Strict Claude Code Reviews](/docs/agents/#strict-claude-code-reviews). |

### Upgrading to 0.73.0

Check these items before updating from 0.72.x or earlier:

| If you use... | Upgrade action |
| --- | --- |
| A custom `[review.types.test-value]` definition | Rename or remove it in global and repository configuration before upgrading. `test-value` is now a built-in review type, so custom definitions cannot use that name. Update commands, panels, and other references if you rename it. See [Custom Review Types](/docs/advanced/custom-review-types/). |
| Source builds | Use Go 1.27.5 or newer and Bun 1.4.4 for the embedded browser application. The Go update includes the certificate distrust fix for [CVE-2026-111943](https://pkg.go.dev/vuln/GO-2026-6809). |
| Muse Code | Install Muse Code 1.4.10 or later and put `muse` on PATH, or set `muse_cmd`. For pay-as-you-go use, set `model = "muse-spark-1.3"`. See [Muse Code](/docs/agents/#muse-code). |

If you are upgrading from 0.71.x or earlier, also follow the
[0.72.0 database conversion steps](#upgrading-to-0720) below before starting the
new daemon.

### Upgrading to 0.72.0

Version 0.72.0 reduces stored prompt size and speeds up large review histories.
Its first startup converts the local database before accepting requests. Prepare
for that conversion before updating from 0.71.x or earlier:

1. Stop the daemon with `roborev daemon stop` and back up its data directory. If
    you use PostgreSQL sync, stop every daemon sharing the mirror and back up
    the mirror too. If a service manager runs the daemon, stop it through that
    manager so it stays stopped. Until step 4, do not commit in repositories
    with roborev hooks or run roborev commands other than these steps. They
    start the daemon automatically, and after step 3 that starts the conversion
    early.
1. Check free disk space. Conversion keeps the original data while writing
    compressed copies and a write-ahead log. Its final `VACUUM` can need up to
    twice the database file's size in free space. See
    [conversion and disk requirements](/docs/configuration/#stored-prompts-and-retention).
1. Upgrade through your usual installation method. If you use `roborev update`,
    add `--no-restart`. Without it, the update may restart a daemon that is
    already running. When no daemon is running, the update also repairs the
    hooks of registered repositories, and that repair starts a daemon on the
    new version, which begins the conversion early. Upgrade every machine
    sharing a PostgreSQL mirror before restarting those daemons; the mirror
    moves to schema 24, which older clients refuse.
1. Start the daemon with `roborev daemon start` and allow the conversion to
    finish, or start it through your service manager. Large histories can take
    several minutes. Run `roborev doctor` afterward to check the installation.

**Downgrading is unsupported.** Do not run an older binary against the converted
database. Older releases without schema-version checks may try to use it.

Prompt and log cleanup stays off unless you configure `prompt_retention_days` or
`job_log_retention_days`. The
[retention guide](/docs/configuration/#stored-prompts-and-retention) explains
what each setting removes and how sync affects cleanup.

After upgrading, re-run `roborev agent hook install --agent <agent>` for Claude
Code, Qwen Code, and other harnesses that support failed-tool events. This
records commits when a later command in the same shell call fails.

If you use ZCode, `roborev agent hook install --agent zcode` installs hooks and
bundled skills. Its prompt-only events leave automatic reminders silent; use
`/roborev-fix` or the TUI to find reviews. See [ZCode](/docs/agent-hook/#zcode).
Update bundled agent skills with `roborev agent skills install` to add the
[Superpowers and Kata workflow](/docs/integrations/goal-review/).

### Upgrading to 0.71.0

Check these items when updating from 0.70.x or earlier:

| If you use... | Upgrade action |
| --- | --- |
| The TUI release-notes shortcut | Press `U` instead of `u`. `u` now pages up. See [TUI keyboard commands](/docs/integrations/tui/#keyboard-commands). |
| `roborev job log --db <path>` | Remove `--db`. To read logs from a daemon that uses a custom database, select that daemon with `--server`. See [Job Logs](/docs/commands/#job-logs). |
| `roborev storage legacy-reviews` scripts | Keep the daemon running. The commands now work through the daemon, and `--db` only checks that the selected daemon owns that database. See [legacy review migration](/docs/guides/reviewing-code/#review-storage-and-legacy-migration). |
| Scripts that pass `--server` | Start that daemon yourself. If it is unavailable, commands now return an error instead of starting a local daemon. |

### Upgrading to 0.70.0

Check these settings when updating from 0.69.x or earlier:

| If you use... | Upgrade action |
| --- | --- |
| TUI startup filters | Replace the top-level `auto_filter_repo` and `auto_filter_branch` settings with `filter_repo` and `filter_branch` under `[tui]`. Both filters now default to `true`. To keep an unfiltered view, set both to `false`. See [TUI filtering](/docs/integrations/tui/#filtering). |
| Semantic search | Under `[search.embeddings]`, replace `api_key_env = "NAME"` with `api_key = { env = "NAME" }`, then restart the daemon. Key strings and private key files are also supported. See [embedding credentials](/docs/search/#embedding-credentials). |
| Agent Hook reminders | Add project review guidance on the default branch if the repository has none. Global guidelines alone no longer enable reminders. See [the guidance requirement](/docs/agent-hook/#review-guidelines-are-required). |

Reviews and keyword search keep working if a configured embedding key is
missing. Local embedding servers that need no authentication can leave `api_key`
unset.

### Upgrading to 0.68.1

Version 0.68.1 restores historical reviews archived by 0.68.0. Reviews that
cannot be converted faithfully remain usable as labeled legacy documents. For
recovery details and optional agent-driven conversion, see
[troubleshooting missing or unstructured reviews](/docs/guides/troubleshooting/#missing-or-unstructured-reviews-after-upgrade)
and the
[canonical migration guide](https://github.com/kenn-io/roborev/pull/1219#agent-migration-guide).

### Upgrading to 0.68.0

Check the rows that apply to your installation:

| If you use... | Upgrade action |
| --- | --- |
| Existing review history | Reviews that cannot be converted faithfully to JSON move to an archive and leave normal views. Follow [legacy review migration](/docs/guides/reviewing-code/#review-storage-and-legacy-migration) to export, convert, and restore them. |
| Pi reviews | Install the JSON schema extension described in [Pi Structured Output](/docs/agents/#pi-structured-output). It is required for reviews as well as classification. |
| Generated CI workflows | Regenerate them to adopt the credential changes. Copilot needs a separate `COPILOT_GITHUB_TOKEN`. See [the generated workflow](/docs/integrations/github/#how-the-generated-workflow-works). |
| An obsolete Agent Hook registration | Remove the command named by the error from your agent configuration, then reinstall. See [Agent Hook runtime](/docs/agent-hook/#runtime-model). |
| Git hooks in a working tree or external directory | Update them explicitly; automatic maintenance leaves them unchanged, including through symlinks. See [hook maintenance](/docs/guides/repository-management/#git-hook-maintenance). |
| The Nix flake | Roborev no longer ships it. Choose one of the installation methods above. |

## Uninstall

1. Remove the Git hooks. `roborev repo list` shows the repositories roborev
    tracks; run this in each one that has them:

    ```bash
    roborev hook uninstall
    ```

    The list can miss a repository where you ran `roborev hook install` but never
    had a review. Run the command there too.

1. Remove the [agent hooks](/docs/agent-hook/#check-and-remove-registrations):

    ```bash
    roborev agent hook uninstall --agent all
    ```

    If you installed hooks with `--config`, `--agent all` misses that file; also
    run `roborev agent hook uninstall --agent <name> --config <path>` with the
    same agent and path.

1. Stop the daemon:

    ```bash
    roborev daemon stop
    ```

    If a service runs it, disable the service instead:

    ```bash
    # Homebrew service
    brew services stop roborev

    # Linux, units from the DEB or RPM package
    systemctl --user disable --now roborev.service roborev.socket

    # Linux, unit from the configuration guide
    systemctl --user disable --now roborev.service

    # macOS, LaunchAgent from the configuration guide
    launchctl unload ~/Library/LaunchAgents/com.roborev.daemon.plist
    ```

1. Remove the program the way you installed it:

    | Installed with | Remove with |
    | --- | --- |
    | Homebrew | `brew uninstall roborev` |
    | `uv`, `pipx`, or `pip` | `uv tool uninstall roborev`, `pipx uninstall roborev`, or `pip uninstall roborev` |
    | DEB or RPM package | `sudo apt remove roborev` or `sudo dnf remove roborev` |
    | Install script (macOS, Linux, or Git Bash on Windows) | Delete `roborev` (`roborev.exe` on Windows) from your `ROBOREV_INSTALL_DIR`, or from `/usr/local/bin` or `~/.local/bin`, whichever has it. If the script fell back to `go install` without `ROBOREV_INSTALL_DIR` set, delete it from [Go's install folder](#go-install) |
    | `go install` | Delete `roborev` (`roborev.exe` on Windows) from [Go's install folder](#go-install) |
    | `make install` | Delete `~/.local/bin/roborev` |
    | PowerShell install script (Windows) | Delete `roborev.exe` from `%USERPROFILE%\.roborev\bin`, or from your `ROBOREV_INSTALL_DIR`. Remove the folder from your user PATH only if the installer added it and nothing else uses it |

1. If you used the install script on macOS, Linux, or Git Bash and nothing else
    uses the install folder, delete the line naming that folder from your bash,
    zsh (`.zshenv`, `.zshrc`, and `.zlogin`), or fish (`config.fish`) startup
    files.

These steps leave:

- Reviews, settings, and logs in `~/.roborev` (or `$ROBOREV_DATA_DIR`). If you
    ran the daemon with `--db`, the review database is at that path instead.
- `roborev-*` skill folders in each agent's
    [skills directory](/docs/guides/agent-skills/), and `roborev` entries in
    agent [MCP settings](/docs/integrations/mcp/#install-for-coding-agents).
    Delete these by hand, but remove an MCP entry marked `_managedBy` through
    the tool it names. A `.<config name>.agentmcp` record also stays beside the
    Claude Code, Codex, and Hermes configs.
- Files from the [service setup](/docs/configuration/#persistent-daemon) in the
    configuration guide. Delete these by hand:
    - macOS: `~/Library/LaunchAgents/com.roborev.daemon.plist` and the
        `~/Library/Logs/roborev` folder.
    - Linux: `~/.config/systemd/user/roborev.service`.
- `.roborev.toml` files in your repositories.
- The `# roborev snapshots` / `/.roborev/` block added to `.gitignore` by
    `roborev init` (or the configured `snapshot_dir`, and any fallback entry in
    `.git/info/exclude`).
- The `.git/roborev/` folder in each repository, which holds post-commit
    batching state and lock files.

## Agent Requirements

roborev requires at least one AI agent CLI to be installed. See
[Supported Agents](/docs/agents/) for the full list, installation commands, and
configuration options.
