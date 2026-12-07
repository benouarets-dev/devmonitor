package remote

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/link"
	"github.com/benouarets-dev/devmonitor/internal/mail"
)

// HubOptions tune a hub. The zero value reads the token from cfg.TokenFile.
type HubOptions struct {
	// Token overrides cfg.TokenFile (tests).
	Token string
	// OnSnapshot, if set, runs after a host's snapshot was applied (v1 and v2).
	OnSnapshot func(host string)
	// QueuePoll is how often a link looks for queued messages written by other
	// processes (default 1 s).
	QueuePoll time.Duration
}

// Hub receives snapshots and relays messages. It is an http.Handler; StartHub also
// listens on cfg.ReceiveBind:cfg.ReceivePort.
type Hub struct {
	cfg   *config.Config
	token []byte
	opts  HubOptions
	seen  *mail.Seen

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	mu    sync.Mutex
	links map[string]*hubLink

	srv *http.Server
	ln  net.Listener

	// testAfterRoute runs after a message from a link was routed, before its ack.
	testAfterRoute func()
}

type hubLink struct {
	host     string
	conn     *link.Conn
	wake     chan struct{}
	done     chan struct{}
	mu       sync.Mutex
	inflight map[string]bool
}

// NewHub builds a hub without listening (use it as an http.Handler).
func NewHub(cfg *config.Config, opts HubOptions) (*Hub, error) {
	token := opts.Token
	if token == "" {
		token = ReadToken(cfg.TokenFile)
	}
	if token == "" {
		return nil, fmt.Errorf("receiver needs a token: run `devmonitor remote token` (%s)", cfg.TokenFile)
	}
	if opts.QueuePoll <= 0 {
		opts.QueuePoll = time.Second
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Hub{cfg: cfg, token: []byte(token), opts: opts, seen: mail.OpenSeen(cfg, "hub"),
		ctx: ctx, cancel: cancel, links: map[string]*hubLink{}}, nil
}

// StartHub starts the hub on cfg.ReceiveBind:cfg.ReceivePort. It stops when ctx ends
// or Close is called.
func StartHub(ctx context.Context, cfg *config.Config, opts HubOptions) (*Hub, error) {
	if cfg.ReceivePort == 0 {
		return nil, errors.New("receiver is off (receive_port = 0)")
	}
	h, err := NewHub(cfg, opts)
	if err != nil {
		return nil, err
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(cfg.ReceiveBind, strconv.Itoa(cfg.ReceivePort)))
	if err != nil {
		h.cancel()
		return nil, err
	}
	h.ln = ln
	h.srv = &http.Server{Handler: h, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: 30 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}
	go func() { _ = h.srv.Serve(ln) }()
	go func() {
		select {
		case <-ctx.Done():
			_ = h.Close()
		case <-h.ctx.Done():
		}
	}()
	return h, nil
}

// Addr is the listening address (StartHub only).
func (h *Hub) Addr() string {
	if h.ln == nil {
		return ""
	}
	return h.ln.Addr().String()
}

// Close stops the server and ends every link.
func (h *Hub) Close() error {
	h.cancel()
	var err error
	if h.srv != nil {
		sctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		err = h.srv.Shutdown(sctx)
		cancel()
	}
	h.mu.Lock()
	for _, l := range h.links {
		_ = l.conn.Abort()
	}
	h.mu.Unlock()
	h.wg.Wait()
	return err
}

// Links returns the hosts with a live v2 link, sorted.
func (h *Hub) Links() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, 0, len(h.links))
	for host := range h.links {
		out = append(out, host)
	}
	sort.Strings(out)
	return out
}

// Wake makes the host's link send its queued messages now.
func (h *Hub) Wake(host string) {
	h.mu.Lock()
	l := h.links[host]
	h.mu.Unlock()
	if l != nil {
		select {
		case l.wake <- struct{}{}:
		default:
		}
	}
}

// wakeFor wakes the link of a message's target host after it was queued.
func (h *Hub) wakeFor(status string) {
	if host, ok := strings.CutPrefix(status, "queued for "); ok {
		h.Wake(host)
	}
}

func writeJSON(w http.ResponseWriter, code int, body any) {
	raw, _ := json.Marshal(body)
	raw = append(raw, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(raw)))
	w.WriteHeader(code)
	_, _ = w.Write(raw)
}

func (h *Hub) authorized(r *http.Request) bool {
	auth := r.Header.Get("Authorization")
	var given []byte
	if strings.HasPrefix(auth, "Bearer ") {
		given = []byte(strings.TrimSpace(auth[7:]))
	}
	return subtle.ConstantTimeCompare(given, h.token) == 1
}

