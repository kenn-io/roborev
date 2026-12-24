//go:build kata && !windows

package kata_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/kata/katatest"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// TestAPIClientE2E runs the API client against a real Kata daemon in a
// disposable home, reached over its private Unix socket. It covers the calls
// the connection makes: health and project checks, create with an idempotency
// key, list, and show.
func TestAPIClientE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	k := katatest.StartReal(t, ctx)
	cfg := config.KataIntegrationConfig{
		Enabled: true, Endpoint: k.SocketEndpoint(t, ctx), DefaultProject: "unselected-project", Teammate: "roborev",
	}
	c, err := kata.NewAPIClient(k.Repo, cfg)
	require.NoError(t, err)

	info, err := c.Info(ctx)
	require.NoError(t, err)
	assert.NotEmpty(t, info.APISchemaVersion)

	b, err := c.Binding(ctx)
	require.NoError(t, err)
	assert.Equal(t, "e2etest", b.Project)

	req := kata.CreateReq{
		Title: "roborev connection test", Body: "created through the API", Labels: []string{"roborev", "retry-check"},
		Priority: new(1), IdempotencyKey: "e2e:api:1",
	}
	created, err := c.Create(ctx, req)
	require.NoError(t, err)
	require.NotEmpty(t, created.ShortID)
	assert.False(t, created.Reused)
	assert.Equal(t, "roborev", created.Attribution.Author, "a local socket has no credential, so the requested actor is recorded")

	reused, err := c.Create(ctx, req)
	require.NoError(t, err)
	assert.True(t, reused.Reused)
	assert.Equal(t, created.ShortID, reused.ShortID)

	// Retry semantics belong to the real producer, including fields the old
	// hand-written fake omitted from its fingerprint.
	for _, change := range []struct {
		name  string
		apply func(*kata.CreateReq)
	}{
		{"title", func(r *kata.CreateReq) { r.Title = "different review" }},
		{"body", func(r *kata.CreateReq) { r.Body = "different body" }},
		{"labels", func(r *kata.CreateReq) { r.Labels = []string{"different"} }},
		{"priority", func(r *kata.CreateReq) { r.Priority = new(2) }},
	} {
		t.Run(change.name, func(t *testing.T) {
			changed := req
			change.apply(&changed)
			_, err := c.Create(ctx, changed)
			require.ErrorIs(t, err, kata.ErrConflict)
			assert.Equal(t, "idempotency_mismatch", kata.ErrorCode(err))
		})
	}

	// Register a second project in the same disposable daemon without changing
	// this client's workspace binding. Keys must be scoped to their project.
	initOther := exec.CommandContext(ctx, "kata", "init", "--project", "e2eother")
	initOther.Env, initOther.Dir = k.Env, t.TempDir()
	out, err := initOther.CombinedOutput()
	require.NoError(t, err, "register second disposable project: %s", out)
	other := req
	other.Project = "e2eother"
	elsewhere, err := c.Create(ctx, other)
	require.NoError(t, err)
	assert.False(t, elsewhere.Reused, "the same key in another project creates there")
	otherIssues, err := c.Show(ctx, "e2eother#"+elsewhere.ShortID)
	require.NoError(t, err)
	assert.Equal(t, "e2eother#"+elsewhere.ShortID, otherIssues.QualifiedID)

	shown, err := c.Show(ctx, created.ShortID)
	require.NoError(t, err)
	assert.Equal(t, "roborev connection test", shown.Title)
	assert.Equal(t, "e2etest#"+created.ShortID, shown.QualifiedID)
	assert.ElementsMatch(t, []string{"roborev", "retry-check"}, shown.Labels)

	listed, err := c.List(ctx, kata.ListOpts{Unlimited: true})
	require.NoError(t, err)
	var found bool
	for _, issue := range listed {
		found = found || issue.ShortID == created.ShortID
	}
	assert.True(t, found)

	_, err = c.Show(ctx, "e2etest#zzzz")
	require.ErrorIs(t, err, kata.ErrNotFound)

	// A second checkout that Kata has not seen carries the same committed
	// binding. Its alias is unregistered, so the project comes from the name.
	fork := t.TempDir()
	binding, err := os.ReadFile(filepath.Join(k.Repo, ".kata.toml"))
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(fork, ".kata.toml"), binding, 0o600))
	forked, err := kata.NewAPIClient(fork, cfg)
	require.NoError(t, err)
	fb, err := forked.Binding(ctx)
	require.NoError(t, err)
	assert.Equal(t, "e2etest", fb.Project)
}

