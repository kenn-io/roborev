package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var defaultExpSubject = ExperimentSubject{
	Repository: "github.com/example/project",
	Branch:     "feature",
}

func testExpDef(enabled bool, ratio float64, cfg map[string]any, workflows ...ExperimentWorkflow) ExperimentDefinition {
	if len(workflows) == 0 {
		workflows = []ExperimentWorkflow{ExperimentWorkflowReview}
	}
	return ExperimentDefinition{
		Enabled:   new(enabled),
		Ratio:     new(ratio),
		Workflows: workflows,
		Config:    cfg,
	}
}

func TestSelectReviewExperimentSubjectAndRatio(t *testing.T) {
	t.Run("stable for branch and distinct across branches", func(t *testing.T) {
		input := ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  ExperimentSubject{Repository: "github.com/example/project", Branch: "feature-a"},
			Global: &Config{Experiments: map[string]ExperimentDefinition{
				"session-v1": testExpDef(true, 0.5, map[string]any{"reuse_review_session": true}),
			}},
		}
		first, err := SelectReviewExperiment(input)
		require.NoError(t, err)
		second, err := SelectReviewExperiment(input)
		require.NoError(t, err)
		require.NotNil(t, first.Assignment)
		assert.Equal(t, first.Assignment, second.Assignment)

		input.Subject.Branch = "feature-b"
		third, err := SelectReviewExperiment(input)
		require.NoError(t, err)
		require.NotNil(t, third.Assignment)
		assert.NotEqual(t, first.Assignment.SubjectHash, third.Assignment.SubjectHash)
	})

	t.Run("uses same subject hash for review and CI", func(t *testing.T) {
		input := ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{Experiments: map[string]ExperimentDefinition{
				"ci-v1": testExpDef(true, 1.0, map[string]any{"reuse_review_session": true},
					ExperimentWorkflowReview, ExperimentWorkflowCI),
			}},
		}
		first, err := SelectReviewExperiment(input)
		require.NoError(t, err)
		require.NotNil(t, first.Assignment)

		input.Workflow = ExperimentWorkflowCI
		second, err := SelectReviewExperiment(input)
		require.NoError(t, err)
		require.NotNil(t, second.Assignment)
		assert.Equal(t, first.Assignment.SubjectHash, second.Assignment.SubjectHash)
	})

	t.Run("requires branch subject", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  ExperimentSubject{Repository: "github.com/example/project"},
			Global: &Config{Experiments: map[string]ExperimentDefinition{
				"session-v1": testExpDef(true, 1.0, map[string]any{"reuse_review_session": true}),
			}},
		})
		require.NoError(t, err)
		assert.Nil(t, selection.Assignment)
	})

	for _, tc := range []struct {
		name  string
		ratio float64
		arm   ExperimentArm
	}{
		{"all default", 0, ExperimentArmDefault},
		{"all experimental", 1, ExperimentArmExperimental},
	} {
		t.Run("ratio boundary/"+tc.name, func(t *testing.T) {
			selection, err := SelectReviewExperiment(ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview,
				Subject:  defaultExpSubject,
				Global: &Config{Experiments: map[string]ExperimentDefinition{
					"boundary-v1": testExpDef(true, tc.ratio, map[string]any{"reuse_review_session": true}),
				}},
			})
			require.NoError(t, err)
			require.NotNil(t, selection.Assignment)
			assert.Equal(t, tc.arm, selection.Assignment.Arm)
		})
	}
}

func TestLoadRepoConfigExperimentAndRawZeros(t *testing.T) {
	t.Run("experiment definition", func(t *testing.T) {
		dir := t.TempDir()
		writeRepoConfigStr(t, dir, `
[experiments.session-v1]
enabled = true
ratio = 1.0
workflows = ["review"]

[experiments.session-v1.config]
reuse_review_session = true
`)
		cfg, err := LoadRepoConfig(dir)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		def := cfg.Experiments["session-v1"]
		require.NotNil(t, def.Enabled)
		require.NotNil(t, def.Ratio)
		assert.True(t, *def.Enabled)
		assert.InDelta(t, 1.0, *def.Ratio, 0)
		assert.Equal(t, []ExperimentWorkflow{ExperimentWorkflowReview}, def.Workflows)
		assert.Equal(t, true, def.Config["reuse_review_session"])
	})

	t.Run("with raw preserves explicit zero values", func(t *testing.T) {
		dir := t.TempDir()
		writeRepoConfigStr(t, dir, "reuse_review_session = false\nreuse_review_session_lookback = 0\n")
		cfg, raw, err := LoadRepoConfigWithRaw(dir)
		require.NoError(t, err)
		require.NotNil(t, cfg)
		require.NotNil(t, cfg.ReuseReviewSession)
		assert.False(t, *cfg.ReuseReviewSession)
		assert.Equal(t, 0, cfg.ReuseReviewSessionLookback)
		assert.True(t, IsKeyInTOMLFile(raw, "reuse_review_session"))
		assert.True(t, IsKeyInTOMLFile(raw, "reuse_review_session_lookback"))
	})
}

