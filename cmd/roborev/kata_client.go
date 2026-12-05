package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/kata"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

// newKataClient returns the Kata client for a CLI command running in workdir.
//
// When the daemon's [integrations.kata] connection is enabled, reads go through
// the daemon. It holds the credential and endpoint, so a CLI that tunnels to
// another machine's local daemon API needs neither.
// Signed HTTPS remote access does not expose Kata operations. Otherwise the
// kata CLI is run exactly as before. Which applies is decided on first use,
// so commands that never need Kata contact nothing.
func newKataClient(workdir string, cfg *config.Config) kata.Client {
	return newKataClientAt(workdir, cfg, resolveDaemonEndpoint)
}

// newKataClientAt is newKataClient with the daemon endpoint supplied, for
// tests.
func newKataClientAt(workdir string, cfg *config.Config, endpoint func() (daemon.DaemonEndpoint, error)) kata.Client {
	return &lazyKataClient{workdir: workdir, cfg: cfg, endpoint: endpoint, explicitServer: serverAddr != ""}
}

// lazyKataClient picks between the daemon's connection and the kata CLI the
// first time Kata is used.
type lazyKataClient struct {
	workdir        string
	cfg            *config.Config
	endpoint       func() (daemon.DaemonEndpoint, error)
	explicitServer bool
	// statusProbe replaces the initial request in tests that simulate a stalled
	// daemon.
	statusProbe func(context.Context) (*generated.KataStatusResponse, error)

	mu     sync.Mutex
	chosen kata.Client
}

// Bound the daemon probe; older daemons may still contact Kata for status.
const kataStatusProbeTimeout = 2 * kata.DefaultRequestTimeout

var _ kata.Client = (*lazyKataClient)(nil)

// resolve decides once. The daemon is asked, never started: a CLI that has no
// daemon running falls back to the CLI unless local config enables the
// connection or --server explicitly selects a daemon. An explicit server
// also falls back when it reports disabled or does not support the route.
func (c *lazyKataClient) resolve(ctx context.Context) kata.Client {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.chosen != nil {
		return c.chosen
	}
	func() {
		localEnabled := c.cfg != nil && c.cfg.Integrations.Kata.Enabled
		var (
			api       *roborevclient.Client
			status    *generated.KataStatusResponse
			reachErr  error
			daemonOff bool
		)
		if ep, err := c.endpoint(); err != nil {
			reachErr = err
		} else {
			api = ep.APIClient(0)
			probeCtx, cancel := context.WithTimeout(ctx, kataStatusProbeTimeout)
			if c.statusProbe != nil {
				status, reachErr = c.statusProbe(probeCtx)
			} else {
				status, reachErr = api.KataStatus(probeCtx, &generated.KataStatusRequestOptions{Query: &generated.KataStatusQuery{ConnectionOnly: new(true)}})
			}
			probeTimedOut := errors.Is(probeCtx.Err(), context.DeadlineExceeded)
			cancel()
			switch {
			case ctx.Err() != nil:
				reachErr = ctx.Err()
			case probeTimedOut && errors.Is(reachErr, context.DeadlineExceeded):
				// The optional status check has its own budget. Do not make its
				// deadline look like cancellation of the caller's review context.
				reachErr = errors.New("kata status probe timed out")
			}
			if reachErr == nil {
				daemonOff = !status.Enabled
			}
		}
		switch {
		case reachErr == nil && !daemonOff:
			c.chosen = &daemonKataClient{api: api, workdir: c.workdir}
		case !localEnabled && (!c.explicitServer || daemonOff || isKataStatusNotFound(reachErr)):
			c.chosen = kata.NewCLIClient(c.workdir)
		case reachErr != nil:
			c.chosen = failedKataClient{err: kataProbeFailure(reachErr)}
		default:
			c.chosen = failedKataClient{err: errors.New("[integrations.kata] is enabled in this config but disabled on the daemon; enable it there")}
		}
	}()
	chosen := c.chosen
	if ctx.Err() != nil {
		c.chosen = nil
	}
	return chosen
}

func isKataStatusNotFound(err error) bool {
	status, answered := daemonAnswerStatus(err)
	return answered && status == http.StatusNotFound
}

