package daemon

import (
	"encoding/json/v2"
	"sync"
	"time"
	"uuid"

	"go.kenn.io/roborev/internal/storage"
)

// Event represents a review event that can be broadcast
type Event struct {
	RubricSHA256      *string    `json:"rubric_sha256,omitempty"`
	ReviewType        string     `json:"review_type,omitempty"`
	Type              string     `json:"type"`
	TS                time.Time  `json:"ts"`
	JobID             int64      `json:"job_id"`
	JobUUID           *uuid.UUID `json:"job_uuid,omitempty"`
	Repo              string     `json:"repo"`
	RepoName          string     `json:"repo_name"`
	SHA               string     `json:"sha"`
	Branch            string     `json:"branch,omitempty"`
	Source            string     `json:"source,omitempty"`     // Job source; empty for explicit reviews
	PanelRole         string     `json:"panel_role,omitempty"` // "member" or "synthesis" for panel jobs
	Agent             string     `json:"agent,omitempty"`
	Verdict           string     `json:"verdict,omitempty"`
	Findings          string     `json:"findings,omitempty"`
	Error             string     `json:"error,omitempty"`
	WorktreePath      string     `json:"worktree_path,omitempty"`
	SuppressRepoHooks bool       `json:"-"`
	SuppressHooks     bool       `json:"-"`
	StreamOnly        bool       `json:"-"`
	// PanelFailureSummary marks a panel failure that no synthesis agent caused.
	// It lets Kata hooks receive the event despite SuppressHooks: they skip
	// reviewer events, so it is their one issue for the panel, while other
	// hooks and alerts already saw the reviewers' own failures.
	PanelFailureSummary bool `json:"-"`
	SuppressKataHooks   bool `json:"-"`
}

func eventForJob(eventType string, job *storage.ReviewJob, fallbackID int64) Event {
	event := Event{Type: eventType, TS: time.Now(), JobID: fallbackID}
	if job == nil {
		return event
	}
	event.JobID = job.ID
	event.JobUUID = job.UUID
	event.Repo = job.RepoPath
	event.RepoName = job.RepoName
	event.SHA = job.GitRef
	event.Branch = job.HookBranch()
	event.Source = job.Source
	event.PanelRole = job.PanelRole
	event.Agent = job.Agent
	event.ReviewType = job.ReviewType
	event.RubricSHA256 = job.RubricSHA256
	event.SuppressHooks = suppressJobHooks(job)
	event.SuppressKataHooks = suppressKataHooks(job)
	event.SuppressRepoHooks = hasSuppliedReviewSettings(job)
	return event
}

// suppressJobHooks reports whether a job's lifecycle events must stay out of
// [[hooks]]. A rebuttal is a follow-up question to an existing review, not a
// review: its JSON assessment is not findings, and its failure is not a
// failed review, so issue-filing hooks must not act on it.
func suppressJobHooks(job *storage.ReviewJob) bool {
	return job != nil && job.Source == storage.JobSourceRebuttal
}

// suppressKataHooks captures job eligibility before the event is queued.
func suppressKataHooks(job *storage.ReviewJob) bool {
	if job == nil {
		return false
	}
	switch job.JobType {
	case storage.JobTypeReview, storage.JobTypeRange, storage.JobTypeDirty, storage.JobTypeSynthesis:
		return job.IsCIReview() || job.PanelRole == storage.PanelRoleMember || job.Source == storage.JobSourceRebuttal
	default:
		return true
	}
}

// Subscriber represents a client subscribed to events
type Subscriber struct {
	ID       int
	RepoPath string // Filter: only send events for this repo (empty = all)
	Ch       chan Event
	Queue    *EventQueue
	stream   bool
}

// EventQueue retains events until its subscriber takes them.
type EventQueue struct {
	mu     sync.Mutex
	events []Event
	ready  chan struct{}
}

func (q *EventQueue) push(event Event) {
	q.mu.Lock()
	q.events = append(q.events, event)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *EventQueue) Ready() <-chan struct{} { return q.ready }

func (q *EventQueue) Take() []Event {
	q.mu.Lock()
	defer q.mu.Unlock()
	events := q.events
	q.events = nil
	return events
}

// Broadcaster interface manages event subscriptions and broadcasting
type Broadcaster interface {
	Subscribe(repoPath string) (int, <-chan Event)
	SubscribeStream(repoPath string) (int, <-chan Event)
	SubscribeQueue(repoPath string) (int, *EventQueue)
	Unsubscribe(id int)
	Broadcast(event Event)
	SubscriberCount() int
}

