// Package link is a minimal RFC 6455 WebSocket implementation on the standard library:
// a server upgrade for net/http, a client dialer, text and binary messages, fragmented
// messages on read, client masking, ping/pong, the close handshake, a maximum message
// size and per-frame read timeouts.
//
// It covers what devmonitor's host-to-host link needs and nothing more: no extensions
// (no compression), no subprotocol negotiation, and writes always send whole messages
// in a single frame.
package link

import (
	"bufio"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
	"unicode/utf8"
)

// Opcodes of RFC 6455 section 5.2.
const (
	OpContinuation = 0x0
	OpText         = 0x1
	OpBinary       = 0x2
	OpClose        = 0x8
	OpPing         = 0x9
	OpPong         = 0xA
)

// Close codes of RFC 6455 section 7.4.1 used by this package.
const (
	CloseNormal        = 1000
	CloseGoingAway     = 1001
	CloseProtocolError = 1002
	CloseNoStatus      = 1005
	CloseInvalidData   = 1007
	ClosePolicy        = 1008
	CloseTooBig        = 1009
)

// DefaultMaxMessage is the default limit of a received message (4 MiB).
const DefaultMaxMessage = 4 * 1024 * 1024

const acceptGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

// ErrClosed is returned by writes after the connection was closed.
var ErrClosed = errors.New("link: connection closed")

// CloseError is returned by ReadMessage when the peer sent a close frame, or when this
// side closed the connection because of a protocol violation.
type CloseError struct {
	Code   int
	Reason string
}

func (e *CloseError) Error() string {
	if e.Reason == "" {
		return fmt.Sprintf("link: closed (%d)", e.Code)
	}
	return fmt.Sprintf("link: closed (%d %s)", e.Code, e.Reason)
}

// Conn is one WebSocket connection. ReadMessage must be called from one goroutine at a
// time; the write methods are safe for concurrent use.
type Conn struct {
	nc     net.Conn
	br     *bufio.Reader
	client bool // client side: masks frames, expects unmasked ones

	maxMessage  int64
	readTimeout time.Duration

	wmu       sync.Mutex
	closeSent bool

	peerClosed chan struct{} // closed when the peer's close frame was read
	peerOnce   sync.Once
	closeOnce  sync.Once
	pongMu     sync.Mutex
	onPong     func([]byte)
}

func newConn(nc net.Conn, br *bufio.Reader, client bool) *Conn {
	if br == nil {
		br = bufio.NewReaderSize(nc, 4096)
	}
	return &Conn{nc: nc, br: br, client: client, maxMessage: DefaultMaxMessage, peerClosed: make(chan struct{})}
}

// SetMaxMessage sets the largest message ReadMessage accepts; larger ones close the
// connection with 1009. n <= 0 restores DefaultMaxMessage.
func (c *Conn) SetMaxMessage(n int64) {
	if n <= 0 {
		n = DefaultMaxMessage
	}
	c.maxMessage = n
}

// SetReadTimeout makes every frame read (control frames included) fail when no frame
// starts within d. Zero turns it off.
func (c *Conn) SetReadTimeout(d time.Duration) { c.readTimeout = d }

// SetReadDeadline sets an absolute read deadline on the underlying connection.
func (c *Conn) SetReadDeadline(t time.Time) error { return c.nc.SetReadDeadline(t) }

// OnPong sets a function called (in the reading goroutine) with each pong's payload.
func (c *Conn) OnPong(fn func([]byte)) {
	c.pongMu.Lock()
	c.onPong = fn
	c.pongMu.Unlock()
}

// RemoteAddr is the peer's network address.
func (c *Conn) RemoteAddr() net.Addr { return c.nc.RemoteAddr() }

// ReadMessage returns the next text or binary message, reassembled from fragments.
// Pings are answered with pongs, pongs go to OnPong. A close frame from the peer is
// answered and returned as *CloseError.
func (c *Conn) ReadMessage() (int, []byte, error) {
	var (
		op   int
		buf  []byte
		frag bool
	)
	for {
		if c.readTimeout > 0 {
			_ = c.nc.SetReadDeadline(time.Now().Add(c.readTimeout))
		}
		fin, fop, payload, err := c.readFrame(int64(len(buf)))
		if err != nil {
			return 0, nil, err
		}
		switch fop {
		case OpPing:
			if err := c.writeFrame(OpPong, payload); err != nil && !errors.Is(err, ErrClosed) {
				return 0, nil, err
			}
			continue
		case OpPong:
			c.pongMu.Lock()
			fn := c.onPong
			c.pongMu.Unlock()
			if fn != nil {
				fn(payload)
			}
			continue
		case OpClose:
			return 0, nil, c.handleClose(payload)
		case OpContinuation:
			if !frag {
				return 0, nil, c.fail(CloseProtocolError, "unexpected continuation frame")
			}
		case OpText, OpBinary:
			if frag {
				return 0, nil, c.fail(CloseProtocolError, "new message inside a fragmented one")
			}
			op = fop
		default:
			return 0, nil, c.fail(CloseProtocolError, "unknown opcode")
		}
		buf = append(buf, payload...)
		if !fin {
			frag = true
			continue
		}
		if op == OpText && !utf8.Valid(buf) {
			return 0, nil, c.fail(CloseInvalidData, "text is not UTF-8")
		}
		return op, buf, nil
	}
}

