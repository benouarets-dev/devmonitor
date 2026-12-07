package procs

import (
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := map[string][]string{
		"codex":       {"/usr/bin/node", "/usr/lib/node_modules/@openai/codex/bin/codex.js"},
		"pi":          {"node", "/x/node_modules/@mariozechner/pi-coding-agent/dist/cli.js"},
		"hermes":      {"python3", "-m", "hermes"},
		"antigravity": {"/opt/Antigravity/antigravity", "--no-sandbox"},
		"gemini":      {"node", "/usr/lib/node_modules/@google/gemini-cli/dist/index.js"},
		"amp":         {"bun", "run", "/x/@sourcegraph/amp/cli.js"},
	}
	for want, argv := range cases {
		if got := Classify(argv); got != want {
			t.Errorf("Classify(%v) = %q, want %q", argv, got, want)
		}
	}
	if got := Classify([]string{"codex", "resume"}); got != "codex" {
		t.Errorf("codex resume = %q", got)
	}
	if got := Classify([]string{"python3.12", "-m", "hermes"}); got != "hermes" {
		t.Errorf("python3.12 -m hermes = %q", got)
	}
	for _, argv := range [][]string{
		{"/opt/Antigravity/antigravity", "--type=renderer"},
		{"pi"}, {"python3", "pipeline.py"}, {"node", "server.js"}, {"vim", "codex.md"},
		{"bash", "-c", "codex"}, {"goose", "up"}, {"claude"}, {},
	} {
		if got := Classify(argv); got != "" {
			t.Errorf("Classify(%v) = %q, want none", argv, got)
		}
	}
}

func TestSelectTopmost(t *testing.T) {
	table := []Proc{
		{PID: 10, PPID: 1, Argv: []string{"node", "/n/@openai/codex/bin/codex.js"}},
		{PID: 11, PPID: 10, Argv: []string{"/n/@openai/codex-linux/vendor/codex"}},
		{PID: 20, PPID: 1, Argv: []string{"zsh"}},
		{PID: 30, PPID: 20, Argv: []string{"gemini"}},
	}
	got := Select(table, func(int) string { return "/repo" })
	want := []Found{{PID: 10, Agent: "codex", Cwd: "/repo"}, {PID: 30, Agent: "gemini", Cwd: "/repo"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v", got)
	}
}

func writeProc(t *testing.T, dir string, pid, ppid int, comm, start string, argv ...string) {
	t.Helper()
	p := filepath.Join(dir, strconv.Itoa(pid))
	if err := os.MkdirAll(p, 0o755); err != nil {
		t.Fatal(err)
	}
	stat := strconv.Itoa(pid) + " (" + comm + ") S " + strconv.Itoa(ppid) +
		" 0 0 0 -1 0 0 0 0 0 0 0 0 0 20 0 1 0 " + start + " 0 0\n"
	cmd := ""
	for _, a := range argv {
		cmd += a + "\x00"
	}
	os.WriteFile(filepath.Join(p, "stat"), []byte(stat), 0o644)
	os.WriteFile(filepath.Join(p, "cmdline"), []byte(cmd), 0o644)
	os.Symlink("/repo", filepath.Join(p, "cwd"))
}

func TestScannerCache(t *testing.T) {
	dir := t.TempDir()
	os.MkdirAll(filepath.Join(dir, "self"), 0o755)
	os.WriteFile(filepath.Join(dir, "self", "cmdline"), nil, 0o644)
	writeProc(t, dir, 10, 1, "node", "100", "node", "/n/@openai/codex/bin/codex.js")
	writeProc(t, dir, 11, 10, "codex", "101", "/n/@openai/codex-linux/vendor/codex")
	writeProc(t, dir, 20, 1, "zsh", "102", "zsh")
	s := NewScanner()
	s.ProcDir = dir
	want := []Found{{PID: 10, Agent: "codex", Cwd: "/repo"}}
	if got := s.Scan(); !reflect.DeepEqual(got, want) {
		t.Fatalf("first scan %+v", got)
	}
	// Cached: a changed cmdline with the same identity is not read again.
	os.WriteFile(filepath.Join(dir, "20", "cmdline"), []byte("gemini\x00"), 0o644)
	if got := s.Scan(); !reflect.DeepEqual(got, want) {
		t.Fatalf("cached scan %+v", got)
	}
	// An exec changes comm: the pid is read again.
	writeProc(t, dir, 20, 1, "gemini", "102", "gemini")
	// A dead pid is dropped, a reused pid (new start time) is read again.
	os.RemoveAll(filepath.Join(dir, "11"))
	os.RemoveAll(filepath.Join(dir, "10"))
	writeProc(t, dir, 10, 1, "sleep", "200", "sleep", "9")
	got := s.Scan()
	if !reflect.DeepEqual(got, []Found{{PID: 20, Agent: "gemini", Cwd: "/repo"}}) {
		t.Fatalf("after changes %+v", got)
	}
	if _, ok := s.cache[11]; ok {
		t.Fatal("dead pid stays cached")
	}
}

func TestParsePSAndShellSplit(t *testing.T) {
	table := parsePS("  10     1 node /n/@openai/codex/bin/codex.js\n 11 10 /bin/zsh -c 'a b'\nbad\n")
	want := []Proc{
		{PID: 10, PPID: 1, Argv: []string{"node", "/n/@openai/codex/bin/codex.js"}},
		{PID: 11, PPID: 10, Argv: []string{"/bin/zsh", "-c", "a b"}},
	}
	if !reflect.DeepEqual(table, want) {
		t.Fatalf("%+v", table)
	}
	got, err := ShellSplit(`a "b \"c\"" d\ e 'f'g`)
	if err != nil || !reflect.DeepEqual(got, []string{"a", `b "c"`, "d e", "fg"}) {
		t.Fatalf("%q %v", got, err)
	}
	if _, err := ShellSplit(`a 'b`); err == nil {
		t.Fatal("open quote accepted")
	}
	for in, want := range map[string]string{"/usr/bin/devmonitor": "/usr/bin/devmonitor",
		"/a b/c": "'/a b/c'", "it's": `'it'"'"'s'`, "": "''"} {
		if got := ShellQuote(in); got != want {
			t.Errorf("ShellQuote(%q) = %q", in, got)
		}
	}
}

func TestRealScanRuns(t *testing.T) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		t.Skip("no /proc")
	}
	s := NewScanner()
	s.Scan()
	if len(s.cache) == 0 {
		t.Fatal("empty cache after a scan of /proc")
	}
}

func BenchmarkScanCached(b *testing.B) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		b.Skip("no /proc")
	}
	s := NewScanner()
	s.Scan()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		s.Scan()
	}
}

func BenchmarkScanCold(b *testing.B) {
	if _, err := os.Stat("/proc/self/cmdline"); err != nil {
		b.Skip("no /proc")
	}
	for i := 0; i < b.N; i++ {
		NewScanner().Scan()
	}
}
