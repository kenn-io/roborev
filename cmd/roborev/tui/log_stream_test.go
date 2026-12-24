package tui

import (
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	tea "charm.land/bubbletea/v2"
	"github.com/mattn/go-runewidth"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/tui/splitlayout"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/streamfmt"
)

func TestTUILogFetchWrapsChunkedGrokTextAtPaneWidth(t *testing.T) {
	t.Parallel()
	// If adjacent Grok response chunks are rendered as separate messages,
	// wide TUI log panes show one token per row and hide most of the review.
	const response = "This commit is an empty live fire probe."
	events := strings.Join([]string{
		`{"type":"text","data":"This"}`,
		`{"type":"text","data":" commit"}`,
		`{"type":"text","data":" is an"}`,
		`{"type":"text","data":" empty live"}`,
		`{"type":"text","data":" fire probe."}`,
		`{"type":"end","stopReason":"EndTurn"}`,
	}, "\n") + "\n"

	tests := []struct {
		name      string
		width     int
		wantLines int
	}{
		{name: "wide pane", width: 80, wantLines: 1},
		{name: "narrow pane", width: 18, wantLines: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			_, m := mockServerModel(t, func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("X-Job-Status", "done")
				_, _ = fmt.Fprint(w, events)
			})
			m.width = tt.width
			m.height = 24
			job := storage.ReviewJob{
				ID: 42, Status: storage.JobStatusDone, Agent: "grok",
			}
			opened, _ := m.openLogView(job, viewQueue)
			m = opened.(model)

			msg, ok := m.fetchJobLog(42)().(logOutputMsg)
			require.True(t, ok)
			require.NoError(t, msg.err)
			require.NotNil(t, msg.fmtr)
			assert.Equal(tt.width, msg.fmtr.Width())

			var lines []string
			for _, line := range msg.lines {
				plain := strings.TrimSpace(streamfmt.StripANSI(line.text))
				if plain == "" {
					continue
				}
				lines = append(lines, plain)
				assert.LessOrEqual(runewidth.StringWidth(plain), tt.width)
			}

			assert.Equal(response, strings.Join(lines, " "))
			assert.Len(lines, tt.wantLines)
		})
	}
}

func TestTUILogOffsetResetClearsRowsBeforeBufferedReplacement(t *testing.T) {
	t.Parallel()
	// A reset can return a smaller, nonzero replacement chunk whose Grok
	// text is still buffered. The absence of rendered rows must not leave
	// pre-reset rows visible.
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "100", r.URL.Query().Get("offset"))
		w.Header().Set("X-Job-Status", "running")
		w.Header().Set("X-Log-Offset", "50")
		_, _ = fmt.Fprintln(w, `{"type":"text","data":"fresh replacement"}`)
	})
	m.width, m.height = 80, 24
	job := storage.ReviewJob{
		ID: 42, Status: storage.JobStatusRunning, Agent: "grok",
	}
	opened, _ := m.openLogView(job, viewQueue)
	m = opened.(model)
	m.fullLog.offset = 100
	m.fullLog.lines = []logLine{{text: "stale row before truncation"}}

	msg, ok := m.fetchJobLog(job.ID)().(logOutputMsg)
	require.True(t, ok)
	require.NoError(t, msg.err)
	require.False(t, msg.append)
	require.Empty(t, msg.lines)
	m, _ = updateModel(t, m, msg)

	assert.Empty(t, m.fullLog.lines)
	assert.Equal(t, int64(50), m.fullLog.offset)
	assert.True(t, m.fullLog.streaming)
}

