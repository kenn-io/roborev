package daemon

import (
	"context"
	"uuid"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/daemon/cipoll"
	"go.kenn.io/roborev/internal/git"
	"go.kenn.io/roborev/internal/storage"
)

type PanelCommentInput struct {
	PanelRun uuid.UUID `query:"panel_run" required:"true" doc:"Panel to render after its synthesis finishes"`
}

type PanelCommentOutput struct {
	Body struct {
		Comment string `json:"comment" doc:"Pull request comment in Markdown"`
	}
}

func (s *Server) humaPanelComment(_ context.Context, input *PanelCommentInput) (*PanelCommentOutput, error) {
	synthesis, err := s.db.GetSynthesisJob(input.PanelRun)
	if err != nil {
		return nil, huma.Error500InternalServerError("read panel synthesis", err)
	}
	if synthesis == nil {
		return nil, huma.Error404NotFound("panel not found")
	}
	if synthesis.Status != storage.JobStatusDone && synthesis.Status != storage.JobStatusFailed {
		return nil, huma.Error409Conflict("the panel's synthesis has not finished")
	}
	head := synthesis.GitRef
	if _, end, ok := git.ParseRange(head); ok {
		head = end
	}
	output := &PanelCommentOutput{}
	output.Body.Comment, err = cipoll.PanelComment(s.db, input.PanelRun, head)
	if err != nil {
		return nil, huma.Error500InternalServerError("render panel comment", err)
	}
	return output, nil
}
