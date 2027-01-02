package daemon

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage/pgsync"
)

const recoveryHoldConflictMessage = "sync recovery hold is active; run 'roborev sync recover' or 'roborev sync recover --clear-hold'"

// recoveryHoldGate is the single HTTP guard that refuses non-allowlisted
// mutating requests while backup recovery holds the database and tracks
// in-flight mutating HTTP requests so taking the hold can drain them.
type recoveryHoldGate struct {
	mu       sync.Mutex
	held     bool
	inFlight int
	idleCh   chan struct{}
	dbHeld   func() bool
}

func newRecoveryHoldGate(dbHeld func() bool) *recoveryHoldGate {
	initial := false
	if dbHeld != nil {
		initial = dbHeld()
	}
	return &recoveryHoldGate{
		held:   initial,
		dbHeld: dbHeld,
	}
}

func (g *recoveryHoldGate) isHeld() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	held := g.held
	g.mu.Unlock()
	if held {
		return true
	}
	return g.dbHeld != nil && g.dbHeld()
}

func (g *recoveryHoldGate) setHeld(held bool) {
	if g == nil {
		return
	}
	g.mu.Lock()
	g.held = held
	g.mu.Unlock()
}

// waitInFlight waits until all mutating HTTP requests admitted before setHeld(true)
// have completed, or until ctx is canceled.
func (g *recoveryHoldGate) waitInFlight(ctx context.Context) error {
	if g == nil {
		return nil
	}
	for {
		g.mu.Lock()
		if g.inFlight == 0 {
			g.mu.Unlock()
			return nil
		}
		if g.idleCh == nil {
			g.idleCh = make(chan struct{})
		}
		ch := g.idleCh
		g.mu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (g *recoveryHoldGate) wrap(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isRecoveryHoldAllowedRequest(r) {
			next.ServeHTTP(w, r)
			return
		}
		if g.dbHeld != nil && g.dbHeld() {
			writeRecoveryHoldConflict(w)
			return
		}
		g.mu.Lock()
		if g.held {
			g.mu.Unlock()
			writeRecoveryHoldConflict(w)
			return
		}
		g.inFlight++
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			g.inFlight--
			if g.inFlight == 0 && g.idleCh != nil {
				close(g.idleCh)
				g.idleCh = nil
			}
			g.mu.Unlock()
		}()
		next.ServeHTTP(w, r)
	})
}

func isRecoveryHoldAllowedRequest(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	switch r.URL.Path {
	case "/api/sync/recover/prepare",
		"/api/sync/recover",
		"/api/sync/recover/clear-hold",
		"/api/shutdown",
		"/api/shutdown/interrupt",
		"/api/jobs/batch",
		"/api/maintenance/legacy/export":
		return true
	}
	return false
}

func writeRecoveryHoldConflict(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusConflict)
	_ = json.MarshalWrite(w, daemonapi.ErrorResponse{Error: recoveryHoldConflictMessage}, responseJSONOptions)
}

func (s *Server) isSyncRecoveryHeld() bool {
	if s.recoveryHoldGate != nil {
		return s.recoveryHoldGate.isHeld()
	}
	if s.db == nil {
		return false
	}
	held, err := s.db.IsSyncRecoveryHold()
	return err == nil && held
}

func (s *Server) dbSyncRecoveryHeld() bool {
	if s.db == nil {
		return false
	}
	held, err := s.db.IsSyncRecoveryHold()
	return err == nil && held
}

// resetStartupStaleJobs resets running jobs left over from before this daemon
// started when startup skipped ResetStaleJobs due to sync_recovery_hold.
// Callers must run this while sync_recovery_hold is still active so no worker
// of this daemon has claimed a job yet.
func (s *Server) resetStartupStaleJobs() {
	if !s.startupStaleJobsPending.CompareAndSwap(true, false) {
		return
	}
	if err := s.db.ResetStaleJobs(); err != nil {
		log.Printf("Warning: failed to reset stale jobs before releasing sync recovery hold: %v", err)
	}
}

