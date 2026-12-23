package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"reflect"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/daemon"
)

func TestRemapStdinParsing(t *testing.T) {
	readErr := errors.New("read error")
	tests := []struct {
		name        string
		input       io.Reader
		expected    [][2]string
		expectedErr error
	}{
		{
			name:  "HappyPath",
			input: strings.NewReader("abc123 def456\nfoo bar\n\n  baz qux  \n"),
			expected: [][2]string{
				{"abc123", "def456"},
				{"foo", "bar"},
				{"baz", "qux"},
			},
		},
		{
			name:  "MalformedLines",
			input: strings.NewReader("abc123 def456\nonlyone\n\n  baz qux  \n"),
			expected: [][2]string{
				{"abc123", "def456"},
				{"baz", "qux"},
			},
		},
		{
			name:        "ScannerError",
			input:       iotest.ErrReader(readErr),
			expectedErr: readErr,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := parseRemapPairs(tt.input)
			if tt.expectedErr != nil {
				require.ErrorIs(t, err, tt.expectedErr)
				return
			}
			require.NoError(t, err)

			assert.True(t, reflect.DeepEqual(got, tt.expected))
		})
	}
}

func TestGitSHAValidation(t *testing.T) {
	sha256Valid := "abc123def456abc123def456abc123def456abc1" +
		"aabbccddeeff00112233aabb"
	tests := []struct {
		name  string
		input string
		valid bool
	}{
		{"ValidSHA1", "abc123def456abc123def456abc123def456abc1", true},
		{"ZeroSHA1", "0000000000000000000000000000000000000000", true},
		{"AllAlphaSHA1", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", true},
		{"ValidSHA256", sha256Valid, true},
		{"TooShort", "abc123", false},
		{"UppercaseInvalid", "ABC123DEF456ABC123DEF456ABC123DEF456ABC1", false},
		{"FlagInjection", "--option", false},
		{"ShortFlag", "-n1", false},
		{"TooLong41Chars", "abc123def456abc123def456abc123def456abc1x", false},
		{"TooShort39Chars", "abc123def456abc123def456abc123def456abc", false},
		{"NonHex", "zzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzzz", false},
		{"TrailingSpace", "abc123def456abc123def456abc123def456abc1 ", false},
		{"TooLongSHA256Plus2", sha256Valid + "aa", false},
		{"TooShortSHA256Minus1", sha256Valid[:63], false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := gitSHAPattern.MatchString(tt.input)
			assert.Equal(t, got, tt.valid)
		})
	}
}

func TestRemapStartsDaemonForCleanRewrite(t *testing.T) {
	repo := newTestGitRepo(t)
	t.Chdir(repo.Dir)
	repo.CommitFile("base", "base", "base")
	oldSHA := repo.CommitFile("file", "change", "original")
	repo.Run("commit", "--amend", "-m", "rewritten")
	newSHA := repo.Run("rev-parse", "HEAD")
	pair := oldSHA + " " + newSHA
	for _, tc := range []struct {
		name, input string
		startErr    error
		wantStarts  int
	}{
		{"clean rewrite", pair, nil, 1},
		{"invalid pair", "bad pair", nil, 0},
		{"failed start", pair, errors.New("cannot start"), 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			isolateDaemonSelection(t)
			getAnyRunningDaemon = func() (*daemon.RuntimeInfo, error) { return nil, os.ErrNotExist }
			cleanupZombieDaemons = func(daemon.DaemonEndpoint) int { return 0 }
			requests := make(chan daemon.RemapRequest, 1)
			starts := 0
			startDaemonForEnsure = func() error {
				starts++
				if tc.startErr != nil {
					return tc.startErr
				}
				mux := http.NewServeMux()
				mux.HandleFunc("/api/remap", func(w http.ResponseWriter, r *http.Request) {
					var req daemon.RemapRequest
					assert.NoError(t, json.NewDecoder(r.Body).Decode(&req))
					requests <- req
					_, _ = io.WriteString(w, `{"remapped":1}`)
				})
				daemonFromHandler(t, mux)
				return nil
			}
			input, err := os.CreateTemp(t.TempDir(), "pairs")
			require.NoError(t, err)
			defer input.Close()
			_, err = input.WriteString(tc.input)
			require.NoError(t, err)
			_, err = input.Seek(0, io.SeekStart)
			require.NoError(t, err)
			original := os.Stdin
			os.Stdin = input
			t.Cleanup(func() { os.Stdin = original })
			cmd := remapCmd()
			cmd.SetArgs([]string{"--quiet"})
			stdout, stderr := captureStdoutStderr(t, func() { err = cmd.Execute() })
			require.NoError(t, err)
			assert.Empty(t, stdout)
			assert.Empty(t, stderr)
			assert.Equal(t, tc.wantStarts, starts)
			if tc.startErr != nil || tc.wantStarts == 0 {
				assert.Empty(t, requests)
				return
			}
			require.Len(t, requests, 1)
			req := <-requests
			require.Len(t, req.Mappings, 1)
			assert.Equal(t, oldSHA, req.Mappings[0].OldSHA)
			assert.Equal(t, newSHA, req.Mappings[0].NewSHA)
		})
	}
}
