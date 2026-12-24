package kata

import (
	"fmt"
	"strings"
	"unicode/utf8"
)

const (
	// MinEvidenceRunes matches Kata v0.26.0's typed confirm/refute evidence floor
	// (internal/db/comment_reply_write.go:49), measured on whitespace-normalized text.
	MinEvidenceRunes = 40

	refuteMarkerOpening = "<!-- roborev-refute:"

	RefuteReasonFalsePositive = "false-positive"
	RefuteReasonSpurious      = "spurious"
	RefuteReasonRiskAccepted  = "risk-accepted"
	RefuteReasonUnspecified   = "unspecified"

	ReasonStateExplicit = "explicit"
	ReasonStateAbsent   = "absent"
	ReasonStateInvalid  = "invalid"
)

// DecodedCommentBody is the decoded refute-reason and evidence view of a Kata
// comment body. Callers retain the raw Body bytes separately.
type DecodedCommentBody struct {
	Reason        string
	ReasonState   string
	Evidence      string
	EvidenceValid bool
}

// ValidRefuteReason reports whether reason is one of the structured refute
// classifications.
func ValidRefuteReason(reason string) bool {
	switch reason {
	case RefuteReasonFalsePositive, RefuteReasonSpurious, RefuteReasonRiskAccepted:
		return true
	default:
		return false
	}
}

// EvidenceRunes returns the Unicode character count after collapsing runs of
// whitespace to single spaces and trimming leading/trailing whitespace, matching
// Kata's confirm/refute evidence rule.
func EvidenceRunes(body string) int {
	return utf8.RuneCountInString(strings.Join(strings.Fields(body), " "))
}

// EncodeRefuteReason validates a typed reply's optional refute reason and
// encodes the v1 marker ahead of the original evidence bytes.
//
// When reason is nil, the evidence bytes are returned unchanged (after rejecting
// the reserved marker prefix) so non-reason replies preserve existing behavior.
// When reason is non-nil, the evidence itself is checked against MinEvidenceRunes
// before prepending the marker so marker bytes cannot satisfy Kata's evidence floor.
func EncodeRefuteReason(kind, evidence string, reason *string) (string, error) {
	if strings.HasPrefix(evidence, refuteMarkerOpening) {
		return "", fmt.Errorf("%w: response evidence must not start with a reserved refute marker", ErrRequestRejected)
	}
	if reason == nil {
		return evidence, nil
	}
	if kind != "refute" || !ValidRefuteReason(*reason) {
		return "", fmt.Errorf("%w: --reason requires --refute and one of %s, %s, or %s",
			ErrRequestRejected, RefuteReasonFalsePositive, RefuteReasonSpurious, RefuteReasonRiskAccepted)
	}
	if EvidenceRunes(evidence) < MinEvidenceRunes {
		return "", fmt.Errorf("%w: refute evidence must be at least %d Unicode characters after normalizing whitespace",
			ErrRequestRejected, MinEvidenceRunes)
	}
	return refuteMarkerOpening + "v1 reason=" + *reason + " -->\n" + evidence, nil
}

// DecodeCommentBody extracts an optional byte-zero v1 refute reason marker from
// a Kata comment body and validates the remaining evidence without marker bytes.
// Invalid markers expose no decoded evidence and mark ReasonState as "invalid".
func DecodeCommentBody(kind, body string) DecodedCommentBody {
	view := DecodedCommentBody{
		Reason:      RefuteReasonUnspecified,
		ReasonState: ReasonStateAbsent,
		Evidence:    body,
	}
	if strings.HasPrefix(body, refuteMarkerOpening) {
		header, evidence, hasNewline := strings.Cut(body, "\n")
		reason := strings.TrimPrefix(header, refuteMarkerOpening+"v1 reason=")
		reason = strings.TrimSuffix(reason, " -->")
		if kind != "refute" || !hasNewline || !ValidRefuteReason(reason) ||
			header != refuteMarkerOpening+"v1 reason="+reason+" -->" ||
			strings.HasPrefix(evidence, refuteMarkerOpening) {
			return DecodedCommentBody{
				Reason:      RefuteReasonUnspecified,
				ReasonState: ReasonStateInvalid,
			}
		}
		view.Reason = reason
		view.ReasonState = ReasonStateExplicit
		view.Evidence = evidence
	}
	switch kind {
	case "confirm", "refute":
		view.EvidenceValid = EvidenceRunes(view.Evidence) >= MinEvidenceRunes
	case "", "reply", "supersede":
		view.EvidenceValid = strings.TrimSpace(view.Evidence) != ""
	}
	return view
}