func (s *Server) humaSyncRecoverPrepare(
	ctx context.Context, _ *struct{},
) (*daemonapi.SyncRecoverPrepareOutput, error) {
	if s.syncWorker == nil {
		return nil, huma.Error503ServiceUnavailable("PostgreSQL sync is not enabled on daemon")
	}
	if err := s.recoveryOpMu.Acquire(ctx, 1); err != nil {
		return nil, huma.Error503ServiceUnavailable("sync recovery preparation canceled", err)
	}
	defer s.recoveryOpMu.Release(1)

	alreadyHeld, err := s.db.IsSyncRecoveryHold()
	if err != nil {
		return nil, huma.Error500InternalServerError("check sync recovery hold", err)
	}

	// Take the hold first: block new mutating HTTP requests immediately, then
	// persist sync_recovery_hold in SQLite so workers, sync, CI polling, and
	// background sweeps stop across restarts too.
	s.recoveryHoldGate.setHeld(true)
	if !alreadyHeld {
		if err := s.db.SetSyncRecoveryHold(ctx, true); err != nil {
			s.recoveryHoldGate.setHeld(false)
			return nil, huma.Error500InternalServerError("persist sync recovery hold", err)
		}
	}

	// Wait for in-flight HTTP writes, job claims/runs, CI polls, and uploads.
	if err := s.recoveryHoldGate.waitInFlight(ctx); err != nil {
		return nil, huma.Error503ServiceUnavailable("wait for in-flight requests to finish (recovery hold remains active)", err)
	}
	if s.workerPool != nil {
		if err := s.workerPool.WaitIdle(ctx); err != nil {
			return nil, huma.Error503ServiceUnavailable("wait for worker pool to become idle (recovery hold remains active)", err)
		}
	}
	if s.ciPoller != nil {
		if err := s.ciPoller.WaitIdle(ctx); err != nil {
			return nil, huma.Error503ServiceUnavailable("wait for CI poller to become idle (recovery hold remains active)", err)
		}
	}

	preview, err := s.syncWorker.PrepareRecovery(ctx)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("prepare sync recovery (recovery hold remains active): %v", err))
	}

	return &daemonapi.SyncRecoverPrepareOutput{
		Body: recoveryPreviewToAPI(alreadyHeld, preview),
	}, nil
}

func recoveryPreviewToAPI(alreadyHeld bool, preview *pgsync.RecoveryPreview) daemonapi.SyncRecoverPrepareResponse {
	conflicts := make([]daemonapi.SyncRecoveryConflict, 0, len(preview.Conflicts))
	for _, c := range preview.Conflicts {
		item := daemonapi.SyncRecoveryConflict{
			Kind:         string(c.Kind),
			JobID:        c.JobID,
			JobUUID:      c.JobUUID.String(), //nolint:forbidigo // HTTP JSON wire field
			RepoName:     c.RepoName,
			GitRef:       c.GitRef,
			LocalClosed:  c.LocalClosed,
			ServerClosed: c.ServerClosed,
			LocalStatus:  c.LocalStatus,
			ServerStatus: c.ServerStatus,
		}
		if c.ReviewUUID != nil {
			item.ReviewUUID = c.ReviewUUID.String() //nolint:forbidigo // HTTP JSON wire field
		}
		if c.LocalEnqueuedAt != nil {
			item.LocalEnqueuedAt = c.LocalEnqueuedAt.UTC().Format(time.RFC3339Nano)
		}
		if c.ServerEnqueuedAt != nil {
			item.ServerEnqueuedAt = c.ServerEnqueuedAt.UTC().Format(time.RFC3339Nano)
		}
		conflicts = append(conflicts, item)
	}
	return daemonapi.SyncRecoverPrepareResponse{
		AlreadyHeld:      alreadyHeld,
		TargetDatabaseID: preview.TargetDatabaseID.String(), //nolint:forbidigo // HTTP JSON wire field
		PreviewDigest:    preview.PreviewDigest,
		Conflicts:        conflicts,
	}
}

