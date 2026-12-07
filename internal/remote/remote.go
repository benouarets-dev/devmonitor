// Package remote connects machines: spokes send their rendered task files and messages
// to the hub (the machine that runs the dashboard), the hub relays messages back.
//
// Spoke: the engine renders into its own tasks dir (default <state_dir>/tasks.d) and
// keeps one WebSocket link to the hub (GET /v2/link on cfg.PushURL). It sends a full
// snapshot of its devmonitor files whenever they change and at least every PushEvery,
// sends queued messages from mail/outbox/ and receives messages for its sessions. A hub
// without /v2/link (the Python version) answers 404; the spoke then falls back to the
// v1 HTTP push and poll. See PROTOCOL.md for the frames.
//
// Hub: cfg.ReceivePort starts an HTTP server inside the engine. A snapshot replaces
// everything of that host:
//
//	<tasks_dir>/remote-<host>--<file name>.json
//
// with "host" forced to the sending host (the dashboard shows "owner @ host"). Files of
// a host silent for cfg.RemoteStaleAfter are removed by Cleanup.
//
// HTTP endpoints ("Authorization: Bearer <token>" on everything but /v1/health):
//
//	GET  /v2/link            WebSocket upgrade: the v2 link (see PROTOCOL.md)
//	POST /v1/snapshot        {"host": "<host>", "files": {"claude-<project>-<id8>.json": {...}}}
//	POST /v1/messages        one message (see package mail), delivered or queued for its host
//	GET  /v1/messages?host=H messages queued for host H
//	POST /v1/messages/ack    {"host": H, "ids": [...]}
//	GET  /v1/peers           addressable sessions on all hosts
//	GET  /v1/health          {"ok": true}, no token
//
// Security:
//   - the token lives in a 0600 file, never in a repo, and is compared in constant time
//     (before the WebSocket upgrade, too);
//   - bodies and link messages are capped at MaxBody;
//   - only clients from cfg.ReceiveAllow networks (default: private and loopback) are
//     served;
//   - file names are checked and re-built; a snapshot can only write remote-<host>--*
//     files of the host it names (v1) or the host the link said hello as (v2), and
//     content is re-serialised from parsed JSON.
//
// Nothing here logs tokens or message texts.
package remote

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/mail"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// Limits and timing.
const (
	RemotePrefix = mail.RemotePrefix
	Generator    = "devmonitor" // the "generator" field of devmonitor task files
	MaxBody      = 4 * 1024 * 1024
	MaxFiles     = 200
	MaxHost      = mail.MaxHost

	PushEvery    = 60 * time.Second  // periodic full snapshot
	RetryAfter   = 10 * time.Second  // v1: next push after a failure
	BlockedRetry = 300 * time.Second // macOS Local Network block: do not hammer
	PingEvery    = 20 * time.Second  // spoke pings the hub
	ReadTimeout  = 60 * time.Second  // both sides: no frame for this long ends the link
	MinBackoff   = time.Second
	MaxBackoff   = 60 * time.Second
	V2ProbeEvery = 5 * time.Minute // v1 fallback: try /v2/link again after this
	FetchEvery   = 2 * time.Second // v1 fallback: message poll
)

// LocalNetworkHint explains the macOS Local Network block (copied from macos.py).
const LocalNetworkHint = "macOS blocks devmonitor's local network access (No route to host). Allow \"devmonitor\" " +
	"in System Settings > Privacy & Security > Local Network, then: devmonitor install service --enable"

// ---------------------------------------------------------------- token

