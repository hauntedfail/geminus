package p2p

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
)

const (
	// Blind relay binary opcodes (in-band inside encrypted TLS 1.3/WSS only).
	relayOpSub    byte = 0x01 // [0x01][32B opaque slot]
	relayOpPub    byte = 0x02 // [0x02][32B opaque slot][opaque payload]
	relayOpHopFwd byte = 0x03 // [0x03][2B targetURL len][targetURL] -> blind WS splice to hop 2

	RelaySlotSize   = 32
	maxSlotQueueLen = 64
)

var (
	ErrInvalidSlot = errors.New("p2p: relay slot must be 32 opaque bytes")
)

// RelayObserver is an optional read-only test hook allowing Stage 3 A3
// adversarial tests to inspect every byte and remote address observed by a relay.
type RelayObserver func(remoteAddr string, opcode byte, slot [RelaySlotSize]byte, payload []byte)

type slotChannel struct {
	mu      sync.Mutex
	sub     *wsConn
	pending [][]byte
}

// BlindRelayServer is a SimpleX-inspired zero-ID stateless blind relay.
// It stores zero accounts, zero peer names, zero static NodeIDs, zero group keys,
// zero decryption keys, and zero persistent disk logs.
type BlindRelayServer struct {
	mu               sync.Mutex
	slots            map[[RelaySlotSize]byte]*slotChannel
	AllowHopForward  bool
	AllowLoopbackHop bool     // Must remain false in production; opt-in for loopback labs only (F3).
	AllowedHopHosts  []string // Optional explicit allowlist of hop-2 host[:port] targets.
	HopTLSConfig     *tls.Config
	Observer         RelayObserver
	Path             string // neutral path, default "/v1/events"
}

// NewBlindRelayServer creates a stateless zero-ID blind relay HTTP handler.
func NewBlindRelayServer(path string) *BlindRelayServer {
	if strings.TrimSpace(path) == "" {
		path = "/v1/events"
	}
	return &BlindRelayServer{
		slots: make(map[[RelaySlotSize]byte]*slotChannel),
		Path:  path,
	}
}

// ServeHTTP handles TLS 1.3/WSS relay connections and returns a plain 404 Not Found
// with zero custom headers to any non-WebSocket or unknown-path probe (IF-3).
func (s *BlindRelayServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != s.Path {
		http.NotFound(w, r)
		return
	}
	ws, err := upgradeWS(w, r)
	if err != nil {
		return
	}
	defer func() { _ = ws.Close() }()

	remoteAddr := r.RemoteAddr
	var subscribedSlots [][RelaySlotSize]byte
	defer func() {
		for _, slot := range subscribedSlots {
			s.unsubscribe(slot, ws)
		}
	}()

	for {
		msg, err := ws.ReadBinary()
		if err != nil {
			return
		}
		if len(msg) < 1 {
			return
		}
		op := msg[0]
		switch op {
		case relayOpHopFwd:
			if !s.AllowHopForward || len(msg) < 3 {
				return
			}
			uLen := int(binary.BigEndian.Uint16(msg[1:3]))
			if uLen <= 0 || 3+uLen != len(msg) {
				return
			}
			nextURL := string(msg[3:])
			if s.Observer != nil {
				var zero [RelaySlotSize]byte
				s.Observer(remoteAddr, op, zero, []byte(nextURL))
			}
			s.handleHopForward(ws, nextURL)
			return

		case relayOpSub:
			if len(msg) != 1+RelaySlotSize {
				return
			}
			var slot [RelaySlotSize]byte
			copy(slot[:], msg[1:1+RelaySlotSize])
			if s.Observer != nil {
				s.Observer(remoteAddr, op, slot, nil)
			}
			s.subscribe(slot, ws)
			subscribedSlots = append(subscribedSlots, slot)

		case relayOpPub:
			if len(msg) < 1+RelaySlotSize {
				return
			}
			var slot [RelaySlotSize]byte
			copy(slot[:], msg[1:1+RelaySlotSize])
			payload := append([]byte(nil), msg[1+RelaySlotSize:]...)
			if s.Observer != nil {
				s.Observer(remoteAddr, op, slot, payload)
			}
			s.publish(slot, payload)

		default:
			return
		}
	}
}

var cgnatPrefix = netip.MustParsePrefix("100.64.0.0/10")

