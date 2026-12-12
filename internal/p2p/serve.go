package p2p

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/SIDECHANNEL1/geminus/internal/p2pcrypto"
	"github.com/SIDECHANNEL1/geminus/internal/p2pwire"
)

const (
	msg1ReplayCapacity      = 1024
	maxConcurrentSessions   = 32
	sessionTurnQueueDepth   = 32
	relayReconnectMinDelay  = 250 * time.Millisecond
	relayReconnectMaxDelay  = 5 * time.Second
	relayHealthyResetWindow = 5 * time.Second
)

// msg1ReplayGuard tracks recent SHA-256 digests of accepted Noise_IK msg1
// handshakes in a bounded FIFO ring so a replayed msg1 can never reset an
// active session on a shared relay or UDP bearer. For stale-frame-tolerant
// shared bearers it also caches the original msg2 bytes per active bearer so
// retransmitted msg1 recovers a lost msg2 without creating a second session.
type msg1ReplayEntry struct {
	bearer FrameConn
	msg2   []byte
}

type msg1ReplayGuard struct {
	mu    sync.Mutex
	seen  map[[32]byte]msg1ReplayEntry
	order [][32]byte
	cap   int
}

func newMsg1ReplayGuard(capacity int) *msg1ReplayGuard {
	if capacity <= 0 {
		capacity = msg1ReplayCapacity
	}
	return &msg1ReplayGuard{
		seen:  make(map[[32]byte]msg1ReplayEntry, capacity),
		order: make([][32]byte, 0, capacity),
		cap:   capacity,
	}
}

func (g *msg1ReplayGuard) Seen(msg1 []byte) bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	sum := sha256.Sum256(msg1)
	_, ok := g.seen[sum]
	return ok
}

func (g *msg1ReplayGuard) Record(msg1 []byte) {
	g.RecordIfNew(msg1)
}

