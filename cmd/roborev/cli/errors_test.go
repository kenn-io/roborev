package cli

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/quick"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUsageErrorPreservesCause(t *testing.T) {
	assert := assert.New(t)
	property := func(message string) bool {
		cause := errors.New(message)
		cmd := &cobra.Command{Use: "list"}
		err := UsageError(cmd, cause)
		var exit *ExitError
		require.ErrorAs(t, err, &exit, "message=%q", message)
		return assert.Equal(2, exit.Code) &&
			assert.ErrorIs(err, cause) &&
			assert.Equal(message, err.Error()) &&
			assert.True(cmd.SilenceUsage)
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

// Empty messages are valid causes too.
func TestUsageErrorEmptyMessage(t *testing.T) {
	cause := errors.New("")
	err := UsageError(&cobra.Command{Use: "list"}, cause)
	var exit *ExitError
	require.ErrorAs(t, err, &exit)
	assert.Equal(t, 2, exit.Code)
	assert.Empty(t, err.Error())
	assert.ErrorIs(t, err, cause)
}

func TestCLIErrorModeSelectors(t *testing.T) {
	for _, tc := range []struct {
		args []string
		json bool
	}{
		{[]string{"--bogus", "--json"}, true},
		{[]string{"--json", "--bogus"}, true},
		{[]string{"--json", "--json=false"}, false},
		{[]string{"--json=false", "--json"}, true},
		{[]string{"--json=true"}, true},
		{[]string{"--json=invalid"}, false},
		{[]string{"--", "--json"}, false},
		{[]string{"--prompt", "--json"}, false},
		{[]string{"-p", "--json"}, false},
		{[]string{"-vp--json"}, false},
		{[]string{"--prompt=--json"}, false},
		{[]string{"--prompt", "data", "--json"}, true},
	} {
		t.Run(strings.Join(tc.args, " "), func(t *testing.T) {
			cmd := &cobra.Command{Use: "example"}
			cmd.Flags().Bool("json", false, "")
			cmd.Flags().BoolP("verbose", "v", false, "")
			cmd.Flags().StringP("prompt", "p", "", "")
			assert.Equal(t, tc.json, BoolFlag(cmd, tc.args, "json"))
		})
	}
}

func TestCLIErrorSilenceAndFormats(t *testing.T) {
	for _, tc := range []struct {
		name   string
		args   []string
		err    error
		code   int
		want   string
		absent string
	}{
		{"runtime", nil, errors.New("failed"), 1, "hint: run 'example --help'", "Usage:"},
		{"agent", []string{"--agent"}, errors.New("failed"), 1, "Hint:", "hint:"},
		{"quiet", []string{"--quiet"}, InvalidValue(errors.New("invalid")), 4, "Error: invalid", "hint:"},
		{"verdict", nil, &ExitError{Code: 1}, 1, "", "Error:"},
		{"diagnostics already printed", []string{"--json"}, &ExitError{Code: 1, Silent: true}, 1, "", "error"},
		{"export reset", nil, &ExitError{Code: 3, Cause: errors.New("reset cursor")}, 3, "Error: reset cursor", "Usage:"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cmd := &cobra.Command{Use: "example"}
			cmd.Flags().Bool("json", false, "")
			cmd.Flags().Bool("agent", false, "")
			cmd.Flags().Bool("quiet", false, "")
			var stderr strings.Builder
			cmd.SetErr(&stderr)
			assert.Equal(t, tc.code, RenderError(cmd, tc.args, tc.err))
			assert.Contains(t, stderr.String(), tc.want)
			assert.NotContains(t, stderr.String(), tc.absent)
		})
	}
	t.Run("provider agent is not output mode", func(t *testing.T) {
		cmd := &cobra.Command{Use: "review"}
		cmd.Flags().String("agent", "", "")
		var stderr strings.Builder
		cmd.SetErr(&stderr)
		assert.Equal(t, 1, RenderError(cmd, []string{"--agent", "test"}, errors.New("failed")))
		assert.Contains(t, stderr.String(), "hint:")
		assert.NotContains(t, stderr.String(), "Hint:")
	})
}

func TestCLIJSONArbitraryBytes(t *testing.T) {
	assert := assert.New(t)
	property := func(messageBytes, hintBytes []byte) bool {
		if len(hintBytes) == 0 {
			hintBytes = []byte{0}
		}
		message, hint := string(messageBytes), string(hintBytes)
		cmd := &cobra.Command{Use: "example"}
		cmd.Flags().Bool("json", false, "")
		var out strings.Builder
		cmd.SetErr(&out)
		if !assert.Equal(1, RenderError(cmd, []string{"--json"}, WithHint(errors.New(message), hint))) {
			return false
		}
		var envelope struct {
			Error struct {
				Message string `json:"message"`
				Hint    string `json:"hint"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal([]byte(out.String()), &envelope), "message=%q hint=%q", message, hint)
		return assert.Equal(strings.ToValidUTF8(message, "\uFFFD"), envelope.Error.Message) &&
			assert.Equal(strings.ToValidUTF8(hint, "\uFFFD"), envelope.Error.Hint)
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

func TestCLIJSONInvalidUTF8Hint(t *testing.T) {
	cmd := &cobra.Command{Use: "example"}
	cmd.Flags().Bool("json", false, "")
	var out strings.Builder
	cmd.SetErr(&out)
	assert.Equal(t, 1, RenderError(cmd, []string{"--json"}, WithHint(errors.New(""), "\x80")))
	assert.JSONEq(t, `{"error":{"code":"runtime","message":"","hint":"�","exit_code":1}}`, out.String())
}

func TestCLIErrorWrapperComposition(t *testing.T) {
	assert := assert.New(t)
	property := func(message, hint string, rawCode uint8) bool {
		if hint == "" {
			hint = "\x00"
		}
		code := int(rawCode%4) + 1
		cause := errors.New(message)
		original := &ExitError{Code: code, Cause: cause, Hint: hint, Kind: "specific"}
		wrapped := WithHint(fmt.Errorf("context: %w", original), "generic")
		wrapped = UsageError(&cobra.Command{Use: "example"}, wrapped)
		var exit *ExitError
		require.ErrorAs(t, wrapped, &exit, "message=%q hint=%q code=%d", message, hint, code)
		return assert.Equal(code, exit.Code) &&
			assert.Equal(hint, exit.Hint) &&
			assert.ErrorIs(wrapped, cause) &&
			assert.Equal("context: "+message, wrapped.Error())
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}

func TestCLIOutputSelectorsAgreeWithFlagParser(t *testing.T) {
	assert := assert.New(t)
	property := func(value string, first, last, short, separator bool) bool {
		cmd := &cobra.Command{Use: "example"}
		cmd.Flags().Bool("json", false, "")
		cmd.Flags().String("agent", "", "")
		cmd.Flags().StringP("prompt", "p", "", "")
		args := []string{"--json=" + fmt.Sprint(first), "--agent", value}
		if short {
			args = append(args, "-p", value)
		} else {
			args = append(args, "--prompt="+value)
		}
		args = append(args, "--json="+fmt.Sprint(last))
		if separator {
			args = append(args, "--", "--json="+fmt.Sprint(!last))
		}
		require.NoError(t, cmd.ParseFlags(args), "args=%q", args)
		want, err := cmd.Flags().GetBool("json")
		require.NoError(t, err, "args=%q", args)
		return assert.Equal(want, BoolFlag(cmd, args, "json")) &&
			assert.False(BoolFlag(cmd, args, "agent"))
	}
	require.NoError(t, quick.Check(property, &quick.Config{MaxCount: 1000}))
}