func TestSelectReviewExperimentLayerPreservation(t *testing.T) {
	t.Run("default arm preserves config layers", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{
				ReviewAgent: "codex",
				Experiments: map[string]ExperimentDefinition{
					"baseline-v1": testExpDef(true, 0.0, map[string]any{"reuse_review_session": true}),
				},
			},
			Repo:    &RepoConfig{Agent: "claude-code"},
			RawRepo: map[string]any{"agent": "claude-code"},
		})
		require.NoError(t, err)
		require.NotNil(t, selection.RepoConfig)
		assert.Equal(t, "claude-code", selection.RepoConfig.Agent)
		assert.Empty(t, selection.RepoConfig.ReviewAgent)
	})

	t.Run("treatment preserves unrelated config layers", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{
				ReviewAgent: "codex",
				Experiments: map[string]ExperimentDefinition{
					"session-v1": testExpDef(true, 1.0, map[string]any{"reuse_review_session": true}),
				},
			},
			Repo:    &RepoConfig{Agent: "claude-code"},
			RawRepo: map[string]any{"agent": "claude-code"},
		})
		require.NoError(t, err)
		require.NotNil(t, selection.RepoConfig)
		assert.Equal(t, "claude-code", selection.RepoConfig.Agent)
		assert.Empty(t, selection.RepoConfig.ReviewAgent)
		require.NotNil(t, selection.RepoConfig.ReuseReviewSession)
		assert.True(t, *selection.RepoConfig.ReuseReviewSession)
	})

	t.Run("overlay wins base agent and model fields", func(t *testing.T) {
		global := &Config{
			DefaultAgent: "claude-code", DefaultModel: "global-model",
			ReviewAgent: "claude-code", ReviewModel: "global-review-model",
			Experiments: map[string]ExperimentDefinition{
				"execution-v1": testExpDef(true, 1.0, map[string]any{"agent": "gemini", "model": ""}),
			},
		}
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global:   global,
			Repo: &RepoConfig{
				Agent: "claude-code", Model: "repo-model",
				ReviewAgent: "claude-code", ReviewModel: "repo-review-model",
			},
			RawRepo: map[string]any{
				"agent": "claude-code", "model": "repo-model",
				"review_agent": "claude-code", "review_model": "repo-review-model",
			},
		})
		require.NoError(t, err)
		require.NotNil(t, selection.RepoConfig)
		assert.Equal(t, "gemini", ResolveAgentForWorkflowFromConfig("", selection.RepoConfig, global, "review", "thorough"))
		assert.Empty(t, ResolveModelForWorkflowFromConfig("", selection.RepoConfig, global, "review", "thorough"))
		assert.True(t, HasWorkflowAgentOverrideFromConfig(selection.RepoConfig, global, "review", "thorough"))
	})

	t.Run("explicit empty values clear base settings", func(t *testing.T) {
		global := &Config{
			ReviewReasoning:   "high",
			ReviewMinSeverity: "high",
			Review:            ReviewConfig{DefaultPanel: "global-panel"},
			CI: CIConfig{
				Panel: "global-panel", MinSeverity: "high",
				Agents: []string{"codex"}, ReviewTypes: []string{"design"},
			},
			Experiments: map[string]ExperimentDefinition{
				"clear-v1": testExpDef(true, 1.0, map[string]any{
					"review_reasoning":    "",
					"review_min_severity": "",
					"review":              map[string]any{"default_panel": ""},
					"ci":                  map[string]any{"panel": "", "min_severity": "", "agents": []any{}, "review_types": []any{}},
				}, ExperimentWorkflowReview, ExperimentWorkflowCI),
			},
		}
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowCI, Subject: defaultExpSubject,
			Global: global, Repo: &RepoConfig{}, RawRepo: map[string]any{},
		})
		require.NoError(t, err)

		reasoning, err := ResolveReviewReasoningFromConfig("", selection.RepoConfig, global)
		require.NoError(t, err)
		assert.Equal(t, "thorough", reasoning)
		severity, err := ResolveReviewMinSeverityFromConfig("", selection.RepoConfig, global)
		require.NoError(t, err)
		assert.Empty(t, severity)
		assert.Empty(t, MergeReviewConfigFromConfig(selection.RepoConfig, global).DefaultPanel)
		assert.Empty(t, ResolveCIPanelName(selection.RepoConfig, global))
		ciSeverity, err := ResolveCIMinSeverity("", selection.RepoConfig, global)
		require.NoError(t, err)
		assert.Empty(t, ciSeverity)
		assert.Equal(t, []string{""}, ResolveCIAgents("", selection.RepoConfig, global))
		assert.Equal(t, []string{ReviewTypeSecurity}, ResolveCIReviewTypes("", selection.RepoConfig, global))
	})

	t.Run("default arm preserves repo CI reviews replacement", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowCI,
			Subject:  defaultExpSubject,
			Global: &Config{
				CI: CIConfig{Reviews: map[string][]string{"codex": {"security"}}},
				Experiments: map[string]ExperimentDefinition{
					"baseline-v1": testExpDef(true, 0.0, map[string]any{"ci": map[string]any{"reasoning": "high"}}, ExperimentWorkflowCI),
				},
			},
			Repo:    &RepoConfig{CI: RepoCIConfig{Reviews: map[string][]string{}}},
			RawRepo: map[string]any{"ci": map[string]any{"reviews": map[string]any{}}},
		})
		require.NoError(t, err)
		require.NotNil(t, selection.RepoConfig)
		assert.NotNil(t, selection.RepoConfig.CI.Reviews)
		assert.Empty(t, selection.RepoConfig.CI.Reviews)
	})

	t.Run("merges overlay recursively", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{Experiments: map[string]ExperimentDefinition{
				"panel-v1": testExpDef(true, 1.0, map[string]any{
					"ci":     map[string]any{"agents": []any{"codex", "test"}},
					"review": map[string]any{"default_panel": "experiment"},
				}),
			}},
			Repo: &RepoConfig{},
			RawRepo: map[string]any{
				"review_guidelines": "base guidance",
				"ci":                map[string]any{"agents": []any{"claude"}},
				"review": map[string]any{
					"hook_review_panel": "hooks",
					"subagents":         map[string]any{"critic": map[string]any{"agent": "test"}},
					"panels": map[string]any{
						"experiment": map[string]any{"members": []any{"critic"}},
						"hooks":      map[string]any{"members": []any{"critic"}},
					},
				},
			},
		})
		require.NoError(t, err)
		require.NotNil(t, selection.RepoConfig)
		require.NotNil(t, selection.RawRepoConfig)
		assert.Equal(t, "base guidance", selection.RepoConfig.ReviewGuidelines)
		assert.Equal(t, []string{"codex", "test"}, selection.RepoConfig.CI.Agents)
		assert.Equal(t, "experiment", selection.RepoConfig.Review.DefaultPanel)
		assert.Equal(t, "hooks", selection.RepoConfig.Review.HookPanel)
	})

	t.Run("merges over global nested config", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{
				Review: ReviewConfig{Subagents: map[string]SubagentSpec{
					"bugs": {Agent: "codex", Model: "base-model", Reasoning: "high"},
				}},
				Experiments: map[string]ExperimentDefinition{
					"model-v1": testExpDef(true, 1.0, map[string]any{"review": map[string]any{
						"subagents": map[string]any{"bugs": map[string]any{"model": "experiment-model"}},
					}}),
				},
			},
		})
		require.NoError(t, err)
		bugs := selection.RepoConfig.Review.Subagents["bugs"]
		assert.Equal(t, SubagentSpec{Agent: "codex", Model: "experiment-model", Reasoning: "high"}, bugs)
	})

	t.Run("preserves repo replacement before overlay", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{
				Review: ReviewConfig{Subagents: map[string]SubagentSpec{
					"bugs": {Agent: "codex", Model: "global-model", Reasoning: "high"},
				}},
				Experiments: map[string]ExperimentDefinition{
					"provider-v1": testExpDef(true, 1.0, map[string]any{"review": map[string]any{
						"subagents": map[string]any{"bugs": map[string]any{"provider": "openai"}},
					}}),
				},
			},
			Repo: &RepoConfig{Review: ReviewConfig{Subagents: map[string]SubagentSpec{"bugs": {Model: "repo-model"}}}},
			RawRepo: map[string]any{"review": map[string]any{
				"subagents": map[string]any{"bugs": map[string]any{"model": "repo-model"}},
			}},
		})
		require.NoError(t, err)
		assert.Equal(t, SubagentSpec{Model: "repo-model", Provider: "openai"}, selection.RepoConfig.Review.Subagents["bugs"])
	})

	t.Run("default arm preserves repo replacement", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{
				Review: ReviewConfig{Subagents: map[string]SubagentSpec{
					"bugs": {Agent: "codex", Model: "global-model", Reasoning: "high"},
				}},
				Experiments: map[string]ExperimentDefinition{
					"baseline-v1": testExpDef(true, 0.0, map[string]any{"reuse_review_session": true}),
				},
			},
			Repo: &RepoConfig{Review: ReviewConfig{Subagents: map[string]SubagentSpec{"bugs": {Model: "repo-model"}}}},
			RawRepo: map[string]any{"review": map[string]any{
				"subagents": map[string]any{"bugs": map[string]any{"model": "repo-model"}},
			}},
		})
		require.NoError(t, err)
		require.NotNil(t, selection.Assignment)
		assert.Equal(t, ExperimentArmDefault, selection.Assignment.Arm)
		assert.Equal(t, SubagentSpec{Model: "repo-model"}, selection.RepoConfig.Review.Subagents["bugs"])
	})

	t.Run("preserves explicit zero presence", func(t *testing.T) {
		selection, err := SelectReviewExperiment(ExperimentSelectionInput{
			Workflow: ExperimentWorkflowReview,
			Subject:  defaultExpSubject,
			Global: &Config{
				ReuseReviewSessionLookback: 5,
				Experiments: map[string]ExperimentDefinition{
					"lookback-v1": testExpDef(true, 1.0, map[string]any{"reuse_review_session_lookback": int64(0)}),
				},
			},
		})
		require.NoError(t, err)
		assert.Equal(t, 0, selection.RepoConfig.ReuseReviewSessionLookback)
		assert.True(t, IsKeyInTOMLFile(selection.RawRepoConfig, "reuse_review_session_lookback"))
	})
}

