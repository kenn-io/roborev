---
type: Guide
title: Repository Management
description: Manage repositories tracked by roborev.
generated: {by: human:rodboev, at: '2026-12-25T00:38:51Z'}
---

Manage repositories tracked by roborev through the daemon API. The daemon owns
the database and its migrations. These commands start the daemon when needed;
use `--server` to select another running daemon.

<figure class="screenshot" data-lightbox>
  <img src="/docs/assets/generated/cli-repo-list.svg" alt="roborev repo list output" loading="lazy" style="max-width: 480px">
</figure>

```bash
roborev repo list                     # List all repos with review counts
roborev repo show my-project          # Show repo details and stats
roborev repo rename old-name new-name # Rename display name
roborev repo move my-repo .           # Update root path after a directory move
roborev repo delete old-project       # Remove from tracking
roborev repo merge source target      # Merge reviews into another repo
```

`repo list` and `repo show` count completed reviews, including one review per
panel. Queued and failed jobs are excluded. When using `--server`, both commands
require a daemon from this release or later.

## Subcommands

| Command | Description |
|---------|-------------|
| `repo list` | List all repositories with review counts |
| `repo show <name>` | Show detailed stats for a repository |
| `repo rename <old> <new>` | Rename a repository's display name |
| `repo move <name-or-path> <new-path>` | Update a repository's stored root path on disk |
| `repo delete <name>` | Remove repository from tracking |
| `repo merge <src> <dst>` | Move all reviews to another repo |

## Selecting a Repository

Repository display names are not unique. Separate clones and worktrees of a bare
repository can share a name while retaining separate review histories.
`repo show`, `rename`, `move`, `delete`, and `merge` reject names that match
multiple records and list their stored paths. Use `roborev repo list` to find
the checkout you want, then pass its path:

```bash
roborev repo show /path/to/widgets
roborev repo rename /path/to/widgets "Widgets main"
roborev repo merge /path/to/old-checkout /path/to/main-checkout
```

In these commands, `.` means the current repository's main checkout, even when
you run them from a linked worktree. If only the linked worktree has an entry,
`.` selects it. If both have entries, `.` stops and asks for a full path. These
two exceptions don't apply to the new path in `repo move`, which is always the
main checkout, if there is one.

Except for the new path in `repo move`, any other path inside a checkout means
that checkout's root, so a linked worktree's path selects the worktree's own
entry, if it has one. If a linked worktree has no entry, `repo show` displays
the main checkout's history for both the worktree root and its subdirectories.

Stored absolute paths work even after a checkout has been removed. If a path,
absolute or relative, is stored as one repository but is now inside another
tracked one, these commands stop and name both. To select the saved repository,
pass its name. If both repositories share that name, first run
`roborev repo rename <enclosing-full-path> <new-name>`, using the enclosing
repository's root path. To select the enclosing repository, pass its root path.

The merge confirmation shows both paths. `--yes` skips confirmation only; it
does not allow ambiguous names. Renaming one checkout to an existing display
name is allowed, but subsequent commands must use paths to distinguish those
records.

Bare arguments such as `web` never climb into an enclosing repository when a
subfolder or file shares that name. To target the enclosing repository by path,
pass an explicit path such as `.`, `./web`, or `/path/to/app/web`. When a bare
argument names a local directory that is a Git repository root or outside any
Git repository, roborev checks both the name and that path: if only one is
tracked (or both refer to the same repository), it uses that match; if they
refer to different tracked repositories, the command stops and lists both paths.

The web repository filter shows checkout paths beneath repeated names. Search
matches both names and paths, and selecting an entry filters that checkout's
reviews and branches. Review search through HTTP or MCP also reports ambiguous
names with their matching paths.

## Common Use Cases

### Rename for Clarity

The rename command is useful when you want a friendlier display name than the
repository name:

```bash
roborev repo rename my-project-v2 "My Project"
```

### Moving or Renaming a Repository

If you rename or move a tracked repository's directory on disk (e.g.
`mv ~/code/old-project ~/code/new-project`), use `repo move` to update the
stored root path so existing jobs and reviews stay attached to the same entry:

```bash
# After 'mv old-project new-project', from inside the new directory:
roborev repo move old-project .

# Or specify the new path explicitly:
roborev repo move my-repo /Users/me/code/my-repo

# You can identify the repo by its old (now stale) path too:
roborev repo move /old/path /new/path
```

The first argument can be the database name or the current (or stale) repository
path. The second argument is the new path. It must be an existing directory
inside a Git checkout, so move the files first. roborev stores the main
checkout's root, even if you pass a subdirectory or a linked worktree. For
example, `.` works from anywhere in the moved repository.

If the new path is missing, is a file, or is outside a Git checkout, `repo move`
fails and changes nothing.

For repos with a git remote, the repository identity stays stable, so the move
is transparent to PostgreSQL sync. For local-only repos, the identity changes to
`local://<new-path>`. If the target path already belongs to another tracked
repo, `repo move` refuses to overwrite it; use `repo merge` to combine the
entries instead.

When you `repo rename` a repository whose stored root path no longer exists on
disk, roborev now hints you toward `repo move` so reviews do not silently desync
from the new directory.