// ServeHTTP serves the v1 endpoints and the v2 link.
func (h *Hub) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Server", "devmonitor")
	if !Allowed(h.cfg.ReceiveAllow, r.RemoteAddr) {
		writeJSON(w, http.StatusForbidden, map[string]any{"error": "client not allowed"})
		return
	}
	path := r.URL.Path
	switch r.Method {
	case http.MethodGet, http.MethodHead:
		switch path {
		case "/v1/health":
			writeJSON(w, http.StatusOK, map[string]any{"ok": true})
			return
		case "/v1/messages", "/v1/peers", "/v2/link":
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
	case http.MethodPost:
		switch path {
		case "/v1/snapshot", "/v1/messages", "/v1/messages/ack":
		default:
			writeJSON(w, http.StatusNotFound, map[string]any{"error": "not found"})
			return
		}
	default:
		writeJSON(w, http.StatusMethodNotAllowed, map[string]any{"error": "method not allowed"})
		return
	}
	if !h.authorized(r) {
		writeJSON(w, http.StatusUnauthorized, map[string]any{"error": "bad token"})
		return
	}
	switch {
	case path == "/v2/link":
		h.serveLink(w, r)
	case path == "/v1/peers":
		writeJSON(w, http.StatusOK, map[string]any{"peers": mail.Peers(h.cfg)})
	case path == "/v1/messages" && r.Method != http.MethodPost:
		host := r.URL.Query().Get("host")
		if !ValidHost(host) {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid host"})
			return
		}
		msgs := mail.QueuedForHost(h.cfg, host)
		if msgs == nil {
			msgs = []mail.Message{}
		}
		writeJSON(w, http.StatusOK, map[string]any{"messages": msgs})
	default:
		h.servePost(w, r)
	}
}

func (h *Hub) servePost(w http.ResponseWriter, r *http.Request) {
	if r.ContentLength < 0 || r.ContentLength > MaxBody {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]any{"error": "body missing or too large"})
		return
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, r.ContentLength))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "body unreadable"})
		return
	}
	payload, err := decodeJSON(raw)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid JSON"})
		return
	}
	var result any
	switch r.URL.Path {
	case "/v1/snapshot":
		res, err := ApplySnapshot(h.cfg, payload, clientIP(r.RemoteAddr), "v1")
		if err != nil {
			h.answerError(w, err)
			return
		}
		if h.opts.OnSnapshot != nil {
			h.opts.OnSnapshot(payload.(map[string]any)["host"].(string))
		}
		result = res
	case "/v1/messages":
		msg, err := mail.CheckMessage(payload)
		if err != nil {
			h.answerError(w, err)
			return
		}
		status, err := mail.Route(h.cfg, msg)
		if err != nil {
			h.answerError(w, err)
			return
		}
		h.wakeFor(status)
		result = map[string]any{"ok": true, "status": status}
	default:
		p, _ := payload.(map[string]any)
		host, _ := p["host"].(string)
		list, ok := p["ids"].([]any)
		if !ValidHost(host) || !ok {
			writeJSON(w, http.StatusBadRequest, map[string]any{"error": "invalid ack"})
			return
		}
		var ids []string
		for _, x := range list {
			if s, ok := x.(string); ok {
				ids = append(ids, s)
			}
		}
		result = map[string]any{"ok": true, "acked": mail.AckForHost(h.cfg, host, ids)}
	}
	writeJSON(w, http.StatusOK, result)
}

func (h *Hub) answerError(w http.ResponseWriter, err error) {
	var me *mail.Error
	var ie *invalidError
	switch {
	case errors.As(err, &me):
		code := http.StatusBadRequest
		if mail.IsNotFound(err) {
			code = http.StatusNotFound
		}
		writeJSON(w, code, map[string]any{"error": me.Msg})
	case errors.As(err, &ie):
		writeJSON(w, http.StatusBadRequest, map[string]any{"error": ie.msg})
	default:
		writeJSON(w, http.StatusInternalServerError, map[string]any{"error": "write failed"})
	}
}

func clientIP(remote string) string {
	if h, _, err := net.SplitHostPort(remote); err == nil {
		return h
	}
	return remote
}

// ---------------------------------------------------------------- v2 link

func (h *Hub) serveLink(w http.ResponseWriter, r *http.Request) {
	conn, err := link.Upgrade(w, r)
	if err != nil {
		return
	}
	h.wg.Add(1)
	defer h.wg.Done()
	defer conn.Abort()
	conn.SetMaxMessage(MaxBody)
	conn.SetReadTimeout(10 * time.Second)
	var hello Frame
	_, data, err := conn.ReadMessage()
	if err != nil {
		return
	}
	if json.Unmarshal(data, &hello) != nil || hello.Type != TypeHello || !ValidHost(hello.Host) || hello.Version < ProtocolVersion {
		_ = conn.WriteText(encodeFrame(Frame{Type: TypeError, Error: "expected hello with a valid host and version 2", Ref: TypeHello}))
		_ = conn.Close(link.ClosePolicy, "bad hello", time.Second)
		return
	}
	conn.SetReadTimeout(ReadTimeout)
	l := &hubLink{host: hello.Host, conn: conn, wake: make(chan struct{}, 1), done: make(chan struct{}), inflight: map[string]bool{}}
	h.mu.Lock()
	if h.ctx.Err() != nil {
		h.mu.Unlock()
		return
	}
	old := h.links[l.host]
	h.links[l.host] = l
	h.mu.Unlock()
	if old != nil {
		_ = old.conn.Abort() // a newer link of the same host takes over
	}
	defer func() {
		close(l.done)
		h.mu.Lock()
		if h.links[l.host] == l {
			delete(h.links, l.host)
		}
		h.mu.Unlock()
	}()
	if conn.WriteText(encodeFrame(Frame{Type: TypeWelcome, Host: h.cfg.Host, Version: ProtocolVersion})) != nil {
		return
	}
	client := clientIP(r.RemoteAddr)
	go h.sendLoop(l)
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		if err := h.handleFrame(l, client, data); err != nil {
			return
		}
	}
}

