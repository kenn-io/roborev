package kata

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeRefuteReason(t *testing.T) {
	evidence := strings.Repeat("e", MinEvidenceRunes)
	encoded, err := EncodeRefuteReason("refute", evidence, new("spurious"))
	require.NoError(t, err)
	assert.Equal(t, "<!-- roborev-refute:v1 reason=spurious -->\n"+evidence, encoded)
	legacy, err := EncodeRefuteReason("refute", evidence, nil)
	require.NoError(t, err)
	assert.Equal(t, evidence, legacy)
}

func TestEncodeRefuteReasonValidatesKindAndEvidence(t *testing.T) {
	reason := "spurious"
	_, err := EncodeRefuteReason("reply", strings.Repeat("e", MinEvidenceRunes), &reason)
	assert.ErrorIs(t, err, ErrRequestRejected)
	_, err = EncodeRefuteReason("refute", strings.Repeat("e", MinEvidenceRunes), new("unknown"))
	assert.ErrorIs(t, err, ErrRequestRejected)
	_, err = EncodeRefuteReason("refute", "<!-- roborev-refute:v2 reason=spurious -->\n"+strings.Repeat("e", MinEvidenceRunes), nil)
	assert.ErrorIs(t, err, ErrRequestRejected)
}