// If an offset reset rebuilds the formatter without the retained source, a
// replacement auto-design log drops the classifier half of the mixed stream.
func TestTUILogFetchKeepsIdentityOnOffsetReset(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"type":"item.completed","item":{"type":"agent_message","text":"classifier after reset"}}`,
		`{"type":"text","data":"design after reset"}`,
		`{"type":"end"}`,
	}, "\n") + "\n"
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "100", r.URL.Query().Get("offset"))
		w.Header().Set("X-Job-Status", "done")
		w.Header().Set("X-Log-Offset", "50")
		_, _ = fmt.Fprint(w, input)
	})
	m.width = 100
	job := storage.ReviewJob{
		ID: 42, Status: storage.JobStatusRunning,
		Agent: "grok", Source: storage.JobSourceAutoDesign,
	}
	opened, _ := m.openLogView(job, viewQueue)
	m = opened.(model)
	m.fullLog.offset = 100

	msg, ok := m.fetchJobLog(job.ID)().(logOutputMsg)
	require.True(t, ok)
	require.NoError(t, msg.err)
	assert.False(t, msg.append)
	plain := strings.Join(plainLogLines(msg.lines), "\n")
	assert.Contains(t, plain, "classifier after reset")
	assert.Contains(t, plain, "design after reset")
}

// If a resize rebuild drops source identity, the freshly rendered full log no
// longer shows both halves of an auto-design stream.
func TestTUILogResizeKeepsOpenedJobIdentity(t *testing.T) {
	t.Parallel()
	input := strings.Join([]string{
		`{"type":"item.completed","item":{"type":"agent_message","text":"classifier after resize"}}`,
		`{"type":"text","data":"design after resize"}`,
		`{"type":"end"}`,
	}, "\n") + "\n"
	_, m := mockServerModel(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Job-Status", "done")
		_, _ = fmt.Fprint(w, input)
	})
	m.width = 100
	m.height = 24
	job := storage.ReviewJob{
		ID: 42, Status: storage.JobStatusDone,
		Agent: "grok", Source: storage.JobSourceAutoDesign,
	}
	opened, _ := m.openLogView(job, viewQueue)
	m = opened.(model)
	m.fullLog.lines = []logLine{{text: "stale width"}}

	res, cmd := m.handleWindowSizeMsg(tea.WindowSizeMsg{Width: 120, Height: 24})
	m = res.(model)
	require.NotNil(t, cmd)
	var fetched *logOutputMsg
	for _, raw := range collectMsgs(cmd) {
		if msg, ok := raw.(logOutputMsg); ok {
			msgCopy := msg
			fetched = &msgCopy
		}
	}
	require.NotNil(t, fetched)
	require.NoError(t, fetched.err)
	require.NotNil(t, fetched.fmtr)
	assert.Equal(t, 120, fetched.fmtr.Width())
	m, _ = updateModel(t, m, *fetched)
	plain := strings.Join(plainLogLines(m.fullLog.lines), "\n")
	assert.Contains(t, plain, "classifier after resize")
	assert.Contains(t, plain, "design after resize")
}

func TestTUILogResizeRebuildsBufferedDecoderAlongsideQueueRefill(t *testing.T) {
	t.Parallel()
	// A running Grok stream can have decoder state but no visible rows. A
	// resize must still invalidate that fetch session and re-render the full
	// log at the new width, even when the taller viewport also needs jobs.
	const response = "This buffered response must wrap using the resized log width."
	var logRequests atomic.Int32
	var jobsRequests atomic.Int32
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/job/log":
			switch logRequests.Add(1) {
			case 1:
				w.Header().Set("X-Job-Status", "running")
				w.Header().Set("X-Log-Offset", "50")
				_, _ = fmt.Fprintln(w, `{"type":"text","data":"This buffered response"}`)
			default:
				w.Header().Set("X-Job-Status", "done")
				w.Header().Set("X-Log-Offset", "100")
				_, _ = fmt.Fprintf(w, `{"type":"text","data":%q}`+"\n", response)
				_, _ = fmt.Fprintln(w, `{"type":"end"}`)
			}
		case "/api/jobs":
			jobsRequests.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{"jobs":[],"has_more":false}`)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprint(w, `{}`)
		}
	})
	m.width, m.height = 80, 24
	job := storage.ReviewJob{
		ID: 42, Status: storage.JobStatusRunning, Agent: "grok",
	}
	m.jobs = []storage.ReviewJob{job}
	m.selectedIdx, m.selectedJobID = 0, job.ID
	opened, _ := m.openLogView(job, viewQueue)
	m = opened.(model)

	first, ok := m.fetchJobLog(job.ID)().(logOutputMsg)
	require.True(t, ok)
	require.NoError(t, first.err)
	m, _ = updateModel(t, m, first)
	require.Empty(t, m.fullLog.lines)
	require.Equal(t, int64(50), m.fullLog.offset)
	oldSeq := m.fullLog.seq
	oldFetch := m.fetchJobLog(job.ID)
	m.hasMore = true
	m.loadingJobs = false
	m.loadingMore = false

	res, cmd := m.handleWindowSizeMsg(tea.WindowSizeMsg{Width: 24, Height: 80})
	m = res.(model)
	require.NotNil(t, cmd)
	assert.Greater(t, m.fullLog.seq, oldSeq)
	assert.Equal(t, 24, m.fullLog.fmtr.Width())
	assert.Equal(t, int64(0), m.fullLog.offset)
	stale, ok := oldFetch().(logOutputMsg)
	require.True(t, ok)
	require.NoError(t, stale.err)
	m, _ = updateModel(t, m, stale)
	assert.Empty(t, m.fullLog.lines, "the pre-resize response must be rejected")

	var resized *logOutputMsg
	for _, raw := range collectMsgs(cmd) {
		if msg, ok := raw.(logOutputMsg); ok {
			copy := msg
			resized = &copy
		}
	}
	require.NotNil(t, resized)
	require.NoError(t, resized.err)
	m, _ = updateModel(t, m, *resized)

	lines := plainLogLines(m.fullLog.lines)
	assert.Equal(t, response, strings.Join(lines, " "))
	for _, line := range lines {
		assert.LessOrEqual(t, runewidth.StringWidth(line), 24)
	}
	assert.Equal(t, int32(3), logRequests.Load())
	assert.Equal(t, int32(1), jobsRequests.Load())
}

