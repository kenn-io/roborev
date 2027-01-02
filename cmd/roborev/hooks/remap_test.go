package hooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/postcommit"
)

func TestRemapStdinParsing(t *testing.T) {
	readErr := errors.New("read error")
	tests := []struct {
		name        string
		input       io.Reader
		expected    [][2]string
		expectedErr error
	}{
		{
			name:  "HappyPath",
			input: strings.NewReader("abc123 def456\nfoo bar\n\n  baz qux  \n"),
			expected: [][2]string{
				{"abc123", "def456"},
				{"foo", "bar"},
				{"baz", "qux"},
			},
		},
		{
			name:  "MalformedLines",
			input: strings.NewReader("abc123 def456\nonlyone\n\n  baz qux  \n"),
			expected: [][2]string{
				{"abc123", "def456"},
				{"baz", "qux"},
			},
		},
		{
			name:        "ScannerError",
			input:       iotest.ErrReader(readErr),
			expectedErr: readErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRemapPairs(tt.input)
			if tt.expectedErr != nil {
				require.ErrorIs(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)

			assert.True(t, reflect.DeepEqual(got, tt.expected))
		})
	}
}

func TestGitSHAValidation(t *testing.T) {
	sha256Valid := "abc123def456abc123def456abc123def456abc1" +
		"aabbccddeeff00112233aabb"
	tests := []struct {
		name  string
		input string
		valid bool
	}{
		{"ValidSHA1", "abc123def456abc123def456abc123def456abc1", true},
		{"ZeroSHA1", "0000000000000000000000000000000000000000", true},
		{"AllAlphaSHA1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", true},
		{"ValidSHA256", sha256Valid, true},
		{"TooShort", "abc123", false},
		{"UppercaseInvalid", "ABC123DEF456ABC123DEF456ABC123DEF456ABC1", false},
		{"FlagInjection", "--option", false},
		{"ShortFlag", "-n1", false},
		{"TooLong41Chars", "abc123def456abc123def456abc123def456abc1x", false},
		{"TooShort39Chars", "abc123def456abc123def456abc123def456abc", false},
		{"NonHex", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", false},
		{"TrailingSpace", "abc123def456abc123def456abc123def456abc1 ", false},
		{"TooLongSHA256Plus2", sha256Valid + "aa", false},
		{"TooShortSHA256Minus1", sha256Valid[:63], false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := gitSHAPattern.MatchString(tt.input)
			assert.Equal(t, got, tt.valid)
		})
	}
}

func TestRemapStartsDaemonForCleanRewrite(t *testing.T) {
	repo := clitest.NewGitRepo(t)
	t.Chdir(repo.Dir)
	repo.CommitFile("base", "base", "base")
	oldSHA := repo.CommitFile("file", "change", "original")
	repo.Run("commit", "--amend", "-m", "rewritten")
	newSHA := repo.Run("rev-parse", "HEAD")
	pair := oldSHA + " " + newSHA
	clitest.IsolateDaemonSelection(t)
	lifecycle.GetAnyRunningDaemon = func() (*daemonapi.RuntimeInfo, error) { return nil, os.ErrNotExist }
	lifecycle.CleanupZombieDaemons = func() int { return 0 }
	requests := make(chan daemonapi.RemapRequest, 1)
	starts := 0
	lifecycle.StartDaemonForEnsure = func() error {
		starts++
		mux := http.NewServeMux()
		mux.HandleFunc("/api/remap", func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.RemapRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			requests <- req
			_, _ = io.WriteString(w, `{"remapped":1}`)
		})
		clitest.DaemonFromHandler(t, mux)
		return nil
	}
	clitest.SetStdin(t, pair)
	var err error
	cmd := RemapCmd()
	cmd.SetArgs([]string{"--quiet"})
	stdout, stderr := clitest.CaptureStdoutStderr(t, func() { err = cmd.Execute() })
	require.NoError(t, err)
	assert.Empty(t, stdout)
	assert.Empty(t, stderr)
	assert.Equal(t, 1, starts)
	require.Len(t, requests, 1)
	req := <-requests
	require.Len(t, req.Mappings, 1)
	assert.Equal(t, oldSHA, req.Mappings[0].OldSHA)
	assert.Equal(t, newSHA, req.Mappings[0].NewSHA)
}

