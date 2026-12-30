package storage

import (
	"database/sql"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupDBAndRepo is a helper that opens a test database and creates a repository.
func setupDBAndRepo(t *testing.T, name string) (*DB, *Repo) {
	t.Helper()
	db := openTestDB(t)
	repo := createRepo(t, db, filepath.Join(t.TempDir(), name))
	return db, repo
}

// completeTestJob is a helper that claims and completes a job.
func completeTestJob(t *testing.T, db *DB, jobID int64, output string) {
	t.Helper()
	claimJob(t, db, "worker-1")
	require.NoError(t, completeReviewFixture(db, jobID, "codex", "prompt", output), "CompleteJob failed")
}

func TestEnqueuePromptJob(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name        string
		opts        EnqueueOpts
		wantJob     func(*testing.T, *ReviewJob)
		checkClaim  bool
		wantClaimed func(*testing.T, *ReviewJob)
		checkSQL    func(*testing.T, *DB, int64)
	}{
		{
			name: "creates job with custom prompt",
			opts: EnqueueOpts{
				Agent:     "claude-code",
				Reasoning: "thorough",
				Prompt:    "Explain the architecture of this codebase",
			},
			wantJob: func(t *testing.T, j *ReviewJob) {
				assert.Equal(t, "prompt", j.GitRef)
				assert.Equal(t, "claude-code", j.Agent)
				assert.Equal(t, "thorough", j.Reasoning)
				assert.Equal(t, "Explain the architecture of this codebase", j.Prompt)
				assert.Equal(t, JobStatusQueued, j.Status)
			},
			checkSQL: func(t *testing.T, db *DB, jobID int64) {
				var gitRef string
				err := db.QueryRowContext(t.Context(), "SELECT git_ref FROM review_jobs WHERE id = ?", jobID).Scan(&gitRef)
				require.NoError(t, err, "Failed to query git_ref: %v")

				assert.Equal(t, "prompt", gitRef)
			},
		},
		{
			name: "defaults reasoning to thorough",
			opts: EnqueueOpts{
				Agent:  "codex",
				Prompt: "test prompt",
			},
			wantJob: func(t *testing.T, j *ReviewJob) {
				assert.Equal(t, "thorough", j.Reasoning)
			},
		},
		{
			name: "claimed job has prompt loaded",
			opts: EnqueueOpts{
				Agent:     "claude-code",
				Reasoning: "standard",
				Prompt:    "Find security issues in the codebase",
			},
			checkClaim: true,
			wantClaimed: func(t *testing.T, j *ReviewJob) {
				assert.Equal(t, "prompt", j.GitRef)
				assert.Equal(t, "Find security issues in the codebase", j.Prompt)
			},
		},
		{
			name: "agentic flag persists and is claimed correctly",
			opts: EnqueueOpts{
				Agent:   "claude-code",
				Prompt:  "Test agentic prompt",
				Agentic: true,
			},
			wantJob: func(t *testing.T, j *ReviewJob) {
				assert.True(t, j.Agentic)
			},
			checkClaim: true,
			wantClaimed: func(t *testing.T, j *ReviewJob) {
				assert.True(t, j.Agentic)
			},
			checkSQL: func(t *testing.T, db *DB, jobID int64) {
				var agentic bool
				err := db.QueryRowContext(t.Context(), "SELECT agentic FROM review_jobs WHERE id = ?", jobID).Scan(&agentic)
				require.NoError(t, err, "Failed to query agentic: %v")

				assert.True(t, agentic, "DB agentic = false, want true")
			},
		},
		{
			name: "agentic flag defaults to false",
			opts: EnqueueOpts{
				Agent:     "codex",
				Reasoning: "standard",
				Prompt:    "Non-agentic prompt",
			},
			wantJob: func(t *testing.T, j *ReviewJob) {
				assert.False(t, j.Agentic)
			},
			checkClaim: true,
			wantClaimed: func(t *testing.T, j *ReviewJob) {
				assert.False(t, j.Agentic)
			},
			checkSQL: func(t *testing.T, db *DB, jobID int64) {
				var agentic bool
				err := db.QueryRowContext(t.Context(), "SELECT agentic FROM review_jobs WHERE id = ?", jobID).Scan(&agentic)
				require.NoError(t, err, "Failed to query agentic: %v")

				assert.False(t, agentic, "DB agentic = true, want false")
			},
		},
		{
			name: "ClaimJob loads output_prefix",
			opts: EnqueueOpts{
				Agent:        "test",
				Prompt:       "compact prompt",
				OutputPrefix: "## Compact Analysis\n\n---\n\n",
			},
			checkClaim: true,
			wantClaimed: func(t *testing.T, j *ReviewJob) {
				want := "## Compact Analysis\n\n---\n\n"
				assert.Equal(t, want, j.OutputPrefix)
			},
		},
		{
			name: "ClaimJob returns empty OutputPrefix when not set",
			opts: EnqueueOpts{
				Agent:  "test",
				Prompt: "plain prompt",
			},
			checkClaim: true,
			wantClaimed: func(t *testing.T, j *ReviewJob) {
				assert.Empty(t, j.OutputPrefix)
			},
		},
		{
			name: "custom label sets git_ref",
			opts: EnqueueOpts{
				Agent:  "test",
				Prompt: "Test prompt",
				Label:  "test-fixtures",
			},
			wantJob: func(t *testing.T, j *ReviewJob) {
				assert.Equal(t, "test-fixtures", j.GitRef)
			},
			checkClaim: true,
			wantClaimed: func(t *testing.T, j *ReviewJob) {
				assert.Equal(t, "test-fixtures", j.GitRef)
			},
			checkSQL: func(t *testing.T, db *DB, jobID int64) {
				var gitRef string
				err := db.QueryRowContext(t.Context(), "SELECT git_ref FROM review_jobs WHERE id = ?", jobID).Scan(&gitRef)
				require.NoError(t, err, "Failed to query git_ref: %v")

				assert.Equal(t, "test-fixtures", gitRef)
			},
		},
		{
			name: "empty label defaults to prompt",
			opts: EnqueueOpts{
				Agent:  "test",
				Prompt: "Test prompt",
			},
			wantJob: func(t *testing.T, j *ReviewJob) {
				assert.Equal(t, "prompt", j.GitRef)
			},
		},
		{
			name: "run label",
			opts: EnqueueOpts{
				Agent:  "test",
				Prompt: "Test prompt",
				Label:  "run",
			},
			wantJob: func(t *testing.T, j *ReviewJob) {
				assert.Equal(t, "run", j.GitRef)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			repoName := "prompt-test-" + strings.ReplaceAll(tt.name, " ", "-")
			db, repo := setupDBAndRepo(t, repoName)

			opts := tt.opts
			opts.RepoID = repo.ID
			job := mustEnqueuePromptJob(t, db, opts)

			if tt.wantJob != nil {
				tt.wantJob(t, job)
			}

			if tt.checkSQL != nil {
				tt.checkSQL(t, db, job.ID)
			}

			if tt.checkClaim {
				claimed := claimJob(t, db, "test-worker")
				if tt.wantClaimed != nil {
					tt.wantClaimed(t, claimed)
				}
			}
		})
	}
}

