package main

import (
	"context"
	"errors"
	"sync"

	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

var errKataReviewChanged = errors.New("kata discussion belongs to a different review")

// newKataPromptCache reads Kata discussions through the daemon for one
// command or refine iteration. It checks once that the daemon's Kata
// integration is enabled, so users without Kata see nothing.
func newKataPromptCache() *prompt.KataContextCache {
	api := getDaemonEndpoint().APIClient(0)
	var once sync.Once
	var enabled bool
	var statusErr error
	return prompt.NewKataContextCache(func(ctx context.Context, review *storage.Review) (any, error) {
		once.Do(func() {
			status, err := api.KataStatus(ctx, &generated.KataStatusRequestOptions{Query: &generated.KataStatusQuery{ConnectionOnly: new(true)}})
			switch {
			case isKataStatusNotFound(err):
			case err != nil:
				statusErr = err
			default:
				enabled = status.Enabled
			}
		})
		if statusErr != nil || !enabled {
			return nil, statusErr
		}
		query := &generated.KataPublicationQuery{JobID: &review.JobID, ReviewUUID: review.UUID}
		result, err := api.KataPublication(ctx, &generated.KataPublicationRequestOptions{Query: query})
		if err != nil {
			return nil, err
		}
		if result.ReviewUUID != review.UUID.String() { //nolint:forbidigo // Daemon JSON response text boundary.
			return nil, errKataReviewChanged
		}
		if result.State == "missing" {
			return nil, nil
		}
		return result, nil
	})
}
