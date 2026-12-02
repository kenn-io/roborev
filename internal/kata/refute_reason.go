package kata

import (
	"fmt"
	"strings"
)

const refuteMarkerOpening = "<!-- roborev-refute:"

const MinEvidenceRunes = 40

func validRefuteReason(reason string) bool {
	switch reason {
	case "false-positive", "spurious", "risk-accepted":
		return true
	default:
		return false
	}
}

// EncodeRefuteReason validates a typed refutation and stores its reason next
// to the evidence. A nil reason preserves the legacy body byte-for-byte.
func EncodeRefuteReason(kind, evidence string, reason *string) (string, error) {
	if strings.HasPrefix(evidence, refuteMarkerOpening) {
		return "", fmt.Errorf("%w: response evidence starts with a reserved refute marker", ErrRequestRejected)
	}
	if reason != nil && (kind != "refute" || !validRefuteReason(*reason)) {
		return "", fmt.Errorf("%w: reason requires refute and false-positive, spurious or risk-accepted", ErrRequestRejected)
	}
	encoded := evidence
	if reason != nil {
		encoded = refuteMarkerOpening + "v1 reason=" + *reason + " -->\n" + evidence
	}
	return encoded, nil
}
