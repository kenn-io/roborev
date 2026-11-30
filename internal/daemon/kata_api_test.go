package daemon

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	jsonv2 "encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	katagen "go.kenn.io/kata/pkg/client/generated"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/internal/kata/katafake"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
	apiclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
	"go.kenn.io/roborev/pkg/structuredreview"
)

const kataTestCredential = "synthetic-kata-credential"

// kataAPIServer is a daemon whose Kata connection points at a fake Kata.
func kataAPIServer(t *testing.T) (*Server, *katafake.Server) {
	t.Helper()
	fake := katafake.New(t)
	server, _, _ := newTestServer(t)
	enableKataConnection(server, fake)
	return server, fake
}

func kataGet(t *testing.T, server *Server, path string, query url.Values) *httptest.ResponseRecorder {
	t.Helper()
	target := path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, target, nil))
	return w
}

func kataPost(t *testing.T, server *Server, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	server.httpServer.Handler.ServeHTTP(w, testutil.MakeJSONRequest(t, http.MethodPost, path, body))
	return w
}

func decodeKata[T any](t *testing.T, w *httptest.ResponseRecorder) T {
	t.Helper()
	var out T
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out), w.Body.String())
	return out
}

func TestKataStatusWithoutConnectionRequests(t *testing.T) {
	t.Run("KataStatusDisabledMakesNoRequest", func(t *testing.T) {
		fake := katafake.New(t)
		server, _, _ := newTestServer(t)
		server.configWatcher.Config().Integrations.Kata = config.KataIntegrationConfig{Endpoint: fake.URL(), DefaultProject: "reviews"}

		w := kataGet(t, server, "/api/kata/status", nil)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		status := decodeKata[KataStatusBody](t, w)
		assert.False(t, status.Enabled)
		assert.Equal(t, "disabled", status.State)
		assert.Empty(t, fake.AllRequests())
	})
	t.Run("KataStatusConnectionOnlyDoesNotContactKata", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		w := kataGet(t, server, "/api/kata/status", url.Values{"connection_only": {"true"}})
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		status := decodeKata[KataStatusBody](t, w)
		assert.True(t, status.Enabled)
		assert.Empty(t, fake.AllRequests())
	})
}

func TestKataStatusReportsTheConnection(t *testing.T) {
	server, fake := kataAPIServer(t)
	w := kataGet(t, server, "/api/kata/status", url.Values{"project": {"other"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	status := decodeKata[KataStatusBody](t, w)
	assert.True(t, status.Enabled)
	assert.Equal(t, "ready", status.State, status.Message)
	assert.Equal(t, "other", status.Project, "the requested project is in effect")
	assert.Equal(t, "reviews", status.DefaultProject)
	assert.Equal(t, "v0.19.0", status.ServerVersion)
	assert.Equal(t, "0.28.0", status.APISchemaVersion)
	assert.NotContains(t, w.Body.String(), kataTestCredential)
	assert.NotContains(t, w.Body.String(), fake.URL(), "the endpoint stays on the daemon")

	w = kataGet(t, server, "/api/kata/status", nil)
	assert.Equal(t, "reviews", decodeKata[KataStatusBody](t, w).Project, "an unbound repository uses default_project")

	w = kataGet(t, server, "/api/kata/status", url.Values{"project": {"ghost"}})
	status = decodeKata[KataStatusBody](t, w)
	assert.Equal(t, "project_not_found", status.State)
	assert.Equal(t, "ghost", status.Project)
}

func TestKataStatusResolvesWorkspaceAlias(t *testing.T) {
	server, fake := kataAPIServer(t)
	const identity = "code.example/Team/Review-Repo"
	fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != "/api/v1/projects/resolve" {
			return false
		}
		fake.Reply(w, katagen.ProjectResolveBody{
			Project: fake.Projects[1],
			Alias: katagen.ProjectAlias{
				AliasIdentity: identity, AliasKind: "git", ID: 1, ProjectID: fake.Projects[1].ID,
				CreatedAt: time.Unix(0, 0).UTC(),
			},
		})
		return true
	}

	query := url.Values{
		"workspace_alias_identity": {identity},
		"workspace_alias_kind":     {"git"},
	}
	w := kataGet(t, server, "/api/kata/status", query)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	status := decodeKata[KataStatusBody](t, w)
	assert.Equal(t, "ready", status.State, status.Message)
	assert.Equal(t, "other", status.Project, "the alias resolves to the canonical project name")

	requests := fake.Requests()
	require.Len(t, requests, 1)
	assert.Equal(t, http.MethodPost, requests[0].Method)
	assert.Equal(t, "/api/v1/projects/resolve", requests[0].Path)
}

func TestKataStatusStates(t *testing.T) {
	t.Run("old server", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.APISchema = "0.27.0"
		status := decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil))
		assert.Equal(t, "ready", status.State)
		fake.APISchema = "0.20.0"
		assert.Equal(t, "incompatible", decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil)).State)
	})
	t.Run("credential rejected", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.Token = "a-different-credential"
		assert.Equal(t, "authentication_required", decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil)).State)
	})
	t.Run("unreachable", func(t *testing.T) {
		server, _ := kataAPIServer(t)
		listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		addr := listener.Addr().String()
		require.NoError(t, listener.Close())
		server.configWatcher.Config().Integrations.Kata.Endpoint = "http://" + addr
		assert.Equal(t, "unreachable", decodeKata[KataStatusBody](t, kataGet(t, server, "/api/kata/status", nil)).State)
	})
}

