package reports

import (
	"encoding/json"
	"encoding/json/jsontext"

	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/pkg/structuredreview"
)

// completeReviewFixture creates a JSON review for tests whose subject is job
// lifecycle or metadata rather than agent output parsing. Tests of findings
// should supply their own structured document through CompleteJobResult.
func completeReviewFixture(db *storage.DB, id int64, agent, prompt, summary string) error {
	job, err := db.GetJobByID(id)
	if err != nil {
		return err
	}
	if prompt != "" {
		if err := db.SaveJobPrompt(id, prompt); err != nil {
			return err
		}
	}
	if job.IsTaskJob() || job.IsFixJob() {
		return db.CompleteJob(id, agent, summary)
	}
	raw := reviewFixtureJSON(summary)
	if job.JobType == "synthesis" {
		doc, err := structuredreview.Decode(raw)
		if err != nil {
			return err
		}
		doc.SourceLabels = []string{agent}
		for i := range doc.Findings {
			doc.Findings[i].Sources = []int{1}
		}
		raw, err = json.Marshal(doc)
		if err != nil {
			return err
		}
	}

	return db.CompleteJobResult(id, agent, storage.ReviewCompletion{StructuredOutput: raw})
}

// reviewFixtureJSON describes a synthetic fixture, not a legacy conversion.
func reviewFixtureJSON(summary string) jsontext.Value {
	if json.Valid([]byte(summary)) {
		return jsontext.Value(summary)
	}
	doc := structuredreview.Document{
		SchemaVersion: structuredreview.SchemaVersion, Summary: summary,
		Verdict: structuredreview.VerdictPass, Findings: []structuredreview.Finding{},
	}
	if doc.Summary == "" {
		doc.Summary = "No review output was produced."
	}
	switch storage.ParseVerdict(summary) {
	case storage.VerdictFail:
		severity := storage.HighestSeverityLabel(summary)
		if severity == "" {
			severity = "medium"
		}
		doc.Verdict = structuredreview.VerdictFail
		doc.Findings = []structuredreview.Finding{{
			Severity: severity, Kind: structuredreview.KindDefect, Confidence: 0.8,
			Problem: summary, Fix: "Apply the correction described in the test finding.",
		}}
	case storage.VerdictUnknown:
		doc.Verdict = structuredreview.VerdictUnableToReview
	}
	raw, err := json.Marshal(doc)
	if err != nil {
		panic(err)
	}
	return raw
}
