package remote

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net/http"
	"net/url"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/link"
	"github.com/benouarets-dev/devmonitor/internal/mail"
)

// Modes of a spoke.
const (
	ModeLink = "link" // v2 WebSocket link
	ModeHTTP = "http" // v1 push and poll (hub without /v2/link)
)

// Status is a spoke's view of its connection to the hub.
type Status struct {
	Mode      string    // ModeLink or ModeHTTP
	Connected bool      // a v2 link is up, or the last v1 push worked
	LastOK    time.Time // the hub last accepted a snapshot
	LastError string    // "" while everything works; never contains the token
	Blocked   bool      // macOS Local Network privacy blocks the hub
	Hub       string    // the hub's host name from its welcome
}

// SnapshotFunc returns the spoke's current task files: file name to JSON content.
type SnapshotFunc func() map[string][]byte

// DeliverFunc delivers a message from the hub on this machine. An error leaves the
// message unacknowledged (the hub sends it again on the next link).
type DeliverFunc func(mail.Message) error

// Spoke keeps the link to the hub. Create it with StartSpoke.
type Spoke struct {
	cfg      *config.Config
	snapshot SnapshotFunc
	deliver  DeliverFunc
	seen     *mail.Seen

	wakeOut  chan struct{}
	wakeSnap chan struct{}
	done     chan struct{}

	mu  sync.Mutex
	st  Status
	cur *spokeLink

	// Timing; tests shorten it.
	minBackoff, maxBackoff time.Duration
	tick                   time.Duration // outbox and snapshot check
	pingEvery, readTimeout time.Duration
	pushEvery, probeEvery  time.Duration
	fetchEvery             time.Duration

	// testAfterDeliver runs after a message was delivered, before its ack.
	testAfterDeliver func()
}

type spokeLink struct {
	conn     *link.Conn
	mu       sync.Mutex
	inflight map[string]bool
	waiters  map[string]chan []mail.Peer
}

// StartSpoke starts the link to cfg.PushURL in the background. snapshot is called on
// every check (about every 2 s and after Notify); deliver nil means mail.Receive
// (inbox, else pending). The spoke stops when ctx ends; Wait waits for that.
func StartSpoke(ctx context.Context, cfg *config.Config, snapshot SnapshotFunc, deliver DeliverFunc) *Spoke {
	s := newSpoke(cfg, snapshot, deliver)
	go s.run(ctx)
	return s
}

func newSpoke(cfg *config.Config, snapshot SnapshotFunc, deliver DeliverFunc) *Spoke {
	if deliver == nil {
		deliver = func(m mail.Message) error { return mail.Receive(cfg, m) }
	}
	if snapshot == nil {
		snapshot = func() map[string][]byte { return nil }
	}
	return &Spoke{cfg: cfg, snapshot: snapshot, deliver: deliver, seen: mail.OpenSeen(cfg, "spoke"),
		wakeOut: make(chan struct{}, 1), wakeSnap: make(chan struct{}, 1), done: make(chan struct{}),
		st: Status{Mode: ModeLink}, minBackoff: MinBackoff, maxBackoff: MaxBackoff, tick: 2 * time.Second,
		pingEvery: PingEvery, readTimeout: ReadTimeout, pushEvery: PushEvery, probeEvery: V2ProbeEvery,
		fetchEvery: FetchEvery}
}

// Status returns the current link state.
func (s *Spoke) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.st
}

// Wait blocks until the spoke stopped (after its context ended).
func (s *Spoke) Wait() { <-s.done }

// Notify makes the spoke check its snapshot now (call it after rendering).
func (s *Spoke) Notify() { poke(s.wakeSnap) }

// Send queues msg in the outbox and sends it as soon as the link is up. It stays
// queued until the hub acknowledges it (at most mail.PendingTTL).
func (s *Spoke) Send(msg mail.Message) error {
	if err := mail.Enqueue(s.cfg, msg); err != nil {
		return err
	}
	poke(s.wakeOut)
	return nil
}

