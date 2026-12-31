package workerpool

import (
	"encoding/json/v2"
	"fmt"

	"go.kenn.io/roborev/internal/daemon/reviewplan"
	"go.kenn.io/roborev/internal/storage"
)

func ReadSuppliedReviewSnapshot(job *storage.ReviewJob) (reviewplan.SuppliedReviewSnapshot, error) {
	if job.IsSynthesisJob() {
		cfg, err := reviewplan.SynthesisConfig(job)
		if err != nil {
			return reviewplan.SuppliedReviewSnapshot{}, err
		}
		if cfg.Supplied == nil {
			return reviewplan.SuppliedReviewSnapshot{}, fmt.Errorf("supplied synthesis settings are missing")
		}
		return *cfg.Supplied, nil
	}
	var snapshot reviewplan.SuppliedReviewSnapshot
	err := json.Unmarshal([]byte(job.PanelMemberConfigJSON), &snapshot)
	return snapshot, err
}
