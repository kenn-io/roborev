package setup

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/secretref"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/review/autotype"
	"go.kenn.io/roborev/internal/testutil"
)

const (
	errGitStub = "git unavailable stub"
	errCwdStub = "cwd failed stub"
)

func readTOML(t *testing.T, path string) map[string]any {
	t.Helper()
	raw := make(map[string]any)
	_, err := toml.DecodeFile(path, &raw)
	require.NoError(t, err, "read TOML %s", path)
	return raw
}

// getNestedValue traverses a dot-separated key path in a nested map.
func getNestedValue(t *testing.T, raw map[string]any, dotKey string) any {
	t.Helper()
	parts := strings.Split(dotKey, ".")
	var current any = raw
	for _, part := range parts {
		m, ok := current.(map[string]any)
		assert.True(t, ok)
		current = m[part]
	}
	return current
}

func assertConfigValue(t *testing.T, path, dotKey string, expected any) {
	t.Helper()
	raw := readTOML(t, path)
	val := getNestedValue(t, raw, dotKey)
	assert.Equal(t, expected, val, dotKey)
}

// createFakeGitRepo creates a temporary directory with a .git subdirectory,
// simulating a repository root without running git init.
func createFakeGitRepo(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	gitDir := filepath.Join(dir, ".git")
	err := os.Mkdir(gitDir, 0o755)
	require.NoError(t, err, "create .git dir")
	require.NoError(t, os.WriteFile(filepath.Join(gitDir, "HEAD"), []byte("ref: refs/heads/main\n"), 0o644))
	return dir
}

func TestDetermineScope(t *testing.T) {
	tests := []struct {
		name       string
		globalFlag bool
		localFlag  bool
		want       configScope
		wantErr    bool
	}{
		{name: "merged default", globalFlag: false, localFlag: false, want: scopeMerged},
		{name: "global", globalFlag: true, localFlag: false, want: scopeGlobal},
		{name: "local", globalFlag: false, localFlag: true, want: scopeLocal},
		{name: "conflicting flags", globalFlag: true, localFlag: true, wantErr: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := determineScope(tt.globalFlag, tt.localFlag)
			if tt.wantErr {
				require.Error(t, err, "expected error")
				return
			}
			require.NoError(t, err, "determineScope returned error")
			require.Equal(t, tt.want, got)
		})
	}
}

func TestValidateConfigForScopeMaterializesMergedExperiments(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `
[experiments.invalid-severity-v1]
enabled = false
ratio = 0.5
workflows = ["review"]

[experiments.invalid-severity-v1.config]
review_min_severity = "urgent"
`, "")

	err := validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard)

	require.Error(t, err)
	require.ErrorContains(t, err, "invalid-severity-v1")
	require.ErrorContains(t, err, "review_min_severity")
}

func TestValidateConfigForScopeAcceptsMergedEnablementOverride(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `
[experiments.session-v1]
enabled = true
ratio = 0.5
workflows = ["review", "ci"]

[experiments.session-v1.config]
reuse_review_session = true
`, `
[experiments.session-v1]
enabled = false
`)

	err := validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard)

	require.NoError(t, err)
}

func TestValidateConfigForScopeRejectsInvalidBaseSettings(t *testing.T) {
	tests := []struct {
		name       string
		globalTOML string
		localTOML  string
		scope      configScope
		want       string
	}{
		{name: "experiment agent", globalTOML: `
[experiments.fast-v1]
enabled = false
ratio = 0.5
workflows = ["review"]

[experiments.fast-v1.config]
review_agent_fast = "codx"
`, scope: scopeGlobal, want: "review_agent_fast"},
		{name: "workers", globalTOML: `max_workers = 0`, scope: scopeGlobal, want: "max_workers"},
		{name: "cooldown", globalTOML: `agent_quota_cooldown = "5 minutes"`, scope: scopeGlobal, want: "agent_quota_cooldown"},
		{name: "turns", globalTOML: `[agent_hook]
turn_threshold = -1`, scope: scopeGlobal, want: "agent_hook.turn_threshold"},
		{name: "commits", globalTOML: `[droid_hook]
commit_threshold = -1`, scope: scopeGlobal, want: "droid_hook.commit_threshold"},
		{name: "cost", globalTOML: `[cost]
endpoint = "https://example.com/"`, scope: scopeGlobal, want: "cost.endpoint"},
		{name: "author", globalTOML: `fix_commit_author = "Bare Name"`, scope: scopeGlobal, want: "fix_commit_author"},
		{name: "co-author", localTOML: `fix_commit_co_authored_by = ["Bare Name"]`, scope: scopeLocal, want: "fix_commit_co_authored_by"},
		{name: "post commit", localTOML: `post_commit_review = "brnach"`, scope: scopeLocal, want: "post_commit_review"},
		{name: "kata", localTOML: `[kata_context]
mode = "bogus"`, scope: scopeLocal, want: "kata_context.mode"},
		{name: "pattern", localTOML: `[auto_design_review]
trigger_message_patterns = ["("]`, scope: scopeLocal, want: "trigger_message_patterns"},
		{name: "hook", localTOML: `[[hooks]]
type = "webhok"
command = "echo ok"`, scope: scopeLocal, want: "hooks[0].type"},
		{
			name:       "global reasoning",
			globalTOML: `review_reasoning = "urgent"`,
			scope:      scopeGlobal,
			want:       "invalid reasoning",
		},
		{
			name:      "local reasoning",
			localTOML: `review_reasoning = "urgent"`,
			scope:     scopeLocal,
			want:      "invalid reasoning",
		},
		{
			name:       "global fix reasoning",
			globalTOML: `fix_reasoning = "urgent"`,
			scope:      scopeGlobal,
			want:       "fix_reasoning",
		},
		{
			name:      "local fix reasoning",
			localTOML: `fix_reasoning = "urgent"`,
			scope:     scopeLocal,
			want:      "fix_reasoning",
		},
		{
			name:       "global review severity",
			globalTOML: `review_min_severity = "urgent"`,
			scope:      scopeGlobal,
			want:       "review_min_severity",
		},
		{
			name: "merged ci severity",
			localTOML: `
[ci]
min_severity = "urgent"
`,
			scope: scopeMerged,
			want:  "ci.min_severity",
		},
		{
			name: "merged panel reference",
			localTOML: `
[review]
default_panel = "missing"
`,
			scope: scopeMerged,
			want:  "default_panel",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			env := clitest.SetupConfigEnv(t, tt.globalTOML, tt.localTOML)

			err := validateConfigForScope(t.Context(), env.Resolver, tt.scope, io.Discard)

			require.Error(t, err)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestValidateConfigForScopeValidatesMergedPanelReferences(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `
[review.subagents.critic]
agent = "test"

[review.panels.shared]
members = ["critic"]
`, `
[review]
default_panel = "shared"
`)

	err := validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard)

	require.NoError(t, err)
}

// setPathWithGit limits PATH to bin, plus a git wrapper written there, so only
// the agents a test installs are found.
func setPathWithGit(t *testing.T, bin string) {
	t.Helper()
	git, err := exec.LookPath("git")
	require.NoError(t, err)
	name, script := "git", "#!/bin/sh\nexec '"+git+"' \"$@\"\n"
	if runtime.GOOS == "windows" {
		name, script = "git.cmd", "@\""+git+"\" %*\r\n"
	}
	require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte(script), 0o755))
	t.Setenv("PATH", bin)
}