// Peers asks the hub for the addressable sessions on all hosts.
func (s *Spoke) Peers(ctx context.Context) ([]mail.Peer, error) {
	s.mu.Lock()
	l, mode := s.cur, s.st.Mode
	s.mu.Unlock()
	if mode == ModeHTTP {
		var body struct {
			Peers []mail.Peer `json:"peers"`
		}
		if err := s.hubJSON(ctx, http.MethodGet, "/v1/peers", nil, &body); err != nil {
			return nil, err
		}
		return body.Peers, nil
	}
	if l == nil {
		return nil, errors.New("not connected to the dashboard machine")
	}
	req := mail.NewID()
	ch := make(chan []mail.Peer, 1)
	l.mu.Lock()
	l.waiters[req] = ch
	l.mu.Unlock()
	defer func() {
		l.mu.Lock()
		delete(l.waiters, req)
		l.mu.Unlock()
	}()
	if err := l.conn.WriteText(encodeFrame(Frame{Type: TypePeersReq, Req: req})); err != nil {
		return nil, err
	}
	select {
	case p := <-ch:
		return p, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func poke(ch chan struct{}) {
	select {
	case ch <- struct{}{}:
	default:
	}
}

func (s *Spoke) update(fn func(*Status)) {
	s.mu.Lock()
	fn(&s.st)
	s.mu.Unlock()
}

// BlockedByLocalNetwork reports whether err looks like macOS Local Network privacy
// (EHOSTUNREACH, errno 65, "No route to host").
func BlockedByLocalNetwork(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.EHOSTUNREACH) {
		return true
	}
	text := strings.ToLower(err.Error())
	return strings.Contains(text, "errno 65") || strings.Contains(text, "no route to host")
}

// errorText renders a connection error for Status; on macOS a Local Network block gets
// LocalNetworkHint.
func errorText(err error, goos string) (string, bool) {
	text := err.Error()
	if len(text) > 200 {
		text = text[:200]
	}
	if goos == "darwin" && BlockedByLocalNetwork(err) {
		return text + " · " + LocalNetworkHint, true
	}
	return text, false
}

func (s *Spoke) fail(err error) bool {
	text, blocked := errorText(err, runtime.GOOS)
	s.update(func(st *Status) {
		st.Connected = false
		st.LastError = text
		st.Blocked = blocked
	})
	return blocked
}

func (s *Spoke) sleep(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// jitter spreads d over [0.75 d, 1.25 d], clamped to the backoff range.
func (s *Spoke) jitter(d time.Duration) time.Duration {
	j := time.Duration(float64(d) * (0.75 + rand.Float64()*0.5))
	return max(s.minBackoff, min(j, s.maxBackoff))
}

func (s *Spoke) run(ctx context.Context) {
	defer close(s.done)
	backoff := s.minBackoff
	for ctx.Err() == nil {
		up, err := s.runLink(ctx)
		if ctx.Err() != nil {
			return
		}
		var he *link.HandshakeError
		if errors.As(err, &he) && he.Status == http.StatusNotFound {
			// A hub without /v2/link (the Python version): v1 push and poll for a while.
			s.update(func(st *Status) { st.Mode = ModeHTTP })
			s.runV1(ctx, time.Now().Add(s.probeEvery))
			s.update(func(st *Status) { st.Mode = ModeLink })
			backoff = s.minBackoff
			continue
		}
		blocked := false
		if err != nil {
			blocked = s.fail(err)
		}
		if up {
			backoff = s.minBackoff
		}
		wait := s.jitter(backoff)
		if blocked {
			wait = BlockedRetry
		}
		if !s.sleep(ctx, wait) {
			return
		}
		backoff = min(backoff*2, s.maxBackoff)
	}
}

// runLink runs one link until it drops. up reports whether the hub welcomed it.
func (s *Spoke) runLink(ctx context.Context) (up bool, err error) {
	token := ReadToken(s.cfg.TokenFile)
	if token == "" {
		return false, fmt.Errorf("no token in %s", s.cfg.TokenFile)
	}
	if s.cfg.PushURL == "" {
		return false, errors.New("no push_url configured")
	}
	dctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	conn, err := link.Dial(dctx, LinkURL(s.cfg.PushURL), http.Header{"Authorization": {"Bearer " + token}})
	cancel()
	if err != nil {
		return false, err
	}
	defer conn.Abort()
	conn.SetMaxMessage(MaxBody)
	conn.SetReadTimeout(10 * time.Second)
	if err := conn.WriteText(encodeFrame(Frame{Type: TypeHello, Host: s.cfg.Host, Version: ProtocolVersion})); err != nil {
		return false, err
	}
	_, data, err := conn.ReadMessage()
	if err != nil {
		return false, err
	}
	var welcome Frame
	if json.Unmarshal(data, &welcome) != nil || welcome.Type != TypeWelcome {
		if welcome.Type == TypeError && welcome.Error != "" {
			return false, fmt.Errorf("hub refused the link: %s", welcome.Error)
		}
		return false, errors.New("hub sent no welcome")
	}
	conn.SetReadTimeout(s.readTimeout)
	l := &spokeLink{conn: conn, inflight: map[string]bool{}, waiters: map[string]chan []mail.Peer{}}
	s.mu.Lock()
	s.cur = l
	s.st.Connected, s.st.LastError, s.st.Blocked, s.st.Hub, s.st.Mode = true, "", false, welcome.Host, ModeLink
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		if s.cur == l {
			s.cur = nil
		}
		s.mu.Unlock()
	}()

	readErr := make(chan error, 1)
	go func() { readErr <- s.readLoop(l) }()
	stop := func(err error) (bool, error) {
		_ = conn.Abort()
		<-readErr
		return true, err
	}

	snapTick := time.NewTicker(s.tick)
	defer snapTick.Stop()
	outTick := time.NewTicker(time.Second)
	defer outTick.Stop()
	ping := time.NewTicker(s.pingEvery)
	defer ping.Stop()
	peers := time.NewTicker(30 * time.Second)
	defer peers.Stop()
	var lastDigest [32]byte
	var nextFull time.Time
	doSnap, doOut := true, true
	for {
		if doSnap {
			if err := s.linkSnapshot(l, &lastDigest, &nextFull); err != nil {
				return stop(err)
			}
		}
		if doOut {
			if err := s.linkOutbox(l); err != nil {
				return stop(err)
			}
		}
		doSnap, doOut = false, false
		select {
		case <-ctx.Done():
			go func() { <-readErr }()
			_ = conn.Close(link.CloseGoingAway, "shutdown", time.Second)
			return true, nil
		case err := <-readErr:
			return true, err
		case <-ping.C:
			if err := conn.Ping(nil); err != nil {
				return stop(err)
			}
		case <-peers.C:
			if err := conn.WriteText(encodeFrame(Frame{Type: TypePeersReq, Req: "cache"})); err != nil {
				return stop(err)
			}
		case <-snapTick.C:
			doSnap = true
		case <-s.wakeSnap:
			doSnap = true
		case <-outTick.C:
			doOut = true
		case <-s.wakeOut:
			doOut = true
		}
	}
}

// snapshotFiles returns the current files; invalid ones are left out.
func (s *Spoke) snapshotFiles() map[string]json.RawMessage {
	files := map[string]json.RawMessage{}
	for name, raw := range s.snapshot() {
		if !ValidFileName(s.cfg, name) {
			continue
		}
		raw = bytes.TrimSpace(raw)
		if len(raw) == 0 || raw[0] != '{' || !json.Valid(raw) {
			continue
		}
		files[name] = json.RawMessage(raw)
	}
	return files
}

// linkSnapshot sends the full snapshot when it changed or PushEvery passed. An empty
// set is sent too: it removes the host's files on the hub.
func (s *Spoke) linkSnapshot(l *spokeLink, last *[32]byte, nextFull *time.Time) error {
	body, _ := json.Marshal(struct {
		Type  string                     `json:"type"`
		Files map[string]json.RawMessage `json:"files"`
	}{TypeSnapshot, s.snapshotFiles()})
	digest := sha256.Sum256(body)
	now := time.Now()
	if digest == *last && now.Before(*nextFull) {
		return nil
	}
	if err := l.conn.WriteText(body); err != nil {
		return err
	}
	*last, *nextFull = digest, now.Add(s.pushEvery)
	return nil
}

// linkOutbox sends every queued message not sent on this link yet.
func (s *Spoke) linkOutbox(l *spokeLink) error {
	mail.PruneSent(s.cfg)
	for _, m := range mail.Outbox(s.cfg) {
		l.mu.Lock()
		sent := l.inflight[m.ID]
		l.inflight[m.ID] = true
		l.mu.Unlock()
		if sent {
			continue
		}
		if err := l.conn.WriteText(encodeFrame(msgFrame(m))); err != nil {
			return err
		}
	}
	return nil
}

func (s *Spoke) readLoop(l *spokeLink) error {
	for {
		_, data, err := l.conn.ReadMessage()
		if err != nil {
			return err
		}
		var f Frame
		if json.Unmarshal(data, &f) != nil {
			continue
		}
		switch f.Type {
		case TypeMsg:
			if err := s.receive(f, func(id string) error {
				return l.conn.WriteText(encodeFrame(Frame{Type: TypeAck, ID: id}))
			}); err != nil {
				return err
			}
		case TypeAck:
			if f.ID != "" {
				mail.Done(s.cfg, f.ID, f.Status, f.Error)
				l.mu.Lock()
				delete(l.inflight, f.ID)
				l.mu.Unlock()
			}
		case TypeSnapshotOK:
			s.update(func(st *Status) { st.LastOK, st.LastError = time.Now(), "" })
			// The peer list includes this host's sessions only after the snapshot.
			if err := l.conn.WriteText(encodeFrame(Frame{Type: TypePeersReq, Req: "cache"})); err != nil {
				return err
			}
		case TypeError:
			if f.Ref == TypeSnapshot {
				text := "hub refused the snapshot: " + f.Error
				s.update(func(st *Status) { st.LastError = text })
			}
		case TypePeers:
			if f.Req == "cache" {
				_ = mail.SavePeers(s.cfg, f.Peers)
				continue
			}
			l.mu.Lock()
			ch := l.waiters[f.Req]
			l.mu.Unlock()
			if ch != nil {
				select {
				case ch <- f.Peers:
				default:
				}
			}
		}
	}
}

// receive handles one message from the hub: deliver once (dedupe by id), then ack.
// A delivery error leaves it unacknowledged.
func (s *Spoke) receive(f Frame, ack func(id string) error) error {
	msg, err := f.message()
	if err != nil {
		if f.ID == "" || len(f.ID) > 64 {
			return nil
		}
		return ack(f.ID) // unusable: acknowledge so the hub drops it
	}
	if _, ok := s.seen.Get(msg.ID); !ok {
		if err := s.deliver(msg); err != nil {
			return nil
		}
		s.seen.Add(msg.ID, "delivered", "")
		if s.testAfterDeliver != nil {
			s.testAfterDeliver()
		}
	}
	return ack(msg.ID)
}

// ---------------------------------------------------------------- v1 fallback

var httpClient = &http.Client{Timeout: 10 * time.Second}

// hubError is an HTTP error answer of the hub.
type hubError struct {
	status int
	msg    string
}

func (e *hubError) Error() string {
	if e.msg != "" {
		return e.msg
	}
	return fmt.Sprintf("HTTP %d", e.status)
}

// hubJSON calls a v1 endpoint with the token and decodes the JSON answer into out.
func (s *Spoke) hubJSON(ctx context.Context, method, path string, body any, out any) error {
	token := ReadToken(s.cfg.TokenFile)
	if token == "" {
		return fmt.Errorf("no token in %s", s.cfg.TokenFile)
	}
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, strings.TrimRight(s.cfg.PushURL, "/")+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	resp, err := httpClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, MaxBody+1))
	if resp.StatusCode != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return &hubError{status: resp.StatusCode, msg: e.Error}
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(raw, out)
}

