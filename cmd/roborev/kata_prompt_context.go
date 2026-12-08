package main

import (
	"context"
	"errors"
	"net/http"
	"sync"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/prompt"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/client/generated"
)

var errKataReviewChanged = errors.New("kata discussion belongs to a different review")

// newKataPromptCache reads Kata discussions through the daemon for one
// command or refine iteration. A daemon whose Kata connection is off, or that
// predates the publication route, has no discussion to show, so users without
// Kata see nothing; later reviews in the invocation skip the read.
func newKataPromptCache() *prompt.KataContextCache {
	api := getDaemonEndpoint().APIClient(0)
	var mu sync.Mutex
	var noKata bool
	return prompt.NewKataContextCache(func(ctx context.Context, review *storage.Review) (any, error) {
		mu.Lock()
		defer mu.Unlock()
		if noKata {
			return nil, nil
		}
		query := &generated.KataPublicationQuery{JobID: &review.JobID, ReviewUUID: review.UUID}
		result, err := api.KataPublication(ctx, &generated.KataPublicationRequestOptions{Query: query})
		if err != nil {
			if kataNotAvailable(err) {
				noKata = true
				return nil, nil
			}
			return nil, err
		}
		if result.ReviewUUID != review.UUID.String() { //nolint:forbidigo // Daemon JSON response text boundary.
			return nil, errKataReviewChanged
		}
		// A missing publication passes through, so a failure the daemon
		// reports in its message still reads as unavailable.
		return result, nil
	})
}

// kataNotAvailable reports a daemon with its Kata connection disabled, or one
// without the publication route, which answers with a plain 404.
func kataNotAvailable(err error) bool {
	if decode, ok := errors.AsType[*runtime.ResponseDecodeError](err); ok && decode.StatusCode == http.StatusNotFound {
		return true
	}
	problem, ok := errors.AsType[generated.ErrorModel](err)
	return ok && problem.Status != nil && *problem.Status == int64(http.StatusConflict) &&
		problem.Detail != nil && *problem.Detail == daemon.KataConnectionDisabledDetail
}