func TestRemapChunksOver1000MappingsAndLogsErrors(t *testing.T) {
	t.Run("chunks mappings into bounded batches", func(t *testing.T) {
		oldBatchSize := remapBatchSize
		assert.Equal(t, 1000, oldBatchSize)
		remapBatchSize = 2
		t.Cleanup(func() { remapBatchSize = oldBatchSize })

		repo, mux := clitest.SetupTestEnvironment(t)
		t.Chdir(repo.Dir)
		repo.CommitFile("base", "base", "base")
		oldSHA := repo.CommitFile("file", "change", "original")
		repo.Run("commit", "--amend", "-m", "rewritten")
		newSHA := repo.Run("rev-parse", "HEAD")

		var batchSizes []int
		mux.HandleFunc("/api/remap", func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.RemapRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			batchSizes = append(batchSizes, len(req.Mappings))
			_, _ = fmt.Fprintf(w, `{"remapped":%d,"skipped":0}`, len(req.Mappings))
		})

		var sb strings.Builder
		for range 5 {
			sb.WriteString(oldSHA + " " + newSHA + "\n")
		}
		clitest.SetStdin(t, sb.String())

		cmd := RemapCmd()
		cmd.SetArgs([]string{"--quiet", "amend"})
		require.NoError(t, cmd.Execute())
		assert.Equal(t, []int{2, 2, 1}, batchSizes)
	})

	t.Run("logs error to hook log even when quiet", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		t.Chdir(repo.Dir)
		repo.CommitFile("base", "base", "base")
		oldSHA := repo.CommitFile("file", "change", "original")
		repo.Run("commit", "--amend", "-m", "rewritten")
		newSHA := repo.Run("rev-parse", "HEAD")

		mux.HandleFunc("/api/remap", func(w http.ResponseWriter, _ *http.Request) {
			http.Error(w, "daemon failure", http.StatusInternalServerError)
		})

		clitest.SetStdin(t, oldSHA+" "+newSHA+"\n")
		cmd := RemapCmd()
		cmd.SetArgs([]string{"--quiet", "amend"})
		require.NoError(t, cmd.Execute())

		logBytes, err := os.ReadFile(postcommit.LogPath())
		require.NoError(t, err)
		assert.Contains(t, string(logBytes), `"outcome":"fail"`)
		assert.Contains(t, string(logBytes), "remap failed")
	})
}

