package config

import (
	"fmt"
	"strconv"
	"strings"
)

// parseTOML reads the subset of TOML that config.toml uses: top-level `key = value` lines with
// strings (basic or literal), integers, floats, booleans and arrays of those (arrays may span
// lines), and comments. Tables are skipped with their keys.
func parseTOML(text string) (map[string]any, error) {
	out := map[string]any{}
	lines := strings.Split(text, "\n")
	inTable := false
	for i := 0; i < len(lines); i++ {
		line := strings.TrimSpace(stripComment(lines[i]))
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "[") && !strings.Contains(line, "=") {
			inTable = true
			continue
		}
		key, rest, ok := strings.Cut(line, "=")
		if !ok {
			return nil, fmt.Errorf("line %d: expected key = value", i+1)
		}
		key = strings.Trim(strings.TrimSpace(key), `"`)
		rest = strings.TrimSpace(rest)
		// Arrays may continue on the next lines until the brackets balance.
		for strings.HasPrefix(rest, "[") && !balanced(rest) && i+1 < len(lines) {
			i++
			rest += " " + strings.TrimSpace(stripComment(lines[i]))
		}
		v, tail, err := parseValue(rest)
		if err != nil {
			return nil, fmt.Errorf("line %d: %v", i+1, err)
		}
		if strings.TrimSpace(tail) != "" {
			return nil, fmt.Errorf("line %d: unexpected %q", i+1, tail)
		}
		if !inTable {
			out[key] = v
		}
	}
	return out, nil
}

func stripComment(line string) string {
	inStr := byte(0)
	for i := 0; i < len(line); i++ {
		c := line[i]
		switch {
		case inStr != 0:
			if c == '\\' && inStr == '"' {
				i++
			} else if c == inStr {
				inStr = 0
			}
		case c == '"' || c == '\'':
			inStr = c
		case c == '#':
			return line[:i]
		}
	}
	return line
}

func balanced(s string) bool {
	depth, inStr := 0, byte(0)
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inStr != 0:
			if c == '\\' && inStr == '"' {
				i++
			} else if c == inStr {
				inStr = 0
			}
		case c == '"' || c == '\'':
			inStr = c
		case c == '[':
			depth++
		case c == ']':
			depth--
		}
	}
	return depth <= 0
}

func parseValue(s string) (any, string, error) {
	s = strings.TrimLeft(s, " \t")
	if s == "" {
		return nil, "", fmt.Errorf("missing value")
	}
	switch s[0] {
	case '"':
		var b strings.Builder
		for i := 1; i < len(s); i++ {
			c := s[i]
			if c == '"' {
				return b.String(), s[i+1:], nil
			}
			if c == '\\' && i+1 < len(s) {
				i++
				switch s[i] {
				case 'n':
					b.WriteByte('\n')
				case 't':
					b.WriteByte('\t')
				case '"', '\\':
					b.WriteByte(s[i])
				default:
					b.WriteByte('\\')
					b.WriteByte(s[i])
				}
				continue
			}
			b.WriteByte(c)
		}
		return nil, "", fmt.Errorf("unterminated string")
	case '\'':
		end := strings.IndexByte(s[1:], '\'')
		if end < 0 {
			return nil, "", fmt.Errorf("unterminated string")
		}
		return s[1 : 1+end], s[2+end:], nil
	case '[':
		var arr []any
		rest := strings.TrimLeft(s[1:], " \t")
		for {
			rest = strings.TrimLeft(rest, " \t")
			if strings.HasPrefix(rest, "]") {
				return arr, rest[1:], nil
			}
			v, tail, err := parseValue(rest)
			if err != nil {
				return nil, "", err
			}
			arr = append(arr, v)
			tail = strings.TrimLeft(tail, " \t")
			if strings.HasPrefix(tail, ",") {
				tail = tail[1:]
			}
			rest = tail
		}
	}
	end := strings.IndexAny(s, ",] \t")
	if end < 0 {
		end = len(s)
	}
	word, tail := s[:end], s[end:]
	switch word {
	case "true":
		return true, tail, nil
	case "false":
		return false, tail, nil
	}
	clean := strings.ReplaceAll(word, "_", "")
	if n, err := strconv.ParseInt(clean, 10, 64); err == nil {
		return n, tail, nil
	}
	if f, err := strconv.ParseFloat(clean, 64); err == nil {
		return f, tail, nil
	}
	return nil, "", fmt.Errorf("bad value %q", word)
}
