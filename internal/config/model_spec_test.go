package config

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRedactURLCredentials(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "plain error untouched",
			in:   "agent failed with exit status 1",
			want: "agent failed with exit status 1",
		},
		{
			name: "email without scheme untouched",
			in:   "contact alice@example.com for access",
			want: "contact alice@example.com for access",
		},
		{
			name: "model at credential-free proxy untouched",
			in:   "model sonnet@https://proxy.example.com/v1 is not available",
			want: "model sonnet@https://proxy.example.com/v1 is not available",
		},
		{
			name: "clean URL followed by email untouched",
			in:   "proxy https://proxy.example.com/v1 owner alice@example.com",
			want: "proxy https://proxy.example.com/v1 owner alice@example.com",
		},
		{
			name: "parenthesized ACP configured model",
			in:   "agent does not support session models (configured model: sonnet@https://user:s3cr3t@proxy.example.com/v1)",
			want: "agent does not support session models (configured model: sonnet@https://REDACTED@proxy.example.com/v1)",
		},
		{
			name: "malformed password with slash query fragment and at",
			in:   "model sonnet@https://user:p@ss/w?rd#frag@proxy.example.com is not available",
			want: "model sonnet@https://REDACTED@proxy.example.com is not available",
		},
		{
			name: "password containing scheme separator",
			in:   "failed: https://user:p@ss://word@proxy.example.com/v1",
			want: "failed: https://REDACTED@proxy.example.com/v1",
		},
		{
			name: "quoted URLs and JSON payload",
			in:   `{"primary":"sonnet@https://u1:p1@a.example","backup":"sonnet@https://u2:p2@b.example"}`,
			want: `{"primary":"sonnet@https://REDACTED@a.example","backup":"sonnet@https://REDACTED@b.example"}`,
		},
		{
			name: "multiple URLs without whitespace",
			in:   "primary=sonnet@https://u1:p1@a.example,backup=sonnet@https://u2:p2@b.example",
			want: "primary=sonnet@https://REDACTED@a.example,backup=sonnet@https://REDACTED@b.example",
		},
		{
			name: "clean URL then credentialed URL without whitespace",
			in:   "https://a.example,sonnet@https://u2:p2@b.example",
			want: "https://a.example,sonnet@https://REDACTED@b.example",
		},
		{
			name: "escaped Go quoted error string",
			in:   `invalid proxy URL \"HTTP://alice:pw@127.0.0.1:8080\"`,
			want: `invalid proxy URL \"HTTP://REDACTED@127.0.0.1:8080\"`,
		},
		{
			name: "postgres and socks schemes",
			in:   "dial postgres://app:dbpw@db.example/reviews via socks5://u:p@proxy.example:1080",
			want: "dial postgres://REDACTED@db.example/reviews via socks5://REDACTED@proxy.example:1080",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, RedactURLCredentials(tc.in))
		})
	}
}

func TestValidateACPAgentConfigModel(t *testing.T) {
	t.Parallel()

	err := ValidateACPAgentConfig("custom", ACPAgentConfig{
		Command: "acp-agent",
		Model:   "sonnet@https://user:acpsecret@proxy.example.com",
	})
	require.ErrorIs(t, err, ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "acpsecret")

	err = ValidateACPAgentConfig("custom", ACPAgentConfig{
		Command: "acp-agent",
		Model:   "https://user:acpsecret2@proxy.example.com",
	})
	require.ErrorIs(t, err, ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "acpsecret2")

	require.NoError(t, ValidateACPAgentConfig("custom", ACPAgentConfig{
		Command: "acp-agent",
		Model:   "sonnet@https://proxy.example.com:8443",
	}))
	require.NoError(t, ValidateACPAgentConfig("custom", ACPAgentConfig{
		Command: "acp-agent",
		Model:   "claude-sonnet-4-6",
	}))
}

func TestValidateConfigMapModelSpecs(t *testing.T) {
	t.Parallel()

	err := ValidateConfigMapModelSpecs(map[string]any{
		"review_agent": "codex",
		"unused_section": map[string]any{
			"backup_model": "sonnet@https://user:mapsecret@proxy.example.com",
		},
	})
	require.ErrorIs(t, err, ErrInvalidModelSpec)
	assert.NotContains(t, err.Error(), "mapsecret")

	err = ValidateConfigMapModelSpecs(map[string]any{
		"members": []any{
			map[string]any{
				"agent": "claude",
				"model": "sonnet@http://proxy.example.com",
			},
		},
	})
	require.ErrorIs(t, err, ErrInvalidModelSpec)

	require.NoError(t, ValidateConfigMapModelSpecs(map[string]any{
		"review_agent":        "claude",
		"review_model":        "sonnet@https://proxy.example.com:8443",
		"review_backup_model": "gpt-5.4",
	}))
}
