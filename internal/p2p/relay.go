package p2p

import (
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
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
	maxSlotQueueLen             = 256
	maxSlotSubscribers          = 32
	defaultMaxRelaySlots        = 4096
	defaultMaxRelayPendingBytes = 16 << 20 // 16 MiB relay-wide cap
	defaultMaxSlotPendingBytes  = 4 << 20  // 4 MiB per-slot cap for multi-peer fairness
	defaultMaxRelayConns        = 1024
	defaultMaxSubsPerConn       = 64
	defaultIdleSlotTTL          = 2 * time.Minute
	defaultRelayWriteTimeout    = 10 * time.Second
	defaultRelayReadTimeout     = 2 * time.Minute
)

var (
	ErrInvalidSlot = errors.New("p2p: relay slot must be 32 opaque bytes")
)

// RelayMetrics snapshots live load and backpressure counters for a BlindRelayServer.
type RelayMetrics struct {
	ActiveConns     int
	ActiveSlots     int
	PendingBytes    int
	DroppedFrames   uint64
	EvictedSlowSubs uint64
	RejectedConns   uint64
}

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
	conns             map[*wsConn]struct{}
	totalPendingBytes int

	AllowHopForward  bool
	AllowLoopbackHop bool     // Must remain false in production; opt-in for loopback labs only (F3).
	AllowedHopHosts  []string // Optional explicit allowlist of hop-2 host[:port] targets.
	HopTLSConfig     *tls.Config
	Observer         RelayObserver
	Path             string // neutral path, default "/v1/events"

	// Relay-wide DoS and fairness bounds; zero values fall back to safe defaults.
	MaxConns             int
	MaxSubsPerConn       int
	MaxSlots             int
	MaxTotalPendingBytes int
	MaxSlotPendingBytes  int
	MaxSlotPendingFrames int
	IdleSlotTTL          time.Duration
	WriteTimeout         time.Duration
	ReadTimeout          time.Duration

	droppedFrames   atomic.Uint64
	evictedSlowSubs atomic.Uint64
	rejectedConns   atomic.Uint64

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
		conns: make(map[*wsConn]struct{}),
		Path:  path,
	}
}

func (s *BlindRelayServer) now() time.Time {
	if s.nowFn != nil {
		return s.nowFn()
	}
	return time.Now()
}

func (s *BlindRelayServer) maxConns() int {
	if s.MaxConns > 0 {
		return s.MaxConns
	}
	return defaultMaxRelayConns
}

