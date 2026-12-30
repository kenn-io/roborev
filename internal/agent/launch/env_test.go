package launch

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFilterEnv(t *testing.T) {
	tests := []struct {
		name     string
		env      []string
		keys     []string
		expected []string
	}{
		{
			name:     "SingleKey",
			env:      []string{"PATH=/bin", "KEY=secret", "OTHER=val"},
			keys:     []string{"KEY"},
			expected: []string{"PATH=/bin", "OTHER=val"},
		},
		{
			name:     "MultipleKeys",
			env:      []string{"PATH=/bin", "KEY1=s1", "KEY2=s2", "HOME=/home"},
			keys:     []string{"KEY1", "KEY2"},
			expected: []string{"PATH=/bin", "HOME=/home"},
		},
		{
			name:     "ExactMatchOnly",
			env:      []string{"PRE_KEY=1", "KEY=1", "KEY_POST=1"},
			keys:     []string{"KEY"},
			expected: []string{"PRE_KEY=1", "KEY_POST=1"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)

			got := FilterEnv(tt.env, tt.keys...)
			assert.Equal(tt.expected, got)
		})
	}
}
