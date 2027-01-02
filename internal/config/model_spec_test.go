package config

import (
	"os"
	"path/filepath"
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
		// Must stay untouched (no embedded authority credentials):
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
			name: "scoped npm package URL with @team untouched",
			in:   "fetch https://registry.npmjs.org/@team/pkg failed",
			want: "fetch https://registry.npmjs.org/@team/pkg failed",
		},
		{
			name: "port-bearing package URL with @team untouched",
			in:   "fetch http://npm:4873/@team/pkg and https://[::1]:8443/@team/pkg",
			want: "fetch http://npm:4873/@team/pkg and https://[::1]:8443/@team/pkg",
		},
		{
			name: "file URL path with @team untouched",
			in:   "open file:///workspace/packages/@team/app/index.ts",
			want: "open file:///workspace/packages/@team/app/index.ts",
		},
		{
			name: "git URL path with @team untouched",
			in:   "clone git://git.example.com/org/@team/repo.git",
			want: "clone git://git.example.com/org/@team/repo.git",
		},
		{
			name: "query and fragment @ untouched",
			in:   "GET https://example.com/search?email=alice@example.com#section@team",
			want: "GET https://example.com/search?email=alice@example.com#section@team",
		},
		{
			name: "custom non-proxy scheme with slash before @ untouched",
			in:   "open custom://host:notaport/@team/item",
			want: "open custom://host:notaport/@team/item",
		},
		{
			name: "postgres URL with valid port and @ in query untouched",
			in:   "postgres://db.example.com:5432/app?application_name=team@org",
			want: "postgres://db.example.com:5432/app?application_name=team@org",
		},

		// Must be redacted:
		{
			name: "parenthesized ACP configured model",
			in:   "agent does not support session models (configured model: sonnet@https://user:s3cr3t@proxy.example.com/v1)",
			want: "agent does not support session models (configured model: sonnet@https://REDACTED@proxy.example.com/v1)",
		},
		{
			name: "password containing apostrophe",
			in:   "proxy https://user:p'ass'word@proxy.example.com/v1 failed",
			want: "proxy https://REDACTED@proxy.example.com/v1 failed",
		},
		{
			name: "single-quoted URL with apostrophe in password",
			in:   "dial 'https://user:p'ass@proxy.example.com:8443/v1' failed",
			want: "dial 'https://REDACTED@proxy.example.com:8443/v1' failed",
		},
		{
			name: "credentials with scoped @team path preserved",
			in:   "fetch https://user:secret@registry.npmjs.org/@team/pkg",
			want: "fetch https://REDACTED@registry.npmjs.org/@team/pkg",
		},
		{
			name: "password containing @ inside authority",
			in:   "proxy https://user:p@ss@proxy.example.com/v1",
			want: "proxy https://REDACTED@proxy.example.com/v1",
		},
		{
			name: "malformed proxy password with slash query fragment",
			in:   "model sonnet@https://user:p/w?rd#frag@proxy.example.com is not available",
			want: "model sonnet@https://REDACTED@proxy.example.com is not available",
		},
		{
			name: "malformed proxy password starting with slash",
			in:   "proxy https://user:/pass@proxy.example.com/v1",
			want: "proxy https://REDACTED@proxy.example.com/v1",
		},
		{
			name: "malformed postgres password with slash and query",
			in:   "dial postgres://app:db/p?w@db.example/reviews failed",
			want: "dial postgres://REDACTED@db.example/reviews failed",
		},
		{
			name: "password containing scheme separator",
			in:   "failed: https://user:p/ss://word@proxy.example.com/v1",
			want: "failed: https://REDACTED@proxy.example.com/v1",
		},
		{
			name: "password containing at and scheme separator",
			in:   "failed: https://user:p@ss://word@proxy.example.com/v1",
			want: "failed: https://REDACTED@proxy.example.com/v1",
		},
		{
			name: "password starting with scheme separator",
			in:   "failed: https://user:pass://word@proxy.example.com/v1",
			want: "failed: https://REDACTED@proxy.example.com/v1",
		},
		{
			name: "redirect query url still redacted independently",
			in:   "https://example.com:8443/login?next=https://user:secret@proxy.example.com/v1",
			want: "https://example.com:8443/login?next=https://REDACTED@proxy.example.com/v1",
		},
		{
			name: "comma separated host port and credentialed url",
			in:   "https://example.com:8443,https://user:secret@proxy.example.com/v1",
			want: "https://example.com:8443,https://REDACTED@proxy.example.com/v1",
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

func TestLoadConfigAllowsUnusedInvalidACPModel(t *testing.T) {
	t.Parallel()

	// An unused ACP entry with an invalid proxy model must not block loading
	// global or repo config for unrelated reviews; validation happens on the
	// job that actually uses it before storage or execution.
	cfgPath := filepath.Join(t.TempDir(), "config.toml")
	require.NoError(t, os.WriteFile(cfgPath, []byte(`
[acp.unused]
command = "acp-agent"
model = "sonnet@https://user:acpsecret@proxy.example.com"
`), 0o600))
	cfg, err := LoadGlobalFrom(cfgPath)
	require.NoError(t, err)
	assert.Equal(t, "sonnet@https://user:acpsecret@proxy.example.com", cfg.ACP["unused"].Model)

	repoDir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(repoDir, ".roborev.toml"), []byte(`
[acp.unused]
command = "acp-agent"
model = "sonnet@https://user:acpsecret@proxy.example.com"
`), 0o600))
	repoCfg, err := LoadRepoConfig(repoDir)
	require.NoError(t, err)
	assert.Equal(t, "sonnet@https://user:acpsecret@proxy.example.com", repoCfg.ACP["unused"].Model)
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
