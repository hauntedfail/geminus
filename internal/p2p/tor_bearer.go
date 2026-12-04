package p2p

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var timeZero time.Time

const (
	socks5Version    = 0x05
	socks5NoAuth     = 0x00
	socks5CmdConnect = 0x01
	socks5AtypDomain = 0x03
)

var (
	ErrSOCKS5Handshake = errors.New("p2p: socks5 proxy handshake failed")
	ErrSOCKS5Target    = errors.New("p2p: invalid socks5 target host:port")
)

// SOCKS5FrameConn implements Tier 2 High-Anonymity transport over a Tor v3
// Onion Service (or Nym SOCKS5) proxy using strict remote hostname resolution
// (ATYP=0x03) so ZERO local DNS queries ever occur (IF-9).
type SOCKS5FrameConn struct {
	conn   net.Conn
	kind   string
	rmu    sync.Mutex
	wmu    sync.Mutex
	closed atomic.Bool
}

// ValidateOnionTarget enforces that target is a Tor v3 "<56-base32>.onion:<port>"
// endpoint so Tier 2 SOCKS5 sessions never route clearnet hosts through a Tor exit (#22).
func ValidateOnionTarget(target string) error {
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(target))
	if err != nil || host == "" || len(host) > 255 {
		return ErrSOCKS5Target
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return ErrSOCKS5Target
	}
	lower := strings.ToLower(host)
	if !strings.HasSuffix(lower, ".onion") {
		return fmt.Errorf("%w: Tier 2 requires a .onion destination, got %q", ErrSOCKS5Target, host)
	}
	label := strings.TrimSuffix(lower, ".onion")
	if len(label) != 56 {
		return fmt.Errorf("%w: Tor v3 .onion host must have a 56-char base32 address, got %d", ErrSOCKS5Target, len(label))
	}
	for i := 0; i < len(label); i++ {
		c := label[i]
		if !((c >= 'a' && c <= 'z') || (c >= '2' && c <= '7')) {
			return fmt.Errorf("%w: invalid base32 character in .onion host", ErrSOCKS5Target)
		}
	}
	return nil
}

// DialSOCKS5 connects through proxyAddr (e.g., 127.0.0.1:9050) to targetHostPort
// (e.g., <56-char>.onion:443) without touching the host DNS resolver.
func DialSOCKS5(ctx context.Context, proxyAddr, targetHostPort string) (*SOCKS5FrameConn, error) {
	if err := ValidateOnionTarget(targetHostPort); err != nil {
		return nil, err
	}
	host, portStr, err := net.SplitHostPort(strings.TrimSpace(targetHostPort))
	if err != nil || host == "" || len(host) > 255 {
		return nil, ErrSOCKS5Target
	}
	portNum, err := strconv.Atoi(portStr)
	if err != nil || portNum <= 0 || portNum > 65535 {
		return nil, ErrSOCKS5Target
	}

	var d net.Dialer
	conn, err := d.DialContext(ctx, "tcp", proxyAddr)
	if err != nil {
		return nil, err
	}

	// RFC 1928 Greeting: version 5, 1 method (no auth).
	if _, err := conn.Write([]byte{socks5Version, 1, socks5NoAuth}); err != nil {
		_ = conn.Close()
		return nil, err
	}
	var greet [2]byte
	if _, err := io.ReadFull(conn, greet[:]); err != nil || greet[0] != socks5Version || greet[1] != socks5NoAuth {
		_ = conn.Close()
		return nil, ErrSOCKS5Handshake
	}

	// RFC 1928 CONNECT using ATYP=DOMAINNAME (0x03) — strictly zero local DNS.
	req := make([]byte, 0, 7+len(host))
	req = append(req, socks5Version, socks5CmdConnect, 0x00, socks5AtypDomain, byte(len(host)))
	req = append(req, []byte(host)...)
	req = append(req, byte(portNum>>8), byte(portNum&0xff))
	if _, err := conn.Write(req); err != nil {
		_ = conn.Close()
		return nil, err
	}

	var repHdr [4]byte
	if _, err := io.ReadFull(conn, repHdr[:]); err != nil || repHdr[0] != socks5Version || repHdr[1] != 0x00 {
		_ = conn.Close()
		return nil, fmt.Errorf("%w: reply=%x", ErrSOCKS5Handshake, repHdr[1])
	}
	// Drain bound address according to ATYP.
	var skip int
	switch repHdr[3] {
	case 0x01:
		skip = 4 + 2
	case 0x04:
		skip = 16 + 2
	case 0x03:
		var l [1]byte
		if _, err := io.ReadFull(conn, l[:]); err != nil {
			_ = conn.Close()
			return nil, ErrSOCKS5Handshake
		}
		skip = int(l[0]) + 2
	default:
		_ = conn.Close()
		return nil, ErrSOCKS5Handshake
	}
	if _, err := io.CopyN(io.Discard, conn, int64(skip)); err != nil {
		_ = conn.Close()
		return nil, ErrSOCKS5Handshake
	}
	return &SOCKS5FrameConn{conn: conn}, nil
}

