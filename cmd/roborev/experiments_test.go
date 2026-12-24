package main

import (
	"bytes"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func setupExperimentServer(t *testing.T) (*storage.DB, *storage.Repo, *httptest.Server) {
	t.Helper()
	db := testutil.OpenTestDB(t)
	repo := testutil.CreateTestRepo(t, db)
	server := daemon.NewServer(db, config.DefaultConfig(), "")
	t.Cleanup(func() { _ = server.Close() })
	httpServer := httptest.NewServer(server.Handler())
	t.Cleanup(httpServer.Close)
	clitest.PatchServerAddr(t, httpServer.URL)
	return db, repo, httpServer
}

func TestStoredExperimentDefinition(t *testing.T) {
	const definition = `[experiments.session-v1]
enabled = true
ratio = 0.5
workflows = ["ci"]
[experiments.session-v1.config]
reuse_review_session = true
`
	env := clitest.SetupConfigEnv(t, definition, "")
	global, err := config.LoadGlobal()
	require.NoError(t, err)
	selection, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{Global: global, Workflow: config.ExperimentWorkflowCI, Subject: config.ExperimentSubject{Repository: "example", Branch: "feature"}})
	require.NoError(t, err)
	a := selection.Assignment
	require.NotNil(t, a)
	db, repo, httpServer := setupExperimentServer(t)
	check := func(t *testing.T, content string, conflict bool) {
		t.Helper()
		require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(content), 0o600))
		err := validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard)
		if conflict {
			require.ErrorContains(t, err, "use a new experiment ID")
			var stderr bytes.Buffer
			cmd := configValidateCmd()
			cmd.SetErr(&stderr)
			cli.RenderError(cmd, nil, err)
			assert.NotContains(t, stderr.String(), "--help")
			doctor := loadDoctorEnv(t.Context(), env.RepoDir, newDoctorDaemon(lifecycle.GetDaemonEndpoint()))
			checks := checkDoctorExperiments(doctor)
			require.Len(t, checks, 1)
			assert.Equal(t, doctorFail, checks[0].Status)
			assert.Equal(t, err.Error(), checks[0].Summary)
			require.NoError(t, validateConfigForScope(t.Context(), env.Resolver, scopeGlobal, io.Discard))
		} else {
			require.NoError(t, err)
		}
	}
	t.Run("unused", func(t *testing.T) { check(t, definition, false) })
	_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "feature", Agent: "test", Experiment: &storage.ExperimentAssignmentInput{
		ExperimentID: a.ID, DefinitionHash: a.DefinitionHash, DefinitionJSON: a.DefinitionJSON, Arm: string(a.Arm), SubjectHash: a.SubjectHash, EffectiveConfigHash: "plan", EffectiveConfigJSON: `{"Agent":"test"}`,
	}})
	require.NoError(t, err)
	changed := strings.Replace(definition, "0.5", "0.7", 1)
	t.Run("matching", func(t *testing.T) { check(t, definition, false) })
	t.Run("changed", func(t *testing.T) { check(t, changed, true) })
	t.Run("disabled", func(t *testing.T) { check(t, strings.Replace(changed, "true", "false", 1), false) })
	httpServer.Close()
	t.Run("down", func(t *testing.T) { check(t, changed, false) })
}

func TestExperimentsReportReservedIDs(t *testing.T) {
	t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
	db, repo, _ := setupExperimentServer(t)
	for _, id := range []string{"team/name", "literal%value", "question?mark", "hash#tag", ".", ".."} {
		t.Run(id, func(t *testing.T) {
			_, err := db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: id, Agent: "test", Experiment: &storage.ExperimentAssignmentInput{
				ExperimentID: id, DefinitionHash: "definition", DefinitionJSON: `{"ratio":0.5}`,
				Arm: "default", SubjectHash: id, EffectiveConfigHash: "plan", EffectiveConfigJSON: `{"Agent":"test"}`,
			}})
			require.NoError(t, err)
			cmd := reportExperimentCmd()
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs([]string{id, "--json"})
			require.NoError(t, cmd.Execute())
			var report storage.ExperimentReport
			require.NoError(t, json.Unmarshal(out.Bytes(), &report))
			assert.Equal(t, id, report.ID)
			assert.Equal(t, 1, report.Default.Subjects)
		})
	}
}

