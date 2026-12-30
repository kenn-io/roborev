package cli

import (
	"errors"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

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

func TestCLIJSONInvalidUTF8Hint(t *testing.T) {
	cmd := &cobra.Command{Use: "example"}
	cmd.Flags().Bool("json", false, "")
	var out strings.Builder
	cmd.SetErr(&out)
	assert.Equal(t, 1, RenderError(cmd, []string{"--json"}, WithHint(errors.New(""), "\x80")))
	assert.JSONEq(t, `{"error":{"code":"runtime","message":"","hint":"�","exit_code":1}}`, out.String())
}
