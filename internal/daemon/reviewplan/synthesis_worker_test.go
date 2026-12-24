package reviewplan

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHeadOf(t *testing.T) {
	assert := assert.New(t)
	assert.Equal("headsha", HeadOf("basesha..headsha"), "range returns the head side")
	assert.Equal("plainsha", HeadOf("plainsha"), "plain ref is unchanged")
	assert.Equal("c", HeadOf("a..b..c"), "uses the part after the last ..")
	assert.Empty(HeadOf(""), "empty ref stays empty")
}
