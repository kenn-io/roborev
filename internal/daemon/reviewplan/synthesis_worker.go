package reviewplan

import (
	"encoding/json/v2"
	"fmt"
	"strings"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

// SynthesisJobConfig is the snapshot a panel synthesis job stores in its
// panel_member_config_json column. CI synthesis jobs also freeze their ACP
// execution config there, which ciACPRepoConfig reads.
type SynthesisJobConfig struct {
	Fallbacks []config.FallbackTarget `json:"fallbacks,omitempty"`
	Progress  *FallbackProgress       `json:"fallback_progress,omitzero"`
	CiACPExecutionConfig
	Instructions  string                  `json:"instructions,omitempty"`
	Check         *CiCheckConfig          `json:"check,omitzero"`
	HoldSynthesis bool                    `json:"hold_synthesis,omitzero"`
	Supplied      *SuppliedReviewSnapshot `json:"supplied,omitzero"`
}

// encode returns "" when nothing is set, so a synthesis job without
// instructions, a checker, a hold, supplied settings, or an ACP snapshot stores no config.
func (c SynthesisJobConfig) Encode() (string, error) {
	if len(c.Fallbacks) == 0 && c.Progress == nil && c.Instructions == "" && len(c.ACP) == 0 && c.Check == nil && !c.HoldSynthesis && c.Supplied == nil {
		return "", nil
	}
	raw, err := json.Marshal(c, json.Deterministic(true))
	if err != nil {
		return "", err
	}
	return string(raw), nil
}

func SynthesisConfig(job *storage.ReviewJob) (SynthesisJobConfig, error) {
	if !job.IsSynthesisJob() || job.PanelMemberConfigJSON == "" {
		return SynthesisJobConfig{}, nil
	}
	var c SynthesisJobConfig
	if err := json.Unmarshal([]byte(job.PanelMemberConfigJSON), &c); err != nil {
		return SynthesisJobConfig{}, fmt.Errorf("decode synthesis config: %w", err)
	}
	return c, nil
}

// HeadOf returns the head side of a git ref range: the part after the last
// ".." when present, else the ref unchanged. A panel synthesis job's GitRef is
// the frozen mergeBase..headSHA range; formatters short-SHA their argument, so
// callers that render a single SHA must pass the head side, not the whole range.
func HeadOf(gitRef string) string {
	if _, after, ok := strings.CutLast(gitRef, ".."); ok {
		return after
	}
	return gitRef
}
