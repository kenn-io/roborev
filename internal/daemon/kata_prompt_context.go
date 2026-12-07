package daemon

import (
	"context"

	"go.kenn.io/roborev/internal/storage"
)

// readKataPromptContext reads the publication view bound to the selected
// review's identity, so a replaced review never borrows another discussion.
func (s *Server) readKataPromptContext(ctx context.Context, review *storage.Review) (any, error) {
	out, err := s.humaKataPublication(ctx, &KataPublicationInput{JobID: review.JobID, ReviewUUID: *review.UUID})
	if err != nil {
		return nil, err
	}
	return out.Body, nil
}
