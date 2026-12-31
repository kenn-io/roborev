package service

import (
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"go.kenn.io/roborev/cmd/roborev/cli"
	"go.kenn.io/roborev/cmd/roborev/lifecycle"
	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemonapi"
)

var (
	uiEnsureDaemon        = ensureUIDaemon
	uiGetAnyRunningDaemon = lifecycle.GetAnyRunningDaemon
	uiListAllRuntimes     = daemonapi.ListAllRuntimes
	uiProbeDaemon         = daemonapi.ProbeDaemon
)

func UICmd() *cobra.Command {
	return &cobra.Command{
		Use:   "ui [job-id]",
		Short: "Open the Roborev browser UI",
		Args:  validateUIArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := uiEnsureDaemon(); err != nil {
				return err
			}
			runtimeInfo, err := uiRuntimeInfo()
			if err != nil {
				return fmt.Errorf("discover daemon: %w", err)
			}
			if runtimeInfo.WebOrigin == "" {
				return webUIDisabledError(runtimeInfo.WebDisabledReason)
			}
			target, err := uiURL(runtimeInfo.WebOrigin, runtimeInfo.WebBasePath, args)
			if err != nil {
				return err
			}
			fmt.Fprintf(cmd.OutOrStdout(), "Opening %s\n", target)
			if err := openBrowserURL(target); err != nil {
				return fmt.Errorf("could not open %s: %w; open this URL manually", target, err)
			}
			return nil
		},
	}
}

func webUIDisabledError(reason string) error {
	switch reason {
	case daemonapi.WebDisabledReasonMissingAssets:
		return fmt.Errorf("this roborev build has no embedded web assets; " +
			"reinstall from an official release (or build with 'make build'), then run 'roborev daemon restart'")
	case daemonapi.WebDisabledReasonConfig:
		return fmt.Errorf("the browser UI is disabled in config; " +
			"set enabled = true under [web] and run 'roborev daemon restart'")
	}
	return fmt.Errorf("the daemon browser listener is disabled")
}

func ensureUIDaemon() error {
	if lifecycle.ServerAddr == "" {
		return lifecycle.EnsureDaemon()
	}
	_, err := daemonapi.ProbeDaemon(lifecycle.GetDaemonEndpoint(), 2*time.Second)
	if err != nil {
		return fmt.Errorf("daemon error: %w", err)
	}
	return nil
}

func uiRuntimeInfo() (*daemonapi.RuntimeInfo, error) {
	if lifecycle.ServerAddr == "" {
		return uiGetAnyRunningDaemon()
	}
	selected := lifecycle.GetDaemonEndpoint()
	probe, err := uiProbeDaemon(selected, 2*time.Second)
	if err != nil {
		return nil, err
	}
	runtimes, err := uiListAllRuntimes()
	if err != nil {
		return nil, err
	}
	if probe.PID != 0 {
		for _, runtimeInfo := range runtimes {
			if runtimeInfo.PID == probe.PID {
				return runtimeInfo, nil
			}
		}
	} else {
		for _, runtimeInfo := range runtimes {
			if slices.Contains(runtimeInfo.Endpoints(), selected) {
				return runtimeInfo, nil
			}
		}
	}
	return nil, fmt.Errorf("browser metadata is unavailable for the selected daemon")
}

func validateUIArgs(_ *cobra.Command, args []string) error {
	if len(args) > 1 {
		return fmt.Errorf("accepts at most one job ID")
	}
	if len(args) == 1 {
		jobID, err := strconv.ParseInt(args[0], 10, 64)
		if err != nil || jobID <= 0 {
			return cli.InvalidValue(fmt.Errorf("job ID must be a positive integer"))
		}
	}
	return nil
}

func uiURL(origin, basePath string, args []string) (string, error) {
	path := "/reviews"
	if len(args) == 1 {
		path += "/" + args[0]
	}
	return browserURL(origin, basePath, path)
}

func browserURL(origin, basePath, internalPath string) (string, error) {
	parsed, err := url.Parse(origin)
	if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return "", fmt.Errorf("daemon published an invalid browser origin")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "http", "https":
	default:
		return "", fmt.Errorf("daemon published an invalid browser origin")
	}
	normalizedBasePath, err := config.NormalizeWebBasePath(basePath)
	if err != nil {
		return "", fmt.Errorf("daemon published an invalid browser base path: %w", err)
	}
	parsed.Path = normalizedBasePath + internalPath
	parsed.RawPath = ""
	return parsed.String(), nil
}

func browserRootURL(origin, basePath string) (string, error) {
	if basePath == "" {
		parsed, err := url.Parse(origin)
		if err != nil || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", fmt.Errorf("daemon published an invalid browser origin")
		}
		switch strings.ToLower(parsed.Scheme) {
		case "http", "https":
		default:
			return "", fmt.Errorf("daemon published an invalid browser origin")
		}
		return parsed.String(), nil
	}
	return browserURL(origin, basePath, "/")
}
