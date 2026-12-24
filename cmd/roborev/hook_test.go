package main

import (
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/githook"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

func assertError(t *testing.T, err error, expectError bool, contains string) {
	t.Helper()
	if expectError {
		require.Error(t, err, "expected error but got nil")
		assert.True(t, contains == "" || strings.Contains(err.Error(), contains), "error text")
	} else {
		require.NoError(t, err)
	}
}

func TestUninstallHookCmd(t *testing.T) {
	tests := []struct {
		name         string
		initialHooks map[string]string
		assert       func(t *testing.T, repo *testutil.TestRepo)
	}{
		{
			name: "hook missing",
			assert: func(t *testing.T, repo *testutil.TestRepo) {
				_, err := os.Stat(repo.HookPath)
				require.ErrorIs(t, err, fs.ErrNotExist)
			},
		},
		{
			name: "hook without roborev",
			initialHooks: map[string]string{
				"post-commit": "#!/bin/bash\necho 'other hook'\n",
			},
			assert: func(t *testing.T, repo *testutil.TestRepo) {
				content, err := os.ReadFile(repo.HookPath)
				require.NoError(t, err, "Failed to read hook: %v")

				want := "#!/bin/bash\necho 'other hook'\n"
				assert.Equal(t, want, string(content))
			},
		},
		{
			name: "hook with roborev only - removes file",
			initialHooks: map[string]string{
				"post-commit": githook.GeneratePostCommit(),
			},
			assert: func(t *testing.T, repo *testutil.TestRepo) {
				_, err := os.Stat(repo.HookPath)
				require.ErrorIs(t, err, fs.ErrNotExist)
			},
		},
		{
			name: "hook with roborev and other commands - preserves others",
			initialHooks: map[string]string{
				"post-commit": "#!/bin/sh\necho 'before'\necho 'after'\n" + githook.GeneratePostCommit(),
			},
			assert: func(t *testing.T, repo *testutil.TestRepo) {
				content, err := os.ReadFile(repo.HookPath)
				require.NoError(t, err, "Failed to read hook: %v")

				contentStr := string(content)
				assert.NotContains(t, contentStr, githook.PostCommitVersionMarker)
				assert.NotContains(t, contentStr, `"$ROBOREV" post-commit`)
				assert.Contains(t, contentStr, "echo 'before'")
				assert.Contains(t, contentStr, "echo 'after'")
			},
		},
		{
			name: "also removes post-rewrite hook",
			initialHooks: map[string]string{
				"post-commit":  githook.GeneratePostCommit(),
				"post-rewrite": githook.GeneratePostRewrite(),
			},
			assert: func(t *testing.T, repo *testutil.TestRepo) {
				_, err := os.Stat(repo.HookPath)
				require.ErrorIs(t, err, fs.ErrNotExist)
				prPath := filepath.Join(repo.HooksDir, "post-rewrite")
				_, err = os.Stat(prPath)
				require.ErrorIs(t, err, fs.ErrNotExist)
			},
		},
		{
			name: "removes post-rewrite even without post-commit",
			initialHooks: map[string]string{
				"post-rewrite": githook.GeneratePostRewrite(),
			},
			assert: func(t *testing.T, repo *testutil.TestRepo) {
				prPath := filepath.Join(repo.HooksDir, "post-rewrite")
				_, err := os.Stat(prPath)
				require.ErrorIs(t, err, fs.ErrNotExist)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := testutil.NewTestRepo(t)
			t.Cleanup(repo.Chdir())

			if len(tt.initialHooks) > 0 {
				err := os.MkdirAll(repo.HooksDir, 0o755)
				require.NoError(t, err)
				for name, content := range tt.initialHooks {
					path := filepath.Join(repo.HooksDir, name)
					err = os.WriteFile(path, []byte(content), 0o755)
					require.NoError(t, err)
				}
			}

			cmd := uninstallHookCmd()
			err := cmd.Execute()
			require.NoError(t, err, "uninstall-hook failed: %v")

			tt.assert(t, repo)
		})
	}
}

func TestInstallHookCmdCreatesHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test checks Unix exec bits, skipping on Windows")
	}

	repo := testutil.NewTestRepo(t)
	repo.RemoveHooksDir()
	_, err := os.Stat(repo.HooksDir)
	require.ErrorIs(t, err, os.ErrNotExist, "hooks directory should not exist before test")
	t.Cleanup(repo.Chdir())

	installCmd := installHookCmd()
	installCmd.SetArgs([]string{})
	require.NoError(t, installCmd.Execute())

	_, err = os.Stat(repo.HookPath)
	require.NoError(t, err)
	content, err := os.ReadFile(filepath.Join(repo.HooksDir, "post-rewrite"))
	require.NoError(t, err, "post-rewrite hook not created")
	assert.Contains(t, string(content), "remap --quiet")
	assert.Contains(t, string(content), githook.PostRewriteVersionMarker)
}

