package reports

import (
	"encoding/json/v2"
	"testing"
	"time"
	"uuid"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
	"go.kenn.io/roborev/internal/testutil"
	"go.kenn.io/roborev/pkg/structuredreview"
)

type memberSpec struct {
	name          string
	agent         string
	reviewType    string
	nonVoting     bool
	configJSON    string
	status        storage.JobStatus
	doc           *structuredreview.Document
	rawDoc        string
	costUSD       *float64
	partialPriced bool
	finishedAt    time.Time
}

func seedPanelRun(t *testing.T, db *storage.DB, repoID int64, panelName string, synthFinished time.Time, synthDoc *structuredreview.Document, synthRaw string, synthCost *float64, members []memberSpec) *storage.ReviewJob {
	t.Helper()
	runUUID := uuid.New()
	memberOpts := make([]storage.EnqueueOpts, len(members))
	for i, m := range members {
		memberOpts[i] = storage.EnqueueOpts{
			RepoID:                repoID,
			GitRef:                "base..head",
			Branch:                "main",
			Agent:                 m.agent,
			ReviewType:            m.reviewType,
			JobType:               storage.JobTypeRange,
			PanelRunUUID:          &runUUID,
			PanelRole:             storage.PanelRoleMember,
			PanelName:             panelName,
			PanelMemberName:       m.name,
			PanelMemberIndex:      i,
			PanelMemberConfigJSON: m.configJSON,
			NonVoting:             m.nonVoting,
		}
	}
	memberJobs, synthJob, err := db.EnqueuePanelRun(memberOpts, storage.EnqueueOpts{
		RepoID:       repoID,
		GitRef:       "base..head",
		Branch:       "main",
		Agent:        "codex",
		JobType:      storage.JobTypeSynthesis,
		PanelRunUUID: &runUUID,
		PanelRole:    storage.PanelRoleSynthesis,
		PanelName:    panelName,
	})
	require.NoError(t, err)

	for i, m := range members {
		job := memberJobs[i]
		status := m.status
		if status == "" {
			status = storage.JobStatusDone
		}
		fin := m.finishedAt
		if fin.IsZero() {
			fin = synthFinished.Add(-time.Minute)
		}
		tokenUsage := ""
		if m.costUSD != nil {
			payload := map[string]any{"has_cost": true, "cost_usd": *m.costUSD}
			if m.partialPriced {
				payload["expected_provider_sessions"] = 2
				payload["provider_session_ids"] = []string{"s1"}
			}
			raw, err := json.Marshal(payload)
			require.NoError(t, err)
			tokenUsage = string(raw)
		}
		_, err := db.ExecContext(t.Context(), `UPDATE review_jobs
			SET status = ?, agent_invoked = 1, started_at = ?, finished_at = ?, token_usage = ?
			WHERE id = ?`,
			string(status), fin.Add(-30*time.Second).UTC().Format(time.RFC3339Nano),
			fin.UTC().Format(time.RFC3339Nano), tokenUsage, job.ID)
		require.NoError(t, err)
		if m.doc != nil || m.rawDoc != "" {
			raw := m.rawDoc
			if m.doc != nil {
				b, err := json.Marshal(*m.doc)
				require.NoError(t, err)
				raw = string(b)
			}
			_, err := db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool)
				VALUES (?, ?, 'output', ?, 0)`, job.ID, m.agent, raw)
			require.NoError(t, err)
		}
	}

	synthTokenUsage := ""
	if synthCost != nil {
		raw, err := json.Marshal(map[string]any{"has_cost": true, "cost_usd": *synthCost})
		require.NoError(t, err)
		synthTokenUsage = string(raw)
	}
	_, err = db.ExecContext(t.Context(), `UPDATE review_jobs
		SET status = 'done', claim_blocked = 0, agent_invoked = 1, started_at = ?, finished_at = ?, token_usage = ?
		WHERE id = ?`,
		synthFinished.Add(-10*time.Second).UTC().Format(time.RFC3339Nano),
		synthFinished.UTC().Format(time.RFC3339Nano), synthTokenUsage, synthJob.ID)
	require.NoError(t, err)
	if synthDoc != nil || synthRaw != "" {
		raw := synthRaw
		verdictBool := 1
		if synthDoc != nil {
			b, err := json.Marshal(*synthDoc)
			require.NoError(t, err)
			raw = string(b)
			if !synthDoc.Passed("") {
				verdictBool = 0
			}
		}
		_, err := db.ExecContext(t.Context(), `INSERT INTO reviews (job_id, agent, output, structured_output, verdict_bool)
			VALUES (?, 'codex', 'output', ?, ?)`, synthJob.ID, raw, verdictBool)
		require.NoError(t, err)
	}
	return synthJob
}

func testFinding(problem string, sources ...int) structuredreview.Finding {
	return structuredreview.Finding{
		Severity: "high",
		Kind:     structuredreview.KindDefect,
		Problem:  problem,
		Fix:      "fix " + problem,
		Sources:  sources,
	}
}

func TestFindingMemberStatsAttributionAndCost(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/synthetic/repo-a")
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	// 1. Multi-member run with agreed, solo, duplicate-source, and non-voting advisory member.
	seedPanelRun(t, db, repo.ID, "careful", now.Add(-2*time.Hour),
		&structuredreview.Document{
			SchemaVersion: structuredreview.SchemaVersion,
			Summary:       "Three findings.",
			Verdict:       structuredreview.VerdictFail,
			SourceLabels:  []string{"codex", "claude (security)"},
			Findings: []structuredreview.Finding{
				testFinding("shared bug", 1, 2),
				testFinding("codex solo", 1),
				testFinding("claude solo dup", 2, 2),
			},
		}, "", new(0.50),
		[]memberSpec{
			{
				name: "correctness", agent: "codex",
				doc:     &structuredreview.Document{SchemaVersion: 4, Summary: "fail", Verdict: "fail", Findings: []structuredreview.Finding{testFinding("a"), testFinding("b")}},
				costUSD: new(1.00),
			},
			{
				name: "security", agent: "claude", reviewType: "security",
				doc:     &structuredreview.Document{SchemaVersion: 4, Summary: "fail", Verdict: "fail", Findings: []structuredreview.Finding{testFinding("c")}},
				costUSD: new(2.00),
			},
			{
				name: "advisory", agent: "gemini", nonVoting: true,
				doc:     &structuredreview.Document{SchemaVersion: 4, Summary: "pass", Verdict: "pass", Findings: []structuredreview.Finding{}},
				costUSD: new(0.25),
			},
		},
	)

	// 2. All-clean shortcut run: empty Findings and empty SourceLabels, one allow_failure failure.
	seedPanelRun(t, db, repo.ID, "careful", now.Add(-1*time.Hour),
		&structuredreview.Document{
			SchemaVersion: structuredreview.SchemaVersion,
			Summary:       "No issues found.",
			Verdict:       structuredreview.VerdictPass,
			Findings:      []structuredreview.Finding{},
		}, "", nil,
		[]memberSpec{
			{
				name: "correctness", agent: "codex",
				doc:     &structuredreview.Document{SchemaVersion: 4, Summary: "clean", Verdict: "pass", Findings: []structuredreview.Finding{}},
				costUSD: new(0.50), partialPriced: true, // partial pricing -> lower bound
			},
			{
				name: "security", agent: "claude", reviewType: "security",
				status:     storage.JobStatusFailed,
				configJSON: `{"allow_failure":true}`,
				costUSD:    new(0.10),
			},
		},
	)

	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{
		RepoPath: repo.RootPath,
		Since:    now.Add(-24 * time.Hour),
		AsOf:     now,
	}, "member")
	require.NoError(t, err)
	require.NotNil(t, stats.Members)
	assert.Equal("member", stats.GroupBy)
	assert.Empty(stats.Rows)
	assert.Zero(stats.Members.SkippedPanelRuns)
	// Whole-panel spend includes synthesis ($0.50) + advisory ($0.25) + voting members ($1.00+$2.00+$0.50+$0.10).
	assert.InDelta(4.35, stats.Cost.TotalUSD, 1e-9)
	// MemberStats.Cost includes attributed voting members only ($1.00+$2.00+$0.50+$0.10).
	assert.InDelta(3.60, stats.Members.Cost.TotalUSD, 1e-9)
	assert.False(stats.Members.Cost.Complete)
	assert.Equal(3, stats.Members.Cost.JobsWithCost)
	assert.Equal(4, stats.Members.Cost.JobsTotal)

	require.Len(t, stats.Members.Rows, 2)
	corr := stats.Members.Rows[0]
	assert.Equal("correctness", corr.MemberName)
	assert.Equal(2, corr.Runs)
	assert.Equal(2, corr.AttributedRuns)
	assert.Zero(corr.SkippedRuns)
	assert.Equal(2, corr.StructuredRuns)
	assert.Equal(2, corr.FindingsRaised)
	assert.Equal(2, corr.Cited)
	assert.Equal(1, corr.Agreed)
	assert.Equal(1, corr.Solo)
	assert.InDelta(1.50, corr.Cost.TotalUSD, 1e-9)
	assert.False(corr.Cost.Complete)
	require.NotNil(t, corr.CostPerCited)
	assert.InDelta(0.75, *corr.CostPerCited, 1e-9)

	sec := stats.Members.Rows[1]
	assert.Equal("security", sec.MemberName)
	assert.Equal(2, sec.Runs)
	assert.Equal(2, sec.AttributedRuns)
	assert.Equal(1, sec.StructuredRuns)
	assert.Equal(1, sec.FindingsRaised)
	assert.Equal(2, sec.Cited) // duplicate [2, 2] deduped to 1
	assert.Equal(1, sec.Agreed)
	assert.Equal(1, sec.Solo)
	assert.InDelta(2.10, sec.Cost.TotalUSD, 1e-9)
	assert.True(sec.Cost.Complete)
	require.NotNil(t, sec.CostPerCited)
	assert.InDelta(1.05, *sec.CostPerCited, 1e-9)
}

func TestFindingMemberStatsPassthroughCountsCitedOnly(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repo := storagetest.CreateRepo(t, db, "/synthetic/passthrough")
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	// Single-succeeded passthrough: findings have Sources=[1] without a peer to agree or disagree.
	seedPanelRun(t, db, repo.ID, "solo-panel", now.Add(-time.Hour),
		&structuredreview.Document{
			SchemaVersion: structuredreview.SchemaVersion,
			Summary:       "Passthrough finding.",
			Verdict:       structuredreview.VerdictFail,
			SourceLabels:  []string{"codex"},
			Findings:      []structuredreview.Finding{testFinding("bug", 1)},
		}, "", nil,
		[]memberSpec{
			{
				name: "codex-slot", agent: "codex",
				doc:     &structuredreview.Document{SchemaVersion: 4, Summary: "fail", Verdict: "fail", Findings: []structuredreview.Finding{testFinding("bug")}},
				costUSD: new(1.20),
			},
			{
				name: "failed-slot", agent: "claude", status: storage.JobStatusFailed,
				costUSD: new(0.30),
			},
		},
	)

	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{
		RepoPath: repo.RootPath, Since: now.Add(-24 * time.Hour), AsOf: now,
	}, "member")
	require.NoError(t, err)
	require.NotNil(t, stats.Members)
	assert.Zero(stats.Members.SkippedPanelRuns)
	require.Len(t, stats.Members.Rows, 2)

	row := stats.Members.Rows[0]
	assert.Equal("codex-slot", row.MemberName)
	assert.Equal(1, row.Cited)
	assert.Zero(row.Agreed)
	assert.Zero(row.Solo, "single-input passthrough must not inflate solo counts")
}

func TestFindingMemberStatsSkipsUnattributableRunsAndSortsRepos(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	db := testutil.OpenTestDB(t)

	repoB := storagetest.CreateRepo(t, db, "/synthetic/repo-b")
	repoA := storagetest.CreateRepo(t, db, "/synthetic/repo-a")
	now := time.Date(2026, time.May, 1, 12, 0, 0, 0, time.UTC)

	// 1. Mismatched SourceLabels -> skipped, cost excluded from member spend.
	seedPanelRun(t, db, repoB.ID, "p", now.Add(-3*time.Hour),
		&structuredreview.Document{
			SchemaVersion: 4, Summary: "fail", Verdict: "fail",
			SourceLabels: []string{"wrong-agent"},
			Findings:     []structuredreview.Finding{testFinding("bug", 1)},
		}, "", nil,
		[]memberSpec{{
			name: "m1", agent: "codex",
			doc:     &structuredreview.Document{SchemaVersion: 4, Summary: "fail", Verdict: "fail", Findings: []structuredreview.Finding{testFinding("bug")}},
			costUSD: new(5.00),
		}},
	)

	// 2. Empty SourceLabels when a member had a finding -> not a clean shortcut -> skipped.
	seedPanelRun(t, db, repoB.ID, "p", now.Add(-2*time.Hour),
		&structuredreview.Document{
			SchemaVersion: 4, Summary: "clean", Verdict: "pass",
			Findings: []structuredreview.Finding{},
		}, "", nil,
		[]memberSpec{{
			name: "m1", agent: "codex",
			doc: &structuredreview.Document{SchemaVersion: 4, Summary: "fail", Verdict: "fail", Findings: []structuredreview.Finding{testFinding("dropped")}},
		}},
	)

	// 3. Invalid member JSON -> skipped without aborting summary.
	seedPanelRun(t, db, repoB.ID, "p", now.Add(-90*time.Minute),
		&structuredreview.Document{
			SchemaVersion: 4, Summary: "clean", Verdict: "pass",
			Findings: []structuredreview.Finding{},
		}, "", nil,
		[]memberSpec{{name: "m1", agent: "codex", rawDoc: `{not-json`}},
	)

	// 4. Member finished after asOf -> skipped.
	seedPanelRun(t, db, repoB.ID, "p", now.Add(-30*time.Minute),
		&structuredreview.Document{
			SchemaVersion: 4, Summary: "clean", Verdict: "pass",
			Findings: []structuredreview.Finding{},
		}, "", nil,
		[]memberSpec{{
			name: "m1", agent: "codex", finishedAt: now.Add(time.Minute),
			doc: &structuredreview.Document{SchemaVersion: 4, Summary: "clean", Verdict: "pass", Findings: []structuredreview.Finding{}},
		}},
	)

	// 5. Valid clean run in repoA to confirm deterministic cross-repo ordering.
	seedPanelRun(t, db, repoA.ID, "p", now.Add(-time.Hour),
		&structuredreview.Document{
			SchemaVersion: 4, Summary: "clean", Verdict: "pass",
			Findings: []structuredreview.Finding{},
		}, "", nil,
		[]memberSpec{{
			name: "m1", agent: "codex",
			doc: &structuredreview.Document{SchemaVersion: 4, Summary: "clean", Verdict: "pass", Findings: []structuredreview.Finding{}},
		}},
	)

	stats, err := GetFindingStats(t.Context(), db, SummaryOptions{
		AllRepos: true, Since: now.Add(-24 * time.Hour), AsOf: now,
	}, "member")
	require.NoError(t, err)
	require.NotNil(t, stats.Members)
	assert.Equal(4, stats.Members.SkippedPanelRuns)
	assert.Zero(stats.Members.Cost.TotalUSD, "skipped run spend must stay out of member spend")
	require.Len(t, stats.Members.Rows, 2)
	assert.Equal(repoA.RootPath, stats.Members.Rows[0].RepoPath)
	assert.Equal(1, stats.Members.Rows[0].AttributedRuns)
	assert.Equal(repoB.RootPath, stats.Members.Rows[1].RepoPath)
	assert.Equal(4, stats.Members.Rows[1].Runs)
	assert.Equal(4, stats.Members.Rows[1].SkippedRuns)
	assert.Zero(stats.Members.Rows[1].AttributedRuns)
}
