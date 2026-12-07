package mail

import (
	"path/filepath"
	"sync"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

// SeenTTL is how long a receiver remembers a message id.
const SeenTTL = time.Hour

const seenMax = 10000

// SeenEntry is the remembered outcome of a received message.
type SeenEntry struct {
	At     float64 `json:"at"`
	Status string  `json:"status,omitempty"`
	Error  string  `json:"error,omitempty"`
}

// Seen remembers the ids of received messages for SeenTTL, on disk, so a message the
// sender delivers twice (at-least-once) is handled once, across restarts too.
type Seen struct {
	path string
	mu   sync.Mutex
	ids  map[string]SeenEntry
}

// OpenSeen loads the set stored at <state_dir>/mail/seen-<role>.json.
func OpenSeen(cfg *config.Config, role string) *Seen {
	s := &Seen{path: filepath.Join(Dir(cfg), "seen-"+store.SafeName(role)+".json"), ids: map[string]SeenEntry{}}
	for id, v := range store.ReadMap(s.path) {
		if m, ok := v.(map[string]any); ok {
			s.ids[id] = SeenEntry{At: num(m["at"]), Status: str(m["status"]), Error: str(m["error"])}
		}
	}
	return s
}

// Get returns the remembered outcome of id.
func (s *Seen) Get(id string) (SeenEntry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.ids[id]
	if ok && nowSeconds()-e.At > SeenTTL.Seconds() {
		return SeenEntry{}, false
	}
	return e, ok
}

// Add remembers id with its outcome and saves the set.
func (s *Seen) Add(id, status, errText string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := nowSeconds()
	for k, e := range s.ids {
		if now-e.At > SeenTTL.Seconds() {
			delete(s.ids, k)
		}
	}
	if len(s.ids) >= seenMax {
		var oldest string
		for k, e := range s.ids {
			if oldest == "" || e.At < s.ids[oldest].At {
				oldest = k
			}
		}
		delete(s.ids, oldest)
	}
	s.ids[id] = SeenEntry{At: now, Status: status, Error: errText}
	_, _ = store.WriteJSON(s.path, s.ids, false)
}
