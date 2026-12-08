package main

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/engine"
	"github.com/benouarets-dev/devmonitor/internal/mail"
	"github.com/benouarets-dev/devmonitor/internal/pyval"
	"github.com/benouarets-dev/devmonitor/internal/remote"
	"github.com/benouarets-dev/devmonitor/internal/render"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

func init() {
	engineExtensions = linkExtensions
	checkPush = func(cfg *config.Config) func() string {
		if cfg.PushURL == "" {
			return nil
		}
		return func() string { return waitForPush(cfg, 20*time.Second) }
	}
}

// mailExt retries undelivered local messages every 10 s (hub and spoke alike).
type mailExt struct{ next time.Time }

func (m *mailExt) Pass(cfg *config.Config, _ *engine.Stats, _ map[string]any) {
	if time.Now().Before(m.next) {
		return
	}
	m.next = time.Now().Add(10 * time.Second)
	mail.RetryPending(cfg)
}

func (m *mailExt) Close() {}

// hubExt runs the hub: v2 links and the v1 endpoints; each pass removes silent hosts.
type hubExt struct {
	hub    *remote.Hub
	cancel context.CancelFunc
}

func (h *hubExt) Pass(cfg *config.Config, st *engine.Stats, beat map[string]any) {
	st.Removed += remote.Cleanup(cfg, time.Now())
	beat["remote_hosts"] = len(remote.Hosts(cfg))
	beat["receive"] = fmt.Sprintf("%s:%d", cfg.ReceiveBind, cfg.ReceivePort)
}

func (h *hubExt) Close() {
	h.cancel()
	h.hub.Close()
}

// spokeExt runs the link to the hub and keeps the peer cache fresh.
type spokeExt struct {
	spoke     *remote.Spoke
	cancel    context.CancelFunc
	logf      func(string)
	lastError string
	nextPeers time.Time
	peersMu   sync.Mutex
	busy      bool
}

func (s *spokeExt) Pass(cfg *config.Config, st *engine.Stats, beat map[string]any) {
	s.spoke.Notify()
	status := s.spoke.Status()
	if status.LastError != s.lastError {
		if status.LastError != "" {
			s.logf(fmt.Sprintf("Verbindung zu %s fehlgeschlagen: %s", cfg.PushURL, status.LastError))
		} else if s.lastError != "" {
			s.logf(fmt.Sprintf("Verbindung zu %s funktioniert wieder", cfg.PushURL))
		}
		s.lastError = status.LastError
	}
	if status.LastError != "" {
		beat["push_error"] = status.LastError
	} else {
		beat["push_error"] = nil
	}
	beat["link"] = status.Mode
	beat["link_connected"] = status.Connected
	if status.Connected && time.Now().After(s.nextPeers) {
		s.nextPeers = time.Now().Add(30 * time.Second)
		s.peersMu.Lock()
		if !s.busy {
			s.busy = true
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
				defer cancel()
				if peers, err := s.spoke.Peers(ctx); err == nil {
					mail.SavePeers(cfg, peers)
				}
				s.peersMu.Lock()
				s.busy = false
				s.peersMu.Unlock()
			}()
		}
		s.peersMu.Unlock()
	}
}

func (s *spokeExt) Close() {
	s.cancel()
	s.spoke.Wait()
}

// snapshotFiles returns this machine's own task files for the hub.
func snapshotFiles(cfg *config.Config) remote.SnapshotFunc {
	return func() map[string][]byte {
		out := map[string][]byte{}
		paths, _ := filepath.Glob(filepath.Join(cfg.TasksDir, cfg.Prefix+"*.json"))
		for _, p := range paths {
			data, err := os.ReadFile(p)
			if err != nil {
				continue
			}
			if m := store.ReadMap(p); m != nil && pyval.EqualStr(m["generator"], render.Generator) {
				out[filepath.Base(p)] = data
			}
		}
		return out
	}
}