func TestValidateConfigForScopeRejectsCustomTypeOnAgentWithoutSchemaOutput(t *testing.T) {
	const reviewType = `
[review.types.ux]
template = "ux.md"
`
	tests := []struct {
		name    string
		global  string
		path    []string
		wantErr string
	}{
		{
			name: "ACP panel member",
			global: reviewType + `
[acp.agy]
command = "agy"
args = ["acp", "--disable-telemetry"]
model = "gemini-4-neon"

[review.subagents.ux]
agent = "acp.agy"
review_type = "ux"

[review.panels.full]
members = ["ux"]
`,
			wantErr: `panel "full" member "ux": agent "acp.agy" does not support schema-constrained reviews`,
		},
		{
			name: "review type agent",
			global: `
[review.types.ux]
template = "ux.md"
agent = "kilo"
`,
			wantErr: `review type "ux": agent "kilo" does not support schema-constrained reviews`,
		},
		{
			name: "member fallback agent",
			global: reviewType + `
[review.subagents.ux]
agent = "codex"
review_type = "ux"
fallbacks = [{agent = "codex", model = "other"}, {agent = "opencode"}]

[review.panels.full]
members = ["ux"]
`,
			wantErr: `panel "full" member "ux": fallback "opencode": invalid backup agent: agent "opencode" does not support schema-constrained reviews`,
		},
		{
			name: "member backup agent",
			global: `default_backup_agent = "kilo"
` + reviewType + `
[review.subagents.ux]
agent = "codex"
review_type = "ux"

[review.panels.full]
members = ["ux"]
`,
			wantErr: `panel "full" member "ux": invalid backup agent: agent "kilo" does not support schema-constrained reviews`,
		},
		{
			name: "gemini resolved to the legacy CLI",
			global: `
[review.types.ux]
template = "ux.md"
agent = "gemini"
`,
			path:    []string{"gemini"},
			wantErr: `review type "ux": agent "gemini" does not support schema-constrained reviews`,
		},
		{
			name: "gemini resolved to agy",
			global: `
[review.types.ux]
template = "ux.md"
agent = "gemini"
`,
			path: []string{"agy", "gemini"},
		},
		{
			name: "uninstalled gemini backup configured for agy",
			global: `default_backup_agent = "gemini"
gemini_cmd = "agy"
` + reviewType + `
[review.subagents.ux]
agent = "codex"
review_type = "ux"

[review.panels.full]
members = ["ux"]
`,
		},
		{
			name: "CI review matrix agent",
			global: reviewType + `
[ci.reviews]
kilo = ["ux"]
`,
			wantErr: `ci review type "ux": agent "kilo" does not support schema-constrained reviews`,
		},
		{
			name: "CI review matrix unused while a CI panel is set",
			global: reviewType + `
[review.subagents.ux]
agent = "codex"
review_type = "ux"

[review.panels.full]
members = ["ux"]

[ci]
panel = "full"

[ci.reviews]
kilo = ["ux"]
`,
		},
		{
			name: "disabled experiment moves panel member to kilo",
			global: reviewType + `
[review.subagents.ux]
agent = "codex"
review_type = "ux"

[review.panels.full]
members = ["ux"]

[experiments.try-kilo]
enabled = false
ratio = 0.5
workflows = ["review"]

[experiments.try-kilo.config.review.subagents.ux]
agent = "kilo"
`,
			wantErr: `experiment "try-kilo" config: panel "full" member "ux": agent "kilo" does not support schema-constrained reviews`,
		},
		{
			name: "schema agent panel member",
			global: reviewType + `
[review.subagents.ux]
agent = "codex"
review_type = "ux"

[review.panels.full]
members = ["ux"]
`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			bin := t.TempDir()
			for _, name := range tt.path {
				if runtime.GOOS == "windows" {
					name += ".exe"
				}
				require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("#!/bin/sh\nexit 0\n"), 0o755))
			}
			setPathWithGit(t, bin)
			env := clitest.SetupConfigEnv(t, tt.global, "")
			require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, "ux.md"), []byte("Review UX"), 0o600))

			err := validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard)

			if tt.wantErr == "" {
				require.NoError(t, err)
				return
			}
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestValidateConfigForScopeSnapshot(t *testing.T) {
	for _, tt := range []struct {
		name, local, want string
		scope             configScope
		setup             func(*testing.T, string)
	}{
		{name: "outside repo", local: `snapshot_dir = "../outside"`, scope: scopeLocal, want: "snapshot_dir"},
		{
			name: "symlink", local: `snapshot_dir = "snapshots"`, scope: scopeLocal, want: "symlinks or junctions",
			setup: func(t *testing.T, repo string) {
				if err := os.Symlink(t.TempDir(), filepath.Join(repo, "snapshots")); err != nil {
					t.Skipf("cannot create symlink: %v", err)
				}
			},
		},
		{
			name: "regular file", local: `snapshot_dir = "snapshots"`, scope: scopeLocal, want: "not a directory",
			setup: func(t *testing.T, repo string) {
				require.NoError(t, os.WriteFile(filepath.Join(repo, "snapshots"), nil, 0o600))
			},
		},
		{
			name: "tracked without repo config", scope: scopeMerged, want: "tracked files",
			setup: func(t *testing.T, repo string) {
				dir := filepath.Join(repo, config.DefaultSnapshotDir)
				require.NoError(t, os.MkdirAll(dir, 0o700))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "notes.md"), []byte("notes"), 0o600))
				out, err := exec.CommandContext(t.Context(), "git", "-C", repo, "add", "-f", config.DefaultSnapshotDir).CombinedOutput()
				require.NoError(t, err, string(out))
			},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := clitest.SetupConfigEnv(t, "", tt.local)
			if tt.setup != nil {
				tt.setup(t, env.RepoDir)
			}
			require.ErrorContains(t, validateConfigForScope(t.Context(), env.Resolver, tt.scope, io.Discard), tt.want)
		})
	}
}

func TestValidateConfigForScopeTemplates(t *testing.T) {
	t.Run("global indexed repo include", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "ux.md")
		require.NoError(t, os.WriteFile(path, []byte("{{index .Includes.notes 0}}"), 0o600))
		env := clitest.SetupConfigEnv(t, `[review.types.ux]
	template = `+strconv.Quote(path)+`
includes = { notes = "notes.md" }`, "")
		require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, "notes.md"), []byte("notes"), 0o600))
		require.NoError(t, validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard))

		cmd := configValidateCmd()
		cmd.SetArgs([]string{"--global"})
		require.NoError(t, cmd.Execute())
	})

	const experiment = `[experiments.try-ux]
enabled = true
ratio = 0.5
workflows = ["review"]
[experiments.try-ux.config.review.types.ux]
template = "ux.md"
`
	const review = `[review.types.ux]
template = "ux.md"
includes = { notes = "notes.md" }
`
	for _, tt := range []struct {
		name, global, local, template, want, missing string
		scope                                        configScope
	}{
		{name: "missing local experiment template", local: experiment, scope: scopeLocal, want: "ux.md"},
		{name: "malformed experiment template", local: experiment, template: "{{", want: "parse template"},
		{name: "global experiment relative template", global: experiment, want: "ux.md"},
		{name: "missing template", local: `[review.types.ux]
template = "missing.md"`, scope: scopeLocal, want: "missing.md"},
		{name: "local include", local: review, template: "{{.Includes.notes}}"},
		{name: "bad syntax", local: review, template: "{{", want: "parse template"},
		{name: "render error", local: review, template: "{{.Includes.typo}}", want: "render template"},
		{name: "missing global template", global: review, missing: "ux.md"},
		{name: "missing global include", global: review, missing: "notes.md", template: "{{.Includes.notes}}"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := clitest.SetupConfigEnv(t, tt.global, tt.local)
			var warnings strings.Builder
			if tt.global != "" {
				require.NoError(t, validateConfigForScope(t.Context(), env.Resolver, scopeGlobal, &warnings))
				require.NotContains(t, warnings.String(), "Warning: review type")
				warnings.Reset()
			}
			if tt.template != "" {
				require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, "ux.md"), []byte(tt.template), 0o600))
			}
			if tt.local != "" {
				require.NoError(t, os.WriteFile(filepath.Join(env.RepoDir, "notes.md"), []byte("notes"), 0o600))
			}
			err := validateConfigForScope(t.Context(), env.Resolver, tt.scope, &warnings)
			if tt.missing != "" {
				require.Contains(t, warnings.String(), `Warning: review type "ux"`)
				require.Contains(t, warnings.String(), tt.missing)
			}
			if tt.want != "" {
				require.ErrorContains(t, err, tt.want)
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateConfigForScopeMergedSchedule(t *testing.T) {
	t.Run("missing interval", func(t *testing.T) {
		env := clitest.SetupConfigEnv(t, "", `[schedule]
enabled = true`)
		require.ErrorContains(t, validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard), "schedule.interval")
	})

	env := clitest.SetupConfigEnv(t, `[schedule]
interval = "1h"
types = ["refactor"]`, `[schedule]
enabled = true
[kata_context]
mode = "Current"
[[hooks]]
type = "command"
command = "echo ok"`)
	require.NoError(t, validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard))
	require.NoError(t, validateConfigForScope(t.Context(), env.Resolver, scopeLocal, io.Discard))
}

