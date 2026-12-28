package cicheck

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	googlegithub "github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/daemon/daemontest"
	ghpkg "go.kenn.io/roborev/internal/github"
)

func TestRepoResolver_Matching(t *testing.T) {
	// acmeRepos is a common set of repos returned by the mock API for "acme".
	acmeRepos := func(_ context.Context, owner string, _ string) ([]string, error) {
		if owner == "acme" {
			return []string{"acme/api", "acme/web", "acme/docs", "acme/api-gateway"}, nil
		}
		return nil, fmt.Errorf("unknown owner: %s", owner)
	}

	tests := []struct {
		name        string
		listReposFn func(context.Context, string, string) ([]string, error)
		canonicalFn func(context.Context, string, string) (string, error)
		ci          *config.CIConfig
		wantErr     error
		wantRepos   []string                   // expected repos (sorted); nil means don't check
		checkExtra  func(*testing.T, []string) // optional extra assertions
	}{
		{
			name: "exact only, no API calls",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				t.Error("listReposFn should not be called for exact-only config")
				return nil, fmt.Errorf("should not be called")
			},
			ci: &config.CIConfig{
				Repos: []string{"acme/api", "acme/web"},
			},
			wantRepos: []string{"acme/api", "acme/web"},
		},
		{
			name:        "wildcard expansion with prefix",
			listReposFn: acmeRepos,
			ci: &config.CIConfig{
				Repos: []string{"acme/api-*"},
			},
			// path.Match("acme/api-*", "acme/api") is false — only api-gateway matches
			wantRepos: []string{"acme/api-gateway"},
		},
		{
			name: "wildcard star matches all",
			listReposFn: func(_ context.Context, owner string, _ string) ([]string, error) {
				if owner == "myorg" {
					return []string{"myorg/api", "myorg/web", "myorg/docs"}, nil
				}
				return nil, fmt.Errorf("unknown owner: %s", owner)
			},
			ci: &config.CIConfig{
				Repos: []string{"myorg/*"},
			},
			wantRepos: []string{"myorg/api", "myorg/docs", "myorg/web"},
		},
		{
			name: "exclusion patterns",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				return []string{"acme/api", "acme/web", "acme/internal-tools", "acme/internal-docs", "acme/archived-v1"}, nil
			},
			ci: &config.CIConfig{
				Repos:        []string{"acme/*"},
				ExcludeRepos: []string{"acme/internal-*", "acme/archived-*"},
			},
			wantRepos: []string{"acme/api", "acme/web"},
		},
		{
			name: "exclusion applies to exact entries",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				t.Error("listReposFn should not be called for exact-only config")
				return nil, fmt.Errorf("should not be called")
			},
			ci: &config.CIConfig{
				Repos:        []string{"acme/api", "acme/internal-tools"},
				ExcludeRepos: []string{"acme/internal-*"},
			},
			wantRepos: []string{"acme/api"},
		},
		{
			name: "max repos cap",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				repos := make([]string, 200)
				for i := range repos {
					repos[i] = fmt.Sprintf("acme/repo-%03d", i)
				}
				return repos, nil
			},
			ci: &config.CIConfig{
				Repos:    []string{"acme/*"},
				MaxRepos: 5,
			},
			checkExtra: func(t *testing.T, repos []string) {
				t.Helper()
				assert.Len(t, repos, 5, "expected 5 repos (max_repos cap)")
			},
		},
		{
			name: "deduplication of exact and wildcard",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				return []string{"acme/api", "acme/web"}, nil
			},
			ci: &config.CIConfig{
				Repos: []string{"acme/api", "acme/*"},
			},
			checkExtra: func(t *testing.T, repos []string) {
				t.Helper()
				count := 0
				for _, r := range repos {
					if r == "acme/api" {
						count++
					}
				}
				assert.Equal(t, 1, count, "acme/api should appear exactly once in %v", repos)
			},
		},
		{
			name: "case insensitive wildcard matching",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				return []string{"Acme/API", "Acme/Web", "Acme/Docs"}, nil
			},
			ci: &config.CIConfig{
				Repos: []string{"acme/*"},
			},
			wantRepos: []string{"Acme/API", "Acme/Docs", "Acme/Web"},
		},
		{
			name: "case insensitive exclusion",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				return []string{"Acme/API", "Acme/Internal-Tools", "Acme/Web"}, nil
			},
			ci: &config.CIConfig{
				Repos:        []string{"acme/*"},
				ExcludeRepos: []string{"acme/internal-*"},
			},
			checkExtra: func(t *testing.T, repos []string) {
				t.Helper()
				assert.Len(t, repos, 2, "expected 2 repos after case-insensitive exclusion")
				for _, r := range repos {
					assert.False(t, strings.EqualFold(r, "Acme/Internal-Tools"),
						"excluded repo should not appear: %v", repos)
				}
			},
		},
		{
			name: "case insensitive dedup",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				return []string{"Acme/Api", "Acme/Web"}, nil
			},
			ci: &config.CIConfig{
				Repos: []string{"acme/api", "acme/*"},
			},
			checkExtra: func(t *testing.T, repos []string) {
				t.Helper()
				count := 0
				for _, r := range repos {
					if strings.EqualFold(r, "acme/api") {
						count++
					}
				}
				assert.Equal(t, 1, count,
					"api should appear once (case-insensitive dedup), got %d in %v", count, repos)
			},
		},
		{
			name: "moved exact repo deduped against wildcard canonical repo",
			listReposFn: func(_ context.Context, owner string, _ string) ([]string, error) {
				if owner == "kenn-io" {
					return []string{"kenn-io/kit", "kenn-io/roborev"}, nil
				}
				return nil, fmt.Errorf("unknown owner: %s", owner)
			},
			canonicalFn: func(_ context.Context, repo, _ string) (string, error) {
				if repo == "roborev-dev/roborev" {
					return "kenn-io/roborev", nil
				}
				return repo, nil
			},
			ci: &config.CIConfig{
				Repos: []string{"roborev-dev/roborev", "kenn-io/*"},
			},
			wantRepos: []string{"kenn-io/kit", "kenn-io/roborev"},
		},
		{
			name: "exclusion applies to original exact repo before canonicalization",
			canonicalFn: func(_ context.Context, repo, _ string) (string, error) {
				if repo == "old-org/repo" {
					return "new-org/repo", nil
				}
				return repo, nil
			},
			ci: &config.CIConfig{
				Repos:        []string{"old-org/repo"},
				ExcludeRepos: []string{"old-org/repo"},
			},
			wantRepos: []string{},
		},
		{
			name: "max repos preserves explicit entries",
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				repos := make([]string, 20)
				for i := range repos {
					repos[i] = fmt.Sprintf("acme/aaa-%02d", i)
				}
				return repos, nil
			},
			ci: &config.CIConfig{
				Repos:    []string{"acme/zzz-important", "acme/*"},
				MaxRepos: 5,
			},
			checkExtra: func(t *testing.T, repos []string) {
				t.Helper()
				assert.Len(t, repos, 5, "expected 5 repos (max_repos cap)")
				assert.True(t, slices.Contains(repos, "acme/zzz-important"),
					"explicit repo acme/zzz-important was dropped by max_repos truncation: %v", repos)
			},
		},
		{
			name:    "API failure falls back to exact entries",
			wantErr: errRepoDiscoveryIncomplete,
			listReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				return nil, fmt.Errorf("network error")
			},
			ci: &config.CIConfig{
				Repos: []string{"acme/*", "acme/explicit-repo"},
			},
			wantRepos: []string{"acme/explicit-repo"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepoResolver{ListReposFn: tt.listReposFn, CanonicalRepoFn: tt.canonicalFn}

			repos, err := r.Resolve(t.Context(), tt.ci, nil)
			require.ErrorIs(t, err, tt.wantErr)

			if tt.wantRepos != nil {
				assert.Equal(t, tt.wantRepos, repos)
			}
			if tt.checkExtra != nil {
				tt.checkExtra(t, repos)
			}
		})
	}
}