func experimentReportFixture() storage.ExperimentReport {
	return storage.ExperimentReport{
		ID: "example-v1", Ratio: new(.5), AsOf: time.Date(2026, 1, 3, 0, 0, 0, 0, time.UTC), MinSubjects: 4,
		// Four standalone units and a panel with completed synthesis and a
		// pending advisory member account for six invoked components.
		Default: storage.ExperimentArmReport{
			Subjects: 4, ReviewUnits: 5, TerminalUnits: 4, PendingUnits: 1,
			AttributionCompleteUnits: 5, OutputUnits: 5, CanonicalStatuses: storage.ExperimentCanonicalStatuses{Done: 5},
			Cost: storage.ExperimentCostCoverage{EligibleComponents: 6, PricedComponents: 0, Reason: "Complete terminal components and full cost coverage are required; run backfill-tokens for missing recorded dollars."},
		},
		Experiment: storage.ExperimentArmReport{
			Subjects: 4, ReviewUnits: 4, TerminalUnits: 4, AttributionCompleteUnits: 4, OutputUnits: 4,
			CanonicalStatuses: storage.ExperimentCanonicalStatuses{Done: 4},
			Cost:              storage.ExperimentCostCoverage{EligibleComponents: 4, Reason: "Complete terminal components and full cost coverage are required; run backfill-tokens for missing recorded dollars."},
		},
		Integrity: storage.ExperimentIntegrity{Complete: true},
		Allocation: storage.ExperimentAllocation{
			DefaultSubjects: 4, ExperimentalSubjects: 4, ExpectedDefault: new(4.0), ExpectedExperimental: new(4.0),
			ChiSquare: new(0.0), PValue: new(1.0), Approximate: true,
		},
		Method: storage.ExperimentReportMethod{Resamples: 4096, Confidence: .95, Exploratory: true, OutcomeBasis: "latest retained attempts"},
		Metrics: []storage.ExperimentMetricComparison{
			{
				Metric: "cost_per_review", State: "not enough data", Reason: "Required metric coverage is incomplete.",
				Default:    storage.ExperimentMetricValue{ExpectedUnits: 5, Coverage: new(0.0)},
				Experiment: storage.ExperimentMetricValue{ExpectedUnits: 4, Coverage: new(0.0)},
			},
			{
				Metric: "duration_p50_seconds", Default: storage.ExperimentMetricValue{Value: new(10.0), Subjects: 4, Units: 5, ExpectedUnits: 5, Coverage: new(1.0), Complete: true},
				Experiment: storage.ExperimentMetricValue{Value: new(5.0), Subjects: 4, Units: 4, ExpectedUnits: 4, Coverage: new(1.0), Complete: true},
				Delta:      new(-5.0), Interval: &storage.ExperimentInterval{Low: -6, High: -4}, PValue: new(2.0 / 70), RandomizationThreshold: new(3.0), Permutations: 70, State: "better",
				Reason: "Exploratory, unadjusted comparison.",
			},
		},
	}
}

// The controlled daemon catches lost query options, bypassed endpoint auth,
// JSON polluted by prose, and swallowed HTTP/decoding errors.
func TestExperimentsReport(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		args                  []string
		status                int
		body                  string
		wantError             string
		since, until, minimum string
	}{
		{name: "human", status: 200},
		{name: "zero until", args: []string{"--until", "0001-01-01T00:00:00Z"}, status: 200, until: "0001-01-01T00:00:00Z"},
		{name: "zero since", args: []string{"--since", "0001-01-01T00:00:00Z"}, status: 200, since: "0001-01-01T00:00:00Z"},
		{name: "json bounds", args: []string{"--json", "--since", "2026-01-01T02:00:00+02:00", "--until", "2026-01-03T00:00:00Z", "--min-subjects", "2"}, status: 200, since: "2026-01-01T02:00:00+02:00", until: "2026-01-03T00:00:00Z", minimum: "2"},
		{name: "unknown", status: 404, body: `{"detail":"unknown experiment"}`, wantError: "404 Not Found: unknown experiment"},
		{name: "invalid error body", status: 500, body: `{`, wantError: "500 Internal Server Error"},
		{name: "empty detail", status: 404, body: `{}`, wantError: "404 Not Found"},
		{name: "invalid response", status: 200, body: `{`, wantError: "parse response"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("ROBOREV_DATA_DIR", t.TempDir())
			const key = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
			require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(`auth_key = "`+key+`"`), 0o600))
			requests := 0
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer "+key, r.Header.Get("Authorization"))
				if r.URL.Path == "/api/ping" {
					clitest.WriteJSON(w, map[string]any{"ok": true, "service": "roborev"})
					return
				}
				requests++
				assert.Equal(t, http.MethodGet, r.Method)
				assert.Equal(t, "/api/experiments/example-v1/report", r.URL.Path)
				assert.Equal(t, tc.since, r.URL.Query().Get("since"))
				assert.Equal(t, tc.until, r.URL.Query().Get("until"))
				if tc.since == "" {
					assert.NotContains(t, r.URL.Query(), "since")
				}
				if tc.until == "" {
					assert.NotContains(t, r.URL.Query(), "until")
				}
				minimum := tc.minimum
				if minimum == "" {
					minimum = "4"
				}
				assert.Equal(t, minimum, r.URL.Query().Get("min_subjects"))
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				if tc.body != "" {
					_, _ = w.Write([]byte(tc.body))
					return
				}
				clitest.WriteJSON(w, experimentReportFixture())
			}))
			t.Cleanup(srv.Close)
			clitest.PatchServerAddr(t, srv.URL)
			cmd := reportExperimentCmd()
			if tc.name == "human" {
				assert.Equal(t, formatExperimentReport(experimentReportFixture()), clitest.RunForStdout(t, cmd, "example-v1"))
				return
			}
			var out bytes.Buffer
			cmd.SetOut(&out)
			cmd.SetErr(&out)
			cmd.SilenceUsage, cmd.SilenceErrors = true, true
			cmd.SetArgs(append([]string{"example-v1"}, tc.args...))
			err := cmd.Execute()
			assert.Equal(t, 1, requests)
			if tc.wantError != "" {
				require.ErrorContains(t, err, tc.wantError)
				return
			}
			require.NoError(t, err)
			if tc.name == "json bounds" {
				var got storage.ExperimentReport
				require.NoError(t, json.Unmarshal(out.Bytes(), &got))
				expected, err := json.Marshal(experimentReportFixture())
				require.NoError(t, err)
				assert.JSONEq(t, string(expected), out.String())
			}
		})
	}
}