func plainLogLines(lines []logLine) []string {
	plain := make([]string, 0, len(lines))
	for _, line := range lines {
		text := strings.TrimSpace(streamfmt.StripANSI(line.text))
		if text != "" {
			plain = append(plain, text)
		}
	}
	return plain
}

// logStreamTarget drives either log stream, the full-screen log view or the
// split pane's live tail, through the shared fetch protocol.
type logStreamTarget struct {
	name string
	open func(m model, job storage.ReviewJob) model
	// poll fetches the stream's next chunk and applies it.
	poll   func(t *testing.T, m model) (logFetchResult, model, tea.Cmd)
	stream func(m *model) *logStream
	wrap   func(m model) int
	// The pane hands a finished stream off to the review fetch; the full
	// log view schedules nothing after its terminal poll.
	wantTerminalCmd bool
}

var logStreamTargets = []logStreamTarget{
	{
		name: "full log",
		open: func(m model, job storage.ReviewJob) model {
			opened, _ := m.openLogView(job, viewQueue)
			return opened.(model)
		},
		poll: func(t *testing.T, m model) (logFetchResult, model, tea.Cmd) {
			t.Helper()
			msg, ok := m.fetchJobLog(m.fullLog.jobID)().(logOutputMsg)
			require.True(t, ok)
			require.NoError(t, msg.err)
			m, cmd := updateModel(t, m, msg)
			return logFetchResult(msg), m, cmd
		},
		stream: func(m *model) *logStream { return &m.fullLog },
		wrap:   func(m model) int { return m.width },
	},
	{
		name: "pane log",
		open: func(m model, job storage.ReviewJob) model {
			m.currentView = viewQueue
			m.layout = splitlayout.Split
			m.preferredLayout = splitlayout.Split
			m.jobs = []storage.ReviewJob{job}
			m.selectedIdx, m.selectedJobID = 0, job.ID
			started, _ := m.startPaneLog(job)
			return started.(model)
		},
		poll: func(t *testing.T, m model) (logFetchResult, model, tea.Cmd) {
			t.Helper()
			msg, ok := m.fetchPaneLog(m.paneLog.jobID)().(paneLogOutputMsg)
			require.True(t, ok)
			require.NoError(t, msg.err)
			updated, cmd := m.handlePaneLogOutputMsg(msg)
			return logFetchResult(msg), updated.(model), cmd
		},
		stream:          func(m *model) *logStream { return &m.paneLog },
		wrap:            func(m model) int { return m.paneLogWidth() },
		wantTerminalCmd: true,
	},
}