func TestRepoResolver_TokenFnCalled(t *testing.T) {
	var tokenOwners []string
	r := &RepoResolver{
		ListReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
			return []string{"acme/api"}, nil
		},
	}

	ci := &config.CIConfig{
		Repos: []string{"acme/*"},
	}

	tokenFn := func(owner string) string {
		tokenOwners = append(tokenOwners, owner)
		return "test-token"
	}

	_, err := r.Resolve(t.Context(), ci, tokenFn)
	require.NoError(t, err)
	assert.Equal(t, []string{"acme"}, tokenOwners, "expected tokenFn called with [acme]")
}

func TestRepoResolver_CacheHit(t *testing.T) {
	var calls int
	r := &RepoResolver{
		ListReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
			calls++
			return []string{"acme/api", "acme/web"}, nil
		},
	}

	ci := &config.CIConfig{
		Repos: []string{"acme/*"},
	}

	ctx := t.Context()

	repos1, err := r.Resolve(ctx, ci, nil)
	require.NoError(t, err)
	require.Equal(t, 1, calls, "expected 1 API call")

	repos2, err := r.Resolve(ctx, ci, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, calls, "expected cache hit (still 1 call)")
	assert.Len(t, repos2, len(repos1), "cache returned different length")
}

func TestRepoResolver_CacheInvalidationOnConfigChange(t *testing.T) {
	var calls int
	r := &RepoResolver{
		ListReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
			calls++
			return []string{"acme/api"}, nil
		},
	}

	ctx := t.Context()

	_, err := r.Resolve(ctx, &config.CIConfig{Repos: []string{"acme/*"}}, nil)
	require.NoError(t, err)
	require.Equal(t, 1, calls)

	_, err = r.Resolve(ctx, &config.CIConfig{Repos: []string{"acme/*", "other/repo"}}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "expected cache miss on config change")
}

