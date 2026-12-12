package daemon

import (
	"context"
	"log"
	"os"
	"path/filepath"
	"time"

	"go.kenn.io/roborev/internal/procutil"
)

type pathProbe struct {
	done chan struct{}
	ok   bool
}

// adoptLoginPATH shares a running probe. A caller can stop waiting while the probe continues.
func (c *agentHealthCache) adoptLoginPATH(ctx context.Context, wait time.Duration) bool {
	c.probeMu.Lock()
	if c.ctx.Err() != nil {
		c.probeMu.Unlock()
		return false
	}
	p := c.probe
	if p == nil {
		p = &pathProbe{done: make(chan struct{})}
		c.probe = p
		c.wg.Go(func() {
			path, err := c.probePATH(c.ctx)
			c.probeMu.Lock()
			if err == nil && c.ctx.Err() == nil {
				merged, added := procutil.AppendPathDirs(os.Getenv("PATH"), filepath.SplitList(path))
				if len(added) > 0 {
					if err = os.Setenv("PATH", merged); err == nil {
						log.Printf("Added login PATH directories: %v", added)
					}
				}
			}
			p.ok = err == nil && c.ctx.Err() == nil
			c.probe = nil
			close(p.done)
			c.probeMu.Unlock()
		})
	}
	c.probeMu.Unlock()
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-p.done:
		return p.ok
	case <-timer.C:
		return false
	case <-ctx.Done():
		return false
	}
}