func TestPublicationE2E(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	defer cancel()
	k := katatest.StartReal(t, ctx)
	cfg := config.KataIntegrationConfig{
		Enabled: true, Endpoint: k.SocketEndpoint(t, ctx), Teammate: "roborev",
	}
	c, err := kata.NewAPIClient(k.Repo, cfg)
	require.NoError(t, err)

	projectID, projectName, err := c.ResolvePublicationProject(ctx, "", false)
	require.NoError(t, err)
	assert.Equal(t, "e2etest", projectName)

	reviewID := uuid.New()
	findings := []structuredreview.Finding{
		{Severity: "high", Location: "auth.go:42", Problem: "Missing nil check on session.", Fix: "Return ErrUnauthorized when session is nil."},
		{Severity: "medium", Location: "db.go:18", Problem: "Unclosed rows handle.", Fix: "Defer rows.Close()."},
	}
	issueReq := kata.BuildPublicationIssue(reviewID, "e2e-repo", "abc1234", config.KataFindingsComments, len(findings), nil, new(2))
	created, err := c.CreatePublicationIssue(ctx, projectID, issueReq, kata.IssueIdempotencyKey(reviewID))
	require.NoError(t, err)

	// Replaying the same issue key returns the same issue without conflict.
	replayed, err := c.CreatePublicationIssue(ctx, projectID, issueReq, kata.IssueIdempotencyKey(reviewID))
	require.NoError(t, err)
	assert.Equal(t, created.Issue.UID, replayed.Issue.UID)

	teammate := "roborev"
	for i, f := range findings {
		commentReq := gen.CommentRequestBody{
			Actor: new(kata.WriteActor), Teammate: &teammate,
			Body: kata.BuildFindingCommentBody(reviewID, i, f, config.KataFindingsComments),
		}
		posted, err := c.CreateComment(ctx, projectID, created.Issue.UID, commentReq, kata.FindingIdempotencyKey(reviewID, i))
		require.NoError(t, err)
		assert.True(t, posted.Changed)

		// Replaying the finding comment key returns the same comment without duplicating.
		again, err := c.CreateComment(ctx, projectID, created.Issue.UID, commentReq, kata.FindingIdempotencyKey(reviewID, i))
		require.NoError(t, err)
		assert.False(t, again.Changed)
		assert.Equal(t, posted.Comment.UID, again.Comment.UID)
	}

	// Global cross-machine lookup from an unbound client finds the issue by review UUID.
	unbound, err := kata.NewAPIClient("", cfg)
	require.NoError(t, err)
	found, err := unbound.FindReviewIssue(ctx, reviewID)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, created.Issue.UID, found.UID)

	shown, err := unbound.ShowIssueByUID(ctx, found.UID)
	require.NoError(t, err)
	analysis := kata.AnalyzeThread(reviewID, len(findings), shown.Issue, shown.Comments, false)
	assert.Empty(t, analysis.BlockedReason)
	require.Len(t, analysis.Roots, 2)

	target, err := kata.ResolveReplyTarget(analysis, shown.Comments, "1")
	require.NoError(t, err)
	require.NotNil(t, target.Handle)

	// Real Kata rejects a refute shorter than 40 characters.
	shortReq := gen.CommentRequestBody{
		Actor: new(kata.WriteActor), Teammate: &teammate,
		ReplyTo: &target.UID, Kind: new(gen.Refute), Body: "too short",
	}
	_, err = unbound.CreateComment(ctx, projectID, found.UID, shortReq, kata.ReplyIdempotencyKey(found.UID, target.UID, teammate, "refute", shortReq.Body, false))
	require.Error(t, err)

	// Real Kata accepts an evidence-bearing refute and deduplicates exact retries.
	evidence := "Session middleware already rejects nil sessions in middleware.go:24 before reaching auth.go:42."
	refuteReq := gen.CommentRequestBody{
		Actor: new(kata.WriteActor), Teammate: &teammate,
		ReplyTo: &target.UID, Kind: new(gen.Refute), Body: evidence,
	}
	key := kata.ReplyIdempotencyKey(found.UID, target.UID, teammate, "refute", evidence, false)
	posted, err := unbound.CreateComment(ctx, projectID, found.UID, refuteReq, key)
	require.NoError(t, err)
	assert.True(t, posted.Changed)

	retried, err := unbound.CreateComment(ctx, projectID, found.UID, refuteReq, key)
	require.NoError(t, err)
	assert.False(t, retried.Changed)
	assert.Equal(t, posted.Comment.UID, retried.Comment.UID)

	// Second refute with different body is rejected unless Force is set.
	second := "Verified with unit test TestSessionNilRejected in auth_test.go:88 covering the exact path."
	dupReq := gen.CommentRequestBody{
		Actor: new(kata.WriteActor), Teammate: &teammate,
		ReplyTo: &target.UID, Kind: new(gen.Refute), Body: second,
	}
	_, err = unbound.CreateComment(ctx, projectID, found.UID, dupReq, kata.ReplyIdempotencyKey(found.UID, target.UID, teammate, "refute", second, false))
	require.Error(t, err)

	dupReq.Force = new(true)
	forced, err := unbound.CreateComment(ctx, projectID, found.UID, dupReq, kata.ReplyIdempotencyKey(found.UID, target.UID, teammate, "refute", second, true))
	require.NoError(t, err)
	assert.True(t, forced.Changed)
}