func TestRepoResolver_CacheInvalidationOnTTLExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var calls int
		r := &RepoResolver{
			ListReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
				calls++
				return []string{"acme/api"}, nil
			},
		}

		ci := &config.CIConfig{
			Repos: []string{"acme/*"},
		}

		ctx := t.Context()
		_, err := r.Resolve(ctx, ci, nil)
		require.NoError(t, err)

		time.Sleep(4*time.Minute + 59*time.Second)
		_, err = r.Resolve(ctx, ci, nil)
		require.NoError(t, err)
		assert.Equal(t, 1, calls, "expected cache hit within default 5m TTL")

		time.Sleep(time.Second)
		_, err = r.Resolve(ctx, ci, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, calls, "expected cache miss after default 5m TTL expiry")

		// Custom repo_refresh_interval takes effect without invalidating fresh entries.
		ciCustom := &config.CIConfig{
			Repos:               []string{"acme/*"},
			RepoRefreshInterval: "1m",
		}
		time.Sleep(59 * time.Second)
		_, err = r.Resolve(ctx, ciCustom, nil)
		require.NoError(t, err)
		assert.Equal(t, 2, calls, "expected cache hit within custom 1m TTL")

		time.Sleep(time.Second)
		_, err = r.Resolve(ctx, ciCustom, nil)
		require.NoError(t, err)
		assert.Equal(t, 3, calls, "expected cache miss after custom 1m TTL expiry")
	})
}

