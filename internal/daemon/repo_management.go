package daemon

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/joblog"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/listing"
)

type GetRepoInput struct {
	Identifier string `query:"identifier" required:"true" doc:"Repository path or display name"`
	ByPath     bool   `query:"by_path" doc:"Identifier was resolved to a filesystem path by the client"`
	// Hidden keeps the published schema and generated clients unchanged.
	OmitStats bool `query:"omit_stats" hidden:"true"`
}
type GetRepoOutput struct{ Body *listing.RepoStats }

type RenameRepoInput struct {
	Body struct {
		Identifier string `json:"identifier" minLength:"1"`
		ByPath     bool   `json:"by_path"`
		Name       string `json:"name" minLength:"1"`
	}
}
type RenameRepoOutput struct {
	Body struct {
		Repo *storage.Repo `json:"repo"`
	}
}

type MoveRepoInput struct {
	Body struct {
		RepoID   int64  `json:"repo_id" minimum:"1"`
		Path     string `json:"path" minLength:"1"`
		Identity string `json:"identity"`
	}
}

type DeleteRepoInput struct {
	Body struct {
		RepoID  int64 `json:"repo_id" minimum:"1"`
		Cascade bool  `json:"cascade"`
	}
}

type MergeReposInput struct {
	Body struct {
		SourceID int64 `json:"source_id" minimum:"1"`
		TargetID int64 `json:"target_id" minimum:"1"`
	}
}
type MergeReposOutput struct {
	Body struct {
		Moved int64 `json:"moved"`
	}
}

func (s *Server) registerRepoManagementAPI(api huma.API) {
	huma.Get(api, "/api/repos/detail", s.humaGetRepo, op("get-repo", "Get repository details and statistics", "repos"),
		func(o *huma.Operation) {
			o.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError}
		})
	huma.Post(api, "/api/repos/rename", s.humaRenameRepo, op("rename-repo", "Rename a repository's display name", "repos"),
		func(o *huma.Operation) {
			o.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError}
		})
	huma.Post(api, "/api/repos/move", s.humaMoveRepo, op("move-repo", "Update a repository's path and identity", "repos"),
		func(o *huma.Operation) {
			o.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError}
		})
	huma.Post(api, "/api/repos/delete", s.humaDeleteRepo, op("delete-repo", "Delete a repository and optionally its reviews", "repos"),
		func(o *huma.Operation) {
			o.Errors = []int{http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError}
		})
	huma.Post(api, "/api/repos/merge", s.humaMergeRepos, op("merge-repos", "Move reviews to another repository and delete the source", "repos"))
}

func (s *Server) humaGetRepo(_ context.Context, input *GetRepoInput) (*GetRepoOutput, error) {
	repo, err := s.findRepo(input)
	if err != nil {
		return nil, err
	}
	if input.OmitStats {
		return &GetRepoOutput{Body: &listing.RepoStats{Repo: repo}}, nil
	}
	stats, err := listing.GetRepoStats(s.db, repo.ID)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("get stats: %v", err))
	}
	return &GetRepoOutput{Body: stats}, nil
}

func (s *Server) findRepo(input *GetRepoInput) (*storage.Repo, error) {
	var repo *storage.Repo
	var err error
	if input.ByPath {
		repo, err = s.db.GetRepoByPath(input.Identifier)
	} else {
		repo, err = s.db.GetRepoByName(input.Identifier)
	}
	if err != nil {
		if _, ok := errors.AsType[*storage.AmbiguousRepoNameError](err); ok {
			return nil, huma.Error409Conflict(err.Error())
		}
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound(fmt.Sprintf("repository not found: %s", input.Identifier))
		}
		return nil, huma.Error500InternalServerError(fmt.Sprintf("find repository: %v", err))
	}
	return repo, nil
}