func TestConfigValidateCommand(t *testing.T) {
	clitest.SetupConfigEnv(t, `excluded_branch = "main"`, "")
	cmd := configValidateCmd()
	var output, warnings strings.Builder
	cmd.SetOut(&output)
	cmd.SetErr(&warnings)
	cmd.SetArgs([]string{"--global"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, "Warning: 1 unknown key in "+config.GlobalConfigPath()+" is ignored: excluded_branch\n", warnings.String())
	assert.Equal(t, "configuration is valid\n", output.String())
}

func TestConfigValidateEmitsSyncWarnings(t *testing.T) {
	missingSecret := filepath.Join(t.TempDir(), "missing-pg-password")
	globalTOML := fmt.Sprintf(`[sync]
enabled = true
postgres_url = "postgres://user:${file:%s}@localhost/roborev"
`, filepath.ToSlash(missingSecret))
	env := clitest.SetupConfigEnv(t, globalTOML, "")
	t.Chdir(env.RepoDir)

	for _, args := range [][]string{{"--global"}, {}} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := configValidateCmd()
			var output, warnings strings.Builder
			cmd.SetOut(&output)
			cmd.SetErr(&warnings)
			cmd.SetArgs(args)
			require.NoError(t, cmd.Execute())
			assert.Equal(t, "configuration is valid\n", output.String())
			assert.Contains(t, warnings.String(), "Warning:")
			assert.Contains(t, warnings.String(), "postgres_url")
		})
	}
}

func TestConfigValidateRejectsInvalidCIRepoPatterns(t *testing.T) {
	for _, tc := range []struct {
		name string
		toml string
	}{
		{name: "repos missing owner", toml: "[ci]\nrepos = [\"myproject\"]\n"},
		{name: "exclude_repos missing owner", toml: "[ci]\nexclude_repos = [\"myproject\"]\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.SetupConfigEnv(t, tc.toml, "")
			cmd := configValidateCmd()
			cmd.SetArgs([]string{"--global"})
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			require.ErrorContains(t, cmd.Execute(), "owner/repo")
		})
	}
}

func TestRepoRoot(t *testing.T) {
	t.Run("uses git resolver when available", func(t *testing.T) {
		resolver := &clitest.StubRepoResolver{}
		resolver.GitRoot = "/tmp/from-git"

		got, err := repoRoot(resolver)
		require.NoError(t, err)
		require.Equal(t, "/tmp/from-git", got)
	})

	t.Run("falls back to filesystem when git resolver fails", func(t *testing.T) {
		repoDir := createFakeGitRepo(t)
		nestedDir := filepath.Join(repoDir, "nested", "deeper")
		require.NoError(t, os.MkdirAll(nestedDir, 0o755), "create nested dir")

		resolver := &clitest.StubRepoResolver{}
		resolver.GitErr = errors.New(errGitStub)
		resolver.Dir = nestedDir

		got, err := repoRoot(resolver)
		require.NoError(t, err)
		require.Equal(t, repoDir, got)
	})

	t.Run("optional lookup returns empty when not in repo", func(t *testing.T) {
		resolver := &clitest.StubRepoResolver{}
		resolver.GitErr = errors.New(errGitStub)
		resolver.Dir = t.TempDir()

		got, err := repoRoot(resolver)
		require.NoError(t, err)
		require.Empty(t, got)
	})

	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, path string)
	}{
		{"directory without HEAD", func(t *testing.T, path string) {
			require.NoError(t, os.Mkdir(path, 0o755))
		}},
		{"gitdir file with missing target", func(t *testing.T, path string) {
			require.NoError(t, os.WriteFile(path, []byte("gitdir: missing\n"), 0o644))
		}},
	} {
		t.Run("ignores "+tc.name, func(t *testing.T) {
			parent := t.TempDir()
			tc.setup(t, filepath.Join(parent, ".git"))
			nested := filepath.Join(parent, "nested")
			require.NoError(t, os.Mkdir(nested, 0o755))

			resolver := &clitest.StubRepoResolver{}
			resolver.GitErr = errors.New(errGitStub)
			resolver.Dir = nested

			got, err := repoRoot(resolver)
			require.NoError(t, err)
			require.Empty(t, got)
		})
	}
}

func TestRequireRepoRoot(t *testing.T) {
	t.Run("returns not repo error when required and missing", func(t *testing.T) {
		resolver := &clitest.StubRepoResolver{}
		resolver.GitErr = errors.New(errGitStub)
		resolver.Dir = t.TempDir()

		_, err := requireRepoRoot(resolver)
		require.Error(t, err, "expected error")
		require.ErrorIs(t, err, cli.ErrNotGitRepository)
	})

	t.Run("surfaces resolver errors", func(t *testing.T) {
		resolver := &clitest.StubRepoResolver{}
		resolver.GitErr = errors.New(errGitStub)
		resolver.WorkingErr = errors.New(errCwdStub)

		_, err := requireRepoRoot(resolver)
		require.ErrorContains(t, err, "determine repository root: "+errCwdStub)
	})
}

func TestGetValueForScopeMergedPrefersLocal(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "review_agent = \"codex\"\n", "review_agent = \"gemini\"\n")

	nestedDir := filepath.Join(env.RepoDir, "a", "b")
	require.NoError(t, os.MkdirAll(nestedDir, 0o755), "create nested dir")

	env.Resolver.GitErr = errors.New(errGitStub)
	env.Resolver.Dir = nestedDir

	got, err := getValueForScope(t.Context(), env.Resolver, "review_agent", scopeMerged)
	require.NoError(t, err)
	require.Equal(t, "gemini", got)
}

func TestGetValueForScopeMergedRepoResolutionError(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "", "")

	env.Resolver.GitErr = errors.New(errGitStub)
	env.Resolver.WorkingErr = errors.New(errCwdStub)

	_, err := getValueForScope(t.Context(), env.Resolver, "review_agent", scopeMerged)
	require.ErrorContains(t, err, "determine repository root: "+errCwdStub)
}

func TestListMergedConfigRepoResolutionError(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "", "")

	env.Resolver.GitErr = errors.New(errGitStub)
	env.Resolver.WorkingErr = errors.New(errCwdStub)

	err := listMergedConfig(t.Context(), env.Resolver, false)
	require.ErrorContains(t, err, "determine repository root: "+errCwdStub)
}

func TestSetConfigKey(t *testing.T) {
	path := clitest.SetupConfigFile(t)

	tests := []struct {
		name     string
		key      string
		val      string
		expected any
	}{
		{"String", "default_agent", "gemini", "gemini"},
		{"Integer", "max_workers", "8", int64(8)},
		{"Boolean", "sync.enabled", "true", true},
		{"NestedBoolean", "tui.filter_repo", "true", true},
		{"CIBoolean", "ci.allow_codeowners", "true", true},
		{"NestedString", "ci.poll_interval", "10m", "10m"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require.NoError(t, setConfigKey(path, tt.key, tt.val, true), "setConfigKey failed")
			assertConfigValue(t, path, tt.key, tt.expected)
		})
	}

	t.Run("Persistence", func(t *testing.T) {
		// Previous values should still be present after multiple sets.
		assertConfigValue(t, path, "default_agent", "gemini")
		assertConfigValue(t, path, "max_workers", int64(8))
		assertConfigValue(t, path, "sync.enabled", true)
		assertConfigValue(t, path, "tui.filter_repo", true)
	})
}

func TestSetConfigKeyLocalReviewContextCount(t *testing.T) {
	assert := assert.New(t)
	dir := t.TempDir()
	path := filepath.Join(dir, ".roborev.toml")

	require.NoError(t, setConfigKey(path, "review_context_count", "0", false))
	repoCfg, err := config.LoadRepoConfig(dir)
	require.NoError(t, err)
	require.NotNil(t, repoCfg.ReviewContextCount)
	assert.Equal(0, *repoCfg.ReviewContextCount)
	assert.Equal(0, config.ResolveReviewContextCount(repoCfg, config.DefaultConfig()))

	got, err := config.GetConfigValue(repoCfg, "review_context_count")
	require.NoError(t, err)
	assert.Equal("0", got)

	assert.Error(setConfigKey(path, "review_context_count", "many", false))
}

func TestSetConfigKeyNamedACPAgentCanShareBuiltInName(t *testing.T) {
	path := clitest.SetupConfigFile(t)

	require.NoError(t, setConfigKey(path, "acp.grok.command", "grok", true))
	require.NoError(t, setConfigKey(path, "acp.grok.args", "agent,--always-approve,stdio", true))
	assertConfigValue(t, path, "acp.grok.command", "grok")
	args, ok := getNestedValue(t, readTOML(t, path), "acp.grok.args").([]any)
	require.True(t, ok)
	assert.Equal(t, []any{"agent", "--always-approve", "stdio"}, args)
}

