package setup

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/cmd/roborev/session"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/storage/reports"
	"go.kenn.io/roborev/pkg/client/generated"
)

func checkDoctorExperiments(env *doctorEnv) []doctorCheck {
	if !env.daemonUp() || env.globalErr != nil || env.repoErr != nil {
		return nil
	}
	if err := checkStoredExperiments(env.ctx, env.global, env.repoCfg, env.repoRaw); err != nil {
		return []doctorCheck{{ID: "config.experiments", Category: "config", Status: doctorFail, Summary: err.Error()}}
	}
	return nil
}

func checkDoctorGlobalConfig(env *doctorEnv) []doctorCheck {
	c := doctorCheck{ID: "config.global", Category: "config"}
	_, statErr := os.Stat(env.globalPath)
	switch {
	case env.globalErr != nil:
		c.Status = doctorFail
		c.Summary = "global config is rejected; the daemon will not start or reload it"
		c.Details = []string{env.globalPath, env.globalErr.Error()}
		c.Fix = "fix the error, then run 'roborev config validate --global'"
		return []doctorCheck{c}
	default:
		err := cmp.Or(env.global.Validate(), config.CheckReasoningAgents(env.global), config.ValidateExperimentConfigs(env.global, nil, nil, nil))
		if err != nil {
			c.Status = doctorFail
			c.Summary = "global config has invalid values"
			c.Details = []string{env.globalPath, err.Error()}
			c.Fix = "fix the value, then run 'roborev config validate --global'"
		} else if errors.Is(statErr, os.ErrNotExist) {
			c.Status = doctorOK
			c.Summary = "no global config file; using defaults"
		} else {
			c.Status = doctorOK
			c.Summary = "global config is valid (" + env.globalPath + ")"
		}
	}
	out := []doctorCheck{c}
	if unknown, err := config.UnknownGlobalKeys(env.globalPath); err == nil && len(unknown) > 0 {
		out = append(out, unknownKeysCheck("config.global_unknown_keys", env.globalPath, unknown))
	}
	return out
}

// checkDoctorDaemonTLS loads the [daemon_tls] certificate files. With a bad
// file the daemon refuses to start and commands cannot connect, which would
// otherwise only show up as "daemon is not running".
func checkDoctorDaemonTLS(env *doctorEnv) []doctorCheck {
	if env.globalErr != nil || !env.global.DaemonTLS.Enabled() {
		return nil
	}
	c := doctorCheck{ID: "config.daemon_tls", Category: "config"}
	if err := daemonapi.CheckTLSFiles(env.global.DaemonTLS); err != nil {
		c.Status = doctorFail
		c.Summary = "daemon_tls certificates do not load; the daemon will not start and commands cannot connect"
		c.Details = []string{err.Error()}
		c.Fix = "check the [daemon_tls] file paths and that each certificate matches its key and is signed by ca_file"
		return []doctorCheck{c}
	}
	c.Status = doctorOK
	c.Summary = "daemon_tls certificates load"
	return []doctorCheck{c}
}

func unknownKeysCheck(id, path string, keys []string) doctorCheck {
	return doctorCheck{
		ID: id, Category: "config", Status: doctorWarn,
		Summary: fmt.Sprintf("%s in %s %s ignored", cli.Plural(len(keys), "unknown key"), path,
			map[bool]string{true: "is", false: "are"}[len(keys) == 1]),
		Details: keys,
		Fix:     "check the spelling against the configuration docs; roborev silently ignores keys it does not know",
	}
}