func linkExtensions(cfg *config.Config, logf func(string)) ([]engine.Extension, error) {
	exts := []engine.Extension{&mailExt{}}
	var firstErr error
	if cfg.ReceivePort != 0 {
		ctx, cancel := context.WithCancel(context.Background())
		hub, err := remote.StartHub(ctx, cfg, remote.HubOptions{})
		if err != nil {
			cancel()
			firstErr = err
			logf(fmt.Sprintf("Empfänger nicht gestartet: %v", err))
		} else {
			logf(fmt.Sprintf("empfange Sessions anderer Rechner auf %s:%d (v2-Link und v1)", cfg.ReceiveBind, cfg.ReceivePort))
			exts = append(exts, &hubExt{hub: hub, cancel: cancel})
		}
	}
	if cfg.PushURL != "" {
		ctx, cancel := context.WithCancel(context.Background())
		spoke := remote.StartSpoke(ctx, cfg, snapshotFiles(cfg), nil)
		logf(fmt.Sprintf("verbinde mit %s als %s", cfg.PushURL, cfg.Host))
		exts = append(exts, &spokeExt{spoke: spoke, cancel: cancel, logf: logf})
	}
	return exts, firstErr
}

// waitForPush waits for the engine's first push result in its heartbeat (after a launchd
// start) and returns one line about it.
func waitForPush(cfg *config.Config, limit time.Duration) string {
	deadline := time.Now().Add(limit)
	for time.Now().Before(deadline) {
		beat := store.ReadMap(engine.HeartbeatPath(cfg))
		if beat != nil {
			if _, ok := beat["push_error"]; ok {
				if e := pyval.Str(beat["push_error"]); e != "" {
					return "link to " + cfg.PushURL + ": " + e
				}
				if pyval.Truthy(beat["link_connected"]) {
					return "link to " + cfg.PushURL + ": ok"
				}
			}
		}
		time.Sleep(time.Second)
	}
	return "link to " + cfg.PushURL + ": no result yet (see devmonitor status)"
}

func init() {
	extraCommands["msg"] = cmdMsg
	extraCommands["inbox"] = cmdInbox
	extraCommands["remote"] = cmdRemote
}

func cmdMsg(cfg *config.Config, raw []string, _ int64) int {
	a := parseArgs(raw, []string{"from", "session"}, []string{"peek", "dir"}, nil)
	action := a.arg(0)
	if len(a.errors) > 0 || !contains([]string{"send", "peers", "inbox"}, action) {
		fmt.Fprintln(os.Stderr, "usage: devmonitor msg send <name>[@host] <text> [--from ADDR] | peers | inbox [--session ID] [--peek | --dir]")
		return 2
	}
	fail := func(err error) int {
		fmt.Fprintf(os.Stderr, "devmonitor msg: %v\n", err)
		return 1
	}
	switch action {
	case "send":
		to := a.arg(1)
		if to == "" {
			fmt.Fprintln(os.Stderr, "usage: devmonitor msg send <name>[@host] <text>  (text or stdin)")
			return 2
		}
		text := strings.Join(a.pos[min(2, len(a.pos)):], " ")
		if text == "" {
			data, _ := readAll(os.Stdin)
			text = string(data)
		}
		out, err := mail.Send(cfg, to, text, a.str("from"), 10*time.Second)
		if err != nil {
			return fail(err)
		}
		fmt.Println(out)
	case "peers":
		var peers []mail.Peer
		if cfg.PushURL != "" && cfg.ReceivePort == 0 {
			p, _, err := mail.RemotePeers(cfg)
			if err != nil {
				return fail(err)
			}
			peers = p
		} else {
			peers = mail.Peers(cfg)
		}
		for _, p := range peers {
			fmt.Printf("%s %s %s\n", pad(p.Address, 40), pad(orQ(p.Status), 8), p.Cwd)
		}
	case "inbox":
		sid := a.str("session")
		if sid == "" {
			sid = pyval.Str(mail.OwnSession(cfg)["sessionId"])
		}
		if sid == "" {
			return fail(fmt.Errorf("not inside a Claude Code session: pass --session <id>"))
		}
		if a.bools["dir"] {
			fmt.Println(mail.InboxDir(cfg, sid))
			return 0
		}
		msgs := mail.ReadInbox(cfg, sid, !a.bools["peek"])
		if len(msgs) == 0 {
			fmt.Println("no messages")
		} else {
			fmt.Println(mail.FormatMessages(msgs))
		}
	}
	return 0
}

func orQ(s string) string {
	if s == "" {
		return "?"
	}
	return s
}

// cmdInbox is the asyncRewake hook: exit 2 with the messages on stderr wakes the session;
// anything else exits 0.
func cmdInbox(cfg *config.Config, _ []string, _ int64) (code int) {
	defer func() {
		if recover() != nil {
			code = 0
		}
	}()
	event, _ := readAll(os.Stdin)
	text, code := mail.InboxHook(cfg, event)
	if code == mail.ExitMessages {
		fmt.Fprintln(os.Stderr, text)
		return code
	}
	return 0
}
