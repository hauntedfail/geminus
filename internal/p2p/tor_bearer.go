package p2p

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

var timeZero time.Time

const (
	socks5Version            = 0x05
	socks5NoAuth             = 0x00
	socks5CmdConnect         = 0x01
	socks5AtypDomain         = 0x03
	streamRecvQueueLen       = 256
	streamTCPKeepAlivePeriod = 30 * time.Second
)

var (
	ErrSOCKS5Handshake = errors.New("p2p: socks5 proxy handshake failed")
	ErrSOCKS5Target    = errors.New("p2p: invalid socks5 target host:port")
)

// SOCKS5FrameConn implements Tier 2 High-Anonymity transport over a Tor v3
// Onion Service (or Nym SOCKS5) proxy using strict remote hostname resolution
// (ATYP=0x03) so ZERO local DNS queries ever occur (IF-9). It is also used
// to frame stream-oriented Layer 1 bearers (such as Tailscale tsnet/system).
type SOCKS5FrameConn struct {
	conn      net.Conn
	kind      string
	wmu       sync.Mutex
	closed    atomic.Bool
	closeCh   chan struct{}
	closeOnce sync.Once
	inFrames  chan []byte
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
	return newStreamFrameConn(conn, "tor-socks5"), nil
}

// WrapStreamFrameConn wraps a plain accepted TCP stream (e.g., behind a local
// Tor v3 Onion Service HiddenServicePort listener) as a FrameConn.
func WrapStreamFrameConn(conn net.Conn) *SOCKS5FrameConn {
	return WrapNamedStreamFrameConn(conn, "tor-socks5")
}

// WrapNamedStreamFrameConn wraps a stream net.Conn as a length-prefixed
// FrameConn with an explicit bearer label (for example, "tailscale-tsnet").
func WrapNamedStreamFrameConn(conn net.Conn, kind string) *SOCKS5FrameConn {
	return newStreamFrameConn(conn, kind)
}

func newStreamFrameConn(conn net.Conn, kind string) *SOCKS5FrameConn {
	if strings.TrimSpace(kind) == "" {
		kind = "stream"
	}
	if ka, ok := conn.(interface {
		SetKeepAlive(bool) error
		SetKeepAlivePeriod(time.Duration) error
	}); ok {
		_ = ka.SetKeepAlive(true)
		_ = ka.SetKeepAlivePeriod(streamTCPKeepAlivePeriod)
	}
	s := &SOCKS5FrameConn{
		conn:     conn,
		kind:     kind,
		closeCh:  make(chan struct{}),
		inFrames: make(chan []byte, streamRecvQueueLen),
	}
	go s.readLoop()
	return s
}

func (s *SOCKS5FrameConn) readLoop() {
	defer func() { _ = s.Close() }()
	var hdr [4]byte
	for {
		if _, err := io.ReadFull(s.conn, hdr[:]); err != nil {
			return
		}
		n := binary.BigEndian.Uint32(hdr[:])
		if n == 0 || n > MaxWireFrameBytes {
			return
		}
		buf := make([]byte, n)
		if _, err := io.ReadFull(s.conn, buf); err != nil {
			return
		}
		select {
		case s.inFrames <- buf:
		case <-s.closeCh:
			return
		}
	}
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
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	buf := make([]byte, 4+len(frame))
	binary.BigEndian.PutUint32(buf[:4], uint32(len(frame)))
	copy(buf[4:], frame)

	s.wmu.Lock()
	defer s.wmu.Unlock()
	if s.closed.Load() {
		return ErrClosed
	}
	hasDeadline := false
	if dl, ok := ctx.Deadline(); ok {
		hasDeadline = true
		_ = s.conn.SetWriteDeadline(dl)
	}
	var stopCancel func() bool
	if ctx.Done() != nil {
		stopCancel = context.AfterFunc(ctx, func() {
			_ = s.conn.SetWriteDeadline(time.Now())
		})
	}
	_, err := s.conn.Write(buf)
	if stopCancel != nil {
		stopCancel()
	}
	if hasDeadline || ctx.Done() != nil {
		_ = s.conn.SetWriteDeadline(timeZero)
	}
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = s.Close()
			return ctxErr
		}
		if s.closed.Load() {
			return ErrClosed
		}
		_ = s.Close()
		return err
	}
	return nil
}

func (s *SOCKS5FrameConn) RecvFrame(ctx context.Context) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if s.inFrames == nil {
		if s.closed.Load() {
			return nil, ErrClosed
		}
		return nil, ErrClosed
	}
	select {
	case b := <-s.inFrames:
		return b, nil
	default:
	}
	if s.closed.Load() {
		return nil, ErrClosed
	}
	select {
	case b := <-s.inFrames:
		return b, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.closeCh:
		select {
		case b := <-s.inFrames:
			return b, nil
		default:
			return nil, ErrClosed
		}
	}
}

func (s *SOCKS5FrameConn) IsClosed() bool {
	return s.closed.Load()
}

func (s *SOCKS5FrameConn) Close() error {
	if s.closed.Swap(true) {
		return nil
	}
	var err error
	s.closeOnce.Do(func() {
		if s.closeCh != nil {
			close(s.closeCh)
		}
		if s.conn != nil {
			err = s.conn.Close()
		}
	})
	return err
}
