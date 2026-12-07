package main

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"strings"
	"unicode"
	"uuid"

	oapiruntime "github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"github.com/spf13/cobra"

	"go.kenn.io/roborev/internal/daemon"
	"go.kenn.io/roborev/internal/kata"
	"go.kenn.io/roborev/pkg/client/generated"
)

func kataResponseCmd() *cobra.Command {
	var project, destination, key, body, teammate string
	kinds := map[string]*string{}
	cmd := &cobra.Command{Use: "comment ISSUE", Short: "Reply to a published Kata finding", Args: cobra.ExactArgs(1)}
	for _, kind := range []string{"reply", "confirm", "refute", "supersede"} {
		value := new(string)
		kinds[kind] = value
		cmd.Flags().StringVar(value, kind, "", "reply kind and target comment UID or c: handle")
	}
	cmd.Flags().StringVarP(&body, "message", "m", "", "reply text or evidence")
	cmd.Flags().StringVar(&project, "project", "", "Kata project")
	cmd.Flags().StringVar(&destination, "destination-id", "", "expected destination from show or a previous attempt")
	cmd.Flags().StringVar(&key, "idempotency-key", "", "opaque key for retrying this reply")
	cmd.Flags().StringVar(&teammate, "expected-teammate", "", "expected teammate from a previous attempt")
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		kind, target := "", ""
		for name, value := range kinds {
			if cmd.Flags().Changed(name) {
				if kind != "" || *value == "" {
					return validationErr(cmd, errors.New("select exactly one nonempty reply target"))
				}
				kind, target = name, *value
			}
		}
		if kind == "" {
			return validationErr(cmd, errors.New("select exactly one reply kind"))
		}
		if cmd.Flags().Changed("destination-id") && destination == "" {
			return validationErr(cmd, errors.New("destination-id must not be empty"))
		}
		if !cmd.Flags().Changed("idempotency-key") {
			key = uuid.New().String()
		}
		ref := args[0]
		if name, _, qualified := strings.Cut(ref, "#"); qualified && project != "" && name != project {
			return validationErr(cmd, errors.New("conflicting project selectors"))
		}
		if err := ensureDaemon(); err != nil {
			return fmt.Errorf("connect to daemon: %w", err)
		}
		ep := getDaemonEndpoint()
		api := ep.APIClient(0)
		query := &generated.KataShowIssueQuery{Ref: ref}
		if project != "" {
			query.Project = &project
		}
		issue, err := api.KataShowIssue(cmd.Context(), &generated.KataShowIssueRequestOptions{Query: query})
		if err != nil {
			return kataResponseError("read Kata issue", err)
		}
		if issue.UID == nil || *issue.UID == "" || issue.Project == nil || *issue.Project == "" || issue.DestinationID == nil || *issue.DestinationID == "" || issue.ReplyTeammate == nil || *issue.ReplyTeammate == "" || issue.CommentsComplete == nil || !*issue.CommentsComplete {
			return errors.New("kata issue lacks complete publication identity or comments; inspect the issue and its thread before retrying")
		}
		if destination != "" && destination != *issue.DestinationID {
			return errors.New("kata destination changed")
		}
		if cmd.Flags().Changed("expected-teammate") && teammate != *issue.ReplyTeammate {
			return errors.New("kata teammate changed; inspect the thread before retrying")
		}
		teammate = *issue.ReplyTeammate
		uids := make([]string, 0, len(issue.Comments))
		for _, comment := range issue.Comments {
			uids = append(uids, comment.UID)
		}
		selected, err := kata.SelectPublicationTarget(uids, target)
		if err != nil {
			return err
		}
		var assignments []string
		escape := func(value string) string {
			return kataRetryEscape(value, &assignments)
		}
		server := ""
		if serverAddr != "" {
			server = " --server " + escape(ep.ConfigAddr())
		}
		retry := fmt.Sprintf("roborev%s kata comment %s --project %s --destination-id %s --expected-teammate %s --%s %s --idempotency-key %s -m %s", server, escape(*issue.UID), escape(*issue.Project), escape(*issue.DestinationID), escape(teammate), kind, escape(selected), escape(key), escape(body))
		if len(assignments) > 0 {
			retry = "( " + strings.Join(assignments, "; ") + "; " + retry + " )"
		}
		retry = kataRetryPowerShellModePrefix(retry, runtime.GOOS == "windows")
		instructions := fmt.Sprintf("Issue: %s\nTarget: %s\nKind: %s\nKey: %s\nDestination: %s\nProject: %s\nTeammate: %s\nRetry: %s\n", sanitizeKataSingleLine(*issue.UID), sanitizeKataSingleLine(selected), kind, sanitizeKataSingleLine(key), sanitizeKataSingleLine(*issue.DestinationID), sanitizeKataSingleLine(*issue.Project), sanitizeKataSingleLine(teammate), retry)
		n, err := io.WriteString(cmd.OutOrStdout(), instructions)
		if err == nil && n != len(instructions) {
			err = io.ErrShortWrite
		}
		if err != nil {
			return fmt.Errorf("write retry instructions: %w", err)
		}
		request := generated.KataResponseRequest{Project: *issue.Project, DestinationID: *issue.DestinationID, IssueUID: *issue.UID, TargetUID: selected, Kind: kind, Body: body, IdempotencyKey: key, Teammate: teammate}
		receipt, err := api.KataResponse(cmd.Context(), &generated.KataResponseRequestOptions{Body: &request})
		if err != nil {
			return kataResponseError("send Kata reply", err)
		}
		_, err = fmt.Fprintf(cmd.OutOrStdout(), "Comment: %s\nAuthor: %s\nTeammate: %s\nChanged: %t\n", sanitizeKataSingleLine(receipt.UID), sanitizeKataSingleLine(receipt.Author), sanitizeKataSingleLine(receipt.Teammate), receipt.Changed)
		if err == nil && receipt.EditedAt != nil {
			_, err = fmt.Fprintf(cmd.OutOrStdout(), "Current body (edited):\n%s\n", sanitizeSearchExcerpt(receipt.Body))
		}
		return err
	}
	return cmd
}

