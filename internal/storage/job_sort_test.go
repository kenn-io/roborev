package storage

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// sortDoc is a stored review document with findings of the given severities.
func sortDoc(severities ...string) string {
	findings := make([]string, len(severities))
	for i, severity := range severities {
		findings[i] = fmt.Sprintf(`{"severity":%q,"problem":"p","fix":"f","location":null}`, severity)
	}
	return `{"schema_version":2,"summary":"review","verdict":"fail","findings":[` + strings.Join(findings, ",") + `]}`
}

// seedSortJobs creates six listed jobs whose column values give every sort
// column a distinct order with ties, plus two panel members of the last job.
// It returns the listed jobs' IDs in creation order.
func seedSortJobs(t *testing.T, db *DB, base time.Time) []int64 {
	t.Helper()
	alpha := createRepo(t, db, "/tmp/sort/alpha")
	beta := createRepo(t, db, "/tmp/sort/beta")
	at := func(d time.Duration) string { return base.Add(d).Format(time.RFC3339) }
	run := testUUID("sort-panel")

	type review struct {
		closed     int
		verdict    any
		output     string
		structured any
	}
	jobs := []struct {
		repo                *Repo
		branch, agent       string
		jobType, reviewType string
		panelRole           string
		status              string
		enqueued            string
		started, finished   any
		usage               any
		review              *review
	}{
		{
			beta, "main", "codex", JobTypeReview, "", "", "done", at(3 * time.Hour),
			at(0), at(100 * time.Second), `{"has_cost":true,"cost_usd":0.5}`, &review{1, 1, "No issues found.", sortDoc()},
		},
		{
			alpha, "main", "claude-code", JobTypeReview, "security", "", "done", at(time.Hour),
			at(0), at(300 * time.Second), `{"has_cost":true,"cost_usd":0.1}`, &review{0, 0, "High: broken", sortDoc("high", "medium")},
		},
		// Legacy timestamp text without a zone, and a free-form job whose
		// verdict comes from its review text.
		{
			alpha, "dev", "codex", JobTypeFix, "", "", "done", base.Add(2 * time.Hour).Format(time.DateTime),
			at(0), at(100 * time.Second), nil, &review{0, nil, "No issues found.", sortDoc("critical")},
		},
		// A review document without a stored verdict has none.
		{
			beta, "", "codex", JobTypeReview, "", "", "running", at(4 * time.Hour),
			at(10*time.Hour - 50*time.Second), nil, `{"has_cost":false,"cost_usd":9}`, &review{0, nil, "No issues found.", sortDoc("high")},
		},
		{
			alpha, "main", "gemini", JobTypeReview, "", "", "queued", at(4 * time.Hour),
			nil, nil, nil, nil,
		},
		// A panel synthesis row: its own run took 200s and cost 0.05.
		{
			beta, "main", "codex", JobTypeSynthesis, "", PanelRoleSynthesis, "done", at(6 * time.Hour),
			at(200 * time.Second), at(400 * time.Second), `{"has_cost":true,"cost_usd":0.05}`, &review{1, 0, "High: broken", sortDoc("low", "medium", "low")},
		},
	}
	ids := make([]int64, 0, len(jobs))
	for i, spec := range jobs {
		sha := fmt.Sprintf("sort-sha%d", i)
		job := enqueueJob(t, db, spec.repo.ID, createCommit(t, db, spec.repo.ID, sha).ID, sha)
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET branch = ?, agent = ?, job_type = ?, review_type = ?,
			panel_role = NULLIF(?, ''), panel_run_uuid = CASE WHEN ? = '' THEN NULL ELSE ? END,
			status = ?, enqueued_at = ?, started_at = ?, finished_at = ?, token_usage = ? WHERE id = ?`,
			spec.branch, spec.agent, spec.jobType, spec.reviewType, spec.panelRole, spec.panelRole, run,
			spec.status, spec.enqueued, spec.started, spec.finished, spec.usage, job.ID)
		require.NoError(t, err)
		if spec.review != nil {
			_, err = db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, closed, verdict_bool, structured_output) VALUES (?, ?, ?, ?, ?, ?)`,
				job.ID, spec.agent, spec.review.output, spec.review.closed, spec.review.verdict, spec.review.structured)
			require.NoError(t, err)
		}
		ids = append(ids, job.ID)
	}
	// Members start before the synthesis row and add 0.20 to its cost.
	for i, usage := range []any{`{"has_cost":true,"cost_usd":0.2}`, nil} {
		sha := fmt.Sprintf("sort-member%d", i)
		member := enqueueJob(t, db, beta.ID, createCommit(t, db, beta.ID, sha).ID, sha)
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET panel_role = ?, panel_run_uuid = ?, status = 'done',
			started_at = ?, finished_at = ?, token_usage = ? WHERE id = ?`,
			PanelRoleMember, run, at(0), at(150*time.Second), usage, member.ID)
		require.NoError(t, err)
	}
	return ids
}

func pagedSortJobs(t *testing.T, db *DB, count int, sort, members ListJobsOption) []int64 {
	t.Helper()
	var ids []int64
	opts := []ListJobsOption{sort, members}
	for range count {
		page, err := db.ListJobs("", "", 2, 0, opts...)
		require.NoError(t, err)
		if len(page) == 0 {
			break
		}
		ids = append(ids, jobIDs(page)...)
		last := page[len(page)-1]
		opts = []ListJobsOption{sort, members, WithSortAfter(JobSortPosition{Keys: last.SortKey, JobID: last.ID})}
	}
	return ids
}

func TestListJobsSortOrderAndPaging(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := seedSortJobs(t, db, base)
	asOf := base.Add(10 * time.Hour)

	// Expected orders are indexes into the seeded jobs, worked out by hand
	// from the values in seedSortJobs.
	tests := []struct {
		column JobSortColumn
		asc    []int
		desc   []int
	}{
		{JobSortID, []int{0, 1, 2, 3, 4, 5}, []int{5, 4, 3, 2, 1, 0}},
		// (repo name, branch)
		{JobSortRepo, []int{2, 1, 4, 3, 0, 5}, []int{5, 0, 3, 4, 1, 2}},
		{JobSortAgent, []int{1, 0, 2, 3, 5, 4}, []int{4, 5, 3, 2, 0, 1}},
		// "default" < "fix \u00b7 default" < "panel" < "security"
		{JobSortReviewType, []int{0, 3, 4, 2, 5, 1}, []int{1, 5, 2, 4, 3, 0}},
		{JobSortStatus, []int{0, 1, 2, 5, 4, 3}, []int{3, 4, 5, 2, 1, 0}},
		// '' < F < P
		{JobSortVerdict, []int{3, 4, 1, 5, 0, 2}, []int{2, 0, 5, 1, 4, 3}},
		// no review (-1) < open < closed
		{JobSortClosed, []int{4, 1, 2, 3, 0, 5}, []int{5, 0, 3, 2, 1, 4}},
		// -1, 50 (running to asOf), 100, 100, 300, 400 (panel from member start)
		{JobSortElapsed, []int{4, 3, 0, 2, 1, 5}, []int{5, 1, 2, 0, 3, 4}},
		// -1 x3, 0.10, 0.25 (panel with member), 0.50
		{JobSortCost, []int{2, 3, 4, 1, 5, 0}, []int{0, 5, 1, 4, 3, 2}},
		// -1 x3 (a fix job, a running and a queued review), no findings,
		// one medium and two low, one high and one medium
		{JobSortFindings, []int{2, 3, 4, 0, 5, 1}, []int{1, 5, 0, 4, 3, 2}},
		{JobSortEnqueuedAt, []int{1, 2, 0, 3, 4, 5}, []int{5, 4, 3, 0, 2, 1}},
	}
	for _, tt := range tests {
		for _, ascending := range []bool{true, false} {
			order := tt.desc
			if ascending {
				order = tt.asc
			}
			want := make([]int64, len(order))
			for i, index := range order {
				want[i] = ids[index]
			}
			name := fmt.Sprintf("%s ascending=%t", tt.column, ascending)
			t.Run(name, func(t *testing.T) {
				sort := WithSort(JobSort{Column: tt.column, Ascending: ascending, AsOf: asOf})
				if tt.column == JobSortVerdict {
					order := sort
					sort = func(o *listJobsOptions) { order(o); WithFindingCounts()(o) }
				}
				members := WithExcludePanelRole(PanelRoleMember)

				all, err := db.ListJobs("", "", 0, 0, sort, members)
				require.NoError(t, err)
				assert.Equal(t, want, jobIDs(all), "single listing")

				assert.Equal(t, want, pagedSortJobs(t, db, len(want), sort, members), "paged listing")
			})
		}
	}
}

func TestListJobsVerdictSortKeyMatchesListedVerdict(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	seedSortJobs(t, db, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))

	jobs, err := db.ListJobs("", "", 0, 0, WithFindingCounts(), WithSort(JobSort{Column: JobSortVerdict}))
	require.NoError(t, err)
	require.NotEmpty(t, jobs)
	for _, job := range jobs {
		listed := ""
		if job.Verdict != nil {
			listed = *job.Verdict
		}
		assert.Equal(t, []any{listed}, job.SortKey, "job %d", job.ID)
	}
}

func TestListJobsFindingsSortKeyMatchesListedCounts(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/sort/findings")

	tests := []struct {
		name       string
		jobType    string
		jobError   string
		structured any
	}{
		{name: "counted review", jobType: JobTypeReview, structured: sortDoc("HIGH", "critical", "medium", "low", "low")},
		{name: "no findings", jobType: JobTypeReview, structured: sortDoc()},
		{name: "unknown severity", jobType: JobTypeReview, structured: sortDoc("info")},
		{name: "padded severity", jobType: JobTypeReview, structured: sortDoc(" Medium\t")},
		{name: "unicode whitespace", jobType: JobTypeReview, structured: sortDoc("\u00a0high\u2003")},
		{name: "unicode case", jobType: JobTypeReview, structured: sortDoc("H\u0130GH")},
		{name: "unicode blank problem", jobType: JobTypeReview, structured: `{"schema_version":2,"summary":"s","verdict":"fail","findings":[{"severity":"high","problem":"\u00a0","fix":"fix","location":null}]}`},
		{name: "finding without fix", jobType: JobTypeReview, structured: `{"schema_version":2,"summary":"s","verdict":"fail","findings":[{"severity":"high","problem":"p","fix":" ","location":null}]}`},
		{name: "unable to review", jobType: JobTypeReview, structured: `{"schema_version":2,"summary":"s","verdict":"unable_to_review","findings":[]}`},
		{name: "padded unable to review", jobType: JobTypeReview, structured: `{"schema_version":2,"summary":"s","verdict":" UNABLE_TO_REVIEW ","findings":[]}`},
		{name: "legacy document", jobType: JobTypeReview, structured: `{"schema_version":0,"legacy":{"markdown":"m","recorded_verdict":null}}`},
		{name: "invalid json", jobType: JobTypeReview, structured: "not json"},
		{name: "no document", jobType: JobTypeReview},
		{name: "job error", jobType: JobTypeReview, jobError: "agent failed", structured: sortDoc("high")},
		{name: "task job", jobType: JobTypeTask, structured: sortDoc("high")},
		{name: "compact job", jobType: JobTypeCompact, structured: sortDoc("medium")},
	}
	names := map[int64]string{}
	for i, tt := range tests {
		sha := fmt.Sprintf("findings-sha%d", i)
		job := enqueueJob(t, db, repo.ID, createCommit(t, db, repo.ID, sha).ID, sha)
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type = ?, status = 'done', error = ? WHERE id = ?`,
			tt.jobType, tt.jobError, job.ID)
		require.NoError(t, err)
		_, err = db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, structured_output) VALUES (?, 'codex', 'out', ?)`,
			job.ID, tt.structured)
		require.NoError(t, err)
		names[job.ID] = tt.name
	}

	jobs, err := db.ListJobs("", "", 0, 0, WithFindingCounts(), WithSort(JobSort{Column: JobSortFindings}))
	require.NoError(t, err)
	require.Len(t, jobs, len(tests))
	for _, job := range jobs {
		if names[job.ID] == "padded unable to review" {
			assert.Nil(t, job.FindingCounts)
			assert.Equal(t, []any{int64(-1)}, job.SortKey)
		}
		want := int64(-1)
		if counts := job.FindingCounts; counts != nil {
			want = int64(counts.Critical+counts.High)*100_000_000 +
				int64(counts.Medium)*10_000 + int64(counts.Low)
		}
		assert.Equal(t, []any{want}, job.SortKey, names[job.ID])
	}
}

func TestListJobsRejectsSortPositionForAnotherColumn(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)

	// A repo position has two keys; an agent sort takes one.
	_, err := db.ListJobs("", "", 10, 0,
		WithSort(JobSort{Column: JobSortAgent}),
		WithSortAfter(JobSortPosition{Keys: []any{"alpha", "main"}, JobID: 1}))
	require.ErrorIs(t, err, ErrInvalidSortPosition)
}

func TestListJobsElapsedPagesKeepJobsThatChangeBetweenPages(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := seedSortJobs(t, db, base)
	asOf := base.Add(10 * time.Hour)
	sort := WithSort(JobSort{Column: JobSortElapsed, AsOf: asOf})
	members := WithExcludePanelRole(PanelRoleMember)

	first, err := db.ListJobs("", "", 2, 0, sort, members)
	require.NoError(t, err)
	assert.Equal(t, []int64{ids[5], ids[1]}, jobIDs(first))

	// After the first page, the running job (50s at asOf) finishes an hour
	// later, and the queued job starts and runs for two hours. Measured at
	// their real times, both would sort above the cursor and be skipped.
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', finished_at = ? WHERE id = ?`,
		asOf.Add(time.Hour).Format(time.RFC3339), ids[3])
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', started_at = ?, finished_at = ? WHERE id = ?`,
		asOf.Add(time.Minute).Format(time.RFC3339), asOf.Add(2*time.Hour).Format(time.RFC3339), ids[4])
	require.NoError(t, err)

	last := first[len(first)-1]
	rest, err := db.ListJobs("", "", 0, 0, sort, members,
		WithSortAfter(JobSortPosition{Keys: last.SortKey, JobID: last.ID}))
	require.NoError(t, err)
	assert.Equal(t, []int64{ids[2], ids[0], ids[3], ids[4]}, jobIDs(rest))
}