func TestInstallHookRepairCmdRewritesCurrentManagedHooksOnly(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test checks Unix exec bits, skipping on Windows")
	}

	oldBinary := filepath.Join(t.TempDir(), "roborev-old")
	newBinary := filepath.Join(t.TempDir(), "roborev-new")
	require.NoError(t, os.WriteFile(oldBinary, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	require.NoError(t, os.WriteFile(newBinary, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	repo := testutil.NewTestRepo(t)
	t.Cleanup(repo.Chdir())

	require.NoError(t, os.MkdirAll(repo.HooksDir, 0o755))
	require.NoError(t, os.WriteFile(repo.HookPath, []byte(githook.GeneratePostCommitWithBinary(oldBinary)), 0o755))
	customPostRewrite := "#!/bin/sh\necho custom\n"
	require.NoError(t, os.WriteFile(filepath.Join(repo.HooksDir, "post-rewrite"), []byte(customPostRewrite), 0o755))

	cmd := installHookCmd()
	cmd.SetArgs([]string{"repair", "--binary", newBinary})
	err := cmd.Execute()
	require.NoError(t, err)

	postCommit, err := os.ReadFile(repo.HookPath)
	require.NoError(t, err)
	assert.Contains(t, string(postCommit), fmt.Sprintf("ROBOREV=%q", newBinary))
	assert.NotContains(t, string(postCommit), oldBinary)

	postRewrite, err := os.ReadFile(filepath.Join(repo.HooksDir, "post-rewrite"))
	require.NoError(t, err)
	assert.Equal(t, customPostRewrite, string(postRewrite))
}

// A post-commit hook that roborev does not manage is left alone, even when it
// mentions roborev, and repair installs nothing next to it.
func TestInstallHookRepairCmdSkipsUnmanagedHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test checks Unix exec bits, skipping on Windows")
	}

	for name, customPostCommit := range map[string]string{
		"custom hook":           "#!/bin/sh\necho custom\n",
		"hook mentions roborev": "#!/bin/sh\n# roborev is handled elsewhere\necho custom\n",
	} {
		t.Run(name, func(t *testing.T) {
			newBinary := filepath.Join(t.TempDir(), "roborev-new")
			require.NoError(t, os.WriteFile(newBinary, []byte("#!/bin/sh\nexit 0\n"), 0o755))

			repo := testutil.NewTestRepo(t)
			t.Cleanup(repo.Chdir())
			require.NoError(t, os.MkdirAll(repo.HooksDir, 0o755))
			require.NoError(t, os.WriteFile(repo.HookPath, []byte(customPostCommit), 0o755))

			cmd := installHookCmd()
			cmd.SetArgs([]string{"repair", "--binary", newBinary})
			require.NoError(t, cmd.Execute())

			postCommit, err := os.ReadFile(repo.HookPath)
			require.NoError(t, err)
			assert.Equal(t, customPostCommit, string(postCommit))
			_, err = os.Stat(filepath.Join(repo.HooksDir, "post-rewrite"))
			require.ErrorIs(t, err, os.ErrNotExist)
		})
	}
}

func TestInstallHookRepairCmdDoesNotNormalizeUnmanagedHooksPath(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test checks Unix exec bits, skipping on Windows")
	}

	newBinary := filepath.Join(t.TempDir(), "roborev-new")
	require.NoError(t, os.WriteFile(newBinary, []byte("#!/bin/sh\nexit 0\n"), 0o755))

	repo := testutil.NewTestRepo(t)
	t.Cleanup(repo.Chdir())

	const relativeHooksPath = "relative-hooks"
	repo.Run("config", "core.hooksPath", relativeHooksPath)
	hooksDir := filepath.Join(repo.Root, relativeHooksPath)
	require.NoError(t, os.MkdirAll(hooksDir, 0o755))
	customPostCommit := "#!/bin/sh\necho custom\n"
	require.NoError(t, os.WriteFile(filepath.Join(hooksDir, "post-commit"), []byte(customPostCommit), 0o755))

	cmd := installHookCmd()
	cmd.SetArgs([]string{"repair", "--binary", newBinary})
	err := cmd.Execute()
	require.NoError(t, err)

	gotHooksPath := repo.Run("config", "--get", "core.hooksPath")
	assert.Equal(t, relativeHooksPath, gotHooksPath)

	postCommit, err := os.ReadFile(filepath.Join(hooksDir, "post-commit"))
	require.NoError(t, err)
	assert.Equal(t, customPostCommit, string(postCommit))
}