// RecordIfNew atomically admits an authenticated msg1 across all listeners.
// Call before sending msg2 or mutating any datagram session routing state.
func (g *msg1ReplayGuard) RecordIfNew(msg1 []byte) bool {
	if g == nil {
		return true
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	sum := sha256.Sum256(msg1)
	if _, exists := g.seen[sum]; exists {
		return false
	}
	if len(g.order) >= g.cap {
		oldest := g.order[0]
		delete(g.seen, oldest)
		copy(g.order, g.order[1:])
		g.order = g.order[:len(g.order)-1]
	}
	g.seen[sum] = msg1ReplayEntry{}
	g.order = append(g.order, sum)
	return true
}

// CacheReply associates the generated msg2 reply with an already-recorded msg1
// digest for bearer without expanding the replay ring or admitting new digests.
func (g *msg1ReplayGuard) CacheReply(msg1 []byte, bearer FrameConn, msg2 []byte) {
	if g == nil || bearer == nil || len(msg2) == 0 {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	sum := sha256.Sum256(msg1)
	if _, exists := g.seen[sum]; !exists {
		return
	}
	cp := make([]byte, len(msg2))
	copy(cp, msg2)
	g.seen[sum] = msg1ReplayEntry{bearer: bearer, msg2: cp}
}

// LookupReply reports whether msg1 was already recorded and returns a copy of
// any cached msg2 reply belonging to bearer.
func (g *msg1ReplayGuard) LookupReply(msg1 []byte, bearer FrameConn) (seen bool, msg2 []byte) {
	if g == nil {
		return false, nil
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	sum := sha256.Sum256(msg1)
	entry, ok := g.seen[sum]
	if !ok {
		return false, nil
	}
	if bearer != nil && entry.bearer == bearer && len(entry.msg2) > 0 {
		cp := make([]byte, len(entry.msg2))
		copy(cp, entry.msg2)
		return true, cp
	}
	return true, nil
}

// ClearBearerReplies detaches cached msg2 payloads tied to a closed bearer
// while preserving recorded msg1 digests for replay protection.
func (g *msg1ReplayGuard) ClearBearerReplies(bearer FrameConn) {
	if g == nil || bearer == nil {
		return
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	for sum, entry := range g.seen {
		if entry.bearer == bearer {
			g.seen[sum] = msg1ReplayEntry{}
		}
	}
}

type managedSession struct {
	ep          *Endpoint
	queue       chan *p2pcrypto.DecodedFrame
	answers     chan *p2pcrypto.DecodedFrame
	cancel      context.CancelFunc
	activeTurns atomic.Int32
	dead        atomic.Bool
}

func isAnswerFrame(payload []byte) bool {
	var probe struct {
		RequestID string `json:"request_id"`
		Payload   string `json:"payload"`
	}
	if err := json.Unmarshal(payload, &probe); err != nil {
		return false
	}
	return strings.TrimSpace(probe.RequestID) != "" && probe.Payload == ""
}

// serveSharedBearerSessions runs a persistent --serve responder loop over a
// shared FrameConn (blind WSS relay or direct UDP). Unlike a single-session
// loop, it maintains up to maxConcurrentSessions authenticated Noise_IK
// sessions concurrently so multiple terminals can talk to the same peer at the
// same time without stealing each other's slot or dropping in-flight turns.
func serveSharedBearerSessions(
	ctx context.Context,
	bearer FrameConn,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	replay *msg1ReplayGuard,
	handler TurnHandler,
) error {
	return serveSharedBearerSessionsInteractive(ctx, bearer, localID, allowedPeers, tier, store, ownerPubs, emitCover, replay, func(tctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string), _ AskCallback) (string, error) {
		return handler(tctx, prompt, emitDelta)
	})
}

func serveSharedBearerSessionsInteractive(
	ctx context.Context,
	bearer FrameConn,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	replay *msg1ReplayGuard,
	handler InteractiveTurnHandler,
) error {
	dg, isDG := bearer.(DatagramSessionBearer)
	singleSession := isDG && dg.SingleActiveSession()
	if isDG {
		dg.ResetHandshakeTags()
	}
	loopCtx, loopCancel := context.WithCancel(ctx)
	defer loopCancel()
	defer replay.ClearBearerReplies(bearer)
	sessCtx, sessCancel := context.WithCancel(loopCtx)
	var workers sync.WaitGroup
	var sessions []*managedSession
	fatalErrCh := make(chan error, 1)

	closeAll := func() {
		sessCancel()
		for _, ms := range sessions {
			ms.cancel()
		}
		workers.Wait()
	}
	defer closeAll()

	startSession := func(ep *Endpoint) *managedSession {
		epCtx, epCancel := context.WithCancel(sessCtx)
		ms := &managedSession{
			ep:      ep,
			queue:   make(chan *p2pcrypto.DecodedFrame, sessionTurnQueueDepth),
			answers: make(chan *p2pcrypto.DecodedFrame, sessionTurnQueueDepth),
			cancel:  epCancel,
		}
		workers.Add(1)
		go func() {
			defer workers.Done()
			defer ms.dead.Store(true)
			for {
				select {
				case <-epCtx.Done():
					return
				case dec := <-ms.queue:
					if dec == nil {
						return
					}
					ms.activeTurns.Add(1)
					turnErr := ms.ep.serveDecodedTurnInteractive(epCtx, dec, ownerPubs, p2pcrypto.DefaultCoalesceWindow, emitCover, ms.answers, handler)
					ms.activeTurns.Add(-1)
					if turnErr != nil && epCtx.Err() == nil && (errors.Is(turnErr, p2pwire.ErrFailClosed) || errors.Is(turnErr, ErrClosed)) {
						select {
						case fatalErrCh <- turnErr:
						default:
						}
						// Unblock bearer.RecvFrame immediately so the outer relay
						// loop reconnects instead of waiting on a half-open socket.
						loopCancel()
						_ = bearer.Close()
						return
					}
				}
			}
		}()
		return ms
	}

	reapDeadSessions := func() {
		live := sessions[:0]
		for _, ms := range sessions {
			if ms.dead.Load() {
				ms.cancel()
				continue
			}
			live = append(live, ms)
		}
		sessions = live
	}

	evictSession := func() {
		reapDeadSessions()
		if len(sessions) < maxConcurrentSessions {
			return
		}
		// Prefer evicting the oldest idle session before interrupting an active turn.
		victim := 0
		for i, ms := range sessions {
			if ms.activeTurns.Load() == 0 {
				victim = i
				break
			}
		}
		sessions[victim].cancel()
		copy(sessions[victim:], sessions[victim+1:])
		sessions[len(sessions)-1] = nil
		sessions = sessions[:len(sessions)-1]
	}

	for {
		select {
		case fatalErr := <-fatalErrCh:
			return fatalErr
		default:
		}
		var raw []byte
		var peerSrc any
		var err error
		if isDG {
			raw, peerSrc, err = dg.RecvFrameWithSource(loopCtx)
		} else {
			raw, err = bearer.RecvFrame(loopCtx)
		}
		if err != nil {
			select {
			case fatalErr := <-fatalErrCh:
				return fatalErr
			default:
			}
			if ctx.Err() != nil {
				return nil
			}
			return err
		}

		matched := false
		replayed := false
		for i := len(sessions) - 1; i >= 0; i-- {
			ms := sessions[i]
			dec, openErr := ms.ep.Session.Open(raw)
			if openErr == nil {
				matched = true
				// Move matched session to MRU tail.
				if i != len(sessions)-1 {
					copy(sessions[i:], sessions[i+1:])
					sessions[len(sessions)-1] = ms
				}
				if isDG {
					dg.CommitSource(peerSrc)
				}
				if dec.Kind != p2pcrypto.FrameKindCover {
					targetCh := ms.queue
					if isAnswerFrame(dec.Payload) {
						targetCh = ms.answers
					}
					select {
					case targetCh <- dec:
					default:
						// Session queue saturated; drop backpressure gracefully.
					}
				}
				break
			}
			if errors.Is(openErr, p2pcrypto.ErrReplayDetected) || errors.Is(openErr, p2pcrypto.ErrEpochRollback) {
				replayed = true
				break
			}
		}
		if matched || replayed {
			continue
		}

		// Incoming frame did not match any active session: try authenticating
		// it as a fresh, non-replayed, allowlist-authenticated Noise_IK msg1.
		if seen, cachedMsg2 := replay.LookupReply(raw, bearer); seen {
			if len(cachedMsg2) > 0 && bearerToleratesStaleFrames(bearer) && !isDG {
				if sendErr := bearer.SendFrame(loopCtx, cachedMsg2); sendErr != nil {
					if ctx.Err() != nil {
						return nil
					}
					if errors.Is(sendErr, p2pwire.ErrFailClosed) || errors.Is(sendErr, ErrClosed) {
						return sendErr
					}
				}
			}
			continue
		}
		newEp, hsErr := acceptSessionFromMsg1Guarded(loopCtx, bearer, localID, allowedPeers, tier, store, raw, peerSrc, replay)
		if hsErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			if errors.Is(hsErr, p2pwire.ErrFailClosed) || errors.Is(hsErr, ErrClosed) {
				return hsErr
			}
			// Invalid, tampered, or unauthorized frame: discard silently and preserve live sessions.
			continue
		}
		if singleSession {
			// Direct UDP binds one active session BTP tag stream per socket.
			for _, old := range sessions {
				old.cancel()
			}
			sessions = sessions[:0]
		} else if len(sessions) >= maxConcurrentSessions {
			evictSession()
		}
		sessions = append(sessions, startSession(newEp))
	}
}

// runCLIRelayServeNode runs a persistent blind-relay node in --serve mode with
// automatic WebSocket reconnect on idle/network drop and zero-downtime session
// re-handshakes across client reconnects.
func runCLIRelayServeNode(
	ctx context.Context,
	relayURL string,
	slotOut, slotIn [RelaySlotSize]byte,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	handler TurnHandler,
	stdout io.Writer,
) error {
	return runCLIRelayServeNodeInteractive(ctx, relayURL, slotOut, slotIn, localID, allowedPeers, tier, store, ownerPubs, emitCover, func(tctx context.Context, prompt p2pwire.PromptEnvelope, emitDelta func(string), _ AskCallback) (string, error) {
		return handler(tctx, prompt, emitDelta)
	}, stdout)
}

func runCLIRelayServeNodeInteractive(
	ctx context.Context,
	relayURL string,
	slotOut, slotIn [RelaySlotSize]byte,
	localID *p2pcrypto.PeerIdentity,
	allowedPeers []p2pcrypto.PeerPublic,
	tier p2pwire.TransportMode,
	store *p2pwire.LocalStore,
	ownerPubs []ed25519.PublicKey,
	emitCover bool,
	handler InteractiveTurnHandler,
	stdout io.Writer,
) error {
	replay := newMsg1ReplayGuard(msg1ReplayCapacity)
	announced := false
	backoff := relayReconnectMinDelay

	for {
		if ctx.Err() != nil {
			return nil
		}
		rc, err := DialRelay1HopContext(ctx, relayURL, nil, slotOut, slotIn)
		if err != nil {
			if ctx.Err() != nil {
				return nil
			}
			if !announced {
				// Fail fast on initial misconfiguration/unreachable relay.
				return err
			}
			if !sleepContext(ctx, jitterBackoff(backoff)) {
				return nil
			}
			if backoff < relayReconnectMaxDelay {
				backoff *= 2
				if backoff > relayReconnectMaxDelay {
					backoff = relayReconnectMaxDelay
				}
			}
			continue
		}

		if !announced {
			fmt.Fprintf(stdout, "READY RELAY\n")
			announced = true
		}
		connectedAt := time.Now()
		err = serveSharedBearerSessionsInteractive(ctx, rc, localID, allowedPeers, tier, store, ownerPubs, emitCover, replay, handler)
		_ = rc.Close()
		if ctx.Err() != nil {
			return nil
		}
		if time.Since(connectedAt) >= relayHealthyResetWindow {
			backoff = relayReconnectMinDelay
		}
		if err != nil {
			if !sleepContext(ctx, jitterBackoff(backoff)) {
				return nil
			}
			if time.Since(connectedAt) < relayHealthyResetWindow && backoff < relayReconnectMaxDelay {
				backoff *= 2
				if backoff > relayReconnectMaxDelay {
					backoff = relayReconnectMaxDelay
				}
			}
		}
	}
}

// jitterBackoff adds 0..25% randomized jitter to d using crypto/rand so
// simultaneous relay restarts do not trigger synchronized reconnect storms.
func jitterBackoff(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return d
	}
	extra := time.Duration(binary.BigEndian.Uint64(b[:]) % uint64(d/4+1))
	return d + extra
}

func sleepContext(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}
