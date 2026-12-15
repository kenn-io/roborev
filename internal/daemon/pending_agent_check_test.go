package daemon

import (
	"context"
	"testing"
	"testing/synctest"

	"github.com/stretchr/testify/assert"

	"go.kenn.io/roborev/internal/config"
	"go.kenn.io/roborev/internal/storage"
)

func TestFirstAgentCheckPending(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		c := newAgentHealthCache()
		c.run = func(context.Context, *config.Config) (storage.ComponentHealth, agentAvailability) {
			close(started)
			<-release
			return storage.ComponentHealth{Name: "agents", Healthy: false}, agentAvailability{automaticSignIn: "sign in"}
		}
		defer c.stop()
		defer close(release)
		cfg := config.DefaultConfig()
		c.start(cfg)
		<-started

		assert.False(t, c.observe(cfg).Healthy)
		availability := c.observeAvailability(cfg)
		assert.False(t, availability.manual)
		assert.False(t, availability.automatic)
		assert.Empty(t, availability.manualSignIn)
		assert.Empty(t, availability.automaticSignIn)
	})
}
