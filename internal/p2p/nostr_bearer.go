package p2p

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/hauntedfail/geminus/internal/p2pwire"
)

const (
	// NostrEphemeralKind sits inside the NIP-01 ephemeral range (20000-29999)
	// so compliant relays forward events in memory without persisting them.
	NostrEphemeralKind = 21077

	nostrChunkRawBytes    = 8192 // <= 11 KB base64 + JSON, safe under 16 KB relay limits
	nostrChunkHeaderBytes = 8    // [4B msgID][2B idx][2B total]
	nostrDedupCap         = 2048
	nostrMaxReassembly    = 128
	nostrReassemblyTTL    = 30 * time.Second
	nostrInQueueCap       = 256
)

func init() {
	if err := RegisterTransport(nostrDriver{}); err != nil {
		panic(err)
	}
}

// nostrSlotTag derives an opaque 64-hex NIP-01 #p routing tag from a 32-byte
// unidirectional slot without exposing any static peer identity.
func nostrSlotTag(slot [RelaySlotSize]byte) string {
	h := sha256.New()
	h.Write([]byte("geminus-nostr-slot-v1:"))
	h.Write(slot[:])
	return hex.EncodeToString(h.Sum(nil))
}

type nostrRelayLink struct {
	url string
	mu  sync.Mutex
	ws  *wsConn
}

func (l *nostrRelayLink) setWS(ws *wsConn) {
	l.mu.Lock()
	old := l.ws
	l.ws = ws
	l.mu.Unlock()
	if old != nil && old != ws {
		_ = old.Close()
	}
}

func (l *nostrRelayLink) writeText(ctx context.Context, payload []byte) error {
	l.mu.Lock()
	ws := l.ws
	l.mu.Unlock()
	if ws == nil {
		return ErrBearerFailed
	}
	if err := ws.WriteTextContext(ctx, payload); err != nil {
		l.setWS(nil)
		return err
	}
	return nil
}

type nostrReassembly struct {
	total  uint16
	chunks map[uint16][]byte
	bytes  int
	seenAt time.Time
}

// NostrFrameConn implements FrameConn over a fan-out pool of public or private
// NIP-01 Nostr relays using ephemeral events (kind 21077), ephemeral BIP-340
// signing keys, event-ID deduplication, and chunked reassembly.
type NostrFrameConn struct {
	links   []*nostrRelayLink
	sendTag string
	recvTag string
	tlsCfg  *tls.Config

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup
	closed atomic.Bool

	inFrames chan []byte

	mu         sync.Mutex
	dedupSet   map[string]struct{}
	dedupOrder []string
	reassembly map[uint32]*nostrReassembly
}

// DialNostrRelays opens connections to the given Nostr relay WSS URLs and
// succeeds once at least one relay completes subscription setup within ctx.
func DialNostrRelays(
	ctx context.Context,
	relays []string,
	tlsCfg *tls.Config,
	sendSlot, recvSlot [RelaySlotSize]byte,
) (*NostrFrameConn, error) {
	cleaned, err := normalizeNostrRelays(relays)
	if err != nil {
		return nil, err
	}
	runCtx, cancel := context.WithCancel(context.Background())
	c := &NostrFrameConn{
		links:      make([]*nostrRelayLink, len(cleaned)),
		sendTag:    nostrSlotTag(sendSlot),
		recvTag:    nostrSlotTag(recvSlot),
		tlsCfg:     tlsCfg,
		ctx:        runCtx,
		cancel:     cancel,
		inFrames:   make(chan []byte, nostrInQueueCap),
		dedupSet:   make(map[string]struct{}, nostrDedupCap),
		dedupOrder: make([]string, 0, nostrDedupCap),
		reassembly: make(map[uint32]*nostrReassembly),
	}
	for i, u := range cleaned {
		c.links[i] = &nostrRelayLink{url: u}
	}

	readyCh := make(chan error, len(c.links))
	for i, link := range c.links {
		c.wg.Add(1)
		go c.relayWorker(link, fmt.Sprintf("g%d", i), readyCh)
	}

	var firstErr error
	connected := false
	pending := len(c.links)
	for pending > 0 && !connected {
		select {
		case err := <-readyCh:
			pending--
			if err == nil {
				connected = true
			} else if firstErr == nil {
				firstErr = err
			}
		case <-ctx.Done():
			_ = c.Close()
			return nil, ctx.Err()
		}
	}
	if !connected {
		_ = c.Close()
		if firstErr == nil {
			firstErr = ErrBearerFailed
		}
		return nil, fmt.Errorf("p2p: nostr: no relay connected: %w", firstErr)
	}
	return c, nil
}

