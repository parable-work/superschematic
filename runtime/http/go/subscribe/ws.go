package subscribe

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha1"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"

	wsOpContinuation = 0x0
	wsOpText         = 0x1
	wsOpBinary       = 0x2
	wsOpClose        = 0x8
	wsOpPing         = 0x9
	wsOpPong         = 0xA

	maxWSFrameBytes = 1024 * 1024 // 1 MiB cap on incoming control/text frames
)

// WSConn is a minimal RFC 6455 WebSocket connection implemented over Go stdlib
// net.Conn with zero external dependencies (#927).
type WSConn struct {
	conn     net.Conn
	br       *bufio.Reader
	bw       *bufio.Writer
	isServer bool

	writeMu sync.Mutex
	closed  atomic.Bool
	closing sync.Once
}

// UpgradeWebSocket performs an RFC 6455 server handshake over http.Hijacker.
func UpgradeWebSocket(w http.ResponseWriter, r *http.Request) (*WSConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return nil, errors.New("missing Upgrade: websocket header")
	}
	if !headerContainsToken(r.Header.Get("Connection"), "upgrade") {
		return nil, errors.New("missing Connection: Upgrade header")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, errors.New("missing Sec-WebSocket-Key header")
	}
	// A ResponseController reaches the connection through every middleware
	// writer that unwraps to the server's (Unwrap), as a route's request
	// log's does.
	conn, rw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return nil, fmt.Errorf("hijack websocket connection: %w", err)
	}
	accept := computeWSAccept(key)
	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &WSConn{
		conn:     conn,
		br:       rw.Reader,
		bw:       rw.Writer,
		isServer: true,
	}, nil
}

// DialWebSocket opens an RFC 6455 client WebSocket connection to rawURL
// (supporting ws://, wss://, http://, https://) with optional request headers.
func DialWebSocket(ctx context.Context, rawURL string, headers http.Header) (*WSConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, fmt.Errorf("parse websocket url: %w", err)
	}
	useTLS := false
	switch strings.ToLower(u.Scheme) {
	case "wss", "https":
		useTLS = true
	case "ws", "http":
		useTLS = false
	default:
		return nil, fmt.Errorf("unsupported websocket scheme %q", u.Scheme)
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if useTLS {
			host += ":443"
		} else {
			host += ":80"
		}
	}

	var dialer net.Dialer
	conn, err := dialer.DialContext(ctx, "tcp", host)
	if err != nil {
		return nil, err
	}
	if useTLS {
		tlsConn := tls.Client(conn, &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12})
		if err := tlsConn.HandshakeContext(ctx); err != nil {
			_ = conn.Close()
			return nil, err
		}
		conn = tlsConn
	}

	var keyBytes [16]byte
	if _, err := rand.Read(keyBytes[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	secKey := base64.StdEncoding.EncodeToString(keyBytes[:])

	path := u.RequestURI()
	if path == "" {
		path = "/"
	}
	var reqBuf strings.Builder
	fmt.Fprintf(&reqBuf, "GET %s HTTP/1.1\r\n", path)
	fmt.Fprintf(&reqBuf, "Host: %s\r\n", u.Host)
	reqBuf.WriteString("Upgrade: websocket\r\n")
	reqBuf.WriteString("Connection: Upgrade\r\n")
	fmt.Fprintf(&reqBuf, "Sec-WebSocket-Key: %s\r\n", secKey)
	reqBuf.WriteString("Sec-WebSocket-Version: 13\r\n")
	for k, vals := range headers {
		lk := strings.ToLower(k)
		if lk == "upgrade" || lk == "connection" || lk == "sec-websocket-key" || lk == "sec-websocket-version" || lk == "host" {
			continue
		}
		for _, v := range vals {
			fmt.Fprintf(&reqBuf, "%s: %s\r\n", k, v)
		}
	}
	reqBuf.WriteString("\r\n")

	if deadline, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
		defer func() { _ = conn.SetDeadline(time.Time{}) }()
	}

	bw := bufio.NewWriter(conn)
	br := bufio.NewReader(conn)
	if _, err := bw.WriteString(reqBuf.String()); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := bw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}

	httpResp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, fmt.Errorf("read websocket handshake: %w", err)
	}
	if httpResp.StatusCode != http.StatusSwitchingProtocols {
		body, _ := io.ReadAll(io.LimitReader(httpResp.Body, 8192))
		_ = httpResp.Body.Close()
		_ = conn.Close()
		return nil, &WSHandshakeError{
			StatusCode: httpResp.StatusCode,
			Headers:    httpResp.Header,
			Body:       body,
		}
	}
	expectedAccept := computeWSAccept(secKey)
	if strings.TrimSpace(httpResp.Header.Get("Sec-WebSocket-Accept")) != expectedAccept {
		_ = conn.Close()
		return nil, errors.New("invalid Sec-WebSocket-Accept header")
	}

	return &WSConn{
		conn:     conn,
		br:       br,
		bw:       bw,
		isServer: false,
	}, nil
}