func TestFormatExperimentReport(t *testing.T) {
	report := experimentReportFixture()
	out := formatExperimentReport(report)
	assert := assert.New(t)
	assert.Contains(out, "example-v1")
	assert.Contains(out, "subjects=4")
	assert.Contains(out, "review units=5")
	assert.Contains(out, "pending=1")
	assert.Contains(out, "cost unknown")
	assert.Contains(out, "0/6 components priced")
	assert.Contains(out, "run backfill-tokens for missing recorded dollars")
	assert.Contains(out, "cost_per_review")
	assert.Contains(out, "not enough data")
	assert.Contains(out, "duration_p50_seconds")
	assert.Contains(out, "subjects=4, units=5/5, coverage=100.0%")
	assert.Contains(out, "better")
	assert.Contains(out, "95% randomization threshold=3")
	assert.Contains(out, "exact, 70 permutations")
	assert.Contains(out, "bootstrap 95% interval=[-6, -4]")
	assert.Contains(out, "4096 resamples")
	assert.Contains(out, "Bootstrap intervals are approximate")
	assert.Contains(out, "latest retained attempts")
	assert.Contains(out, "exploratory, unadjusted")

	// Each distinct reason appears once while each metric retains its status.
	report.Metrics = append(report.Metrics,
		storage.ExperimentMetricComparison{Metric: "job_failure_rate", State: "not enough data", Reason: "Required metric coverage is incomplete."},
		storage.ExperimentMetricComparison{Metric: "findings_low_per_review", State: "no detectable difference", Reason: "Exploratory, unadjusted comparison.", Default: report.Metrics[1].Default, Experiment: report.Metrics[1].Default, Delta: new(0.0), Interval: &storage.ExperimentInterval{Low: -1, High: 1}, PValue: new(1.0), RandomizationThreshold: new(1.0), Permutations: 70},
	)
	out = formatExperimentReport(report)
	for _, reason := range []string{
		report.Default.Cost.Reason,
		"Required metric coverage is incomplete.",
		"Exploratory, unadjusted comparison.",
	} {
		assert.Equal(1, strings.Count(out, reason), reason)
	}
	assert.Contains(out, "job_failure_rate: not enough data")
	assert.Contains(out, "findings_low_per_review: no detectable difference")

	// An incomplete metric still displays coverage, with inference unavailable.
	report.Metrics = report.Metrics[:2]
	metric := &report.Metrics[1]
	metric.Default.Units, metric.Default.Coverage, metric.Default.Complete = 4, new(.8), false
	metric.State, metric.Reason = "not enough data", "Required metric coverage is incomplete."
	metric.Delta, metric.Interval, metric.PValue, metric.RandomizationThreshold = nil, nil, nil, nil
	metric.Permutations = 0
	out = formatExperimentReport(report)
	assert.Contains(out, "subjects=4, units=4/5, coverage=80.0%")
	assert.Contains(out, "duration_p50_seconds: not enough data")
	assert.NotContains(out, "95% randomization threshold=")
	assert.NotContains(out, "bootstrap 95% interval")
}

func TestReportExperimentGrammarPath(t *testing.T) {
	clitest.IsolateCLIErrorGlobals(t)
	root := newRootCmd()
	cmd := grammarCommand(t, root, "report experiment")
	assert.False(t, cmd.Hidden)
}

