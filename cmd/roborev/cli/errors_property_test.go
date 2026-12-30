//go:build (darwin && arm64) || ((linux || windows) && (amd64 || arm64))

package cli

import (
	"encoding/json/v2"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestUsageErrorPreservesCause(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		message := hegel.Draw(ht, hegel.Text().MaxSize(49))
		cause := errors.New(message)
		cmd := &cobra.Command{Use: "list"}
		err := UsageError(cmd, cause)
		var exit *ExitError
		require.ErrorAs(ht, err, &exit)
		assert.Equal(ht, 2, exit.Code)
		require.ErrorIs(ht, err, cause)
		assert.Equal(ht, message, err.Error())
		assert.True(ht, cmd.SilenceUsage)
	}, hegel.WithTestCases(1000))
}

func TestCLIJSONArbitraryBytes(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		message := string(hegel.Draw(ht, hegel.Binary(0, 49)))
		hint := string(hegel.Draw(ht, hegel.Binary(1, 49)))
		cmd := &cobra.Command{Use: "example"}
		cmd.Flags().Bool("json", false, "")
		var out strings.Builder
		cmd.SetErr(&out)
		assert.Equal(ht, 1, RenderError(cmd, []string{"--json"}, WithHint(errors.New(message), hint)))
		var envelope struct {
			Error struct {
				Message string `json:"message"`
				Hint    string `json:"hint"`
			} `json:"error"`
		}
		require.NoError(ht, json.Unmarshal([]byte(out.String()), &envelope))
		assert.Equal(ht, strings.ToValidUTF8(message, "\uFFFD"), envelope.Error.Message)
		assert.Equal(ht, strings.ToValidUTF8(hint, "\uFFFD"), envelope.Error.Hint)
	}, hegel.WithTestCases(1000))
}

func TestCLIErrorWrapperComposition(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		message := hegel.Draw(ht, hegel.Text().MaxSize(49))
		hint := hegel.Draw(ht, hegel.Text().MinSize(1).MaxSize(49))
		code := hegel.Draw(ht, hegel.Integers(1, 4))
		cause := errors.New(message)
		original := &ExitError{Code: code, Cause: cause, Hint: hint, Kind: "specific"}
		wrapped := WithHint(fmt.Errorf("context: %w", original), "generic")
		wrapped = UsageError(&cobra.Command{Use: "example"}, wrapped)
		var exit *ExitError
		require.ErrorAs(ht, wrapped, &exit)
		assert.Equal(ht, code, exit.Code)
		assert.Equal(ht, hint, exit.Hint)
		require.ErrorIs(ht, wrapped, cause)
		assert.Equal(ht, "context: "+message, wrapped.Error())
	}, hegel.WithTestCases(1000))
}

func TestCLIOutputSelectorsAgreeWithFlagParser(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		value := hegel.Draw(ht, hegel.Text().MaxSize(49))
		first := hegel.Draw(ht, hegel.Booleans())
		last := hegel.Draw(ht, hegel.Booleans())
		short := hegel.Draw(ht, hegel.Booleans())
		separator := hegel.Draw(ht, hegel.Booleans())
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
		require.NoError(ht, cmd.ParseFlags(args))
		want, err := cmd.Flags().GetBool("json")
		require.NoError(ht, err)
		assert.Equal(ht, want, BoolFlag(cmd, args, "json"))
		assert.False(ht, BoolFlag(cmd, args, "agent"))
	}, hegel.WithTestCases(1000))
}
