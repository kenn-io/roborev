package daemon

import (
	"context"
	"database/sql"
	"errors"
	"log"

	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/cistore"
)

// cascadeCancelPanelMembers cancels every member of a synthesis parent's run.
// It delegates to the shared CascadePanelMembers helper so the member-cancel
// loop is single-sourced between the HTTP cancel path and the CI poller.
func (s *Server) cascadeCancelPanelMembers(
	ctx context.Context, job *storage.ReviewJob, callerBroadcastsEvent bool,
) []storage.ReviewJob {
	canceled, err := cipoll.CascadePanelMembers(ctx, s.db, func(id int64) {
		s.workerPool.CancelJobForCaller(id, callerBroadcastsEvent)
	}, job)
	if err != nil {
		log.Printf("cancel cascade: %v", err)
	}
	return canceled
}

// retireCIPanelForCanceledSynthesis makes a directly canceled CI synthesis
// parent non-postable without marking it posted. Non-CI panel runs have no
// ci_pr_panels mapping and are ignored. This covers queued/API cancellations
// that do not produce a worker review.canceled event.
func (s *Server) retireCIPanelForCanceledSynthesis(job *storage.ReviewJob) {
	if job == nil || job.PanelRole != storage.PanelRoleSynthesis || job.PanelRunUUID == nil {
		return
	}
	panel, err := cistore.GetCIPanelBySynthesisJobID(s.db, job.ID)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	if err != nil {
		log.Printf("cancel cascade: lookup CI panel for synthesis %d: %v", job.ID, err)
		return
	}
	if err := cistore.RetirePanelAndDeleteAttempt(s.db, panel.ID, cistore.PanelRetireReasonCanceled); err != nil {
		log.Printf("cancel cascade: retire CI panel %d: %v", panel.ID, err)
	}
}

// releaseSynthesisIfCanceledMember releases the run's synthesis when a member
// was canceled directly over HTTP. It is a no-op unless job is a panel member.
// The worker releases the synthesis on a member's terminal transition, but an
// HTTP cancel bypasses the worker, so a directly canceled member would leave the
// synthesis blocked until the safety sweep. MaybeReleasePanelSynthesis is
// idempotent and only releases once every member is terminal.
func (s *Server) releaseSynthesisIfCanceledMember(job *storage.ReviewJob) {
	if job == nil || job.PanelRole != storage.PanelRoleMember || job.PanelRunUUID == nil {
		return
	}
	if err := s.db.MaybeReleasePanelSynthesis(*job.PanelRunUUID); err != nil {
		log.Printf("cancel cascade: release synthesis for %s: %v", job.PanelRunUUID, err)
	}
}
