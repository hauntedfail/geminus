package p2p

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	// Blind relay binary opcodes (in-band inside encrypted TLS 1.3/WSS only).
	relayOpSub    byte = 0x01 // [0x01][32B opaque slot]
	relayOpPub    byte = 0x02 // [0x02][32B opaque slot][opaque payload]
	relayOpHopFwd byte = 0x03 // [0x03][2B targetURL len][targetURL] -> blind WS splice to hop 2

	RelaySlotSize               = 32
	maxSlotQueueLen             = 64
	maxSlotSubscribers          = 32
	defaultMaxRelaySlots        = 4096
	defaultMaxRelayPendingBytes = 16 << 20 // 16 MiB relay-wide cap
	defaultIdleSlotTTL          = 2 * time.Minute
	relayKeepaliveInterval      = 25 * time.Second
	relayKeepaliveWriteTimeout  = 10 * time.Second
)

var (
	ErrInvalidSlot = errors.New("p2p: relay slot must be 32 opaque bytes")
)

// RelayObserver is an optional read-only test hook allowing Stage 3 A3
// adversarial tests to inspect every byte and remote address observed by a relay.
type RelayObserver func(remoteAddr string, opcode byte, slot [RelaySlotSize]byte, payload []byte)

// slotChannel holds per-slot queue and subscriber state. All fields are guarded
// by BlindRelayServer.mu so slot lookup, queueing, subscriber attachment, and
// idle cleanup share one lock without detached-slot races (#13) and all network
// writes execute outside the lock via one ordered writer goroutine (#17).
type slotChannel struct {
	subs          []*wsConn
	pending       [][]byte
	pendingBytes  int
	inFlight      int
	lastActivity  time.Time
	writerRunning bool
}

// BlindRelayServer is a SimpleX-inspired zero-ID stateless blind relay.
// It stores zero accounts, zero peer names, zero static NodeIDs, zero group keys,
// zero decryption keys, and zero persistent disk logs.
type BlindRelayServer struct {
	mu                sync.Mutex
	slots             map[[RelaySlotSize]byte]*slotChannel
	totalPendingBytes int

	AllowHopForward  bool
	AllowLoopbackHop bool     // Must remain false in production; opt-in for loopback labs only (F3).
	AllowedHopHosts  []string // Optional explicit allowlist of hop-2 host[:port] targets.
	HopTLSConfig     *tls.Config
	Observer         RelayObserver
	Path             string // neutral path, default "/v1/events"

	// Relay-wide DoS bounds (#16); zero values fall back to safe defaults.
	MaxSlots             int
	MaxTotalPendingBytes int
	MaxSlotPendingFrames int
	IdleSlotTTL          time.Duration

	// Optional test hooks for deterministic DNS rebinding and TTL expiry tests.
	lookupIP func(ctx context.Context, host string) ([]net.IP, error)
	nowFn    func() time.Time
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

func (s *BlindRelayServer) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *BlindRelayServer) maxSlots() int {
	if s.MaxSlots > 0 {
		return s.MaxSlots
	}
	return defaultMaxRelaySlots
}

func (s *BlindRelayServer) maxTotalPendingBytes() int {
	if s.MaxTotalPendingBytes > 0 {
		return s.MaxTotalPendingBytes
	}
	return defaultMaxRelayPendingBytes
}

func (s *BlindRelayServer) maxSlotPendingFrames() int {
	if s.MaxSlotPendingFrames > 0 {
		return s.MaxSlotPendingFrames
	}
	return maxSlotQueueLen
}

func (s *BlindRelayServer) idleSlotTTL() time.Duration {
	if s.IdleSlotTTL > 0 {
		return s.IdleSlotTTL
	}
	return defaultIdleSlotTTL
}

// Stats returns the current number of active slots and total pending bytes.
func (s *BlindRelayServer) Stats() (slots int, pendingBytes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.slots), s.totalPendingBytes
}

// SweepExpired removes unsubscribed slots that have been idle longer than IdleSlotTTL.
func (s *BlindRelayServer) SweepExpired() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.evictExpiredLocked(s.now())
}

