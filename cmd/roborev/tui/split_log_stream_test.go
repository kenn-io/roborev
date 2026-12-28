package tui

import (
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/splitlayout"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
)

// If the split-pane tail drops job identity at startup, provider-shaped output
// can be decoded with the wrong protocol instead of following the selected
// agent and source.
func TestPaneLogPollAppendsNewBytesWhileRunning(t *testing.T) {
	t.Parallel()
	const firstLine = "first streamed line"
	const secondLine = "second streamed line"
	firstBody := firstLine + "\n"
	secondBody := secondLine + "\n"

	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "0":
			w.Header().Set("X-Job-Status", "running")
			w.Header().Set("X-Log-Offset", fmt.Sprintf("%d", len(firstBody)))
			_, _ = fmt.Fprint(w, firstBody)
		case fmt.Sprintf("%d", len(firstBody)):
			w.Header().Set("X-Job-Status", "running")
			w.Header().Set("X-Log-Offset", fmt.Sprintf("%d", len(firstBody)+len(secondBody)))
			_, _ = fmt.Fprint(w, secondBody)
		default:
			http.Error(w, "unexpected offset", http.StatusBadRequest)
		}
	})
	m.currentView = viewQueue
	m.layout = splitlayout.Split
	m.preferredLayout = splitlayout.Split
	m.width, m.height = 150, 40
	job := storage.ReviewJob{
		ID: 42, Status: storage.JobStatusRunning, Agent: "test",
	}
	m.jobs = []storage.ReviewJob{job}
	m.selectedIdx, m.selectedJobID = 0, job.ID

	started, cmd := m.startPaneLog(job)
	m = started.(model)
	require.NotNil(t, cmd)
	first, ok := cmd().(paneLogOutputMsg)
	require.True(t, ok)
	require.NoError(t, first.err)
	updated, _ := m.handlePaneLogOutputMsg(first)
	m = updated.(model)
	assert.Equal(t, []string{firstLine}, plainLogLines(m.paneLog.lines))
	assert.True(t, m.paneLog.streaming)

	ticked, fetchCmd := m.handlePaneLogTickMsg(paneLogTickMsg{seq: m.paneLog.seq})
	m = ticked.(model)
	require.NotNil(t, fetchCmd)
	second, ok := fetchCmd().(paneLogOutputMsg)
	require.True(t, ok)
	require.NoError(t, second.err)
	updated, _ = m.handlePaneLogOutputMsg(second)
	m = updated.(model)
	assert.Equal(t, []string{firstLine, secondLine}, plainLogLines(m.paneLog.lines))
	assert.True(t, m.paneLog.streaming)
}

func TestPaneLogPollGrowsUnterminatedLastRow(t *testing.T) {
	t.Parallel()
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("offset") {
		case "0":
			w.Header().Set("X-Job-Status", "running")
			w.Header().Set("X-Log-Offset", "3")
			_, _ = fmt.Fprint(w, "Hel")
		case "3":
			w.Header().Set("X-Job-Status", "running")
			w.Header().Set("X-Log-Offset", "5")
			_, _ = fmt.Fprint(w, "lo")
		case "5":
			w.Header().Set("X-Job-Status", "running")
			w.Header().Set("X-Log-Offset", "12")
			_, _ = fmt.Fprint(w, " world\n")
		default:
			http.Error(w, "unexpected offset", http.StatusBadRequest)
		}
	})
	m.currentView = viewQueue
	m.layout = splitlayout.Split
	m.preferredLayout = splitlayout.Split
	m.width, m.height = 150, 40
	job := storage.ReviewJob{
		ID: 42, Status: storage.JobStatusRunning, Agent: "test",
	}
	m.jobs = []storage.ReviewJob{job}
	m.selectedIdx, m.selectedJobID = 0, job.ID

	started, cmd := m.startPaneLog(job)
	m = started.(model)
	first, ok := cmd().(paneLogOutputMsg)
	require.True(t, ok)
	require.NoError(t, first.err)
	updated, _ := m.handlePaneLogOutputMsg(first)
	m = updated.(model)
	assert.Equal(t, []string{"Hel"}, plainLogLines(m.paneLog.lines))

	second, ok := m.fetchPaneLog(job.ID)().(paneLogOutputMsg)
	require.True(t, ok)
	require.NoError(t, second.err)
	updated, _ = m.handlePaneLogOutputMsg(second)
	m = updated.(model)
	assert.Equal(t, []string{"Hello"}, plainLogLines(m.paneLog.lines))

	third, ok := m.fetchPaneLog(job.ID)().(paneLogOutputMsg)
	require.True(t, ok)
	require.NoError(t, third.err)
	updated, _ = m.handlePaneLogOutputMsg(third)
	m = updated.(model)
	assert.Equal(t, []string{"Hello world"}, plainLogLines(m.paneLog.lines))
}