func TestKataIssuesListsTheDefaultProjectForTheCaller(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.AddIssue(7, "aaa1", "In reviews", "body", "bug")
	fake.AddIssue(8, "bbb2", "In other", "")
	closed := fake.AddIssue(7, "ccc3", "Closed", "")
	closed.Out.Status = "closed"
	// The daemon's own directory carries a binding that must not be consulted.
	stray := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(stray, ".kata.toml"), []byte("version = 1\n[project]\nname = \"other\"\n"), 0o600))
	t.Chdir(stray)

	w := kataGet(t, server, "/api/kata/issues", nil)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	out := decodeKata[struct{ Issues []KataIssue }](t, w)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, "aaa1", out.Issues[0].ShortID)
	assert.Equal(t, []string{"bug"}, out.Issues[0].Labels)

	w = kataGet(t, server, "/api/kata/issues", url.Values{"project": {"other"}, "status": {"all"}})
	out = decodeKata[struct{ Issues []KataIssue }](t, w)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, "bbb2", out.Issues[0].ShortID)

	w = kataGet(t, server, "/api/kata/issues", url.Values{"unlimited": {"true"}, "status": {"closed"}})
	out = decodeKata[struct{ Issues []KataIssue }](t, w)
	require.Len(t, out.Issues, 1)
	assert.Equal(t, "ccc3", out.Issues[0].ShortID)
}

func TestKataEndpointsRejectInvalidOrUnavailableConnections(t *testing.T) {
	t.Run("KataResponseRejectsInvalidRequestsBeforeWriting", kataResponseRejectsInvalidRequestsBeforeWriting)
	t.Run("KataIssuesRejectsBadInput", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		for name, tc := range map[string]struct {
			query url.Values
			want  int
		}{
			"status":  {url.Values{"status": {"stale"}}, http.StatusBadRequest},
			"project": {url.Values{"project": {"ghost"}}, http.StatusNotFound},
		} {
			w := kataGet(t, server, "/api/kata/issues", tc.query)
			assert.Equal(t, tc.want, w.Code, "%s: %s", name, w.Body.String())
		}
		for _, r := range fake.Requests() {
			assert.NotContains(t, r.Path, "/issues", "a rejected request reads nothing: %s", r.Path)
		}
	})
	t.Run("KataWorkspaceAliasCannotBeCombinedWithProjectName", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		query := url.Values{
			"project":                  {"reviews"},
			"workspace_alias_identity": {"code.example/team/repo"},
			"workspace_alias_kind":     {"git"},
		}
		w := kataGet(t, server, "/api/kata/issues", query)
		assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())

		assert.Empty(t, fake.AllRequests(), "ambiguous selection never reaches Kata")
	})
	t.Run("KataEndpointsRefuseWhenTheConnectionIsOffOrBroken", func(t *testing.T) {
		marker := kataOnPathMarker(t)
		server, _, _ := newTestServer(t)
		for _, call := range []func() *httptest.ResponseRecorder{
			func() *httptest.ResponseRecorder { return kataGet(t, server, "/api/kata/issues", nil) },
			func() *httptest.ResponseRecorder {
				return kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"abc4"}})
			},
		} {
			w := call()
			assert.Equal(t, http.StatusConflict, w.Code, "disabled: %s", w.Body.String())
		}

		credentialPath := filepath.Join(t.TempDir(), "missing")
		server.configWatcher.Config().Integrations.Kata = config.KataIntegrationConfig{Enabled: true, Endpoint: "https://kata.example.com", APIKeyFile: credentialPath}
		for _, call := range []func() *httptest.ResponseRecorder{
			func() *httptest.ResponseRecorder { return kataGet(t, server, "/api/kata/issues", nil) },
			func() *httptest.ResponseRecorder {
				return kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"abc4"}})
			},
		} {
			w := call()
			assert.Equal(t, http.StatusBadGateway, w.Code, "broken: %s", w.Body.String())
			assert.NotContains(t, w.Body.String(), kataTestCredential)
			assert.NotContains(t, w.Body.String(), credentialPath)
		}
		assert.NoFileExists(t, marker, "the daemon never falls back to the kata CLI")
	})
	t.Run("KataEndpointsMapKataFailures", func(t *testing.T) {
		server, fake := kataAPIServer(t)
		fake.Token = "another-credential"
		w := kataGet(t, server, "/api/kata/issues", nil)
		assert.Equal(t, http.StatusBadGateway, w.Code, w.Body.String())
		assert.NotContains(t, w.Body.String(), kataTestCredential)
		assert.NotContains(t, w.Body.String(), "another-credential")
	})
}