func TestSetConfigKeyRejectsInvalidNamedACPWithoutChangingFile(t *testing.T) {
	for _, scope := range []struct {
		name     string
		global   bool
		fileName string
	}{
		{name: "global", global: true, fileName: "config.toml"},
		{name: "repository", global: false, fileName: ".roborev.toml"},
	} {
		t.Run(scope.name+"/missing command", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), scope.fileName)
			err := setConfigKey(path, "acp.goose.args", "acp", scope.global)
			require.ErrorContains(t, err, "requires a command")
			_, statErr := os.Stat(path)
			require.ErrorIs(t, statErr, os.ErrNotExist)
		})

		t.Run(scope.name+"/cleared command", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), scope.fileName)
			require.NoError(t, setConfigKey(path, "acp.goose.command", "goose", scope.global))
			before, err := os.ReadFile(path)
			require.NoError(t, err)

			err = setConfigKey(path, "acp.goose.command", "", scope.global)
			require.ErrorContains(t, err, "requires a command")
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})

		t.Run(scope.name+"/bare ACP reference", func(t *testing.T) {
			path := filepath.Join(t.TempDir(), scope.fileName)
			require.NoError(t, setConfigKey(path, "acp.goose.command", "goose", scope.global))
			before, err := os.ReadFile(path)
			require.NoError(t, err)

			err = setConfigKey(path, "fix_agent", "goose", scope.global)
			require.ErrorContains(t, err, `must use "acp.goose"`)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, before, after)
		})
	}
}

func TestSetConfigKeyQuietHoursAndEndpoint(t *testing.T) {
	for _, tc := range []struct{ key, good, bad string }{
		{"ci.quiet_hours.start", "22:00", "25:00"},
		{"ci.quiet_hours.end", "06:00", "06:60"},
		{"ci.quiet_hours.timezone", "UTC", "Moon/Base"},
		{"ci.quiet_hours.throttle_interval", "0", "-1m"},
		{"cost.endpoint", "http://example.com:65535/{session_id}", "http://example.com:65536/{session_id}"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			require.NoError(t, setConfigKey(path, tc.key, tc.good, true))
			before, err := os.ReadFile(path)
			require.NoError(t, err)
			require.ErrorContains(t, setConfigKey(path, tc.key, tc.bad, true), tc.key)
			after, err := os.ReadFile(path)
			require.NoError(t, err)
			require.Equal(t, before, after)
		})
	}
}

func TestSetConfigKeyDurationBounds(t *testing.T) {
	for _, tc := range []struct{ key, bad, good string }{
		{"ci.poll_interval", "29s", "30s"},
		{"ci.repo_refresh_interval", "29s", "30s"},
		{"ci.throttle_interval", "-1s", "0"},
		{"ci.batch_timeout", "-1s", "0"},
		{"sync.interval", "0", "1s"},
		{"sync.connect_timeout", "0", "1s"},
		{"cost.timeout", "0", "1s"},
	} {
		t.Run(tc.key, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "config.toml")
			for _, value := range []string{"nonsense", tc.bad} {
				err := setConfigKey(path, tc.key, value, true)
				assert.Equal(t, 4, clitest.CommandExitCode(err))
				require.NoFileExists(t, path)
			}
			require.NoError(t, setConfigKey(path, tc.key, tc.good, true))
		})
	}
}

func TestSetConfigKeyValidatesAssignedValue(t *testing.T) {
	for _, scope := range []struct {
		fileName string
		global   bool
	}{
		{"config.toml", true},
		{".roborev.toml", false},
	} {
		t.Run(scope.fileName, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), scope.fileName)
			const original = "review_reasoning = 'low'\npost_commit_quiet_period = '1m'\n"
			require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

			for key, value := range map[string]string{"job_timeout_minutes": "-5"} {
				err := setConfigKey(path, key, value, scope.global)
				assert.Equal(t, 4, clitest.CommandExitCode(err), key)
			}
			err := setConfigKey(path, "post_commit_quiet_period", "nonsense", scope.global)
			require.ErrorContains(t, err, "post_commit_quiet_period")
			require.ErrorContains(t, err, "non-negative duration")
			assert.Equal(t, 4, clitest.CommandExitCode(err))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, original, string(got))

			require.NoError(t, setConfigKey(path, "post_commit_quiet_period", "5m", scope.global))
			raw, err := config.LoadRawTOML(path)
			require.NoError(t, err)
			assert.Equal(t, "5m", raw["post_commit_quiet_period"])
			assert.Equal(t, "low", raw["review_reasoning"])
			require.ErrorContains(t, setConfigKey(path, "review_reasoning", "urgent", scope.global), "invalid reasoning")
			require.NoError(t, setConfigKey(path, "review_reasoning", "high", scope.global))
		})
	}
	for _, tt := range []struct {
		key, value string
		global     bool
	}{
		{"post_commit_review", "brnach", false},
		{"cost.endpoint", "https://example.com/", true},
	} {
		t.Run(tt.key, func(t *testing.T) {
			name := ".roborev.toml"
			if tt.global {
				name = "config.toml"
			}
			path := filepath.Join(t.TempDir(), name)
			err := setConfigKey(path, tt.key, tt.value, tt.global)
			require.ErrorContains(t, err, tt.key)
			assert.NotContains(t, err.Error(), tt.key+": "+tt.key+":")
			require.NoFileExists(t, path)
		})
	}
}

func TestSetConfigKeyReviewReferences(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `
[review.subagents.critic]
agent = "test"

[review.panels.shared]
members = ["critic"]
`, "agent = 'test'\n")
	repoPath := config.RepoConfigPath(env.RepoDir)
	for _, path := range []string{config.GlobalConfigPath(), repoPath} {
		for _, key := range []string{"ci.review_types", "ci.panel", "review.default_panel", "review.hook_review_panel"} {
			t.Run(filepath.Base(path)+"/"+key, func(t *testing.T) {
				before, err := os.ReadFile(path)
				require.NoError(t, err)
				err = setConfigKey(path, key, "missing", path != repoPath)
				require.ErrorContains(t, err, "missing")
				after, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, before, after)
			})
		}
	}
	require.ErrorContains(t, setConfigKey(repoPath, "ci.review_types", "  ", false), "ci.review_types")
	require.NoError(t, setConfigKey(repoPath, "ci.review_types", "", false))
	require.NoError(t, setConfigKey(repoPath, "review.default_panel", "shared", false))
	for _, key := range []string{"review.default_panel", "review.hook_review_panel"} {
		for _, value := range []string{" shared ", "  "} {
			require.ErrorContains(t, setConfigKey(repoPath, key, value, false), "not defined")
		}
		require.NoError(t, setConfigKey(repoPath, key, "", false))
	}
	for _, value := range []string{" shared ", "  "} {
		require.NoError(t, setConfigKey(repoPath, "ci.panel", value, false))
	}
}

func TestRepairReasoningAgent(t *testing.T) {
	const typo = "fix_agent_fast = 'codx'\n"
	env := clitest.SetupConfigEnv(t, typo, typo)
	_, err := cli.LoadConfig()
	require.NoError(t, err)
	for _, global := range []bool{true, false} {
		path, key := config.RepoConfigPath(env.RepoDir), "agent"
		if global {
			path, key = config.GlobalConfigPath(), "default_agent"
		}
		require.NoError(t, setConfigKey(path, key, "codex", global))
		require.ErrorContains(t, setConfigKey(path, "fix_agent_fast", "codx", global), "fix_agent_fast")
		require.NoError(t, setConfigKey(path, "fix_agent_fast", "codex", global))
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.NotContains(t, string(data), "codx")
	}
}

func TestSetConfigKeyIgnoresUnassignedBrokenReferences(t *testing.T) {
	const broken = `
[ci]
panel = "gone"
review_types = ["nosuch"]
[review.panels.broken]
members = ["missing"]
`
	env := clitest.SetupConfigEnv(t, broken, "agent = 'test'\n")
	repoPath := config.RepoConfigPath(env.RepoDir)

	require.NoError(t, setConfigKey(config.GlobalConfigPath(), "default_agent", "codex", true))
	require.NoError(t, setConfigKey(repoPath, "agent", "codex", false))
	require.NoError(t, setConfigKey(repoPath, "post_commit_quiet_period", "5m", false))
	require.ErrorContains(t,
		setConfigKey(config.GlobalConfigPath(), "review.default_panel", "missing", true), "missing")
	require.ErrorContains(t, setConfigKey(config.GlobalConfigPath(), "ci.panel", "missing", true), "missing")
	require.ErrorContains(t, setConfigKey(repoPath, "ci.panel", "missing", false), "missing")
	require.NoError(t, setConfigKey(repoPath, "ci.review_types", "security", false))
}

func TestSetConfigKeyRepoWithMalformedGlobal(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "not toml [", "agent = 'test'\n")
	repoPath := config.RepoConfigPath(env.RepoDir)

	require.NoError(t, setConfigKey(repoPath, "agent", "codex", false))
	raw, err := config.LoadRawTOML(repoPath)
	require.NoError(t, err)
	assert.Equal(t, "codex", raw["agent"])
	require.ErrorContains(t,
		setConfigKey(repoPath, "review.default_panel", "shared", false), "config.toml")
}