func TestPromptJobOutputProcessing(t *testing.T) {
	t.Parallel()
	t.Run("output_prefix is prepended to review output", func(t *testing.T) {
		db, repo := setupDBAndRepo(t, "output-prefix-test")

		outputPrefix := "## Test Analysis\n\n**Files:**\n- file1.go\n- file2.go\n\n---\n\n"
		job := mustEnqueuePromptJob(t, db, EnqueueOpts{
			RepoID:       repo.ID,
			Agent:        "test",
			Prompt:       "Test prompt",
			OutputPrefix: outputPrefix,
		})

		agentOutput := "No issues found."
		completeTestJob(t, db, job.ID, agentOutput)

		// Fetch the review and verify prefix was prepended
		review, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err, "GetReviewByJobID failed: %v")

		expectedOutput := outputPrefix + agentOutput
		assert.Equal(t, expectedOutput, review.Output)
	})

	t.Run("empty output_prefix leaves output unchanged", func(t *testing.T) {
		db, repo := setupDBAndRepo(t, "empty-prefix-test")

		job := mustEnqueuePromptJob(t, db, EnqueueOpts{
			RepoID:       repo.ID,
			Agent:        "test",
			Prompt:       "Test prompt",
			OutputPrefix: "", // Empty prefix
		})

		agentOutput := "Analysis complete."
		completeTestJob(t, db, job.ID, agentOutput)

		// Fetch the review and verify output is unchanged
		review, err := db.GetReviewByJobID(job.ID)
		require.NoError(t, err, "GetReviewByJobID failed: %v")

		assert.Equal(t, review.Output, agentOutput)
	})
}

