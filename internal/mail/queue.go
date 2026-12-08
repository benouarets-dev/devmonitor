package mail

import (
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// ---------------------------------------------------------------- hub queue

// OutDir is the hub's queue folder for one host.
func OutDir(cfg *config.Config, host string) string {
	return filepath.Join(Dir(cfg), "out", store.SafeName(host))
}

// QueueForHost stores msg until the host acknowledges it.
func QueueForHost(cfg *config.Config, host string, msg Message) error {
	_, err := store.WriteJSON(filepath.Join(OutDir(cfg, host), fileName(msg)), msg, false)
	return err
}

// QueuedForHost returns up to 100 queued messages of host in order and drops expired
// or broken ones.
func QueuedForHost(cfg *config.Config, host string) []Message {
	now := nowSeconds()
	var out []Message
	for _, p := range sortedJSON(OutDir(cfg, host)) {
		m := store.ReadMap(p)
		if m == nil || now-num(m["sent_at"]) > PendingTTL.Seconds() {
			_ = os.Remove(p)
			continue
		}
		out = append(out, fromMap(m))
	}
	if len(out) > 100 {
		out = out[:100]
	}
	return out
}

// AckForHost removes the acknowledged messages of host; returns how many.
func AckForHost(cfg *config.Config, host string, ids []string) int {
	wanted := map[string]bool{}
	for _, id := range ids {
		wanted[id] = true
	}
	n := 0
	paths, _ := filepath.Glob(filepath.Join(OutDir(cfg, host), "*.json"))
	for _, p := range paths {
		if wanted[idOf(filepath.Base(p))] {
			_ = os.Remove(p)
			n++
		}
	}
	return n
}

// RemoteNames returns the session names the hub knows for another host (from its
// pushed files).
func RemoteNames(cfg *config.Config, host string) map[string]bool {
	names := map[string]bool{}
	paths, _ := filepath.Glob(filepath.Join(cfg.TasksDir, RemotePrefix+host+"--*.json"))
	for _, p := range paths {
		data := store.ReadMap(p)
		if sid := str(data["session_id"]); sid != "" {
			names[AddressName(str(data["session_name"]), str(data["agent"]), sid)] = true
		}
	}
	return names
}

// Route delivers a message on the hub (or locally) or queues it for its host. It
// returns a status text ("delivered", "queued for <host>") or an error; *Error for
// problems the sender should see.
func Route(cfg *config.Config, msg Message) (string, error) {
	name, host, err := SplitAddress(cfg, msg.To)
	if err != nil {
		return "", err
	}
	if host == cfg.Host {
		if _, err := DeliverLocal(cfg, msg); err != nil {
			return "", err
		}
		return "delivered", nil
	}
	if !RemoteNames(cfg, host)[name] {
		return "", errorf("no live session named %s on %s", pyRepr(name), host)
	}
	if err := QueueForHost(cfg, host, msg); err != nil {
		return "", err
	}
	return "queued for " + host, nil
}

// Peer is one addressable session.
type Peer struct {
	Address string `json:"address"`
	Status  string `json:"status,omitempty"`
	Cwd     string `json:"cwd,omitempty"`
}

// Peers returns the addressable sessions: local live sessions plus every host's pushed
// sessions.
func Peers(cfg *config.Config) []Peer {
	live := LiveSessions(cfg)
	names := make([]string, 0, len(live))
	for n := range live {
		names = append(names, n)
	}
	sort.Strings(names)
	out := []Peer{}
	for _, n := range names {
		out = append(out, Peer{Address: n + "@" + cfg.Host, Status: live[n].Status, Cwd: live[n].Cwd})
	}
	paths, _ := filepath.Glob(filepath.Join(cfg.TasksDir, RemotePrefix+"*--*.json"))
	sort.Strings(paths)
	for _, p := range paths {
		data := store.ReadMap(p)
		sid := str(data["session_id"])
		if sid == "" || str(data["source"]) == "process" {
			continue
		}
		var task map[string]any
		if tasks, ok := data["tasks"].([]any); ok && len(tasks) > 0 {
			task, _ = tasks[0].(map[string]any)
		}
		name := AddressName(str(data["session_name"]), str(data["agent"]), sid)
		out = append(out, Peer{Address: name + "@" + HostOf(filepath.Base(p)), Status: str(task["state"]),
			Cwd: str(data["project_dir"])})
	}
	return out
}

// ---------------------------------------------------------------- spoke outbox

// OutboxDir holds a spoke's messages until the hub acknowledges them.
func OutboxDir(cfg *config.Config) string { return filepath.Join(Dir(cfg), "outbox") }

// SentDir holds the hub's answers to sent messages: sent/<id>.json.
func SentDir(cfg *config.Config) string { return filepath.Join(Dir(cfg), "sent") }

// Enqueue stores msg in the spoke's outbox.
func Enqueue(cfg *config.Config, msg Message) error {
	_, err := store.WriteJSON(filepath.Join(OutboxDir(cfg), fileName(msg)), msg, false)
	return err
}

// Outbox returns the queued messages in order and drops expired or broken ones.
func Outbox(cfg *config.Config) []Message {
	now := nowSeconds()
	var out []Message
	for _, p := range sortedJSON(OutboxDir(cfg)) {
		m := store.ReadMap(p)
		if m == nil || now-num(m["sent_at"]) > PendingTTL.Seconds() {
			_ = os.Remove(p)
			continue
		}
		msg, err := CheckMessage(m)
		if err != nil {
			_ = os.Remove(p)
			continue
		}
		out = append(out, msg)
	}
	return out
}

// Result is the hub's answer to a message a spoke sent.
type Result struct {
	ID     string  `json:"id"`
	Status string  `json:"status,omitempty"`
	Error  string  `json:"error,omitempty"`
	At     float64 `json:"at"`
}

// Done removes msg id from the outbox and records the hub's answer for Send.
func Done(cfg *config.Config, id, status, errText string) {
	if store.SafeName(id) != id {
		return
	}
	paths, _ := filepath.Glob(filepath.Join(OutboxDir(cfg), "*-"+id+".json"))
	for _, p := range paths {
		_ = os.Remove(p)
	}
	_, _ = store.WriteJSON(filepath.Join(SentDir(cfg), id+".json"), Result{ID: id, Status: status, Error: errText, At: nowSeconds()}, false)
}

// PruneSent removes answers older than PendingTTL.
func PruneSent(cfg *config.Config) {
	now := nowSeconds()
	for _, p := range sortedJSON(SentDir(cfg)) {
		if m := store.ReadMap(p); m == nil || now-num(m["at"]) > PendingTTL.Seconds() {
			_ = os.Remove(p)
		}
	}
}

// Send sends text to an address. On this machine and on the hub it routes at once. On a
// spoke it queues the message for the engine's link and waits up to wait for the hub's
// answer; without one in time it returns a "queued" status.
func Send(cfg *config.Config, to, text, sender string, wait time.Duration) (string, error) {
	name, host, err := SplitAddress(cfg, to)
	if err != nil {
		return "", err
	}
	if sender == "" {
		own := str(OwnSession(cfg)["name"])
		if own == "" {
			own = OwnAgentAddress(cfg)
		}
		if own == "" {
			own = os.Getenv("USER")
		}
		if own == "" {
			own = "unknown"
		}
		sender = own + "@" + cfg.Host
	}
	msg, err := NewMessage(sender, name+"@"+host, text)
	if err != nil {
		return "", err
	}
	if host == cfg.Host || cfg.ReceivePort != 0 {
		return Route(cfg, msg)
	}
	if cfg.PushURL == "" {
		return "", errorf("no dashboard machine configured (devmonitor remote push <url>)")
	}
	if err := Enqueue(cfg, msg); err != nil {
		return "", err
	}
	result := filepath.Join(SentDir(cfg), msg.ID+".json")
	deadline := time.Now().Add(wait)
	for {
		if m := store.ReadMap(result); m != nil {
			_ = os.Remove(result)
			if e := str(m["error"]); e != "" {
				return "", &Error{Msg: e}
			}
			if s := str(m["status"]); s != "" {
				return s, nil
			}
			return "sent", nil
		}
		if !time.Now().Before(deadline) {
			return "queued for " + host + " (sent when the link to the dashboard machine is up)", nil
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// peersFile caches the hub's peer list on a spoke.
func peersFile(cfg *config.Config) string { return filepath.Join(Dir(cfg), "peers.json") }

// SavePeers stores the peer list a spoke got from the hub.
func SavePeers(cfg *config.Config, peers []Peer) error {
	_, err := store.WriteJSON(peersFile(cfg), map[string]any{"fetched_at": nowSeconds(), "peers": peers}, true)
	return err
}

// RemotePeers returns the peer list the spoke's engine last got from the hub and its
// age; an error when there is none.
func RemotePeers(cfg *config.Config) ([]Peer, time.Duration, error) {
	m := store.ReadMap(peersFile(cfg))
	if m == nil {
		return nil, 0, errors.New("no peer list from the dashboard machine yet (is the engine running?)")
	}
	var out []Peer
	if arr, ok := m["peers"].([]any); ok {
		for _, x := range arr {
			p, _ := x.(map[string]any)
			if a := str(p["address"]); a != "" {
				out = append(out, Peer{Address: a, Status: str(p["status"]), Cwd: str(p["cwd"])})
			}
		}
	}
	age := time.Duration((nowSeconds() - num(m["fetched_at"])) * float64(time.Second))
	return out, age, nil
}

// IsNotFound reports whether err is a "no live session" error (HTTP 404 on v1).
func IsNotFound(err error) bool {
	var me *Error
	return errors.As(err, &me) && strings.HasPrefix(me.Msg, "no live session")
}
