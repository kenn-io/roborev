package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"uuid"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
)

func setWaitProgressInterval(t *testing.T, interval time.Duration) {
	t.Helper()
	original := waitProgressInterval
	waitProgressInterval = interval
	t.Cleanup(func() { waitProgressInterval = original })
}

func TestWaitForJobPrintsProgressUntilDone(t *testing.T) {
	setupFastPolling(t)
	setWaitProgressInterval(t, time.Nanosecond)

	var polls atomic.Int32
	statusAt := func(n int32) storage.ReviewJob {
		switch n {
		case 1:
			return storage.ReviewJob{ID: 7, Agent: "codex", Status: storage.JobStatusQueued}
		case 2, 3:
			return storage.ReviewJob{ID: 7, Agent: "codex", Status: storage.JobStatusRunning}
		default:
			return storage.ReviewJob{ID: 7, Agent: "codex", Status: storage.JobStatusDone}
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{statusAt(polls.Add(1))}})
		case "/api/job/output":
			writeJSON(w, daemon.JobOutputResponse{
				JobID:  7,
				Status: string(storage.JobStatusRunning),
				Lines: []daemon.OutputLine{
					{Text: "[Tool: Read]", Type: "tool"},
					{Text: "[Tool: Bash]", Type: "tool"},
				},
				HasMore: true,
			})
		case "/api/review":
			writeJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, false, false))

	text := out.String()
	require.Contains(t, text, "Waiting for review to complete...")
	require.Contains(t, text, "[job 7] queued (")
	require.Contains(t, text, "[job 7] running (")
	require.Contains(t, text, "agent: codex")
	require.Contains(t, text, "[Tool: Bash]")
	require.Contains(t, text, "[job 7] done (")
	require.Contains(t, text, "Review (by codex)")

	queueIdx := strings.Index(text, "[job 7] queued (")
	runningIdx := strings.Index(text, "[job 7] running (")
	doneIdx := strings.Index(text, "[job 7] done (")
	reviewIdx := strings.Index(text, "Review (by codex)")
	require.NotEqual(t, -1, queueIdx)
	require.NotEqual(t, -1, runningIdx)
	require.NotEqual(t, -1, doneIdx)
	require.NotEqual(t, -1, reviewIdx)
	assert.Less(t, queueIdx, runningIdx, "queued progress should precede running progress")
	assert.Less(t, runningIdx, doneIdx, "running progress should precede the done line")
	assert.Less(t, doneIdx, reviewIdx, "progress should precede the review")
}

func TestWaitForJobPrintsStatusChangesWithinInterval(t *testing.T) {
	setupFastPolling(t)
	setWaitProgressInterval(t, time.Hour)

	statuses := []storage.JobStatus{
		storage.JobStatusQueued,
		storage.JobStatusRunning,
		storage.JobStatusRunning,
		storage.JobStatusDone,
	}
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			idx := int(polls.Add(1)) - 1
			if idx >= len(statuses) {
				idx = len(statuses) - 1
			}
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Agent: "codex", Status: statuses[idx]}}})
		case "/api/job/output":
			writeJSON(w, daemon.JobOutputResponse{JobID: 7, HasMore: true})
		case "/api/review":
			writeJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, false, false))

	text := out.String()
	assert.Equal(t, 1, strings.Count(text, "[job 7] queued ("), "queued line should print once")
	assert.Equal(t, 1, strings.Count(text, "[job 7] running ("), "status change must print immediately despite the long interval")
	assert.Equal(t, 1, strings.Count(text, "[job 7] done ("), "final line should print once")
	assert.Regexp(t, regexp.MustCompile(`\[job 7\] queued \(\d+s, agent: codex\)`), text)
}

func TestWaitMultipleProgressUsesSharedWriter(t *testing.T) {
	setupFastPolling(t)
	setWaitProgressInterval(t, time.Nanosecond)

	var mu sync.Mutex
	polls := map[int64]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			id, err := strconv.ParseInt(r.URL.Query().Get("id"), 10, 64)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				return
			}
			mu.Lock()
			polls[id]++
			count := polls[id]
			mu.Unlock()
			status := storage.JobStatusRunning
			if count > 1 {
				status = storage.JobStatusDone
			}
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: id, Agent: "codex", Status: status}}})
		case "/api/job/output":
			writeJSON(w, daemon.JobOutputResponse{JobID: 7, HasMore: true})
		case "/api/review":
			writeJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	shared := &lockedWriter{out: &out}
	ep := mustParseEndpoint(t, server.URL)
	var wg sync.WaitGroup
	for _, id := range []int64{7, 8} {
		wg.Add(1)
		go func(jobID int64) {
			defer wg.Done()
			assert.NoError(t, waitForJobWithProgress(&cobra.Command{}, ep, jobID, true, false, shared))
		}(id)
	}
	wg.Wait()

	text := out.String()
	assert.Contains(t, text, "[job 7] running (")
	assert.Contains(t, text, "[job 8] running (")
	assert.Contains(t, text, "[job 7] done (")
	assert.Contains(t, text, "[job 8] done (")
	assert.NotContains(t, text, "Waiting for review to complete")
	assert.NotContains(t, text, "Review (by")
}

