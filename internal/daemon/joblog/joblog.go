// Package joblog writes, reads and normalizes the agent output stored for each job.
package joblog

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
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/tokens"
)

var JobLogOpenRetryInterval = 5 * time.Second

var errJobLogDeleted = errors.New("job log deleted")

type jobLogKey struct {
	dir   string
	jobID int64
}

// jobLogFiles serializes opening job log files with removing them, counts each
// job's open log writers so cleanup skips their logs, and tracks cascade-deleted
// jobs so active workers cannot recreate logs after deletion.
var jobLogFiles = struct {
	sync.Mutex
	writers map[jobLogKey]int
	deleted map[jobLogKey]bool
}{writers: map[jobLogKey]int{}, deleted: map[jobLogKey]bool{}}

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
	key := jobLogKey{dir: dir, jobID: jobID}
	jobLogFiles.Lock()
	defer jobLogFiles.Unlock()
	if jobLogFiles.deleted[key] {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create job log dir %s: %w", dir, err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%d.agent", jobID))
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

// ParseJobLogUsage reads token usage from a job's log in the event format of
// the agent that wrote it. jobAgent is the job row's agent, used when the log
// does not record which agent owns it.
func ParseJobLogUsage(jobID int64, jobAgent string) (*tokens.Usage, error) {
	agentName := jobAgent
	if recorded, err := JobLogAgent(jobID); err == nil &&
		recorded != storage.AutoDesignAgentSentinel {
		agentName = recorded
	}
	return tokens.ParseJobLogUsageFile(agent.CanonicalName(agentName), JobLogPath(jobID))
}

// LogUsageCoversSeveralSessions reports whether log usage sums more than one
// provider session. A single provider lookup covers one session, so merging
// its total would replace the sum with one session's share.
func LogUsageCoversSeveralSessions(logUsage *tokens.Usage) bool {
	return logUsage != nil && logUsage.ExpectedProviderSessions > 1
}

func jobLogAppendMarkerPath(jobID int64) string {
	return filepath.Join(JobLogDir(), fmt.Sprintf("%d.append", jobID))
}

// MarkJobLogForAppend preserves classifier output for the immediately
// following promoted design-review attempt. The marker is created before the
// database row becomes claimable and is consumed exactly once by processJob.
func MarkJobLogForAppend(jobID int64) error {
	dir := JobLogDir()
	key := jobLogKey{dir: dir, jobID: jobID}
	jobLogFiles.Lock()
	defer jobLogFiles.Unlock()
	if jobLogFiles.deleted[key] {
		return nil
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create job log dir %s: %w", dir, err)
	}
	return os.WriteFile(filepath.Join(dir, fmt.Sprintf("%d.append", jobID)), nil, 0o600)
}

func ConsumeJobLogAppendMarker(jobID int64) bool {
	err := os.Remove(jobLogAppendMarkerPath(jobID))
	return err == nil
}

func DiscardJobLogAppendMarker(jobID int64) {
	if err := os.Remove(jobLogAppendMarkerPath(jobID)); err != nil && !os.IsNotExist(err) {
		log.Printf("Warning: cannot remove job log append marker for job %d: %v", jobID, err)
	}
}

func TruncateJobLog(jobID int64) error {
	f, err := openJobLogFile(jobID, os.O_CREATE|os.O_WRONLY|os.O_TRUNC)
	if err != nil {
		if errors.Is(err, errJobLogDeleted) {
			return nil
		}
		return err
	}
	return f.Close()
}

