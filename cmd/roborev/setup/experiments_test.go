package setup

import (
	"bytes"
	"io"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/clitest"
	"go.kenn.io/roborev/cmd/roborev/clitest/realdaemon"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestStoredExperimentDefinition(t *testing.T) {
	const definition = `[experiments.session-v1]
enabled = true
ratio = 0.5
workflows = ["ci"]
[experiments.session-v1.config]
reuse_review_session = true
`
	env := clitest.SetupConfigEnv(t, definition, "")
	global, err := config.LoadGlobal()
	require.NoError(t, err)
	selection, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{Global: global, Workflow: config.ExperimentWorkflowCI, Subject: config.ExperimentSubject{Repository: "example", Branch: "feature"}})
	require.NoError(t, err)
	a := selection.Assignment
	require.NotNil(t, a)
	db, repo, httpServer := realdaemon.SetupExperimentServer(t)
	check := func(t *testing.T, content string, conflict bool) {
		t.Helper()
		require.NoError(t, os.WriteFile(config.GlobalConfigPath(), []byte(content), 0o600))
		err := validateConfigForScope(t.Context(), env.Resolver, scopeMerged, io.Discard)
		if conflict {
			require.ErrorContains(t, err, "use a new experiment ID")
			var stderr bytes.Buffer
			cmd := configValidateCmd()
			cmd.SetErr(&stderr)
			cli.RenderError(cmd, nil, err)
			assert.NotContains(t, stderr.String(), "--help")
			doctor := loadDoctorEnv(t.Context(), env.RepoDir, newDoctorDaemon(lifecycle.GetDaemonEndpoint()))
			checks := checkDoctorExperiments(doctor)
			require.Len(t, checks, 1)
			assert.Equal(t, doctorFail, checks[0].Status)
			assert.Equal(t, err.Error(), checks[0].Summary)
			require.NoError(t, validateConfigForScope(t.Context(), env.Resolver, scopeGlobal, io.Discard))
		} else {
			require.NoError(t, err)
		}
	}
	t.Run("unused", func(t *testing.T) { check(t, definition, false) })
	_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "feature", Agent: "test", Experiment: &storage.ExperimentAssignmentInput{
		ExperimentID: a.ID, DefinitionHash: a.DefinitionHash, DefinitionJSON: a.DefinitionJSON, Arm: string(a.Arm), SubjectHash: a.SubjectHash, EffectiveConfigHash: "plan", EffectiveConfigJSON: `{"Agent":"test"}`,
	}})
	require.NoError(t, err)
	changed := strings.Replace(definition, "0.5", "0.7", 1)
	t.Run("matching", func(t *testing.T) { check(t, definition, false) })
	t.Run("changed", func(t *testing.T) { check(t, changed, true) })
	t.Run("disabled", func(t *testing.T) { check(t, strings.Replace(changed, "true", "false", 1), false) })
	httpServer.Close()
	t.Run("down", func(t *testing.T) { check(t, changed, false) })
}
