// Package export holds the export commands, which write review data as JSON.
package export

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/daemonapi"
	"go.kenn.io/roborev/internal/storage/reports"
	roborevclient "go.kenn.io/roborev/pkg/client"
)

const (
	exportReviewsMaxPageSize         = 5000
	exportReviewsCursorResetExitCode = 3
)

var (
	errExportCursorDatabaseReset = errors.New("export cursor database reset")
	errExportCursorStale         = errors.New("export cursor reset")
)

type exportReviewsOpts struct {
	format           string
	profile          string
	schemaVersionRaw string
	schemaVersion    int
	schemaVersionSet bool
	since            string
	until            string
	cursor           string
	closedOnly       bool
	updatedSince     string
	repo             string
	project          string
	limit            int
	// pageCap bounds each daemon request; withExportPageCap lowers it in tests.
	pageCap int
}

// exportReviewsOption adjusts the reviews export command before it runs.
type exportReviewsOption func(*exportReviewsOpts)

// withExportPageCap sets the largest page requested from the daemon.
func withExportPageCap(n int) exportReviewsOption {
	return func(opts *exportReviewsOpts) { opts.pageCap = n }
}

type exportReviewsRawPage struct {
	raw           map[string]jsontext.Value
	schemaVersion int
	databaseID    string
	profile       string
	truncated     bool
	nextCursor    *string
	reviews       []jsontext.Value
}

func ExportCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "export",
		Short: "Export roborev data",
	}
	cmd.AddCommand(exportReviewsCmd())
	cmd.AddCommand(exportCIMetricsCmd())
	cmd.AddCommand(exportCICostCmd())
	return cmd
}

func exportReviewsCmd(options ...exportReviewsOption) *cobra.Command {
	opts := exportReviewsOpts{pageCap: exportReviewsMaxPageSize}
	for _, option := range options {
		option(&opts)
	}
	cmd := &cobra.Command{
		Use:   "reviews",
		Args:  cobra.NoArgs,
		Short: "Export completed reviews as JSON",
		Long: strings.TrimSpace(`
Export completed reviews as a JSON document.

The content profile exports each review and subagent in two fields. document is
the stored JSON review document, the canonical form. content is the Markdown
rendering of it. Both are null in the metadata profile and for a review that
has no stored document.

Rows are ordered by completed_at, review_id ascending. Use --cursor with the
next_cursor value from a previous export to resume strictly after that position.
--cursor cannot be used with --since; --until, --limit, --profile, and filters
still apply. Every non-empty export includes next_cursor; truncated means more
matching rows are available immediately.

An empty --since, --until, --updated-since, --repo, or --project, or a --since
later than --until, is an error.

A cursor that can no longer resume exits with code 3: it is from another
database, or its review was rerun or removed. Discard it and backfill with
--since. Other cursor errors exit 1.

Reviews that complete late with completed_at before an already consumed cursor
position are not returned by cursor resume; consumers that need convergence
should use an overlapping window separately.

Each review reports closed and updated_at. updated_at advances when a review is
closed or reopened, but completed_at does not, so cursor resume never returns a
review again after its closed state changes. --updated-since is an inclusive
updated_at lower bound that works as a filter: it combines with --since,
--until, --cursor, --limit, --profile, and the other filters, and rows stay
ordered by completed_at. Consumers that track closed state should combine the
completed_at cursor pull with a separate --updated-since pull.

Use --schema-version to pin a specific export schema version (supported: 2).
Omitting --schema-version uses the connected daemon's current default; consumers
that require stability across upgrades should pass --schema-version explicitly.
Within a schema version, changes are strictly additive: existing fields are
never removed, renamed, or changed in type or nullability, and consumers should
ignore unknown fields. Export schema_version 2 emits structured document objects
in document version 3 with optional nit and unlikely flags. Historical
unstructured Markdown reviews use version 0.`),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.cursor == "" && cmd.Flags().Changed("cursor") {
				return errors.New("invalid export cursor: empty value")
			}
			if err := rejectEmptyExportValues(cmd, "since", "until", "updated-since", "repo", "project"); err != nil {
				return err
			}
			limitSet := cmd.Flags().Changed("limit")
			opts.schemaVersionSet = cmd.Flags().Changed("schema-version")
			if err := validateExportReviewsOpts(&opts, limitSet); err != nil {
				return cli.UsageError(cmd, err)
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			doc, err := fetchAllExportReviews(cmd.Context(), lifecycle.GetDaemonEndpoint(), opts, limitSet)
			if err != nil {
				return exportCommandError(err)
			}
			return writeExportReviewsDocument(cmd.OutOrStdout(), doc)
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "json", "output format")
	cmd.Flags().StringVar(&opts.profile, "profile", string(reports.ExportProfileContent), "export profile (content or metadata)")
	cmd.Flags().StringVar(
		&opts.schemaVersionRaw,
		"schema-version",
		"",
		fmt.Sprintf("export schema version (supported: %s; omit for daemon default %d)", daemonapi.FormatSupportedExportReviewsSchemaVersions(), daemonapi.ExportReviewsSchemaVersion),
	)
	cmd.Flags().StringVar(&opts.since, "since", "", "inclusive completed_at lower bound (RFC3339 or YYYY-MM-DD)")
	cmd.Flags().StringVar(&opts.until, "until", "", "completed_at upper bound (RFC3339 exclusive; YYYY-MM-DD includes that UTC day)")
	cmd.Flags().StringVar(&opts.cursor, "cursor", "", "opaque next_cursor from a previous export; resumes after that cursor and cannot be used with --since")
	cmd.Flags().BoolVar(&opts.closedOnly, "closed-only", false, "only include reviews marked closed")
	cmd.Flags().StringVar(&opts.updatedSince, "updated-since", "", "inclusive updated_at lower bound (RFC3339 or YYYY-MM-DD); a filter that combines with --cursor and the other flags")
	cmd.Flags().StringVar(&opts.repo, "repo", "", "repository as exported in repo, or its HTTPS, ssh://, or git@host:org/repo remote address")
	cmd.Flags().StringVar(&opts.project, "project", "", "exact project display-name filter")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "maximum number of top-level reviews to emit")
	return cmd
}