func TestSetConfigKeyNamesRejectedKey(t *testing.T) {
	missing := filepath.Join(t.TempDir(), "nonexistent")
	for _, tc := range []struct{ key, value string }{
		{"auth_key_file", missing},
	} {
		t.Run(tc.key, func(t *testing.T) {
			clitest.SetupConfigEnv(t, "default_agent = 'test'\n", "")
			path := config.GlobalConfigPath()

			require.ErrorContains(t, setConfigKey(path, tc.key, tc.value, true), tc.key)
			raw, err := config.LoadRawTOML(path)
			require.NoError(t, err)
			assert.Equal(t, map[string]any{"default_agent": "test"}, raw)
		})
	}
}

func TestSetConfigKeyInvalidKey(t *testing.T) {
	path := clitest.SetupConfigFile(t)

	err := setConfigKey(path, "nonexistent_key", "value", true)
	require.Error(t, err, "expected error for invalid key")
}

func TestSetConfigKeyRejectsInvalidAuthKeyWithoutWriting(t *testing.T) {
	path := clitest.SetupConfigFile(t)
	original := []byte("auth_key = \"0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef\"\n")
	require.NoError(t, os.WriteFile(path, original, 0o600))

	err := setConfigKey(path, "auth_key", "a", true)
	require.ErrorContains(t, err, "64 lowercase hex characters")

	updated, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, updated)
}

// If command scope validation drifts, users can persist a repo-local policy
// that the Agent Hook will ignore.
func TestSetConfigKeyFixGuidelinesIsGlobalOnly(t *testing.T) {
	globalPath := clitest.SetupConfigFile(t)
	require.NoError(t, setConfigKey(globalPath, "fix_guidelines", "Verify first", true))
	assertConfigValue(t, globalPath, "fix_guidelines", "Verify first")

	repoPath := clitest.SetupConfigFile(t)
	err := setConfigKey(repoPath, "fix_guidelines", "Repo policy", false)
	require.ErrorContains(t, err, "global setting")
	_, statErr := os.Stat(repoPath)
	require.ErrorIs(t, statErr, os.ErrNotExist)
}

func TestSetConfigKeySlice(t *testing.T) {
	for _, tt := range []struct {
		key   string
		value string
		want  []any
	}{
		{key: "ci.repos", value: "org/repo1,org/repo2", want: []any{"org/repo1", "org/repo2"}},
		{key: "ci.allowed_authors", value: "alice,dependabot[bot]", want: []any{"alice", "dependabot[bot]"}},
		{key: "ci.allowed_author_associations", value: "OWNER,MEMBER", want: []any{"OWNER", "MEMBER"}},
		{key: "ci.include_branches", value: "feature/*,fix/*", want: []any{"feature/*", "fix/*"}},
		{key: "ci.exclude_branches", value: "dependabot/*,renovate/*", want: []any{"dependabot/*", "renovate/*"}},
	} {
		t.Run(tt.key, func(t *testing.T) {
			path := clitest.SetupConfigFile(t)

			require.NoError(t, setConfigKey(path, tt.key, tt.value, true), "setConfigKey slice")

			raw := readTOML(t, path)
			assert.Equal(t, tt.want, getNestedValue(t, raw, tt.key))
		})
	}
}

func TestSetConfigKeySliceEmpty(t *testing.T) {
	path := clitest.SetupConfigFile(t)

	// Seed with a non-empty slice first.
	require.NoError(t, setConfigKey(path, "ci.repos", "org/repo1,org/repo2", true), "setConfigKey seed")

	// Clear the slice by setting it to an empty string.
	require.NoError(t, setConfigKey(path, "ci.repos", "", true), "setConfigKey empty")

	raw := readTOML(t, path)
	repos := getNestedValue(t, raw, "ci.repos")
	slice, ok := repos.([]any)
	require.True(t, ok, "ci.repos is not a slice after clearing: %v (%T)", repos, repos)
	require.Empty(t, slice)
}

func TestSetConfigKeyRepoConfigPreservesExplicitEmptyFixCommitMetadata(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, ".roborev.toml")

	require.NoError(t, setConfigKey(path, "fix_commit_author", "", false))
	require.NoError(t, setConfigKey(path, "fix_commit_co_authored_by", "", false))

	raw := readTOML(t, path)
	assert.True(t, config.IsKeyInTOMLFile(raw, "fix_commit_author"))
	assert.True(t, config.IsKeyInTOMLFile(raw, "fix_commit_co_authored_by"))
	assert.Empty(t, getNestedValue(t, raw, "fix_commit_author"))
	coAuthors, ok := getNestedValue(t, raw, "fix_commit_co_authored_by").([]any)
	require.True(t, ok)
	assert.Empty(t, coAuthors)
}

func TestSetConfigKeyWritesComments(t *testing.T) {
	for _, tc := range []struct {
		name       string
		path       func(*testing.T) string
		key, value string
		global     bool
		want       []string
	}{
		{
			name: "repo", path: func(t *testing.T) string { return filepath.Join(t.TempDir(), ".roborev.toml") },
			key: "agent", value: "claude-code",
			want: []string{"# Default agent for this repo when no workflow-specific agent is set.\n", "agent = 'claude-code'"},
		},
		{
			name: "global", path: clitest.SetupConfigFile, key: "default_agent", value: "codex", global: true,
			want: []string{
				"# Default agent when no workflow-specific agent is set.\n",
				"default_agent = 'codex'",
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path(t)
			require.NoError(t, setConfigKey(path, tc.key, tc.value, tc.global), "setConfigKey")

			data, err := os.ReadFile(path)
			require.NoError(t, err, "read config")
			got := string(data)
			for _, want := range tc.want {
				require.Contains(t, got, want, "config missing %q:\n%s", want, got)
			}
		})
	}
}

func TestGetValueForScopeMergedMalformedGlobalConfig(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "invalid toml [[[", `review_agent = "codex"`)
	_, err := getValueForScope(t.Context(), env.Resolver, "review_agent", scopeMerged)
	require.ErrorContains(t, err, "load global config")
	got, err := getValueForScope(t.Context(), env.Resolver, "review_agent", scopeLocal)
	require.NoError(t, err)
	assert.Equal(t, "codex", got)
}

func TestGetValueForScopeMergedMalformedLocalConfig(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `review_agent = "codex"`, "invalid toml [[[")

	_, err := getValueForScope(t.Context(), env.Resolver, "review_agent", scopeMerged)
	require.ErrorContains(t, err, "load repo config")
}

func TestListMergedConfigMalformedLocalConfig(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "", "invalid toml [[[")

	err := listMergedConfig(t.Context(), env.Resolver, false)
	require.ErrorContains(t, err, "load repo config")
}

func TestListGlobalConfigExplicitKeys(t *testing.T) {
	env := clitest.SetupConfigEnv(t, strings.Join([]string{
		`max_workers = 4`,
		`review_context_count = 0`,
		``,
		`[sync]`,
		`enabled = false`,
	}, "\n")+"\n", "")

	_ = env

	// Capture stdout
	output := clitest.CaptureOutput(t, func() error { return listGlobalConfig(false) })
	// Explicit default-valued key should be shown
	require.Contains(t, output, "max_workers=4")

	// Explicit zero key should be shown
	require.Contains(t, output, "review_context_count=0")

	// Explicit false key should be shown
	require.Contains(t, output, "sync.enabled=false")

	// Non-explicit default key (default_agent) should NOT be shown
	require.NotContains(t, output, "default_agent=")
}

func TestGetAndListNamedACPAgent(t *testing.T) {
	env := clitest.SetupConfigEnv(t, strings.Join([]string{
		`[acp.goose]`,
		`command = "goose"`,
		`args = ["acp"]`,
	}, "\n")+"\n", "")

	got, err := getValueForScope(t.Context(), env.Resolver, "acp.goose.command", scopeGlobal)
	require.NoError(t, err)
	assert.Equal(t, "goose", got)

	output := clitest.CaptureOutput(t, func() error { return listGlobalConfig(false) })
	assert.Contains(t, output, "acp.goose.command=goose")
	assert.Contains(t, output, "acp.goose.args=acp")
}

