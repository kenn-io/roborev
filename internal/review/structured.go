package review

import (
	"encoding/json/jsontext"
	"fmt"

	"go.kenn.io/roborev/pkg/structuredreview"
)

var CustomReviewSchema = structuredreview.Schema

type StructuredReview = structuredreview.Document

type StructuredFinding = structuredreview.Finding

func DecodeStructuredReview(raw jsontext.Value) (StructuredReview, error) {
	return structuredreview.Decode(raw)
}

// validateLiveDocument rejects documents a live agent must not return. Stored
// documents may be older versions, or come from producers without a verdict,
// kind, or confidence, but a live agent must supply those fields. Missing nit
// and unlikely classifications default to false. A failing verdict
// with no finding says nothing actionable, and unable_to_review means the
// agent never assessed the change; both are agent errors so retry and backup
// failover run instead of recording a misleading review.
func validateLiveDocument(agentName string, doc StructuredReview) error {
	if doc.SchemaVersion != structuredreview.SchemaVersion {
		return fmt.Errorf(
			"agent %s returned structured review schema_version %d, want %d",
			agentName, doc.SchemaVersion, structuredreview.SchemaVersion,
		)
	}
	if doc.Verdict == "" {
		return fmt.Errorf("agent %s returned a structured review without a verdict", agentName)
	}
	for i, finding := range doc.Findings {
		if finding.Kind == "" {
			return fmt.Errorf(
				"agent %s returned structured review finding %d without a kind or confidence",
				agentName, i+1,
			)
		}
	}
	if doc.Verdict == structuredreview.VerdictFail && len(doc.Findings) == 0 {
		return fmt.Errorf(
			"agent %s reported a failing verdict without any finding: %s",
			agentName, doc.Summary,
		)
	}
	if doc.UnableToReview() {
		return &UnableToReviewError{Agent: agentName, Summary: doc.Summary}
	}
	return nil
}

// UnableToReviewError reports that an agent returned the unable_to_review
// verdict: it never assessed the change. Summary is the agent's own reason.
type UnableToReviewError struct {
	Agent   string
	Summary string
}

func (e *UnableToReviewError) Error() string {
	return fmt.Sprintf("agent %s could not review the change: %s", e.Agent, e.Summary)
}
