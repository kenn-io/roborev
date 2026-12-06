package daemon

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/pprof"
	"reflect"
	"sync"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"

	"go.kenn.io/roborev/internal/agenthook"
	"go.kenn.io/roborev/internal/backfill"
	"go.kenn.io/roborev/internal/storage"
	"go.kenn.io/roborev/internal/version"
)

var configureHumaOnce sync.Once

func humaConfig(title string) huma.Config {
	configureHumaOnce.Do(func() {
		// JSON v2 encodes nil slices as empty arrays. Keep Huma's schemas aligned
		// with the response format used by this API.
		huma.DefaultArrayNullable = false
	})

	cfg := huma.DefaultConfig(title, version.Version)
	cfg.Components.Schemas = huma.NewMapRegistry("#/components/schemas/", func(t reflect.Type, hint string) string {
		if t == reflect.TypeFor[agenthook.Response]() {
			return "AgentHookResponse"
		}
		return huma.DefaultSchemaNamer(t, hint)
	})
	jsonFormat := huma.Format{
		Marshal: func(w io.Writer, value any) error {
			return json.MarshalWrite(w, value, responseJSONOptions)
		},
		Unmarshal: func(data []byte, value any) error {
			return json.Unmarshal(data, value)
		},
	}
	cfg.Formats = map[string]huma.Format{
		"application/json": jsonFormat,
		"json":             jsonFormat,
	}
	return cfg
}

// responseJSONOptions configures every JSON body the daemon writes to clients.
// Stored prompts and outputs can hold raw bytes from binary files in a diff.
// JSON v2 rejects invalid UTF-8 by default, which fails the response partway
// through, so replace those bytes with U+FFFD as encoding/json v1 did.
var responseJSONOptions = json.JoinOptions(
	json.FormatNilSliceAsNull(false),
	jsontext.EscapeForHTML(false),
	jsontext.AllowInvalidUTF8(true),
)

