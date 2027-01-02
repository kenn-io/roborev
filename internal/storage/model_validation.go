package storage

import (
	"encoding/json/v2"
	"strings"

	"go.kenn.io/roborev/internal/config"
)

// validateEnqueueOptsModels checks every model field that InsertJobTx persists
// (primary, requested, backup, and any serialized member/synthesis/supplied
// JSON snapshot) so malformed or credential-bearing proxy URLs are rejected
// before writing to SQLite.
func validateEnqueueOptsModels(opts EnqueueOpts) error {
	if err := config.ValidateModelSpec(opts.Agent, opts.Model); err != nil {
		return err
	}
	if err := config.ValidateModelSpec(opts.Agent, opts.RequestedModel); err != nil {
		return err
	}
	if err := config.ValidateModelSpec(opts.BackupAgent, opts.BackupModel); err != nil {
		return err
	}
	return validateSnapshotModels(opts.PanelMemberConfigJSON)
}

type acpSnapshotView struct {
	Model      string `json:"Model"`
	LowerModel string `json:"model"`
}

type modelSnapshotView struct {
	Agent       string `json:"agent"`
	Model       string `json:"model"`
	BackupAgent string `json:"backup_agent"`
	BackupModel string `json:"backup_model"`
	Fallbacks   []struct {
		Agent string `json:"agent"`
		Model string `json:"model"`
	} `json:"fallbacks"`
	ACP       map[string]acpSnapshotView `json:"acp"`
	Execution *struct {
		Agent       string `json:"agent"`
		Model       string `json:"model"`
		BackupAgent string `json:"backup_agent"`
		BackupModel string `json:"backup_model"`
	} `json:"execution"`
	Check *struct {
		Model string `json:"model"`
		Label *struct {
			Model string `json:"model"`
		} `json:"label"`
	} `json:"check"`
	Supplied *modelSnapshotView `json:"supplied"`
}

func validateSnapshotModels(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	var snap modelSnapshotView
	if err := json.Unmarshal([]byte(raw), &snap); err != nil {
		return nil
	}
	return validateSnapshotView(&snap)
}

func validateSnapshotView(snap *modelSnapshotView) error {
	if snap == nil {
		return nil
	}
	if err := config.ValidateModelSpec(snap.Agent, snap.Model); err != nil {
		return err
	}
	if err := config.ValidateModelSpec(snap.BackupAgent, snap.BackupModel); err != nil {
		return err
	}
	for _, fb := range snap.Fallbacks {
		if err := config.ValidateModelSpec(fb.Agent, fb.Model); err != nil {
			return err
		}
	}
	for name, acpCfg := range snap.ACP {
		if err := config.ValidateModelSpec("acp."+name, acpCfg.Model); err != nil {
			return err
		}
		if err := config.ValidateModelSpec("acp."+name, acpCfg.LowerModel); err != nil {
			return err
		}
	}
	if snap.Execution != nil {
		if err := config.ValidateModelSpec(snap.Execution.Agent, snap.Execution.Model); err != nil {
			return err
		}
		if err := config.ValidateModelSpec(snap.Execution.BackupAgent, snap.Execution.BackupModel); err != nil {
			return err
		}
	}
	if snap.Check != nil {
		if err := config.ValidateModelSpec("", snap.Check.Model); err != nil {
			return err
		}
		if snap.Check.Label != nil {
			if err := config.ValidateModelSpec("", snap.Check.Label.Model); err != nil {
				return err
			}
		}
	}
	return validateSnapshotView(snap.Supplied)
}

type experimentJobPlanView struct {
	Agent                 string `json:"Agent"`
	Model                 string `json:"Model"`
	BackupAgent           string `json:"BackupAgent"`
	BackupModel           string `json:"BackupModel"`
	PanelMemberConfigJSON string `json:"PanelMemberConfigJSON"`
}

type experimentReviewPlanView struct {
	experimentJobPlanView
	Members   []experimentJobPlanView `json:"Members"`
	Synthesis *experimentJobPlanView  `json:"Synthesis"`
}

func validateExperimentJobPlanView(plan *experimentJobPlanView) error {
	if plan == nil {
		return nil
	}
	if err := config.ValidateModelSpec(plan.Agent, plan.Model); err != nil {
		return err
	}
	if err := config.ValidateModelSpec(plan.BackupAgent, plan.BackupModel); err != nil {
		return err
	}
	return validateSnapshotModels(plan.PanelMemberConfigJSON)
}

// validateExperimentAssignmentModels checks every model field in an experiment
// definition and effective config snapshot (including unused experiment options
// and embedded ACP/panel snapshots) before inserting into SQLite.
func validateExperimentAssignmentModels(assignment *ExperimentAssignmentInput) error {
	if assignment == nil {
		return nil
	}
	if raw := strings.TrimSpace(assignment.DefinitionJSON); raw != "" {
		var defMap map[string]any
		if err := json.Unmarshal([]byte(raw), &defMap); err == nil {
			if err := config.ValidateConfigMapModelSpecs(defMap); err != nil {
				return err
			}
		}
	}
	if raw := strings.TrimSpace(assignment.EffectiveConfigJSON); raw != "" {
		var effMap map[string]any
		if err := json.Unmarshal([]byte(raw), &effMap); err == nil {
			if err := config.ValidateConfigMapModelSpecs(effMap); err != nil {
				return err
			}
		}
		var plan experimentReviewPlanView
		if err := json.Unmarshal([]byte(raw), &plan); err == nil {
			if err := validateExperimentJobPlanView(&plan.experimentJobPlanView); err != nil {
				return err
			}
			for i := range plan.Members {
				if err := validateExperimentJobPlanView(&plan.Members[i]); err != nil {
					return err
				}
			}
			if err := validateExperimentJobPlanView(plan.Synthesis); err != nil {
				return err
			}
		}
	}
	return nil
}