func TestRepoResolver_CacheInvalidationOnMaxReposChange(t *testing.T) {
	var calls int
	r := &RepoResolver{
		ListReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
			calls++
			repos := make([]string, 20)
			for i := range repos {
				repos[i] = fmt.Sprintf("acme/repo-%02d", i)
			}
			return repos, nil
		},
	}

	ctx := t.Context()

	repos1, err := r.Resolve(ctx, &config.CIConfig{Repos: []string{"acme/*"}, MaxRepos: 5}, nil)
	require.NoError(t, err)
	require.Len(t, repos1, 5)
	require.Equal(t, 1, calls)

	repos2, err := r.Resolve(ctx, &config.CIConfig{Repos: []string{"acme/*"}, MaxRepos: 10}, nil)
	require.NoError(t, err)
	assert.Equal(t, 2, calls, "expected cache miss on max_repos change")
	assert.Len(t, repos2, 10, "expected 10 repos after max_repos increase")
}

func TestRepoResolver_APIFailureFallback(t *testing.T) {
	t.Run("default 5m refresh backs off failures to 1h cap", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			assert := assert.New(t)
			calls := make(map[string]int)
			tokens := 0
			failing := true
			r := &RepoResolver{
				CanonicalRepoFn: func(_ context.Context, repo, token string) (string, error) {
					assert.Equal("synthetic-token", token)
					calls[repo]++
					if repo == "other/missing" && failing {
						return "", fmt.Errorf("repository unavailable")
					}
					if repo == "other/missing" {
						return "other/recovered", nil
					}
					return repo, nil
				},
				ListReposFn: func(_ context.Context, owner, token string) ([]string, error) {
					assert.Equal("acme", owner)
					assert.Equal("synthetic-token", token)
					calls[owner]++
					return []string{"acme/web"}, nil
				},
			}
			tokenFn := func(string) string { tokens++; return "synthetic-token" }
			ci := &config.CIConfig{Repos: []string{"acme/api", "acme/docs", "acme/tools", "other/missing", "acme/*"}}
			want := []string{"acme/api", "acme/docs", "acme/tools", "acme/web", "other/missing"}
			repos, err := r.Resolve(t.Context(), ci, tokenFn)
			require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
			assert.Equal(want, repos)
			assert.Equal(5, tokens)

			// Default 5m refresh: healthy units refresh whenever >=5m elapsed since their
			// last refresh (min 0, 5, 14, 34), while the failing unit backs off
			// 5m (min 5) -> 10m (min 15) -> 20m (min 35).
			start := time.Now()
			for _, step := range []struct {
				minute       int
				failedCalls  int
				healthyCalls int
			}{
				{4, 1, 1}, {5, 2, 2}, {14, 2, 3}, {15, 3, 3}, {34, 3, 4}, {35, 4, 4},
			} {
				time.Sleep(time.Duration(step.minute)*time.Minute - time.Since(start))
				repos, err = r.Resolve(t.Context(), ci, tokenFn)
				require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
				assert.Equal(want, repos)
				assert.Equal(map[string]int{"acme/api": step.healthyCalls, "acme/docs": step.healthyCalls, "acme/tools": step.healthyCalls, "other/missing": step.failedCalls, "acme": step.healthyCalls}, calls)
				assert.Equal(step.healthyCalls*4+step.failedCalls, tokens, "token resolution only accompanies discovery calls")
			}

			failing = false
			time.Sleep(time.Hour)
			repos, err = r.Resolve(t.Context(), ci, tokenFn)
			require.NoError(t, err)
			assert.Equal([]string{"acme/api", "acme/docs", "acme/tools", "acme/web", "other/recovered"}, repos)

			failing = true
			time.Sleep(5 * time.Minute)
			repos, err = r.Resolve(t.Context(), ci, tokenFn)
			require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
			assert.Equal([]string{"acme/api", "acme/docs", "acme/tools", "acme/web", "other/recovered"}, repos)

			before := calls["other/missing"]
			time.Sleep(5 * time.Minute)
			_, err = r.Resolve(t.Context(), ci, tokenFn)
			require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
			assert.Equal(before+1, calls["other/missing"], "recovery resets backoff to initial delay")
		})
	})

	t.Run("hourly refresh retries failures sooner starting at 15m", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			assert := assert.New(t)
			calls := make(map[string]int)
			tokens := 0
			r := &RepoResolver{
				CanonicalRepoFn: func(_ context.Context, repo, token string) (string, error) {
					assert.Equal("synthetic-token", token)
					calls[repo]++
					if repo == "other/missing" {
						return "", fmt.Errorf("repository unavailable")
					}
					return repo, nil
				},
				ListReposFn: func(_ context.Context, owner, token string) ([]string, error) {
					assert.Equal("acme", owner)
					assert.Equal("synthetic-token", token)
					calls[owner]++
					return []string{"acme/web"}, nil
				},
			}
			tokenFn := func(string) string { tokens++; return "synthetic-token" }
			ci := &config.CIConfig{
				Repos:               []string{"acme/api", "other/missing", "acme/*"},
				RepoRefreshInterval: "1h",
			}
			_, err := r.Resolve(t.Context(), ci, tokenFn)
			require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
			start := time.Now()
			for _, step := range []struct {
				minute       int
				failedCalls  int
				healthyCalls int
			}{
				{14, 1, 1}, {15, 2, 1}, {44, 2, 1}, {45, 3, 1}, {104, 3, 2}, {105, 4, 2},
			} {
				time.Sleep(time.Duration(step.minute)*time.Minute - time.Since(start))
				_, err = r.Resolve(t.Context(), ci, tokenFn)
				require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
				assert.Equal(map[string]int{"acme/api": step.healthyCalls, "other/missing": step.failedCalls, "acme": step.healthyCalls}, calls)
				assert.Equal(step.healthyCalls*2+step.failedCalls, tokens)
			}
		})
	})
}

