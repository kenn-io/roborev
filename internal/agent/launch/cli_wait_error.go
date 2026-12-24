package launch

import (
	"fmt"
	"strings"
)

type DetailedCLIWaitErrorOptions struct {
	AgentName      string
	Stderr         string
	FallbackOutput string
	FallbackLabel  string
	PartialOutput  string
}

func FormatStreamingCLIWaitError(agentName string, runResult StreamingCLIResult, stderr string) error {
	if runResult.ParseErr != nil {
		return fmt.Errorf("%s failed: %w (parse error: %w)\nstderr: %s", agentName, runResult.WaitErr, runResult.ParseErr, stderr)
	}
	return fmt.Errorf("%s failed: %w\nstderr: %s", agentName, runResult.WaitErr, stderr)
}

func FormatDetailedCLIWaitError(runResult StreamingCLIResult, opts DetailedCLIWaitErrorOptions) error {
	var detail strings.Builder
	fmt.Fprintf(&detail, "%s failed", opts.AgentName)

	if runResult.ParseErr != nil {
		fmt.Fprintf(&detail, "\nstream: %v", runResult.ParseErr)
	}
	if opts.Stderr != "" {
		fmt.Fprintf(&detail, "\nstderr: %s", opts.Stderr)
	} else if opts.FallbackOutput != "" {
		fmt.Fprintf(&detail, "\n%s: %s", opts.FallbackLabel, opts.FallbackOutput)
	}
	if partial := opts.PartialOutput; partial != "" {
		fmt.Fprintf(&detail, "\npartial output: %s", partial)
	}

	return fmt.Errorf("%s: %w", detail.String(), runResult.WaitErr)
}
