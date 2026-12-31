package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/storage"
)

type JobInvocationsInput struct {
	JobID int64 `query:"job_id" minimum:"1" required:"true" doc:"Local review job ID"`
}

type JobInvocationsOutput struct {
	Body struct {
		Invocations []storage.ReviewInvocation `json:"invocations"`
	}
}

func (s *Server) humaJobInvocations(ctx context.Context, input *JobInvocationsInput) (*JobInvocationsOutput, error) {
	if _, err := s.db.GetJobByIDContext(ctx, input.JobID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound("job not found")
		}
		return nil, huma.Error500InternalServerError("read job", err)
	}
	reports, err := s.db.ListReviewInvocations(ctx, input.JobID)
	if err != nil {
		return nil, huma.Error500InternalServerError("read review invocations", err)
	}
	output := &JobInvocationsOutput{}
	output.Body.Invocations = reports
	return output, nil
}