func TestFormatExperimentReportSuccess(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"heading and gated reasons", func(t *testing.T) {
			report := experimentReportFixture()
			require.NoError(t, json.Unmarshal([]byte(`{"success":{"metric":"cost_per_review","direction":"lower","min_effect":"20%","state":"bar not met","reason":"Minimum improvement was not established.","guards":[{"guard":"job_failure_rate <= +0","state":"bar met","reason":"Bound met."}]}}`), &report))
			out := formatExperimentReport(report)
			assert.Contains(t, out, "Success bar across enrolled repositories (exploratory, unadjusted look): bar not met")
			assert.Contains(t, out, "cost_per_review lower by at least 20%")
			assert.Contains(t, out, "Minimum improvement was not established.")
			assert.Contains(t, out, "job_failure_rate <= +0: bar met")

			incomplete := storage.ExperimentMetricCoverageIncompleteReason
			report.Success.Reason = incomplete
			report.Success.Guards = []storage.ExperimentGuardResult{
				{Guard: "cost_per_review <= 0", State: "not enough data", Reason: "cost_per_review: " + incomplete},
				{Guard: "job_failure_rate <= 0", State: "not enough data", Reason: storage.ExperimentSuccessGatedReason},
				{Guard: "off_plan_rate <= 0", State: "not enough data", Reason: storage.ExperimentSuccessGatedReason},
			}
			out = formatExperimentReport(report)
			assert.Contains(t, out, "\n  "+incomplete+"\n  cost_per_review <= 0: not enough data; cost_per_review: "+incomplete+"\n")
			assert.NotContains(t, out, storage.ExperimentSuccessGatedReason)
			assert.Contains(t, out, "  job_failure_rate <= 0: not enough data\n  off_plan_rate <= 0: not enough data\n")

			report.Method.Exploratory, report.Method.Adjusted = false, true
			assert.Contains(t, formatExperimentReport(report), "Success bar across enrolled repositories: bar not met")
		}},
		{"TestFormatExperimentReportSuccessUnavailableDetails", func(t *testing.T) {
			report := experimentReportFixture()
			report.Success = &storage.ExperimentSuccessResult{State: "not enough data", Reason: "Stored success definition is invalid."}
			out := formatExperimentReport(report)
			assert.Contains(t, out, "Success bar across enrolled repositories (exploratory, unadjusted look): not enough data\n  Stored success definition is invalid.")
			assert.NotContains(t, out, "not enough data (  by at least )")
			report.Success = &storage.ExperimentSuccessResult{Metric: "cost_per_review", Direction: "lower", MinEffect: "10%", State: "not enough data", Reason: "cost_per_review: " + storage.ExperimentMetricCoverageIncompleteReason, Guards: []storage.ExperimentGuardResult{{Guard: "cost_per_review <= 0", State: "not enough data", Reason: "cost_per_review: " + storage.ExperimentMetricCoverageIncompleteReason}}}
			out = formatExperimentReport(report)
			assert.Contains(t, out, "  cost_per_review: "+storage.ExperimentMetricCoverageIncompleteReason+"\n  cost_per_review <= 0: not enough data; cost_per_review: "+storage.ExperimentMetricCoverageIncompleteReason+"\n")
			report.Success.Reason = storage.ExperimentSuccessGuardUnavailableReason
			report.Success.Guards[0].Guard = "cost_per_review <= +0%"
			report.Success.Guards[0].Reason = "Relative guard is unavailable for a zero or undefined default baseline."
			out = formatExperimentReport(report)
			assert.Contains(t, out, "  "+report.Success.Reason+"\n  cost_per_review <= +0%: not enough data; "+report.Success.Guards[0].Reason+"\n")
		}},
		{"TestFormatExperimentReportSuccessSeparatedGuardReasons", func(t *testing.T) {
			report := experimentReportFixture()
			shared := "Raw endpoint 0.2 exceeds bound 0.05."
			report.Success = &storage.ExperimentSuccessResult{
				Metric: "cost_per_review", Direction: "lower", MinEffect: "10%",
				State: "bar not met", Reason: storage.ExperimentSuccessGuardsFailedReason,
				Guards: []storage.ExperimentGuardResult{
					{Guard: "job_failure_rate <= +0.05", State: "bar not met", Reason: shared},
					{Guard: "off_plan_rate <= +0.05", State: "bar met", Reason: "Bound met."},
					{Guard: "fail_verdict_rate <= +0.05", State: "bar not met", Reason: shared},
				},
			}
			out := formatExperimentReport(report)
			assert.Contains(t, out, "Success bar across enrolled repositories (exploratory, unadjusted look): bar not met (cost_per_review lower by at least 10%)\n"+
				"  "+storage.ExperimentSuccessGuardsFailedReason+"\n"+
				"  job_failure_rate <= +0.05: bar not met; "+shared+"\n"+
				"  off_plan_rate <= +0.05: bar met; Bound met.\n"+
				"  fail_verdict_rate <= +0.05: bar not met; "+shared+"\n")
		}},
	} {
		t.Run(tc.name, tc.run)
	}
}
