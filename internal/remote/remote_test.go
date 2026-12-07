package remote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/benouarets-dev/devmonitor/internal/config"
	"github.com/benouarets-dev/devmonitor/internal/link"
	"github.com/benouarets-dev/devmonitor/internal/mail"
	"github.com/benouarets-dev/devmonitor/internal/store"
)

const testToken = "secret-token"

func testConfig(t *testing.T, host string) *config.Config {
	t.Helper()
	dir := t.TempDir()
	cfg := config.Defaults()
	cfg.Host = host
	cfg.StateDir = filepath.Join(dir, "state")
	cfg.TasksDir = filepath.Join(dir, "tasks")
	cfg.ClaudeSessionsDir = filepath.Join(dir, "claude")
	cfg.TokenFile = filepath.Join(dir, "token")
	if err := WriteToken(cfg.TokenFile, testToken); err != nil {
		t.Fatal(err)
	}
	return cfg
}

// liveSession registers a Claude Code session under this test's (live) pid.
func liveSession(t *testing.T, cfg *config.Config, sid, name string) {
	t.Helper()
	if _, err := store.WriteJSON(filepath.Join(cfg.ClaudeSessionsDir, "1.json"), map[string]any{
		"pid": os.Getpid(), "sessionId": sid, "name": name, "status": "idle"}, false); err != nil {
		t.Fatal(err)
	}
}

func taskFile(sid, name, state string) []byte {
	raw, _ := json.Marshal(map[string]any{"generator": Generator, "session_id": sid, "session_name": name,
		"owner": name, "host": "spoofed", "tasks": []any{map[string]any{"state": state}}})
	return raw
}

func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

type files struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (f *files) set(m map[string][]byte) {
	f.mu.Lock()
	f.m = m
	f.mu.Unlock()
}

func (f *files) get() map[string][]byte {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.m
}

type rig struct {
	hubCfg, spokeCfg *config.Config
	hub              *Hub
	srv              *httptest.Server
	spoke            *Spoke
	files            *files
	cancel           context.CancelFunc
}

func fastSpoke(s *Spoke) {
	s.minBackoff, s.maxBackoff = 20*time.Millisecond, 100*time.Millisecond
	s.tick, s.pingEvery, s.fetchEvery = 50*time.Millisecond, 200*time.Millisecond, 50*time.Millisecond
}

