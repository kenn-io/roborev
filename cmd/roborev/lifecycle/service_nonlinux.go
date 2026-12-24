//go:build !linux

package lifecycle

// takeoverUnitIsRoborev matches the systemd unit name literally.
func takeoverUnitIsRoborev(unit string) bool { return unit == "roborev.service" }

// takeoverOwnsDaemon reports whether a service owns the daemon at pid.
func takeoverOwnsDaemon(s *DaemonService, pid int) bool {
	return s != nil && (s.Unit == "roborev.service" || s.MainPID == pid)
}
