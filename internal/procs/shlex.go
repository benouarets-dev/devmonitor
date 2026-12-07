package procs

import (
	"errors"
	"strings"
)

// ErrUnterminated is returned by ShellSplit for an open quote or a trailing backslash.
var ErrUnterminated = errors.New("unterminated quote or escape")

// ShellSplit splits s like a POSIX shell (Python's shlex.split): whitespace separates
// words, single quotes are literal, double quotes allow \\ \" \$ \` escapes, and a
// backslash outside quotes escapes the next character.
func ShellSplit(s string) ([]string, error) {
	var out []string
	var word strings.Builder
	inWord := false
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		switch {
		case r == ' ' || r == '\t' || r == '\n' || r == '\r':
			if inWord {
				out = append(out, word.String())
				word.Reset()
				inWord = false
			}
		case r == '\\':
			if i+1 >= len(runes) {
				return nil, ErrUnterminated
			}
			i++
			if runes[i] != '\n' {
				word.WriteRune(runes[i])
			}
			inWord = true
		case r == '\'':
			j := i + 1
			for j < len(runes) && runes[j] != '\'' {
				j++
			}
			if j >= len(runes) {
				return nil, ErrUnterminated
			}
			word.WriteString(string(runes[i+1 : j]))
			i = j
			inWord = true
		case r == '"':
			j := i + 1
			for ; j < len(runes) && runes[j] != '"'; j++ {
				if runes[j] == '\\' && j+1 < len(runes) && strings.ContainsRune("\\\"$`\n", runes[j+1]) {
					j++
				}
				word.WriteRune(runes[j])
			}
			if j >= len(runes) {
				return nil, ErrUnterminated
			}
			i = j
			inWord = true
		default:
			word.WriteRune(r)
			inWord = true
		}
	}
	if inWord {
		out = append(out, word.String())
	}
	return out, nil
}

// ShellQuote quotes s for a POSIX shell like Python's shlex.quote: safe strings stay as
// they are, anything else goes into single quotes.
func ShellQuote(s string) string {
	if s == "" {
		return "''"
	}
	safe := true
	for _, r := range s {
		if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' ||
			strings.ContainsRune("@%+=:,./-_", r)) {
			safe = false
			break
		}
	}
	if safe {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'"'"'`) + "'"
}
