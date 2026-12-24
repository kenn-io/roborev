// Package cli holds what every roborev command shares: exit errors and how they
// are shown, command identity, and client config loading.
package cli

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"

	"go.kenn.io/roborev/internal/daemonapi"
)

const HelpOnlyAnnotation = "roborev.help-only"

func helpHint(cmd *cobra.Command) string {
	return fmt.Sprintf("run '%s --help' for usage and examples", cmd.CommandPath())
}

func commandError(cmd *cobra.Command, err error, code int, kind string) error {
	if err == nil {
		return nil
	}
	if exit, ok := errors.AsType[*ExitError](err); ok {
		if exit.Cause == nil || exit.Silent || exit.Hint != "" {
			return err
		}
		return &ExitError{Code: exit.Code, Cause: err, Kind: exit.Kind, Hint: helpHint(cmd)}
	}
	return &ExitError{Code: code, Cause: err, Kind: kind, Hint: helpHint(cmd)}
}

func ValidationError(cmd *cobra.Command, err error) error {
	return commandError(cmd, err, 4, "validation")
}

func InvalidValue(err error) error {
	return &ExitError{Code: 4, Cause: err, Kind: "validation"}
}

func WithHint(err error, hint string) error {
	if err == nil {
		return nil
	}
	result := &ExitError{Code: 1, Cause: err, Kind: "runtime", Hint: hint}
	if exit, ok := errors.AsType[*ExitError](err); ok {
		if exit.Cause == nil || exit.Silent || exit.Hint != "" {
			return err
		}
		result.Code, result.Kind = exit.Code, exit.Kind
	}
	return result
}

func IsHook(cmd *cobra.Command) bool {
	switch StableCommandPath(cmd) {
	case "roborev post-commit", "roborev agent-hook run", "roborev agent-hook fix-done":
		return true
	}
	return false
}

// ConfigureErrors wraps invocation validation, not command implementations.
// Runtime errors are given a fallback hint by the single renderer below.
func ConfigureErrors(root *cobra.Command) {
	root.SetFlagErrorFunc(func(cmd *cobra.Command, err error) error {
		if IsHook(cmd) {
			return err
		}
		return UsageError(cmd, err)
	})
	helpGroups := make(map[*cobra.Command]bool)
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		if !IsHook(cmd) {
			if cmd.Parent() == root && cmd.Name() == "help" {
				cmd.Run = nil
				cmd.RunE = func(cmd *cobra.Command, args []string) error {
					target, rest, err := root.Find(args)
					if target == nil {
						target = root
					}
					if err != nil {
						return UsageError(target, err)
					}
					if len(rest) != 0 {
						return UsageError(target, fmt.Errorf("unknown command %q for %q", rest[0], target.CommandPath()))
					}
					target.InitDefaultHelpFlag()
					return target.Help()
				}
			}
			// Cobra otherwise treats a misspelled group child as successful help.
			if cmd != root && !cmd.Runnable() && cmd.HasSubCommands() {
				helpGroups[cmd] = true
				// Command discovery must distinguish these help wrappers from
				// parents that perform real work as well as having subcommands.
				if cmd.Annotations == nil {
					cmd.Annotations = make(map[string]string)
				}
				cmd.Annotations[HelpOnlyAnnotation] = "true"
				cmd.Args = func(cmd *cobra.Command, args []string) error {
					if len(args) != 0 {
						return fmt.Errorf("unknown command %q for %q", args[0], cmd.CommandPath())
					}
					return nil
				}
				cmd.RunE = func(cmd *cobra.Command, _ []string) error { return cmd.Help() }
			}
			validate := cmd.Args
			if validate != nil {
				cmd.Args = func(cmd *cobra.Command, args []string) error { return UsageError(cmd, validate(cmd, args)) }
			}
		}
		for _, child := range cmd.Commands() {
			walk(child)
		}
	}
	walk(root)
	original := root.PersistentPreRunE
	root.PersistentPreRunE = func(cmd *cobra.Command, args []string) error {
		if helpGroups[cmd] {
			return nil
		}
		if !IsHook(cmd) {
			if err := cmd.ValidateRequiredFlags(); err != nil {
				return UsageError(cmd, err)
			}
			if err := cmd.ValidateFlagGroups(); err != nil {
				return UsageError(cmd, err)
			}
		}
		if original != nil {
			return original(cmd, args)
		}
		return nil
	}
}

