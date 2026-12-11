package agent

import (
	"fmt"
	"maps"
	"reflect"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// filler gives every field it reaches a value no other field gets, so a
// clone that copies one field into another of the same type fails.
type filler struct {
	n       int
	visited map[reflect.Type]bool
}

// fill sets every string, bool, integer, float, complex, uintptr, array,
// slice, map, pointer and struct field of v, including unexported ones.
// Strings, integers, floats, complex numbers and uintptrs get a counter-based
// value that is unique per field; bools are always true because two bools
// cannot differ. Interface, func and channel fields are left alone. A
// slice, map or pointer whose type is already being filled further up (a
// self-referential type) is left nil.
func (f *filler) fill(v reflect.Value) {
	if !v.CanSet() && v.CanAddr() {
		v = reflect.NewAt(v.Type(), unsafe.Pointer(v.UnsafeAddr())).Elem()
	}
	f.n++
	switch v.Kind() {
	case reflect.String:
		v.SetString(fmt.Sprintf("v%d", f.n))
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		v.SetInt(int64(f.n))
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		v.SetUint(uint64(f.n))
	case reflect.Float32, reflect.Float64:
		v.SetFloat(float64(f.n) + 0.5)
	case reflect.Complex64, reflect.Complex128:
		v.SetComplex(complex(float64(f.n), float64(f.n)+0.5))
	case reflect.Array:
		for i := range v.Len() {
			f.fill(v.Index(i))
		}
	case reflect.Slice:
		if !f.enter(v.Type()) {
			return
		}
		defer f.leave(v.Type())
		s := reflect.MakeSlice(v.Type(), 1, 1)
		f.fill(s.Index(0))
		v.Set(s)
	case reflect.Map:
		if !f.enter(v.Type()) {
			return
		}
		defer f.leave(v.Type())
		m := reflect.MakeMap(v.Type())
		key := reflect.New(v.Type().Key()).Elem()
		f.fill(key)
		val := reflect.New(v.Type().Elem()).Elem()
		f.fill(val)
		m.SetMapIndex(key, val)
		v.Set(m)
	case reflect.Pointer:
		if !f.enter(v.Type()) {
			return
		}
		defer f.leave(v.Type())
		p := reflect.New(v.Type().Elem())
		f.fill(p.Elem())
		v.Set(p)
	case reflect.Struct:
		for _, field := range v.Fields() {
			f.fill(field)
		}
	}
}

func (f *filler) enter(t reflect.Type) bool {
	if f.visited[t] {
		return false
	}
	f.visited[t] = true
	return true
}

func (f *filler) leave(t reflect.Type) { delete(f.visited, t) }

func TestWithCommandChangesOnlyCommand(t *testing.T) {
	registryMu.RLock()
	agents := maps.Clone(registry)
	registryMu.RUnlock()

	var tested int
	for name, a := range agents {
		if _, ok := a.(commandCloner); !ok {
			continue
		}
		tested++
		variants := []string{""}
		if _, ok := a.(*ClaudeAgent); ok {
			variants = []string{"strict", "non-strict"}
		}
		for _, variant := range variants {
			t.Run(name+"/"+variant, func(t *testing.T) {
				orig := reflect.New(reflect.TypeOf(a).Elem())
				(&filler{visited: map[reflect.Type]bool{}}).fill(orig.Elem())
				if c, ok := reflect.TypeAssert[*ClaudeAgent](orig); ok {
					if variant == "non-strict" {
						c.strictPolicy = nil
					}
					if c.strictPolicy != nil {
						// A strict agent never resumes a session or runs agentic.
						c.Agentic = false
						c.SessionID = ""
					}
				}
				original := orig.Interface().(Agent)

				got := original.(commandCloner).WithCommand("/x")
				require.IsType(t, original, got)

				want := reflect.New(orig.Elem().Type())
				want.Elem().Set(orig.Elem())
				want.Elem().FieldByName("Command").SetString("/x")

				assert.Equal(t, want.Interface(), got)
				assert.NotEqual(t, "/x", orig.Elem().FieldByName("Command").String())
			})
		}
	}
	require.Positive(t, tested)
}

func TestPiWithCommandCopiesLaunchArgs(t *testing.T) {
	original := &PiAgent{Command: "pi", LaunchArgs: []string{"--a", "--b"}}

	clone := original.WithCommand("/x").(*PiAgent)
	original.LaunchArgs[0] = "--changed"

	assert.Equal(t, "/x", clone.Command)
	assert.Equal(t, []string{"--a", "--b"}, clone.LaunchArgs)
}
