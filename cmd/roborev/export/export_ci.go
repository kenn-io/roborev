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

type exportCIMetricsOpts struct {
	format string
	since  string
	until  string
	cursor string
	limit  int
	legacy bool
}

func exportCIMetricsCmd() *cobra.Command {
	var opts exportCIMetricsOpts
	cmd := &cobra.Command{
		Use:   "ci-metrics",
		Args:  cobra.NoArgs,
		Short: "Export finalized CI panel metrics as JSON",
		Long: strings.TrimSpace(`
Export finalized CI panel runs (terminal outcome, first-attempt and posting
timestamps, attempt count, and per-panel member/synthesis jobs) as a JSON
document, for external turnaround-time tracking.

Rows are ordered by posted_at, panel_id ascending. Use --cursor with the
next_cursor value from a previous export to resume strictly after that
position. --cursor cannot be used with --since; --until and --limit still
apply.

An empty --since or --until, or a --since later than --until, is an error.

A cursor that can no longer resume exits with code 3: it is from another
database, or its panel was removed or changed. Discard it and backfill with
--since. Other cursor errors exit 1.

Panels finalized before outcome persistence existed are backfilled at startup
from their retained jobs; rows whose jobs were deleted export with outcome
"unknown" and null first_attempt_at.

Use --legacy to export the frozen pre-panel CI era instead: review jobs
from before the database's first panel activity, grouped per
(repo, git_ref) into one wall-clock "pseudopanel" unit with outcome
"legacy_review" and pr_number 0. This is a one-time backfill source, not
an ongoing feed. Legacy cursors cannot be resumed against a non-legacy
export, or vice versa.`),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectEmptyExportCursor(cmd, opts.cursor); err != nil {
				return err
			}
			if err := rejectEmptyExportValues(cmd, "since", "until"); err != nil {
				return err
			}
			limitSet := cmd.Flags().Changed("limit")
			if err := validateExportCIMetricsOpts(opts, limitSet); err != nil {
				return cli.UsageError(cmd, err)
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			doc, err := fetchAllExportCIMetrics(lifecycle.GetDaemonEndpoint(), opts, limitSet)
			if err != nil {
				return exportCommandError(err)
			}
			enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  "))
			return json.MarshalEncode(enc, doc)
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "json", "output format")
	cmd.Flags().StringVar(&opts.since, "since", "", "inclusive posted_at lower bound (RFC3339 or YYYY-MM-DD)")
	cmd.Flags().StringVar(&opts.until, "until", "", "posted_at upper bound (RFC3339 exclusive; YYYY-MM-DD includes that UTC day)")
	cmd.Flags().StringVar(&opts.cursor, "cursor", "", "opaque next_cursor from a previous export; cannot be used with --since")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "maximum number of panels to emit")
	cmd.Flags().BoolVar(&opts.legacy, "legacy", false,
		"export the frozen pre-panel CI era (grouped review jobs) instead of panel runs; for one-time backfill")
	return cmd
}

// rejectEmptyExportCursor stops an explicit empty --cursor, such as one read
// from an empty checkpoint file, from exporting the full history.
func rejectEmptyExportCursor(cmd *cobra.Command, cursor string) error {
	if cursor == "" && cmd.Flags().Changed("cursor") {
		return errors.New("invalid export cursor: empty value")
	}
	return nil
}

func validateExportCIMetricsOpts(opts exportCIMetricsOpts, limitSet bool) error {
	if opts.format != "json" {
		return cli.InvalidValue(fmt.Errorf("unsupported export format %q", opts.format))
	}
	if limitSet && opts.limit <= 0 {
		return cli.InvalidValue(fmt.Errorf("--limit must be greater than 0"))
	}
	if opts.cursor != "" && opts.since != "" {
		return fmt.Errorf("--cursor cannot be used with --since; cursor already defines the resume position")
	}
	return nil
}

func fetchAllExportCIMetrics(ep daemonapi.DaemonEndpoint, opts exportCIMetricsOpts, limitSet bool) (*daemonapi.ExportCIMetricsDocument, error) {
	var out *daemonapi.ExportCIMetricsDocument
	cursor := opts.cursor
	remaining := opts.limit
	for {
		pageLimit := 0
		if limitSet {
			pageLimit = min(remaining, exportReviewsMaxPageSize)
		}
		page, err := fetchExportCIMetricsPage(ep, opts, cursor, pageLimit)
		if err != nil {
			return nil, exportPageError(err, out != nil)
		}
		if out == nil {
			copy := page
			copy.Panels = append([]reports.ExportCIPanel{}, page.Panels...)
			out = &copy
		} else {
			out.Panels = append(out.Panels, page.Panels...)
			out.Truncated = page.Truncated
			out.NextCursor = page.NextCursor
		}

		if limitSet {
			remaining -= len(page.Panels)
			if remaining <= 0 {
				break
			}
		}
		if !page.Truncated {
			break
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return nil, fmt.Errorf("daemon returned truncated export page without next cursor")
		}
		if len(page.Panels) == 0 {
			return nil, fmt.Errorf("daemon returned empty export page with next cursor")
		}
		cursor = *page.NextCursor
	}
	if out == nil {
		return nil, fmt.Errorf("daemon returned no export page")
	}
	if !limitSet {
		out.Truncated = false
	}
	return out, nil
}

func fetchExportCIMetricsPage(ep daemonapi.DaemonEndpoint, opts exportCIMetricsOpts, cursor string, limit int) (daemonapi.ExportCIMetricsDocument, error) {
	params := url.Values{}
	params.Set("format", opts.format)
	if opts.since != "" && cursor == "" {
		params.Set("since", opts.since)
	}
	if opts.until != "" {
		params.Set("until", opts.until)
	}
	if limit > 0 {
		params.Set("limit", strconv.Itoa(limit))
	}
	if cursor != "" {
		params.Set("cursor", cursor)
	}
	if opts.legacy {
		params.Set("legacy", "true")
	}

	resp, err := ep.APIClient(30*time.Second).ExportCiMetricsRaw(context.Background(), nil, roborevclient.WithQuery(params))
	if err != nil {
		return daemonapi.ExportCIMetricsDocument{}, fmt.Errorf("failed to connect to daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		if err := exportCursorResponseError(resp.StatusCode, resp.Status, strings.TrimSpace(string(body))); err != nil {
			return daemonapi.ExportCIMetricsDocument{}, err
		}
		return daemonapi.ExportCIMetricsDocument{}, fmt.Errorf("daemon returned %s: %s", resp.Status, strings.TrimSpace(string(body)))
	}
	var doc daemonapi.ExportCIMetricsDocument
	if err := json.UnmarshalRead(resp.Body, &doc); err != nil {
		return daemonapi.ExportCIMetricsDocument{}, fmt.Errorf("failed to parse export response: %w", err)
	}
	return doc, nil
}
