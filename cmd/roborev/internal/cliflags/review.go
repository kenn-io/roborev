// Package cliflags validates command flag values.
package cliflags

import (
	"errors"

	"github.com/spf13/pflag"
)

// CheckReviewSelection rejects review flags that are empty or cannot be combined.
func CheckReviewSelection(flags *pflag.FlagSet) error {
	for _, check := range []struct{ name, message string }{
		{"since", "--since requires a commit"},
		{"branch", "--branch= requires a branch name (to review the current branch, use --branch)"},
		{"base", "--base requires a branch name"},
	} {
		if flags.Changed(check.name) && flags.Lookup(check.name).Value.String() == "" {
			return errors.New(check.message)
		}
	}

	branch := flags.Lookup("branch").Value.String() != ""
	since := flags.Lookup("since").Value.String() != ""
	dirty := flags.Lookup("dirty").Value.String() == "true"
	switch {
	case branch && dirty:
		return errors.New("cannot use --branch with --dirty")
	case branch && since:
		return errors.New("cannot use --branch with --since")
	case since && dirty:
		return errors.New("cannot use --since with --dirty")
	}
	return nil
}
