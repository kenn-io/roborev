package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"go.kenn.io/kit/pathresolve"

	"go.kenn.io/roborev/internal/agent/launch"
	"go.kenn.io/roborev/internal/procutil"
)

// capabilityProbeKey identifies the executable and invocation used by a probe.
// Resolve symlinks so package-manager upgrades invalidate cached capabilities
// even when the command name and the target's size and modtime stay the same.
// Keep the unresolved invocation path too: a dispatcher reached through
// several symlinks can pick its backend, and so its flags, by invocation name.
type capabilityProbeKey struct {
	invocation string
	path       string
	size       int64
	modTime    int64
	args       string
}

type helpProbeEntry struct {
	output     string
	exitedZero bool
	err        error
}

// helpProbeCache caches raw --help output per (invocation, resolved
// executable, args).
// An unresolved executable never reuses or populates the cache.
var helpProbeCache sync.Map

func capabilityCacheKey(command string, args ...string) capabilityProbeKey {
	invocation, err := resolveExecutable(command)
	if err != nil {
		return capabilityProbeKey{}
	}
	invocation, err = filepath.Abs(invocation)
	if err != nil {
		return capabilityProbeKey{}
	}
	path, err := pathresolve.EvalSymlinks(invocation)
	if err != nil {
		return capabilityProbeKey{}
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return capabilityProbeKey{}
	}
	info, err := os.Stat(path)
	if err != nil {
		return capabilityProbeKey{}
	}
	return capabilityProbeKey{
		invocation: invocation,
		path:       path,
		size:       info.Size(),
		modTime:    info.ModTime().UnixNano(),
		args:       strings.Join(args, "\x00"),
	}
}

// probeHelpOutput runs command with args and caches its result keyed by the
// invocation, resolved executable identity, and args. Exit-0 output is always
// cached. Each caller decides whether to store or reuse failed help output.
func probeHelpOutput(ctx context.Context, command string, args []string, cacheFailure func(output string) bool) (string, bool, error) {
	key := capabilityCacheKey(command, args...)
	if key.path != "" {
		if cached, ok := helpProbeCache.Load(key); ok {
			entry := cached.(helpProbeEntry)
			if entry.exitedZero || (cacheFailure != nil && cacheFailure(entry.output)) {
				return entry.output, entry.exitedZero, entry.err
			}
		}
	}
	cmd := procutil.CommandContext(ctx, command, args...)
	launch.ConfigureCapabilityProbe(ctx, cmd)
	output, err := cmd.CombinedOutput()
	outStr := string(output)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return outStr, false, ctxErr
		}
		if cacheFailure != nil && cacheFailure(outStr) && key.path != "" {
			helpProbeCache.Store(key, helpProbeEntry{output: outStr, err: err})
		}
		return outStr, false, err
	}
	if key.path != "" {
		helpProbeCache.Store(key, helpProbeEntry{output: outStr, exitedZero: true})
	}
	return outStr, true, nil
}

// probeHelpFlag reports whether command's help output for args contains flag.
// A non-zero exit that still printed flag counts as supported; otherwise an
// error is returned.
func probeHelpFlag(ctx context.Context, command string, args []string, flag string) (bool, error) {
	out, _, err := probeHelpOutput(ctx, command, args, func(out string) bool {
		return strings.Contains(out, flag)
	})
	supported := strings.Contains(out, flag)
	if err != nil && !supported {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, fmt.Errorf("check %s %s: %w: %s", command, strings.Join(args, " "), err, out)
	}
	return supported, nil
}

// probeHelpFlagStrict reports whether command exits 0 with args and emits flag.
// Non-context failures are cached as unsupported.
func probeHelpFlagStrict(ctx context.Context, command string, args []string, flag string) (bool, error) {
	out, exitedZero, err := probeHelpOutput(ctx, command, args, func(string) bool { return true })
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return false, ctxErr
		}
		return false, nil
	}
	return exitedZero && strings.Contains(out, flag), nil
}