func kataRetryPowerShellModePrefix(command string, windows bool) string {
	if !windows {
		return command
	}
	// The retry arguments use the Win32 escaping required by PowerShell's
	// Legacy native argument mode. Select that mode explicitly so the same
	// pasted command also behaves consistently in modern PowerShell, whose
	// Standard mode otherwise preserves those escaping backslashes literally.
	return "$PSNativeCommandArgumentPassing = 'Legacy'; " + command
}

func kataResponseError(action string, err error) error {
	// A daemon without the route answers with a plain 404 the client cannot
	// decode; a structured 404 is a missing issue, project, or target.
	if decode, ok := errors.AsType[*oapiruntime.ResponseDecodeError](err); ok && decode.StatusCode == http.StatusNotFound {
		return errors.New("daemon does not support Kata replies; restart it")
	}
	wrapped := daemonRequestError(action, err)
	if problem, ok := errors.AsType[generated.ErrorModel](err); ok && problem.Status != nil && *problem.Status == http.StatusNotFound {
		wrapped = fmt.Errorf("%w: %w", kata.ErrNotFound, wrapped)
	}
	return kataTerminalError{wrapped}
}

// kataTerminalError retains error identity while removing producer terminal controls.
type kataTerminalError struct{ error }

func (e kataTerminalError) Error() string { return sanitizeKataSingleLine(e.error.Error()) }
func (e kataTerminalError) Unwrap() error { return e.error }

func kataUnsafeDisplayRune(r rune) bool {
	return unicode.IsControl(r) || r == '\u061c' || r == '\u200e' || r == '\u200f' || (r >= '\u202a' && r <= '\u202e') || (r >= '\u2066' && r <= '\u2069') || r == '\u2028' || r == '\u2029'
}

func sanitizeKataSingleLine(value string) string {
	return strings.Map(func(r rune) rune {
		if kataUnsafeDisplayRune(r) {
			return -1
		}
		return r
	}, sanitizeSearchSingleLine(value))
}

// kataRetryEscape keeps control characters out of terminal output while
// preserving the exact argument when the retry is pasted into a shell.
func kataRetryEscape(value string, assignments *[]string) string {
	return kataRetryEscapeForOS(value, assignments, runtime.GOOS == "windows")
}

func kataRetryEscapeForOS(value string, assignments *[]string, windows bool) string {
	if !strings.ContainsFunc(value, kataUnsafeDisplayRune) {
		return kataRetryShellEscape(value, windows)
	}
	if windows {
		var parts []string
		var plain strings.Builder
		flush := func() {
			if plain.Len() > 0 {
				parts = append(parts, kataRetryShellEscape(plain.String(), true))
				plain.Reset()
			}
		}
		for _, r := range value {
			if kataUnsafeDisplayRune(r) {
				flush()
				parts = append(parts, fmt.Sprintf("[string][char]%d", r))
			} else {
				plain.WriteRune(r)
			}
		}
		flush()
		return "(" + strings.Join(parts, "+") + ")"
	}
	var encoded strings.Builder
	for _, b := range []byte(value) {
		if b >= ' ' && b <= '~' && b != '\'' && b != '\\' {
			encoded.WriteByte(b)
		} else {
			fmt.Fprintf(&encoded, "\\0%03o", b)
		}
	}
	name := fmt.Sprintf("roborev_arg_%d", len(*assignments))
	*assignments = append(*assignments, fmt.Sprintf("%s=$(printf '%%bX' '%s')", name, encoded.String()))
	return `"${` + name + `%X}"`
}

func kataRetryShellEscape(value string, windows bool) string {
	if windows {
		value = strings.NewReplacer(
			"'", "''",
			"‘", "‘‘",
			"’", "’’",
			"‚", "‚‚",
			"‛", "‛‛",
		).Replace(value)
		// Windows PowerShell 5.1 and Legacy argument mode reconstruct a
		// command line before invoking native programs. The Win32 argument
		// parser treats an unescaped double quote as syntax, even when the
		// PowerShell expression used single quotes. Escape each quote for that
		// parser, doubling the preceding backslash run as required to preserve
		// both the backslashes and the literal quote.
		var escaped strings.Builder
		for i := 0; i < len(value); {
			if value[i] == '\\' {
				start := i
				for i < len(value) && value[i] == '\\' {
					i++
				}
				if i < len(value) && value[i] == '"' {
					escaped.WriteString(strings.Repeat("\\", 2*(i-start)+1))
					escaped.WriteByte('"')
					i++
				} else {
					escaped.WriteString(value[start:i])
				}
				continue
			}
			if value[i] == '"' {
				escaped.WriteString(`\"`)
				i++
				continue
			}
			escaped.WriteByte(value[i])
			i++
		}
		value = escaped.String()
		return "'" + value + "'"
	}
	return daemon.ShellEscape(value)
}