// readFrame reads one frame; have is the size of the message assembled so far.
func (c *Conn) readFrame(have int64) (bool, int, []byte, error) {
	var head [2]byte
	if _, err := io.ReadFull(c.br, head[:]); err != nil {
		return false, 0, nil, err
	}
	fin := head[0]&0x80 != 0
	if head[0]&0x70 != 0 {
		return false, 0, nil, c.fail(CloseProtocolError, "reserved bits set")
	}
	op := int(head[0] & 0x0F)
	masked := head[1]&0x80 != 0
	length := int64(head[1] & 0x7F)
	control := op >= 0x8
	if control && (!fin || length > 125) {
		return false, 0, nil, c.fail(CloseProtocolError, "invalid control frame")
	}
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = int64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		u := binary.BigEndian.Uint64(ext[:])
		if u>>63 != 0 {
			return false, 0, nil, c.fail(CloseProtocolError, "invalid length")
		}
		length = int64(u)
	}
	if masked == c.client {
		if c.client {
			return false, 0, nil, c.fail(CloseProtocolError, "masked frame from server")
		}
		return false, 0, nil, c.fail(CloseProtocolError, "unmasked frame from client")
	}
	if !control && have+length > c.maxMessage {
		return false, 0, nil, c.fail(CloseTooBig, "message too big")
	}
	var key [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, key[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload := make([]byte, length)
	if _, err := io.ReadFull(c.br, payload); err != nil {
		return false, 0, nil, err
	}
	if masked {
		maskBytes(key, payload)
	}
	return fin, op, payload, nil
}

func maskBytes(key [4]byte, b []byte) {
	for i := range b {
		b[i] ^= key[i&3]
	}
}

func (c *Conn) handleClose(payload []byte) error {
	code, reason := CloseNoStatus, ""
	if len(payload) == 1 {
		code = CloseProtocolError
	} else if len(payload) >= 2 {
		code = int(binary.BigEndian.Uint16(payload[:2]))
		reason = string(payload[2:])
	}
	c.peerOnce.Do(func() { close(c.peerClosed) })
	echo := code
	if echo == CloseNoStatus {
		echo = CloseNormal
	}
	_ = c.writeClose(echo, "")
	_ = c.nc.Close()
	return &CloseError{Code: code, Reason: reason}
}

// fail sends a close frame for a protocol violation, closes and returns the error.
func (c *Conn) fail(code int, reason string) error {
	_ = c.writeClose(code, reason)
	_ = c.nc.Close()
	return &CloseError{Code: code, Reason: reason}
}

// WriteText sends one text message.
func (c *Conn) WriteText(data []byte) error { return c.WriteMessage(OpText, data) }

// WriteMessage sends one text or binary message in a single frame.
func (c *Conn) WriteMessage(op int, data []byte) error {
	if op != OpText && op != OpBinary {
		return errors.New("link: WriteMessage takes text or binary")
	}
	return c.writeFrame(op, data)
}

// Ping sends a ping with up to 125 bytes of payload.
func (c *Conn) Ping(data []byte) error {
	if len(data) > 125 {
		return errors.New("link: ping payload too long")
	}
	return c.writeFrame(OpPing, data)
}

func (c *Conn) writeClose(code int, reason string) error {
	if len(reason) > 123 {
		reason = reason[:123]
	}
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload, uint16(code))
	copy(payload[2:], reason)
	return c.writeFrame(OpClose, payload)
}

// writeDeadline bounds every write so a stuck peer cannot block a writer forever.
const writeDeadline = 10 * time.Second

func (c *Conn) writeFrame(op int, data []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	if c.closeSent {
		return ErrClosed
	}
	frame := encodeFrame(op, data, c.client)
	_ = c.nc.SetWriteDeadline(time.Now().Add(writeDeadline))
	_, err := c.nc.Write(frame)
	if op == OpClose {
		c.closeSent = true
	}
	return err
}

// encodeFrame builds one final frame; masked frames get a fresh random key.
func encodeFrame(op int, data []byte, mask bool) []byte {
	n := len(data)
	frame := make([]byte, 0, n+14)
	frame = append(frame, 0x80|byte(op))
	var mbit byte
	if mask {
		mbit = 0x80
	}
	switch {
	case n <= 125:
		frame = append(frame, mbit|byte(n))
	case n <= 0xFFFF:
		frame = append(frame, mbit|126, byte(n>>8), byte(n))
	default:
		frame = append(frame, mbit|127)
		frame = binary.BigEndian.AppendUint64(frame, uint64(n))
	}
	if !mask {
		return append(frame, data...)
	}
	var key [4]byte
	_, _ = rand.Read(key[:])
	frame = append(frame, key[:]...)
	start := len(frame)
	frame = append(frame, data...)
	maskBytes(key, frame[start:])
	return frame
}

// Close runs the close handshake: it sends a close frame with code and reason, waits up
// to timeout for the peer's close frame (read by a goroutine in ReadMessage) and closes
// the connection. Without a reading goroutine it waits the full timeout.
func (c *Conn) Close(code int, reason string, timeout time.Duration) error {
	var err error
	c.closeOnce.Do(func() {
		if werr := c.writeClose(code, reason); werr == nil {
			select {
			case <-c.peerClosed:
			case <-time.After(timeout):
			}
		}
		if cerr := c.nc.Close(); cerr != nil && !errors.Is(cerr, net.ErrClosed) {
			err = cerr
		}
	})
	return err
}

// Abort closes the underlying connection without a close handshake.
func (c *Conn) Abort() error { return c.nc.Close() }

// acceptKey is the Sec-WebSocket-Accept value for a Sec-WebSocket-Key.
func acceptKey(key string) string {
	h := sha1.New()
	h.Write([]byte(key + acceptGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}
