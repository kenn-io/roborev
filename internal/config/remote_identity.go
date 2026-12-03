package config

import (
	"net/url"
	"strings"
)

// TrackedIdentityMatches compares a recorded identity with the current identity.
func TrackedIdentityMatches(stored, current string) bool {
	if stored == current {
		return true
	}
	https := func(s string) bool { return strings.HasPrefix(s, "https://") }
	ssh := func(s string) bool {
		if strings.HasPrefix(s, "ssh://") {
			return true
		}
		rest := s
		if user, after, ok := strings.Cut(s, "@"); ok {
			if user == "" || strings.ContainsAny(user, `:/\`) {
				return false
			}
			rest = after
		}
		host, path, ok := strings.Cut(rest, ":")
		return ok && host != "" && !strings.ContainsAny(host, "@/\\") && path != "" && !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, `\`)
	}
	if (!https(stored) || !ssh(current)) && (!ssh(stored) || !https(current)) {
		return false
	}
	identity := func(remote string) string {
		if strings.HasPrefix(remote, "ssh://") {
			// Port 22 is the SSH default and does not change the remote host.
			if parsed, err := url.Parse(remote); err == nil && parsed.Port() == "22" {
				parsed.Host = strings.TrimSuffix(parsed.Host, ":22")
				remote = parsed.String()
			}
		}
		return projectRemoteIdentity(remote)
	}
	storedIdentity := identity(stored)
	return storedIdentity != "" && storedIdentity == identity(current)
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
	host, path, ok := strings.Cut(remote, ":")
	if ok && host != "" && !strings.ContainsAny(host, `@/\`) && path != "" && !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, `\`) {
		return projectRemoteIdentity(remote)
	}
	return ""
}