func isBlockedSSRFIP(ip net.IP) bool {
	addr, ok := netip.AddrFromSlice(ip)
	if !ok {
		return true
	}
	addr = addr.Unmap()
	return addr.IsLoopback() ||
		addr.IsPrivate() ||
		addr.IsLinkLocalUnicast() ||
		addr.IsLinkLocalMulticast() ||
		addr.IsMulticast() ||
		addr.IsUnspecified() ||
		cgnatPrefix.Contains(addr)
}

// ValidateHopTarget enforces SSRF protection for 2-hop relay splicing (F3):
// rejects plaintext ws:// and loopback/private/link-local/CGNAT/ULA targets
// unless AllowLoopbackHop is explicitly enabled for local test labs, and
// enforces AllowedHopHosts when configured.
func (s *BlindRelayServer) ValidateHopTarget(nextURL string) error {
	u, err := url.Parse(strings.TrimSpace(nextURL))
	if err != nil || u.Host == "" || u.User != nil {
		return ErrBearerFailed
	}
	host := u.Hostname()
	if host == "" {
		return ErrBearerFailed
	}
	if len(s.AllowedHopHosts) > 0 {
		matched := false
		for _, allowed := range s.AllowedHopHosts {
			a := strings.TrimSpace(allowed)
			if strings.EqualFold(a, u.Host) || strings.EqualFold(a, host) {
				matched = true
				break
			}
		}
		if !matched {
			return ErrBearerFailed
		}
	}
	isLoopbackName := strings.EqualFold(host, "localhost") || host == "127.0.0.1" || host == "::1"
	switch u.Scheme {
	case "wss", "https":
		// Allowed; validate resolved IPs below.
	case "ws", "http":
		if !s.AllowLoopbackHop || !isLoopbackName {
			return ErrBearerFailed
		}
	default:
		return ErrBearerFailed
	}

	if ip := net.ParseIP(host); ip != nil {
		if isBlockedSSRFIP(ip) {
			if s.AllowLoopbackHop && ip.IsLoopback() {
				return nil
			}
			return ErrBearerFailed
		}
		return nil
	}
	if isLoopbackName {
		if s.AllowLoopbackHop {
			return nil
		}
		return ErrBearerFailed
	}
	ips, err := net.LookupIP(host)
	if err != nil || len(ips) == 0 {
		return ErrBearerFailed
	}
	for _, ip := range ips {
		if isBlockedSSRFIP(ip) {
			return ErrBearerFailed
		}
	}
	return nil
}

func (s *BlindRelayServer) handleHopForward(clientWS *wsConn, nextURL string) {
	if err := s.ValidateHopTarget(nextURL); err != nil {
		return
	}
	hop2, err := dialWS(nextURL, s.HopTLSConfig)
	if err != nil {
		return
	}
	defer func() { _ = hop2.Close() }()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		for {
			b, err := clientWS.ReadBinary()
			if err != nil {
				_ = hop2.Close()
				return
			}
			if err := hop2.WriteBinary(b); err != nil {
				_ = clientWS.Close()
				return
			}
		}
	}()
	go func() {
		defer wg.Done()
		for {
			b, err := hop2.ReadBinary()
			if err != nil {
				_ = clientWS.Close()
				return
			}
			if err := clientWS.WriteBinary(b); err != nil {
				_ = hop2.Close()
				return
			}
		}
	}()
	wg.Wait()
}

func (s *BlindRelayServer) getSlot(slot [RelaySlotSize]byte) *slotChannel {
	s.mu.Lock()
	defer s.mu.Unlock()
	sc := s.slots[slot]
	if sc == nil {
		sc = &slotChannel{}
		s.slots[slot] = sc
	}
	return sc
}

func (s *BlindRelayServer) subscribe(slot [RelaySlotSize]byte, ws *wsConn) {
	sc := s.getSlot(slot)
	sc.mu.Lock()
	sc.sub = ws
	pending := sc.pending
	sc.pending = nil
	sc.mu.Unlock()

	for _, p := range pending {
		if err := ws.WriteBinary(p); err != nil {
			return
		}
	}
}

func (s *BlindRelayServer) unsubscribe(slot [RelaySlotSize]byte, ws *wsConn) {
	s.mu.Lock()
	sc := s.slots[slot]
	s.mu.Unlock()
	if sc == nil {
		return
	}
	sc.mu.Lock()
	if sc.sub == ws {
		sc.sub = nil
	}
	empty := sc.sub == nil && len(sc.pending) == 0
	sc.mu.Unlock()

	if empty {
		s.mu.Lock()
		if cur := s.slots[slot]; cur == sc {
			cur.mu.Lock()
			if cur.sub == nil && len(cur.pending) == 0 {
				delete(s.slots, slot)
			}
			cur.mu.Unlock()
		}
		s.mu.Unlock()
	}
}

