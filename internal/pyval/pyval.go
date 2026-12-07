// Package pyval holds small helpers that give decoded JSON values (map[string]any, []any,
// string, int64, float64, bool, nil) the semantics the Python version relied on: truthiness,
// str(), int(), "a or b", equality, whitespace and line splitting, and pathlib-style paths.
package pyval

import (
	"fmt"
	"math"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unicode"
)

// Truthy is Python's bool(v) for decoded JSON values.
func Truthy(v any) bool {
	switch t := v.(type) {
	case nil:
		return false
	case bool:
		return t
	case string:
		return t != ""
	case int64:
		return t != 0
	case int:
		return t != 0
	case float64:
		return t != 0
	case map[string]any:
		return len(t) > 0
	case []any:
		return len(t) > 0
	case []string:
		return len(t) > 0
	}
	rv := reflect.ValueOf(v)
	switch rv.Kind() {
	case reflect.Map, reflect.Slice:
		return rv.Len() > 0
	}
	return true
}

// Or returns the first truthy value, else the last one (Python's "a or b or c").
func Or(vs ...any) any {
	for _, v := range vs {
		if Truthy(v) {
			return v
		}
	}
	if len(vs) == 0 {
		return nil
	}
	return vs[len(vs)-1]
}

// Str is Python's str(v).
func Str(v any) string {
	switch t := v.(type) {
	case nil:
		return "None"
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	case int64:
		return strconv.FormatInt(t, 10)
	case int:
		return strconv.Itoa(t)
	case float64:
		return floatRepr(t)
	}
	return Repr(v)
}

// StrOr is str(v or "") : falsy values give "".
func StrOr(v any) string {
	if !Truthy(v) {
		return ""
	}
	return Str(v)
}

func floatRepr(f float64) string {
	switch {
	case math.IsInf(f, 1):
		return "inf"
	case math.IsInf(f, -1):
		return "-inf"
	case math.IsNaN(f):
		return "nan"
	}
	abs := math.Abs(f)
	var s string
	if abs != 0 && (abs < 1e-4 || abs >= 1e16) {
		s = strconv.FormatFloat(f, 'e', -1, 64)
		// Python writes 1e+16 / 1e-05: two-digit exponents at least, like Go.
	} else {
		s = strconv.FormatFloat(f, 'f', -1, 64)
		if !strings.Contains(s, ".") {
			s += ".0"
		}
	}
	return s
}

