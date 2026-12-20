package main

import (
	"context"
	"fmt"
	"io"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
)

// waitProgressInterval is the minimum spacing between progress lines printed
// while waitForJob blocks. Reviews routinely run for minutes; without these
// lines, review --wait and job wait print nothing between the enqueue line and
// the verdict, which looks like a hung command to coding agents and the people
// watching them. A review poll never sleeps longer than pollMaxInterval, so a
// 10-second cadence stays responsive without echoing every poll.
var waitProgressInterval = 10 * time.Second

// waitProgressMaxActivity bounds the streamed-output excerpt in one progress
// line so an assistant message does not flood the wait output.
const waitProgressMaxActivity = 120

// waitPanelStatusOrder keeps the panel summary stable across polls.
var waitPanelStatusOrder = []storage.JobStatus{
	storage.JobStatusDone,
	storage.JobStatusFailed,
	storage.JobStatusCanceled,
	storage.JobStatusSkipped,
	storage.JobStatusApplied,
	storage.JobStatusRebased,
	storage.JobStatusRunning,
	storage.JobStatusQueued,
}

// waitProgress prints one indented status line per observation while
// waitForJob polls. It prints the first observation and every status change
// immediately, and otherwise at most once per waitProgressInterval. A nil
// *waitProgress prints nothing, which is how --quiet stays silent.
type waitProgress struct {
	out      io.Writer
	api      daemonReviewAPI
	started  time.Time
	lastAt   time.Time
	observed bool
	lastStat storage.JobStatus
}

// lockedWriter serializes progress lines from concurrent multi-job waits.
type lockedWriter struct {
	mu  sync.Mutex
	out io.Writer
}

func (w *lockedWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.out.Write(p)
}

// newWaitProgress returns nil when progress must stay silent: quiet without a
// shared writer. A non-nil out lets waitMultiple print progress even though it
// keeps waitForJob quiet so per-job review output stays suppressed. Without an
// explicit out it writes to the command's default stream (stderr, like
// cmd.Printf), so progress and the rest of the wait output share one stream.
func newWaitProgress(cmd *cobra.Command, ep daemon.DaemonEndpoint, quiet bool, out io.Writer) *waitProgress {
	if out == nil {
		if quiet {
			return nil
		}
		out = cmd.OutOrStderr()
	}
	return &waitProgress{
		out:     out,
		api:     newDaemonReviewAPI(ep.BaseURL(), ep.HTTPClient(5*time.Second)),
		started: time.Now(),
	}
}

// observe prints progress for a job that is still queued or running. Terminal
// statuses are printed once by finish so a finished job never prints twice.
func (p *waitProgress) observe(ctx context.Context, job *storage.ReviewJob, now time.Time) {
	if p == nil {
		return
	}
	switch job.Status {
	case storage.JobStatusQueued, storage.JobStatusRunning:
	default:
		return
	}
	if p.observed && job.Status == p.lastStat && now.Sub(p.lastAt) < waitProgressInterval {
		return
	}
	p.print(ctx, job, now)
}

// finish prints the terminal status line. Skipped jobs are left to their reason
// line, which already states the outcome once.
func (p *waitProgress) finish(ctx context.Context, job *storage.ReviewJob, now time.Time) {
	if p == nil || job.Status == storage.JobStatusSkipped {
		return
	}
	p.print(ctx, job, now)
}

func (p *waitProgress) print(ctx context.Context, job *storage.ReviewJob, now time.Time) {
	fmt.Fprintf(p.out, "  [job %d] %s\n", job.ID, p.line(ctx, job, now))
	p.observed = true
	p.lastStat = job.Status
	p.lastAt = now
}

func (p *waitProgress) line(ctx context.Context, job *storage.ReviewJob, now time.Time) string {
	var details []string
	if name := progressLabel(job.Agent); name != "" {
		details = append(details, "agent: "+name)
	}
	switch job.PanelRole {
	case storage.PanelRoleMember:
		if name := progressLabel(job.PanelMemberName); name != "" {
			details = append(details, "reviewer: "+name)
		}
	case storage.PanelRoleSynthesis:
		details = append(details, "synthesis")
	}
	head := fmt.Sprintf("%s (%s", job.Status, waitElapsed(job, p.started, now))
	if len(details) > 0 {
		head += ", " + strings.Join(details, ", ")
	}
	head += ")"
	if trailer := p.trailer(ctx, job); trailer != "" {
		return head + ": " + trailer
	}
	return head
}

// trailer adds the most concrete progress signal available: the latest
// streamed output line for a running agent, otherwise the panel member counts
// while a synthesis job waits on its reviewers.
func (p *waitProgress) trailer(ctx context.Context, job *storage.ReviewJob) string {
	if job.Status == storage.JobStatusRunning {
		if activity := p.lastActivity(ctx, job.ID); activity != "" {
			return activity
		}
	}
	return p.panelSummary(ctx, job)
}

func (p *waitProgress) lastActivity(ctx context.Context, jobID int64) string {
	output, err := p.api.getJobOutput(ctx, jobID)
	if err != nil || output == nil {
		return ""
	}
	for i := len(output.Lines) - 1; i >= 0; i-- {
		text := progressLabel(output.Lines[i].Text)
		if text == "" {
			continue
		}
		return truncateProgressText(text, waitProgressMaxActivity)
	}
	return ""
}

func (p *waitProgress) panelSummary(ctx context.Context, job *storage.ReviewJob) string {
	if job.PanelRole != storage.PanelRoleSynthesis || job.PanelRunUUID == nil {
		return ""
	}
	members, _, err := fetchPanelRun(ctx, p.api.client, p.api.baseURL, *job.PanelRunUUID)
	if err != nil || len(members) == 0 {
		return ""
	}
	counts := make(map[storage.JobStatus]int, len(members))
	for _, member := range members {
		counts[member.Status]++
	}
	parts := make([]string, 0, len(waitPanelStatusOrder))
	for _, status := range waitPanelStatusOrder {
		if count := counts[status]; count > 0 {
			parts = append(parts, fmt.Sprintf("%d %s", count, status))
		}
	}
	if len(parts) == 0 {
		return ""
	}
	label := "panel"
	if name := progressLabel(job.PanelName); name != "" {
		label = fmt.Sprintf("panel %q", name)
	}
	return fmt.Sprintf("%s: %d reviewers, %s", label, len(members), strings.Join(parts, ", "))
}

// waitElapsed measures from when the job entered the queue so a pre-existing
// job reports its true age. Mocked or clock-skewed jobs fall back to when the
// wait started.
func waitElapsed(job *storage.ReviewJob, started, now time.Time) string {
	since := started
	if !job.EnqueuedAt.IsZero() && job.EnqueuedAt.Before(now) {
		since = job.EnqueuedAt
	}
	elapsed := now.Sub(since)
	if elapsed < time.Second {
		return "0s"
	}
	elapsed = elapsed.Truncate(time.Second)
	if elapsed < time.Minute {
		return fmt.Sprintf("%ds", int(elapsed/time.Second))
	}
	return elapsed.String()
}

// progressLabel flattens untrusted agent or panel text into one terminal-safe
// line before it reaches wait output.
func progressLabel(value string) string {
	cleaned := sanitizeSearchText(value, true)
	return strings.Join(strings.Fields(cleaned), " ")
}

func truncateProgressText(value string, limit int) string {
	if limit <= 0 || utf8.RuneCountInString(value) <= limit {
		return value
	}
	runes := []rune(value)
	if limit <= 3 {
		return string(runes[:limit])
	}
	return strings.TrimSpace(string(runes[:limit-3])) + "..."
}