func TestGetMergedNamedACPAgentDoesNotFallBackWithinReplacedEntry(t *testing.T) {
	env := clitest.SetupConfigEnv(t, strings.Join([]string{
		`[acp.goose]`,
		`command = "global-goose"`,
		`model = "global-model"`,
	}, "\n")+"\n", strings.Join([]string{
		`[acp.goose]`,
		`command = "repo-goose"`,
	}, "\n")+"\n")

	_, err := getValueForScope(t.Context(), env.Resolver, "acp.goose.model", scopeMerged)
	require.ErrorContains(t, err, `key "acp.goose.model" is not set in local config`)
}

func TestGetMergedNamedACPAgentRequiresExplicitGlobalLeaf(t *testing.T) {
	env := clitest.SetupConfigEnv(t, strings.Join([]string{
		`[acp.goose]`,
		`command = "goose"`,
	}, "\n")+"\n", "")

	for _, key := range []string{"acp.goose.model", "acp.missing.command"} {
		_, err := getValueForScope(t.Context(), env.Resolver, key, scopeMerged)
		require.ErrorContains(t, err, `key "`+key+`" is not set in global config`)
	}
}

func TestListLocalConfigExplicitKeys(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "", strings.Join([]string{
		`agent = "claude-code"`,
		`review_context_count = 0`,
	}, "\n")+"\n")

	// Capture stdout
	output := clitest.CaptureOutput(t, func() error {
		return listLocalConfig(env.Resolver, false)
	})
	// Explicit key should be shown
	require.Contains(t, output, "agent=claude-code")

	// Explicit zero key should be shown
	require.Contains(t, output, "review_context_count=0")

	// Non-explicit keys should NOT be shown (review_guidelines was not set)
	require.NotContains(t, output, "review_guidelines=")
}

func TestGetValueForScopeMergedRepoOnlyKeyNotSet(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `default_agent = "codex"`, "")

	// No repo (no .git dir)
	env.Resolver.GitErr = errors.New(errGitStub)
	env.Resolver.Dir = t.TempDir()

	// "agent" is a repo-only key — should not fall through to global config
	_, err := getValueForScope(t.Context(), env.Resolver, "agent", scopeMerged)
	require.ErrorContains(t, err, "not set in local config")
}

func TestAuthKeyConfigGetMasksCredential(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789ababcd"`), 0o600))
	output := clitest.CaptureOutput(t, func() error {
		cmd := configGetCmd()
		cmd.SetArgs([]string{"auth_key", "--global"})
		err := cmd.Execute()
		require.NoError(t, err)
		return err
	})
	assert.Equal(t, "****abcd\n", output)
}

func TestSetBudgetConfigKey(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, setConfigKey(path, "budget.daily_limit_cents", "500", true))
	require.NoError(t, setConfigKey(path, "budget.reserve_floor_cents", "100", true))
	require.NoError(t, setConfigKey(path, "budget.agent_costs.acp.reviewer", "5", true))
	require.NoError(t, setConfigKey(path, "budget.enabled", "true", true))
	require.ErrorContains(t, setConfigKey(path, "budget.agent_costs.codex", "-1", true), "budget")
	cfg, err := config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Equal(t, 5, cfg.Budget.AgentCosts["acp.reviewer"])
	assert.NotContains(t, cfg.Budget.AgentCosts, "codex")
	require.NoError(t, setConfigKey(path, "budget.agent_costs.acp.reviewer", "", true))
	cfg, err = config.LoadGlobalFrom(path)
	require.NoError(t, err)
	assert.Empty(t, cfg.Budget.AgentCosts)
	require.Error(t, setConfigKey(path, "budget.enabled", "true", false))
}

func TestSearchEmbeddingPrefixConfigCommands(t *testing.T) {
	assert := assert.New(t)
	env := clitest.SetupConfigEnv(t, `[search.embeddings]
base_url = "https://example.test/v1"
model = "embeddinggemma-2-text-r1"
dims = 768
api_key = "synthetic-secret-abcd"
`, "")
	for key, value := range map[string]string{
		"search.embeddings.document_prefix": "title: none | text: ",
		"search.embeddings.query_prefix":    "task: search result | query: ",
	} {
		cmd := configSetCmd()
		cmd.SetArgs([]string{key, value, "--global"})
		require.NoError(t, cmd.Execute())
		assertConfigValue(t, filepath.Join(env.DataDir, "config.toml"), key, value)
		output := clitest.CaptureOutput(t, func() error {
			cmd := configGetCmd()
			cmd.SetArgs([]string{key, "--global"})
			err := cmd.Execute()
			require.NoError(t, err)
			return err
		})
		assert.Equal(value+"\n", output)
		require.ErrorContains(t, setConfigKey(filepath.Join(env.RepoDir, ".roborev.toml"), key, value, false), "global")
	}
	output := clitest.CaptureOutput(t, func() error {
		cmd := configListCmd()
		cmd.SetArgs([]string{"--global"})
		err := cmd.Execute()
		require.NoError(t, err)
		return err
	})
	assert.Contains(output, "search.embeddings.document_prefix=title: none | text: ")
	assert.Contains(output, "search.embeddings.query_prefix=task: search result | query: ")
	assert.NotContains(output, "synthetic-secret")
	output = clitest.CaptureOutput(t, func() error {
		cmd := configGetCmd()
		cmd.SetArgs([]string{"search.embeddings.api_key", "--global"})
		err := cmd.Execute()
		require.NoError(t, err)
		return err
	})
	assert.Equal("****abcd\n", output)
}

func TestConfigSearchEmbeddingsAPIKeyMasking(t *testing.T) {
	const base = `[search.embeddings]
base_url = "https://example.test/v1"
model = "embeddinggemma-2-text-r1"
dims = 768
`
	for _, tc := range []struct {
		name    string
		apiLine string
		want    string
	}{
		{
			name:    "literal string masks secret without trailing quote",
			apiLine: `api_key = "synthetic-secret-abcd"`,
			want:    "****abcd",
		},
		{
			name:    "inline value table masks secret",
			apiLine: `api_key = { value = "synthetic-secret-abcd" }`,
			want:    "****abcd",
		},
		{
			name:    "env reference is shown unmasked",
			apiLine: `api_key = { env = "MY_EMBED_KEY" }`,
			want:    `{ env = "MY_EMBED_KEY" }`,
		},
		{
			name:    "file reference is shown unmasked",
			apiLine: `api_key = { file = "/etc/roborev/embed.key" }`,
			want:    `{ file = "/etc/roborev/embed.key" }`,
		},
		{
			name:    "credential reference is shown unmasked",
			apiLine: `api_key = { credential = "embed-key" }`,
			want:    `{ credential = "embed-key" }`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clitest.SetupConfigEnv(t, base+tc.apiLine+"\n", "")

			gotGet := clitest.CaptureOutput(t, func() error {
				cmd := configGetCmd()
				cmd.SetArgs([]string{"search.embeddings.api_key", "--global"})
				return cmd.Execute()
			})
			assert.Equal(t, tc.want+"\n", gotGet)

			gotList := clitest.CaptureOutput(t, func() error {
				cmd := configListCmd()
				cmd.SetArgs([]string{"--global"})
				return cmd.Execute()
			})
			assert.Contains(t, gotList, "search.embeddings.api_key="+tc.want+"\n")
			assert.NotContains(t, gotList, "synthetic-secret")
		})
	}
}

func TestGetBudgetPriceRequiresConfiguredEntry(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "[budget.agent_costs]\ncodex = 12\n", "")
	for _, scope := range []configScope{scopeMerged, scopeGlobal} {
		got, err := getValueForScope(t.Context(), env.Resolver, "budget.agent_costs.codex", scope)
		require.NoError(t, err)
		assert.Equal(t, "12", got)
		for _, key := range []string{"budget.agent_costs.Codex", "budget.agent_costs.gemini", "budget.agent_costs.acp.reviewer"} {
			_, err := getValueForScope(t.Context(), env.Resolver, key, scope)
			require.ErrorContains(t, err, `key "`+key+`" is not set in global config`)
		}
	}
}

func TestConfigBadGlobalConfigHint(t *testing.T) {
	env := clitest.SetupConfigEnv(t, "[broken", "")
	t.Chdir(env.RepoDir)
	for _, args := range [][]string{
		{"list"},
		{"get", "default_agent"},
		{"validate"},
		{"validate", "--global"},
		{"set", "--global", "default_agent", "codex"},
	} {
		t.Run(strings.Join(args, " "), func(t *testing.T) {
			cmd := ConfigCmd()
			cmd.SetArgs(args)
			cmd.SilenceErrors, cmd.SilenceUsage = true, true
			var exit *cli.ExitError
			require.ErrorAs(t, cmd.Execute(), &exit)
			assert.Equal(t, "fix "+config.GlobalConfigPath()+" and try again", exit.Hint)
		})
	}
}

