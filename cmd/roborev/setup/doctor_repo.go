package setup

import (
	"fmt"
	"runtime"
	"strings"

	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/hookrun"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
)

func checkDoctorRepo(env *doctorEnv) []doctorCheck {
	if env.repoPath == "" {
		return nil
	}
	var out []doctorCheck

	if env.daemonUp() {
		resolved, err := env.daemon.ResolveRepo(env.ctx, env.repoPath)
		switch {
		case err != nil:
			out = append(out, doctorCheck{
				ID: "repo.registered", Category: "repo", Status: doctorWarn,
				Summary: "could not check whether the daemon knows this repository",
				Details: []string{err.Error()},
			})
		case resolved != nil && resolved.Tracked:
			out = append(out, doctorCheck{
				ID: "repo.registered", Category: "repo", Status: doctorOK,
				Summary: "repository is registered with the daemon",
			})
			var state string
			if resolved.Repo != nil && resolved.Repo.ReviewState != nil {
				state = *resolved.Repo.ReviewState
			}
			switch state {
			case storage.RepoReviewsPaused:
				out = append(out, doctorCheck{
					ID: "repo.reviews", Category: "repo", Status: doctorWarn,
					Summary: "automatic reviews are paused for this repository",
					Fix:     "resume them in the web UI under Settings, or run 'roborev init'",
				})
			case storage.RepoReviewsRemoved:
				out = append(out, doctorCheck{
					ID: "repo.reviews", Category: "repo", Status: doctorWarn,
					Summary: "automatic reviews are off because this repository was removed in the web UI",
					Fix:     "add the repository again in the web UI under Settings, or run 'roborev init'",
				})
			}
		default:
			out = append(out, checkDoctorUntrackedRepo(env))
		}
	}

	var hookDetails []string
	if warning := githook.IgnoredHooksWarning(env.ctx, env.repoPath); warning != "" {
		hookDetails = []string{strings.TrimPrefix(warning, "Warning: ")}
	}
	if !githook.HookActive(env.ctx, env.repoPath, "post-commit") {
		summary := "post-commit hook is missing or doesn't run roborev"
		fix := "run 'roborev init'; if the hook isn't a shell script, make it run 'roborev post-commit' yourself"
		permissions := "make the hook readable"
		if runtime.GOOS != "windows" {
			permissions += " and executable (chmod +rx)"
		}
		if !githook.NotInstalled(env.ctx, env.repoPath, "post-commit") {
			summary, fix = "Git can't run the post-commit hook", permissions
		} else if runtime.GOOS != "windows" {
			fix += "; " + permissions
		}
		out = append(out, doctorCheck{
			ID: "repo.hooks", Category: "repo", Status: doctorWarn,
			Summary: summary + "; commits are not reviewed automatically",
			Fix:     fix,
			Details: hookDetails,
		})
	} else if len(hookDetails) > 0 {
		out = append(out, doctorCheck{
			ID: "repo.hooks", Category: "repo", Status: doctorWarn,
			Summary: "Git uses another hooks directory; reviews may not run",
			Details: hookDetails,
		})
	} else {
		binary := ""
		if res, err := githook.ResolveRoborevPath(""); err == nil {
			binary = res.Path
		}
		var warnings []string
		for _, w := range hookrun.ReadOnlyHookWarnings(env.ctx, env.repoPath, binary) {
			w = strings.TrimPrefix(w, "Warning: ")
			w = strings.Replace(w, " in "+env.repoPath, "", 1)
			w, _, _ = strings.Cut(w, " -- ")
			warnings = append(warnings, w)
		}
		if len(warnings) > 0 {
			out = append(out, doctorCheck{
				ID: "repo.hooks", Category: "repo", Status: doctorWarn,
				Summary: "git hooks need attention", Details: warnings,
				Fix: "roborev init",
			})
		} else {
			out = append(out, doctorCheck{
				ID: "repo.hooks", Category: "repo", Status: doctorOK,
				Summary: "git hooks are installed and current",
			})
		}
	}

	out = append(out, checkDoctorSnapshotDir(env)...)
	return out
}

func checkDoctorUntrackedRepo(env *doctorEnv) doctorCheck {
	path := env.repoPath
	if root, err := gitrepo.MainRoot(env.ctx, path); err == nil {
		path = root
	}
	repo, err := env.daemon.RegisteredRepo(env.ctx, path)
	if err != nil {
		return doctorCheck{
			ID: "repo.registered", Category: "repo", Status: doctorWarn,
			Summary: "could not check whether the daemon knows this repository", Details: []string{err.Error()},
		}
	}
	if repo == nil {
		return doctorCheck{
			ID: "repo.registered", Category: "repo", Status: doctorInfo,
			Summary: "repository is not registered yet; it registers on its first review", Fix: "roborev init",
		}
	}
	registered := ""
	if repo.Identity != nil {
		registered = *repo.Identity
	}
	current, source := config.ResolveRepoIdentitySource(path, nil)
	registeredName, currentName := doctorIdentity(registered), doctorIdentity(current)
	if registeredName == currentName && registered != current {
		registeredName, currentName = doctorFullIdentity(registered), doctorFullIdentity(current)
	}
	label := "origin"
	if source != "remote" || git.GetRemoteURL(path, "origin") == "" {
		label = "its identity"
	}
	return doctorCheck{
		ID: "repo.registered", Category: "repo", Status: doctorWarn,
		Summary: fmt.Sprintf("registered as %s, but %s is now %s", registeredName, label, currentName),
		Details: []string{"Agent reminders are off for this checkout."},
		Fix:     fmt.Sprintf("If this is the same repository, run roborev repo move . . from the main checkout at %s. This moves its earlier reviews to the new identity on this machine. Do not run it for a different repository.", path),
	}
}

func doctorFullIdentity(identity string) string {
	if config.RemoteIdentity(identity) == "" {
		return doctorIdentity(identity)
	}
	return config.RedactRemoteCredentials(identity)
}

func doctorIdentity(identity string) string {
	if strings.HasPrefix(identity, "local://") {
		return identity
	}
	if remote := config.RemoteIdentity(identity); remote != "" {
		return remote
	}
	if !strings.ContainsAny(identity, ":@") && config.ValidateRoborevID(identity) == "" {
		return identity
	}
	return "an address roborev can't read"
}

// checkDoctorSnapshotDir checks the directory used to hand oversized diffs to
// sandboxed agents. Tracked files there block snapshot creation.
func checkDoctorSnapshotDir(env *doctorEnv) []doctorCheck {
	if env.repoErr != nil {
		return nil
	}
	dir, err := config.ResolveSnapshotDir(env.repoPath)
	if err != nil {
		return []doctorCheck{{
			ID: "repo.snapshot_dir", Category: "repo", Status: doctorFail,
			Summary: "snapshot_dir is invalid; reviews of large diffs will fail",
			Details: []string{err.Error()},
			Fix:     "set snapshot_dir in .roborev.toml to a relative path outside .git, or remove it",
		}}
	}
	err = git.ValidateRepoLocalPathNoSymlinks(env.repoPath, dir)
	if err == nil {
		err = git.EnsureNoTrackedFilesUnder(env.repoPath, dir)
	}
	if err != nil {
		return []doctorCheck{{
			ID: "repo.snapshot_dir", Category: "repo", Status: doctorFail,
			Summary: "reviews cannot write snapshots to snapshot_dir; reviews of large diffs will fail",
			Details: []string{err.Error()},
			Fix:     "point snapshot_dir at an unused directory inside the repository that is not a symlink and has no tracked files",
		}}
	}
	return nil
}
