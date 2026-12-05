package daemon

import (
	"encoding/json/v2"
	"net/http"
	"testing"

	"github.com/danielgtaylor/huma/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/testutil"
)

func TestExperimentReportSuccessWireSchema(t *testing.T) {
	srv, db, _ := newTestServer(t)
	repo := testutil.CreateTestRepo(t, db)
	selection, err := config.SelectReviewExperiment(config.ExperimentSelectionInput{
		Workflow: config.ExperimentWorkflowReview, Subject: config.ExperimentSubject{Repository: "example/project", Branch: "topic"},
		Global: &config.Config{Experiments: map[string]config.ExperimentDefinition{"success-v1": {Enabled: new(true), Ratio: new(.5), Workflows: []config.ExperimentWorkflow{config.ExperimentWorkflowReview}, Config: map[string]any{"reuse_review_session": true}, Success: &config.ExperimentSuccess{Metric: "cost_per_review", Direction: "lower", MinEffect: "20%"}}}},
	})
	require.NoError(t, err)
	require.NotNil(t, selection.Assignment)
	_, err = db.EnqueueJob(storage.EnqueueOpts{RepoID: repo.ID, GitRef: "topic", Agent: "test", Experiment: &storage.ExperimentAssignmentInput{
		ExperimentID: "success-v1", DefinitionHash: selection.Assignment.DefinitionHash, DefinitionJSON: selection.Assignment.DefinitionJSON, Arm: "default", SubjectHash: "subject-a", EffectiveConfigHash: "frozen", EffectiveConfigJSON: `{"Agent":"test"}`,
	}})
	require.NoError(t, err)
	rr := serveHuma(t, srv, http.MethodGet, "/api/experiments/success-v1/report", nil)
	require.Equal(t, http.StatusOK, rr.Code, rr.Body.String())
	var wire map[string]any
	require.NoError(t, json.Unmarshal(rr.Body.Bytes(), &wire))
	success, ok := wire["success"].(map[string]any)
	require.True(t, ok, "a configured bar must emit an object")
	assert.Equal(t, "not enough data", success["state"])
	assert.Equal(t, "cost_per_review", success["metric"])
	guards, ok := success["guards"].([]any)
	require.True(t, ok, "an empty guard list must emit an array")
	assert.Empty(t, guards)
	api := (&Server{}).registerHumaAPI(http.NewServeMux())
	schema := api.OpenAPI().Components.Schemas.Map()["ExperimentReport"]
	require.NotNil(t, schema)
	assert.NotContains(t, schema.Required, "success")
	result := &huma.ValidateResult{}
	huma.Validate(api.OpenAPI().Components.Schemas, schema, &huma.PathBuffer{}, huma.ModeReadFromServer, wire, result)
	assert.Empty(t, result.Errors)
}
