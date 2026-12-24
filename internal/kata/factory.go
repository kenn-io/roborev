package kata

import (
	"context"
	"errors"
	"fmt"

	"go.kenn.io/roborev/internal/config"
)

// NewFromConfig returns the Kata client for workdir. With the
// [integrations.kata] connection enabled it is the API client; otherwise it is
// the kata CLI client with exactly the routing it has always had.
//
// A connection that is enabled but cannot be built (a bad endpoint, an
// unreadable credential file) returns a client that fails with that error. It
// never falls back to the CLI, which would send the work to whatever Kata the
// process environment selects instead of the one configured.
func NewFromConfig(workdir string, cfg *config.Config) Client {
	if cfg == nil || !cfg.Integrations.Kata.Enabled {
		return NewCLIClient(workdir)
	}
	client, err := NewAPIClient(workdir, cfg.Integrations.Kata)
	if err != nil {
		return failedClient{err: err, workdir: workdir}
	}
	return client
}

// failedClient reports one construction error from every call that would
// contact Kata.
type failedClient struct {
	err     error
	workdir string
}

var _ Client = failedClient{}

// Binding reports ErrNoBinding for a workspace with no binding, as a working
// connection does, so a broken connection cannot fail goal reviews in
// repositories that do not use Kata. The error still carries the connection
// failure for a hook that would have filed into the default project.
func (c failedClient) Binding(context.Context) (Binding, error) {
	unbound := c.workdir == ""
	if !unbound {
		_, err := discoverWorkspace(c.workdir)
		unbound = errors.Is(err, ErrNoBinding)
	}
	if unbound {
		return Binding{}, fmt.Errorf("%w; the Kata connection is also unusable: %w", ErrNoBinding, c.err)
	}
	return Binding{}, c.err
}
func (c failedClient) List(context.Context, ListOpts) ([]Issue, error) { return nil, c.err }
func (c failedClient) Show(context.Context, string) (Issue, error)     { return Issue{}, c.err }
func (c failedClient) Create(context.Context, CreateReq) (CreateResult, error) {
	return CreateResult{}, c.err
}