func TestInstallHookRepairCmdWithRegistered(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test checks Unix exec bits, skipping on Windows")
	}

	for _, tc := range []struct {
		name string
		// Daemon startup can hold a write lock while migrating. Reading the
		// registered repositories must not compete for that lock.
		databaseWriterActive bool
		outsideGitRepo       bool
	}{
		{name: "while database writer active", databaseWriterActive: true},
		{name: "outside git repo", outsideGitRepo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := testenv.SetDataDir(t)
			db, err := storage.Open(filepath.Join(dataDir, "reviews.db"))
			require.NoError(t, err)
			defer db.Close()

			oldBinary := filepath.Join(t.TempDir(), "roborev-old")
			newBinary := filepath.Join(t.TempDir(), "roborev-new")
			require.NoError(t, os.WriteFile(oldBinary, []byte("#!/bin/sh\nexit 0\n"), 0o755))
			require.NoError(t, os.WriteFile(newBinary, []byte("#!/bin/sh\nexit 0\n"), 0o755))

			repo := testutil.NewTestRepo(t)
			_, err = db.GetOrCreateRepo(repo.Root)
			require.NoError(t, err)

			md := NewMockDaemon(t, MockRefineHooks{Routes: map[string]http.HandlerFunc{"/api/repos": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{"repos":[{"name":"project-a","root_path":%q,"count":0}],"total_count":0}`, filepath.ToSlash(repo.Root))
			}}})
			t.Cleanup(md.Close)

			if tc.databaseWriterActive {
				tx, err := db.BeginTx(t.Context(), nil)
				require.NoError(t, err)
				defer tx.Rollback()
				_, err = tx.ExecContext(t.Context(), `UPDATE repos SET name = 'pending'`)
				require.NoError(t, err)
			}

			require.NoError(t, os.MkdirAll(repo.HooksDir, 0o755))
			require.NoError(t, os.WriteFile(repo.HookPath, []byte(githook.GeneratePostCommitWithBinary(oldBinary)), 0o755))

			if tc.outsideGitRepo {
				previousDir, err := os.Getwd()
				require.NoError(t, err)
				require.NoError(t, os.Chdir(t.TempDir()))
				t.Cleanup(func() {
					require.NoError(t, os.Chdir(previousDir))
				})
			}

			cmd := installHookCmd()
			cmd.SetArgs([]string{"repair", "--registered", "--binary", newBinary})
			require.NoError(t, cmd.Execute())

			postCommit, err := os.ReadFile(repo.HookPath)
			require.NoError(t, err)
			assert.Contains(t, string(postCommit), fmt.Sprintf("ROBOREV=%q", newBinary))
			assert.NotContains(t, string(postCommit), oldBinary)
		})
	}
}

func TestIsTransportError(t *testing.T) {
	t.Run("url.Error wrapping OpError is transport error", func(t *testing.T) {
		err := &url.Error{Op: "Post", URL: "http://127.0.0.1:7373", Err: &net.OpError{
			Op: "dial", Net: "tcp", Err: errors.New("connection refused"),
		}}
		assert.True(t, isTransportError(err))
	})

	t.Run("url.Error without OpError is not transport error", func(t *testing.T) {
		err := &url.Error{Op: "Post", URL: "http://127.0.0.1:7373", Err: errors.New("some non-transport error")}
		assert.False(t, isTransportError(err))
	})

	t.Run("registerRepoError is not transport error", func(t *testing.T) {
		err := &registerRepoError{StatusCode: 500, Body: "internal error"}
		assert.False(t, isTransportError(err))
	})

	t.Run("plain error is not transport error", func(t *testing.T) {
		err := fmt.Errorf("something else")
		assert.False(t, isTransportError(err))
	})

	t.Run("wrapped url.Error with OpError is transport error", func(t *testing.T) {
		inner := &url.Error{Op: "Post", URL: "http://127.0.0.1:7373", Err: &net.OpError{
			Op: "dial", Net: "tcp", Err: errors.New("connection refused"),
		}}
		err := fmt.Errorf("register failed: %w", inner)
		assert.True(t, isTransportError(err))
	})
}

// initNoDaemonSetup prepares the environment for init --no-daemon tests:
// isolated HOME, fake roborev binary, and chdir to a test repo.
func initNoDaemonSetup(t *testing.T) *testutil.TestRepo {
	t.Helper()
	if runtime.GOOS == "windows" {
		t.Skip("the roborev stub is a shell script, and some cases create symlinks")
	}

	tmpHome := t.TempDir()
	tmpXDGConfig := t.TempDir()
	t.Setenv("HOME", tmpHome)
	t.Setenv("USERPROFILE", tmpHome)
	t.Setenv("XDG_CONFIG_HOME", tmpXDGConfig)
	t.Setenv("ROBOREV_DATA_DIR", filepath.Join(tmpHome, ".roborev"))

	repo := testutil.NewTestRepo(t)
	t.Cleanup(testutil.MockBinaryInPath(t, "roborev", "#!/bin/sh\nexit 0\n"))
	t.Cleanup(repo.Chdir())

	return repo
}

// okHandler is a daemon that accepts every request.
var okHandler http.HandlerFunc = func(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
}

// runInit runs `roborev init` with args.
func runInit(args ...string) error {
	cmd := initCmd()
	cmd.SetArgs(args)
	return cmd.Execute()
}

func setupMockServer(t *testing.T, handler http.HandlerFunc) {
	t.Helper()
	ts := httptest.NewServer(handler)
	t.Cleanup(ts.Close)

	oldAddr := serverAddr
	serverAddr = ts.URL
	t.Cleanup(func() { serverAddr = oldAddr })
}

func TestInitExplainsGitUnavailable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script stub")
	}
	repo := testutil.NewGitRepo(t)
	t.Cleanup(repo.Chdir())
	t.Cleanup(testutil.MockExecutableIsolated(t, "git", 1))
	cmd := initCmd()
	cmd.SetArgs([]string{"--no-daemon"})
	err := cmd.Execute()
	require.ErrorContains(t, err, "can't run Git")
	var exit *cli.ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 1, exit.Code)
	assert.Contains(t, exit.Hint, "roborev init")
	assert.NotContains(t, exit.Hint, "git init")
}

func TestInitNoDaemon(t *testing.T) {
	tests := []struct {
		name           string
		serverHandler  http.HandlerFunc
		setupFiles     func(t *testing.T, repo *testutil.TestRepo)
		expectContains []string
		expectNot      []string
		expectError    bool
		errorContains  string
		postCheck      func(t *testing.T, repo *testutil.TestRepo)
	}{
		{
			name: "Review Agent Cannot Run",
			serverHandler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"id":1,"root_path":"/r","name":"r","created_at":"2026-01-01T00:00:00Z","review_agent":"codex","review_agent_problem":"no configured agent available (preferred: \"codex\", backups: )"}`))
			},
			expectContains: []string{
				"Repo registered with running daemon",
				"Not reviewing yet: the review agent (codex) can't run.",
				"Run 'roborev doctor' to see why.",
			},
			expectNot: []string{"Ready!", "Setup incomplete", "new commits will be reviewed"},
		},
		{
			name: "Review Config Cannot Run",
			serverHandler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(200)
				_, _ = w.Write([]byte(`{"id":1,"root_path":"/r","name":"r","created_at":"2026-01-01T00:00:00Z","review_agent_problem":"panel team: panel member \"security\": agent \"codex\": no agents available"}`))
			},
			expectContains: []string{
				`Not reviewing yet: panel team: panel member "security": agent "codex": no agents available`,
				"Run 'roborev doctor' to see why.",
			},
			expectNot: []string{"Ready!", "Setup incomplete", "new commits will be reviewed"},
		},
		{
			name:          "Connection Error",
			serverHandler: nil, // Simulates bad connection
			expectContains: []string{
				"Daemon not running",
				"Setup incomplete",
			},
			expectNot: []string{"Ready!"},
		},
		{
			name: "Server Error 500",
			serverHandler: func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(500)
				_, _ = w.Write([]byte("database locked"))
			},
			expectContains: []string{
				"Warning: failed to register repo",
				"500",
				"Setup incomplete",
			},
			expectNot: []string{"Ready!"},
		},
		{
			name:          "Success",
			serverHandler: okHandler,
			expectContains: []string{
				"Repo registered with running daemon",
				"Ready!",
				"roborev agent setup",
			},
			expectNot: []string{"Setup incomplete"},
		},
		{
			name:          "Python post-applypatch",
			serverHandler: okHandler,
			setupFiles: func(t *testing.T, repo *testutil.TestRepo) {
				require.NoError(t, os.MkdirAll(repo.HooksDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(repo.HooksDir, "post-applypatch"), []byte("#!/usr/bin/env python3\nprint('hello')\n"), 0o755))
			},
			expectContains: []string{"Ready! Automatic review is enabled for git commit."},
		},
		{
			name:          "Installs PostRewrite Hook On Upgrade",
			serverHandler: okHandler,
			setupFiles: func(t *testing.T, repo *testutil.TestRepo) {
				err := os.MkdirAll(repo.HooksDir, 0o755)
				require.NoError(t, err)
				err = os.WriteFile(filepath.Join(repo.HooksDir, "post-commit"), []byte(githook.GeneratePostCommit()), 0o755)
				require.NoError(t, err)
			},
			postCheck: func(t *testing.T, repo *testutil.TestRepo) {
				prHookPath := filepath.Join(repo.HooksDir, "post-rewrite")
				content, err := os.ReadFile(prHookPath)
				require.NoError(t, err, "post-rewrite hook should be installed: %v")

				assert.Contains(t, string(content), "remap --quiet")
			},
		},
		{
			name:          "Warns On Non-Shell Hook",
			serverHandler: okHandler,
			setupFiles: func(t *testing.T, repo *testutil.TestRepo) {
				os.MkdirAll(repo.HooksDir, 0o755)
				os.WriteFile(
					filepath.Join(repo.HooksDir, "post-commit"),
					[]byte("#!/usr/bin/env python3\n# TODO: run roborev post-commit\nprint('hello')\n"),
					0o755,
				)
			},
			expectContains: []string{
				"non-shell interpreter",
				"roborev hook install --force",
				"your post-commit hook isn't a shell script",
				"Make the hook run 'roborev post-commit'",
			},
			postCheck: func(t *testing.T, repo *testutil.TestRepo) {
				hook := checkPostCommitHook(t.Context(), repo.Root, true)
				assert.Empty(t, hook.FixCommand)
				assert.Contains(t, hook.Details, "roborev post-commit")
				repo.WriteNamedHook("post-commit", "#!/usr/bin/env python3\nimport subprocess\nsubprocess.run(['roborev', 'post-commit'])\n")
				output := captureStdout(t, func() {
					require.NoError(t, runInit("--no-daemon"))
				})
				assert.NotContains(t, output, "Warning:")
				assert.Contains(t, output, "Ready!")
				env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, daemon: fakeDoctorDaemon{}}
				check := findDoctorCheck(t, checkDoctorRepo(env), "repo.hooks")
				assert.Equal(t, doctorOK, check.Status, check.Details)
			},
			expectNot: []string{"Ready!", "chmod"},
		},
		{
			name:          "Warns On Non-Executable Hook",
			serverHandler: okHandler,
			setupFiles: func(t *testing.T, repo *testutil.TestRepo) {
				if runtime.GOOS == "windows" {
					t.Skip("Unix executable bit")
				}
				require.NoError(t, os.MkdirAll(repo.HooksDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(repo.HooksDir, "post-commit"), []byte("#!/bin/sh\n"), 0o644))
			},
			expectContains: []string{"Git can't run your post-commit hook", "chmod +rx"},
			postCheck: func(t *testing.T, repo *testutil.TestRepo) {
				check := checkPostCommitHook(t.Context(), repo.Root, true)
				assert.Equal(t, statusMissing, check.Status)
				assert.Contains(t, check.FixCommand, "chmod +rx")
			},
			expectNot: []string{"Ready!"},
		},
		{
			name:          "Warns On Non-Executable Companion Hook",
			serverHandler: okHandler,
			setupFiles: func(t *testing.T, repo *testutil.TestRepo) {
				if runtime.GOOS == "windows" {
					t.Skip("Unix executable bit")
				}
				require.NoError(t, os.MkdirAll(repo.HooksDir, 0o755))
				require.NoError(t, os.WriteFile(filepath.Join(repo.HooksDir, "post-applypatch"), []byte("#!/bin/sh\n"), 0o644))
			},
			expectContains: []string{"Git can't run your post-applypatch hook", "chmod +rx"},
			expectNot:      []string{"Ready!"},
			postCheck: func(t *testing.T, repo *testutil.TestRepo) {
				info, err := os.Stat(filepath.Join(repo.HooksDir, "post-applypatch"))
				require.NoError(t, err)
				assert.Zero(t, info.Mode().Perm()&0o111)
			},
		},
		{
			name:          "Fails On Hook Write Error",
			serverHandler: okHandler,
			setupFiles: func(t *testing.T, repo *testutil.TestRepo) {
				os.MkdirAll(repo.HooksDir, 0o755)
				os.Chmod(repo.HooksDir, 0o555)
				t.Cleanup(func() { os.Chmod(repo.HooksDir, 0o755) })
			},
			expectError:   true,
			errorContains: "install hooks",
		},
		{
			name:          "Fails On Mixed Hook Errors",
			serverHandler: okHandler,
			setupFiles: func(t *testing.T, repo *testutil.TestRepo) {
				os.MkdirAll(repo.HooksDir, 0o755)
				os.WriteFile(
					filepath.Join(repo.HooksDir, "post-commit"),
					[]byte("#!/usr/bin/env python3\nprint('hello')\n"),
					0o755,
				)
				// Create post-rewrite as a directory so writing it fails.
				os.MkdirAll(filepath.Join(repo.HooksDir, "post-rewrite"), 0o755)
			},
			expectError:   true,
			errorContains: "install hooks",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repo := initNoDaemonSetup(t)

			if tt.setupFiles != nil {
				tt.setupFiles(t, repo)
			}

			if tt.serverHandler != nil {
				setupMockServer(t, tt.serverHandler)
			} else {
				// Simulate connection error
				oldAddr := serverAddr
				serverAddr = "http://127.0.0.1:1"
				t.Cleanup(func() { serverAddr = oldAddr })
			}

			output := captureStdout(t, func() {
				err := runInit("--no-daemon")
				assertError(t, err, tt.expectError, tt.errorContains)
			})

			for _, s := range tt.expectContains {
				assert.Contains(t, output, s)
			}
			for _, s := range tt.expectNot {
				assert.NotContains(t, output, s)
			}

			if tt.postCheck != nil {
				tt.postCheck(t, repo)
			}
		})
	}
}

