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
	started time.Time
	done    chan struct{}
	ok      bool
}

// adoptLoginPATH shares a probe started after the caller's evidence, or queues one.
func (c *agentHealthCache) adoptLoginPATH(ctx context.Context, wait time.Duration, since time.Time) bool {
	c.probeMu.Lock()
	if c.ctx.Err() != nil {
		c.probeMu.Unlock()
		return false
	}
	p := c.probe
	if p == nil {
		p = c.startPathProbeLocked()
	} else if p.started.Before(since) {
		if c.nextProbe == nil {
			c.nextProbe = &pathProbe{done: make(chan struct{})}
		}
		p = c.nextProbe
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

func (c *agentHealthCache) startPathProbeLocked() *pathProbe {
	p := c.nextProbe
	if p == nil {
		p = &pathProbe{done: make(chan struct{})}
	}
	c.nextProbe = nil
	p.started = time.Now()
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
		close(p.done)
		c.probe = nil
		if c.nextProbe != nil {
			if c.ctx.Err() == nil {
				c.startPathProbeLocked()
			} else {
				close(c.nextProbe.done)
				c.nextProbe = nil
			}
		}
		c.probeMu.Unlock()
	})
	return p
}
