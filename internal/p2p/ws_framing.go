package p2p

import (
	"bufio"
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
	"time"
)

const (
	wsGUID        = "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"
	wsOpBinary    = 0x2
	wsOpClose     = 0x8
	wsOpPing      = 0x9
	wsOpPong      = 0xA
	wsMaxPayload  = 2 << 20 // 2 MiB
	wsDialTimeout = 10 * time.Second
)

var (
	ErrWSProtocol = errors.New("p2p: websocket framing error")
)

type wsConn struct {
	conn   net.Conn
	br     *bufio.Reader
	rmu    sync.Mutex
	wmu    sync.Mutex
	client bool
}

func computeWSAccept(key string) string {
	h := sha1.New()
	h.Write([]byte(strings.TrimSpace(key)))
	h.Write([]byte(wsGUID))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

// dialWS opens a standard RFC 6455 WebSocket over TLS 1.3 (or loopback HTTP for tests)
// with neutral browser-like headers and ZERO custom protocol headers (IF-3).
func dialWS(rawURL string, tlsCfg *tls.Config) (*wsConn, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	host := u.Host
	if !strings.Contains(host, ":") {
		if u.Scheme == "wss" || u.Scheme == "https" {
			host += ":443"
		} else {
			host += ":80"
		}
	}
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
			cfg.ServerName = u.Hostname()
		}
		conn, err = tls.DialWithDialer(dialer, "tcp", host, cfg)
	case "ws", "http":
		h := u.Hostname()
		if h != "127.0.0.1" && h != "localhost" && h != "::1" {
			return nil, errors.New("p2p: plaintext ws permitted on loopback only")
		}
		conn, err = dialer.Dial("tcp", host)
	default:
		return nil, fmt.Errorf("p2p: unsupported relay scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}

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
		return nil, err
	}

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, &http.Request{Method: http.MethodGet})
	if err != nil {
		_ = conn.Close()
		return nil, err
	}
	if resp.StatusCode != http.StatusSwitchingProtocols ||
		!strings.EqualFold(resp.Header.Get("Upgrade"), "websocket") ||
		resp.Header.Get("Sec-WebSocket-Accept") != computeWSAccept(wsKey) {
		_ = conn.Close()
		return nil, ErrWSProtocol
	}
	return &wsConn{conn: conn, br: br, client: true}, nil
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
	return &wsConn{conn: conn, br: rw.Reader, client: false}, nil
}

func (c *wsConn) WriteBinary(payload []byte) error {
	return c.writeFrame(wsOpBinary, payload)
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	if len(payload) > wsMaxPayload {
		return ErrOversizedFrame
	}
	c.wmu.Lock()
	defer c.wmu.Unlock()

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
			return err
		}
		copy(hdr[n:n+4], mask[:])
		n += 4
	}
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
}

func (c *wsConn) ReadBinary() ([]byte, error) {
	c.rmu.Lock()
	defer c.rmu.Unlock()

	for {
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
		switch op {
		case wsOpBinary:
			return data, nil
		case wsOpPing:
			_ = c.writeFrame(wsOpPong, data)
		case wsOpPong:
			continue
		case wsOpClose:
			return nil, io.EOF
		default:
			return nil, ErrWSProtocol
		}
	}
}

func (c *wsConn) Close() error {
	return c.conn.Close()
}