func TestInitNoDaemonWithoutRuntimeReportsDaemonNotRunning(t *testing.T) {
	initNoDaemonSetup(t)
	oldAddr, oldParsed := serverAddr, parsedServerEndpoint
	serverAddr, parsedServerEndpoint = "", nil
	t.Cleanup(func() { serverAddr, parsedServerEndpoint = oldAddr, oldParsed })

	output := captureStdout(t, func() {
		require.NoError(t, runInit("--no-daemon"))
	})

	assert.Contains(t, output, "Daemon not running (use 'roborev daemon start' or systemctl)")
	assert.NotContains(t, output, "failed to register repo")
}

func TestInitWithAgentKeepsExistingRepoConfig(t *testing.T) {
	repo := initNoDaemonSetup(t)
	setupMockServer(t, okHandler)
	path := filepath.Join(repo.Root, ".roborev.toml")
	const original = "agent = 'opencode'\nreview_agent = 'codex'\n"
	require.NoError(t, os.WriteFile(path, []byte(original), 0o600))

	output := captureStdout(t, func() {
		require.NoError(t, runInit("--no-daemon", "--agent", "opencode"))
	})

	assert.Contains(t, output, ".roborev.toml already exists, so --agent didn't change it")
	assert.Contains(t, output, "To set this repo's default agent, set agent = 'opencode' in .roborev.toml, above any [section]")
	assert.Contains(t, output, "Workflow settings in .roborev.toml, like review_agent, override that default")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, original, string(data))
}