### Changing a Repository's Remote

Switching `origin` between SSH and HTTPS keeps the checkout tracked, and
[agent reminders](/docs/agent-hook/) continue:

```bash
git remote set-url origin https://github.com/acme/app.git
# was git@github.com:acme/app.git; reminders continue
```

The SSH address can use `ssh://` or SCP syntax, such as
`git@github.com:acme/app.git` or `github.com:acme/app.git`. An SCP-style path
must be relative: `git@github.com:/acme/app.git` does not match HTTPS.

On that switch, roborev compares the host and path of the two addresses. It
ignores host case, a trailing `.git`, a username, and the default port (22 for
SSH, 443 for HTTPS). An `http://` address doesn't count as HTTPS.

Any other change turns off agent reminders for the checkout, because the path
may now hold a different repository. That includes a renamed repository, a new
host, and an edit that keeps the transport, such as dropping `.git` from an SSH
address. `roborev doctor` reports both addresses:

```text
registered as github.com/acme/app, but origin is now github.com/acme/new-app
```

When both addresses share a host and path, doctor shows them in full, without
credentials. When the identity comes from a `.roborev-id` file or a remote other
than `origin`, doctor says "its identity" instead of "origin".

If it is the same repository under a new address, run this from the main
checkout, at the path doctor names:

```bash
roborev repo move . .
```

This records the new address, moves the checkout's earlier reviews on this
machine to it, and turns reminders back on. Don't run it when the checkout now
holds a different repository.

A valid `.roborev-id` file sets the identity instead of `origin`. Reminders
continue only while it matches the registered identity exactly. After removing
it, reminders continue across a supported SSH/HTTPS switch when the former ID
and remote name the same repository.

### Consolidate Duplicates

The merge command consolidates duplicate entries (e.g., from symlinks or path
changes):

```bash
# Reviews from /home/user/projects/myapp are stored under "myapp"
# Reviews from /home/user/work/myapp are stored under "myapp-1"
roborev repo merge myapp-1 myapp
```

### Clean Up Old Projects

```bash
roborev repo list                 # See all tracked repos
roborev repo delete old-project   # Remove one you no longer need
```

### Multiple Clones

Two clones with the same repository identity share commit and range reviews. For
example, after a review in one clone, `roborev job show HEAD` in another clone
at the same commit shows that review. `job wait` and `refine` use the same
history. A new review can use earlier findings and comments from either clone.
Each run keeps its own job ID, comments, and open or closed state.

Without job IDs, `roborev fix` also finds open reviews from other clones. If a
review names a branch, this clone's local branch of that name must contain the
reviewed commit or range endpoint. Otherwise, this clone only needs to have that
commit.

A valid `.roborev-id` takes precedence and matches exactly. Otherwise roborev
uses the Git remote, preferring `origin`. HTTPS, `ssh://`, and
`git@host:owner/repo.git` addresses share history for the same host and
case-sensitive path. The default ports and a trailing `.git` are optional. Other
user-relative SSH addresses require an exact match. Without a remote or explicit
ID, each independent clone keeps its own history. Linked worktrees use the main
checkout.

Each checkout still owns its hooks, working files, and uncommitted reviews.
Shared history includes compacted reviews, but `roborev fix` skips those from
other clones. Use `job list --repo <path>` or `job search --repo <path>` to
narrow results to that checkout.

When using [PostgreSQL Sync](/docs/advanced/postgres-sync/), new jobs match a
checkout with the same remote, including SSH and HTTPS addresses for the same
host and path. An exact identity match takes priority. If multiple checkouts
match equally, sync stores the job on a placeholder. All matching checkouts can
still find the committed review. Jobs already pulled stay with their original
owner, along with their commits and later reviews.

Sync uses the same remote matching rules as local history. Both sides must
identify the value as a Git remote before roborev matches different URLs. Sync
can recover missing identity sources for older placeholders from PostgreSQL once
the originating machine has recorded and synced them. Until then, an unverified
identity can match only its exact spelling.

SSH and HTTPS matching assumes the same host and path serve the same repository.
If a host maps an SSH path and the matching HTTPS path to different
repositories, sync can place jobs under the wrong checkout. To prevent this,
give each repository a distinct `.roborev-id`, shared by its checkouts.

## How Repositories Are Tracked

roborev automatically creates a repository entry when you:

1. Run `roborev init` in a repo
1. Queue a review for a commit in a new repo
1. Run any roborev command in an untracked repo

The default display name comes from the stored repository identity, usually its
Git remote URL. Checkouts of `https://example.com/team/my-project.git` display
as `my-project`, regardless of their directory names. Repositories without an
identity use their directory name.

Names that match their checkout directory are corrected when the database opens,
including names explicitly set to that directory name. Other custom names are
preserved. Stored repository paths and review associations stay the same. The
checkout does not need to exist on disk for its name to be corrected.

You can customize the TUI display name with:

```toml
# .roborev.toml in your repo
display_name = "My Custom Name"
```

## Git Worktrees