func TestRepoResolver_ConditionalETagRevalidation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		type seenReq struct {
			path        string
			ifNoneMatch string
		}
		var (
			requests     []seenReq
			acmeETag     = `"acme-v1"`
			acmeBody     = `[{"full_name":"acme/api"}]`
			canonicalTag = `"repo-v1"`
		)
		transport := daemontest.DiagnosticTransport(func(r *http.Request) (*http.Response, error) {
			inm := r.Header.Get("If-None-Match")
			requests = append(requests, seenReq{path: r.URL.Path, ifNoneMatch: inm})
			resp := &http.Response{
				Request: r,
				Header:  make(http.Header),
			}
			switch r.URL.Path {
			case "/orgs/acme/repos":
				if inm == acmeETag {
					resp.StatusCode = http.StatusNotModified
					resp.Body = io.NopCloser(strings.NewReader(""))
					return resp, nil
				}
				resp.StatusCode = http.StatusOK
				resp.Header.Set("ETag", acmeETag)
				resp.Header.Set("Content-Type", "application/json")
				resp.Body = io.NopCloser(strings.NewReader(acmeBody))
				return resp, nil
			case "/orgs/beta/repos":
				if inm == `"beta-v1"` {
					resp.StatusCode = http.StatusNotModified
					resp.Body = io.NopCloser(strings.NewReader(""))
					return resp, nil
				}
				resp.StatusCode = http.StatusOK
				resp.Header.Set("ETag", `"beta-v1"`)
				resp.Header.Set("Content-Type", "application/json")
				resp.Body = io.NopCloser(strings.NewReader(`[{"full_name":"beta/svc"}]`))
				return resp, nil
			case "/repos/gamma/app":
				if inm == canonicalTag {
					resp.StatusCode = http.StatusNotModified
					resp.Body = io.NopCloser(strings.NewReader(""))
					return resp, nil
				}
				resp.StatusCode = http.StatusOK
				resp.Header.Set("ETag", canonicalTag)
				resp.Header.Set("Content-Type", "application/json")
				resp.Body = io.NopCloser(strings.NewReader(`{"full_name":"gamma/app"}`))
				return resp, nil
			default:
				resp.StatusCode = http.StatusNotFound
				resp.Body = io.NopCloser(strings.NewReader(`{}`))
				return resp, nil
			}
		})

		r := &RepoResolver{
			httpClientFactory: func() *http.Client {
				return ghpkg.NewConditionalHTTPClientWithTransport(transport)
			},
		}
		r.CanonicalRepoFn = func(ctx context.Context, ghRepo, token string) (string, error) {
			owner, _, _ := strings.Cut(ghRepo, "/")
			return CanonicalGitHubRepo(ctx, ghRepo, token, r.BaseURL, r.HttpClientForOwner(owner))
		}

		ci := &config.CIConfig{
			Repos:               []string{"acme/*", "beta/*", "gamma/app"},
			RepoRefreshInterval: "1m",
		}

		// Initial discovery populates ETag caches per owner.
		repos, err := r.Resolve(t.Context(), ci, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme/api", "beta/svc", "gamma/app"}, repos)

		// Second discovery after TTL revalidates via If-None-Match and handles 304.
		requests = nil
		time.Sleep(time.Minute)
		repos, err = r.Resolve(t.Context(), ci, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme/api", "beta/svc", "gamma/app"}, repos)
		assert.ElementsMatch(t, []seenReq{
			{path: "/orgs/acme/repos", ifNoneMatch: `"acme-v1"`},
			{path: "/orgs/beta/repos", ifNoneMatch: `"beta-v1"`},
			{path: "/repos/gamma/app", ifNoneMatch: `"repo-v1"`},
		}, requests)

		// New repository added under acme: ETag changes and new repo is discovered on next refresh.
		acmeETag = `"acme-v2"`
		acmeBody = `[{"full_name":"acme/api"},{"full_name":"acme/new-service"}]`
		requests = nil
		time.Sleep(time.Minute)
		repos, err = r.Resolve(t.Context(), ci, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme/api", "acme/new-service", "beta/svc", "gamma/app"}, repos)
		assert.ElementsMatch(t, []seenReq{
			{path: "/orgs/acme/repos", ifNoneMatch: `"acme-v1"`},
			{path: "/orgs/beta/repos", ifNoneMatch: `"beta-v1"`},
			{path: "/repos/gamma/app", ifNoneMatch: `"repo-v1"`},
		}, requests)
	})
}

