package mail

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// Listener timing: inbox poll, registry check and the longest wait.
const (
	ListenPoll  = time.Second
	ListenAlive = 30 * time.Second
	ListenMax   = 23 * time.Hour
)

// Exit codes of the inbox listener hook.
const (
	ExitQuiet    = 0 // replaced, session gone, time up or any error
	ExitMessages = 2 // messages on stderr wake the session (asyncRewake)
)

// Listen waits for messages for one session (the asyncRewake inbox listener). It
// returns the framed messages and ExitMessages, or "" and ExitQuiet when a newer
// listener took over, the session is gone, the time is up or anything fails.
func Listen(cfg *config.Config, sessionID string) (string, int) {
	return ListenWith(cfg, sessionID, ListenPoll, ListenAlive, ListenMax)
}

// ListenWith is Listen with explicit timing (tests).
func ListenWith(cfg *config.Config, sessionID string, poll, alive, max time.Duration) (text string, code int) {
	defer func() {
		if recover() != nil {
			text, code = "", ExitQuiet
		}
	}()
	pidfile := filepath.Join(Dir(cfg), "listen", store.SafeName(sessionID)+".pid")
	me := fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
	if _, err := store.WriteJSON(pidfile, me, false); err != nil {
		return "", ExitQuiet
	}
	mine := func() bool { s, _ := store.ReadJSON(pidfile).(string); return s == me }
	deadline := time.Now().Add(max)
	nextAlive := time.Now().Add(alive)
	for time.Now().Before(deadline) {
		if !mine() {
			return "", ExitQuiet // a newer listener took over
		}
		if msgs := ReadInbox(cfg, sessionID, true); len(msgs) > 0 {
			if mine() {
				_ = os.Remove(pidfile)
			}
			return FormatMessages(msgs), ExitMessages
		}
		if !time.Now().Before(nextAlive) {
			nextAlive = time.Now().Add(alive)
			if _, ok := loadRegistry(cfg.ClaudeSessionsDir)[sessionID]; !ok {
				return "", ExitQuiet
			}
		}
		time.Sleep(poll)
	}
	return "", ExitQuiet
}

// InboxHook runs the listener for a Claude Code hook event (JSON with session_id on
// stdin). The caller writes text plus "\n" to stderr when the code is ExitMessages and
// exits with the code. It never fails: errors give ExitQuiet.
func InboxHook(cfg *config.Config, event []byte) (text string, code int) {
	defer func() {
		if recover() != nil {
			text, code = "", ExitQuiet
		}
	}()
	if cfg == nil {
		return "", ExitQuiet
	}
	var ev map[string]any
	if len(event) == 0 {
		event = []byte("{}")
	}
	if json.Unmarshal(event, &ev) != nil {
		return "", ExitQuiet
	}
	sid, _ := ev["session_id"].(string)
	if sid == "" {
		return "", ExitQuiet
	}
	return Listen(cfg, sid)
}
