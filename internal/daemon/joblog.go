package daemon

import (
	"bufio"
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/roborev/internal/agent"
	"go.kenn.io/roborev/internal/agentname"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

var jobLogOpenRetryInterval = 5 * time.Second

// jobLogFiles serializes opening job log files with removing them, and counts
// each job's open log writers so cleanup skips their logs. Without it, cleanup
// could remove a log a rerun has just reopened; on Unix the job would keep
// writing to the deleted file and its log would be lost.
var jobLogFiles = struct {
	sync.Mutex
	writers map[int64]int
}{writers: map[int64]int{}}

const (
	maxBufferedJobLogBytes     = 256 * 1024
	maxNormalizedJobOutputSize = 512 * 1024
)

// JobLogDir returns the directory for per-job log files.
func JobLogDir() string {
	return filepath.Join(config.DataDir(), "logs", "jobs")
}

// JobLogPath returns the log file path for a given job ID.
func JobLogPath(jobID int64) string {
	return filepath.Join(JobLogDir(), fmt.Sprintf("%d.log", jobID))
}

func jobLogAgentPath(jobID int64) string {
	return filepath.Join(JobLogDir(), fmt.Sprintf("%d.agent", jobID))
}

// RecordJobLogAgent records which provider owns the current log bytes.
func RecordJobLogAgent(jobID int64, agent string) error {
	dir := JobLogDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create job log dir %s: %w", dir, err)
	}
	path := jobLogAgentPath(jobID)
	if err := os.WriteFile(path, []byte(agent+"\n"), 0o600); err != nil {
		_ = os.Remove(path)
		return fmt.Errorf("record agent for job log %d: %w", jobID, err)
	}
	return nil
}

// JobLogAgent returns the provider that owns the current log bytes.
func JobLogAgent(jobID int64) (string, error) {
	data, err := os.ReadFile(jobLogAgentPath(jobID))
	if err != nil {
		return "", err
	}
	agent := strings.TrimSpace(string(data))
	if agent == "" {
		return "", fmt.Errorf("empty agent metadata for job log %d", jobID)
	}
	return agent, nil
}

// JobLogIdentity describes the protocol identity of persisted log bytes.
type JobLogIdentity struct {
	Agent    string
	Source   string
	Recorded bool
}

// ResolveJobLogIdentity applies persisted ownership metadata to a job row.
func ResolveJobLogIdentity(job *storage.ReviewJob) (JobLogIdentity, error) {
	identity := JobLogIdentity{Agent: job.Agent, Source: job.Source}
	recordedAgent, err := JobLogAgent(job.ID)
	if errors.Is(err, os.ErrNotExist) {
		return identity, nil
	}
	if err != nil {
		return identity, err
	}
	if job.Source == storage.JobSourceAutoDesign &&
		recordedAgent == storage.AutoDesignAgentSentinel {
		return identity, nil
	}
	identity.Agent = recordedAgent
	identity.Recorded = true
	return identity, nil
}

// parseJobLogUsage reads token usage from a job's log in the event format of
// the agent that wrote it. jobAgent is the job row's agent, used when the log
// does not record which agent owns it.
func parseJobLogUsage(jobID int64, jobAgent string) (*tokens.Usage, error) {
	agentName := jobAgent
	if recorded, err := JobLogAgent(jobID); err == nil &&
		recorded != storage.AutoDesignAgentSentinel {
		agentName = recorded
	}
	return tokens.ParseJobLogUsageFile(agent.CanonicalName(agentName), JobLogPath(jobID))
}

// logUsageCoversSeveralSessions reports whether log usage sums more than one
// provider session. A single provider lookup covers one session, so merging
// its total would replace the sum with one session's share.
func logUsageCoversSeveralSessions(logUsage *tokens.Usage) bool {
	return logUsage != nil && logUsage.ExpectedProviderSessions > 1
}

func jobLogAppendMarkerPath(jobID int64) string {
	return filepath.Join(JobLogDir(), fmt.Sprintf("%d.append", jobID))
}

// markJobLogForAppend preserves classifier output for the immediately
// following promoted design-review attempt. The marker is created before the
// database row becomes claimable and is consumed exactly once by processJob.
func markJobLogForAppend(jobID int64) error {
	dir := JobLogDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create job log dir %s: %w", dir, err)
	}
	return os.WriteFile(jobLogAppendMarkerPath(jobID), nil, 0o600)
}

func consumeJobLogAppendMarker(jobID int64) bool {
	err := os.Remove(jobLogAppendMarkerPath(jobID))
	return err == nil
}

func discardJobLogAppendMarker(jobID int64) {
	if err := os.Remove(jobLogAppendMarkerPath(jobID)); err != nil && !os.IsNotExist(err) {
		log.Printf("Warning: cannot remove job log append marker for job %d: %v", jobID, err)
	}
}

