//go:build integration

package main

import (
	"testing"

	"go.kenn.io/roborev/internal/testutil"
)

func initTestGitRepo(t *testing.T) string {
	t.Helper()
	tmpDir := t.TempDir()
	testutil.InitTestGitRepo(t, tmpDir)
	return tmpDir
}