func writeSyncRecoverError(hctx huma.Context, err error) {
	if staleErr, ok := errors.AsType[*pgsync.RecoveryPreviewStaleError](err); ok {
		payload := map[string]any{
			"error": "recovery preview is stale (database or server/local conflicts changed); review the updated preview and re-run 'roborev sync recover'",
		}
		if staleErr.Preview != nil {
			payload["preview"] = recoveryPreviewToAPI(true, staleErr.Preview)
		}
		writeHumaJSON(hctx, http.StatusConflict, payload)
		return
	}
	status := http.StatusInternalServerError
	msg := err.Error()
	if errors.Is(err, pgsync.ErrRecoveryPreviewStale) {
		status = http.StatusConflict
		msg = "recovery preview is stale (database or server/local conflicts changed); re-run 'roborev sync recover'"
	} else if errors.Is(err, pgsync.ErrRecoveryHoldNotActive) {
		status = http.StatusConflict
		msg = "sync recovery hold is not active; run prepare first"
	}
	writeHumaJSON(hctx, status, daemonapi.ErrorResponse{Error: msg})
}

func (s *Server) humaSyncRecover(
	ctx context.Context, input *daemonapi.SyncRecoverInput,
) (*huma.StreamResponse, error) {
	return &huma.StreamResponse{Body: func(hctx huma.Context) {
		if s.syncWorker == nil {
			writeHumaJSON(hctx, http.StatusServiceUnavailable, daemonapi.ErrorResponse{
				Error: "PostgreSQL sync is not enabled on daemon",
			})
			return
		}
		targetDBID, err := uuid.Parse(input.Body.TargetDatabaseID) //nolint:forbidigo // HTTP JSON wire field
		if err != nil || targetDBID == uuid.Nil() {
			writeHumaJSON(hctx, http.StatusBadRequest, daemonapi.ErrorResponse{
				Error: "invalid target_database_id; run prepare first",
			})
			return
		}
		if input.Body.PreviewDigest == "" {
			writeHumaJSON(hctx, http.StatusBadRequest, daemonapi.ErrorResponse{
				Error: "preview_digest is required; run prepare first",
			})
			return
		}
		if err := s.recoveryOpMu.Acquire(ctx, 1); err != nil {
			writeHumaJSON(hctx, http.StatusServiceUnavailable, daemonapi.ErrorResponse{
				Error: "sync recovery canceled while waiting for another recovery operation",
			})
			return
		}
		defer s.recoveryOpMu.Release(1)

		// Ensure the hold is active and in-flight HTTP writes / workers / CI are idle.
		if held, err := s.db.IsSyncRecoveryHold(); err != nil {
			writeHumaJSON(hctx, http.StatusInternalServerError, daemonapi.ErrorResponse{
				Error: fmt.Sprintf("check sync recovery hold: %v", err),
			})
			return
		} else if !held {
			writeHumaJSON(hctx, http.StatusConflict, daemonapi.ErrorResponse{
				Error: "sync recovery hold is not active; run prepare first",
			})
			return
		}
		s.recoveryHoldGate.setHeld(true)
		if err := s.recoveryHoldGate.waitInFlight(ctx); err != nil {
			writeHumaJSON(hctx, http.StatusServiceUnavailable, daemonapi.ErrorResponse{
				Error: fmt.Sprintf("wait for in-flight requests to finish: %v", err),
			})
			return
		}
		if s.workerPool != nil {
			if err := s.workerPool.WaitIdle(ctx); err != nil {
				writeHumaJSON(hctx, http.StatusServiceUnavailable, daemonapi.ErrorResponse{
					Error: fmt.Sprintf("wait for worker pool to become idle: %v", err),
				})
				return
			}
		}
		if s.ciPoller != nil {
			if err := s.ciPoller.WaitIdle(ctx); err != nil {
				writeHumaJSON(hctx, http.StatusServiceUnavailable, daemonapi.ErrorResponse{
					Error: fmt.Sprintf("wait for CI poller to become idle: %v", err),
				})
				return
			}
		}

		releaseAfterSuccess := func() {
			s.recoveryHoldGate.setHeld(false)
			if s.workerPool != nil {
				s.workerPool.Wake()
			}
		}

		if input.Stream == "1" {
			writer := hctx.BodyWriter()
			flusher, ok := writer.(http.Flusher)
			if !ok {
				writeHumaJSON(hctx, http.StatusInternalServerError, daemonapi.ErrorResponse{
					Error: "Streaming not supported",
				})
				return
			}

			streamStarted := false
			opts := pgsync.RecoverOptions{
				TargetDatabaseID: targetDBID,
				PreviewDigest:    input.Body.PreviewDigest,
				BeforeClearHold:  s.resetStartupStaleJobs,
				OnVerified: func() {
					hctx.SetHeader("Content-Type", "application/x-ndjson")
					hctx.SetHeader("X-Content-Type-Options", "nosniff")
					hctx.SetStatus(http.StatusOK)
					flusher.Flush()
					streamStarted = true
				},
			}
			stats, err := s.syncWorker.RecoverNowWithOptions(ctx, opts,
				func(p pgsync.SyncProgress) bool {
					if !writeHumaNDJSON(writer, map[string]any{
						"type":        "progress",
						"phase":       p.Phase,
						"batch":       p.BatchNum,
						"batch_jobs":  p.BatchJobs,
						"batch_revs":  p.BatchRevs,
						"batch_resps": p.BatchResps,
						"total_jobs":  p.TotalJobs,
						"total_revs":  p.TotalRevs,
						"total_resps": p.TotalResps,
					}) {
						return false
					}
					flusher.Flush()
					return true
				})
			if err != nil {
				if !streamStarted {
					writeSyncRecoverError(hctx, err)
					return
				}
				writeHumaNDJSON(writer, map[string]any{
					"type":  "error",
					"error": err.Error(),
				})
				flusher.Flush()
				return
			}
			releaseAfterSuccess()
			writeHumaNDJSON(writer, syncCompletePayload(stats, true))
			flusher.Flush()
			return
		}

		stats, err := s.syncWorker.RecoverNowWithOptions(ctx, pgsync.RecoverOptions{
			TargetDatabaseID: targetDBID,
			PreviewDigest:    input.Body.PreviewDigest,
			BeforeClearHold:  s.resetStartupStaleJobs,
		}, nil)
		if err != nil {
			writeSyncRecoverError(hctx, err)
			return
		}
		releaseAfterSuccess()
		writeHumaJSON(hctx, http.StatusOK, syncCompletePayload(stats, false))
	}}, nil
}

