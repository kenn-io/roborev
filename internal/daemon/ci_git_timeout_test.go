package daemon

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/testutil"
)

func TestCIPollStalledFetchSkipsDefaultBranchRemote(t *testing.T) {
	var remoteRequests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		remoteRequests.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(server.Close)

	h, _ := newCIHealthHarness(t)
	h.stubProcessPRGit()
	h.Cfg.CI.Repos = []string{"acme/api", "acme/web"}
	repo := testutil.InitTestGitRepo(t, h.RepoPath)
	repo.RunGit("remote", "add", "origin", server.URL+"/first")
	otherPath := t.TempDir()
	other := testutil.InitTestGitRepo(t, otherPath)
	other.RunGit("remote", "add", "origin", server.URL+"/second")
	otherRepo, err := h.DB.GetOrCreateRepo(otherPath, "https://github.com/acme/web.git")
	require.NoError(t, err)

	var firstFetches, secondFetches atomic.Int32
	var firstTimedOut, secondTimedOut atomic.Bool
	h.Poller.GitFetchFn = func(ctx context.Context, repoPath string, _ []string) error {
		return cipoll.CiFetchWithLock(ctx, repoPath, func(fetchCtx context.Context) error {
			switch repoPath {
			case h.RepoPath:
				firstFetches.Add(1)
				<-fetchCtx.Done()
				firstTimedOut.Store(errors.Is(fetchCtx.Err(), context.DeadlineExceeded))
				return fetchCtx.Err()
			case otherRepo.RootPath:
				secondFetches.Add(1)
				<-fetchCtx.Done()
				secondTimedOut.Store(errors.Is(fetchCtx.Err(), context.DeadlineExceeded))
				return fetchCtx.Err()
			default:
				return fmt.Errorf("unexpected repo path %q", repoPath)
			}
		})
	}
	h.Cfg.CI.ReviewDefaultBranch = true
	h.Poller.ListOpenPRsFn = func(context.Context, string) ([]cipoll.GhPR, error) {
		return []cipoll.GhPR{{Number: 1, HeadRefOid: "1111111111111111111111111111111111111111", BaseRefName: "main"}}, nil
	}

	synctest.Test(t, func(t *testing.T) {
		h.Poller.Poll(t.Context())
	})

	assert := assert.New(t)
	assert.Equal(int32(1), firstFetches.Load())
	assert.Equal(int32(1), secondFetches.Load())
	assert.True(firstTimedOut.Load(), "first stalled fetch did not observe deadline cancellation")
	assert.True(secondTimedOut.Load(), "second stalled fetch did not observe deadline cancellation")
	assert.Zero(remoteRequests.Load(), "stalled fetch must skip remoteDefaultBranch remote calls")
}
