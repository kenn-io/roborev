package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestResolveCIAgentsAndReviewTypesFromFlag(t *testing.T) {
	for _, tc := range []struct {
		flag                string
		agents, reviewTypes []string
	}{
		{"codex,gemini", []string{"codex", "gemini"}, []string{"codex", "gemini"}},
		{"", []string{""}, []string{"security"}},
		{",", []string{}, []string{}},
		{" , ", []string{}, []string{}},
	} {
		t.Run(tc.flag, func(t *testing.T) {
			assert.Equal(t, tc.agents, ResolveCIAgents(tc.flag, nil, nil), "agents")
			assert.Equal(t, tc.reviewTypes, ResolveCIReviewTypes(tc.flag, nil, nil), "review types")
		})
	}
}

func TestResolveCIUpsertComments(t *testing.T) {
	for _, tc := range []struct {
		name   string
		repo   *RepoConfig
		global *Config
		want   bool
	}{
		{"nil/nil defaults to false", nil, nil, false},
		{"global true", nil, &Config{CI: CIConfig{UpsertComments: true}}, true},
		{"global false", nil, &Config{CI: CIConfig{UpsertComments: false}}, false},
		{"repo true overrides global false", &RepoConfig{CI: RepoCIConfig{UpsertComments: new(true)}}, &Config{CI: CIConfig{UpsertComments: false}}, true},
		{"repo false overrides global true", &RepoConfig{CI: RepoCIConfig{UpsertComments: new(false)}}, &Config{CI: CIConfig{UpsertComments: true}}, false},
		{"repo nil falls through to global", &RepoConfig{CI: RepoCIConfig{UpsertComments: nil}}, &Config{CI: CIConfig{UpsertComments: true}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ResolveCIUpsertComments(tc.repo, tc.global))
		})
	}
}

func TestResolveCIReasoningAndMinSeverity(t *testing.T) {
	for _, tc := range []struct {
		name    string
		resolve func(string, *RepoConfig, *Config) (string, error)
		flag    string
		repo    *RepoConfig
		global  *Config
		want    string
	}{
		{"reasoning explicit flag wins", ResolveCIReasoning, "high", nil, nil, "high"},
		{"reasoning legacy explicit flag is unchanged", ResolveCIReasoning, "thorough", nil, nil, "thorough"},
		{"reasoning repo override wins", ResolveCIReasoning, "", &RepoConfig{CI: RepoCIConfig{Reasoning: "medium"}}, &Config{}, "medium"},
		{"reasoning invalid repo config falls back to default", ResolveCIReasoning, "", &RepoConfig{CI: RepoCIConfig{Reasoning: "nope"}}, nil, "thorough"},
		{"severity explicit flag wins", ResolveCIMinSeverity, "HIGH", nil, nil, "high"},
		{"severity repo override beats global", ResolveCIMinSeverity, "", &RepoConfig{CI: RepoCIConfig{MinSeverity: "medium"}}, &Config{CI: CIConfig{MinSeverity: "high"}}, "medium"},
		{"severity invalid repo config falls through to valid global", ResolveCIMinSeverity, "", &RepoConfig{CI: RepoCIConfig{MinSeverity: "bogus"}}, &Config{CI: CIConfig{MinSeverity: "critical"}}, "critical"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.resolve(tc.flag, tc.repo, tc.global)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestResolveCISynthesisAgent(t *testing.T) {
	global := &Config{CI: CIConfig{SynthesisAgent: "gemini"}}
	assert.Equal(t, "gemini", ResolveCISynthesisAgent("", &RepoConfig{}, global))
	assert.Equal(t, "codex", ResolveCISynthesisAgent("codex", nil, global))
}

func TestResolveCIWorkflowAgents(t *testing.T) {
	for _, tc := range []struct {
		name      string
		agentFlag string
		repoCfg   *RepoConfig
		globalCfg *Config
		want      []string
	}{
		{
			name:      "flag overrides all",
			agentFlag: "codex,gemini",
			repoCfg:   &RepoConfig{Agent: "claude-code", CI: RepoCIConfig{Agents: []string{"cursor"}}},
			globalCfg: &Config{DefaultAgent: "droid", CI: CIConfig{Agents: []string{"kiro"}}},
			want:      []string{"codex", "gemini"},
		},
		{
			name:      "flag without agent names uses repo config",
			agentFlag: ",",
			repoCfg:   &RepoConfig{Agent: "gemini"},
			want:      []string{"gemini"},
		},
		{
			name:    "repo ci agents override repo agent",
			repoCfg: &RepoConfig{Agent: "claude-code", CI: RepoCIConfig{Agents: []string{"gemini"}}},
			want:    []string{"gemini"},
		},
		{
			name:      "repo agent overrides global ci agents",
			repoCfg:   &RepoConfig{Agent: "claude-code"},
			globalCfg: &Config{CI: CIConfig{Agents: []string{"gemini"}}},
			want:      []string{"claude-code"},
		},
		{
			name:      "global ci agents override global default agent",
			globalCfg: &Config{DefaultAgent: "claude-code", CI: CIConfig{Agents: []string{"gemini"}}},
			want:      []string{"gemini"},
		},
		{
			name:      "global default agent beats built-in default",
			globalCfg: &Config{DefaultAgent: "claude-code"},
			want:      []string{"claude-code"},
		},
		{name: "falls back to built-in default", want: []string{"codex"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, ResolveCIWorkflowAgents(tc.agentFlag, tc.repoCfg, tc.globalCfg))
		})
	}
}