// kataProbeFailure says why the daemon could not provide the connection. A
// daemon that answers with an error is running: one that predates the status
// endpoint has no such route and answers 404, usually as plain text, and needs
// a restart, which "could not be reached" would hide.
func kataProbeFailure(err error) error {
	status, answered := daemonAnswerStatus(err)
	switch {
	case !answered:
		return fmt.Errorf("the Kata connection runs in the daemon, which could not be reached: %w", err)
	case status == http.StatusNotFound:
		return errors.New("the daemon predates the Kata connection; restart it so it runs this version of roborev")
	}
	if _, ok := errors.AsType[generated.ErrorModel](err); ok {
		return daemonRequestError("the daemon answered the Kata status request with an error", err)
	}
	return fmt.Errorf("the daemon answered the Kata status request with HTTP %d", status)
}

// daemonAnswerStatus returns the HTTP status of a reply the generated client
// could not use, whether the body was the API's error model or something else.
func daemonAnswerStatus(err error) (int, bool) {
	if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Status != nil {
		return int(*problem.Status), true
	}
	if decode, ok := errors.AsType[*runtime.ResponseDecodeError](err); ok {
		return decode.StatusCode, true
	}
	if apiErr, ok := errors.AsType[*runtime.ClientAPIError](err); ok {
		return apiErr.StatusCode(), apiErr.StatusCode() != 0
	}
	if apiErr, ok := errors.AsType[*runtime.ClientAPIError](err); ok && apiErr.StatusCode() != 0 {
		return fmt.Errorf("%s: daemon answered Kata status request with HTTP %d", action, apiErr.StatusCode())
	}
	return 0, false
}

func (c *lazyKataClient) Binding(ctx context.Context) (kata.Binding, error) {
	return c.resolve(ctx).Binding(ctx)
}

func (c *lazyKataClient) List(ctx context.Context, opts kata.ListOpts) ([]kata.Issue, error) {
	return c.resolve(ctx).List(ctx, opts)
}

func (c *lazyKataClient) ListProject(ctx context.Context, project string, opts kata.ListOpts) ([]kata.Issue, error) {
	if selected, ok := c.resolve(ctx).(interface {
		ListProject(context.Context, string, kata.ListOpts) ([]kata.Issue, error)
	}); ok {
		return selected.ListProject(ctx, project, opts)
	}
	return c.resolve(ctx).List(ctx, opts)
}

func (c *lazyKataClient) Show(ctx context.Context, ref string) (kata.Issue, error) {
	return c.resolve(ctx).Show(ctx, ref)
}

func (c *lazyKataClient) ShowInProject(ctx context.Context, project, ref string) (kata.Issue, error) {
	client := c.resolve(ctx)
	if selected, ok := client.(interface {
		ShowInProject(context.Context, string, string) (kata.Issue, error)
	}); ok {
		return selected.ShowInProject(ctx, project, ref)
	}
	return client.Show(ctx, project+"#"+ref)
}

func (c *lazyKataClient) Create(ctx context.Context, req kata.CreateReq) (kata.CreateResult, error) {
	return c.resolve(ctx).Create(ctx, req)
}

func (c *lazyKataClient) ResolveArchiveIssue(ctx context.Context, project, ref string) (kata.ArchiveIssue, error) {
	return c.resolve(ctx).ResolveArchiveIssue(ctx, project, ref)
}

func (c *lazyKataClient) ArchiveRubric(ctx context.Context, project string, issue kata.ArchiveIssue, name string, data []byte) error {
	return c.resolve(ctx).ArchiveRubric(ctx, project, issue, name, data)
}

// failedKataClient reports one error from every call.
type failedKataClient struct{ err error }

func (c failedKataClient) Binding(context.Context) (kata.Binding, error) {
	return kata.Binding{}, c.err
}

func (c failedKataClient) List(context.Context, kata.ListOpts) ([]kata.Issue, error) {
	return nil, c.err
}

func (c failedKataClient) Show(context.Context, string) (kata.Issue, error) {
	return kata.Issue{}, c.err
}

func (c failedKataClient) Create(context.Context, kata.CreateReq) (kata.CreateResult, error) {
	return kata.CreateResult{}, c.err
}

func (c failedKataClient) ResolveArchiveIssue(context.Context, string, string) (kata.ArchiveIssue, error) {
	return kata.ArchiveIssue{}, c.err
}

func (c failedKataClient) ArchiveRubric(context.Context, string, kata.ArchiveIssue, string, []byte) error {
	return c.err
}