func TestInitNoDaemonWithAgentCreatesCommentedRepoConfig(t *testing.T) {
	repo := initNoDaemonSetup(t)
	setupMockServer(t, okHandler)

	output := captureStdout(t, func() {
		require.NoError(t, runInit("--no-daemon", "--agent", "codex"), "init failed")
	})

	require.False(t, !strings.Contains(output, "Created ") || !strings.Contains(output, ".roborev.toml"), "init output missing repo config creation message:\n%s", output)

	data, err := os.ReadFile(filepath.Join(repo.Root, ".roborev.toml"))
	require.NoError(t, err, "read repo config")
	got := string(data)
	for _, want := range []string{
		"# Default agent for this repo when no workflow-specific agent is set.\n",
		"agent = 'codex'",
	} {
		require.Contains(t, got, want, "repo config missing %q:\n%s", want, got)
	}
}

func TestInitNoDaemonEnsuresSnapshotDirGitignored(t *testing.T) {
	for _, tc := range []struct {
		name, config, dir string
	}{
		{"default", "", ".roborev"},
		{"configured", "snapshot_dir = \"var/roborev\"\n", "var/roborev"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := initNoDaemonSetup(t)
			if tc.config != "" {
				require.NoError(t, os.WriteFile(filepath.Join(repo.Root, ".roborev.toml"), []byte(tc.config), 0o644))
			}
			setupMockServer(t, okHandler)

			require.NoError(t, runInit("--no-daemon"))

			data, err := os.ReadFile(filepath.Join(repo.Root, ".gitignore"))
			require.NoError(t, err)
			assert.Contains(t, string(data), "# roborev snapshots\n/"+tc.dir+"/\n")

			check := exec.CommandContext(t.Context(), "git", "-C", repo.Root, "check-ignore", "--quiet", "--no-index", tc.dir+"/roborev-snapshot-x/file.diff")
			require.NoError(t, check.Run())
		})
	}
}

