package daemon

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/kata"
)

// KataResponseRequest freezes the selected destination and comment for a reply.
type KataResponseRequest struct {
	Project        string  `json:"project"`
	DestinationID  string  `json:"destination_id"`
	IssueUID       string  `json:"issue_uid"`
	TargetUID      string  `json:"target_uid"`
	Kind           string  `json:"kind"`
	Body           string  `json:"body"`
	IdempotencyKey string  `json:"idempotency_key"`
	Teammate       string  `json:"teammate"`
	Reason         *string `json:"reason,omitempty"`
}

type KataResponseInput struct{ Body KataResponseRequest }

type KataReplyReceipt struct {
	UID      string     `json:"uid"`
	Author   string     `json:"author"`
	Teammate string     `json:"teammate"`
	Changed  bool       `json:"changed"`
	Body     string     `json:"body"`
	EditedAt *time.Time `json:"edited_at,omitempty"`
}

type KataResponseOutput struct{ Body KataReplyReceipt }

func (s *Server) humaKataResponse(ctx context.Context, in *KataResponseInput) (*KataResponseOutput, error) {
	req := in.Body
	if req.Project == "" || req.DestinationID == "" || req.IssueUID == "" || req.TargetUID == "" {
		return nil, huma.Error400BadRequest("missing destination or target")
	}
	if err := kata.ValidateReplyKey(req.IdempotencyKey); err != nil {
		return nil, kataProxyError(err)
	}
	cfg := s.configWatcher.Config().Integrations.Kata
	if req.Teammate != cfg.ResolvedTeammate() {
		return nil, huma.Error409Conflict("Kata teammate changed; inspect the thread before retrying")
	}
	encodedBody, err := kata.EncodeRefuteReason(req.Kind, req.Body, req.Reason)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	client, err := kataProxyClientFor(cfg, nil)
	if err != nil {
		return nil, err
	}
	project, err := client.ResolvePublicationProject(ctx, req.Project)
	if err != nil {
		return nil, kataProxyError(err)
	}
	if project.Name != req.Project || kataDestinationID(client.PublicationEndpoint(), project.UID) != req.DestinationID {
		return nil, huma.Error409Conflict("Kata destination changed")
	}
	issue, err := client.ShowPublicationIssue(ctx, project, req.IssueUID)
	if err != nil {
		return nil, kataProxyError(err)
	}
	target, err := kata.ResolvePublicationTarget(project, issue, req.TargetUID)
	if err != nil {
		if errors.Is(err, kata.ErrConflict) {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, kataProxyError(err)
	}
	if !strings.EqualFold(target, req.TargetUID) {
		return nil, huma.Error409Conflict("target UID changed")
	}
	// Compare the connection immediately before writing. The client retains the snapshot.
	if s.configWatcher.Config().Integrations.Kata != cfg {
		return nil, huma.Error409Conflict("Kata configuration changed; read the destination again")
	}
	writeCtx, cancel := context.WithTimeout(ctx, kata.DefaultRequestTimeout)
	defer cancel()
	receipt, err := client.Comment(writeCtx, project, req.IssueUID, target, req.Kind, encodedBody, req.IdempotencyKey, cfg.ResolvedTeammate())
	if err != nil {
		if errors.Is(err, kata.ErrConflict) {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, kataProxyError(err)
	}
	return &KataResponseOutput{Body: KataReplyReceipt{UID: receipt.Comment.UID, Author: receipt.Comment.Author, Teammate: *receipt.Comment.Teammate, Changed: receipt.Changed, Body: receipt.Comment.Body, EditedAt: receipt.Comment.EditedAt}}, nil
}
