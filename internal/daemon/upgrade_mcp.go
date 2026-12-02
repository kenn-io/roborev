package daemon

import (
	"context"
	"uuid"

	"go.kenn.io/roborev/internal/mcpserver"
	"go.kenn.io/roborev/internal/storage"
)

type upgradeMCPBackend struct{ mcpBackend }

func upgradeUnavailable() error {
	return mcpserver.NewError(mcpserver.ErrorCodeUnavailable, "Database upgrade in progress. Try again shortly.")
}

func (b upgradeMCPBackend) Status(ctx context.Context) (*storage.DaemonStatus, error) {
	out, err := b.server.humaUpgradeStatus(ctx, &GetStatusInput{})
	if err != nil {
		return nil, mcpError(err)
	}
	return &out.Body, nil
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