func TestListJobsElapsedPagesKeepJobStartedInTheSameSecondAsReference(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	_, jobs := seedJobs(t, db, "/tmp/sort/same-second", 3)
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	asOf := base.Add(500 * time.Millisecond)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', started_at = ?, finished_at = ? WHERE id = ?`,
		preciseTimestampAt(base.Add(-100*time.Second)), preciseTimestampAt(base), jobs[0].ID)
	require.NoError(t, err)
	sort := WithSort(JobSort{Column: JobSortElapsed, AsOf: asOf})

	// The finished job, then the two queued jobs by descending ID.
	first, err := db.ListJobs("", "", 2, 0, sort)
	require.NoError(t, err)
	assert.Equal(t, []int64{jobs[0].ID, jobs[2].ID}, jobIDs(first))

	// The last queued job starts 300ms after the reference time, in the same
	// second. As of the reference time it has not started.
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = ? WHERE id = ?`,
		preciseTimestampAt(asOf.Add(300*time.Millisecond)), jobs[1].ID)
	require.NoError(t, err)

	last := first[len(first)-1]
	rest, err := db.ListJobs("", "", 0, 0, sort,
		WithSortAfter(JobSortPosition{Keys: last.SortKey, JobID: last.ID}))
	require.NoError(t, err)
	assert.Equal(t, []int64{jobs[1].ID}, jobIDs(rest))
}

func TestListJobsElapsedPagesKeepJobCompletedInTheSameSecondAsReference(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	_, jobs := seedJobs(t, db, "/tmp/sort/complete-same-second", 2)
	asOf := time.Now()
	// As of asOf, the running job has run 10s and the done job ran 9.5s.
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'running', started_at = ? WHERE id = ?`,
		preciseTimestampAt(asOf.Add(-10*time.Second)), jobs[0].ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status = 'done', started_at = ?, finished_at = ? WHERE id = ?`,
		preciseTimestampAt(asOf.Add(-20*time.Second)), preciseTimestampAt(asOf.Add(-10500*time.Millisecond)), jobs[1].ID)
	require.NoError(t, err)
	sort := WithSort(JobSort{Column: JobSortElapsed, Ascending: true, AsOf: asOf})

	first, err := db.ListJobs("", "", 1, 0, sort)
	require.NoError(t, err)
	assert.Equal(t, []int64{jobs[1].ID}, jobIDs(first))

	// The running job completes just after asOf, usually in the same second.
	// A finish time cut to whole seconds would end it before asOf, drop its
	// elapsed time to the done job's 9s, and its lower ID would then sort it
	// before the cursor and off the next page.
	require.NoError(t, db.CompleteJob(jobs[0].ID, "test", `{"schema_version":2,"summary":"No issues found.","verdict":"pass","findings":[]}`))

	last := first[len(first)-1]
	rest, err := db.ListJobs("", "", 0, 0, sort,
		WithSortAfter(JobSortPosition{Keys: last.SortKey, JobID: last.ID}))
	require.NoError(t, err)
	assert.Equal(t, []int64{jobs[0].ID}, jobIDs(rest))
}

func TestJobSortKeysAvoidUnrelatedParentRefresh(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ids := seedSortJobs(t, db, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	_, err := db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TABLE sort_refreshes (id INTEGER);
		CREATE TRIGGER audit_sort_refresh AFTER UPDATE OF sort_cost ON review_jobs BEGIN
			INSERT INTO sort_refreshes VALUES (NEW.id);
		END`)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET token_usage = '{}' WHERE id = ?`, ids[5])
	require.NoError(t, err)
	_, err = db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
	require.NoError(t, err)
	_, err = db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
	require.NoError(t, err)
	var count int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT count(*) FROM sort_refreshes WHERE id = ?`, ids[5]).Scan(&count))
	assert.Equal(t, 1, count)
}