func (s *BlindRelayServer) evictExpiredLocked(now time.Time) int {
	ttl := s.idleSlotTTL()
	if ttl <= 0 {
		return 0
	}
	evicted := 0
	for k, sc := range s.slots {
		if len(sc.subs) == 0 && !sc.writerRunning && now.Sub(sc.lastActivity) >= ttl {
			s.totalPendingBytes -= sc.pendingBytes
			if s.totalPendingBytes < 0 {
				s.totalPendingBytes = 0
			}
			sc.pending = nil
			sc.pendingBytes = 0
			delete(s.slots, k)
			evicted++
		}
	}
	return evicted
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
			s.handleHopForward(r.Context(), ws, nextURL)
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
			if !s.subscribe(slot, ws) {
				return
			}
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

func (s *BlindRelayServer) subscribe(slot [RelaySlotSize]byte, ws *wsConn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	s.evictExpiredLocked(now)

	sc := s.slots[slot]
	if sc == nil {
		if len(s.slots) >= s.maxSlots() {
			return false
		}
		sc = &slotChannel{lastActivity: now}
		s.slots[slot] = sc
	}
	already := false
	for _, existing := range sc.subs {
		if existing == ws {
			already = true
			break
		}
	}
	if !already {
		if len(sc.subs) >= maxSlotSubscribers {
			sc.subs = append(sc.subs[1:], ws)
		} else {
			sc.subs = append(sc.subs, ws)
		}
	}
	sc.lastActivity = now
	if len(sc.pending) > 0 && !sc.writerRunning {
		sc.writerRunning = true
		go s.runSlotWriter(slot, sc)
	}
	return true
}

func removeSubLocked(subs []*wsConn, target *wsConn) []*wsConn {
	out := subs[:0]
	for _, sub := range subs {
		if sub != target {
			out = append(out, sub)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func (s *BlindRelayServer) unsubscribe(slot [RelaySlotSize]byte, ws *wsConn) {
	s.mu.Lock()
	defer s.mu.Unlock()

	sc := s.slots[slot]
	if sc == nil {
		return
	}
	before := len(sc.subs)
	sc.subs = removeSubLocked(sc.subs, ws)
	if len(sc.subs) != before {
		sc.lastActivity = s.now()
	}
	if len(sc.subs) == 0 && len(sc.pending) == 0 && !sc.writerRunning {
		delete(s.slots, slot)
	}
}

func (s *BlindRelayServer) publish(slot [RelaySlotSize]byte, payload []byte) bool {
	s.mu.Lock()
	defer s.mu.Unlock()

	now := s.now()
	s.evictExpiredLocked(now)

	sc := s.slots[slot]
	created := false
	if sc == nil {
		if len(s.slots) >= s.maxSlots() {
			return false
		}
		sc = &slotChannel{lastActivity: now}
		s.slots[slot] = sc
		created = true
	}

	if len(sc.pending)+sc.inFlight >= s.maxSlotPendingFrames() ||
		s.totalPendingBytes+len(payload) > s.maxTotalPendingBytes() {
		if created && len(sc.subs) == 0 && len(sc.pending) == 0 && !sc.writerRunning {
			delete(s.slots, slot)
		}
		return false
	}

	sc.pending = append(sc.pending, payload)
	sc.pendingBytes += len(payload)
	s.totalPendingBytes += len(payload)
	sc.lastActivity = now

	if len(sc.subs) > 0 && !sc.writerRunning {
		sc.writerRunning = true
		go s.runSlotWriter(slot, sc)
	}
	return true
}

// runSlotWriter drains queued pending frames and live frames strictly in FIFO
// order for a single slot, fanning out to every active subscriber without
// holding s.mu during network writes (#17). In-flight frame bytes remain
// charged against pendingBytes and totalPendingBytes until at least one
// subscriber receives the frame (#09); if every subscriber fails before
// delivery, the frame is restored to the front of the queue (#13).
func (s *BlindRelayServer) runSlotWriter(slot [RelaySlotSize]byte, sc *slotChannel) {
	for {
		s.mu.Lock()
		if len(sc.subs) == 0 || len(sc.pending) == 0 {
			sc.writerRunning = false
			if len(sc.subs) == 0 && len(sc.pending) == 0 && s.slots[slot] == sc {
				delete(s.slots, slot)
			}
			s.mu.Unlock()
			return
		}
		targets := append([]*wsConn(nil), sc.subs...)
		frame := sc.pending[0]
		sc.pending[0] = nil
		sc.pending = sc.pending[1:]
		if len(sc.pending) == 0 {
			sc.pending = nil
		}
		sc.inFlight = 1
		sc.lastActivity = s.now()
		s.mu.Unlock()

		delivered := 0
		var failed []*wsConn
		for _, sub := range targets {
			if err := sub.WriteBinary(frame); err != nil {
				_ = sub.Close()
				failed = append(failed, sub)
			} else {
				delivered++
			}
		}

		s.mu.Lock()
		sc.inFlight = 0
		for _, bad := range failed {
			sc.subs = removeSubLocked(sc.subs, bad)
		}
		if delivered == 0 {
			// Restore undelivered frame to the front of the queue; its byte count
			// stayed charged while in flight.
			restored := make([][]byte, 1+len(sc.pending))
			restored[0] = frame
			copy(restored[1:], sc.pending)
			sc.pending = restored
			sc.lastActivity = s.now()
			if len(sc.subs) == 0 {
				sc.writerRunning = false
				s.mu.Unlock()
				return
			}
			s.mu.Unlock()
			continue
		}

		sc.pendingBytes -= len(frame)
		s.totalPendingBytes -= len(frame)
		if sc.pendingBytes < 0 {
			sc.pendingBytes = 0
		}
		if s.totalPendingBytes < 0 {
			s.totalPendingBytes = 0
		}
		sc.lastActivity = s.now()
		s.mu.Unlock()
	}
}

// RelayFrameConn implements FrameConn over a 1-hop or 2-hop zero-ID blind WSS relay.
type RelayFrameConn struct {
	ws       *wsConn
	sendSlot [RelaySlotSize]byte
	recvSlot [RelaySlotSize]byte
	kind     string
	closed   atomic.Bool
	stopPing chan struct{}
}

func newRelayFrameConn(ws *wsConn, sendSlot, recvSlot [RelaySlotSize]byte, kind string) *RelayFrameConn {
	rc := &RelayFrameConn{
		ws:       ws,
		sendSlot: sendSlot,
		recvSlot: recvSlot,
		kind:     kind,
		stopPing: make(chan struct{}),
	}
	go rc.keepaliveLoop()
	return rc
}

// keepaliveLoop emits periodic RFC 6455 WebSocket Ping frames so intermediate
// TLS proxies/tunnels do not close idle relay sockets and half-open drops are
// detected promptly.
func (r *RelayFrameConn) keepaliveLoop() {
	if relayKeepaliveInterval <= 0 {
		return
	}
	ticker := time.NewTicker(relayKeepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-r.stopPing:
			return
		case <-ticker.C:
			if r.closed.Load() {
				return
			}
			pingCtx, cancel := context.WithTimeout(context.Background(), relayKeepaliveWriteTimeout)
			err := r.ws.writeFrameContext(pingCtx, wsOpPing, nil)
			cancel()
			if err != nil {
				_ = r.Close()
				return
			}
		}
	}
}

// DialRelay1Hop connects to one zero-ID blind WSS relay using separate opaque
// unidirectional send/recv slots (SimpleX SMP model).
func DialRelay1Hop(relayURL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	return DialRelay1HopContext(context.Background(), relayURL, tlsCfg, sendSlot, recvSlot)
}

// DialRelay1HopContext connects to one zero-ID blind WSS relay honoring ctx.
func DialRelay1HopContext(ctx context.Context, relayURL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	ws, err := dialWSContext(ctx, relayURL, tlsCfg, nil)
	if err != nil {
		return nil, err
	}
	sub := make([]byte, 1+RelaySlotSize)
	sub[0] = relayOpSub
	copy(sub[1:], recvSlot[:])
	if err := ws.WriteBinaryContext(ctx, sub); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return newRelayFrameConn(ws, sendSlot, recvSlot, "ws-relay-1hop"), nil
}

// DialRelay2Hop connects to hop1URL (Operator A) and asks hop1 to blindly
// splice binary WebSocket frames to hop2URL (Operator B), where the opaque
// slot subscription/publishing lives. Neither relay ever observes both peer IPs.
func DialRelay2Hop(hop1URL, hop2URL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	return DialRelay2HopContext(context.Background(), hop1URL, hop2URL, tlsCfg, sendSlot, recvSlot)
}

// DialRelay2HopContext connects via 2-hop blind relay splicing honoring ctx.
func DialRelay2HopContext(ctx context.Context, hop1URL, hop2URL string, tlsCfg *tls.Config, sendSlot, recvSlot [RelaySlotSize]byte) (*RelayFrameConn, error) {
	ws, err := dialWSContext(ctx, hop1URL, tlsCfg, nil)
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
	if err := ws.WriteBinaryContext(ctx, fwd); err != nil {
		_ = ws.Close()
		return nil, err
	}

	sub := make([]byte, 1+RelaySlotSize)
	sub[0] = relayOpSub
	copy(sub[1:], recvSlot[:])
	if err := ws.WriteBinaryContext(ctx, sub); err != nil {
		_ = ws.Close()
		return nil, err
	}
	return newRelayFrameConn(ws, sendSlot, recvSlot, "ws-relay-2hop"), nil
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
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	pub := make([]byte, 1+RelaySlotSize+len(frame))
	pub[0] = relayOpPub
	copy(pub[1:1+RelaySlotSize], r.sendSlot[:])
	copy(pub[1+RelaySlotSize:], frame)
	if err := r.ws.WriteBinaryContext(ctx, pub); err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			_ = r.Close()
			return ctxErr
		}
		if r.closed.Load() {
			return ErrClosed
		}
		_ = r.Close()
		return err
	}
	return nil
}

func (r *RelayFrameConn) RecvFrame(ctx context.Context) ([]byte, error) {
	if r.closed.Load() {
		return nil, ErrClosed
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	stop := context.AfterFunc(ctx, func() {
		_ = r.Close()
	})
	defer stop()

	b, err := r.ws.ReadBinary()
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		if r.closed.Load() || errors.Is(err, io.EOF) || errors.Is(err, net.ErrClosed) {
			return nil, ErrClosed
		}
		return nil, err
	}
	return b, nil
}

func (r *RelayFrameConn) Close() error {
	if r.closed.Swap(true) {
		return nil
	}
	if r.stopPing != nil {
		close(r.stopPing)
	}
	return r.ws.Close()
}
