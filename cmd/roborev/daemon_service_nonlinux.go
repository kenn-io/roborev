//go:build !linux

package main

// takeoverUnitIsRoborev matches the systemd unit name literally.
func takeoverUnitIsRoborev(unit string) bool { return unit == "roborev.service" }

// takeoverOwnsDaemon reports whether a service owns the daemon at pid.
func takeoverOwnsDaemon(s *daemonService, pid int) bool {
	return s != nil && (s.unit == "roborev.service" || s.mainPID == pid)
}
