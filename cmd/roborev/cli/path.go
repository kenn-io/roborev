package cli

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
)

const (
	LegacyPathAnnotation  = "roborev.legacy-path"
	ReplacementAnnotation = "roborev.replacement"
)

func DirectCommand(parent *cobra.Command, name string) *cobra.Command {
	for _, child := range parent.Commands() {
		if child.Name() == name {
			return child
		}
	}
	return nil
}

// Stable identities keep telemetry and hook behavior independent of CLI layout.
func StableCommandPath(cmd *cobra.Command) string {
	var suffix []string
	for current := cmd; current != nil; current = current.Parent() {
		if path := current.Annotations[LegacyPathAnnotation]; path != "" {
			return strings.Join(append([]string{path}, suffix...), " ")
		}
		suffix = append([]string{current.Name()}, suffix...)
	}
	return cmd.CommandPath()
}

func LegacyCommandWarning(cmd *cobra.Command, args []string) {
	if IsHook(cmd) || BoolFlag(cmd, args, "quiet") {
		return
	}
	suffix := ""
	for current := cmd; current != nil; current = current.Parent() {
		if replacement := current.Annotations[ReplacementAnnotation]; replacement != "" {
			// Cobra's Deprecated field writes to stdout, corrupting JSON and
			// streamed output. Emit our migration notice on stderr after success.
			fmt.Fprintf(cmd.ErrOrStderr(), "Command %q is deprecated, use 'roborev %s%s' instead\n", strings.TrimPrefix(cmd.CommandPath(), "roborev "), replacement, suffix)
			return
		}
		suffix = " " + current.Name() + suffix
	}
}