// rejectEmptyExportValues stops an explicit empty time bound or filter, such as
// one read from an unset shell variable, from widening the export.
func rejectEmptyExportValues(cmd *cobra.Command, names ...string) error {
	for _, name := range names {
		flag := cmd.Flags().Lookup(name)
		if flag.Changed && strings.TrimSpace(flag.Value.String()) == "" {
			return fmt.Errorf("invalid --%s: empty value", name)
		}
	}
	return nil
}

func validateExportReviewsOpts(opts *exportReviewsOpts, limitSet bool) error {
	if opts.format != "json" {
		return cli.InvalidValue(fmt.Errorf("unsupported export format %q", opts.format))
	}
	if opts.profile != string(reports.ExportProfileContent) &&
		opts.profile != string(reports.ExportProfileMetadata) {
		return cli.InvalidValue(fmt.Errorf("unsupported export profile %q", opts.profile))
	}
	if opts.schemaVersionSet {
		raw := opts.schemaVersionRaw
		if raw == "" || strings.TrimSpace(raw) != raw {
			return cli.InvalidValue(fmt.Errorf("invalid export schema version %q", raw))
		}
		v, err := strconv.Atoi(raw)
		if err != nil || v <= 0 {
			return cli.InvalidValue(fmt.Errorf("invalid export schema version %q (must be a positive integer)", raw))
		}
		// Let the connected daemon decide which positive schema versions it
		// supports so an older CLI can pin a newer daemon's version.
		opts.schemaVersion = v
	}
	if limitSet && opts.limit <= 0 {
		return cli.InvalidValue(fmt.Errorf("--limit must be greater than 0"))
	}
	if opts.cursor != "" && opts.since != "" {
		return fmt.Errorf("--cursor cannot be used with --since; cursor already defines the resume position")
	}
	return nil
}

func exportCursorResponseError(code int, status, body string) error {
	var cursorErr error
	switch code {
	case http.StatusConflict:
		cursorErr = errExportCursorDatabaseReset
	case http.StatusGone:
		cursorErr = errExportCursorStale
	default:
		return nil
	}
	return fmt.Errorf("%w: daemon returned %s: %s", cursorErr, status, body)
}

func exportPageError(err error, hasPreviousPage bool) error {
	if hasPreviousPage && errors.Is(err, errExportCursorStale) {
		// The rejected cursor belongs to this run, not the caller's saved cursor.
		return &cli.ExitError{Code: 1, Cause: fmt.Errorf("export page cursor rejected; retry the export: %w", err)}
	}
	return err
}

func exportCommandError(err error) error {
	if _, ok := errors.AsType[*cli.ExitError](err); !ok && (errors.Is(err, errExportCursorDatabaseReset) || errors.Is(err, errExportCursorStale)) {
		return &cli.ExitError{Code: exportReviewsCursorResetExitCode, Cause: err}
	}
	return err
}

