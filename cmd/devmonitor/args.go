package main

import (
	"fmt"
	"strconv"
	"strings"
)

// args holds a command line parsed like Python's argparse with intermixed options:
// positionals in order, `--name value`, `--name=value` and boolean `--flag` anywhere.
type args struct {
	pos    []string
	opts   map[string][]string
	bools  map[string]bool
	errors []string
}

// parseArgs reads raw against the known options: valued names take a value, flags do not.
// A name in optional takes a value only when the next word is not an option.
func parseArgs(raw []string, valued, flags, optional []string) *args {
	a := &args{opts: map[string][]string{}, bools: map[string]bool{}}
	is := func(list []string, n string) bool {
		for _, x := range list {
			if x == n {
				return true
			}
		}
		return false
	}
	for i := 0; i < len(raw); i++ {
		w := raw[i]
		if w == "--" {
			a.pos = append(a.pos, raw[i+1:]...)
			break
		}
		if !strings.HasPrefix(w, "--") || w == "-" {
			a.pos = append(a.pos, w)
			continue
		}
		name, value, hasValue := strings.Cut(w[2:], "=")
		switch {
		case is(flags, name):
			a.bools[name] = true
		case is(valued, name):
			if !hasValue {
				if i+1 >= len(raw) {
					a.errors = append(a.errors, "--"+name+" needs a value")
					continue
				}
				i++
				value = raw[i]
			}
			a.opts[name] = append(a.opts[name], value)
		case is(optional, name):
			if !hasValue && i+1 < len(raw) && !strings.HasPrefix(raw[i+1], "--") {
				i++
				value = raw[i]
			}
			a.opts[name] = append(a.opts[name], value)
		default:
			a.errors = append(a.errors, "unknown option --"+name)
		}
	}
	return a
}

func (a *args) str(name string) string {
	if v := a.opts[name]; len(v) > 0 {
		return v[len(v)-1]
	}
	return ""
}

func (a *args) has(name string) bool { _, ok := a.opts[name]; return ok }

func (a *args) arg(i int) string {
	if i < len(a.pos) {
		return a.pos[i]
	}
	return ""
}

func (a *args) num(name string) (float64, bool, error) {
	s := a.str(name)
	if s == "" {
		return 0, false, nil
	}
	f, err := strconv.ParseFloat(s, 64)
	if err != nil {
		return 0, false, fmt.Errorf("--%s: not a number: %s", name, s)
	}
	return f, true, nil
}
