package session

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage"
	roborevclient "go.kenn.io/roborev/pkg/client"
	"go.kenn.io/roborev/pkg/client/generated"
)

var ErrReviewNotFound = errors.New("review not found")

type daemonReviewAPI struct {
	baseURL string
	client  *http.Client
}

func NewDaemonReviewAPI(baseURL string, client *http.Client) daemonReviewAPI {
	return daemonReviewAPI{baseURL: baseURL, client: client}
}

func (a daemonReviewAPI) GetJob(ctx context.Context, jobID int64) (*storage.ReviewJob, error) {
	resp, err := NewDaemonAPI(a.baseURL, a.client).ListJobsRaw(ctx, &generated.ListJobsRequestOptions{Query: &generated.ListJobsQuery{ID: &jobID}})
	if err != nil {
		return nil, fmt.Errorf("fetch job: %w", err)
	}
	result, err := DecodeDaemonResponse[JobsResponse](resp, "fetch job")
	if err != nil {
		return nil, err
	}
	if len(result.Jobs) == 0 {
		return nil, fmt.Errorf("%w: %d", lifecycle.ErrJobNotFound, jobID)
	}
	return &result.Jobs[0], nil
}

func (a daemonReviewAPI) GetReview(ctx context.Context, jobID int64, label string) (*storage.Review, error) {
	resp, err := NewDaemonAPI(a.baseURL, a.client).GetReviewRaw(ctx, &generated.GetReviewRequestOptions{Query: &generated.GetReviewQuery{JobID: &jobID}})
	if err != nil {
		return nil, fmt.Errorf("fetch %s: %w", label, err)
	}
	if resp.StatusCode == http.StatusNotFound {
		resp.Body.Close()
		return nil, fmt.Errorf("%w: job %d", ErrReviewNotFound, jobID)
	}
	review, err := DecodeDaemonResponse[storage.Review](resp, "fetch "+label)
	if err != nil {
		return nil, err
	}
	return &review, nil
}

// JobsResponse is the body of GET /api/jobs.
type JobsResponse struct {
	Jobs []storage.ReviewJob `json:"jobs"`
}

// CommentsResponse is the body of GET /api/comments.
type CommentsResponse struct {
	Responses []storage.Response `json:"responses"`
}

// CheckDaemonResponse is where a daemon HTTP status becomes a Go error. It
// maps 401 to daemon.ErrDaemonAccessDenied and any status outside ok
// (default 200) to a *daemon.StatusError whose message names the operation
// and carries the response body, so retry classifiers can see the code.
func CheckDaemonResponse(resp *http.Response, what string, ok ...int) error {
	if len(ok) == 0 {
		ok = []int{http.StatusOK}
	}
	if slices.Contains(ok, resp.StatusCode) {
		return nil
	}
	if err := DaemonAccessError(resp.StatusCode); err != nil {
		return fmt.Errorf("%w: %s (%s)", err, what, resp.Status)
	}
	body, _ := io.ReadAll(resp.Body)
	return &daemonapi.StatusError{Code: resp.StatusCode, Message: fmt.Sprintf("%s (%s): %s", what, resp.Status, bytes.TrimSpace(body))}
}

func DaemonAccessError(status int) error {
	if status == http.StatusUnauthorized {
		return daemonapi.ErrDaemonAccessDenied
	}
	return nil
}

// DecodeDaemonResponse closes resp, checks its status with
// CheckDaemonResponse, and decodes the JSON body into T.
func DecodeDaemonResponse[T any](resp *http.Response, what string, ok ...int) (T, error) {
	defer resp.Body.Close()
	var out T
	if err := CheckDaemonResponse(resp, what, ok...); err != nil {
		return out, err
	}
	if err := json.UnmarshalRead(resp.Body, &out); err != nil {
		return out, fmt.Errorf("decode daemon response: %w", err)
	}
	return out, nil
}

func NewDaemonAPI(baseURL string, httpClient *http.Client) *roborevclient.Client {
	api, err := roborevclient.NewWithHTTPClient(baseURL, httpClient)
	if err != nil {
		panic(fmt.Sprintf("create daemon API client: %v", err))
	}
	return api
}

type EnqueueResult struct {
	storage.ReviewJob
	Skip daemonapi.EnqueueSkippedResponse
}

func DecodeEnqueueResponse(resp *http.Response) (*EnqueueResult, error) {
	defer resp.Body.Close()
	if err := CheckDaemonResponse(resp, "enqueue failed", http.StatusOK, http.StatusCreated); err != nil {
		return nil, err
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("failed to read response: %w", err)
	}

	if resp.StatusCode == http.StatusOK {
		var skipped daemonapi.EnqueueSkippedResponse
		if err := json.Unmarshal(body, &skipped); err == nil && skipped.Skipped {
			return &EnqueueResult{Skip: skipped}, nil
		}
	}
	if resp.StatusCode != http.StatusCreated {
		return nil, fmt.Errorf("enqueue failed: %s", body)
	}

	var job storage.ReviewJob
	if err := json.Unmarshal(body, &job); err != nil {
		return nil, fmt.Errorf("failed to parse response: %w", err)
	}
	return &EnqueueResult{ReviewJob: job}, nil
}

// ReportEnqueueSkipped emits a skipped-enqueue result: one JSON document in
// --json mode, the daemon's reason otherwise. The exit code stays zero,
// mirroring how `roborev insights` reports skipped enqueues.
func ReportEnqueueSkipped(
	cmd *cobra.Command, jsonOutput, quiet bool, skipped daemonapi.EnqueueSkippedResponse,
) error {
	if jsonOutput {
		return json.MarshalWrite(cmd.OutOrStdout(), skipped)
	}
	if !quiet {
		cmd.Println(skipped.Reason)
	}
	return nil
}
