// Package secretfile guards the secret file paths handed to kit/secretref.
package secretfile

import (
	"strings"

	"go.kenn.io/kit/secretref"
)

// CheckPath refuses a path with leading or trailing whitespace. secretref
// trims it, which would select a different file. The error omits the path.
func CheckPath(path string) error {
	if path != strings.TrimSpace(path) {
		return &secretref.SourceError{Source: "file:", Reason: "file path has leading or trailing whitespace"}
	}
	return nil
}

// Resolve reads the private secret file at exactly path.
func Resolve(path string) (secretref.Secret, error) {
	if err := CheckPath(path); err != nil {
		return secretref.Secret{}, err
	}
	return secretref.Ref{File: path}.Resolve()
}
