package kata

import (
	"strings"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/pkg/structuredreview"
)

func TestPublicationFlowAndTypedReplies(t *testing.T) {
	t.Parallel()
	srv := katafake.New(t)
	srv.Token = "test-kata-token"

	apiClient, err := NewAPIClient("", config.KataIntegrationConfig{
		Enabled:        true,
		Endpoint:       srv.URL(),
		APIKey:         srv.Token,
		DefaultProject: "reviews",
	})
	require.NoError(t, err)

	projectID, projectName, err := apiClient.ResolvePublicationProject(t.Context(), "", true)
	require.NoError(t, err)
	assert.Equal(t, int64(7), projectID)
	assert.Equal(t, "reviews", projectName)

	reviewID := uuid.New()
	findings := []structuredreview.Finding{
		{Severity: "high", Location: "auth.go:42", Problem: "Missing nil check on session.", Fix: "Return ErrUnauthorized when session is nil."},
		{Severity: "medium", Location: "db.go:18", Problem: "Unclosed rows handle.", Fix: "Defer rows.Close()."},
	}

	issueReq := BuildPublicationIssue(reviewID, "demo", "abc1234", config.KataFindingsComments, len(findings), []string{"team-a"}, new(2))
	created, err := apiClient.CreatePublicationIssue(t.Context(), projectID, issueReq, IssueIdempotencyKey(reviewID))
	require.NoError(t, err)
	require.NotEmpty(t, created.Issue.UID)

	replayed, err := apiClient.CreatePublicationIssue(t.Context(), projectID, issueReq, IssueIdempotencyKey(reviewID))
	require.NoError(t, err)
	assert.Equal(t, created.Issue.UID, replayed.Issue.UID)

	teammate := "roborev"
	var rootUIDs []string
	for i, f := range findings {
		commentReq := gen.CommentRequestBody{
			Actor:    new(WriteActor),
			Teammate: &teammate,
			Body:     BuildFindingCommentBody(reviewID, i, f, config.KataFindingsComments),
		}
		posted, err := apiClient.CreateComment(t.Context(), projectID, created.Issue.UID, commentReq, FindingIdempotencyKey(reviewID, i))
		require.NoError(t, err)
		rootUIDs = append(rootUIDs, posted.Comment.UID)

		again, err := apiClient.CreateComment(t.Context(), projectID, created.Issue.UID, commentReq, FindingIdempotencyKey(reviewID, i))
		require.NoError(t, err)
		assert.Equal(t, posted.Comment.UID, again.Comment.UID)
		assert.False(t, again.Changed)
	}

	found, err := apiClient.FindReviewIssue(t.Context(), reviewID)
	require.NoError(t, err)
	require.NotNil(t, found)
	assert.Equal(t, created.Issue.UID, found.UID)
	assert.Equal(t, "reviews", found.ProjectName)

	shown, err := apiClient.ShowIssueByUID(t.Context(), found.UID)
	require.NoError(t, err)
	analysis := AnalyzeThread(reviewID, len(findings), shown.Issue, shown.Comments, false)
	assert.Empty(t, analysis.BlockedReason)
	require.Len(t, analysis.Roots, 2)
	assert.Equal(t, "complete", analysis.Roots[0].State)
	assert.Equal(t, "complete", analysis.Roots[1].State)
	assert.Empty(t, analysis.MissingPositions())

	target1, err := ResolveReplyTarget(analysis, shown.Comments, "1")
	require.NoError(t, err)
	assert.Equal(t, rootUIDs[0], target1.UID)
	require.NotNil(t, target1.Handle)

	targetByHandle, err := ResolveReplyTarget(analysis, shown.Comments, *target1.Handle)
	require.NoError(t, err)
	assert.Equal(t, rootUIDs[0], targetByHandle.UID)

	evidence := "Session middleware already rejects nil sessions in middleware.go:24 before reaching auth.go:42."
	refuteReq := gen.CommentRequestBody{
		Actor: new(WriteActor), Teammate: &teammate,
		ReplyTo: &target1.UID, Kind: new(gen.Refute), Body: evidence,
	}
	replyKey := ReplyIdempotencyKey(created.Issue.UID, target1.UID, teammate, "refute", evidence, false)
	refuted, err := apiClient.CreateComment(t.Context(), projectID, created.Issue.UID, refuteReq, replyKey)
	require.NoError(t, err)
	assert.True(t, refuted.Changed)

	refutedReplay, err := apiClient.CreateComment(t.Context(), projectID, created.Issue.UID, refuteReq, replyKey)
	require.NoError(t, err)
	assert.False(t, refutedReplay.Changed)
	assert.Equal(t, refuted.Comment.UID, refutedReplay.Comment.UID)

	shown2, err := apiClient.ShowIssueByUID(t.Context(), found.UID)
	require.NoError(t, err)
	analysis2 := AnalyzeThread(reviewID, len(findings), shown2.Issue, shown2.Comments, false)
	assert.True(t, analysis2.HasReplies())
	require.Len(t, analysis2.Roots[0].Replies, 1)
	assert.Equal(t, "refute", analysis2.Roots[0].Replies[0].Kind)
	assert.Equal(t, evidence, analysis2.Roots[0].Replies[0].Body)
	assert.Empty(t, analysis2.Roots[1].Replies)
}

