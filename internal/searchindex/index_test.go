package searchindex

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/vector"
	"go.kenn.io/kit/vector/sqlitevec"

	"go.kenn.io/roborev/internal/searchdoc"
)

func TestSidecarCapabilitiesAndPath(t *testing.T) {
	assert.Equal(t, "/data/reviews.search.db", PathFor("/data/reviews.db"))
	assert.Equal(t, "/data/reviews.sqlite.search.db", PathFor("/data/reviews.sqlite"))

	ctx := t.Context()
	index, err := Open(ctx, filepath.Join(t.TempDir(), "reviews.search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })

	_, err = index.db.ExecContext(ctx, `CREATE VIRTUAL TABLE capability_fts USING fts5(body)`)
	require.NoError(t, err)
	_, err = index.db.ExecContext(ctx, `INSERT INTO capability_fts(body) VALUES ('portable lexical search')`)
	require.NoError(t, err)
	var lexical string
	err = index.db.QueryRowContext(ctx,
		`SELECT body FROM capability_fts WHERE capability_fts MATCH 'lexical'`).Scan(&lexical)
	require.NoError(t, err)
	assert.Equal(t, "portable lexical search", lexical)

	_, err = index.db.ExecContext(ctx, `CREATE VIRTUAL TABLE capability_vec USING vec0(embedding float[2])`)
	require.NoError(t, err)
	_, err = index.db.ExecContext(ctx,
		`INSERT INTO capability_vec(rowid, embedding) VALUES (1, vec_f32(?))`, `[1,0]`)
	require.NoError(t, err)
	var rowID int64
	err = index.db.QueryRowContext(ctx, `
		SELECT rowid FROM capability_vec
		WHERE embedding MATCH vec_f32(?) ORDER BY distance LIMIT 1`, `[1,0]`).Scan(&rowID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), rowID)
}

func TestSidecarV2UpgradeRenumbersFTSAndKeepsVectors(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "reviews.search.db")
	index, err := Open(ctx, path)
	require.NoError(t, err)
	docs := []searchdoc.Document{testDocument(1, "alpha search term"), testDocument(2, "beta search term ОТЧЁТ Straße")}
	localSource := docs[0].Source
	localSource.ReviewUUID = ""
	local := searchdoc.Render(localSource)
	_, err = index.RefreshMirrorPage(ctx, docs, nil)
	require.NoError(t, err)
	// A stale local key can be inserted after the live UUID key.
	_, err = index.RefreshMirrorPage(ctx, []searchdoc.Document{local}, nil)
	require.NoError(t, err)
	require.NoError(t, index.vectors.EnsureGeneration(ctx, "gen-1",
		vector.Generation{Model: "test", Dimensions: 2}, sqlitevec.StateActive))
	require.NoError(t, index.vectors.SaveVectors(ctx, "gen-1", docs[0].DocKey, docs[0].ContentHash,
		[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}))
	require.NoError(t, index.vectors.SaveVectors(ctx, "gen-1", docs[1].DocKey, docs[1].ContentHash,
		[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}))
	downgrade := `
		UPDATE review_fts SET rowid = rowid + 100;
		DROP INDEX review_mirror_job_id;
		UPDATE search_meta SET value = '2' WHERE key = 'schema_version';`
	_, err = index.db.ExecContext(ctx, downgrade)
	require.NoError(t, err)
	// The upgrade itself writes folded text, leaving Open nothing to rewrite.
	require.NoError(t, upgradeSidecar(ctx, index.db))
	var upgraded string
	require.NoError(t, index.db.QueryRowContext(ctx,
		`SELECT content FROM review_fts WHERE doc_key = ?`, docs[1].DocKey).Scan(&upgraded))
	assert.Contains(t, upgraded, "отчет strasse")
	_, err = index.db.ExecContext(ctx, downgrade)
	require.NoError(t, err)
	require.NoError(t, index.Close())

	index, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })
	var version string
	err = index.db.QueryRowContext(ctx, `SELECT value FROM search_meta WHERE key = 'schema_version'`).Scan(&version)
	require.NoError(t, err)
	assert.Equal(t, "3", version)
	var jobIndex int
	err = index.db.QueryRowContext(ctx, `SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'review_mirror_job_id' AND tbl_name = 'review_mirror'`).Scan(&jobIndex)
	require.NoError(t, err)
	assert.Equal(t, 1, jobIndex)
	for _, key := range []string{local.DocKey, docs[0].DocKey, docs[1].DocKey} {
		var ftsRowID, mirrorRowID int64
		err = index.db.QueryRowContext(ctx, `SELECT rowid FROM review_fts WHERE doc_key = ?`, key).Scan(&ftsRowID)
		require.NoError(t, err)
		err = index.db.QueryRowContext(ctx, `SELECT rowid FROM review_mirror WHERE doc_key = ?`, key).Scan(&mirrorRowID)
		require.NoError(t, err)
		assert.Equal(t, mirrorRowID, ftsRowID)
	}
	seen := map[string]struct{}{}
	_, err = index.RefreshMirrorPage(ctx, docs, seen)
	require.NoError(t, err)
	_, err = index.DeleteMissing(ctx, seen)
	require.NoError(t, err)
	assert.Equal(t, 0, countRowsForDoc(t, index.db, "review_fts", local.DocKey))
	var key string
	err = index.db.QueryRowContext(ctx, `SELECT doc_key FROM review_fts WHERE review_fts MATCH 'alpha'`).Scan(&key)
	require.NoError(t, err)
	assert.Equal(t, docs[0].DocKey, key)
	hits, err := index.vectors.QueryGeneration(ctx, "gen-1", vector.Vector{1, 0}, 10)
	require.NoError(t, err)
	var hitKeys []string
	for _, hit := range hits {
		hitKeys = append(hitKeys, hit.Doc)
	}
	assert.ElementsMatch(t, []string{docs[0].DocKey, docs[1].DocKey}, hitKeys)
	pending, err := index.vectors.PendingForGeneration(ctx, "gen-1", nil, 10)
	require.NoError(t, err)
	assert.Empty(t, pending)
}