func TestInitNoDaemonWithBinaryInstallsHooksUsingSpecifiedBinary(t *testing.T) {
	repo := initNoDaemonSetup(t)
	binPath := filepath.Join(t.TempDir(), "roborev")
	require.NoError(t, os.WriteFile(binPath, []byte("#!/bin/sh\nexit 0\n"), 0o755))
	setupMockServer(t, okHandler)

	require.NoError(t, runInit("--no-daemon", "--binary", binPath))

	for _, hookName := range []string{"post-commit", "post-rewrite"} {
		content, err := os.ReadFile(filepath.Join(repo.HooksDir, hookName))
		require.NoError(t, err)
		assert.Contains(t, string(content), fmt.Sprintf("ROBOREV=%q", binPath))
	}
}

func TestInitNoDaemonLeavesExistingSnapshotIgnoreRuleAlone(t *testing.T) {
	repo := initNoDaemonSetup(t)
	require.NoError(t, os.WriteFile(
		filepath.Join(repo.Root, ".gitignore"),
		[]byte(".roborev/\n"),
		0o644,
	))
	setupMockServer(t, okHandler)

	require.NoError(t, runInit("--no-daemon"))

	data, err := os.ReadFile(filepath.Join(repo.Root, ".gitignore"))
	require.NoError(t, err)
	assert.Equal(t, ".roborev/\n", string(data))
}

func TestInitNoDaemonRefusesTrackedSnapshotDir(t *testing.T) {
	repo := initNoDaemonSetup(t)
	repo.Config("user.email", testutil.GitUserEmail)
	repo.Config("user.name", testutil.GitUserName)
	repo.WriteFile(".roborev/tracked.txt", "tracked\n")
	repo.RunGit("add", "-f", ".roborev/tracked.txt")
	repo.RunGit("commit", "-m", "track roborev dir")
	setupMockServer(t, okHandler)

	err := runInit("--no-daemon")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "tracked files")
}