// Repr approximates Python's repr(v) for decoded JSON values.
func Repr(v any) string {
	switch t := v.(type) {
	case string:
		if strings.Contains(t, "'") && !strings.Contains(t, `"`) {
			return `"` + t + `"`
		}
		return "'" + strings.ReplaceAll(strings.ReplaceAll(t, `\`, `\\`), "'", `\'`) + "'"
	case map[string]any:
		keys := make([]string, 0, len(t))
		for k := range t {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		parts := make([]string, 0, len(keys))
		for _, k := range keys {
			parts = append(parts, Repr(k)+": "+Repr(t[k]))
		}
		return "{" + strings.Join(parts, ", ") + "}"
	case []any:
		parts := make([]string, 0, len(t))
		for _, x := range t {
			parts = append(parts, Repr(x))
		}
		return "[" + strings.Join(parts, ", ") + "]"
	case nil, bool, int64, int, float64:
		return Str(v)
	}
	return fmt.Sprint(v)
}

// Int is Python's int(v or 0) without raising: unparsable values give 0.
func Int(v any) int64 {
	switch t := v.(type) {
	case int64:
		return t
	case int:
		return int64(t)
	case float64:
		if math.IsNaN(t) || math.IsInf(t, 0) {
			return 0
		}
		return int64(t)
	case bool:
		if t {
			return 1
		}
		return 0
	case string:
		i, err := strconv.ParseInt(Strip(t), 10, 64)
		if err != nil {
			return 0
		}
		return i
	}
	return 0
}

// Float is float(v or 0) without raising.
func Float(v any) float64 {
	switch t := v.(type) {
	case float64:
		return t
	case int64:
		return float64(t)
	case int:
		return float64(t)
	case bool:
		if t {
			return 1
		}
	case string:
		f, err := strconv.ParseFloat(Strip(t), 64)
		if err == nil {
			return f
		}
	}
	return 0
}

// IsNumber reports whether v is an int64, int or float64.
func IsNumber(v any) bool {
	switch v.(type) {
	case int64, int, float64:
		return true
	}
	return false
}

// Equal is Python's == for decoded JSON values (numbers compare by value).
func Equal(a, b any) bool {
	if IsNumber(a) && IsNumber(b) {
		return Float(a) == Float(b)
	}
	return reflect.DeepEqual(a, b)
}

// EqualStr reports whether v is the string s.
func EqualStr(v any, s string) bool {
	x, ok := v.(string)
	return ok && x == s
}

// Map returns v as a map, or nil.
func Map(v any) map[string]any {
	m, _ := v.(map[string]any)
	return m
}

// List returns v as a list, or nil.
func List(v any) []any {
	l, _ := v.([]any)
	return l
}

// SetDefault is dict.setdefault(key, def): it returns the existing value or stores def.
func SetDefault(m map[string]any, key string, def any) any {
	if v, ok := m[key]; ok {
		return v
	}
	m[key] = def
	return def
}

// SetDefaultMap is SetDefault for a map value; a present non-map value is replaced.
func SetDefaultMap(m map[string]any, key string) map[string]any {
	if v, ok := m[key].(map[string]any); ok {
		return v
	}
	v := map[string]any{}
	m[key] = v
	return v
}

// SortedKeys returns the keys of m in sorted order.
func SortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// IsSpace is Python's str.isspace for one character.
func IsSpace(r rune) bool {
	return unicode.IsSpace(r) || (r >= 0x1c && r <= 0x1f)
}

// Fields is Python's str.split() without arguments.
func Fields(s string) []string { return strings.FieldsFunc(s, IsSpace) }

// Strip is Python's str.strip() without arguments.
func Strip(s string) string { return strings.TrimFunc(s, IsSpace) }

// SplitLines is Python's str.splitlines().
func SplitLines(s string) []string {
	var out []string
	rs := []rune(s)
	start := 0
	for i := 0; i < len(rs); i++ {
		switch rs[i] {
		case '\n', '\v', '\f', 0x1c, 0x1d, 0x1e, 0x85, 0x2028, 0x2029:
			out = append(out, string(rs[start:i]))
			start = i + 1
		case '\r':
			out = append(out, string(rs[start:i]))
			if i+1 < len(rs) && rs[i+1] == '\n' {
				i++
			}
			start = i + 1
		}
	}
	if start < len(rs) {
		out = append(out, string(rs[start:]))
	}
	return out
}

// Cut is s[:n] in code points.
func Cut(s string, n int) string {
	if n < 0 {
		n = 0
	}
	count := 0
	for i := range s {
		if count == n {
			return s[:i]
		}
		count++
	}
	return s
}

// RuneLen is len(s) in code points.
func RuneLen(s string) int { return len([]rune(s)) }

// CleanPath is str(pathlib.PurePosixPath(p)): repeated slashes and "." parts go, ".." stays,
// no trailing slash. An empty path is ".".
func CleanPath(p string) string {
	if p == "" {
		return "."
	}
	prefix := ""
	if strings.HasPrefix(p, "//") && !strings.HasPrefix(p, "///") {
		prefix = "//"
	} else if strings.HasPrefix(p, "/") {
		prefix = "/"
	}
	var parts []string
	for _, x := range strings.Split(p, "/") {
		if x != "" && x != "." {
			parts = append(parts, x)
		}
	}
	joined := prefix + strings.Join(parts, "/")
	if joined == "" {
		return "."
	}
	return joined
}

// PathName is pathlib's .name of a cleaned path.
func PathName(p string) string {
	p = CleanPath(p)
	if p == "." || strings.Trim(p, "/") == "" {
		return ""
	}
	return p[strings.LastIndex(p, "/")+1:]
}

// PathParents is pathlib's [p, *p.parents] for a path.
func PathParents(p string) []string {
	p = CleanPath(p)
	out := []string{p}
	for {
		name := PathName(p)
		if name == "" {
			return out
		}
		parent := strings.TrimSuffix(p[:len(p)-len(name)], "/")
		if parent == "" {
			if strings.HasPrefix(p, "/") {
				parent = p[:len(p)-len(name)]
			} else {
				parent = "."
			}
		}
		out = append(out, parent)
		p = parent
	}
}

// WithoutSuffix is pathlib's with_suffix("") for a cleaned path.
func WithoutSuffix(p string) string {
	p = CleanPath(p)
	name := PathName(p)
	i := strings.LastIndex(name, ".")
	if i <= 0 || i == len(name)-1 {
		return p
	}
	return p[:len(p)-(len(name)-i)]
}