func TestClientBadGlobalConfigHint(t *testing.T) {
	clitest.SetupConfigEnv(t, "[broken", "")
	_, err := cli.LoadConfig()
	var exit *cli.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, "fix "+config.GlobalConfigPath()+" and try again", exit.Hint)
}

func TestConfigGetWithInvalidDaemonConfig(t *testing.T) {
	clitest.SetupConfigEnv(t, "hook_timeout_seconds = 17\n[web]\nauth_token_file = 'missing-token'\n", "")
	cmd := configGetCmd()
	cmd.SetArgs([]string{"hook_timeout_seconds", "--global"})
	stdout, _ := clitest.CaptureStdoutStderr(t, func() {
		require.NoError(t, cmd.Execute())
	})
	assert.Equal(t, "17\n", stdout)
}

func TestLoadClientConfigWithInvalidDaemonConfig(t *testing.T) {
	cli.ConfigWarnings = sync.Map{}
	t.Cleanup(func() { cli.ConfigWarnings = sync.Map{} })
	env := clitest.SetupConfigEnv(t, "", "")
	t.Chdir(env.RepoDir)
	for _, tc := range []struct {
		name, contents, warning string
	}{
		{"valid", "", ""},
		{"new web warning", "[web]\nauth_token_file = 'missing-token'\n", "[web]"},
		{"repeated web warning", "[web]\nauth_token_file = 'missing-token'\n", ""},
		{"changed web warning", "[web]\nauth_token = 'token'\nauth_token_file = 'missing-token'\n", "[web]"},
		{"new remote warning", "[web]\nauth_token_file = 'missing-token'\n[remote]\nenabled = true\n", "[remote]"},
		{"repeated warnings", "[web]\nauth_token_file = 'missing-token'\n[remote]\nenabled = true\n", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(tc.contents), 0o600))
			_, stderr := clitest.CaptureStdoutStderr(t, func() {
				_, err := cli.LoadConfig()
				require.NoError(t, err)
			})
			if tc.warning == "" {
				assert.Empty(t, stderr)
			} else {
				assert.Contains(t, stderr, "Warning: ignoring invalid daemon config "+tc.warning)
				assert.Equal(t, 1, strings.Count(stderr, "Warning:"))
			}
		})
	}
}

func TestConfigSetWithInvalidDaemonConfig(t *testing.T) {
	for _, name := range []string{"repair", "rejects unrelated write"} {
		t.Run(name, func(t *testing.T) {
			contents := "hook_timeout_seconds = 17\n[web]\nauth_token_file = 'missing-token'\n"
			env := clitest.SetupConfigEnv(t, contents, "")
			path := filepath.Join(env.DataDir, "config.toml")
			cmd := configSetCmd()
			if name == "repair" {
				tokenPath := filepath.Join(env.DataDir, "token")
				require.NoError(t, secretref.WriteFile(tokenPath, strings.Repeat("A", 43)))
				cmd.SetArgs([]string{"web.auth_token_file", tokenPath, "--global"})
				require.NoError(t, cmd.Execute())
				cfg, err := config.LoadGlobalFrom(path)
				require.NoError(t, err)
				assert.Equal(t, tokenPath, cfg.Web.AuthTokenFile)
			} else {
				cmd.SetArgs([]string{"hook_timeout_seconds", "20", "--global"})
				require.ErrorContains(t, cmd.Execute(), "[web]")
				got, err := os.ReadFile(path)
				require.NoError(t, err)
				assert.Equal(t, contents, string(got))
			}
		})
	}
}

func TestSetKataRubricsModeRoundTrip(t *testing.T) {
	dir := t.TempDir()
	local := filepath.Join(dir, ".roborev.toml")
	global := filepath.Join(dir, "global.toml")
	require.NoError(t, setConfigKey(local, "agent", "test", false))
	repoCfg, err := config.LoadRepoConfig(dir)
	require.NoError(t, err)
	assert.Empty(t, repoCfg.KataRubrics.Mode)
	for _, mode := range []string{"", "current", "open"} {
		require.Error(t, setConfigKey(local, "kata_rubrics.mode", mode, false))
	}
	require.NoError(t, setConfigKey(local, "kata_rubrics.mode", "off", false))
	repoCfg, err = config.LoadRepoConfig(dir)
	require.NoError(t, err)
	assert.Equal(t, "off", repoCfg.KataRubrics.Mode)
	for _, mode := range []string{"", "open"} {
		require.Error(t, setConfigKey(global, "kata_rubrics.mode", mode, true))
	}
	require.NoError(t, setConfigKey(global, "kata_rubrics.mode", "current", true))
	globalCfg, err := config.LoadGlobalFrom(global)
	require.NoError(t, err)
	assert.Equal(t, "current", globalCfg.KataRubrics.Mode)
	assert.Equal(t, "off", config.ResolveKataRubricsMode(repoCfg, globalCfg))
}

func TestConfigValidateAuthKeyFile(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	path := filepath.Join(t.TempDir(), "auth.key")
	require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte("auth_key_file = "+strconv.Quote(path)+"\n"), 0o600))
	cmd := configValidateCmd()
	cmd.SetArgs([]string{"--global"})
	err := cmd.Execute()
	require.ErrorContains(t, err, "auth_key_file")
	assert.NotContains(t, err.Error(), path)

	require.NoError(t, secretref.WriteFile(path, strings.Repeat("a", 64)))
	cmd = configValidateCmd()
	cmd.SetOut(io.Discard)
	cmd.SetArgs([]string{"--global"})
	require.NoError(t, cmd.Execute())
}

func TestMergedConfigAggregateKeys(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `[budget.agent_costs]
codex = 12
[acp.goose]
command = "global-goose"
`, `[acp.other]
command = "local-other"
`)
	costs, err := getValueForScope(t.Context(), env.Resolver, "budget.agent_costs", scopeMerged)
	require.NoError(t, err)
	assert.Contains(t, costs, "codex")
	assert.Contains(t, costs, "12")
	agents, err := getValueForScope(t.Context(), env.Resolver, "acp", scopeMerged)
	require.NoError(t, err)
	assert.Contains(t, agents, "global-goose")
	assert.Contains(t, agents, "local-other")
}

func TestMergedConfigReads(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `review_model = "base-model"
review_reasoning = "low"
exclude_patterns = ["file.txt"]
[analyze.refactor]
agent = "codex"
model = "base"
[analyze.security]
reasoning = "high"
[ci.reviews]
codex = ["default"]
[projects."example.invalid/team/repo"]
display_name = "Team Repo"
review_model = "project-model"
synthesis_model = "project-synthesis"
review_reasoning = "high"
`, "")
	repo := testutil.NewGitRepo(t)
	env.Resolver.GitRoot = repo.Root
	repo.RunGit("remote", "add", "origin", "https://example.invalid/team/repo.git")
	check := func(key, value, origin string) {
		t.Helper()
		got, err := getValueForScope(t.Context(), env.Resolver, key, scopeMerged)
		require.NoError(t, err)
		assert.Equal(t, value, got, key)
		out := clitest.CaptureOutput(t, func() error {
			require.NoError(t, listMergedConfig(t.Context(), env.Resolver, true))
			return nil
		})
		assert.Contains(t, strings.Join(strings.Fields(out), " "), origin+" "+key+" "+strings.Join(strings.Fields(value), " "))
	}
	check("review_model", "project-model", "project")
	check("display_name", "Team Repo", "project")
	check("ci.synthesis_model", "project-synthesis", "project")
	require.NoError(t, setConfigKey(filepath.Join(repo.Root, ".roborev.toml"), "review_context_count", "2", false))
	check("review_model", "project-model", "project")
	check("review_reasoning", "high", "project")
	got, err := getValueForScope(t.Context(), env.Resolver, "review_model", scopeGlobal)
	require.NoError(t, err)
	assert.Equal(t, "base-model", got)
	repo.WriteFile(".roborev.toml", `display_name = "Local Repo"
review_model = "local-model"
review_reasoning = ""
exclude_patterns = ["other.txt"]
[analyze.refactor]
model = "local"
[ci.reviews]`)
	check("analyze", "refactor:{agent=codex model=local reasoning=},security:{agent= model= reasoning=high}", "local+global")
	check("display_name", "Local Repo", "local")
	check("review_model", "local-model", "local")
	check("ci.reviews", "", "local")
	check("review_reasoning", "high", "project")
	check("exclude_patterns", "other.txt,file.txt", "local+global")
	got, err = getValueForScope(t.Context(), env.Resolver, "review_reasoning", scopeLocal)
	require.NoError(t, err)
	assert.Empty(t, got)
	check("tui.filter_repo", "true", "default")
	check("tui.filter_branch", "true", "default")
	repo.WriteFile("REVIEW.md", "Local rules")
	rows, _, err := loadMergedConfig(t.Context(), env.Resolver, "review_model")
	require.NoError(t, err)
	for _, row := range rows {
		assert.NotEqual(t, "review_guidelines", row.Key)
	}
	check("review_guidelines", "Local rules", "local")
	require.NoError(t, os.WriteFile(filepath.Join(env.DataDir, "config.toml"), []byte(`review_guidelines = "Global rules"
[tui]
filter_repo = false
filter_branch = false`), 0o644))
	check("tui.filter_repo", "false", "global")
	check("tui.filter_branch", "false", "global")
	check("review_guidelines", "Global rules\n\nLocal rules", "local+global")
	repo.WriteFile(".roborev.toml", `review_guidelines = "Only these"
review_guidelines_supersede_global = true`)
	check("review_guidelines", "Only these", "local")
}

