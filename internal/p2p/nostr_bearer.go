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
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"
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

// nostrSlotTag derives an opaque 64-hex NIP-01 #p routing tag from a 32-byte
// unidirectional slot without exposing any static peer identity.
func nostrSlotTag(slot [RelaySlotSize]byte) string {
	h := sha256.New()
	h.Write([]byte("geminus-nostr-slot-v1:"))
	h.Write(slot[:])
	return hex.EncodeToString(h.Sum(nil))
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
	pubMu  sync.RWMutex
	pubWG  sync.WaitGroup
	closed atomic.Bool

	inFrames chan []byte

	mu         sync.Mutex
	dedupSet   map[string]struct{}
	dedupOrder []string
	reassembly map[uint32]*nostrReassembly
}

// DialNostrRelays opens connections to the given Nostr relay WSS URLs and
// succeeds once at least one relay completes subscription setup (matching EOSE)
// within ctx, then waits a brief grace window for sibling relays to finish.
func DialNostrRelays(
	ctx context.Context,
	relays []string,
	tlsCfg *tls.Config,
	sendSlot, recvSlot [RelaySlotSize]byte,
) (*NostrFrameConn, error) {
	if ctx == nil {
		ctx = context.Background()
	}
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
		c.links[i] = newNostrRelayLink(u)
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

	// Short readiness grace (3f): give sibling relays a brief window to finish
	// EOSE so initial frames fan out across multiple relays.
	if pending > 0 && nostrReadyGrace > 0 {
		timer := time.NewTimer(nostrReadyGrace)
		defer timer.Stop()
		for pending > 0 {
			select {
			case <-readyCh:
				pending--
			case <-timer.C:
				return c, nil
			case <-ctx.Done():
				_ = c.Close()
				return nil, ctx.Err()
			}
		}
	}
	return c, nil
}

func (c *NostrFrameConn) Kind() string               { return "nostr-ephemeral" }
func (c *NostrFrameConn) ToleratesStaleFrames() bool { return true }
func (c *NostrFrameConn) IsClosed() bool             { return c.closed.Load() }

func (c *NostrFrameConn) dialAndSubscribeRelay(relayURL, subID string) (*wsConn, error) {
	label := redactRelayURL(relayURL)
	setupTimeout := nostrSetupTimeout
	if setupTimeout <= 0 {
		setupTimeout = wsSetupTimeout
	}
	setupCtx, setupCancel := context.WithTimeout(c.ctx, setupTimeout)
	defer setupCancel()

	ws, err := dialWSContext(setupCtx, relayURL, c.tlsCfg, nil)
	if err != nil {
		return nil, fmt.Errorf("p2p: nostr: dial %s: %w", label, err)
	}

	reqMsg, err := json.Marshal([]any{
		"REQ",
		subID,
		map[string]any{
			"kinds": []int{NostrEphemeralKind},
			"#p":    []string{c.recvTag},
		},
	})
	if err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("p2p: nostr: marshal REQ: %w", err)
	}
	if err := ws.WriteTextContext(setupCtx, reqMsg); err != nil {
		_ = ws.Close()
		return nil, fmt.Errorf("p2p: nostr: write REQ %s: %w", label, err)
	}

	stopSetup := context.AfterFunc(setupCtx, func() { _ = ws.Close() })
	var setupErr error
	for {
		raw, rerr := ws.ReadText()
		if rerr != nil {
			if cerr := setupCtx.Err(); cerr != nil {
				setupErr = fmt.Errorf("p2p: nostr: wait EOSE %s: %w", label, cerr)
			} else {
				setupErr = fmt.Errorf("p2p: nostr: read before EOSE %s: %w", label, rerr)
			}
			break
		}
		done, closedReason, isClosed := c.handleSetupMessage(subID, raw)
		if isClosed {
			if closedReason != "" {
				setupErr = fmt.Errorf("p2p: nostr: relay %s closed subscription %q (%s): %w", label, subID, closedReason, ErrBearerFailed)
			} else {
				setupErr = fmt.Errorf("p2p: nostr: relay %s closed subscription %q: %w", label, subID, ErrBearerFailed)
			}
			break
		}
		if done {
			break
		}
	}
	stopped := stopSetup()
	if setupErr != nil {
		_ = ws.Close()
		return nil, setupErr
	}
	if !stopped || setupCtx.Err() != nil {
		_ = ws.Close()
		cerr := setupCtx.Err()
		if cerr == nil {
			cerr = context.DeadlineExceeded
		}
		return nil, fmt.Errorf("p2p: nostr: EOSE setup deadline %s: %w", label, cerr)
	}
	return ws, nil
}