// daemonKataClient implements kata.Client through the daemon's Kata endpoints.
// The workspace binding is read here, because the daemon may be on another
// host; the daemon applies its default project when there is none.
type daemonKataClient struct {
	api     *roborevclient.Client
	workdir string
}

type failedKataClient struct{ err error }

func (c failedKataClient) Binding(context.Context) (kata.Binding, error) {
	return kata.Binding{}, c.err
}

func (c failedKataClient) List(context.Context, kata.ListOpts) ([]kata.Issue, error) {
	return nil, c.err
}

func (c failedKataClient) Show(context.Context, string) (kata.Issue, error) {
	return kata.Issue{}, c.err
}

func (c failedKataClient) Create(context.Context, kata.CreateReq) (kata.CreateResult, error) {
	return kata.CreateResult{}, c.err
}

var _ kata.Client = (*daemonKataClient)(nil)

func (c *daemonKataClient) Binding(ctx context.Context) (kata.Binding, error) {
	b, err := selectionBinding(ctx, c.workdir)
	if err != nil {
		return b, err
	}
	project, aliasIdentity, aliasKind := kataSelectionFields(b)
	status, err := c.api.KataStatus(ctx, &generated.KataStatusRequestOptions{Query: &generated.KataStatusQuery{
		Project: project, WorkspaceAliasIdentity: aliasIdentity, WorkspaceAliasKind: aliasKind,
	}})
	if err != nil {
		return kata.Binding{}, kataDaemonError("resolve the Kata workspace binding through the daemon", err)
	}
	if status.State == string(kata.StateProjectNotFound) {
		if b.Alias == nil && strings.TrimSpace(deref(status.DefaultProject)) == "" {
			return kata.Binding{}, kata.ErrNoBinding
		}
		return kata.Binding{}, fmt.Errorf("%w: %s", kata.ErrProjectNotFound, status.Message)
	}
	if status.State != string(kata.StateReady) {
		return kata.Binding{}, fmt.Errorf("kata: %s", status.Message)
	}
	b.Project = deref(status.Project)
	if b.Project == "" {
		return kata.Binding{}, kata.ErrInvalidResponse
	}
	return b, nil
}

// selectionBinding reads the caller's selection without contacting the daemon.
// List, Show, and Create send its alias to their endpoint; only Binding needs a
// canonical project name for parsing commit-message references.
func selectionBinding(ctx context.Context, workdir string) (kata.Binding, error) {
	b, err := kata.WorkspaceBinding(ctx, workdir)
	if err == nil {
		return b, nil
	}
	if errors.Is(err, kata.ErrNoBinding) {
		return kata.Binding{}, nil
	}
	return kata.Binding{}, err
}

func (c *daemonKataClient) List(ctx context.Context, opts kata.ListOpts) ([]kata.Issue, error) {
	b, err := selectionBinding(ctx, c.workdir)
	if err != nil {
		return nil, err
	}
	project, aliasIdentity, aliasKind := kataSelectionFields(b)
	return c.list(ctx, project, aliasIdentity, aliasKind, opts)
}

func (c *daemonKataClient) ListProject(ctx context.Context, project string, opts kata.ListOpts) ([]kata.Issue, error) {
	if project == "" {
		return c.List(ctx, opts)
	}
	return c.list(ctx, &project, nil, nil, opts)
}

func (c *daemonKataClient) list(ctx context.Context, project, aliasIdentity, aliasKind *string, opts kata.ListOpts) ([]kata.Issue, error) {
	query := &generated.KataListIssuesQuery{
		Project: project, WorkspaceAliasIdentity: aliasIdentity, WorkspaceAliasKind: aliasKind,
	}
	if opts.Status != "" {
		query.Status = &opts.Status
	}
	if opts.Unlimited {
		query.Unlimited = &opts.Unlimited
	}
	resp, err := c.api.KataListIssues(ctx, &generated.KataListIssuesRequestOptions{Query: query})
	if err != nil {
		return nil, kataDaemonError("list Kata issues through the daemon", err)
	}
	issues := make([]kata.Issue, 0, len(resp.Issues))
	for _, issue := range resp.Issues {
		issues = append(issues, kataIssueFromDaemon(issue))
	}
	return issues, nil
}