func TestAnalyzeThreadAnomaliesAndBodyLimit(t *testing.T) {
	t.Parallel()
	reviewID := uuid.New()
	otherReviewID := uuid.New()
	issue := gen.ShowIssueOut{Author: "roborev"}
	marker0 := BuildFindingCommentBody(reviewID, 0, structuredreview.Finding{Severity: "low", Problem: "P", Fix: "F"}, config.KataFindingsComments)

	t.Run("human top-level comment does not block resume", func(t *testing.T) {
		comments := []gen.CommentOut{
			{UID: "c1", Author: "roborev", Body: marker0},
			{UID: "c2", Author: "alice", Body: "Taking a look at this now"},
		}
		a := AnalyzeThread(reviewID, 2, issue, comments, false)
		assert.Empty(t, a.BlockedReason)
		assert.Equal(t, []int{1}, a.MissingPositions())
		assert.Len(t, a.GeneralComments, 1)
	})

	t.Run("unmarked author comment blocks resume to prevent re-leaking redacted finding", func(t *testing.T) {
		comments := []gen.CommentOut{
			{UID: "c1", Author: "roborev", Body: "[redacted]"},
		}
		a := AnalyzeThread(reviewID, 1, issue, comments, false)
		assert.Contains(t, a.BlockedReason, "unmarked top-level comment")
	})

	t.Run("duplicate position marks root ambiguous, preserves replies, and rejects numeric target", func(t *testing.T) {
		comments := []gen.CommentOut{
			{UID: "c1", Handle: new("c:000001"), Author: "roborev", Body: marker0},
			{UID: "c2", Handle: new("c:000002"), Author: "roborev", Body: marker0},
			{UID: "c3", Handle: new("c:000003"), Author: "alice", ReplyToUID: new("c1"), ReplyKind: new("confirm"), Body: "First reply"},
			{UID: "c4", Handle: new("c:000004"), Author: "bob", ReplyToUID: new("c2"), ReplyKind: new("refute"), Body: "Second reply"},
		}
		a := AnalyzeThread(reviewID, 1, issue, comments, false)
		assert.Contains(t, a.BlockedReason, "duplicate")
		assert.True(t, a.HasAmbiguousRoots())
		require.Len(t, a.Roots, 1)
		assert.Equal(t, "ambiguous", a.Roots[0].State)
		assert.Empty(t, a.MissingPositions())
		assert.Len(t, a.Roots[0].Replies, 2)
		assert.Len(t, a.GeneralComments, 2)

		_, err := ResolveReplyTarget(a, comments, "1")
		require.ErrorIs(t, err, ErrConflict)

		direct, err := ResolveReplyTarget(a, comments, "c:000002")
		require.NoError(t, err)
		assert.Equal(t, "c2", direct.UID)
	})

	t.Run("foreign review marker blocks resume", func(t *testing.T) {
		foreign := BuildFindingCommentBody(otherReviewID, 0, structuredreview.Finding{Severity: "low", Problem: "P", Fix: "F"}, config.KataFindingsComments)
		comments := []gen.CommentOut{{UID: "c1", Author: "roborev", Body: foreign}}
		a := AnalyzeThread(reviewID, 1, issue, comments, false)
		assert.Contains(t, a.BlockedReason, "different review")
	})

	t.Run("edited root is displayed without blocking", func(t *testing.T) {
		editedAt := time.Now().UTC()
		comments := []gen.CommentOut{{UID: "c1", Author: "roborev", Body: marker0 + "\nextra note", EditedAt: &editedAt}}
		a := AnalyzeThread(reviewID, 1, issue, comments, false)
		assert.Empty(t, a.BlockedReason)
		assert.True(t, a.Roots[0].Edited)
	})

	t.Run("truncated comments block resume", func(t *testing.T) {
		a := AnalyzeThread(reviewID, 1, issue, nil, true)
		assert.Contains(t, a.BlockedReason, "truncated")
	})

	t.Run("body limit preflight rejects oversized request strictly above 1 MiB", func(t *testing.T) {
		big := gen.CommentRequestBody{Body: strings.Repeat("x", PublicationMaxBodyBytes)}
		require.ErrorIs(t, CheckRequestBodyLimit(big), ErrRequestRejected)
	})

	t.Run("non-author cannot forge a finding root marker", func(t *testing.T) {
		comments := []gen.CommentOut{
			{UID: "c1", Author: "attacker", Body: marker0},
		}
		a := AnalyzeThread(reviewID, 1, issue, comments, false)
		assert.Empty(t, a.BlockedReason)
		assert.Equal(t, "missing", a.Roots[0].State)
		assert.Equal(t, []int{0}, a.MissingPositions())
		require.Len(t, a.GeneralComments, 1)
		assert.Equal(t, "attacker", a.GeneralComments[0].Author)
	})

	t.Run("reply idempotency keys differ across teammates and force overrides", func(t *testing.T) {
		k1 := ReplyIdempotencyKey("I1", "C1", "alice", "confirm", "Reproduced on main with TestSessionNil.", false)
		k2 := ReplyIdempotencyKey("I1", "C1", "bob", "confirm", "Reproduced on main with TestSessionNil.", false)
		k3 := ReplyIdempotencyKey("I1", "C1", "alice", "confirm", "Reproduced on main with TestSessionNil.", true)
		assert.NotEqual(t, k1, k2)
		assert.NotEqual(t, k1, k3)
	})

	t.Run("summary policy discloses no finding details", func(t *testing.T) {
		body := BuildFindingCommentBody(reviewID, 0, structuredreview.Finding{
			Severity: "high", Location: "secret/path.go:10", Problem: "secret bug", Fix: "secret fix",
		}, config.KataFindingsSummary)
		assert.NotContains(t, body, "secret")
		assert.Contains(t, body, "Finding 1 from a roborev review.")
	})
}

func TestAmbiguousFindingMarker(t *testing.T) {
	issue := gen.ShowIssueOut{Author: "author"}
	marker := "<!-- roborev:v1 review=12345678-1234-1234-1234-123456789abc n=0 -->"
	other := "<!-- roborev:v1 review=12345678-1234-1234-1234-123456789abc n=1 -->"
	comments := []gen.CommentOut{{Author: "author", Body: marker + other}}
	assert.True(t, AmbiguousFindingMarker(issue, comments, 0))
	assert.True(t, AmbiguousFindingMarker(issue, comments, 1))
	assert.False(t, AmbiguousFindingMarker(issue, comments, 2))
	comments[0].Author = "reviewer"
	assert.False(t, AmbiguousFindingMarker(issue, comments, 0))
	comments[0].Author = "author"
	comments[0].Body = "ordinary discussion"
	assert.False(t, AmbiguousFindingMarker(issue, comments, 0))
}