func fetchAllExportReviews(ctx context.Context, ep daemonapi.DaemonEndpoint, opts exportReviewsOpts, limitSet bool) (map[string]jsontext.Value, error) {
	var out *exportReviewsRawPage
	cursor := opts.cursor
	remaining := opts.limit
	for {
		pageLimit := 0
		if limitSet {
			pageLimit = min(remaining, opts.pageCap)
		}
		page, err := fetchExportReviewsPage(ctx, ep, opts, cursor, pageLimit)
		if err != nil {
			return nil, exportPageError(err, out != nil)
		}
		if opts.schemaVersionSet && page.schemaVersion != opts.schemaVersion {
			return nil, cli.InvalidValue(fmt.Errorf(
				"daemon returned export schema_version %d, requested %d",
				page.schemaVersion, opts.schemaVersion,
			))
		}
		if out == nil {
			copied := page
			copied.reviews = append([]jsontext.Value{}, page.reviews...)
			out = &copied
		} else {
			if page.schemaVersion != out.schemaVersion {
				return nil, cli.InvalidValue(fmt.Errorf(
					"daemon changed export schema_version mid-export from %d to %d",
					out.schemaVersion, page.schemaVersion,
				))
			}
			if page.databaseID != out.databaseID {
				return nil, fmt.Errorf(
					"%w: daemon changed export database_id mid-export from %q to %q",
					errExportCursorDatabaseReset, out.databaseID, page.databaseID,
				)
			}
			if page.profile != out.profile {
				return nil, fmt.Errorf(
					"daemon changed export profile mid-export from %q to %q",
					out.profile, page.profile,
				)
			}
			out.reviews = append(out.reviews, page.reviews...)
			out.truncated = page.truncated
			if len(page.reviews) > 0 {
				out.nextCursor = page.nextCursor
			}
		}

		if limitSet {
			remaining -= len(page.reviews)
			if remaining <= 0 {
				break
			}
		}
		if !page.truncated {
			break
		}
		if page.nextCursor == nil || *page.nextCursor == "" {
			return nil, fmt.Errorf("daemon returned truncated export page without next cursor")
		}
		if len(page.reviews) == 0 {
			return nil, fmt.Errorf("daemon returned empty export page with next cursor")
		}
		cursor = *page.nextCursor
	}
	if out == nil {
		return nil, fmt.Errorf("daemon returned no export page")
	}
	if !limitSet {
		out.truncated = false
	}

	// Strip Huma's transport-level $schema URL (bound to local daemon host/port)
	// while keeping all export fields and unknown additive fields.
	delete(out.raw, "$schema")

	rawReviews, err := json.Marshal(out.reviews)
	if err != nil {
		return nil, fmt.Errorf("encode export reviews: %w", err)
	}
	rawTruncated, err := json.Marshal(out.truncated)
	if err != nil {
		return nil, fmt.Errorf("encode export truncated flag: %w", err)
	}
	rawNextCursor, err := json.Marshal(out.nextCursor)
	if err != nil {
		return nil, fmt.Errorf("encode export next_cursor: %w", err)
	}
	out.raw["reviews"] = jsontext.Value(rawReviews)
	out.raw["truncated"] = jsontext.Value(rawTruncated)
	out.raw["next_cursor"] = jsontext.Value(rawNextCursor)
	return out.raw, nil
}

func isDaemonSchemaVersionError(bodyText string) bool {
	detail := bodyText
	var problem struct {
		Detail string `json:"detail"`
	}
	if json.Unmarshal([]byte(bodyText), &problem) == nil && problem.Detail != "" {
		detail = problem.Detail
	}
	return strings.HasPrefix(detail, "invalid export schema_version") ||
		strings.HasPrefix(detail, "unsupported export schema_version") ||
		strings.HasPrefix(detail, "duplicate export schema_version")
}

