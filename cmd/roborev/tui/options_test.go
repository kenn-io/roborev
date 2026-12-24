package tui

// withExternalIODisabled disables daemon/config/git calls in newModel.
func withExternalIODisabled() option {
	return func(o *options) { o.disableExternalIO = true }
}

// withAutoFilterBranch simulates [tui] filter_branch config in tests.
func withAutoFilterBranch(branch string) option {
	return func(o *options) {
		o.autoFilterBranch = true
		o.cwdBranch = branch
	}
}

// withAutoFilterRepo simulates [tui] filter_repo config in tests.
func withAutoFilterRepo(repo string) option {
	return func(o *options) {
		o.autoFilterRepo = true
		o.cwdRepoRoot = repo
	}
}

// withCwdCheckout simulates launching from a checkout with no
// [tui] filter config set.
func withCwdCheckout(repoRoot, worktreePath, branch string) option {
	return func(o *options) {
		o.cwdRepoRoot = repoRoot
		o.cwdWorktreePath = worktreePath
		o.cwdBranch = branch
	}
}

func withCwdRepoIdentity(identity string) option {
	return func(o *options) { o.cwdRepoIdentity = identity }
}
