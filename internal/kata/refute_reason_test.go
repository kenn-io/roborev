package kata

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEncodeRefuteReason(t *testing.T) {
	t.Parallel()

	// Exact 40-rune Unicode boundary with leading/trailing/internal whitespace preserved verbatim.
	boundary := "  " + strings.Repeat("界", 40) + "\n"
	for _, reason := range []string{RefuteReasonFalsePositive, RefuteReasonSpurious, RefuteReasonRiskAccepted} {
		t.Run(reason, func(t *testing.T) {
			encoded, err := EncodeRefuteReason("refute", boundary, &reason)
			require.NoError(t, err)
			assert.Equal(t, "<!-- roborev-refute:v1 reason="+reason+" -->\n"+boundary, encoded)

			decoded := DecodeCommentBody("refute", encoded)
			assert.Equal(t, DecodedCommentBody{
				Reason:        reason,
				ReasonState:   ReasonStateExplicit,
				Evidence:      boundary,
				EvidenceValid: true,
			}, decoded)
		})
	}

	// Omitted reason preserves bytes verbatim, including short strings for non-reason paths.
	short := "short"
	plain, err := EncodeRefuteReason("refute", short, nil)
	require.NoError(t, err)
	assert.Equal(t, short, plain)
}

func TestEncodeRefuteReasonRejectsInvalidInputAndShortEvidence(t *testing.T) {
	t.Parallel()

	validEvidence := strings.Repeat("e", 40)
	cases := []struct {
		name     string
		kind     string
		evidence string
		reason   *string
	}{
		{"reason on reply", "reply", validEvidence, new(RefuteReasonSpurious)},
		{"reason on confirm", "confirm", validEvidence, new(RefuteReasonFalsePositive)},
		{"reason on supersede", "supersede", validEvidence, new(RefuteReasonRiskAccepted)},
		{"unknown reason", "refute", validEvidence, new("unknown")},
		{"empty reason string", "refute", validEvidence, new("")},
		{"reserved marker prefix without reason", "refute", "<!-- roborev-refute:v2 reason=spurious -->\n" + validEvidence, nil},
		{"reserved marker prefix with reason", "refute", "<!-- roborev-refute:v1 reason=spurious -->\n" + validEvidence, new(RefuteReasonSpurious)},
		{"empty evidence with reason", "refute", "", new(RefuteReasonSpurious)},
		{"whitespace-only evidence with reason", "refute", strings.Repeat(" \t\n", 30), new(RefuteReasonSpurious)},
		{"one-char evidence with reason", "refute", "x", new(RefuteReasonSpurious)},
		{"39 runes with reason", "refute", strings.Repeat("界", 39), new(RefuteReasonFalsePositive)},
		{"40 raw chars but collapsed whitespace under 40", "refute", "a" + strings.Repeat(" ", 50) + "b", new(RefuteReasonRiskAccepted)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := EncodeRefuteReason(tc.kind, tc.evidence, tc.reason)
			assert.ErrorIs(t, err, ErrRequestRejected)
		})
	}
}

func TestDecodeCommentBodyEdgeCases(t *testing.T) {
	t.Parallel()

	validEvidence := strings.Repeat("界", 40)

	t.Run("unmarked refute", func(t *testing.T) {
		got := DecodeCommentBody("refute", validEvidence)
		assert.Equal(t, DecodedCommentBody{
			Reason:        RefuteReasonUnspecified,
			ReasonState:   ReasonStateAbsent,
			Evidence:      validEvidence,
			EvidenceValid: true,
		}, got)
	})

	t.Run("marker on non-refute is invalid", func(t *testing.T) {
		got := DecodeCommentBody("confirm", "<!-- roborev-refute:v1 reason=spurious -->\n"+validEvidence)
		assert.Equal(t, ReasonStateInvalid, got.ReasonState)
		assert.Empty(t, got.Evidence)
		assert.False(t, got.EvidenceValid)
	})

	t.Run("unknown version or reason or stacked marker is invalid", func(t *testing.T) {
		for _, body := range []string{
			"<!-- roborev-refute:v2 reason=spurious -->\n" + validEvidence,
			"<!-- roborev-refute:v1 reason=bogus -->\n" + validEvidence,
			"<!-- roborev-refute:v1 reason=spurious -->",
			"<!-- roborev-refute:v1 reason=spurious -->\n<!-- roborev-refute:v1 reason=spurious -->\n" + validEvidence,
			"<!-- roborev-refute:v1 reason=spurious --> extra\n" + validEvidence,
		} {
			got := DecodeCommentBody("refute", body)
			assert.Equal(t, ReasonStateInvalid, got.ReasonState, body)
			assert.Equal(t, RefuteReasonUnspecified, got.Reason, body)
			assert.Empty(t, got.Evidence, body)
			assert.False(t, got.EvidenceValid, body)
		}
	})

	t.Run("marker bytes do not satisfy evidence minimum on decode", func(t *testing.T) {
		got := DecodeCommentBody("refute", "<!-- roborev-refute:v1 reason=spurious -->\n"+strings.Repeat("界", 39))
		assert.Equal(t, RefuteReasonSpurious, got.Reason)
		assert.Equal(t, ReasonStateExplicit, got.ReasonState)
		assert.False(t, got.EvidenceValid)
	})

	t.Run("supersede needs only nonblank evidence", func(t *testing.T) {
		assert.True(t, DecodeCommentBody("supersede", "replaced").EvidenceValid)
		assert.False(t, DecodeCommentBody("supersede", "   \n").EvidenceValid)
	})
}