func truncateJobLog(jobID int64) error {
	f, err := openJobLogFile(jobID, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		return err
	}
	return f.Close()
}

func openJobLogFile(jobID int64, flags int) (*os.File, error) {
	dir := JobLogDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create job log dir %s: %w", dir, err)
	}
	// Tighten pre-existing directories from older installs.
	if err := os.Chmod(dir, 0o700); err != nil {
		log.Printf("Warning: cannot chmod job log dir: %v", err)
	}
	path := JobLogPath(jobID)
	jobLogFiles.Lock()
	f, err := os.OpenFile(path, flags, 0o600)
	jobLogFiles.Unlock()
	if err != nil {
		return nil, fmt.Errorf("open job log file for job %d: %w", jobID, err)
	}
	// Tighten pre-existing files from older installs.
	if err := f.Chmod(0o600); err != nil {
		log.Printf("Warning: cannot chmod job log file: %v", err)
	}
	return f, nil
}

// openJobLog creates the log directory and opens a log file for the
// given job. Returns nil if the file cannot be created (logged, not
// fatal — the review still runs without disk logging).
func openJobLog(jobID int64) *os.File {
	f, err := openJobLogFile(jobID, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		log.Printf("Warning: cannot create job log file for job %d: %v", jobID, err)
		return nil
	}
	return f
}

// CleanJobLogs removes log files older than maxAge and returns the
// number of files removed.
func CleanJobLogs(maxAge time.Duration) int {
	dir := JobLogDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	cutoff := time.Now().Add(-maxAge)
	removed := 0
	jobLogFiles.Lock()
	defer jobLogFiles.Unlock()
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".log") {
			continue
		}
		jobID, err := strconv.ParseInt(strings.TrimSuffix(e.Name(), ".log"), 10, 64)
		if err == nil && jobLogFiles.writers[jobID] > 0 {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		if info.ModTime().Before(cutoff) {
			if os.Remove(filepath.Join(dir, e.Name())) == nil {
				agentName := strings.TrimSuffix(e.Name(), ".log") + ".agent"
				_ = os.Remove(filepath.Join(dir, agentName))
				removed++
			}
		}
	}
	return removed
}

// ReadJobLog returns the contents of the log file for a job, or an
// error if the file doesn't exist.
func ReadJobLog(jobID int64) ([]byte, error) {
	return os.ReadFile(JobLogPath(jobID))
}

// readNormalizedJobOutput returns the tail of a persisted job log in the same
// shape as live worker output. This keeps completed-job output available after
// the daemon restarts without loading an unbounded log into memory.
func readNormalizedJobOutput(jobID int64, agentName string) ([]OutputLine, error) {
	f, err := os.Open(JobLogPath(jobID))
	if err != nil {
		return nil, err
	}
	defer f.Close()

	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	start := max(info.Size()-maxNormalizedJobOutputSize, 0)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return nil, err
	}

	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), maxNormalizedJobOutputSize)
	if start > 0 {
		// The tail normally begins in the middle of a record.
		scanner.Scan()
	}

	normalize := GetNormalizer(agentName)
	lines := make([]OutputLine, 0)
	for scanner.Scan() {
		line := normalize(scanner.Text())
		if line == nil {
			continue
		}
		line.Timestamp = info.ModTime()
		lines = append(lines, *line)
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return lines, nil
}

// readNormalizedJobOutputForAttempt rejects a persisted log that predates the
// current attempt. Normal attempt startup truncates the file before any setup
// can fail; this timestamp check keeps the output endpoint fail-closed if that
// truncation is blocked by a filesystem error.
func readNormalizedJobOutputForAttempt(
	jobID int64, agentName string, startedAt *time.Time,
) ([]OutputLine, error) {
	current, err := JobLogIsCurrentAttempt(jobID, startedAt)
	if err != nil || !current {
		return nil, err
	}
	return readNormalizedJobOutput(jobID, agentName)
}

// JobLogIsCurrentAttempt reports whether a job log was written during the
// current attempt.
func JobLogIsCurrentAttempt(jobID int64, startedAt *time.Time) (bool, error) {
	if startedAt == nil {
		return true, nil
	}
	info, err := os.Stat(JobLogPath(jobID))
	if err != nil {
		return false, err
	}
	return !info.ModTime().Before(*startedAt), nil
}

// JobLogExists reports whether a log file exists for the given job.
func JobLogExists(jobID int64) bool {
	_, err := os.Stat(JobLogPath(jobID))
	return err == nil
}