// A row converted by an earlier release or rule matches again before the first
// search, with no refresh.
func TestSidecarOpenRefoldsFTSRows(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "reviews.search.db")
	index, err := Open(ctx, path)
	require.NoError(t, err)
	doc := testDocument(1, "ОТЧЁТ")
	_, err = index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, nil)
	require.NoError(t, err)
	_, err = index.db.ExecContext(ctx, `INSERT OR REPLACE INTO review_fts(rowid, doc_key, content, identifiers)
		SELECT rowid, doc_key, content, identifiers FROM review_mirror`)
	require.NoError(t, err)
	require.NoError(t, index.Close())

	index, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })
	matches, err := flatten(index.SearchLexical(ctx, "ОТЧЁТ", SearchFilters{}, 10))
	require.NoError(t, err)
	require.Len(t, matches, 1)
	assert.Equal(t, doc.DocKey, matches[0].DocKey)
}

func TestSidecarV3OpenAddsGroupIndex(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "reviews.search.db")
	index, err := Open(ctx, path)
	require.NoError(t, err)
	_, err = index.db.ExecContext(ctx, `DROP INDEX review_mirror_group_key`)
	require.NoError(t, err)
	require.NoError(t, index.Close())

	index, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })
	var name string
	err = index.db.QueryRowContext(ctx, `SELECT name FROM sqlite_master WHERE type = 'index' AND name = 'review_mirror_group_key' AND tbl_name = 'review_mirror'`).Scan(&name)
	require.NoError(t, err)
	assert.Equal(t, "review_mirror_group_key", name)
}

