// Package featureflags evaluates the CLI's own feature flags: Flagsmith on
// Flagsmith.
//
// Flags are declared here, in code, each with a default. At startup the CLI
// reads the last evaluation from a disk cache — never the network — and, when
// that is stale, refreshes it in a detached background process for the next
// invocation. Users override any flag with FLAGSMITH_ON_FLAGSMITH_OVERRIDES or
// --self-flag.
//
// A flag resolves, in order of precedence, to: a user override, the cached
// remote evaluation, the default in code.
package featureflags

import (
	"sort"
)

// The CLI's feature flags. Every flag is created off in Flagsmith, so its default
// here should match until it is deliberately rolled out.
var (
	// LoadingAnimation gates the waving flag drawn while requests are in flight.
	LoadingAnimation = NewBool("loading_animation", false,
		"Wave a flag on stderr while requests are in flight")
)

// definition is one registered flag.
type definition struct {
	name        string
	description string
	enabled     bool
	value       any
}

var registry = map[string]*definition{}

func register(d *definition) {
	if _, dup := registry[d.name]; dup {
		panic("featureflags: " + d.name + " registered twice")
	}
	registry[d.name] = d
}

// names returns every registered flag name, sorted.
func names() []string {
	out := make([]string, 0, len(registry))
	for name := range registry {
		out = append(out, name)
	}
	sort.Strings(out)
	return out
}

// Bool is a flag read for its enabled state alone.
type Bool struct{ d *definition }

// NewBool registers a boolean flag. Call it from a package-level var
// declaration, so every flag is known before any command runs.
func NewBool(name string, enabled bool, description string) Bool {
	d := &definition{name: name, description: description, enabled: enabled}
	register(d)
	return Bool{d}
}

// Name is the flag's feature name in Flagsmith.
func (b Bool) Name() string { return b.d.name }

// Enabled reports whether the flag is on.
func (b Bool) Enabled() bool { return current().resolve(b.d.name).Enabled }

// Scalar is the set of value types a remote config flag can hold.
type Scalar interface {
	string | int | float64 | bool
}

// Value is a remote config flag: its value is used when the flag is enabled,
// and the default otherwise — or when the value doesn't fit T.
type Value[T Scalar] struct {
	d   *definition
	def T
}

// NewValue registers a remote config flag, enabled by default with value def.
func NewValue[T Scalar](name string, def T, description string) Value[T] {
	d := &definition{name: name, description: description, enabled: true, value: def}
	register(d)
	return Value[T]{d: d, def: def}
}

// Name is the flag's feature name in Flagsmith.
func (v Value[T]) Name() string { return v.d.name }

// Get returns the flag's value: the resolved one when enabled and of type T,
// the default otherwise.
func (v Value[T]) Get() T {
	f := current().resolve(v.d.name)
	if !f.Enabled {
		return v.def
	}
	if t, ok := coerce[T](f.Value); ok {
		return t
	}
	return v.def
}

// coerce fits a JSON-decoded value to T. JSON numbers decode as float64, so an
// integral float fits an int.
func coerce[T Scalar](v any) (T, bool) {
	var zero T
	if t, ok := v.(T); ok {
		return t, true
	}
	switch any(zero).(type) {
	case int:
		if f, ok := v.(float64); ok && f == float64(int(f)) {
			return any(int(f)).(T), true
		}
	case float64:
		if i, ok := v.(int); ok {
			return any(float64(i)).(T), true
		}
	}
	return zero, false
}
