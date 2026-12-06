package daemon

import (
	"context"
	"encoding/json"

	"go.kenn.io/roborev/internal/storage"
)

// readKataPromptContext reads the daemon-owned publication view and binds it
// to the selected review document before exposing it to prompt construction.
func (s *Server) readKataPromptContext(ctx context.Context, review *storage.Review) (any, error) {
	if review == nil || review.Job == nil {
		return nil, nil
	}
	out, err := s.humaKataPublication(ctx, &KataPublicationInput{JobID: review.Job.ID})
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(out.Body)
	if err != nil {
		return nil, err
	}
	var body map[string]any
	if err := json.Unmarshal(raw, &body); err != nil {
		return nil, err
	}
	body["source_document"] = review.StructuredOutput
	return body, nil
}