func TestKataIssueShowsOneIssue(t *testing.T) {
	server, fake := kataAPIServer(t)
	fake.AddIssue(7, "aaa1", "In reviews", "the body", "bug")
	fake.AddIssue(8, "bbb2", "In other", "")

	w := kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"aaa1"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	issue := decodeKata[KataIssue](t, w)
	assert.Equal(t, "reviews#aaa1", issue.QualifiedID)
	assert.Equal(t, "the body", issue.Body)
	var reads int
	for _, request := range fake.AllRequests() {
		if request.Method == http.MethodGet && request.Path == "/api/v1/projects/7/issues/aaa1" {
			reads++
		}
	}
	assert.Equal(t, 1, reads)

	issue = decodeKata[KataIssue](t, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"bbb2"}, "project": {"other"}}))
	assert.Equal(t, "other#bbb2", issue.QualifiedID)

	issue = decodeKata[KataIssue](t, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"other#bbb2"}}))
	assert.Equal(t, "other#bbb2", issue.QualifiedID, "a qualified ref selects its own project")
	issue = decodeKata[KataIssue](t, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"other#bbb2"}, "project": {"other"}}))
	assert.Equal(t, "other#bbb2", issue.QualifiedID)
	before := len(fake.AllRequests())
	w = kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"other#bbb2"}, "project": {"reviews"}})
	assert.Equal(t, http.StatusBadRequest, w.Code, w.Body.String())
	assert.Len(t, fake.AllRequests(), before)

	assert.Equal(t, http.StatusNotFound, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"zzzz"}}).Code)
	for _, ref := range []string{"a/b", "../x", "other#", "#abc4"} {
		assert.Equal(t, http.StatusBadRequest, kataGet(t, server, "/api/kata/issue", url.Values{"ref": {ref}}).Code, ref)
	}
	assert.Equal(t, http.StatusUnprocessableEntity, kataGet(t, server, "/api/kata/issue", nil).Code, "ref is required")
	moved := fake.AddIssue(8, "def5", "Moved", "")
	fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		switch r.URL.Path {
		case "/api/v1/projects/7/issues/abc4":
			fake.Reply(w, katagen.ShowIssueResponseBody{Issue: katagen.ShowIssueOut{ProjectID: moved.Out.ProjectID, UID: moved.Out.UID, ShortID: moved.Out.ShortID, Title: moved.Out.Title, Status: moved.Out.Status}})
		case "/api/v1/projects/8":
			fake.Reply(w, katagen.ShowProjectResponseBody{Project: fake.Projects[1]})
		default:
			return false
		}
		return true
	}
	w = kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"reviews#abc4"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, "other#def5", decodeKata[KataIssue](t, w).QualifiedID)
}

func TestKataPublicationRoutesRejectMissingReview(t *testing.T) {
	server, _ := kataAPIServer(t)
	get := kataGet(t, server, "/api/kata/publication", url.Values{"job_id": {"12345"}})
	assert.Equal(t, http.StatusNotFound, get.Code)
	post := kataPost(t, server, "/api/kata/publication", KataPublicationRequest{JobID: 12345, Findings: "comments"})
	assert.Equal(t, http.StatusNotFound, post.Code)
	invalid := kataPost(t, server, "/api/kata/publication", KataPublicationRequest{JobID: 12345, Findings: "unknown"})
	assert.Equal(t, http.StatusBadRequest, invalid.Code)
}

func TestKataIssueFullCommentsAndAttribution(t *testing.T) {
	server, fake := kataAPIServer(t)
	issue := fake.AddIssue(7, "abc1", "title", "body")
	issue.Comments = []katagen.CommentOut{{UID: "root-uid", Handle: new("c:root"), Body: "root text", Author: "actual-author"}, {UID: "reply-uid", Handle: new("c:reply"), Body: "reply text", Author: "responder", ReplyToUID: new("root-uid"), ReplyKind: new("reply")}}
	w := kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"abc1"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeKata[KataIssue](t, w)
	assert.Equal(t, issue.Out.UID, got.UID)
	assert.NotEmpty(t, got.ProjectUID)
	require.NotNil(t, got.CommentsComplete)
	assert.True(t, *got.CommentsComplete)
	require.Len(t, got.Comments, 2)
	assert.Equal(t, "actual-author", got.Comments[0].Author)
	assert.Equal(t, "reply text", got.Comments[1].Body)
	assert.Equal(t, "responder", got.Comments[1].Author)
	require.NotNil(t, got.Comments[1].ReplyToUID)
	assert.Equal(t, "root-uid", *got.Comments[1].ReplyToUID)
	require.NotNil(t, got.Comments[1].ReplyKind)
	assert.Equal(t, "reply", *got.Comments[1].ReplyKind)
}