// ParseJobIDFromLogName extracts the job ID from a log file name
// like "42.log". Returns 0, false if the name doesn't match.
func ParseJobIDFromLogName(name string) (int64, bool) {
	base, ok := strings.CutSuffix(name, ".log")
	if !ok {
		return 0, false
	}
	id, err := strconv.ParseInt(base, 10, 64)
	if err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

type jobLogOpenMode int

const (
	jobLogTruncate jobLogOpenMode = iota
	jobLogAppend
)

// jobLogWriter retries transient log-file open/write failures while buffering
// a bounded amount of output in memory so jobs still get on-disk logs once the
// filesystem recovers.
type jobLogWriter struct {
	mu              sync.Mutex
	jobID           int64
	f               io.WriteCloser
	buf             bytes.Buffer
	notice          bytes.Buffer
	lastTry         time.Time
	dropped         int
	noticed         int
	truncatePending bool
	agent           string
	registered      bool
}

func newJobLogWriter(jobID int64) *jobLogWriter {
	return newJobLogWriterWithMode(jobID, jobLogTruncate, "")
}

func newAppendingJobLogWriter(jobID int64) *jobLogWriter {
	return newJobLogWriterWithMode(jobID, jobLogAppend, "")
}

func newAgentJobLogWriter(jobID int64, agent string) *jobLogWriter {
	return newJobLogWriterWithMode(jobID, jobLogTruncate, agent)
}

func newJobLogWriterWithMode(
	jobID int64, mode jobLogOpenMode, agent string,
) *jobLogWriter {
	w := &jobLogWriter{
		jobID:           jobID,
		truncatePending: mode == jobLogTruncate,
		agent:           agent,
		registered:      true,
	}
	jobLogFiles.Lock()
	jobLogFiles.writers[jobID]++
	jobLogFiles.Unlock()
	w.tryOpenLocked()
	return w
}

// unregisterLocked lets cleanup remove the log again once the writer is done.
func (w *jobLogWriter) unregisterLocked() {
	if !w.registered {
		return
	}
	w.registered = false
	jobLogFiles.Lock()
	defer jobLogFiles.Unlock()
	if jobLogFiles.writers[w.jobID]--; jobLogFiles.writers[w.jobID] <= 0 {
		delete(jobLogFiles.writers, w.jobID)
	}
}

func (w *jobLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	origLen := len(p)
	if origLen == 0 {
		return 0, nil
	}
	if w.f == nil && time.Since(w.lastTry) >= jobLogOpenRetryInterval {
		w.tryOpenLocked()
	}
	if w.f != nil {
		if err := w.flushBufferedLocked(); err == nil {
			n, err := w.f.Write(p)
			if err == nil && n == len(p) {
				return origLen, nil
			}
			if n > 0 {
				p = p[n:]
			}
			if err == nil {
				err = io.ErrShortWrite
			}
			w.handleWriteFailureLocked(err)
		} else {
			w.handleWriteFailureLocked(err)
		}
	}
	w.bufferLocked(p)
	return origLen, nil
}

func (w *jobLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.unregisterLocked()
	if w.f == nil {
		w.tryOpenLocked()
	}
	if w.f == nil {
		return nil
	}
	if err := w.flushBufferedLocked(); err != nil {
		w.handleWriteFailureLocked(err)
		return nil
	}
	f := w.f
	w.f = nil
	return f.Close()
}

func (w *jobLogWriter) tryOpenLocked() {
	w.lastTry = time.Now()
	flags := os.O_CREATE | os.O_WRONLY
	if w.truncatePending {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	f, err := openJobLogFile(w.jobID, flags)
	if err != nil {
		log.Printf("Warning: cannot open job log file for job %d: %v", w.jobID, err)
		return
	}
	if flags&os.O_TRUNC != 0 && w.agent != "" {
		if err := RecordJobLogAgent(w.jobID, w.agent); err != nil {
			log.Printf("Warning: cannot record agent for job log %d: %v", w.jobID, err)
			if closeErr := f.Close(); closeErr != nil {
				log.Printf("Warning: cannot close job log file for job %d: %v", w.jobID, closeErr)
			}
			return
		}
	}
	w.f = f
	w.truncatePending = false
}

func (w *jobLogWriter) flushBufferedLocked() error {
	for {
		if w.f == nil {
			return nil
		}
		if w.notice.Len() > 0 {
			if err := w.flushBufferLocked(&w.notice); err != nil {
				return err
			}
			w.dropped -= w.noticed
			if w.dropped < 0 {
				w.dropped = 0
			}
			w.noticed = 0
			continue
		}
		if err := w.flushBufferLocked(&w.buf); err != nil {
			return err
		}
		if w.dropped == 0 {
			return nil
		}
		w.noticed = w.dropped
		fmt.Fprintf(&w.notice,
			"[roborev] dropped %d log bytes while disk logging was unavailable\n",
			w.noticed,
		)
	}
}

func (w *jobLogWriter) handleWriteFailureLocked(err error) {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	log.Printf("Warning: job log write failed for job %d, retrying later: %v", w.jobID, err)
}

func (w *jobLogWriter) bufferLocked(p []byte) {
	if len(p) == 0 {
		return
	}
	if w.buf.Len() >= maxBufferedJobLogBytes {
		w.dropped += len(p)
		return
	}
	remaining := maxBufferedJobLogBytes - w.buf.Len()
	if len(p) <= remaining {
		_, _ = w.buf.Write(p)
		return
	}
	_, _ = w.buf.Write(p[:remaining])
	w.dropped += len(p) - remaining
}

func (w *jobLogWriter) flushBufferLocked(buf *bytes.Buffer) error {
	for buf.Len() > 0 {
		n, err := w.f.Write(buf.Bytes())
		if n > 0 {
			buf.Next(n)
		}
		if err != nil {
			return err
		}
		if n == 0 {
			return io.ErrShortWrite
		}
	}
	return nil
}

// piJobLogSink keeps compaction state for one output stream. The Pi adapter
// serializes writes to that stream. It compacts repeated usage in stored Pi
// events. Compaction leaves live rendering and invocation capture unchanged.
type piJobLogSink struct {
	out       io.Writer
	pending   []byte
	assistant bool
	usage     jsontext.Value
}

// newPiInvocationLogWriter creates separate compaction state for each output
// stream.
func newPiInvocationLogWriter(name string, out io.Writer) io.Writer {
	if agentname.FormatOf(name) == agentname.FormatPi {
		return &piJobLogSink{out: out}
	}
	return out
}

func (w *piJobLogSink) Write(p []byte) (int, error) {
	var output bytes.Buffer
	for rest := p; len(rest) > 0; {
		end := bytes.IndexByte(rest, '\n') + 1
		if end == 0 {
			end = len(rest)
		}
		record := rest[:end]
		rest = rest[end:]
		if len(w.pending) == 0 && record[end-1] == '\n' {
			output.Write(w.compact(record))
			continue
		}
		// Store split-record bytes now; observe the record once it completes.
		output.Write(record)
		w.pending = append(w.pending, record...)
		if record[end-1] == '\n' {
			w.compact(w.pending)
			w.pending = nil
		}
	}
	if _, err := w.out.Write(output.Bytes()); err != nil {
		return 0, err
	}
	return len(p), nil
}

func (w *piJobLogSink) compact(line []byte) []byte {
	var ev struct {
		Type    string `json:"type"`
		Message struct {
			Role string `json:"role"`
		} `json:"message"`
		Event struct {
			Type string `json:"type"`
		} `json:"assistantMessageEvent"`
		Usage jsontext.Value `json:"usage"`
	}
	err := json.Unmarshal(line, &ev)
	if err != nil || ev.Type != "message_update" {
		w.assistant = err == nil && ev.Type == "message_start" && ev.Message.Role == "assistant"
		w.usage = nil
		return line
	}
	if !w.assistant {
		return line
	}
	if len(ev.Usage) == 0 || ev.Event.Type == "" {
		w.usage = nil
		return line
	}
	delta := ev.Usage.Kind() == '{' && (ev.Event.Type == "text_delta" ||
		ev.Event.Type == "thinking_delta" || ev.Event.Type == "toolcall_delta")
	same := bytes.Equal(ev.Usage, w.usage)
	if delta && same {
		return removePiUsage(line)
	}
	if delta {
		w.usage = ev.Usage
	} else if !same {
		w.usage = nil
	}
	return line
}

// removePiUsage splices the member from an already validated event without
// changing the spelling, ordering, or whitespace of the remaining members.
func removePiUsage(line []byte) []byte {
	dec := jsontext.NewDecoder(bytes.NewReader(line))
	if _, err := dec.ReadToken(); err != nil {
		return line
	}
	for dec.PeekKind() != '}' {
		start := int(dec.InputOffset())
		key, err := dec.ReadToken()
		if err != nil {
			return line
		}
		isUsage := key.String() == "usage"
		if _, err := dec.ReadValue(); err != nil {
			return line
		}
		if !isUsage {
			continue
		}
		end := int(dec.InputOffset())
		i := start
		for i < end && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
			i++
		}
		if line[i] != ',' {
			i = end
			for i < len(line) && (line[i] == ' ' || line[i] == '\t' || line[i] == '\r' || line[i] == '\n') {
				i++
			}
			if i >= len(line) || line[i] != ',' {
				return line
			}
			end = i + 1
		}
		return append(append([]byte{}, line[:start]...), line[end:]...)
	}
	return line
}
