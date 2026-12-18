package daemon

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/testenv"
	"go.kenn.io/roborev/internal/testutil"
)

// startStreamHandler starts the stream handler in a goroutine and waits for subscription.
// Returns a cancel function, the recorder, and a done channel.
func startStreamHandler(t *testing.T, server *Server, url string) (context.CancelFunc, *safeRecorder, chan struct{}) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, url, nil).WithContext(ctx)
	w := newSafeRecorder()

	initialCount := server.broadcaster.SubscriberCount()

	// Run handler in goroutine
	done := make(chan struct{})
	go func() {
		server.httpServer.Handler.ServeHTTP(w, req)
		close(done)
	}()

	require.True(t, waitForSubscriberIncrease(server.broadcaster, initialCount), "Timed out waiting for subscriber")

	return cancel, w, done
}

func TestHandleStreamEvents(t *testing.T) {
	t.Run("returns correct headers", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, _, _ := newTestServer(t)
			cancel, w, done := startStreamHandler(t, server, "/api/stream/events")

			// Cancel request to stop the handler
			cancel()
			<-done

			// Check headers
			assert.Equal(t, "application/x-ndjson", w.Header().Get("Content-Type"))
			assert.Equal(t, "no-cache", w.Header().Get("Cache-Control"))
			assert.Equal(t, "keep-alive", w.Header().Get("Connection"))
		})
	})

	t.Run("flushes headers after subscribing", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, _, _ := newTestServer(t)
			cancel, w, done := startStreamHandler(t, server, "/api/stream/events")
			require.True(
				t, w.wasFlushed(),
				"stream handshake must complete before the first event",
			)
			cancel()
			<-done
		})
	})

	t.Run("wrong method fails", func(t *testing.T) {
		server, _, _ := newTestServer(t)
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/stream/events", nil)
		w := httptest.NewRecorder()

		server.httpServer.Handler.ServeHTTP(w, req)

		assert.Equal(t, http.StatusMethodNotAllowed, w.Code)
	})

	t.Run("streams events as JSONL", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, _, _ := newTestServer(t)
			cancel, w, done := startStreamHandler(t, server, "/api/stream/events")

			// Broadcast test events
			event1 := Event{
				Type:     "review.completed",
				TS:       time.Now(),
				JobID:    1,
				Repo:     "/test/repo1",
				RepoName: "repo1",
				SHA:      "abc123",
				Agent:    "test",
				Verdict:  "pass",
			}
			event2 := Event{
				Type:     "review.failed",
				TS:       time.Now(),
				JobID:    2,
				Repo:     "/test/repo2",
				RepoName: "repo2",
				SHA:      "def456",
				Agent:    "test",
				Error:    "agent timeout",
			}
			server.broadcaster.Broadcast(event1)
			server.broadcaster.Broadcast(event2)

			// Wait for events to be written
			require.True(t, waitForEvents(w, 2), "Timed out waiting for events")

			// Cancel and wait for handler to finish
			cancel()
			<-done

			// Parse JSONL output (safe to read body after handler done)
			body := w.bodyString()
			scanner := bufio.NewScanner(bytes.NewBufferString(body))
			var events []Event
			for scanner.Scan() {
				line := scanner.Text()
				if line == "" {
					continue
				}
				var ev Event
				require.NoError(t, json.Unmarshal([]byte(line), &ev))
				events = append(events, ev)
			}

			require.Len(t, events, 2, "Expected 2 events, got %d", len(events))

			assert.False(t, events[0].Type != "review.completed" || events[0].JobID != 1, "First event mismatch: %+v", events[0])
			assert.Equal(t, "repo1", events[0].RepoName)
			assert.Equal(t, "pass", events[0].Verdict)
			assert.False(t, events[1].Type != "review.failed" || events[1].JobID != 2, "Second event mismatch: %+v", events[1])
			assert.Equal(t, "agent timeout", events[1].Error)
		})
	})

	t.Run("all event types are supported", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, _, _ := newTestServer(t)
			cancel, w, done := startStreamHandler(t, server, "/api/stream/events")

			// Broadcast all event types
			server.broadcaster.Broadcast(Event{
				Type:     "review.started",
				JobID:    1,
				Repo:     "/test/repo",
				RepoName: "repo",
				SHA:      "abc",
				Agent:    "codex",
			})
			server.broadcaster.Broadcast(Event{
				Type:     "review.completed",
				JobID:    1,
				Repo:     "/test/repo",
				RepoName: "repo",
				SHA:      "abc",
				Agent:    "codex",
				Verdict:  "pass",
			})
			server.broadcaster.Broadcast(Event{
				Type:     "review.failed",
				JobID:    2,
				Repo:     "/test/repo",
				RepoName: "repo",
				SHA:      "def",
				Agent:    "codex",
				Error:    "connection refused",
			})
			server.broadcaster.Broadcast(Event{
				Type:     "review.canceled",
				JobID:    3,
				Repo:     "/test/repo",
				RepoName: "repo",
				SHA:      "ghi",
				Agent:    "codex",
			})

			require.True(t, waitForEvents(w, 4), "Timed out waiting for events")
			cancel()
			<-done

			body := w.bodyString()
			lines := strings.Split(strings.TrimSpace(body), "\n")

			// Parse into maps to check actual key presence (not just empty values)
			var rawEvents []map[string]any
			for _, line := range lines {
				if line == "" {
					continue
				}
				var raw map[string]any
				require.NoError(t, json.Unmarshal([]byte(line), &raw))
				rawEvents = append(rawEvents, raw)
			}

			expectedTypes := []string{"review.started", "review.completed", "review.failed", "review.canceled"}
			require.Len(t, rawEvents, len(expectedTypes), "Expected %d events, got %d", len(expectedTypes), len(rawEvents))
			for i, exp := range expectedTypes {
				assert.Equal(t, exp, rawEvents[i]["type"], "Event %d", i)
			}

			// Verify error field is present (key exists) for failed event and absent for others
			for i, raw := range rawEvents {
				eventType, ok := raw["type"].(string)
				require.True(t, ok, "Event %d: 'type' key missing or not a string", i)
				errorVal, hasError := raw["error"]
				if eventType == "review.failed" {
					assert.Equal(t, "connection refused", errorVal)
				} else {
					assert.False(t, hasError, "Unexpected 'error' key in %s event", eventType)
				}
			}

			// Verify verdict field is present (key exists) only in completed event
			for i, raw := range rawEvents {
				eventType, ok := raw["type"].(string)
				require.True(t, ok, "Event %d: 'type' key missing or not a string", i)
				verdictVal, hasVerdict := raw["verdict"]
				if eventType == "review.completed" {
					assert.Equal(t, "pass", verdictVal)
				} else {
					assert.False(t, hasVerdict, "Unexpected 'verdict' key in %s event", eventType)
				}
			}
		})
	})

	t.Run("repo filter only sends matching events", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, _, _ := newTestServer(t)
			// Filter for repo1 only
			cancel, w, done := startStreamHandler(t, server, "/api/stream/events?repo="+url.QueryEscape("/test/repo1"))

			// Broadcast events for different repos
			server.broadcaster.Broadcast(Event{
				Type:     "review.completed",
				JobID:    10,
				Repo:     "/test/repo1",
				RepoName: "repo1",
				SHA:      "aaa",
			})
			server.broadcaster.Broadcast(Event{
				Type:     "review.completed",
				JobID:    11,
				Repo:     "/test/repo2", // Should be filtered out
				RepoName: "repo2",
				SHA:      "bbb",
			})
			server.broadcaster.Broadcast(Event{
				Type:     "review.completed",
				JobID:    12,
				Repo:     "/test/repo1",
				RepoName: "repo1",
				SHA:      "ccc",
			})

			// Wait for events to be written (expect 2 for repo1, repo2 event is filtered)
			require.True(t, waitForEvents(w, 2), "Timed out waiting for events")

			// Cancel and wait
			cancel()
			<-done

			// Parse JSONL output
			body := w.bodyString()
			scanner := bufio.NewScanner(bytes.NewBufferString(body))
			var events []Event
			for scanner.Scan() {
				line := scanner.Text()
				if line == "" {
					continue
				}
				var ev Event
				require.NoError(t, json.Unmarshal([]byte(line), &ev))
				events = append(events, ev)
			}

			// Should only have 2 events (repo1), not the repo2 event
			require.Len(t, events, 2, "Expected 2 events (filtered), got %d", len(events))

			for _, ev := range events {
				assert.Equal(t, "/test/repo1", ev.Repo)
			}
		})
	})

	t.Run("special characters in repo filter are handled", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			server, _, _ := newTestServer(t)
			repoPath := "/test/my repo with spaces"
			cancel, w, done := startStreamHandler(t, server, "/api/stream/events?repo="+url.QueryEscape(repoPath))

			// Broadcast event for the repo with spaces
			server.broadcaster.Broadcast(Event{
				Type:     "review.completed",
				JobID:    20,
				Repo:     repoPath,
				RepoName: "my repo with spaces",
				SHA:      "xyz",
			})
			// Broadcast event for different repo (should be filtered)
			server.broadcaster.Broadcast(Event{
				Type:     "review.completed",
				JobID:    21,
				Repo:     "/test/other",
				RepoName: "other",
				SHA:      "zzz",
			})

			// Wait for the event that passes filter
			require.True(t, waitForEvents(w, 1), "Timed out waiting for events")
			cancel()
			<-done

			// Parse output
			body := w.bodyString()
			scanner := bufio.NewScanner(bytes.NewBufferString(body))
			var events []Event
			for scanner.Scan() {
				line := scanner.Text()
				if line == "" {
					continue
				}
				var ev Event
				require.NoError(t, json.Unmarshal([]byte(line), &ev))
				events = append(events, ev)
			}

			require.Len(t, events, 1, "Expected 1 event for repo with spaces, got %d", len(events))
			assert.Equal(t, repoPath, events[0].Repo)
		})
	})
}

func TestServerShutdownCancelsActiveEventStream(t *testing.T) {
	testenv.SetDataDir(t)
	db, _ := testutil.OpenTestDBWithDir(t)
	cfg := config.DefaultConfig()
	cfg.ServerAddr = "127.0.0.1:0"
	cfg.MaxWorkers = 0
	server := NewServer(db, cfg, "")
	errCh, runtime := startServerAndWaitForRuntime(t, server)
	t.Cleanup(func() { _ = server.httpServer.Close() })

	initialSubscribers := server.broadcaster.SubscriberCount()
	streamRequest, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+runtime.Address+"/api/stream/events", nil)
	require.NoError(t, err)
	response, err := http.DefaultClient.Do(streamRequest)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	require.Equal(t, http.StatusOK, response.StatusCode)
	assert.Greater(t, server.broadcaster.SubscriberCount(), initialSubscribers)

	stopped := make(chan error, 1)
	go func() { stopped <- server.Stop() }()
	// Wall-clock wait: real daemon listener shutdown with an open stream.
	require.Eventually(t, func() bool { return len(stopped) == 1 }, time.Second, 10*time.Millisecond)
	require.NoError(t, <-stopped)
	assert.NoError(t, <-errCh)
}