func TestSelectReviewExperimentErrors(t *testing.T) {
	baseReview := ReviewConfig{
		Subagents: map[string]SubagentSpec{"bugs": {Agent: "codex"}},
		Panels:    map[string]PanelSpec{"team": {Members: []string{"bugs"}}},
	}

	tests := []struct {
		name    string
		input   ExperimentSelectionInput
		wantErr string
	}{
		{
			name: "non-table subagent entry",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{
					Review:      baseReview,
					Experiments: map[string]ExperimentDefinition{"invalid-v1": testExpDef(true, 1.0, map[string]any{"review": map[string]any{"subagents": map[string]any{"bugs": "not-a-table"}}})},
				},
			},
			wantErr: "review.subagents.bugs must be a table",
		},
		{
			name: "non-table panel entry",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{
					Review:      baseReview,
					Experiments: map[string]ExperimentDefinition{"invalid-v1": testExpDef(true, 1.0, map[string]any{"review": map[string]any{"panels": map[string]any{"team": "not-a-table"}}})},
				},
			},
			wantErr: "review.panels.team must be a table",
		},
		{
			name: "missing raw repository config for overlay",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{Experiments: map[string]ExperimentDefinition{"session-v1": testExpDef(true, 1.0, map[string]any{"reuse_review_session": true})}},
				Repo:   &RepoConfig{ReviewGuidelines: "repository guidance"},
			},
			wantErr: "missing its paired raw representation",
		},
		{
			name: "unknown nested key",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{Experiments: map[string]ExperimentDefinition{"typo-v1": testExpDef(true, 1.0, map[string]any{"review": map[string]any{"default_pnael": "typo"}})}},
			},
			wantErr: "strict mode",
		},
		{
			name: "unknown nested key validated for default arm",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{Experiments: map[string]ExperimentDefinition{"invalid-control-v1": testExpDef(true, 0.0, map[string]any{"review": map[string]any{"default_pnael": "typo"}})}},
			},
			wantErr: "strict mode",
		},
		{
			name: "invalid severity for default arm",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{Experiments: map[string]ExperimentDefinition{"invalid-severity-v1": testExpDef(true, 0.0, map[string]any{"review_min_severity": "urgent"})}},
			},
			wantErr: "review_min_severity",
		},
		{
			name: "invalid reasoning for default arm",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{Experiments: map[string]ExperimentDefinition{"invalid-reasoning-v1": testExpDef(true, 0.0, map[string]any{"review_reasoning": "urgent"})}},
			},
			wantErr: "review_reasoning",
		},
		{
			name: "repo definition mutation rejected",
			input: ExperimentSelectionInput{
				Workflow: ExperimentWorkflowReview, Subject: defaultExpSubject,
				Global: &Config{Experiments: map[string]ExperimentDefinition{"session-v1": testExpDef(true, 0.5, map[string]any{"reuse_review_session": true})}},
				Repo:   &RepoConfig{Experiments: map[string]ExperimentDefinition{"session-v1": {Enabled: new(false), Ratio: new(0.75)}}},
			},
			wantErr: "may override only enabled",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := SelectReviewExperiment(tt.input)
			require.ErrorContains(t, err, tt.wantErr)
		})
	}
}

