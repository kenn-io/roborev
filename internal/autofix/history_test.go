package autofix

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFormatReviewedRef(t *testing.T) {
	assert.Empty(t, FormatReviewedRef(" \n\t"))
	assert.Equal(t, "Reviewed git ref: \"abc123\".\n\n", FormatReviewedRef(" abc123 "))
	assert.Equal(t, "Reviewed git ref: \"abc\\n123\".\n\n", FormatReviewedRef("abc\n123"))
}