func (s *Server) humaSyncRecoverClearHold(
	ctx context.Context, _ *struct{},
) (*daemonapi.SyncRecoverClearHoldOutput, error) {
	if err := s.recoveryOpMu.Acquire(ctx, 1); err != nil {
		return nil, huma.Error503ServiceUnavailable("clear recovery hold canceled", err)
	}
	defer s.recoveryOpMu.Release(1)

	wasHeldDB, err := s.db.IsSyncRecoveryHold()
	if err != nil {
		return nil, huma.Error500InternalServerError("check sync recovery hold", err)
	}
	wasHeldGate := s.recoveryHoldGate.isHeld()
	if !wasHeldDB && !wasHeldGate {
		return &daemonapi.SyncRecoverClearHoldOutput{
			Body: daemonapi.SyncRecoverClearHoldResponse{
				Cleared: false,
			},
		}, nil
	}

	s.resetStartupStaleJobs()
	if err := s.db.SetSyncRecoveryHold(ctx, false); err != nil {
		return nil, huma.Error500InternalServerError("clear sync recovery hold", err)
	}
	s.recoveryHoldGate.setHeld(false)
	if s.workerPool != nil {
		s.workerPool.Wake()
	}

	return &daemonapi.SyncRecoverClearHoldOutput{
		Body: daemonapi.SyncRecoverClearHoldResponse{
			Cleared: true,
		},
	}, nil
}