func (s *Server) humaRenameRepo(_ context.Context, input *RenameRepoInput) (*RenameRepoOutput, error) {
	var repo *storage.Repo
	var err error
	if input.Body.ByPath {
		var affected int64
		affected, err = s.db.RenameRepo(input.Body.Identifier, input.Body.Name)
		if err == nil && affected == 0 {
			err = sql.ErrNoRows
		}
		if err == nil {
			repo, err = s.db.GetRepoByPath(input.Body.Identifier)
		}
	} else {
		repo, err = s.db.RenameRepoByName(input.Body.Identifier, input.Body.Name)
	}
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, huma.Error404NotFound(fmt.Sprintf("no repository found matching %q", input.Body.Identifier))
		}
		if _, ok := errors.AsType[*storage.AmbiguousRepoNameError](err); ok {
			return nil, huma.Error409Conflict(err.Error())
		}
		return nil, huma.Error500InternalServerError(fmt.Sprintf("rename repo: %v", err))
	}
	output := &RenameRepoOutput{}
	output.Body.Repo = repo
	return output, nil
}

func (s *Server) humaMoveRepo(_ context.Context, input *MoveRepoInput) (*struct{}, error) {
	s.scheduledRepoMu.Lock()
	defer s.scheduledRepoMu.Unlock()
	s.settingsMu.Lock()
	defer s.settingsMu.Unlock()
	if _, err := s.db.GetRepoByID(input.Body.RepoID); err != nil {
		return nil, repoManagementError(err)
	}
	identity, source := config.ResolveRepoIdentitySource(input.Body.Path, nil)
	if identity != input.Body.Identity {
		source = ""
	}
	if err := s.db.MoveRepo(input.Body.RepoID, input.Body.Path, input.Body.Identity, source); err != nil {
		if errors.Is(err, storage.ErrRepoPathConflict) {
			return nil, huma.Error409Conflict(fmt.Sprintf("another repository is already at %s; consider 'roborev repo merge' to combine them", input.Body.Path))
		}
		return nil, huma.Error500InternalServerError(fmt.Sprintf("move repo: %v", err))
	}
	return &struct{}{}, nil
}

func (s *Server) humaDeleteRepo(ctx context.Context, input *DeleteRepoInput) (*struct{}, error) {
	s.scheduledRepoMu.Lock()
	defer s.scheduledRepoMu.Unlock()
	jobIDs, err := s.db.DeleteRepoWithJobIDs(ctx, input.Body.RepoID, input.Body.Cascade)
	if err != nil {
		if errors.Is(err, storage.ErrRepoHasJobs) {
			return nil, huma.Error409Conflict("cannot delete repository with existing jobs (use --cascade)")
		}
		return nil, repoManagementError(err)
	}
	if input.Body.Cascade {
		if s.workerPool != nil {
			for _, id := range jobIDs {
				s.workerPool.CancelJob(id)
			}
		}
		if err := joblog.RemoveJobLogs(jobIDs); err != nil {
			log.Printf("Warning: deleted repo %d, but failed to remove job logs: %v", input.Body.RepoID, err)
		}
	}
	return &struct{}{}, nil
}

func (s *Server) humaMergeRepos(_ context.Context, input *MergeReposInput) (*MergeReposOutput, error) {
	s.scheduledRepoMu.Lock()
	defer s.scheduledRepoMu.Unlock()
	if input.Body.SourceID == input.Body.TargetID {
		return nil, huma.Error400BadRequest("source and target are the same repository")
	}
	for _, id := range []int64{input.Body.SourceID, input.Body.TargetID} {
		if _, err := s.db.GetRepoByID(id); err != nil {
			return nil, repoManagementError(err)
		}
	}
	moved, err := s.db.MergeRepos(input.Body.SourceID, input.Body.TargetID)
	if err != nil {
		return nil, huma.Error500InternalServerError(fmt.Sprintf("merge repos: %v", err))
	}
	s.wakeSearchChanges()
	output := &MergeReposOutput{}
	output.Body.Moved = moved
	return output, nil
}

func repoManagementError(err error) error {
	if errors.Is(err, sql.ErrNoRows) {
		return huma.Error404NotFound("repository not found")
	}
	return huma.Error500InternalServerError(err.Error())
}