func TestKataIssueHugeUntrustedFindingCount(t *testing.T) {
	server, fake := kataAPIServer(t)
	issue := fake.AddIssue(7, "large-count", "title", "body")
	count := 3
	issue.Out.Metadata = map[string]any{"roborev.version": 1, "roborev.review_uuid": testUUID("remote-review").String(), "roborev.document_hash": strings.Repeat("a", 64), "roborev.policy": "comments", "roborev.completed_at": time.Now().UTC().Format(time.RFC3339Nano), "roborev.finding_count": count}
	w := kataGet(t, server, "/api/kata/issue", url.Values{"ref": {"large-count"}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeKata[KataIssue](t, w)
	require.NotNil(t, got.Envelope)
	assert.Equal(t, count, got.Envelope.FindingCount)
	require.Len(t, got.Roots, 1)
	assert.Equal(t, "missing", got.Roots[0].State)
	require.NotNil(t, got.Roots[0].EndPosition)
	assert.Equal(t, count-1, *got.Roots[0].EndPosition)
}

func TestKataPublicationDiscoversUnmarkedReview(t *testing.T) {
	fake := katafake.New(t)
	tc := newWorkerTestContext(t, 1)
	job := tc.createAndClaimJob(t, "synced-review", "worker")
	doc := structuredreview.Document{SchemaVersion: structuredreview.SchemaVersion, Summary: "summary", Verdict: structuredreview.VerdictFail, Findings: []structuredreview.Finding{{Severity: "high", Problem: "problem", Fix: "fix"}}}
	raw, err := json.Marshal(doc)
	require.NoError(t, err)
	require.NoError(t, tc.DB.CompleteJobResult(job.ID, "test", storage.ReviewCompletion{StructuredOutput: raw, Verdict: storage.VerdictFail}))
	review, err := tc.DB.GetReviewByJobID(job.ID)
	require.NoError(t, err)
	record, err := tc.DB.GetKataPublication(t.Context(), job.ID)
	require.NoError(t, err)
	require.Nil(t, record.Marker)
	issue := fake.AddIssue(7, "synthetic", "findings", "body", "roborev")
	issue.Out.Metadata = map[string]any{"roborev.version": 1, "roborev.review_uuid": record.ReviewUUID.String(), "roborev.document_hash": record.DocumentHash, "roborev.policy": "summary", "roborev.completed_at": review.CreatedAt.UTC().Format(time.RFC3339Nano), "roborev.finding_count": 1}
	text := "Finding 1 from a roborev review."
	digest := sha256.Sum256([]byte(text))
	marker := fmt.Sprintf("%s\n\n<!-- roborev:v1 review=%s position=0 digest=%x -->", text, record.ReviewUUID, digest)
	issue.Comments = []katagen.CommentOut{{UID: "root-uid", Handle: new("c:root"), Body: marker, Author: "service"}}
	// Other complete publications in the same project must not make this
	// review ambiguous when the server applies the metadata selector.
	for _, id := range []string{"11111111-1111-4111-8111-111111111111", "22222222-2222-4222-8222-222222222222"} {
		other := fake.AddIssue(7, id, "findings", "body", "roborev")
		other.Out.Metadata = make(map[string]any, len(issue.Out.Metadata))
		maps.Copy(other.Out.Metadata, issue.Out.Metadata)
		other.Out.Metadata["roborev.review_uuid"] = id
		other.Comments = []katagen.CommentOut{{UID: id, Handle: new("c:other"), Body: fmt.Sprintf("%s\n\n<!-- roborev:v1 review=%s position=0 digest=%x -->", text, id, digest), Author: "service"}}
	}
	cfg := kataConnectionConfig(fake)
	// A synced machine has no local publication hook or marker.
	server := newServerWithLogs(tc.DB, cfg, "", newTestErrorLog(), newTestActivityLog())
	t.Cleanup(func() { _ = server.Close() })
	w := kataGet(t, server, "/api/kata/publication", url.Values{"job_id": {fmt.Sprint(job.ID)}})
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got := decodeKata[KataPublicationBody](t, w)
	assert.Equal(t, "complete", got.State)
	assert.Equal(t, "summary", got.Policy)
	require.Len(t, got.Roots, 1)
	assert.Equal(t, "service", got.Roots[0].Comment.Author)
	// Expired manual create still performs read-only discovery, even with no hook.
	completed := time.Now().UTC().Add(-8 * 24 * time.Hour).Truncate(time.Second)
	_, err = tc.DB.ExecContext(t.Context(), `UPDATE reviews SET created_at = ? WHERE job_id = ?`, completed.Format(time.RFC3339), job.ID)
	require.NoError(t, err)
	issue.Out.Metadata["roborev.completed_at"] = completed.Format(time.RFC3339Nano)
	before := len(fake.AllRequests())
	expired := kataPost(t, server, "/api/kata/publication", KataPublicationRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, expired.Code, expired.Body.String())
	expiredBody := decodeKata[KataPublicationBody](t, expired)
	assert.True(t, expiredBody.Expired)
	assert.Equal(t, "complete", expiredBody.State)
	assert.Empty(t, expiredBody.Message)
	issue.Comments = nil
	partial := kataPost(t, server, "/api/kata/publication", KataPublicationRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, partial.Code, partial.Body.String())
	partialBody := decodeKata[KataPublicationBody](t, partial)
	assert.Equal(t, "partial", partialBody.State)
	assert.Contains(t, partialBody.Message, "expired")
	issue.Out.Metadata["roborev.version"] = 2
	invalid := kataPost(t, server, "/api/kata/publication", KataPublicationRequest{JobID: job.ID})
	require.Equal(t, http.StatusOK, invalid.Code, invalid.Body.String())
	invalidBody := decodeKata[KataPublicationBody](t, invalid)
	assert.NotContains(t, invalidBody.Message, "expired")
	assert.NotEmpty(t, invalidBody.Message)
	for _, request := range fake.AllRequests()[before:] {
		assert.NotEqual(t, http.MethodPost, request.Method)
	}
	after, err := tc.DB.GetKataPublication(t.Context(), job.ID)
	require.NoError(t, err)
	assert.Nil(t, after.Marker)
	require.NoError(t, tc.DB.AuthorizeKataPublication(t.Context(), after, storage.KataPublicationSeed{Endpoint: fake.URL(), Project: "reviews", Policy: "summary"}))
	issue.Out.Metadata["roborev.version"] = 1
	mismatch := kataPost(t, server, "/api/kata/publication", KataPublicationRequest{JobID: job.ID, Findings: "comments"})
	assert.Equal(t, http.StatusConflict, mismatch.Code, mismatch.Body.String())
	assert.Contains(t, mismatch.Body.String(), "saved publication policy cannot be changed")
	for _, req := range fake.AllRequests() {
		assert.NotEqual(t, http.MethodPost, req.Method)
	}
}

func TestKataIssueRejectsFuturePublicationEnvelope(t *testing.T) {
	server, fake := kataAPIServer(t)
	issue := fake.AddIssue(7, "future", "title", "body")
	query := url.Values{"ref": {"future"}}

	issue.Out.Metadata = map[string]any{"roborev.version": 2, "roborev.review_uuid": testUUID("future-review").String()}
	future := kataGet(t, server, "/api/kata/issue", query)
	assert.Equal(t, http.StatusBadGateway, future.Code, future.Body.String())
}

func kataResponseRejectsInvalidRequestsBeforeWriting(t *testing.T) {
	server, fake := kataAPIServer(t)
	base := KataResponseRequest{Project: "reviews", DestinationID: "wrong", Teammate: "roborev", IssueUID: "issue-uid", TargetUID: "01AAAAAAAAAAAAAAAAAAABC123", Kind: "reply", Body: "text", IdempotencyKey: "key"}
	for _, tc := range []struct {
		name         string
		request      KataResponseRequest
		status       int
		message      string
		projectReads int
	}{
		{"missing fields", KataResponseRequest{}, http.StatusBadRequest, "missing destination or target", 0},
		{"invalid key", func() KataResponseRequest { r := base; r.IdempotencyKey = ""; return r }(), http.StatusBadRequest, "invalid idempotency key", 0},
		{"teammate", func() KataResponseRequest { r := base; r.Teammate = "other"; return r }(), http.StatusConflict, "teammate changed", 0},
		{"destination", base, http.StatusConflict, "destination changed", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			before := len(fake.AllRequests())
			w := kataPost(t, server, "/api/kata/response", tc.request)
			assert.Equal(t, tc.status, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), tc.message)
			var projectReads int
			for _, request := range fake.AllRequests()[before:] {
				assert.NotEqual(t, http.MethodPost, request.Method)
				if request.Method == http.MethodGet && request.Path == "/api/v1/projects" {
					projectReads++
				}
			}
			assert.Equal(t, tc.projectReads, projectReads)
		})
	}
}

