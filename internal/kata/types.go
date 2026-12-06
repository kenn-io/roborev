// Package kata integrates roborev with the kata task ledger via the kata CLI.
package kata

import (
	"context"
	"errors"
)

// RoborevLabel marks kata issues filed by roborev (e.g. the review-findings
// hook). Open-mode context resolution skips issues carrying it so review
// findings are not fed back into later review prompts as task intent.
const RoborevLabel = "roborev"

// Sentinel errors let callers tell "no kata here" apart from "kata failed".
var (
	// ErrUnavailable means the kata binary was not found on PATH.
	ErrUnavailable = errors.New("kata: binary not found on PATH")
	// ErrNoBinding means no .kata.toml binding was found for the workdir.
	ErrNoBinding = errors.New("kata: no .kata.toml binding for workdir")
	// ErrDaemonUnavailable means the Kata daemon could not be reached.
	ErrDaemonUnavailable = errors.New("kata: daemon unavailable; check the Kata daemon")
	// ErrDocbankNotConfigured means the Kata daemon has no Docbank configured.
	ErrDocbankNotConfigured = errors.New("kata: Docbank not configured; run kata docbank setup")
	// ErrInvalidBinding means a workspace binding cannot select a project.
	ErrInvalidBinding = errors.New("kata: invalid workspace binding")
)

// Issue is the subset of a kata issue roborev consumes. Field names match the
// kata daemon JSON wire schema. QualifiedID is available when the command
// returns a project-qualified issue identity.
type Issue struct {
	ShortID     string     `json:"short_id"`
	QualifiedID string     `json:"qualified_id"`
	Title       string     `json:"title"`
	Body        string     `json:"body"`
	Status      string     `json:"status"`
	Labels      []string   `json:"labels"`
	Parent      *LinkPeer  `json:"parent,omitempty"`
	Blocks      []LinkPeer `json:"blocks,omitempty"`
	BlockedBy   []LinkPeer `json:"blocked_by,omitempty"`
	Related     []LinkPeer `json:"related,omitempty"`
}

// LinkPeer identifies a related issue without claiming its body was captured.
type LinkPeer struct {
	ShortID     string `json:"short_id"`
	Project     string `json:"project,omitempty"`
	QualifiedID string `json:"qualified_id,omitempty"`
	Status      string `json:"status,omitempty"`
}

// ProjectAlias identifies a workspace independently of its current project name.
type ProjectAlias struct {
	Identity string
	Kind     string
}

// Binding identifies the Kata project a workspace is bound to. Alias is set
// for a version-1 workspace binding so a remote daemon can resolve the
// registered project after a rename.
type Binding struct {
	Project string
	Alias   *ProjectAlias
}

// ArchiveIssue identifies the current issue within the selected project.
type ArchiveIssue struct {
	UID     string
	ShortID string
}

// ListOpts controls a List call.
type ListOpts struct {
	Status    string // "open" (default) | "closed" | "all"
	Unlimited bool   // request the complete graph (--limit 0)
}

// CreateReq describes an issue to create.
type CreateReq struct {
	Title          string
	Body           string
	Project        string // optional; overrides the .kata.toml binding
	Labels         []string
	Priority       *int // nil = let kata decide
	IdempotencyKey string
}

// CreateResult reports the outcome of a Create. The create response carries
// short_id but not qualified_id.
type CreateResult struct {
	ShortID string
	Reused  bool
	// Attribution is who Kata says wrote the issue. The kata CLI client leaves
	// it empty; the API client records what the server returned.
	Attribution Attribution
}

// Attribution is who Kata says wrote an issue. An authenticated credential can
// override the actor a request names, so callers record this, never what they
// asked for.
type Attribution struct {
	Author string
}

// Client is the kata interface roborev depends on.
type Client interface {
	ResolveArchiveIssue(ctx context.Context, project, ref string) (ArchiveIssue, error)
	// ArchiveRubric attaches data under name to a resolved issue within project.
	ArchiveRubric(ctx context.Context, project string, issue ArchiveIssue, name string, data []byte) error
	Binding(ctx context.Context) (Binding, error)
	List(ctx context.Context, opts ListOpts) ([]Issue, error)
	Show(ctx context.Context, ref string) (Issue, error)
	Create(ctx context.Context, req CreateReq) (CreateResult, error)
}

// ProjectShower preserves the selected project while resolving a reference.
type ProjectShower interface {
	ShowInProject(ctx context.Context, project, ref string) (Issue, error)
}

// ListBoundProject keeps a previously selected project for API clients while
// preserving the legacy CLI's workspace selection behavior.
func ListBoundProject(ctx context.Context, client Client, project string, opts ListOpts) ([]Issue, error) {
	if scoped, ok := client.(interface {
		ListProject(context.Context, string, ListOpts) ([]Issue, error)
	}); ok {
		return scoped.ListProject(ctx, project, opts)
	}
	return client.List(ctx, opts)
}