func TestJobSortKeysFollowWrites(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ids := seedSortJobs(t, db, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	check := func() {
		t.Helper()
		_, err := db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
		require.NoError(t, err)
		query := `SELECT COUNT(*) FROM review_jobs j LEFT JOIN reviews rv ON rv.job_id = j.id LEFT JOIN job_content jc ON jc.job_id = j.id WHERE ` +
			`j.sort_closed IS NOT COALESCE(rv.closed, -1) OR ` +
			`j.sort_elapsed IS NOT (` + strings.ReplaceAll(jobElapsedSortExpr, "?", "'9999-12-31'") + `)`
		var mismatches int
		require.NoError(t, db.QueryRowContext(t.Context(), query).Scan(&mismatches))
		assert.Zero(t, mismatches)
		jobs, err := db.ListJobs("", "", 0, 0, WithFindingCounts(), WithSort(JobSort{Column: JobSortFindings}))
		require.NoError(t, err)
		for _, job := range jobs {
			want := int64(-1)
			if counts := job.FindingCounts; counts != nil {
				want = int64(counts.Critical+counts.High)*100_000_000 + int64(counts.Medium)*10_000 + int64(counts.Low)
			}
			assert.Equal(t, []any{want}, job.SortKey, "job %d", job.ID)
		}
		jobs, err = db.ListJobs("", "", 0, 0, WithFindingCounts(), WithSort(JobSort{Column: JobSortVerdict}))
		require.NoError(t, err)
		for _, job := range jobs {
			want := ""
			if job.Verdict != nil {
				want = *job.Verdict
			}
			assert.Equal(t, []any{want}, job.SortKey, "job %d", job.ID)
		}
		jobs, err = db.ListJobs("", "", 0, 0, WithSort(JobSort{Column: JobSortCost}))
		require.NoError(t, err)
		cost := func(job ReviewJob) (float64, bool) {
			var usage struct {
				HasCost bool     `json:"has_cost"`
				Cost    *float64 `json:"cost_usd"`
			}
			if json.Unmarshal([]byte(job.TokenUsage), &usage) != nil || !usage.HasCost || usage.Cost == nil {
				return 0, false
			}
			return *usage.Cost, true
		}
		for _, job := range jobs {
			want, known := cost(job)
			if job.PanelRole == PanelRoleSynthesis && job.PanelRunUUID != nil {
				for _, member := range jobs {
					if member.PanelRole == PanelRoleMember && member.PanelRunUUID != nil && *member.PanelRunUUID == *job.PanelRunUUID {
						value, ok := cost(member)
						if ok {
							want += value
							known = true
						}
					}
				}
			}
			if !known {
				want = -1
			}
			require.Len(t, job.SortKey, 1)
			assert.InDelta(t, want, job.SortKey[0], 0.00001, "job %d", job.ID)
		}
	}
	check()
	for _, update := range []struct {
		query string
		args  []any
		from  string
	}{
		{`UPDATE reviews SET closed=0 WHERE job_id=?`, []any{ids[0]}, ""},
		{`UPDATE reviews SET verdict_bool=NULL WHERE job_id=?`, []any{ids[0]}, ""},
		{`UPDATE reviews SET output='No issues found.' WHERE job_id=?`, []any{ids[0]}, ""},
		{`UPDATE reviews SET structured_output=? WHERE job_id=?`, []any{sortDoc("low"), ids[0]}, ""},
		{`DELETE FROM reviews WHERE job_id=?`, []any{ids[1]}, ""},
		{`UPDATE review_jobs SET started_at=NULL WHERE id=?`, []any{ids[5]}, ""},
		{`UPDATE review_jobs SET started_at='2026-01-01 00:08:00' WHERE panel_role='member'`, nil, "2026-01-01 00:08:00"},
		{`UPDATE review_jobs SET started_at='2025-12-31 23:59:00' WHERE panel_role='member'`, nil, "2026-01-01 00:06:40"},
		{`UPDATE review_jobs SET finished_at='2026-01-01 00:03:00' WHERE panel_role='member'`, nil, ""},
		{`UPDATE review_jobs SET token_usage='{"has_cost":true,"cost_usd":1.5}' WHERE panel_role='member'`, nil, ""},
		{`UPDATE review_jobs SET panel_run_uuid=NULL WHERE panel_role='member'`, nil, ""},
		{`UPDATE review_jobs SET panel_run_uuid=(SELECT panel_run_uuid FROM review_jobs WHERE id=?) WHERE id=(SELECT MIN(id) FROM review_jobs WHERE panel_role='member')`, []any{ids[5]}, ""},
		{`DELETE FROM review_jobs WHERE panel_role='member'`, nil, ""},
	} {
		_, err := db.ExecContext(t.Context(), update.query, update.args...)
		require.NoError(t, err)
		check()
		if update.from != "" {
			var from, expected float64
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_elapsed_from, julianday(?) FROM review_jobs WHERE id=?`, update.from, ids[5]).Scan(&from, &expected))
			assert.InDelta(t, expected, from, 0.00000001)
		}
	}
}

func TestListJobsElapsedPagesAcrossPanelStart(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	ids := seedSortJobs(t, db, base)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET started_at = NULL, finished_at = ? WHERE id = ?`, preciseTimestampAt(base.Add(time.Minute)), ids[5])
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET started_at = ? WHERE panel_role = 'member'`, preciseTimestampAt(base.Add(3*time.Minute)))
	require.NoError(t, err)
	for _, ascending := range []bool{true, false} {
		for _, asOf := range []time.Time{base.Add(2 * time.Minute), base.Add(4 * time.Minute)} {
			sort := WithSort(JobSort{Column: JobSortElapsed, Ascending: ascending, AsOf: asOf})
			members := WithExcludePanelRole(PanelRoleMember)
			all, err := db.ListJobs("", "", 0, 0, sort, members)
			require.NoError(t, err)
			assert.Equal(t, jobIDs(all), pagedSortJobs(t, db, len(all), sort, members))
		}
	}
}

func TestJobSortKeysReviewContent(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		run  func(*testing.T, *DB, int64)
	}{
		{"invalid historical findings", func(t *testing.T, db *DB, id int64) {
			setStatus(t, db, id, JobStatusDone)
			_, err := db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, structured_output) VALUES (?, 'test', 'review', ?)`, id, `{"findings":["legacy"]}`)
			require.NoError(t, err)
			_, err = db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortFindings}))
			require.NoError(t, err)
			var key int
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_findings FROM review_jobs WHERE id=?`, id).Scan(&key))
			assert.Equal(t, -1, key)
		}},
		{"legacy diff", func(t *testing.T, db *DB, id int64) {
			_, err := db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output, verdict_bool, structured_output) VALUES (?, 'test', 'review', 1, ?)`, id, sortDoc("low"))
			require.NoError(t, err)
			check := func(verdict string, findings int) {
				t.Helper()
				_, err := db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortFindings}))
				require.NoError(t, err)
				var actualVerdict string
				var actualFindings int
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict, sort_findings FROM review_jobs WHERE id=?`, id).Scan(&actualVerdict, &actualFindings))
				assert.Equal(t, verdict, actualVerdict)
				assert.Equal(t, findings, actualFindings)
			}
			check("P", -1)
			for _, update := range []struct {
				query, verdict string
				findings       int
			}{
				{`UPDATE review_jobs SET status='done' WHERE id=?`, "P", 1},
				{`UPDATE review_jobs SET job_type='task' WHERE id=?`, "", -1},
				{`UPDATE review_jobs SET job_type='' WHERE id=?`, "P", 1},
				{`UPDATE review_jobs SET commit_id=NULL WHERE id=?`, "", -1},
				{`UPDATE review_jobs SET git_ref='dirty' WHERE id=?`, "P", 1},
				{`UPDATE review_jobs SET git_ref='feature' WHERE id=?`, "", -1},
			} {
				_, err = db.ExecContext(t.Context(), update.query, id)
				require.NoError(t, err)
				check(update.verdict, update.findings)
			}
			_, err = db.ExecContext(t.Context(), `INSERT INTO job_content(job_id, diff_content) VALUES (?, zstd_compress('diff')) ON CONFLICT(job_id) DO UPDATE SET diff_content=excluded.diff_content`, id)
			require.NoError(t, err)
			check("P", 1)
			_, err = db.ExecContext(t.Context(), `UPDATE job_content SET diff_content=NULL WHERE job_id=?`, id)
			require.NoError(t, err)
			check("", -1)
			_, err = db.ExecContext(t.Context(), `UPDATE job_content SET diff_content=zstd_compress('diff') WHERE job_id=?`, id)
			require.NoError(t, err)
			check("P", 1)
			_, err = db.ExecContext(t.Context(), `DELETE FROM job_content WHERE job_id=?`, id)
			require.NoError(t, err)
			check("", -1)
		}},
		{"free-form verdict", func(t *testing.T, db *DB, id int64) {
			_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET job_type='fix' WHERE id=?`, id)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET status='done' WHERE id=?`, id)
			require.NoError(t, err)
			_, err = db.ExecContext(t.Context(), `INSERT INTO reviews(job_id, agent, output) VALUES (?, 'test', 'No issues found.')`, id)
			require.NoError(t, err)
			_, err = db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortFindings}))
			require.NoError(t, err)
			var initial string
			require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict FROM review_jobs WHERE id=?`, id).Scan(&initial))
			assert.Equal(t, "P", initial)
			for _, verdict := range []struct{ output, want string }{{"High: token written to the log", "F"}, {"", ""}} {
				_, err := db.ExecContext(t.Context(), `UPDATE reviews SET output=? WHERE job_id=?`, verdict.output, id)
				require.NoError(t, err)
				_, err = db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortFindings}))
				require.NoError(t, err)
				var key string
				require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_verdict FROM review_jobs WHERE id=?`, id).Scan(&key))
				assert.Equal(t, verdict.want, key)
			}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := openTestDB(t)
			_, jobs := seedJobs(t, db, "/tmp/sort-content", 1)
			tc.run(t, db, jobs[0].ID)
		})
	}
}

func TestJobSortKeysOnPanelInserts(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/sort/panel-inserts")
	for _, parentFirst := range []bool{true, false} {
		run := testUUID(fmt.Sprintf("panel-%t", parentFirst))
		started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
		parent := PulledJob{UUID: testUUID(fmt.Sprintf("parent-%t", parentFirst)), GitRef: "main", Agent: "test", Status: "queued", PanelRole: PanelRoleSynthesis, PanelRunUUID: &run, EnqueuedAt: started, UpdatedAt: started, SourceMachineID: testUUID("panel-peer")}
		member := PulledJob{UUID: testUUID(fmt.Sprintf("member-%t", parentFirst)), GitRef: "main", Agent: "test", Status: "done", PanelRole: PanelRoleMember, PanelRunUUID: &run, StartedAt: &started, TokenUsage: `{"has_cost":true,"cost_usd":1.5}`, EnqueuedAt: started, UpdatedAt: started, SourceMachineID: testUUID("panel-peer")}
		first, second := member, parent
		if parentFirst {
			first, second = parent, member
		}
		require.NoError(t, db.UpsertPulledJob(first, repo.ID, nil))
		_, err := db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
		require.NoError(t, err)
		require.NoError(t, db.UpsertPulledJob(second, repo.ID, nil))
		_, err = db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
		require.NoError(t, err)
		var cost float64
		var elapsed int
		err = db.QueryRowContext(t.Context(), `SELECT sort_cost, sort_elapsed FROM review_jobs WHERE panel_role='synthesis' AND panel_run_uuid=?`, run).Scan(&cost, &elapsed)
		require.NoError(t, err)
		assert.InDelta(t, 1.5, cost, 0.00001)
		assert.GreaterOrEqual(t, elapsed, 0)
	}
}

func TestJobSortRefreshFailureAndRecovery(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ids := seedSortJobs(t, db, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC))
	_, err := db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET token_usage = '{"has_cost":true,"cost_usd":7}' WHERE id = ?`, ids[0])
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER fail_sort_refresh BEFORE UPDATE OF sort_cost ON review_jobs BEGIN SELECT RAISE(ABORT, 'refresh failed'); END`)
	require.NoError(t, err)
	// A default listing does not need the cached keys.
	_, err = db.ListJobs("", "", 1, 0)
	require.NoError(t, err)
	_, err = db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
	require.ErrorContains(t, err, "refresh failed")
	var stale int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT sort_stale FROM review_jobs WHERE id = ?`, ids[0]).Scan(&stale))
	assert.Equal(t, 1, stale)
	_, err = db.ExecContext(t.Context(), `DROP TRIGGER fail_sort_refresh`)
	require.NoError(t, err)
	jobs, err := db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: JobSortCost}))
	require.NoError(t, err)
	require.Len(t, jobs, 1)
	assert.Equal(t, ids[0], jobs[0].ID)
	assert.InDelta(t, 7, jobs[0].SortKey[0], 0.00001)
}