func TestRemapEnqueuesModifiedAndInsertedCommitsInPerCommitMode(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	t.Chdir(repo.Dir)

	var remapped []daemonapi.RemapMapping
	var enqueued []daemonapi.EnqueueRequest
	mux.HandleFunc("/api/remap", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.RemapRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		remapped = append(remapped, req.Mappings...)
		_, _ = io.WriteString(w, `{"remapped":1,"skipped":0}`)
	})
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		enqueued = append(enqueued, req)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1}`)
	})

	repo.CommitFile("base.txt", "base\n", "base")
	repo.Run("checkout", "-b", "feature")
	oldA := repo.CommitFile("a.txt", "a content\n", "commit A")
	oldB := repo.CommitFile("b.txt", "b original\n", "commit B")

	// Simulate an interactive rebase onto an advanced main where:
	// - A -> newA has an identical patch (clean remap, must NOT re-enqueue)
	// - insertedN is a brand-new commit made during edit (NOT in stdin, MUST enqueue)
	// - B -> newB has a modified patch (conflict/edit, MUST enqueue)
	repo.Run("checkout", "main")
	repo.CommitFile("main2.txt", "main2\n", "advance main")
	repo.Run("checkout", "-B", "feature", "main")
	newA := repo.CommitFile("a.txt", "a content\n", "commit A")
	insertedN := repo.CommitFile("new.txt", "new during edit\n", "new commit during edit")
	newB := repo.CommitFile("b.txt", "b resolved differently\n", "commit B resolved")

	clitest.SetStdin(t, oldA+" "+newA+"\n"+oldB+" "+newB+"\n")
	cmd := RemapCmd()
	cmd.SetArgs([]string{"--quiet", "rebase"})
	require.NoError(t, cmd.Execute())

	require.Len(t, remapped, 1)
	assert.Equal(t, oldA, remapped[0].OldSHA)
	assert.Equal(t, newA, remapped[0].NewSHA)

	require.Len(t, enqueued, 2)
	assert.Equal(t, insertedN, enqueued[0].GitRef)
	assert.Equal(t, newB, enqueued[1].GitRef)
	assert.Equal(t, "feature", enqueued[0].Branch)
	assert.Equal(t, "feature", enqueued[1].Branch)

	// Calling remap with "amend" must not enqueue again (post-commit owns amend).
	enqueued = nil
	clitest.SetStdin(t, oldB+" "+newB+"\n")
	amendCmd := RemapCmd()
	amendCmd.SetArgs([]string{"--quiet", "amend"})
	require.NoError(t, amendCmd.Execute())
	assert.Empty(t, enqueued)
}

func TestRemapReconcilesRenamedBranchBatchAndReschedulesQuietPeriod(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	t.Chdir(repo.Dir)

	var schedules []daemonapi.PostCommitScheduleRequest
	var enqueued []daemonapi.EnqueueRequest
	mux.HandleFunc("/api/remap", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"remapped":0,"skipped":2}`)
	})
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.PostCommitScheduleRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		schedules = append(schedules, req)
		w.WriteHeader(http.StatusNoContent)
	})
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		enqueued = append(enqueued, req)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1}`)
	})

	clitest.WriteRoborevConfig(t, repo, "post_commit_batch_size = 3\npost_commit_quiet_period = \"5m\"\n")
	repo.CommitFile("base.txt", "base\n", "base")
	repo.Run("checkout", "-b", "feat")
	c1 := repo.CommitFile("one.txt", "one\n", "one")
	runPostCommit(t, "--repo", repo.Dir)
	c2 := repo.CommitFile("two.txt", "two\n", "two")
	runPostCommit(t, "--repo", repo.Dir)
	schedules = nil

	// Rename branch, advance main, and rebase onto main.
	repo.Run("branch", "-m", "feat", "feat-renamed")
	repo.Run("checkout", "main")
	m1 := repo.CommitFile("main2.txt", "main2\n", "advance main")
	repo.Run("checkout", "feat-renamed")
	repo.Run("rebase", "main")
	rebasedC2 := repo.Run("rev-parse", "HEAD")
	rebasedC1 := repo.Run("rev-parse", "HEAD~1")

	clitest.SetStdin(t, c1+" "+rebasedC1+"\n"+c2+" "+rebasedC2+"\n")
	cmd := RemapCmd()
	cmd.SetArgs([]string{"--quiet", "rebase"})
	require.NoError(t, cmd.Execute())

	// Quiet period timer must be rescheduled for the renamed & rebased branch.
	require.Len(t, schedules, 1)
	assert.Equal(t, "feat-renamed", schedules[0].Branch)
	assert.Equal(t, rebasedC2, schedules[0].Head)

	// Next commit reaches batch size 3 and reviews m1..c3 (excluding main2, including rebasedC1 & rebasedC2).
	c3 := repo.CommitFile("three.txt", "three\n", "three")
	runPostCommit(t, "--repo", repo.Dir)
	require.Len(t, enqueued, 1)
	assert.Equal(t, m1+".."+c3, enqueued[0].GitRef)
	assert.Equal(t, "feat-renamed", enqueued[0].Branch)
}

func TestRemapEnqueuesEarlyInsertedAndRebaseMergesCommits(t *testing.T) {
	t.Run("commit inserted before first mapped commit via ORIG_HEAD", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		t.Chdir(repo.Dir)

		var enqueued []daemonapi.EnqueueRequest
		mux.HandleFunc("/api/remap", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"remapped":1,"skipped":0}`)
		})
		mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.EnqueueRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			enqueued = append(enqueued, req)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":1}`)
		})

		repo.CommitFile("base.txt", "base\n", "base")
		repo.Run("checkout", "-b", "feature")
		oldA := repo.CommitFile("a.txt", "a\n", "commit A")

		// Advance main and simulate a real rebase setting ORIG_HEAD = oldA
		// where an exec/split commit (earlyC) lands BEFORE the first mapped commit (newA).
		repo.Run("checkout", "main")
		repo.CommitFile("main2.txt", "main2\n", "advance main")
		repo.Run("checkout", "-B", "feature", "main")
		earlyC := repo.CommitFile("early.txt", "early\n", "early exec commit")
		newA := repo.CommitFile("a.txt", "a\n", "commit A")
		repo.Run("update-ref", "ORIG_HEAD", oldA)

		clitest.SetStdin(t, oldA+" "+newA+"\n")
		cmd := RemapCmd()
		cmd.SetArgs([]string{"--quiet", "rebase"})
		require.NoError(t, cmd.Execute())

		require.Len(t, enqueued, 1)
		assert.Equal(t, earlyC, enqueued[0].GitRef)
	})

	t.Run("modified side-branch commit under --rebase-merges", func(t *testing.T) {
		repo, mux := clitest.SetupTestEnvironment(t)
		t.Chdir(repo.Dir)

		var enqueued []daemonapi.EnqueueRequest
		mux.HandleFunc("/api/remap", func(w http.ResponseWriter, _ *http.Request) {
			_, _ = io.WriteString(w, `{"remapped":1,"skipped":0}`)
		})
		mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
			var req daemonapi.EnqueueRequest
			assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
			enqueued = append(enqueued, req)
			w.WriteHeader(http.StatusCreated)
			_, _ = io.WriteString(w, `{"id":1}`)
		})

		base := repo.CommitFile("base.txt", "base\n", "base")
		repo.Run("checkout", "-b", "side", base)
		oldSide := repo.CommitFile("side.txt", "side v1\n", "side commit")
		repo.Run("checkout", "-b", "feature", base)
		oldMainline := repo.CommitFile("mainline.txt", "mainline\n", "mainline commit")
		repo.Run("merge", "--no-ff", "side", "-m", "merge side")
		origTip := repo.Run("rev-parse", "HEAD")

		// Advance main and replay both mainline and side branch into a merge
		// where the side commit's diff changed (simulating conflict resolution).
		repo.Run("checkout", "main")
		m2 := repo.CommitFile("main2.txt", "main2\n", "advance main")
		repo.Run("checkout", "-B", "side-rebased", m2)
		newSide := repo.CommitFile("side.txt", "side resolved\n", "side commit resolved")
		repo.Run("checkout", "-B", "feature", m2)
		newMainline := repo.CommitFile("mainline.txt", "mainline\n", "mainline commit")
		repo.Run("merge", "--no-ff", "side-rebased", "-m", "merge side")
		newMerge := repo.Run("rev-parse", "HEAD")
		repo.Run("branch", "-D", "side-rebased")
		repo.Run("update-ref", "ORIG_HEAD", origTip)

		clitest.SetStdin(t, oldSide+" "+newSide+"\n"+oldMainline+" "+newMainline+"\n"+origTip+" "+newMerge+"\n")
		cmd := RemapCmd()
		cmd.SetArgs([]string{"--quiet", "rebase"})
		require.NoError(t, cmd.Execute())

		var refs []string
		for _, req := range enqueued {
			refs = append(refs, req.GitRef)
		}
		assert.Contains(t, refs, newSide, "modified side-branch commit must be enqueued")
		assert.NotContains(t, refs, newMainline, "cleanly remapped mainline commit must not be re-enqueued")
	})
}