// runV1 pushes and polls like the Python version until the given time.
func (s *Spoke) runV1(ctx context.Context, until time.Time) {
	var lastDigest [32]byte
	var nextPush time.Time
	pushFailed := false
	var nextFetch time.Time
	tick := time.NewTicker(s.tick)
	defer tick.Stop()
	for time.Now().Before(until) {
		now := time.Now()
		body := map[string]any{"host": s.cfg.Host, "files": s.snapshotFiles()}
		raw, _ := json.Marshal(body)
		digest := sha256.Sum256(raw)
		if !now.Before(nextPush) || (digest != lastDigest && !pushFailed) {
			err := s.hubJSON(ctx, http.MethodPost, "/v1/snapshot", json.RawMessage(raw), nil)
			if err != nil {
				blocked := s.fail(err)
				pushFailed = true
				nextPush = now.Add(RetryAfter)
				if blocked {
					nextPush = now.Add(BlockedRetry)
				}
			} else {
				pushFailed = false
				lastDigest, nextPush = digest, now.Add(s.pushEvery)
				s.update(func(st *Status) { st.Connected, st.LastOK, st.LastError, st.Blocked = true, time.Now(), "", false })
			}
		}
		if !pushFailed && !now.Before(nextFetch) {
			nextFetch = now.Add(s.fetchEvery)
			s.v1Messages(ctx)
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		case <-s.wakeOut:
		case <-s.wakeSnap:
		}
	}
}