func TestPaneLogJobsCompletionDoesNotDelayReviewHandoff(t *testing.T) {
	t.Parallel()
	// Once the jobs feed marks the selected row terminal, the detail pane no
	// longer renders its live-log tail. Review handoff must not wait for a
	// scheduled poll that can only update that hidden buffer.
	for _, terminal := range []storage.JobStatus{
		storage.JobStatusDone,
		storage.JobStatusFailed,
	} {
		t.Run(string(terminal), func(t *testing.T) {
			m := splitModel(withSelection(2, 0))
			job := storage.ReviewJob{
				ID: 1, Status: terminal, Agent: "grok", Error: "agent failed",
			}
			m.jobs = []storage.ReviewJob{job}
			m.selectedIdx, m.selectedJobID = 0, job.ID
			m.paneLog.jobID = job.ID
			m.paneLog.streaming = true
			m.paneLog.offset = 50
			m.paneLog.fmtr = streamfmt.NewWithWidth(
				io.Discard, 80, m.glamourStyle, streamfmt.DecoderForAgent("grok"),
			)

			m, handoff := m.splitReconcileDetail()
			assert.False(t, m.paneLog.streaming)
			if terminal == storage.JobStatusDone {
				assert.NotNil(t, handoff, "done must start the review fetch immediately")
			} else {
				assert.NotNil(t, handoff, "failed jobs may load persisted comments after local synthesis")
				require.NotNil(t, m.currentReview)
				assert.Equal(t, job.ID, m.currentReview.JobID)
				assert.Contains(t, m.currentReview.Output, job.Error)
			}
		})
	}
}

// If a split-pane resize rebuild drops source identity, an auto-design tail
// loses the classifier half when it is re-rendered at the new width.
func TestPaneLogResizeKeepsJobIdentity(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"type":"item.completed","item":{"type":"agent_message","text":"classifier after resize"}}`,
		`{"type":"text","data":"design after resize"}`,
		`{"type":"end"}`,
	}, "\n") + "\n"
	_, m := mockServerModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Job-Status", "running")
		w.Header().Set("X-Log-Offset", "100")
		_, _ = fmt.Fprint(w, input)
	})
	m.currentView = viewQueue
	m.layout = splitlayout.Split
	m.preferredLayout = splitlayout.Split
	m.width, m.height = 150, 40
	job := storage.ReviewJob{
		ID: 42, Status: storage.JobStatusRunning,
		Agent: "grok", Source: storage.JobSourceAutoDesign,
	}
	m.jobs = []storage.ReviewJob{job}
	m.selectedIdx, m.selectedJobID = 0, job.ID
	started, _ := m.startPaneLog(job)
	m = started.(model)
	m.paneLog.lines = []logLine{{text: "stale width"}}
	m.paneLog.offset = 40

	res, cmd := m.handleWindowSizeMsg(tea.WindowSizeMsg{Width: 180, Height: 45})
	m = res.(model)
	require.NotNil(t, cmd)
	var fetched *paneLogOutputMsg
	for _, raw := range collectMsgs(cmd) {
		if msg, ok := raw.(paneLogOutputMsg); ok {
			msgCopy := msg
			fetched = &msgCopy
		}
	}
	require.NotNil(t, fetched)
	require.NoError(t, fetched.err)
	require.NotNil(t, fetched.fmtr)
	assert.Equal(t, m.paneLogWidth(), fetched.fmtr.Width())
	plain := strings.Join(plainLogLines(fetched.lines), "\n")
	assert.Contains(t, plain, "classifier after resize")
	assert.Contains(t, plain, "design after resize")
}
