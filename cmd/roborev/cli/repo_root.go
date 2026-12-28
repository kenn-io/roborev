package cli

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
)

var ErrNotGitRepository = errors.New("not in a git repository")

func FindRepoRoot(dir string) (string, error) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		ok, err := hasGitMetadata(dir)
		if err != nil {
			return "", err
		}
		if ok {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", ErrNotGitRepository
		}
		dir = parent
	}
}

func hasGitMetadata(dir string) (bool, error) {
	gitPath := filepath.Join(dir, ".git")
	info, err := os.Stat(gitPath)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	if !info.IsDir() {
		data, err := os.ReadFile(gitPath)
		if err != nil {
			return false, err
		}
		return hasGitFileMetadata(dir, data)
	}

	return hasGitDirMetadata(gitPath)
}

func hasGitFileMetadata(dir string, data []byte) (bool, error) {
	gitDir, ok := strings.CutPrefix(strings.TrimSpace(string(data)), "gitdir:")
	if !ok {
		return false, nil
	}
	gitDir = strings.TrimSpace(gitDir)
	if gitDir == "" {
		return false, nil
	}
	if !filepath.IsAbs(gitDir) {
		gitDir = filepath.Join(dir, gitDir)
	}
	return hasGitDirMetadata(gitDir)
}

func hasGitDirMetadata(gitPath string) (bool, error) {
	headInfo, err := os.Stat(filepath.Join(gitPath, "HEAD"))
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, err
	}
	return !headInfo.IsDir(), nil
}