func TestInitNoDaemonRefusesSnapshotDirSymlink(t *testing.T) {
	repo := initNoDaemonSetup(t)
	outside := t.TempDir()
	require.NoError(t, os.Symlink(outside, filepath.Join(repo.Root, ".roborev")))
	setupMockServer(t, okHandler)

	err := runInit("--no-daemon")

	require.Error(t, err)
	assert.Contains(t, err.Error(), "symlinks")
}

func TestInitNoDaemonRefusesGitignoreSymlink(t *testing.T) {
	repo := initNoDaemonSetup(t)
	target := filepath.Join(repo.Root, "target-ignore")
	require.NoError(t, os.WriteFile(target, []byte(""), 0o644))
	require.NoError(t, os.Symlink(target, filepath.Join(repo.Root, ".gitignore")))
	setupMockServer(t, okHandler)

	err := runInit("--no-daemon")

	require.Error(t, err)
	assert.Contains(t, err.Error(), ".gitignore")
	assert.Contains(t, err.Error(), "symlink")
}

// chdirToLinkedWorktree adds a linked worktree of repo, changes into it, and
// returns its path.
func chdirToLinkedWorktree(t *testing.T, repo *testutil.TestRepo) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	repo.Run("worktree", "add", resolved, "-b", "wt")
	chdir(t, resolved)
	return resolved
}

func TestInstallHookFromLinkedWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses Unix worktree semantics")
	}

	// Set up a main repo with a relative core.hooksPath but
	// no hooks installed yet.
	repo := testutil.NewTestRepoWithCommit(t)
	customHooks := filepath.Join(repo.Root, ".githooks")
	require.NoError(t, os.MkdirAll(customHooks, 0o755))

	repo.Run("config", "core.hooksPath", ".githooks")

	chdirToLinkedWorktree(t, repo)

	installCmd := installHookCmd()
	installCmd.SetArgs([]string{})
	require.NoError(t, installCmd.Execute())

	// The hooks should be installed in the main repo's .githooks.
	for _, name := range []string{"post-commit", "post-rewrite"} {
		_, err := os.Stat(filepath.Join(customHooks, name))
		assert.NoError(t, err,
			"%s should exist in shared hooks dir", name)
	}
}

func TestInstallHookFromLinkedWorktreeWithTrackedHooks(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses Unix worktree semantics")
	}

	// A committed .githooks directory is branch content: each worktree
	// runs its own checked-out copy.
	repo := testutil.NewTestRepoWithCommit(t)
	customHooks := filepath.Join(repo.Root, ".githooks")
	require.NoError(t, os.MkdirAll(customHooks, 0o755))
	require.NoError(t, os.WriteFile(
		filepath.Join(customHooks, "pre-commit"), []byte("#!/bin/sh\n"), 0o755,
	))

	repo.Run("add", ".githooks")
	repo.Run("commit", "-m", "add tracked hooks")
	repo.Run("config", "core.hooksPath", ".githooks")

	resolved := chdirToLinkedWorktree(t, repo)

	installCmd := installHookCmd()
	installCmd.SetArgs([]string{})
	require.NoError(t, installCmd.Execute())

	assert.Equal(t, ".githooks", repo.Run("-C", resolved, "config", "core.hooksPath"),
		"tracked hooks path must stay relative")
	for _, name := range []string{"post-commit", "post-rewrite"} {
		_, err := os.Stat(filepath.Join(resolved, ".githooks", name))
		require.NoError(t, err, "%s should exist in the worktree's hooks", name)
		_, err = os.Stat(filepath.Join(customHooks, name))
		assert.ErrorIs(t, err, fs.ErrNotExist,
			"%s should not be written to the main checkout", name)
	}
}

func TestUninstallHookFromLinkedWorktree(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("test uses Unix worktree semantics")
	}

	// Set up a main repo with a relative core.hooksPath and
	// installed hooks.
	repo := testutil.NewTestRepoWithCommit(t)
	customHooks := filepath.Join(repo.Root, ".githooks")
	require.NoError(t, os.MkdirAll(customHooks, 0o755))

	// Set relative core.hooksPath, install hooks.
	repo.Run("config", "core.hooksPath", ".githooks")
	for _, name := range []string{"post-commit", "post-rewrite"} {
		var content string
		if name == "post-commit" {
			content = githook.GeneratePostCommit()
		} else {
			content = githook.GeneratePostRewrite()
		}
		require.NoError(t, os.WriteFile(
			filepath.Join(customHooks, name),
			[]byte(content), 0o755,
		))
	}

	chdirToLinkedWorktree(t, repo)

	cmd := uninstallHookCmd()
	require.NoError(t, cmd.Execute())

	// The hooks in the main repo's .githooks should be removed.
	for _, name := range []string{"post-commit", "post-rewrite"} {
		_, err := os.Stat(filepath.Join(customHooks, name))
		assert.ErrorIs(t, err, fs.ErrNotExist,
			"%s should be removed from shared hooks dir", name)
	}
}

