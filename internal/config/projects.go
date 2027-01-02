package config

import (
	"context"
	"net/url"
	"strings"

	"go.kenn.io/roborev/internal/git"
)

// ProjectConfig supplies machine-local defaults shared by checkouts of a remote.
type ProjectConfig struct {
	ReviewModel            string `toml:"review_model"`
	DisplayName            string `toml:"display_name"`
	OverridePanelModels    bool   `toml:"override_panel_models"`
	SynthesisModel         string `toml:"synthesis_model"`
	ReviewReasoning        string `toml:"review_reasoning"`
	OverridePanelReasoning bool   `toml:"override_panel_reasoning"`
	SynthesisReasoning     string `toml:"synthesis_reasoning"`
}

// PanelModelOverride returns the explicit project policy for primary panel
// members, regardless of their review type or individual model setting.
func (c *Config) PanelModelOverride() string {
	if c == nil || !c.project.OverridePanelModels {
		return ""
	}
	return strings.TrimSpace(c.project.ReviewModel)
}

// PanelReasoningOverride returns the project policy for primary panel members.
func (c *Config) PanelReasoningOverride() string {
	if c == nil || !c.project.OverridePanelReasoning {
		return ""
	}
	return strings.TrimSpace(c.project.ReviewReasoning)
}

// ProjectSynthesisReasoning returns an independent project synthesis override.
// An empty result preserves the caller's existing synthesis default.
func (c *Config) ProjectSynthesisReasoning() string {
	if c == nil {
		return ""
	}
	return strings.TrimSpace(c.project.SynthesisReasoning)
}

// ForRepo returns global configuration scoped to the repository's remote.
// It does not read tracked configuration or mutate the shared global config.
// Callers resolving from already-loaded configs should scope their global
// config here before passing it to the FromConfig helpers.
func (c *Config) ForRepo(repoPath string) *Config {
	return c.ForRepoCtx(context.Background(), repoPath)
}

// ForRepoCtx scopes configuration to the repository using ctx for the remote lookup.
func (c *Config) ForRepoCtx(ctx context.Context, repoPath string) *Config {
	if c == nil || len(c.Projects) == 0 || repoPath == "" {
		return c
	}
	scoped := *c
	scoped.project = c.Projects[projectRemoteIdentity(git.GetRemoteURLCtx(ctx, repoPath, ""))]
	return &scoped
}

// projectRemoteIdentity treats SSH and HTTPS transports as the same project.
// Keep the repository path case-sensitive; only DNS hostnames ignore case.
func projectRemoteIdentity(remote string) string {
	remote = strings.TrimSpace(remote)
	var host, repo string
	if strings.Contains(remote, "://") {
		u, err := url.Parse(remote)
		if err != nil || u.Host == "" {
			return ""
		}
		host, repo = u.Host, u.Path
		if port := u.Port(); port != "" && isDefaultRemotePort(u.Scheme, port) {
			host = strings.TrimSuffix(host, ":"+port)
		}
	} else {
		var ok bool
		host, repo, ok = scpHostPath(remote)
		if !ok {
			return ""
		}
	}
	repo = strings.TrimSuffix(strings.Trim(repo, "/"), ".git")
	if host == "" || repo == "" {
		return ""
	}
	return strings.ToLower(host) + "/" + repo
}

func isDefaultRemotePort(scheme, port string) bool {
	switch strings.ToLower(scheme) {
	case "ssh":
		return port == "22"
	case "https":
		return port == "443"
	case "http":
		return port == "80"
	default:
		return false
	}
}