roborev fully supports git worktrees. For a non-bare repository, reviews from
linked worktrees are stored against the main checkout and share its review
history. Worktrees of a bare repository are tracked separately because there is
no main checkout. No configuration is needed.

```bash
# Create a worktree for a feature branch
git worktree add ~/projects/myapp-feature feature-branch
cd ~/projects/myapp-feature

# Reviews work normally, stored under the main repo
roborev review --branch
roborev refine
roborev tui
```

When running commands from a worktree:

- Reviews are stored using the **main repository path** (not the worktree path)
- The post-commit hook registers commits against the main repo root, even from
    linked worktrees
- The TUI shows all reviews for the repository regardless of which worktree
    you're in
- The TUI review screen displays the branch stored with the review, not the
    active worktree branch
- `roborev fix --open` filters to reviews reachable from the current worktree's
    HEAD
- `roborev review --branch` resolves the repository root, branch, and commit
    range from the linked worktree that invoked it, even if shared Git
    configuration points at a sibling checkout
- `refine` correctly finds and addresses reviews for commits in any worktree
- Review timeouts (`job_timeout_minutes`), auto-close of passing reviews,
    automatic design review, and `roborev report insights` use that worktree's
    `.roborev.toml`.
- If the worktree is removed, settings not yet read come from the main checkout.
    Settings fixed when the job was queued, such as an automatic design review's
    agent and model or the insights prompt, don't change

### Detached HEAD worktrees

Some tools (agent sandboxes, spec-driven development harnesses) create worktrees
with a detached HEAD, where git reports no current branch. When a commit is made
on detached HEAD, roborev infers the branch for the review: if exactly one local
branch points at the commit it uses that; otherwise, if no branch points at it,
it picks the unique nearest ancestor branch, measured along the commit's
first-parent history — the usual shape when a tool's worktree runs ahead of the
branch it mirrors. If no single best candidate exists (ties, or more than 20
candidate branches), the review is stored without a branch, as before. Automatic
reviews respect `excluded_branches` on inferred branches.

For worktrees of a non-bare repository, reviews are consolidated under the main
checkout. Bare-backed worktrees keep separate records and review histories.

### Git Hook Maintenance

A global or system `core.hooksPath` can point Git to a directory other than the
one roborev installs into. When the directories differ, `roborev init`,
`roborev hook install`, `roborev hook install repair`, and
`roborev daemon status` warn that reviews may not run. Ignore the warning if the
other directory's hooks already run roborev or forward to this repository's
hooks. Otherwise, choose one of these options:

- **Use this repository's own hooks.** Run the
    `git -C "<repository>" config --local core.hooksPath "<hooks directory>"`
    command from the warning. Hooks in the other directory, such as a secret
    scan, then stop running in this repository.

- **Keep the other directory's hooks.** Add these commands to the matching
    hooks. They run in every repository that uses that directory.

    - `post-commit`: `roborev post-commit`
    - `post-applypatch`: `roborev post-commit`
    - `post-rewrite`: `roborev remap --quiet`
    - `pre-push`: `roborev post-commit --flush-push || true`

    Don't pass the hook's arguments (`"$@"`) to these commands. Git sends
    `post-rewrite` and `pre-push` hooks a list of commits or refs on standard
    input, and roborev needs all of it. If another command in the hook reads
    that input too, save it to a file first and feed the file to each command.

If your repository uses `core.hooksPath` (common with Husky and other hook
managers), roborev resolves a relative path against the main repository root and
rewrites it to that absolute path, so hooks fire from linked worktrees.

The exception is a relative path to a directory tracked in Git, such as a
committed `.githooks`. roborev leaves that value relative. Git resolves it from
each worktree's root, so every linked worktree runs the hooks on its own branch.
To have roborev's hooks run on other branches, commit the changes roborev makes
to that directory.

If Git tracks files in `.husky`, roborev also leaves Husky's `.husky/_` path
relative. Commit the `roborev post-commit` line in `.husky/post-commit` and
include it on each branch you want reviewed. Install Husky in each worktree. A
worktree without it runs no hooks, so its commits get no reviews and nothing
warns you.

Older roborev versions also rewrote tracked directories to an absolute path. To
restore per-branch hooks, set the relative value again, for example
`git config core.hooksPath .githooks`.

Automatic hook maintenance during reviews, daemon startup, and updates only
modifies hooks inside the repository's Git metadata directory (including the
shared Git directory for linked worktrees). If `core.hooksPath` points into a
working tree, such as a tracked `.githooks` directory, or an external shared
directory, automatic maintenance leaves those files unchanged.

Automatic maintenance also skips the repository if an individual hook symlinks
outside Git metadata or its symlink target cannot be resolved. This includes
dangling symlinks, which could otherwise create files in the working tree. When
a hook symlink resolves inside Git metadata, upgrades preserve the symlink and
update its target.

To install or upgrade hooks in those locations, explicitly run `roborev init` or
`roborev hook install`. To refresh only existing roborev-managed hooks, run
`roborev hook install repair`. These commands may edit tracked hook files;
inspect the resulting diff before committing.

## See Also

- [Configuration](/docs/configuration/) - Per-repo and global settings
