package config

import (
	"net/url"
	"strings"
)

// TrackedIdentityMatches reports whether two remote identities name the same
// repository after a switch between HTTPS and SSH.
func TrackedIdentityMatches(stored, current string) bool {
	if (!isHTTPSRemote(stored) || !isSSHRemote(current)) && (!isSSHRemote(stored) || !isHTTPSRemote(current)) {
		return false
	}
	identity := RemoteIdentity(stored)
	return identity != "" && identity == RemoteIdentity(current)
}

// SameRemoteIdentity reports whether two supported remotes name the same repository.
func SameRemoteIdentity(a, b string) bool {
	if TrackedIdentityMatches(a, b) {
		return true
	}
	same := isHTTPSRemote(a) && isHTTPSRemote(b) ||
		isSSHRemote(a) && isSSHRemote(b) &&
			strings.HasPrefix(a, "ssh://") == strings.HasPrefix(b, "ssh://")
	// SCP paths are relative to the SSH user's home directory.
	if same && isSSHRemote(a) && !strings.HasPrefix(a, "ssh://") && scpUser(a) != scpUser(b) {
		return false
	}
	id := RemoteIdentity(a)
	return same && id != "" && id == RemoteIdentity(b)
}

func scpUser(remote string) string {
	user, _, found := strings.Cut(remote, "@")
	if found {
		return user
	}
	return ""
}

// RemoteIdentity returns a network remote's host and repository path.
func RemoteIdentity(remote string) string {
	if strings.Contains(remote, "://") {
		if !isHTTPSRemote(remote) && !strings.HasPrefix(remote, "http://") && !strings.HasPrefix(remote, "ssh://") {
			return ""
		}
		// Default ports do not change the remote host.
		if parsed, err := url.Parse(remote); err == nil && ((parsed.Scheme == "ssh" && parsed.Port() == "22") || (parsed.Scheme == "https" && parsed.Port() == "443")) {
			parsed.Host = strings.TrimSuffix(parsed.Host, ":"+parsed.Port())
			remote = parsed.String()
		}
	} else {
		host, path, ok := scpHostPath(remote)
		if !ok {
			return ""
		}
		remote = (&url.URL{Scheme: "ssh", Host: host, Path: "/" + path}).String()
	}
	return projectRemoteIdentity(remote)
}

func isHTTPSRemote(remote string) bool {
	return strings.HasPrefix(remote, "https://")
}

// isSSHRemote accepts ssh:// and SCP-style remotes whose path is relative to
// the SSH user's home.
func isSSHRemote(remote string) bool {
	_, path, ok := scpHostPath(remote)
	return strings.HasPrefix(remote, "ssh://") || (ok && !strings.HasPrefix(path, "/") && !strings.HasPrefix(path, `\`))
}

// scpHostPath returns the host and path of an SCP-style remote, [user@]host:path.
func scpHostPath(remote string) (string, string, bool) {
	if at, colon := strings.IndexByte(remote, '@'), strings.IndexByte(remote, ':'); at >= 0 && (colon < 0 || at < colon) {
		user, after := remote[:at], remote[at+1:]
		if user == "" || strings.ContainsAny(user, `:/\`) {
			return "", "", false
		}
		remote = after
	}
	var host, path string
	var ok bool
	if strings.HasPrefix(remote, "[") {
		host, path, ok = strings.Cut(remote, "]:")
		host += "]"
	} else {
		host, path, ok = strings.Cut(remote, ":")
	}
	return host, path, ok && host != "" && !strings.ContainsAny(host, `@/\`) && path != ""
}

// HistoryRemoteIdentity gives each supported remote one stable history key.
// Pairwise SSH/HTTPS matching is not transitive for user-relative SCP paths.
// Only the conventional git user can share those paths across transports.
func HistoryRemoteIdentity(remote string) string {
	if isHTTPSRemote(remote) || strings.HasPrefix(remote, "ssh://") || isSSHRemote(remote) && scpUser(remote) == "git" {
		return RemoteIdentity(remote)
	}
	return ""
}
