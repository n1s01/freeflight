// Package jx reads loosely typed JSON values (map[string]any trees) the way the transcript and config need: a
// missing or mistyped field is the zero value, never a panic.
package jx

import (
	"encoding/json"
	"fmt"
	"math"
	"strconv"
)

// M is a JSON object.
type M = map[string]any

// Str is m[key] when it is a string, else "".
func Str(m M, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return s
}

// Truthy is Python's truthiness of a JSON value.
func Truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	case int64:
		return x != 0
	case json.Number:
		f, _ := x.Float64()
		return f != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

// Float is a number field (or a numeric string), ok false otherwise.
func Float(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, !math.IsNaN(x)
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case string:
		f, err := strconv.ParseFloat(x, 64)
		return f, err == nil
	}
	return 0, false
}

// Int is an integer field or 0.
func Int(v any) int {
	f, ok := Float(v)
	if !ok {
		return 0
	}
	return int(f)
}

// IsNumber reports whether v is a JSON number (not a string).
func IsNumber(v any) bool {
	switch v.(type) {
	case float64, int, int64, json.Number:
		return true
	}
	return false
}

// Map is m[key] when it is an object.
func Map(m M, key string) M {
	if m == nil {
		return nil
	}
	x, _ := m[key].(map[string]any)
	return x
}

// List is m[key] when it is an array.
func List(m M, key string) []any {
	if m == nil {
		return nil
	}
	x, _ := m[key].([]any)
	return x
}

// Maps keeps the objects of a list.
func Maps(v any) []M {
	l, _ := ToAny(v).([]any)
	out := make([]M, 0, len(l))
	for _, x := range l {
		if m, ok := x.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// Copy is a shallow copy of an object.
func Copy(m M) M {
	out := make(M, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

// DeepCopy copies through JSON, so nothing is shared.
func DeepCopy(v any) any {
	raw, err := json.Marshal(v)
	if err != nil {
		return v
	}
	var out any
	_ = json.Unmarshal(raw, &out)
	return out
}

// ToAny turns typed values ([]M, []string, M) into the []any / map[string]any shapes json.Unmarshal produces, so
// type switches on stored values work whichever way they were built.
func ToAny(v any) any {
	switch x := v.(type) {
	case []M:
		out := make([]any, len(x))
		for i, m := range x {
			out[i] = m
		}
		return out
	case []string:
		out := make([]any, len(x))
		for i, s := range x {
			out[i] = s
		}
		return out
	}
	return v
}

// List of maps as []any.
func Items(ms []M) []any {
	out := make([]any, len(ms))
	for i, m := range ms {
		out[i] = m
	}
	return out
}

// Text renders a scalar as Python's str() would for the common cases.
func Text(v any) string {
	switch x := v.(type) {
	case nil:
		return "None"
	case string:
		return x
	case float64:
		if x == math.Trunc(x) && math.Abs(x) < 1e15 {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	case bool:
		if x {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}