func TestRepoResolver_InstallationChange(t *testing.T) {
	calls := make(map[string]int)
	r := &RepoResolver{
		CanonicalRepoFn: func(_ context.Context, repo, _ string) (string, error) {
			calls[repo]++
			return "", fmt.Errorf("repository unavailable")
		},
		ListReposFn: func(_ context.Context, owner, _ string) ([]string, error) {
			calls[owner]++
			return nil, fmt.Errorf("owner unavailable")
		},
	}
	ci := &config.CIConfig{Repos: []string{"acme/api", "acme/*", "other/*"}}
	_, err := r.Resolve(t.Context(), ci, nil)
	require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
	ci.GitHubAppInstallations = map[string]int64{"acme": 42}
	_, err = r.Resolve(t.Context(), ci, nil)
	require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
	assert.Equal(t, map[string]int{"acme/api": 2, "acme": 2, "other": 2}, calls)
}

func TestRepoResolver_EmptyResultsCached(t *testing.T) {
	var calls int
	r := &RepoResolver{
		ListReposFn: func(_ context.Context, _ string, _ string) ([]string, error) {
			calls++
			return []string{}, nil
		},
	}

	ci := &config.CIConfig{
		Repos:        []string{"acme/nonexistent-*"},
		ExcludeRepos: []string{},
	}

	ctx := t.Context()

	repos1, err := r.Resolve(ctx, ci, nil)
	require.NoError(t, err)
	require.Empty(t, repos1)
	require.Equal(t, 1, calls)

	repos2, err := r.Resolve(ctx, ci, nil)
	require.NoError(t, err)
	assert.Empty(t, repos2)
	assert.Equal(t, 1, calls, "expected cache hit for empty result")
}

