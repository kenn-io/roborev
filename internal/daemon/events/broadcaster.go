// Package events carries what happens in the daemon to its subscribers: job events, config
// changes, and the activity and error logs.
package events

import (
	"sync"
	"time"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
)

func EventForJob(eventType string, job *storage.ReviewJob, fallbackID int64) daemonapi.Event {
	event := daemonapi.Event{Type: eventType, TS: time.Now(), JobID: fallbackID}
	if job == nil {
		return event
	}
	event.JobID = job.ID
	event.JobUUID = job.UUID
	event.Repo = job.RepoPath
	event.RepoID = job.RepoID
	event.RepoName = job.RepoName
	event.SHA = job.GitRef
	event.Branch = job.HookBranch()
	event.Source = job.Source
	event.PanelRole = job.PanelRole
	event.Agent = job.Agent
	event.ReviewType = job.ReviewType
	event.RubricSHA256 = job.RubricSHA256
	event.SuppressHooks = suppressJobHooks(job)
	event.SuppressRepoHooks = HasSuppliedReviewSettings(job)
	return event
}

// suppressJobHooks reports whether a job's lifecycle events must stay out of
// [[hooks]]. A rebuttal is a follow-up question to an existing review, not a
// review: its JSON assessment is not findings, and its failure is not a
// failed review, so issue-filing hooks must not act on it.
func suppressJobHooks(job *storage.ReviewJob) bool {
	return job != nil && job.Source == storage.JobSourceRebuttal
}

// Subscriber represents a client subscribed to events
type Subscriber struct {
	ID          int
	RepoPath    string // Filter: only send events for this repo (empty = all)
	Ch          chan daemonapi.Event
	Queue       *EventQueue
	updates     chan daemonapi.Event
	updatesMu   sync.Mutex
	allowUpdate func(daemonapi.Event) bool
}

// EventQueue retains events until its subscriber takes them.
type EventQueue struct {
	mu     sync.Mutex
	events []daemonapi.Event
	ready  chan struct{}
}

func (q *EventQueue) push(event daemonapi.Event) {
	q.mu.Lock()
	q.events = append(q.events, event)
	q.mu.Unlock()
	select {
	case q.ready <- struct{}{}:
	default:
	}
}

func (q *EventQueue) Ready() <-chan struct{} { return q.ready }

func (q *EventQueue) Take() []daemonapi.Event {
	q.mu.Lock()
	defer q.mu.Unlock()
	events := q.events
	q.events = nil
	return events
}

// Broadcaster interface manages event subscriptions and broadcasting
type Broadcaster interface {
	Subscribe(repoPath string) (int, <-chan daemonapi.Event)
	SubscribeStream(repoPath string, allowUpdate func(daemonapi.Event) bool) (int, <-chan daemonapi.Event, <-chan daemonapi.Event)
	SubscribeQueue(repoPath string) (int, *EventQueue)
	Unsubscribe(id int)
	Broadcast(event daemonapi.Event)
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
func (b *EventBroadcaster) Subscribe(repoPath string) (int, <-chan daemonapi.Event) {
	id, ch, _ := b.subscribe(repoPath, false, nil)
	return id, ch
}

func (b *EventBroadcaster) SubscribeStream(repoPath string, allowUpdate func(daemonapi.Event) bool) (int, <-chan daemonapi.Event, <-chan daemonapi.Event) {
	return b.subscribe(repoPath, true, allowUpdate)
}

func (b *EventBroadcaster) subscribe(repoPath string, stream bool, allowUpdate func(daemonapi.Event) bool) (int, <-chan daemonapi.Event, <-chan daemonapi.Event) {
	b.mu.Lock()
	defer b.mu.Unlock()

	id := b.nextID
	b.nextID++

	ch := make(chan daemonapi.Event, 10) // Buffer to prevent blocking
	sub := &Subscriber{
		ID:          id,
		RepoPath:    repoPath,
		Ch:          ch,
		allowUpdate: allowUpdate,
	}
	if stream {
		sub.updates = make(chan daemonapi.Event, 1)
	}

	b.subscribers[id] = sub
	return id, ch, sub.updates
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
func (b *EventBroadcaster) Broadcast(event daemonapi.Event) {
	if event.Error != "" {
		event.Error = config.RedactURLCredentials(event.Error)
	}
	b.mu.RLock()
	defer b.mu.RUnlock()

	for _, sub := range b.subscribers {
		if event.StreamOnly && (sub.updates == nil || sub.allowUpdate != nil && !sub.allowUpdate(event)) {
			continue
		}
		// Apply repo filter if set
		if sub.RepoPath != "" && sub.RepoPath != event.Repo {
			continue
		}
		if event.StreamOnly {
			sub.updatesMu.Lock()
			select {
			case <-sub.updates:
			default:
			}
			sub.updates <- event
			sub.updatesMu.Unlock()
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

func HasSuppliedReviewSettings(job *storage.ReviewJob) bool {
	return job.Source == storage.JobSourceReviewPrompt && job.PanelMemberConfigJSON != ""
}

func DerefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}
