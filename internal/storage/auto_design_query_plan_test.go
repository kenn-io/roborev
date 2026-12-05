package storage

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAutoDesignSlotUsesIndexes(t *testing.T) {
	t.Parallel()
	db := openTestDB(t)
	t.Cleanup(func() { db.Close() })
	plan := queryPlan(t, db, "SELECT "+autoDesignSlotAvailable, 1, "design", 1, 1, "design", "ref")
	assert.Contains(t, plan, "idx_review_jobs_auto_design_dedup (repo_id=? AND commit_id=?")
	assert.Contains(t, plan, "idx_review_jobs_auto_design_dedup_ref (repo_id=? AND git_ref=?")
}
