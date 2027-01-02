package session

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"strings"
	"time"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/storage"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

const maxJobBatchSize = 100

// FetchJobsByID fetches job metadata for ids via /api/jobs/batch, chunking
// requests to respect the daemon's batch size limit.
func FetchJobsByID(ctx context.Context, ids []int64) (map[int64]storage.ReviewJob, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	ep := lifecycle.GetDaemonEndpoint()
	api := ep.APIClient(30 * time.Second)
	jobs := make(map[int64]storage.ReviewJob, len(ids))
	for i := 0; i < len(ids); i += maxJobBatchSize {
		chunk := ids[i:min(i+maxJobBatchSize, len(ids))]
		reqBody, err := json.Marshal(map[string]any{"job_ids": chunk})
		if err != nil {
			return nil, fmt.Errorf("marshal batch request: %w", err)
		}
		resp, err := api.BatchJobsRaw(ctx, nil, roborevclient.WithBody(reqBody))
		if err != nil {
			return nil, fmt.Errorf("batch fetch: %w", err)
		}
		batchResp, err := DecodeDaemonResponse[struct {
			Results map[int64]storage.JobWithReview `json:"results"`
		}](resp, "batch fetch failed")
		if err != nil {
			return nil, err
		}
		for id, entry := range batchResp.Results {
			jobs[id] = entry.Job
		}
	}
	return jobs, nil
}

// QueryHintJobs returns the row count of a one-row page and its stats,
// preferring the closed-filtered stats; a failed request returns zeros.
func QueryHintJobs(ctx context.Context, params generated.ListJobsQuery) (int, generated.JobStats) {
	params.Limit = new(int64(1))
	params.OmitPrompt = new(generated.ListJobsQueryOmitPromptTrue)
	resp, err := lifecycle.GetDaemonEndpoint().APIClient(5*time.Second).ListJobs(ctx, &generated.ListJobsRequestOptions{Query: &params})
	if err != nil {
		return 0, generated.JobStats{}
	}
	return len(resp.Jobs), *cmp.Or(resp.FilteredStats, resp.Stats, &generated.JobStats{})
}

// CancelJob cancels a job by ID via the daemon API
func CancelJob(serverAddr string, jobID int64) error {
	reqBody, err := json.Marshal(map[string]any{"job_id": jobID})
	if err != nil {
		return fmt.Errorf("marshal cancel request: %w", err)
	}
	resp, err := NewDaemonAPI(serverAddr, lifecycle.GetDaemonHTTPClientForURL(serverAddr, 10*time.Second)).CancelJobRaw(context.Background(), nil, roborevclient.WithBody(reqBody))
	if err != nil {
		return fmt.Errorf("connect to daemon: %w", err)
	}
	defer resp.Body.Close()
	return CheckDaemonResponse(resp, "cancel failed")
}

func ExperimentReportPath(id string) *generated.GetExperimentReportPath {
	id = url.PathEscape(id)
	// ServeMux cleans literal dot segments before routing.
	if id == "." || id == ".." {
		id = strings.ReplaceAll(id, ".", "%2E")
	}
	return &generated.GetExperimentReportPath{ID: id}
}
