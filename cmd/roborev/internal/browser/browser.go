// Package browser opens URLs in the user's web browser.
package browser

import (
	"os/exec"
	"runtime"
	"time"
)

const openerFailureWindow = 250 * time.Millisecond

var (
	goos         = runtime.GOOS
	startCommand = func(name string, args ...string) (func() error, error) {
		command := exec.Command(name, args...)
		if err := command.Start(); err != nil {
			return nil, err
		}
		return command.Wait, nil
	}
	// Open opens target in the browser. Tests may replace it.
	Open = platformOpen
)

func platformOpen(target string) error {
	var name string
	var args []string
	switch goos {
	case "darwin":
		name, args = "open", []string{target}
	case "windows":
		name, args = "rundll32", []string{"url.dll,FileProtocolHandler", target}
	default:
		name, args = "xdg-open", []string{target}
	}

	wait, err := startCommand(name, args...)
	if err != nil {
		return err
	}
	result := make(chan error, 1)
	go func() { result <- wait() }()
	select {
	case err := <-result:
		return err
	case <-time.After(openerFailureWindow):
		return nil
	}
}