func openJobLogFile(jobID int64, flags int) (*os.File, error) {
	dir := JobLogDir()
	key := jobLogKey{dir: dir, jobID: jobID}
	jobLogFiles.Lock()
	if jobLogFiles.deleted[key] {
		jobLogFiles.Unlock()
		return nil, errJobLogDeleted
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		jobLogFiles.Unlock()
		return nil, fmt.Errorf("create job log dir %s: %w", dir, err)
	}
	// Tighten pre-existing directories from older installs.
	if err := os.Chmod(dir, 0o700); err != nil {
		log.Printf("Warning: cannot chmod job log dir: %v", err)
	}
	path := filepath.Join(dir, fmt.Sprintf("%d.log", jobID))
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

// removeJobLogFilesLocked deletes on-disk log and metadata files for one job.
// Callers must hold jobLogFiles.Lock().
func removeJobLogFilesLocked(dir string, id int64) error {
	var errs []error
	for _, ext := range []string{"log", "agent", "append"} {
		path := filepath.Join(dir, fmt.Sprintf("%d.%s", id, ext))
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// RemoveJobLogs deletes on-disk log and metadata files for the given job IDs
// and records them as deleted so an active worker cannot recreate logs after
// cascade deletion. Any job with an open writer is deleted when its last writer
// closes.
func RemoveJobLogs(jobIDs []int64) error {
	if len(jobIDs) == 0 {
		return nil
	}
	dir := JobLogDir()
	jobLogFiles.Lock()
	defer jobLogFiles.Unlock()
	var errs []error
	for _, id := range jobIDs {
		key := jobLogKey{dir: dir, jobID: id}
		jobLogFiles.deleted[key] = true
		if jobLogFiles.writers[key] > 0 {
			continue
		}
		if err := removeJobLogFilesLocked(dir, id); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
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
		if err == nil && jobLogFiles.writers[jobLogKey{dir: dir, jobID: jobID}] > 0 {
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

// readNormalizedJobOutput returns the tail of a persisted job log in the same
// shape as live worker output. This keeps completed-job output available after
// the daemon restarts without loading an unbounded log into memory.
func readNormalizedJobOutput(jobID int64, agentName string) ([]daemonapi.OutputLine, error) {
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
	lines := make([]daemonapi.OutputLine, 0)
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

// ReadNormalizedJobOutputForAttempt rejects a persisted log that predates the
// current attempt. Normal attempt startup truncates the file before any setup
// can fail; this timestamp check keeps the output endpoint fail-closed if that
// truncation is blocked by a filesystem error.
func ReadNormalizedJobOutputForAttempt(
	jobID int64, agentName string, startedAt *time.Time,
) ([]daemonapi.OutputLine, error) {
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

type jobLogOpenMode int

const (
	jobLogTruncate jobLogOpenMode = iota
	jobLogAppend
)

// JobLogWriter retries transient log-file open/write failures while buffering
// a bounded amount of output in memory so jobs still get on-disk logs once the
// filesystem recovers.
type JobLogWriter struct {
	mu              sync.Mutex
	jobID           int64
	dir             string
	f               io.WriteCloser
	buf             bytes.Buffer
	notice          bytes.Buffer
	lastTry         time.Time
	dropped         int
	noticed         int
	truncatePending bool
	agent           string
	registered      bool
	discard         bool
}

func NewJobLogWriter(jobID int64) *JobLogWriter {
	return newJobLogWriterWithMode(jobID, jobLogTruncate, "")
}

func NewAppendingJobLogWriter(jobID int64) *JobLogWriter {
	return newJobLogWriterWithMode(jobID, jobLogAppend, "")
}

func NewAgentJobLogWriter(jobID int64, agent string) *JobLogWriter {
	return newJobLogWriterWithMode(jobID, jobLogTruncate, agent)
}

func newJobLogWriterWithMode(
	jobID int64, mode jobLogOpenMode, agent string,
) *JobLogWriter {
	dir := JobLogDir()
	key := jobLogKey{dir: dir, jobID: jobID}
	w := &JobLogWriter{
		jobID:           jobID,
		dir:             dir,
		truncatePending: mode == jobLogTruncate,
		agent:           agent,
	}
	jobLogFiles.Lock()
	if jobLogFiles.deleted[key] {
		jobLogFiles.Unlock()
		w.discard = true
		return w
	}
	jobLogFiles.writers[key]++
	w.registered = true
	jobLogFiles.Unlock()
	w.tryOpenLocked()
	return w
}

// unregisterLocked lets cleanup remove the log again once the writer is done.
func (w *JobLogWriter) unregisterLocked() {
	if !w.registered {
		return
	}
	w.registered = false
	key := jobLogKey{dir: w.dir, jobID: w.jobID}
	jobLogFiles.Lock()
	defer jobLogFiles.Unlock()
	if jobLogFiles.writers[key]--; jobLogFiles.writers[key] <= 0 {
		delete(jobLogFiles.writers, key)
		if jobLogFiles.deleted[key] {
			if err := removeJobLogFilesLocked(w.dir, w.jobID); err != nil {
				log.Printf("joblog: deferred remove for deleted job %d failed: %v", w.jobID, err)
			}
		}
	}
}

func (w *JobLogWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	origLen := len(p)
	if origLen == 0 || w.discard {
		return origLen, nil
	}
	if w.f == nil && time.Since(w.lastTry) >= JobLogOpenRetryInterval {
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

func (w *JobLogWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	defer w.unregisterLocked()
	if w.discard {
		return nil
	}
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

func (w *JobLogWriter) tryOpenLocked() {
	w.lastTry = time.Now()
	flags := os.O_CREATE | os.O_WRONLY
	if w.truncatePending {
		flags |= os.O_TRUNC
	} else {
		flags |= os.O_APPEND
	}
	f, err := openJobLogFile(w.jobID, flags)
	if err != nil {
		if errors.Is(err, errJobLogDeleted) {
			w.discard = true
			return
		}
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

func (w *JobLogWriter) flushBufferedLocked() error {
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

func (w *JobLogWriter) handleWriteFailureLocked(err error) {
	if w.f != nil {
		_ = w.f.Close()
		w.f = nil
	}
	log.Printf("Warning: job log write failed for job %d, retrying later: %v", w.jobID, err)
}

func (w *JobLogWriter) bufferLocked(p []byte) {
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

func (w *JobLogWriter) flushBufferLocked(buf *bytes.Buffer) error {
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

// NewPiInvocationLogWriter creates separate compaction state for each output
// stream.
func NewPiInvocationLogWriter(name string, out io.Writer) io.Writer {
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