func (c *daemonKataClient) Show(ctx context.Context, ref string) (kata.Issue, error) {
	query, err := kataShowQuery(ctx, c.workdir, "", ref)
	if err != nil {
		return kata.Issue{}, err
	}
	resp, err := c.api.KataShowIssue(ctx, &generated.KataShowIssueRequestOptions{Query: query})
	if err != nil {
		return kata.Issue{}, kataDaemonError("show a Kata issue through the daemon", err)
	}
	return kataIssueFromDaemon(*resp), nil
}

func kataShowQuery(ctx context.Context, workdir, project, ref string) (*generated.KataShowIssueQuery, error) {
	query := &generated.KataShowIssueQuery{Ref: ref}
	if project != "" {
		query.Project = &project
	} else if !strings.Contains(ref, "#") {
		if workdir == "" {
			var err error
			workdir, err = os.Getwd()
			if err != nil {
				return nil, err
			}
		}
		binding, err := selectionBinding(ctx, workdir)
		if err != nil {
			return nil, err
		}
		query.Project, query.WorkspaceAliasIdentity, query.WorkspaceAliasKind = kataSelectionFields(binding)
	}
	return query, nil
}

func (c *daemonKataClient) ShowInProject(ctx context.Context, project, ref string) (kata.Issue, error) {
	return c.Show(ctx, project+"#"+ref)
}

func (c *daemonKataClient) Create(_ context.Context, _ kata.CreateReq) (kata.CreateResult, error) {
	return kata.CreateResult{}, errors.New("creating Kata issues through the daemon is not supported")
}

func (c *daemonKataClient) ResolveArchiveIssue(context.Context, string, string) (kata.ArchiveIssue, error) {
	return kata.ArchiveIssue{}, errors.New("archiving Kata rubrics through the daemon is not supported")
}

func (c *daemonKataClient) ArchiveRubric(context.Context, string, kata.ArchiveIssue, string, []byte) error {
	return errors.New("archiving Kata rubrics through the daemon is not supported")
}

// localKataBinding resolves the repository's local selection and captures the
// registered alias for committed bindings. It does not contact Kata.
func localKataBinding(ctx context.Context, workdir string) (kata.Binding, error) {
	return kata.WorkspaceBinding(ctx, workdir)
}

func kataSelectionFields(binding kata.Binding) (project, aliasIdentity, aliasKind *string) {
	if binding.Alias != nil {
		return nil, &binding.Alias.Identity, &binding.Alias.Kind
	}
	return &binding.Project, nil, nil
}

// kataDaemonError keeps the daemon's explanation, which already carries
// Kata's own error code, and marks a missing issue or project.
func kataDaemonError(action string, err error) error {
	wrapped := daemonRequestError(action, err)
	if decode, ok := errors.AsType[*runtime.ResponseDecodeError](err); ok {
		var body struct {
			Detail string `json:"detail"`
		}
		if json.Unmarshal(decode.Body, &body) == nil && body.Detail != "" {
			return fmt.Errorf("%s: %s", action, body.Detail)
		}
	}
	if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Status != nil && *problem.Status == 404 {
		if problem.Detail != nil && strings.Contains(*problem.Detail, "no Kata project is selected") {
			return fmt.Errorf("%w: %w", kata.ErrNoBinding, wrapped)
		}
		return fmt.Errorf("%w: %w", kata.ErrNotFound, wrapped)
	}
	return wrapped
}

func kataIssueFromDaemon(issue generated.KataIssue) kata.Issue {
	return kata.Issue{
		ShortID: issue.ShortID, QualifiedID: issue.QualifiedID, Title: issue.Title, Body: issue.Body,
		Status: issue.Status, Labels: issue.Labels, Parent: kataPeerFromDaemon(issue.Parent),
		Blocks: kataPeersFromDaemon(issue.Blocks), BlockedBy: kataPeersFromDaemon(issue.BlockedBy),
		Related: kataPeersFromDaemon(issue.Related),
	}
}

func kataPeerFromDaemon(peer *generated.KataLinkPeer) *kata.LinkPeer {
	if peer == nil {
		return nil
	}
	return &kata.LinkPeer{ShortID: peer.ShortID, Project: deref(peer.Project), QualifiedID: deref(peer.QualifiedID), Status: deref(peer.Status)}
}

func kataPeersFromDaemon(peers []generated.KataLinkPeer) []kata.LinkPeer {
	var out []kata.LinkPeer
	for i := range peers {
		out = append(out, *kataPeerFromDaemon(&peers[i]))
	}
	return out
}