func TestKataResponseWritesSelectedReplyAndReadsItBack(t *testing.T) {
	server, fake := kataAPIServer(t)
	issue := fake.AddIssue(8, "a123", "findings", "body")
	reviewID := "11111111-1111-4111-8111-111111111111"
	issue.Out.Metadata = map[string]any{"roborev.version": 1, "roborev.review_uuid": reviewID, "roborev.document_hash": strings.Repeat("a", 64), "roborev.policy": "summary", "roborev.completed_at": "2026-01-02T03:04:05Z", "roborev.finding_count": 1}
	text := "Finding 1 from a roborev review."
	digest := sha256.Sum256([]byte(text))
	root := katagen.CommentOut{UID: "01AAAAAAAAAAAAAAAAAAABC123", IssueID: issue.Out.ID, Handle: new("c:abc123"), Body: fmt.Sprintf("%s\n\n<!-- roborev:v1 review=%s position=0 digest=%x -->", text, reviewID, digest), Author: "service"}
	prior := katagen.CommentOut{UID: "01BBBBBBBBBBBBBBBBBBDEF456", IssueID: issue.Out.ID, Handle: new("c:def456"), Body: "earlier reply", Author: "teammate", ReplyToUID: &root.UID, ReplyKind: new("reply")}
	issue.Comments = []katagen.CommentOut{root, prior}
	var request katagen.CommentRequestBody
	var requestErr error
	var requestKey string
	var rejectValidation, rejectConflict, probeConfig bool
	var producerLimit int
	fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodPost {
			return false
		}
		if probeConfig {
			// A producer HTTP callback must be able to reload the global config.
			server.configWatcher.cfgMu.Lock()
			server.configWatcher.cfgMu.Unlock()
		}
		raw, readErr := io.ReadAll(r.Body)
		if readErr != nil {
			requestErr = readErr
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		if producerLimit > 0 && len(raw) > producerLimit {
			fake.Fail(w, http.StatusRequestEntityTooLarge, "body_too_large", "synthetic producer limit")
			return true
		}
		requestErr = json.Unmarshal(raw, &request)
		requestKey = r.Header.Get("Idempotency-Key")
		if requestErr != nil || request.ReplyTo == nil || request.Kind == nil || request.Teammate == nil {
			w.WriteHeader(http.StatusBadRequest)
			return true
		}
		if rejectConflict {
			fake.Fail(w, http.StatusConflict, "idempotency_mismatch", "synthetic conflict")
			return true
		}
		if rejectValidation {
			fake.Fail(w, http.StatusBadRequest, "validation", "synthetic evidence error")
			return true
		}
		saved := katagen.CommentOut{UID: fmt.Sprintf("01%024d", len(issue.Comments)+1), IssueID: issue.Out.ID, Handle: new("c:789012"), Body: request.Body, Author: "actual-author", Teammate: request.Teammate, ReplyToUID: request.ReplyTo, ReplyKind: new(string(*request.Kind))}
		issue.Comments = append(issue.Comments, saved)
		fake.Reply(w, map[string]any{"changed": true, "issue": map[string]any{"id": issue.Out.ID, "uid": issue.Out.UID, "project_id": 8}, "comment": map[string]any{"uid": saved.UID, "issue_id": issue.Out.ID, "body": saved.Body, "author": saved.Author, "teammate": *saved.Teammate, "reply_to_uid": *saved.ReplyToUID, "reply_kind": *saved.ReplyKind}})
		return true
	}
	read := kataGet(t, server, "/api/kata/issue", url.Values{"ref": {issue.Out.UID}, "project": {"other"}})
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	full := decodeKata[KataIssue](t, read)
	for _, tc := range []struct {
		name    string
		mutate  func()
		status  int
		message string
	}{
		{"removed target", func() { issue.Comments = issue.Comments[:1] }, http.StatusNotFound, "target comment not found"},
		{"edited root", func() { issue.Comments[0].Body += " changed" }, http.StatusBadRequest, "complete finding thread"},
		{"missing ancestor", func() { issue.Comments[1].ReplyToUID = new("01CCCCCCCCCCCCCCCCCCABC123") }, http.StatusBadRequest, "missing comment ancestor"},
		{"reparented", func() {
			issue.Comments = append(issue.Comments, katagen.CommentOut{UID: "01CCCCCCCCCCCCCCCCCCABC123", IssueID: issue.Out.ID, Body: "other root", Author: "service"})
			issue.Comments[1].ReplyToUID = &issue.Comments[2].UID
		}, http.StatusBadRequest, "complete finding thread"},
		{"foreign ownership", func() { issue.Comments[1].IssueID++ }, http.StatusBadRequest, "foreign comment"},
		{"cycle", func() {
			issue.Comments[0].ReplyToUID = &issue.Comments[1].UID
			issue.Comments[0].ReplyKind = new("reply")
		}, http.StatusBadRequest, "cyclic comment ancestry"},
		{"unsupported envelope", func() { issue.Out.Metadata["roborev.version"] = 2 }, http.StatusBadRequest, "unsupported publication envelope version"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := append([]katagen.CommentOut(nil), issue.Comments...)
			tc.mutate()
			defer func() { issue.Comments = original; issue.Out.Metadata["roborev.version"] = 1 }()
			before := len(fake.AllRequests())
			result := kataPost(t, server, "/api/kata/response", KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: prior.UID, Kind: "reply", Body: "evidence", IdempotencyKey: "Thread-Key"})
			assert.Equal(t, tc.status, result.Code, result.Body.String())
			assert.Contains(t, result.Body.String(), tc.message)
			for _, sent := range fake.AllRequests()[before:] {
				assert.NotEqual(t, http.MethodPost, sent.Method)
			}
		})
	}
	rejectValidation = true
	beforeInvalid := len(fake.AllRequests())
	invalid := kataPost(t, server, "/api/kata/response", KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: prior.UID, Kind: "confirm", Body: "short", IdempotencyKey: "Evidence-Key"})
	assert.Equal(t, http.StatusBadRequest, invalid.Code)
	assert.Contains(t, invalid.Body.String(), "validation")
	assert.Contains(t, invalid.Body.String(), "synthetic evidence error")
	assert.Equal(t, "short", request.Body)
	require.NotNil(t, request.Kind)
	assert.Equal(t, katagen.Confirm, *request.Kind)
	assert.Equal(t, "Evidence-Key", requestKey)
	assert.Nil(t, request.Force)
	var invalidPosts int
	for _, sent := range fake.AllRequests()[beforeInvalid:] {
		if sent.Method == http.MethodPost {
			invalidPosts++
		}
	}
	assert.Equal(t, 1, invalidPosts)
	assert.Len(t, issue.Comments, 2)
	rejectValidation = false
	rejectConflict = true
	conflict := kataPost(t, server, "/api/kata/response", KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: prior.UID, Kind: "reply", Body: "evidence", IdempotencyKey: "conflict"})
	assert.Equal(t, http.StatusConflict, conflict.Code, conflict.Body.String())
	assert.Contains(t, conflict.Body.String(), "idempotency_mismatch")
	assert.Contains(t, conflict.Body.String(), "synthetic conflict")
	rejectConflict = false
	lowercase := kataPost(t, server, "/api/kata/response", KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: strings.ToLower(prior.UID), Kind: "reply", Body: "lowercase", IdempotencyKey: "lowercase"})
	require.Equal(t, http.StatusOK, lowercase.Code, lowercase.Body.String())
	require.NotNil(t, request.ReplyTo)
	assert.Equal(t, prior.UID, *request.ReplyTo)
	handle := kataPost(t, server, "/api/kata/response", KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: *prior.Handle, Kind: "reply", Body: "handle", IdempotencyKey: "handle"})
	assert.Equal(t, http.StatusConflict, handle.Code, handle.Body.String())
	issue.Comments = issue.Comments[:2]
	body := strings.Repeat("e", 40)
	probeConfig = true
	posted := kataPost(t, server, "/api/kata/response", KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: prior.UID, Kind: "refute", Body: body, IdempotencyKey: "Exact-Key"})
	require.Equal(t, http.StatusOK, posted.Code, posted.Body.String())
	probeConfig = false
	receipt := decodeKata[KataReplyReceipt](t, posted)
	require.NoError(t, requestErr)
	require.NotNil(t, request.ReplyTo)
	require.NotNil(t, request.Kind)
	assert.Equal(t, prior.UID, *request.ReplyTo)
	assert.Equal(t, katagen.Refute, *request.Kind)
	assert.Equal(t, "Exact-Key", requestKey)
	assert.Nil(t, request.Force)
	assert.Equal(t, "actual-author", receipt.Author)
	assert.Equal(t, "roborev", receipt.Teammate)
	assert.True(t, receipt.Changed)
	read = kataGet(t, server, "/api/kata/issue", url.Values{"ref": {issue.Out.UID}, "project": {"other"}})
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	full = decodeKata[KataIssue](t, read)
	require.Len(t, full.Comments, 3)
	assert.Equal(t, body, full.Comments[2].Body)
	assert.Equal(t, prior.UID, *full.Comments[2].ReplyToUID)

	// Exercise the registered route with the exact JSON-v2 producer sizes.
	kind := katagen.Reply
	wire := katagen.CommentRequestBody{Actor: new(kata.WriteActor), Body: "", Kind: &kind, ReplyTo: &prior.UID, Teammate: new("roborev")}
	emptyWire, encodeErr := jsonv2.Marshal(wire, jsonv2.Deterministic(true))
	require.NoError(t, encodeErr)
	route := httptest.NewServer(server.Handler())
	t.Cleanup(route.Close)
	generatedClient, clientErr := apiclient.NewWithHTTPClient(route.URL, route.Client())
	require.NoError(t, clientErr)
	rejectConflict = true
	_, conflictErr := generatedClient.KataResponse(t.Context(), &generated.KataResponseRequestOptions{Body: &generated.KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: prior.UID, Kind: "reply", Body: "evidence", IdempotencyKey: "conflict"}})
	problem, ok := errors.AsType[generated.ErrorModel](conflictErr)
	require.True(t, ok)
	require.NotNil(t, problem.Status)
	assert.EqualValues(t, http.StatusConflict, *problem.Status)
	require.NotNil(t, problem.Detail)
	assert.Contains(t, *problem.Detail, "idempotency_mismatch")
	assert.Contains(t, *problem.Detail, "synthetic conflict")
	rejectConflict = false
	const boundary = 4096
	for _, tc := range []struct {
		name, content, encoding string
		producerSize            int
		accepted                bool
	}{
		{"producer N-1", strings.Repeat("x", boundary-1-len(emptyWire)), "direct", boundary - 1, true},
		{"producer N", strings.Repeat("x", boundary-len(emptyWire)), "direct", boundary, true},
		{"producer N+1", strings.Repeat("x", boundary+1-len(emptyWire)), "direct", boundary + 1, false},
		{"generated HTML escaping", strings.Repeat("<", 360000), "generated", 0, true},
		{"direct expanded JSON", strings.Repeat("x", 360000), "expanded", 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			producerLimit = 0
			if tc.producerSize != 0 {
				producerLimit = boundary
			}
			wire.Body = tc.content
			encoded, encodeErr := jsonv2.Marshal(wire, jsonv2.Deterministic(true))
			require.NoError(t, encodeErr)
			if tc.producerSize != 0 {
				require.Len(t, encoded, tc.producerSize)
			}
			requestBody := KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: prior.UID, Kind: "reply", Body: tc.content, IdempotencyKey: "Boundary-Key"}
			before := len(fake.AllRequests())
			var status int
			var reply KataReplyReceipt
			var wrapperBytes int64
			if tc.encoding == "generated" {
				input := generated.KataResponseRequest{Project: requestBody.Project, DestinationID: requestBody.DestinationID, Teammate: requestBody.Teammate, IssueUID: requestBody.IssueUID, TargetUID: requestBody.TargetUID, Kind: requestBody.Kind, Body: requestBody.Body, IdempotencyKey: requestBody.IdempotencyKey}
				got, callErr := generatedClient.KataResponse(t.Context(), &generated.KataResponseRequestOptions{Body: &input}, func(_ context.Context, r *http.Request) error { wrapperBytes = r.ContentLength; return nil })
				require.NoError(t, callErr)
				reply = KataReplyReceipt{UID: got.UID, Author: got.Author, Teammate: got.Teammate, Changed: got.Changed, Body: got.Body}
				status = http.StatusOK
			} else {
				raw, marshalErr := json.Marshal(requestBody)
				require.NoError(t, marshalErr)
				if tc.encoding == "expanded" {
					original := append([]byte(`"body":"`), bytes.Repeat([]byte("x"), len(tc.content))...)
					replacement := append([]byte(`"body":"`), bytes.Repeat([]byte(`\u0078`), len(tc.content))...)
					require.Contains(t, string(raw), string(original))
					raw = bytes.Replace(raw, original, replacement, 1)
				}
				wrapperBytes = int64(len(raw))
				r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/kata/response", bytes.NewReader(raw))
				r.Header.Set("Content-Type", "application/json")
				w := httptest.NewRecorder()
				server.Handler().ServeHTTP(w, r)
				status = w.Code
				if tc.accepted {
					reply = decodeKata[KataReplyReceipt](t, w)
				} else {
					assert.Contains(t, w.Body.String(), "body_too_large")
					assert.Contains(t, w.Body.String(), "synthetic producer limit")
				}
			}
			if tc.encoding == "generated" || tc.encoding == "expanded" {
				assert.Greater(t, wrapperBytes, int64(2<<20))
			}
			if tc.producerSize == boundary-1 {
				assert.Greater(t, wrapperBytes, int64(boundary))
			}
			var posts []katafake.Request
			for _, sent := range fake.AllRequests()[before:] {
				if sent.Method == http.MethodPost {
					posts = append(posts, sent)
				}
			}
			if !tc.accepted {
				assert.Equal(t, http.StatusBadRequest, status)
				require.Len(t, posts, 1)
				assert.Equal(t, encoded, posts[0].Body)
				return
			}
			require.Equal(t, http.StatusOK, status)
			require.Len(t, posts, 1)
			assert.Equal(t, encoded, posts[0].Body)
			assert.Equal(t, requestBody.IdempotencyKey, posts[0].Header.Get("Idempotency-Key"))
			assert.Equal(t, tc.content, request.Body)
			require.NotNil(t, request.ReplyTo)
			assert.Equal(t, prior.UID, *request.ReplyTo)
			require.NotNil(t, request.Kind)
			assert.Equal(t, kind, *request.Kind)
			assert.Equal(t, "actual-author", reply.Author)
			assert.Equal(t, "roborev", reply.Teammate)
			assert.Equal(t, tc.content, reply.Body)
		})
	}
	// The successful response may have been lost. A fresh read after a teammate
	// change must not turn the same key into a different producer request.
	server.configWatcher.cfgMu.Lock()
	server.configWatcher.cfg.Integrations.Kata.Teammate = "new-teammate"
	server.configWatcher.reloadCounter++
	server.configWatcher.cfgMu.Unlock()
	read = kataGet(t, server, "/api/kata/issue", url.Values{"ref": {issue.Out.UID}, "project": {"other"}})
	require.Equal(t, http.StatusOK, read.Code, read.Body.String())
	updated := decodeKata[KataIssue](t, read)
	beforeChangeRetry := len(fake.AllRequests())
	retry := kataPost(t, server, "/api/kata/response", KataResponseRequest{Project: updated.Project, DestinationID: updated.DestinationID, Teammate: full.ReplyTeammate, IssueUID: updated.UID, TargetUID: prior.UID, Kind: "refute", Body: body, IdempotencyKey: "Exact-Key"})
	assert.Equal(t, http.StatusConflict, retry.Code, retry.Body.String())
	assert.Len(t, fake.AllRequests(), beforeChangeRetry)
}