func TestWaitForJobThrottlesProgress(t *testing.T) {
	setupFastPolling(t)
	setWaitProgressInterval(t, time.Hour)

	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			if polls.Add(1) < 4 {
				writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Agent: "codex", Status: storage.JobStatusRunning}}})
				return
			}
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Agent: "codex", Status: storage.JobStatusDone}}})
		case "/api/job/output":
			w.WriteHeader(http.StatusInternalServerError)
		case "/api/review":
			writeJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, false, false))

	text := out.String()
	assert.Equal(t, 1, strings.Count(text, "[job 7] running ("), "repeated polls within the interval must not repeat progress")
	assert.Contains(t, text, "[job 7] done (")
	assert.GreaterOrEqual(t, polls.Load(), int32(4))
}

func TestWaitForJobQuietPrintsNoProgress(t *testing.T) {
	setupFastPolling(t)
	setWaitProgressInterval(t, time.Nanosecond)

	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			if polls.Add(1) == 1 {
				writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Agent: "codex", Status: storage.JobStatusRunning}}})
				return
			}
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{{ID: 7, Agent: "codex", Status: storage.JobStatusDone}}})
		case "/api/job/output":
			writeJSON(w, daemon.JobOutputResponse{JobID: 7, Lines: []daemon.OutputLine{{Text: "working", Type: "text"}}, HasMore: true})
		case "/api/review":
			writeJSON(w, storage.Review{JobID: 7, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, waitForJob(cmd, mustParseEndpoint(t, server.URL), 7, true, false))
	assert.Empty(t, out.String())
}

func TestWaitForJobReportsPanelMemberProgress(t *testing.T) {
	setupFastPolling(t)
	setWaitProgressInterval(t, time.Nanosecond)

	runUUID := uuid.MustParse("00000000-0000-4000-8000-000000000002")
	members := []storage.ReviewJob{
		{ID: 11, PanelRole: storage.PanelRoleMember, PanelMemberName: "alpha", Status: storage.JobStatusDone},
		{ID: 12, PanelRole: storage.PanelRoleMember, PanelMemberName: "beta", Status: storage.JobStatusRunning},
		{ID: 13, PanelRole: storage.PanelRoleMember, PanelMemberName: "gamma", Status: storage.JobStatusRunning},
	}
	var polls atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/jobs":
			if r.URL.Query().Get("panel_run") != "" {
				writeJSON(w, map[string]any{"jobs": members})
				return
			}
			synthesis := storage.ReviewJob{
				ID: 10, Agent: "codex", Status: storage.JobStatusQueued,
				PanelRole: storage.PanelRoleSynthesis, PanelName: "security",
				PanelRunUUID: &runUUID,
			}
			if polls.Add(1) < 3 {
				writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{synthesis}})
				return
			}
			synthesis.Status = storage.JobStatusDone
			writeJSON(w, map[string]any{"jobs": []storage.ReviewJob{synthesis}})
		case "/api/review":
			writeJSON(w, storage.Review{JobID: 10, Agent: "codex", Output: "No issues found."})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer server.Close()

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetOut(&out)
	require.NoError(t, waitForJob(cmd, mustParseEndpoint(t, server.URL), 10, false, false))

	text := out.String()
	require.Contains(t, text, "synthesis")
	require.Contains(t, text, `panel "security": 3 reviewers, 1 done, 2 running`)
	require.Contains(t, text, "[job 10] done (")
}

func TestWaitProgressDefaultsToCommandStderrStream(t *testing.T) {
	ep := mustParseEndpoint(t, "http://127.0.0.1:1")
	progress := newWaitProgress(&cobra.Command{}, ep, false, nil)
	require.NotNil(t, progress)
	assert.True(t, progress.out == os.Stderr, "progress must share the default stderr stream with cmd.Printf")

	shared := &lockedWriter{out: &bytes.Buffer{}}
	sharedProgress := newWaitProgress(&cobra.Command{}, ep, true, shared)
	require.NotNil(t, sharedProgress)
	assert.True(t, sharedProgress.out == shared, "an explicit writer must be used even in quiet mode")

	assert.Nil(t, newWaitProgress(&cobra.Command{}, ep, true, nil), "quiet without a writer stays silent")
}

func TestWaitElapsed(t *testing.T) {
	started := time.Date(2026, 12, 20, 3, 0, 0, 0, time.UTC)

	tests := []struct {
		name string
		job  storage.ReviewJob
		now  time.Time
		want string
	}{
		{
			name: "falls back to wait start without enqueue time",
			job:  storage.ReviewJob{},
			now:  started.Add(12 * time.Second),
			want: "12s",
		},
		{
			name: "measures from enqueue time",
			job:  storage.ReviewJob{EnqueuedAt: started.Add(-90 * time.Second)},
			now:  started,
			want: "1m30s",
		},
		{
			name: "clamps sub-second elapsed",
			job:  storage.ReviewJob{EnqueuedAt: started},
			now:  started.Add(400 * time.Millisecond),
			want: "0s",
		},
		{
			name: "ignores future enqueue time",
			job:  storage.ReviewJob{EnqueuedAt: started.Add(time.Minute)},
			now:  started.Add(5 * time.Second),
			want: "5s",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, waitElapsed(&tt.job, started, tt.now))
		})
	}
}

func TestProgressLabelFlattensUntrustedText(t *testing.T) {
	assert.Equal(t, "first second", progressLabel("  first\nsecond\t"))
	assert.Equal(t, "red", progressLabel("\x1b[31mred\x1b[0m"))

	long := strings.Repeat("x", waitProgressMaxActivity+10)
	got := truncateProgressText(long, waitProgressMaxActivity)
	assert.Len(t, got, waitProgressMaxActivity)
	assert.True(t, strings.HasSuffix(got, "..."))
	assert.Equal(t, "abc", truncateProgressText("abc", 3))
}