// v1Messages sends the outbox and fetches and acknowledges queued messages.
func (s *Spoke) v1Messages(ctx context.Context) {
	mail.PruneSent(s.cfg)
	for _, m := range mail.Outbox(s.cfg) {
		var res struct {
			Status string `json:"status"`
		}
		err := s.hubJSON(ctx, http.MethodPost, "/v1/messages", m, &res)
		var he *hubError
		switch {
		case err == nil:
			mail.Done(s.cfg, m.ID, res.Status, "")
		case errors.As(err, &he) && he.status >= 400 && he.status < 500:
			mail.Done(s.cfg, m.ID, "", he.Error())
		default:
			return // hub not reachable: keep it
		}
	}
	var got struct {
		Messages []json.RawMessage `json:"messages"`
	}
	if s.hubJSON(ctx, http.MethodGet, "/v1/messages?host="+url.QueryEscape(s.cfg.Host), nil, &got) != nil {
		return
	}
	var done []string
	for _, raw := range got.Messages {
		var f Frame
		if json.Unmarshal(raw, &f) != nil {
			continue
		}
		_ = s.receive(f, func(id string) error { done = append(done, id); return nil })
	}
	if len(done) > 0 {
		_ = s.hubJSON(ctx, http.MethodPost, "/v1/messages/ack", map[string]any{"host": s.cfg.Host, "ids": done}, nil)
	}
}