func TestRenameRepo(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "rename-test")
	initialPath := repo.RootPath

	t.Run("rename by path", func(t *testing.T) {
		affected, err := db.RenameRepo(initialPath, "new-name")
		require.NoError(t, err, "RenameRepo failed: %v")

		assert.EqualValues(t, 1, affected)

		// Verify the rename
		updated, err := db.GetRepoByID(repo.ID)
		require.NoError(t, err, "GetRepoByID failed: %v")

		assert.Equal(t, "new-name", updated.Name)
	})

	t.Run("rename by name", func(t *testing.T) {
		renamed, err := db.RenameRepoByName("new-name", "another-name")
		require.NoError(t, err, "RenameRepo failed: %v")
		require.NotNil(t, renamed)
		assert.Equal(t, repo.ID, renamed.ID)
		assert.Equal(t, "another-name", renamed.Name)

		updated, err := db.GetRepoByID(repo.ID)
		require.NoError(t, err, "GetRepoByID failed: %v")

		assert.Equal(t, "another-name", updated.Name)
	})

	t.Run("rename nonexistent repo returns 0", func(t *testing.T) {
		affected, err := db.RenameRepo("nonexistent", "something")
		require.NoError(t, err, "RenameRepo failed: %v")

		assert.EqualValues(t, 0, affected)
	})
}

func TestRepoReviewStateLifecycle(t *testing.T) {
	t.Parallel()
	for _, operation := range []string{"move", "merge", "delete"} {
		t.Run(operation, func(t *testing.T) {
			t.Parallel()
			db := openTestDB(t)
			ctx := t.Context()
			source := createRepo(t, db, filepath.Join(t.TempDir(), "source"))
			require.NoError(t, db.SetRepoReviewState(ctx, source.RootPath, RepoReviewsPaused))
			switch operation {
			case "move":
				newPath := filepath.Join(t.TempDir(), "moved")
				require.NoError(t, db.MoveRepo(source.ID, newPath, ""))
				state, err := db.RepoReviewState(ctx, newPath)
				require.NoError(t, err)
				assert.Equal(t, RepoReviewsPaused, state)
			case "merge":
				target := createRepo(t, db, filepath.Join(t.TempDir(), "target"))
				_, err := db.MergeRepos(source.ID, target.ID)
				require.NoError(t, err)
			case "delete":
				require.NoError(t, db.DeleteRepo(source.ID, false))
			}
			state, err := db.RepoReviewState(ctx, source.RootPath)
			require.NoError(t, err)
			assert.Empty(t, state)
		})
	}
}

func TestGetRepoByName(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "getbyname-test")

	t.Run("found", func(t *testing.T) {
		found, err := db.GetRepoByName("getbyname-test")
		require.NoError(t, err, "GetRepoByName failed: %v")

		assert.Equal(t, found.ID, repo.ID)
	})

	t.Run("not found", func(t *testing.T) {
		_, err := db.GetRepoByName("nonexistent")
		require.Error(t, err)
	})
}

func TestGetRepoByPathParsesCreatedAt(t *testing.T) {
	t.Parallel()
	// SQLite CURRENT_TIMESTAMP has 1-second UTC resolution.
	before := time.Now().UTC().Truncate(time.Second)
	db, repo := setupDBAndRepo(t, "created-at-test")
	after := time.Now().UTC()

	found, err := db.GetRepoByPath(repo.RootPath)
	require.NoError(t, err)
	assert.False(t, found.CreatedAt.IsZero(), "CreatedAt should not be zero (SQLite CURRENT_TIMESTAMP must be parsed)")
	assert.False(t, found.CreatedAt.Before(before), "CreatedAt %v should not predate repo creation %v", found.CreatedAt, before)
	assert.False(t, found.CreatedAt.After(after), "CreatedAt %v should not postdate repo creation %v", found.CreatedAt, after)
}

