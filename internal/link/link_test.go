package link

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func echoServer(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c, err := Upgrade(w, r)
		if err != nil {
			return
		}
		defer c.Abort()
		for {
			op, data, err := c.ReadMessage()
			if err != nil {
				return
			}
			if err := c.WriteMessage(op, data); err != nil {
				return
			}
		}
	}))
	t.Cleanup(srv.Close)
	return srv
}

func TestRoundTripOverHTTPTest(t *testing.T) {
	srv := echoServer(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	c, err := Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/x", http.Header{"Authorization": {"Bearer t"}})
	if err != nil {
		t.Fatal(err)
	}
	for _, msg := range []string{"hello", strings.Repeat("a", 200), strings.Repeat("b", 70000), ""} {
		if err := c.WriteText([]byte(msg)); err != nil {
			t.Fatal(err)
		}
		op, data, err := c.ReadMessage()
		if err != nil || op != OpText || string(data) != msg {
			t.Fatalf("echo %d bytes: op=%d len=%d err=%v", len(msg), op, len(data), err)
		}
	}
	pong := make(chan []byte, 1)
	c.OnPong(func(p []byte) { pong <- p })
	if err := c.Ping([]byte("p1")); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteText([]byte("after ping")); err != nil {
		t.Fatal(err)
	}
	if _, data, err := c.ReadMessage(); err != nil || string(data) != "after ping" {
		t.Fatal(err, string(data))
	}
	select {
	case p := <-pong:
		if string(p) != "p1" {
			t.Fatalf("pong %q", p)
		}
	default:
		t.Fatal("no pong")
	}
	// Close handshake: the server echoes the close, the reader sees it.
	done := make(chan error, 1)
	go func() { _, _, err := c.ReadMessage(); done <- err }()
	if err := c.Close(CloseNormal, "bye", 2*time.Second); err != nil {
		t.Fatal(err)
	}
	var ce *CloseError
	if err := <-done; !errors.As(err, &ce) || ce.Code != CloseNormal {
		t.Fatalf("close: %v", err)
	}
}

func TestDialReportsStatus(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	_, err := Dial(context.Background(), srv.URL+"/v2/link", nil)
	var he *HandshakeError
	if !errors.As(err, &he) || he.Status != 404 {
		t.Fatalf("want 404, got %v", err)
	}
}

func TestUpgradeRejectsPlainRequests(t *testing.T) {
	srv := echoServer(t)
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUpgradeRequired {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

// pipeConn gives a Conn on one end of a net.Pipe and the raw other end.
func pipeConn(client bool) (*Conn, net.Conn) {
	a, b := net.Pipe()
	return newConn(a, nil, client), b
}

func TestRFCMaskedExample(t *testing.T) {
	// RFC 6455 5.7: a masked "Hello" from a client.
	server, raw := pipeConn(false)
	go raw.Write([]byte{0x81, 0x85, 0x37, 0xfa, 0x21, 0x3d, 0x7f, 0x9f, 0x4d, 0x51, 0x58})
	op, data, err := server.ReadMessage()
	if err != nil || op != OpText || string(data) != "Hello" {
		t.Fatalf("op=%d data=%q err=%v", op, data, err)
	}
}

func TestClientMasksFrames(t *testing.T) {
	client, raw := pipeConn(true)
	go client.WriteText([]byte("Hello"))
	buf := make([]byte, 11)
	if _, err := ioReadFull(raw, buf); err != nil {
		t.Fatal(err)
	}
	if buf[0] != 0x81 || buf[1] != 0x85 {
		t.Fatalf("header % x", buf[:2])
	}
	var key [4]byte
	copy(key[:], buf[2:6])
	payload := append([]byte(nil), buf[6:]...)
	maskBytes(key, payload)
	if string(payload) != "Hello" {
		t.Fatalf("payload %q", payload)
	}
}

func TestServerWritesUnmasked(t *testing.T) {
	server, raw := pipeConn(false)
	go server.WriteText([]byte("Hi"))
	buf := make([]byte, 4)
	if _, err := ioReadFull(raw, buf); err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(buf, []byte{0x81, 0x02, 'H', 'i'}) {
		t.Fatalf("frame % x", buf)
	}
}

func TestFragmentedWithPingInBetween(t *testing.T) {
	// RFC 6455 5.7: unmasked fragments "Hel" + "lo" from a server, a ping between them.
	client, raw := pipeConn(true)
	go func() {
		raw.Write([]byte{0x01, 0x03, 0x48, 0x65, 0x6c})
		raw.Write([]byte{0x89, 0x02, 'p', 'g'})
		raw.Write([]byte{0x80, 0x02, 0x6c, 0x6f})
	}()
	pong := make(chan []byte, 1)
	go func() {
		// The client answers the ping with a masked pong.
		br := bufio.NewReader(raw)
		head := make([]byte, 2+4+2)
		if _, err := ioReadFull(br, head); err == nil {
			var key [4]byte
			copy(key[:], head[2:6])
			p := append([]byte(nil), head[6:]...)
			maskBytes(key, p)
			pong <- p
		}
	}()
	op, data, err := client.ReadMessage()
	if err != nil || op != OpText || string(data) != "Hello" {
		t.Fatalf("op=%d data=%q err=%v", op, data, err)
	}
	select {
	case p := <-pong:
		if string(p) != "pg" {
			t.Fatalf("pong %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no pong")
	}
}

func expectClose(t *testing.T, c *Conn, raw net.Conn, frame []byte, code int) {
	t.Helper()
	go func() {
		raw.Write(frame)
		// Drain the close frame the conn sends back.
		buf := make([]byte, 256)
		for {
			if _, err := raw.Read(buf); err != nil {
				return
			}
		}
	}()
	_, _, err := c.ReadMessage()
	var ce *CloseError
	if !errors.As(err, &ce) || ce.Code != code {
		t.Fatalf("want close %d, got %v", code, err)
	}
}

func TestProtocolViolations(t *testing.T) {
	c, raw := pipeConn(false)
	expectClose(t, c, raw, []byte{0x81, 0x02, 'h', 'i'}, CloseProtocolError) // unmasked from client
	c, raw = pipeConn(true)
	expectClose(t, c, raw, []byte{0x80, 0x01, 'x'}, CloseProtocolError) // continuation without start
	c, raw = pipeConn(true)
	expectClose(t, c, raw, []byte{0xC1, 0x01, 'x'}, CloseProtocolError) // RSV1
	c, raw = pipeConn(true)
	expectClose(t, c, raw, []byte{0x09, 0x00}, CloseProtocolError) // fragmented ping
	c, raw = pipeConn(true)
	expectClose(t, c, raw, []byte{0x81, 0x02, 0xff, 0xfe}, CloseInvalidData) // bad UTF-8
}

func TestMaxMessage(t *testing.T) {
	c, raw := pipeConn(true)
	c.SetMaxMessage(4)
	expectClose(t, c, raw, []byte{0x01, 0x03, 'a', 'b', 'c', 0x80, 0x02, 'd', 'e'}, CloseTooBig)
}

func TestPeerClose(t *testing.T) {
	c, raw := pipeConn(true)
	expectClose(t, c, raw, []byte{0x88, 0x02, 0x03, 0xe8}, CloseNormal)
	if err := c.WriteText([]byte("x")); !errors.Is(err, ErrClosed) {
		t.Fatalf("write after close: %v", err)
	}
}

func TestReadTimeout(t *testing.T) {
	c, raw := pipeConn(true)
	defer raw.Close()
	c.SetReadTimeout(50 * time.Millisecond)
	_, _, err := c.ReadMessage()
	var ne net.Error
	if !errors.As(err, &ne) || !ne.Timeout() {
		t.Fatalf("want timeout, got %v", err)
	}
}

func ioReadFull(r interface{ Read([]byte) (int, error) }, buf []byte) (int, error) {
	n := 0
	for n < len(buf) {
		m, err := r.Read(buf[n:])
		n += m
		if err != nil {
			return n, err
		}
	}
	return n, nil
}
