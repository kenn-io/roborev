package lifecycle

import (
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestExtendServiceStartTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		oldNotify, oldEvery, oldTimeout := notifyService, takeoverExtendEvery, takeoverExtendTimeout
		t.Cleanup(func() { notifyService, takeoverExtendEvery, takeoverExtendTimeout = oldNotify, oldEvery, oldTimeout })
		takeoverExtendEvery = time.Second
		takeoverExtendTimeout = 2 * time.Second
		notifications := make(chan string, 3)
		notifyService = func(state string) { notifications <- state }
		stop := extendServiceStartTimeout()
		assert.Equal(t, "EXTEND_TIMEOUT_USEC=2000000", <-notifications)
		assert.Equal(t, "EXTEND_TIMEOUT_USEC=2000000", <-notifications)
		stop()
		time.Sleep(time.Second)
		assert.Empty(t, notifications)
	})
}