func TestRemapQuietScheduleFailureFallsBackToImmediateEnqueue(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	t.Chdir(repo.Dir)

	var enqueued []daemonapi.EnqueueRequest
	mux.HandleFunc("/api/remap", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"remapped":0,"skipped":1}`)
	})
	mux.HandleFunc("/api/post-commit/schedule", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "schedule unavailable", http.StatusInternalServerError)
	})
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		enqueued = append(enqueued, req)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1}`)
	})

	clitest.WriteRoborevConfig(t, repo, "post_commit_batch_size = 5\npost_commit_quiet_period = \"5m\"\n")
	repo.CommitFile("base.txt", "base\n", "base")
	repo.Run("checkout", "-b", "feat")
	c1 := repo.CommitFile("one.txt", "one\n", "one")
	runPostCommit(t, "--repo", repo.Dir)
	enqueued = nil

	repo.Run("checkout", "main")
	m1 := repo.CommitFile("main2.txt", "main2\n", "advance main")
	repo.Run("checkout", "feat")
	repo.Run("rebase", "main")
	newC1 := repo.Run("rev-parse", "HEAD")

	clitest.SetStdin(t, c1+" "+newC1+"\n")
	cmd := RemapCmd()
	cmd.SetArgs([]string{"--quiet", "rebase"})
	require.NoError(t, cmd.Execute())

	require.Len(t, enqueued, 1)
	assert.Equal(t, m1+".."+newC1, enqueued[0].GitRef)
}

func TestRemapEnqueuesUnreviewedCommitsOnBatchConfigError(t *testing.T) {
	repo, mux := clitest.SetupTestEnvironment(t)
	t.Chdir(repo.Dir)

	var enqueued []daemonapi.EnqueueRequest
	mux.HandleFunc("/api/remap", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"remapped":0,"skipped":1}`)
	})
	mux.HandleFunc("/api/enqueue", func(w http.ResponseWriter, r *http.Request) {
		var req daemonapi.EnqueueRequest
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		enqueued = append(enqueued, req)
		w.WriteHeader(http.StatusCreated)
		_, _ = io.WriteString(w, `{"id":1}`)
	})

	clitest.WriteRoborevConfig(t, repo, "post_commit_quiet_period = \"not-a-duration\"\n")
	repo.CommitFile("base.txt", "base\n", "base")
	repo.Run("checkout", "-b", "feat")
	oldA := repo.CommitFile("a.txt", "a v1\n", "commit A")

	repo.Run("checkout", "main")
	repo.CommitFile("main2.txt", "main2\n", "advance main")
	repo.Run("checkout", "-B", "feat", "main")
	newA := repo.CommitFile("a.txt", "a v2\n", "commit A modified")

	clitest.SetStdin(t, oldA+" "+newA+"\n")
	cmd := RemapCmd()
	cmd.SetArgs([]string{"--quiet", "rebase"})
	require.NoError(t, cmd.Execute())

	require.Len(t, enqueued, 1)
	assert.Equal(t, newA, enqueued[0].GitRef)
}