// offsetLogServer serves bodies keyed by request offset, advancing the
// offset by each body's length.
func offsetLogServer(t *testing.T, bodies map[string]string) model {
	t.Helper()
	_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
		offset := r.URL.Query().Get("offset")
		body, ok := bodies[offset]
		if !ok {
			http.Error(w, "unexpected offset", http.StatusBadRequest)
			return
		}
		off, err := strconv.Atoi(offset)
		if err != nil {
			http.Error(w, "bad offset", http.StatusBadRequest)
			return
		}
		w.Header().Set("X-Job-Status", "running")
		w.Header().Set("X-Log-Offset", strconv.Itoa(off+len(body)))
		_, _ = fmt.Fprint(w, body)
	})
	m.width, m.height = 80, 24
	return m
}

func TestLogStreamPollReplacesAllWrappedPendingRows(t *testing.T) {
	t.Parallel()
	// Incremental replacement used to drop only the last rendered row. A
	// growing unterminated suffix that wraps then duplicated earlier wrap
	// fragments on every poll.
	for _, target := range logStreamTargets {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			bodies := map[string]string{}
			m := offsetLogServer(t, bodies)
			wrapWidth := target.wrap(m)
			require.Greater(t, wrapWidth, 4)
			first := strings.Repeat("x", wrapWidth+3)
			second := strings.Repeat("x", wrapWidth)
			bodies["0"] = first
			bodies[strconv.Itoa(len(first))] = second
			m = target.open(m, storage.ReviewJob{
				ID: 42, Status: storage.JobStatusRunning, Agent: "test",
			})

			_, m, _ = target.poll(t, m)
			firstRows := plainLogLines(target.stream(&m).lines)
			require.Greater(t, len(firstRows), 1, "unterminated suffix must wrap")
			assert.Equal(t, first, strings.Join(firstRows, ""))

			_, m, _ = target.poll(t, m)
			rows := plainLogLines(target.stream(&m).lines)
			assert.Greater(t, len(rows), len(firstRows))
			assert.Equal(t, first+second, strings.Join(rows, ""))
		})
	}
}

func TestLogStreamPollTracksPendingRowsAfterCompleteLine(t *testing.T) {
	t.Parallel()
	for _, target := range logStreamTargets {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			bodies := map[string]string{}
			m := offsetLogServer(t, bodies)
			wrapWidth := target.wrap(m)
			require.Greater(t, wrapWidth, 4)
			complete := "done\n"
			firstPending := strings.Repeat("x", wrapWidth+3)
			secondPending := strings.Repeat("x", wrapWidth)
			bodies["0"] = complete
			bodies[strconv.Itoa(len(complete))] = firstPending
			bodies[strconv.Itoa(len(complete)+len(firstPending))] = secondPending
			m = target.open(m, storage.ReviewJob{
				ID: 42, Status: storage.JobStatusRunning, Agent: "test",
			})

			_, m, _ = target.poll(t, m)
			assert.Equal(t, []string{"done"}, plainLogLines(target.stream(&m).lines))

			_, m, _ = target.poll(t, m)
			afterFirstPending := plainLogLines(target.stream(&m).lines)
			require.Greater(t, len(afterFirstPending), 2, "unterminated suffix must wrap")
			assert.Equal(t, "done"+firstPending, strings.Join(afterFirstPending, ""))

			_, m, _ = target.poll(t, m)
			rows := plainLogLines(target.stream(&m).lines)
			assert.Equal(t, "done"+firstPending+secondPending, strings.Join(rows, ""))
		})
	}
}