func (c *NostrFrameConn) Kind() string               { return "nostr-ephemeral" }
func (c *NostrFrameConn) ToleratesStaleFrames() bool { return true }

func (c *NostrFrameConn) relayWorker(link *nostrRelayLink, subID string, initialReady chan<- error) {
	defer c.wg.Done()
	reported := false
	report := func(err error) {
		if !reported {
			reported = true
			initialReady <- err
		}
	}

	backoff := relayReconnectMinDelay
	for {
		if c.ctx.Err() != nil {
			report(c.ctx.Err())
			return
		}
		dialCtx, dialCancel := context.WithTimeout(c.ctx, wsSetupTimeout)
		ws, err := dialWSContext(dialCtx, link.url, c.tlsCfg, nil)
		dialCancel()
		if err != nil {
			report(err)
			if !sleepContext(c.ctx, backoff) {
				return
			}
			if backoff < relayReconnectMaxDelay {
				backoff *= 2
				if backoff > relayReconnectMaxDelay {
					backoff = relayReconnectMaxDelay
				}
			}
			continue
		}

		reqMsg, _ := json.Marshal([]any{
			"REQ",
			subID,
			map[string]any{
				"kinds": []int{NostrEphemeralKind},
				"#p":    []string{c.recvTag},
			},
		})
		if err := ws.WriteTextContext(c.ctx, reqMsg); err != nil {
			_ = ws.Close()
			report(err)
			if !sleepContext(c.ctx, backoff) {
				return
			}
			continue
		}

		backoff = relayReconnectMinDelay
		link.setWS(ws)
		report(nil)

		stopRead := context.AfterFunc(c.ctx, func() { _ = ws.Close() })
		for {
			raw, rerr := ws.ReadText()
			if rerr != nil {
				break
			}
			c.handleRelayMessage(raw)
		}
		stopRead()
		link.setWS(nil)
		if c.ctx.Err() != nil {
			return
		}
		if !sleepContext(c.ctx, backoff) {
			return
		}
	}
}

func (c *NostrFrameConn) handleRelayMessage(raw []byte) {
	var msg []json.RawMessage
	if err := json.Unmarshal(raw, &msg); err != nil || len(msg) < 3 {
		return
	}
	var typ string
	if err := json.Unmarshal(msg[0], &typ); err != nil || typ != "EVENT" {
		return
	}
	var ev nostrEvent
	if err := json.Unmarshal(msg[2], &ev); err != nil {
		return
	}
	if ev.Kind != NostrEphemeralKind || ev.ID == "" {
		return
	}
	if !c.markEventSeen(ev.ID) {
		return
	}
	decoded, err := base64.StdEncoding.DecodeString(ev.Content)
	if err != nil || len(decoded) < nostrChunkHeaderBytes {
		return
	}
	msgID := binary.BigEndian.Uint32(decoded[0:4])
	idx := binary.BigEndian.Uint16(decoded[4:6])
	total := binary.BigEndian.Uint16(decoded[6:8])
	chunk := decoded[8:]
	if total == 0 || idx >= total || len(chunk) > nostrChunkRawBytes {
		return
	}
	if total == 1 {
		if len(chunk) > MaxWireFrameBytes {
			return
		}
		c.enqueueFrame(chunk)
		return
	}
	full := c.reassembleChunk(msgID, idx, total, chunk)
	if full != nil {
		c.enqueueFrame(full)
	}
}

