package reviewplan

import (
	"context"

	gitpkg "go.kenn.io/roborev/internal/git"
)

// ClassifierCommitMessage returns "subject\n\nbody" for the classifier prompt.
// Falls back to the provided subject if git is unreachable.
func ClassifierCommitMessage(ctx context.Context, repoPath, ref, fallbackSubject string) string {
	info, err := gitpkg.GetCommitInfoCtx(ctx, repoPath, ref)
	if err != nil || info == nil {
		return fallbackSubject
	}
	if info.Body == "" {
		return info.Subject
	}
	return info.Subject + "\n\n" + info.Body
}
