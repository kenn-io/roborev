package reviewplan

import (
	"testing"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestHeadOf(t *testing.T) {
	assert := assert.New(t)
	assert.Equal("headsha", HeadOf("basesha..headsha"), "range returns the head side")
	assert.Equal("plainsha", HeadOf("plainsha"), "plain ref is unchanged")
	assert.Equal("c", HeadOf("a..b..c"), "uses the part after the last ..")
	assert.Empty(HeadOf(""), "empty ref stays empty")
}

func TestWorkflowForJobFixType(t *testing.T) {
	assert := assert.New(t)
	assert.Equal("fix", WorkflowForJob(storage.JobTypeFix, config.ReviewTypeDefault))
	assert.Equal("fix", WorkflowForJob(storage.JobTypeCompact, config.ReviewTypeDefault))
	assert.Equal("review", WorkflowForJob(storage.JobTypeReview, config.ReviewTypeDefault))
	assert.Equal("security", WorkflowForJob(storage.JobTypeReview, "security"))
	assert.Equal("lookahead", WorkflowForJob(storage.JobTypeReview, "lookahead"))
}