func (c *NostrFrameConn) markEventSeen(id string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if _, exists := c.dedupSet[id]; exists {
		return false
	}
	if len(c.dedupOrder) >= nostrDedupCap {
		oldest := c.dedupOrder[0]
		delete(c.dedupSet, oldest)
		copy(c.dedupOrder, c.dedupOrder[1:])
		c.dedupOrder = c.dedupOrder[:len(c.dedupOrder)-1]
	}
	c.dedupSet[id] = struct{}{}
	c.dedupOrder = append(c.dedupOrder, id)
	return true
}

func (c *NostrFrameConn) reassembleChunk(msgID uint32, idx, total uint16, chunk []byte) []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	for id, r := range c.reassembly {
		if now.Sub(r.seenAt) > nostrReassemblyTTL {
			delete(c.reassembly, id)
		}
	}
	r, ok := c.reassembly[msgID]
	if !ok {
		if len(c.reassembly) >= nostrMaxReassembly {
			return nil
		}
		r = &nostrReassembly{
			total:  total,
			chunks: make(map[uint16][]byte, total),
			seenAt: now,
		}
		c.reassembly[msgID] = r
	}
	if r.total != total {
		return nil
	}
	if _, dup := r.chunks[idx]; !dup {
		if r.bytes+len(chunk) > MaxWireFrameBytes {
			delete(c.reassembly, msgID)
			return nil
		}
		cp := make([]byte, len(chunk))
		copy(cp, chunk)
		r.chunks[idx] = cp
		r.bytes += len(chunk)
	}
	r.seenAt = now
	if len(r.chunks) < int(total) {
		return nil
	}
	out := make([]byte, 0, r.bytes)
	for i := uint16(0); i < total; i++ {
		part, ok := r.chunks[i]
		if !ok {
			return nil
		}
		out = append(out, part...)
	}
	delete(c.reassembly, msgID)
	return out
}

func (c *NostrFrameConn) enqueueFrame(frame []byte) {
	cp := make([]byte, len(frame))
	copy(cp, frame)
	select {
	case c.inFrames <- cp:
	default:
	}
}

// SendFrame splits frame into relay-safe chunks, signs each chunk with a fresh
// ephemeral BIP-340 key, and fans out across all connected Nostr relays.
func (c *NostrFrameConn) SendFrame(ctx context.Context, frame []byte) error {
	if c.closed.Load() {
		return ErrClosed
	}
	if len(frame) > MaxWireFrameBytes {
		return ErrOversizedFrame
	}
	if ctx == nil {
		ctx = context.Background()
	}
	var msgIDBuf [4]byte
	if _, err := rand.Read(msgIDBuf[:]); err != nil {
		return err
	}
	msgID := binary.BigEndian.Uint32(msgIDBuf[:])

	total := (len(frame) + nostrChunkRawBytes - 1) / nostrChunkRawBytes
	if total == 0 {
		total = 1
	}
	if total > 0xffff {
		return ErrOversizedFrame
	}

	now := time.Now().Unix()
	tags := [][]string{{"p", c.sendTag}}
	for idx := 0; idx < total; idx++ {
		start := idx * nostrChunkRawBytes
		end := start + nostrChunkRawBytes
		if end > len(frame) {
			end = len(frame)
		}
		chunk := frame[start:end]
		buf := make([]byte, nostrChunkHeaderBytes+len(chunk))
		binary.BigEndian.PutUint32(buf[0:4], msgID)
		binary.BigEndian.PutUint16(buf[4:6], uint16(idx))
		binary.BigEndian.PutUint16(buf[6:8], uint16(total))
		copy(buf[8:], chunk)

		ev, err := nostrSignEphemeralEvent(NostrEphemeralKind, tags, base64.StdEncoding.EncodeToString(buf), now)
		if err != nil {
			return err
		}
		wireMsg, err := json.Marshal([]any{"EVENT", ev})
		if err != nil {
			return err
		}
		if err := c.publishToRelays(ctx, wireMsg); err != nil {
			return err
		}
	}
	return nil
}