// registerHumaAPI creates a Huma API on the given mux and registers
// all typed endpoints. The returned huma.API can be used to serve
// the generated OpenAPI spec.
func (s *Server) registerHumaAPI(mux *http.ServeMux) huma.API {
	// pprof profiling endpoints; the daemon listens only on loopback (or a
	// systemd-provided local socket), so the profiles stay local to the machine.
	mux.HandleFunc("/debug/pprof/", pprof.Index)
	mux.HandleFunc("/debug/pprof/cmdline", pprof.Cmdline)
	mux.HandleFunc("/debug/pprof/profile", pprof.Profile)
	mux.HandleFunc("/debug/pprof/symbol", pprof.Symbol)
	mux.HandleFunc("/debug/pprof/trace", pprof.Trace)

	cfg := humaConfig("roborev")
	cfg.DocsPath = ""
	cfg.SchemasPath = ""
	api := humago.New(mux, cfg)
	errorSchema := jsonSchema(api, ErrorResponse{})
	enqueueSuccessSchema := oneOfJSONSchema(
		api,
		EnqueueCreatedResponse{},
		PanelEnqueueResponse{},
		EnqueueSkippedResponse{},
	)
	jobSchema := jsonSchema(api, storage.ReviewJob{})
	// Browser projections supply this presentation field; loopback jobs omit it.
	api.OpenAPI().Components.Schemas.Map()["ReviewJob"].Properties["readable"] = &huma.Schema{Type: "boolean"}
	huma.Post(api, "/api/goal-review", s.humaGoalGate, func(o *huma.Operation) {
		o.OperationID = "goal-review"
		o.Summary = "Review Superpowers intent and a proposed Kata graph edit"
		requestSchema := jsonSchema(api, GoalGateRequest{})
		// Optional arrays distinguish preserving existing values from clearing
		// them. Keep empty arrays on the wire in the generated Go client.
		candidateSchema := api.OpenAPI().Components.Schemas.Map()["Candidate"]
		for _, name := range []string{"labels", "links"} {
			property := candidateSchema.Properties[name]
			if property.Extensions == nil {
				property.Extensions = map[string]any{}
			}
			property.Nullable = true
			property.Extensions["x-omitempty"] = false
			// Omit nil slices, while preserving explicit empty arrays in both
			// JSON encoders.
			property.Extensions["x-oapi-codegen-extra-tags"] = map[string]string{"json": name + ",omitzero"}
		}
		o.RequestBody = &huma.RequestBody{Content: map[string]*huma.MediaType{
			"application/json": {Schema: requestSchema},
		}}
		o.Responses = jsonResponses(map[string]*huma.Schema{
			"200": jsonSchema(api, GoalGateResponse{}),
			"400": jsonSchema(api, GoalGateResponse{}),
			"503": jsonSchema(api, GoalGateResponse{}),
		})
		o.Tags = []string{"reviews"}
		// Candidate edits can include complete Kata task bodies; preserve the full input.
		o.MaxBodyBytes = -1
		o.SkipValidateBody = true
	})
	// Huma's schema-link transformer adds a read-only $schema property to
	// request schemas when the operation is registered. The strict gate decoder
	// does not accept that field, so keep it out of this request contract.
	delete(api.OpenAPI().Components.Schemas.Map()["GoalGateRequest"].Properties, "$schema")
	// Huma marks every RawBody as required after the operation callback runs.
	// The handler validates empty bodies so it can preserve GoalGateResponse.
	api.OpenAPI().Paths["/api/goal-review"].Post.RequestBody.Required = false

	// RawBody gives the handler control over malformed JSON responses, but
	// Huma adds a binary media type during registration. The public gate
	// contract accepts JSON only.
	delete(api.OpenAPI().Paths["/api/goal-review"].Post.RequestBody.Content, "application/octet-stream")

	huma.Get(api, "/api/jobs", s.humaListJobs,
		func(o *huma.Operation) {
			o.OperationID = "list-jobs"
			o.Summary = "List review jobs"
			o.Tags = []string{"jobs"}
		})

	huma.Get(api, "/api/review", s.humaGetReview,
		func(o *huma.Operation) {
			o.OperationID = "get-review"
			o.Summary = "Get a review by job ID or SHA"
			o.Tags = []string{"reviews"}
		})

	huma.Get(api, "/api/search", s.humaSearchReviews,
		func(o *huma.Operation) {
			o.Errors = []int{http.StatusBadRequest, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable}
			o.OperationID = "searchReviews"
			o.Summary = "Search completed review history"
			o.Tags = []string{"Reviews"}
			// Search validates parameters in the handler so all client mistakes
			// retain this endpoint's stable HTTP 400 contract. The input types and
			// tags still describe the exact generated OpenAPI schema.
			o.SkipValidateParams = true
		})

	huma.Get(api, "/api/ui/review-projection", s.humaGetReviewProjection,
		func(o *huma.Operation) {
			o.OperationID = "get-review-projection"
			o.Summary = "Get a versioned read-only review projection"
			o.Tags = []string{"web-ui"}
		})

	huma.Get(api, "/api/ui/analytics", s.humaGetWebAnalytics,
		func(o *huma.Operation) {
			o.OperationID = "get-web-analytics"
			o.Summary = "Get a coherent SQLite analytics snapshot"
			o.Tags = []string{"web-ui"}
		})

	huma.Get(api, "/api/ui/repositories", s.humaGetWebRepositories,
		func(o *huma.Operation) {
			o.OperationID = "get-web-repositories"
			o.Summary = "List repositories and whether their automatic reviews are paused"
			o.Tags = []string{"web-ui"}
		})
	huma.Post(api, "/api/ui/repositories", s.humaAddWebRepository,
		func(o *huma.Operation) {
			o.OperationID = "add-web-repository"
			o.Summary = "Install hooks in a checkout and add it for automatic reviews"
			o.Tags = []string{"web-ui"}
		})
	huma.Post(api, "/api/ui/repositories/paused", s.humaSetWebRepositoryPaused,
		func(o *huma.Operation) {
			o.OperationID = "set-web-repository-paused"
			o.Summary = "Pause or resume automatic reviews for a repository"
			o.Tags = []string{"web-ui"}
		})
	huma.Post(api, "/api/ui/repositories/remove", s.humaRemoveWebRepository,
		func(o *huma.Operation) {
			o.OperationID = "remove-web-repository"
			o.Summary = "Stop automatic reviews for a repository and hide it, keeping its reviews"
			o.Tags = []string{"web-ui"}
		})

	huma.Post(api, "/api/ui/repositories/review", s.humaReviewWebRepository,
		func(o *huma.Operation) {
			o.OperationID = "review-web-repository"
			o.Summary = "Review the latest commit in a watched repository"
			o.Tags = []string{"web-ui"}
		})

	huma.Get(api, "/api/ui/settings", s.humaGetWebSettings, func(o *huma.Operation) {
		o.OperationID = "get-web-settings"
		o.Summary = "Get global review settings"
		o.Tags = []string{"web-ui"}
	})
	huma.Put(api, "/api/ui/settings", s.humaPutWebSettings, func(o *huma.Operation) {
		o.OperationID = "put-web-settings"
		o.Summary = "Save global review settings"
		o.Tags = []string{"web-ui"}
	})

	huma.Get(api, "/api/export/reviews", s.humaExportReviews,
		func(o *huma.Operation) {
			o.OperationID = "export-reviews"
			o.Summary = "Export completed reviews"
			o.Tags = []string{"reviews"}
			// Validate query parameter constraints in humaExportReviews so
			// invalid or unsupported schema_version values consistently return
			// HTTP 400. Because SkipValidateParams applies to the entire
			// operation, every parameter constraint must be enforced in the
			// handler rather than relying on OpenAPI schema tags.
			o.SkipValidateParams = true
			if o.Responses == nil {
				o.Responses = map[string]*huma.Response{}
			}
			o.Responses["400"] = &huma.Response{
				Description: "Invalid or unsupported export parameter (including schema_version, format, profile, time bounds, or cursor)",
				Content: map[string]*huma.MediaType{
					"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
				},
			}
			o.Responses["409"] = &huma.Response{
				Description: "Cursor database_id does not match this local database",
				Content: map[string]*huma.MediaType{
					"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
				},
			}
			o.Responses["default"] = &huma.Response{
				Description: "Error",
				Content: map[string]*huma.MediaType{
					"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
				},
			}
		})
	// Review export response schemas evolve additively within a schema_version:
	// consumers must ignore unknown fields, so allow additional properties on
	// these published response objects instead of forbidding future fields.
	schemas := api.OpenAPI().Components.Schemas.Map()
	for _, name := range []string{
		"ExportReviewsDocument",
		"ExportReviewsWindow",
		"ExportReview",
		"ExportReviewCost",
		"ExportSubagent",
		"ExperimentAssignment",
	} {
		schema := schemas[name]
		if schema == nil {
			panic("missing OpenAPI schema for review export: " + name)
		}
		schema.AdditionalProperties = nil
	}

	huma.Get(api, "/api/export/ci-metrics", s.humaExportCIMetrics,
		func(o *huma.Operation) {
			o.OperationID = "export-ci-metrics"
			o.Summary = "Export finalized CI panel metrics"
			o.Tags = []string{"reviews"}
			if o.Responses == nil {
				o.Responses = map[string]*huma.Response{}
			}
			o.Responses["409"] = &huma.Response{
				Description: "Cursor database_id does not match this local database",
				Content: map[string]*huma.MediaType{
					"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
				},
			}
			o.Responses["default"] = &huma.Response{
				Description: "Error",
				Content: map[string]*huma.MediaType{
					"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
				},
			}
		})

	huma.Get(api, "/api/export/ci-costs", s.humaExportCICosts,
		func(o *huma.Operation) {
			o.OperationID = "export-ci-costs"
			o.Summary = "Export job-level CI costs"
			o.Tags = []string{"reviews"}
			if o.Responses == nil {
				o.Responses = map[string]*huma.Response{}
			}
			o.Responses["409"] = &huma.Response{
				Description: "Cursor database_id does not match this local database",
				Content: map[string]*huma.MediaType{
					"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
				},
			}
			o.Responses["default"] = &huma.Response{
				Description: "Error",
				Content: map[string]*huma.MediaType{
					"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
				},
			}
		})

	// /api/job/output is registered as a plain HandleFunc
	// (not Huma) because its stream=1 mode uses NDJSON
	// streaming which doesn't fit Huma's typed response model.

	huma.Get(api, "/api/comments", s.humaListComments,
		func(o *huma.Operation) {
			o.OperationID = "list-comments"
			o.Summary = "List comments for a job or commit"
			o.Tags = []string{"comments"}
		})

	huma.Get(api, "/api/repos", s.humaListRepos,
		func(o *huma.Operation) {
			o.OperationID = "list-repos"
			o.Summary = "List repos with job counts"
			o.Tags = []string{"repos"}
		})

	huma.Get(api, "/api/repos/resolve", s.humaResolveRepo,
		func(o *huma.Operation) {
			o.OperationID = "resolve-repo"
			o.Summary = "Resolve whether a path belongs to a tracked repo"
			o.Tags = []string{"repos"}
		})

	huma.Post(api, "/api/agent-hook/snooze", s.humaSetAgentHookSnooze,
		func(o *huma.Operation) {
			o.OperationID = "set-agent-hook-snooze"
			o.Summary = "Set or clear an agent-hook workspace snooze"
			o.Tags = []string{"agent-hook"}
		})

	huma.Get(api, "/api/branches", s.humaListBranches,
		func(o *huma.Operation) {
			o.OperationID = "list-branches"
			o.Summary = "List branches with job counts"
			o.Tags = []string{"repos"}
		})

	huma.Get(api, "/api/status", s.humaGetStatus,
		func(o *huma.Operation) {
			o.OperationID = "get-status"
			o.Summary = "Get daemon status"
			o.Tags = []string{"daemon"}
		})

	huma.Get(api, "/api/releases", s.humaListReleases,
		func(o *huma.Operation) {
			o.OperationID = "list-releases"
			o.Summary = "List recent Roborev release notes"
			o.Tags = []string{"daemon"}
		})

	huma.Post(api, "/api/queue/pause", s.humaPauseQueue,
		func(o *huma.Operation) {
			o.OperationID = "pause-queue"
			o.Summary = "Pause queue processing"
			o.Tags = []string{"daemon"}
		})

	huma.Post(api, "/api/queue/unpause", s.humaUnpauseQueue,
		func(o *huma.Operation) {
			o.OperationID = "unpause-queue"
			o.Summary = "Resume queue processing"
			o.Tags = []string{"daemon"}
		})

	huma.Get(api, "/api/summary", s.humaGetSummary,
		func(o *huma.Operation) {
			o.OperationID = "get-summary"
			o.Summary = "Get review summary statistics"
			o.Tags = []string{"daemon"}
		})

	huma.Get(api, "/api/cost", s.humaGetCost,
		func(o *huma.Operation) {
			o.OperationID = "get-cost"
			o.Summary = "Get aggregate review cost"
			o.Tags = []string{"daemon"}
		})

	huma.Get(api, "/api/experiments/{id}/report", s.humaGetExperimentReport,
		func(o *huma.Operation) {
			o.OperationID = "get-experiment-report"
			o.Summary = "Compare enrolled experiment arms"
			o.Tags = []string{"experiments"}
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError}
		})
	// Huma does not infer nullable object pointers and rejects nullable tags on
	// object references. Unavailable inference emits a null interval, so express
	// that union explicitly for generated clients.
	comparisonSchema := api.OpenAPI().Components.Schemas.Map()["ExperimentMetricComparison"]
	comparisonSchema.Properties["interval"] = &huma.Schema{
		Type: huma.TypeObject, Nullable: true,
		OneOf: []*huma.Schema{comparisonSchema.Properties["interval"], {Type: "null"}},
	}

	huma.Get(api, "/api/health", s.humaGetHealth,
		func(o *huma.Operation) {
			o.OperationID = "get-health"
			o.Summary = "Get daemon health"
			o.Tags = []string{"daemon"}
		})

	huma.Get(api, "/api/doctor/agents", s.humaDoctorAgents,
		func(o *huma.Operation) {
			o.OperationID = "doctor-agents"
			o.Summary = "Report agent availability as the daemon sees it"
			o.Tags = []string{"daemon"}
		})

	huma.Get(api, "/api/kata/status", s.humaKataStatus,
		func(o *huma.Operation) {
			o.OperationID = "kata-status"
			o.Summary = "Report the daemon's Kata connection"
			o.Tags = []string{"kata"}
		})

	huma.Get(api, "/api/kata/issues", s.humaKataIssues,
		func(o *huma.Operation) {
			o.OperationID = "kata-list-issues"
			o.Summary = "List Kata issues through the daemon's connection"
			o.Tags = []string{"kata"}
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusBadGateway}
		})

	huma.Get(api, "/api/kata/issue", s.humaKataIssue,
		func(o *huma.Operation) {
			o.OperationID = "kata-show-issue"
			o.Summary = "Show one Kata issue through the daemon's connection"
			o.Tags = []string{"kata"}
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusBadGateway}
		})

	huma.Get(api, "/api/kata/publication", s.humaKataPublication,
		func(o *huma.Operation) {
			o.OperationID = "kata-publication"
			o.Summary = "Inspect finding publication"
			o.Tags = []string{"kata"}
			o.Errors = []int{400, 404, 409, 502}
		})

	huma.Post(api, "/api/kata/response", s.humaKataResponse,
		func(o *huma.Operation) {
			o.OperationID = "kata-response"
			o.MaxBodyBytes = -1
			o.Summary = "Reply to a Kata finding"
			o.Tags = []string{"kata"}
			o.Errors = []int{400, 404, 409, 502}
		})
	huma.Post(api, "/api/kata/publication", s.humaKataPublish,
		func(o *huma.Operation) {
			o.OperationID = "kata-publish"
			o.Summary = "Create or resume finding publication"
			o.Tags = []string{"kata"}
			o.Errors = []int{400, 404, 409, 502}
		})

	huma.Get(api, "/api/ping", s.humaPing,
		func(o *huma.Operation) {
			o.OperationID = "ping"
			o.Summary = "Get daemon liveness identity"
			o.Tags = []string{"daemon"}
		})

	huma.Post(api, "/api/shutdown", s.humaShutdown,
		func(o *huma.Operation) {
			o.OperationID = "shutdown"
			o.Summary = "Gracefully shut down the daemon"
			o.Tags = []string{"daemon"}
		})

	huma.Post(api, "/api/shutdown/interrupt", s.humaInterruptShutdown,
		func(o *huma.Operation) {
			o.OperationID = "interrupt-shutdown"
			o.Summary = "Interrupt running reviews and shut down the daemon"
			o.Tags = []string{"daemon"}
		})

	huma.Post(api, "/api/update/prepare", s.humaPrepareUpdate,
		func(o *huma.Operation) {
			o.OperationID = "prepare-update"
			o.Summary = "Prepare a leased update drain"
			o.Tags = []string{"daemon"}
			addUpdateDrainConflictResponse(api, o)
		})

	huma.Post(api, "/api/update/renew", s.humaRenewUpdate,
		func(o *huma.Operation) {
			o.OperationID = "renew-update"
			o.Summary = "Renew an update drain lease"
			o.Tags = []string{"daemon"}
			addUpdateDrainConflictResponse(api, o)
		})

	huma.Post(api, "/api/update/release", s.humaReleaseUpdate,
		func(o *huma.Operation) {
			o.OperationID = "release-update"
			o.Summary = "Release an update drain lease"
			o.Tags = []string{"daemon"}
			addUpdateDrainConflictResponse(api, o)
		})

	huma.Get(api, "/api/sync/status", s.humaSyncStatus,
		func(o *huma.Operation) {
			o.OperationID = "get-sync-status"
			o.Summary = "Get sync worker status"
			o.Tags = []string{"sync"}
		})

	huma.Get(api, "/api/activity", s.humaActivity,
		func(o *huma.Operation) {
			o.OperationID = "list-activity"
			o.Summary = "List recent daemon activity"
			o.Tags = []string{"daemon"}
		})

	huma.Post(api, "/api/post-commit/schedule", s.humaPostCommitSchedule,
		func(o *huma.Operation) {
			o.OperationID = "schedule-post-commit"
			o.Summary = "Schedule a pending post-commit batch after its quiet period"
			o.Tags = []string{"jobs"}
		})

	huma.Post(api, "/api/enqueue", s.humaEnqueue,
		func(o *huma.Operation) {
			o.OperationID = "enqueue-job"
			o.Summary = "Enqueue a daemon job"
			o.Tags = []string{"jobs"}
			o.DefaultStatus = 201
			o.SkipValidateBody = true
			o.MaxBodyBytes = -1
			o.Responses = jsonResponses(map[string]*huma.Schema{
				"200": enqueueSuccessSchema,
				"201": enqueueSuccessSchema,
				"400": errorSchema,
				"413": errorSchema,
				"500": errorSchema,
				"503": errorSchema,
			})
		})

	huma.Post(api, "/api/jobs/batch", s.humaBatchJobs,
		func(o *huma.Operation) {
			o.OperationID = "batch-jobs"
			o.Summary = "Fetch jobs with reviews by ID"
			o.Tags = []string{"jobs"}
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/repos/register", s.humaRegisterRepo,
		func(o *huma.Operation) {
			o.OperationID = "register-repo"
			o.Summary = "Register a repository"
			o.Tags = []string{"repos"}
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/job/update-branch", s.humaUpdateJobBranch,
		func(o *huma.Operation) {
			o.OperationID = "update-job-branch"
			o.Summary = "Update a job branch"
			o.Tags = []string{"jobs"}
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/remap", s.humaRemap,
		func(o *huma.Operation) {
			o.OperationID = "remap-jobs"
			o.Summary = "Remap jobs after git history rewrite"
			o.Tags = []string{"jobs"}
			o.SkipValidateBody = true
			o.MaxBodyBytes = 1 << 20
		})

	huma.Post(api, "/api/sync/now", s.humaSyncNow,
		func(o *huma.Operation) {
			o.OperationID = "sync-now"
			o.Summary = "Run an immediate sync"
			o.Tags = []string{"sync"}
		})

	huma.Post(api, "/api/tokens/backfill", s.humaBackfillTokens,
		func(o *huma.Operation) {
			o.OperationID = "backfill-tokens"
			o.Summary = "Backfill token usage from AgentsView payloads"
			o.Tags = []string{"jobs"}
			o.MaxBodyBytes = 10 << 20
			o.Responses = jsonResponses(map[string]*huma.Schema{
				"200": jsonSchema(api, backfill.TokenSummary{}),
				"400": errorSchema,
				"500": errorSchema,
			})
		})

	huma.Post(api, "/api/job/cancel", s.humaCancelJob,
		func(o *huma.Operation) {
			o.OperationID = "cancel-job"
			o.Summary = "Cancel a queued or running job"
			o.Tags = []string{"jobs"}
		})

	huma.Post(api, "/api/job/rerun", s.humaRerunJob,
		func(o *huma.Operation) {
			o.OperationID = "rerun-job"
			o.Summary = "Re-enqueue a completed or failed job"
			o.Tags = []string{"jobs"}
		})

	huma.Post(api, "/api/panel/enqueue", s.humaEnqueueSuppliedPanel,
		func(o *huma.Operation) {
			o.OperationID = "enqueue-supplied-panel"
			o.Summary = "Review a committed revision with caller-supplied panel prompts and policy"
			o.Tags = []string{"jobs"}
			o.DefaultStatus = 201
			o.MaxBodyBytes = -1
			o.Responses = jsonResponses(map[string]*huma.Schema{
				"201": jsonSchema(api, PanelEnqueueResponse{}),
				"400": errorSchema,
				"409": errorSchema,
				"410": errorSchema,
				"500": errorSchema,
			})
		})

	huma.Post(api, "/api/panel/synthesize", s.humaStartPanelSynthesis,
		func(o *huma.Operation) {
			o.OperationID = "start-panel-synthesis"
			o.Summary = "Start a held panel's synthesis after its voting members finish"
			o.Tags = []string{"jobs"}
		})

	huma.Post(api, "/api/review/migrate", s.humaMigrateReview,
		func(o *huma.Operation) {
			o.OperationID = "migrate-review"
			o.Summary = "Replace a legacy review with a validated structured document"
			o.Tags = []string{"reviews"}
		})

	huma.Post(api, "/api/review/close", s.humaCloseReview,
		func(o *huma.Operation) {
			o.OperationID = "close-review"
			o.Summary = "Close or reopen a review"
			o.Tags = []string{"reviews"}
			o.SkipValidateBody = true
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict}
		})

	huma.Post(api, "/api/rebuttal", s.humaRebuttal, func(o *huma.Operation) {
		o.OperationID = "rebuttal"
		o.Summary = "Re-evaluate one finding in the original agent session"
		o.DefaultStatus = 201
		o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict}
	})

	huma.Post(api, "/api/comment", s.humaAddComment,
		func(o *huma.Operation) {
			o.OperationID = "add-comment"
			o.Summary = "Add a comment to a job or commit"
			o.Tags = []string{"comments"}
			o.DefaultStatus = 201
			o.SkipValidateBody = true
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict}
		})

	huma.Post(api, "/api/job/fix", s.humaFixJob,
		func(o *huma.Operation) {
			o.OperationID = "create-fix-job"
			o.Summary = "Create a background fix job"
			o.Tags = []string{"jobs"}
			o.DefaultStatus = 201
			o.SkipValidateBody = true
			o.MaxBodyBytes = 50 << 20
			o.Responses = jsonResponses(map[string]*huma.Schema{
				"201": jobSchema,
				"400": errorSchema,
				"404": errorSchema,
				"500": errorSchema,
				"503": errorSchema,
			})
		})

	huma.Post(api, "/api/job/applied", s.humaMarkJobApplied,
		func(o *huma.Operation) {
			o.OperationID = "mark-job-applied"
			o.Summary = "Mark a fix job as applied"
			o.Tags = []string{"jobs"}
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/job/rebased", s.humaMarkJobRebased,
		func(o *huma.Operation) {
			o.OperationID = "mark-job-rebased"
			o.Summary = "Mark a fix job as rebased"
			o.Tags = []string{"jobs"}
			o.SkipValidateBody = true
		})

	huma.Get(api, "/api/job/output", s.humaJobOutput,
		func(o *huma.Operation) {
			o.OperationID = "get-job-output"
			o.Summary = "Get or stream in-memory job output"
			o.Tags = []string{"jobs"}
		})

	huma.Get(api, "/api/job/invocations", s.humaJobInvocations,
		func(o *huma.Operation) {
			o.OperationID = "get-job-invocations"
			o.Summary = "Get locally recorded agent invocations for a supplied review"
			o.Tags = []string{"jobs"}
		})

	huma.Get(api, "/api/job/log", s.humaJobLog,
		func(o *huma.Operation) {
			o.OperationID = "get-job-log"
			o.Summary = "Get raw job log bytes"
			o.Tags = []string{"jobs"}
		})

	huma.Get(api, "/api/job/patch", s.humaJobPatch,
		func(o *huma.Operation) {
			o.OperationID = "get-job-patch"
			o.Summary = "Get a stored fix patch"
			o.Tags = []string{"jobs"}
		})

	huma.Get(api, "/api/stream/events", s.humaStreamEvents,
		func(o *huma.Operation) {
			o.OperationID = "stream-events"
			o.Summary = "Stream daemon events"
			o.Tags = []string{"daemon"}
		})

	s.registerRepoManagementAPI(api)
	s.registerMaintenanceAPI(api)

	return api
}

