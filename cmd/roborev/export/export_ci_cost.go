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

type exportCICostOpts struct {
	format string
	since  string
	until  string
	cursor string
	limit  int
	legacy bool
}

func exportCICostCmd() *cobra.Command {
	var opts exportCICostOpts
	cmd := &cobra.Command{
		Use:   "ci-costs",
		Args:  cobra.NoArgs,
		Short: "Export job-level CI costs as JSON",
		Long: strings.TrimSpace(`
Export cost-eligible CI jobs as a JSON document for external cost reporting.
Successful, failed, and canceled attempts are included when an agent ran;
jobs without usable pricing remain in the export with cost_usd set to null.

Rows are ordered by finished_at and job_id for stable pagination. A fresh
export over an overlapping window returns current pricing, allowing an
idempotent consumer to pick up late prices. Use --cursor with the next_cursor
value from a previous export. The cursor retains the original time bounds and
cannot be used with --since or --until.

An empty --since or --until, or a --since later than --until, is an error.

A cursor that can no longer resume exits with code 3: it is from another
database, or its job was rerun or removed. Discard it and backfill with
--since. Other cursor errors exit 1.

Use --legacy to export eligible jobs from the frozen pre-panel CI era. The
same structural grouping used by ci-metrics identifies historical CI units.
Legacy cursors cannot be resumed against a regular export, or vice versa.`),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := rejectEmptyExportCursor(cmd, opts.cursor); err != nil {
				return err
			}
			if err := rejectEmptyExportValues(cmd, "since", "until"); err != nil {
				return err
			}
			limitSet := cmd.Flags().Changed("limit")
			if err := validateExportCICostOpts(opts, limitSet); err != nil {
				return cli.UsageError(cmd, err)
			}
			if err := lifecycle.EnsureDaemon(); err != nil {
				return fmt.Errorf("connect to daemon: %w", err)
			}

			doc, err := fetchAllExportCICosts(lifecycle.GetDaemonEndpoint(), opts, limitSet)
			if err != nil {
				return exportCommandError(err)
			}
			enc := jsontext.NewEncoder(cmd.OutOrStdout(), jsontext.WithIndent("  "))
			return json.MarshalEncode(enc, doc)
		},
	}
	cmd.Flags().StringVar(&opts.format, "format", "json", "output format")
	cmd.Flags().StringVar(&opts.since, "since", "", "inclusive finished_at lower bound (RFC3339 or YYYY-MM-DD)")
	cmd.Flags().StringVar(&opts.until, "until", "", "finished_at upper bound (RFC3339 exclusive; YYYY-MM-DD includes that UTC day)")
	cmd.Flags().StringVar(&opts.cursor, "cursor", "", "opaque next_cursor from a previous export; cannot be used with time bounds")
	cmd.Flags().IntVar(&opts.limit, "limit", 0, "maximum number of jobs to emit")
	cmd.Flags().BoolVar(&opts.legacy, "legacy", false,
		"export structurally identified pre-panel CI jobs; for one-time backfill")
	return cmd
}

func validateExportCICostOpts(opts exportCICostOpts, limitSet bool) error {
	if opts.format != "json" {
		return cli.InvalidValue(fmt.Errorf("unsupported export format %q", opts.format))
	}
	if limitSet && opts.limit <= 0 {
		return cli.InvalidValue(errors.New("--limit must be greater than 0"))
	}
	if opts.cursor != "" && (opts.since != "" || opts.until != "") {
		return errors.New("--cursor cannot be used with --since or --until; cursor already defines the export window")
	}
	return nil
}

func fetchAllExportCICosts(
	ep daemonapi.DaemonEndpoint, opts exportCICostOpts, limitSet bool,
) (*daemonapi.ExportCICostDocument, error) {
	var out *daemonapi.ExportCICostDocument
	cursor := opts.cursor
	remaining := opts.limit
	for {
		pageLimit := 0
		if limitSet {
			pageLimit = min(remaining, exportReviewsMaxPageSize)
		}
		page, err := fetchExportCICostPage(ep, opts, cursor, pageLimit)
		if err != nil {
			return nil, exportPageError(err, out != nil)
		}
		if out == nil {
			copy := page
			copy.Jobs = append([]reports.ExportCICostJob{}, page.Jobs...)
			out = &copy
		} else {
			out.Jobs = append(out.Jobs, page.Jobs...)
			out.Truncated = page.Truncated
			out.NextCursor = page.NextCursor
		}

		if limitSet {
			remaining -= len(page.Jobs)
			if remaining <= 0 {
				break
			}
		}
		if !page.Truncated {
			break
		}
		if page.NextCursor == nil || *page.NextCursor == "" {
			return nil, errors.New("daemon returned truncated export page without next cursor")
		}
		if len(page.Jobs) == 0 {
			return nil, errors.New("daemon returned empty truncated export page with next cursor")
		}
		cursor = *page.NextCursor
	}
	if out == nil {
		return nil, errors.New("daemon returned no export page")
	}
	if !limitSet {
		out.Truncated = false
	}
	return out, nil
}

func fetchExportCICostPage(
	ep daemonapi.DaemonEndpoint, opts exportCICostOpts, cursor string, limit int,
) (daemonapi.ExportCICostDocument, error) {
	params := url.Values{}
	params.Set("format", opts.format)
	if opts.since != "" && cursor == "" {
		params.Set("since", opts.since)
	}
	if opts.until != "" && cursor == "" {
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

	resp, err := ep.APIClient(30*time.Second).ExportCiCostsRaw(context.Background(), nil, roborevclient.WithQuery(params))
	if err != nil {
		return daemonapi.ExportCICostDocument{}, fmt.Errorf("failed to connect to daemon: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(resp.Body)
		if err := exportCursorResponseError(resp.StatusCode, resp.Status, strings.TrimSpace(string(body))); err != nil {
			return daemonapi.ExportCICostDocument{}, err
		}
		return daemonapi.ExportCICostDocument{}, fmt.Errorf("daemon returned %s: %s",
			resp.Status, strings.TrimSpace(string(body)))
	}
	var doc daemonapi.ExportCICostDocument
	if err := json.UnmarshalRead(resp.Body, &doc); err != nil {
		return daemonapi.ExportCICostDocument{}, fmt.Errorf("failed to parse export response: %w", err)
	}
	return doc, nil
}