func (b *EventBroadcaster) SubscribeQueue(repoPath string) (int, *EventQueue) {
	b.mu.Lock()
	defer b.mu.Unlock()
	id := b.nextID
	b.nextID++
	q := &EventQueue{ready: make(chan struct{}, 1)}
	b.subscribers[id] = &Subscriber{ID: id, RepoPath: repoPath, Queue: q}
	return id, q
}

// EventBroadcaster implements the Broadcaster interface
type EventBroadcaster struct {
	mu          sync.RWMutex
	subscribers map[int]*Subscriber
	nextID      int
}

// NewBroadcaster creates a new event broadcaster
func NewBroadcaster() Broadcaster {
	return &EventBroadcaster{
		subscribers: make(map[int]*Subscriber),
		nextID:      1,
	}
}

// Subscribe adds a new subscriber with optional repo filter
// Returns a subscriber ID and event channel
func (b *EventBroadcaster) Subscribe(repoPath string) (int, <-chan Event) {
	return b.subscribe(repoPath, false)
}

func (b *EventBroadcaster) SubscribeStream(repoPath string) (int, <-chan Event) {
	return b.subscribe(repoPath, true)
}

func (b *EventBroadcaster) subscribe(repoPath string, stream bool) (int, <-chan Event) {
	b.mu.Lock()
	defer b.mu.Unlock()

	id := b.nextID
	b.nextID++

	ch := make(chan Event, 10) // Buffer to prevent blocking
	sub := &Subscriber{
		ID:       id,
		RepoPath: repoPath,
		Ch:       ch,
		stream:   stream,
	}

	b.subscribers[id] = sub
	return id, ch
}

// Unsubscribe removes a subscriber and closes its channel
func (b *EventBroadcaster) Unsubscribe(id int) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if sub, ok := b.subscribers[id]; ok {
		if sub.Ch != nil {
			close(sub.Ch)
		}
		delete(b.subscribers, id)
	}
}

// Broadcast sends an event to all matching subscribers. Channel subscribers
// drop events when full; queue subscribers retain them.
func (b *EventBroadcaster) Broadcast(event Event) {
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, sub := range b.subscribers {
		if event.StreamOnly && !sub.stream {
			continue
		}
		// Apply repo filter if set
		if sub.RepoPath != "" && sub.RepoPath != event.Repo {
			continue
		}
		if sub.Queue != nil {
			sub.Queue.push(event)
			continue
		}

		// Non-blocking send
		select {
		case sub.Ch <- event:
		default:
			// Channel full, drop event for this subscriber
		}
	}
}

// SubscriberCount returns the current number of subscribers (for testing)
func (b *EventBroadcaster) SubscriberCount() int {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return len(b.subscribers)
}

// MarshalJSON converts an Event to JSON for streaming
func (e Event) MarshalJSON() ([]byte, error) {
	return json.Marshal(struct {
		Type         string     `json:"type"`
		TS           string     `json:"ts"`
		JobID        int64      `json:"job_id"`
		JobUUID      *uuid.UUID `json:"job_uuid,omitempty"`
		Repo         string     `json:"repo"`
		RepoName     string     `json:"repo_name"`
		SHA          string     `json:"sha"`
		Branch       string     `json:"branch,omitempty"`
		Source       string     `json:"source,omitempty"`
		PanelRole    string     `json:"panel_role,omitempty"`
		Agent        string     `json:"agent,omitempty"`
		ReviewType   string     `json:"review_type,omitempty"`
		RubricSHA256 *string    `json:"rubric_sha256,omitempty"`
		Verdict      string     `json:"verdict,omitempty"`
		Findings     string     `json:"findings,omitempty"`
		Error        string     `json:"error,omitempty"`
		WorktreePath string     `json:"worktree_path,omitempty"`
	}{
		Type:         e.Type,
		TS:           e.TS.UTC().Format(time.RFC3339),
		JobID:        e.JobID,
		JobUUID:      e.JobUUID,
		Repo:         e.Repo,
		RepoName:     e.RepoName,
		SHA:          e.SHA,
		Branch:       e.Branch,
		Source:       e.Source,
		PanelRole:    e.PanelRole,
		Agent:        e.Agent,
		ReviewType:   e.ReviewType,
		RubricSHA256: e.RubricSHA256,
		Verdict:      e.Verdict,
		Findings:     e.Findings,
		Error:        e.Error,
		WorktreePath: e.WorktreePath,
	})
}