func addUpdateDrainConflictResponse(api huma.API, operation *huma.Operation) {
	if operation.Responses == nil {
		operation.Responses = map[string]*huma.Response{}
	}
	operation.Responses["409"] = &huma.Response{
		Description: "Update drain conflict",
		Content: map[string]*huma.MediaType{
			"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
		},
	}
}

func (s *Server) registerAgentHookRoutes(mux *http.ServeMux) {
	cfg := humaConfig("roborev-agent-hook")
	cfg.OpenAPIPath = ""
	cfg.DocsPath = ""
	cfg.SchemasPath = ""
	api := humago.New(mux, cfg)
	s.registerAgentHookOperations(api)
}

func (s *Server) registerAgentHookOperations(api huma.API) {
	huma.Get(api, "/api/agent-hook/sessions", s.humaAgentHookSessions, func(o *huma.Operation) { o.OperationID = "list-agent-hook-sessions" })
	huma.Post(api, "/api/agent-hook/event", s.humaAgentHookEvent,
		func(o *huma.Operation) {
			o.MaxBodyBytes = -1
			o.OperationID = "record-agent-hook-event"
		})
	huma.Post(api, "/api/agent-hook/reset", s.humaAgentHookReset, func(o *huma.Operation) { o.OperationID = "reset-agent-hook-sessions" })
	huma.Post(api, "/api/agent-hook/fix-done", s.humaAgentHookFixDone, func(o *huma.Operation) { o.OperationID = "complete-agent-hook-fix" })
}