func TestLogStreamPollClearsPendingRowsWhenDecoderEmitsNothing(t *testing.T) {
	t.Parallel()
	const incomplete = `{"type":"end"`
	for _, target := range logStreamTargets {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			m := offsetLogServer(t, map[string]string{
				"0":                           incomplete,
				strconv.Itoa(len(incomplete)): "}\n",
			})
			m = target.open(m, storage.ReviewJob{
				ID: 42, Status: storage.JobStatusRunning, Agent: "grok",
			})

			_, m, _ = target.poll(t, m)
			require.Equal(t, []string{incomplete}, plainLogLines(target.stream(&m).lines))

			_, m, _ = target.poll(t, m)
			stream := target.stream(&m)
			assert.Empty(t, plainLogLines(stream.lines))
			assert.Empty(t, stream.pending)
			assert.Zero(t, stream.pendingRows)
		})
	}
}

// If an opener drops the job's agent or source, provider-shaped frames are
// decoded with the wrong protocol or hidden from users who need
// unknown-agent output for diagnosis, and archived auto-design logs lose
// one half of their mixed stream.
func TestLogStreamFetchUsesJobIdentity(t *testing.T) {
	t.Parallel()
	const grokLine = `{"type":"text","data":"wrong provider"}`
	mixed := strings.Join([]string{
		`{"type":"item.completed","item":{"type":"agent_message","text":"classifier"}}`,
		`{"type":"text","data":"design"}`,
		`{"type":"end"}`,
	}, "\n") + "\n"
	tests := []struct {
		name    string
		agent   string
		source  string
		body    string
		want    []string
		notWant string
	}{
		{
			name:  "known agent suppresses another provider",
			agent: "codex", body: grokLine + "\n",
		},
		{
			name: "unknown agent stays literal", agent: "future-agent",
			body: grokLine + "\n", want: []string{grokLine},
		},
		{
			name: "auto design keeps mixed providers", agent: "grok",
			source: storage.JobSourceAutoDesign, body: mixed,
			want: []string{"classifier", "design"},
		},
		{
			name: "ordinary log decodes one provider", agent: "grok",
			body: mixed, want: []string{"design"}, notWant: "classifier",
		},
	}

	for _, target := range logStreamTargets {
		for _, tt := range tests {
			t.Run(target.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				_, m := mockServerModel(t, func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("X-Job-Status", "done")
					_, _ = fmt.Fprint(w, tt.body)
				})
				m.width, m.height = 150, 40
				m = target.open(m, storage.ReviewJob{
					ID: 42, Status: storage.JobStatusRunning,
					Agent: tt.agent, Source: tt.source,
				})

				result, _, _ := target.poll(t, m)
				plain := strings.Join(plainLogLines(result.lines), "\n")
				if len(tt.want) == 0 {
					assert.Empty(t, plain)
				}
				for _, want := range tt.want {
					assert.Contains(t, plain, want)
				}
				if tt.notWant != "" {
					assert.NotContains(t, plain, tt.notWant)
				}
			})
		}
	}
}

// If a retry changes provider on the same job row, the log response identity
// must replace the decoder captured when the stream opened. When the
// replacement grows beyond the old offset, only the server's reset signal
// distinguishes a full replacement from an incremental auto-design chunk;
// ignoring it leaves stale rows ahead of the new provider output.
func TestLogStreamFetchRefreshesIdentityAfterFailover(t *testing.T) {
	t.Parallel()
	const response = "replacement provider output"
	tests := []struct {
		name   string
		source string
		reset  bool
	}{
		{name: "failover"},
		{name: "auto design server reset", source: storage.JobSourceAutoDesign, reset: true},
	}
	for _, target := range logStreamTargets {
		for _, tt := range tests {
			t.Run(target.name+"/"+tt.name, func(t *testing.T) {
				t.Parallel()
				_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
					assert.Equal(t, "50", r.URL.Query().Get("offset"))
					assert.Equal(t, "codex", r.Header.Get("X-Job-Agent"))
					w.Header().Set("X-Job-Agent", "grok")
					if tt.source != "" {
						w.Header().Set("X-Job-Source", tt.source)
					}
					w.Header().Set("X-Job-Status", "done")
					w.Header().Set("X-Log-Offset", "100")
					if tt.reset {
						w.Header().Set("X-Log-Reset", "true")
					}
					_, _ = fmt.Fprintf(w, `{"type":"text","data":%q}`+"\n", response)
					_, _ = fmt.Fprintln(w, `{"type":"end"}`)
				})
				m.width, m.height = 150, 40
				m = target.open(m, storage.ReviewJob{
					ID: 42, Status: storage.JobStatusRunning,
					Agent: "codex", Source: tt.source,
				})
				target.stream(&m).offset = 50
				if tt.reset {
					target.stream(&m).lines = []logLine{{text: "stale provider output"}}
				}

				result, m, _ := target.poll(t, m)
				if tt.reset {
					require.False(t, result.append)
				}
				assert.Equal(t, "grok", target.stream(&m).agent)
				assert.Equal(t, []string{response}, plainLogLines(target.stream(&m).lines))
			})
		}
	}
}

