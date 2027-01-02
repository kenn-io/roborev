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

type modelSnapshotView struct {
	Agent       string `json:"agent"`
	Model       string `json:"model"`
	BackupAgent string `json:"backup_agent"`
	BackupModel string `json:"backup_model"`
	Fallbacks   []struct {
		Agent string `json:"agent"`
		Model string `json:"model"`
	} `json:"fallbacks"`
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