func TestValidateExperimentConfigs(t *testing.T) {
	t.Run("rejects unsafe setting and overlapping workflow", func(t *testing.T) {
		err := validateExperimentEntries(map[string]ExperimentDefinition{
			"unsupported-v1": testExpDef(true, 0.5, map[string]any{"review_guidelines": "not frozen at enqueue"}),
		}, true)
		require.ErrorContains(t, err, "not a review-time configuration setting")

		err = validateExperimentEntries(map[string]ExperimentDefinition{
			"one-v1": testExpDef(true, 0.5, map[string]any{"reuse_review_session": true}),
			"two-v1": testExpDef(true, 0.5, map[string]any{"review_reasoning": "high"}),
		}, true)
		require.ErrorContains(t, err, "both apply to workflow")
	})

	t.Run("materializes disabled definitions", func(t *testing.T) {
		err := ValidateExperimentConfigs(&Config{
			Experiments: map[string]ExperimentDefinition{
				"invalid-severity-v1": testExpDef(false, 0.5, map[string]any{"review_min_severity": "urgent"}),
			},
		}, nil, nil, nil)
		require.ErrorContains(t, err, "review_min_severity")
		assert.True(t, IsExperimentConfigError(err))
	})

	t.Run("leaves repo reasoning agent typos to repo checks", func(t *testing.T) {
		err := ValidateExperimentConfigs(&Config{
			Experiments: map[string]ExperimentDefinition{
				"clean-v1": testExpDef(false, 0.5, map[string]any{"review_reasoning": "high"}),
			},
		}, &RepoConfig{FixAgentFast: "codx"}, map[string]any{"fix_agent_fast": "codx"}, nil)
		require.NoError(t, err)
	})

	t.Run("ignores unknown repo settings", func(t *testing.T) {
		raw := map[string]any{"refine_agent": "codex"}
		global := &Config{Experiments: map[string]ExperimentDefinition{
			"clean-v1": testExpDef(true, 0.5, map[string]any{"review_reasoning": "high"}),
		}}
		require.NoError(t, ValidateExperimentConfigs(global, &RepoConfig{}, raw, nil))
		_, err := WorkflowExperimentArms(ExperimentWorkflowReview, global, &RepoConfig{}, raw)
		require.NoError(t, err)
	})

	t.Run("allows repo enablement-only override", func(t *testing.T) {
		err := ValidateRepoExperimentConfigs(
			&RepoConfig{Experiments: map[string]ExperimentDefinition{"global-v1": {Enabled: new(false)}}},
			map[string]any{"experiments": map[string]any{"global-v1": map[string]any{"enabled": false}}},
			nil,
		)
		require.NoError(t, err)
	})

	t.Run("rejects merged workflow conflict", func(t *testing.T) {
		global := &Config{Experiments: map[string]ExperimentDefinition{
			"review-a-v1": testExpDef(true, 0.5, map[string]any{"reuse_review_session": true}),
			"review-b-v1": testExpDef(false, 0.5, map[string]any{"review_reasoning": "high"}),
		}}
		repo := &RepoConfig{Experiments: map[string]ExperimentDefinition{"review-b-v1": {Enabled: new(true)}}}
		rawRepo := map[string]any{"experiments": map[string]any{"review-b-v1": map[string]any{"enabled": true}}}

		err := ValidateExperimentConfigs(global, repo, rawRepo, nil)
		require.ErrorContains(t, err, "review-a-v1")
		require.ErrorContains(t, err, "review-b-v1")
		require.ErrorContains(t, err, `workflow "review"`)
	})

	for _, tt := range []struct {
		name    string
		overlay map[string]any
		want    string
	}{
		{"review reasoning", map[string]any{"review_reasoning": "urgent"}, "review_reasoning"},
		{"CI reasoning", map[string]any{"ci": map[string]any{"reasoning": "urgent"}}, "ci.reasoning"},
		{"CI flat review types", map[string]any{"ci": map[string]any{"review_types": []any{"mystery"}}}, "ci.review_types"},
		{"CI review matrix types", map[string]any{"ci": map[string]any{"reviews": map[string]any{"codex": []any{"mystery"}}}}, "ci.reviews.codex"},
		{"default panel reference", map[string]any{"review": map[string]any{"default_panel": "missing"}}, "default_panel"},
		{"CI panel reference", map[string]any{"ci": map[string]any{"panel": "missing"}}, "ci.panel"},
		{"subagent reasoning", map[string]any{"review": map[string]any{"subagents": map[string]any{"critic": map[string]any{"reasoning": "urgent"}}}}, `subagent "critic"`},
	} {
		t.Run("semantic overlay/"+tt.name, func(t *testing.T) {
			err := ValidateExperimentConfigs(&Config{
				Experiments: map[string]ExperimentDefinition{
					"invalid-v1": testExpDef(false, 0.5, tt.overlay, ExperimentWorkflowReview, ExperimentWorkflowCI),
				},
			}, nil, nil, nil)
			require.ErrorContains(t, err, tt.want)
		})
	}
}