func (c *NostrFrameConn) handleSetupMessage(subID string, raw []byte) (eose bool, closedReason string, closed bool) {
	typ, msg, ok := parseNostrWireMessage(raw)
	if !ok {
		return false, "", false
	}
	switch typ {
	case "EOSE":
		gotSubID, ok := parseNostrSubID(msg)
		if ok && gotSubID == subID {
			return true, "", false
		}
	case "CLOSED":
		gotSubID, reason, ok := parseNostrClosed(msg)
		if ok && gotSubID == subID {
			return false, reason, true
		}
	case "EVENT":
		c.handleEventWireMessage(subID, msg)
	}
	return false, "", false
}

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
	advanceBackoff := func() {
		if backoff < relayReconnectMaxDelay {
			backoff *= 2
			if backoff > relayReconnectMaxDelay {
				backoff = relayReconnectMaxDelay
			}
		}
	}

	for {
		if c.ctx.Err() != nil {
			report(c.ctx.Err())
			return
		}
		ws, err := c.dialAndSubscribeRelay(link.url, subID)
		if err != nil {
			report(err)
			if !sleepContext(c.ctx, backoff) {
				return
			}
			advanceBackoff()
			continue
		}
		if c.ctx.Err() != nil {
			_ = ws.Close()
			report(c.ctx.Err())
			return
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
			if c.handleRelayMessage(link, ws, subID, raw) {
				break
			}
		}
		stopRead()
		if !link.clearWSIf(ws) {
			_ = ws.Close()
		}
		if c.ctx.Err() != nil {
			return
		}
		if !sleepContext(c.ctx, backoff) {
			return
		}
	}
}

// handleRelayMessage processes a single relay message and returns true when a
// matching NIP-01 CLOSED requires tearing down and reconnecting the socket.
func (c *NostrFrameConn) handleRelayMessage(link *nostrRelayLink, ws *wsConn, subID string, raw []byte) bool {
	typ, msg, ok := parseNostrWireMessage(raw)
	if !ok {
		return false
	}
	switch typ {
	case "EVENT":
		c.handleEventWireMessage(subID, msg)
	case "OK":
		eventID, accepted, reason, ok := parseNostrOK(msg)
		if ok && link != nil {
			link.resolveOK(ws, eventID, accepted, reason)
		}
	case "CLOSED":
		gotSubID, _, ok := parseNostrClosed(msg)
		if ok && gotSubID == subID {
			return true
		}
	}
	return false
}

func (c *NostrFrameConn) handleEventWireMessage(subID string, msg []json.RawMessage) {
	if len(msg) < 3 {
		return
	}
	gotSubID, ok := parseNostrSubID(msg)
	if !ok || gotSubID != subID {
		return
	}
	var ev nostrEvent
	if err := json.Unmarshal(msg[2], &ev); err != nil {
		return
	}
	c.handleIncomingEvent(ev)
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
	if err := ctx.Err(); err != nil {
		return err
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
	if total > maxNostrChunks {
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
		if err := c.publishToRelays(ctx, ev.ID, wireMsg); err != nil {
			return err
		}
	}
	return nil
}

func (c *NostrFrameConn) startPublishTask() bool {
	c.pubMu.RLock()
	if c.closed.Load() {
		c.pubMu.RUnlock()
		return false
	}
	c.pubWG.Add(1)
	c.pubMu.RUnlock()
	return true
}

// publishToRelays fans out wireMsg across all relay links with bounded
// per-relay write and NIP-01 OK ACK deadlines, returning nil as soon as any
// relay returns a matching OK true without waiting for slow sibling relays.
func (c *NostrFrameConn) publishToRelays(ctx context.Context, eventID string, wireMsg []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if c.closed.Load() || c.ctx.Err() != nil {
		return ErrClosed
	}

	writeTimeout := nostrEffectiveTimeout(nostrWriteTimeout, ctx)
	ackTimeout := nostrEffectiveTimeout(nostrOKTimeout, ctx)
	resCh := make(chan error, len(c.links))
	// Keep successful fan-out alive for slow siblings, but cancel unfinished
	// publications on caller failure. Every worker still has bounded deadlines
	// and is joined by Close, including workers left after early success.
	workCtx, cancel := context.WithCancel(c.ctx)
	if dl, ok := ctx.Deadline(); ok {
		cancel()
		workCtx, cancel = context.WithDeadline(c.ctx, dl)
	}
	accepted := false
	defer func() {
		if !accepted {
			cancel()
		}
	}()
	var remaining atomic.Int32
	remaining.Store(int32(len(c.links)))

	launched := 0
	for _, link := range c.links {
		link := link
		if !c.startPublishTask() {
			return ErrClosed
		}
		launched++
		go func() {
			defer c.pubWG.Done()
			defer func() {
				if remaining.Add(-1) == 0 {
					cancel()
				}
			}()
			resCh <- link.publishEvent(workCtx, eventID, wireMsg, writeTimeout, ackTimeout)
		}()
	}

	var firstErr error
	var rejectErr error
	pending := launched
	for pending > 0 {
		select {
		case err := <-resCh:
			pending--
			if err == nil {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				accepted = true
				return nil
			}
			if rejectErr == nil && isRecoverablePublishReject(err) {
				rejectErr = err
			}
			if firstErr == nil {
				firstErr = err
			}
		case <-ctx.Done():
			return ctx.Err()
		case <-c.ctx.Done():
			return ErrClosed
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if c.closed.Load() || c.ctx.Err() != nil {
		return ErrClosed
	}
	if rejectErr != nil {
		return rejectErr
	}
	if firstErr == nil {
		return ErrBearerFailed
	}
	if errors.Is(firstErr, ErrBearerFailed) {
		return firstErr
	}
	return fmt.Errorf("%w: %w", ErrBearerFailed, firstErr)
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
	c.pubMu.Lock()
	alreadyClosed := c.closed.Swap(true)
	c.pubMu.Unlock()
	if alreadyClosed {
		return nil
	}
	c.cancel()
	for _, link := range c.links {
		link.setWS(nil)
	}
	c.pubWG.Wait()
	c.wg.Wait()
	return nil
}