func checkDoctorRepoConfig(env *doctorEnv) []doctorCheck {
	if env.repoPath == "" {
		return []doctorCheck{{
			ID: "config.repo", Category: "config", Status: doctorInfo,
			Summary: "not in a git repository; repository checks skipped",
			Fix:     "run 'roborev doctor' inside a repository, or pass --repo",
		}}
	}
	path := config.RepoConfigPath(env.repoPath)
	c := doctorCheck{ID: "config.repo", Category: "config"}
	switch {
	case env.repoErr != nil:
		c.Status = doctorFail
		c.Summary = "repository .roborev.toml does not load"
		c.Details = []string{path, env.repoErr.Error()}
		c.Fix = "fix the error, then run 'roborev config validate --local'"
		return []doctorCheck{c}
	case env.repoCfg == nil:
		c.Status = doctorOK
		c.Summary = "no .roborev.toml; this repository uses global settings"
	default:
		err := cmp.Or(config.ValidateEffectiveReviewConfig(env.global, env.repoCfg), config.CheckReasoningAgents(env.repoCfg), config.ValidateExperimentConfigs(env.global, env.repoCfg, env.repoRaw, nil))
		if err != nil {
			c.Status = doctorFail
			c.Summary = "repository config is invalid when merged with global config"
			c.Details = []string{path, err.Error()}
			c.Fix = "fix the value, then run 'roborev config validate'"
		} else {
			c.Status = doctorOK
			c.Summary = "repository config is valid (" + path + ")"
		}
	}
	out := []doctorCheck{c}
	if env.repoCfg != nil {
		if unknown, err := config.UnknownRepoKeys(env.repoPath); err == nil && len(unknown) > 0 {
			out = append(out, unknownKeysCheck("config.repo_unknown_keys", path, unknown))
		}
	}
	if check, ok := checkDoctorDefaultBranchConfig(env); ok {
		out = append(out, check)
	}
	return out
}

// checkDoctorDefaultBranchConfig checks .roborev.toml on the default branch,
// which is where reviews read repository config and guidelines from.
func checkDoctorDefaultBranchConfig(env *doctorEnv) (doctorCheck, bool) {
	if env.repoBranch == "" {
		return doctorCheck{}, false
	}
	cfg, err := config.LoadRepoConfigFromRef(env.repoPath, env.repoBranch)
	invalid := config.IsConfigParseError(err) || config.IsExperimentConfigError(err)
	if err == nil {
		err = config.CheckReasoningAgents(cfg)
		invalid = err != nil
	}
	if err == nil {
		return doctorCheck{}, false
	}
	c := doctorCheck{ID: "config.repo_default_branch", Category: "config", Details: []string{err.Error()}}
	if invalid {
		c.Status = doctorFail
		c.Summary = fmt.Sprintf(".roborev.toml on %s is invalid", env.repoBranch)
		c.Details = append(c.Details, "reviews read repository config from this branch")
		c.Fix = fmt.Sprintf("fix .roborev.toml and merge the fix into %s", env.repoBranch)
		return c, true
	}
	c.Status = doctorWarn
	c.Summary = fmt.Sprintf("could not read .roborev.toml from %s", env.repoBranch)
	c.Fix = "check that the repository is readable with 'git show " + env.repoBranch + ":.roborev.toml'"
	return c, true
}

// Only a confirmed conflict invalidates the config. The daemon may be offline
// or have no assignments yet for this experiment.
func checkStoredExperiments(ctx context.Context, global *config.Config, repo *config.RepoConfig, raw map[string]any) error {
	seen := make(map[string]bool)
	for _, workflow := range []config.ExperimentWorkflow{config.ExperimentWorkflowReview, config.ExperimentWorkflowCI} {
		arms, err := config.WorkflowExperimentArms(workflow, global, repo, raw)
		if err != nil {
			continue
		}
		for _, arm := range arms {
			id := arm.ExperimentID
			if arm.DefinitionHash == "" || seen[id] {
				continue
			}
			seen[id] = true
			ep, err := lifecycle.ResolveDaemonEndpoint()
			if err != nil || ep.IsRemote() {
				return nil
			}
			// Exclude all review cohorts; only the stored definition matters.
			resp, err := ep.APIClient(lifecycle.StatusRequestTimeout).GetExperimentReportRaw(ctx, &generated.GetExperimentReportRequestOptions{
				PathParams: session.ExperimentReportPath(id), Query: &generated.GetExperimentReportQuery{Until: new("1970-01-01T00:00:00Z")},
			})
			if err != nil {
				continue
			}
			report, err := session.DecodeDaemonResponse[reports.ExperimentReport](resp, "read experiment definition")
			if err == nil && report.DefinitionHash != "" && report.DefinitionHash != arm.DefinitionHash {
				return &cli.ExitError{Code: 1, Cause: storage.ExperimentDefinitionConflict(id), NoHelp: true}
			}
		}
	}
	return nil
}