func (s *BlindRelayServer) publish(slot [RelaySlotSize]byte, payload []byte) {
	sc := s.getSlot(slot)
	sc.mu.Lock()
	sub := sc.sub
	if sub == nil {
		if len(sc.pending) < maxSlotQueueLen {
			sc.pending = append(sc.pending, payload)
		}
		sc.mu.Unlock()
		return
	}
	sc.mu.Unlock()

	if err := sub.WriteBinary(payload); err != nil {
		s.unsubscribe(slot, sub)
	}
}

// RelayFrameConn implements FrameConn over a 1-hop or 2-hop zero-ID blind WSS relay.
type RelayFrameConn struct {
	ws       *wsConn
	sendSlot [RelaySlotSize]byte
	recvSlot [RelaySlotSize]byte
	kind     string
	closed   atomic.Bool
}

// DialRelay1Hop connects to one zero-ID blind WSS relay using separate opaque
// unidirectional send/recv slots (SimpleX SMP model).
func DialRelay1Hop(relayURL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	ws, err := dialWS(relayURL, tlsCfg)
	if err != nil {
		return nil, err
	}
	sub := make([]byte, 1+RelaySlotSize)
	sub[0] = relayOpSub
	copy(sub[1:], recvSlot[:])
	if err := ws.WriteBinary(sub); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return &RelayFrameConn{
		ws:       ws,
		sendSlot: sendSlot,
		recvSlot: recvSlot,
		kind:     "ws-relay-1hop",
	}, nil
}

// DialRelay2Hop connects to hop1URL (Operator A) and asks hop1 to blindly
// splice binary WebSocket frames to hop2URL (Operator B), where the opaque
// slot subscription/publishing lives. Neither relay ever observes both peer IPs.
func DialRelay2Hop(hop1URL, hop2URL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	ws, err := dialWS(hop1URL, tlsCfg)
	if err != nil {
		return nil, err
	}
	hopBytes := []byte(hop2URL)
	if len(hopBytes) == 0 || len(hopBytes) > 4096 {
		_ = ws.Close()
		return nil, ErrBearerFailed
	}
	fwd := make([]byte, 3+len(hopBytes))
	fwd[0] = relayOpHopFwd
	binary.BigEndian.PutUint16(fwd[1:3], uint16(len(hopBytes)))
	copy(fwd[3:], hopBytes)
	if err := ws.WriteBinary(fwd); err != nil {
		_ = ws.Close()
		return nil, err
	}

	sub := make([]byte, 1+RelaySlotSize)
	sub[0] = relayOpSub
	copy(sub[1:], recvSlot[:])
	if err := ws.WriteBinary(sub); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return &RelayFrameConn{
		ws:       ws,
		sendSlot: sendSlot,
		recvSlot: recvSlot,
		kind:     "ws-relay-2hop",
	}, nil
}

func (r *RelayFrameConn) Kind() string {
	return r.kind
}

func (r *RelayFrameConn) SendFrame(ctx context.Context, frame []byte) error {
	if r.closed.Load() {
		return ErrClosed
	}
	if len(frame) == 0 || len(frame) > MaxWireFrameBytes {
		return ErrOversizedFrame
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	default:
	}
	pub := make([]byte, 1+RelaySlotSize+len(frame))
	pub[0] = relayOpPub
	copy(pub[1:1+RelaySlotSize], r.sendSlot[:])
	copy(pub[1+RelaySlotSize:], frame)
	return r.ws.WriteBinary(pub)
}

func (r *RelayFrameConn) RecvFrame(ctx context.Context) ([]byte, error) {
	if r.closed.Load() {
		return nil, ErrClosed
	}
	type res struct {
		b   []byte
		err error
	}
	ch := make(chan res, 1)
	go func() {
		b, err := r.ws.ReadBinary()
		ch <- res{b: b, err: err}
	}()
	select {
	case <-ctx.Done():
		_ = r.Close()
		return nil, ctx.Err()
	case out := <-ch:
		if out.err != nil {
			if errors.Is(out.err, io.EOF) || errors.Is(out.err, net.ErrClosed) {
				return nil, ErrClosed
			}
			return nil, out.err
		}
		return out.b, nil
	}
}

func (r *RelayFrameConn) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	return r.ws.Close()
}
