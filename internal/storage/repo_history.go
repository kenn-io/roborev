package storage

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"

	"go.kenn.io/roborev/internal/config"
)

// The job owner and the key used to share committed history are independent.
// Deriving a key must never change the recorded identity source.
type historyRepo struct {
	*Repo
	key historyKey
}

type historyKey struct {
	checkout, remote, exactRemote, exact string
}

func (k historyKey) isRemote() bool {
	return k.remote != "" || k.exactRemote != ""
}

func (r Repo) historyKey() historyKey {
	switch {
	case r.Identity == "" || r.IdentitySource != "explicit" && strings.HasPrefix(r.Identity, "local://"):
		return historyKey{checkout: r.RootPath}
	case r.IdentitySource == "remote":
		if key := config.HistoryRemoteIdentity(r.Identity); key != "" {
			return historyKey{remote: key}
		}
		// Relative filesystem remotes are relative to each clone.
		if !filepath.IsAbs(r.Identity) && !strings.Contains(r.Identity, ":") {
			return historyKey{checkout: r.RootPath}
		}
		// Keep literal remotes (such as HTTP) separate from both normalized
		// host/path keys and identically spelled .roborev-id values.
		return historyKey{exactRemote: r.Identity}
	}
	return historyKey{exact: r.Identity}
}

type historyQuerier interface {
	QueryContext(context.Context, string, ...any) (*sql.Rows, error)
}

// Read the registry once, including sync-only rows. Hook deduplication uses
// the same connection as the insert so concurrent hooks cannot both win.
func historyRepos(ctx context.Context, q historyQuerier, checkout Repo) ([]historyRepo, error) {
	rows, err := q.QueryContext(ctx, "SELECT "+RepoColumns+" FROM repos ORDER BY root_path")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var repos []historyRepo
	remotes := make(map[string]historyKey)
	// A fresh checkout supplies the same remote evidence as a registered
	// one for this lookup, without creating a row or changing the source.
	if key := checkout.historyKey(); checkout.ID <= 0 && key.isRemote() {
		remotes[checkout.Identity] = key
	}
	for rows.Next() {
		r, err := ScanRepo(rows)
		if err != nil {
			return nil, err
		}
		key := r.historyKey()
		if key.isRemote() {
			remotes[r.Identity] = key
		}
		repos = append(repos, historyRepo{r, key})
	}
	// Legacy rows can join an exact remote URL. Only verified remotes
	// supply keys for matching other spellings of that URL.
	for i, r := range repos {
		if key, ok := remotes[r.Identity]; ok && r.IdentitySource == "" {
			repos[i].key = key
		}
	}
	return repos, rows.Err()
}

func historyIDs(repos []historyRepo, key historyKey) []int64 {
	ids := []int64{}
	for _, r := range repos {
		if r.key == key {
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
	repos, err := historyRepos(ctx, q, checkout)
	if err != nil {
		return nil, err
	}
	if checkout.ID <= 0 {
		if checkout.RootPath == "" {
			return nil, sql.ErrNoRows
		}
		return historyIDs(repos, checkout.historyKey()), nil
	}
	for _, r := range repos {
		if r.ID == checkout.ID {
			return historyIDs(repos, r.key), nil
		}
	}
	return nil, sql.ErrNoRows
}

// CheckoutHistory scopes reports to the same jobs as a checkout's job list.
type CheckoutHistory struct {
	CheckoutID int64
	RepoIDs    []int64
}

func (h CheckoutHistory) Filter() (string, []any) {
	o := CollectListJobsOptions(WithRepoIDs(h.RepoIDs), WithHistoryCheckout(h.CheckoutID))
	conditions, args := o.AppendHistoryFilter(nil, nil)
	return strings.Join(conditions, " AND "), args
}

// SearchRepoIDs keeps an explicit path exact. Names may span checkouts,
// but must still identify one repository.
func (db *DB) SearchRepoIDs(ctx context.Context, identifier string) ([]int64, error) {
	repos, err := historyRepos(ctx, db, Repo{})
	if err != nil {
		return nil, err
	}
	path := NormalizeRepoPathBestEffort(identifier)
	var named, exact []historyRepo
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
	for _, matches := range [][]historyRepo{named, exact} {
		if len(matches) == 0 {
			continue
		}
		key := matches[0].key
		for _, r := range matches[1:] {
			if r.key != key {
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
	if ids := historyIDs(repos, historyKey{remote: remote}); len(ids) > 0 {
		return ids, nil
	}
	return nil, sql.ErrNoRows
}

func RepoIDFilter(ids []int64) (string, []any) {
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
