package config

import (
	"bytes"
	"context"
	"os"
	"sync"
)

// RepoConfigCache loads repository configs for daemon pollers that read every
// registered repository's config on each pass. Each load rereads the file and
// parses it again only when its bytes changed, so every edit is seen on the
// next load. Loads share the parsed config; callers must not modify it.
type RepoConfigCache struct {
	mu      sync.Mutex
	entries map[string]repoConfigCacheEntry
}

type repoConfigCacheEntry struct {
	data []byte
	cfg  *RepoConfig
	err  error
}

// Load returns what LoadRepoConfig would return for repoPath.
func (c *RepoConfigCache) Load(ctx context.Context, repoPath string) (*RepoConfig, error) {
	path := RepoConfigPathCtx(ctx, repoPath)
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if entry, ok := c.entries[path]; ok && bytes.Equal(entry.data, data) {
		return entry.cfg, entry.err
	}
	cfg, _, err := parseRepoConfig(data)
	if c.entries == nil {
		c.entries = map[string]repoConfigCacheEntry{}
	}
	c.entries[path] = repoConfigCacheEntry{data: data, cfg: cfg, err: err}
	return cfg, err
}
