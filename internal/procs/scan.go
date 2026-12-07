package procs

import (
	"bytes"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Scanner scans the process table. On Linux it caches every pid's command line and
// classification, keyed by pid, start time and comm (a reused pid gets a new start time,
// an exec a new comm). A repeat scan reads only /proc/<pid>/stat for known pids and the
// cmdline of new ones; entries of dead pids are dropped.
type Scanner struct {
	mu    sync.Mutex
	cache map[int]cached
	// ProcDir is the proc filesystem ("/proc"); tests point it elsewhere.
	ProcDir string
}

type cached struct {
	start string
	argv  []string
	agent string
}

// NewScanner returns a Scanner on /proc with an empty cache.
func NewScanner() *Scanner {
	return &Scanner{cache: map[int]cached{}, ProcDir: "/proc"}
}

// Scan returns the topmost process of each running agent: from /proc when it exists,
// otherwise from ps (macOS) with lsof for the working directory.
func (s *Scanner) Scan() []Found {
	if _, err := os.Stat(s.ProcDir + "/self/cmdline"); err == nil {
		table, agentOf := s.linux()
		return selectTop(table, agentOf, s.cwdLinux)
	}
	return Select(PS(), CwdLsof)
}

// statFields returns ppid and an identity key (comm and start time) from the contents of
// /proc/<pid>/stat. It walks the fields by hand: a scan calls it for every process.
func statFields(data []byte) (int, string, bool) {
	i := bytes.LastIndexByte(data, ')')
	if i < 0 {
		return 0, "", false
	}
	rest := data[i+1:]
	var ppidField, startField []byte
	field := -1
	for j := 0; j < len(rest) && field < 19; {
		for j < len(rest) && (rest[j] == ' ' || rest[j] == '\n') {
			j++
		}
		k := j
		for k < len(rest) && rest[k] != ' ' && rest[k] != '\n' {
			k++
		}
		if k == j {
			break
		}
		field++
		switch field {
		case 1:
			ppidField = rest[j:k]
		case 19:
			startField = rest[j:k]
		}
		j = k
	}
	if startField == nil {
		return 0, "", false
	}
	ppid, err := strconv.Atoi(string(ppidField))
	if err != nil {
		return 0, "", false
	}
	return ppid, string(data[:i+1]) + string(startField), true
}

func splitCmdline(data []byte) []string {
	var argv []string
	for _, a := range bytes.Split(data, []byte{0}) {
		if len(a) > 0 {
			argv = append(argv, strings.ToValidUTF8(string(a), "�"))
		}
	}
	return argv
}

func (s *Scanner) linux() ([]Proc, map[int]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	dir, err := os.Open(s.ProcDir)
	if err != nil {
		return nil, nil
	}
	names, _ := dir.Readdirnames(-1)
	dir.Close()
	buf := make([]byte, 4096)
	table := make([]Proc, 0, len(names))
	agentOf := make(map[int]string, len(names))
	alive := make(map[int]bool, len(names))
	for _, name := range names {
		if name == "" || name[0] < '0' || name[0] > '9' {
			continue
		}
		pid, err := strconv.Atoi(name)
		if err != nil {
			continue
		}
		n, err := readInto(s.ProcDir+"/"+name+"/stat", buf)
		if err != nil {
			continue
		}
		ppid, start, ok := statFields(buf[:n])
		if !ok {
			continue
		}
		c, hit := s.cache[pid]
		if !hit || c.start != start {
			raw, err := os.ReadFile(s.ProcDir + "/" + name + "/cmdline")
			if err != nil {
				continue
			}
			argv := splitCmdline(raw)
			c = cached{start: start, argv: argv, agent: Classify(argv)}
			s.cache[pid] = c
		}
		alive[pid] = true
		table = append(table, Proc{PID: pid, PPID: ppid, Argv: c.argv})
		agentOf[pid] = c.agent
	}
	for pid := range s.cache {
		if !alive[pid] {
			delete(s.cache, pid)
		}
	}
	return table, agentOf
}

// readInto reads a small file into buf with plain syscalls (no allocation, no fstat): the
// cheap path for /proc/<pid>/stat, which a scan reads for every process.
func readInto(path string, buf []byte) (int, error) {
	fd, err := syscall.Open(path, syscall.O_RDONLY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return 0, err
	}
	defer syscall.Close(fd)
	for {
		n, err := syscall.Read(fd, buf)
		if err == syscall.EINTR {
			continue
		}
		if err != nil {
			return 0, err
		}
		return n, nil
	}
}

func (s *Scanner) cwdLinux(pid int) string {
	p, err := os.Readlink(s.ProcDir + "/" + strconv.Itoa(pid) + "/cwd")
	if err != nil {
		return ""
	}
	return p
}

// PS reads the process table with `ps -axo pid=,ppid=,args=` (macOS and other systems
// without /proc). Errors give an empty table.
func PS() []Proc {
	out, err := runTimeout(10*time.Second, "ps", "-axo", "pid=,ppid=,args=")
	if err != nil {
		return nil
	}
	return parsePS(out)
}

func parsePS(text string) []Proc {
	var table []Proc
	for _, line := range strings.Split(text, "\n") {
		parts := strings.Fields(line)
		if len(parts) < 3 {
			continue
		}
		pid, err1 := strconv.Atoi(parts[0])
		ppid, err2 := strconv.Atoi(parts[1])
		if err1 != nil || err2 != nil {
			continue
		}
		// args is everything after the second field.
		rest := strings.TrimLeft(line, " \t")
		rest = strings.TrimLeft(rest[len(parts[0]):], " \t")
		rest = strings.TrimLeft(rest[len(parts[1]):], " \t")
		argv, err := ShellSplit(rest)
		if err != nil {
			argv = strings.Fields(rest)
		}
		table = append(table, Proc{PID: pid, PPID: ppid, Argv: argv})
	}
	return table
}

// CwdLsof is the working directory of pid via lsof, or "".
func CwdLsof(pid int) string {
	out, err := runTimeout(5*time.Second, "lsof", "-a", "-p", strconv.Itoa(pid), "-d", "cwd", "-Fn")
	if err != nil && out == "" {
		return ""
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "n") {
			return line[1:]
		}
	}
	return ""
}

func runTimeout(d time.Duration, name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	var buf bytes.Buffer
	cmd.Stdout = &buf
	if err := cmd.Start(); err != nil {
		return "", err
	}
	timer := time.AfterFunc(d, func() { _ = cmd.Process.Kill() })
	err := cmd.Wait()
	timer.Stop()
	return buf.String(), err
}

// Argv is the command line of pid: /proc/<pid>/cmdline, else `ps -o args= -p <pid>`.
func Argv(pid int) ([]string, bool) {
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline"); err == nil {
		return splitCmdline(raw), true
	}
	out, err := runTimeout(5*time.Second, "ps", "-o", "args=", "-p", strconv.Itoa(pid))
	if err != nil {
		return nil, false
	}
	argv, err := ShellSplit(strings.TrimSpace(out))
	if err != nil {
		return nil, false
	}
	return argv, true
}

// ParentPID is the parent of pid (from /proc, else ps), or 0.
func ParentPID(pid int) int {
	if data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		if i := bytes.LastIndexByte(data, ')'); i >= 0 {
			if f := strings.Fields(string(data[i+1:])); len(f) > 1 {
				if n, err := strconv.Atoi(f[1]); err == nil {
					return n
				}
			}
		}
	}
	out, err := runTimeout(5*time.Second, "ps", "-o", "ppid=", "-p", strconv.Itoa(pid))
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(out))
	return n
}