// OpenAPISpec returns the daemon OpenAPI document generated from the Huma
// route registry.
func OpenAPISpec() ([]byte, error) {
	mux := http.NewServeMux()
	api := (&Server{}).registerHumaAPI(mux)
	(&Server{}).registerBrowserRoutes(api)
	(&Server{}).registerAgentHookOperations(api)
	return json.Marshal(api.OpenAPI(), jsontext.WithIndent("  "))
}

// OpenAPISpecYAML returns the daemon OpenAPI document as YAML generated from
// the Huma route registry.
func OpenAPISpecYAML() ([]byte, error) {
	mux := http.NewServeMux()
	api := (&Server{}).registerHumaAPI(mux)
	(&Server{}).registerBrowserRoutes(api)
	(&Server{}).registerAgentHookOperations(api)
	return api.OpenAPI().YAML()
}

// OpenAPISpec30 returns a downgraded OpenAPI 3.0 document for generators that
// do not yet support Huma's default OpenAPI 3.1 output.
func OpenAPISpec30() ([]byte, error) {
	mux := http.NewServeMux()
	api := (&Server{}).registerHumaAPI(mux)
	(&Server{}).registerBrowserRoutes(api)
	(&Server{}).registerAgentHookOperations(api)
	spec, err := api.OpenAPI().Downgrade()
	if err != nil {
		return nil, err
	}
	var formatted any
	if err := json.Unmarshal(spec, &formatted); err != nil {
		return nil, err
	}
	return json.Marshal(formatted, jsontext.WithIndent("  "))
}

// OpenAPISpec30YAML returns a downgraded OpenAPI 3.0 document as YAML.
func OpenAPISpec30YAML() ([]byte, error) {
	mux := http.NewServeMux()
	api := (&Server{}).registerHumaAPI(mux)
	(&Server{}).registerBrowserRoutes(api)
	(&Server{}).registerAgentHookOperations(api)
	return api.OpenAPI().DowngradeYAML()
}

func jsonResponses(
	schemas map[string]*huma.Schema,
) map[string]*huma.Response {
	responses := make(map[string]*huma.Response, len(schemas))
	for status, schema := range schemas {
		responses[status] = &huma.Response{
			Description: "HTTP " + status + " response",
			Content: map[string]*huma.MediaType{
				"application/json": {Schema: schema},
			},
		}
	}
	return responses
}

func jsonSchema(api huma.API, value any) *huma.Schema {
	return api.OpenAPI().Components.Schemas.Schema(
		reflect.TypeOf(value), true, "",
	)
}

func oneOfJSONSchema(api huma.API, values ...any) *huma.Schema {
	schemas := make([]*huma.Schema, 0, len(values))
	for _, value := range values {
		schemas = append(schemas, jsonSchema(api, value))
	}
	return &huma.Schema{OneOf: schemas}
}
