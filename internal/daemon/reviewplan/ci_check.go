package reviewplan

type CiCheckConfig struct {
	Label       *CiLabelConfig `json:"label,omitzero"`
	Rewrite     bool           `json:"rewrite,omitzero"`
	PullRequest string         `json:"pull_request,omitempty"`
	Model       string         `json:"model,omitempty"`
	Reasoning   string         `json:"reasoning,omitempty"`
}