func (s *BlindRelayServer) maxSubsPerConn() int {
	if s.MaxSubsPerConn > 0 {
		return s.MaxSubsPerConn
	}
	return defaultMaxSubsPerConn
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

func (s *BlindRelayServer) maxSlotPendingBytes() int {
	total := s.maxTotalPendingBytes()
	if s.MaxSlotPendingBytes > 0 {
		if s.MaxSlotPendingBytes < total {
			return s.MaxSlotPendingBytes
		}
		return total
	}
	if defaultMaxSlotPendingBytes < total {
		return defaultMaxSlotPendingBytes
	}
	return total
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

func (s *BlindRelayServer) writeTimeout() time.Duration {
	if s.WriteTimeout > 0 {
		return s.WriteTimeout
	}
	return defaultRelayWriteTimeout
}

func (s *BlindRelayServer) readTimeout() time.Duration {
	if s.ReadTimeout > 0 {
		return s.ReadTimeout
	}
	return defaultRelayReadTimeout
}

// Stats returns the current number of active slots and total pending bytes.
func (s *BlindRelayServer) Stats() (slots int, pendingBytes int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.slots), s.totalPendingBytes
}

// Metrics returns a live snapshot of relay load, drops, and connection counts.
func (s *BlindRelayServer) Metrics() RelayMetrics {
	s.mu.Lock()
	activeConns := len(s.conns)
	activeSlots := len(s.slots)
	pendingBytes := s.totalPendingBytes
	s.mu.Unlock()
	return RelayMetrics{
		ActiveConns:     activeConns,
		ActiveSlots:     activeSlots,
		PendingBytes:    pendingBytes,
		DroppedFrames:   s.droppedFrames.Load(),
		EvictedSlowSubs: s.evictedSlowSubs.Load(),
		RejectedConns:   s.rejectedConns.Load(),
	}
}

// CloseAll terminates every active hijacked WebSocket connection cleanly so
// graceful server shutdown never leaves hanging relay sockets.
func (s *BlindRelayServer) CloseAll() {
	s.mu.Lock()
	conns := make([]*wsConn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()
	for _, c := range conns {
		_ = c.Close()
	}
}

func (s *BlindRelayServer) registerConn(ws *wsConn) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.conns == nil {
		s.conns = make(map[*wsConn]struct{})
	}
	if len(s.conns) >= s.maxConns() {
		s.rejectedConns.Add(1)
		return false
	}
	s.conns[ws] = struct{}{}
	return true
}

func (s *BlindRelayServer) unregisterConn(ws *wsConn) {
	s.mu.Lock()
	delete(s.conns, ws)
	s.mu.Unlock()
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
	if !s.registerConn(ws) {
		_ = ws.Close()
		return
	}
	defer func() {
		s.unregisterConn(ws)
		_ = ws.Close()
	}()
	ws.SetReadTimeout(s.readTimeout())

	remoteAddr := r.RemoteAddr
	subscribedSlots := make(map[[RelaySlotSize]byte]struct{})
	defer func() {
		for slot := range subscribedSlots {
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
			if _, exists := subscribedSlots[slot]; !exists {
				if len(subscribedSlots) >= s.maxSubsPerConn() {
					return
				}
			}
			if !s.subscribe(slot, ws) {
				return
			}
			subscribedSlots[slot] = struct{}{}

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
		sc.pendingBytes+len(payload) > s.maxSlotPendingBytes() ||
		s.totalPendingBytes+len(payload) > s.maxTotalPendingBytes() {
		if created && len(sc.subs) == 0 && len(sc.pending) == 0 && !sc.writerRunning {
			delete(s.slots, slot)
		}
		s.droppedFrames.Add(1)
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
// holding s.mu during network writes (#17). Multi-subscriber fan-out runs
// concurrently under a per-write deadline so one stalled or dead subscriber
// cannot head-of-line block healthy subscribers sharing the slot.
func (s *BlindRelayServer) runSlotWriter(slot [RelaySlotSize]byte, sc *slotChannel) {
	writeLimit := s.writeTimeout()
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

		var delivered atomic.Int32
		var failMu sync.Mutex
		var failed []*wsConn
		if len(targets) == 1 {
			wctx, wcancel := context.WithTimeout(context.Background(), writeLimit)
			err := targets[0].WriteBinaryContext(wctx, frame)
			wcancel()
			if err != nil {
				_ = targets[0].Close()
				failed = append(failed, targets[0])
			} else {
				delivered.Store(1)
			}
		} else {
			var wg sync.WaitGroup
			wg.Add(len(targets))
			for _, sub := range targets {
				go func(target *wsConn) {
					defer wg.Done()
					wctx, wcancel := context.WithTimeout(context.Background(), writeLimit)
					err := target.WriteBinaryContext(wctx, frame)
					wcancel()
					if err != nil {
						_ = target.Close()
						failMu.Lock()
						failed = append(failed, target)
						failMu.Unlock()
					} else {
						delivered.Add(1)
					}
				}(sub)
			}
			wg.Wait()
		}

		s.mu.Lock()
		sc.inFlight = 0
		for _, bad := range failed {
			sc.subs = removeSubLocked(sc.subs, bad)
		}
		if len(failed) > 0 {
			s.evictedSlowSubs.Add(uint64(len(failed)))
		}
		if delivered.Load() == 0 {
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
