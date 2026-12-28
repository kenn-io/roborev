//go:build !linux && !darwin

package lifecycle

import (
	"context"
	"errors"
)

func LookupDaemonService(context.Context, int) (*DaemonService, error) { return nil, nil }

func serviceCgroup(int) (string, error) { return "", nil }

func userManagerAvailable(context.Context) bool { return false }

func UserServiceMainPID(context.Context, string) (int, error) { return 0, errors.ErrUnsupported }

func StartUserService(context.Context, string) error { return errors.ErrUnsupported }