func setupIgnoredHooks(t *testing.T) (*testutil.TestRepo, string) {
	t.Helper()
	repo := initNoDaemonSetup(t)
	cfg := testutil.UseIsolatedGlobalGitConfig(t, t.TempDir())
	global := t.TempDir()
	repo.RunGit("config", "--file", cfg, "core.hooksPath", global)
	return repo, global
}

func TestInitIgnoredHooks(t *testing.T) {
	_, global := setupIgnoredHooks(t)
	setupMockServer(t, okHandler)
	run := func() string {
		return captureStdout(t, func() { require.NoError(t, runInit("--no-daemon")) })
	}
	output := run()
	assert.Contains(t, output, global)
	assert.Contains(t, output, "Reviews may not run: Git")
	assert.NotContains(t, output, "Ready!")
	setupMockServer(t, func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, daemon.RegisterRepoResponse{ReviewAgentProblem: "no review agent"})
	})
	output = run()
	assert.Contains(t, output, "Not reviewing yet: no review agent")
}

func TestInstallIgnoredHooks(t *testing.T) {
	repo, global := setupIgnoredHooks(t)
	run := func(args []string, wantErr error) {
		t.Helper()
		output := captureStdout(t, func() {
			cmd := installHookCmd()
			cmd.SetArgs(args)
			require.ErrorIs(t, cmd.Execute(), wantErr)
		})
		assert.Contains(t, output, "Reviews may not run")
		assert.Contains(t, output, global)
	}
	run([]string{}, nil)
	run([]string{"repair"}, nil)
	repo.WriteNamedHook("pre-push", "#!/usr/bin/env python3\n")
	run([]string{}, githook.ErrNonShellHook)
}

func TestQuickstartIgnoredNonExecutableHook(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable bit")
	}
	repo, global := setupIgnoredHooks(t)
	repo.WriteNamedHook("post-commit", githook.GeneratePostCommit())
	path := filepath.Join(repo.HooksDir, "post-commit")
	require.NoError(t, os.Chmod(path, 0o644))
	check := checkPostCommitHook(t.Context(), repo.Root, true)
	assert.Contains(t, check.FixCommand, path)
	assert.NotContains(t, check.FixCommand, global)
	assert.Contains(t, check.Details, "config --local core.hooksPath")
	assert.Contains(t, check.Details, global)
}

func TestDoctorIgnoredHooks(t *testing.T) {
	repo, global := setupIgnoredHooks(t)
	repo.WriteNamedHook("post-commit", githook.GeneratePostCommit())
	env := &doctorEnv{ctx: t.Context(), repoPath: repo.Root, daemon: fakeDoctorDaemon{}}
	check := findDoctorCheck(t, checkDoctorRepo(env), "repo.hooks")
	assert.Equal(t, doctorWarn, check.Status)
	assert.Equal(t, "Git uses another hooks directory; reviews may not run", check.Summary)
	assert.Contains(t, strings.Join(check.Details, "\n"), global)
	if runtime.GOOS != "windows" {
		require.NoError(t, os.Chmod(filepath.Join(repo.HooksDir, "post-commit"), 0o644))
		check = findDoctorCheck(t, checkDoctorRepo(env), "repo.hooks")
		assert.Contains(t, check.Fix, "chmod +rx")
		assert.Contains(t, strings.Join(check.Details, "\n"), "config --local core.hooksPath")
	}
}

func setupHuskyHooks(t *testing.T) (*testutil.TestRepo, string) {
	t.Helper()
	repo := initNoDaemonSetup(t)
	dir := filepath.Join(repo.Root, ".husky", "_")
	repo.Run("config", "core.hooksPath", dir)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for _, name := range githook.HookNames {
		require.NoError(t, os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\n. \"${0%/*}/h\"\n"), 0o644))
	}
	return repo, dir
}

func TestHuskyPermissions(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Unix executable bit")
	}
	repo, dir := setupHuskyHooks(t)
	setupMockServer(t, okHandler)
	output := captureStdout(t, func() { require.NoError(t, runInit("--no-daemon")) })
	path := filepath.Join(dir, "post-commit")
	assert.Contains(t, output, path)
	assert.Contains(t, checkPostCommitHook(t.Context(), repo.Root, true).FixCommand, path)
}

func TestHuskyUninstall(t *testing.T) {
	_, dir := setupHuskyHooks(t)
	for _, hooks := range []string{filepath.Dir(dir), dir} {
		require.NoError(t, githook.InstallAllWithOptions(hooks, githook.InstallOptions{}))
	}
	require.NoError(t, uninstallHookCmd().Execute())
	for _, name := range githook.HookNames {
		assert.NoFileExists(t, filepath.Join(filepath.Dir(dir), name))
		data, err := os.ReadFile(filepath.Join(dir, name))
		require.NoError(t, err)
		assert.Contains(t, string(data), "/h\"")
		assert.NotContains(t, string(data), "roborev")
	}
}