func TestMergedConfigExperimentConflict(t *testing.T) {
	const definition = `[experiments.session-v1]
enabled = true
ratio = 0.5
workflows = ["review"]
[experiments.session-v1.config]
reuse_review_session = true`
	env := clitest.SetupConfigEnv(t, definition, strings.Replace(definition, "0.5", "0.8", 1))
	_, err := getValueForScope(t.Context(), env.Resolver, "experiments", scopeMerged)
	require.ErrorContains(t, err, "session-v1")
	clitest.CaptureOutput(t, func() error {
		assert.ErrorContains(t, listMergedConfig(t.Context(), env.Resolver, false), "session-v1")
		return nil
	})
	_, err = getValueForScope(t.Context(), env.Resolver, "default_agent", scopeMerged)
	require.NoError(t, err)
}

func TestSetConfigKeyPreservesRepoTOML(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".roborev.toml")
	const rest = ` # keep
[auto_design_review]
enabled = true
trigger_paths = []
[future]
custom = "keep"
`
	require.NoError(t, os.WriteFile(path, []byte("agent = 'codex'"+rest), 0o644))
	require.NoError(t, setConfigKey(path, "agent", "test", false))
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, "agent = 'test'"+rest, string(data))
	require.NoError(t, setConfigKey(path, "auto_design_review.hook_enabled", "false", false))
	raw := readTOML(t, path)
	assert.Equal(t, false, getNestedValue(t, raw, "auto_design_review.hook_enabled"))
	assert.False(t, config.IsKeyInTOMLFile(raw, "auto_design_review.trigger_message_patterns"))
	h := config.ResolveAutoDesignHeuristics(filepath.Dir(path), nil)
	decision, err := autotype.Classify(t.Context(), autotype.Input{ChangedFiles: []string{"db/schema.sql"}}, h, autotype.ErrOnClassifier{})
	require.NoError(t, err)
	assert.False(t, decision.Run)
}

func TestSetConfigKeyInlineRepoTable(t *testing.T) {
	path := filepath.Join(t.TempDir(), ".roborev.toml")
	const original = "auto_design_review = { enabled = true, future = 1 }\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o644))
	require.NoError(t, setConfigKey(path, "auto_design_review.enabled", "false", false))
	require.ErrorContains(t, setConfigKey(path, "auto_design_review.hook_enabled", "false", false), "would overwrite auto_design_review")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "auto_design_review = { enabled = false, future = 1 }\n", string(data))
}

func TestSetConfigKeyCapitalizationConflict(t *testing.T) {
	for _, tc := range []struct{ original, conflict string }{
		{"[Auto_Design_Review]\n", "Auto_Design_Review"},
		{"Auto_Design_Review.future = 1", "Auto_Design_Review"},
		{"auto_design_review = { Enabled = true }", "Enabled"},
	} {
		path := filepath.Join(t.TempDir(), ".roborev.toml")
		require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
		err := setConfigKey(path, "auto_design_review.enabled", "false", false)
		require.ErrorContains(t, err, tc.conflict)
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, tc.original, string(data))
	}
}

func TestSetConfigKeyRepoFormats(t *testing.T) {
	for _, tc := range []struct{ name, original, key, value, want string }{
		{"BOM", "\ufeffagent = 'codex'\n", "agent", "test", "agent = 'test'\n"},
		{"table", "[auto_design_review]\nfuture = 1\n", "auto_design_review.enabled", "false", "[auto_design_review]\nenabled = false\nfuture = 1\n"},
		{"header", "# project\r\n\r\nfuture = 1\r\n", "agent", "test", "# project\r\nagent = 'test'\r\n\r\nfuture = 1\r\n"},
		{"ACP", "# project\n", "acp.team bot.command", "goose", "# project\nacp.\"team bot\".command = 'goose'\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), ".roborev.toml")
			require.NoError(t, os.WriteFile(path, []byte(tc.original), 0o600))
			require.NoError(t, setConfigKey(path, tc.key, tc.value, false))
			data, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, tc.want, string(data))
		})
	}
}

func TestSetConfigKeyGlobalSecretReference(t *testing.T) {
	const key = "search.embeddings.api_key"
	const ref = `{ env = "NEW" }`
	const settings = `[search.embeddings]
base_url = "https://example.test/v1"
model = "embeddinggemma-2-text-r1"
dims = 768
`
	for _, original := range []string{settings, settings + "api_key = { env = 'OLD' }\n"} {
		path := clitest.SetupConfigFile(t)
		require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
		require.NoError(t, setConfigKey(path, key, ref, true))
		cfg, err := config.LoadGlobalFrom(path)
		require.NoError(t, err)
		got, err := config.GetConfigValue(cfg, key)
		require.NoError(t, err)
		assert.Equal(t, ref, got)
	}
}

func TestSetConfigKeyClearsOnlyGlobalSetting(t *testing.T) {
	path := clitest.SetupConfigFile(t)
	require.NoError(t, os.WriteFile(path, []byte("budget.agent_costs.codex = 5"), 0o600))
	require.NoError(t, setConfigKey(path, "budget.agent_costs.codex", "", true))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Empty(t, got)
}

func TestSetConfigKeyPreservesGlobalTOML(t *testing.T) {
	path := clitest.SetupConfigFile(t)
	const original = "# my settings\ndefault_agent = 'codex' # review\n[team_defaults]\nowner = 'team'\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	require.NoError(t, setConfigKey(path, "default_agent", "gemini", true))
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, strings.Replace(original, "codex", "gemini", 1), string(got))
}

func TestSetConfigKeyRejectsGlobalInlineOverwrite(t *testing.T) {
	path := clitest.SetupConfigFile(t)
	const original = "ci = { future = 'keep' }\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	require.ErrorContains(t, setConfigKey(path, "ci.poll_interval", "10m", true), "would overwrite ci")
	got, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(got))
}

func TestSetConfigKeyRejectsInvalidServerAddr(t *testing.T) {
	clitest.SetupConfigEnv(t, "", "")
	for _, addr := range []string{"8.8.8.8:80", "https://", "https://:443", "https://example.com:65536"} {
		assert.ErrorContains(t, setConfigKey(config.GlobalConfigPath(), "server_addr", addr, true), "server_addr", addr)
	}
}

func TestSetConfigKeyExposedFallbacks(t *testing.T) {
	clitest.SetupConfigEnv(t, "auth_key = '"+strings.Repeat("a", 64)+"'", "")
	path := config.GlobalConfigPath()
	require.NoError(t, setConfigKey(path, "auth_key_file", filepath.Join(t.TempDir(), "missing"), true))
	require.ErrorContains(t, setConfigKey(path, "auth_key", "", true), "auth_key")
}

func TestSetConfigKeySnapshotDir(t *testing.T) {
	const original = "agent = 'test'\n"
	path := config.RepoConfigPath(testutil.NewGitRepo(t).Root)
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))
	for _, dir := range []string{"../outside", ".git/tmp", ".roborev.toml"} {
		require.ErrorContains(t, setConfigKey(path, "snapshot_dir", dir, false), "snapshot_dir")
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		assert.Equal(t, original, string(data))
	}
	require.NoError(t, setConfigKey(path, "snapshot_dir", "local/snapshots", false))
}

func TestListScopedConfigShowOrigin(t *testing.T) {
	env := clitest.SetupConfigEnv(t, `default_agent = "codex"`, `agent = "test"`)
	t.Chdir(env.RepoDir)
	for scope, want := range map[string]string{"global": "global  default_agent  codex\n", "local": "local  agent  test\n"} {
		cmd := configListCmd()
		cmd.SetArgs([]string{"--" + scope, "--show-origin"})
		assert.Equal(t, want, clitest.CaptureOutput(t, cmd.Execute))
	}
}