// WrapStreamFrameConn wraps a plain accepted TCP stream (e.g., behind a local
// Tor v3 Onion Service HiddenServicePort listener) as a FrameConn.
func WrapStreamFrameConn(conn net.Conn) *SOCKS5FrameConn {
	return WrapNamedStreamFrameConn(conn, "tor-socks5")
}

// WrapNamedStreamFrameConn wraps a stream net.Conn as a length-prefixed
// FrameConn with an explicit bearer label (for example, "tailscale-tsnet").
func WrapNamedStreamFrameConn(conn net.Conn, kind string) *SOCKS5FrameConn {
	if strings.TrimSpace(kind) == "" {
		kind = "stream"
	}
	return &SOCKS5FrameConn{conn: conn, kind: kind}
}

func (s *SOCKS5FrameConn) Kind() string {
	if s.kind != "" {
		return s.kind
	}
	return "tor-socks5"
}

func (s *SOCKS5FrameConn) SendFrame(ctx context.Context, frame []byte) error {
	if s.closed.Load() {
		return ErrClosed
	}
	if len(frame) == 0 || len(frame) > MaxWireFrameBytes {
		return ErrOversizedFrame
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		_ = s.conn.SetWriteDeadline(dl)
		defer func() { _ = s.conn.SetWriteDeadline(timeZero) }()
	}
	var hdr [4]byte
	binary.BigEndian.PutUint32(hdr[:], uint32(len(frame)))
	if _, err := s.conn.Write(hdr[:]); err != nil {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			s.closed.Store(true)
		}
		return err
	}
	if _, err := s.conn.Write(frame); err != nil {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			s.closed.Store(true)
		}
		return err
	}
	return nil
}

func (s *SOCKS5FrameConn) RecvFrame(ctx context.Context) ([]byte, error) {
	if s.closed.Load() {
		return nil, ErrClosed
	}
	s.rmu.Lock()
	defer s.rmu.Unlock()
	if dl, ok := ctx.Deadline(); ok {
		_ = s.conn.SetReadDeadline(dl)
		defer func() { _ = s.conn.SetReadDeadline(timeZero) }()
	}
	var hdr [4]byte
	if _, err := io.ReadFull(s.conn, hdr[:]); err != nil {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			s.closed.Store(true)
		}
		return nil, err
	}
	n := binary.BigEndian.Uint32(hdr[:])
	if n == 0 || n > MaxWireFrameBytes {
		return nil, ErrOversizedFrame
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(s.conn, buf); err != nil {
		if !errors.Is(err, os.ErrDeadlineExceeded) {
			s.closed.Store(true)
		}
		return nil, err
	}
	return buf, nil
}

func (s *SOCKS5FrameConn) IsClosed() bool {
	return s.closed.Load()
}

func (s *SOCKS5FrameConn) Close() error {
	s.closed.Store(true)
	return s.conn.Close()
}