// newRig starts a hub on httptest and a spoke linked to it. wrap may replace the handler.
func newRig(t *testing.T, deliver DeliverFunc, wrap func(http.Handler) http.Handler, tweak func(*Spoke)) *rig {
	t.Helper()
	r := &rig{hubCfg: testConfig(t, "hub"), spokeCfg: testConfig(t, "mac"), files: &files{}}
	r.hubCfg.ReceivePort = 1 // "this is the hub" for mail.Send
	hub, err := NewHub(r.hubCfg, HubOptions{QueuePoll: 50 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	r.hub = hub
	var h http.Handler = hub
	if wrap != nil {
		h = wrap(hub)
	}
	r.srv = httptest.NewServer(h)
	r.spokeCfg.PushURL = r.srv.URL
	r.files.set(map[string][]byte{"claude-p-1.json": taskFile("abc", "dev", "running")})
	ctx, cancel := context.WithCancel(context.Background())
	r.cancel = cancel
	r.spoke = newSpoke(r.spokeCfg, r.files.get, deliver)
	fastSpoke(r.spoke)
	if tweak != nil {
		tweak(r.spoke)
	}
	go r.spoke.run(ctx)
	t.Cleanup(func() {
		cancel()
		r.spoke.Wait()
		r.srv.CloseClientConnections()
		_ = hub.Close()
		r.srv.Close()
	})
	return r
}

func (r *rig) remoteFile(name string) map[string]any {
	return store.ReadMap(filepath.Join(r.hubCfg.TasksDir, RemoteName("mac", name)))
}

func TestSnapshotReplace(t *testing.T) {
	r := newRig(t, nil, nil, nil)
	r.files.set(map[string][]byte{
		"claude-p-1.json": taskFile("abc", "dev", "running"),
		"claude-p-2.json": taskFile("def", "two", "running"),
		"bad name.json":   taskFile("x", "x", "x"),
	})
	r.spoke.Notify()
	eventually(t, "both files", func() bool { return r.remoteFile("claude-p-1.json") != nil && r.remoteFile("claude-p-2.json") != nil })
	if got := r.remoteFile("claude-p-1.json")["host"]; got != "mac" {
		t.Fatalf("host not forced: %v", got)
	}
	r.files.set(map[string][]byte{"claude-p-1.json": taskFile("abc", "dev", "done")})
	r.spoke.Notify()
	eventually(t, "replace", func() bool {
		f := r.remoteFile("claude-p-1.json")
		return r.remoteFile("claude-p-2.json") == nil && f != nil &&
			f["tasks"].([]any)[0].(map[string]any)["state"] == "done"
	})
	hosts := Hosts(r.hubCfg)
	if len(hosts) != 1 || hosts[0]["host"] != "mac" || hosts[0]["protocol"] != "v2" || hosts[0]["files"] != int64(1) {
		t.Fatalf("hosts %v", hosts)
	}
	st := r.spoke.Status()
	if !st.Connected || st.Mode != ModeLink || st.Hub != "hub" || st.LastError != "" {
		t.Fatalf("status %+v", st)
	}
	eventually(t, "last ok", func() bool { return !r.spoke.Status().LastOK.IsZero() })
	if links := r.hub.Links(); len(links) != 1 || links[0] != "mac" {
		t.Fatalf("links %v", links)
	}
	eventually(t, "peer cache", func() bool {
		p, _, err := mail.RemotePeers(r.spokeCfg)
		return err == nil && len(p) == 1 && p[0].Address == "dev@mac"
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if p, err := r.spoke.Peers(ctx); err != nil || len(p) != 1 {
		t.Fatal(p, err)
	}
}

func TestMessagesBothWays(t *testing.T) {
	r := newRig(t, nil, nil, nil)
	liveSession(t, r.hubCfg, "hub-sid", "ceo")
	liveSession(t, r.spokeCfg, "mac-sid", "dev")
	eventually(t, "snapshot", func() bool { return r.remoteFile("claude-p-1.json") != nil })

	// spoke -> hub, through the outbox like the CLI does.
	var status string
	var err error
	done := make(chan struct{})
	go func() {
		status, err = mail.Send(r.spokeCfg, "ceo@hub", "hello hub", "dev@mac", 5*time.Second)
		close(done)
	}()
	<-done
	if err != nil || status != "delivered" {
		t.Fatalf("send: %q %v", status, err)
	}
	if msgs := mail.ReadInbox(r.hubCfg, "hub-sid", true); len(msgs) != 1 || msgs[0].Text != "hello hub" {
		t.Fatalf("hub inbox %v", msgs)
	}
	// Unknown session: the hub's error reaches the sender.
	if _, err := mail.Send(r.spokeCfg, "nobody@hub", "x", "dev@mac", 5*time.Second); !mail.IsNotFound(err) {
		t.Fatalf("want no live session, got %v", err)
	}

	// hub -> spoke.
	status, err = mail.Send(r.hubCfg, "dev@mac", "hello mac", "ceo@hub", 0)
	if err != nil || status != "queued for mac" {
		t.Fatalf("hub send: %q %v", status, err)
	}
	eventually(t, "spoke inbox", func() bool { return len(mail.ReadInbox(r.spokeCfg, "mac-sid", false)) == 1 })
	eventually(t, "hub queue acked", func() bool { return len(mail.QueuedForHost(r.hubCfg, "mac")) == 0 })
}

func TestRedeliveryAfterDroppedLink(t *testing.T) {
	var delivered atomic.Int32
	var dropped atomic.Bool
	var r *rig
	r = newRig(t, func(m mail.Message) error {
		delivered.Add(1)
		return mail.Receive(r.spokeCfg, m)
	}, nil, func(s *Spoke) {
		s.testAfterDeliver = func() {
			if dropped.CompareAndSwap(false, true) {
				s.mu.Lock()
				l := s.cur
				s.mu.Unlock()
				_ = l.conn.Abort() // the ack is lost
			}
		}
	})
	liveSession(t, r.spokeCfg, "mac-sid", "dev")
	eventually(t, "snapshot", func() bool { return r.remoteFile("claude-p-1.json") != nil })
	if _, err := mail.Send(r.hubCfg, "dev@mac", "once", "ceo@hub", 0); err != nil {
		t.Fatal(err)
	}
	eventually(t, "acked after reconnect", func() bool { return dropped.Load() && len(mail.QueuedForHost(r.hubCfg, "mac")) == 0 })
	if n := delivered.Load(); n != 1 {
		t.Fatalf("delivered %d times", n)
	}
	if msgs := mail.ReadInbox(r.spokeCfg, "mac-sid", true); len(msgs) != 1 || msgs[0].Text != "once" {
		t.Fatalf("inbox %v", msgs)
	}
}

func TestSpokeResendsAfterDroppedAck(t *testing.T) {
	r := newRig(t, nil, nil, nil)
	var dropped atomic.Bool
	r.hub.testAfterRoute = func() {
		if dropped.CompareAndSwap(false, true) {
			r.hub.mu.Lock()
			l := r.hub.links["mac"]
			r.hub.mu.Unlock()
			_ = l.conn.Abort()
		}
	}
	liveSession(t, r.hubCfg, "hub-sid", "ceo")
	eventually(t, "link", func() bool { return len(r.hub.Links()) == 1 })
	msg, _ := mail.NewMessage("dev@mac", "ceo@hub", "exactly once")
	if err := r.spoke.Send(msg); err != nil {
		t.Fatal(err)
	}
	eventually(t, "outbox empty", func() bool { return dropped.Load() && len(mail.Outbox(r.spokeCfg)) == 0 })
	if msgs := mail.ReadInbox(r.hubCfg, "hub-sid", true); len(msgs) != 1 {
		t.Fatalf("hub inbox %d messages", len(msgs))
	}
	if m := store.ReadMap(filepath.Join(mail.SentDir(r.spokeCfg), msg.ID+".json")); m["status"] != "delivered" {
		t.Fatalf("result %v", m)
	}
}

func TestTokenRefused(t *testing.T) {
	r := newRig(t, nil, nil, func(s *Spoke) {
		_ = WriteToken(s.cfg.TokenFile, "wrong")
	})
	eventually(t, "error", func() bool { return strings.Contains(r.spoke.Status().LastError, "401") })
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := link.Dial(ctx, LinkURL(r.srv.URL), http.Header{"Authorization": {"Bearer nope"}})
	var he *link.HandshakeError
	if !errors.As(err, &he) || he.Status != 401 {
		t.Fatalf("want 401, got %v", err)
	}
	if len(r.hub.Links()) != 0 {
		t.Fatal("link up with a bad token")
	}
}

func TestAllowListRefused(t *testing.T) {
	cfg := testConfig(t, "hub")
	cfg.ReceiveAllow = []string{"10.0.0.0/8"}
	hub, _ := NewHub(cfg, HubOptions{Token: testToken})
	srv := httptest.NewServer(hub)
	defer srv.Close()
	defer hub.Close()
	resp, err := http.Get(srv.URL + "/v1/health")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != 403 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err = link.Dial(ctx, LinkURL(srv.URL), http.Header{"Authorization": {"Bearer " + testToken}})
	var he *link.HandshakeError
	if !errors.As(err, &he) || he.Status != 403 {
		t.Fatalf("want 403, got %v", err)
	}
}

func TestAllowed(t *testing.T) {
	allow := config.DefaultAllow
	for addr, want := range map[string]bool{
		"127.0.0.1:5": true, "[::ffff:192.168.1.2]:5": true, "[fe80::1%eth0]:5": true, "[::1]:9": true,
		"8.8.8.8:1": false, "[2001:db8::1]:1": false, "garbage": false, "10.1.2.3": true,
	} {
		if Allowed(allow, addr) != want {
			t.Errorf("%s: want %v", addr, want)
		}
	}
	if !Allowed([]string{"8.8.8.8", "bad"}, "8.8.8.8:1") || Allowed([]string{"8.8.8.9"}, "8.8.8.8:1") {
		t.Fatal("single address entries")
	}
}

func call(t *testing.T, method, url, token string, body any) (int, map[string]any) {
	t.Helper()
	var rd *bytes.Reader
	if body != nil {
		raw, _ := json.Marshal(body)
		rd = bytes.NewReader(raw)
	} else {
		rd = bytes.NewReader(nil)
	}
	req, _ := http.NewRequest(method, url, rd)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out
}

func TestV1Endpoints(t *testing.T) {
	cfg := testConfig(t, "hub")
	cfg.ReceivePort = 1
	hub, err := NewHub(cfg, HubOptions{Token: testToken})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(hub)
	defer srv.Close()
	defer hub.Close()
	liveSession(t, cfg, "hub-sid", "ceo")

	if code, body := call(t, "GET", srv.URL+"/v1/health", "", nil); code != 200 || body["ok"] != true {
		t.Fatal(code, body)
	}
	if code, _ := call(t, "GET", srv.URL+"/v1/peers", "", nil); code != 401 {
		t.Fatal(code)
	}
	if code, _ := call(t, "GET", srv.URL+"/nope", testToken, nil); code != 404 {
		t.Fatal(code)
	}
	var task map[string]any
	_ = json.Unmarshal(taskFile("abc", "dev", "running"), &task)
	snap := map[string]any{"host": "py", "files": map[string]any{"claude-p-1.json": task}}
	if code, body := call(t, "POST", srv.URL+"/v1/snapshot", testToken, snap); code != 200 || body["written"] != float64(1) {
		t.Fatal(code, body)
	}
	if code, body := call(t, "POST", srv.URL+"/v1/snapshot", testToken, map[string]any{"host": "a--b", "files": map[string]any{}}); code != 400 || body["error"] != "invalid host" {
		t.Fatal(code, body)
	}
	if code, body := call(t, "POST", srv.URL+"/v1/snapshot", testToken, map[string]any{"host": "py", "files": map[string]any{"../x.json": task}}); code != 400 || body["error"] != "invalid file name" {
		t.Fatal(code, body)
	}
	msg, _ := mail.NewMessage("ceo@hub", "dev@py", "to python")
	if code, body := call(t, "POST", srv.URL+"/v1/messages", testToken, msg); code != 200 || body["status"] != "queued for py" {
		t.Fatal(code, body)
	}
	other, _ := mail.NewMessage("x@py", "nobody@hub", "x")
	if code, _ := call(t, "POST", srv.URL+"/v1/messages", testToken, other); code != 404 {
		t.Fatal(code)
	}
	toCeo, _ := mail.NewMessage("dev@py", "ceo", "hi ceo")
	if code, body := call(t, "POST", srv.URL+"/v1/messages", testToken, toCeo); code != 200 || body["status"] != "delivered" {
		t.Fatal(code, body)
	}
	code, body := call(t, "GET", srv.URL+"/v1/messages?host=py", testToken, nil)
	if list, _ := body["messages"].([]any); code != 200 || len(list) != 1 {
		t.Fatal(code, body)
	}
	if code, _ := call(t, "GET", srv.URL+"/v1/messages?host=a--b", testToken, nil); code != 400 {
		t.Fatal(code)
	}
	if code, body := call(t, "POST", srv.URL+"/v1/messages/ack", testToken, map[string]any{"host": "py", "ids": []string{msg.ID}}); code != 200 || body["acked"] != float64(1) {
		t.Fatal(code, body)
	}
	code, body = call(t, "GET", srv.URL+"/v1/peers", testToken, nil)
	if peers, _ := body["peers"].([]any); code != 200 || len(peers) != 2 {
		t.Fatal(code, body)
	}
	// Body cap: a declared length above MaxBody is refused before reading.
	req, _ := http.NewRequest("POST", srv.URL+"/v1/snapshot", strings.NewReader("{}"))
	req.ContentLength = MaxBody + 1
	req.Header.Set("Authorization", "Bearer "+testToken)
	if resp, err := http.DefaultClient.Do(req); err == nil {
		resp.Body.Close()
		if resp.StatusCode != 413 {
			t.Fatal(resp.StatusCode)
		}
	}
}

func TestV1FallbackForOldHub(t *testing.T) {
	old := func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/v2/link" {
				writeJSON(w, 404, map[string]any{"error": "not found"})
				return
			}
			h.ServeHTTP(w, r)
		})
	}
	r := newRig(t, nil, old, nil)
	liveSession(t, r.hubCfg, "hub-sid", "ceo")
	liveSession(t, r.spokeCfg, "mac-sid", "dev")
	eventually(t, "v1 snapshot", func() bool { return r.remoteFile("claude-p-1.json") != nil })
	if st := r.spoke.Status(); st.Mode != ModeHTTP || !st.Connected {
		t.Fatalf("status %+v", st)
	}
	if hosts := Hosts(r.hubCfg); len(hosts) != 1 || hosts[0]["protocol"] != "v1" {
		t.Fatalf("hosts %v", hosts)
	}
	if _, err := mail.Send(r.hubCfg, "dev@mac", "via poll", "ceo@hub", 0); err != nil {
		t.Fatal(err)
	}
	eventually(t, "spoke inbox", func() bool { return len(mail.ReadInbox(r.spokeCfg, "mac-sid", false)) == 1 })
	eventually(t, "acked", func() bool { return len(mail.QueuedForHost(r.hubCfg, "mac")) == 0 })
	status, err := mail.Send(r.spokeCfg, "ceo@hub", "via post", "dev@mac", 5*time.Second)
	if err != nil || status != "delivered" {
		t.Fatal(status, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if p, err := r.spoke.Peers(ctx); err != nil || len(p) != 2 {
		t.Fatal(p, err)
	}
}

func TestBadHelloRefused(t *testing.T) {
	cfg := testConfig(t, "hub")
	hub, _ := NewHub(cfg, HubOptions{Token: testToken})
	srv := httptest.NewServer(hub)
	defer srv.Close()
	defer hub.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := link.Dial(ctx, LinkURL(srv.URL), http.Header{"Authorization": {"Bearer " + testToken}})
	if err != nil {
		t.Fatal(err)
	}
	_ = c.WriteText(encodeFrame(Frame{Type: TypeHello, Host: "a--b", Version: 2}))
	_, data, err := c.ReadMessage()
	if err != nil || !strings.Contains(string(data), `"ref":"hello"`) {
		t.Fatal(string(data), err)
	}
	var ce *link.CloseError
	if _, _, err := c.ReadMessage(); !errors.As(err, &ce) || ce.Code != link.ClosePolicy {
		t.Fatalf("want policy close, got %v", err)
	}
}

func TestCleanup(t *testing.T) {
	cfg := testConfig(t, "hub")
	var task map[string]any
	_ = json.Unmarshal(taskFile("abc", "dev", "running"), &task)
	for _, host := range []string{"old", "new"} {
		if _, err := ApplySnapshot(cfg, map[string]any{"host": host, "files": map[string]any{"claude-p-1.json": task}}, "127.0.0.1", "v2"); err != nil {
			t.Fatal(err)
		}
	}
	_, _ = store.WriteJSON(hostState(cfg, "old"), map[string]any{"host": "old", "last_push": float64(time.Now().Add(-time.Hour).Unix())}, false)
	if n := Cleanup(cfg, time.Now()); n != 1 {
		t.Fatalf("removed %d", n)
	}
	if store.ReadMap(filepath.Join(cfg.TasksDir, RemoteName("new", "claude-p-1.json"))) == nil ||
		store.ReadMap(filepath.Join(cfg.TasksDir, RemoteName("old", "claude-p-1.json"))) != nil {
		t.Fatal("wrong files removed")
	}
	if n := Cleanup(cfg, time.Now().Add(time.Hour)); n != 1 {
		t.Fatalf("stale new: removed %d", n)
	}
}

func TestTokenAndURLs(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sub", "token")
	tok, err := EnsureToken(path)
	if err != nil || len(tok) != 43 {
		t.Fatal(tok, err)
	}
	if again, _ := EnsureToken(path); again != tok {
		t.Fatal("token changed")
	}
	if fi, _ := os.Stat(path); fi.Mode().Perm() != 0o600 {
		t.Fatalf("mode %v", fi.Mode())
	}
	if ReadToken(filepath.Join(t.TempDir(), "missing")) != "" {
		t.Fatal("missing token")
	}
	for in, want := range map[string]string{
		"http://10.0.0.1:8791":  "ws://10.0.0.1:8791/v2/link",
		"http://10.0.0.1:8791/": "ws://10.0.0.1:8791/v2/link",
		"https://hub.example":   "wss://hub.example/v2/link",
		"10.0.0.1:8791":         "ws://10.0.0.1:8791/v2/link",
	} {
		if got := LinkURL(in); got != want {
			t.Errorf("%s: %s", in, got)
		}
	}
	text, blocked := errorText(errors.New("dial tcp 10.0.0.1:8791: connect: no route to host"), "darwin")
	if !blocked || !strings.HasSuffix(text, LocalNetworkHint) {
		t.Fatal(text)
	}
	if _, blocked := errorText(errors.New("connect: no route to host"), "linux"); blocked {
		t.Fatal("blocked on linux")
	}
}

func TestStartHubListens(t *testing.T) {
	cfg := testConfig(t, "hub")
	cfg.ReceiveBind, cfg.ReceivePort = "127.0.0.1", 0
	if _, err := StartHub(context.Background(), cfg, HubOptions{}); err == nil {
		t.Fatal("port 0 accepted")
	}
	ln, err := netListen()
	if err != nil {
		t.Skip(err)
	}
	cfg.ReceivePort = ln
	ctx, cancel := context.WithCancel(context.Background())
	hub, err := StartHub(ctx, cfg, HubOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if code, _ := call(t, "GET", "http://"+hub.Addr()+"/v1/health", "", nil); code != 200 {
		t.Fatal(code)
	}
	cancel()
	eventually(t, "stopped", func() bool { return hub.ctx.Err() != nil })
}

func netListen() (int, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, err
	}
	defer ln.Close()
	return ln.Addr().(*net.TCPAddr).Port, nil
}
