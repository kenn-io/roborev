package session

import (
	"context"
	"errors"
	"fmt"
	"net/url"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/internal/repopath"
	"go.kenn.io/roborev/internal/daemonapi"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

var ErrRepoNotFound = errors.New("repository not found")

// ResolveKnownRepo returns the root of the registered repository that path names.
func ResolveKnownRepo(cmd *cobra.Command, ep daemonapi.DaemonEndpoint, path string) (string, error) {
	root, err := repopath.Filter(cmd.Context(), path, func(ctx context.Context, path string) (*generated.Repo, error) {
		return RegisteredRepo(ctx, ep, path)
	})
	if err != nil || root != "" {
		return root, err
	}
	return "", cli.WithHint(cli.InvalidValue(fmt.Errorf("%w: %s", ErrRepoNotFound, path)), "run roborev repo list to see registered repositories")
}

// RegisteredRepo returns the repository the daemon has for path, or nil when it has none.
func RegisteredRepo(ctx context.Context, ep daemonapi.DaemonEndpoint, path string) (*generated.Repo, error) {
	resp, err := ep.APIClient(0).GetRepo(ctx, &generated.GetRepoRequestOptions{}, roborevclient.WithQuery(url.Values{
		"identifier": {path}, "by_path": {"true"}, "omit_stats": {"true"},
	}))
	if err != nil {
		if repopath.NotFound(err) {
			return nil, nil
		}
		return nil, DaemonRequestError("get repository", err)
	}
	return &resp.Repo, nil
}