func TestJobSortRefreshRespectsFilters(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	alphaRepo, alpha := seedJobs(t, db, "/tmp/sort-filter/alpha", 2)
	_, beta := seedJobs(t, db, "/tmp/sort-filter/beta", 1)
	_, err := db.ExecContext(t.Context(), `UPDATE review_jobs SET branch = 'main' WHERE id IN (?, ?)`, alpha[0].ID, beta[0].ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET branch = 'other' WHERE id = ?`, alpha[1].ID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `CREATE TRIGGER reject_unrelated_refresh BEFORE UPDATE OF sort_cost ON review_jobs
		WHEN OLD.id != `+fmt.Sprint(alpha[0].ID)+` BEGIN SELECT RAISE(ABORT, 'unrelated refresh'); END`)
	require.NoError(t, err)
	for range 2 {
		jobs, err := db.ListJobs("", alphaRepo.RootPath, 10, 0, WithBranch("main"), WithSort(JobSort{Column: JobSortCost}))
		require.NoError(t, err)
		require.Equal(t, []int64{alpha[0].ID}, jobIDs(jobs))
	}
	var stale int
	require.NoError(t, db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM review_jobs WHERE id IN (?, ?) AND sort_stale = 1`, alpha[1].ID, beta[0].ID).Scan(&stale))
	assert.Equal(t, 2, stale)
}