func TestFTSAndVectorSmokeUsesContentHashRevision(t *testing.T) {
	ctx := t.Context()
	index, err := Open(ctx, filepath.Join(t.TempDir(), "reviews.search.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })

	doc := testDocument(1, "alpha search term")
	changed, err := index.RefreshMirrorPage(ctx, []searchdoc.Document{doc}, map[string]struct{}{})
	require.NoError(t, err)
	assert.Equal(t, 1, changed)

	var ftsKey string
	err = index.db.QueryRowContext(ctx,
		`SELECT doc_key FROM review_fts WHERE review_fts MATCH 'alpha'`).Scan(&ftsKey)
	require.NoError(t, err)
	assert.Equal(t, doc.DocKey, ftsKey)

	require.NoError(t, index.vectors.EnsureGeneration(ctx, "gen-1",
		vector.Generation{Model: "test", Dimensions: 2}, sqlitevec.StateActive))
	pending, err := index.vectors.PendingForGeneration(ctx, "gen-1", nil, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, doc.ContentHash, pending[0].Revision)
	require.NoError(t, index.vectors.SaveVectors(ctx, "gen-1", doc.DocKey, pending[0].Revision,
		[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}}))

	hits, err := index.vectors.QueryGeneration(ctx, "gen-1", vector.Vector{1, 0}, 10)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	assert.Equal(t, doc.DocKey, hits[0].Doc)

	updated := testDocument(1, "beta replacement")
	_, err = index.RefreshMirrorPage(ctx, []searchdoc.Document{updated}, map[string]struct{}{})
	require.NoError(t, err)
	err = index.vectors.SaveVectors(ctx, "gen-1", doc.DocKey, pending[0].Revision,
		[]vector.ChunkVector{{ChunkIndex: 0, Vector: vector.Vector{1, 0}}})
	require.ErrorIs(t, err, vector.ErrStale)

	hits, err = index.vectors.QueryGeneration(ctx, "gen-1", vector.Vector{1, 0}, 10)
	require.NoError(t, err)
	assert.Empty(t, hits)
	pending, err = index.vectors.PendingForGeneration(ctx, "gen-1", nil, 10)
	require.NoError(t, err)
	require.Len(t, pending, 1)
	assert.Equal(t, updated.ContentHash, pending[0].Revision)
}

func TestRecoveryRecreatesSchemaMismatchAndCleansJournalFiles(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "reviews.search.db")
	index, err := Open(ctx, path)
	require.NoError(t, err)
	require.NoError(t, index.Close())

	db, err := sql.Open(sidecarDriver, path)
	require.NoError(t, err)
	_, err = db.ExecContext(ctx, `
		UPDATE search_meta SET value = 'old' WHERE key = 'schema_version';
		CREATE TABLE obsolete_sidecar_data(value TEXT);`)
	require.NoError(t, err)
	require.NoError(t, db.Close())

	staleJournal := []byte("stale journal")
	require.NoError(t, os.WriteFile(path+"-wal", staleJournal, 0o600))
	require.NoError(t, os.WriteFile(path+"-shm", staleJournal, 0o600))

	index, err = Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })

	var version string
	err = index.db.QueryRowContext(ctx,
		`SELECT value FROM search_meta WHERE key = 'schema_version'`).Scan(&version)
	require.NoError(t, err)
	assert.Equal(t, sidecarSchemaVersion, version)

	var obsolete int
	err = index.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE name = 'obsolete_sidecar_data'`).Scan(&obsolete)
	require.NoError(t, err)
	assert.Zero(t, obsolete)
	assertJournalMarkerRemoved(t, path+"-wal", staleJournal)
	assertJournalMarkerRemoved(t, path+"-shm", staleJournal)
}

// A sidecar whose tables no longer have the expected shape is rebuilt.
func TestRecoveryRecreatesStructurallyDamagedSidecar(t *testing.T) {
	for name, damage := range map[string]string{
		"table missing": `DROP TABLE review_mirror;`,
		"FTS index is an ordinary table": `
			DROP TABLE review_fts;
			CREATE TABLE review_fts(doc_key TEXT, content TEXT, identifiers TEXT);`,
		"same columns without required keys": `
			DROP TABLE review_mirror;
			CREATE TABLE review_mirror (
			  doc_key TEXT,
			  review_id INTEGER NOT NULL,
			  review_uuid TEXT,
			  job_id INTEGER NOT NULL,
			  job_uuid TEXT,
			  group_key TEXT NOT NULL,
			  repo_id INTEGER NOT NULL,
			  repo_name TEXT NOT NULL,
			  branch TEXT,
			  git_ref TEXT NOT NULL,
			  commit_sha TEXT,
			  finished_at TEXT,
			  verdict TEXT,
			  closed INTEGER NOT NULL,
			  panel_role TEXT,
			  content TEXT NOT NULL,
			  content_hash TEXT NOT NULL,
			  embed_gen TEXT
			);`,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "reviews.search.db")
			index, err := Open(ctx, path)
			require.NoError(t, err)
			require.NoError(t, index.Close())

			db, err := sql.Open(sidecarDriver, path)
			require.NoError(t, err)
			_, err = db.ExecContext(ctx, damage+`CREATE TABLE obsolete_sidecar_data(value TEXT);`)
			require.NoError(t, err)
			require.NoError(t, db.Close())

			index, err = Open(ctx, path)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, index.Close()) })
			assertSidecarWasRebuilt(t, index.db)
		})
	}
}

func TestRecoveryRecreatesCorruptSidecarWithoutTouchingCanonicalDatabase(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	canonicalPath := filepath.Join(dir, "reviews.db")
	canonical := []byte("canonical review data")
	require.NoError(t, os.WriteFile(canonicalPath, canonical, 0o600))

	path := PathFor(canonicalPath)
	require.NoError(t, os.WriteFile(path, []byte("not a sqlite database"), 0o600))
	index, err := Open(ctx, path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, index.Close()) })

	gotCanonical, err := os.ReadFile(canonicalPath)
	require.NoError(t, err)
	assert.Equal(t, canonical, gotCanonical)
	var mirrorTable int
	err = index.db.QueryRowContext(ctx,
		`SELECT count(*) FROM sqlite_master WHERE name = 'review_mirror'`).Scan(&mirrorTable)
	require.NoError(t, err)
	assert.Equal(t, 1, mirrorTable)
}

func TestRecoveryPreservesFilesForMissingRuntimeModule(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "reviews.search.db")
	original := map[string][]byte{
		path:          []byte("valid sidecar"),
		path + "-wal": []byte("valid wal"),
		path + "-shm": []byte("valid shm"),
	}
	for name, contents := range original {
		require.NoError(t, os.WriteFile(name, contents, 0o600))
	}

	calls := 0
	index, err := openWithRecovery(ctx, path, func(context.Context, string) (*sidecarHandles, error) {
		calls++
		return nil, &CapabilityError{Module: "vec0", Err: errors.New("no such module: vec0")}
	})
	require.Error(t, err)
	assert.Nil(t, index)
	assert.Equal(t, 1, calls)
	var capabilityErr *CapabilityError
	require.ErrorAs(t, err, &capabilityErr)
	assert.Equal(t, "vec0", capabilityErr.Module)
	for name, want := range original {
		got, readErr := os.ReadFile(name)
		require.NoError(t, readErr)
		assert.Equal(t, want, got)
	}
}

func TestRecoveryPreservesFilesOnCanceledOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.search.db")
	require.NoError(t, os.WriteFile(path, []byte("existing data"), 0o600))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	calls := 0
	_, err := openWithRecovery(ctx, path, func(context.Context, string) (*sidecarHandles, error) {
		calls++
		cancel()
		return nil, &schemaMismatchError{reason: ctx.Err().Error()}
	})
	require.Error(t, err)
	assert.Equal(t, 1, calls)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.Equal(t, "existing data", string(data))
}

func TestUnopenedIndexWaitCanBeCanceled(t *testing.T) {
	index := New(filepath.Join(t.TempDir(), "reviews.search.db"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, index.wait(ctx), context.Canceled)
	require.NoError(t, index.Close())
}

func TestRecoveryPreservesFilesForOperationalSchemaValidationError(t *testing.T) {
	path := filepath.Join(t.TempDir(), "reviews.search.db")
	index, err := Open(t.Context(), path)
	require.NoError(t, err)
	require.NoError(t, index.Close())

	mainContents, err := os.ReadFile(path)
	require.NoError(t, err)
	original := map[string][]byte{
		path:          mainContents,
		path + "-wal": []byte("valid wal"),
		path + "-shm": []byte("valid shm"),
	}
	require.NoError(t, os.WriteFile(path+"-wal", original[path+"-wal"], 0o600))
	require.NoError(t, os.WriteFile(path+"-shm", original[path+"-shm"], 0o600))

	db, err := sql.Open(sidecarDriver, path)
	require.NoError(t, err)
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	validationErr := validateSchema(canceled, db)
	require.NoError(t, db.Close())
	require.ErrorIs(t, validationErr, context.Canceled)

	calls := 0
	handles, err := openWithRecovery(t.Context(), path, func(context.Context, string) (*sidecarHandles, error) {
		calls++
		return nil, validationErr
	})
	require.Error(t, err)
	assert.Nil(t, handles)
	assert.Equal(t, 1, calls)
	for name, want := range original {
		got, readErr := os.ReadFile(name)
		require.NoError(t, readErr)
		assert.Equal(t, want, got)
	}
}

func assertSidecarWasRebuilt(t *testing.T, db *sql.DB) {
	t.Helper()
	var obsolete int
	err := db.QueryRowContext(t.Context(),
		`SELECT count(*) FROM sqlite_master WHERE name = 'obsolete_sidecar_data'`).Scan(&obsolete)
	require.NoError(t, err)
	assert.Zero(t, obsolete)
}

func assertJournalMarkerRemoved(t *testing.T, path string, marker []byte) {
	t.Helper()
	contents, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	require.NoError(t, err)
	assert.NotEqual(t, marker, contents)
}