// If a poll finalizes the Grok decoder while more bytes are expected,
// adjacent response chunks become separate Markdown rows and wrap
// independently.
func TestLogStreamKeepsGrokTextTogetherAcrossPolls(t *testing.T) {
	t.Parallel()
	const response = "This commit is an empty live fire probe."
	for _, target := range logStreamTargets {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("offset") {
				case "0":
					w.Header().Set("X-Job-Status", "running")
					w.Header().Set("X-Log-Offset", "40")
					_, _ = fmt.Fprint(w, strings.Join([]string{
						`{"type":"text","data":"This"}`,
						`{"type":"text","data":" commit"}`,
					}, "\n")+"\n")
				case "40":
					w.Header().Set("X-Job-Status", "done")
					w.Header().Set("X-Log-Offset", "100")
					_, _ = fmt.Fprint(w, strings.Join([]string{
						`{"type":"text","data":" is an empty"}`,
						`{"type":"text","data":" live fire probe."}`,
						`{"type":"end","stopReason":"EndTurn"}`,
					}, "\n")+"\n")
				default:
					http.Error(w, "unexpected offset", http.StatusBadRequest)
				}
			})
			m.width, m.height = 150, 40
			m = target.open(m, storage.ReviewJob{
				ID: 42, Status: storage.JobStatusRunning, Agent: "grok",
			})

			first, m, _ := target.poll(t, m)
			assert.Empty(t, first.lines)

			second, m, _ := target.poll(t, m)
			require.NotNil(t, second.fmtr)
			assert.Equal(t, target.wrap(m), second.fmtr.Width())
			assert.Equal(t, []string{response}, plainLogLines(target.stream(&m).lines))
		})
	}
}

// If the final poll returns no new bytes, it still marks the boundary where
// the persistent decoder must release text buffered by earlier running
// polls.
func TestLogStreamEmptyTerminalPollFlushesBufferedGrokText(t *testing.T) {
	t.Parallel()
	const response = "buffered until the terminal poll"
	for _, target := range logStreamTargets {
		t.Run(target.name, func(t *testing.T) {
			t.Parallel()
			_, m := mockServerModel(t, func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Query().Get("offset") {
				case "0":
					w.Header().Set("X-Job-Status", "running")
					w.Header().Set("X-Log-Offset", "50")
					_, _ = fmt.Fprintf(w, `{"type":"text","data":%q}`+"\n", response)
				case "50":
					w.Header().Set("X-Job-Status", "done")
					w.Header().Set("X-Log-Offset", "50")
				default:
					http.Error(w, "unexpected offset", http.StatusBadRequest)
				}
			})
			m.width, m.height = 150, 40
			m = target.open(m, storage.ReviewJob{
				ID: 42, Status: storage.JobStatusRunning, Agent: "grok",
			})

			first, m, _ := target.poll(t, m)
			require.Empty(t, first.lines)

			_, m, cmd := target.poll(t, m)
			assert.Equal(t, []string{response}, plainLogLines(target.stream(&m).lines))
			assert.False(t, target.stream(&m).streaming)
			assert.Equal(t, target.wantTerminalCmd, cmd != nil)
		})
	}
}
