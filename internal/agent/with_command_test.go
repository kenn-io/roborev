package agent

import (
	"reflect"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fillNonZero sets every settable or unexported field of v to a non-zero
// value. Interface, func and channel fields are left alone.
func fillNonZero(v reflect.Value) {
	if !v.CanSet() && v.CanAddr() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	switch v.Kind() {
	case reflect.String:
		v.SetString("x")
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(1)
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64:
		v.SetUint(1)
	case reflect.Slice:
		s := reflect.MakeSlice(v.Type(), 1, 1)
		fillNonZero(s.Index(0))
		v.Set(s)
	case reflect.Map:
		m := reflect.MakeMap(v.Type())
		val := reflect.New(v.Type().Elem()).Elem()
		fillNonZero(val)
		key := reflect.New(v.Type().Key()).Elem()
		fillNonZero(key)
		m.SetMapIndex(key, val)
		v.Set(m)
	case reflect.Pointer:
		p := reflect.New(v.Type().Elem())
		fillNonZero(p.Elem())
		v.Set(p)
	case reflect.Struct:
		for _, field := range v.Fields() {
			fillNonZero(field)
		}
	}
}

func TestWithCommandChangesOnlyCommand(t *testing.T) {
	var tested int
	for name, a := range registry {
		if _, ok := a.(commandCloner); !ok {
			continue
		}
		tested++
		t.Run(name, func(t *testing.T) {
			orig := reflect.New(reflect.TypeOf(a).Elem())
			fillNonZero(orig.Elem())
			if name == "claude-code" {
				// A strict agent never resumes a session or runs agentic.
				orig.Elem().FieldByName("Agentic").SetBool(false)
				orig.Elem().FieldByName("SessionID").SetString("")
			}
			original := orig.Interface().(Agent)

			got := original.(commandCloner).WithCommand("/x")
			require.IsType(t, original, got)

			want := reflect.New(orig.Elem().Type())
			want.Elem().Set(orig.Elem())
			want.Elem().FieldByName("Command").SetString("/x")

			assert.Equal(t, want.Interface(), got)
			assert.Equal(t, "x", orig.Elem().FieldByName("Command").String())
		})
	}
	require.Positive(t, tested)
}

func TestPiWithCommandCopiesLaunchArgs(t *testing.T) {
	original := &PiAgent{Command: "pi", LaunchArgs: []string{"--a", "--b"}}

	clone := original.WithCommand("/x").(*PiAgent)
	original.LaunchArgs[0] = "--changed"

	assert.Equal(t, "/x", clone.Command)
	assert.Equal(t, []string{"--a", "--b"}, clone.LaunchArgs)
	assert.False(t, slices.Equal(original.LaunchArgs, clone.LaunchArgs))
}