func fetchExportReviewsPage(ctx context.Context, ep daemonapi.DaemonEndpoint, opts exportReviewsOpts, cursor string, limit int) (exportReviewsRawPage, error) {
	params := url.Values{}
	params.Set("format", opts.format)
	params.Set("profile", opts.profile)
	if opts.schemaVersionSet {
		params.Set("schema_version", strconv.Itoa(opts.schemaVersion))
	}
	if opts.since != "" && cursor == "" {
		params.Set("since", opts.since)
	}
	if opts.until != "" {
		params.Set("until", opts.until)
	}
	if opts.closedOnly {
		params.Set("closed_only", "true")
	}
	if opts.updatedSince != "" {
		params.Set("updated_since", opts.updatedSince)
	}
	if opts.repo != "" {
		params.Set("repo", opts.repo)
	}
	if opts.project != "" {
		params.Set("project", opts.project)
	}
	if limit > 0 {
		params.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		params.Set("cursor", cursor)
	}

	resp, err := ep.APIClient(30*time.Second).ExportReviewsRaw(ctx, nil, roborevclient.WithQuery(params))
	if err != nil {
		return exportReviewsRawPage{}, fmt.Errorf("failed to connect to daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		bodyText := strings.TrimSpace(string(body))
		if err := exportCursorResponseError(resp.StatusCode, resp.Status, bodyText); err != nil {
			return exportReviewsRawPage{}, err
		}
		if opts.schemaVersionSet && resp.StatusCode == http.StatusBadRequest && isDaemonSchemaVersionError(bodyText) {
			return exportReviewsRawPage{}, cli.InvalidValue(fmt.Errorf("daemon returned %s: %s", resp.Status, bodyText))
		}
		return exportReviewsRawPage{}, fmt.Errorf("daemon returned %s: %s", resp.Status, bodyText)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return exportReviewsRawPage{}, fmt.Errorf("failed to read export response: %w", err)
	}

	// Preserve raw JSON values and unknown additive fields on the envelope,
	// reviews, subagents, and nested documents without strict struct decoding.
	var raw map[string]jsontext.Value
	if err := json.Unmarshal(body, &raw); err != nil {
		return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response: %w", err)
	}
	if raw == nil {
		return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response: expected JSON object")
	}

	page := exportReviewsRawPage{
		raw:     raw,
		reviews: []jsontext.Value{},
	}
	if v, ok := raw["schema_version"]; ok {
		if err := json.Unmarshal(v, &page.schemaVersion); err != nil {
			return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response schema_version: %w", err)
		}
	}
	if v, ok := raw["database_id"]; ok {
		if err := json.Unmarshal(v, &page.databaseID); err != nil {
			return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response database_id: %w", err)
		}
	}
	if v, ok := raw["profile"]; ok {
		if err := json.Unmarshal(v, &page.profile); err != nil {
			return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response profile: %w", err)
		}
	}
	if v, ok := raw["truncated"]; ok {
		if err := json.Unmarshal(v, &page.truncated); err != nil {
			return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response truncated: %w", err)
		}
	}
	if v, ok := raw["next_cursor"]; ok {
		if err := json.Unmarshal(v, &page.nextCursor); err != nil {
			return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response next_cursor: %w", err)
		}
	}
	if v, ok := raw["reviews"]; ok {
		var reviews []jsontext.Value
		if err := json.Unmarshal(v, &reviews); err != nil {
			return exportReviewsRawPage{}, fmt.Errorf("failed to parse export response reviews: %w", err)
		}
		if reviews != nil {
			page.reviews = reviews
		}
	}
	return page, nil
}

var exportReviewsHeaderKeyOrder = []string{
	"schema_version",
	"tool",
	"tool_version",
	"generated_at",
	"database_id",
	"profile",
	"window",
	"truncated",
	"next_cursor",
	"reviews",
}

func writeExportReviewsDocument(w io.Writer, raw map[string]jsontext.Value) error {
	enc := jsontext.NewEncoder(w, jsontext.WithIndent("  "))
	if err := enc.WriteToken(jsontext.BeginObject); err != nil {
		return err
	}
	written := make(map[string]struct{}, len(exportReviewsHeaderKeyOrder))
	for _, key := range exportReviewsHeaderKeyOrder {
		val, ok := raw[key]
		if !ok {
			continue
		}
		written[key] = struct{}{}
		if err := enc.WriteToken(jsontext.String(key)); err != nil {
			return err
		}
		if err := enc.WriteValue(val); err != nil {
			return err
		}
	}
	var extraKeys []string
	for key := range raw {
		if _, ok := written[key]; !ok {
			extraKeys = append(extraKeys, key)
		}
	}
	slices.Sort(extraKeys)
	for _, key := range extraKeys {
		if err := enc.WriteToken(jsontext.String(key)); err != nil {
			return err
		}
		if err := enc.WriteValue(raw[key]); err != nil {
			return err
		}
	}
	return enc.WriteToken(jsontext.EndObject)
}