func TestDeleteRepoCascadeDeletesCommits(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "delete-commits-test")
	commit1 := createCommit(t, db, repo.ID, "del-commit-1")
	commit2 := createCommit(t, db, repo.ID, "del-commit-2")
	enqueueJob(t, db, repo.ID, commit1.ID, "del-commit-1")
	enqueueJob(t, db, repo.ID, commit2.ID, "del-commit-2")

	// Verify commits exist before delete
	var beforeCount int
	db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE repo_id = ?`, repo.ID).Scan(&beforeCount)
	assert.Equal(t, 2, beforeCount)

	err := db.DeleteRepo(repo.ID, true)
	require.NoError(t, err, "DeleteRepo with cascade failed: %v")

	// Verify commits are deleted
	var afterCount int
	db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM commits WHERE repo_id = ?`, repo.ID).Scan(&afterCount)
	assert.Equal(t, 0, afterCount)
}

func TestDeleteRepoCascadeDeletesLegacyCommitResponses(t *testing.T) {
	t.Parallel()
	db, repo := setupDBAndRepo(t, "delete-legacy-resp-test")
	commit := createCommit(t, db, repo.ID, "legacy-resp-commit")

	// Add legacy commit-based comment (not job-based)
	_, err := db.AddComment(commit.ID, "reviewer", "Legacy comment on commit")
	require.NoError(t, err, "AddComment failed: %v")

	// Verify comment exists
	var beforeCount int
	db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM responses WHERE commit_id = ?`, commit.ID).Scan(&beforeCount)
	assert.Equal(t, 1, beforeCount)

	err = db.DeleteRepo(repo.ID, true)
	require.NoError(t, err, "DeleteRepo with cascade failed: %v")

	// Verify legacy responses are deleted (by checking all responses - commit is gone)
	var afterCount int
	db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM responses WHERE commit_id = ?`, commit.ID).Scan(&afterCount)
	assert.Equal(t, 0, afterCount)
}

// TestRetriedReviewJobNotRoutedAsPromptJob verifies that when a review
// job is retried, the saved prompt from the first run does not cause
// the job to be misidentified as a prompt-native job (task/compact).
// This is the storage-level regression test for the UsesStoredPrompt gate.
func TestRetriedReviewJobNotRoutedAsPromptJob(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name               string
		setupJob           func(t *testing.T, db *DB, repoID int64) *ReviewJob
		manuallySavePrompt bool
		expectedJobType    string
		expectStoredPrompt bool
		expectedPrompt     string
	}{
		{
			name: "review job",
			setupJob: func(t *testing.T, db *DB, repoID int64) *ReviewJob {
				commit := createCommit(t, db, repoID, "retry-sha1")
				return enqueueJob(t, db, repoID, commit.ID, "retry-sha1")
			},
			manuallySavePrompt: true,
			expectedJobType:    JobTypeReview,
			expectStoredPrompt: false,
			expectedPrompt:     "Saved prompt...",
		},
		{
			name: "task job",
			setupJob: func(t *testing.T, db *DB, repoID int64) *ReviewJob {
				return mustEnqueuePromptJob(t, db, EnqueueOpts{
					RepoID: repoID,
					Agent:  "test",
					Prompt: "Analyze the codebase architecture",
				})
			},
			manuallySavePrompt: false,
			expectedJobType:    JobTypeTask,
			expectStoredPrompt: true,
			expectedPrompt:     "Analyze the codebase architecture",
		},
		{
			name: "compact job",
			setupJob: func(t *testing.T, db *DB, repoID int64) *ReviewJob {
				return mustEnqueuePromptJob(t, db, EnqueueOpts{
					RepoID:  repoID,
					Agent:   "test",
					Prompt:  "Verify these findings are still relevant...",
					JobType: JobTypeCompact,
					Label:   "compact",
				})
			},
			manuallySavePrompt: false,
			expectedJobType:    JobTypeCompact,
			expectStoredPrompt: true,
			expectedPrompt:     "Verify these findings are still relevant...",
		},
		{
			name: "dirty job",
			setupJob: func(t *testing.T, db *DB, repoID int64) *ReviewJob {
				return mustEnqueuePromptJob(t, db, EnqueueOpts{
					RepoID:      repoID,
					Agent:       "test",
					GitRef:      "dirty",
					DiffContent: "diff --git a/file.go b/file.go\n+new line",
				})
			},
			manuallySavePrompt: true,
			expectedJobType:    JobTypeDirty,
			expectStoredPrompt: false,
			expectedPrompt:     "Saved prompt...",
		},
		{
			name: "range job",
			setupJob: func(t *testing.T, db *DB, repoID int64) *ReviewJob {
				return mustEnqueuePromptJob(t, db, EnqueueOpts{
					RepoID: repoID,
					Agent:  "test",
					GitRef: "abc123..def456",
				})
			},
			manuallySavePrompt: true,
			expectedJobType:    JobTypeRange,
			expectStoredPrompt: false,
			expectedPrompt:     "Saved prompt...",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			db, repo := setupDBAndRepo(t, "retry-"+strings.ReplaceAll(tt.name, " ", "-"))

			job := tt.setupJob(t, db, repo.ID)
			assert.Equal(t, tt.expectedJobType, job.JobType)

			claimed := claimJob(t, db, "worker-1")

			if tt.manuallySavePrompt {
				require.NoError(t, db.SaveJobPrompt(claimed.ID, "Saved prompt..."), "SaveJobPrompt failed")
			}

			retried, err := db.RetryJob(claimed.ID, "", 3, 0)
			require.NoError(t, err, "RetryJob failed: %v")

			assert.True(t, retried)

			reclaimed := claimJob(t, db, "worker-2")
			assert.Equal(t, reclaimed.UsesStoredPrompt(), tt.expectStoredPrompt)
			assert.Equal(t, tt.expectedPrompt, reclaimed.Prompt)
		})
	}
}