// ReadToken returns the trimmed token in path, or "" when missing or empty.
func ReadToken(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// WriteToken stores token in path with mode 0600.
func WriteToken(path, token string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(strings.TrimSpace(token) + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Chmod(path, 0o600)
}

// NewToken returns 32 random bytes, URL-safe base64 (like secrets.token_urlsafe(32)).
func NewToken() string {
	var b [32]byte
	_, _ = rand.Read(b[:])
	return base64.RawURLEncoding.EncodeToString(b[:])
}

// EnsureToken returns the token in path, creating one when there is none.
func EnsureToken(path string) (string, error) {
	if t := ReadToken(path); t != "" {
		return t, nil
	}
	t := NewToken()
	return t, WriteToken(path, t)
}

// ---------------------------------------------------------------- names

// ValidHost reports whether host is a usable host name.
func ValidHost(host string) bool { return mail.ValidHost(host) }

// ValidFileName reports whether name is a devmonitor task file name of this config.
func ValidFileName(cfg *config.Config, name string) bool {
	return len(name) <= 200 && strings.HasPrefix(name, cfg.Prefix) && strings.HasSuffix(name, ".json") &&
		store.SafeName(name) == name
}

// RemoteName is the hub's file name of a host's file.
func RemoteName(host, name string) string { return RemotePrefix + host + "--" + name }

// HostOf returns the host of a hub file name, or "".
func HostOf(fileName string) string { return mail.HostOf(fileName) }

// LinkURL turns the push URL (http://host:port) into the link URL (ws://host:port/v2/link).
func LinkURL(pushURL string) string {
	u := strings.TrimRight(pushURL, "/")
	switch {
	case strings.HasPrefix(u, "https://"):
		u = "wss://" + u[len("https://"):]
	case strings.HasPrefix(u, "http://"):
		u = "ws://" + u[len("http://"):]
	case !strings.Contains(u, "://"):
		u = "ws://" + u
	}
	return u + "/v2/link"
}

// ---------------------------------------------------------------- receive

// invalidError is a snapshot the hub refuses (HTTP 400).
type invalidError struct{ msg string }

func (e *invalidError) Error() string { return e.msg }

func hostState(cfg *config.Config, host string) string {
	return filepath.Join(cfg.StateDir, "remote", host+".json")
}

func strOf(v any) string {
	switch t := v.(type) {
	case nil:
		return ""
	case string:
		return t
	case bool:
		if t {
			return "True"
		}
		return "False"
	}
	return fmt.Sprint(v)
}

func numOf(v any) float64 {
	switch t := v.(type) {
	case int64:
		return float64(t)
	case float64:
		return t
	case int:
		return float64(t)
	}
	return 0
}

func nowSeconds() float64 { return float64(time.Now().UnixNano()) / 1e9 }

// SnapshotResult is the outcome of ApplySnapshot.
type SnapshotResult struct {
	OK      bool `json:"ok"`
	Written int  `json:"written"`
	Removed int  `json:"removed"`
}

// decodeJSON parses JSON with integers kept as int64.
func decodeJSON(raw []byte) (any, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data")
	}
	return store.Normalize(v), nil
}

// ApplySnapshot validates one snapshot {"host", "files"} and replaces the host's files.
// client and protocol go into the host's state file.
func ApplySnapshot(cfg *config.Config, payload any, client, protocol string) (SnapshotResult, error) {
	p, ok := payload.(map[string]any)
	if !ok {
		return SnapshotResult{}, &invalidError{"body must be an object"}
	}
	host, _ := p["host"].(string)
	if !ValidHost(host) {
		return SnapshotResult{}, &invalidError{"invalid host"}
	}
	files, ok := p["files"].(map[string]any)
	if !ok || len(files) > MaxFiles {
		return SnapshotResult{}, &invalidError{fmt.Sprintf("files must be an object with at most %d entries", MaxFiles)}
	}
	out := map[string]map[string]any{}
	for name, raw := range files {
		if !ValidFileName(cfg, name) {
			return SnapshotResult{}, &invalidError{"invalid file name"}
		}
		data, ok := raw.(map[string]any)
		if !ok || data["generator"] != Generator {
			return SnapshotResult{}, &invalidError{"file is not a devmonitor task file"}
		}
		if _, ok := data["tasks"].([]any); !ok {
			return SnapshotResult{}, &invalidError{"file has no task list"}
		}
		copied := make(map[string]any, len(data))
		for k, v := range data {
			copied[k] = v
		}
		copied["host"] = host // forced: a payload can only speak for the host it names
		owner := strOf(copied["owner"])
		if owner == "" {
			owner = "session"
		}
		if r := []rune(owner); len(r) > 100 {
			owner = string(r[:100])
		}
		copied["owner"] = owner
		out[RemoteName(host, name)] = copied
	}
	res := SnapshotResult{OK: true}
	err := store.Locked(filepath.Join(cfg.StateDir, "remote", host+".lock"), func() error {
		for name, data := range out {
			changed, err := store.WriteJSON(filepath.Join(cfg.TasksDir, name), data, true)
			if err != nil {
				return err
			}
			if changed {
				res.Written++
			}
		}
		paths, _ := filepath.Glob(filepath.Join(cfg.TasksDir, RemotePrefix+host+"--*.json"))
		for _, path := range paths {
			base := filepath.Base(path)
			if _, keep := out[base]; !keep && HostOf(base) == host {
				if os.Remove(path) == nil {
					res.Removed++
				}
			}
		}
		state := map[string]any{"host": host, "last_push": nowSeconds(), "client": client, "files": len(out)}
		if protocol != "" {
			state["protocol"] = protocol
		}
		_, err := store.WriteJSON(hostState(cfg, host), state, false)
		return err
	})
	if err != nil {
		return SnapshotResult{}, err
	}
	return res, nil
}

// Cleanup removes the files of hosts silent for cfg.RemoteStaleAfter. Returns the
// number removed.
func Cleanup(cfg *config.Config, now time.Time) int {
	paths, _ := filepath.Glob(filepath.Join(cfg.TasksDir, RemotePrefix+"*--*.json"))
	nowS := float64(now.UnixNano()) / 1e9
	fresh := map[string]bool{}
	removed := 0
	for _, path := range paths {
		host := HostOf(filepath.Base(path))
		if host == "" {
			continue
		}
		f, ok := fresh[host]
		if !ok {
			var last float64
			if ValidHost(host) {
				last = numOf(store.ReadMap(hostState(cfg, host))["last_push"])
			}
			f = nowS-last < cfg.RemoteStaleAfter
			fresh[host] = f
		}
		if f {
			continue
		}
		if data := store.ReadMap(path); data != nil && data["generator"] == Generator {
			if os.Remove(path) == nil {
				removed++
			}
		}
	}
	return removed
}

// Hosts returns the state of every host that ever sent a snapshot (host, last_push,
// client, files, protocol), sorted by host.
func Hosts(cfg *config.Config) []map[string]any {
	var out []map[string]any
	paths, _ := filepath.Glob(filepath.Join(cfg.StateDir, "remote", "*.json"))
	for _, p := range paths {
		if st := store.ReadMap(p); st != nil && strOf(st["host"]) != "" {
			out = append(out, st)
		}
	}
	return out
}

// Allowed reports whether a client address (ip or ip:port, IPv6 zones and IPv4-mapped
// addresses included) lies in one of the allowed networks.
func Allowed(allow []string, client string) bool {
	host := client
	if h, _, err := net.SplitHostPort(client); err == nil {
		host = h
	}
	host, _, _ = strings.Cut(host, "%")
	addr, err := netip.ParseAddr(host)
	if err != nil {
		return false
	}
	addr = addr.Unmap()
	for _, n := range allow {
		var prefix netip.Prefix
		if strings.Contains(n, "/") {
			prefix, err = netip.ParsePrefix(strings.TrimSpace(n))
		} else {
			var a netip.Addr
			a, err = netip.ParseAddr(strings.TrimSpace(n))
			if err == nil {
				prefix = netip.PrefixFrom(a, a.BitLen())
			}
		}
		if err != nil {
			continue
		}
		if prefix.Addr().Is4In6() && prefix.Bits() >= 96 {
			prefix = netip.PrefixFrom(prefix.Addr().Unmap(), prefix.Bits()-96)
		}
		if prefix.Masked().Contains(addr) {
			return true
		}
	}
	return false
}