func TestPulledJobSortKeysOnFirstRead(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	repo := createRepo(t, db, "/tmp/sort/pulled")
	started := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	finished := started.Add(time.Minute)
	job := PulledJob{UUID: testUUID("pulled-sort"), GitRef: "main", Agent: "test", Status: "done", EnqueuedAt: started, UpdatedAt: finished, StartedAt: &started, FinishedAt: &finished, TokenUsage: `{"has_cost":true,"cost_usd":1.5}`, SourceMachineID: testUUID("pulled-sort-peer")}
	require.NoError(t, db.UpsertPulledJob(job, repo.ID, nil))
	for _, tc := range []struct {
		column JobSortColumn
		want   float64
	}{{JobSortCost, 1.5}, {JobSortElapsed, 60}} {
		jobs, err := db.ListJobs("", "", 1, 0, WithSort(JobSort{Column: tc.column, AsOf: finished}))
		require.NoError(t, err)
		require.Len(t, jobs, 1)
		assert.InDelta(t, tc.want, jobs[0].SortKey[0], 0.00001)
	}
}

func TestJobSortPanelResultAgent(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	ids := seedSortJobs(t, db, time.Now().UTC())
	parentID := ids[len(ids)-1]
	_, err := db.ExecContext(t.Context(), `UPDATE reviews SET agent = 'alpha', structured_output = json_set(structured_output, '$.source_labels', json_array('alpha')) WHERE job_id = ?`, parentID)
	require.NoError(t, err)
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET model = 'synth-model', panel_member_config_json = '' WHERE id = ?`, parentID)
	require.NoError(t, err)
	sort := WithSort(JobSort{Column: JobSortAgent, Ascending: true})
	jobs, err := db.ListJobs("", "", 0, 0, sort)
	require.NoError(t, err)
	require.NotEmpty(t, jobs)
	assert.Equal(t, parentID, jobs[0].ID)
	assert.Equal(t, "alpha", jobs[0].Agent)

	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs SET panel_member_config_json = '{"instructions":"Verify findings"}' WHERE id = ?`, parentID)
	require.NoError(t, err)
	jobs, err = db.ListJobs("", "", 0, 0, sort)
	require.NoError(t, err)
	i := slices.IndexFunc(jobs, func(job ReviewJob) bool { return job.ID == parentID })
	require.GreaterOrEqual(t, i, 0)
	assert.Equal(t, "codex", jobs[i].Agent)
	assert.Equal(t, "synth-model", jobs[i].Model)
}