func TestKataResponseRejectsDestinationChangesAtBarrier(t *testing.T) {
	for _, scenario := range []string{"project UID", "reload", "destination config"} {
		t.Run(scenario, func(t *testing.T) {
			server, fake := kataAPIServer(t)
			issue := fake.AddIssue(7, "a123", "findings", "body")
			reviewID := "11111111-1111-4111-8111-111111111111"
			issue.Out.Metadata = map[string]any{"roborev.version": 1, "roborev.review_uuid": reviewID, "roborev.document_hash": strings.Repeat("a", 64), "roborev.policy": "summary", "roborev.completed_at": "2026-01-02T03:04:05Z", "roborev.finding_count": 1}
			text := "Finding 1 from a roborev review."
			digest := sha256.Sum256([]byte(text))
			target := "01AAAAAAAAAAAAAAAAAAABC123"
			issue.Comments = []katagen.CommentOut{{UID: target, IssueID: issue.Out.ID, Handle: new("c:abc123"), Body: fmt.Sprintf("%s\n\n<!-- roborev:v1 review=%s position=0 digest=%x -->", text, reviewID, digest), Author: "service"}}
			read := kataGet(t, server, "/api/kata/issue", url.Values{"ref": {issue.Out.UID}, "project": {"reviews"}})
			require.Equal(t, http.StatusOK, read.Code, read.Body.String())
			full := decodeKata[KataIssue](t, read)
			request := KataResponseRequest{Project: full.Project, DestinationID: full.DestinationID, Teammate: full.ReplyTeammate, IssueUID: full.UID, TargetUID: target, Kind: "reply", Body: "evidence", IdempotencyKey: "Exact-Key"}
			configBefore := server.configWatcher.kataSnapshot()
			workersBefore := server.configWatcher.Config().MaxWorkers
			if scenario == "reload" {
				server.configWatcher.configPath = filepath.Join(t.TempDir(), "config.toml")
				updatedConfig := server.configWatcher.Config()
				updatedConfig.MaxWorkers++
				require.NoError(t, config.SaveGlobalTo(server.configWatcher.configPath, updatedConfig))
			}
			entered, resume := make(chan struct{}), make(chan struct{})
			var once sync.Once
			fake.Override = func(w http.ResponseWriter, r *http.Request) bool {
				if r.Method == http.MethodPost {
					fake.Reply(w, map[string]any{"changed": true, "issue": map[string]any{"id": issue.Out.ID, "uid": issue.Out.UID, "project_id": 7}, "comment": map[string]any{"uid": "reply-uid", "issue_id": issue.Out.ID, "body": "evidence", "author": "author", "teammate": "roborev", "reply_to_uid": target, "reply_kind": "reply"}})
					return true
				}
				path := "/api/v1/projects/7/issues/" + issue.Out.UID
				if scenario == "project UID" {
					path = "/api/v1/projects"
				}
				if r.Method == http.MethodGet && r.URL.Path == path {
					once.Do(func() { close(entered); <-resume })
				}
				return false
			}
			w := httptest.NewRecorder()
			httpReq := testutil.MakeJSONRequest(t, http.MethodPost, "/api/kata/response", request)
			done := make(chan struct{})
			go func() { defer close(done); server.httpServer.Handler.ServeHTTP(w, httpReq) }()
			select {
			case <-entered:
			case <-done:
				close(resume)
				require.Equal(t, "barrier reached", "request completed before barrier", w.Body.String())
			case <-t.Context().Done():
				close(resume)
				<-done
				require.NoError(t, t.Context().Err())
			}
			if scenario == "project UID" {
				fake.Projects[0].UID = "P9999999999999999999999999"
			} else if scenario == "reload" {
				server.configWatcher.reloadConfig()
				reloaded := server.configWatcher.kataSnapshot()
				assert.Equal(t, configBefore, reloaded)
				assert.Equal(t, workersBefore+1, server.configWatcher.Config().MaxWorkers)
			} else {
				server.configWatcher.cfgMu.Lock()
				server.configWatcher.cfg.Integrations.Kata.Teammate = "changed"
				server.configWatcher.cfgMu.Unlock()
			}
			close(resume)
			<-done
			if scenario == "reload" {
				assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
				return
			}
			assert.Equal(t, http.StatusConflict, w.Code, w.Body.String())
			if scenario == "project UID" {
				assert.Contains(t, w.Body.String(), "destination changed")
			} else {
				assert.Contains(t, w.Body.String(), "configuration changed")
			}
			for _, req := range fake.AllRequests() {
				assert.NotEqual(t, http.MethodPost, req.Method)
			}
		})
	}
}
