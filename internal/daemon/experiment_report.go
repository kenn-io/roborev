package daemon

import (
	"context"
	"database/sql"
	"errors"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/storage"
)

// GetExperimentReportInput selects assignment cohorts, not historical results.
// Parse the strings ourselves so invalid options consistently return HTTP 400.
type GetExperimentReportInput struct {
	ID          string `path:"id" doc:"Immutable enrolled experiment ID"`
	Since       string `query:"since" doc:"Inclusive assignment-time lower bound (RFC3339); default all time"`
	Until       string `query:"until" doc:"Exclusive assignment-time upper bound (RFC3339); default all time"`
	MinSubjects string `query:"min_subjects" doc:"Positive minimum contributing subjects per arm; default 4"`
	options     storage.ExperimentReportOptions
}

// Resolve also distinguishes omitted parameters from explicitly empty values.
func (input *GetExperimentReportInput) Resolve(ctx huma.Context) []error {
	u := ctx.URL()
	query := u.Query()
	param := func(name string) *string {
		if !query.Has(name) {
			return nil
		}
		return new(query.Get(name))
	}
	opts, err := storage.ParseExperimentReportOptions(param("since"), param("until"), param("min_subjects"))
	if err != nil {
		return []error{huma.Error400BadRequest(err.Error())}
	}
	input.options = opts
	return nil
}

type GetExperimentReportOutput struct {
	Body *storage.ExperimentReport
}

func (s *Server) humaGetExperimentReport(ctx context.Context, input *GetExperimentReportInput) (*GetExperimentReportOutput, error) {
	report, err := s.db.GetExperimentReport(ctx, input.ID, input.options)
	switch {
	case errors.Is(err, storage.ErrInvalidExperimentReportOptions):
		return nil, huma.Error400BadRequest(storage.ErrExperimentBounds.Error())
	case errors.Is(err, sql.ErrNoRows):
		return nil, huma.Error404NotFound("experiment not found")
	case err != nil:
		return nil, huma.Error500InternalServerError("get experiment report")
	default:
		return &GetExperimentReportOutput{Body: report}, nil
	}
}