// Execute is also the integration-test entry point, including real Cobra
// parsing, output routing and the exit status used by main.
func Execute(root *cobra.Command, args []string) int {
	root.SetArgs(args)
	selected, _, findErr := root.Find(args)
	if selected == nil {
		selected = root
	}
	var diagnostics bytes.Buffer
	if BoolFlag(selected, args, "json") {
		oldLifecycle, oldWarning := LifecycleOut, WarningOut
		LifecycleOut, WarningOut = &diagnostics, &diagnostics
		defer func() { LifecycleOut, WarningOut = oldLifecycle, oldWarning }()
	}
	cmd, err := root.ExecuteC()
	if cmd == nil {
		cmd = selected
	}
	if err == nil {
		LegacyCommandWarning(cmd, args)
		_, _ = io.Copy(root.ErrOrStderr(), &diagnostics)
		return 0
	}
	if findErr != nil {
		// Cobra registers its hidden shell-completion command during ExecuteC,
		// so an initial Find failure must not prevent successful completion.
		err = UsageError(cmd, err)
	}
	return RenderError(cmd, args, err)
}

func RenderError(cmd *cobra.Command, args []string, err error) int {
	if err == nil {
		return 0
	}
	code, kind, hint := 1, "runtime", helpHint(cmd)
	if exit, ok := errors.AsType[*ExitError](err); ok {
		code = exit.Code
		if exit.Cause == nil || exit.Silent {
			return code
		}
		if exit.Kind != "" {
			kind = exit.Kind
		}
		if exit.Hint != "" {
			hint = exit.Hint
		} else if exit.NoHelp {
			hint = ""
		}
	}
	if IsHook(cmd) {
		// These hook failures were brief Cobra diagnostics before shared
		// rendering. Only post-commit suppresses its returned errors.
		if StableCommandPath(cmd) != "roborev post-commit" {
			fmt.Fprintln(cmd.ErrOrStderr(), "Error:", err)
		}
		return code
	}
	quiet := BoolFlag(cmd, args, "quiet")
	if quiet || (hint == helpHint(cmd) && errors.Is(err, daemonapi.ErrDaemonAccessDenied)) {
		hint = ""
	}
	if BoolFlag(cmd, args, "json") {
		envelope := struct {
			Error struct {
				Code     string `json:"code"`
				Message  string `json:"message"`
				Hint     string `json:"hint"`
				ExitCode int    `json:"exit_code"`
			} `json:"error"`
		}{}
		envelope.Error.Code, envelope.Error.Message = kind, strings.ToValidUTF8(err.Error(), "\uFFFD")
		envelope.Error.Hint, envelope.Error.ExitCode = strings.ToValidUTF8(hint, "\uFFFD"), code
		_ = json.MarshalWrite(cmd.ErrOrStderr(), envelope)
		fmt.Fprintln(cmd.ErrOrStderr())
		return code
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "Error:", err)
	if hint != "" {
		label := "hint:"
		if BoolFlag(cmd, args, "agent") {
			label = "Hint:"
		}
		fmt.Fprintln(cmd.ErrOrStderr(), label, hint)
	}
	return code
}