// sendLoop pushes the host's queued messages: at once, on Wake and every QueuePoll.
// Each message goes out once per link; a new link sends every unacknowledged one again.
func (h *Hub) sendLoop(l *hubLink) {
	tick := time.NewTicker(h.opts.QueuePoll)
	defer tick.Stop()
	for {
		queued := mail.QueuedForHost(h.cfg, l.host)
		ids := map[string]bool{}
		for _, m := range queued {
			ids[m.ID] = true
			l.mu.Lock()
			sent := l.inflight[m.ID]
			l.inflight[m.ID] = true
			l.mu.Unlock()
			if sent {
				continue
			}
			if l.conn.WriteText(encodeFrame(msgFrame(m))) != nil {
				_ = l.conn.Abort()
				return
			}
		}
		l.mu.Lock()
		for id := range l.inflight {
			if !ids[id] {
				delete(l.inflight, id) // acked, also over v1, or expired
			}
		}
		l.mu.Unlock()
		select {
		case <-l.done:
			return
		case <-h.ctx.Done():
			return
		case <-l.wake:
		case <-tick.C:
		}
	}
}

func (h *Hub) send(l *hubLink, f Frame) error { return l.conn.WriteText(encodeFrame(f)) }

// handleFrame handles one frame from a spoke; an error ends the link.
func (h *Hub) handleFrame(l *hubLink, client string, data []byte) error {
	var f Frame
	if err := json.Unmarshal(data, &f); err != nil {
		return h.send(l, Frame{Type: TypeError, Error: "invalid frame"})
	}
	switch f.Type {
	case TypeSnapshot:
		files := map[string]any{}
		for name, raw := range f.Files {
			v, err := decodeJSON(raw)
			if err != nil {
				return h.send(l, Frame{Type: TypeError, Error: "invalid file", Ref: TypeSnapshot})
			}
			files[name] = v
		}
		res, err := ApplySnapshot(h.cfg, map[string]any{"host": l.host, "files": files}, client, "v2")
		if err != nil {
			text := "write failed"
			var ie *invalidError
			if errors.As(err, &ie) {
				text = ie.msg
			}
			return h.send(l, Frame{Type: TypeError, Error: text, Ref: TypeSnapshot})
		}
		if h.opts.OnSnapshot != nil {
			h.opts.OnSnapshot(l.host)
		}
		return h.send(l, Frame{Type: TypeSnapshotOK, Written: res.Written, Removed: res.Removed})
	case TypeMsg:
		msg, err := f.message()
		if err != nil {
			if f.ID != "" && len(f.ID) <= 64 {
				return h.send(l, Frame{Type: TypeAck, ID: f.ID, Error: err.Error()})
			}
			return h.send(l, Frame{Type: TypeError, Error: err.Error(), Ref: TypeMsg})
		}
		if e, ok := h.seen.Get(msg.ID); ok {
			return h.send(l, Frame{Type: TypeAck, ID: msg.ID, Status: e.Status, Error: e.Error})
		}
		status, err := mail.Route(h.cfg, msg)
		if err != nil {
			var me *mail.Error
			if !errors.As(err, &me) {
				// Not stored: no ack, the spoke sends it again on its next link.
				return h.send(l, Frame{Type: TypeError, Error: "write failed", Ref: msg.ID})
			}
			h.seen.Add(msg.ID, "", me.Msg)
			return h.send(l, Frame{Type: TypeAck, ID: msg.ID, Error: me.Msg})
		}
		h.seen.Add(msg.ID, status, "")
		h.wakeFor(status)
		if h.testAfterRoute != nil {
			h.testAfterRoute()
		}
		return h.send(l, Frame{Type: TypeAck, ID: msg.ID, Status: status})
	case TypeAck:
		if f.ID != "" {
			mail.AckForHost(h.cfg, l.host, []string{f.ID})
			l.mu.Lock()
			delete(l.inflight, f.ID)
			l.mu.Unlock()
		}
		return nil
	case TypePeersReq:
		return h.send(l, Frame{Type: TypePeers, Req: f.Req, Peers: mail.Peers(h.cfg)})
	case TypeError, TypeHello:
		return nil
	}
	return h.send(l, Frame{Type: TypeError, Error: "unknown frame type", Ref: f.Type})
}
