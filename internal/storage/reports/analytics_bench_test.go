package reports

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/storagetest"
)

func BenchmarkAggregateAnalyticsTimeSeries(b *testing.B) {
	base := time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC)
	cases := []struct {
		name        string
		bucketCount int
		reviewCount int
	}{
		{name: "720-hourly-1-review", bucketCount: 720, reviewCount: 1},
		{name: "8760-hourly-1-review", bucketCount: 8760, reviewCount: 1},
		{name: "43824-hourly-1-review", bucketCount: 43824, reviewCount: 1},
		{name: "720-hourly-1000-reviews", bucketCount: 720, reviewCount: 1000},
		{name: "8760-hourly-10000-reviews", bucketCount: 8760, reviewCount: 10000},
	}

	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			rows := make([]analyticsRow, tc.reviewCount)
			for i := range rows {
				rows[i] = analyticsRow{
					project: "synthetic-project", source: "synthetic-source",
					agent: "synthetic-agent", model: "synthetic-model",
					jobType: storage.JobTypeReview, status: storage.JobStatusDone,
					finishedAt:     base.Add(time.Duration(i%tc.bucketCount) * time.Hour),
					reviewDuration: 1.5, attemptDuration: 1,
					verdict: sql.NullInt64{Int64: 1, Valid: true}, eligible: true,
				}
			}
			opts := AnalyticsOptions{
				Since: base, Until: base.Add(time.Duration(tc.bucketCount) * time.Hour),
				Bucket: AnalyticsBucketHour,
			}

			b.ReportAllocs()
			var result *AnalyticsSnapshot
			for b.Loop() {
				aggregator := newAnalyticsAggregator(opts)
				for i := range rows {
					aggregator.add(&rows[i])
				}
				result = aggregator.snapshot()
			}
			require.NotNil(b, result)
		})
	}
}

// BenchmarkGetAnalytics measures the complete storage path behind the
// Analytics view: the window query and the aggregation into a snapshot.
func BenchmarkGetAnalytics(b *testing.B) {
	db, until := storagetest.OpenAnalyticsBenchmarkDB(b)
	cases := []struct {
		name string
		opts AnalyticsOptions
	}{
		{"30d-day", AnalyticsOptions{Since: until.AddDate(0, 0, -30), Until: until, Bucket: AnalyticsBucketDay}},
		{"30d-day-split-model", AnalyticsOptions{
			Since: until.AddDate(0, 0, -30), Until: until, Bucket: AnalyticsBucketDay, Split: AnalyticsSplitModel,
		}},
		{"30d-day-split-project", AnalyticsOptions{
			Since: until.AddDate(0, 0, -30), Until: until, Bucket: AnalyticsBucketDay, Split: AnalyticsSplitProject,
		}},
		{"30d-day-project", AnalyticsOptions{
			Since: until.AddDate(0, 0, -30), Until: until, Bucket: AnalyticsBucketDay, Projects: []string{"repo-1"},
		}},
		{"30d-day-agent-model", AnalyticsOptions{
			Since: until.AddDate(0, 0, -30), Until: until, Bucket: AnalyticsBucketDay,
			Agents: []string{"agent-1"}, Models: []string{"model-2"},
		}},
		{"empty", AnalyticsOptions{Since: until.Add(time.Hour), Until: until.Add(2 * time.Hour), Bucket: AnalyticsBucketHour}},
		{"1h-hour", AnalyticsOptions{Since: until.Add(-time.Hour), Until: until, Bucket: AnalyticsBucketHour}},
		{"48h-hour", AnalyticsOptions{Since: until.Add(-48 * time.Hour), Until: until, Bucket: AnalyticsBucketHour}},
		{"7d-day", AnalyticsOptions{Since: until.AddDate(0, 0, -7), Until: until, Bucket: AnalyticsBucketDay}},
		{"90d-week", AnalyticsOptions{Since: until.AddDate(0, 0, -90), Until: until, Bucket: AnalyticsBucketWeek}},
		{"all-month", AnalyticsOptions{Until: until, Bucket: AnalyticsBucketMonth}},
	}
	for _, tc := range cases {
		b.Run(tc.name, func(b *testing.B) {
			b.ReportAllocs()
			for b.Loop() {
				_, err := GetAnalytics(db, tc.opts)
				require.NoError(b, err)
			}
		})
	}
}
