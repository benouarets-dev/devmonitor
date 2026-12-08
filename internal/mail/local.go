package mail

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// LiveSession is an addressable session on this machine.
type LiveSession struct {
	SessionID string
	Name      string
	Status    string
	Cwd       string
	Agent     string
	UpdatedAt float64 // registry entries only (ms)
}

// AddressName is the name other sessions use: the session name, else <agent>-<id8>.
// An empty agent means "claude".
func AddressName(name, agent, sessionID string) string {
	if name != "" {
		return name
	}
	if agent == "" {
		agent = "claude"
	}
	if rest, ok := strings.CutPrefix(sessionID, agent+"-"); ok {
		return agent + "-" + firstRunes(rest, 8)
	}
	return agent + "-" + firstRunes(sessionID, 8)
}

func firstRunes(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	return string(r)
}

// pidAlive is os.kill(pid, 0): a permission error still means alive.
func pidAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// loadRegistry reads Claude Code's live session registry (<dir>/<pid>.json): sessionId
// to entry, live processes only; for a reused pid the most recently updated entry wins.
func loadRegistry(dir string) map[string]map[string]any {
	out := map[string]map[string]any{}
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	for _, p := range paths {
		data := store.ReadMap(p)
		if data == nil {
			continue
		}
		sid, _ := data["sessionId"].(string)
		pid, ok := data["pid"].(int64)
		if sid == "" || !ok || !pidAlive(int(pid)) {
			continue
		}
		if old, ok := out[sid]; ok && num(old["updatedAt"]) > num(data["updatedAt"]) {
			continue
		}
		out[sid] = data
	}
	return out
}

// LiveSessions returns the live sessions on this machine by name: other agents that
// report through adapters, then Claude Code's registry (newer entries win).
func LiveSessions(cfg *config.Config) map[string]LiveSession {
	out := map[string]LiveSession{}
	for _, s := range store.ListSessions(cfg.SessionsDir()) {
		agent := str(s["agent"])
		if agent == "" || str(s["phase"]) == "ended" {
			continue
		}
		name := AddressName(str(s["name"]), agent, str(s["session_id"]))
		out[name] = LiveSession{SessionID: str(s["session_id"]), Name: name, Status: str(s["phase"]),
			Cwd: str(s["cwd"]), Agent: agent}
	}
	for sid, entry := range loadRegistry(cfg.ClaudeSessionsDir) {
		name := str(entry["name"])
		if name == "" {
			continue
		}
		updated := num(entry["updatedAt"])
		if old, ok := out[name]; ok && updated <= old.UpdatedAt {
			continue
		}
		out[name] = LiveSession{SessionID: sid, Name: name, Status: str(entry["status"]), Cwd: str(entry["cwd"]),
			Agent: str(entry["agent"]), UpdatedAt: updated}
	}
	return out
}

// OwnSession returns the registry entry of the Claude Code session this process runs
// under (an ancestor pid in the registry), or nil.
func OwnSession(cfg *config.Config) map[string]any {
	pid := os.Getppid()
	for i := 0; i < 30; i++ {
		if pid <= 1 {
			return nil
		}
		data := store.ReadMap(filepath.Join(cfg.ClaudeSessionsDir, strconv.Itoa(pid)+".json"))
		if sid, _ := data["sessionId"].(string); sid != "" {
			return data
		}
		pid = parentPid(pid)
	}
	return nil
}

// OwnAgentAddress is the address name of the adapter-reported agent session this process
// runs under: the session whose pid is an ancestor; when several sessions share that pid
// (one OpenCode server runs many), the one that is working, else the most recent. "" if none.
func OwnAgentAddress(cfg *config.Config) string {
	byPid := map[int64][]map[string]any{}
	for _, s := range store.ListSessions(cfg.SessionsDir()) {
		if pid, ok := s["pid"].(int64); ok && str(s["agent"]) != "" && str(s["phase"]) != "ended" {
			byPid[pid] = append(byPid[pid], s)
		}
	}
	if len(byPid) == 0 {
		return ""
	}
	pid := os.Getppid()
	for i := 0; i < 30 && pid > 1; i++ {
		if list := byPid[int64(pid)]; len(list) > 0 {
			best := list[0]
			for _, s := range list[1:] {
				bw, sw := str(best["phase"]) == "working", str(s["phase"]) == "working"
				if sw && !bw || sw == bw && str(s["last_event"]) > str(best["last_event"]) {
					best = s
				}
			}
			return AddressName(str(best["name"]), str(best["agent"]), str(best["session_id"]))
		}
		pid = parentPid(pid)
	}
	return ""
}