func TestRepoResolver_DegradedFallsBackToStaleCache(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		readErr := daemontest.DiscoveryHTTP503Error(t)
		calls := make(map[string]int)
		r := &RepoResolver{ListReposFn: func(_ context.Context, owner, _ string) ([]string, error) {
			calls[owner]++
			if owner == "acme" {
				if calls[owner] > 1 {
					return nil, readErr
				}
				return []string{"acme/api", "acme/web"}, nil
			}
			if calls[owner] == 1 {
				return []string{"other/old"}, nil
			}
			return []string{"other/new"}, nil
		}}
		ci := &config.CIConfig{Repos: []string{"acme/*", "other/*"}}
		repos, err := r.Resolve(t.Context(), ci, nil)
		require.NoError(t, err)
		assert.Equal(t, []string{"acme/api", "acme/web", "other/old"}, repos)
		time.Sleep(time.Hour)
		repos, err = r.Resolve(t.Context(), ci, nil)
		require.ErrorIs(t, err, errRepoDiscoveryIncomplete)
		assert.Equal(t, []string{"acme/api", "acme/web", "other/new"}, repos)
		assert.Equal(t, map[string]int{"acme": 2, "other": 2}, calls)
		responseError, ok := errors.AsType[*googlegithub.ErrorResponse](err)
		require.True(t, ok)
		assert.Equal(t, 503, responseError.Response.StatusCode)
		assert.Equal(t, "list organization repositories: HTTP 503", ghpkg.ReadErrorSummary(err))
	})
}

func TestRepoResolver_ContextErrors(t *testing.T) {
	tests := []struct {
		name    string
		makeCtx func(t *testing.T) context.Context
		wantErr error
	}{
		{
			name: "canceled",
			makeCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				return ctx
			},
			wantErr: context.Canceled,
		},
		{
			name: "deadline exceeded",
			makeCtx: func(t *testing.T) context.Context {
				ctx, cancel := context.WithTimeout(t.Context(), 0)
				t.Cleanup(cancel)
				return ctx
			},
			wantErr: context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := &RepoResolver{
				ListReposFn: func(ctx context.Context, _ string, _ string) ([]string, error) {
					return nil, ctx.Err()
				},
			}
			ci := &config.CIConfig{Repos: []string{"acme/*"}}
			_, err := r.Resolve(tt.makeCtx(t), ci, nil)
			assert.ErrorIs(t, err, tt.wantErr)
		})
	}
}

func TestExactReposOnly(t *testing.T) {
	tests := []struct {
		name   string
		repos  []string
		expect []string
	}{
		{"all exact", []string{"acme/api", "acme/web"}, []string{"acme/api", "acme/web"}},
		{"mixed", []string{"acme/api", "acme/*", "other/repo"}, []string{"acme/api", "other/repo"}},
		{"all wildcards", []string{"acme/*", "other/api-*"}, nil},
		{"empty", nil, nil},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ExactReposOnly(tt.repos)
			assert.Equal(t, tt.expect, got)
		})
	}
}

func TestApplyExclusions(t *testing.T) {
	tests := []struct {
		name     string
		repos    []string
		patterns []string
		expect   []string
	}{
		{
			"no exclusions",
			[]string{"a/b", "c/d"},
			nil,
			[]string{"a/b", "c/d"},
		},
		{
			"exclude one pattern",
			[]string{"acme/api", "acme/internal-tools", "acme/web"},
			[]string{"acme/internal-*"},
			[]string{"acme/api", "acme/web"},
		},
		{
			"exclude multiple patterns",
			[]string{"acme/api", "acme/archived-v1", "acme/internal-docs"},
			[]string{"acme/archived-*", "acme/internal-*"},
			[]string{"acme/api"},
		},
		{
			"exclude all",
			[]string{"acme/internal-api"},
			[]string{"acme/internal-*"},
			nil,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			input := make([]string, len(tt.repos))
			copy(input, tt.repos)
			got := ApplyExclusions(input, tt.patterns)
			if tt.expect == nil {
				assert.Empty(t, got)
			} else {
				assert.Equal(t, tt.expect, got)
			}
		})
	}
}
