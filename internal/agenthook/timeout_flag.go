package agenthook

import (
	"fmt"
	"strconv"
	"time"
)

// TimeoutFlag accepts whole seconds as an integer or a duration.
type TimeoutFlag struct {
	Value *time.Duration
}

func (s *TimeoutFlag) String() string {
	if s.Value == nil {
		return time.Duration(0).String()
	}
	return s.Value.String()
}

func (s *TimeoutFlag) Set(v string) error {
	if n, err := strconv.Atoi(v); err == nil {
		*s.Value = time.Duration(n) * time.Second
		return nil
	}
	parsed, err := time.ParseDuration(v)
	if err != nil {
		return err
	}
	if parsed%time.Second != 0 {
		return fmt.Errorf("timeout must be a whole number of seconds, got %s", v)
	}
	*s.Value = parsed
	return nil
}

func (s *TimeoutFlag) Type() string {
	return "duration"
}