// parentPid reads /proc/<pid>/stat (Linux), else asks `ps` (macOS); 0 when unknown.
func parentPid(pid int) int {
	if raw, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat"); err == nil {
		s := string(raw)
		if i := strings.LastIndex(s, ")"); i >= 0 {
			if f := strings.Fields(s[i+1:]); len(f) > 1 {
				if n, err := strconv.Atoi(f[1]); err == nil {
					return n
				}
			}
		}
	}
	cmd := exec.Command("ps", "-o", "ppid=", "-p", strconv.Itoa(pid))
	done := make(chan struct{})
	var out []byte
	go func() {
		out, _ = cmd.Output()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
		return 0
	}
	n, err := strconv.Atoi(strings.TrimSpace(string(out)))
	if err != nil {
		return 0
	}
	return n
}

// InboxDir is the inbox folder of one session.
func InboxDir(cfg *config.Config, sessionID string) string {
	return filepath.Join(Dir(cfg), "inbox", store.SafeName(sessionID))
}

// DeliverLocal puts msg into the inbox of the live session named in msg.To and returns
// its session id; *Error when there is none.
func DeliverLocal(cfg *config.Config, msg Message) (string, error) {
	name, _, err := SplitAddress(cfg, msg.To)
	if err != nil {
		return "", err
	}
	entry, ok := LiveSessions(cfg)[name]
	if !ok {
		return "", errorf("no live session named %s on %s", pyRepr(name), cfg.Host)
	}
	if _, err := store.WriteJSON(filepath.Join(InboxDir(cfg, entry.SessionID), fileName(msg)), msg, false); err != nil {
		return "", err
	}
	return entry.SessionID, nil
}

// sortedJSON lists the *.json files of dir in name order.
func sortedJSON(dir string) []string {
	paths, _ := filepath.Glob(filepath.Join(dir, "*.json"))
	sort.Strings(paths)
	return paths
}

// ReadInbox returns the session's messages in arrival order; consume removes them.
func ReadInbox(cfg *config.Config, sessionID string, consume bool) []Message {
	var out []Message
	for _, p := range sortedJSON(InboxDir(cfg, sessionID)) {
		if m := store.ReadMap(p); m != nil {
			out = append(out, fromMap(m))
		}
		if consume {
			_ = os.Remove(p)
		}
	}
	return out
}

func pendingDir(cfg *config.Config) string { return filepath.Join(Dir(cfg), "pending") }

// Receive delivers a message that arrived from the hub; when its session is not live
// (yet) the message waits in pending/ for RetryPending.
func Receive(cfg *config.Config, msg Message) error {
	if _, err := DeliverLocal(cfg, msg); err != nil {
		var me *Error
		if !errors.As(err, &me) {
			return err
		}
		_, werr := store.WriteJSON(filepath.Join(pendingDir(cfg), store.SafeName(msg.ID)+".json"), msg, false)
		return werr
	}
	return nil
}

// RetryPending delivers pending messages whose session is live now and drops those
// older than PendingTTL.
func RetryPending(cfg *config.Config) {
	now := nowSeconds()
	for _, p := range sortedJSON(pendingDir(cfg)) {
		m := store.ReadMap(p)
		if m == nil || now-num(m["sent_at"]) > PendingTTL.Seconds() {
			_ = os.Remove(p)
			continue
		}
		if _, err := DeliverLocal(cfg, fromMap(m)); err == nil {
			_ = os.Remove(p)
		}
	}
}
