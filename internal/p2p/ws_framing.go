package p2p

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
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	wsGUID        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpCont      = 0x0
	wsOpText      = 0x1
	wsOpBinary    = 0x2
	wsOpClose     = 0x8
	wsOpPing      = 0x9
	wsOpPong      = 0xA
	wsMaxPayload  = 2 << 20 // 2 MiB
	wsDialTimeout = 10 * time.Second
)

var (
	ErrWSProtocol  = errors.New("p2p: websocket framing error")
	wsSetupTimeout = wsDialTimeout
)

type wsConn struct {
	conn         net.Conn
	br           *bufio.Reader
	rmu          sync.Mutex
	wmu          sync.Mutex
	client       bool
	lastActivity atomic.Int64
	readTimeout  atomic.Int64
}

func newWSConn(conn net.Conn, br *bufio.Reader, client bool) *wsConn {
	c := &wsConn{conn: conn, br: br, client: client}
	c.touch()
	return c
}

func (c *wsConn) touch() {
	c.lastActivity.Store(time.Now().UnixNano())
}

func (c *wsConn) LastActivity() time.Time {
	ns := c.lastActivity.Load()
	if ns == 0 {
		return time.Time{}
	}
	return time.Unix(0, ns)
}

func (c *wsConn) SetReadTimeout(d time.Duration) {
	if d < 0 {
		d = 0
	}
	c.readTimeout.Store(int64(d))
}

func computeWSAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(strings.TrimSpace(key)))
	h.Write([]byte(wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func dialTCPPinned(ctx context.Context, dialer *net.Dialer, hostPort, port string, pinnedIPs []net.IP) (net.Conn, error) {
	if len(pinnedIPs) == 0 {
		return dialer.DialContext(ctx, "tcp", hostPort)
	}
	var lastErr error
	for _, ip := range pinnedIPs {
		conn, err := dialer.DialContext(ctx, "tcp", net.JoinHostPort(ip.String(), port))
		if err == nil {
			return conn, nil
		}
		lastErr = err
	}
	if lastErr == nil {
		lastErr = ErrBearerFailed
	}
	return nil, lastErr
}

// dialWS opens a standard RFC 6455 WebSocket over TLS 1.3 (or loopback HTTP for tests)
// with neutral browser-like headers and ZERO custom protocol headers (IF-3).
func dialWS(rawURL string, tlsCfg *tls.Config) (*wsConn, error) {
	return dialWSContext(context.Background(), rawURL, tlsCfg, nil)
}

// dialWSContext opens a standard RFC 6455 WebSocket honoring ctx cancellation.
// When pinnedIPs is non-empty, DialContext connects strictly to those pre-validated
// IP addresses (preventing DNS-rebinding TOCTOU) while preserving the original
// hostname for TLS ServerName verification and the HTTP Host header.
func dialWSContext(ctx context.Context, rawURL string, tlsCfg *tls.Config, pinnedIPs []net.IP) (*wsConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	// Always bound TCP connect, TLS handshake, and HTTP WebSocket upgrade (#14).
	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, wsSetupTimeout)
		defer cancel()
	}
	setupDL, _ := ctx.Deadline()

	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	hostname := u.Hostname()
	port := u.Port()
	if port == "" {
		if u.Scheme == "wss" || u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	hostPort := net.JoinHostPort(hostname, port)

	var conn net.Conn
	dialer := &net.Dialer{Timeout: wsDialTimeout}
	switch u.Scheme {
	case "wss", "https":
		cfg := &tls.Config{MinVersion: tls.VersionTLS13}
		if tlsCfg != nil {
			cfg = tlsCfg.Clone()
			if cfg.MinVersion < tls.VersionTLS13 {
				cfg.MinVersion = tls.VersionTLS13
			}
		}
		if cfg.ServerName == "" {
			cfg.ServerName = hostname
		}
		rawConn, dialErr := dialTCPPinned(ctx, dialer, hostPort, port, pinnedIPs)
		if dialErr != nil {
			return nil, dialErr
		}
		_ = rawConn.SetDeadline(setupDL)
		tlsConn := tls.Client(rawConn, cfg)
		if hsErr := tlsConn.HandshakeContext(ctx); hsErr != nil {
			_ = rawConn.Close()
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, ctxErr
			}
			if errors.Is(hsErr, os.ErrDeadlineExceeded) {
				return nil, context.DeadlineExceeded
			}
			return nil, hsErr
		}
		conn = tlsConn
	case "ws", "http":
		if len(pinnedIPs) > 0 {
			for _, ip := range pinnedIPs {
				if !ip.IsLoopback() {
					return nil, errors.New("p2p: plaintext ws permitted on loopback only")
				}
			}
		} else if hostname != "127.0.0.1" && hostname != "localhost" && hostname != "::1" {
			return nil, errors.New("p2p: plaintext ws permitted on loopback only")
		}
		conn, err = dialTCPPinned(ctx, dialer, hostPort, port, pinnedIPs)
		if err != nil {
			return nil, err
		}
	default:
		return nil, fmt.Errorf("p2p: unsupported relay scheme %q", u.Scheme)
	}

	stopUpgrade := context.AfterFunc(ctx, func() {
		_ = conn.SetDeadline(time.Now())
		_ = conn.Close()
	})
	defer stopUpgrade()
	hasUpgradeDL := true
	_ = conn.SetDeadline(setupDL)
	defer func() { _ = conn.SetDeadline(time.Time{}) }()

	var keyRaw [16]byte
	if _, err := rand.Read(keyRaw[:]); err != nil {
		_ = conn.Close()
		return nil, err
	}
	wsKey := base64.StdEncoding.EncodeToString(keyRaw[:])
	path := u.RequestURI()
	if path == "" {
		path = "/v1/events"
	}

	req := fmt.Sprintf(
		"GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\nUser-Agent: Mozilla/5.0\r\n\r\n",
		path, u.Host, wsKey,
	)
	if _, err := io.WriteString(conn, req); err != nil {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if hasUpgradeDL && errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if hasUpgradeDL && errors.Is(err, os.ErrDeadlineExceeded) {
			return nil, context.DeadlineExceeded
		}
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != computeWSAccept(wsKey) {
		_ = conn.Close()
		return nil, ErrWSProtocol
	}
	if !stopUpgrade() {
		_ = conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, ErrClosed
	}
	return newWSConn(conn, br, true), nil
}

// upgradeWS upgrades an inbound HTTP/1.1 request to RFC 6455 WebSocket.
// Non-WebSocket probes receive an indistinguishable 404 Not Found with zero custom headers.
func upgradeWS(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if r.Method != http.MethodGet ||
		!strings.EqualFold(r.Header.Get("Upgrade"), "websocket") ||
		!strings.Contains(strings.ToLower(r.Header.Get("Connection")), "upgrade") ||
		r.Header.Get("Sec-WebSocket-Version") != "13" ||
		strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key")) == "" {
		http.NotFound(w, r)
		return nil, ErrWSProtocol
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.NotFound(w, r)
		return nil, ErrWSProtocol
	}
	accept := computeWSAccept(r.Header.Get("Sec-WebSocket-Key"))
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	resp := fmt.Sprintf(
		"HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		accept,
	)
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return newWSConn(conn, rw.Reader, false), nil
}