// WSHandshakeError reports a non-101 HTTP response during DialWebSocket.
type WSHandshakeError struct {
	StatusCode int
	Headers    http.Header
	Body       []byte
}

func (e *WSHandshakeError) Error() string {
	return fmt.Sprintf("websocket handshake failed with HTTP %d", e.StatusCode)
}

// ReadText reads the next complete UTF-8 text message, automatically replying
// to Ping control frames and returning io.EOF on Close frames.
func (c *WSConn) ReadText() (string, error) {
	var msg []byte
	for {
		fin, opcode, payload, err := c.readFrame()
		if err != nil {
			return "", err
		}
		switch opcode {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, payload)
		case wsOpPong:
			continue
		case wsOpClose:
			_ = c.WriteClose(1000, "")
			return "", io.EOF
		case wsOpText, wsOpBinary, wsOpContinuation:
			msg = append(msg, payload...)
			if len(msg) > maxWSFrameBytes {
				return "", errors.New("websocket message exceeds size limit")
			}
			if fin {
				return string(msg), nil
			}
		}
	}
}

// WriteText writes one UTF-8 text message frame.
func (c *WSConn) WriteText(text string) error {
	return c.writeFrame(wsOpText, []byte(text))
}

// beginClose bounds the entire final flush, including a write already
// stalled in the kernel. It must not wait for writeMu or reset the
// deadline for each subscription's terminal frame.
func (c *WSConn) beginClose() {
	c.closing.Do(func() {
		if err := c.conn.SetWriteDeadline(time.Now().Add(slowConsumerWriteGrace)); err != nil {
			_ = c.Close()
		}
	})
}

// WriteClose sends an RFC 6455 Close control frame and closes the underlying conn.
func (c *WSConn) WriteClose(code uint16, reason string) error {
	c.beginClose()
	payload := make([]byte, 2+len(reason))
	binary.BigEndian.PutUint16(payload[:2], code)
	copy(payload[2:], reason)
	_ = c.writeFrame(wsOpClose, payload)
	return c.Close()
}

// Close closes the underlying TCP connection idempotently.
func (c *WSConn) Close() error {
	// net.Conn.Close interrupts writes blocked while holding writeMu.
	if c.closed.Swap(true) {
		return nil
	}
	return c.conn.Close()
}

// SetReadDeadline forwards to the underlying net.Conn.
func (c *WSConn) SetReadDeadline(t time.Time) error {
	return c.conn.SetReadDeadline(t)
}

func (c *WSConn) readFrame() (fin bool, opcode byte, payload []byte, err error) {
	var hdr [2]byte
	if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
		return false, 0, nil, err
	}
	fin = (hdr[0] & 0x80) != 0
	opcode = hdr[0] & 0x0F
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7F)
	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(c.br, ext[:]); err != nil {
			return false, 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}
	if length > maxWSFrameBytes {
		return false, 0, nil, errors.New("websocket frame exceeds size limit")
	}
	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(c.br, maskKey[:]); err != nil {
			return false, 0, nil, err
		}
	}
	payload = make([]byte, int(length))
	if length > 0 {
		if _, err := io.ReadFull(c.br, payload); err != nil {
			return false, 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= maskKey[i%4]
			}
		}
	}
	return fin, opcode, payload, nil
}

func (c *WSConn) writeFrame(opcode byte, payload []byte) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	if c.closed.Load() {
		return net.ErrClosed
	}
	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0F)
	n := 2
	maskBit := byte(0)
	if !c.isServer {
		maskBit = 0x80
	}
	switch {
	case len(payload) < 126:
		hdr[1] = maskBit | byte(len(payload))
	case len(payload) <= 65535:
		hdr[1] = maskBit | 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		n = 4
	default:
		hdr[1] = maskBit | 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(len(payload)))
		n = 10
	}

	if !c.isServer {
		var maskKey [4]byte
		if _, err := rand.Read(maskKey[:]); err != nil {
			return err
		}
		copy(hdr[n:n+4], maskKey[:])
		n += 4
		if _, err := c.bw.Write(hdr[:n]); err != nil {
			return err
		}
		masked := make([]byte, len(payload))
		for i := range payload {
			masked[i] = payload[i] ^ maskKey[i%4]
		}
		if _, err := c.bw.Write(masked); err != nil {
			return err
		}
	} else {
		if _, err := c.bw.Write(hdr[:n]); err != nil {
			return err
		}
		if len(payload) > 0 {
			if _, err := c.bw.Write(payload); err != nil {
				return err
			}
		}
	}
	return c.bw.Flush()
}

func computeWSAccept(key string) string {
	sum := sha1.Sum([]byte(key + wsGUID))
	return base64.StdEncoding.EncodeToString(sum[:])
}

func headerContainsToken(header, token string) bool {
	for _, part := range strings.Split(header, ",") {
		if strings.EqualFold(strings.TrimSpace(part), token) {
			return true
		}
	}
	return false
}