func TestRepoNameAmbiguity(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	root := t.TempDir()
	var repos []*Repo
	for _, checkout := range []string{"z-checkout", "a-checkout", "m-checkout"} {
		repo := createRepo(t, db, filepath.Join(root, checkout))
		_, err := db.RenameRepo(repo.RootPath, "widgets")
		require.NoError(t, err)
		repos = append(repos, repo)
	}

	found, err := db.GetRepoByName("widgets")
	require.Error(t, err)
	assert.Nil(t, found)
	ambiguity, ok := errors.AsType[*AmbiguousRepoNameError](err)
	require.True(t, ok)
	assert.Equal(t, []string{repos[1].RootPath, repos[2].RootPath, repos[0].RootPath}, ambiguity.Paths)
	assert.Contains(t, err.Error(), "ambiguous")
	assert.Contains(t, err.Error(), "use a repository path")
	for _, repo := range repos {
		assert.Contains(t, err.Error(), repo.RootPath)
	}
	assert.Less(t, strings.Index(err.Error(), repos[1].RootPath), strings.Index(err.Error(), repos[2].RootPath))
	assert.Less(t, strings.Index(err.Error(), repos[2].RootPath), strings.Index(err.Error(), repos[0].RootPath))

	for _, newName := range []string{"friendly", "widgets"} {
		renamed, err := db.RenameRepoByName("widgets", newName)
		require.Error(t, err)
		assert.Nil(t, renamed)
		ambiguity, ok := errors.AsType[*AmbiguousRepoNameError](err)
		require.True(t, ok)
		assert.Equal(t, "widgets", ambiguity.Name)
		for _, repo := range repos {
			stored, err := db.GetRepoByID(repo.ID)
			require.NoError(t, err)
			assert.Equal(t, "widgets", stored.Name)
		}
	}
}

func TestRenameRepoByNameReturnsSelectedRepo(t *testing.T) {
	t.Parallel()
	db, source := setupDBAndRepo(t, "source")
	db.SetMaxOpenConns(1)
	target := createRepo(t, db, filepath.Join(t.TempDir(), "friendly"))
	renamed, err := db.RenameRepoByName(source.Name, target.Name)
	require.NoError(t, err)
	require.NotNil(t, renamed)
	assert.Equal(t, source.ID, renamed.ID)
	assert.Equal(t, source.RootPath, renamed.RootPath)
	assert.Equal(t, target.Name, renamed.Name)
	stored, err := db.GetRepoByID(target.ID)
	require.NoError(t, err)
	assert.Equal(t, target.Name, stored.Name)
	_, err = db.RenameRepoByName("missing", "friendly")
	require.ErrorIs(t, err, sql.ErrNoRows)
}