func (c *wsConn) WriteBinary(payload []byte) error {
	return c.writeFrameContext(context.Background(), wsOpBinary, payload)
}

func (c *wsConn) WriteBinaryContext(ctx context.Context, payload []byte) error {
	return c.writeFrameContext(ctx, wsOpBinary, payload)
}

func (c *wsConn) WriteText(payload []byte) error {
	return c.writeFrameContext(context.Background(), wsOpText, payload)
}

func (c *wsConn) WriteTextContext(ctx context.Context, payload []byte) error {
	return c.writeFrameContext(ctx, wsOpText, payload)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	return c.writeFrameContext(context.Background(), opcode, payload)
}

func (c *wsConn) writeFrameContext(ctx context.Context, opcode byte, payload []byte) error {
	if len(payload) > wsMaxPayload {
		return ErrOversizedFrame
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}

	var cancelled atomic.Bool
	stop := context.AfterFunc(ctx, func() {
		cancelled.Store(true)
		_ = c.conn.SetWriteDeadline(time.Now())
		_ = c.conn.Close()
	})
	defer stop()

	c.wmu.Lock()
	defer c.wmu.Unlock()

	if err := ctx.Err(); err != nil {
		_ = c.conn.Close()
		return err
	}
	hasDeadline := false
	if dl, ok := ctx.Deadline(); ok {
		hasDeadline = true
		_ = c.conn.SetWriteDeadline(dl)
	}

	var hdr [14]byte
	hdr[0] = 0x80 | (opcode & 0x0f)
	n := 2
	maskBit := byte(0)
	if c.client {
		maskBit = 0x80
	}
	switch {
	case len(payload) <= 125:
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

	var mask [4]byte
	if c.client {
		if _, err := rand.Read(mask[:]); err != nil {
			if hasDeadline && !cancelled.Load() {
				_ = c.conn.SetWriteDeadline(time.Time{})
			}
			return err
		}
		copy(hdr[n:n+4], mask[:])
		n += 4
	}

	writeErr := func() error {
		if _, err := c.conn.Write(hdr[:n]); err != nil {
			return err
		}
		if len(payload) == 0 {
			return nil
		}
		if !c.client {
			_, err := c.conn.Write(payload)
			return err
		}
		masked := make([]byte, len(payload))
		for i := range payload {
			masked[i] = payload[i] ^ mask[i&3]
		}
		_, err := c.conn.Write(masked)
		return err
	}()

	stopped := stop()
	if writeErr != nil {
		// Close connection on any write failure or cancellation so a partial
		// WebSocket frame can never corrupt a reused stream (#15).
		_ = c.conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		if hasDeadline && errors.Is(writeErr, os.ErrDeadlineExceeded) {
			return context.DeadlineExceeded
		}
		return writeErr
	}
	if !stopped || cancelled.Load() {
		_ = c.conn.Close()
		if ctxErr := ctx.Err(); ctxErr != nil {
			return ctxErr
		}
		return ErrClosed
	}
	if hasDeadline {
		_ = c.conn.SetWriteDeadline(time.Time{})
	}
	return nil
}

func (c *wsConn) ReadBinary() ([]byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()

	for {
		if rd := time.Duration(c.readTimeout.Load()); rd > 0 {
			_ = c.conn.SetReadDeadline(time.Now().Add(rd))
		}
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		plen := uint64(hdr[1] & 0x7f)

		if !fin {
			return nil, ErrWSProtocol
		}
		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		if plen > wsMaxPayload {
			return nil, ErrOversizedFrame
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}
		data := make([]byte, plen)
		if _, err := io.ReadFull(c.br, data); err != nil {
			return nil, err
		}
		if masked {
			for i := range data {
				data[i] ^= mask[i&3]
			}
		}
		c.touch()
		switch op {
		case wsOpBinary:
			return data, nil
		case wsOpPing:
			pongCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = c.writeFrameContext(pongCtx, wsOpPong, data)
			cancel()
		case wsOpPong:
			continue
		case wsOpClose:
			return nil, io.EOF
		default:
			return nil, ErrWSProtocol
		}
	}
}

// ReadText reads one complete RFC 6455 text message (handling continuation
// frames and control ping/pong frames) for text-based protocols such as Nostr.
func (c *wsConn) ReadText() ([]byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()

	var msg []byte
	inFrag := false
	for {
		var hdr [2]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, err
		}
		fin := hdr[0]&0x80 != 0
		op := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		plen := uint64(hdr[1] & 0x7f)

		switch plen {
		case 126:
			var ext [2]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = uint64(binary.BigEndian.Uint16(ext[:]))
		case 127:
			var ext [8]byte
			if _, err := io.ReadFull(c.br, ext[:]); err != nil {
				return nil, err
			}
			plen = binary.BigEndian.Uint64(ext[:])
		}
		if plen > wsMaxPayload || uint64(len(msg))+plen > wsMaxPayload {
			return nil, ErrOversizedFrame
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.br, mask[:]); err != nil {
				return nil, err
			}
		}
		data := make([]byte, plen)
		if _, err := io.ReadFull(c.br, data); err != nil {
			return nil, err
		}
		if masked {
			for i := range data {
				data[i] ^= mask[i&3]
			}
		}
		switch op {
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, data)
		case wsOpPong:
			continue
		case wsOpClose:
			return nil, io.EOF
		case wsOpText:
			if inFrag {
				return nil, ErrWSProtocol
			}
			if fin {
				return data, nil
			}
			msg = append(msg[:0], data...)
			inFrag = true
		case wsOpCont:
			if !inFrag {
				return nil, ErrWSProtocol
			}
			msg = append(msg, data...)
			if fin {
				return msg, nil
			}
		default:
			return nil, ErrWSProtocol
		}
	}
}

func (c *wsConn) Close() error {
	return c.conn.Close()
}
