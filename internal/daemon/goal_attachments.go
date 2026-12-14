package daemon

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	gitrepo "go.kenn.io/kit/git/repo"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/goalreview"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/storage"
)

type GoalAttachmentsRequest struct {
	RepoPath      string `json:"repo_path"`
	Issue         string `json:"issue"`
	Spec          string `json:"spec"`
	Plan          string `json:"plan,omitempty"`
	ConfirmDigest string `json:"confirm_digest,omitempty"`
	Agent         string `json:"agent,omitempty"`
	Model         string `json:"model,omitempty"`
	Provider      string `json:"provider,omitempty"`
	Reasoning     string `json:"reasoning,omitempty"`
}
type GoalAttachmentPreview struct {
	Kind       string          `json:"kind"`
	Attachment kata.Attachment `json:"attachment"`
}
type GoalAttachmentsPreview struct {
	SnapshotID  string                  `json:"snapshot_id"`
	Project     string                  `json:"project"`
	Issue       string                  `json:"issue"`
	Artifacts   []GoalAttachmentPreview `json:"artifacts"`
	OpenIssues  int                     `json:"open_issues"`
	Agent       string                  `json:"agent"`
	Model       string                  `json:"model"`
	Provider    string                  `json:"provider"`
	Reasoning   string                  `json:"reasoning"`
	BackupAgent string                  `json:"backup_agent"`
	BackupModel string                  `json:"backup_model"`
	SnapshotDir string                  `json:"snapshot_dir"`
	Sync        bool                    `json:"sync"`
}
type GoalAttachmentsResponse struct {
	Digest  string                 `json:"digest"`
	Preview GoalAttachmentsPreview `json:"preview"`
	Job     *storage.ReviewJob     `json:"job,omitempty"`
}
type (
	GoalAttachmentsInput  struct{ Body GoalAttachmentsRequest }
	GoalAttachmentsOutput struct{ Body GoalAttachmentsResponse }
)

func (s *Server) humaGoalAttachments(ctx context.Context, input *GoalAttachmentsInput) (*GoalAttachmentsOutput, error) {
	if err := requireLocalKataCaller(ctx); err != nil {
		return nil, err
	}
	req := input.Body
	if strings.TrimSpace(req.RepoPath) == "" {
		return nil, huma.Error400BadRequest("repo_path is required")
	}
	root, err := gitrepo.Root(ctx, req.RepoPath)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	client, _, err := s.kataAPIClient(root)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	snapshot, err := goalreview.CaptureAttachments(ctx, client, req.Issue, req.Spec, req.Plan)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	enq := EnqueueRequest{RepoPath: root, Source: storage.JobSourceGoalEvidence, ReviewType: config.ReviewTypeGoal, Agent: req.Agent, Model: req.Model, Provider: req.Provider, Reasoning: req.Reasoning}
	settings, err := s.resolveGoalReviewSettings(root, enq, true)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	if req.Provider != "" && settings.Agent != "pi" {
		return nil, huma.Error400BadRequest("provider requires the resolved reviewer to be pi")
	}
	dir, err := config.ResolveSnapshotDir(root)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	dir, err = filepath.Rel(root, dir)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	p := GoalAttachmentsPreview{SnapshotID: snapshot.ID(), Project: snapshot.Project, OpenIssues: len(snapshot.Issues), Agent: settings.Agent, Model: settings.Model, Provider: settings.Provider, Reasoning: settings.Reasoning, BackupAgent: settings.BackupAgent, BackupModel: settings.BackupModel, SnapshotDir: dir, Sync: s.syncEnabledAtStart || s.configWatcher.Config().Sync.Enabled}
	for _, kind := range []string{"spec", "plan"} {
		for _, a := range snapshot.Artifacts {
			if a.Kind == kind {
				p.Artifacts = append(p.Artifacts, GoalAttachmentPreview{Kind: a.Kind, Attachment: a.Attachment})
				p.Issue = a.Attachment.Issue
			}
		}
	}
	bytes, err := json.Marshal(p)
	if err != nil {
		return nil, huma.Error400BadRequest(err.Error())
	}
	sum := sha256.Sum256(bytes)
	digest := hex.EncodeToString(sum[:])
	result := &GoalAttachmentsOutput{Body: GoalAttachmentsResponse{Digest: digest, Preview: p}}
	if req.ConfirmDigest != digest {
		return result, nil
	}
	output, err := s.enqueueGoalReviewResolved(ctx, enq, root, &snapshot, settings)
	if err != nil {
		return nil, err
	}
	if output.Status != 201 {
		return nil, fmt.Errorf("enqueue goal review: %v", output.Body)
	}
	created, ok := output.Body.(EnqueueCreatedResponse)
	if !ok {
		return nil, fmt.Errorf("unexpected enqueue response")
	}
	result.Body.Job = created.ReviewJob
	return result, nil
}
