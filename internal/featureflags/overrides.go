package featureflags

import (
	"encoding/json"
	"fmt"
	"strings"
)

// Override is a user's local setting for one flag.
type Override struct {
	Name    string
	Enabled bool
	// Value is set by name=value, when HasValue; otherwise the flag's value is
	// left as resolved. Value may be nil, for name=null.
	Value    any
	HasValue bool
}

// ParseOverrides reads overrides in the spirit of GODEBUG: a comma-separated
// list where `name` enables a flag, `-name` disables it, and `name=value`
// enables it with a value — parsed as JSON when it is valid JSON, else taken as
// a string. Later entries win. Malformed entries and unknown flags produce
// warnings, never errors: an override is a local experiment, and must not break
// a command.
func ParseOverrides(specs ...string) (map[string]Override, []string) {
	out := map[string]Override{}
	var warnings []string
	for _, spec := range specs {
		for _, item := range strings.Split(spec, ",") {
			item = strings.TrimSpace(item)
			if item == "" {
				continue
			}
			o, err := parseOverride(item)
			if err != nil {
				warnings = append(warnings, err.Error())
				continue
			}
			if _, known := registry[o.Name]; !known {
				warnings = append(warnings, fmt.Sprintf("ignoring override for unknown feature flag %q (see `flagsmith self flag list`)", o.Name))
				continue
			}
			out[o.Name] = o
		}
	}
	return out, warnings
}

func parseOverride(item string) (Override, error) {
	if name, ok := strings.CutPrefix(item, "-"); ok {
		if name == "" || strings.Contains(name, "=") {
			return Override{}, fmt.Errorf("ignoring malformed feature flag override %q (want name, -name or name=value)", item)
		}
		return Override{Name: name}, nil
	}
	name, raw, hasValue := strings.Cut(item, "=")
	if name == "" {
		return Override{}, fmt.Errorf("ignoring malformed feature flag override %q (want name, -name or name=value)", item)
	}
	o := Override{Name: name, Enabled: true}
	if hasValue {
		o.Value, o.HasValue = parseValue(raw), true
	}
	return o, nil
}

// parseValue reads a JSON scalar, else the raw string: `50` is a number, `true`
// a boolean, `"50"` and `hello` are strings.
func parseValue(raw string) any {
	var v any
	if err := json.Unmarshal([]byte(raw), &v); err == nil {
		switch v.(type) {
		case string, float64, bool, nil:
			return v
		}
	}
	return raw
}