func (c *NostrFrameConn) publishToRelays(ctx context.Context, wireMsg []byte) error {
	var okCount atomic.Int32
	var wg sync.WaitGroup
	for _, link := range c.links {
		link := link
		wg.Add(1)
		go func() {
			defer wg.Done()
			if err := link.writeText(ctx, wireMsg); err == nil {
				okCount.Add(1)
			}
		}()
	}
	wg.Wait()
	if okCount.Load() > 0 {
		return nil
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return ErrBearerFailed
}

// RecvFrame returns the next reassembled Layer 2 frame from the relay pool.
func (c *NostrFrameConn) RecvFrame(ctx context.Context) ([]byte, error) {
	if c.closed.Load() {
		return nil, ErrClosed
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-c.ctx.Done():
		return nil, ErrClosed
	case frame := <-c.inFrames:
		return frame, nil
	}
}

// Close stops all relay worker goroutines and closes active WebSockets.
func (c *NostrFrameConn) Close() error {
	if c.closed.Swap(true) {
		return nil
	}
	c.cancel()
	for _, link := range c.links {
		link.setWS(nil)
	}
	c.wg.Wait()
	return nil
}

func normalizeNostrRelays(relays []string) ([]string, error) {
	seen := make(map[string]bool)
	var out []string
	for _, raw := range relays {
		u := strings.TrimSpace(raw)
		if u == "" || seen[u] {
			continue
		}
		parsed, err := url.Parse(u)
		if err != nil || (parsed.Scheme != "ws" && parsed.Scheme != "wss") || parsed.Host == "" {
			return nil, fmt.Errorf("%w: invalid nostr relay URL %q (must be ws:// or wss://)", ErrInvalidTransport, raw)
		}
		seen[u] = true
		out = append(out, u)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("%w: nostr requires at least one relay URL", ErrInvalidTransport)
	}
	return out, nil
}

type nostrDriver struct{}

func (nostrDriver) Name() string                { return "nostr" }
func (nostrDriver) Tier() p2pwire.TransportMode { return p2pwire.ModeP2PPrivacyTier1 }

func (nostrDriver) Validate(spec TransportSpec, _ bool) error {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	if _, err := normalizeNostrRelays(relays); err != nil {
		return err
	}
	if _, err := ParseSlotHex(spec.SlotIn); err != nil {
		return fmt.Errorf("%w: nostr slot_in: %v", ErrInvalidTransport, err)
	}
	if _, err := ParseSlotHex(spec.SlotOut); err != nil {
		return fmt.Errorf("%w: nostr slot_out: %v", ErrInvalidTransport, err)
	}
	return nil
}

func (nostrDriver) Dial(ctx context.Context, spec TransportSpec, dc DialContext) (FrameConn, error) {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	return DialNostrRelays(ctx, relays, dc.TLSConfig, slotOut, slotIn)
}

func (nostrDriver) Listen(ctx context.Context, spec TransportSpec, lc ListenContext) (Listener, error) {
	relays := spec.Relays
	if len(relays) == 0 && strings.TrimSpace(spec.URL) != "" {
		relays = []string{spec.URL}
	}
	slotIn, err := ParseSlotHex(spec.SlotIn)
	if err != nil {
		return nil, err
	}
	slotOut, err := ParseSlotHex(spec.SlotOut)
	if err != nil {
		return nil, err
	}
	fc, err := DialNostrRelays(ctx, relays, lc.TLSConfig, slotOut, slotIn)
	if err != nil {
		return nil, err
	}
	return newSingleSharedListener(fc, strings.Join(relays, ",")), nil
}
