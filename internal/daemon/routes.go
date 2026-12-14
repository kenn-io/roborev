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
	cursorConflict := problemResponse(api, "409", "Cursor database_id does not match this local database")
	problemDefault := problemResponse(api, "default", "Error")
	drainConflict := problemResponse(api, "409", "Update drain conflict")
	// Browser projections supply this presentation field; loopback jobs omit it.
	api.OpenAPI().Components.Schemas.Map()["ReviewJob"].Properties["readable"] = &huma.Schema{Type: "boolean"}
	huma.Post(api, "/api/goal-review", s.humaGoalGate, op("goal-review", "Review Superpowers intent and a proposed Kata graph edit", "reviews"),
		func(o *huma.Operation) {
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

	huma.Get(api, "/api/jobs", s.humaListJobs, op("list-jobs", "List review jobs", "jobs"))

	huma.Get(api, "/api/review", s.humaGetReview, op("get-review", "Get a review by job ID or SHA", "reviews"))

	huma.Get(api, "/api/search", s.humaSearchReviews, op("searchReviews", "Search completed review history", "Reviews"),
		func(o *huma.Operation) {
			o.Errors = []int{http.StatusBadRequest, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable}
			// Search validates parameters in the handler so all client mistakes
			// retain this endpoint's stable HTTP 400 contract. The input types and
			// tags still describe the exact generated OpenAPI schema.
			o.SkipValidateParams = true
		})

	huma.Get(api, "/api/ui/review-projection", s.humaGetReviewProjection, op("get-review-projection", "Get a versioned read-only review projection", "web-ui"))

	huma.Get(api, "/api/ui/analytics", s.humaGetWebAnalytics, op("get-web-analytics", "Get a coherent SQLite analytics snapshot", "web-ui"))

	huma.Post(api, "/api/ui/agents/recheck", s.humaRecheckAgents, op("recheck-web-agents", "Recheck local review agent availability", "web-ui"),
		func(o *huma.Operation) {
			o.Errors = []int{http.StatusForbidden, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout}
		})

	huma.Get(api, "/api/ui/repositories", s.humaGetWebRepositories, op("get-web-repositories", "List repositories and whether their automatic reviews are paused", "web-ui"))
	huma.Post(api, "/api/ui/repositories", s.humaAddWebRepository, op("add-web-repository", "Install hooks in a checkout and add it for automatic reviews", "web-ui"))
	huma.Post(api, "/api/ui/repositories/paused", s.humaSetWebRepositoryPaused, op("set-web-repository-paused", "Pause or resume automatic reviews for a repository", "web-ui"))
	huma.Post(api, "/api/ui/repositories/remove", s.humaRemoveWebRepository, op("remove-web-repository", "Stop automatic reviews for a repository and hide it, keeping its reviews", "web-ui"))

	huma.Post(api, "/api/ui/repositories/review", s.humaReviewWebRepository, op("review-web-repository", "Review the latest commit in a watched repository", "web-ui"))

	huma.Get(api, "/api/ui/settings", s.humaGetWebSettings, op("get-web-settings", "Get global review settings", "web-ui"))
	huma.Put(api, "/api/ui/settings", s.humaPutWebSettings, op("put-web-settings", "Save global review settings", "web-ui"))

	huma.Get(api, "/api/export/reviews", s.humaExportReviews, op("export-reviews", "Export completed reviews", "reviews"),
		func(o *huma.Operation) {
			// Validate query parameter constraints in humaExportReviews so
			// invalid or unsupported schema_version values consistently return
			// HTTP 400. Because SkipValidateParams applies to the entire
			// operation, every parameter constraint must be enforced in the
			// handler rather than relying on OpenAPI schema tags.
			o.SkipValidateParams = true
		},
		problemResponse(api, "400", "Invalid or unsupported export parameter (including schema_version, format, profile, time bounds, or cursor)"),
		cursorConflict, problemDefault)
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

	huma.Get(api, "/api/export/ci-metrics", s.humaExportCIMetrics, op("export-ci-metrics", "Export finalized CI panel metrics", "reviews"),
		cursorConflict, problemDefault)

	huma.Get(api, "/api/export/ci-costs", s.humaExportCICosts, op("export-ci-costs", "Export job-level CI costs", "reviews"),
		cursorConflict, problemDefault)

	// /api/job/output is registered as a plain HandleFunc
	// (not Huma) because its stream=1 mode uses NDJSON
	// streaming which doesn't fit Huma's typed response model.

	huma.Get(api, "/api/comments", s.humaListComments, op("list-comments", "List comments for a job or commit", "comments"))

	huma.Get(api, "/api/repos", s.humaListRepos, op("list-repos", "List repos with job counts", "repos"))

	huma.Get(api, "/api/repos/resolve", s.humaResolveRepo, op("resolve-repo", "Resolve whether a path belongs to a tracked repo", "repos"))

	huma.Post(api, "/api/agent-hook/snooze", s.humaSetAgentHookSnooze, op("set-agent-hook-snooze", "Set or clear an agent-hook workspace snooze", "agent-hook"))

	huma.Get(api, "/api/branches", s.humaListBranches, op("list-branches", "List branches with job counts", "repos"))

	huma.Get(api, "/api/status", s.humaGetStatus, op("get-status", "Get daemon status", "daemon"))

	huma.Get(api, "/api/releases", s.humaListReleases, op("list-releases", "List recent Roborev release notes", "daemon"))

	huma.Post(api, "/api/queue/pause", s.humaPauseQueue, op("pause-queue", "Pause queue processing", "daemon"))

	huma.Post(api, "/api/queue/unpause", s.humaUnpauseQueue, op("unpause-queue", "Resume queue processing", "daemon"))

	huma.Get(api, "/api/summary", s.humaGetSummary, op("get-summary", "Get review summary statistics", "daemon"))

	huma.Get(api, "/api/cost", s.humaGetCost, op("get-cost", "Get aggregate review cost", "daemon"))

	huma.Get(api, "/api/experiments/{id}/report", s.humaGetExperimentReport, op("get-experiment-report", "Compare enrolled experiment arms", "experiments"),
		func(o *huma.Operation) {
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

	huma.Get(api, "/api/health", s.humaGetHealth, op("get-health", "Get daemon health", "daemon"))

	huma.Get(api, "/api/doctor/agents", s.humaDoctorAgents, op("doctor-agents", "Report agent availability as the daemon sees it", "daemon"))

	huma.Get(api, "/api/ping", s.humaPing, op("ping", "Get daemon liveness identity", "daemon"))

	huma.Post(api, "/api/shutdown", s.humaShutdown, op("shutdown", "Gracefully shut down the daemon", "daemon"))

	huma.Post(api, "/api/shutdown/interrupt", s.humaInterruptShutdown, op("interrupt-shutdown", "Interrupt running reviews and shut down the daemon", "daemon"))

	huma.Post(api, "/api/update/prepare", s.humaPrepareUpdate, op("prepare-update", "Prepare a leased update drain", "daemon"), drainConflict)

	huma.Post(api, "/api/update/renew", s.humaRenewUpdate, op("renew-update", "Renew an update drain lease", "daemon"), drainConflict)

	huma.Post(api, "/api/update/release", s.humaReleaseUpdate, op("release-update", "Release an update drain lease", "daemon"), drainConflict)

	huma.Get(api, "/api/sync/status", s.humaSyncStatus, op("get-sync-status", "Get sync worker status", "sync"))

	huma.Get(api, "/api/activity", s.humaActivity, op("list-activity", "List recent daemon activity", "daemon"))

	huma.Post(api, "/api/post-commit/schedule", s.humaPostCommitSchedule, op("schedule-post-commit", "Schedule a pending post-commit batch after its quiet period", "jobs"))

	huma.Post(api, "/api/goal-finding/submit", s.humaGoalFindingSubmit, func(o *huma.Operation) {
		o.OperationID = "submit-goal-finding"
		o.Summary = "Enqueue a goal review with a previewed finding thread"
		o.Tags = []string{"jobs"}
		o.SkipValidateBody = true
		o.Responses = jsonResponses(map[string]*huma.Schema{"201": jsonSchema(api, EnqueueCreatedResponse{}), "400": errorSchema, "403": errorSchema, "409": errorSchema})
	})
	huma.Post(api, "/api/goal-finding/preview", s.humaGoalFindingPreview, func(o *huma.Operation) {
		o.OperationID = "preview-goal-finding"
		o.Summary = "Preview a goal review finding thread"
		o.Tags = []string{"jobs"}
		o.SkipValidateBody = true
		o.Responses = jsonResponses(map[string]*huma.Schema{"200": jsonSchema(api, KataFindingPreviewResponse{}), "400": errorSchema, "403": errorSchema})
	})
	huma.Post(api, "/api/enqueue", s.humaEnqueue, op("enqueue-job", "Enqueue a daemon job", "jobs"),
		func(o *huma.Operation) {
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

	huma.Post(api, "/api/jobs/batch", s.humaBatchJobs, op("batch-jobs", "Fetch jobs with reviews by ID", "jobs"),
		func(o *huma.Operation) {
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/repos/register", s.humaRegisterRepo, op("register-repo", "Register a repository", "repos"),
		func(o *huma.Operation) {
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/job/update-branch", s.humaUpdateJobBranch, op("update-job-branch", "Update a job branch", "jobs"),
		func(o *huma.Operation) {
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/remap", s.humaRemap, op("remap-jobs", "Remap jobs after git history rewrite", "jobs"),
		func(o *huma.Operation) {
			o.SkipValidateBody = true
			o.MaxBodyBytes = 1 << 20
		})

	huma.Post(api, "/api/sync/now", s.humaSyncNow, op("sync-now", "Run an immediate sync", "sync"))

	huma.Post(api, "/api/tokens/backfill", s.humaBackfillTokens, op("backfill-tokens", "Backfill token usage from AgentsView payloads", "jobs"),
		func(o *huma.Operation) {
			o.MaxBodyBytes = 10 << 20
			o.Responses = jsonResponses(map[string]*huma.Schema{
				"200": jsonSchema(api, backfill.TokenSummary{}),
				"400": errorSchema,
				"500": errorSchema,
			})
		})

	huma.Post(api, "/api/job/cancel", s.humaCancelJob, op("cancel-job", "Cancel a queued or running job", "jobs"))

	huma.Post(api, "/api/job/rerun", s.humaRerunJob, op("rerun-job", "Re-enqueue a completed or failed job", "jobs"))

	huma.Post(api, "/api/panel/enqueue", s.humaEnqueueSuppliedPanel, op("enqueue-supplied-panel", "Review a committed revision with caller-supplied panel prompts and policy", "jobs"),
		func(o *huma.Operation) {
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

	huma.Post(api, "/api/panel/synthesize", s.humaStartPanelSynthesis, op("start-panel-synthesis", "Start a held panel's synthesis after its voting members finish", "jobs"))

	huma.Post(api, "/api/review/migrate", s.humaMigrateReview, op("migrate-review", "Replace a legacy review with a validated structured document", "reviews"))

	huma.Post(api, "/api/review/close", s.humaCloseReview, op("close-review", "Close or reopen a review", "reviews"),
		func(o *huma.Operation) {
			o.SkipValidateBody = true
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict}
		})

	huma.Post(api, "/api/rebuttal", s.humaRebuttal, op("rebuttal", "Re-evaluate one finding in the original agent session"),
		func(o *huma.Operation) {
			o.DefaultStatus = 201
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict}
		})

	huma.Post(api, "/api/comment", s.humaAddComment, op("add-comment", "Add a comment to a job or commit", "comments"),
		func(o *huma.Operation) {
			o.DefaultStatus = 201
			o.SkipValidateBody = true
			o.Errors = []int{http.StatusBadRequest, http.StatusNotFound, http.StatusConflict}
		})

	huma.Post(api, "/api/job/fix", s.humaFixJob, op("create-fix-job", "Create a background fix job", "jobs"),
		func(o *huma.Operation) {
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

	huma.Post(api, "/api/job/applied", s.humaMarkJobApplied, op("mark-job-applied", "Mark a fix job as applied", "jobs"),
		func(o *huma.Operation) {
			o.SkipValidateBody = true
		})

	huma.Post(api, "/api/job/rebased", s.humaMarkJobRebased, op("mark-job-rebased", "Mark a fix job as rebased", "jobs"),
		func(o *huma.Operation) {
			o.SkipValidateBody = true
		})

	huma.Get(api, "/api/job/output", s.humaJobOutput, op("get-job-output", "Get or stream in-memory job output", "jobs"))

	huma.Get(api, "/api/job/invocations", s.humaJobInvocations, op("get-job-invocations", "Get locally recorded agent invocations for a supplied review", "jobs"))

	huma.Get(api, "/api/job/log", s.humaJobLog, op("get-job-log", "Get raw job log bytes", "jobs"))

	huma.Get(api, "/api/job/patch", s.humaJobPatch, op("get-job-patch", "Get a stored fix patch", "jobs"))

	huma.Get(api, "/api/stream/events", s.humaStreamEvents, op("stream-events", "Stream daemon events", "daemon"))

	s.registerRepoManagementAPI(api)
	s.registerMaintenanceAPI(api)
	s.registerKataAPI(api)

	return api
}

// op sets the identity every operation declares in the OpenAPI document.
func op(id, summary string, tags ...string) func(*huma.Operation) {
	return func(o *huma.Operation) {
		o.OperationID, o.Summary, o.Tags = id, summary, tags
	}
}

// problemResponse documents a problem+json response for status.
func problemResponse(api huma.API, status, description string) func(*huma.Operation) {
	return func(o *huma.Operation) {
		if o.Responses == nil {
			o.Responses = map[string]*huma.Response{}
		}
		o.Responses[status] = &huma.Response{
			Description: description,
			Content: map[string]*huma.MediaType{
				"application/problem+json": {Schema: jsonSchema(api, huma.ErrorModel{})},
			},
		}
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

// specAPI registers every route on a throwaway mux, for its OpenAPI document.
func specAPI() huma.API {
	s := &Server{}
	api := s.registerHumaAPI(http.NewServeMux())
	s.registerBrowserRoutes(api)
	s.registerAgentHookOperations(api)
	return api
}

// OpenAPISpec returns the daemon OpenAPI document generated from the Huma
// route registry.
func OpenAPISpec() ([]byte, error) {
	return json.Marshal(specAPI().OpenAPI(), jsontext.WithIndent("  "))
}

// OpenAPISpecYAML returns the daemon OpenAPI document as YAML generated from
// the Huma route registry.
func OpenAPISpecYAML() ([]byte, error) {
	return specAPI().OpenAPI().YAML()
}

// OpenAPISpec30 returns a downgraded OpenAPI 3.0 document for generators that
// do not yet support Huma's default OpenAPI 3.1 output.
func OpenAPISpec30() ([]byte, error) {
	spec, err := specAPI().OpenAPI().Downgrade()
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
	return specAPI().OpenAPI().DowngradeYAML()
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
