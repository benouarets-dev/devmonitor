// Package procs finds running coding agents by process scan, for agents without an adapter.
//
// The engine scans every few seconds and shows each agent process that no adapter reports
// as a minimal session ("source": "process"). Claude Code is left out: its own registry
// already covers it.
//
// Signatures are a table: an agent matches when the basename of the executable, or of the
// script an interpreter (node, bun, python, deno) runs, is one of Names, or when the real
// path of that script contains one of Paths. Only the topmost matching process of a tree
// counts (a node wrapper and its native child are one agent). Electron helpers (--type=)
// never count.
//
// Linux reads /proc (cached per pid, see Scanner); macOS uses ps and lsof for the working
// directory.
package procs

import (
	"os"
	"path/filepath"
	"strings"
)

// Interpreters run a script whose path identifies the agent.
var Interpreters = map[string]bool{"node": true, "bun": true, "deno": true, "python": true,
	"python3": true, "uv": true, "npx": true, "tsx": true}

// Signature identifies one agent: Names are basenames of the executable or script, Paths
// are substrings of the script's real path.
type Signature struct {
	Agent string
	Names []string
	Paths []string
}

// Signatures is the ordered signature table; the first match wins.
var Signatures = []Signature{
	{"codex", []string{"codex"}, []string{"/@openai/codex/"}},
	{"pi", nil, []string{"pi-coding-agent"}},
	{"hermes", []string{"hermes", "hermes-agent"}, []string{"/hermes-agent/", "/hermes_agent/"}},
	{"antigravity", []string{"antigravity", "Antigravity"}, []string{"/Antigravity.app/"}},
	{"gemini", []string{"gemini"}, []string{"/@google/gemini-cli/"}},
	{"opencode", []string{"opencode"}, []string{"/opencode-ai/"}},
	{"aider", []string{"aider"}, nil},
	{"cursor", []string{"cursor-agent"}, nil},
	{"amp", []string{"amp"}, []string{"/@sourcegraph/amp/"}},
	{"qwen", []string{"qwen"}, []string{"/@qwen-code/"}},
	{"crush", []string{"crush"}, nil},
	{"droid", []string{"droid"}, []string{"/@factory/"}},
	{"kiro", []string{"kiro-cli"}, nil},
}

func base(arg string) string {
	return strings.TrimSuffix(filepath.Base(arg), ".exe")
}

// script is the script or module an interpreter runs, if argv[0] is an interpreter.
func script(argv []string) (string, bool) {
	if len(argv) == 0 {
		return "", false
	}
	exe := strings.SplitN(base(argv[0]), ".", 2)[0]
	if !Interpreters[strings.TrimRight(exe, "0123456789.")] && !Interpreters[exe] {
		return "", false
	}
	args := argv[1:]
	for i, a := range args {
		if a == "-m" && i+1 < len(args) {
			return args[i+1], true
		}
		if (a == "run" || a == "x" || a == "exec") && (exe == "uv" || exe == "bun" || exe == "npx") {
			continue
		}
		if !strings.HasPrefix(a, "-") {
			return a, true
		}
	}
	return "", false
}

func realpath(p string) string {
	if r, err := filepath.EvalSymlinks(p); err == nil {
		if abs, err := filepath.Abs(r); err == nil {
			return abs
		}
		return r
	}
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

// Classify returns the agent a command line belongs to, or "".
func Classify(argv []string) string {
	if len(argv) == 0 {
		return ""
	}
	for _, a := range argv[1:] {
		if strings.HasPrefix(a, "--type=") {
			return ""
		}
	}
	cand := argv[0]
	if s, ok := script(argv); ok && s != "" {
		cand = s
	}
	name := base(cand)
	real := cand
	if strings.Contains(cand, string(os.PathSeparator)) {
		real = realpath(cand)
	}
	realBase := base(real)
	for _, sig := range Signatures {
		if contains(sig.Names, name) || contains(sig.Names, realBase) {
			return sig.Agent
		}
		for _, p := range sig.Paths {
			if strings.Contains(real, p) || strings.Contains(cand, p) {
				return sig.Agent
			}
		}
	}
	return ""
}

// Proc is one row of a process table.
type Proc struct {
	PID  int
	PPID int
	Argv []string
}

// Found is the topmost process of one running agent. Cwd is "" when unknown.
type Found struct {
	PID   int    `json:"pid"`
	Agent string `json:"agent"`
	Cwd   string `json:"cwd"`
}

// Select classifies a process table and returns the topmost process of each agent tree,
// in table order. cwdOf may be nil.
func Select(table []Proc, cwdOf func(pid int) string) []Found {
	agentOf := make(map[int]string, len(table))
	for _, p := range table {
		agentOf[p.PID] = Classify(p.Argv)
	}
	return selectTop(table, agentOf, cwdOf)
}

func selectTop(table []Proc, agentOf map[int]string, cwdOf func(int) string) []Found {
	ppid := make(map[int]int, len(table))
	for _, p := range table {
		ppid[p.PID] = p.PPID
	}
	var out []Found
	for _, p := range table {
		agent := agentOf[p.PID]
		if agent == "" {
			continue
		}
		parent, seen, nested := p.PPID, 0, false
		for seen < 50 {
			next, ok := ppid[parent]
			if !ok {
				break
			}
			if agentOf[parent] == agent {
				nested = true
				break
			}
			parent, seen = next, seen+1
		}
		if nested {
			continue
		}
		f := Found{PID: p.PID, Agent: agent}
		if cwdOf != nil {
			f.Cwd = cwdOf(p.PID)
		}
		out = append(out, f)
	}
	return out
}

var defaultScanner = NewScanner()

// Scan returns the topmost process of each running agent on this machine. It uses a
// shared Scanner, so repeated calls only read new processes.
func Scan() []Found {
	return defaultScanner.Scan()
}
