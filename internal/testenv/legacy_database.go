package testenv

import (
	"database/sql"
	_ "embed"
	"testing"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// The schema was created by roborev v0.71.0.
//
//go:embed testdata/schema-v0.71.0.sql
var v071Schema string

// CreateV071Database creates a synthetic pre-0.72 history at path.
func CreateV071Database(t testing.TB, path string) {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	require.NoError(t, err)
	defer db.Close()
	_, err = db.ExecContext(t.Context(), v071Schema+`
INSERT INTO repos (id, root_path, name) VALUES (1, '/example/project', 'project'), (2, '/other/project', 'project');
INSERT INTO commits (id, repo_id, sha, author, subject, timestamp) VALUES (2, 1, 'abc123', 'author', 'subject', '2025-01-01T00:00:00Z');
INSERT INTO review_jobs (id, repo_id, commit_id, git_ref, agent, status, prompt) VALUES (7, 1, 2, 'abc123', 'test', 'done', 'Review it');
INSERT INTO review_jobs (id, repo_id, git_ref, agent, status, prompt) VALUES (9, 2, 'def', 'test', 'done', 'Review it');
INSERT INTO reviews (id, job_id, agent, prompt, output, closed, verdict_bool) VALUES (8, 7, 'test', 'Review it', 'No issues found.', 1, 0);
INSERT INTO responses (job_id, responder, response) VALUES (7, 'dev', 'comment');`)
	require.NoError(t, err)
	require.NoError(t, db.Close())
}
