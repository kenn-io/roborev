package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"

	"go.kenn.io/roborev/internal/config"
)

// Keep checkout ownership intact. Only committed review history follows the
// repository identity. An explicit ID is opaque, even when it resembles a URL.
func historyKey(r Repo) string {
	switch {
	case r.Identity == "" || r.IdentitySource != "explicit" && strings.HasPrefix(r.Identity, "local://"):
		return "path:" + r.RootPath
	case r.IdentitySource == "remote":
		if key := config.HistoryRemoteIdentity(r.Identity); key != "" {
			return "remote:" + key
		}
		// Relative filesystem remotes are relative to each clone.
		if !filepath.IsAbs(r.Identity) && !strings.Contains(r.Identity, ":") {
			return "path:" + r.RootPath
		}
	}
	return "exact:" + r.Identity
}

type historyQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Read the registry once, including sync-only rows. Hook deduplication uses
// the same connection as the insert so concurrent hooks cannot both win.
func historyRepos(ctx context.Context, q historyQuerier) ([]Repo, error) {
	rows, err := q.QueryContext(ctx, `SELECT id, root_path, name, COALESCE(identity,''), identity_source FROM repos ORDER BY root_path`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []Repo
	remotes := make(map[string]bool)
	for rows.Next() {
		var r Repo
		if err := rows.Scan(&r.ID, &r.RootPath, &r.Name, &r.Identity, &r.IdentitySource); err != nil {
			return nil, err
		}
		if r.IdentitySource == "remote" {
			remotes[r.Identity] = true
		}
		repos = append(repos, r)
	}
	// Sync placeholders and older records can lack a source. Include them
	// when a registered remote vouches for the exact stored identity.
	for i, r := range repos {
		if r.IdentitySource == "" && remotes[r.Identity] {
			repos[i].IdentitySource = "remote"
		}
	}
	return repos, rows.Err()
}

func historyIDs(repos []Repo, key string) []int64 {
	ids := []int64{}
	for _, r := range repos {
		if historyKey(r) == key {
			ids = append(ids, r.ID)
		}
	}
	return ids
}

// HistoryRepoIDs returns the registered checkouts of the same repository.
// A fresh clone can supply its identity before it has a database ID.
func (db *DB) HistoryRepoIDs(ctx context.Context, checkout Repo) ([]int64, error) {
	return repoHistoryIDs(ctx, db, checkout)
}

func repoHistoryIDs(ctx context.Context, q historyQuerier, checkout Repo) ([]int64, error) {
	repos, err := historyRepos(ctx, q)
	if err != nil {
		return nil, err
	}
	if checkout.ID <= 0 {
		if checkout.RootPath == "" {
			return nil, sql.ErrNoRows
		}
		return historyIDs(repos, historyKey(checkout)), nil
	}
	for _, r := range repos {
		if r.ID == checkout.ID {
			return historyIDs(repos, historyKey(r)), nil
		}
	}
	return nil, sql.ErrNoRows
}

// SearchRepoIDs keeps an explicit path exact. Names may span checkouts,
// but must still identify one repository.
func (db *DB) SearchRepoIDs(ctx context.Context, identifier string) ([]int64, error) {
	repos, err := historyRepos(ctx, db)
	if err != nil {
		return nil, err
	}
	path := normalizeRepoPathBestEffort(identifier)
	var named, exact []Repo
	for _, r := range repos {
		if r.RootPath == path {
			return []int64{r.ID}, nil
		}
		if r.Name == identifier {
			named = append(named, r)
		}
		if r.Identity == identifier {
			exact = append(exact, r)
		}
	}
	// Preserve path, name, then identity precedence. A display name shared
	// by distinct repositories still needs an explicit checkout path.
	for _, matches := range [][]Repo{named, exact} {
		if len(matches) == 0 {
			continue
		}
		key := historyKey(matches[0])
		for _, r := range matches[1:] {
			if historyKey(r) != key {
				paths := make([]string, len(matches))
				for i, match := range matches {
					paths[i] = match.RootPath
				}
				return nil, &AmbiguousRepoNameError{Name: identifier, Paths: paths}
			}
		}
		return historyIDs(repos, key), nil
	}
	remote := config.HistoryRemoteIdentity(identifier)
	if remote == "" {
		remote = identifier
	}
	if ids := historyIDs(repos, "remote:"+remote); len(ids) > 0 {
		return ids, nil
	}
	return nil, sql.ErrNoRows
}

func repoIDFilter(ids []int64) (string, []any) {
	if len(ids) == 0 {
		return "0=1", nil
	}
	marks := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		marks[i] = "?"
		args[i] = id
	}
	return "j.repo_id IN (" + strings.Join(marks, ",") + ")", args
}
