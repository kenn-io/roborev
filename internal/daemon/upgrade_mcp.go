package daemon

import (
	"context"
	"go.kenn.io/roborev/internal/mcpserver"
	"go.kenn.io/roborev/internal/storage"
	"uuid"
)

type upgradeMCPBackend struct{ mcpBackend }

func upgradeUnavailable() error {
	return mcpserver.NewError(mcpserver.ErrorCodeUnavailable, "Database upgrade in progress. Try again shortly.")
}
func (upgradeMCPBackend) Status(context.Context) (*storage.DaemonStatus, error) {
	return nil, upgradeUnavailable()
}
func (upgradeMCPBackend) Search(context.Context, mcpserver.SearchQuery) (storage.SearchResponse, error) {
	return storage.SearchResponse{}, upgradeUnavailable()
}
func (upgradeMCPBackend) AddComment(context.Context, mcpserver.AddCommentInput) (*storage.Response, error) {
	return nil, upgradeUnavailable()
}
func (upgradeMCPBackend) CloseReview(context.Context, int64) error { return upgradeUnavailable() }
func (upgradeMCPBackend) Snooze(context.Context, mcpserver.SnoozeInput) (mcpserver.SnoozeOutput, error) {
	return mcpserver.SnoozeOutput{}, upgradeUnavailable()
}
func (upgradeMCPBackend) CompleteFix(context.Context, uuid.UUID) error { return upgradeUnavailable() }
