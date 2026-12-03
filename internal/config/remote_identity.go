package config

import "strings"

// TrackedIdentityMatches compares a recorded identity with the current identity.
func TrackedIdentityMatches(stored, storedSource, current, currentSource string) bool {
	if stored == current {
		return true
	}
	if storedSource != "remote" || currentSource != "remote" {
		return false
	}
	https := func(s string) bool { return strings.HasPrefix(s, "https://") }
	ssh := func(s string) bool {
		if strings.HasPrefix(s, "ssh://") {
			return true
		}
		rest, ok := strings.CutPrefix(s, "git@")
		if !ok {
			return false
		}
		_, path, ok := strings.Cut(rest, ":")
		return ok && path != "" && !strings.HasPrefix(path, "/")
	}
	if !(https(stored) && ssh(current) || ssh(stored) && https(current)) {
		return false
	}
	identity := projectRemoteIdentity(stored)
	return identity != "" && identity == projectRemoteIdentity(current)
}

// RemoteIdentity returns a network remote's host and repository path.
func RemoteIdentity(remote string) string {
	if strings.HasPrefix(remote, "https://") || strings.HasPrefix(remote, "http://") || strings.HasPrefix(remote, "ssh://") {
		return projectRemoteIdentity(remote)
	}
	user, _, ok := strings.Cut(remote, "@")
	if ok && user != "" && !strings.ContainsAny(user, `/\`) {
		return projectRemoteIdentity(remote)
	}
	return ""
}