func TestWorkflowExperimentArmsCarryTheirOwnPanelSelection(t *testing.T) {
	global := &Config{
		Review: ReviewConfig{
			DefaultPanel: "base", HookPanel: "base",
			Subagents: map[string]SubagentSpec{"ok": {Agent: "test"}},
			Panels: map[string]PanelSpec{
				"base": {Members: []string{"ok"}, SynthesisAgent: "test"},
				"alt":  {Members: []string{"ok"}, SynthesisAgent: "test"},
			},
		},
		Experiments: map[string]ExperimentDefinition{
			"try": testExpDef(true, 0.5, map[string]any{"review": map[string]any{"hook_review_panel": "alt"}}),
		},
	}

	arms, err := WorkflowExperimentArms(ExperimentWorkflowReview, global, nil, nil)
	require.NoError(t, err)
	require.Len(t, arms, 2)
	assert.Equal(t, ExperimentArmDefault, arms[0].Arm)
	assert.Equal(t, "base", arms[0].PanelName("post_commit"))
	assert.Equal(t, ExperimentArmExperimental, arms[1].Arm)
	assert.Equal(t, "alt", arms[1].PanelName("post_commit"))
	assert.Equal(t, "base", arms[1].PanelName(""), "manual reviews keep the base panel")

	arms, err = WorkflowExperimentArms(ExperimentWorkflowCI, global, nil, nil)
	require.NoError(t, err)
	assert.Len(t, arms, 1, "the experiment does not apply to CI")

	// The default arm always applies: reviews with no branch are not enrolled.
	for _, tt := range []struct {
		ratio                  float64
		defaultAssignable, exp bool
	}{
		{0, true, false},
		{0.5, true, true},
		{1, true, true},
	} {
		global.Experiments["try"] = testExpDef(true, tt.ratio, map[string]any{"review": map[string]any{"hook_review_panel": "alt"}})
		arms, err := WorkflowExperimentArms(ExperimentWorkflowReview, global, nil, nil)
		require.NoError(t, err)
		require.Len(t, arms, 2)
		assert.Equal(t, tt.defaultAssignable, arms[0].Assignable, "default arm at ratio %v", tt.ratio)
		assert.Equal(t, tt.exp, arms[1].Assignable, "experimental arm at ratio %v", tt.ratio)
	}
}