// BoolFlag also reads selectors after a flag-parse failure. Only flags
// actually owned by this command count: provider --agent strings are not modes.
// Respect -- and values of other flags so a prompt "--json" is still a prompt.
func BoolFlag(cmd *cobra.Command, args []string, name string) bool {
	lookup := func(name string) *pflag.Flag {
		if flag := cmd.Flags().Lookup(name); flag != nil {
			return flag
		}
		return cmd.InheritedFlags().Lookup(name)
	}
	flag := lookup(name)
	if flag == nil || flag.Value.Type() != "bool" {
		return false
	}
	value, _ := strconv.ParseBool(flag.DefValue)
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			break
		}
		if strings.HasPrefix(arg, "--") {
			key, raw, hasValue := strings.Cut(arg[2:], "=")
			f := lookup(key)
			if f == nil {
				continue
			}
			if key == name {
				if !hasValue {
					value = true
				} else if parsed, err := strconv.ParseBool(raw); err == nil {
					value = parsed
				}
			}
			if !hasValue && f.NoOptDefVal == "" {
				i++
			}
			continue
		}
		if strings.HasPrefix(arg, "-") && arg != "-" {
			for j := 1; j < len(arg); j++ {
				f := cmd.Flags().ShorthandLookup(string(arg[j]))
				if f == nil {
					f = cmd.InheritedFlags().ShorthandLookup(string(arg[j]))
				}
				if f == nil {
					continue
				}
				if f.Name == name {
					value = true
					if j+1 < len(arg) && arg[j+1] == '=' {
						if parsed, err := strconv.ParseBool(arg[j+2:]); err == nil {
							value = parsed
						}
						break
					}
				}
				if f.NoOptDefVal == "" {
					if j == len(arg)-1 {
						i++
					}
					break
				}
			}
		}
	}
	return value
}

// LifecycleOut keeps daemon diagnostics separate from command and protocol output.
var LifecycleOut io.Writer = os.Stderr

// WarningOut follows lifecycle diagnostics when JSON errors are buffered.
var WarningOut io.Writer

// WarningWriter returns WarningOut when set, otherwise fallback.
func WarningWriter(fallback io.Writer) io.Writer {
	if WarningOut != nil {
		return WarningOut
	}
	return fallback
}

// ExitError carries a process status and optional CLI recovery metadata.
// A cause-less result or an explicitly silent result has already been displayed.
type ExitError struct {
	Code   int
	Cause  error
	Hint   string
	Kind   string
	Silent bool
	NoHelp bool
}

func (e *ExitError) Error() string {
	if e.Cause != nil {
		return e.Cause.Error()
	}
	return fmt.Sprintf("exit code %d", e.Code)
}

func (e *ExitError) Unwrap() error { return e.Cause }

// SilentExit returns an ExitError and silences cobra's error output for
// the given command. Use when the caller has already printed any user-
// facing message and just needs the process to exit with a specific code.
// Must only be called from a single-threaded context (RunE, post-join code),
// not from goroutines that share cmd.
func SilentExit(cmd *cobra.Command, code int) error {
	cmd.SilenceErrors = true
	return &ExitError{Code: code, Silent: true}
}

// SilenceIfExit silences cobra's error output for cmd when err is an
// *ExitError, then returns err unchanged. Use at top-level RunE return
// points whose error may have originated in concurrent code that could
// not safely mutate cmd itself.
func SilenceIfExit(cmd *cobra.Command, err error) error {
	if exit, ok := errors.AsType[*ExitError](err); ok && (exit.Cause == nil || exit.Silent) {
		cmd.SilenceErrors = true
	}
	return err
}

// UsageError marks missing arguments and conflicting options as invocation errors.
// Typed validation failures keep their own status when passed through this helper.
func UsageError(cmd *cobra.Command, err error) error {
	cmd.SilenceUsage = true
	return commandError(cmd, err, 2, "usage")
}

// QuietExit prepares a --quiet command's error for return. It silences
// the usage block (so an upstream UsageError doesn't print a help wall
// in quiet mode) and wraps plain errors in *ExitError{code: 1} so the
// process exits non-zero, but it does NOT silence cobra's "Error: ..."
// line — runtime failures (daemon down, bad git ref, polling errors)
// should still tell the user what went wrong. Verdict-based exits use
// the bare *ExitError sentinel; their callers silence cobra separately
// via SilenceIfExit because that path has already shown the review
// output (or chose not to in quiet mode).
func QuietExit(cmd *cobra.Command, err error) error {
	if err == nil {
		return nil
	}
	cmd.SilenceUsage = true
	if _, ok := errors.AsType[*ExitError](err); ok {
		return err
	}
	return &ExitError{Code: 1, Cause: err}
}
