package lifecycle

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLaunchdDiscoveryUnsupportedServiceUnitIsUnknown(t *testing.T) {
	unit, err := serviceCgroup(os.Getpid())
	check := assert.New(t)
	check.Empty(unit)
	require.ErrorIs(t, err, errors.ErrUnsupported)
	check.False(discoveredOutsideService(os.Getpid()))
}
